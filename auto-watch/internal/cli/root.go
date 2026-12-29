package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/mistakenot/auto-shared/version"
	"github.com/mistakenot/auto-watch/internal/app"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/gitx"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/store"
	"github.com/mistakenot/auto-watch/internal/textout"
	"github.com/spf13/cobra"
)

type ExitError struct {
	Code int
	Err  error
}

// ExitCode is how the merged `auto` binary reads the exit code: it knows only
// this method, not the type, and exits 1 for an error without it.
func (e *ExitError) ExitCode() int { return e.Code }

func (e *ExitError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func Execute(ctx context.Context, stdout, stderr io.Writer) int {
	application := app.New(stdout, stderr)
	rootCmd := NewRootCmd(application)
	if err := rootCmd.ExecuteContext(ctx); err != nil {
		var exitErr *ExitError
		if errors.As(err, &exitErr) {
			if exitErr.Err != nil && exitErr.Err.Error() != "" {
				fmt.Fprintln(stderr, exitErr.Err)
			}
			return exitErr.Code
		}
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func NewRootCmd(application *app.App) *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   "watch",
		Short: "Run commands and Claude agents on a schedule, or when files appear",
		Long: `Run bash commands and Claude agents on a schedule, or when files appear.

A task says what to run. A trigger says when, and lists the tasks it fires.
Both live in this repo's .auto/watch/project.json. One daemon per user runs
them for every registered project, checking once a minute.

New here: auto watch quickstart. Every setting: auto watch docs.`,
		SilenceErrors: true,
		SilenceUsage:  true,
	}
	rootCmd.Version = version.Version
	rootCmd.SetOut(application.Stdout)
	rootCmd.SetErr(application.Stderr)

	rootCmd.AddCommand(
		newInitCmd(application),
		newQuickstartCmd(application),
		newDocsCmd(application),
		newTaskCmd(application),
		newTriggerCmd(application),
		newRunCmd(application),
		newDaemonCmd(application),
		newStartCmd(application),
		newDoctorCmd(application),
		newLogsCmd(application),
		newStatusCmd(application),
		newHealthCmd(application),
		newCleanCmd(application),
		newUpdateCmd(),
	)

	return rootCmd
}

func openStore(ctx context.Context) (*store.Store, error) {
	if err := config.EnsureGlobalDirs(); err != nil {
		return nil, err
	}
	path, err := config.DBPath()
	if err != nil {
		return nil, err
	}
	db, err := store.Open(path)
	if err != nil {
		return nil, err
	}
	if err := db.Migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func requireRepoRoot(cwd string) (string, error) {
	// A short-lived CLI call: no caller context to inherit, so gitx's default
	// timeout bounds it. A timeout is reported as itself, not as "not a repo".
	repoRoot, err := gitx.FindRepoRoot(context.Background(), cwd)
	if err != nil {
		var timeoutErr *gitx.TimeoutError
		if errors.As(err, &timeoutErr) {
			return "", &ExitError{Code: 1, Err: err}
		}
		return "", &ExitError{
			Code: 1,
			Err:  errors.New("current directory is not inside a git repo; run auto watch init inside a repository"),
		}
	}
	return repoRoot, nil
}

func requireProjectConfig(cwd string) (string, model.ProjectConfig, error) {
	repoRoot, err := requireRepoRoot(cwd)
	if err != nil {
		return "", model.ProjectConfig{}, err
	}
	cfg, err := config.LoadProjectConfig(repoRoot)
	if err != nil {
		path := config.ProjectConfigPath(repoRoot)
		if errors.Is(err, os.ErrNotExist) {
			return "", model.ProjectConfig{}, &ExitError{
				Code: 1,
				Err:  fmt.Errorf("this repo is not set up: %s does not exist; run auto watch init", path),
			}
		}
		return "", model.ProjectConfig{}, &ExitError{
			Code: 1,
			Err:  fmt.Errorf("failed to load %s: %w; edit the file, then check it with auto watch doctor", path, err),
		}
	}
	return repoRoot, cfg, nil
}

func saveValidatedProjectConfig(repoRoot string, cfg model.ProjectConfig, backends []string) error {
	if errs := config.ValidateProjectConfig(repoRoot, cfg, backends); len(errs) > 0 {
		return &ExitError{
			Code: 1,
			Err: fmt.Errorf("the project config would be invalid, so nothing was saved:\n%s\nFix the option you passed. If the entry was already in %s, edit it there and check it with auto watch doctor",
				textout.FormatValidationErrors(errs), config.ProjectConfigPath(repoRoot)),
		}
	}
	if err := config.SaveProjectConfig(repoRoot, cfg); err != nil {
		return &ExitError{Code: 1, Err: err}
	}
	return nil
}

// requireID normalises the id given to flag, or fails naming the flag and the
// command that lists the valid ids.
func requireID(flag, value, listCommand string) (string, error) {
	id := config.NormalizeID(value)
	if id == "" {
		return "", &ExitError{Code: 1, Err: fmt.Errorf("--%s is required; list the ids with: %s", flag, listCommand)}
	}
	return id, nil
}

const (
	listTasksCommand    = "auto watch task list"
	listTriggersCommand = "auto watch trigger list"
)

func noSuchTask(id string) error {
	return &ExitError{Code: 1, Err: fmt.Errorf("task %q does not exist in this project; list its tasks with: %s", id, listTasksCommand)}
}

func noSuchTrigger(id string) error {
	return &ExitError{Code: 1, Err: fmt.Errorf("trigger %q does not exist in this project; list its triggers with: %s", id, listTriggersCommand)}
}

func normalizeTaskSet(tasks []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(tasks))
	for _, task := range tasks {
		if _, ok := seen[task]; ok {
			continue
		}
		seen[task] = struct{}{}
		out = append(out, task)
	}
	return out
}

func writeValidationErrors(stderr io.Writer, errs []model.ValidationError) {
	if len(errs) == 0 {
		return
	}
	fmt.Fprintln(stderr, textout.FormatValidationErrors(errs))
}

func nowUTC(now func() time.Time) time.Time {
	if now == nil {
		return time.Now().UTC()
	}
	return now().UTC()
}
