package cli_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	watchconfig "github.com/mistakenot/auto-watch/internal/config"
	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/store"
	"github.com/mistakenot/auto-watch/internal/testutil"
)

// failRuns records n consecutive failed runs of project:task in the watch
// store, quarantining at the given threshold, the last one at lastFailure.
func failRuns(t *testing.T, projectID, taskID string, n, quarantineAfter int, lastFailure time.Time) {
	t.Helper()
	path, err := watchconfig.DBPath()
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for i := range n {
		at := lastFailure.Add(-time.Duration(n-1-i) * time.Minute)
		id, err := db.ReserveRun(ctx, &store.ReserveRunInput{
			ProjectID: projectID, ProjectPath: "/tmp/x", TriggerID: "t", TriggerType: "cron",
			TaskID: taskID, TaskType: "bash", ResourceKey: "cron:t", StartedAt: at,
		})
		if err != nil {
			t.Fatalf("reserve run: %v", err)
		}
		if _, err := db.MarkRunTerminalWithStreak(ctx, &store.RunTerminalInput{
			RunID: id, State: model.RunFailed, CompletedAt: at, ErrorMessage: "boom",
			FailureReason: "exit_nonzero", TaskFailure: true, QuarantineAfter: quarantineAfter,
		}); err != nil {
			t.Fatalf("mark run failed: %v", err)
		}
	}
}

type taskListRow struct {
	ID                  string `json:"id"`
	ConsecutiveFailures *int   `json:"consecutive_failures"`
	Quarantined         *bool  `json:"quarantined"`
	LastFailureAt       string `json:"last_failure_at"`
	QuarantinedAt       string `json:"quarantined_at"`
	NextEligibleAt      string `json:"next_eligible_at"`
}

