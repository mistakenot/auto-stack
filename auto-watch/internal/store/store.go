package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/mistakenot/auto-watch/internal/model"
	_ "modernc.org/sqlite"
)

var ErrActiveRunExists = errors.New("active run already exists")

type Store struct {
	db   *sql.DB
	path string

	instanceMu sync.Mutex
	instanceID string
}

type ReserveRunInput struct {
	ProjectID   string
	ProjectPath string
	TriggerID   string
	TriggerType string
	TaskID      string
	TaskType    string
	ResourceKey string
	Branch      string
	StartedAt   time.Time
}

type RunStartUpdate struct {
	SessionName   string
	RuntimeDir    string
	OutputPath    string
	ExitPath      string
	WorktreePath  string
	Branch        string
	Backend       string
	BackendTarget string
	DeadlineAt    time.Time
	// AgentSessionID is the Session id the daemon assigned to the agent this
	// run launches. Empty for a run that launches no agent (stored as NULL).
	AgentSessionID string
}

type EventInput struct {
	Timestamp time.Time
	Level     string
	EventType string
	ProjectID string
	TriggerID string
	TaskID    string
	RunID     *int64
	Message   string
	Metadata  map[string]any
}

type EventFilter struct {
	Limit     int
	ProjectID string
	TaskID    string
	Level     string
	EventType string
	Since     *time.Time
}

// DSN builds the sqlite data-source name for the given database file, carrying
// the pragmas as connection parameters. modernc.org/sqlite applies each
// _pragma on every pooled connection it opens, so busy_timeout and foreign_keys
// hold for every connection — not just the one a bare `db.Exec("PRAGMA …")`
// would happen to reach (the disk-full/concurrency hazard this closes).
func DSN(path string) string {
	return "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)"
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create db directory: %w", err)
	}
	db, err := sql.Open("sqlite", DSN(path))
	if err != nil {
		return nil, fmt.Errorf("open sqlite db: %w", err)
	}
	return &Store{db: db, path: path}, nil
}

// instanceIDPattern is the exact format of a stored instance id.
var instanceIDPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

// InstanceIDPath is the file holding the instance id of the store at dbPath: a
// sidecar beside the database (and so beside the heartbeat), not a column.
func InstanceIDPath(dbPath string) string {
	return dbPath + ".instance-id"
}

// ReadInstanceID reads the instance id of the store at dbPath without creating
// it. The bool is false, with a nil error, when no id has been generated yet. A
// file that exists but cannot be read, or does not hold a well-formed id, is an
// error naming the fix: it is never replaced by a new id, because sessions
// already running carry the old one. `auto watch start` and `auto watch doctor`
// both judge the file through this one function.
func ReadInstanceID(dbPath string) (string, bool, error) {
	path := InstanceIDPath(dbPath)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("cannot read the watch instance id file %s: %w; make it readable by the user that runs the daemon", path, err)
	}
	id := strings.TrimSpace(string(data))
	if !instanceIDPattern.MatchString(id) {
		return "", false, fmt.Errorf("the watch instance id file %s is malformed (want 16 hex characters); restore it, or delete it so auto watch start generates a new id (sessions started under the old id are then left running, untracked)", path)
	}
	return id, true, nil
}

// InstanceID returns this store's stable instance id, generating and persisting
// it on first use. It is what tells one daemon's Backend sessions from those of
// another daemon that has a different store but knows the same Project. The id
// lives in a sidecar file beside the database, so it needs no schema change;
// it is created without clobbering (temp file + link), so two processes that
// race on first use agree on one id.
func (s *Store) InstanceID() (string, error) {
	s.instanceMu.Lock()
	defer s.instanceMu.Unlock()
	if s.instanceID != "" {
		return s.instanceID, nil
	}
	if s.path == "" {
		return "", errors.New("this store was opened read-only and has no instance id of its own; use ReadInstanceID")
	}
	path := InstanceIDPath(s.path)
	id, ok, err := ReadInstanceID(s.path)
	if err != nil {
		return "", err
	}
	if ok {
		s.instanceID = id
		return id, nil
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate instance id: %w", err)
	}
	cannotCreate := "cannot create the watch instance id file " + path + ": %w; make " + filepath.Dir(path) + " writable by the user that runs the daemon"
	tmp, err := os.CreateTemp(filepath.Dir(path), ".instance-id-*")
	if err != nil {
		return "", fmt.Errorf(cannotCreate, err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, werr := tmp.WriteString(hex.EncodeToString(raw[:]) + "\n")
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return "", fmt.Errorf(cannotCreate, werr)
	}
	// Link fails if another process got there first; either way the file at
	// path is now the one id everybody reads.
	if err := os.Link(tmp.Name(), path); err != nil && !os.IsExist(err) {
		return "", fmt.Errorf(cannotCreate, err)
	}
	id, ok, err = ReadInstanceID(s.path)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf(cannotCreate, os.ErrNotExist)
	}
	s.instanceID = id
	return id, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// WALCheckpoint truncates the write-ahead log back into the main database file.
// Called on each daemon tick to bound unbounded WAL growth.
func (s *Store) WALCheckpoint(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
		return fmt.Errorf("wal checkpoint: %w", err)
	}
	return nil
}

