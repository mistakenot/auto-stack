package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/mistakenot/auto-shared/backend"
	"github.com/mistakenot/auto-watch/internal/gitx"
)

// CheckReadonly reports why a readonly TaskDef cannot start in the Project's
// checkout at projectPath, or returns the default branch, which the checkout is
// on. The daemon and `auto watch task run` both call it, so a manual run is a
// true test of a scheduled one. Uncommitted changes in the checkout are fine:
// the run cannot harm them.
//
// It is a check at one point in time. Somebody can still switch the checkout to
// another branch, or change its files, while the run reads them.
func CheckReadonly(ctx context.Context, projectPath string, writable []string) (branch string, err error) {
	// The launcher refuses this too, but only once the run has started. A
	// linked worktree has a .git file; a subfolder of a repo has nothing.
	if info, err := os.Lstat(filepath.Join(projectPath, ".git")); err != nil || !info.IsDir() {
		return "", fmt.Errorf("a readonly task runs only in the primary checkout of a repo, and %s is not one (it has no .git folder of its own)", projectPath)
	}
	branch, err = gitx.DefaultBranch(ctx, projectPath)
	if err != nil {
		return "", err
	}
	current, err := gitx.CurrentBranch(ctx, projectPath)
	if err != nil {
		return "", err
	}
	if current != branch {
		on := fmt.Sprintf("on branch %q", current)
		if current == "" {
			on = "on a detached HEAD"
		}
		return "", fmt.Errorf("a readonly task runs only on the default branch %q, and the checkout %s is %s; run `git -C %s switch %s`, or remove readonly from the task to run it in a worktree", branch, projectPath, on, backend.ShellJoin(projectPath), backend.ShellJoin(branch))
	}
	for _, folder := range writable {
		if err := checkWritableFolder(projectPath, folder); err != nil {
			return "", err
		}
	}
	if probe := backend.ProbeReadOnly(ctx); !probe.Available {
		return "", fmt.Errorf("readonly tasks cannot run on this Host: %s; %s", probe.Reason, probe.Remediation)
	}
	return branch, nil
}

// checkWritableFolder covers what config validation leaves to the start: a
// folder may be missing on one Host and present on another.
func checkWritableFolder(projectPath, folder string) error {
	if strings.ContainsAny(folder, "\n\r\x00") {
		return fmt.Errorf("writable folder %q has a line break or NUL in its name; rename the folder, or remove it from writable", folder)
	}
	info, err := os.Stat(filepath.Join(projectPath, folder))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("writable folder %q does not exist in %s; create it, or remove it from writable", folder, projectPath)
	case err != nil:
		return fmt.Errorf("check writable folder %q: %w", folder, err)
	case !info.IsDir():
		return fmt.Errorf("writable folder %q is not a folder; list the folder that holds it", folder)
	}
	return nil
}

// RunReadonlyForeground is RunForeground for a readonly claude task: it runs in
// the primary checkout at projectPath through the read-only launcher. Call
// CheckReadonly first.
func RunReadonlyForeground(ctx context.Context, projectPath string, writable []string, prompt string, stdout, stderr io.Writer) error {
	command, err := backend.ReadOnlyCommand(&backend.ReadOnlySpec{
		RepoRoot: projectPath,
		Writable: writable,
		Command:  backend.ShellJoin("claude", "--dangerously-skip-permissions", "-p", prompt),
	})
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "bash", "-c", command) //nolint:gosec // built by ReadOnlyCommand, which quotes its input
	cmd.Dir = projectPath
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}
