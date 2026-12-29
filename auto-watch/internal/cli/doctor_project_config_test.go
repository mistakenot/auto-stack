package cli_test

import (
	"encoding/json"
	"net"
	"reflect"
	"strings"
	"testing"

	"github.com/mistakenot/auto-watch/internal/model"
	"github.com/mistakenot/auto-watch/internal/testutil"
)

// projectConfigReport runs `auto watch doctor` in repoRoot in both formats and
// returns the project_config check from the JSON and its block of the text.
func projectConfigReport(t *testing.T, env *testutil.Env, repoRoot string) (check model.DoctorCheck, text string, code int) {
	t.Helper()
	// A hook address nothing listens on, so the check never meets a real daemon.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	stdout, stderr, code := env.RunCLI(repoRoot, "doctor", "--json", "--hook-addr", addr)
	var report struct {
		Checks []model.DoctorCheck `json:"checks"`
	}
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("doctor --json: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	found := false
	for _, c := range report.Checks {
		if c.Name == "project_config" {
			check, found = c, true
		}
	}
	if !found {
		t.Fatalf("no project_config check in %s", stdout)
	}

	stdout, _, textCode := env.RunCLI(repoRoot, "doctor", "--hook-addr", addr)
	if textCode != code {
		t.Errorf("exit code: text %d, json %d; want the same", textCode, code)
	}
	_, rest, ok := strings.Cut(stdout, "project_config: ")
	if !ok {
		t.Fatalf("no project_config line in:\n%s", stdout)
	}
	lines := strings.SplitAfter(rest, "\n")
	end := 1
	for end < len(lines) && strings.HasPrefix(lines[end], "  ") {
		end++
	}
	return check, strings.Join(lines[:end], ""), code
}

// Every mistake in a hand-edited project.json is reported in one run, each
// with its code, path, field, message and value.
func TestDoctorReportsEveryProjectConfigError(t *testing.T) {
	env, repoRoot := newTriggerEnv(t)
	env.WriteFile(repoRoot, ".auto/watch/project.json", `{
  "id": "demo",
  "tasks": {
    "a": {"type": "bash", "command": "true", "timeout": "soon"},
    "b": {"type": "bash", "command": "true", "backend": "zellij"}
  },
  "triggers": {
    "t": {"type": "cron", "when": "0 9 * * *", "tasks": ["a", "missing"]}
  }
}`)
	check, text, code := projectConfigReport(t, env, repoRoot)
	if code == 0 || check.Status != "fail" {
		t.Errorf("exit code = %d, status = %q; want a non-zero exit and fail", code, check.Status)
	}
	type key struct{ code, path, field, value string }
	want := []key{
		{"invalid_timeout", "$.tasks.a.timeout", "timeout", "soon"},
		{"unknown_backend", "$.tasks.b.backend", "backend", "zellij"},
		{"unknown_task_reference", "$.triggers.t.tasks[1]", "tasks", "missing"},
	}
	var got []key
	for _, e := range check.Errors {
		value, _ := e.Value.(string)
		got = append(got, key{e.Code, e.Path, e.Field, value})
		if e.Message == "" || !strings.Contains(text, e.Message) {
			t.Errorf("text output lacks the message of %+v:\n%s", e, text)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("errors = %+v\nwant %+v", got, want)
	}
	// The path is printed once, without the field repeated after the index.
	if want := "unknown_task_reference ($.triggers.t.tasks[1]): "; !strings.Contains(text, want) {
		t.Errorf("text output lacks %q:\n%s", want, text)
	}
	for _, k := range want {
		if !strings.Contains(text, k.code) || !strings.Contains(text, k.path) || !strings.Contains(text, "[value="+k.value+"]") {
			t.Errorf("text output lacks %+v:\n%s", k, text)
		}
	}
}

// The text output shows why a project.json does not load, not only that it
// does not.
func TestDoctorTextShowsProjectConfigLoadError(t *testing.T) {
	env, repoRoot := newTriggerEnv(t)
	env.WriteFile(repoRoot, ".auto/watch/project.json", `{"id": "demo", "taks": {}}`)
	check, text, code := projectConfigReport(t, env, repoRoot)
	if code == 0 || check.Status != "fail" || !strings.Contains(text, `unknown field "taks"`) {
		t.Errorf("exit code = %d, check = %+v, text:\n%s\nwant a failure naming the field", code, check, text)
	}
}

func TestDoctorValidProjectConfigUnchanged(t *testing.T) {
	env, repoRoot := newTriggerEnv(t)
	check, text, _ := projectConfigReport(t, env, repoRoot)
	path := repoRoot + "/.auto/watch/project.json"
	if want := (model.DoctorCheck{Name: "project_config", Status: "ok", Message: path}); !reflect.DeepEqual(check, want) {
		t.Errorf("check = %+v, want %+v", check, want)
	}
	if want := "ok - " + path + "\n"; text != want {
		t.Errorf("text = %q, want %q", text, want)
	}
}
