package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mistakenot/auto-watch/internal/model"
)

// TaskFailureState is the persisted failure streak of one (Project, TaskDef):
// how many runs failed in a row, how many of those were failures of the task
// itself, when the last one failed, and when (if ever) the TaskDef was
// quarantined. ConfigHash identifies the TaskDef definition the streak was
// earned against, so an edited TaskDef starts clean.
type TaskFailureState struct {
	ProjectID string `json:"project_id"`
	TaskID    string `json:"task_id"`
	// ConsecutiveFailures counts every failed run since the last success,
	// whatever the reason. It drives backoff.
	ConsecutiveFailures int `json:"consecutive_failures"`
	// TaskFailures counts only the failures of the task itself since the last
	// success (RunTerminalInput.TaskFailure). It drives quarantine, so a broken
	// Backend never quarantines a TaskDef.
	TaskFailures  int       `json:"task_failures"`
	LastFailureAt time.Time `json:"last_failure_at,omitzero"`
	QuarantinedAt time.Time `json:"quarantined_at,omitzero"`
	ConfigHash    string    `json:"config_hash,omitempty"`
}

// Quarantined reports whether the streak has quarantined the TaskDef.
func (s *TaskFailureState) Quarantined() bool { return !s.QuarantinedAt.IsZero() }

// RunTerminalInput is one terminal transition of a run plus the quarantine
// threshold to apply to its TaskDef's failure streak.
type RunTerminalInput struct {
	RunID         int64
	State         model.RunState
	ExitCode      *int
	CompletedAt   time.Time
	ErrorMessage  string
	FailureReason string
	// TaskFailure marks a failed run as a failure of the task itself (it exited
	// non-zero, left no exit code, or timed out) rather than of the
	// infrastructure that should have run it. Only a task failure counts toward
	// QuarantineAfter and can quarantine the TaskDef; every failure extends
	// backoff.
	TaskFailure bool
	// QuarantineAfter is the number of task failures that quarantines the
	// TaskDef. Zero or less never quarantines.
	QuarantineAfter int
}

// RunTerminalResult reports what MarkRunTerminalWithStreak did.
type RunTerminalResult struct {
	// Updated is false when another writer already finished the run; nothing
	// else was changed and the rest of the result is zero.
	Updated bool
	// Streak is the TaskDef's failure streak after the transition (zero counts
	// after a completed run, which clears it).
	Streak TaskFailureState
	// Quarantined is true only for the failure that tipped the TaskDef into
	// quarantine, so the caller reports it exactly once.
	Quarantined bool
}

// migrateV5 creates the task_failure_state table and records schema version 5.
// Forward-only and idempotent, like v3 and v4: a store from before v5 simply
// starts with no streaks.
func (s *Store) migrateV5(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS task_failure_state (
		project_id TEXT NOT NULL,
		task_id TEXT NOT NULL,
		consecutive_failures INTEGER NOT NULL DEFAULT 0,
		task_failures INTEGER NOT NULL DEFAULT 0,
		last_failure_at DATETIME,
		quarantined_at DATETIME,
		config_hash TEXT,
		updated_at DATETIME NOT NULL,
		PRIMARY KEY (project_id, task_id)
	)`); err != nil {
		return fmt.Errorf("create task_failure_state: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version) VALUES (5)`); err != nil {
		return fmt.Errorf("record schema version 5: %w", err)
	}
	return nil
}

