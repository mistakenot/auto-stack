package rpcmethods

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mistakenot/auto-watch/internal/model"
)

// The RPC run payload carries the agent Session id for a run that has one and
// omits the field for a run that does not.
func TestRunViewAgentSessionID(t *testing.T) {
	const id = "3f2b8c1e-5a4d-4e6f-9a1b-2c3d4e5f6a7b"
	started := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	claude, err := json.Marshal(runToView(&model.RunRecord{ID: 1, TaskType: "claude", StartedAt: started, AgentSessionID: id}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(claude), `"agent_session_id":"`+id+`"`) {
		t.Fatalf("claude run payload lacks its agent_session_id: %s", claude)
	}

	bash, err := json.Marshal(runToView(&model.RunRecord{ID: 2, TaskType: "bash", StartedAt: started}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(bash), "agent_session_id") {
		t.Fatalf("bash run payload should omit agent_session_id: %s", bash)
	}
}
