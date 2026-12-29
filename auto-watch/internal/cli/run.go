package cli

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/mistakenot/auto-watch/internal/app"
	"github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/daemon"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/runner"
	"github.com/mistakenot/auto-watch/internal/store"
	"github.com/mistakenot/auto-watch/internal/textout"
	"github.com/mistakenot/auto-watch/internal/timeparse"
	"github.com/spf13/cobra"
)

// validRunStates and validFailureReasons are the closed vocabularies the `run
// list` --state and --reason filters validate against. A filter value outside
// the set is a usage error that lists the valid values.
var validRunStates = []string{
	string(model.RunPending),
	string(model.RunRunning),
	string(model.RunCompleted),
	string(model.RunFailed),
}

var validFailureReasons = daemon.FailureReasons

// runTimeLayout is the UTC, second-precision timestamp format used throughout
// the run resource's JSON and text output.
const runTimeLayout = "2006-01-02T15:04:05Z"

// runListRow is the metadata rung returned by `run list` — ids plus the fields
// an operator scans first. exit_code, failure_reason and completed_at are
// pointers so a running run serialises them as explicit null rather than
// omitting them.
type runListRow struct {
	ID            int64   `json:"id"`
	Project       string  `json:"project"`
	Trigger       string  `json:"trigger"`
	Task          string  `json:"task"`
	State         string  `json:"state"`
	FailureReason *string `json:"failure_reason"`
	ExitCode      *int    `json:"exit_code"`
	Backend       string  `json:"backend"`
	StartedAt     string  `json:"started_at"`
	CompletedAt   *string `json:"completed_at"`
	// AgentSessionID is the Session id the daemon launched the agent with;
	// null for a run that launched no agent.
	AgentSessionID *string `json:"agent_session_id"`
}

// runBinding mirrors the opaque (manager, target) pair the run executed on.
type runBinding struct {
	Manager string `json:"manager"`
	Target  string `json:"target"`
}

// runJSON is the CLI-owned, full-fidelity projection of a RunRecord returned by
// `run get`. It is deliberately NOT the RPC rpcmethods.RunView: it exposes every
// stored field plus a byte-capped output_tail, with explicit null semantics.
type runJSON struct {
	ID            int64      `json:"id"`
	ProjectID     string     `json:"project_id"`
	ProjectPath   string     `json:"project_path"`
	TriggerID     string     `json:"trigger_id"`
	TriggerType   string     `json:"trigger_type"`
	TaskID        string     `json:"task_id"`
	TaskType      string     `json:"task_type"`
	ResourceKey   string     `json:"resource_key"`
	Branch        string     `json:"branch"`
	State         string     `json:"state"`
	FailureReason *string    `json:"failure_reason"`
	ExitCode      *int       `json:"exit_code"`
	StartedAt     string     `json:"started_at"`
	CompletedAt   *string    `json:"completed_at"`
	DeadlineAt    *string    `json:"deadline_at"`
	Binding       runBinding `json:"binding"`
	RuntimeDir    string     `json:"runtime_dir"`
	OutputPath    string     `json:"output_path"`
	ExitPath      string     `json:"exit_path"`
	WorktreePath  *string    `json:"worktree_path"`
	ErrorMessage  string     `json:"error_message"`
	OutputTail    string     `json:"output_tail"`
	// AgentSessionID is the Session id the daemon launched the agent with;
	// null for a run that launched no agent.
	AgentSessionID *string `json:"agent_session_id"`
	// Readonly and Writable are the TaskDef's values when the run was reserved.
	// Both are null when that is not on record: the Event that holds them is
	// missing or has been pruned.
	Readonly *bool    `json:"readonly"`
	Writable []string `json:"writable"`
	// Startup is what claude reported it started with; null when that is not on
	// record (see runner.ReadStartup).
	Startup *runner.Startup `json:"startup"`
}

func newRunCmd(application *app.App) *cobra.Command {
	runCmd := &cobra.Command{
		Use:   "run",
		Short: "Look at past and current runs",
		Long: `Look at past and current runs, in every project. Runs are kept for 7 days after
they end (auto watch start --retention-days). JSON by default; --text for text.`,
	}
	runCmd.AddCommand(
		newRunListCmd(application),
		newRunGetCmd(),
	)
	return runCmd
}

