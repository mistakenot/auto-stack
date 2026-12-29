package runner_test

import (
	"strings"
	"testing"

	"github.com/mistakenot/auto-watch/internal/runner"
)

func TestBuildPrompt(t *testing.T) {
	got := runner.BuildPrompt("demo", "cron", "daily", "cron:daily", "main", "/review")
	for _, fragment := range []string{
		"PROJECT_ID: demo",
		"TRIGGER_TYPE: cron",
		"TRIGGER_ID: daily",
		"RESOURCE_KEY: cron:daily",
		"BRANCH: main",
		"/review",
	} {
		if !strings.Contains(got, fragment) {
			t.Fatalf("expected prompt to contain %q, got %q", fragment, got)
		}
	}
}

func TestInnerCommand(t *testing.T) {
	bash, err := runner.InnerCommand("bash", "")
	if err != nil {
		t.Fatalf("InnerCommand(bash) error: %v", err)
	}
	if !strings.Contains(bash, `bash -lc "$(cat "$RUN_DIR/command.txt")"`) {
		t.Fatalf("unexpected bash inner command: %q", bash)
	}

	claude, err := runner.InnerCommand("claude", "")
	if err != nil {
		t.Fatalf("InnerCommand(claude) error: %v", err)
	}
	if !strings.Contains(claude, `claude --dangerously-skip-permissions -p "$(cat "$RUN_DIR/prompt.txt")"`) {
		t.Fatalf("unexpected claude inner command: %q", claude)
	}

	if _, err := runner.InnerCommand("nope", ""); err == nil {
		t.Fatal("expected error for unsupported task type")
	}
}

func TestInnerCommandSessionID(t *testing.T) {
	id, err := runner.NewSessionID()
	if err != nil {
		t.Fatalf("NewSessionID: %v", err)
	}
	other, err := runner.NewSessionID()
	if err != nil {
		t.Fatalf("NewSessionID: %v", err)
	}
	if id == other {
		t.Fatalf("two session ids collided: %s", id)
	}
	if len(id) != 36 || id[14] != '4' || !strings.ContainsRune("89ab", rune(id[19])) {
		t.Fatalf("session id %q is not a version 4 UUID", id)
	}

	claude, err := runner.InnerCommand("claude", id)
	if err != nil {
		t.Fatalf("InnerCommand(claude, id): %v", err)
	}
	for _, want := range []string{
		`claude --dangerously-skip-permissions --session-id ` + id + ` --output-format stream-json --verbose -p "$(cat "$RUN_DIR/prompt.txt")" > "$RUN_DIR/claude-stream.jsonl"`,
		`claude --dangerously-skip-permissions --session-id ` + id + ` -p "$(cat "$RUN_DIR/prompt.txt")"` + "\n",
	} {
		if !strings.Contains(claude, want) {
			t.Fatalf("claude inner command = %q, want it to contain %q", claude, want)
		}
	}

	// A bash run launches no agent: the id is ignored.
	bash, err := runner.InnerCommand("bash", id)
	if err != nil || strings.Contains(bash, id) {
		t.Fatalf("bash inner command = %q, %v; want no session id", bash, err)
	}

	// Anything that is not a UUID is rejected, never spliced into a shell line.
	for _, bad := range []string{"not-a-uuid", `x"; touch pwned; "`, strings.ToUpper(id)} {
		if _, err := runner.InnerCommand("claude", bad); err == nil {
			t.Errorf("InnerCommand(claude, %q) should fail", bad)
		}
	}
}
