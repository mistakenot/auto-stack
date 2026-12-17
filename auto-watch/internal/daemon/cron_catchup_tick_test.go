package daemon_test

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-shared/backend/backendtest"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/store"
	"github.com/mistakenot/auto-watch/internal/testutil"
)

// catchUpEvents returns the trigger_catch_up events, oldest first.
func catchUpEvents(t *testing.T, db *store.Store) []model.EventRecord {
	t.Helper()
	events, err := db.ListEvents(context.Background(), &store.EventFilter{Limit: 200})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	var out []model.EventRecord
	for i := range events {
		if events[i].EventType == "trigger_catch_up" {
			out = append(out, events[i])
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// A plain cron Trigger whose due minute passes with no tick on it (the daemon
// was down or busy) fires once on the next tick and says so; however many due
// minutes were missed, it is still one fire.
func TestPlainCronCatchesUpOnceAfterMissedDueMinute(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repoRoot := t.TempDir()
	cfg := `{"id":"demo",
"tasks":{"nightly":{"type":"bash","command":"echo n"}},
"triggers":{"daily":{"type":"cron","when":"0 12 * * *","tasks":["nightly"]}}}`
	db := cursorEnv(t, repoRoot, cfg)
	ctx := context.Background()

	current := time.Date(2026, 7, 6, 11, 0, 0, 0, time.Local)
	svc := daemon.New(db, backend.NewRegistry(backendtest.New(0)), nil, func() time.Time { return current }, nil)
	tick := func(at time.Time, wantRuns, wantCatchUps int) {
		t.Helper()
		current = at
		if err := svc.Tick(ctx); err != nil {
			t.Fatalf("tick at %s: %v", at.Format(time.RFC3339), err)
		}
		svc.WaitWorkers()
		if err := svc.Reap(ctx); err != nil {
			t.Fatalf("reap at %s: %v", at.Format(time.RFC3339), err)
		}
		if n := len(runsForTask(t, db, "nightly")); n != wantRuns {
			t.Fatalf("at %s: %d runs, want %d", at.Format(time.RFC3339), n, wantRuns)
		}
		if n := len(catchUpEvents(t, db)); n != wantCatchUps {
			t.Fatalf("at %s: %d trigger_catch_up events, want %d: %+v", at.Format(time.RFC3339), n, wantCatchUps, catchUpEvents(t, db))
		}
	}
	day := func(d, hour, minute int) time.Time { return time.Date(2026, 7, d, hour, minute, 0, 0, time.Local) }

	// First evaluation, an hour before the due minute: nothing fires.
	tick(day(6, 11, 0), 0, 0)
	// No tick lands on 12:00. The first one after it fires the Trigger once.
	tick(day(6, 12, 3), 1, 1)
	tick(day(6, 12, 4), 1, 1)
	// The next day's tick lands on the due minute: an ordinary fire.
	tick(day(7, 12, 0), 2, 1)
	tick(day(7, 12, 0), 2, 1)
	// Down for three days: three due minutes missed, one fire, flagged stale.
	tick(day(10, 15, 0), 3, 2)
	tick(day(10, 15, 1), 3, 2)

	events := catchUpEvents(t, db)
	if events[0].Level != "info" || events[1].Level != "warn" {
		t.Fatalf("want an info catch-up then a warn stale catch-up, got %+v", events)
	}
	state, err := db.GetTriggerState(ctx, "demo", "daily")
	if err != nil {
		t.Fatalf("GetTriggerState: %v", err)
	}
	if want := day(10, 12, 0); !state.LastDueMinute.Equal(want) {
		t.Fatalf("last_due_minute = %s, want the latest due minute %s", state.LastDueMinute, want)
	}
}

// A Trigger that has never been evaluated does not fire for a due minute that
// passed before the daemon first saw it.
func TestPlainCronFirstEvaluationDoesNotFireForThePast(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repoRoot := t.TempDir()
	cfg := `{"id":"demo",
"tasks":{"nightly":{"type":"bash","command":"echo n"}},
"triggers":{"daily":{"type":"cron","when":"0 12 * * *","tasks":["nightly"]}}}`
	db := cursorEnv(t, repoRoot, cfg)
	ctx := context.Background()

	current := time.Date(2026, 7, 6, 12, 30, 0, 0, time.Local)
	svc := daemon.New(db, backend.NewRegistry(backendtest.New(0)), nil, func() time.Time { return current }, nil)
	for range 2 {
		if err := svc.Tick(ctx); err != nil {
			t.Fatalf("tick: %v", err)
		}
		svc.WaitWorkers()
		current = current.Add(time.Minute)
	}
	if n := len(runsForTask(t, db, "nightly")); n != 0 {
		t.Fatalf("first evaluation after the due minute dispatched %d runs, want 0", n)
	}
	if n := len(catchUpEvents(t, db)); n != 0 {
		t.Fatalf("want no trigger_catch_up event, got %d", n)
	}
}

// only_if_branch_changed keeps its meaning at a catch-up tick: the branch is
// compared with last_branch_sha then, and an unchanged branch fires nothing.
func TestBranchChangedCronCatchUpStillChecksBranch(t *testing.T) {
	env := testutil.NewEnv(t)
	repoRoot := env.NewRepo("demo")
	cfg := `{"id":"demo",
"tasks":{"run-etl":{"type":"bash","command":"echo ok"}},
"triggers":{"daily":{"type":"cron","when":"0 10 * * *","onlyIfBranchHasChanged":"main","tasks":["run-etl"]}}}`
	db := cursorEnv(t, repoRoot, cfg)
	ctx := context.Background()

	current := time.Date(2026, 3, 20, 10, 0, 0, 0, time.Local)
	svc := daemon.New(db, completingRegistry(), nil, func() time.Time { return current }, nil)
	tick := func(at time.Time, wantRuns, wantCatchUps int) {
		t.Helper()
		current = at
		if err := svc.Tick(ctx); err != nil {
			t.Fatalf("tick at %s: %v", at.Format(time.RFC3339), err)
		}
		svc.WaitWorkers()
		if err := svc.Reap(ctx); err != nil {
			t.Fatalf("reap at %s: %v", at.Format(time.RFC3339), err)
		}
		if n := len(runsForTask(t, db, "run-etl")); n != wantRuns {
			t.Fatalf("at %s: %d runs, want %d", at.Format(time.RFC3339), n, wantRuns)
		}
		if n := len(catchUpEvents(t, db)); n != wantCatchUps {
			t.Fatalf("at %s: %d trigger_catch_up events, want %d", at.Format(time.RFC3339), n, wantCatchUps)
		}
	}
	start := current

	// On time, first sight of the branch: fires.
	tick(start, 1, 0)
	// The next due minute is missed and the branch has not moved: no fire, and
	// no catch-up event either, on this tick or the next.
	tick(start.Add(24*time.Hour+5*time.Minute), 1, 0)
	tick(start.Add(24*time.Hour+6*time.Minute), 1, 0)
	// The branch moves; the due minute after that is missed too. The catch-up
	// tick sees the change and fires once.
	env.CommitFile(repoRoot, "notes.txt", "changed\n", "second")
	tick(start.Add(24*time.Hour+7*time.Minute), 1, 0)
	tick(start.Add(48*time.Hour+9*time.Minute), 2, 1)
	tick(start.Add(48*time.Hour+10*time.Minute), 2, 1)

}
