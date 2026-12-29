package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-shared/bus"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/gitx"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/runner"
	"github.com/mistakenot/auto-watch/internal/store"
	"github.com/mistakenot/auto-watch/internal/textout"
)

var ErrDaemonAlreadyRunning = errors.New("daemon lock is already held")

// defaultRetentionDays is the hardcoded retention window for events and
// terminal runs (Decision D-1). The CLI overrides it via SetRetentionDays.
const defaultRetentionDays = 7

// defaultRunTimeout is the deadline window for a run whose TaskDef sets no
// timeout (Open Question: 2h, decided with the user). The deadline is fixed to
// started_at + timeout when the run starts. Legacy rows with a null deadline_at
// fall back to started_at + defaultRunTimeout.
const defaultRunTimeout = 2 * time.Hour

// DefaultRunTimeout and DefaultRetentionDays are the defaults the CLI documents.
const (
	DefaultRunTimeout    = defaultRunTimeout
	DefaultRetentionDays = defaultRetentionDays
)

// lostGrace is how long a run with no recorded exit and no live session is given
// before it is reaped as session_lost, so a run that just started (or a briefly
// slow backend manager) is not reaped by mistake.
const lostGrace = 2 * time.Minute

// Failure reasons stamped on a failed run's failure_reason column and carried on
// the task_failed Event and the watch.task.failed bus payload. reasonStartFailed
// is stamped by failRun (start/dispatch failures); the others by Reap.
const (
	reasonExitNonzero    = "exit_nonzero"
	reasonExitUnrecorded = "exit_unrecorded"
	reasonSessionLost    = "session_lost"
	reasonTimedOut       = "timed_out"
	reasonStartFailed    = "start_failed"
	// reasonCancelled marks a run an operator ended with `auto watch clean
	// --force`, as opposed to one that failed on its own.
	reasonCancelled = "cancelled"
	// reasonBackendUnavailable is stamped by Reap on a run that reached its
	// deadline while its Backend was not in the daemon's registry, so it could be
	// neither observed nor stopped.
	reasonBackendUnavailable = "backend_unavailable"
)

// FailureReasons is every value a failed run's failure_reason can hold, in the
// order help lists them. A failed run can also have none: one ended through the
// task.cancel RPC, or one still pending when it was given up on.
var FailureReasons = []string{
	reasonExitNonzero,
	reasonTimedOut,
	reasonStartFailed,
	reasonSessionLost,
	reasonExitUnrecorded,
	reasonBackendUnavailable,
	reasonCancelled,
}

type Service struct {
	Store    *store.Store
	Backends *backend.Registry
	Output   io.Writer
	Now      func() time.Time

	dispatchMu    sync.Mutex
	hub           *bus.Hub
	workerWG      sync.WaitGroup
	retentionDays int
	// defaultBackend is the Host-level default Backend name (the global watch
	// setting default_backend) used for a TaskDef with no backend field. Empty
	// means the registry default (tmux).
	defaultBackend string

	// quarantineAfter is the failure streak that quarantines a TaskDef (the
	// global watch setting quarantine_after_failures). The streak itself lives
	// in the store (see backoff.go), so it survives a daemon restart.
	quarantineAfter int
	// gitTimeout bounds each git command the daemon runs (the global watch
	// setting git_timeout). git runs inline in the tick under dispatchMu, so
	// an unbounded hung git would stall every Trigger on the Host.
	gitTimeout time.Duration
	// configWarningsSeen dedups repeated config_warning / validation events so the
	// same warning is logged once rather than every tick. Guarded by dispatchMu.
	configWarningsSeen map[string]bool

	// crashHook is test-only: startWorker calls it at each named crash point so
	// a test can stop the start dead there (by panicking). Never set in
	// production.
	crashHook func(point string)
	// orphansReconciled is set once the startup reconcile has completed a clean
	// pass. Guarded by dispatchMu.
	orphansReconciled bool
}

// configError marks a tickProject failure as a configuration fault (unloadable
// config or an invalid project id) rather than a system fault (git, store,
// dispatch). Tick logs the former as config_warning and the latter as
// system_warning, so an operator can tell a bad config apart from a transient
// fault instead of every failure being blamed on "invalid config".
type configError struct{ err error }

func (e *configError) Error() string { return e.err.Error() }
func (e *configError) Unwrap() error { return e.err }

type Lock struct {
	file *os.File
}

func New(db *store.Store, backends *backend.Registry, output io.Writer, now func() time.Time, hub *bus.Hub) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{
		Store:              db,
		Backends:           backends,
		Output:             output,
		Now:                now,
		hub:                hub,
		retentionDays:      defaultRetentionDays,
		quarantineAfter:    DefaultQuarantineAfter,
		gitTimeout:         gitx.DefaultTimeout,
		configWarningsSeen: map[string]bool{},
	}
}

// SetGitTimeout sets the bound on each git command the daemon runs. Zero or
// less restores gitx.DefaultTimeout.
func (s *Service) SetGitTimeout(d time.Duration) {
	if d <= 0 {
		d = gitx.DefaultTimeout
	}
	s.gitTimeout = d
}

// gitContext is the context every daemon git call runs under: each command is
// bounded by the configured git timeout.
func (s *Service) gitContext(ctx context.Context) context.Context {
	return gitx.WithTimeout(ctx, s.gitTimeout)
}

// SetDefaultBackend sets the Host-level default Backend used for a TaskDef
// with no backend field. An empty name restores the registry default (tmux).
// A name that is not registered is rejected, so a typo fails at startup rather
// than on every dispatch.
func (s *Service) SetDefaultBackend(name string) error {
	name = strings.TrimSpace(name)
	if name != "" && !s.Backends.Has(name) {
		return fmt.Errorf("unknown default backend %q; registered backends: %s", name, strings.Join(s.Backends.Names(), ", "))
	}
	s.defaultBackend = name
	return nil
}

// annotate pushes a run's display state to its Backend when the Backend can
// show one (the optional backend.Annotator; tmux cannot). It is best-effort by
// contract: the result is discarded, so a display failure never fails or
// changes a run.
func (s *Service) annotate(ctx context.Context, run *model.RunRecord, state backend.DisplayState, message string) {
	if run.BackendTarget == "" {
		return
	}
	b, ok := s.Backends.Get(run.Backend)
	if !ok {
		return
	}
	if a, ok := b.(backend.Annotator); ok {
		_ = a.Annotate(ctx, backend.Binding{Manager: run.Backend, Target: run.BackendTarget}, state, message)
	}
}

// SetRetentionDays overrides the default retention window for events and
// terminal runs. Non-positive values are ignored, keeping the default.
func (s *Service) SetRetentionDays(days int) {
	if days > 0 {
		s.retentionDays = days
	}
}

// Dispatch reserves a run for the given input and starts its worker. It is the
// shared primitive used by both the trigger tick path and the task.run RPC, so
// dedup, event logging, and worker startup behave identically. Returns
// store.ErrActiveRunExists when a duplicate active run already holds the
// resource key.
func (s *Service) Dispatch(ctx context.Context, in *store.ReserveRunInput, task model.TaskDef) (int64, error) {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()

	// A TaskDef whose definition changed since its failure streak was earned
	// starts clean: the failing thing is no longer what runs.
	if err := s.stampTaskConfig(ctx, in.ProjectID, in.TriggerID, in.TaskID, task); err != nil {
		return 0, err
	}
	runID, err := s.Store.ReserveRun(ctx, in)
	if err != nil {
		return 0, err
	}
	_ = s.logEvent(ctx, &store.EventInput{
		Timestamp: s.Now(),
		Level:     "info",
		EventType: "task_reserved",
		ProjectID: in.ProjectID,
		TriggerID: in.TriggerID,
		TaskID:    in.TaskID,
		RunID:     &runID,
		Message:   fmt.Sprintf("reserved run %d", runID),
		Metadata:  reservedMetadata(in.ResourceKey, &task),
	})
	if err := s.startWorker(ctx, runID, task); err != nil {
		run, loadErr := s.Store.GetRun(ctx, runID)
		if loadErr == nil && run.State == model.RunPending {
			_ = s.failRun(ctx, &run, "", err)
		}
		_ = s.logEvent(ctx, &store.EventInput{
			Timestamp: s.Now(),
			Level:     "error",
			EventType: "system_warning",
			ProjectID: in.ProjectID,
			TriggerID: in.TriggerID,
			TaskID:    in.TaskID,
			RunID:     &runID,
			Message:   "worker startup failed",
			Metadata:  map[string]any{"error": err.Error()},
		})
		return runID, err
	}
	return runID, nil
}

// reservedMetadata is the task_reserved Event's metadata. It is where a run's
// readonly and writable are recorded (`run get` reads them from it): every run
// has this Event, including one whose start then fails.
func reservedMetadata(resourceKey string, task *model.TaskDef) map[string]any {
	meta := map[string]any{"resource_key": resourceKey}
	if task.Readonly {
		meta["readonly"] = true
		meta["writable"] = append([]string{}, task.Writable...)
	}
	return meta
}

// Cancel transitions a run to failed, killing its session if running. It is
// idempotent: a run already in a terminal state returns its current state with
// no side effects.
func (s *Service) Cancel(ctx context.Context, runID int64) (model.RunState, error) {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()

	run, err := s.Store.GetRun(ctx, runID)
	if err != nil {
		return "", err
	}

	switch run.State {
	case model.RunCompleted, model.RunFailed:
		return run.State, nil

	case model.RunRunning:
		if b, ok := s.Backends.Get(run.Backend); !ok {
			// Nothing can stop the run: cancel still fails it (the caller asked
			// for the TaskDef to be freed) but says a session may be left behind.
			_ = s.systemWarning(ctx, &run, fmt.Sprintf("run %d cancelled without stopping its session", run.ID), s.backendUnavailable(&run))
		} else if run.BackendTarget != "" {
			_ = b.Stop(ctx, backend.Binding{Manager: run.Backend, Target: run.BackendTarget})
		}

	case model.RunPending:
		// fail without kill
	}

	s.appendAnswer(ctx, &run)

	now := s.Now()
	msg := "cancelled via task.cancel"
	updated, err := s.Store.MarkRunTerminal(ctx, run.ID, model.RunFailed, nil, now, msg)
	if err != nil {
		return "", err
	}
	if !updated {
		// Another writer finished this run between our read and the conditional
		// update; report its current state without emitting a duplicate event.
		fresh, gErr := s.Store.GetRun(ctx, run.ID)
		if gErr != nil {
			return "", gErr
		}
		return fresh.State, nil
	}
	_ = s.logEvent(ctx, &store.EventInput{
		Timestamp: now,
		Level:     "error",
		EventType: "task_failed",
		ProjectID: run.ProjectID,
		TriggerID: run.TriggerID,
		TaskID:    run.TaskID,
		RunID:     &run.ID,
		Message:   msg,
		Metadata:  map[string]any{"resource_key": run.ResourceKey},
	})
	s.emitWatchTask(ctx, bus.TypeWatchTaskFailed, &run, nil, msg, "")

	if run.WorktreePath != "" {
		_ = s.removeWorktree(ctx, &run, "cancel_cleanup")
	}

	return model.RunFailed, nil
}

