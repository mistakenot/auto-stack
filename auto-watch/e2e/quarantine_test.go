package e2e

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/testutil/stubclaude"
)

// countEvents returns how many task_* events of the given type are logged.
func (r *stubRun) countEvents(eventType string) int {
	r.t.Helper()
	n := 0
	for _, event := range r.events() {
		if event.EventType == eventType {
			n++
		}
	}
	return n
}

// tickUntilEvents ticks at now (the same daemon minute, so the cron Trigger is
// not due again) until n events of the given type are logged.
func (r *stubRun) tickUntilEvents(now time.Time, eventType string, n int) {
	r.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for r.countEvents(eventType) < n {
		if time.Now().After(deadline) {
			r.t.Fatalf("want %d %s events, got %d; events: %+v", n, eventType, r.countEvents(eventType), r.events())
		}
		r.tick(now)
	}
	if got := r.countEvents(eventType); got != n {
		r.t.Fatalf("want exactly %d %s events, got %d; events: %+v", n, eventType, got, r.events())
	}
}

// waitCalls waits until stub claude has been called n times.
func (r *stubRun) waitCalls(n int) {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for len(r.stub.Calls(r.t)) < n {
		if time.Now().After(deadline) {
			r.t.Fatalf("stub claude called %d times, want %d", len(r.stub.Calls(r.t)), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type quarantineTaskRow struct {
	ID                  string `json:"id"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	Quarantined         bool   `json:"quarantined"`
}

func (r *stubRun) taskRow() quarantineTaskRow {
	r.t.Helper()
	var payload struct {
		Tasks []quarantineTaskRow `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(r.cli("task", "list", "--json")), &payload); err != nil {
		r.t.Fatalf("unmarshal task list: %v", err)
	}
	for _, row := range payload.Tasks {
		if row.ID == "tidy-docs" {
			return row
		}
	}
	r.t.Fatalf("tidy-docs is not in the task list: %+v", payload.Tasks)
	return quarantineTaskRow{}
}

// A claude TaskDef whose agent always fails, on an every-minute cron Trigger,
// with quarantine after 3 failures. Every tick is a fresh `start --once` over
// the same store, so each gap between ticks is a daemon restart: the backoff
// grows and holds across them, ends in quarantine, and nothing is dispatched
// until the TaskDef is unquarantined; a successful run then clears the streak.
func TestFailingTaskBacksOffAcrossRestartsThenQuarantines(t *testing.T) {
	r := newStubRun(t, stubclaude.ModeFail+":3")
	r.cli("trigger", "remove", "--id", "due-now")
	r.cli("trigger", "create", "--id", "every-minute", "--cron", "* * * * *")
	r.cli("trigger", "add-task", "--trigger", "every-minute", "--task", "tidy-docs")
	r.env.WriteFile(filepath.Join(r.env.Home, ".auto", "watch"), "settings.json", `{"quarantine_after_failures":3}`)
	minute := func(m int) time.Time { return r.start.Add(time.Duration(m) * time.Minute) }

	// Minute 0: failure 1, backed off until minute 1.
	r.tick(minute(0))
	r.waitCalls(1)
	r.tickUntilEvents(minute(0), "task_failed", 1)

	// Minute 1: the window is over; failure 2, backed off until minute 3.
	r.tick(minute(1))
	r.waitCalls(2)
	r.tickUntilEvents(minute(1), "task_failed", 2)

	// Minute 2, a restarted daemon: still backed off, no dispatch.
	r.tick(minute(2))
	if got := r.countEvents("task_backoff"); got != 1 {
		t.Fatalf("task_backoff events at minute 2 = %d, want 1; events: %+v", got, r.events())
	}
	if calls := r.stub.Calls(t); len(calls) != 2 {
		t.Fatalf("stub claude called %d times inside the backoff window, want 2", len(calls))
	}
	if row := r.taskRow(); row.ConsecutiveFailures != 2 || row.Quarantined {
		t.Fatalf("task row at minute 2 = %+v, want 2 failures, not quarantined", row)
	}

	// Minute 3: failure 3 quarantines the TaskDef, reported exactly once.
	r.tick(minute(3))
	r.waitCalls(3)
	r.tickUntilEvents(minute(3), "task_failed", 3)
	if got := r.countEvents("task_quarantined"); got != 1 {
		t.Fatalf("task_quarantined events = %d, want 1; events: %+v", got, r.events())
	}

	// No Trigger dispatches it again, however long the daemon waits or restarts.
	for _, m := range []int{4, 7, 15, 200, 24 * 60} {
		r.tick(minute(m))
	}
	time.Sleep(300 * time.Millisecond)
	if calls := r.stub.Calls(t); len(calls) != 3 {
		t.Fatalf("stub claude called %d times, want 3: a quarantined TaskDef was dispatched", len(calls))
	}
	if got := r.countEvents("task_quarantined"); got != 1 {
		t.Fatalf("task_quarantined events = %d after more ticks, want still 1", got)
	}
	if row := r.taskRow(); row.ConsecutiveFailures != 3 || !row.Quarantined {
		t.Fatalf("task row = %+v, want 3 failures, quarantined", row)
	}

	// health carries the issue and the command that lifts it.
	healthOut, _, _ := r.env.RunCLI(r.repo, "health", "--json")
	var health struct {
		Issues []struct {
			Type      string `json:"type"`
			Message   string `json:"message"`
			ProjectID string `json:"project_id"`
			TaskID    string `json:"task_id"`
		} `json:"issues"`
	}
	if err := json.Unmarshal([]byte(healthOut), &health); err != nil {
		t.Fatalf("unmarshal health: %v\n%s", err, healthOut)
	}
	projectID := ""
	for _, issue := range health.Issues {
		if issue.Type == "task_quarantined" && issue.TaskID == "tidy-docs" {
			projectID = issue.ProjectID
			if want := "auto watch task unquarantine " + projectID + " tidy-docs"; !strings.Contains(issue.Message, want) {
				t.Fatalf("health issue message lacks %q: %s", want, issue.Message)
			}
		}
	}
	if projectID == "" {
		t.Fatalf("health reports no task_quarantined issue for tidy-docs:\n%s", healthOut)
	}

	// Unquarantine restores dispatch on the next tick; the agent now succeeds,
	// which leaves no streak behind.
	r.cli("task", "unquarantine", projectID, "tidy-docs")
	r.stub.SetMode(t, stubclaude.ModeSucceed)
	later := minute(24*60 + 1)
	r.tick(later)
	r.waitCalls(4)
	r.tickUntilEvents(later, "task_completed", 1)
	if row := r.taskRow(); row.ConsecutiveFailures != 0 || row.Quarantined {
		t.Fatalf("task row after a successful run = %+v, want healthy", row)
	}
}