func (s *Store) Migrate(ctx context.Context) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY
		);`,
		`CREATE TABLE IF NOT EXISTS runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id TEXT NOT NULL,
			project_path TEXT NOT NULL,
			trigger_id TEXT NOT NULL,
			trigger_type TEXT NOT NULL,
			task_id TEXT NOT NULL,
			task_type TEXT NOT NULL,
			resource_key TEXT NOT NULL,
			branch TEXT,
			state TEXT NOT NULL,
			session_name TEXT,
			runtime_dir TEXT,
			output_path TEXT,
			exit_path TEXT,
			worktree_path TEXT,
			started_at DATETIME NOT NULL,
			completed_at DATETIME,
			exit_code INTEGER,
			error_message TEXT
		);`,
		`CREATE INDEX IF NOT EXISTS idx_runs_state ON runs (state);`,
		`CREATE INDEX IF NOT EXISTS idx_runs_project_started_at ON runs (project_id, started_at DESC);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uniq_runs_active
		ON runs (project_id, task_id, resource_key)
		WHERE state IN ('pending', 'running');`,
		`CREATE TABLE IF NOT EXISTS trigger_state (
			project_id TEXT NOT NULL,
			trigger_id TEXT NOT NULL,
			last_due_minute DATETIME,
			last_branch_sha TEXT,
			updated_at DATETIME NOT NULL,
			PRIMARY KEY (project_id, trigger_id)
		);`,
		`CREATE TABLE IF NOT EXISTS events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			timestamp DATETIME NOT NULL,
			level TEXT NOT NULL,
			event_type TEXT NOT NULL,
			project_id TEXT,
			trigger_id TEXT,
			task_id TEXT,
			run_id INTEGER,
			message TEXT NOT NULL,
			metadata_json TEXT NOT NULL DEFAULT '{}'
		);`,
		`CREATE INDEX IF NOT EXISTS idx_events_timestamp ON events (timestamp DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_events_project_timestamp ON events (project_id, timestamp DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_events_task_timestamp ON events (task_id, timestamp DESC);`,
		`INSERT OR IGNORE INTO schema_migrations(version) VALUES (1);`,
		// v2: file_created trigger support
		`CREATE TABLE IF NOT EXISTS file_snapshots (
			project_id TEXT NOT NULL,
			trigger_id TEXT NOT NULL,
			file_path TEXT NOT NULL,
			mod_time DATETIME NOT NULL,
			first_seen_at DATETIME NOT NULL,
			updated_at DATETIME NOT NULL,
			PRIMARY KEY (project_id, trigger_id, file_path)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_file_snapshots_trigger ON file_snapshots (project_id, trigger_id);`,
		`INSERT OR IGNORE INTO schema_migrations(version) VALUES (2);`,
		// owed_fires: a cursor-advancing Trigger (file_created, or a branch-changed
		// cron) records a fire it could not dispatch this tick so it is never lost.
		// Coalesced per (project, trigger, task): the first reason/time is kept.
		// Created unconditionally here (IF NOT EXISTS); the v3 run columns are added
		// separately in migrateRunsV3.
		`CREATE TABLE IF NOT EXISTS owed_fires (
			project_id TEXT NOT NULL,
			trigger_id TEXT NOT NULL,
			task_id TEXT NOT NULL,
			reason TEXT NOT NULL,
			first_owed_at DATETIME NOT NULL,
			PRIMARY KEY (project_id, trigger_id, task_id)
		);`,
	}
	for _, stmt := range statements {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("run migration statement: %w", err)
		}
	}
	// v3: Backend selection + deadline + failure reason on runs. There is no
	// ALTER precedent, so gate each column on PRAGMA table_info(runs) and add it
	// only when absent, keeping Migrate idempotent (a second run is a no-op).
	if err := s.migrateRunsV3(ctx); err != nil {
		return err
	}
	// v4: the daemon-assigned agent Session id on runs. Forward-only, same
	// column-add pattern as v3.
	if err := s.migrateRunsV4(ctx); err != nil {
		return err
	}
	// v5: the persisted per-TaskDef failure streak (backoff and quarantine).
	return s.migrateV5(ctx)
}

// migrateRunsV4 adds the agent_session_id column to the runs table if it is
// not already present, then records schema version 4. Rows written before v4,
// and runs that launch no agent, keep NULL and read back with an empty
// AgentSessionID.
func (s *Store) migrateRunsV4(ctx context.Context) error {
	existing, err := s.runsColumns(ctx)
	if err != nil {
		return err
	}
	if _, ok := existing["agent_session_id"]; !ok {
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE runs ADD COLUMN agent_session_id TEXT`); err != nil {
			return fmt.Errorf("add runs column agent_session_id: %w", err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version) VALUES (4)`); err != nil {
		return fmt.Errorf("record schema version 4: %w", err)
	}
	return nil
}

// migrateRunsV3 adds the backend, backend_target, deadline_at and
// failure_reason columns to the runs table if they are not already present,
// then records schema version 3. Legacy rows keep NULL in the new columns and
// are read back as the default Backend ("tmux") with backend_target set to the
// session name (see scanRun).
func (s *Store) migrateRunsV3(ctx context.Context) error {
	existing, err := s.runsColumns(ctx)
	if err != nil {
		return err
	}

	for _, col := range []struct{ name, ddl string }{
		{"backend", "ALTER TABLE runs ADD COLUMN backend TEXT"},
		{"backend_target", "ALTER TABLE runs ADD COLUMN backend_target TEXT"},
		{"deadline_at", "ALTER TABLE runs ADD COLUMN deadline_at DATETIME"},
		{"failure_reason", "ALTER TABLE runs ADD COLUMN failure_reason TEXT"},
	} {
		if _, ok := existing[col.name]; ok {
			continue
		}
		if _, err := s.db.ExecContext(ctx, col.ddl); err != nil {
			return fmt.Errorf("add runs column %s: %w", col.name, err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version) VALUES (3)`); err != nil {
		return fmt.Errorf("record schema version 3: %w", err)
	}
	return nil
}

// runsColumns returns the set of column names on the runs table via
// PRAGMA table_info, so migrateRunsV3 can add only the columns that are absent.
func (s *Store) runsColumns(ctx context.Context) (map[string]struct{}, error) {
	rows, err := s.db.QueryContext(ctx, `PRAGMA table_info(runs)`)
	if err != nil {
		return nil, fmt.Errorf("inspect runs columns: %w", err)
	}
	defer func() { _ = rows.Close() }()
	existing := map[string]struct{}{}
	for rows.Next() {
		var (
			cid        int
			name       string
			colType    string
			notNull    int
			dfltValue  sql.NullString
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &primaryKey); err != nil {
			return nil, fmt.Errorf("scan runs column: %w", err)
		}
		existing[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate runs columns: %w", err)
	}
	return existing, nil
}

func (s *Store) ReserveRun(ctx context.Context, input *ReserveRunInput) (int64, error) {
	result, err := s.db.ExecContext(ctx, `INSERT INTO runs (
		project_id, project_path, trigger_id, trigger_type, task_id, task_type,
		resource_key, branch, state, started_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		input.ProjectID,
		input.ProjectPath,
		input.TriggerID,
		input.TriggerType,
		input.TaskID,
		input.TaskType,
		input.ResourceKey,
		nullIfEmpty(input.Branch),
		string(model.RunPending),
		formatTime(input.StartedAt),
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return 0, ErrActiveRunExists
		}
		return 0, fmt.Errorf("reserve run: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read reserved run id: %w", err)
	}
	return id, nil
}

func (s *Store) GetRun(ctx context.Context, id int64) (model.RunRecord, error) {
	row := s.db.QueryRowContext(ctx, `SELECT
		id, project_id, project_path, trigger_id, trigger_type, task_id, task_type,
		resource_key, branch, state, session_name, runtime_dir, output_path, exit_path,
		worktree_path, started_at, completed_at, exit_code, error_message,
		backend, backend_target, deadline_at, failure_reason, agent_session_id
	FROM runs WHERE id = ?`, id)
	return scanRun(row)
}

// RunIntent is what a run is about to do, recorded on its pending row before
// any effect (worktree, Backend.Start) exists, so a crash mid-start leaves a
// row that names everything recovery has to clean up.
type RunIntent struct {
	SessionName    string
	RuntimeDir     string
	OutputPath     string
	ExitPath       string
	WorktreePath   string
	Branch         string
	Backend        string
	AgentSessionID string
}

// RecordRunIntent writes a pending run's intended session name, paths, worktree
// and Backend without changing its state. It uses only existing run columns.
// The `AND state = 'pending'` guard makes it a no-op on a run another writer
// already finished.
func (s *Store) RecordRunIntent(ctx context.Context, id int64, intent *RunIntent) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runs
	SET session_name = ?, runtime_dir = ?, output_path = ?, exit_path = ?, worktree_path = ?, branch = ?,
		backend = ?, agent_session_id = ?
	WHERE id = ? AND state = 'pending'`,
		nullIfEmpty(intent.SessionName),
		nullIfEmpty(intent.RuntimeDir),
		nullIfEmpty(intent.OutputPath),
		nullIfEmpty(intent.ExitPath),
		nullIfEmpty(intent.WorktreePath),
		nullIfEmpty(intent.Branch),
		nullIfEmpty(intent.Backend),
		nullIfEmpty(intent.AgentSessionID),
		id,
	)
	if err != nil {
		return fmt.Errorf("record run intent: %w", err)
	}
	return nil
}

// UpdateRunStarted moves a reserved (pending) run to running and records its
// Binding, paths and deadline. The `AND state = 'pending'` guard makes it a
// no-op on a run another writer already finished (e.g. a concurrent cancel), so
// a late start can never resurrect a terminal run.
func (s *Store) UpdateRunStarted(ctx context.Context, id int64, update *RunStartUpdate) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runs
	SET state = ?, session_name = ?, runtime_dir = ?, output_path = ?, exit_path = ?, worktree_path = ?, branch = ?,
		backend = ?, backend_target = ?, deadline_at = ?, agent_session_id = ?
	WHERE id = ? AND state = 'pending'`,
		string(model.RunRunning),
		nullIfEmpty(update.SessionName),
		nullIfEmpty(update.RuntimeDir),
		nullIfEmpty(update.OutputPath),
		nullIfEmpty(update.ExitPath),
		nullIfEmpty(update.WorktreePath),
		nullIfEmpty(update.Branch),
		nullIfEmpty(update.Backend),
		nullIfEmpty(update.BackendTarget),
		nullableTime(update.DeadlineAt),
		nullIfEmpty(update.AgentSessionID),
		id,
	)
	if err != nil {
		return fmt.Errorf("mark run started: %w", err)
	}
	return nil
}

// MarkRunTerminal moves a pending/running run to a terminal state and reports
// whether a row was actually updated. The `AND state IN ('pending','running')`
// guard makes the transition conditional: a run another writer already finished
// is left unchanged and updated is false, so the caller emits no duplicate
// terminal Event. This conditional UPDATE is the single dedup mechanism for the
// once-only terminal transition.
func (s *Store) MarkRunTerminal(ctx context.Context, id int64, state model.RunState, exitCode *int, completedAt time.Time, errorMessage string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE runs
	SET state = ?, exit_code = ?, completed_at = ?, error_message = ?
	WHERE id = ? AND state IN ('pending','running')`,
		string(state),
		exitCode,
		formatTime(completedAt),
		nullIfEmpty(errorMessage),
		id,
	)
	if err != nil {
		return false, fmt.Errorf("mark run terminal: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read mark run terminal rows: %w", err)
	}
	return n > 0, nil
}

