package daemon_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-shared/backend/backendtest"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/testutil"
)

// TestDispatchRefusesReadonly: until readonly runs are supported, the daemon
// fails the run at start rather than launching the agent with write access.
func TestDispatchRefusesReadonly(t *testing.T) {
	db := newTestStore(t)
	projectPath := testutil.NewEnv(t).NewRepo("demo")
	now := time.Date(2026, 3, 20, 10, 0, 0, 0, time.UTC)
	fake := &backendtest.Fake{}
	svc := daemon.New(db, backend.NewRegistry(fake), nil, func() time.Time { return now }, nil)

	in := bashReserveInput(projectPath, now)
	in.TaskType = "claude"
	runID, err := svc.Dispatch(context.Background(), in, model.TaskDef{Type: "claude", Prompt: "/triage", Readonly: true})
	if err == nil || !strings.Contains(err.Error(), "not supported yet") {
		t.Fatalf("Dispatch error = %v, want a refusal saying not supported yet", err)
	}
	if fake.StartCount() != 0 {
		t.Fatalf("backend started %d runs, want 0", fake.StartCount())
	}
	run, err := db.GetRun(context.Background(), runID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if run.State != model.RunFailed || run.FailureReason != "start_failed" || !strings.Contains(run.ErrorMessage, "not supported yet") {
		t.Fatalf("run = %+v, want failed start_failed with the refusal", run)
	}
	if run.WorktreePath != "" {
		t.Fatalf("run recorded worktree %q, want none", run.WorktreePath)
	}
	if _, err := os.Stat(filepath.Join(projectPath, ".auto", "watch", "worktrees")); !os.IsNotExist(err) {
		t.Fatalf("a worktree dir was created (stat err %v)", err)
	}
}
