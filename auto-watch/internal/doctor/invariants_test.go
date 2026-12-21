package doctor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/runner"
	"github.com/mistakenot/auto-watch/internal/store"
)

// fakeSession is one session the fake Backend holds.
type fakeSession struct {
	owner string
	alive bool
}

// invFakeBackend is an in-memory Backend: sessions are keyed by name (also the
// Target), Probe says running for a live session and lost otherwise, and
// statusErr/listErr make the matching call fail.
type invFakeBackend struct {
	sessions    map[string]*fakeSession
	statusErr   error
	listErr     error
	stopped     []string
	statusCalls int
}

func (f *invFakeBackend) Name() string { return "fake" }
func (f *invFakeBackend) Start(context.Context, *backend.StartSpec) (backend.Binding, error) {
	return backend.Binding{}, errors.New("not used")
}

// Status is the daemon's call, which may clean up; the invariant check must
// use Probe instead, so Status only counts that it was called.
func (f *invFakeBackend) Status(ctx context.Context, binding backend.Binding, runDir string) (backend.Status, error) {
	f.statusCalls++
	return f.Probe(ctx, binding, runDir)
}

func (f *invFakeBackend) Probe(_ context.Context, binding backend.Binding, _ string) (backend.Status, error) {
	if f.statusErr != nil {
		return backend.Status{}, f.statusErr
	}
	if s, ok := f.sessions[binding.Target]; ok && s.alive {
		return backend.Status{State: backend.StatusRunning}, nil
	}
	return backend.Status{State: backend.StatusLost}, nil
}

func (f *invFakeBackend) Stop(_ context.Context, binding backend.Binding) error {
	f.stopped = append(f.stopped, binding.Target)
	return nil
}

func (f *invFakeBackend) Find(_ context.Context, name string) (backend.Binding, bool, error) {
	if _, ok := f.sessions[name]; ok {
		return backend.Binding{Manager: "fake", Target: name}, true, nil
	}
	return backend.Binding{}, false, nil
}

func (f *invFakeBackend) List(_ context.Context, owner string) ([]backend.Binding, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []backend.Binding
	for name, s := range f.sessions {
		if s.owner == owner {
			out = append(out, backend.Binding{Manager: "fake", Target: name})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Target < out[j].Target })
	return out, nil
}

// invWorld is a Host with one Project, a store and a fake Backend.
type invWorld struct {
	t        *testing.T
	project  string
	instance string
	fake     *invFakeBackend
	runsDir  string
}

const invProject = "demo"

func newInvWorld(t *testing.T) *invWorld {
	t.Helper()
	doctorHome(t)
	w := &invWorld{t: t, project: t.TempDir(), fake: &invFakeBackend{sessions: map[string]*fakeSession{}}}
	runsDir, err := config.RunsDir()
	if err != nil {
		t.Fatal(err)
	}
	w.runsDir = runsDir
	seedStore(t, func(db *store.Store) {
		id, err := db.InstanceID()
		if err != nil {
			t.Fatalf("instance id: %v", err)
		}
		w.instance = id
	})
	return w
}

func (w *invWorld) owner() string { return invProject + "@" + w.instance }

func (w *invWorld) with(fn func(*store.Store)) {
	w.t.Helper()
	path, err := config.DBPath()
	if err != nil {
		w.t.Fatal(err)
	}
	db, err := store.Open(path)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	fn(db)
}

// running inserts a running claude run started at startedAt with a live
// session, its run dir and its worktree, and returns its id.
func (w *invWorld) running(taskID string, startedAt time.Time) int64 {
	w.t.Helper()
	var id int64
	w.with(func(db *store.Store) {
		ctx := context.Background()
		var err error
		id, err = db.ReserveRun(ctx, &store.ReserveRunInput{
			ProjectID: invProject, ProjectPath: w.project, TriggerID: "cron", TriggerType: "cron",
			TaskID: taskID, TaskType: "claude", ResourceKey: "cron:" + taskID, StartedAt: startedAt,
		})
		if err != nil {
			w.t.Fatalf("reserve: %v", err)
		}
		name := runner.ScheduledRunName(id, taskID)
		runDir := filepath.Join(w.runsDir, strconv.FormatInt(id, 10))
		worktree := filepath.Join(config.WorktreesDir(w.project), name)
		mustMkdir(w.t, runDir)
		mustMkdir(w.t, worktree)
		if err := db.UpdateRunStarted(ctx, id, &store.RunStartUpdate{
			SessionName: name, RuntimeDir: runDir, WorktreePath: worktree, Backend: "fake", BackendTarget: name,
			DeadlineAt: startedAt.Add(2 * time.Hour),
		}); err != nil {
			w.t.Fatalf("start: %v", err)
		}
		w.fake.sessions[name] = &fakeSession{owner: w.owner(), alive: true}
	})
	return id
}