// MarkRunFailedWithReason marks a pending/running run failed and records its
// failure_reason in a single UPDATE, alongside the exit code, completion time
// and error message. It shares MarkRunTerminal's conditional state guard and
// rows-affected result, so a run another writer already finished is left
// unchanged and updated is false (no duplicate terminal Event).
func (s *Store) MarkRunFailedWithReason(ctx context.Context, id int64, exitCode *int, completedAt time.Time, errorMessage, failureReason string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE runs
	SET state = ?, exit_code = ?, completed_at = ?, error_message = ?, failure_reason = ?
	WHERE id = ? AND state IN ('pending','running')`,
		string(model.RunFailed),
		exitCode,
		formatTime(completedAt),
		nullIfEmpty(errorMessage),
		nullIfEmpty(failureReason),
		id,
	)
	if err != nil {
		return false, fmt.Errorf("mark run failed with reason: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read mark run failed rows: %w", err)
	}
	return n > 0, nil
}

// CountRunEventsByType returns how many events of the given type are recorded
// for a single run. Reap uses it to record a per-run warning (task_stop_failed)
// exactly once even though the run is re-listed on every tick while its backend
// Stop stays unconfirmed.
func (s *Store) CountRunEventsByType(ctx context.Context, runID int64, eventType string) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE run_id = ? AND event_type = ?`, runID, eventType).Scan(&count); err != nil {
		return 0, fmt.Errorf("count run events by type: %w", err)
	}
	return count, nil
}