func taskListRows(t *testing.T, env *testutil.Env, repoRoot string) map[string]taskListRow {
	t.Helper()
	stdout, stderr, code := env.RunCLI(repoRoot, "task", "list", "--json")
	if code != 0 {
		t.Fatalf("task list --json failed: %s", stderr)
	}
	var payload struct {
		Tasks []taskListRow `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		t.Fatalf("unmarshal task list: %v\n%s", err, stdout)
	}
	rows := map[string]taskListRow{}
	for _, row := range payload.Tasks {
		if row.ConsecutiveFailures == nil || row.Quarantined == nil {
			t.Fatalf("row %s lacks consecutive_failures/quarantined keys:\n%s", row.ID, stdout)
		}
		rows[row.ID] = row
	}
	return rows
}

// newQuarantineEnv is a Project "demo" with three bash TaskDefs: healthy,
// flaky (3 failures, backing off) and broken (quarantined on its 2nd failure).
func newQuarantineEnv(t *testing.T) (*testutil.Env, string, time.Time) {
	t.Helper()
	env := testutil.NewEnv(t)
	repoRoot := env.NewRepo("demo")
	if _, stderr, code := env.RunCLI(repoRoot, "init", "--project-id", "demo"); code != 0 {
		t.Fatalf("init failed: %s", stderr)
	}
	for _, id := range []string{"healthy", "flaky", "broken"} {
		if _, stderr, code := env.RunCLI(repoRoot, "task", "create", "--id", id, "--bash", "exit 1"); code != 0 {
			t.Fatalf("task create %s failed: %s", id, stderr)
		}
	}
	last := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	failRuns(t, "demo", "flaky", 3, 8, last)
	failRuns(t, "demo", "broken", 2, 2, last)
	return env, repoRoot, last
}

// `task list` shows each TaskDef's stored failure streak in both modes.
func TestTaskListShowsFailureStreakAndQuarantine(t *testing.T) {
	env, repoRoot, last := newQuarantineEnv(t)
	rows := taskListRows(t, env, repoRoot)

	if row := rows["healthy"]; *row.ConsecutiveFailures != 0 || *row.Quarantined || row.LastFailureAt != "" || row.NextEligibleAt != "" {
		t.Fatalf("healthy row = %+v, want a zero streak", row)
	}
	// 3 failures: a 4-minute window after the last failure.
	wantNext := last.Add(4 * time.Minute).Format(time.RFC3339)
	if row := rows["flaky"]; *row.ConsecutiveFailures != 3 || *row.Quarantined || row.LastFailureAt != last.Format(time.RFC3339) || row.NextEligibleAt != wantNext || row.QuarantinedAt != "" {
		t.Fatalf("flaky row = %+v, want 3 failures backing off until %s", row, wantNext)
	}
	if row := rows["broken"]; *row.ConsecutiveFailures != 2 || !*row.Quarantined || row.QuarantinedAt != last.Format(time.RFC3339) || row.NextEligibleAt != "" {
		t.Fatalf("broken row = %+v, want quarantined at %s with no next_eligible_at", row, last.Format(time.RFC3339))
	}

	stdout, stderr, code := env.RunCLI(repoRoot, "task", "list")
	if code != 0 {
		t.Fatalf("task list failed: %s", stderr)
	}
	want := "broken\tbash\t-\t-\tquarantined(2)\t-\texit 1\n" +
		"flaky\tbash\t-\t-\tfailing(3)\t-\texit 1\n" +
		"healthy\tbash\t-\t-\t-\t-\texit 1\n"
	if stdout != want {
		t.Fatalf("task list text = %q, want %q", stdout, want)
	}
}

// `task list` on a Host with no watch store lists TaskDefs as healthy and does
// not create the store.
func TestTaskListWithoutStoreDoesNotCreateIt(t *testing.T) {
	env := testutil.NewEnv(t)
	repoRoot := env.NewRepo("demo")
	if _, stderr, code := env.RunCLI(repoRoot, "init", "--project-id", "demo"); code != 0 {
		t.Fatalf("init failed: %s", stderr)
	}
	if _, stderr, code := env.RunCLI(repoRoot, "task", "create", "--id", "plain", "--bash", "echo hi"); code != 0 {
		t.Fatalf("task create failed: %s", stderr)
	}
	dbPath, err := watchconfig.DBPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dbPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if row := taskListRows(t, env, repoRoot)["plain"]; *row.ConsecutiveFailures != 0 || *row.Quarantined {
		t.Fatalf("plain row = %+v, want healthy", row)
	}
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatalf("task list created the watch store (stat err = %v)", err)
	}
}

// `health` reports a quarantined TaskDef (and only that) as task_quarantined,
// with the remediation in the message; `task unquarantine` clears it, logs a
// task_unquarantined Event, and is safe to repeat.
func TestHealthReportsQuarantineAndUnquarantineClearsIt(t *testing.T) {
	env, repoRoot, _ := newQuarantineEnv(t)

	quarantinedIssues := func() []model.HealthIssue {
		t.Helper()
		stdout, _, _ := env.RunCLI(repoRoot, "health", "--json")
		var payload struct {
			Issues []model.HealthIssue `json:"issues"`
		}
		if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
			t.Fatalf("unmarshal health: %v\n%s", err, stdout)
		}
		var out []model.HealthIssue
		for _, issue := range payload.Issues {
			if issue.Type == "task_quarantined" {
				out = append(out, issue)
			}
		}
		return out
	}

	issues := quarantinedIssues()
	if len(issues) != 1 {
		t.Fatalf("task_quarantined issues = %+v, want exactly the broken TaskDef", issues)
	}
	if issue := issues[0]; issue.ProjectID != "demo" || issue.TaskID != "broken" || issue.Count != 2 ||
		!strings.Contains(issue.Message, "auto watch task unquarantine demo broken") {
		t.Fatalf("issue = %+v, want demo/broken, count 2, with the unquarantine command", issue)
	}

	// Ids are normalised like every other id argument.
	stdout, stderr, code := env.RunCLI(repoRoot, "task", "unquarantine", " Demo ", "BROKEN")
	if code != 0 {
		t.Fatalf("unquarantine failed: %s", stderr)
	}
	var result struct {
		ProjectID       string `json:"project_id"`
		TaskID          string `json:"task_id"`
		WasQuarantined  bool   `json:"was_quarantined"`
		ClearedFailures int    `json:"cleared_failures"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("unmarshal unquarantine: %v\n%s", err, stdout)
	}
	if result.ProjectID != "demo" || result.TaskID != "broken" || !result.WasQuarantined || result.ClearedFailures != 2 {
		t.Fatalf("unquarantine result = %+v", result)
	}
	if issues := quarantinedIssues(); len(issues) != 0 {
		t.Fatalf("still quarantined after unquarantine: %+v", issues)
	}
	if row := taskListRows(t, env, repoRoot)["broken"]; *row.ConsecutiveFailures != 0 || *row.Quarantined {
		t.Fatalf("broken row after unquarantine = %+v, want healthy", row)
	}
	logs, stderr, code := env.RunCLI(repoRoot, "logs", "--json", "-n", "50")
	if code != 0 || !strings.Contains(logs, `"task_unquarantined"`) {
		t.Fatalf("logs lack a task_unquarantined event (code %d, %s):\n%s", code, stderr, logs)
	}

	// Repeating it is a successful no-op; text mode says so.
	stdout, stderr, code = env.RunCLI(repoRoot, "task", "unquarantine", "demo", "broken", "--text")
	if code != 0 || !strings.Contains(stdout, "was not quarantined") {
		t.Fatalf("repeat unquarantine: code %d stdout %q stderr %q", code, stdout, stderr)
	}
	// A TaskDef that is only backing off is cleared too.
	stdout, _, code = env.RunCLI(repoRoot, "task", "unquarantine", "demo", "flaky", "--text")
	if code != 0 || !strings.Contains(stdout, "cleared 3 consecutive failures") {
		t.Fatalf("unquarantine of a backing-off TaskDef: code %d stdout %q", code, stdout)
	}
}

