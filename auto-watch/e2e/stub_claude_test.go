package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/app"
	"github.com/mistakenot/auto-watch/internal/cli"
	"github.com/mistakenot/auto-watch/internal/testutil"
	"github.com/mistakenot/auto-watch/internal/testutil/stubclaude"
)

// One test per stub claude mode, each showing what the daemon does when its
// agent behaves that way.

const stubTaskPrompt = "Tidy the docs folder."

type stubEvent struct {
	EventType string         `json:"event_type"`
	Message   string         `json:"message"`
	Metadata  map[string]any `json:"metadata"`
}

// stubRun is one Project with a claude TaskDef on a cron Trigger due at start,
// a stub claude in the given mode, and a private tmux server.
type stubRun struct {
	t     *testing.T
	env   *testutil.Env
	stub  *stubclaude.Stub
	repo  string
	start time.Time
}

func newStubRun(t *testing.T, mode string) *stubRun {
	t.Helper()
	if os.Getenv("AUTOWATCH_E2E") != "1" {
		t.Skip("set AUTOWATCH_E2E=1 to run real tmux e2e tests")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	// A tmux session takes its environment from the server, which starts from
	// this process: keep stray stub settings out of it.
	t.Setenv("STUB_CLAUDE_MODE", "")
	t.Setenv("STUB_CLAUDE_RECORD_DIR", "")
	t.Setenv("STUB_CLAUDE_EXIT_FILE", "")
	env := testutil.NewEnv(t)
	stub := stubclaude.Install(t, env.BinDir)
	stub.SetMode(t, mode)
	if path, err := exec.LookPath("claude"); err != nil || path != filepath.Join(env.BinDir, "claude") {
		t.Fatalf("claude resolves to %q (%v), not the stub; refusing to run", path, err)
	}
	env.PrivateTmux()

	r := &stubRun{
		t:     t,
		env:   env,
		stub:  stub,
		repo:  env.NewRepo("demo"),
		start: time.Date(2026, 3, 20, 10, 0, 0, 0, time.Local),
	}
	r.cli("init")
	r.cli("task", "create", "--id", "tidy-docs", "--claude", stubTaskPrompt)
	r.cli("trigger", "create", "--id", "due-now", "--cron", fmt.Sprintf("%d %d * * *", r.start.Minute(), r.start.Hour()))
	r.cli("trigger", "add-task", "--trigger", "due-now", "--task", "tidy-docs")
	return r
}

func (r *stubRun) cli(args ...string) string {
	r.t.Helper()
	stdout, stderr, code := r.env.RunCLI(r.repo, args...)
	if code != 0 {
		r.t.Fatalf("auto watch %s failed (%d): %s", strings.Join(args, " "), code, stderr)
	}
	return stdout
}

// tick runs `auto watch start --once` with the daemon clock at now: one Tick,
// a short pause, one more Reap.
func (r *stubRun) tick(now time.Time) {
	r.t.Helper()
	var stdout, stderr bytes.Buffer
	application := app.New(&stdout, &stderr)
	application.CWD = r.repo
	application.Now = func() time.Time { return now }
	rootCmd := cli.NewRootCmd(application)
	rootCmd.SetArgs([]string{"start", "--once"})
	if err := rootCmd.ExecuteContext(context.Background()); err != nil {
		r.t.Fatalf("start --once at %s failed: %v\nstderr:\n%s", now.Format(time.RFC3339), err, stderr.String())
	}
}

// events returns the task_* events. Their order is not relied on: the daemon
// clock is fixed, so events of one tick share a timestamp.
func (r *stubRun) events() []stubEvent {
	r.t.Helper()
	var payload struct {
		Events []stubEvent `json:"events"`
	}
	if err := json.Unmarshal([]byte(r.cli("logs", "--json", "-n", "200")), &payload); err != nil {
		r.t.Fatalf("unmarshal logs: %v", err)
	}
	var out []stubEvent
	for _, event := range payload.Events {
		if strings.HasPrefix(event.EventType, "task_") {
			out = append(out, event)
		}
	}
	return out
}

// terminal returns the run's task_completed or task_failed event, if any.
func (r *stubRun) terminal() (stubEvent, bool) {
	r.t.Helper()
	for _, event := range r.events() {
		if event.EventType == "task_completed" || event.EventType == "task_failed" {
			return event, true
		}
	}
	return stubEvent{}, false
}

// tickUntilTerminal ticks (off the cron minute, so nothing new fires) until
// the run has a terminal event.
func (r *stubRun) tickUntilTerminal() stubEvent {
	r.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if event, ok := r.terminal(); ok {
			return event
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("run reached no terminal event; events: %+v", r.events())
		}
		r.tick(r.start.Add(2 * time.Minute))
	}
}