// RunEventMetadata returns the metadata of a run's latest Event of the given
// type. found is false when there is none: it was never logged, or retention
// has pruned it.
func (s *Store) RunEventMetadata(ctx context.Context, runID int64, eventType string) (metadata map[string]any, found bool, err error) {
	var raw string
	err = s.db.QueryRowContext(ctx, `SELECT metadata_json FROM events WHERE run_id = ? AND event_type = ? ORDER BY id DESC LIMIT 1`, runID, eventType).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read run event metadata: %w", err)
	}
	if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
		return nil, false, fmt.Errorf("decode metadata of run %d's %s event: %w", runID, eventType, err)
	}
	return metadata, true, nil
}

// RunExists reports whether a run row with the given id is present. Clean's
// orphan-dir sweep uses it to tell a leftover runs/<id> directory (no row) from
// one a live or retained run still owns.
func (s *Store) RunExists(ctx context.Context, id int64) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM runs WHERE id = ? LIMIT 1`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check run exists: %w", err)
	}
	return true, nil
}

// ClearRunWorktreePath blanks a run's worktree_path after its worktree has been
// removed, so subsequent Clean ticks early-return instead of re-processing the
// already-removed worktree and re-logging worktree_removed events.
func (s *Store) ClearRunWorktreePath(ctx context.Context, id int64) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE runs SET worktree_path = '' WHERE id = ?`, id); err != nil {
		return fmt.Errorf("clear run worktree path: %w", err)
	}
	return nil
}

// PruneEventsOlderThan deletes every event whose timestamp predates the cutoff
// and returns the number of rows removed. Timestamps are stored via formatTime
// (RFC3339Nano UTC), so the cutoff is formatted the same way for comparison.
func (s *Store) PruneEventsOlderThan(ctx context.Context, cutoff time.Time) (int64, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM events WHERE timestamp < ?`, formatTime(cutoff))
	if err != nil {
		return 0, fmt.Errorf("prune events: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("read pruned event count: %w", err)
	}
	return deleted, nil
}

// DeleteRuns removes the run rows with the given ids and returns the number of
// rows deleted. An empty id slice is a no-op that returns 0. Only the listed
// ids are touched; runs not in the slice (including active runs) are untouched.
func (s *Store) DeleteRuns(ctx context.Context, ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i := range ids {
		placeholders[i] = "?"
		args[i] = ids[i]
	}
	//nolint:gosec // SQL built from constant "?" placeholders only
	query := fmt.Sprintf(`DELETE FROM runs WHERE id IN (%s)`, strings.Join(placeholders, ","))
	result, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("delete runs: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("read deleted run count: %w", err)
	}
	return deleted, nil
}

func (s *Store) UpsertTriggerState(ctx context.Context, state *model.TriggerStateRecord) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO trigger_state (
		project_id, trigger_id, last_due_minute, last_branch_sha, updated_at
	) VALUES (?, ?, ?, ?, ?)
	ON CONFLICT(project_id, trigger_id) DO UPDATE SET
		last_due_minute = excluded.last_due_minute,
		last_branch_sha = excluded.last_branch_sha,
		updated_at = excluded.updated_at`,
		state.ProjectID,
		state.TriggerID,
		nullableTime(state.LastDueMinute),
		nullIfEmpty(state.LastBranchSHA),
		formatTime(state.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("upsert trigger state: %w", err)
	}
	return nil
}