func newRunListCmd(application *app.App) *cobra.Command {
	var (
		textOutput bool
		stateF     string
		taskF      string
		triggerF   string
		projectF   string
		reasonF    string
		sinceF     string
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List runs, newest first (JSON by default)",
		Long: `List runs, newest first, across all projects. Filters combine. A run started
with "auto watch task run" is not recorded, so it is not here.

Each row has the run's id, project, trigger, task, state, failure_reason,
exit_code and times, and agent_session_id for a Claude run. For the error and
output use "auto watch run get <id>".`,
		Example: `  auto watch run list --state failed --since 7d
  auto watch run list --project my-project --task triage-prs --text`,
		RunE: func(cmd *cobra.Command, args []string) error {
			filter := &store.RunListFilter{
				State:     config.NormalizeID(stateF),
				TaskID:    config.NormalizeID(taskF),
				TriggerID: config.NormalizeID(triggerF),
				ProjectID: config.NormalizeID(projectF),
				Reason:    config.NormalizeID(reasonF),
			}
			if filter.State != "" && !slices.Contains(validRunStates, filter.State) {
				return &ExitError{Code: 1, Err: fmt.Errorf("invalid --state %q; valid values: %s", filter.State, strings.Join(validRunStates, ", "))}
			}
			if filter.Reason != "" && !slices.Contains(validFailureReasons, filter.Reason) {
				return &ExitError{Code: 1, Err: fmt.Errorf("invalid --reason %q; valid values: %s", filter.Reason, strings.Join(validFailureReasons, ", "))}
			}
			if strings.TrimSpace(sinceF) != "" {
				parsed, err := timeparse.ParseSince(nowUTC(application.Now), sinceF)
				if err != nil {
					return &ExitError{Code: 1, Err: err}
				}
				filter.Since = &parsed
			}

			db, err := openStore(cmd.Context())
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			defer func() { _ = db.Close() }()

			runs, err := db.ListRunsFiltered(cmd.Context(), filter)
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			rows := make([]runListRow, 0, len(runs))
			for i := range runs {
				rows = append(rows, toRunListRow(&runs[i]))
			}

			if textOutput {
				writeRunListText(cmd.OutOrStdout(), rows)
				return nil
			}
			if err := textout.WriteJSON(cmd.OutOrStdout(), rows); err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&textOutput, "text", false, "output a text table instead of JSON")
	cmd.Flags().StringVar(&stateF, "state", "", "only runs in this state: "+strings.Join(validRunStates, ", "))
	cmd.Flags().StringVar(&taskF, "task", "", "only runs of this task id")
	cmd.Flags().StringVar(&triggerF, "trigger", "", "only runs fired by this trigger id")
	cmd.Flags().StringVar(&projectF, "project", "", "only runs in this project id (default: all projects)")
	cmd.Flags().StringVar(&reasonF, "reason", "", "only runs that failed for this reason: "+strings.Join(validFailureReasons, ", "))
	cmd.Flags().StringVar(&sinceF, "since", "", "only runs started since then: "+timeparse.Formats)
	return cmd
}

func newRunGetCmd() *cobra.Command {
	var textOutput bool
	cmd := &cobra.Command{
		Use:   "get <id>",
		Short: "Show everything about one run (JSON by default)",
		Long: `Show everything about one run: state, failure_reason, error_message, exit code,
times, where its files are, whether it was readonly, and the end of its output
(output_tail; the whole of it is in the file at output_path).

For a Claude run the daemon started:
  - claude-stream.jsonl in runtime_dir has every message so far, one JSON object
    a line. Use it to follow a live run or see what a failed one did.
  - The output has only errors until the daemon ends the run; then the final
    answer is added.
  - startup is what Claude reported when it started: claude_version, cwd,
    mcp_servers with their status (pending: still connecting at that moment, not
    failed) and the number of skills. null if it never reported it.
  - agent_session_id names Claude's own transcript:
    find ~/.claude/projects -name "<agent_session_id>.jsonl"

With --text a failed run also gets next_step: what to do about its reason. The
same advice for every reason is in "auto watch docs".`,
		Example: `  auto watch run get 1234
  auto watch run get 1234 --text`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(strings.TrimSpace(args[0]), 10, 64)
			if err != nil {
				return &ExitError{Code: 1, Err: fmt.Errorf("invalid run id %q; a run id is a number, list them with: auto watch run list", args[0])}
			}
			db, err := openStore(cmd.Context())
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			defer func() { _ = db.Close() }()

			run, err := db.GetRun(cmd.Context(), id)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return &ExitError{Code: 1, Err: fmt.Errorf("run %d not found — list runs with: auto watch run list", id)}
				}
				return &ExitError{Code: 1, Err: err}
			}

			projection := toRunJSON(&run)
			meta, found, err := db.RunEventMetadata(cmd.Context(), id, "task_reserved")
			if err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			if found {
				projection.setReadonly(meta)
			}
			// A record that cannot be read must not hide the rest of the run.
			projection.Startup, err = runner.ReadStartup(run.RuntimeDir)
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: startup is not shown: %v\n", err)
			}
			if textOutput {
				writeRunGetText(cmd.OutOrStdout(), &projection)
				return nil
			}
			if err := textout.WriteJSON(cmd.OutOrStdout(), &projection); err != nil {
				return &ExitError{Code: 1, Err: err}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&textOutput, "text", false, "output text instead of JSON")
	return cmd
}

