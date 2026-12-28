package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mistakenot/auto-watch/internal/app"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/gitx"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/runner"
	"github.com/mistakenot/auto-watch/internal/textout"
	"github.com/spf13/cobra"
)

func newTaskCmd(application *app.App) *cobra.Command {
	taskCmd := &cobra.Command{
		Use:   "task",
		Short: "Manage task definitions",
	}
	taskCmd.AddCommand(
		newTaskCreateCmd(application),
		newTaskListCmd(application),
		newTaskRunCmd(application),
		newTaskRemoveCmd(application),
		newTaskUnquarantineCmd(application),
	)
	return taskCmd
}

func newTaskCreateCmd(application *app.App) *cobra.Command {
	var id string
	var bashCommand string
	var claudePrompt string
	var timeout string
	var backendName string
	var readonly bool
	var writable []string
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create or update a task definition",
		Long: `Create or update a task definition (TaskDef) in the project config.

An existing task with the same id is replaced whole: a --timeout, --backend,
--readonly or --writable that is not repeated is cleared back to its default.

By default a --claude task gets its own git worktree. With --readonly it runs
in the main checkout and cannot change it, except in --writable folders.
A readonly run starts only while that checkout is on the default branch and
every --writable folder exists; otherwise it fails with the reason. An auto at
v0.33.0 or older rejects a project config that uses readonly and skips the
whole project, so upgrade and restart every daemon first.`,
		Example: `  # Reads the repo, never changes it
  auto watch task create --id triage-prs --claude "/triage-prs" --readonly --timeout 30m
  # Same, and may file beads
  auto watch task create --id audit-docs --claude "/audit-docs" --readonly --writable .beads`,
		RunE: func(cmd *cobra.Command, args []string) error {
			taskID := config.NormalizeID(id)
			if taskID == "" {
				return &ExitError{Code: 1, Err: errors.New("--id is required")}
			}
			if (strings.TrimSpace(bashCommand) == "") == (strings.TrimSpace(claudePrompt) == "") {
				return &ExitError{Code: 1, Err: errors.New("exactly one of --bash or --claude must be provided")}
			}
			repoRoot, cfg, err := requireProjectConfig(application.CWD)
			if err != nil {
				return err
			}
			task := model.TaskDef{}
			if strings.TrimSpace(bashCommand) != "" {
				task.Type = "bash"
				task.Command = strings.TrimSpace(bashCommand)
			} else {
				task.Type = "claude"
				task.Prompt = strings.TrimSpace(claudePrompt)
			}
			task.Timeout = strings.TrimSpace(timeout)
			task.Backend = strings.ToLower(strings.TrimSpace(backendName))
			task.Readonly = readonly
			for _, folder := range writable {
				task.Writable = append(task.Writable, config.NormalizeWritable(folder))
			}
			// Fail fast on the optional flags with an error that names the
			// flag, using the same validation the config fields get.
			for _, vErr := range config.ValidateTaskEntry(repoRoot, taskID, task, application.Backends.Names()) {
				switch vErr.Field {
				case "timeout":
					return &ExitError{Code: 1, Err: fmt.Errorf("invalid --timeout %q: %s", task.Timeout, vErr.Message)}
				case "backend":
					return &ExitError{Code: 1, Err: fmt.Errorf("invalid --backend %q: %s", task.Backend, vErr.Message)}
				case "readonly", "writable":
					return &ExitError{Code: 1, Err: fmt.Errorf("invalid --%s: %s", vErr.Field, vErr.Message)}
				}
			}
			cfg.Tasks[taskID] = task
			if err := saveValidatedProjectConfig(repoRoot, cfg, application.Backends.Names()); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Saved task %s\n", taskID)
			return nil
		},
	}
	cmd.Flags().StringVar(&id, "id", "", "task id")
	cmd.Flags().StringVar(&bashCommand, "bash", "", "bash command to run")
	cmd.Flags().StringVar(&claudePrompt, "claude", "", "Claude prompt to run")
	cmd.Flags().StringVar(&timeout, "timeout", "", "run timeout as a Go duration, e.g. 30m or 2h (default 2h)")
	cmd.Flags().StringVar(&backendName, "backend", "", "execution backend to run on (default tmux)")
	cmd.Flags().BoolVar(&readonly, "readonly", false, "run in the main checkout with every file in it, including .git, read-only; Claude tasks only, Linux only. Bash, MCP, gh, the network and files outside the repo still work")
	// StringArray, not StringSlice: a folder name may contain a comma.
	cmd.Flags().StringArrayVar(&writable, "writable", nil, "existing `folder` in the repo a --readonly task may write to, e.g. .beads; repeat for more. Not a file, a glob, .git or the repo root")
	return cmd
}