func (s *Store) GetTriggerState(ctx context.Context, projectID, triggerID string) (model.TriggerStateRecord, error) {
	row := s.db.QueryRowContext(ctx, `SELECT project_id, trigger_id, last_due_minute, last_branch_sha, updated_at
	FROM trigger_state WHERE project_id = ? AND trigger_id = ?`, projectID, triggerID)
	var record model.TriggerStateRecord
	var lastDue sql.NullString
	var lastBranch sql.NullString
	var updated string
	err := row.Scan(&record.ProjectID, &record.TriggerID, &lastDue, &lastBranch, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return model.TriggerStateRecord{ProjectID: projectID, TriggerID: triggerID}, nil
	}
	if err != nil {
		return model.TriggerStateRecord{}, fmt.Errorf("load trigger state: %w", err)
	}
	if lastDue.Valid {
		record.LastDueMinute = mustParseTime(lastDue.String)
	}
	if lastBranch.Valid {
		record.LastBranchSHA = lastBranch.String
	}
	record.UpdatedAt = mustParseTime(updated)
	return record, nil
}

func (s *Store) InsertEvent(ctx context.Context, input *EventInput) (int64, error) {
	metadata := "{}"
	if len(input.Metadata) > 0 {
		data, err := json.Marshal(input.Metadata)
		if err != nil {
			return 0, fmt.Errorf("marshal event metadata: %w", err)
		}
		metadata = string(data)
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO events (
		timestamp, level, event_type, project_id, trigger_id, task_id, run_id, message, metadata_json
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		formatTime(input.Timestamp),
		input.Level,
		input.EventType,
		nullIfEmpty(input.ProjectID),
		nullIfEmpty(input.TriggerID),
		nullIfEmpty(input.TaskID),
		input.RunID,
		input.Message,
		metadata,
	)
	if err != nil {
		return 0, fmt.Errorf("insert event: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read event id: %w", err)
	}
	return id, nil
}

// CountEventsByType returns the number of events with the given event_type. It
// is a small helper used by tests to assert on event-noise behaviour.
func (s *Store) CountEventsByType(ctx context.Context, eventType string) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE event_type = ?`, eventType).Scan(&count); err != nil {
		return 0, fmt.Errorf("count events by type: %w", err)
	}
	return count, nil
}

func (s *Store) ListEvents(ctx context.Context, filter *EventFilter) ([]model.EventRecord, error) {
	clauses := []string{"1=1"}
	args := []any{}
	if filter.ProjectID != "" {
		clauses = append(clauses, "project_id = ?")
		args = append(args, filter.ProjectID)
	}
	if filter.TaskID != "" {
		clauses = append(clauses, "task_id = ?")
		args = append(args, filter.TaskID)
	}
	if filter.Level != "" {
		clauses = append(clauses, "level = ?")
		args = append(args, filter.Level)
	}
	if filter.EventType != "" {
		clauses = append(clauses, "event_type = ?")
		args = append(args, filter.EventType)
	}
	if filter.Since != nil {
		clauses = append(clauses, "timestamp >= ?")
		args = append(args, formatTime(*filter.Since))
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	args = append(args, limit)
	//nolint:gosec // SQL built from constant clause strings only, no user input
	query := fmt.Sprintf(`SELECT
		id, timestamp, level, event_type, project_id, trigger_id, task_id, run_id, message, metadata_json
	FROM events
	WHERE %s
	ORDER BY timestamp DESC
	LIMIT ?`, strings.Join(clauses, " AND "))
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	events := []model.EventRecord{}
	for rows.Next() {
		record, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate events: %w", err)
	}
	return events, nil
}

func (s *Store) ListRunsByStates(ctx context.Context, states ...model.RunState) ([]model.RunRecord, error) {
	if len(states) == 0 {
		return nil, nil
	}
	placeholders := make([]string, 0, len(states))
	args := make([]any, 0, len(states))
	for _, state := range states {
		placeholders = append(placeholders, "?")
		args = append(args, string(state))
	}
	//nolint:gosec // SQL built from constant "?" placeholders only
	query := fmt.Sprintf(`SELECT
		id, project_id, project_path, trigger_id, trigger_type, task_id, task_type,
		resource_key, branch, state, session_name, runtime_dir, output_path, exit_path,
		worktree_path, started_at, completed_at, exit_code, error_message,
		backend, backend_target, deadline_at, failure_reason, agent_session_id
	FROM runs
	WHERE state IN (%s)
	ORDER BY started_at ASC`, strings.Join(placeholders, ","))
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query runs by state: %w", err)
	}
	defer func() { _ = rows.Close() }()
	runs := []model.RunRecord{}
	for rows.Next() {
		record, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate runs by state: %w", err)
	}
	return runs, nil
}

func (s *Store) ListPendingBefore(ctx context.Context, cutoff time.Time) ([]model.RunRecord, error) {
	return s.listRunsWhere(ctx, "state = ? AND started_at < ?", string(model.RunPending), formatTime(cutoff))
}

func (s *Store) ListTerminalRunsOlderThan(ctx context.Context, cutoff time.Time) ([]model.RunRecord, error) {
	return s.listRunsWhere(ctx, "state IN (?, ?) AND completed_at IS NOT NULL AND completed_at < ?", string(model.RunCompleted), string(model.RunFailed), formatTime(cutoff))
}

func (s *Store) listRunsWhere(ctx context.Context, where string, args ...any) ([]model.RunRecord, error) {
	//nolint:gosec // SQL WHERE clause is a constant string from internal callers only
	query := fmt.Sprintf(`SELECT
		id, project_id, project_path, trigger_id, trigger_type, task_id, task_type,
		resource_key, branch, state, session_name, runtime_dir, output_path, exit_path,
		worktree_path, started_at, completed_at, exit_code, error_message,
		backend, backend_target, deadline_at, failure_reason, agent_session_id
	FROM runs
	WHERE %s
	ORDER BY started_at ASC`, where)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	runs := []model.RunRecord{}
	for rows.Next() {
		record, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate runs: %w", err)
	}
	return runs, nil
}

func (s *Store) RecentRunCounts(ctx context.Context, since time.Time) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT state, COUNT(*) FROM runs WHERE started_at >= ? GROUP BY state`, formatTime(since))
	if err != nil {
		return nil, fmt.Errorf("query recent run counts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	counts := map[string]int{}
	for rows.Next() {
		var state string
		var count int
		if err := rows.Scan(&state, &count); err != nil {
			return nil, fmt.Errorf("scan recent run counts: %w", err)
		}
		counts[state] = count
	}
	return counts, rows.Err()
}

// RunListFilter narrows ListRunsFiltered. Every field is optional; a zero value
// means "no filter on this field". The string fields are matched exactly, so
// callers normalise (trim+lowercase) before setting them.
type RunListFilter struct {
	State     string
	TaskID    string
	TriggerID string
	ProjectID string
	Reason    string
	Since     *time.Time
}

// ListRunsFiltered returns runs matching the filter, newest first (by
// started_at, then id). It backs `auto watch run list`. A nil or empty filter
// returns every run.
func (s *Store) ListRunsFiltered(ctx context.Context, filter *RunListFilter) ([]model.RunRecord, error) {
	conds := []string{}
	args := []any{}
	if filter != nil {
		if filter.State != "" {
			conds = append(conds, "state = ?")
			args = append(args, filter.State)
		}
		if filter.TaskID != "" {
			conds = append(conds, "task_id = ?")
			args = append(args, filter.TaskID)
		}
		if filter.TriggerID != "" {
			conds = append(conds, "trigger_id = ?")
			args = append(args, filter.TriggerID)
		}
		if filter.ProjectID != "" {
			conds = append(conds, "project_id = ?")
			args = append(args, filter.ProjectID)
		}
		if filter.Reason != "" {
			conds = append(conds, "failure_reason = ?")
			args = append(args, filter.Reason)
		}
		if filter.Since != nil {
			conds = append(conds, "started_at >= ?")
			args = append(args, formatTime(*filter.Since))
		}
	}
	where := "1=1"
	if len(conds) > 0 {
		where = strings.Join(conds, " AND ")
	}
	//nolint:gosec // SQL WHERE clause is built from constant "?" placeholders only
	query := fmt.Sprintf(`SELECT
		id, project_id, project_path, trigger_id, trigger_type, task_id, task_type,
		resource_key, branch, state, session_name, runtime_dir, output_path, exit_path,
		worktree_path, started_at, completed_at, exit_code, error_message,
		backend, backend_target, deadline_at, failure_reason, agent_session_id
	FROM runs
	WHERE %s
	ORDER BY started_at DESC, id DESC`, where)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query filtered runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	runs := []model.RunRecord{}
	for rows.Next() {
		record, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate filtered runs: %w", err)
	}
	return runs, nil
}

// StopUnconfirmedRuns returns runs still `running` that carry a task_stop_failed
// Event: a past-deadline run whose backend Stop could not be confirmed, kept
// running so no overlapping run starts. health surfaces these as stop_unconfirmed.
func (s *Store) StopUnconfirmedRuns(ctx context.Context) ([]model.RunRecord, error) {
	return s.listRunsWhere(ctx,
		"state = ? AND EXISTS (SELECT 1 FROM events e WHERE e.run_id = runs.id AND e.event_type = ?)",
		string(model.RunRunning), "task_stop_failed")
}

func (s *Store) OldRunningRuns(ctx context.Context, cutoff time.Time) ([]model.RunRecord, error) {
	return s.listRunsWhere(ctx, "state = ? AND started_at < ?", string(model.RunRunning), formatTime(cutoff))
}

func (s *Store) OldPendingRuns(ctx context.Context, cutoff time.Time) ([]model.RunRecord, error) {
	return s.listRunsWhere(ctx, "state = ? AND started_at < ?", string(model.RunPending), formatTime(cutoff))
}

func (s *Store) FailedRunGroups(ctx context.Context, since time.Time, minCount int) ([]model.HealthIssue, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT project_id, task_id, COUNT(*) FROM runs
	WHERE state = ? AND started_at >= ?
	GROUP BY project_id, task_id
	HAVING COUNT(*) >= ?
	ORDER BY COUNT(*) DESC`, string(model.RunFailed), formatTime(since), minCount)
	if err != nil {
		return nil, fmt.Errorf("query failed run groups: %w", err)
	}
	defer func() { _ = rows.Close() }()
	issues := []model.HealthIssue{}
	for rows.Next() {
		var projectID string
		var taskID string
		var count int
		if err := rows.Scan(&projectID, &taskID, &count); err != nil {
			return nil, fmt.Errorf("scan failed run group: %w", err)
		}
		issues = append(issues, model.HealthIssue{
			Type:      "repeated_failures",
			Severity:  "warn",
			Message:   fmt.Sprintf("%d failed runs in the last 24h", count),
			ProjectID: projectID,
			TaskID:    taskID,
			Count:     count,
		})
	}
	return issues, rows.Err()
}

func (s *Store) DedupSkipGroups(ctx context.Context, since time.Time, minCount int) ([]model.HealthIssue, error) {
	events, err := s.ListEvents(ctx, &EventFilter{
		Limit:     1000,
		EventType: "task_skipped_dedup",
		Since:     &since,
	})
	if err != nil {
		return nil, err
	}
	type key struct {
		project string
		task    string
		rk      string
	}
	counts := map[key]int{}
	for i := range events {
		resourceKey, _ := events[i].Metadata["resource_key"].(string)
		counts[key{project: events[i].ProjectID, task: events[i].TaskID, rk: resourceKey}]++
	}
	issues := []model.HealthIssue{}
	for k, count := range counts {
		if count < minCount {
			continue
		}
		issues = append(issues, model.HealthIssue{
			Type:        "repeated_dedup_skips",
			Severity:    "warn",
			Message:     fmt.Sprintf("%d dedup skips in the last 24h", count),
			ProjectID:   k.project,
			TaskID:      k.task,
			ResourceKey: k.rk,
			Count:       count,
		})
	}
	return issues, nil
}

func (s *Store) ListFileSnapshots(ctx context.Context, projectID, triggerID string) ([]model.FileSnapshotRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT project_id, trigger_id, file_path, mod_time, first_seen_at, updated_at
	FROM file_snapshots WHERE project_id = ? AND trigger_id = ?
	ORDER BY file_path`, projectID, triggerID)
	if err != nil {
		return nil, fmt.Errorf("query file snapshots: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var records []model.FileSnapshotRecord
	for rows.Next() {
		var r model.FileSnapshotRecord
		var modTime, firstSeen, updated string
		if err := rows.Scan(&r.ProjectID, &r.TriggerID, &r.FilePath, &modTime, &firstSeen, &updated); err != nil {
			return nil, fmt.Errorf("scan file snapshot: %w", err)
		}
		r.ModTime = mustParseTime(modTime)
		r.FirstSeenAt = mustParseTime(firstSeen)
		r.UpdatedAt = mustParseTime(updated)
		records = append(records, r)
	}
	return records, rows.Err()
}

func (s *Store) UpsertFileSnapshot(ctx context.Context, record *model.FileSnapshotRecord) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO file_snapshots (
		project_id, trigger_id, file_path, mod_time, first_seen_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?)
	ON CONFLICT(project_id, trigger_id, file_path) DO UPDATE SET
		mod_time = excluded.mod_time,
		updated_at = excluded.updated_at`,
		record.ProjectID,
		record.TriggerID,
		record.FilePath,
		formatTime(record.ModTime),
		formatTime(record.FirstSeenAt),
		formatTime(record.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("upsert file snapshot: %w", err)
	}
	return nil
}

func (s *Store) DeleteFileSnapshots(ctx context.Context, projectID, triggerID string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	placeholders := make([]string, len(paths))
	args := []any{projectID, triggerID}
	for i, p := range paths {
		placeholders[i] = "?"
		args = append(args, p)
	}
	//nolint:gosec // SQL built from constant "?" placeholders only
	_, err := s.db.ExecContext(ctx, fmt.Sprintf(`DELETE FROM file_snapshots
	WHERE project_id = ? AND trigger_id = ? AND file_path IN (%s)`,
		strings.Join(placeholders, ",")), args...)
	if err != nil {
		return fmt.Errorf("delete file snapshots: %w", err)
	}
	return nil
}

// UpsertOwedFire records an owed fire for a (project, trigger, task) that could
// not be dispatched this tick. It coalesces: ON CONFLICT DO NOTHING keeps the
// FIRST reason and first_owed_at, so repeated skips never create a new row or
// move the recorded time forward.
func (s *Store) UpsertOwedFire(ctx context.Context, projectID, triggerID, taskID, reason string, firstOwedAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO owed_fires (
		project_id, trigger_id, task_id, reason, first_owed_at
	) VALUES (?, ?, ?, ?, ?)
	ON CONFLICT(project_id, trigger_id, task_id) DO NOTHING`,
		projectID,
		triggerID,
		taskID,
		reason,
		formatTime(firstOwedAt),
	)
	if err != nil {
		return fmt.Errorf("upsert owed fire: %w", err)
	}
	return nil
}