func toRunListRow(run *model.RunRecord) runListRow {
	row := runListRow{
		ID:        run.ID,
		Project:   run.ProjectID,
		Trigger:   run.TriggerID,
		Task:      run.TaskID,
		State:     string(run.State),
		Backend:   run.Backend,
		StartedAt: run.StartedAt.UTC().Format(runTimeLayout),
	}
	if run.FailureReason != "" {
		reason := run.FailureReason
		row.FailureReason = &reason
	}
	if run.ExitCode != nil {
		code := *run.ExitCode
		row.ExitCode = &code
	}
	if !run.CompletedAt.IsZero() {
		completed := run.CompletedAt.UTC().Format(runTimeLayout)
		row.CompletedAt = &completed
	}
	if run.AgentSessionID != "" {
		id := run.AgentSessionID
		row.AgentSessionID = &id
	}
	return row
}

func toRunJSON(run *model.RunRecord) runJSON {
	out := runJSON{
		ID:           run.ID,
		ProjectID:    run.ProjectID,
		ProjectPath:  run.ProjectPath,
		TriggerID:    run.TriggerID,
		TriggerType:  run.TriggerType,
		TaskID:       run.TaskID,
		TaskType:     run.TaskType,
		ResourceKey:  run.ResourceKey,
		Branch:       run.Branch,
		State:        string(run.State),
		Binding:      runBinding{Manager: run.Backend, Target: run.BackendTarget},
		RuntimeDir:   run.RuntimeDir,
		OutputPath:   run.OutputPath,
		ExitPath:     run.ExitPath,
		ErrorMessage: run.ErrorMessage,
		StartedAt:    run.StartedAt.UTC().Format(runTimeLayout),
		OutputTail:   daemon.TailOutput(run.OutputPath, daemon.OutputTailMaxBytes),
	}
	if run.FailureReason != "" {
		reason := run.FailureReason
		out.FailureReason = &reason
	}
	if run.ExitCode != nil {
		code := *run.ExitCode
		out.ExitCode = &code
	}
	if !run.CompletedAt.IsZero() {
		completed := run.CompletedAt.UTC().Format(runTimeLayout)
		out.CompletedAt = &completed
	}
	if run.DeadlineAt != nil {
		deadline := run.DeadlineAt.UTC().Format(runTimeLayout)
		out.DeadlineAt = &deadline
	}
	if run.WorktreePath != "" {
		worktree := run.WorktreePath
		out.WorktreePath = &worktree
	}
	if run.AgentSessionID != "" {
		id := run.AgentSessionID
		out.AgentSessionID = &id
	}
	return out
}

