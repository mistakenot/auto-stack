package daemon

import (
	"context"

	"github.com/mistakenot/auto-watch/internal/model"
)

// SetCrashHook installs the test-only hook startWorker calls at each named
// crash point. A test stops the start dead at a point by panicking from it.
func (s *Service) SetCrashHook(hook func(point string)) {
	s.crashHook = hook
}

// StartWorkerAgain repeats startWorker for an already reserved run, as a
// daemon resuming an interrupted start would, under the dispatch lock.
func (s *Service) StartWorkerAgain(ctx context.Context, runID int64, task model.TaskDef) error {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	return s.startWorker(ctx, runID, task)
}
