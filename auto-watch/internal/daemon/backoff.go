package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/mistakenot/auto-shared/bus"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/store"
)

// DefaultQuarantineAfter is the number of failures of the task itself (see
// taskFailure) that quarantines a TaskDef when the global watch setting
// quarantine_after_failures is unset. The backoff windows before the 8th
// failure add up to 127 minutes, so a TaskDef that always fails is quarantined
// roughly two hours after it broke.
const DefaultQuarantineAfter = 8

// taskFailure reports whether a failure reason means the task itself failed:
// it exited non-zero, left no exit code, or ran past its timeout. Only these
// count toward quarantine. Every other failure — the Backend could not start
// the run, lost its session or was unavailable, or a pending run was abandoned
// without starting — is the infrastructure's: it backs the TaskDef off like
// any failure but never quarantines it, so an outage heals without an operator
// lifting quarantines one by one.
func taskFailure(reason string) bool {
	switch reason {
	case reasonExitNonzero, reasonExitUnrecorded, reasonTimedOut:
		return true
	}
	return false
}

// Owed-fire reasons (and gate results) for a dispatch a failure streak blocked.
const (
	blockedBackoff     = "backoff"
	blockedQuarantined = "quarantined"
)

// SetQuarantineAfter sets the number of task failures that quarantines a
// TaskDef. Zero or less restores DefaultQuarantineAfter.
func (s *Service) SetQuarantineAfter(failures int) {
	if failures <= 0 {
		failures = DefaultQuarantineAfter
	}
	s.quarantineAfter = failures
}

// backoffWindow returns the suppression window for the given consecutive-failure
// count: min(1min * 2^(failures-1), 64min), i.e. 1, 2, 4, 8, 16, 32, 64 minutes.
// A non-positive failure count yields a zero window (dispatch allowed).
func backoffWindow(failures int) time.Duration {
	if failures < 1 {
		return 0
	}
	shift := failures - 1
	const maxShift = 6 // 2^6 = 64 minutes (the cap)
	if shift > maxShift {
		shift = maxShift
	}
	return time.Minute * time.Duration(int64(1)<<uint(shift))
}

// NextEligible returns when a TaskDef with the given failure streak leaves its
// backoff window: the last failure plus backoffWindow(failures).
func NextEligible(failures int, lastFailure time.Time) time.Time {
	return lastFailure.Add(backoffWindow(failures))
}

// UnquarantineCommand is the remediation shown wherever a quarantine is
// reported.
func UnquarantineCommand(projectID, taskID string) string {
	return fmt.Sprintf("auto watch task unquarantine %s %s", projectID, taskID)
}

// TaskConfigHash identifies the part of a TaskDef whose change means "the
// failing thing has changed": its type, its command or prompt, and readonly and
// writable. Backend and timeout are left out on purpose, so retuning them keeps
// the streak. A TaskDef that is not readonly hashes as it did before that field
// existed, so an upgrade does not clear stored streaks.
func TaskConfigHash(task model.TaskDef) string {
	definition := task.Type + "\x00" + task.Command + "\x00" + task.Prompt
	if task.Readonly {
		definition += "\x00readonly\x00" + strings.Join(task.Writable, "\x00")
	}
	sum := sha256.Sum256([]byte(definition))
	return hex.EncodeToString(sum[:])
}

// dispatchBlocked reports whether a Trigger must not dispatch projectID:taskID
// now: blockedQuarantined, blockedBackoff (with the time the window ends) or ""
// (dispatch allowed). The streak is read from the store on every call, so it
// holds across a daemon restart and an `auto watch task unquarantine` run from
// another process takes effect on the next tick. A streak earned against a
// different definition of the TaskDef is cleared here rather than enforced.
// Guarded by dispatchMu so it is consistent with Reap's updates.
func (s *Service) dispatchBlocked(ctx context.Context, projectID, triggerID, taskID string, task model.TaskDef, now time.Time) (blocked string, nextEligible time.Time, err error) {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()
	st, found, err := s.Store.GetTaskFailureState(ctx, projectID, taskID)
	if err != nil || !found {
		return "", time.Time{}, err
	}
	if st.ConfigHash != "" && st.ConfigHash != TaskConfigHash(task) {
		return "", time.Time{}, s.stampTaskConfig(ctx, projectID, triggerID, taskID, task)
	}
	if st.Quarantined() {
		return blockedQuarantined, time.Time{}, nil
	}
	if next := NextEligible(st.ConsecutiveFailures, st.LastFailureAt); st.ConsecutiveFailures > 0 && now.Before(next) {
		return blockedBackoff, next, nil
	}
	return "", time.Time{}, nil
}