// finish moves a run to completed at completedAt, ending its session and
// leaving its worktree.
func (w *invWorld) finish(id int64, taskID string, completedAt time.Time) {
	w.t.Helper()
	w.with(func(db *store.Store) {
		if _, err := db.MarkRunTerminal(context.Background(), id, model.RunCompleted, nil, completedAt, ""); err != nil {
			w.t.Fatal(err)
		}
	})
	delete(w.fake.sessions, runner.ScheduledRunName(id, taskID))
}

func (w *invWorld) check(now time.Time) InvariantReport {
	w.t.Helper()
	return CheckInvariants(context.Background(), &InvariantOptions{
		Backends: backend.NewRegistry(w.fake),
		Now:      func() time.Time { return now },
	})
}

func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// codes returns the violation codes of a report.
func codes(r *InvariantReport) []string {
	out := []string{}
	for i := range r.Violations {
		out = append(out, r.Violations[i].Code)
	}
	return out
}

func wantOnly(t *testing.T, r *InvariantReport, code string) Violation {
	t.Helper()
	if got := codes(r); len(got) != 1 || got[0] != code {
		t.Fatalf("want exactly [%s], got %v\nreport: %+v", code, got, r)
	}
	if r.Status != InvariantViolated || !r.HasViolations() {
		t.Fatalf("status = %s, want violated", r.Status)
	}
	v := r.Violations[0]
	if v.Remediation == "" || v.Message == "" || v.Path == "" || v.Field == "" {
		t.Fatalf("violation is missing a field: %+v", v)
	}
	return v
}

func TestInvariantsCleanWorldReportsNone(t *testing.T) {
	w := newInvWorld(t)
	start := testNow.Add(-10 * time.Minute)
	w.running("live", start)
	// A finished run inside the worktree TTL may keep its worktree.
	done := w.running("done", start.Add(-time.Hour))
	w.finish(done, "done", start)

	r := w.check(testNow)
	if r.Status != InvariantOK || len(r.Violations) != 0 {
		t.Fatalf("clean world: status %s, violations %v", r.Status, codes(&r))
	}
	if len(r.Checks) != 7 {
		t.Fatalf("want 7 checks, got %d", len(r.Checks))
	}
	for _, c := range r.Checks {
		if c.Status != InvariantOK {
			t.Errorf("check %s = %s (%s)", c.Name, c.Status, c.Message)
		}
	}
}

func TestInvariantsNoStoreIsOK(t *testing.T) {
	doctorHome(t)
	r := CheckInvariants(context.Background(), &InvariantOptions{Backends: backend.NewRegistry(&invFakeBackend{}), Now: func() time.Time { return testNow }})
	if r.Status != InvariantOK {
		t.Fatalf("no store: status %s, %+v", r.Status, r.Checks)
	}
}

func TestInvariantsEndedSession(t *testing.T) {
	w := newInvWorld(t)
	id := w.running("lost", testNow.Add(-10*time.Minute))
	w.fake.sessions[runner.ScheduledRunName(id, "lost")].alive = false
	r := w.check(testNow)
	v := wantOnly(t, &r, CodeRunningSessionLost)
	if v.RunID == nil || *v.RunID != id || v.ProjectID != invProject || v.TaskID != "lost" {
		t.Fatalf("violation does not name the run: %+v", v)
	}
	// Liveness comes from the read-only Probe: Status may clean up a dead
	// session (tmux does), so it must never be called.
	if w.fake.statusCalls != 0 || len(w.fake.stopped) != 0 {
		t.Fatalf("Status calls %d, stops %v; want the read-only Probe only", w.fake.statusCalls, w.fake.stopped)
	}
}

