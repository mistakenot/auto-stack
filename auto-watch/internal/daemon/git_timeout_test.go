package daemon_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/store"
	"github.com/mistakenot/auto-watch/internal/testutil"
)

// A git that hangs in one Project must cost that Project's dispatch one git
// timeout, not the tick: the tick returns, the other Project's Trigger still
// dispatches, and the timeout is a Watch Event naming the git command and the
// remediation, with the normal failure backoff.
func TestHungGitFailsOnlyItsDispatchAndTheTickGoesOn(t *testing.T) {
	env := testutil.NewEnv(t)
	hangRepo := env.NewRepo("a-hang")
	okRepo := env.NewRepo("b-ok")

	// Project ids sort a-hang first, so the hanging Project is evaluated
	// before the healthy one in the same tick.
	writeProject(t, hangRepo, `{"id":"a-hang",
"tasks":{"review":{"type":"claude","prompt":"review"},"etl":{"type":"bash","command":"echo etl"}},
"triggers":{"every":{"type":"cron","when":"* * * * *","tasks":["review"]},
            "branchy":{"type":"cron","when":"* * * * *","onlyIfBranchHasChanged":"main","tasks":["etl"]}}}`)
	writeProject(t, okRepo, `{"id":"b-ok",
"tasks":{"ping":{"type":"bash","command":"echo ok"}},
"triggers":{"every":{"type":"cron","when":"* * * * *","tasks":["ping"]}}}`)
	reg := fmt.Sprintf(`{"projects":[{"id":"a-hang","path":%q},{"id":"b-ok","path":%q}]}`, hangRepo, okRepo)
	if err := os.MkdirAll(filepath.Join(env.Home, ".auto"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.Home, ".auto", "projects.json"), []byte(reg), 0o644); err != nil {
		t.Fatal(err)
	}

	// From here on, git hangs in the a-hang checkout and is real elsewhere.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	stub := fmt.Sprintf("#!/bin/sh\ncase \"$(pwd -P)\" in */a-hang|*/a-hang/*) exec sleep 30;; esac\nexec %q \"$@\"\n", realGit)
	if err := os.WriteFile(filepath.Join(env.BinDir, "git"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}

	db := openStoreAt(t, env.Home)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.Local)
	svc := daemon.New(db, completingRegistry(), nil, func() time.Time { return now }, nil)
	svc.SetGitTimeout(300 * time.Millisecond)

	start := time.Now()
	if err := svc.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}
	svc.WaitWorkers()
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("tick took %s; a hung git stalled it", elapsed)
	}

	// The healthy Project's Trigger dispatched.
	if n := len(runsForTask(t, db, "ping")); n != 1 {
		t.Fatalf("b-ok ping runs = %d, want 1", n)
	}

	// The claude dispatch in the hanging Project failed at its git call.
	review := runsForTask(t, db, "review")
	if len(review) != 1 || review[0].State != model.RunFailed {
		t.Fatalf("a-hang review runs = %+v, want one failed run", review)
	}
	failed := eventsOf(t, db, "a-hang", "task_failed")
	if len(failed) != 1 {
		t.Fatalf("task_failed events = %d, want 1", len(failed))
	}
	assertGitTimeoutEvent(t, failed[0], "git symbolic-ref refs/remotes/origin/HEAD")

	// The normal backoff applies: the failure is on the TaskDef's streak.
	state, found, err := db.GetTaskFailureState(ctx, "a-hang", "review")
	if err != nil || !found || state.ConsecutiveFailures != 1 {
		t.Fatalf("failure state = %+v found=%v err=%v, want a streak of 1", state, found, err)
	}

	// The branch-changed Trigger skipped this tick with a warning naming git.
	if n := len(runsForTask(t, db, "etl")); n != 0 {
		t.Fatalf("a-hang etl runs = %d, want 0 (branch unresolved)", n)
	}
	// (Triggers run in id order, so branchy is evaluated before every, whose
	// failed start ends the Project's tick as any start failure does.)
	var branchWarnings []model.EventRecord
	for _, ev := range eventsOf(t, db, "a-hang", "system_warning") {
		if ev.TriggerID == "branchy" {
			branchWarnings = append(branchWarnings, ev)
		}
	}
	if len(branchWarnings) != 1 {
		t.Fatalf("branchy system_warning events = %d, want 1: %+v", len(branchWarnings), branchWarnings)
	}
	assertGitTimeoutEvent(t, branchWarnings[0], "git rev-parse main")
}

func writeProject(t *testing.T, repoRoot, projectJSON string) {
	t.Helper()
	dir := filepath.Join(repoRoot, ".auto", "watch")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "project.json"), []byte(projectJSON), 0o644); err != nil {
		t.Fatal(err)
	}
}

func openStoreAt(t *testing.T, home string) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(home, ".auto", "watch", "logs.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func eventsOf(t *testing.T, db *store.Store, projectID, eventType string) []model.EventRecord {
	t.Helper()
	events, err := db.ListEvents(context.Background(), &store.EventFilter{Limit: 200, ProjectID: projectID, EventType: eventType})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	return events
}

func assertGitTimeoutEvent(t *testing.T, ev model.EventRecord, command string) {
	t.Helper()
	if got := ev.Metadata["git_command"]; got != command {
		t.Fatalf("%s git_command = %v, want %q; event %+v", ev.EventType, got, command, ev)
	}
	if got := ev.Metadata["git_timeout"]; got != "300ms" {
		t.Fatalf("%s git_timeout = %v, want 300ms", ev.EventType, got)
	}
	remediation, _ := ev.Metadata["remediation"].(string)
	if !strings.Contains(remediation, "git_timeout") {
		t.Fatalf("%s remediation = %q, want it to name git_timeout", ev.EventType, remediation)
	}
	if errText, _ := ev.Metadata["error"].(string); !strings.Contains(errText, command) || !strings.Contains(errText, "timed out") {
		t.Fatalf("%s error = %q, want it to name %q and the timeout", ev.EventType, errText, command)
	}
}
