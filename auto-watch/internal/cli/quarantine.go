package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/mistakenot/auto-watch/internal/app"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/store"
	"github.com/mistakenot/auto-watch/internal/textout"
	"github.com/spf13/cobra"
)

// taskFailureView is a TaskDef's stored failure streak as `task list` shows
// it. The zero value is a healthy TaskDef.
type taskFailureView struct {
	ConsecutiveFailures int    `json:"consecutive_failures"`
	TaskFailures        int    `json:"task_failures"`
	Quarantined         bool   `json:"quarantined"`
	LastFailureAt       string `json:"last_failure_at,omitempty"`
	QuarantinedAt       string `json:"quarantined_at,omitempty"`
	// NextEligibleAt is when the backoff window ends. Absent for a quarantined
	// TaskDef, which no Trigger dispatches until it is unquarantined.
	NextEligibleAt string `json:"next_eligible_at,omitempty"`
}

// statusText is the text-mode column: "-" (healthy), "failing(n)" or
// "quarantined(n)", n being the consecutive failures.
func (v taskFailureView) statusText() string {
	switch {
	case v.Quarantined:
		return fmt.Sprintf("quarantined(%d)", v.ConsecutiveFailures)
	case v.ConsecutiveFailures > 0:
		return fmt.Sprintf("failing(%d)", v.ConsecutiveFailures)
	default:
		return "-"
	}
}

func newTaskFailureView(st *store.TaskFailureState) taskFailureView {
	view := taskFailureView{ConsecutiveFailures: st.ConsecutiveFailures, TaskFailures: st.TaskFailures, Quarantined: st.Quarantined()}
	if !st.LastFailureAt.IsZero() {
		view.LastFailureAt = st.LastFailureAt.UTC().Format(time.RFC3339)
	}
	if st.Quarantined() {
		view.QuarantinedAt = st.QuarantinedAt.UTC().Format(time.RFC3339)
	} else if st.ConsecutiveFailures > 0 && !st.LastFailureAt.IsZero() {
		view.NextEligibleAt = daemon.NextEligible(st.ConsecutiveFailures, st.LastFailureAt).UTC().Format(time.RFC3339)
	}
	return view
}

// loadTaskFailureViews reads the failure streaks of one Project's TaskDefs,
// keyed by TaskDef id. `task list` is an inventory command, so it never
// creates the store and a store it cannot read costs only this column: the
// problem is reported on stderr and every TaskDef lists as healthy.
func loadTaskFailureViews(ctx context.Context, stderr io.Writer, projectID string) map[string]taskFailureView {
	views := map[string]taskFailureView{}
	path, err := config.DBPath()
	if err != nil {
		return views
	}
	if _, err := os.Stat(path); err != nil {
		return views
	}
	db, err := openStore(ctx)
	if err == nil {
		defer func() { _ = db.Close() }()
		var states []store.TaskFailureState
		if states, err = db.ListTaskFailureStates(ctx, projectID); err == nil {
			for i := range states {
				views[states[i].TaskID] = newTaskFailureView(&states[i])
			}
			return views
		}
	}
	fmt.Fprintf(stderr, "Warning: cannot read failure state from the watch store (%v); run auto watch doctor\n", err)
	return views
}

// quarantineIssues reports every quarantined TaskDef as a task_quarantined
// health issue whose message carries the remediation.
func quarantineIssues(ctx context.Context, db *store.Store) ([]model.HealthIssue, error) {
	states, err := db.ListTaskFailureStates(ctx, "")
	if err != nil {
		return nil, err
	}
	issues := []model.HealthIssue{}
	for i := range states {
		st := &states[i]
		if !st.Quarantined() {
			continue
		}
		issues = append(issues, model.HealthIssue{
			Type:     "task_quarantined",
			Severity: "warn",
			Message: fmt.Sprintf("quarantined since %s after %d failed runs of its own; no Trigger dispatches it. Inspect with: auto watch run list --state failed --task %s --project %s; then fix the TaskDef (an edited command or prompt lifts the quarantine) or run: %s",
				st.QuarantinedAt.UTC().Format(time.RFC3339), st.TaskFailures, st.TaskID, st.ProjectID, daemon.UnquarantineCommand(st.ProjectID, st.TaskID)),
			ProjectID: st.ProjectID,
			TaskID:    st.TaskID,
			Count:     st.ConsecutiveFailures,
		})
	}
	return issues, nil
}