// ListOwedFires returns every owed fire recorded for the given Project, ordered
// by trigger then task so draining is deterministic.
func (s *Store) ListOwedFires(ctx context.Context, projectID string) ([]model.OwedFireRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT project_id, trigger_id, task_id, reason, first_owed_at
	FROM owed_fires WHERE project_id = ?
	ORDER BY trigger_id, task_id`, projectID)
	if err != nil {
		return nil, fmt.Errorf("query owed fires: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var records []model.OwedFireRecord
	for rows.Next() {
		var r model.OwedFireRecord
		var firstOwed string
		if err := rows.Scan(&r.ProjectID, &r.TriggerID, &r.TaskID, &r.Reason, &firstOwed); err != nil {
			return nil, fmt.Errorf("scan owed fire: %w", err)
		}
		r.FirstOwedAt = mustParseTime(firstOwed)
		records = append(records, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate owed fires: %w", err)
	}
	return records, nil
}

// DeleteOwedFire removes a single owed fire. It is called when the fire is
// successfully dispatched, or discarded because its Trigger or TaskDef is gone.
func (s *Store) DeleteOwedFire(ctx context.Context, projectID, triggerID, taskID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM owed_fires
	WHERE project_id = ? AND trigger_id = ? AND task_id = ?`, projectID, triggerID, taskID); err != nil {
		return fmt.Errorf("delete owed fire: %w", err)
	}
	return nil
}