func TestInvariantsEndedSessionInsideLostGraceIsOK(t *testing.T) {
	w := newInvWorld(t)
	id := w.running("young", testNow.Add(-30*time.Second))
	w.fake.sessions[runner.ScheduledRunName(id, "young")].alive = false
	if r := w.check(testNow); r.Status != InvariantOK {
		t.Fatalf("a run inside the lost grace is not a violation: %v", codes(&r))
	}
}

func TestInvariantsPastDeadline(t *testing.T) {
	w := newInvWorld(t)
	w.running("slow", testNow.Add(-3*time.Hour))
	r := w.check(testNow)
	wantOnly(t, &r, CodeRunningPastDeadline)
}

func TestInvariantsBackendErrorIsUnknownNotViolation(t *testing.T) {
	w := newInvWorld(t)
	w.running("flaky", testNow.Add(-10*time.Minute))
	w.fake.statusErr = errors.New("tmux: server hung")
	w.fake.listErr = errors.New("tmux: server hung")
	r := w.check(testNow)
	if len(r.Violations) != 0 || r.Status != InvariantUnknown || r.HasViolations() {
		t.Fatalf("want unknown with no violations, got %s %v", r.Status, codes(&r))
	}
	for _, c := range r.Checks {
		if (c.Name == checkRunningLive || c.Name == checkOrphanSessions) && c.Status != InvariantUnknown {
			t.Errorf("check %s = %s, want unknown", c.Name, c.Status)
		}
	}
}

