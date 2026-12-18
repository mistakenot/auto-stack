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

// ownerOf is the owner tag the daemon over db starts and lists a Project's
// sessions under: the Project id scoped to the store's instance id.
func ownerOf(t *testing.T, db *store.Store, projectID string) string {
	t.Helper()
	id, err := db.InstanceID()
	if err != nil {
		t.Fatalf("InstanceID: %v", err)
	}
	return projectID + "@" + id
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
	held, err := b.List(ctx, ownerOf(t, db, "demo"))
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
			if held, _ := fake.List(ctx, ownerOf(t, db, "demo")); len(held) != 1 || held[0].Target != run.BackendTarget {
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
	if held, _ := fake.List(ctx, ownerOf(t, db, "demo")); len(held) != 0 {
		t.Fatalf("session left after the run was failed: %v", held)
	}
}

// TestReconcileOrphansStopsUnownedSessions: on startup a session this daemon
// instance started for a Project, with no active run pointing at it, is ended
// and logged, while a running run's session is left alone. Sessions that are
// not this instance's are never touched: one tagged by an older build (bare
// Project id), one of another instance, one of a Project no run names. The pass
// happens once.
func TestReconcileOrphansStopsUnownedSessions(t *testing.T) {
	db := newTestStore(t)
	ctx := context.Background()
	clk := newClock()
	fake := &backendtest.Fake{}
	registry := backend.NewRegistry(fake)
	owner := ownerOf(t, db, "demo")

	runID := dispatchBash(t, daemon.New(db, registry, nil, clk.now, nil), t.TempDir(), clk, model.TaskDef{Type: "bash", Command: "sleep 300"})
	live := getRun(t, db, runID).BackendTarget
	seed := func(name, owner string) {
		t.Helper()
		if _, err := fake.Start(ctx, &backend.StartSpec{Name: name, Owner: owner}); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	seed("autowatch-run-999--gone", owner)                      // ours, no row: the orphan
	seed("autowatch-run-7--legacy", "demo")                     // older build: no instance in the tag
	seed("autowatch-run-8--theirs", "demo@00000000deadbeef")    // another instance, same Project
	seed("autowatch-run-5--other", ownerOf(t, db, "elsewhere")) // a Project no run names

	svc := daemon.New(db, registry, nil, clk.now, nil)
	if err := svc.ReconcileOrphans(ctx); err != nil {
		t.Fatalf("ReconcileOrphans: %v", err)
	}
	held, _ := fake.List(ctx, owner)
	if len(held) != 1 || held[0].Target != live {
		t.Fatalf("held after reconcile = %v, want only the live run's %q", held, live)
	}
	for _, o := range []string{"demo", "demo@00000000deadbeef", ownerOf(t, db, "elsewhere")} {
		if kept, _ := fake.List(ctx, o); len(kept) != 1 {
			t.Fatalf("a session owned by %q was touched: %v", o, kept)
		}
	}
	if n := eventCount(t, db, "orphan_session_stopped"); n != 1 {
		t.Fatalf("orphan_session_stopped events = %d, want 1", n)
	}
	if got := getRun(t, db, runID).State; got != model.RunRunning {
		t.Fatalf("live run state = %s, want running", got)
	}

	// Once reconciled, later passes do nothing.
	stops := fake.StopCount()
	seed("autowatch-run-998--later", owner)
	if err := svc.ReconcileOrphans(ctx); err != nil {
		t.Fatalf("ReconcileOrphans again: %v", err)
	}
	if fake.StopCount() != stops {
		t.Fatalf("reconcile ran again after a clean pass")
	}
}

// movedTargetBackend is a Backend whose Target for a live run differs between
// Start and a later Find/List, as herdr's does when a run's pane is moved.
type movedTargetBackend struct{ *backendtest.Fake }

func (m movedTargetBackend) Start(ctx context.Context, spec *backend.StartSpec) (backend.Binding, error) {
	b, err := m.Fake.Start(ctx, spec)
	b.Target = "before-move:" + b.Target
	return b, err
}

// TestReconcileKeepsRunningRunWhoseTargetChanged: a running run also claims the
// session held under its name, so a session whose Target no longer equals the
// recorded Binding is not taken for an orphan and stopped.
func TestReconcileKeepsRunningRunWhoseTargetChanged(t *testing.T) {
	db := newTestStore(t)
	ctx := context.Background()
	clk := newClock()
	fake := &backendtest.Fake{}
	registry := backend.NewRegistry(movedTargetBackend{fake})
	runID := dispatchBash(t, daemon.New(db, registry, nil, clk.now, nil), t.TempDir(), clk, model.TaskDef{Type: "bash", Command: "sleep 300"})
	if got := getRun(t, db, runID).BackendTarget; !strings.HasPrefix(got, "before-move:") {
		t.Fatalf("recorded target = %q, test needs it to differ from the held one", got)
	}

	if err := daemon.New(db, registry, nil, clk.now, nil).ReconcileOrphans(ctx); err != nil {
		t.Fatalf("ReconcileOrphans: %v", err)
	}
	if fake.StopCount() != 0 {
		t.Fatalf("reconcile stopped a running run's session")
	}
	if held, _ := fake.List(ctx, ownerOf(t, db, "demo")); len(held) != 1 {
		t.Fatalf("held = %v, want the running run's session", held)
	}
}

// TestReconcileLeavesAnotherDaemonsSessionsAlone: two daemons with two stores
// know the same Project id and share one Backend. The second's startup
// reconcile and pending reap stop nothing of the first's, even though its own
// store has no row for those sessions and its run ids collide with the first's.
func TestReconcileLeavesAnotherDaemonsSessionsAlone(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	fake := &backendtest.Fake{}
	registry := backend.NewRegistry(fake)
	task := model.TaskDef{Type: "bash", Command: "sleep 300"}

	first := newTestStore(t)
	second := openCrashStore(t)
	if ownerOf(t, first, "demo") == ownerOf(t, second, "demo") {
		t.Fatalf("two stores share one instance id")
	}

	// The first daemon has a healthy running run: run 1 of Project demo.
	firstSvc := daemon.New(first, registry, nil, clk.now, nil)
	firstRun := dispatchBash(t, firstSvc, t.TempDir(), clk, task)
	firstTarget := getRun(t, first, firstRun).BackendTarget

	// The second daemon's own run 1 of the same TaskDef died right after
	// reserve: same run name as the first's live session, no session of its own.
	secondRun := crashDispatch(t, daemon.New(second, registry, nil, clk.now, nil), second, daemon.CrashAfterReserve, bashReserveInput(t.TempDir(), clk.now()), task)
	if secondRun != firstRun {
		t.Fatalf("test needs colliding run ids, got %d and %d", firstRun, secondRun)
	}

	secondSvc := daemon.New(second, registry, nil, clk.now, nil)
	if err := secondSvc.ReconcileOrphans(ctx); err != nil {
		t.Fatalf("second ReconcileOrphans: %v", err)
	}
	clk.advance(6 * time.Minute)
	if err := secondSvc.Reap(ctx); err != nil {
		t.Fatalf("second Reap: %v", err)
	}
	if got := fake.StopCount(); got != 0 {
		t.Fatalf("the second daemon stopped %d session(s); none were its own", got)
	}
	if held, _ := fake.List(ctx, ownerOf(t, first, "demo")); len(held) != 1 || held[0].Target != firstTarget {
		t.Fatalf("first daemon's sessions after the second's recovery = %v, want %q untouched", held, firstTarget)
	}
	if got := getRun(t, second, secondRun).State; got != model.RunFailed {
		t.Fatalf("second daemon's own pending run = %s, want failed", got)
	}
	for _, db := range []*store.Store{first, second} {
		if n := eventCount(t, db, "orphan_session_stopped") + eventCount(t, db, "pending_session_stopped"); n != 0 {
			t.Fatalf("%d sessions reported stopped, want none", n)
		}
	}
	// The first daemon still sees its run alive, and its own reconcile keeps it.
	if err := firstSvc.ReconcileOrphans(ctx); err != nil {
		t.Fatalf("first ReconcileOrphans: %v", err)
	}
	if err := firstSvc.Reap(ctx); err != nil {
		t.Fatalf("first Reap: %v", err)
	}
	if got := getRun(t, first, firstRun).State; got != model.RunRunning {
		t.Fatalf("first daemon's run = %s, want running", got)
	}
}

// TestStartNeverRunsOverAnotherDaemonsSession: a second daemon whose new run
// gets the same name as a live session of the first (run ids collide across
// stores) fails that start without calling Start or Stop, so the first's
// session is never replaced or cleared.
func TestStartNeverRunsOverAnotherDaemonsSession(t *testing.T) {
	ctx := context.Background()
	clk := newClock()
	fake := &backendtest.Fake{}
	registry := backend.NewRegistry(fake)
	task := model.TaskDef{Type: "bash", Command: "sleep 300"}

	first := newTestStore(t)
	second := openCrashStore(t)
	firstRun := dispatchBash(t, daemon.New(first, registry, nil, clk.now, nil), t.TempDir(), clk, task)

	secondRun, err := daemon.New(second, registry, nil, clk.now, nil).Dispatch(ctx, bashReserveInput(t.TempDir(), clk.now()), task)
	if err == nil || !strings.Contains(err.Error(), "not started by this watch instance") {
		t.Fatalf("second Dispatch error = %v, want a refusal naming the foreign session", err)
	}
	if secondRun != firstRun {
		t.Fatalf("test needs colliding run ids, got %d and %d", firstRun, secondRun)
	}
	if fake.StartCount() != 1 || fake.StopCount() != 0 {
		t.Fatalf("starts=%d stops=%d, want the first daemon's single Start and no Stop", fake.StartCount(), fake.StopCount())
	}
	if held, _ := fake.List(ctx, ownerOf(t, first, "demo")); len(held) != 1 {
		t.Fatalf("first daemon's session after the second's refused start = %v", held)
	}
	if got := getRun(t, second, secondRun).State; got != model.RunFailed {
		t.Fatalf("second daemon's run = %s, want failed", got)
	}
}

// TestReconcileOrphansRetriesAfterListFailure: a Backend that cannot be listed
// leaves the reconcile incomplete, so the next tick tries again; the warning
// for the same failure is logged once, not on every tick.
func TestReconcileOrphansRetriesAfterListFailure(t *testing.T) {
	db := newTestStore(t)
	ctx := context.Background()
	clk := newClock()
	fake := &backendtest.Fake{}
	registry := backend.NewRegistry(fake)
	owner := ownerOf(t, db, "demo")
	runID := dispatchBash(t, daemon.New(db, registry, nil, clk.now, nil), t.TempDir(), clk, model.TaskDef{Type: "bash", Command: "sleep 300"})
	if _, err := fake.Start(ctx, &backend.StartSpec{Name: "autowatch-run-999--gone", Owner: owner}); err != nil {
		t.Fatalf("seed orphan: %v", err)
	}

	svc := daemon.New(db, registry, nil, clk.now, nil)
	fake.SetListErr(errors.New("manager down"))
	for range 3 {
		if err := svc.ReconcileOrphans(ctx); err != nil {
			t.Fatalf("ReconcileOrphans must contain a List failure, got %v", err)
		}
	}
	if n := eventCount(t, db, "system_warning"); n != 1 {
		t.Fatalf("system_warning events after 3 incomplete passes = %d, want 1", n)
	}
	fake.SetListErr(nil)
	if held, _ := fake.List(ctx, owner); len(held) != 2 {
		t.Fatalf("held = %v, want both sessions untouched while List fails", held)
	}
	if err := svc.ReconcileOrphans(ctx); err != nil {
		t.Fatalf("ReconcileOrphans: %v", err)
	}
	held, _ := fake.List(ctx, owner)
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
	if held, err := tm.List(ctx, ownerOf(t, db, "demo")); err != nil || len(held) != 0 {
		t.Fatalf("tmux still holds sessions for the Project: %v (err=%v)", held, err)
	}
	if got := getRun(t, db, runID).State; got != model.RunFailed {
		t.Fatalf("run state = %s, want failed", got)
	}
}
