package daemon_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-shared/backend/backendtest"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/runner"
	"github.com/mistakenot/auto-watch/internal/store"
	"github.com/mistakenot/auto-watch/internal/testutil"
)

// crashPoints are the named points in startWorker, in the order a claude run
// reaches them.
var crashPoints = []string{
	daemon.CrashAfterReserve,
	daemon.CrashAfterIntent,
	daemon.CrashAfterWorktreeCreate,
	daemon.CrashAfterSessionStart,
	daemon.CrashBeforeRowUpdate,
}

// sessionStartedBy reports whether a start that died at point had already
// launched its session.
func sessionStartedBy(point string) bool {
	return point == daemon.CrashAfterSessionStart || point == daemon.CrashBeforeRowUpdate
}

type crashed struct{ point string }

// crashDispatch dispatches a run on svc and kills the start at the named crash
// point: the hook panics, so not one more instruction of the start (or of
// Dispatch's own failure handling) runs, exactly as when the daemon dies there.
// It returns the reserved run's id.
func crashDispatch(t *testing.T, svc *daemon.Service, db *store.Store, point string, in *store.ReserveRunInput, task model.TaskDef) int64 {
	t.Helper()
	svc.SetCrashHook(func(p string) {
		if p == point {
			panic(crashed{p})
		}
	})
	func() {
		defer func() {
			r := recover()
			if r == nil {
				t.Fatalf("start did not reach crash point %q", point)
			}
			if c, ok := r.(crashed); !ok || c.point != point {
				panic(r)
			}
		}()
		_, _ = svc.Dispatch(context.Background(), in, task)
	}()
	runs, err := db.ListRunsFiltered(context.Background(), nil)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("want exactly one reserved run after the crash, got %d", len(runs))
	}
	if runs[0].State != model.RunPending {
		t.Fatalf("run state after crash at %s = %s, want pending", point, runs[0].State)
	}
	return runs[0].ID
}

func openCrashStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "logs.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func claudeReserveInput(repo string, now time.Time) *store.ReserveRunInput {
	return &store.ReserveRunInput{
		ProjectID: "demo", ProjectPath: repo, TriggerID: "daily", TriggerType: "cron",
		TaskID: "review", TaskType: "claude", ResourceKey: "cron:daily", StartedAt: now,
	}
}

func eventCount(t *testing.T, db *store.Store, eventType string) int {
	t.Helper()
	n, err := db.CountEventsByType(context.Background(), eventType)
	if err != nil {
		t.Fatalf("count %s events: %v", eventType, err)
	}
	return n
}

// worktreeCount is the number of worktrees git knows for repo, the primary
// checkout included.
func worktreeCount(t *testing.T, repo string) int {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain").Output()
	if err != nil {
		t.Fatalf("git worktree list: %v", err)
	}
	return strings.Count(string(out), "worktree ")
}

// assertNoOrphan is the invariant check after a restart: exactly one run, it is
// terminal (failed), no Backend session is held for the Project, and no
// worktree is left behind.
func assertNoOrphan(t *testing.T, db *store.Store, b backend.Backend, repo string, runID int64) {
	t.Helper()
	ctx := context.Background()
	runs, err := db.ListRunsFiltered(ctx, nil)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs) != 1 || runs[0].ID != runID {
		t.Fatalf("want exactly run %d, got %d runs", runID, len(runs))
	}
	if runs[0].State != model.RunFailed {
		t.Fatalf("run state = %s, want failed", runs[0].State)
	}
	held, err := b.List(ctx, "demo")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(held) != 0 {
		t.Fatalf("orphan sessions left: %v", held)
	}
	if _, found, err := b.Find(ctx, runner.ScheduledRunName(runID, runs[0].TaskID)); err != nil || found {
		t.Fatalf("run's session still found (found=%v err=%v)", found, err)
	}
	if n := worktreeCount(t, repo); n != 1 {
		t.Fatalf("git knows %d worktrees, want only the primary checkout", n)
	}
	if wt := runs[0].WorktreePath; wt != "" {
		if _, err := os.Stat(wt); !os.IsNotExist(err) {
			t.Fatalf("worktree %s still on disk (stat err=%v)", wt, err)
		}
	}
}

