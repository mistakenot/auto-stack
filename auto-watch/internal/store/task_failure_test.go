package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/store"
)

func openMigrated(t *testing.T, path string) *store.Store {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// reserveRun reserves one pending run of demo:flaky under its own resource key.
func reserveRun(t *testing.T, db *store.Store, key string, at time.Time) int64 {
	t.Helper()
	id, err := db.ReserveRun(context.Background(), &store.ReserveRunInput{
		ProjectID: "demo", ProjectPath: "/tmp/demo", TriggerID: "t", TriggerType: "cron",
		TaskID: "flaky", TaskType: "bash", ResourceKey: key, StartedAt: at,
	})
	if err != nil {
		t.Fatalf("reserve run: %v", err)
	}
	return id
}

func finish(t *testing.T, db *store.Store, runID int64, state model.RunState, at time.Time, quarantineAfter int) store.RunTerminalResult {
	t.Helper()
	res, err := db.MarkRunTerminalWithStreak(context.Background(), &store.RunTerminalInput{
		RunID: runID, State: state, CompletedAt: at, ErrorMessage: "boom",
		FailureReason: "exit_nonzero", QuarantineAfter: quarantineAfter,
	})
	if err != nil {
		t.Fatalf("mark run terminal: %v", err)
	}
	return res
}

// TestMigrateV5AddsTaskFailureState: migrating a pre-v5 database creates the
// task_failure_state table and records schema version 5, keeps the legacy
// runs, and a second Migrate is a no-op that keeps a stored streak.
func TestMigrateV5AddsTaskFailureState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs.sqlite")
	writeV2Runs(t, path)
	db := openMigrated(t, path)
	ctx := context.Background()

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	defer func() { _ = raw.Close() }()
	var tables, versions int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'task_failure_state'`).Scan(&tables); err != nil {
		t.Fatalf("inspect tables: %v", err)
	}
	if err := raw.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 5`).Scan(&versions); err != nil {
		t.Fatalf("inspect schema version: %v", err)
	}
	if tables != 1 || versions != 1 {
		t.Fatalf("task_failure_state tables = %d, version 5 rows = %d; want 1 and 1", tables, versions)
	}
	legacy, err := db.ListRunsByStates(ctx, model.RunCompleted, model.RunFailed, model.RunRunning)
	if err != nil || len(legacy) != 3 {
		t.Fatalf("legacy runs = %d (%v), want 3 preserved", len(legacy), err)
	}
	states, err := db.ListTaskFailureStates(ctx, "")
	if err != nil || len(states) != 0 {
		t.Fatalf("a migrated store starts with %d streaks (%v), want 0", len(states), err)
	}

	at := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	finish(t, db, reserveRun(t, db, "k", at), model.RunFailed, at, 8)
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("second migrate (must be a no-op): %v", err)
	}
	st, found, err := db.GetTaskFailureState(ctx, "demo", "flaky")
	if err != nil || !found || st.ConsecutiveFailures != 1 {
		t.Fatalf("streak after second migrate = %+v found=%v err=%v, want 1 failure kept", st, found, err)
	}
}

// A failed run extends the streak in the transaction that marks it terminal;
// the failure that reaches the threshold quarantines exactly once; a run that
// was already terminal counts nothing.
func TestMarkRunTerminalWithStreakCountsAndQuarantines(t *testing.T) {
	db := openMigrated(t, filepath.Join(t.TempDir(), "logs.sqlite"))
	ctx := context.Background()
	base := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

	var last int64
	for i := 1; i <= 4; i++ {
		at := base.Add(time.Duration(i) * time.Minute)
		last = reserveRun(t, db, "k", at)
		res := finish(t, db, last, model.RunFailed, at, 3)
		if !res.Updated || res.Streak.ConsecutiveFailures != i || !res.Streak.LastFailureAt.Equal(at) {
			t.Fatalf("failure %d: result = %+v, want updated with streak %d at %v", i, res, i, at)
		}
		if res.Quarantined != (i == 3) {
			t.Fatalf("failure %d: newly quarantined = %v, want only on the 3rd", i, res.Quarantined)
		}
		if res.Streak.Quarantined() != (i >= 3) {
			t.Fatalf("failure %d: quarantined state = %v", i, res.Streak.Quarantined())
		}
	}
	run, err := db.GetRun(ctx, last)
	if err != nil || run.State != model.RunFailed || run.FailureReason != "exit_nonzero" || run.ErrorMessage != "boom" {
		t.Fatalf("run = %+v (%v), want failed exit_nonzero with its message", run, err)
	}

	// Marking the same run again is a no-op: no double count.
	if res := finish(t, db, last, model.RunFailed, base.Add(time.Hour), 3); res.Updated {
		t.Fatalf("second terminal mark reported updated: %+v", res)
	}
	st, _, err := db.GetTaskFailureState(ctx, "demo", "flaky")
	if err != nil || st.ConsecutiveFailures != 4 || !st.QuarantinedAt.Equal(base.Add(3*time.Minute)) {
		t.Fatalf("streak = %+v (%v), want 4 failures quarantined at the 3rd", st, err)
	}
	states, err := db.ListTaskFailureStates(ctx, "demo")
	if err != nil || len(states) != 1 || states[0].TaskID != "flaky" {
		t.Fatalf("list = %+v (%v), want the one failing TaskDef", states, err)
	}
	if other, err := db.ListTaskFailureStates(ctx, "other"); err != nil || len(other) != 0 {
		t.Fatalf("list for another Project = %+v (%v), want none", other, err)
	}

	// A completed run clears the streak, quarantine included.
	at := base.Add(2 * time.Hour)
	if res := finish(t, db, reserveRun(t, db, "k", at), model.RunCompleted, at, 3); !res.Updated || res.Streak.ConsecutiveFailures != 0 {
		t.Fatalf("completed result = %+v, want updated with a zero streak", res)
	}
	if _, found, err := db.GetTaskFailureState(ctx, "demo", "flaky"); err != nil || found {
		t.Fatalf("streak still stored after a completed run (found=%v err=%v)", found, err)
	}
}

