package gitx_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/gitx"
)

// stubGit puts a `git` on PATH that runs script (a POSIX sh body) instead of
// the real git.
func stubGit(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A git that hangs is killed at its timeout and reported as a TimeoutError
// naming the command, the directory and the remediation.
func TestHungGitTimesOutWithRemediation(t *testing.T) {
	stubGit(t, "exec sleep 30")
	dir := t.TempDir()
	ctx := gitx.WithTimeout(context.Background(), 200*time.Millisecond)

	start := time.Now()
	_, err := gitx.FindRepoRoot(ctx, dir)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("FindRepoRoot took %s; the timeout did not kill the hung git", elapsed)
	}
	var te *gitx.TimeoutError
	if !errors.As(err, &te) {
		t.Fatalf("want a *gitx.TimeoutError, got %T: %v", err, err)
	}
	if te.Command() != "git rev-parse --show-toplevel" || te.Timeout != 200*time.Millisecond || te.Dir != dir {
		t.Fatalf("timeout error fields: %+v", te)
	}
	for _, want := range []string{"git rev-parse --show-toplevel", "timed out after 200ms", dir, "git_timeout"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
}

// DefaultBranch walks a chain of fallbacks; a timeout stops the chain, so a
// hung git costs one timeout, not one per fallback.
func TestDefaultBranchStopsAtFirstTimeout(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	stubGit(t, `echo x >> "`+counter+`"; exec sleep 30`)
	ctx := gitx.WithTimeout(context.Background(), 150*time.Millisecond)

	_, err := gitx.DefaultBranch(ctx, t.TempDir())
	var te *gitx.TimeoutError
	if !errors.As(err, &te) {
		t.Fatalf("want a *gitx.TimeoutError, got %T: %v", err, err)
	}
	if te.Command() != "git symbolic-ref refs/remotes/origin/HEAD" {
		t.Fatalf("timed-out command = %q", te.Command())
	}
	data, _ := os.ReadFile(counter)
	if n := strings.Count(string(data), "x"); n != 1 {
		t.Fatalf("git ran %d times, want 1 (the chain must stop at the timeout)", n)
	}
}

// OriginRemote treats a failing `remote get-url` as "no origin", but a timeout
// is returned, not swallowed.
func TestOriginRemoteReturnsTimeout(t *testing.T) {
	stubGit(t, "exec sleep 30")
	ctx := gitx.WithTimeout(context.Background(), 150*time.Millisecond)
	var te *gitx.TimeoutError
	if _, err := gitx.OriginRemote(ctx, t.TempDir()); !errors.As(err, &te) {
		t.Fatalf("want a *gitx.TimeoutError, got %T: %v", err, err)
	}
}

// A caller's cancellation (daemon shutdown) is reported as that, not as a git
// timeout.
func TestCancelledContextIsNotATimeout(t *testing.T) {
	stubGit(t, "exec sleep 30")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)

	_, err := gitx.FindRepoRoot(ctx, t.TempDir())
	var te *gitx.TimeoutError
	if errors.As(err, &te) {
		t.Fatalf("a cancelled context was reported as a timeout: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

// git never waits on a terminal prompt: every command runs with
// GIT_TERMINAL_PROMPT=0, and in the directory it was given.
func TestGitRunsWithTerminalPromptDisabled(t *testing.T) {
	stubGit(t, `echo "$GIT_TERMINAL_PROMPT $(pwd -P)"`)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out, err := gitx.CurrentBranch(context.Background(), dir)
	if err != nil {
		t.Fatalf("CurrentBranch: %v", err)
	}
	if out != "0 "+dir {
		t.Fatalf("stub git saw %q, want %q", out, "0 "+dir)
	}
}

// With no timeout in the context, gitx's default bounds the command.
func TestWithTimeoutNonPositiveKeepsDefault(t *testing.T) {
	ctx := context.Background()
	if got := gitx.WithTimeout(ctx, 0); got != ctx {
		t.Fatal("WithTimeout(0) must leave the context unchanged")
	}
}
