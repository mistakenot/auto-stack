package cli_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/testutil"
)

// newTriggerEnv is an isolated HOME with one registered Project, "demo",
// holding TaskDefs a and b.
func newTriggerEnv(t *testing.T) (*testutil.Env, string) {
	t.Helper()
	env := testutil.NewEnv(t)
	repoRoot := env.NewRepo("demo")
	mustCLI(t, env, repoRoot, "init", "--project-id", "demo")
	for _, id := range []string{"a", "b"} {
		mustCLI(t, env, repoRoot, "task", "create", "--id", id, "--bash", "true")
	}
	return env, repoRoot
}

func mustCLI(t *testing.T, env *testutil.Env, cwd string, args ...string) string {
	t.Helper()
	stdout, stderr, code := env.RunCLI(cwd, args...)
	if code != 0 {
		t.Fatalf("auto watch %s exited %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), code, stdout, stderr)
	}
	return stdout
}

// Replacing a Trigger keeps its linked TaskDefs and says so; every other field
// is replaced whole.
func TestTriggerCreateOnExistingTriggerKeepsTasks(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want model.TriggerDef
	}{
		{
			name: "change cron",
			args: []string{"--cron", "0 10 * * *"},
			want: model.TriggerDef{Type: "cron", When: "0 10 * * *", Tasks: []string{"b", "a"}},
		},
		{
			name: "change type cron to file_created",
			args: []string{"--type", "file_created", "--glob", "docs/**/*.md"},
			want: model.TriggerDef{Type: "file_created", Glob: "docs/**/*.md", Tasks: []string{"b", "a"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, repoRoot := newTriggerEnv(t)
			mustCLI(t, env, repoRoot, "trigger", "create", "--id", "t", "--cron", "0 9 * * *", "--only-if-branch-changed", "main")
			mustCLI(t, env, repoRoot, "trigger", "add-task", "--trigger", "t", "--task", "b")
			mustCLI(t, env, repoRoot, "trigger", "add-task", "--trigger", "t", "--task", "a")

			stdout := mustCLI(t, env, repoRoot, append([]string{"trigger", "create", "--id", "t"}, tc.args...)...)
			if want := "Saved trigger t (tasks: b, a)\n"; stdout != want {
				t.Errorf("stdout = %q, want %q", stdout, want)
			}
			if got := readProjectConfig(t, repoRoot).Triggers["t"]; !reflect.DeepEqual(got, tc.want) {
				t.Errorf("saved trigger = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A new Trigger starts with no TaskDefs, and the output gives the command that
// links one.
func TestTriggerCreateNewTriggerStartsEmpty(t *testing.T) {
	env, repoRoot := newTriggerEnv(t)
	stdout := mustCLI(t, env, repoRoot, "trigger", "create", "--id", "t", "--cron", "0 9 * * *")
	for _, want := range []string{"Saved trigger t (no tasks)\n", "auto watch trigger add-task --trigger t --task <task-id>"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout = %q, want it to contain %q", stdout, want)
		}
	}
	if got := readProjectConfig(t, repoRoot).Triggers["t"].Tasks; got == nil || len(got) != 0 {
		t.Errorf("tasks = %#v, want an empty list", got)
	}
}

// health reports each Trigger with no TaskDefs in any registered Project, and
// stops once one is linked.
func TestHealthReportsTriggerWithoutTasks(t *testing.T) {
	env, repoRoot := newTriggerEnv(t)
	mustCLI(t, env, repoRoot, "trigger", "create", "--id", "linked", "--cron", "0 9 * * *")
	mustCLI(t, env, repoRoot, "trigger", "add-task", "--trigger", "linked", "--task", "a")
	mustCLI(t, env, repoRoot, "trigger", "create", "--id", "empty", "--cron", "0 9 * * *")

	emptyTriggers := func() []model.HealthIssue {
		t.Helper()
		// Exits non-zero either way: no daemon has written a heartbeat here.
		stdout, stderr, _ := env.RunCLI(repoRoot, "health", "--json")
		var payload struct {
			Issues []model.HealthIssue `json:"issues"`
		}
		if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
			t.Fatalf("health --json: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
		}
		var found []model.HealthIssue
		for _, issue := range payload.Issues {
			if issue.Type == "trigger_without_tasks" {
				found = append(found, issue)
			}
		}
		return found
	}

	issues := emptyTriggers()
	if len(issues) != 1 {
		t.Fatalf("trigger_without_tasks issues = %+v, want exactly one", issues)
	}
	issue := issues[0]
	if issue.ProjectID != "demo" || issue.TriggerID != "empty" || issue.Severity != "warn" ||
		!strings.Contains(issue.Message, "auto watch trigger add-task --trigger empty --task <task-id>") {
		t.Errorf("issue = %+v", issue)
	}

	mustCLI(t, env, repoRoot, "trigger", "add-task", "--trigger", "empty", "--task", "a")
	if issues := emptyTriggers(); len(issues) != 0 {
		t.Errorf("issues after linking = %+v, want none", issues)
	}
}