func scanRun(scanner interface{ Scan(dest ...any) error }) (model.RunRecord, error) {
	var record model.RunRecord
	var branch sql.NullString
	var session sql.NullString
	var runtimeDir sql.NullString
	var outputPath sql.NullString
	var exitPath sql.NullString
	var worktreePath sql.NullString
	var completedAt sql.NullString
	var exitCode sql.NullInt64
	var errorMessage sql.NullString
	var backendName sql.NullString
	var backendTarget sql.NullString
	var deadlineAt sql.NullString
	var failureReason sql.NullString
	var agentSessionID sql.NullString
	var startedAt string
	var state string
	if err := scanner.Scan(
		&record.ID,
		&record.ProjectID,
		&record.ProjectPath,
		&record.TriggerID,
		&record.TriggerType,
		&record.TaskID,
		&record.TaskType,
		&record.ResourceKey,
		&branch,
		&state,
		&session,
		&runtimeDir,
		&outputPath,
		&exitPath,
		&worktreePath,
		&startedAt,
		&completedAt,
		&exitCode,
		&errorMessage,
		&backendName,
		&backendTarget,
		&deadlineAt,
		&failureReason,
		&agentSessionID,
	); err != nil {
		return model.RunRecord{}, fmt.Errorf("scan run: %w", err)
	}
	record.State = model.RunState(state)
	record.StartedAt = mustParseTime(startedAt)
	if branch.Valid {
		record.Branch = branch.String
	}
	if session.Valid {
		record.SessionName = session.String
	}
	if runtimeDir.Valid {
		record.RuntimeDir = runtimeDir.String
	}
	if outputPath.Valid {
		record.OutputPath = outputPath.String
	}
	if exitPath.Valid {
		record.ExitPath = exitPath.String
	}
	if worktreePath.Valid {
		record.WorktreePath = worktreePath.String
	}
	if completedAt.Valid {
		record.CompletedAt = mustParseTime(completedAt.String)
	}
	if exitCode.Valid {
		value := int(exitCode.Int64)
		record.ExitCode = &value
	}
	if errorMessage.Valid {
		record.ErrorMessage = errorMessage.String
	}
	// Legacy rows (pre-v3) have NULL/empty backend columns. The row contract is
	// that they read back as the default Backend ("tmux") with the session name
	// as the Backend target, so the tmux adapter can still reap a run that was
	// started before the upgrade.
	record.Backend = model.DefaultBackend
	if backendName.Valid && backendName.String != "" {
		record.Backend = backendName.String
	}
	record.BackendTarget = record.SessionName
	if backendTarget.Valid && backendTarget.String != "" {
		record.BackendTarget = backendTarget.String
	}
	if deadlineAt.Valid && deadlineAt.String != "" {
		deadline := mustParseTime(deadlineAt.String)
		record.DeadlineAt = &deadline
	}
	if failureReason.Valid {
		record.FailureReason = failureReason.String
	}
	if agentSessionID.Valid {
		record.AgentSessionID = agentSessionID.String
	}
	return record, nil
}