// TestCrashDuringStartLeavesNoOrphan kills a claude run's start at every named
// crash point, restarts the daemon (a fresh Service over the same store and
// Backend) and checks that recovery ends the session and the worktree before
// failing the run: one terminal run, no orphan.
func TestCrashDuringStartLeavesNoOrphan(t *testing.T) {
	for _, point := range crashPoints {
		t.Run(point, func(t *testing.T) {
			env := testutil.NewEnv(t)
			repo := env.NewRepo("demo")
			db := openCrashStore(t)
			ctx := context.Background()
			clk := newClock()
			fake := &backendtest.Fake{}
			registry := backend.NewRegistry(fake)
			task := model.TaskDef{Type: "claude", Prompt: "review the docs"}

			runID := crashDispatch(t, daemon.New(db, registry, nil, clk.now, nil), db, point, claudeReserveInput(repo, clk.now()), task)

			// What the crash left behind.
			wantSession := sessionStartedBy(point)
			if _, found, _ := fake.Find(ctx, runner.ScheduledRunName(runID, "review")); found != wantSession {
				t.Fatalf("session live after crash = %v, want %v", found, wantSession)
			}
			run := getRun(t, db, runID)
			if point != daemon.CrashAfterReserve {
				// Intent is on the row before any effect exists.
				if run.SessionName != runner.ScheduledRunName(runID, "review") || run.WorktreePath == "" || run.RuntimeDir == "" || run.Backend != fake.Name() {
					t.Fatalf("intent not recorded before the effect: %+v", run)
				}
			}

			// Restart. Under the 5 minute pending grace nothing is touched: the
			// startup reconcile leaves a pending run's session to Reap.
			restarted := daemon.New(db, registry, nil, clk.now, nil)
			if err := restarted.ReconcileOrphans(ctx); err != nil {
				t.Fatalf("ReconcileOrphans: %v", err)
			}
			if err := restarted.Reap(ctx); err != nil {
				t.Fatalf("Reap: %v", err)
			}
			if got := getRun(t, db, runID).State; got != model.RunPending {
				t.Fatalf("run state inside the pending grace = %s, want pending", got)
			}
			if n := eventCount(t, db, "orphan_session_stopped"); n != 0 {
				t.Fatalf("reconcile stopped a pending run's session (%d orphan events)", n)
			}

			clk.advance(6 * time.Minute)
			if err := restarted.Reap(ctx); err != nil {
				t.Fatalf("Reap past the grace: %v", err)
			}
			assertNoOrphan(t, db, fake, repo, runID)
			wantStops := 0
			if wantSession {
				wantStops = 1
			}
			if n := eventCount(t, db, "pending_session_stopped"); n != wantStops {
				t.Fatalf("pending_session_stopped events = %d, want %d", n, wantStops)
			}
			if got := fake.StartCount(); wantSession && got != 1 || !wantSession && got != 0 {
				t.Fatalf("Start called %d times", got)
			}

			// A further tick's worth of recovery changes nothing.
			if err := restarted.Reap(ctx); err != nil {
				t.Fatalf("second Reap: %v", err)
			}
			assertNoOrphan(t, db, fake, repo, runID)
			if n := eventCount(t, db, "task_failed"); n != 1 {
				t.Fatalf("task_failed events = %d, want exactly 1", n)
			}
		})
	}
}

// TestStartWorkerIsSafeToRepeat kills a start at every crash point and then
// runs the same start again: the existing worktree and the existing session are
// taken as done, so the run ends up running on one session and one worktree,
// started exactly once, with the Session id the first attempt recorded.
func TestStartWorkerIsSafeToRepeat(t *testing.T) {
	for _, point := range crashPoints {
		t.Run(point, func(t *testing.T) {
			env := testutil.NewEnv(t)
			repo := env.NewRepo("demo")
			db := openCrashStore(t)
			ctx := context.Background()
			clk := newClock()
			fake := &backendtest.Fake{}
			registry := backend.NewRegistry(fake)
			task := model.TaskDef{Type: "claude", Prompt: "review the docs"}

			runID := crashDispatch(t, daemon.New(db, registry, nil, clk.now, nil), db, point, claudeReserveInput(repo, clk.now()), task)
			intended := getRun(t, db, runID).AgentSessionID

			if err := daemon.New(db, registry, nil, clk.now, nil).StartWorkerAgain(ctx, runID, task); err != nil {
				t.Fatalf("repeated start failed: %v", err)
			}
			run := getRun(t, db, runID)
			if run.State != model.RunRunning {
				t.Fatalf("run state after repeat = %s, want running", run.State)
			}
			if got := fake.StartCount(); got != 1 {
				t.Fatalf("Start called %d times across both attempts, want 1", got)
			}
			if held, _ := fake.List(ctx, "demo"); len(held) != 1 || held[0].Target != run.BackendTarget {
				t.Fatalf("held sessions = %v, want only the run's %q", held, run.BackendTarget)
			}
			if n := worktreeCount(t, repo); n != 2 {
				t.Fatalf("git knows %d worktrees, want the primary checkout plus one", n)
			}
			if intended != "" && run.AgentSessionID != intended {
				t.Fatalf("agent_session_id changed on repeat: %q -> %q", intended, run.AgentSessionID)
			}
			if n := eventCount(t, db, "worktree_created"); n != 1 {
				t.Fatalf("worktree_created events = %d, want 1", n)
			}
		})
	}
}

