package daemon_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-shared/backend/backendtest"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/store"
)

// startRunningRowOn crafts a running run row whose backend column is the given
// name, so a test can put a run on a Backend the daemon's registry does not
// have. An empty runDir leaves runtime_dir empty.
func startRunningRowOn(t *testing.T, db *store.Store, in *store.ReserveRunInput, backendName, target, runDir string, deadline time.Time) int64 {
	t.Helper()
	ctx := context.Background()
	id, err := db.ReserveRun(ctx, in)
	if err != nil {
		t.Fatalf("ReserveRun: %v", err)
	}
	upd := &store.RunStartUpdate{
		SessionName:   target,
		RuntimeDir:    runDir,
		Backend:       backendName,
		BackendTarget: target,
		DeadlineAt:    deadline,
	}
	if runDir != "" {
		upd.OutputPath = filepath.Join(runDir, "output.log")
		upd.ExitPath = filepath.Join(runDir, "exit-code")
	}
	if err := db.UpdateRunStarted(ctx, id, upd); err != nil {
		t.Fatalf("UpdateRunStarted: %v", err)
	}
	return id
}

func countRunEvents(t *testing.T, db *store.Store, runID int64, eventType string) int {
	t.Helper()
	n, err := db.CountRunEventsByType(context.Background(), runID, eventType)
	if err != nil {
		t.Fatalf("count %s events: %v", eventType, err)
	}
	return n
}

// TestReapUnregisteredBackendWarnsOnceThenFailsAtDeadline: a running run whose
// Backend is not in the registry produces exactly one warning across several
// ticks before its deadline, is failed backend_unavailable (without Stop) once
// past it, and its TaskDef then dispatches again.
func TestReapUnregisteredBackendWarnsOnceThenFailsAtDeadline(t *testing.T) {
	db := newTestStore(t)
	projectPath := t.TempDir()
	clk := newClock()
	fake := &backendtest.Fake{}
	svc := daemon.New(db, backend.NewRegistry(fake), nil, clk.now, nil)
	ctx := context.Background()

	runID := startRunningRowOn(t, db, bashReserveInput(projectPath, clk.now()), "nope", "nope-session", t.TempDir(), clk.now().Add(30*time.Minute))

	for i := range 3 {
		clk.advance(time.Minute)
		if err := svc.Reap(ctx); err != nil {
			t.Fatalf("Reap #%d: %v", i, err)
		}
		if run := getRun(t, db, runID); run.State != model.RunRunning {
			t.Fatalf("reap #%d before the deadline: state = %q, want running", i, run.State)
		}
	}
	if n := countRunEvents(t, db, runID, "system_warning"); n != 1 {
		t.Fatalf("system_warning events before the deadline = %d, want exactly 1", n)
	}
	events, err := db.ListEvents(ctx, &store.EventFilter{})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var warned bool
	for i := range events {
		if events[i].EventType != "system_warning" {
			continue
		}
		cause, _ := events[i].Metadata["error"].(string)
		if !strings.Contains(cause, `"nope"`) || !strings.Contains(cause, fake.Name()) {
			t.Fatalf("warning must name the missing and the registered backends, got %q", cause)
		}
		warned = true
	}
	if !warned {
		t.Fatal("no system_warning event listed")
	}

	clk.advance(30 * time.Minute)
	if err := svc.Reap(ctx); err != nil {
		t.Fatalf("Reap past the deadline: %v", err)
	}
	run := getRun(t, db, runID)
	if run.State != model.RunFailed || run.FailureReason != "backend_unavailable" {
		t.Fatalf("past the deadline: state=%q reason=%q, want failed/backend_unavailable", run.State, run.FailureReason)
	}
	if !strings.Contains(run.ErrorMessage, "may still be live") {
		t.Fatalf("error message must say a session may still be live, got %q", run.ErrorMessage)
	}
	if fake.StopCount() != 0 {
		t.Fatalf("Stop count = %d, want 0 (no adapter to stop the run with)", fake.StopCount())
	}
	if n := countRunEvents(t, db, runID, "task_failed"); n != 1 {
		t.Fatalf("task_failed events = %d, want 1", n)
	}

	// The TaskDef is unblocked: the same resource key reserves and starts again.
	if _, err := svc.Dispatch(ctx, bashReserveInput(projectPath, clk.now()), model.TaskDef{Type: "bash", Command: "echo hi"}); err != nil {
		t.Fatalf("Dispatch after the unavailable run was failed: %v", err)
	}
	if fake.StartCount() != 1 {
		t.Fatalf("Start count = %d, want 1", fake.StartCount())
	}
}

