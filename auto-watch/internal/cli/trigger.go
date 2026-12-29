package cli

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/mistakenot/auto-watch/internal/app"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/textout"
	"github.com/spf13/cobra"
)

func newTriggerCmd(application *app.App) *cobra.Command {
	triggerCmd := &cobra.Command{
		Use:   "trigger",
		Short: "Define when tasks run: on a schedule, or when a file appears",
		Long: `Define when tasks run. A trigger fires the tasks it lists; one with no tasks
does nothing. Run these inside the project's repo. The daemon picks changes up
within a minute; no restart.`,
	}
	triggerCmd.AddCommand(
		newTriggerCreateCmd(application),
		newTriggerAddTaskCmd(application),
		newTriggerRemoveTaskCmd(application),
		newTriggerListCmd(application),
		newTriggerRemoveCmd(application),
	)
	return triggerCmd
}

func newTriggerCreateCmd(application *app.App) *cobra.Command {
	var id string
	var triggerType string
	var cronExpr string
	var globPattern string
	var onlyIfBranchChanged string
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a trigger, or replace the one with the same id, keeping its tasks",
		Long: `Create a trigger, or replace the one with the same id. Then list its tasks with
"auto watch trigger add-task".

Replacing keeps the tasks the trigger already lists. Every other option is
replaced: one you leave out returns to its default. To drop a task, use
"auto watch trigger remove-task".

Types:
  cron          fires on a schedule. Needs --cron. May use
                --only-if-branch-changed. --glob is ignored.
  file_created  fires when a file matching --glob appears. Needs --glob. Files
                already there on its first check do not fire it. --cron and
                --only-if-branch-changed are ignored.

A cron time missed while the daemon was down fires once when it is back, not
once per missed time.

Changing an existing trigger to file_created, or changing its --glob, can fire
it once for files already there that it was not matching before.`,
		Example: `  auto watch trigger create --id weekday-mornings --cron "0 9 * * 1-5"
  auto watch trigger add-task --trigger weekday-mornings --task triage-prs

  # Change the schedule; triage-prs stays linked
  auto watch trigger create --id weekday-mornings --cron "0 8 * * 1-5"

  # Only when main has new commits
  auto watch trigger create --id nightly --cron "0 2 * * *" --only-if-branch-changed main

  auto watch trigger create --id new-docs --type file_created --glob "docs/**/*.md"`,
		RunE: func(cmd *cobra.Command, args []string) error {
			triggerID := config.NormalizeID(id)
			if triggerID == "" {
				return &ExitError{Code: 1, Err: errors.New("--id is required; it names the trigger, e.g. --id weekday-mornings")}
			}
			var def model.TriggerDef
			switch triggerType {
			case "cron":
				if strings.TrimSpace(cronExpr) == "" {
					return &ExitError{Code: 1, Err: errors.New("--cron is required for cron triggers, e.g. --cron \"0 9 * * 1-5\" for 09:00 on weekdays")}
				}
				if _, err := config.ParseCron(cronExpr); err != nil {
					return &ExitError{Code: 1, Err: fmt.Errorf("invalid --cron %q: %w; use minute hour day-of-month month day-of-week, e.g. \"0 9 * * 1-5\" for 09:00 on weekdays", cronExpr, err)}
				}
				def = model.TriggerDef{
					Type:                "cron",
					When:                strings.TrimSpace(cronExpr),
					Tasks:               []string{},
					OnlyIfBranchChanged: strings.TrimSpace(onlyIfBranchChanged),
				}
			case "file_created":
				if strings.TrimSpace(globPattern) == "" {
					return &ExitError{Code: 1, Err: errors.New("--glob is required for file_created triggers, e.g. --glob \"docs/**/*.md\"")}
				}
				def = model.TriggerDef{
					Type:  "file_created",
					Glob:  strings.TrimSpace(globPattern),
					Tasks: []string{},
				}
			default:
				return &ExitError{Code: 1, Err: fmt.Errorf("invalid --type %q; valid values: %s", triggerType, strings.Join(model.TriggerTypes, ", "))}
			}
			repoRoot, cfg, err := requireProjectConfig(application.CWD)
			if err != nil {
				return err
			}
			// Replacing a Trigger keeps its links: dropping them here would stop
			// the work without a word. A new Trigger has none to keep.
			def.Tasks = append(def.Tasks, cfg.Triggers[triggerID].Tasks...)
			cfg.Triggers[triggerID] = def
			if err := saveValidatedProjectConfig(repoRoot, cfg, application.Backends.Names()); err != nil {
				return err
			}
			if len(def.Tasks) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "Saved trigger %s (no tasks)\nIt does nothing until you link one: %s\n", triggerID, addTaskCommand(triggerID))
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Saved trigger %s (tasks: %s)\n", triggerID, strings.Join(def.Tasks, ", "))
			return nil
		},
	}
	cmd.Flags().StringVar(&id, "id", "", "trigger id: lowercase letters, digits and single hyphens, e.g. weekday-mornings (required)")
	cmd.Flags().StringVar(&triggerType, "type", "cron", "what makes it fire: "+strings.Join(model.TriggerTypes, " or "))
	cmd.Flags().StringVar(&cronExpr, "cron", "", "cron only, required: minute hour day-of-month month day-of-week, in this machine's local time; \"0 9 * * 1-5\" is 09:00 on weekdays")
	cmd.Flags().StringVar(&globPattern, "glob", "", "file_created only, required: path pattern from the repo root; ** matches any depth, e.g. \"docs/**/*.md\"")
	cmd.Flags().StringVar(&onlyIfBranchChanged, "only-if-branch-changed", "", "cron only: skip unless this local `branch` has moved since the last fire")
	return cmd
}

