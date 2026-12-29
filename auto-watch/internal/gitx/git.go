package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// DefaultTimeout bounds one git command when the context carries no timeout of
// its own (see WithTimeout). Every git call is bounded: a hung git (a network
// fetch, a credential prompt, a lock wait) would otherwise block its caller
// forever, and the daemon calls git inline in the dispatch tick.
const DefaultTimeout = 60 * time.Second

// waitDelay is how long a killed git's output pipes may stay open after the
// kill (a child it spawned, such as ssh, can hold them), so a timeout returns
// promptly instead of waiting on a grandchild.
const waitDelay = 2 * time.Second

type timeoutKey struct{}

// WithTimeout returns a context under which every git command run by this
// package is bounded by d, each command on its own. A non-positive d leaves
// ctx unchanged (DefaultTimeout then applies).
func WithTimeout(ctx context.Context, d time.Duration) context.Context {
	if d <= 0 {
		return ctx
	}
	return context.WithValue(ctx, timeoutKey{}, d)
}

func timeoutFrom(ctx context.Context) time.Duration {
	if d, ok := ctx.Value(timeoutKey{}).(time.Duration); ok && d > 0 {
		return d
	}
	return DefaultTimeout
}

// TimeoutError is a git command killed because it ran past its timeout. Its
// message names the command, the directory and the remediation, so the Watch
// Event that records it is actionable on its own.
type TimeoutError struct {
	Args    []string
	Dir     string
	Timeout time.Duration
}

// Command is the git command line, e.g. "git rev-parse main".
func (e *TimeoutError) Command() string {
	return "git " + strings.Join(e.Args, " ")
}

// Remediation says what to check, and how to raise the limit.
func (e *TimeoutError) Remediation() string {
	return fmt.Sprintf("check %s for a hung network fetch, a credential or ssh prompt, or a stale .git/index.lock; run the command there by hand to see where it stops, or raise git_timeout in ~/.auto/watch/settings.json", e.Dir)
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("%s timed out after %s in %s and was killed; %s", e.Command(), e.Timeout, e.Dir, e.Remediation())
}

// isAbort reports whether err must stop a caller that otherwise treats a git
// failure as "try the next fallback": a timeout or a cancelled context.
func isAbort(err error) bool {
	var te *TimeoutError
	return errors.As(err, &te) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func FindRepoRoot(ctx context.Context, cwd string) (string, error) {
	return runGit(ctx, cwd, "rev-parse", "--show-toplevel")
}

// OriginRemote returns the origin remote URL, or "" when there is none. A
// timeout or cancellation is returned, not mistaken for "no origin".
func OriginRemote(ctx context.Context, repoRoot string) (string, error) {
	out, err := runGitAllowFailure(ctx, repoRoot, "remote", "get-url", "origin")
	if err != nil {
		if isAbort(err) {
			return "", err
		}
		return "", nil //nolint:nilerr // intentionally swallow "no origin" error
	}
	return strings.TrimSpace(out), nil
}

// DefaultBranch resolves the Project's default branch through a chain of
// fallbacks. A timeout at any step stops the chain and is returned, so one hung
// git costs one timeout, not one per fallback.
func DefaultBranch(ctx context.Context, repoRoot string) (string, error) {
	ref, err := runGitAllowFailure(ctx, repoRoot, "symbolic-ref", "refs/remotes/origin/HEAD")
	if err == nil {
		ref = strings.TrimSpace(ref)
		if idx := strings.LastIndex(ref, "/"); idx >= 0 && idx+1 < len(ref) {
			return ref[idx+1:], nil
		}
	} else if isAbort(err) {
		return "", err
	}
	for _, branch := range []string{"main", "master"} {
		_, err := runGitAllowFailure(ctx, repoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
		if err == nil {
			return branch, nil
		}
		if isAbort(err) {
			return "", err
		}
	}
	current, err := CurrentBranch(ctx, repoRoot)
	if err != nil {
		return "", err
	}
	if current == "" {
		return "", errors.New("could not determine default branch")
	}
	return current, nil
}

func CurrentBranch(ctx context.Context, repoRoot string) (string, error) {
	return runGit(ctx, repoRoot, "branch", "--show-current")
}

func BranchHeadSHA(ctx context.Context, repoRoot, branch string) (string, error) {
	return runGit(ctx, repoRoot, "rev-parse", branch)
}

// IsDirty reports whether the working tree at worktree has uncommitted changes
// (staged, unstaged or untracked), via `git status --porcelain`. A git error is
// returned to the caller, which fails closed (keeps the worktree) on error. Used
// by the Clean dirty-worktree guard (phase 4).
func IsDirty(ctx context.Context, worktree string) (bool, error) {
	out, err := runGit(ctx, worktree, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

func AddWorktree(ctx context.Context, repoRoot, worktreePath, branch string) error {
	if err := os.MkdirAll(filepath.Dir(worktreePath), 0o755); err != nil {
		return fmt.Errorf("create worktree parent: %w", err)
	}
	_, err := runGitWithOutput(ctx, repoRoot, "worktree", "add", "--detach", worktreePath, branch)
	return err
}

func RemoveWorktree(ctx context.Context, repoRoot, worktreePath string) error {
	if _, err := os.Stat(worktreePath); os.IsNotExist(err) {
		return nil
	}
	_, err := runGitWithOutput(ctx, repoRoot, "worktree", "remove", "--force", worktreePath)
	return err
}

func runGit(ctx context.Context, repoRoot string, args ...string) (string, error) {
	out, err := runGitWithOutput(ctx, repoRoot, args...)
	if err != nil {
		// Return the real git error (stderr included) rather than swallowing it:
		// callers (FindRepoRoot, CurrentBranch, BranchHeadSHA, IsDirty) depend on
		// a failure being visible so they can surface a remediation or contain it.
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func runGitAllowFailure(ctx context.Context, repoRoot string, args ...string) (string, error) {
	out, err := runGitWithOutput(ctx, repoRoot, args...)
	return strings.TrimSpace(out), err
}

// runGitWithOutput is the one place git is executed. The command is bounded by
// the context's git timeout (WithTimeout, else DefaultTimeout) and killed past
// it, and GIT_TERMINAL_PROMPT=0 stops git from waiting on a credential prompt
// nobody will answer.
func runGitWithOutput(ctx context.Context, repoRoot string, args ...string) (string, error) {
	timeout := timeoutFrom(ctx)
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "git", args...)
	cmd.Dir = repoRoot
	// cmd.Environ, not os.Environ: it carries PWD for cmd.Dir.
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.WaitDelay = waitDelay
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// The command's own deadline passed while the caller's context is still
		// live: a timeout. A caller's cancellation (daemon shutdown) is returned
		// as that, not as a timeout.
		if cmdCtx.Err() != nil && ctx.Err() == nil {
			return "", &TimeoutError{Args: append([]string(nil), args...), Dir: repoRoot, Timeout: timeout}
		}
		if ctx.Err() != nil {
			return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), ctx.Err())
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}
