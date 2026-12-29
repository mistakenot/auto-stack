package cli_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mistakenot/auto-watch/internal/app"
	"github.com/mistakenot/auto-watch/internal/cli"
	"github.com/mistakenot/auto-watch/internal/testutil"
)

// Every usage and config error says what is wrong, with the bad value, and
// names the command or edit that fixes it.
func TestErrorsNameTheValueAndTheFix(t *testing.T) {
	env, repoRoot := newTriggerEnv(t)
	mustCLI(t, env, repoRoot, "trigger", "create", "--id", "t", "--cron", "0 9 * * *")
	before, err := os.ReadFile(filepath.Join(repoRoot, ".auto", "watch", "project.json"))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"task id pattern", []string{"task", "create", "--id", "Foo_Bar", "--bash", "x"}, []string{"foo_bar", "lowercase letters, digits and single hyphens", "nothing was saved", "auto watch doctor"}},
		{"task run without id", []string{"task", "run"}, []string{"--id is required", "auto watch task list"}},
		{"task run unknown", []string{"task", "run", "--id", "nope"}, []string{`"nope"`, "auto watch task list"}},
		{"task remove without id", []string{"task", "remove"}, []string{"--id is required", "auto watch task list"}},
		{"task remove unknown", []string{"task", "remove", "--id", "nope"}, []string{`"nope"`, "auto watch task list"}},
		{"trigger type", []string{"trigger", "create", "--id", "x", "--type", "push"}, []string{`"push"`, "cron", "file_created"}},
		{"bad cron", []string{"trigger", "create", "--id", "x", "--cron", "daily"}, []string{`"daily"`, "--cron", "0 9 * * 1-5"}},
		{"bad branch", []string{"trigger", "create", "--id", "x", "--cron", "0 9 * * *", "--only-if-branch-changed", "a..b"}, []string{"a..b", "onlyIfBranchHasChanged", "nothing was saved"}},
		{"add-task without trigger", []string{"trigger", "add-task", "--task", "a"}, []string{"--trigger is required", "auto watch trigger list"}},
		{"add-task unknown trigger", []string{"trigger", "add-task", "--trigger", "nope", "--task", "a"}, []string{`"nope"`, "auto watch trigger list"}},
		{"add-task unknown task", []string{"trigger", "add-task", "--trigger", "t", "--task", "nope"}, []string{`"nope"`, "auto watch task list"}},
		{"remove-task without task", []string{"trigger", "remove-task", "--trigger", "t"}, []string{"--task is required"}},
		{"remove-task unknown trigger", []string{"trigger", "remove-task", "--trigger", "nope", "--task", "a"}, []string{`"nope"`, "auto watch trigger list"}},
		{"trigger remove unknown", []string{"trigger", "remove", "--id", "nope"}, []string{`"nope"`, "auto watch trigger list"}},
		{"since", []string{"run", "list", "--since", "yesterday"}, []string{`"yesterday"`, "24h", "7d", "2026-01-31"}},
		{"level", []string{"logs", "--level", "warning"}, []string{`"warning"`, "info, warn, error"}},
		{"run id", []string{"run", "get", "latest"}, []string{`"latest"`, "auto watch run list"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, code := env.RunCLI(repoRoot, tc.args...)
			if code == 0 {
				t.Fatalf("auto watch %s succeeded, want an error", strings.Join(tc.args, " "))
			}
			for _, want := range tc.want {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr = %q, want it to contain %q", stderr, want)
				}
			}
			after, err := os.ReadFile(filepath.Join(repoRoot, ".auto", "watch", "project.json"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, before) {
				t.Error("a refused command changed project.json")
			}
		})
	}
}

// A project.json that does not load is not fixed by `init`, which only helps
// when the file is missing.
func TestUnloadableProjectConfigNamesTheRightFix(t *testing.T) {
	env, repoRoot := newTriggerEnv(t)
	path := env.WriteFile(repoRoot, ".auto/watch/project.json", `{"id": "demo", "tasks": {"a": {"type": "bash", "comand": "x"}}}`)
	_, stderr, code := env.RunCLI(repoRoot, "task", "list")
	if code == 0 {
		t.Fatal("task list accepted an unknown field")
	}
	for _, want := range []string{`"comand"`, path, "auto watch doctor"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", stderr, want)
		}
	}
	if strings.Contains(stderr, "auto watch init") {
		t.Errorf("stderr = %q, must not suggest init for a file that exists", stderr)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, stderr, _ := env.RunCLI(repoRoot, "task", "list"); !strings.Contains(stderr, "auto watch init") {
		t.Errorf("stderr = %q, want it to suggest init for a missing file", stderr)
	}
}

// remove-task is how to pause a TaskDef, so it must not claim an unlink that
// did not happen, and it says what an emptied Trigger does to health.
func TestTriggerRemoveTaskReportsWhatChanged(t *testing.T) {
	env, repoRoot := newTriggerEnv(t)
	mustCLI(t, env, repoRoot, "trigger", "create", "--id", "t", "--cron", "0 9 * * *")
	mustCLI(t, env, repoRoot, "trigger", "add-task", "--trigger", "t", "--task", "a")

	stdout := mustCLI(t, env, repoRoot, "trigger", "remove-task", "--trigger", "t", "--task", "b")
	if strings.Contains(stdout, "Unlinked") || !strings.Contains(stdout, "nothing changed") || !strings.Contains(stdout, "tasks: a") {
		t.Errorf("stdout = %q, want it to say b is not listed and nothing changed", stdout)
	}

	stdout = mustCLI(t, env, repoRoot, "trigger", "remove-task", "--trigger", "t", "--task", "a")
	for _, want := range []string{"Unlinked task a from trigger t", "auto watch health", "auto watch trigger remove --id t"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout = %q, want it to contain %q", stdout, want)
		}
	}
}

type lingerDeniedRunner struct{}

func (lingerDeniedRunner) Run(_ context.Context, name string, _ ...string) (stdout, stderr string, err error) {
	if name == "loginctl" {
		return "", "Access denied", errors.New("exit status 1")
	}
	return "running", "", nil
}

// A failed enable-linger means the daemon stops at logout, so install prints
// the warning it was given.
func TestDaemonInstallPrintsWarnings(t *testing.T) {
	env := testutil.NewEnv(t)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	bin := env.WriteExecutable("auto", "#!/bin/sh\n")
	var stdout, stderr strings.Builder
	application := app.New(&stdout, &stderr)
	application.Runner = lingerDeniedRunner{}
	root := cli.NewRootCmd(application)
	root.SetArgs([]string{"daemon", "install", "--home", env.Home, "--working-dir", env.Home, "--bin", bin})
	if err := root.Execute(); err != nil {
		t.Fatalf("daemon install: %v", err)
	}
	if !strings.Contains(stderr.String(), "enable-linger") {
		t.Fatalf("stderr = %q, want the linger warning", stderr.String())
	}
}