// MarkRunTerminalWithStreak moves a pending/running run to a terminal state
// and, in the same transaction, updates its TaskDef's failure streak: a failed
// run extends it (and a task failure quarantines the TaskDef once TaskFailures
// reaches QuarantineAfter), a completed run clears it, quarantine included. A
// clear resets the row in place and keeps its config_hash, so the row a
// Dispatch stamped is never replaced by an unstamped one when another run of
// the same TaskDef fails afterwards. The run UPDATE carries the
// same conditional state guard as MarkRunTerminal, so a run another writer
// already finished changes nothing and never counts twice.
func (s *Store) MarkRunTerminalWithStreak(ctx context.Context, in *RunTerminalInput) (RunTerminalResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RunTerminalResult{}, fmt.Errorf("begin run terminal tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// The UPDATE comes first so the transaction takes the write lock up front.
	res, err := tx.ExecContext(ctx, `UPDATE runs
	SET state = ?, exit_code = ?, completed_at = ?, error_message = ?, failure_reason = ?
	WHERE id = ? AND state IN ('pending','running')`,
		string(in.State),
		in.ExitCode,
		formatTime(in.CompletedAt),
		nullIfEmpty(in.ErrorMessage),
		nullIfEmpty(in.FailureReason),
		in.RunID,
	)
	if err != nil {
		return RunTerminalResult{}, fmt.Errorf("mark run terminal: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return RunTerminalResult{}, fmt.Errorf("read mark run terminal rows: %w", err)
	}
	if n == 0 {
		return RunTerminalResult{}, nil
	}

	var projectID, taskID string
	if err := tx.QueryRowContext(ctx, `SELECT project_id, task_id FROM runs WHERE id = ?`, in.RunID).Scan(&projectID, &taskID); err != nil {
		return RunTerminalResult{}, fmt.Errorf("read run task: %w", err)
	}
	result := RunTerminalResult{Updated: true, Streak: TaskFailureState{ProjectID: projectID, TaskID: taskID}}

	if in.State != model.RunFailed {
		if _, err := tx.ExecContext(ctx, resetTaskFailureStateSQL, formatTime(in.CompletedAt), projectID, taskID); err != nil {
			return RunTerminalResult{}, fmt.Errorf("clear task failure state: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return RunTerminalResult{}, fmt.Errorf("commit run terminal tx: %w", err)
		}
		return result, nil
	}

	at := formatTime(in.CompletedAt)
	taskFailure := 0
	if in.TaskFailure {
		taskFailure = 1
	}
	// Dispatch stamps the row before it reserves a run, so the insert arm only
	// fires for a run reserved before the store had this table.
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_failure_state (
		project_id, task_id, consecutive_failures, task_failures, last_failure_at, updated_at
	) VALUES (?, ?, 1, ?, ?, ?)
	ON CONFLICT(project_id, task_id) DO UPDATE SET
		consecutive_failures = consecutive_failures + 1,
		task_failures = task_failures + excluded.task_failures,
		last_failure_at = excluded.last_failure_at,
		updated_at = excluded.updated_at`,
		projectID, taskID, taskFailure, at, at,
	); err != nil {
		return RunTerminalResult{}, fmt.Errorf("extend task failure state: %w", err)
	}
	streak, _, err := getTaskFailureState(ctx, tx, projectID, taskID)
	if err != nil {
		return RunTerminalResult{}, err
	}
	if in.TaskFailure && in.QuarantineAfter > 0 && streak.TaskFailures >= in.QuarantineAfter && !streak.Quarantined() {
		if _, err := tx.ExecContext(ctx, `UPDATE task_failure_state SET quarantined_at = ? WHERE project_id = ? AND task_id = ?`, at, projectID, taskID); err != nil {
			return RunTerminalResult{}, fmt.Errorf("quarantine task: %w", err)
		}
		streak.QuarantinedAt = in.CompletedAt
		result.Quarantined = true
	}
	result.Streak = streak
	if err := tx.Commit(); err != nil {
		return RunTerminalResult{}, fmt.Errorf("commit run terminal tx: %w", err)
	}
	return result, nil
}

// GetTaskFailureState returns the stored failure streak of one TaskDef. found
// is false when it has none.
func (s *Store) GetTaskFailureState(ctx context.Context, projectID, taskID string) (state TaskFailureState, found bool, err error) {
	return getTaskFailureState(ctx, s.db, projectID, taskID)
}

// ListTaskFailureStates returns every TaskDef that is failing (a streak of at
// least one) or quarantined, ordered by Project then TaskDef. An empty
// projectID lists every Project.
func (s *Store) ListTaskFailureStates(ctx context.Context, projectID string) ([]TaskFailureState, error) {
	query := `SELECT project_id, task_id, consecutive_failures, task_failures, last_failure_at, quarantined_at, config_hash
	FROM task_failure_state
	WHERE (consecutive_failures > 0 OR quarantined_at IS NOT NULL)`
	args := []any{}
	if projectID != "" {
		query += ` AND project_id = ?`
		args = append(args, projectID)
	}
	query += ` ORDER BY project_id, task_id`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list task failure states: %w", err)
	}
	defer func() { _ = rows.Close() }()
	states := []TaskFailureState{}
	for rows.Next() {
		state, err := scanTaskFailureState(rows)
		if err != nil {
			return nil, err
		}
		states = append(states, state)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate task failure states: %w", err)
	}
	return states, nil
}

// resetTaskFailureStateSQL zeroes a streak in place (args: updated_at, project,
// TaskDef). The row and its config_hash stay, so a later failure extends a
// stamped row and a changed definition is still recognised.
const resetTaskFailureStateSQL = `UPDATE task_failure_state
	SET consecutive_failures = 0, task_failures = 0, last_failure_at = NULL, quarantined_at = NULL, updated_at = ?
	WHERE project_id = ? AND task_id = ?`

// ClearTaskFailureState resets a TaskDef's failure streak, lifting backoff and
// quarantine together; the row and its config_hash are kept. It returns the
// state before the reset; found is false when the TaskDef has no row.
func (s *Store) ClearTaskFailureState(ctx context.Context, projectID, taskID string, now time.Time) (previous TaskFailureState, found bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TaskFailureState{}, false, fmt.Errorf("begin clear task failure state tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// A no-op write first so the transaction takes the write lock up front.
	res, err := tx.ExecContext(ctx, `UPDATE task_failure_state SET updated_at = updated_at WHERE project_id = ? AND task_id = ?`, projectID, taskID)
	if err != nil {
		return TaskFailureState{}, false, fmt.Errorf("lock task failure state: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return TaskFailureState{}, false, err
	}
	previous, _, err = getTaskFailureState(ctx, tx, projectID, taskID)
	if err != nil {
		return TaskFailureState{}, false, err
	}
	if _, err := tx.ExecContext(ctx, resetTaskFailureStateSQL, formatTime(now), projectID, taskID); err != nil {
		return TaskFailureState{}, false, fmt.Errorf("clear task failure state: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return TaskFailureState{}, false, fmt.Errorf("commit clear task failure state tx: %w", err)
	}
	return previous, true, nil
}

// StampTaskConfigHash records the definition hash of the TaskDef about to run.
// When the stored streak was earned against a different definition it is reset
// (failures and quarantine both), because the failing thing has changed. The
// state before the reset is returned with cleared=true only when there was a
// streak or a quarantine to drop.
func (s *Store) StampTaskConfigHash(ctx context.Context, projectID, taskID, configHash string, now time.Time) (previous TaskFailureState, cleared bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TaskFailureState{}, false, fmt.Errorf("begin stamp task config tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Insert-or-touch first so the transaction takes the write lock up front.
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_failure_state (
		project_id, task_id, consecutive_failures, config_hash, updated_at
	) VALUES (?, ?, 0, ?, ?)
	ON CONFLICT(project_id, task_id) DO UPDATE SET updated_at = excluded.updated_at`,
		projectID, taskID, configHash, formatTime(now),
	); err != nil {
		return TaskFailureState{}, false, fmt.Errorf("stamp task config: %w", err)
	}
	previous, _, err = getTaskFailureState(ctx, tx, projectID, taskID)
	if err != nil {
		return TaskFailureState{}, false, err
	}
	if previous.ConfigHash != configHash {
		// An unstamped streak (no hash yet) is adopted as-is; a streak stamped
		// with another definition is dropped.
		cleared = previous.ConfigHash != "" && (previous.ConsecutiveFailures > 0 || previous.Quarantined())
		query := `UPDATE task_failure_state SET config_hash = ? WHERE project_id = ? AND task_id = ?`
		if previous.ConfigHash != "" {
			query = `UPDATE task_failure_state
			SET config_hash = ?, consecutive_failures = 0, task_failures = 0, last_failure_at = NULL, quarantined_at = NULL
			WHERE project_id = ? AND task_id = ?`
		}
		if _, err := tx.ExecContext(ctx, query, configHash, projectID, taskID); err != nil {
			return TaskFailureState{}, false, fmt.Errorf("update task config hash: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return TaskFailureState{}, false, fmt.Errorf("commit stamp task config tx: %w", err)
	}
	return previous, cleared, nil
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func getTaskFailureState(ctx context.Context, q queryRower, projectID, taskID string) (TaskFailureState, bool, error) {
	row := q.QueryRowContext(ctx, `SELECT project_id, task_id, consecutive_failures, task_failures, last_failure_at, quarantined_at, config_hash
	FROM task_failure_state WHERE project_id = ? AND task_id = ?`, projectID, taskID)
	state, err := scanTaskFailureState(row)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskFailureState{ProjectID: projectID, TaskID: taskID}, false, nil
	}
	if err != nil {
		return TaskFailureState{}, false, err
	}
	return state, true, nil
}

func scanTaskFailureState(scanner interface{ Scan(dest ...any) error }) (TaskFailureState, error) {
	var (
		state         TaskFailureState
		lastFailureAt sql.NullString
		quarantinedAt sql.NullString
		configHash    sql.NullString
	)
	if err := scanner.Scan(&state.ProjectID, &state.TaskID, &state.ConsecutiveFailures, &state.TaskFailures, &lastFailureAt, &quarantinedAt, &configHash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return TaskFailureState{}, err
		}
		return TaskFailureState{}, fmt.Errorf("scan task failure state: %w", err)
	}
	if lastFailureAt.Valid {
		state.LastFailureAt = mustParseTime(lastFailureAt.String)
	}
	if quarantinedAt.Valid {
		state.QuarantinedAt = mustParseTime(quarantinedAt.String)
	}
	state.ConfigHash = configHash.String
	return state, nil
}
