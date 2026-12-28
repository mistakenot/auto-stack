package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/testutil"
)

func readProjectConfig(t *testing.T, repoRoot string) model.ProjectConfig {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, ".auto", "watch", "project.json"))
	if err != nil {
		t.Fatalf("read project config: %v", err)
	}
	var cfg model.ProjectConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unmarshal project config: %v", err)
	}
	return cfg
}

// TestTaskCreateTimeoutAndBackend: --timeout and --backend land in the stored
// TaskDef, show in both `task list` modes, and are cleared when the task is
// re-created without them (create replaces the TaskDef whole).
func TestTaskCreateTimeoutAndBackend(t *testing.T) {
	env := testutil.NewEnv(t)
	repoRoot := env.NewRepo("demo")
	if _, stderr, code := env.RunCLI(repoRoot, "init"); code != 0 {
		t.Fatalf("init failed: %s", stderr)
	}
	if _, stderr, code := env.RunCLI(repoRoot, "task", "create", "--id", "slow", "--bash", "sleep 1", "--timeout", " 30m ", "--backend", "TMUX"); code != 0 {
		t.Fatalf("task create failed: %s", stderr)
	}
	if _, stderr, code := env.RunCLI(repoRoot, "task", "create", "--id", "plain", "--bash", "echo hi"); code != 0 {
		t.Fatalf("task create failed: %s", stderr)
	}

	cfg := readProjectConfig(t, repoRoot)
	if got := cfg.Tasks["slow"]; got.Timeout != "30m" || got.Backend != "tmux" {
		t.Fatalf("stored slow task = %+v, want timeout 30m backend tmux", got)
	}
	if got := cfg.Tasks["plain"]; got.Timeout != "" || got.Backend != "" {
		t.Fatalf("stored plain task = %+v, want no timeout or backend", got)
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
	if len(payload.Tasks) != 2 {
		t.Fatalf("task list = %+v, want 2 tasks", payload.Tasks)
	}
	// Sorted by id: plain, slow. Both keys are always present; "" is the default.
	if plain := payload.Tasks[0]; plain["backend"] != "" || plain["timeout"] != "" {
		t.Fatalf("plain row = %+v, want empty backend and timeout keys", plain)
	}
	if slow := payload.Tasks[1]; slow["backend"] != "tmux" || slow["timeout"] != "30m" {
		t.Fatalf("slow row = %+v, want backend tmux timeout 30m", slow)
	}

	stdout, stderr, code = env.RunCLI(repoRoot, "task", "list")
	if code != 0 {
		t.Fatalf("task list failed: %s", stderr)
	}
	want := "plain\tbash\t-\t-\t-\t-\techo hi\nslow\tbash\ttmux\t30m\t-\t-\tsleep 1\n"
	if stdout != want {
		t.Fatalf("task list text = %q, want %q", stdout, want)
	}

	if _, stderr, code := env.RunCLI(repoRoot, "task", "create", "--id", "slow", "--bash", "sleep 1"); code != 0 {
		t.Fatalf("task re-create failed: %s", stderr)
	}
	if got := readProjectConfig(t, repoRoot).Tasks["slow"]; got.Timeout != "" || got.Backend != "" {
		t.Fatalf("re-created slow task = %+v, want timeout and backend cleared", got)
	}
}

// TestTaskCreateRejectsBadTimeoutAndBackend: an invalid value fails fast with
// an error naming the flag, and nothing is written.
func TestTaskCreateRejectsBadTimeoutAndBackend(t *testing.T) {
	env := testutil.NewEnv(t)
	repoRoot := env.NewRepo("demo")
	if _, stderr, code := env.RunCLI(repoRoot, "init"); code != 0 {
		t.Fatalf("init failed: %s", stderr)
	}
	cases := []struct {
		name string
		args []string
		want []string
	}{
		{"unparseable timeout", []string{"--timeout", "soon"}, []string{`invalid --timeout "soon"`, "30m"}},
		{"zero timeout", []string{"--timeout", "0s"}, []string{`invalid --timeout "0s"`}},
		{"negative timeout", []string{"--timeout=-5m"}, []string{`invalid --timeout "-5m"`}},
		{"unknown backend", []string{"--backend", "zellij"}, []string{`invalid --backend "zellij"`, "registered backends: herdr, tmux"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"task", "create", "--id", "bad", "--bash", "echo hi"}, tc.args...)
			_, stderr, code := env.RunCLI(repoRoot, args...)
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

// TestCleanForceRecordsCancelledReason: a run ended by `clean --force` is
// failed with failure_reason cancelled, and `run list --reason cancelled`
// finds it.
func TestCleanForceRecordsCancelledReason(t *testing.T) {
	f := seedRuns(t)
	// clean --force asks the tmux Backend to stop the run's session; keep that
	// on a private server, never the live one.
	f.env.PrivateTmux()

	if _, stderr, code := f.env.RunCLI(f.env.Home, "clean", "--force"); code != 0 {
		t.Fatalf("clean --force failed: %s", stderr)
	}

	stdout, stderr, code := f.env.RunCLI(f.env.Home, "run", "get", strconv.FormatInt(f.running, 10))
	if code != 0 {
		t.Fatalf("run get failed: %s", stderr)
	}
	var got struct {
		State         string  `json:"state"`
		FailureReason *string `json:"failure_reason"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("unmarshal run get: %v\n%s", err, stdout)
	}
	if got.State != "failed" || got.FailureReason == nil || *got.FailureReason != "cancelled" {
		t.Fatalf("run after clean --force = %s, want failed with failure_reason cancelled", stdout)
	}

	stdout, stderr, code = f.env.RunCLI(f.env.Home, "run", "list", "--reason", "cancelled")
	if code != 0 {
		t.Fatalf("run list --reason cancelled failed: %s", stderr)
	}
	var rows []struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
		t.Fatalf("unmarshal run list: %v\n%s", err, stdout)
	}
	if len(rows) != 1 || rows[0].ID != f.running {
		t.Fatalf("run list --reason cancelled = %s, want only run %d", stdout, f.running)
	}
}