// addTaskCommand is the command that links a TaskDef to a Trigger.
func addTaskCommand(triggerID string) string {
	return "auto watch trigger add-task --trigger " + triggerID + " --task <task-id>"
}

func newTriggerAddTaskCmd(application *app.App) *cobra.Command {
	var triggerFlag string
	var taskFlag string
	cmd := &cobra.Command{
		Use:   "add-task",
		Short: "Make a trigger fire a task",
		Long: `Make a trigger fire a task. Both must exist. A trigger can fire several tasks,
and several triggers can fire one task. Adding a task twice has no effect.`,
		Example: `  auto watch trigger add-task --trigger weekday-mornings --task triage-prs`,
		RunE: func(cmd *cobra.Command, args []string) error {
			repoRoot, cfg, err := requireProjectConfig(application.CWD)
			if err != nil {
				return err
			}
			triggerID, err := requireID("trigger", triggerFlag, listTriggersCommand)
			if err != nil {
				return err
			}
			taskID, err := requireID("task", taskFlag, listTasksCommand)
			if err != nil {
				return err
			}
			trigger, ok := cfg.Triggers[triggerID]
			if !ok {
				return noSuchTrigger(triggerID)
			}
			if _, ok := cfg.Tasks[taskID]; !ok {
				return noSuchTask(taskID)
			}
			trigger.Tasks = append(trigger.Tasks, taskID)
			trigger.Tasks = normalizeTaskSet(trigger.Tasks)
			cfg.Triggers[triggerID] = trigger
			if err := saveValidatedProjectConfig(repoRoot, cfg, application.Backends.Names()); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Linked task %s to trigger %s\n", taskID, triggerID)
			return nil
		},
	}
	cmd.Flags().StringVar(&triggerFlag, "trigger", "", "id of the trigger, from auto watch trigger list (required)")
	cmd.Flags().StringVar(&taskFlag, "task", "", "id of the task, from auto watch task list (required)")
	return cmd
}

func newTriggerRemoveTaskCmd(application *app.App) *cobra.Command {
	var triggerFlag string
	var taskFlag string
	cmd := &cobra.Command{
		Use:   "remove-task",
		Short: "Stop a trigger firing a task; also how to pause a task",
		Long: `Stop a trigger firing a task. Both stay defined. A run already going is not
stopped.

This is how to pause a task: add it back to resume. If it was the trigger's only
task, "auto watch health" reports trigger_without_tasks and exits 1 until you
add a task or remove the trigger.`,
		Example: `  # Pause
  auto watch trigger remove-task --trigger weekday-mornings --task triage-prs
  # Resume
  auto watch trigger add-task --trigger weekday-mornings --task triage-prs`,
		RunE: func(cmd *cobra.Command, args []string) error {
			repoRoot, cfg, err := requireProjectConfig(application.CWD)
			if err != nil {
				return err
			}
			triggerID, err := requireID("trigger", triggerFlag, listTriggersCommand)
			if err != nil {
				return err
			}
			taskID, err := requireID("task", taskFlag, listTasksCommand)
			if err != nil {
				return err
			}
			trigger, ok := cfg.Triggers[triggerID]
			if !ok {
				return noSuchTrigger(triggerID)
			}
			if !slices.Contains(trigger.Tasks, taskID) {
				fmt.Fprintf(cmd.OutOrStdout(), "Trigger %s does not list task %s, so nothing changed (tasks: %s)\n", triggerID, taskID, dashIfEmpty(strings.Join(trigger.Tasks, ", ")))
				return nil
			}
			filtered := make([]string, 0, len(trigger.Tasks))
			for _, linkedTask := range trigger.Tasks {
				if linkedTask != taskID {
					filtered = append(filtered, linkedTask)
				}
			}
			trigger.Tasks = filtered
			cfg.Triggers[triggerID] = trigger
			if err := saveValidatedProjectConfig(repoRoot, cfg, application.Backends.Names()); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Unlinked task %s from trigger %s\n", taskID, triggerID)
			if len(trigger.Tasks) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "Trigger %s now has no tasks: auto watch health reports that and exits 1 until you link one (%s) or remove it (auto watch trigger remove --id %s)\n", triggerID, addTaskCommand(triggerID), triggerID)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&triggerFlag, "trigger", "", "id of the trigger, from auto watch trigger list (required)")
	cmd.Flags().StringVar(&taskFlag, "task", "", "id of the task, from auto watch task list (required)")
	return cmd
}

