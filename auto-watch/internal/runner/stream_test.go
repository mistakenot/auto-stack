package runner_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mistakenot/auto-watch/internal/runner"
)

// realInit has the fields `claude` 2.1.358 prints that matter here, plus ones
// that must not be copied into the record.
const realInit = `{"type":"system","subtype":"init","cwd":"/repo","session_id":"s","tools":["Bash"],"mcp_servers":[{"name":"good","status":"connected","source":"project","env":{"TOKEN":"sekrit"}},{"name":"slow","status":"pending"},{"name":"broken","status":"failed"}],"model":"m","skills":["a","b","c"],"claude_code_version":"2.1.358"}`

func writeStream(t *testing.T, lines ...string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, runner.StreamFile), []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestReadStartup(t *testing.T) {
	three, zero := 3, 0
	full := &runner.Startup{
		ClaudeVersion: "2.1.358",
		Cwd:           "/repo",
		MCPServers:    []runner.MCPServer{{Name: "good", Status: "connected"}, {Name: "slow", Status: "pending"}, {Name: "broken", Status: "failed"}},
		Skills:        &three,
	}
	for name, tc := range map[string]struct {
		lines []string
		want  *runner.Startup
	}{
		"after hook messages": {[]string{`{"type":"system","subtype":"hook_started"}`, realInit, `{"type":"assistant"}`}, full},
		"first init wins":     {[]string{realInit, `{"type":"system","subtype":"init","cwd":"/other"}`}, full},
		"longer than a scanner line": {[]string{
			`{"type":"system","subtype":"hook_response","output":"` + strings.Repeat("x", 1<<20) + `"}`, realInit,
		}, full},
		"nothing loaded":  {[]string{`{"type":"system","subtype":"init","mcp_servers":[],"skills":[]}`}, &runner.Startup{MCPServers: []runner.MCPServer{}, Skills: &zero}},
		"facts missing":   {[]string{`{"type":"system","subtype":"init","cwd":"/repo"}`}, &runner.Startup{Cwd: "/repo"}},
		"no init":         {[]string{"Error: bad config", `{"type":"result","result":"x"}`}, nil},
		"cut off mid-way": {[]string{realInit[:80]}, nil},
		"empty":           {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := runner.ReadStartup(writeStream(t, tc.lines...))
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ReadStartup = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
	if got, err := runner.ReadStartup(t.TempDir()); got != nil || err != nil {
		t.Fatalf("with no stream file: %+v, %v; want nil, nil", got, err)
	}
}

func TestReadAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []string
		want  string
	}{
		"final answer":       {[]string{realInit, `{"type":"assistant","message":"working"}`, `{"type":"result","is_error":false,"result":"hello\nworld"}`, ""}, "hello\nworld"},
		"last result":        {[]string{`{"type":"result","result":"one"}`, `{"type":"result","result":"two"}`}, "two"},
		"error text":         {[]string{`{"type":"result","is_error":true,"result":"Not logged in"}`}, "Not logged in"},
		"error with no text": {[]string{`{"type":"result","subtype":"error_max_turns","is_error":true,"errors":["Reached maximum number of turns (3)"]}`}, "claude ended with error_max_turns: Reached maximum number of turns (3)"},
		"empty answer":       {[]string{`{"type":"result","subtype":"success","result":""}`}, ""},
		"text not JSON":      {[]string{"Error: bad config", "see docs"}, "Error: bad config\nsee docs"},
		"killed":             {[]string{realInit, `{"type":"assistant","mess`}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := runner.ReadAnswer(writeStream(t, tc.lines...))
			if err != nil || got != tc.want {
				t.Fatalf("ReadAnswer = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestAppendAnswer(t *testing.T) {
	dir := writeStream(t, `{"type":"result","result":"the answer"}`)
	output := filepath.Join(dir, "output.log")
	if err := os.WriteFile(output, []byte("a warning"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Twice: a daemon that dies between the append and the row update repeats it.
	for range 2 {
		if err := runner.AppendAnswer(dir, output); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := os.ReadFile(output); string(got) != "a warning\nthe answer\n" {
		t.Fatalf("output.log = %q", got)
	}

	// A bash run has no stream: nothing is created.
	none := t.TempDir()
	if err := runner.AppendAnswer(none, filepath.Join(none, "output.log")); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(none); len(entries) != 0 {
		t.Fatalf("created %v", entries)
	}
}

// The stream file is only for the record: when it cannot be created claude still
// runs, once, as plain text. In both cases the exit code is claude's own.
func TestClaudeCommandRunsWithAndWithoutTheStreamFile(t *testing.T) {
	bin := t.TempDir()
	fake := "#!/bin/sh\necho call >> \"$RUN_DIR/calls\"\necho \"args: $*\"\nexit 7\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	command, err := runner.InnerCommand("claude", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, blocked := range []bool{false, true} {
		dir := t.TempDir()
		stream := filepath.Join(dir, runner.StreamFile)
		if err := os.WriteFile(filepath.Join(dir, "prompt.txt"), []byte("do it"), 0o600); err != nil {
			t.Fatal(err)
		}
		if blocked {
			if err := os.Mkdir(stream, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("bash", "-c", command)
		cmd.Env = append(os.Environ(), "RUN_DIR="+dir, "PATH="+bin+":"+os.Getenv("PATH"))
		out, _ := cmd.CombinedOutput()
		if code := cmd.ProcessState.ExitCode(); code != 7 {
			t.Errorf("blocked=%v: exit code %d, want 7; output %s", blocked, code, out)
		}
		if calls, _ := os.ReadFile(filepath.Join(dir, "calls")); string(calls) != "call\n" {
			t.Errorf("blocked=%v: claude calls = %q, want one", blocked, calls)
		}
		if blocked {
			if string(out) != "args: --dangerously-skip-permissions -p do it\n" {
				t.Errorf("fallback output = %q, want claude's plain text and nothing else", out)
			}
			continue
		}
		info, err := os.Stat(stream)
		if err != nil || info.Mode().Perm() != 0o600 || len(out) != 0 {
			t.Errorf("stream file %v, %v, output %q; want mode 0600 and all stdout in it", info, err, out)
		}
	}
}
