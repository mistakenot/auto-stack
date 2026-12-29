package daemon_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-shared/backend/backendtest"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/testutil"
)

// stubUnshare puts an `unshare` on PATH that satisfies the launcher's probe, so
// a test of what the daemon does around a readonly run needs no kernel support.
// It enforces nothing: that is what e2e/readonly_test.go covers.
func stubUnshare(env *testutil.Env) {
	env.WriteExecutable("unshare", "#!/bin/sh\n: > writable/probe\n")
}

func gitIn(t *testing.T, repo string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func assertNoWorktree(t *testing.T, repo string) {
	t.Helper()
	if n := worktreeCount(t, repo); n != 1 {
		t.Fatalf("git knows %d worktrees, want only the primary checkout", n)
	}
	if _, err := os.Stat(filepath.Join(repo, ".auto", "watch", "worktrees")); !os.IsNotExist(err) {
		t.Fatalf("a worktrees dir was created (stat err %v)", err)
	}
}

// TestReadonlyRunStartsInPrimaryCheckout: a readonly run works in the Project's
// primary checkout through the read-only launcher, creates and records no
// worktree, and leaves a record of readonly and its writable folders. The
// checkout may be dirty.
func TestReadonlyRunStartsInPrimaryCheckout(t *testing.T) {
	env := testutil.NewEnv(t)
	stubUnshare(env)
	repo := env.NewRepo("demo")
	env.WriteFile(repo, "docs/reports/draft.md", "uncommitted\n")
	db := openCrashStore(t)
	ctx := context.Background()
	clk := newClock()
	fake := &backendtest.Fake{}
	svc := daemon.New(db, backend.NewRegistry(fake), nil, clk.now, nil)

	task := model.TaskDef{Type: "claude", Prompt: "/triage", Readonly: true, Writable: []string{"docs/reports"}}
	runID, err := svc.Dispatch(ctx, claudeReserveInput(repo, clk.now()), task)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	run := getRun(t, db, runID)
	if run.State != model.RunRunning || run.WorktreePath != "" || run.Branch != "main" || run.AgentSessionID == "" {
		t.Fatalf("run = %+v, want running on main with a Session id and no worktree", run)
	}
	assertNoWorktree(t, repo)

	starts := fake.Starts()
	if len(starts) != 1 || starts[0].WorkDir != repo || starts[0].ProjectPath != repo {
		t.Fatalf("starts = %+v, want one in the primary checkout %s", starts, repo)
	}
	script, err := os.ReadFile(starts[0].LaunchScript)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"unshare --user --map-root-user --mount", "docs/reports", run.AgentSessionID} {
		if !strings.Contains(string(script), want) {
			t.Errorf("launch script lacks %q:\n%s", want, script)
		}
	}

	meta, found, err := db.RunEventMetadata(ctx, runID, "task_reserved")
	if err != nil || !found {
		t.Fatalf("task_reserved metadata: found %v, err %v", found, err)
	}
	if meta["readonly"] != true || !reflect.DeepEqual(meta["writable"], []any{"docs/reports"}) {
		t.Fatalf("task_reserved metadata = %v, want readonly and its writable folder", meta)
	}

	// Reap, the worktree TTL and retention all accept a claude run that has no
	// worktree, and none of them touches the checkout.
	if err := os.WriteFile(filepath.Join(run.RuntimeDir, backend.ExitCodeFile), []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := svc.Reap(ctx); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if got := getRun(t, db, runID).State; got != model.RunCompleted {
		t.Fatalf("state after Reap = %s, want completed", got)
	}
	for _, age := range []time.Duration{25 * time.Hour, 60 * 24 * time.Hour} {
		clk.advance(age)
		if err := svc.Clean(ctx, false); err != nil {
			t.Fatalf("Clean after %s: %v", age, err)
		}
	}
	if exists, err := db.RunExists(ctx, runID); err != nil || exists {
		t.Fatalf("run row still there after retention (exists %v, err %v)", exists, err)
	}
	if n := eventCount(t, db, "system_warning") + eventCount(t, db, "worktree_kept_dirty"); n != 0 {
		t.Fatalf("%d warnings, want none", n)
	}
	if _, err := os.Stat(filepath.Join(repo, "docs", "reports", "draft.md")); err != nil {
		t.Fatalf("the primary checkout was changed: %v", err)
	}
}

// TestReadonlyStartFailures: each check that fails before launch is a
// start_failed run whose error names the problem. Nothing is started, and there
// is no fallback to a worktree.
func TestReadonlyStartFailures(t *testing.T) {
	cases := []struct {
		name     string
		writable []string
		setup    func(t *testing.T, env *testutil.Env, repo string) (projectPath string)
		want     []string
	}{
		{"another branch", nil, func(t *testing.T, _ *testutil.Env, repo string) string {
			gitIn(t, repo, "switch", "-q", "-c", "feature")
			return repo
		}, []string{`"feature"`, `"main"`, "git -C"}},
		{"detached HEAD", nil, func(t *testing.T, _ *testutil.Env, repo string) string {
			gitIn(t, repo, "switch", "-q", "--detach")
			return repo
		}, []string{"detached HEAD", `"main"`}},
		{"writable folder missing", []string{"docs/reports"}, nil, []string{`"docs/reports"`, "does not exist", "create it"}},
		{"writable is a file", []string{"README.md"}, nil, []string{`"README.md"`, "not a folder"}},
		{"writable has a line break", []string{"docs\nx"}, nil, []string{`"docs\nx"`, "line break"}},
		{"linked worktree", nil, func(t *testing.T, _ *testutil.Env, repo string) string {
			linked := filepath.Join(t.TempDir(), "linked")
			gitIn(t, repo, "worktree", "add", "-q", linked, "-b", "other")
			return linked
		}, []string{"primary checkout"}},
		{"no namespaces", nil, func(_ *testing.T, env *testutil.Env, repo string) string {
			env.WriteExecutable("unshare", "#!/bin/sh\necho 'unshare: not permitted' >&2\nexit 1\n")
			return repo
		}, []string{"unshare: not permitted", "user"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testutil.NewEnv(t)
			stubUnshare(env)
			repo := env.NewRepo("demo")
			if tc.setup != nil {
				repo = tc.setup(t, env, repo)
			}
			worktrees := worktreeCount(t, repo)
			db := openCrashStore(t)
			clk := newClock()
			fake := &backendtest.Fake{}
			svc := daemon.New(db, backend.NewRegistry(fake), nil, clk.now, nil)

			runID, err := svc.Dispatch(context.Background(), claudeReserveInput(repo, clk.now()),
				model.TaskDef{Type: "claude", Prompt: "/triage", Readonly: true, Writable: tc.writable})
			if err == nil {
				t.Fatal("Dispatch succeeded, want a start failure")
			}
			run := getRun(t, db, runID)
			if run.State != model.RunFailed || run.FailureReason != "start_failed" || run.WorktreePath != "" {
				t.Fatalf("run = %+v, want failed start_failed with no worktree", run)
			}
			for _, want := range tc.want {
				if !strings.Contains(run.ErrorMessage, want) {
					t.Errorf("error %q lacks %q", run.ErrorMessage, want)
				}
			}
			if fake.StartCount() != 0 {
				t.Fatalf("backend started %d runs, want 0", fake.StartCount())
			}
			if n := worktreeCount(t, repo); n != worktrees {
				t.Fatalf("git knows %d worktrees, want still %d", n, worktrees)
			}
		})
	}
}

// TestReadonlyCrashRecovers: a daemon that dies while starting a readonly run
// leaves a pending row that Reap ends, with no session, after which the TaskDef
// starts again.
func TestReadonlyCrashRecovers(t *testing.T) {
	for _, point := range []string{daemon.CrashAfterReserve, daemon.CrashAfterIntent, daemon.CrashAfterSessionStart, daemon.CrashBeforeRowUpdate} {
		t.Run(point, func(t *testing.T) {
			env := testutil.NewEnv(t)
			stubUnshare(env)
			repo := env.NewRepo("demo")
			db := openCrashStore(t)
			ctx := context.Background()
			clk := newClock()
			fake := &backendtest.Fake{}
			registry := backend.NewRegistry(fake)
			task := model.TaskDef{Type: "claude", Prompt: "/triage", Readonly: true}

			runID := crashDispatch(t, daemon.New(db, registry, nil, clk.now, nil), db, point, claudeReserveInput(repo, clk.now()), task)
			if run := getRun(t, db, runID); run.WorktreePath != "" {
				t.Fatalf("the intent names worktree %q, want none", run.WorktreePath)
			}

			restarted := daemon.New(db, registry, nil, clk.now, nil)
			clk.advance(6 * time.Minute)
			if err := restarted.Reap(ctx); err != nil {
				t.Fatalf("Reap: %v", err)
			}
			assertNoOrphan(t, db, fake, repo, runID)
			if n := eventCount(t, db, "system_warning"); n != 0 {
				t.Fatalf("%d system_warning events, want none", n)
			}

			again, err := restarted.Dispatch(ctx, claudeReserveInput(repo, clk.now()), task)
			if err != nil {
				t.Fatalf("Dispatch after recovery: %v", err)
			}
			if got := getRun(t, db, again).State; got != model.RunRunning {
				t.Fatalf("state after recovery = %s, want running", got)
			}
			assertNoWorktree(t, repo)
		})
	}
}

// TestPlainCronStartFailureCostsNoOtherFire: on a plain cron, a readonly
// TaskDef that cannot start must not take the fire from the TaskDefs after it
// in the same Trigger, nor from later Triggers of the Project.
func TestPlainCronStartFailureCostsNoOtherFire(t *testing.T) {
	env := testutil.NewEnv(t)
	repo := env.NewRepo("demo")
	db := cursorEnv(t, repo, `{"id":"demo",
"tasks":{
  "a-audit":{"type":"claude","prompt":"/audit","readonly":true,"writable":["no-such-folder"]},
  "b-etl":{"type":"bash","command":"echo b"},
  "c-other":{"type":"bash","command":"echo c"}
},
"triggers":{
  "first":{"type":"cron","when":"* * * * *","tasks":["a-audit","b-etl"]},
  "second":{"type":"cron","when":"* * * * *","tasks":["c-other"]}
}}`)
	ctx := context.Background()
	current := time.Date(2026, 7, 6, 12, 0, 0, 0, time.UTC)
	svc := daemon.New(db, backend.NewRegistry(backendtest.New(0)), nil, func() time.Time { return current }, nil)
	if err := svc.Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	failed := runsForTask(t, db, "a-audit")
	if len(failed) != 1 || failed[0].FailureReason != "start_failed" || !strings.Contains(failed[0].ErrorMessage, "no-such-folder") {
		t.Fatalf("a-audit runs = %+v, want one start_failed naming the folder", failed)
	}
	for _, taskID := range []string{"b-etl", "c-other"} {
		if n := len(runsForTask(t, db, taskID)); n != 1 {
			t.Errorf("%s ran %d times on that tick, want 1", taskID, n)
		}
	}
	for _, triggerID := range []string{"first", "second"} {
		state, err := db.GetTriggerState(ctx, "demo", triggerID)
		if err != nil || !state.LastDueMinute.Equal(current) {
			t.Errorf("trigger %s last_due_minute = %s (err %v), want %s", triggerID, state.LastDueMinute, err, current)
		}
	}
}

// TestTaskConfigHashCoversReadonly: changing readonly or writable changes the
// hash, so a fixed TaskDef drops its failure streak. A TaskDef that uses
// neither keeps the hash it had before the fields existed: an upgrade must not
// lift stored quarantines.
func TestTaskConfigHashCoversReadonly(t *testing.T) {
	seen := map[string]int{}
	for i, task := range []model.TaskDef{
		{Type: "claude", Prompt: "/audit"},
		{Type: "claude", Prompt: "/audit", Readonly: true},
		{Type: "claude", Prompt: "/audit", Readonly: true, Writable: []string{"docs"}},
		{Type: "claude", Prompt: "/audit", Readonly: true, Writable: []string{"docs", ".beads"}},
	} {
		hash := daemon.TaskConfigHash(task)
		if previous, dup := seen[hash]; dup {
			t.Errorf("TaskDefs %d and %d have the same hash", previous, i)
		}
		seen[hash] = i
	}
	const before = "7876bdd85da8e342dfabb214503a139a98937511e2ddf891573fa0a1b779a73f"
	if got := daemon.TaskConfigHash(model.TaskDef{Type: "claude", Prompt: "/audit"}); got != before {
		t.Errorf("hash of a TaskDef without readonly = %s, want the unchanged %s", got, before)
	}
}