// emitWatchTask broadcasts a watch.task.* data-plane event for the given run.
// These events are always-on (not gated by --ctl-events); a nil hub is a no-op.
func (s *Service) emitWatchTask(_ context.Context, typ string, run *model.RunRecord, exitCode *int, message, reason string) {
	if s.hub == nil {
		return
	}
	ev, err := bus.NewWatchTask(typ, bus.RunProvenance{
		Project:  run.ProjectID,
		Branch:   run.Branch,
		Worktree: run.WorktreePath,
	}, bus.WatchTaskData{
		TaskID:      run.TaskID,
		RunID:       run.ID,
		TriggerID:   run.TriggerID,
		SessionName: run.SessionName,
		ResourceKey: run.ResourceKey,
		Message:     message,
		ExitCode:    exitCode,
		Reason:      reason,
	})
	if err != nil {
		return
	}
	s.hub.Broadcast(ev)
}

func AcquireLock(path string) (*Lock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // lock file needs owner-only permissions
	if err != nil {
		return nil, fmt.Errorf("open daemon lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrDaemonAlreadyRunning
		}
		return nil, fmt.Errorf("acquire daemon lock: %w", err)
	}
	return &Lock{file: file}, nil
}

func IsLockHeld(path string) (bool, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // lock file needs owner-only permissions
	if err != nil {
		return false, fmt.Errorf("open daemon lock: %w", err)
	}
	defer func() { _ = file.Close() }()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return true, nil
		}
		return false, fmt.Errorf("check daemon lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
		return false, fmt.Errorf("release daemon lock probe: %w", err)
	}
	return false, nil
}

func (l *Lock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	defer func() { _ = l.file.Close() }()
	return syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
}

func (s *Service) Tick(ctx context.Context) error {
	// Startup reconcile, before anything is reaped or dispatched: a no-op once
	// one pass has completed cleanly.
	if err := s.ReconcileOrphans(ctx); err != nil {
		return err
	}
	if err := s.Reap(ctx); err != nil {
		return err
	}

	now := s.Now()
	settingsPath, err := config.ProjectsPath()
	if err != nil {
		return err
	}
	settings, err := config.LoadGlobalConfig(settingsPath)
	if err != nil {
		return err
	}
	// Operate on the usable subset (valid id, existing path, no duplicates) and
	// skip stale/malformed entries rather than failing the whole tick — a single
	// bad registry entry must not take the daemon down. Skips are surfaced by the
	// startup doctor "settings" check; we don't re-log them every tick.
	usable, _ := config.UsableGlobalConfig(settings)

	projects := append([]model.ProjectRef(nil), usable.Projects...)
	sort.Slice(projects, func(i, j int) bool { return projects[i].ID < projects[j].ID })

	for _, project := range projects {
		if err := s.tickProject(ctx, now, &project); err != nil {
			// One bad Project must not take the tick down: log it and move on so
			// every other Project still evaluates. Classify by its TRUE category
			// — config_warning only for a validation/config fault, system_warning
			// for a git/dispatch/other fault — instead of blaming every failure on
			// invalid config.
			eventType := "system_warning"
			message := "project tick failed"
			var cfgErr *configError
			if errors.As(err, &cfgErr) {
				eventType = "config_warning"
				message = "project skipped due to invalid config"
			}
			// Dedup so the same warning is logged once, not every tick (Phase 3
			// noise reduction). The event type + error text distinguish warnings.
			if s.warningSeen(eventType + ":" + project.ID + ":" + err.Error()) {
				continue
			}
			if logErr := s.logEvent(ctx, &store.EventInput{
				Timestamp: now,
				Level:     "warn",
				EventType: eventType,
				ProjectID: project.ID,
				Message:   message,
				Metadata:  map[string]any{"error": err.Error()},
			}); logErr != nil {
				return logErr
			}
		}
	}
	if err := s.Clean(ctx, false); err != nil {
		return err
	}
	return nil
}

func (s *Service) WaitWorkers() {
	s.workerWG.Wait()
}

func (s *Service) Reap(ctx context.Context) error {
	now := s.Now()
	running, err := s.Store.ListRunsByStates(ctx, model.RunRunning)
	if err != nil {
		return err
	}
	for i := range running {
		run := &running[i]
		// The deadline applies to EVERY running run, including the two kinds Status
		// cannot inspect (no runtime dir, or a Backend that is not registered):
		// skipping those before the deadline check left them running forever,
		// blocking their TaskDef. Legacy rows with a null deadline fall back to
		// started_at + the 2h default.
		deadline := run.StartedAt.Add(defaultRunTimeout)
		if run.DeadlineAt != nil {
			deadline = *run.DeadlineAt
		}
		pastDeadline := now.After(deadline)

		b, ok := s.Backends.Get(run.Backend)
		if !ok {
			// No adapter registered for this run's Backend (an older binary after a
			// rollback, a disabled adapter, a mistyped row). Its outcome cannot be
			// observed and it cannot be stopped, so warn once and let the deadline
			// end it.
			if err := s.reapUnregisteredBackend(ctx, run, pastDeadline, now); err != nil {
				return err
			}
			continue
		}
		binding := backend.Binding{Manager: run.Backend, Target: run.BackendTarget}
		// A run with no runtime dir has no exit-code file for Status to read. Under
		// the deadline it is left alone; past it, it is stopped and timed out like
		// any other run whose Status is unknowable. Stop is only attempted when a
		// target was recorded: an empty target is not a session to stop (tmux would
		// resolve it to whichever session is current).
		if strings.TrimSpace(run.RuntimeDir) == "" {
			if !pastDeadline {
				continue
			}
			var err error
			if run.BackendTarget == "" {
				err = s.finishRun(ctx, run, now, terminalUpdate{
					state:        model.RunFailed,
					reason:       reasonTimedOut,
					journalMsg:   fmt.Sprintf("run %d timed out", run.ID),
					errorMessage: "run exceeded its deadline with no runtime dir or backend target recorded",
					meta:         map[string]any{"session_name": run.SessionName},
				})
			} else {
				err = s.reapPastDeadline(ctx, run, b, binding, backend.Status{}, errors.New("run has no runtime dir"), now)
			}
			if err != nil {
				return err
			}
			continue
		}
		// Status owns the completion contract: it reads the exit-code file first
		// and only then asks the manager about liveness. An interrupted/empty
		// exit-code file reads back as StatusExited with a nil code (never an
		// error), so it can never pin a run to running or wedge the daemon in a
		// restart loop (the 33k-restart incident).
		st, statusErr := b.Status(ctx, binding, run.RuntimeDir)

		// The deadline is checked BEFORE, and independently of, Status: a wedged
		// backend that errors on Status must still be stopped at its deadline, so
		// a hung run never overlaps a fresh one for 7 days.
		// A run that already recorded its exit keeps that outcome even when it
		// is first reaped after the deadline (the tick is 60s, and the daemon
		// may have been down): the deadline bounds live or unknowable runs, it
		// must not turn finished work into a timed_out failure and backoff.
		recordedExit := statusErr == nil && st.State == backend.StatusExited
		if pastDeadline && !recordedExit {
			if err := s.reapPastDeadline(ctx, run, b, binding, st, statusErr, now); err != nil {
				return err
			}
			continue
		}

		// Under the deadline a Status error leaves the run unchanged: a hung
		// backend manager is not proof a run died. (Phase 3 broadens this
		// containment to every per-run step.)
		if statusErr != nil {
			if err := s.logEvent(ctx, &store.EventInput{
				Timestamp: now,
				Level:     "warn",
				EventType: "system_warning",
				ProjectID: run.ProjectID,
				TriggerID: run.TriggerID,
				TaskID:    run.TaskID,
				RunID:     &run.ID,
				Message:   fmt.Sprintf("run %d status check failed", run.ID),
				Metadata:  map[string]any{"error": statusErr.Error(), "resource_key": run.ResourceKey},
			}); err != nil {
				return err
			}
			continue
		}

		switch st.State {
		case backend.StatusRunning:
			continue
		case backend.StatusLost:
			// A missing run is given a short grace before being declared lost, so a
			// run that just started (or a briefly slow manager) is not reaped by
			// mistake.
			if now.Sub(run.StartedAt) < lostGrace {
				continue
			}
			s.appendAnswer(ctx, run)
			if err := s.finishRun(ctx, run, now, terminalUpdate{
				state:        model.RunFailed,
				reason:       reasonSessionLost,
				journalMsg:   fmt.Sprintf("run %d lost its session before recording an exit code", run.ID),
				errorMessage: "run session was lost before recording an exit code",
				meta:         map[string]any{"session_name": run.SessionName},
			}); err != nil {
				return err
			}
		case backend.StatusExited:
			// The run has exited; clean up its (remain-on-exit) session, as today's
			// Reap did after reading the exit-code file. Stopping an absent session
			// is not an error.
			_ = b.Stop(ctx, binding)
			s.appendAnswer(ctx, run) // before exitedUpdate reads the log
			if err := s.finishRun(ctx, run, now, exitedUpdate(run, st.ExitCode)); err != nil {
				return err
			}
		}
	}

	pending, err := s.Store.ListPendingBefore(ctx, now.Add(-PendingStartTimeout))
	if err != nil {
		return err
	}
	for i := range pending {
		run := &pending[i]
		message := "worker did not start"

		s.dispatchMu.Lock()
		fresh, reErr := s.Store.GetRun(ctx, run.ID)
		if reErr != nil || fresh.State != model.RunPending {
			s.dispatchMu.Unlock()
			continue
		}
		// A stale pending run may have got as far as a live session and a
		// worktree before its start died. End both before failing the run, or
		// the TaskDef is dispatched again beside the still-running original.
		cleaned, cleanErr := s.cleanupPendingStart(ctx, &fresh)
		if cleanErr != nil {
			s.dispatchMu.Unlock()
			return cleanErr
		}
		if !cleaned {
			// The session could not be confirmed gone: keep the run pending so
			// nothing overlaps it, and try again next tick.
			s.dispatchMu.Unlock()
			continue
		}
		updated, err := s.markTerminal(ctx, &fresh, model.RunFailed, nil, now, message, "")
		if err != nil {
			s.dispatchMu.Unlock()
			return err
		}
		if !updated {
			// Another writer finished it between our re-read and the update.
			s.dispatchMu.Unlock()
			continue
		}
		// Abandoned pending runs are failures too: markTerminal extended the
		// backoff streak in the same transaction. With no reason they are not
		// failures of the task itself, so they never count toward quarantine.
		logErr := s.logEvent(ctx, &store.EventInput{
			Timestamp: now,
			Level:     "error",
			EventType: "task_failed",
			ProjectID: run.ProjectID,
			TriggerID: run.TriggerID,
			TaskID:    run.TaskID,
			RunID:     &run.ID,
			Message:   message,
			Metadata:  map[string]any{"resource_key": run.ResourceKey},
		})
		s.emitWatchTask(ctx, bus.TypeWatchTaskFailed, &fresh, nil, message, "")
		s.dispatchMu.Unlock()
		if logErr != nil {
			return logErr
		}
	}
	return nil
}