func scanEvent(scanner interface{ Scan(dest ...any) error }) (model.EventRecord, error) {
	var record model.EventRecord
	var project sql.NullString
	var trigger sql.NullString
	var task sql.NullString
	var runID sql.NullInt64
	var timestamp string
	var metadata string
	if err := scanner.Scan(
		&record.ID,
		&timestamp,
		&record.Level,
		&record.EventType,
		&project,
		&trigger,
		&task,
		&runID,
		&record.Message,
		&metadata,
	); err != nil {
		return model.EventRecord{}, fmt.Errorf("scan event: %w", err)
	}
	record.Timestamp = mustParseTime(timestamp)
	if project.Valid {
		record.ProjectID = project.String
	}
	if trigger.Valid {
		record.TriggerID = trigger.String
	}
	if task.Valid {
		record.TaskID = task.String
	}
	if runID.Valid {
		value := runID.Int64
		record.RunID = &value
	}
	record.RawJSON = metadata
	record.Metadata = map[string]any{}
	if metadata != "" {
		_ = json.Unmarshal([]byte(metadata), &record.Metadata)
	}
	return record, nil
}

func formatTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}

func nullableTime(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return formatTime(value)
}

func mustParseTime(value string) time.Time {
	if value == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func nullIfEmpty(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func isUniqueConstraint(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "constraint failed: UNIQUE") || strings.Contains(msg, "uniq_runs_active")
}
