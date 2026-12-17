package e2e

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/testutil/stubclaude"
)

// catchUps returns the trigger_catch_up events from `auto watch logs`.
func (r *stubRun) catchUps() []stubEvent {
	r.t.Helper()
	var payload struct {
		Events []stubEvent `json:"events"`
	}
	if err := json.Unmarshal([]byte(r.cli("logs", "--json", "-n", "200")), &payload); err != nil {
		r.t.Fatalf("unmarshal logs: %v", err)
	}
	var out []stubEvent
	for _, event := range payload.Events {
		if event.EventType == "trigger_catch_up" {
			out = append(out, event)
		}
	}
	return out
}

// The daemon is down across a cron Trigger's due minute. Each `start --once`
// is a fresh daemon process state over the same store, so the gap between two
// of them is a restart. After it: one run, and an event stating the catch-up.
func TestCronTriggerCatchesUpOnceAfterDaemonDownAcrossDueMinute(t *testing.T) {
	r := newStubRun(t, stubclaude.ModeSucceed)

	// Up before the due minute: the Trigger is seen, nothing is due.
	r.tick(r.start.Add(-5 * time.Minute))
	if calls := r.stub.Calls(t); len(calls) != 0 {
		t.Fatalf("stub claude called %d times before the due minute, want 0", len(calls))
	}
	if events := r.events(); len(events) != 0 {
		t.Fatalf("want no task events before the due minute, got %+v", events)
	}

	// Down across r.start, back seven minutes late.
	r.tick(r.start.Add(7 * time.Minute))
	catchUps := r.catchUps()
	if len(catchUps) != 1 {
		t.Fatalf("want 1 trigger_catch_up event, got %+v", catchUps)
	}
	if got := catchUps[0].Metadata["latest_due"]; got != r.start.UTC().Format(time.RFC3339) {
		t.Errorf("catch-up latest_due = %v, want %s", got, r.start.UTC().Format(time.RFC3339))
	}
	if got := catchUps[0].Metadata["skipped"]; got != float64(0) {
		t.Errorf("catch-up skipped = %v, want 0", got)
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(r.stub.Calls(t)) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("stub claude was never called; events: %+v", r.events())
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Later ticks reap the run and fire nothing more.
	event := r.tickUntilTerminal()
	if event.EventType != "task_completed" {
		t.Fatalf("want task_completed, got %+v", event)
	}
	r.tick(r.start.Add(9 * time.Minute))
	started := 0
	for _, e := range r.events() {
		if e.EventType == "task_started" {
			started++
		}
	}
	if started != 1 || len(r.stub.Calls(t)) != 1 || len(r.catchUps()) != 1 {
		t.Fatalf("want exactly one run and one catch-up; started=%d calls=%d catch-ups=%d", started, len(r.stub.Calls(t)), len(r.catchUps()))
	}
}