// cleanupPendingStart ends whatever a pending run's interrupted start left
// behind: the session started under the run's name (found with Backend.Find, so
// it works even when the Binding was never saved) and the worktree the row
// names. Only a session tagged with this daemon's own instance is stopped: run
// names repeat across stores, so a same-named session of another daemon, or an
// untagged one from an older build, is left alone. It reports false when the session could not be confirmed gone (Find or
// Stop failed); the caller then leaves the run pending. A worktree that cannot
// be removed does not hold the run back: it is warned about and left to the
// TTL sweep. The returned error is a store failure only. Callers hold
// dispatchMu.
func (s *Service) cleanupPendingStart(ctx context.Context, run *model.RunRecord) (bool, error) {
	// The name is deterministic, so a row whose start died before the intent was
	// written (or one from before intent was recorded) is still looked up.
	name := run.SessionName
	if name == "" {
		name = runner.ScheduledRunName(run.ID, run.TaskID)
	}
	backendName := run.Backend
	if backendName == "" {
		backendName = s.defaultBackend
	}
	if b, ok := s.Backends.Get(backendName); !ok {
		// Nothing can look for or stop a session on this Backend: fail the run
		// anyway, but say a session may be left behind.
		if err := s.systemWarning(ctx, run, fmt.Sprintf("pending run %d failed without checking for its session", run.ID), s.backendUnavailable(run)); err != nil {
			return false, err
		}
	} else {
		owner, err := s.sessionOwner(run.ProjectID)
		var binding backend.Binding
		found := false
		if err == nil {
			binding, found, err = findOwnSession(ctx, b, name, owner)
		}
		if err == nil && found {
			err = b.Stop(ctx, binding)
		}
		if err != nil {
			// Warn once per run and error, not every tick. dispatchMu is held, so
			// the map is read directly (warningSeen would take the lock again).
			key := fmt.Sprintf("pending-stop:%d:%s", run.ID, err.Error())
			if s.configWarningsSeen[key] {
				return false, nil
			}
			s.configWarningsSeen[key] = true
			return false, s.systemWarning(ctx, run, fmt.Sprintf("pending run %d kept: its session could not be confirmed stopped", run.ID), err)
		}
		if found {
			if err := s.logEvent(ctx, &store.EventInput{
				Timestamp: s.Now(),
				Level:     "warn",
				EventType: "pending_session_stopped",
				ProjectID: run.ProjectID,
				TriggerID: run.TriggerID,
				TaskID:    run.TaskID,
				RunID:     &run.ID,
				Message:   fmt.Sprintf("stopped the session of pending run %d, whose start never completed", run.ID),
				Metadata:  map[string]any{"backend": binding.Manager, "target": binding.Target, "session_name": name},
			}); err != nil {
				return false, err
			}
		}
	}

	if wt := strings.TrimSpace(run.WorktreePath); wt != "" {
		var err error
		if _, statErr := os.Stat(wt); os.IsNotExist(statErr) {
			// The start died between recording the intent and creating it.
			err = s.Store.ClearRunWorktreePath(ctx, run.ID)
			run.WorktreePath = ""
		} else {
			err = s.removeWorktree(ctx, run, "pending_start_cleanup")
		}
		if err != nil {
			if logErr := s.systemWarning(ctx, run, fmt.Sprintf("pending run %d worktree removal failed", run.ID), err); logErr != nil {
				return false, logErr
			}
		}
	}
	return true, nil
}

// sessionOwner is the StartSpec.Owner a run of projectID is started with, and
// so the owner this daemon lists by: the Project id scoped to this store's
// instance id ("<project>@<instance>"). The daemon lock is per store, so two
// daemons with different stores can know the same Project and share one
// manager; the instance keeps each to its own sessions. A session tagged by an
// older build (bare Project id) matches no instance and is left alone.
func (s *Service) sessionOwner(projectID string) (string, error) {
	instance, err := s.Store.InstanceID()
	if err != nil {
		return "", fmt.Errorf("resolve watch instance id: %w", err)
	}
	return projectID + "@" + instance, nil
}

// findOwnSession is Backend.Find restricted to this daemon's sessions: the
// session named name counts only if the manager also lists it under owner. Run
// names repeat across stores (run ids restart at 1), so a bare Find could hand
// back another daemon's session.
func findOwnSession(ctx context.Context, b backend.Backend, name, owner string) (backend.Binding, bool, error) {
	binding, found, err := b.Find(ctx, name)
	if err != nil || !found {
		return backend.Binding{}, false, err
	}
	held, err := b.List(ctx, owner)
	if err != nil {
		return backend.Binding{}, false, err
	}
	if slices.Contains(held, binding) {
		return binding, true, nil
	}
	return backend.Binding{}, false, nil
}

// ReconcileOrphans ends every session this daemon started (tagged with its own
// store's instance id, see sessionOwner) for a known Project that no active run
// row points at, and logs each as orphan_session_stopped. A session of another
// daemon instance, or one with no instance in its tag, is never touched. It is
// the startup reconcile: Tick runs it until one pass completes cleanly, so a
// session left by a previous daemon life (a crash mid-start, a failed store
// write) does not run on unseen.
//
// A session is claimed by a running run through its recorded Binding, and by
// every active run through Backend.Find on its name, so a pending run's session is
// left to Reap's pending branch. Projects are the registered ones plus every
// Project a stored run names. It holds dispatchMu, so no start is in flight
// while it looks. A Backend that cannot be listed, or a session that cannot be
// stopped, is warned about and makes the pass incomplete; only a store failure
// is returned.
func (s *Service) ReconcileOrphans(ctx context.Context) error {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	if s.orphansReconciled {
		return nil
	}
	now := s.Now()
	// An incomplete pass is retried every tick, so each distinct warning is
	// logged once, not once per tick. dispatchMu is held: the map is used
	// directly (warningSeen would take the lock again).
	warn := func(projectID, message string, meta map[string]any) error {
		key := fmt.Sprintf("reconcile:%s:%s:%v:%v:%v", projectID, message, meta["backend"], meta["target"], meta["error"])
		if s.configWarningsSeen[key] {
			return nil
		}
		s.configWarningsSeen[key] = true
		return s.logEvent(ctx, &store.EventInput{
			Timestamp: now, Level: "warn", EventType: "system_warning", ProjectID: projectID, Message: message, Metadata: meta,
		})
	}
	if _, err := s.sessionOwner(""); err != nil {
		// Without an instance id nothing can be told apart from another
		// daemon's sessions, so nothing is listed or stopped.
		return warn("", "orphan reconcile skipped: no instance id", map[string]any{"error": err.Error()})
	}

	runs, err := s.Store.ListRunsFiltered(ctx, nil)
	if err != nil {
		return err
	}
	projects := KnownProjects(runs)
	projectIDs := make([]string, 0, len(projects))
	for id := range projects {
		projectIDs = append(projectIDs, id)
	}
	owner := func(projectID string) string {
		tag, _ := s.sessionOwner(projectID)
		return tag
	}
	orphans, failures := FindOrphanSessions(ctx, s.Backends, s.defaultBackend, runs, projectIDs, owner)
	clean := true
	for _, failure := range failures {
		if failure.Op == "find" {
			// Unknown whether this active run holds a session: stop nothing
			// this pass rather than risk ending it; the next tick retries.
			return warn(failure.ProjectID, "orphan reconcile could not look up an active run's session", map[string]any{"backend": failure.Backend, "run_id": failure.RunID, "error": failure.Err.Error()})
		}
		clean = false
		if logErr := warn(failure.ProjectID, "orphan reconcile could not list a backend's sessions", map[string]any{"backend": failure.Backend, "error": failure.Err.Error()}); logErr != nil {
			return logErr
		}
	}
	for _, orphan := range orphans {
		binding := orphan.Binding
		b, _ := s.Backends.Get(orphan.Backend)
		meta := map[string]any{"backend": binding.Manager, "target": binding.Target}
		if err := b.Stop(ctx, binding); err != nil {
			clean = false
			meta["error"] = err.Error()
			if logErr := warn(orphan.ProjectID, "orphan session could not be stopped", meta); logErr != nil {
				return logErr
			}
			continue
		}
		if logErr := s.logEvent(ctx, &store.EventInput{
			Timestamp: now, Level: "warn", EventType: "orphan_session_stopped", ProjectID: orphan.ProjectID,
			Message: fmt.Sprintf("stopped orphan session %s: no active run points at it", binding.Target), Metadata: meta,
		}); logErr != nil {
			return logErr
		}
	}
	s.orphansReconciled = clean
	return nil
}

// appendAnswer copies a claude run's final answer from its message stream to its
// output log. Call it once the run's session has ended; calling it again changes
// nothing. A failure is only warned about: the run's outcome does not depend on
// it, and the answer is still in the stream file.
func (s *Service) appendAnswer(ctx context.Context, run *model.RunRecord) {
	if run.TaskType != "claude" || run.RuntimeDir == "" || run.OutputPath == "" {
		return
	}
	if err := runner.AppendAnswer(run.RuntimeDir, run.OutputPath); err != nil {
		_ = s.systemWarning(ctx, run, fmt.Sprintf("run %d: its final answer is missing from output.log; read it in %s", run.ID, filepath.Join(run.RuntimeDir, runner.StreamFile)), err)
	}
}

// terminalUpdate carries everything finishRun needs to move a running run to a
// terminal state: the target state, the (optional) exit code and failure reason,
// the Event message and the stored error_message, plus any extra Event metadata.
type terminalUpdate struct {
	state        model.RunState
	exitCode     *int
	reason       string
	journalMsg   string
	errorMessage string
	meta         map[string]any
}

// exitedUpdate builds the terminalUpdate for a run the backend reports exited,
// preserving today's completed/failed/interrupted semantics and stamping the
// exit_nonzero / exit_unrecorded reasons.
func exitedUpdate(run *model.RunRecord, codePtr *int) terminalUpdate {
	// Store exit_code in the Event metadata as a plain int (or nil), never the
	// *int itself, so a journal line reads `exit_code=3` or `exit_code=null`
	// rather than a 0x… pointer address.
	var exitMeta any
	if codePtr != nil {
		exitMeta = *codePtr
	}
	u := terminalUpdate{
		state:    model.RunCompleted,
		exitCode: codePtr,
		meta: map[string]any{
			"exit_code":    exitMeta,
			"session_name": run.SessionName,
			"interrupted":  codePtr == nil,
		},
	}
	switch {
	case codePtr == nil:
		// No code was recorded, so report none rather than inventing one.
		u.state = model.RunFailed
		u.reason = reasonExitUnrecorded
		u.journalMsg = fmt.Sprintf("run %d was interrupted before recording an exit code", run.ID)
		u.errorMessage = tailOutput(run.OutputPath, OutputTailMaxBytes)
		if u.errorMessage == "" {
			u.errorMessage = "run interrupted before recording an exit code"
		}
	case *codePtr != 0:
		u.state = model.RunFailed
		u.reason = reasonExitNonzero
		u.journalMsg = fmt.Sprintf("run %d finished with exit code %d", run.ID, *codePtr)
		u.errorMessage = tailOutput(run.OutputPath, OutputTailMaxBytes)
		if u.errorMessage == "" {
			u.errorMessage = fmt.Sprintf("run exited with code %d", *codePtr)
		}
	default:
		u.journalMsg = fmt.Sprintf("run %d finished with exit code %d", run.ID, *codePtr)
	}
	return u
}

