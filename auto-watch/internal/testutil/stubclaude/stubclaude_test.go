package stubclaude_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-watch/internal/runner"
	"github.com/mistakenot/auto-watch/internal/testutil/stubclaude"
)

const prompt = "line one\nline two with 'quotes' and $dollars\n"

// launch is one run of the real launch script against the stub.
type launch struct {
	stub     *stubclaude.Stub
	workDir  string
	exitPath string
	output   string
	cmd      *exec.Cmd
}

// startLaunch runs the daemon's real launch script (backend.WriteLaunchScript
// around runner.InnerCommand) with the stub as `claude`, the way a Backend
// would, minus the session.
func startLaunch(t *testing.T, mode string) *launch {
	t.Helper()
	binDir := t.TempDir()
	stub := stubclaude.Install(t, binDir)
	if mode != "" {
		stub.SetMode(t, mode)
	}
	runDir := t.TempDir()
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runDir, "prompt.txt"), []byte(prompt), 0o644); err != nil {
		t.Fatal(err)
	}
	l := &launch{
		stub:     stub,
		workDir:  workDir,
		exitPath: filepath.Join(runDir, "exit-code"),
		output:   filepath.Join(runDir, "output.log"),
	}
	command, err := runner.InnerCommand("claude", "")
	if err != nil {
		t.Fatal(err)
	}
	script, err := backend.WriteLaunchScript(&backend.LaunchSpec{
		RunDir:     runDir,
		WorkDir:    workDir,
		Command:    command,
		OutputPath: l.output,
		ExitPath:   l.exitPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	l.cmd = exec.Command(script)
	l.cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STUB_CLAUDE_MODE=", "STUB_CLAUDE_RECORD_DIR=", "STUB_CLAUDE_EXIT_FILE=",
	)
	// Own process group, so a hung stub can be killed together with its wrapper.
	l.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := l.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-l.cmd.Process.Pid, syscall.SIGKILL) })
	return l
}

// wait returns the wrapper's exit code, or -1 if a signal ended it.
func (l *launch) wait(t *testing.T) int {
	t.Helper()
	err := l.cmd.Wait()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exitErr):
		return exitErr.ExitCode()
	default:
		t.Fatalf("wait for launch script: %v", err)
		return 0
	}
}

func (l *launch) exitFile(t *testing.T) (content string, exists bool) {
	t.Helper()
	data, err := os.ReadFile(l.exitPath)
	if os.IsNotExist(err) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data), true
}

func (l *launch) wroteOutputFile() bool {
	_, err := os.Stat(filepath.Join(l.workDir, stubclaude.OutputFile))
	return err == nil
}

func TestSucceedIsTheDefaultAndRecordsTheCall(t *testing.T) {
	l := startLaunch(t, "")
	if code := l.wait(t); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if content, _ := l.exitFile(t); content != "0\n" {
		t.Fatalf("exit-code file = %q, want %q", content, "0\n")
	}
	if !l.wroteOutputFile() {
		t.Fatalf("succeed did not write %s in the cwd", stubclaude.OutputFile)
	}
	calls := l.stub.Calls(t)
	if len(calls) != 1 {
		t.Fatalf("recorded %d calls, want 1", len(calls))
	}
	call := calls[0]
	// $(cat prompt.txt) in the launch script drops trailing newlines.
	wantPrompt := strings.TrimRight(prompt, "\n")
	wantArgv := []string{"--dangerously-skip-permissions", "--output-format", "stream-json", "--verbose", "-p", wantPrompt}
	if !reflect.DeepEqual(call.Argv, wantArgv) {
		t.Errorf("argv = %q, want %q", call.Argv, wantArgv)
	}
	if call.Prompt != wantPrompt {
		t.Errorf("prompt = %q, want %q", call.Prompt, wantPrompt)
	}
	wantCwd, err := filepath.EvalSymlinks(l.workDir)
	if err != nil {
		t.Fatal(err)
	}
	if call.Cwd != wantCwd {
		t.Errorf("cwd = %q, want %q", call.Cwd, wantCwd)
	}
	if call.Mode != stubclaude.ModeSucceed {
		t.Errorf("mode = %q, want %q", call.Mode, stubclaude.ModeSucceed)
	}
}