func TestInvariantsStalePending(t *testing.T) {
	w := newInvWorld(t)
	w.with(func(db *store.Store) {
		if _, err := db.ReserveRun(context.Background(), &store.ReserveRunInput{
			ProjectID: invProject, ProjectPath: w.project, TriggerID: "cron", TriggerType: "cron",
			TaskID: "stuck", TaskType: "bash", ResourceKey: "cron:stuck", StartedAt: testNow.Add(-20 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	})
	r := w.check(testNow)
	wantOnly(t, &r, CodePendingStale)
}

func TestInvariantsOrphanSession(t *testing.T) {
	w := newInvWorld(t)
	w.running("live", testNow.Add(-10*time.Minute))
	w.fake.sessions["autowatch-run-99--gone"] = &fakeSession{owner: w.owner(), alive: true}
	// Another instance's session, and an untagged one, are not ours.
	w.fake.sessions["autowatch-run-98--other"] = &fakeSession{owner: invProject + "@ffffffffffffffff", alive: true}
	w.fake.sessions["autowatch-run-97--legacy"] = &fakeSession{owner: invProject, alive: true}
	r := w.check(testNow)
	v := wantOnly(t, &r, CodeOrphanSession)
	if v.Path != "fake:autowatch-run-99--gone" {
		t.Fatalf("orphan path = %s", v.Path)
	}
	if len(w.fake.stopped) != 0 {
		t.Fatalf("the check must be read-only, stopped %v", w.fake.stopped)
	}
}

func TestInvariantsPendingRunClaimsItsSession(t *testing.T) {
	w := newInvWorld(t)
	var id int64
	w.with(func(db *store.Store) {
		var err error
		id, err = db.ReserveRun(context.Background(), &store.ReserveRunInput{
			ProjectID: invProject, ProjectPath: w.project, TriggerID: "cron", TriggerType: "cron",
			TaskID: "starting", TaskType: "bash", ResourceKey: "cron:starting", StartedAt: testNow.Add(-time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		// Intent before effect: the Backend is on the row before Start.
		if err := db.RecordRunIntent(context.Background(), id, &store.RunIntent{Backend: "fake"}); err != nil {
			t.Fatal(err)
		}
	})
	w.fake.sessions[runner.ScheduledRunName(id, "starting")] = &fakeSession{owner: w.owner(), alive: true}
	if r := w.check(testNow); r.Status != InvariantOK {
		t.Fatalf("a pending run's session is not an orphan: %v", codes(&r))
	}
}

func TestInvariantsOrphanWorktree(t *testing.T) {
	w := newInvWorld(t)
	w.running("live", testNow.Add(-10*time.Minute))
	stray := filepath.Join(config.WorktreesDir(w.project), "autowatch-run-42--stray")
	mustMkdir(t, stray)
	r := w.check(testNow)
	if v := wantOnly(t, &r, CodeOrphanWorktree); v.Path != stray {
		t.Fatalf("orphan worktree path = %s", v.Path)
	}
}

func TestInvariantsOrphanRunDir(t *testing.T) {
	w := newInvWorld(t)
	w.running("live", testNow.Add(-10*time.Minute))
	mustMkdir(t, filepath.Join(w.runsDir, "4242"))
	mustMkdir(t, filepath.Join(w.runsDir, "not-a-run")) // ignored
	r := w.check(testNow)
	if v := wantOnly(t, &r, CodeOrphanRunDir); v.RunID == nil || *v.RunID != 4242 {
		t.Fatalf("orphan run dir violation: %+v", v)
	}
}

// gitCommitted makes dir a git repo with one commit and nothing uncommitted.
func gitCommitted(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = withoutGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// withoutGitEnv drops GIT_DIR and friends, which a pre-commit hook sets and
// which would point git at the outer repo.
func withoutGitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_DIR=") && !strings.HasPrefix(kv, "GIT_WORK_TREE=") && !strings.HasPrefix(kv, "GIT_INDEX_FILE=") {
			env = append(env, kv)
		}
	}
	return env
}

func TestInvariantsExpiredWorktree(t *testing.T) {
	w := newInvWorld(t)
	id := w.running("old", testNow.Add(-50*time.Hour))
	w.finish(id, "old", testNow.Add(-48*time.Hour))
	wt := filepath.Join(config.WorktreesDir(w.project), runner.ScheduledRunName(id, "old"))

	// A worktree git cannot read: the daemon keeps it, so it is unknown.
	r := w.check(testNow)
	if r.Status != InvariantUnknown || r.HasViolations() {
		t.Fatalf("an unreadable worktree is unknown, not violated: %s %v", r.Status, codes(&r))
	}

	// A clean worktree left past the TTL is the violation.
	gitCommitted(t, wt)
	r = w.check(testNow)
	wantOnly(t, &r, CodeExpiredWorktreeLeft)

	// A dirty worktree whose keep Event retention has pruned is kept, not left.
	if err := os.WriteFile(filepath.Join(wt, "work.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := w.check(testNow); r.Status != InvariantOK {
		t.Fatalf("a dirty worktree with no keep Event is not a violation: %v", codes(&r))
	}
	if err := os.Remove(filepath.Join(wt, "work.txt")); err != nil {
		t.Fatal(err)
	}

	// A worktree the daemon kept on purpose (uncommitted work) is not one.
	w.with(func(db *store.Store) {
		if _, err := db.InsertEvent(context.Background(), &store.EventInput{
			Timestamp: testNow, Level: "warn", EventType: "worktree_kept_dirty", ProjectID: invProject, TaskID: "old", RunID: &id,
		}); err != nil {
			t.Fatal(err)
		}
	})
	if r := w.check(testNow); r.Status != InvariantOK {
		t.Fatalf("a kept dirty worktree is not a violation: %v", codes(&r))
	}
}

// The store's unique index forbids two active runs per key, so the check is
// exercised on rows directly.
func TestInvariantsDuplicateActiveRun(t *testing.T) {
	runs := []model.RunRecord{
		{ID: 1, ProjectID: "p", TaskID: "t", ResourceKey: "k", State: model.RunRunning},
		{ID: 2, ProjectID: "p", TaskID: "t", ResourceKey: "k", State: model.RunPending},
		{ID: 3, ProjectID: "p", TaskID: "t", ResourceKey: "k", State: model.RunCompleted},
		{ID: 4, ProjectID: "p", TaskID: "t", ResourceKey: "other", State: model.RunRunning},
	}
	c := checkSingleActiveRun(runs)
	if c.Status != InvariantViolated || len(c.Violations) != 1 || c.Violations[0].Code != CodeDuplicateActiveRun || *c.Violations[0].RunID != 2 {
		t.Fatalf("duplicate active run: %+v", c)
	}
}