// finishRun transitions a running run to its terminal state under dispatchMu,
// re-reading the run first so a run another writer already finished is left
// alone (the once-only guard; phase 3 folds this into a conditional
// MarkRunTerminal). It stamps failure_reason for failures, maintains failure
// backoff, logs the task_completed/task_failed Event and emits the matching
// watch.task.* bus event carrying the reason.
func (s *Service) finishRun(ctx context.Context, run *model.RunRecord, now time.Time, u terminalUpdate) error {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()

	fresh, reErr := s.Store.GetRun(ctx, run.ID)
	if reErr != nil {
		return reErr
	}

	// The conditional UPDATE (state IN ('pending','running')) is the single
	// once-only dedup mechanism: a run another writer already finished reports
	// updated=false, so we mark nothing and emit nothing. fresh is re-read only
	// for the bus event's provenance.
	// The same transaction maintains failure backoff: a failed run extends the
	// TaskDef's streak (and may quarantine it); a successful run clears it.
	updated, err := s.markTerminal(ctx, &fresh, u.state, u.exitCode, now, u.errorMessage, u.reason)
	if err != nil {
		return err
	}
	if !updated {
		return nil
	}

	eventType := "task_completed"
	level := "info"
	watchType := bus.TypeWatchTaskCompleted
	if u.state == model.RunFailed {
		eventType = "task_failed"
		level = "error"
		watchType = bus.TypeWatchTaskFailed
	}
	meta := u.meta
	if meta == nil {
		meta = map[string]any{}
	}
	meta["resource_key"] = run.ResourceKey
	if u.reason != "" {
		meta["reason"] = u.reason
	}
	logErr := s.logEvent(ctx, &store.EventInput{
		Timestamp: now,
		Level:     level,
		EventType: eventType,
		ProjectID: run.ProjectID,
		TriggerID: run.TriggerID,
		TaskID:    run.TaskID,
		RunID:     &run.ID,
		Message:   u.journalMsg,
		Metadata:  meta,
	})
	s.emitWatchTask(ctx, watchType, &fresh, u.exitCode, u.journalMsg, u.reason)
	display := backend.DisplayDone
	if u.state == model.RunFailed {
		display = backend.DisplayFailed
	}
	s.annotate(ctx, &fresh, display, u.journalMsg)
	return logErr
}

// reapPastDeadline enforces a run's deadline independently of Status. It always
// attempts Stop. If Stop is confirmed, or Status already reports the run
// lost/exited, the run is failed timed_out exactly once. Otherwise the run is
// kept running (so dedup stays in force and no overlapping run can start), a
// task_stop_failed warning is recorded once per run, and Stop is retried on the
// next tick.
func (s *Service) reapPastDeadline(ctx context.Context, run *model.RunRecord, b backend.Backend, binding backend.Binding, st backend.Status, statusErr error, now time.Time) error {
	stopErr := b.Stop(ctx, binding)
	statusTerminal := statusErr == nil && (st.State == backend.StatusLost || st.State == backend.StatusExited)
	if stopErr == nil || statusTerminal {
		s.appendAnswer(ctx, run) // a run can give its answer and then hang
		return s.finishRun(ctx, run, now, terminalUpdate{
			state:        model.RunFailed,
			reason:       reasonTimedOut,
			journalMsg:   fmt.Sprintf("run %d timed out", run.ID),
			errorMessage: "run exceeded its deadline and was stopped",
			meta:         map[string]any{"session_name": run.SessionName},
		})
	}

	// Stop could not be confirmed and the run is not known terminal: keep it
	// running and surface the wedge once per run.
	seen, err := s.Store.CountRunEventsByType(ctx, run.ID, "task_stop_failed")
	if err != nil {
		return err
	}
	if seen == 0 {
		return s.logEvent(ctx, &store.EventInput{
			Timestamp: now,
			Level:     "warn",
			EventType: "task_stop_failed",
			ProjectID: run.ProjectID,
			TriggerID: run.TriggerID,
			TaskID:    run.TaskID,
			RunID:     &run.ID,
			Message:   fmt.Sprintf("run %d past deadline but backend stop is unconfirmed", run.ID),
			Metadata:  map[string]any{"error": stopErr.Error(), "resource_key": run.ResourceKey},
		})
	}
	return nil
}

// backendUnavailable describes a run whose Backend is not in the registry,
// naming the missing Backend and the registered ones.
func (s *Service) backendUnavailable(run *model.RunRecord) error {
	name := run.Backend
	if name == "" {
		name = backend.DefaultBackendName
	}
	return fmt.Errorf("backend %q is not registered in this daemon (registered: %s); a session may still be live under that manager",
		name, strings.Join(s.Backends.Names(), ", "))
}

// reapUnregisteredBackend handles a running run whose Backend is not registered.
// Under the deadline it logs one system_warning per run (deduplicated for the
// daemon's lifetime, not every tick). Past the deadline it fails the run
// backend_unavailable WITHOUT calling Stop — there is no adapter to call — so
// the TaskDef can dispatch again; the message says a session may still be live.
func (s *Service) reapUnregisteredBackend(ctx context.Context, run *model.RunRecord, pastDeadline bool, now time.Time) error {
	cause := s.backendUnavailable(run)
	if pastDeadline {
		return s.finishRun(ctx, run, now, terminalUpdate{
			state:        model.RunFailed,
			reason:       reasonBackendUnavailable,
			journalMsg:   fmt.Sprintf("run %d reached its deadline on an unavailable backend and was not stopped", run.ID),
			errorMessage: "run reached its deadline and could not be observed or stopped: " + cause.Error(),
			meta: map[string]any{
				"session_name":        run.SessionName,
				"backend":             run.Backend,
				"backend_target":      run.BackendTarget,
				"registered_backends": s.Backends.Names(),
			},
		})
	}
	if s.warningSeen(fmt.Sprintf("backend_unavailable:%d", run.ID)) {
		return nil
	}
	return s.systemWarning(ctx, run, fmt.Sprintf("run %d cannot be observed until its deadline", run.ID), cause)
}

func (s *Service) Clean(ctx context.Context, force bool) error {
	now := s.Now()
	if force {
		activeRuns, err := s.Store.ListRunsByStates(ctx, model.RunPending, model.RunRunning)
		if err != nil {
			return err
		}
		for i := range activeRuns {
			run := &activeRuns[i]
			if b, ok := s.Backends.Get(run.Backend); !ok {
				// No adapter to stop a started run with: still fail it (that is what
				// --force asks for) but say a session may be left behind.
				if run.State == model.RunRunning {
					if logErr := s.systemWarning(ctx, run, fmt.Sprintf("run %d cleaned without stopping its session", run.ID), s.backendUnavailable(run)); logErr != nil {
						return logErr
					}
				}
			} else if run.BackendTarget != "" {
				if err := b.Stop(ctx, backend.Binding{Manager: run.Backend, Target: run.BackendTarget}); err != nil {
					// Contain a Stop failure: one wedged run must not abort the
					// whole clean. Warn, leave it active (retried next clean), move on.
					if logErr := s.systemWarning(ctx, run, fmt.Sprintf("run %d backend stop failed during clean --force", run.ID), err); logErr != nil {
						return logErr
					}
					continue
				}
			}
			s.appendAnswer(ctx, run)
			message := "killed by auto watch clean --force"
			updated, err := s.Store.MarkRunFailedWithReason(ctx, run.ID, nil, now, message, reasonCancelled)
			if err != nil {
				return err
			}
			if !updated {
				continue
			}
			if err := s.logEvent(ctx, &store.EventInput{
				Timestamp: now,
				Level:     "warn",
				EventType: "task_failed",
				ProjectID: run.ProjectID,
				TriggerID: run.TriggerID,
				TaskID:    run.TaskID,
				RunID:     &run.ID,
				Message:   message,
				Metadata:  map[string]any{"resource_key": run.ResourceKey, "reason": reasonCancelled},
			}); err != nil {
				return err
			}
			if err := s.removeWorktree(ctx, run, "manual_clean_force"); err != nil {
				if logErr := s.systemWarning(ctx, run, fmt.Sprintf("run %d worktree removal failed during clean --force", run.ID), err); logErr != nil {
					return logErr
				}
				continue
			}
		}
	}

	terminalRuns, err := s.Store.ListTerminalRunsOlderThan(ctx, now.Add(-WorktreeTTL))
	if err != nil {
		return err
	}
	for i := range terminalRuns {
		run := &terminalRuns[i]
		if err := s.removeWorktree(ctx, run, "ttl_cleanup"); err != nil {
			// Contain a worktree-removal failure: warn naming the run and move on
			// so one un-removable worktree can't take the tick down.
			if logErr := s.systemWarning(ctx, run, fmt.Sprintf("run %d worktree removal failed during ttl cleanup", run.ID), err); logErr != nil {
				return logErr
			}
			continue
		}
	}

	// Retention pruning: delete terminal runs (and their on-disk directories)
	// and events older than the retention window. Remove directories first, then
	// delete only the rows whose directory removal succeeded — a failed removal
	// is skipped and retried next tick, never orphaning the cleanup target.
	cutoff := now.Add(-time.Duration(s.retentionDays) * 24 * time.Hour)
	expired, err := s.Store.ListTerminalRunsOlderThan(ctx, cutoff)
	if err != nil {
		return err
	}
	runsDir, err := config.RunsDir()
	if err != nil {
		return err
	}
	cleanedIDs := make([]int64, 0, len(expired))
	for i := range expired {
		run := &expired[i]
		// A kept dirty worktree outlives retention: while its worktree is still on
		// disk, keep the row so the worktree_path link survives and the worktree is
		// never orphaned from its run (the dirty-worktree guard in removeWorktree
		// left both in place).
		if wt := strings.TrimSpace(run.WorktreePath); wt != "" {
			if _, statErr := os.Stat(wt); statErr == nil {
				continue
			}
		}
		// A run that failed before UpdateRunStarted persisted RuntimeDir has an
		// empty path even though startWorker may have created the deterministic
		// runs/<id> directory. Fall back to that path so os.RemoveAll("") doesn't
		// silently "succeed" and orphan the directory past retention forever.
		dir := strings.TrimSpace(run.RuntimeDir)
		if dir == "" {
			dir = filepath.Join(runsDir, strconv.FormatInt(run.ID, 10))
		}
		if err := os.RemoveAll(dir); err != nil {
			// Leave the row in place so the directory is retried next tick.
			continue
		}
		cleanedIDs = append(cleanedIDs, run.ID)
	}
	if _, err := s.Store.DeleteRuns(ctx, cleanedIDs); err != nil {
		return err
	}
	if _, err := s.Store.PruneEventsOlderThan(ctx, cutoff); err != nil {
		return err
	}

	// Reconcile orphan run dirs: a numeric runs/<id> directory with no matching
	// row and an mtime older than 24h is leftover from a run whose row is gone
	// (e.g. a crash, or a pre-fix restart loop). A fresh orphan is left alone so a
	// run still being set up is never swept out from under itself.
	if err := s.sweepOrphanRunDirs(ctx, now, runsDir); err != nil {
		return err
	}

	// Checkpoint the WAL after pruning so the checkpoint also covers the deletes,
	// bounding WAL growth.
	if err := s.Store.WALCheckpoint(ctx); err != nil {
		return err
	}
	return nil
}