// startRun fires the Trigger and returns the stub's recorded call.
func (r *stubRun) startRun() stubclaude.Call {
	r.t.Helper()
	r.tick(r.start)
	started := false
	for _, event := range r.events() {
		started = started || event.EventType == "task_started"
	}
	if !started {
		r.t.Fatalf("want a task_started event, got %+v", r.events())
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(r.stub.Calls(r.t)) == 0 {
		if time.Now().After(deadline) {
			r.t.Fatal("stub claude was never called")
		}
		time.Sleep(20 * time.Millisecond)
	}
	calls := r.stub.Calls(r.t)
	if len(calls) != 1 {
		r.t.Fatalf("stub claude called %d times, want 1", len(calls))
	}
	return calls[0]
}

// wantStartup checks that `run get` shows what the stub reported it started
// with, a failed MCP server included, and returns the run's output_tail.
func (r *stubRun) wantStartup(cwd string) string {
	r.t.Helper()
	var view struct {
		OutputTail string          `json:"output_tail"`
		Startup    json.RawMessage `json:"startup"`
	}
	if err := json.Unmarshal([]byte(r.cli("run", "get", "1")), &view); err != nil {
		r.t.Fatalf("unmarshal run get: %v", err)
	}
	var got bytes.Buffer
	if err := json.Compact(&got, view.Startup); err != nil {
		r.t.Fatal(err)
	}
	want := fmt.Sprintf(`{"claude_version":"0.0.0-stub","cwd":%q,"mcp_servers":[{"name":"stub-ok","status":"connected"},{"name":"stub-broken","status":"failed"}],"skills":2}`, cwd)
	if got.String() != want {
		r.t.Fatalf("startup = %s\nwant %s", got.String(), want)
	}
	if text := r.cli("run", "get", "1", "--text"); !strings.Contains(text, "skills=2 mcp_servers=[stub-ok=connected, stub-broken=failed]") {
		r.t.Fatalf("run get --text lacks the startup line:\n%s", text)
	}
	return view.OutputTail
}

func exitCode(event stubEvent) any { return event.Metadata["exit_code"] }

func TestStubClaudeSucceedCompletesRun(t *testing.T) {
	r := newStubRun(t, stubclaude.ModeSucceed)
	call := r.startRun()
	event := r.tickUntilTerminal()

	if event.EventType != "task_completed" || exitCode(event) != float64(0) {
		t.Fatalf("want task_completed with exit code 0, got %+v", event)
	}
	// The daemon passes the permission-bypass flag and the prompt, wrapped in
	// its context block, and runs the agent in a worktree of its own.
	// The daemon also assigns the agent its Session id up front.
	if len(call.Argv) != 8 || !reflect.DeepEqual(append(slices.Clone(call.Argv[:2]), call.Argv[3:7]...), []string{"--dangerously-skip-permissions", "--session-id", "--output-format", "stream-json", "--verbose", "-p"}) || call.Argv[7] != call.Prompt {
		t.Fatalf("argv = %q, want [--dangerously-skip-permissions --session-id <uuid> --output-format stream-json --verbose -p <prompt>]", call.Argv)
	}
	// The run row carries exactly the id the agent was launched with, in both
	// the list and the get rung.
	launchedWith := call.Argv[2]
	var rows []struct {
		ID             int64   `json:"id"`
		AgentSessionID *string `json:"agent_session_id"`
	}
	if err := json.Unmarshal([]byte(r.cli("run", "list")), &rows); err != nil {
		t.Fatalf("unmarshal run list: %v", err)
	}
	if len(rows) != 1 || rows[0].AgentSessionID == nil || *rows[0].AgentSessionID != launchedWith {
		t.Fatalf("run list agent_session_id = %+v, want %q (the id claude was launched with)", rows, launchedWith)
	}
	var got struct {
		AgentSessionID *string `json:"agent_session_id"`
	}
	if err := json.Unmarshal([]byte(r.cli("run", "get", strconv.FormatInt(rows[0].ID, 10))), &got); err != nil {
		t.Fatalf("unmarshal run get: %v", err)
	}
	if got.AgentSessionID == nil || *got.AgentSessionID != launchedWith {
		t.Fatalf("run get agent_session_id = %v, want %q", got.AgentSessionID, launchedWith)
	}
	for _, want := range []string{"<autowatch-context>", "TRIGGER_ID: due-now", "BRANCH: main", stubTaskPrompt} {
		if !strings.Contains(call.Prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, call.Prompt)
		}
	}
	repo, err := filepath.EvalSymlinks(r.repo)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(call.Cwd, repo+string(os.PathSeparator)) || !strings.HasSuffix(call.Cwd, "--tidy-docs") {
		t.Errorf("cwd = %q, want a tidy-docs worktree under %s", call.Cwd, repo)
	}
	if tail := r.wantStartup(call.Cwd); tail != "stub claude: succeeded" {
		t.Errorf("output_tail = %q, want only claude's answer", tail)
	}
	if _, err := os.Stat(filepath.Join(call.Cwd, stubclaude.OutputFile)); err != nil {
		t.Errorf("stub output file missing from the worktree: %v", err)
	}
}