// A threshold of zero never quarantines.
func TestMarkRunTerminalWithStreakZeroThresholdNeverQuarantines(t *testing.T) {
	db := openMigrated(t, filepath.Join(t.TempDir(), "logs.sqlite"))
	base := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	for i := 1; i <= 12; i++ {
		at := base.Add(time.Duration(i) * time.Minute)
		if res := finish(t, db, reserveRun(t, db, "k", at), model.RunFailed, at, 0); res.Quarantined || res.Streak.Quarantined() {
			t.Fatalf("failure %d quarantined with a zero threshold: %+v", i, res)
		}
	}
}

// StampTaskConfigHash keeps a streak earned by the same definition, adopts an
// unstamped one, and drops a streak (quarantine included) earned by another.
func TestStampTaskConfigHashClearsOnChange(t *testing.T) {
	db := openMigrated(t, filepath.Join(t.TempDir(), "logs.sqlite"))
	ctx := context.Background()
	at := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

	// Unstamped streak (a failure with no prior stamp) is adopted, not dropped.
	finish(t, db, reserveRun(t, db, "k", at), model.RunFailed, at, 2)
	if _, cleared, err := db.StampTaskConfigHash(ctx, "demo", "flaky", "hash-a", at); err != nil || cleared {
		t.Fatalf("stamping an unstamped streak: cleared=%v err=%v, want kept", cleared, err)
	}
	finish(t, db, reserveRun(t, db, "k", at), model.RunFailed, at, 2)
	if _, cleared, err := db.StampTaskConfigHash(ctx, "demo", "flaky", "hash-a", at); err != nil || cleared {
		t.Fatalf("same hash: cleared=%v err=%v, want kept", cleared, err)
	}
	st, _, _ := db.GetTaskFailureState(ctx, "demo", "flaky")
	if st.ConsecutiveFailures != 2 || !st.Quarantined() || st.ConfigHash != "hash-a" {
		t.Fatalf("streak = %+v, want 2 failures, quarantined, hash-a", st)
	}

	previous, cleared, err := db.StampTaskConfigHash(ctx, "demo", "flaky", "hash-b", at)
	if err != nil || !cleared || previous.ConsecutiveFailures != 2 || !previous.Quarantined() {
		t.Fatalf("changed hash: previous=%+v cleared=%v err=%v, want the dropped streak reported", previous, cleared, err)
	}
	st, found, _ := db.GetTaskFailureState(ctx, "demo", "flaky")
	if !found || st.ConsecutiveFailures != 0 || st.Quarantined() || !st.LastFailureAt.IsZero() || st.ConfigHash != "hash-b" {
		t.Fatalf("streak after change = %+v, want reset and stamped hash-b", st)
	}
	if states, _ := db.ListTaskFailureStates(ctx, ""); len(states) != 0 {
		t.Fatalf("a reset streak is still listed: %+v", states)
	}
	// A healthy TaskDef changing definition clears nothing worth reporting.
	if _, cleared, err := db.StampTaskConfigHash(ctx, "demo", "flaky", "hash-c", at); err != nil || cleared {
		t.Fatalf("healthy TaskDef change: cleared=%v err=%v, want false", cleared, err)
	}
}

func TestClearTaskFailureState(t *testing.T) {
	db := openMigrated(t, filepath.Join(t.TempDir(), "logs.sqlite"))
	ctx := context.Background()
	at := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

	if _, found, err := db.ClearTaskFailureState(ctx, "demo", "flaky"); err != nil || found {
		t.Fatalf("clearing nothing: found=%v err=%v", found, err)
	}
	finish(t, db, reserveRun(t, db, "k", at), model.RunFailed, at, 1)
	previous, found, err := db.ClearTaskFailureState(ctx, "demo", "flaky")
	if err != nil || !found || previous.ConsecutiveFailures != 1 || !previous.Quarantined() {
		t.Fatalf("clear = %+v found=%v err=%v, want the quarantined streak returned", previous, found, err)
	}
	if _, found, _ := db.GetTaskFailureState(ctx, "demo", "flaky"); found {
		t.Fatal("streak still stored after clear")
	}
}
