package writer

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/mistakenot/auto-etl/internal/model"
)

func agentSess(id, agent string, month int) model.AgentSession {
	return model.AgentSession{ID: id, Agent: agent, Year: 2026, Month: int32(month)}
}

func sessMsg(id, sessionID string, week int) model.AgentMessage {
	return model.AgentMessage{ID: id, SessionID: sessionID, Year: 2026, Week: int32(week), Role: "user", Content: id}
}

func sessPath(dir string, month int) string {
	return filepath.Join(dir, "sessions", "year=2026", fmt.Sprintf("month=%02d", month), "sessions.parquet")
}

// --full --agent codex drops the Codex rows and nothing else: Claude rows that
// share a partition with Codex rows survive, partitions holding no Codex rows
// are not rewritten, and a partition left empty is removed.
func TestDropAgentsRemovesOnlyTheSelectedAgent(t *testing.T) {
	dir := t.TempDir()
	rows := &model.TransformedRows{
		Sessions: []model.AgentSession{
			agentSess("claude-1", "claude", 1), agentSess("codex-1", "codex", 1), // shared partition
			agentSess("claude-2", "claude", 2), // Claude only
			agentSess("codex-3", "codex", 3),   // Codex only
		},
		Messages: []model.AgentMessage{
			sessMsg("claude-1-0", "claude-1", 1), sessMsg("codex-1-0", "codex-1", 1), // shared week
			sessMsg("claude-2-0", "claude-2", 6), // Claude only
			sessMsg("codex-3-0", "codex-3", 10),  // Codex only
			sessMsg("codex-3-1", "codex-3", 10),
		},
	}
	if err := Write(dir, rows); err != nil {
		t.Fatal(err)
	}
	claudeOnlySess, _ := os.ReadFile(sessPath(dir, 2))
	claudeOnlyMsgs, _ := os.ReadFile(msgPath(dir, 2026, 6))

	stats, err := DropAgents(dir, map[string]bool{"codex": true})
	if err != nil {
		t.Fatalf("DropAgents: %v", err)
	}
	if stats.Sessions != 2 || stats.Messages != 3 {
		t.Errorf("stats = %+v, want 2 sessions and 3 messages dropped", stats)
	}

	shared, err := readExistingParquet[model.AgentSession](sessPath(dir, 1))
	if err != nil {
		t.Fatal(err)
	}
	if len(shared) != 1 || shared[0].ID != "claude-1" {
		t.Errorf("shared session partition = %+v, want only claude-1", shared)
	}
	if got := readIDs(t, msgPath(dir, 2026, 1)); len(got) != 1 || !got["claude-1-0"] {
		t.Errorf("shared message partition = %v, want only claude-1-0", got)
	}
	for _, p := range []string{sessPath(dir, 3), msgPath(dir, 2026, 10)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s: a partition left empty must be removed (stat err %v)", p, err)
		}
	}
	if after, _ := os.ReadFile(sessPath(dir, 2)); !bytes.Equal(after, claudeOnlySess) {
		t.Error("a Claude-only session partition was rewritten")
	}
	if after, _ := os.ReadFile(msgPath(dir, 2026, 6)); !bytes.Equal(after, claudeOnlyMsgs) {
		t.Error("a Claude-only message partition was rewritten")
	}
}

func TestDropAgentsOnAnEmptyOutputIsANoOp(t *testing.T) {
	stats, err := DropAgents(t.TempDir(), map[string]bool{"codex": true})
	if err != nil {
		t.Fatalf("DropAgents on an empty output: %v", err)
	}
	if stats != (DropStats{}) {
		t.Fatalf("stats = %+v, want zero", stats)
	}
}

// A partition that cannot be read is never rewritten: that would turn a read
// error into the loss of every row in it.
func TestDropAgentsRefusesAnUnreadablePartition(t *testing.T) {
	dir := t.TempDir()
	p := sessPath(dir, 1)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("not parquet"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := DropAgents(dir, map[string]bool{"codex": true}); err == nil {
		t.Fatal("expected an error for an unreadable partition")
	}
	if data, _ := os.ReadFile(p); string(data) != "not parquet" {
		t.Fatal("the unreadable partition was modified")
	}
}

// A failure while dropping Messages must leave the Session rows in place: they
// are the only agent-to-Message link, so a retry after the fix must still find
// and drop the Messages.
func TestDropAgentsIsRetryableAfterAMessageFailure(t *testing.T) {
	dir := t.TempDir()
	rows := &model.TransformedRows{
		Sessions: []model.AgentSession{agentSess("claude-1", "claude", 1), agentSess("codex-1", "codex", 1)},
		Messages: []model.AgentMessage{
			sessMsg("claude-1-0", "claude-1", 1), sessMsg("codex-1-0", "codex-1", 1),
			sessMsg("codex-1-1", "codex-1", 2),
		},
	}
	if err := Write(dir, rows); err != nil {
		t.Fatal(err)
	}
	bad := msgPath(dir, 2026, 2)
	good, err := os.ReadFile(bad)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("not parquet"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := DropAgents(dir, map[string]bool{"codex": true}); err == nil {
		t.Fatal("expected an error for the unreadable message partition")
	}
	sessions, err := readExistingParquet[model.AgentSession](sessPath(dir, 1))
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 {
		t.Fatalf("session rows after a failed drop = %d, want both kept so a retry can finish", len(sessions))
	}

	if err := os.WriteFile(bad, good, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := DropAgents(dir, map[string]bool{"codex": true}); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if _, err := os.Stat(bad); !os.IsNotExist(err) {
		t.Errorf("the Codex-only message partition should be removed after the retry")
	}
	if got := readIDs(t, msgPath(dir, 2026, 1)); len(got) != 1 || !got["claude-1-0"] {
		t.Errorf("shared message partition = %v, want claude-1-0 only", got)
	}
}