// gateDispatch is dispatchBlocked for the Trigger paths: a backoff skip is
// recorded as a task_backoff Event. A quarantine skip is silent, because the
// quarantine was already reported once (task_quarantined) and stays visible in
// `auto watch health` and `auto watch task list`.
func (s *Service) gateDispatch(ctx context.Context, now time.Time, projectID, triggerID, taskID string, task model.TaskDef) (string, error) {
	blocked, nextEligible, err := s.dispatchBlocked(ctx, projectID, triggerID, taskID, task, now)
	if err != nil {
		return "", err
	}
	if blocked == blockedBackoff {
		if err := s.logBackoff(ctx, projectID, triggerID, taskID, nextEligible, now); err != nil {
			return "", err
		}
	}
	return blocked, nil
}

// stampTaskConfig records the definition of the TaskDef about to be dispatched
// against its failure streak, and logs a task_streak_cleared Event when that
// dropped a streak earned by a different definition. The caller MUST hold
// dispatchMu.
func (s *Service) stampTaskConfig(ctx context.Context, projectID, triggerID, taskID string, task model.TaskDef) error {
	now := s.Now()
	previous, cleared, err := s.Store.StampTaskConfigHash(ctx, projectID, taskID, TaskConfigHash(task), now)
	if err != nil || !cleared {
		return err
	}
	return s.logEvent(ctx, &store.EventInput{
		Timestamp: now,
		Level:     "info",
		EventType: "task_streak_cleared",
		ProjectID: projectID,
		TriggerID: triggerID,
		TaskID:    taskID,
		Message:   fmt.Sprintf("task %s changed; cleared its failure streak of %d", taskID, previous.ConsecutiveFailures),
		Metadata: map[string]any{
			"reason":               "config_changed",
			"consecutive_failures": previous.ConsecutiveFailures,
			"was_quarantined":      previous.Quarantined(),
		},
	})
}

// markTerminal moves a pending/running run to a terminal state and, in the same
// store transaction, updates its TaskDef's failure streak: a failure extends it,
// a success clears it (quarantine included). Only a failure of the task itself
// (taskFailure) counts toward quarantine; the one that tips the TaskDef into
// quarantine is reported once, as a task_quarantined Event and a
// watch.task.quarantined bus event. updated is false when another writer
// already finished the run. The caller MUST hold dispatchMu.
func (s *Service) markTerminal(ctx context.Context, run *model.RunRecord, state model.RunState, exitCode *int, now time.Time, errorMessage, reason string) (bool, error) {
	res, err := s.Store.MarkRunTerminalWithStreak(ctx, &store.RunTerminalInput{
		RunID:           run.ID,
		State:           state,
		ExitCode:        exitCode,
		CompletedAt:     now,
		ErrorMessage:    errorMessage,
		FailureReason:   reason,
		TaskFailure:     state == model.RunFailed && taskFailure(reason),
		QuarantineAfter: s.quarantineAfter,
	})
	if err != nil || !res.Updated {
		return false, err
	}
	if res.Quarantined {
		remediation := UnquarantineCommand(run.ProjectID, run.TaskID)
		message := fmt.Sprintf("task %s quarantined after %d failed runs of its own; no Trigger dispatches it until: %s",
			run.TaskID, res.Streak.TaskFailures, remediation)
		// Best-effort: the run is already terminal and the quarantine stored, so
		// a failed Event write must not fail the transition.
		_ = s.logEvent(ctx, &store.EventInput{
			Timestamp: now,
			Level:     "error",
			EventType: "task_quarantined",
			ProjectID: run.ProjectID,
			TriggerID: run.TriggerID,
			TaskID:    run.TaskID,
			RunID:     &run.ID,
			Message:   message,
			Metadata: map[string]any{
				"consecutive_failures": res.Streak.ConsecutiveFailures,
				"task_failures":        res.Streak.TaskFailures,
				"remediation":          remediation,
			},
		})
		s.emitWatchTask(ctx, bus.TypeWatchTaskQuarantined, run, nil, message, "")
	}
	return true, nil
}

// logBackoff records a task_backoff Event when a TaskDef's dispatch is skipped
// because it is inside its failure-backoff window. It replaces the raw stderr
// line the daemon used to print, so the skip is queryable through the journal
// (auto watch logs) and formatted consistently with other Events.
func (s *Service) logBackoff(ctx context.Context, projectID, triggerID, taskID string, nextEligible, now time.Time) error {
	return s.logEvent(ctx, &store.EventInput{
		Timestamp: now,
		Level:     "info",
		EventType: "task_backoff",
		ProjectID: projectID,
		TriggerID: triggerID,
		TaskID:    taskID,
		Message:   fmt.Sprintf("task %s backed off until %s", taskID, nextEligible.UTC().Format(time.RFC3339)),
		Metadata:  map[string]any{"next_eligible": nextEligible.UTC().Format(time.RFC3339)},
	})
}

// QuarantineReasons is the failure reasons that count toward quarantine.
func QuarantineReasons() []string {
	var out []string
	for _, reason := range FailureReasons {
		if taskFailure(reason) {
			out = append(out, reason)
		}
	}
	return out
}