func TestStubClaudeFailFailsRun(t *testing.T) {
	r := newStubRun(t, stubclaude.ModeFail+":3")
	call := r.startRun()
	event := r.tickUntilTerminal()

	if event.EventType != "task_failed" || exitCode(event) != float64(3) {
		t.Fatalf("want task_failed with exit code 3, got %+v", event)
	}
	if tail := r.wantStartup(call.Cwd); !strings.Contains(tail, "stub claude: failing on purpose") || !strings.Contains(tail, "stub claude: error output") {
		t.Errorf("output_tail = %q, want claude's answer and its stderr", tail)
	}
}

// An agent that exits 0 having done nothing is indistinguishable from one that
// did its work: the run is completed.
func TestStubClaudeEmptySuccessCompletesRun(t *testing.T) {
	r := newStubRun(t, stubclaude.ModeEmptySuccess)
	call := r.startRun()
	event := r.tickUntilTerminal()

	if event.EventType != "task_completed" || exitCode(event) != float64(0) {
		t.Fatalf("want task_completed with exit code 0, got %+v", event)
	}
	cmd := exec.Command("git", "status", "--porcelain")
	cmd.Dir = call.Cwd
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git status in worktree: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("empty-success changed the worktree:\n%s", out)
	}
}

// An exit-code file that exists but is empty fails the run as interrupted,
// with no exit code.
func TestStubClaudePartialExitFileFailsRunAsInterrupted(t *testing.T) {
	r := newStubRun(t, stubclaude.ModePartialExitFile)
	r.startRun()
	event := r.tickUntilTerminal()

	if event.EventType != "task_failed" || event.Metadata["interrupted"] != true || exitCode(event) != nil {
		t.Fatalf("want task_failed, interrupted, no exit code; got %+v", event)
	}
}

// A healthy long run must be left alone while it runs, then reaped normally.
func TestStubClaudeSlowStaysRunningThenCompletes(t *testing.T) {
	r := newStubRun(t, stubclaude.ModeSlow+":3")
	r.startRun()
	r.tick(r.start.Add(time.Minute))
	if event, ok := r.terminal(); ok {
		t.Fatalf("slow run ended early: %+v", event)
	}
	event := r.tickUntilTerminal()
	if event.EventType != "task_completed" || exitCode(event) != float64(0) {
		t.Fatalf("want task_completed with exit code 0, got %+v", event)
	}
}

// tickPastDeadline ticks a day later (off the cron minute), well past the
// default run deadline, and returns the run's terminal event.
func (r *stubRun) tickPastDeadline() stubEvent {
	r.t.Helper()
	r.tick(r.start.Add(24*time.Hour + 30*time.Minute))
	event, ok := r.terminal()
	if !ok {
		r.t.Fatalf("the run is still running a day later; events: %+v", r.events())
	}
	return event
}

// A hung agent is left alone under its deadline, then stopped and failed as
// timed out.
func TestStubClaudeHangIsReapedAtDeadline(t *testing.T) {
	r := newStubRun(t, stubclaude.ModeHang)
	call := r.startRun()
	r.tick(r.start.Add(time.Minute))
	if event, ok := r.terminal(); ok {
		t.Fatalf("hung run ended under its deadline: %+v", event)
	}
	r.wantStartup(call.Cwd) // already there while it hangs
	event := r.tickPastDeadline()
	if event.EventType != "task_failed" || event.Metadata["reason"] != "timed_out" || exitCode(event) != nil {
		t.Fatalf("want task_failed, reason timed_out, no exit code; got %+v", event)
	}
	r.wantStartup(call.Cwd)
}

// A run whose wrapper dies before writing its exit-code file keeps its session
// (remain-on-exit) with a dead pane. It is failed as session_lost once the
// lost grace has passed, long before its deadline, and its session is removed.
func TestStubClaudeDieSilentlyIsFailedAfterLostGrace(t *testing.T) {
	r := newStubRun(t, stubclaude.ModeDieSilently)
	r.startRun()
	time.Sleep(2 * time.Second) // the stub kills its wrapper after 1s
	if out, err := exec.Command("tmux", "list-sessions").CombinedOutput(); err != nil {
		t.Fatalf("the dead wrapper's session did not survive, so this is not the dead-pane case: %v: %s", err, out)
	}
	r.tick(r.start.Add(time.Minute))
	if event, ok := r.terminal(); ok {
		t.Fatalf("run ended inside the lost grace: %+v", event)
	}
	// Past the 2m lost grace, far under the 2h default deadline.
	r.tick(r.start.Add(3 * time.Minute))
	event, ok := r.terminal()
	if !ok {
		t.Fatalf("the run is still running after the lost grace; events: %+v", r.events())
	}
	if event.EventType != "task_failed" || event.Metadata["reason"] != "session_lost" || exitCode(event) != nil {
		t.Fatalf("want task_failed, reason session_lost, no exit code; got %+v", event)
	}
	if out, err := exec.Command("tmux", "list-sessions").CombinedOutput(); err == nil && strings.TrimSpace(string(out)) != "" {
		t.Fatalf("the dead session was left behind:\n%s", out)
	}
}