// Unknown ids and bad usage fail with a hint rather than a silent success.
func TestUnquarantineRejectsUnknownIds(t *testing.T) {
	env, repoRoot, _ := newQuarantineEnv(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"nope", "broken"}, `project "nope" is not registered`},
		{[]string{"demo", "nope"}, `task "nope" does not exist in project "demo"`},
		{[]string{"demo"}, "accepts 2 arg(s)"},
	} {
		_, stderr, code := env.RunCLI(repoRoot, append([]string{"task", "unquarantine"}, tc.args...)...)
		if code == 0 || !strings.Contains(stderr, tc.want) {
			t.Errorf("unquarantine %v: code %d stderr %q, want failure containing %q", tc.args, code, stderr, tc.want)
		}
	}
}

// A negative quarantine_after_failures stops `start` with a message naming the
// setting and the file, and is a settings validation error.
func TestStartFailsFastOnInvalidQuarantineSetting(t *testing.T) {
	env, repoRoot := setupDaemonEnv(t)
	settingsPath, err := watchconfig.SettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, settingsPath, `{"quarantine_after_failures":-1}`)

	_, stderr, code := env.RunCLI(repoRoot, "start", "--once")
	if code == 0 || !strings.Contains(stderr, "invalid_quarantine_after_failures ($.quarantine_after_failures)") || !strings.Contains(stderr, "set quarantine_after_failures in "+settingsPath) {
		t.Fatalf("start with a negative quarantine_after_failures: code %d stderr %q", code, stderr)
	}
	if strings.Contains(stderr, "default_backend") {
		t.Fatalf("remediation names default_backend, which is not what is wrong: %q", stderr)
	}

	// doctor reports the same condition, through the same shared path, as a
	// failing watch_settings check with the same message and remediation.
	stdout, _, code := env.RunCLI(repoRoot, "doctor", "--json")
	var report struct {
		Checks []model.DoctorCheck `json:"checks"`
	}
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("doctor --json: %v\n%s", err, stdout)
	}
	var settingsCheck model.DoctorCheck
	for _, check := range report.Checks {
		if check.Name == "watch_settings" {
			settingsCheck = check
		}
	}
	if code == 0 || settingsCheck.Status != "fail" || !strings.Contains(stderr, settingsCheck.Message) || !strings.Contains(stderr, settingsCheck.Remediation) ||
		!strings.Contains(settingsCheck.Remediation, "set quarantine_after_failures in "+settingsPath) {
		t.Fatalf("doctor watch_settings = %+v (exit %d), want a fail carrying start's message and remediation:\n%s", settingsCheck, code, stderr)
	}

	errs := watchconfig.ValidateSettings(watchconfig.Settings{QuarantineAfterFailures: -1}, []string{"tmux"})
	if len(errs) != 1 || errs[0].Code != "invalid_quarantine_after_failures" || errs[0].Field != "quarantine_after_failures" {
		t.Fatalf("ValidateSettings = %+v, want one invalid_quarantine_after_failures error", errs)
	}
	if errs := watchconfig.ValidateSettings(watchconfig.Settings{QuarantineAfterFailures: 3}, []string{"tmux"}); len(errs) != 0 {
		t.Fatalf("ValidateSettings(3) = %+v, want none", errs)
	}
}