// TestPendingRunKeptWhileSessionCannotBeStopped: when the session of a stale
// pending run cannot be confirmed gone, the run stays pending (so the TaskDef
// is not dispatched again beside it) and is failed once Stop succeeds.
func TestPendingRunKeptWhileSessionCannotBeStopped(t *testing.T) {
	db := newTestStore(t)
	ctx := context.Background()
	clk := newClock()
	fake := &backendtest.Fake{}
	registry := backend.NewRegistry(fake)
	task := model.TaskDef{Type: "bash", Command: "sleep 300"}
	runID := crashDispatch(t, daemon.New(db, registry, nil, clk.now, nil), db, daemon.CrashAfterSessionStart, bashReserveInput(t.TempDir(), clk.now()), task)

	svc := daemon.New(db, registry, nil, clk.now, nil)
	clk.advance(6 * time.Minute)
	fake.SetStopErr(errors.New("manager wedged"))
	for range 2 {
		if err := svc.Reap(ctx); err != nil {
			t.Fatalf("Reap: %v", err)
		}
	}
	if got := getRun(t, db, runID).State; got != model.RunPending {
		t.Fatalf("run state while Stop fails = %s, want pending", got)
	}
	if n := eventCount(t, db, "system_warning"); n != 1 {
		t.Fatalf("system_warning events = %d, want one (warned once, not per tick)", n)
	}

	fake.SetStopErr(nil)
	if err := svc.Reap(ctx); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if got := getRun(t, db, runID).State; got != model.RunFailed {
		t.Fatalf("run state once Stop succeeds = %s, want failed", got)
	}
	if held, _ := fake.List(ctx, "demo"); len(held) != 0 {
		t.Fatalf("session left after the run was failed: %v", held)
	}
}