func TestFailExitsNonZeroWithOutput(t *testing.T) {
	l := startLaunch(t, stubclaude.ModeFail+":7")
	if code := l.wait(t); code != 7 {
		t.Fatalf("exit code = %d, want 7", code)
	}
	if content, _ := l.exitFile(t); content != "7\n" {
		t.Fatalf("exit-code file = %q, want %q", content, "7\n")
	}
	if l.wroteOutputFile() {
		t.Fatal("fail must not write the output file")
	}
	// tee runs in a process substitution the wrapper does not wait for.
	waitFor(t, "stub stderr in output.log", func() bool {
		out, _ := os.ReadFile(l.output)
		return strings.Contains(string(out), "error output")
	})
	// stdout is the message stream, in its own file until the daemon copies the
	// answer over.
	answer, err := runner.ReadAnswer(filepath.Dir(l.output))
	if err != nil || answer != "stub claude: failing on purpose" {
		t.Fatalf("answer = %q, %v", answer, err)
	}
}

func TestEmptySuccessChangesNothing(t *testing.T) {
	l := startLaunch(t, stubclaude.ModeEmptySuccess)
	if code := l.wait(t); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	entries, err := os.ReadDir(l.workDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("empty-success left %d entries in the cwd", len(entries))
	}
}

func TestHangRunsUntilKilled(t *testing.T) {
	l := startLaunch(t, stubclaude.ModeHang)
	waitFor(t, "the stub to be called", func() bool { return len(l.stub.Calls(t)) == 1 })
	time.Sleep(1500 * time.Millisecond)
	if err := syscall.Kill(l.cmd.Process.Pid, 0); err != nil {
		t.Fatalf("wrapper ended while the stub should hang: %v", err)
	}
	if _, exists := l.exitFile(t); exists {
		t.Fatal("exit-code file written while the stub should hang")
	}
}

func TestDieSilentlyLeavesNoExitFile(t *testing.T) {
	l := startLaunch(t, stubclaude.ModeDieSilently+":0.2")
	if code := l.wait(t); code != -1 {
		t.Fatalf("wrapper exit code = %d, want -1 (killed by signal)", code)
	}
	if content, exists := l.exitFile(t); exists {
		t.Fatalf("exit-code file exists with %q; want none", content)
	}
}

func TestPartialExitFileLeavesAnEmptyExitFile(t *testing.T) {
	l := startLaunch(t, stubclaude.ModePartialExitFile+":0.2")
	if code := l.wait(t); code != -1 {
		t.Fatalf("wrapper exit code = %d, want -1 (killed by signal)", code)
	}
	content, exists := l.exitFile(t)
	if !exists || content != "" {
		t.Fatalf("exit-code file exists=%v content=%q; want an empty file", exists, content)
	}
}

func TestSlowRunsThenSucceeds(t *testing.T) {
	start := time.Now()
	l := startLaunch(t, stubclaude.ModeSlow+":1")
	if code := l.wait(t); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatalf("slow:1 finished after %s, want at least 1s", elapsed)
	}
	if !l.wroteOutputFile() {
		t.Fatal("slow did not finish as succeed")
	}
}

func TestUnknownModeFailsWithAHint(t *testing.T) {
	l := startLaunch(t, "explode")
	if code := l.wait(t); code != 99 {
		t.Fatalf("exit code = %d, want 99", code)
	}
	waitFor(t, "the hint in output.log", func() bool {
		out, _ := os.ReadFile(l.output)
		return strings.Contains(string(out), "unknown mode 'explode'")
	})
}

// TestModeSources checks the two sources SetMode does not use, and their order.
func TestModeSources(t *testing.T) {
	binDir := t.TempDir()
	stub := stubclaude.Install(t, binDir)
	stub.SetMode(t, stubclaude.ModeFail+":3")
	run := func(cwd string, env ...string) int {
		cmd := exec.Command(filepath.Join(binDir, "claude"), "-p", "x")
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(), "STUB_CLAUDE_MODE=", "STUB_CLAUDE_RECORD_DIR=")
		cmd.Env = append(cmd.Env, env...)
		err := cmd.Run()
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0
	}
	plain := t.TempDir()
	if code := run(plain); code != 3 {
		t.Errorf("mode file beside the executable: exit code = %d, want 3", code)
	}
	withFile := t.TempDir()
	if err := os.WriteFile(filepath.Join(withFile, ".stub-claude-mode"), []byte("fail:4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := run(withFile); code != 4 {
		t.Errorf("mode file in the cwd: exit code = %d, want 4", code)
	}
	if code := run(withFile, "STUB_CLAUDE_MODE=fail:5"); code != 5 {
		t.Errorf("STUB_CLAUDE_MODE: exit code = %d, want 5", code)
	}
	if calls := stub.Calls(t); len(calls) != 3 || calls[2].Mode != "fail:5" {
		t.Errorf("calls = %+v, want 3 with the last in mode fail:5", calls)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