// setReadonly fills Readonly and Writable from the run's task_reserved Event,
// which names them only for a readonly run.
func (r *runJSON) setReadonly(meta map[string]any) {
	readonly, _ := meta["readonly"].(bool)
	r.Readonly = &readonly
	r.Writable = []string{}
	folders, _ := meta["writable"].([]any)
	for _, folder := range folders {
		if name, ok := folder.(string); ok {
			r.Writable = append(r.Writable, name)
		}
	}
}

func writeRunListText(w interface{ Write([]byte) (int, error) }, rows []runListRow) {
	fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", "ID", "STATE", "TASK", "TRIGGER", "PROJECT", "BACKEND", "REASON", "SESSION", "STARTED")
	for i := range rows {
		row := rows[i]
		reason := "-"
		if row.FailureReason != nil {
			reason = *row.FailureReason
		}
		exit := ""
		if row.ExitCode != nil {
			exit = " exit=" + strconv.Itoa(*row.ExitCode)
		}
		session := "-"
		if row.AgentSessionID != nil {
			session = *row.AgentSessionID
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s%s\n",
			row.ID, row.State, row.Task, row.Trigger, row.Project, row.Backend, reason, session, row.StartedAt, exit)
	}
}

func writeRunGetText(w interface{ Write([]byte) (int, error) }, run *runJSON) {
	readonly, writable := "null", "null"
	if run.Readonly != nil {
		readonly, writable = strconv.FormatBool(*run.Readonly), strings.Join(run.Writable, ", ")
	}
	fields := [][2]string{
		{"id", strconv.FormatInt(run.ID, 10)},
		{"project_id", run.ProjectID},
		{"project_path", run.ProjectPath},
		{"trigger_id", run.TriggerID},
		{"trigger_type", run.TriggerType},
		{"task_id", run.TaskID},
		{"task_type", run.TaskType},
		{"resource_key", run.ResourceKey},
		{"branch", run.Branch},
		{"state", run.State},
		{"failure_reason", strOrNull(run.FailureReason)},
		{"exit_code", intPtrOrNull(run.ExitCode)},
		{"started_at", run.StartedAt},
		{"completed_at", strOrNull(run.CompletedAt)},
		{"deadline_at", strOrNull(run.DeadlineAt)},
		{"binding", fmt.Sprintf("%s/%s", run.Binding.Manager, run.Binding.Target)},
		{"agent_session_id", strOrNull(run.AgentSessionID)},
		{"runtime_dir", run.RuntimeDir},
		{"output_path", run.OutputPath},
		{"exit_path", run.ExitPath},
		{"worktree_path", strOrNull(run.WorktreePath)},
		{"readonly", readonly},
		{"writable", writable},
		{"startup", startupText(run.Startup)},
		{"error_message", run.ErrorMessage},
	}
	if run.FailureReason != nil {
		if help, ok := failureReasonHelp[*run.FailureReason]; ok {
			fields = append(fields, [2]string{"next_step", help.Next})
		}
	}
	fields = append(fields, [2]string{"output_tail", run.OutputTail})
	for _, f := range fields {
		fmt.Fprintf(w, "%s: %s\n", f[0], f[1])
	}
}

// startupText renders Startup on one line, each MCP server as name=status.
func startupText(startup *runner.Startup) string {
	if startup == nil {
		return "null"
	}
	servers := "null"
	if startup.MCPServers != nil {
		parts := make([]string, 0, len(startup.MCPServers))
		for _, server := range startup.MCPServers {
			parts = append(parts, server.Name+"="+server.Status)
		}
		servers = "[" + strings.Join(parts, ", ") + "]"
	}
	return fmt.Sprintf("claude_version=%s cwd=%s skills=%s mcp_servers=%s", startup.ClaudeVersion, startup.Cwd, intPtrOrNull(startup.Skills), servers)
}

func strOrNull(s *string) string {
	if s == nil {
		return "null"
	}
	return *s
}

func intPtrOrNull(v *int) string {
	if v == nil {
		return "null"
	}
	return strconv.Itoa(*v)
}