// TestReapNoRuntimeDirPastDeadlineTimesOut: a running run with no runtime dir is
// left alone under its deadline and timed out past it. Stop is attempted only
// when a target was recorded.
func TestReapNoRuntimeDirPastDeadlineTimesOut(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		wantStops    int
	}{
		{"with target", "sess", 1},
		{"without target", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newTestStore(t)
			clk := newClock()
			fake := &backendtest.Fake{}
			svc := daemon.New(db, backend.NewRegistry(fake), nil, clk.now, nil)
			ctx := context.Background()

			runID := startRunningRowOn(t, db, bashReserveInput(t.TempDir(), clk.now()), fake.Name(), tc.target, "", clk.now().Add(30*time.Minute))

			clk.advance(29 * time.Minute)
			if err := svc.Reap(ctx); err != nil {
				t.Fatalf("Reap under the deadline: %v", err)
			}
			if run := getRun(t, db, runID); run.State != model.RunRunning {
				t.Fatalf("under the deadline: state = %q, want running", run.State)
			}

			clk.advance(2 * time.Minute)
			if err := svc.Reap(ctx); err != nil {
				t.Fatalf("Reap past the deadline: %v", err)
			}
			run := getRun(t, db, runID)
			if run.State != model.RunFailed || run.FailureReason != "timed_out" {
				t.Fatalf("past the deadline: state=%q reason=%q, want failed/timed_out", run.State, run.FailureReason)
			}
			if fake.StopCount() != tc.wantStops {
				t.Fatalf("Stop count = %d, want %d", fake.StopCount(), tc.wantStops)
			}
		})
	}
}

// TestCancelUnregisteredBackendFailsAndWarns: Cancel on a run whose Backend is
// not registered marks it failed without panicking or calling Stop, and records
// that its session was not stopped.
func TestCancelUnregisteredBackendFailsAndWarns(t *testing.T) {
	db := newTestStore(t)
	clk := newClock()
	fake := &backendtest.Fake{}
	svc := daemon.New(db, backend.NewRegistry(fake), nil, clk.now, nil)

	runID := startRunningRowOn(t, db, bashReserveInput(t.TempDir(), clk.now()), "nope", "nope-session", t.TempDir(), clk.now().Add(30*time.Minute))

	state, err := svc.Cancel(context.Background(), runID)
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if state != model.RunFailed {
		t.Fatalf("Cancel state = %q, want failed", state)
	}
	if run := getRun(t, db, runID); run.State != model.RunFailed {
		t.Fatalf("run state = %q, want failed", run.State)
	}
	if fake.StopCount() != 0 {
		t.Fatalf("Stop count = %d, want 0", fake.StopCount())
	}
	if n := countRunEvents(t, db, runID, "system_warning"); n != 1 {
		t.Fatalf("system_warning events = %d, want 1", n)
	}
}

// TestCleanForceUnregisteredBackendFailsAndWarns: clean --force still fails a
// run it has no adapter to stop, and records that its session was not stopped.
func TestCleanForceUnregisteredBackendFailsAndWarns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db := newTestStore(t)
	clk := newClock()
	fake := &backendtest.Fake{}
	svc := daemon.New(db, backend.NewRegistry(fake), nil, clk.now, nil)

	runID := startRunningRowOn(t, db, bashReserveInput(t.TempDir(), clk.now()), "nope", "nope-session", t.TempDir(), clk.now().Add(30*time.Minute))

	if err := svc.Clean(context.Background(), true); err != nil {
		t.Fatalf("Clean --force: %v", err)
	}
	if run := getRun(t, db, runID); run.State != model.RunFailed {
		t.Fatalf("run state = %q, want failed", run.State)
	}
	if fake.StopCount() != 0 {
		t.Fatalf("Stop count = %d, want 0", fake.StopCount())
	}
	if n := countRunEvents(t, db, runID, "system_warning"); n != 1 {
		t.Fatalf("system_warning events = %d, want 1", n)
	}
}