// sweepOrphanRunDirs removes numeric run directories under runsDir that have no
// matching run row and whose mtime is older than 24h, recording a
// run_dir_orphan_removed Event for each. A directory younger than 24h, or one
// that still has a row, is left in place. A per-directory removal or log failure
// is contained (skip and continue); only a store failure aborts.
func (s *Service) sweepOrphanRunDirs(ctx context.Context, now time.Time, runsDir string) error {
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	cutoff := now.Add(-24 * time.Hour)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id, perr := strconv.ParseInt(entry.Name(), 10, 64)
		if perr != nil {
			continue // not a numeric run dir
		}
		exists, err := s.Store.RunExists(ctx, id)
		if err != nil {
			return err
		}
		if exists {
			continue // a known run owns this dir
		}
		info, ierr := entry.Info()
		if ierr != nil {
			continue
		}
		if !info.ModTime().Before(cutoff) {
			continue // fresh orphan: a run may still be setting it up
		}
		dir := filepath.Join(runsDir, entry.Name())
		if err := os.RemoveAll(dir); err != nil {
			continue // retry next tick
		}
		if err := s.logEvent(ctx, &store.EventInput{
			Timestamp: now,
			Level:     "info",
			EventType: "run_dir_orphan_removed",
			RunID:     &id,
			Message:   fmt.Sprintf("removed orphan run dir %s (no matching run row)", entry.Name()),
			Metadata: map[string]any{
				"run_dir": dir,
				"run_id":  id,
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) tickProject(ctx context.Context, now time.Time, project *model.ProjectRef) error {
	projectCfg, err := config.LoadProjectConfig(project.Path)
	if err != nil {
		return &configError{err}
	}
	projectID := projectCfg.ID
	if projectID == "" {
		projectID = project.ID
	}
	validTasks := map[string]model.TaskDef{}
	taskIDs := make([]string, 0, len(projectCfg.Tasks))
	for id := range projectCfg.Tasks {
		taskIDs = append(taskIDs, id)
	}
	sort.Strings(taskIDs)
	for _, taskID := range taskIDs {
		task := projectCfg.Tasks[taskID]
		if errs := config.ValidateTaskEntry(project.Path, taskID, task, s.Backends.Names()); len(errs) > 0 {
			if err := s.logValidationErrors(ctx, now, projectID, "", "", "config_warning", errs); err != nil {
				return err
			}
			continue
		}
		validTasks[taskID] = task
	}
	if errs := config.ValidateProjectConfig(project.Path, model.ProjectConfig{ID: projectID, Tasks: validTasks, Triggers: map[string]model.TriggerDef{}}, s.Backends.Names()); len(errs) > 0 {
		return &configError{fmt.Errorf("project id is invalid: %s", errs[0].Message)}
	}

	triggerIDs := make([]string, 0, len(projectCfg.Triggers))
	for id := range projectCfg.Triggers {
		triggerIDs = append(triggerIDs, id)
	}
	sort.Strings(triggerIDs)
	taskSet := map[string]struct{}{}
	for id := range validTasks {
		taskSet[id] = struct{}{}
	}

	// Drain owed fires before evaluating this Project's Triggers, so a fire that
	// could not be dispatched on an earlier tick is redelivered exactly once as
	// soon as it is unblocked.
	if err := s.drainOwedFires(ctx, now, projectID, project.Path, projectCfg.Triggers, validTasks); err != nil {
		return err
	}

	for _, triggerID := range triggerIDs {
		trigger := projectCfg.Triggers[triggerID]
		if errs := config.ValidateTriggerEntry(triggerID, &trigger, taskSet); len(errs) > 0 {
			if err := s.logValidationErrors(ctx, now, projectID, triggerID, "", "trigger_invalid", errs); err != nil {
				return err
			}
			continue
		}
		switch trigger.Type {
		case "cron":
			if err := s.evaluateTrigger(ctx, now, projectID, project.Path, triggerID, &trigger, validTasks); err != nil {
				return err
			}
		case "file_created":
			if err := s.evaluateFileCreatedTrigger(ctx, now, projectID, project.Path, triggerID, &trigger, validTasks); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) evaluateTrigger(ctx context.Context, now time.Time, projectID, projectPath, triggerID string, trigger *model.TriggerDef, tasks map[string]model.TaskDef) error {
	tickMinuteLocal := now.In(time.Local).Truncate(time.Minute)
	tickMinute := tickMinuteLocal.UTC()
	state, err := s.Store.GetTriggerState(ctx, projectID, triggerID)
	if err != nil {
		return err
	}
	schedule, err := config.ParseCron(trigger.When)
	if err != nil {
		return err
	}
	// Level-based: the Trigger is due when its next due minute after the stored
	// last_due_minute is at or before this tick, so a tick that lands late (a
	// slow dispatch, a restart, a suspended Host) still fires it, once.
	var lastDueLocal time.Time
	if !state.LastDueMinute.IsZero() {
		lastDueLocal = state.LastDueMinute.In(time.Local)
	}
	eval := evaluateCron(schedule, lastDueLocal, tickMinuteLocal)
	if eval.Baseline {
		// First evaluation, not on a due minute: record where evaluation began so
		// later ticks can catch up, and fire nothing for the past.
		return s.Store.UpsertTriggerState(ctx, &model.TriggerStateRecord{
			ProjectID:     projectID,
			TriggerID:     triggerID,
			LastDueMinute: tickMinute,
			LastBranchSHA: state.LastBranchSHA,
			UpdatedAt:     now,
		})
	}
	if !eval.Due {
		// Not due — no event (Phase 3 noise reduction).
		return nil
	}
	// The cursor to store as last_due_minute: the latest due minute at or before
	// this tick.
	dueCursor := eval.Cursor.UTC()

	currentSHA := ""
	if trigger.OnlyIfBranchChanged != "" {
		currentSHA, err = gitx.BranchHeadSHA(s.gitContext(ctx), projectPath, trigger.OnlyIfBranchChanged)
		if err != nil {
			// A git failure resolving the branch (e.g. the branch no longer
			// exists) must neither fire the Trigger nor abort the Project's other
			// Triggers: record a system_warning naming the branch and the git
			// error, and skip this Trigger this tick. Only a store failure from
			// logging it propagates.
			if logErr := s.logEvent(ctx, &store.EventInput{
				Timestamp: now,
				Level:     "warn",
				EventType: "system_warning",
				ProjectID: projectID,
				TriggerID: triggerID,
				Message:   fmt.Sprintf("trigger %s: resolving branch %q failed; not firing", triggerID, trigger.OnlyIfBranchChanged),
				Metadata:  withGitTimeout(map[string]any{"error": err.Error(), "branch": trigger.OnlyIfBranchChanged}, err),
			}); logErr != nil {
				return logErr
			}
			// Advance the due cursor (keeping last_branch_sha) so the Trigger is
			// retried at its next due minute, as before, not on every tick.
			return s.Store.UpsertTriggerState(ctx, &model.TriggerStateRecord{
				ProjectID:     projectID,
				TriggerID:     triggerID,
				LastDueMinute: dueCursor,
				LastBranchSHA: state.LastBranchSHA,
				UpdatedAt:     now,
			})
		}
		if state.LastBranchSHA != "" && state.LastBranchSHA == currentSHA {
			if err := s.Store.UpsertTriggerState(ctx, &model.TriggerStateRecord{
				ProjectID:     projectID,
				TriggerID:     triggerID,
				LastDueMinute: dueCursor,
				LastBranchSHA: currentSHA,
				UpdatedAt:     now,
			}); err != nil {
				return err
			}
			// Branch unchanged — no event (Phase 3 noise reduction).
			return nil
		}
	}

	// A branch-changed cron advances its last_branch_sha cursor below whether or
	// not every TaskDef dispatched, so a skipped TaskDef's fire would be lost: for
	// that Trigger we record an owed fire for any TaskDef that is deduped, backed
	// off, or whose Start fails. A plain cron advances no such cursor, so it
	// records none: a TaskDef it could not start waits for the next due minute.
	branchFilter := trigger.OnlyIfBranchChanged != ""

	if eval.CatchUp {
		if err := s.logCronCatchUp(ctx, now, projectID, triggerID, trigger.When, &eval); err != nil {
			return err
		}
	}

	taskIDs := append([]string(nil), trigger.Tasks...)
	sort.Strings(taskIDs)
	for _, taskID := range taskIDs {
		task := tasks[taskID]
		blocked, err := s.gateDispatch(ctx, now, projectID, triggerID, taskID, task)
		if err != nil {
			return err
		}
		if blocked != "" {
			if branchFilter {
				if err := s.Store.UpsertOwedFire(ctx, projectID, triggerID, taskID, blocked, now); err != nil {
					return err
				}
			}
			continue
		}
		runID, err := s.Dispatch(ctx, &store.ReserveRunInput{
			ProjectID:   projectID,
			ProjectPath: projectPath,
			TriggerID:   triggerID,
			TriggerType: trigger.Type,
			TaskID:      taskID,
			TaskType:    task.Type,
			ResourceKey: "cron:" + triggerID,
			StartedAt:   now,
		}, task)
		if err != nil {
			if errors.Is(err, store.ErrActiveRunExists) {
				if logErr := s.logEvent(ctx, &store.EventInput{
					Timestamp: now,
					Level:     "info",
					EventType: "task_skipped_dedup",
					ProjectID: projectID,
					TriggerID: triggerID,
					TaskID:    taskID,
					Message:   "skipped duplicate active run",
					Metadata: map[string]any{
						"resource_key": "cron:" + triggerID,
						"cron":         trigger.When,
					},
				}); logErr != nil {
					return logErr
				}
				if branchFilter {
					if err := s.Store.UpsertOwedFire(ctx, projectID, triggerID, taskID, "dedup", now); err != nil {
						return err
					}
				}
				continue
			}
			if branchFilter {
				// A confirmed Start failure already marked the run failed and backed
				// the task off (failRun); record an owed fire and continue so the
				// cursor upsert below still advances and the other TaskDefs still run.
				if oErr := s.Store.UpsertOwedFire(ctx, projectID, triggerID, taskID, "start_failed", now); oErr != nil {
					return oErr
				}
				continue
			}
			if runID != 0 {
				// The run was reserved and its start failed: failRun has recorded
				// that and backed the TaskDef off. It must not cost the Trigger's
				// other TaskDefs, or the Project's later Triggers, their fire.
				continue
			}
			// No run could be reserved, so the store is failing. The due minute is
			// consumed all the same: store the cursor so the next tick does not
			// fire the TaskDefs already started a second time as a catch-up.
			return errors.Join(err, s.Store.UpsertTriggerState(ctx, &model.TriggerStateRecord{
				ProjectID:     projectID,
				TriggerID:     triggerID,
				LastDueMinute: dueCursor,
				LastBranchSHA: currentSHA,
				UpdatedAt:     now,
			}))
		}
	}

	// Trigger processing produces no event (Phase 3 noise reduction); dispatch,
	// dedup-skip, and backoff outcomes are observable via task_* events.
	return s.Store.UpsertTriggerState(ctx, &model.TriggerStateRecord{
		ProjectID:     projectID,
		TriggerID:     triggerID,
		LastDueMinute: dueCursor,
		LastBranchSHA: currentSHA,
		UpdatedAt:     now,
	})
}

// logCronCatchUp records that a cron Trigger is firing late, and how many due
// minutes it collapses into this one fire.
func (s *Service) logCronCatchUp(ctx context.Context, now time.Time, projectID, triggerID, when string, eval *cronEvaluation) error {
	level := "info"
	message := fmt.Sprintf("trigger %s: catching up a missed due minute; firing once, skipping %d more", triggerID, eval.Skipped)
	if eval.Stale {
		level = "warn"
		message = fmt.Sprintf("trigger %s: stale catch-up, due more than %s ago; firing once, skipping at least %d more", triggerID, cronCatchUpLookback, eval.Skipped)
	}
	return s.logEvent(ctx, &store.EventInput{
		Timestamp: now,
		Level:     level,
		EventType: "trigger_catch_up",
		ProjectID: projectID,
		TriggerID: triggerID,
		Message:   message,
		Metadata: map[string]any{
			"cron":             when,
			"first_missed_due": eval.FirstMissed.UTC().Format(time.RFC3339),
			"latest_due":       eval.Cursor.UTC().Format(time.RFC3339),
			"skipped":          eval.Skipped,
			"stale":            eval.Stale,
		},
	})
}

func (s *Service) evaluateFileCreatedTrigger(ctx context.Context, now time.Time, projectID, projectPath, triggerID string, trigger *model.TriggerDef, tasks map[string]model.TaskDef) error {
	resourceKey := "file_created:" + triggerID

	// Glob the project directory for matching files.
	fsys := os.DirFS(projectPath)
	matches, err := doublestar.Glob(fsys, trigger.Glob)
	if err != nil {
		return fmt.Errorf("glob %q in %s: %w", trigger.Glob, projectPath, err)
	}
	sort.Strings(matches)

	// Build a set of current files with their mod times.
	currentFiles := make(map[string]time.Time, len(matches))
	for _, match := range matches {
		info, err := os.Stat(filepath.Join(projectPath, match))
		if err != nil {
			continue // file vanished between glob and stat
		}
		if info.IsDir() {
			continue
		}
		currentFiles[match] = info.ModTime()
	}

	// Load the stored snapshot.
	snapshots, err := s.Store.ListFileSnapshots(ctx, projectID, triggerID)
	if err != nil {
		return err
	}
	knownFiles := make(map[string]struct{}, len(snapshots))
	for _, snap := range snapshots {
		knownFiles[snap.FilePath] = struct{}{}
	}

	// First evaluation ever: seed silently without firing.
	// We check trigger_state to distinguish "never evaluated" from "evaluated
	// but snapshot is currently empty" (e.g. all files were deleted).
	triggerState, err := s.Store.GetTriggerState(ctx, projectID, triggerID)
	if err != nil {
		return err
	}
	seeding := triggerState.UpdatedAt.IsZero() && len(currentFiles) > 0

	// Detect new files.
	var newFiles []string
	for path := range currentFiles {
		if _, known := knownFiles[path]; !known {
			newFiles = append(newFiles, path)
		}
	}
	sort.Strings(newFiles)

	// Detect deleted files for snapshot cleanup.
	var deletedFiles []string
	for _, snap := range snapshots {
		if _, exists := currentFiles[snap.FilePath]; !exists {
			deletedFiles = append(deletedFiles, snap.FilePath)
		}
	}

	// Upsert all current files into the snapshot (tracks mod_time and updated_at).
	for path, modTime := range currentFiles {
		if err := s.Store.UpsertFileSnapshot(ctx, &model.FileSnapshotRecord{
			ProjectID:   projectID,
			TriggerID:   triggerID,
			FilePath:    path,
			ModTime:     modTime,
			FirstSeenAt: now,
			UpdatedAt:   now,
		}); err != nil {
			return err
		}
	}

	// Remove deleted files from snapshot.
	if err := s.Store.DeleteFileSnapshots(ctx, projectID, triggerID, deletedFiles); err != nil {
		return err
	}

	// Record that this trigger has been evaluated (used to distinguish
	// "never evaluated" from "evaluated but snapshot empty").
	if err := s.Store.UpsertTriggerState(ctx, &model.TriggerStateRecord{
		ProjectID: projectID,
		TriggerID: triggerID,
		UpdatedAt: now,
	}); err != nil {
		return err
	}

	if seeding {
		// Baseline snapshot seeded — no event (Phase 3 noise reduction).
		return nil
	}

	if len(newFiles) == 0 {
		// No new files — no event (Phase 3 noise reduction).
		return nil
	}

	// Fire: launch linked tasks. The snapshot and trigger_state above already
	// advanced (the new file is now "known"), so a TaskDef that is deduped, backed
	// off, or fails to Start would lose this fire forever: record an owed fire for
	// it, and continue rather than abort, so every other TaskDef still runs and a
	// drain on a later tick redelivers the fire exactly once.
	taskIDs := append([]string(nil), trigger.Tasks...)
	sort.Strings(taskIDs)
	for _, taskID := range taskIDs {
		task := tasks[taskID]
		blocked, err := s.gateDispatch(ctx, now, projectID, triggerID, taskID, task)
		if err != nil {
			return err
		}
		if blocked != "" {
			if err := s.Store.UpsertOwedFire(ctx, projectID, triggerID, taskID, blocked, now); err != nil {
				return err
			}
			continue
		}
		_, err = s.Dispatch(ctx, &store.ReserveRunInput{
			ProjectID:   projectID,
			ProjectPath: projectPath,
			TriggerID:   triggerID,
			TriggerType: trigger.Type,
			TaskID:      taskID,
			TaskType:    task.Type,
			ResourceKey: resourceKey,
			StartedAt:   now,
		}, task)
		if err != nil {
			if errors.Is(err, store.ErrActiveRunExists) {
				if logErr := s.logEvent(ctx, &store.EventInput{
					Timestamp: now,
					Level:     "info",
					EventType: "task_skipped_dedup",
					ProjectID: projectID,
					TriggerID: triggerID,
					TaskID:    taskID,
					Message:   "skipped duplicate active run",
					Metadata: map[string]any{
						"resource_key": resourceKey,
						"glob":         trigger.Glob,
					},
				}); logErr != nil {
					return logErr
				}
				if err := s.Store.UpsertOwedFire(ctx, projectID, triggerID, taskID, "dedup", now); err != nil {
					return err
				}
				continue
			}
			// A confirmed Start failure already marked the run failed and backed the
			// task off (failRun); record an owed fire and continue (never abort a
			// trigger whose snapshot already advanced).
			if oErr := s.Store.UpsertOwedFire(ctx, projectID, triggerID, taskID, "start_failed", now); oErr != nil {
				return oErr
			}
			continue
		}
	}

	// file_created firing produces no event (Phase 3 noise reduction); dispatch,
	// dedup-skip, and backoff outcomes are observable via task_* events.
	return nil
}

// resourceKeyFor returns the dedup resource key the normal dispatch path uses
// for the given Trigger, so a drained owed fire reserves the same key and dedups
// against a live run identically.
func resourceKeyFor(triggerID, triggerType string) string {
	if triggerType == "file_created" {
		return "file_created:" + triggerID
	}
	return "cron:" + triggerID
}

// drainOwedFires retries every owed fire recorded for the Project before its
// Triggers are evaluated this tick. An owed fire whose Trigger no longer exists,
// or whose TaskDef is gone or no longer linked to the Trigger, is discarded with
// an Event. One whose TaskDef is still backed off or quarantined is left for a later tick.
// Otherwise it is Dispatched with the same resource_key scheme as the normal
// path: on a successful dispatch the row is deleted; a still-blocked (deduped) or
// freshly failed dispatch keeps the row so it retries once unblocked. Only a
// store failure aborts the tick.
func (s *Service) drainOwedFires(ctx context.Context, now time.Time, projectID, projectPath string, triggers map[string]model.TriggerDef, validTasks map[string]model.TaskDef) error {
	owed, err := s.Store.ListOwedFires(ctx, projectID)
	if err != nil {
		return err
	}
	for i := range owed {
		fire := owed[i]
		trigger, triggerOK := triggers[fire.TriggerID]
		if !triggerOK {
			if err := s.discardOwedFire(ctx, now, &fire, "trigger no longer exists"); err != nil {
				return err
			}
			continue
		}
		task, taskOK := validTasks[fire.TaskID]
		linked := slices.Contains(trigger.Tasks, fire.TaskID)
		if !taskOK || !linked {
			if err := s.discardOwedFire(ctx, now, &fire, "task no longer linked to trigger"); err != nil {
				return err
			}
			continue
		}
		blocked, _, err := s.dispatchBlocked(ctx, projectID, fire.TriggerID, fire.TaskID, task, now)
		if err != nil {
			return err
		}
		if blocked != "" {
			// Still backed off or quarantined — leave it for a later tick, once
			// the window clears or the TaskDef is unquarantined.
			continue
		}
		_, derr := s.Dispatch(ctx, &store.ReserveRunInput{
			ProjectID:   projectID,
			ProjectPath: projectPath,
			TriggerID:   fire.TriggerID,
			TriggerType: trigger.Type,
			TaskID:      fire.TaskID,
			TaskType:    task.Type,
			ResourceKey: resourceKeyFor(fire.TriggerID, trigger.Type),
			StartedAt:   now,
		}, task)
		if derr != nil {
			// A dedup (an active run still holds the key) or a fresh Start failure
			// (already marked failed and backed off by failRun) leaves the owed fire
			// in place so it retries once unblocked. One bad TaskDef must not abort
			// the drain or the tick.
			continue
		}
		if err := s.Store.DeleteOwedFire(ctx, projectID, fire.TriggerID, fire.TaskID); err != nil {
			return err
		}
	}
	return nil
}

// discardOwedFire deletes an owed fire whose Trigger or TaskDef no longer exists
// and records why, so an operator can see a fire was dropped rather than fired.
func (s *Service) discardOwedFire(ctx context.Context, now time.Time, fire *model.OwedFireRecord, why string) error {
	if err := s.Store.DeleteOwedFire(ctx, fire.ProjectID, fire.TriggerID, fire.TaskID); err != nil {
		return err
	}
	return s.logEvent(ctx, &store.EventInput{
		Timestamp: now,
		Level:     "info",
		EventType: "owed_fire_discarded",
		ProjectID: fire.ProjectID,
		TriggerID: fire.TriggerID,
		TaskID:    fire.TaskID,
		Message:   fmt.Sprintf("discarded owed fire for trigger %s task %s: %s", fire.TriggerID, fire.TaskID, why),
		Metadata: map[string]any{
			"owed_reason":    fire.Reason,
			"discard_reason": why,
		},
	})
}

func (s *Service) startWorker(ctx context.Context, runID int64, task model.TaskDef) error {
	run, err := s.Store.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	runsDir, err := config.RunsDir()
	if err != nil {
		return err
	}
	runDir := filepath.Join(runsDir, strconv.FormatInt(runID, 10))
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return s.failRun(ctx, &run, "", fmt.Errorf("create runtime dir: %w", err))
	}

	s.crashPoint(CrashAfterReserve)

	workDir := run.ProjectPath
	worktreePath := ""
	branch := ""
	commandFile := filepath.Join(runDir, "command.txt")
	promptFile := filepath.Join(runDir, "prompt.txt")
	outputPath := filepath.Join(runDir, "output.log")
	exitPath := filepath.Join(runDir, "exit-code")
	sessionName := runner.ScheduledRunName(run.ID, run.TaskID)
	// agentSessionID is assigned by the daemon, not discovered from the
	// Backend, so the run row links to its Session whichever Backend runs it.
	// A repeated start keeps the id the first attempt recorded.
	agentSessionID := run.AgentSessionID

	// Everything below up to RecordRunIntent only decides what the run will do;
	// nothing is created yet, so a failure here has nothing to clean up.
	switch task.Type {
	case "bash":
	case "claude":
		if agentSessionID == "" {
			agentSessionID, err = runner.NewSessionID()
			if err != nil {
				return s.failRun(ctx, &run, "", err)
			}
		}
		if task.Readonly {
			// In the primary checkout, with no worktree. A check that fails
			// fails the run: there is no fallback to a worktree or to write
			// access.
			branch, err = runner.CheckReadonly(s.gitContext(ctx), run.ProjectPath, task.Writable)
			if err != nil {
				return s.failRun(ctx, &run, "", err)
			}
			break
		}
		branch, err = gitx.DefaultBranch(s.gitContext(ctx), run.ProjectPath)
		if err != nil {
			return s.failRun(ctx, &run, "", err)
		}
		worktreePath = filepath.Join(config.WorktreesDir(run.ProjectPath), sessionName)
		workDir = worktreePath
	default:
		return s.failRun(ctx, &run, "", fmt.Errorf("unsupported task type %q", task.Type))
	}
	// A TaskDef with no backend field uses the Host default (default_backend),
	// which itself falls back to the registry default when unset.
	backendName := strings.TrimSpace(task.Backend)
	if backendName == "" {
		backendName = s.defaultBackend
	}
	b, ok := s.Backends.Get(backendName)
	if !ok {
		return s.failRun(ctx, &run, "", fmt.Errorf("unknown backend %q", backendName))
	}
	owner, err := s.sessionOwner(run.ProjectID)
	if err != nil {
		return s.failRun(ctx, &run, "", err)
	}

	// Intent before effect: the row names the session, the paths and the
	// worktree before any of them exists, so a crash at any later point leaves
	// a pending row that Reap can clean up from (stop the session by name,
	// remove the worktree) instead of an orphan no row points at.
	if err := s.Store.RecordRunIntent(ctx, run.ID, &store.RunIntent{
		SessionName:    sessionName,
		RuntimeDir:     runDir,
		OutputPath:     outputPath,
		ExitPath:       exitPath,
		WorktreePath:   worktreePath,
		Branch:         branch,
		Backend:        b.Name(),
		AgentSessionID: agentSessionID,
	}); err != nil {
		return s.failRun(ctx, &run, "", err)
	}
	s.crashPoint(CrashAfterIntent)

	// A session of this daemon already running under this run's name is this
	// run's own earlier start (run ids are never reused), so a repeated start
	// adopts it rather than launching the work a second time. A lookup error is
	// not fatal: Start gives its own verdict.
	binding, adopted, lookErr := findOwnSession(ctx, b, sessionName, owner)
	if lookErr == nil && !adopted {
		// Run names are not instance-scoped, so another daemon's run (a second
		// store sharing this manager) can hold this name. Never Start over it:
		// an adapter may clear a same-named session when its Start fails.
		if _, taken, _ := b.Find(ctx, sessionName); taken {
			return s.failRun(ctx, &run, "", fmt.Errorf("a session named %s already exists on backend %s and was not started by this watch instance; stop the other daemon sharing this %s server, or point it at its own", sessionName, b.Name(), b.Name()))
		}
	}
	var startErr error
	if !adopted {
		switch task.Type {
		case "bash":
			if err := os.WriteFile(commandFile, []byte(task.Command+"\n"), 0o644); err != nil {
				return s.failRun(ctx, &run, worktreePath, fmt.Errorf("write command.txt: %w", err))
			}
		case "claude":
			// A readonly run has no worktree. One already at the run's path is an
			// earlier attempt's: done.
			if worktreePath != "" && !isWorktree(worktreePath) {
				if err := gitx.AddWorktree(s.gitContext(ctx), run.ProjectPath, worktreePath, branch); err != nil {
					return s.failRun(ctx, &run, worktreePath, err)
				}
				if err := s.logEvent(ctx, &store.EventInput{
					Timestamp: s.Now(),
					Level:     "info",
					EventType: "worktree_created",
					ProjectID: run.ProjectID,
					TriggerID: run.TriggerID,
					TaskID:    run.TaskID,
					RunID:     &run.ID,
					Message:   "created worktree for claude task",
					Metadata: map[string]any{
						"branch":        branch,
						"worktree_path": worktreePath,
					},
				}); err != nil {
					return s.failRun(ctx, &run, worktreePath, err)
				}
			}
			if worktreePath != "" {
				s.crashPoint(CrashAfterWorktreeCreate)
			}
			prompt := runner.BuildPrompt(run.ProjectID, run.TriggerType, run.TriggerID, run.ResourceKey, branch, task.Prompt)
			if err := os.WriteFile(promptFile, []byte(prompt), 0o644); err != nil {
				return s.failRun(ctx, &run, worktreePath, fmt.Errorf("write prompt.txt: %w", err))
			}
		}

		// Compose the inner bash/claude command; the shared launch wrapper owns the
		// completion contract (tee into output.log, atomic exit-code file), so exit
		// semantics are identical across every Backend.
		innerCmd, err := runner.InnerCommand(task.Type, agentSessionID)
		if err != nil {
			return s.failRun(ctx, &run, worktreePath, err)
		}
		if task.Readonly {
			innerCmd, err = backend.ReadOnlyCommand(&backend.ReadOnlySpec{
				RepoRoot: run.ProjectPath,
				Writable: task.Writable,
				RunDir:   runDir,
				Command:  innerCmd,
			})
			if err != nil {
				return s.failRun(ctx, &run, worktreePath, err)
			}
		}
		launchScript, err := backend.WriteLaunchScript(&backend.LaunchSpec{
			RunDir:     runDir,
			WorkDir:    workDir,
			Command:    innerCmd,
			OutputPath: outputPath,
			ExitPath:   exitPath,
		})
		if err != nil {
			return s.failRun(ctx, &run, worktreePath, err)
		}

		binding, startErr = b.Start(ctx, &backend.StartSpec{
			Name:           sessionName,
			WorkDir:        workDir,
			LaunchScript:   launchScript,
			RunDir:         runDir,
			Owner:          owner,
			ProjectPath:    run.ProjectPath,
			Label:          fmt.Sprintf("%s #%d", run.TaskID, run.ID),
			AgentSessionID: agentSessionID,
		})
	}
	// ErrStartUncertain: the adapter created a run but could not confirm whether
	// the launched command is alive. Record the Binding and keep the run running
	// so Status and the deadline own it — never re-dispatch over a possibly live
	// command. Any other error is a confirmed failure.
	uncertain := errors.Is(startErr, backend.ErrStartUncertain)
	if startErr != nil && !uncertain {
		return s.failRun(ctx, &run, worktreePath, startErr)
	}
	s.crashPoint(CrashAfterSessionStart)

	// Fix the deadline when the run starts (per-TaskDef timeout, else the 2h
	// default) so later config edits never move a live run's deadline.
	timeout := defaultRunTimeout
	if d, perr := time.ParseDuration(strings.TrimSpace(task.Timeout)); perr == nil && d > 0 {
		timeout = d
	}
	deadline := run.StartedAt.Add(timeout)
	s.crashPoint(CrashBeforeRowUpdate)
	if err := s.Store.UpdateRunStarted(ctx, run.ID, &store.RunStartUpdate{
		SessionName:    binding.Target,
		RuntimeDir:     runDir,
		OutputPath:     outputPath,
		ExitPath:       exitPath,
		WorktreePath:   worktreePath,
		Branch:         branch,
		Backend:        binding.Manager,
		BackendTarget:  binding.Target,
		DeadlineAt:     deadline,
		AgentSessionID: agentSessionID,
	}); err != nil {
		_ = b.Stop(ctx, binding)
		return s.failRun(ctx, &run, worktreePath, err)
	}
	if uncertain {
		_ = s.logEvent(ctx, &store.EventInput{
			Timestamp: s.Now(),
			Level:     "warn",
			EventType: "system_warning",
			ProjectID: run.ProjectID,
			TriggerID: run.TriggerID,
			TaskID:    run.TaskID,
			RunID:     &run.ID,
			Message:   "backend start outcome uncertain; keeping run running",
			Metadata: map[string]any{
				"error":        startErr.Error(),
				"resource_key": run.ResourceKey,
			},
		})
	}
	// The run is started and recorded from here on. A failure to log the
	// task_started Event is an observability problem, not a start failure:
	// returning it would make callers treat a live run as failed and record an
	// owed fire, which then runs the same work a second time.
	_ = s.logEvent(ctx, &store.EventInput{
		Timestamp: s.Now(),
		Level:     "info",
		EventType: "task_started",
		ProjectID: run.ProjectID,
		TriggerID: run.TriggerID,
		TaskID:    run.TaskID,
		RunID:     &run.ID,
		Message:   "task started",
		Metadata: map[string]any{
			"session_name":  binding.Target,
			"worktree_path": worktreePath,
			"resource_key":  run.ResourceKey,
			"branch":        branch,
		},
	})
	run.SessionName = binding.Target
	run.WorktreePath = worktreePath
	run.Branch = branch
	run.Backend = binding.Manager
	run.BackendTarget = binding.Target
	run.AgentSessionID = agentSessionID
	s.emitWatchTask(ctx, bus.TypeWatchTaskStarted, &run, nil, "task started", "")
	s.annotate(ctx, &run, backend.DisplayWorking, "task started")
	return nil
}

// The named points in startWorker where a test can stop the daemon dead, in the
// order they are reached. They exist only for the test-only crash hook.
const (
	// CrashAfterReserve: the run row is reserved, nothing else exists.
	CrashAfterReserve = "after_reserve"
	// CrashAfterIntent: the row records the intent, no effect exists yet.
	CrashAfterIntent = "after_intent"
	// CrashAfterWorktreeCreate: the worktree exists, no session yet.
	CrashAfterWorktreeCreate = "after_worktree_create"
	// CrashAfterSessionStart: Backend.Start returned a live session.
	CrashAfterSessionStart = "after_session_start"
	// CrashBeforeRowUpdate: the last instruction before the row moves to running.
	CrashBeforeRowUpdate = "before_row_update"
)

// crashPoint calls the test-only crash hook, if one is set, at a named point in
// startWorker. Production never sets the hook, so this is a nil check.
func (s *Service) crashPoint(name string) {
	if s.crashHook != nil {
		s.crashHook(name)
	}
}

// isWorktree reports whether path already holds a git worktree checkout (a
// linked worktree has a .git file at its root).
func isWorktree(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(path, ".git"))
	return err == nil
}

// failRun is the single chokepoint for a start/dispatch-time failure. It stamps
// the run failed with failure_reason=start_failed, records failure backoff,
// emits watch.task.failed with the reason, cleans up any worktree and logs the
// task_failed Event. It ALWAYS returns a non-nil error — fmt.Errorf("start run
// %d: %w", id, runErr) joined (errors.Join) with any error from recording the
// failure — so Dispatch and the RPC task.run propagate it instead of reporting
// success (the swallowed-start-error bug). Callers (Dispatch, startWorker) hold
// dispatchMu, as markTerminal requires.
func (s *Service) failRun(ctx context.Context, run *model.RunRecord, worktreePath string, runErr error) error {
	now := s.Now()
	wrapErr := fmt.Errorf("start run %d: %w", run.ID, runErr)
	var recErr error

	// A startup/dispatch-time failure is marked terminal here and never reaches
	// Reap, so this single chokepoint also extends the failure-backoff streak.
	updated, err := s.markTerminal(ctx, run, model.RunFailed, nil, now, runErr.Error(), reasonStartFailed)
	if err != nil {
		recErr = errors.Join(recErr, err)
	} else if updated {
		if worktreePath != "" {
			run.WorktreePath = worktreePath
		}
		s.emitWatchTask(ctx, bus.TypeWatchTaskFailed, run, nil, runErr.Error(), reasonStartFailed)
		if worktreePath != "" {
			if rmErr := s.removeWorktree(ctx, &model.RunRecord{
				ID:           run.ID,
				ProjectID:    run.ProjectID,
				TriggerID:    run.TriggerID,
				TaskID:       run.TaskID,
				ProjectPath:  run.ProjectPath,
				WorktreePath: worktreePath,
			}, "worker_failure_cleanup"); rmErr != nil {
				recErr = errors.Join(recErr, rmErr)
			}
		}
		if logErr := s.logEvent(ctx, &store.EventInput{
			Timestamp: now,
			Level:     "error",
			EventType: "task_failed",
			ProjectID: run.ProjectID,
			TriggerID: run.TriggerID,
			TaskID:    run.TaskID,
			RunID:     &run.ID,
			Message:   runErr.Error(),
			Metadata: withGitTimeout(map[string]any{
				"resource_key": run.ResourceKey,
				"error":        runErr.Error(),
				"reason":       reasonStartFailed,
			}, runErr),
		}); logErr != nil {
			recErr = errors.Join(recErr, logErr)
		}
	}
	return errors.Join(wrapErr, recErr)
}

// withGitTimeout adds the timed-out git command, its timeout and the
// remediation to a Watch Event's metadata when err is a git timeout, so the
// event says which git call hung and what to do without parsing the message.
func withGitTimeout(meta map[string]any, err error) map[string]any {
	var timeoutErr *gitx.TimeoutError
	if errors.As(err, &timeoutErr) {
		meta["git_command"] = timeoutErr.Command()
		meta["git_timeout"] = timeoutErr.Timeout.String()
		meta["remediation"] = timeoutErr.Remediation()
	}
	return meta
}

func (s *Service) removeWorktree(ctx context.Context, run *model.RunRecord, reason string) error {
	if strings.TrimSpace(run.WorktreePath) == "" {
		return nil
	}
	// Dirty-worktree guard, inside the single chokepoint so EVERY caller (the 24h
	// TTL sweep, clean --force, cancel and failRun) honours it: a worktree with
	// uncommitted work — or one we cannot even inspect — is kept rather than
	// force-removed, so an in-progress agent's changes are never discarded. The
	// keep is logged once per run (Event lookup) and the worktree_path is left in
	// place so retention also spares the row. A clean worktree is still removed on
	// every path.
	dirty, dirtyErr := gitx.IsDirty(s.gitContext(ctx), run.WorktreePath)
	if dirtyErr != nil || dirty {
		seen, err := s.Store.CountRunEventsByType(ctx, run.ID, "worktree_kept_dirty")
		if err != nil {
			return err
		}
		if seen == 0 {
			meta := map[string]any{
				"reason":        reason,
				"worktree_path": run.WorktreePath,
			}
			if dirtyErr != nil {
				meta["error"] = dirtyErr.Error()
				meta = withGitTimeout(meta, dirtyErr)
			}
			if logErr := s.logEvent(ctx, &store.EventInput{
				Timestamp: s.Now(),
				Level:     "warn",
				EventType: "worktree_kept_dirty",
				ProjectID: run.ProjectID,
				TriggerID: run.TriggerID,
				TaskID:    run.TaskID,
				RunID:     &run.ID,
				Message:   fmt.Sprintf("kept worktree with uncommitted changes for run %d", run.ID),
				Metadata:  meta,
			}); logErr != nil {
				return logErr
			}
		}
		return nil
	}
	if err := gitx.RemoveWorktree(s.gitContext(ctx), run.ProjectPath, run.WorktreePath); err != nil {
		return err
	}
	if err := s.logEvent(ctx, &store.EventInput{
		Timestamp: s.Now(),
		Level:     "info",
		EventType: "worktree_removed",
		ProjectID: run.ProjectID,
		TriggerID: run.TriggerID,
		TaskID:    run.TaskID,
		RunID:     &run.ID,
		Message:   "removed worktree",
		Metadata: map[string]any{
			"reason":        reason,
			"worktree_path": run.WorktreePath,
		},
	}); err != nil {
		return err
	}
	// Clear the now-stale WorktreePath so subsequent Clean ticks early-return
	// instead of re-removing an already-gone worktree and re-logging the event.
	if err := s.Store.ClearRunWorktreePath(ctx, run.ID); err != nil {
		return err
	}
	run.WorktreePath = ""
	return nil
}

// systemWarning records a per-run system_warning Event naming the run and the
// underlying error. Reap and Clean use it to surface a failure in one per-run
// step (Status, Stop, worktree removal) and then continue, so one bad run can't
// take the whole tick down. It returns only the logEvent error (a store
// failure), which the caller DOES propagate.
func (s *Service) systemWarning(ctx context.Context, run *model.RunRecord, message string, cause error) error {
	return s.logEvent(ctx, &store.EventInput{
		Timestamp: s.Now(),
		Level:     "warn",
		EventType: "system_warning",
		ProjectID: run.ProjectID,
		TriggerID: run.TriggerID,
		TaskID:    run.TaskID,
		RunID:     &run.ID,
		Message:   message,
		Metadata:  map[string]any{"error": cause.Error(), "resource_key": run.ResourceKey},
	})
}

func (s *Service) logValidationErrors(ctx context.Context, now time.Time, projectID, triggerID, taskID, eventType string, errs []model.ValidationError) error {
	for _, validationErr := range errs {
		// Dedup repeated validation warnings so the same problem is logged once
		// rather than every tick (Phase 3 noise reduction).
		if s.warningSeen(eventType + ":" + projectID + ":" + triggerID + ":" + taskID + ":" + validationErr.Message) {
			continue
		}
		if err := s.logEvent(ctx, &store.EventInput{
			Timestamp: now,
			Level:     "warn",
			EventType: eventType,
			ProjectID: projectID,
			TriggerID: triggerID,
			TaskID:    taskID,
			Message:   validationErr.Message,
			Metadata: map[string]any{
				"code":  validationErr.Code,
				"path":  validationErr.Path,
				"field": validationErr.Field,
				"value": validationErr.Value,
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

// warningSeen reports whether a warning with the given dedup key has already been
// logged this daemon lifetime, marking it seen on first sight. Guarded by
// dispatchMu. Used to suppress repeated config_warning / validation noise that
// would otherwise be re-logged every tick.
func (s *Service) warningSeen(key string) bool {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	if s.configWarningsSeen[key] {
		return true
	}
	s.configWarningsSeen[key] = true
	return false
}

func (s *Service) logEvent(ctx context.Context, input *store.EventInput) error {
	if input.Timestamp.IsZero() {
		input.Timestamp = s.Now()
	}
	id, err := s.Store.InsertEvent(ctx, input)
	if err != nil {
		return err
	}
	if s.Output == nil {
		return nil
	}
	record := model.EventRecord{
		ID:        id,
		Timestamp: input.Timestamp,
		Level:     input.Level,
		EventType: input.EventType,
		ProjectID: input.ProjectID,
		TriggerID: input.TriggerID,
		TaskID:    input.TaskID,
		Message:   input.Message,
		Metadata:  input.Metadata,
		RunID:     input.RunID,
	}
	_, err = fmt.Fprintln(s.Output, textout.FormatEventLine(&record))
	return err
}

// OutputTailMaxBytes caps the stored tail of a run's output.log: a 400 KB
// progress-redraw log must not become a 400 KB error_message.
const OutputTailMaxBytes = 8192

// TailOutput returns the tail of a run's output.log, capped at maxBytes, for the
// stored error_message and the `run get` output_tail. It reads only the last
// maxBytes (plus a small margin) of the file, collapses carriage-return progress
// redraws by keeping only the text after the LAST `\r` on each line, and trims
// the result to maxBytes. When anything was dropped (the file was larger than
// the window, or the collapsed text still overflowed) it appends a breadcrumb
// naming the full output path, so the capped tail always ends in a pointer to
// the complete log.
func TailOutput(path string, maxBytes int) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	if maxBytes <= 0 {
		maxBytes = OutputTailMaxBytes
	}
	f, err := os.Open(path) //nolint:gosec // path is a daemon-owned run output file
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	size := info.Size()

	const margin = 1024
	truncated := false
	if size > int64(maxBytes)+margin {
		if _, err := f.Seek(size-int64(maxBytes)-margin, io.SeekStart); err != nil {
			return ""
		}
		truncated = true
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return ""
	}

	// Collapse carriage-return progress redraws: within each newline-delimited
	// line, keep only the text after its last `\r`.
	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		if idx := strings.LastIndex(line, "\r"); idx >= 0 {
			lines[i] = line[idx+1:]
		}
	}
	out := strings.TrimSpace(strings.Join(lines, "\n"))

	if !truncated && len(out) <= maxBytes {
		return out
	}

	breadcrumb := fmt.Sprintf("…[truncated — full output: %s]", path)
	budget := max(maxBytes-len(breadcrumb)-1, 0)
	if len(out) > budget {
		out = out[len(out)-budget:]
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return breadcrumb
	}
	return out + "\n" + breadcrumb
}

// tailOutput is the internal alias used by the reap path.
func tailOutput(path string, maxBytes int) string {
	return TailOutput(path, maxBytes)
}
