package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-watch/internal/testutil/stubclaude"
)

// Readonly claude TaskDefs through the real CLI, launcher, kernel and tmux, with
// the stub claude. `make test-readonly-e2e` runs these, and CI does. With
// AUTOWATCH_E2E=1 a Host that cannot run them FAILS rather than skips.

// newReadonlyRun is newStubRun with the TaskDef made readonly. docs/reports
// exists and is the one writable folder.
func newReadonlyRun(t *testing.T, mode string) *stubRun {
	t.Helper()
	r := newStubRun(t, mode)
	if probe := backend.ProbeReadOnly(t.Context()); !probe.Available {
		t.Fatalf("AUTOWATCH_E2E=1 but the launcher cannot run here: %s\n%s", probe.Reason, probe.Remediation)
	}
	stubIdleHerdr(r.env)
	r.env.CommitFile(r.repo, "docs/reports/README.md", "reports\n", "add reports")
	r.cli("task", "create", "--id", "tidy-docs", "--claude", stubTaskPrompt, "--readonly", "--writable", "docs/reports")
	return r
}

func (r *stubRun) git(args ...string) string {
	r.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", r.repo}, args...)...).CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// repoState is everything a run could change: the branch, the commits, every
// uncommitted path, and the worktrees.
func (r *stubRun) repoState() string {
	r.t.Helper()
	return r.git("status", "--porcelain", "--branch", "--untracked-files=all") + r.git("rev-parse", "HEAD") + r.git("worktree", "list")
}

type readonlyRunView struct {
	State         string   `json:"state"`
	FailureReason *string  `json:"failure_reason"`
	ErrorMessage  string   `json:"error_message"`
	OutputTail    string   `json:"output_tail"`
	WorktreePath  *string  `json:"worktree_path"`
	Readonly      *bool    `json:"readonly"`
	Writable      []string `json:"writable"`
}

// runGet returns `run get 1`, which must show a readonly run with no worktree.
func (r *stubRun) runGet() readonlyRunView {
	r.t.Helper()
	var view readonlyRunView
	if err := json.Unmarshal([]byte(r.cli("run", "get", "1")), &view); err != nil {
		r.t.Fatalf("unmarshal run get: %v", err)
	}
	if view.Readonly == nil || !*view.Readonly || !reflect.DeepEqual(view.Writable, []string{"docs/reports"}) || view.WorktreePath != nil {
		r.t.Fatalf("run get = %+v, want readonly, writable docs/reports and no worktree", view)
	}
	return view
}

func TestReadOnlyE2ERunCompletesInPrimaryCheckout(t *testing.T) {
	r := newReadonlyRun(t, stubclaude.ModeEmptySuccess)
	r.env.WriteFile(r.repo, "README.md", "an uncommitted change\n") // a dirty checkout is fine
	before := r.repoState()
	call := r.startRun()
	if event := r.tickUntilTerminal(); event.EventType != "task_completed" {
		t.Fatalf("want task_completed, got %+v", event)
	}
	repo, err := filepath.EvalSymlinks(r.repo)
	if err != nil {
		t.Fatal(err)
	}
	if call.Cwd != repo || !strings.Contains(call.Prompt, "BRANCH: main") {
		t.Fatalf("cwd = %q, prompt %q; want the primary checkout %s on main", call.Cwd, call.Prompt, repo)
	}
	r.runGet()
	r.wantStartup(repo)
	if after := r.repoState(); after != before {
		t.Fatalf("the repo changed:\n%s\nwas:\n%s", after, before)
	}
	report, code := doctorInvariants(t, r.repo, r.start.Add(3*time.Minute))
	wantClean(t, "after a readonly run", report, code)
}

func TestReadOnlyE2EWritesInRepoAreRefused(t *testing.T) {
	for _, path := range []string{"README.md", "new.txt", "docs/new.md", ".git/new"} {
		t.Run(path, func(t *testing.T) {
			r := newReadonlyRun(t, stubclaude.ModeWrite+":"+path)
			before := r.repoState()
			r.startRun()
			if event := r.tickUntilTerminal(); event.EventType != "task_failed" || exitCode(event) != float64(1) {
				t.Fatalf("want task_failed with exit code 1, got %+v", event)
			}
			if view := r.runGet(); !strings.Contains(view.OutputTail, "Read-only file system") {
				t.Fatalf("output = %q, want the EROFS error", view.OutputTail)
			}
			if after := r.repoState(); after != before {
				t.Fatalf("the repo changed:\n%s\nwas:\n%s", after, before)
			}
			if _, err := os.Stat(filepath.Join(r.repo, ".git", "new")); !os.IsNotExist(err) {
				t.Fatalf(".git was written (stat err %v)", err)
			}
		})
	}
}

func TestReadOnlyE2EWritableFolderIsWritten(t *testing.T) {
	r := newReadonlyRun(t, stubclaude.ModeWrite+":docs/reports/today.md")
	r.startRun()
	if event := r.tickUntilTerminal(); event.EventType != "task_completed" {
		t.Fatalf("want task_completed, got %+v; output %q", event, r.runGet().OutputTail)
	}
	if _, err := os.Stat(filepath.Join(r.repo, "docs", "reports", "today.md")); err != nil {
		t.Fatalf("the writable folder was not written: %v", err)
	}
}

// runProcesses lists the live processes whose command line names the test's
// HOME: the launch script, every step of the launcher and the stub. The tmux
// server is not part of the run.
func (r *stubRun) runProcesses() []string {
	r.t.Helper()
	entries, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, entry := range entries {
		data, err := os.ReadFile(entry)
		if err != nil {
			continue // it ended
		}
		argv := strings.Split(string(data), "\x00")
		if strings.Contains(string(data), r.env.Home) && !strings.HasPrefix(filepath.Base(argv[0]), "tmux") {
			out = append(out, entry+": "+strings.Join(argv, " "))
		}
	}
	return out
}

func TestReadOnlyE2EHungRunIsStoppedAtDeadline(t *testing.T) {
	r := newReadonlyRun(t, stubclaude.ModeHang)
	r.startRun()
	if len(r.runProcesses()) == 0 {
		t.Fatal("found no process of the live run, so finding none later would prove nothing")
	}
	event := r.tickPastDeadline()
	if event.EventType != "task_failed" || event.Metadata["reason"] != "timed_out" {
		t.Fatalf("want task_failed, reason timed_out, got %+v", event)
	}
	// The tick a day later also caught up the cron, which started a second run
	// of the same hung stub: end that one too, then nothing may be left.
	r.cli("clean", "--force")
	deadline := time.Now().Add(5 * time.Second)
	for {
		left := r.runProcesses()
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("processes left after the run was stopped:\n%s", strings.Join(left, "\n"))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestReadOnlyE2ENotOnDefaultBranchDoesNotStart(t *testing.T) {
	r := newReadonlyRun(t, stubclaude.ModeEmptySuccess)
	r.git("switch", "-q", "-c", "feature")
	before := r.repoState()
	r.tick(r.start)
	view := r.runGet()
	if view.State != "failed" || view.FailureReason == nil || *view.FailureReason != "start_failed" {
		t.Fatalf("run get = %+v, want failed, start_failed", view)
	}
	for _, want := range []string{`"feature"`, `"main"`} {
		if !strings.Contains(view.ErrorMessage, want) {
			t.Errorf("error_message = %q, want it to name %s", view.ErrorMessage, want)
		}
	}
	if calls := r.stub.Calls(t); len(calls) != 0 {
		t.Fatalf("claude was started: %+v", calls)
	}
	if after := r.repoState(); after != before {
		t.Fatalf("the repo changed:\n%s\nwas:\n%s", after, before)
	}
}

// `task run` goes through the same launcher as the daemon.
func TestReadOnlyE2ETaskRunForeground(t *testing.T) {
	r := newReadonlyRun(t, stubclaude.ModeWrite+":new.txt")
	before := r.repoState()
	_, stderr, code := r.env.RunCLI(r.repo, "task", "run", "--id", "tidy-docs")
	if code != 1 || !strings.Contains(stderr, "Read-only file system") {
		t.Fatalf("task run: exit %d, stderr %q; want 1 and the EROFS error", code, stderr)
	}
	if after := r.repoState(); after != before {
		t.Fatalf("the repo changed:\n%s\nwas:\n%s", after, before)
	}
	r.stub.SetMode(t, stubclaude.ModeWrite+":docs/reports/today.md")
	if _, stderr, code := r.env.RunCLI(r.repo, "task", "run", "--id", "tidy-docs"); code != 0 {
		t.Fatalf("task run writing to the writable folder: exit %d, stderr %q", code, stderr)
	}
	calls := r.stub.Calls(t)
	if len(calls) != 2 || !strings.Contains(calls[0].Prompt, stubTaskPrompt) || !strings.Contains(calls[0].Prompt, "TRIGGER_ID: task-run") {
		t.Fatalf("calls = %+v, want two with the TaskDef's prompt", calls)
	}
}