// TestReconcileOrphansStopsUnownedSessions: on startup a session the Backend
// holds for a Project with no active run pointing at it is ended and logged,
// while a running run's session is left alone. The pass happens once.
func TestReconcileOrphansStopsUnownedSessions(t *testing.T) {
	db := newTestStore(t)
	ctx := context.Background()
	clk := newClock()
	fake := &backendtest.Fake{}
	registry := backend.NewRegistry(fake)

	// A live run, and a session of the same Project no run row points at.
	runID := dispatchBash(t, daemon.New(db, registry, nil, clk.now, nil), t.TempDir(), clk, model.TaskDef{Type: "bash", Command: "sleep 300"})
	live := getRun(t, db, runID).BackendTarget
	if _, err := fake.Start(ctx, &backend.StartSpec{Name: "autowatch-run-999--gone", Owner: "demo"}); err != nil {
		t.Fatalf("seed orphan: %v", err)
	}
	// Another Project's session is not this reconcile's to judge: no run names it.
	if _, err := fake.Start(ctx, &backend.StartSpec{Name: "autowatch-run-5--other", Owner: "elsewhere"}); err != nil {
		t.Fatalf("seed foreign: %v", err)
	}

	svc := daemon.New(db, registry, nil, clk.now, nil)
	if err := svc.ReconcileOrphans(ctx); err != nil {
		t.Fatalf("ReconcileOrphans: %v", err)
	}
	held, _ := fake.List(ctx, "demo")
	if len(held) != 1 || held[0].Target != live {
		t.Fatalf("held after reconcile = %v, want only the live run's %q", held, live)
	}
	if other, _ := fake.List(ctx, "elsewhere"); len(other) != 1 {
		t.Fatalf("an unknown Project's session was touched: %v", other)
	}
	if n := eventCount(t, db, "orphan_session_stopped"); n != 1 {
		t.Fatalf("orphan_session_stopped events = %d, want 1", n)
	}
	if got := getRun(t, db, runID).State; got != model.RunRunning {
		t.Fatalf("live run state = %s, want running", got)
	}

	// Once reconciled, later passes do nothing.
	stops := fake.StopCount()
	if _, err := fake.Start(ctx, &backend.StartSpec{Name: "autowatch-run-998--later", Owner: "demo"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := svc.ReconcileOrphans(ctx); err != nil {
		t.Fatalf("ReconcileOrphans again: %v", err)
	}
	if fake.StopCount() != stops {
		t.Fatalf("reconcile ran again after a clean pass")
	}
}

// TestReconcileOrphansRetriesAfterListFailure: a Backend that cannot be listed
// leaves the reconcile incomplete, so the next tick tries again.
func TestReconcileOrphansRetriesAfterListFailure(t *testing.T) {
	db := newTestStore(t)
	ctx := context.Background()
	clk := newClock()
	fake := &backendtest.Fake{}
	registry := backend.NewRegistry(fake)
	runID := dispatchBash(t, daemon.New(db, registry, nil, clk.now, nil), t.TempDir(), clk, model.TaskDef{Type: "bash", Command: "sleep 300"})
	if _, err := fake.Start(ctx, &backend.StartSpec{Name: "autowatch-run-999--gone", Owner: "demo"}); err != nil {
		t.Fatalf("seed orphan: %v", err)
	}

	svc := daemon.New(db, registry, nil, clk.now, nil)
	fake.SetListErr(errors.New("manager down"))
	if err := svc.ReconcileOrphans(ctx); err != nil {
		t.Fatalf("ReconcileOrphans must contain a List failure, got %v", err)
	}
	fake.SetListErr(nil)
	if held, _ := fake.List(ctx, "demo"); len(held) != 2 {
		t.Fatalf("held = %v, want both sessions untouched while List fails", held)
	}
	if err := svc.ReconcileOrphans(ctx); err != nil {
		t.Fatalf("ReconcileOrphans: %v", err)
	}
	held, _ := fake.List(ctx, "demo")
	if len(held) != 1 || held[0].Target != getRun(t, db, runID).BackendTarget {
		t.Fatalf("held after retry = %v, want only the live run's session", held)
	}
}

// TestCrashAfterSessionStartRealTmux drives the same recovery through the real
// tmux adapter on a PRIVATE server (TMUX cleared, TMUX_TMPDIR private): a start
// killed after the session went live leaves a real session running `sleep`,
// which Reap finds by name, kills, and only then fails the run.
func TestCrashAfterSessionStartRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	env := testutil.NewEnv(t)
	env.PrivateTmux()
	db := openCrashStore(t)
	ctx := context.Background()
	clk := newClock()
	tm := &backend.Tmux{}
	registry := backend.NewRegistry(tm)
	task := model.TaskDef{Type: "bash", Command: "sleep 300"}

	runID := crashDispatch(t, daemon.New(db, registry, nil, clk.now, nil), db, daemon.CrashAfterSessionStart, bashReserveInput(t.TempDir(), clk.now()), task)
	name := runner.ScheduledRunName(runID, "run-etl")
	if _, found, err := tm.Find(ctx, name); err != nil || !found {
		t.Fatalf("crashed start left no tmux session (found=%v err=%v)", found, err)
	}

	restarted := daemon.New(db, registry, nil, clk.now, nil)
	if err := restarted.ReconcileOrphans(ctx); err != nil {
		t.Fatalf("ReconcileOrphans: %v", err)
	}
	if _, found, _ := tm.Find(ctx, name); !found {
		t.Fatalf("startup reconcile killed a pending run's session")
	}
	clk.advance(6 * time.Minute)
	if err := restarted.Reap(ctx); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if _, found, err := tm.Find(ctx, name); err != nil || found {
		t.Fatalf("session survived the pending reap (found=%v err=%v)", found, err)
	}
	if held, err := tm.List(ctx, "demo"); err != nil || len(held) != 0 {
		t.Fatalf("tmux still holds sessions for the Project: %v (err=%v)", held, err)
	}
	if got := getRun(t, db, runID).State; got != model.RunFailed {
		t.Fatalf("run state = %s, want failed", got)
	}
}
