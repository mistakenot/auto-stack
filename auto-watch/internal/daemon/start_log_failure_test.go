package daemon_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-shared/backend/backendtest"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
)

// failOnWriter fails any write containing marker, standing in for a journal
// writer that errors on one line.
type failOnWriter struct{ marker []byte }

func (w failOnWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, w.marker) {
		return 0, errors.New("journal write failed")
	}
	return len(p), nil
}

// TestDispatchSucceedsWhenStartedEventCannotBeLogged: once the Backend has
// started a run and the row records it, failing to log task_started must not be
// reported as a start failure. A caller that sees an error records an owed fire
// and the same work is dispatched a second time after the live run ends.
func TestDispatchSucceedsWhenStartedEventCannotBeLogged(t *testing.T) {
	db := newTestStore(t)
	projectPath := t.TempDir()
	clk := newClock()
	fake := &backendtest.Fake{}
	svc := daemon.New(db, backend.NewRegistry(fake), failOnWriter{marker: []byte("task started")}, clk.now, nil)

	runID, err := svc.Dispatch(context.Background(), bashReserveInput(projectPath, clk.now()), model.TaskDef{Type: "bash", Command: "sleep 1"})
	if err != nil {
		t.Fatalf("Dispatch returned an error for a run that started: %v", err)
	}
	if run := getRun(t, db, runID); run.State != model.RunRunning {
		t.Fatalf("state = %q, want running", run.State)
	}
	if fake.StartCount() != 1 {
		t.Fatalf("Start count = %d, want 1", fake.StartCount())
	}
}