// loadQuarantineAfter reads quarantine_after_failures from the global watch
// settings. Zero means "not set" (the daemon default applies).
func loadQuarantineAfter() (int, error) {
	settings, err := config.LoadSettings()
	if err != nil {
		return 0, fmt.Errorf("load global watch settings: %w; fix or remove the file", err)
	}
	if settings.QuarantineAfterFailures < 0 {
		path, _ := config.SettingsPath()
		return 0, fmt.Errorf("global watch settings are invalid: quarantine_after_failures is %d; set it to 1 or more in %s, or remove it to use the default of %d",
			settings.QuarantineAfterFailures, path, daemon.DefaultQuarantineAfter)
	}
	return settings.QuarantineAfterFailures, nil
}

func newTaskUnquarantineCmd(application *app.App) *cobra.Command {
	var textOutput bool
	cmd := &cobra.Command{
		Use:   "unquarantine <project> <task>",
		Short: "Lift a TaskDef's quarantine and clear its failure streak",
		Long: `Lift the quarantine on a TaskDef and clear its failure streak, so its Triggers
dispatch it again from the next tick (no daemon restart needed).

A TaskDef is quarantined after quarantine_after_failures consecutive failed
runs (global watch setting, default 8). See which are quarantined with
"auto watch health" or "auto watch task list". Clearing a TaskDef that is only
backing off, or has no failures at all, succeeds and reports what it found.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			projectID := config.NormalizeID(args[0])
			taskID := config.NormalizeID(args[1])
			if projectID == "" || taskID == "" {
				return &ExitError{Code: 1, Err: errors.New("project and task ids must not be empty; usage: auto watch task unquarantine <project> <task>")}
			}
			db, err := openStore(cmd.Context())
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			defer func() { _ = db.Close() }()

			previous, found, err := db.ClearTaskFailureState(cmd.Context(), projectID, taskID, nowUTC(application.Now))
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			if !found {
				// Nothing stored: tell a typo apart from a healthy TaskDef.
				if err := requireRegisteredTask(projectID, taskID); err != nil {
					return &ExitError{Code: 1, Err: err}
				}
			}
			cleared := found && (previous.Quarantined() || previous.ConsecutiveFailures > 0)
			if cleared {
				if _, err := db.InsertEvent(cmd.Context(), &store.EventInput{
					Timestamp: nowUTC(application.Now),
					Level:     "info",
					EventType: "task_unquarantined",
					ProjectID: projectID,
					TaskID:    taskID,
					Message:   fmt.Sprintf("task %s unquarantined; cleared its failure streak of %d", taskID, previous.ConsecutiveFailures),
					Metadata: map[string]any{
						"consecutive_failures": previous.ConsecutiveFailures,
						"was_quarantined":      previous.Quarantined(),
					},
				}); err != nil {
					return &ExitError{Code: 1, Err: err}
				}
			}
			if textOutput {
				switch {
				case previous.Quarantined():
					fmt.Fprintf(cmd.OutOrStdout(), "Unquarantined task %s in project %s (cleared %d consecutive failures)\n", taskID, projectID, previous.ConsecutiveFailures)
				case cleared:
					fmt.Fprintf(cmd.OutOrStdout(), "Task %s in project %s was not quarantined; cleared %d consecutive failures\n", taskID, projectID, previous.ConsecutiveFailures)
				default:
					fmt.Fprintf(cmd.OutOrStdout(), "Task %s in project %s was not quarantined and had no failure streak\n", taskID, projectID)
				}
				return nil
			}
			if err := textout.WriteJSON(cmd.OutOrStdout(), map[string]any{
				"project_id":       projectID,
				"task_id":          taskID,
				"was_quarantined":  previous.Quarantined(),
				"cleared_failures": previous.ConsecutiveFailures,
			}); err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&textOutput, "text", false, "output human-readable text instead of JSON")
	return cmd
}

// requireRegisteredTask fails when projectID is not a registered Project or
// taskID is not one of its TaskDefs, naming the command that lists the valid
// ids.
func requireRegisteredTask(projectID, taskID string) error {
	path, err := config.ProjectsPath()
	if err != nil {
		return err
	}
	registry, err := config.LoadGlobalConfig(path)
	if err != nil {
		return fmt.Errorf("load project registry %s: %w; run auto watch doctor", path, err)
	}
	for i := range registry.Projects {
		if registry.Projects[i].ID != projectID {
			continue
		}
		cfg, err := config.LoadProjectConfig(registry.Projects[i].Path)
		if err != nil {
			return fmt.Errorf("load config of project %q: %w; run auto watch doctor", projectID, err)
		}
		if _, ok := cfg.Tasks[taskID]; !ok {
			return fmt.Errorf("task %q does not exist in project %q; list its tasks with: auto watch task list (run inside %s)", taskID, projectID, registry.Projects[i].Path)
		}
		return nil
	}
	return fmt.Errorf("project %q is not registered; registered projects are listed in %s (register one with: auto watch init)", projectID, path)
}
