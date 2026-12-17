package testutil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/app"
	"github.com/mistakenot/auto-watch/internal/cli"
)

type Env struct {
	t             *testing.T
	Home          string
	BinDir        string
	SessionPrefix string
}

func NewEnv(t *testing.T) *Env {
	t.Helper()
	home := t.TempDir()
	binDir := filepath.Join(home, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("create bin dir: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &Env{
		t:             t,
		Home:          home,
		BinDir:        binDir,
		SessionPrefix: fmt.Sprintf("autowatch-test-%d", time.Now().UnixNano()),
	}
}

func (e *Env) NewRepo(name string) string {
	e.t.Helper()
	repoRoot := filepath.Join(e.t.TempDir(), name)
	if err := os.MkdirAll(repoRoot, 0o755); err != nil {
		e.t.Fatalf("create repo root: %v", err)
	}
	e.WriteFile(repoRoot, "README.md", "# test\n")
	e.runGit(repoRoot, "init", "-b", "main")
	e.runGit(repoRoot, "config", "user.email", "autowatch-tests@example.com")
	e.runGit(repoRoot, "config", "user.name", "Autowatch Tests")
	e.runGit(repoRoot, "add", ".")
	e.runGit(repoRoot, "commit", "-m", "initial")
	return repoRoot
}

func (e *Env) AddRemote(repoRoot, remote string) {
	e.t.Helper()
	e.runGit(repoRoot, "remote", "add", "origin", remote)
}

func (e *Env) CommitFile(repoRoot, relPath, content, message string) {
	e.t.Helper()
	e.WriteFile(repoRoot, relPath, content)
	e.runGit(repoRoot, "add", relPath)
	e.runGit(repoRoot, "commit", "-m", message)
}

func (e *Env) WriteFile(root, relPath, content string) string {
	e.t.Helper()
	path := filepath.Join(root, relPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		e.t.Fatalf("mkdir for %s: %v", relPath, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		e.t.Fatalf("write %s: %v", relPath, err)
	}
	return path
}

func (e *Env) WriteExecutable(name, script string) string {
	e.t.Helper()
	path := filepath.Join(e.BinDir, name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		e.t.Fatalf("write executable %s: %v", name, err)
	}
	return path
}

func (e *Env) RunCLI(cwd string, args ...string) (stdout string, stderr string, code int) {
	e.t.Helper()
	var out bytes.Buffer
	var errOut bytes.Buffer
	application := app.New(&out, &errOut)
	application.CWD = cwd
	rootCmd := cli.NewRootCmd(application)
	rootCmd.SetArgs(args)
	err := rootCmd.ExecuteContext(context.Background())
	if err != nil {
		code = 1
		var exitErr *cli.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.Code
			if exitErr.Err != nil && exitErr.Err.Error() != "" {
				fmt.Fprintln(&errOut, exitErr.Err.Error())
			}
		} else {
			fmt.Fprintln(&errOut, err.Error())
		}
	}
	return out.String(), errOut.String(), code
}

func (e *Env) runGit(repoRoot string, args ...string) {
	e.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		e.t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

// PrivateTmux starts a tmux server of this test's own, points every tmux
// command the test runs (in process or in a child) at it, and kills it when
// the test ends. Call it before anything starts a session.
//
// TMUX must be cleared as well as TMUX_TMPDIR: tmux prefers the socket named
// in TMUX, so a test run from inside a tmux pane would otherwise create its
// sessions on, and tear down, the developer's live server.
//
// The server is started here, from an Env, on purpose: a session takes PATH
// from the server, so the server must start after BinDir is first on PATH or a
// test's stub executables would lose to the real ones.
//
// It holds a keepalive session and has remain-on-exit on globally. Without
// them a task that exits within milliseconds takes its session, and the
// server, away before TmuxBackend.Start has set remain-on-exit on it, and the
// run fails at dispatch (auto-8aw.11). That race is not what these tests are
// about, so it is taken out of play.
func (e *Env) PrivateTmux() {
	e.t.Helper()
	// Not t.TempDir(): its path carries the test name and can exceed the
	// length limit of a unix socket path.
	dir, err := os.MkdirTemp("", "awtmux")
	if err != nil {
		e.t.Fatalf("create private tmux dir: %v", err)
	}
	e.t.Setenv("TMUX_TMPDIR", dir)
	for _, name := range []string{"TMUX", "TMUX_PANE"} {
		e.t.Setenv(name, "") // registers the restore
		if err := os.Unsetenv(name); err != nil {
			e.t.Fatalf("unset %s: %v", name, err)
		}
	}
	// Name the socket outright below, so these commands can only ever reach
	// the private server. It is the socket a bare `tmux` now resolves to.
	socket := filepath.Join(dir, fmt.Sprintf("tmux-%d", os.Getuid()), "default")
	// tmux makes this directory itself only when it picks the socket path.
	if err := os.Mkdir(filepath.Dir(socket), 0o700); err != nil {
		e.t.Fatalf("create private tmux socket dir: %v", err)
	}
	e.t.Cleanup(func() {
		_ = exec.Command("tmux", "-S", socket, "kill-server").Run()
		_ = os.RemoveAll(dir)
	})
	for _, args := range [][]string{
		{"new-session", "-d", "-s", "test-keepalive", "while :; do sleep 3600; done"},
		{"set-option", "-g", "remain-on-exit", "on"},
	} {
		cmd := exec.Command("tmux", append([]string{"-S", socket}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			e.t.Fatalf("start private tmux server (%v): %v\n%s", args, err, out)
		}
	}
}