func newTriggerListCmd(application *app.App) *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List this project's triggers and the tasks they fire",
		Long: `List this project's triggers. Text columns, separated by tabs: id, type,
schedule or glob, and the tasks it fires. An invalid trigger is reported on
stderr (in --json, under "errors") and makes the command exit 1; the valid ones
are still listed.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			repoRoot, cfg, err := requireProjectConfig(application.CWD)
			if err != nil {
				return err
			}
			type triggerRow struct {
				ID                  string   `json:"id"`
				Type                string   `json:"type"`
				When                string   `json:"when,omitempty"`
				Glob                string   `json:"glob,omitempty"`
				OnlyIfBranchChanged string   `json:"onlyIfBranchChanged,omitempty"`
				Tasks               []string `json:"tasks"`
			}
			rows := []triggerRow{}
			errs := []model.ValidationError{}
			taskSet := map[string]struct{}{}
			for id, task := range cfg.Tasks {
				if len(config.ValidateTaskEntry(repoRoot, id, task, application.Backends.Names())) == 0 {
					taskSet[id] = struct{}{}
				}
			}
			ids := make([]string, 0, len(cfg.Triggers))
			for id := range cfg.Triggers {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			for _, id := range ids {
				trigger := cfg.Triggers[id]
				if validationErrs := config.ValidateTriggerEntry(id, &trigger, taskSet); len(validationErrs) > 0 {
					errs = append(errs, validationErrs...)
					continue
				}
				rows = append(rows, triggerRow{
					ID:                  id,
					Type:                trigger.Type,
					When:                trigger.When,
					Glob:                trigger.Glob,
					OnlyIfBranchChanged: trigger.OnlyIfBranchChanged,
					Tasks:               append([]string(nil), trigger.Tasks...),
				})
			}
			if jsonOutput {
				payload := map[string]any{"triggers": rows, "errors": errs}
				if err := textout.WriteJSON(cmd.OutOrStdout(), payload); err != nil {
					return &ExitError{Code: 1, Err: err}
				}
			} else {
				for _, row := range rows {
					extra := ""
					switch row.Type {
					case "cron":
						extra = row.When
						if row.OnlyIfBranchChanged != "" {
							extra += " branch=" + row.OnlyIfBranchChanged
						}
					case "file_created":
						extra = "glob=" + row.Glob
					}
					fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\ttasks=%s\n", row.ID, row.Type, extra, strings.Join(row.Tasks, ","))
				}
				writeValidationErrors(cmd.ErrOrStderr(), errs)
			}
			if len(errs) > 0 {
				return &ExitError{Code: 1}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output JSON instead of text")
	return cmd
}

func newTriggerRemoveCmd(application *app.App) *cobra.Command {
	var id string
	cmd := &cobra.Command{
		Use:   "remove",
		Short: "Delete a trigger; its tasks stay defined",
		Long: `Delete a trigger from project.json. Its tasks stay defined. A run already going
is not stopped.`,
		Example: `  auto watch trigger remove --id weekday-mornings`,
		RunE: func(cmd *cobra.Command, args []string) error {
			repoRoot, cfg, err := requireProjectConfig(application.CWD)
			if err != nil {
				return err
			}
			triggerID, err := requireID("id", id, listTriggersCommand)
			if err != nil {
				return err
			}
			if _, ok := cfg.Triggers[triggerID]; !ok {
				return noSuchTrigger(triggerID)
			}
			delete(cfg.Triggers, triggerID)
			if err := config.SaveProjectConfig(repoRoot, cfg); err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed trigger %s\n", triggerID)
			return nil
		},
	}
	cmd.Flags().StringVar(&id, "id", "", "id of the trigger, from auto watch trigger list (required)")
	return cmd
}
