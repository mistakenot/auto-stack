package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mistakenot/auto-watch/internal/testutil"
)

func initReadonlyRepo(t *testing.T) (env *testutil.Env, repoRoot string) {
	t.Helper()
	env = testutil.NewEnv(t)
	repoRoot = env.NewRepo("demo")
	if _, stderr, code := env.RunCLI(repoRoot, "init"); code != 0 {
		t.Fatalf("init failed: %s", stderr)
	}
	return env, repoRoot
}

// TestTaskCreateReadonlyRoundTrip: --readonly and --writable land in the stored
// TaskDef, show in both `task list` modes, and are cleared when the task is
// re-created without them.
func TestTaskCreateReadonlyRoundTrip(t *testing.T) {
	env, repoRoot := initReadonlyRepo(t)
	for _, args := range [][]string{
		// A trailing slash (tab completion) is normalised away.
		{"--id", "audit", "--claude", "/audit", "--readonly", "--writable", ".beads/", "--writable", "docs/a,b"},
		{"--id", "plain", "--claude", "/plain"},
		{"--id", "triage", "--claude", "/triage", "--readonly"},
	} {
		if _, stderr, code := env.RunCLI(repoRoot, append([]string{"task", "create"}, args...)...); code != 0 {
			t.Fatalf("task create %v failed: %s", args, stderr)
		}
	}

	cfg := readProjectConfig(t, repoRoot)
	if got := cfg.Tasks["audit"]; !got.Readonly || !reflect.DeepEqual(got.Writable, []string{".beads", "docs/a,b"}) {
		t.Fatalf("stored audit task = %+v", got)
	}

	stdout, stderr, code := env.RunCLI(repoRoot, "task", "list", "--json")
	if code != 0 {
		t.Fatalf("task list --json failed: %s", stderr)
	}
	var payload struct {
		Tasks []map[string]any `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		t.Fatalf("unmarshal task list: %v\n%s", err, stdout)
	}
	want := []struct {
		readonly bool
		writable []any
	}{{true, []any{".beads", "docs/a,b"}}, {false, []any{}}, {true, []any{}}}
	if len(payload.Tasks) != len(want) {
		t.Fatalf("task list = %+v, want %d tasks", payload.Tasks, len(want))
	}
	for i, w := range want {
		if row := payload.Tasks[i]; row["readonly"] != w.readonly || !reflect.DeepEqual(row["writable"], w.writable) {
			t.Fatalf("row %d = %+v, want readonly %v writable %v", i, row, w.readonly, w.writable)
		}
	}

	stdout, stderr, code = env.RunCLI(repoRoot, "task", "list")
	if code != 0 {
		t.Fatalf("task list failed: %s", stderr)
	}
	wantText := "audit\tclaude\t-\t-\t-\treadonly,writable=.beads,writable=docs/a,b\t/audit\n" +
		"plain\tclaude\t-\t-\t-\t-\t/plain\n" +
		"triage\tclaude\t-\t-\t-\treadonly\t/triage\n"
	if stdout != wantText {
		t.Fatalf("task list text = %q, want %q", stdout, wantText)
	}

	if _, stderr, code := env.RunCLI(repoRoot, "task", "create", "--id", "audit", "--claude", "/audit"); code != 0 {
		t.Fatalf("task re-create failed: %s", stderr)
	}
	if got := readProjectConfig(t, repoRoot).Tasks["audit"]; got.Readonly || got.Writable != nil {
		t.Fatalf("re-created audit task = %+v, want readonly and writable cleared", got)
	}
}

// TestTaskCreateRejectsBadReadonlyFlags: an invalid combination or folder fails
// with an error naming the flag, and nothing is written.
func TestTaskCreateRejectsBadReadonlyFlags(t *testing.T) {
	env, repoRoot := initReadonlyRepo(t)
	cases := []struct {
		name string
		args []string
		want []string
	}{
		{"readonly bash", []string{"--bash", "echo hi", "--readonly"}, []string{"invalid --readonly", "claude"}},
		{"writable without readonly", []string{"--claude", "p", "--writable", "docs"}, []string{"invalid --writable", "readonly"}},
		{"git dir", []string{"--claude", "p", "--readonly", "--writable", ".git"}, []string{"invalid --writable", ".git"}},
		{"glob", []string{"--claude", "p", "--readonly", "--writable", "docs/*"}, []string{"invalid --writable", "docs/*", "glob"}},
		{"empty", []string{"--claude", "p", "--readonly", "--writable", ""}, []string{"invalid --writable", "empty"}},
		{"same folder twice", []string{"--claude", "p", "--readonly", "--writable", "docs", "--writable", "docs/"}, []string{"invalid --writable", "more than once"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, code := env.RunCLI(repoRoot, append([]string{"task", "create", "--id", "bad"}, tc.args...)...)
			if code == 0 {
				t.Fatalf("task create %v succeeded, want failure", tc.args)
			}
			for _, want := range tc.want {
				if !strings.Contains(stderr, want) {
					t.Fatalf("stderr = %q, want it to contain %q", stderr, want)
				}
			}
			if _, ok := readProjectConfig(t, repoRoot).Tasks["bad"]; ok {
				t.Fatal("invalid task was written to the project config")
			}
		})
	}
}

// TestTaskRunRefusesReadonly: until readonly runs are supported, `task run`
// refuses rather than starting the agent with write access in a worktree.
func TestTaskRunRefusesReadonly(t *testing.T) {
	env, repoRoot := initReadonlyRepo(t)
	marker := filepath.Join(env.Home, "claude-ran")
	env.WriteExecutable("claude", "#!/bin/sh\ntouch '"+marker+"'\n")
	if _, stderr, code := env.RunCLI(repoRoot, "task", "create", "--id", "triage", "--claude", "/triage", "--readonly"); code != 0 {
		t.Fatalf("task create failed: %s", stderr)
	}
	_, stderr, code := env.RunCLI(repoRoot, "task", "run", "--id", "triage")
	if code == 0 || !strings.Contains(stderr, "not supported yet") {
		t.Fatalf("task run: code %d stderr %q, want a refusal saying not supported yet", code, stderr)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("claude was started (stat err %v)", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, ".auto", "watch", "worktrees")); !os.IsNotExist(err) {
		t.Fatalf("a worktree dir was created (stat err %v)", err)
	}
}
