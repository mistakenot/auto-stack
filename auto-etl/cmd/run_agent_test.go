package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mistakenot/auto-etl/internal/model"
	"github.com/mistakenot/auto-etl/internal/writer"
	"github.com/parquet-go/parquet-go"
)

func TestParseAgentFlagDefaultsToEveryAgent(t *testing.T) {
	agents, err := parseAgentFlag(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 2 || !agents["claude"] || !agents["codex"] {
		t.Fatalf("default agents = %v, want claude and codex", agents)
	}
}

func TestParseAgentFlagNormalizes(t *testing.T) {
	agents, err := parseAgentFlag([]string{" Codex ", "CODEX"})
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 || !agents["codex"] {
		t.Fatalf("agents = %v, want codex only", agents)
	}
}

func TestParseAgentFlagRejectsUnknownListingValid(t *testing.T) {
	_, err := parseAgentFlag([]string{"claude", "gemini"})
	if err == nil {
		t.Fatal("expected an error for an unknown agent")
	}
	for _, want := range []string{`"gemini"`, "claude", "codex"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
}

// Invalid usage fails before anything is read or written.
func TestRunFailsFastOnAgentFlagErrors(t *testing.T) {
	cases := map[string][]string{
		"unknown agent":            {"--agent", "gemini", "--output", "OUT"},
		"agent without sessions":   {"--only", "git", "--agent", "codex", "--output", "OUT"},
		"unknown agent among good": {"--agent", "claude,cursor", "--output", "OUT"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			out := filepath.Join(t.TempDir(), "out")
			for i := range args {
				if args[i] == "OUT" {
					args[i] = out
				}
			}
			agentFlag, onlyFlag, fullRun = nil, nil, false
			t.Cleanup(func() { agentFlag, onlyFlag = nil, nil })
			cmd := newRunCmd()
			cmd.SetArgs(args)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			if err := cmd.Execute(); err == nil {
				t.Fatal("expected an error")
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Errorf("output dir was created before the flags were validated")
			}
		})
	}
}

func seedSessions(t *testing.T, out string) {
	t.Helper()
	rows := &model.TransformedRows{
		Sessions: []model.AgentSession{
			{ID: "c1", Agent: "claude", Year: 2026, Month: 1},
			{ID: "x1", Agent: "codex", Year: 2026, Month: 1},
		},
		Messages: []model.AgentMessage{
			{ID: "c1-0", SessionID: "c1", Year: 2026, Week: 1},
			{ID: "x1-0", SessionID: "x1", Year: 2026, Week: 1},
		},
	}
	if err := writer.Write(out, rows); err != nil {
		t.Fatal(err)
	}
}

// --full with every agent selected discards the sessions datasets whole.
func TestResetSessionsAllAgentsRemovesDatasets(t *testing.T) {
	out := t.TempDir()
	seedSessions(t, out)
	agents, _ := parseAgentFlag(nil)
	if err := resetSessions(out, agents); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"messages", "sessions"} {
		if _, err := os.Stat(filepath.Join(out, d)); !os.IsNotExist(err) {
			t.Errorf("%s should be removed by a full sessions rebuild", d)
		}
	}
}

// --full --agent codex drops the Codex rows and keeps the Claude rows, since
// the run that follows rebuilds only Codex.
func TestResetSessionsScopedToAgentKeepsOtherAgents(t *testing.T) {
	out := t.TempDir()
	seedSessions(t, out)
	agents, _ := parseAgentFlag([]string{"codex"})
	if err := resetSessions(out, agents); err != nil {
		t.Fatal(err)
	}
	sessions := readSessionIDs(t, filepath.Join(out, "sessions"))
	if !sessions["c1"] || sessions["x1"] {
		t.Fatalf("sessions after --full --agent codex = %v, want c1 only", sessions)
	}
}

func readSessionIDs(t *testing.T, dir string) map[string]bool {
	t.Helper()
	ids := map[string]bool{}
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || filepath.Ext(p) != ".parquet" {
			return err
		}
		rows, err := parquet.ReadFile[model.AgentSession](p)
		for i := range rows {
			ids[rows[i].ID] = true
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return ids
}