func newTaskListCmd(application *app.App) *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List task definitions",
		RunE: func(cmd *cobra.Command, args []string) error {
			repoRoot, cfg, err := requireProjectConfig(application.CWD)
			if err != nil {
				return err
			}
			type taskRow struct {
				ID      string `json:"id"`
				Type    string `json:"type"`
				Command string `json:"command,omitempty"`
				Prompt  string `json:"prompt,omitempty"`
				// Backend and Timeout are the configured values; an empty string
				// means the default (the tmux Backend, a 2h timeout).
				Backend string `json:"backend"`
				Timeout string `json:"timeout"`
				// Readonly and Writable are always present; Writable is [] when unset.
				Readonly bool     `json:"readonly"`
				Writable []string `json:"writable"`
				Preview  string   `json:"preview"`
				// The TaskDef's stored failure streak; all zero when it is healthy.
				taskFailureView
			}
			rows := []taskRow{}
			errs := []model.ValidationError{}
			ids := make([]string, 0, len(cfg.Tasks))
			for id := range cfg.Tasks {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			failures := loadTaskFailureViews(cmd.Context(), cmd.ErrOrStderr(), cfg.ID)
			for _, id := range ids {
				task := cfg.Tasks[id]
				if validationErrs := config.ValidateTaskEntry(repoRoot, id, task, application.Backends.Names()); len(validationErrs) > 0 {
					errs = append(errs, validationErrs...)
					continue
				}
				row := taskRow{ID: id, Type: task.Type, Backend: strings.TrimSpace(task.Backend), Timeout: strings.TrimSpace(task.Timeout), Readonly: task.Readonly, Writable: append([]string{}, task.Writable...)}
				row.taskFailureView = failures[id]
				if task.Type == "bash" {
					row.Command = task.Command
					row.Preview = textout.Preview(task.Command)
				} else {
					row.Prompt = task.Prompt
					row.Preview = textout.Preview(task.Prompt)
				}
				rows = append(rows, row)
			}
			if jsonOutput {
				payload := map[string]any{"tasks": rows, "errors": errs}
				if err := textout.WriteJSON(cmd.OutOrStdout(), payload); err != nil {
					return &ExitError{Code: 1, Err: err}
				}
			} else {
				for i := range rows {
					row := &rows[i]
					fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", row.ID, row.Type, dashIfEmpty(row.Backend), dashIfEmpty(row.Timeout), row.statusText(), readonlyText(row.Readonly, row.Writable), row.Preview)
				}
				writeValidationErrors(cmd.ErrOrStderr(), errs)
			}
			if len(errs) > 0 {
				return &ExitError{Code: 1}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output JSON")
	return cmd
}

// dashIfEmpty renders an unset optional TaskDef field (default in effect) as
// "-" so the text columns of `task list` stay aligned.
func dashIfEmpty(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

// readonlyText renders a TaskDef's readonly and writable fields as one text
// column of `task list`: "-", "readonly" or "readonly,writable=.beads".
func readonlyText(readonly bool, writable []string) string {
	if !readonly {
		return "-"
	}
	parts := []string{"readonly"}
	for _, folder := range writable {
		parts = append(parts, "writable="+folder)
	}
	return strings.Join(parts, ",")
}

func newTaskRunCmd(application *app.App) *cobra.Command {
	var id string
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run a task immediately in the foreground",
		RunE: func(cmd *cobra.Command, args []string) error {
			repoRoot, cfg, err := requireProjectConfig(application.CWD)
			if err != nil {
				return err
			}
			taskID := config.NormalizeID(id)
			task, ok := cfg.Tasks[taskID]
			if !ok {
				return &ExitError{Code: 1, Err: fmt.Errorf("task %q does not exist", taskID)}
			}
			if errs := config.ValidateTaskEntry(repoRoot, taskID, task, application.Backends.Names()); len(errs) > 0 {
				return &ExitError{Code: 1, Err: fmt.Errorf("task %q is invalid; fix %s:\n%s", taskID, config.ProjectConfigPath(repoRoot), textout.FormatValidationErrors(errs))}
			}
			if task.Type == "bash" {
				if err := runner.RunForeground(cmd.Context(), repoRoot, task.Type, task.Command, cmd.OutOrStdout(), cmd.ErrOrStderr()); err != nil {
					var exitErr *exec.ExitError
					if errors.As(err, &exitErr) {
						return &ExitError{Code: exitErr.ExitCode()}
					}
					return &ExitError{Code: 1, Err: err}
				}
				return nil
			}

			if task.Readonly {
				branch, err := runner.CheckReadonly(cmd.Context(), repoRoot, task.Writable)
				if err != nil {
					return &ExitError{Code: 1, Err: err}
				}
				prompt := runner.BuildPrompt(cfg.ID, "manual", "task-run", "manual:"+taskID, branch, task.Prompt)
				if err := runner.RunReadonlyForeground(cmd.Context(), repoRoot, task.Writable, prompt, cmd.OutOrStdout(), cmd.ErrOrStderr()); err != nil {
					var exitErr *exec.ExitError
					if errors.As(err, &exitErr) {
						return &ExitError{Code: exitErr.ExitCode()}
					}
					return &ExitError{Code: 1, Err: err}
				}
				return nil
			}

			branch, err := gitx.DefaultBranch(cmd.Context(), repoRoot)
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			if err := os.MkdirAll(config.WorktreesDir(repoRoot), 0o755); err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			worktreePath := filepath.Join(config.WorktreesDir(repoRoot), fmt.Sprintf("manual-%d", time.Now().UnixNano()))
			if err := gitx.AddWorktree(cmd.Context(), repoRoot, worktreePath, branch); err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			defer func() { _ = gitx.RemoveWorktree(context.WithoutCancel(cmd.Context()), repoRoot, worktreePath) }()

			prompt := runner.BuildPrompt(cfg.ID, "manual", "task-run", "manual:"+taskID, branch, task.Prompt)
			if err := runner.RunForeground(cmd.Context(), worktreePath, task.Type, prompt, cmd.OutOrStdout(), cmd.ErrOrStderr()); err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) {
					return &ExitError{Code: exitErr.ExitCode()}
				}
				return &ExitError{Code: 1, Err: err}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&id, "id", "", "task id")
	return cmd
}

func newTaskRemoveCmd(application *app.App) *cobra.Command {
	var id string
	cmd := &cobra.Command{
		Use:   "remove",
		Short: "Remove a task definition",
		RunE: func(cmd *cobra.Command, args []string) error {
			repoRoot, cfg, err := requireProjectConfig(application.CWD)
			if err != nil {
				return err
			}
			taskID := config.NormalizeID(id)
			if _, ok := cfg.Tasks[taskID]; !ok {
				return &ExitError{Code: 1, Err: fmt.Errorf("task %q does not exist", taskID)}
			}
			delete(cfg.Tasks, taskID)
			if err := config.SaveProjectConfig(repoRoot, cfg); err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed task %s\n", taskID)
			for triggerID, trigger := range cfg.Triggers {
				if slices.Contains(trigger.Tasks, taskID) {
					fmt.Fprintf(cmd.ErrOrStderr(), "Warning: trigger %s still references %s. run auto watch trigger remove-task --trigger %s --task %s\n", triggerID, taskID, triggerID, taskID)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&id, "id", "", "task id")
	return cmd
}
