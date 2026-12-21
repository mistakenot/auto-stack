package codex

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/mistakenot/auto-shared/applypatch"
)

func TestParseExecOutput(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	n := func(v int) *int { return &v }
	n64 := func(v int64) *int64 { return &v }
	tests := []struct {
		name, text string
		want       ExecOutput
	}{
		{"exec_command", "Chunk ID: ab12\nWall time: 0.0123 seconds\nProcess exited with code 2\nOriginal token count: 7\nOutput:\nline 1\nline 2\n",
			ExecOutput{HasHeader: true, ChunkID: "ab12", WallTimeSeconds: f(0.0123), ExitCode: n(2), OriginalTokenCount: n64(7), Body: "line 1\nline 2\n"}},
		{"with command", "Command: /bin/bash -lc 'ls'\nChunk ID: c\nWall time: 1 seconds\nProcess exited with code 0\nOriginal token count: 0\nOutput:\n",
			ExecOutput{HasHeader: true, Command: "/bin/bash -lc 'ls'", ChunkID: "c", WallTimeSeconds: f(1), ExitCode: n(0), OriginalTokenCount: n64(0)}},
		{"multi-line command", "Command: /bin/bash -lc \"git status\ngit diff\"\nChunk ID: c\nProcess exited with code 1\nOutput:\nx",
			ExecOutput{HasHeader: true, Command: "/bin/bash -lc \"git status\ngit diff\"", ChunkID: "c", ExitCode: n(1), Body: "x"}},
		{"still running", "Chunk ID: c\nWall time: 10.0018 seconds\nProcess running with session ID 19543\nOriginal token count: 0\nOutput:\n",
			ExecOutput{HasHeader: true, ChunkID: "c", WallTimeSeconds: f(10.0018), RunningSessionID: n64(19543), OriginalTokenCount: n64(0)}},
		{"apply_patch", "Exit code: 0\nWall time: 0 seconds\nOutput:\nSuccess. Updated the following files:\nM a.go\n",
			ExecOutput{HasHeader: true, ExitCode: n(0), WallTimeSeconds: f(0), Body: "Success. Updated the following files:\nM a.go\n"}},
		{"code mode", "Script failed\nWall time 0.0 seconds\nOutput:",
			ExecOutput{HasHeader: true, ScriptStatus: "failed", WallTimeSeconds: f(0)}},
		{"CRLF", "Exit code: 3\r\nOutput:\r\nbody", ExecOutput{HasHeader: true, ExitCode: n(3), Body: "body"}},
		{"no header", "Plan updated", ExecOutput{Body: "Plan updated"}},
		{"looks like a header but is not", "Command: run this\nthen that", ExecOutput{Body: "Command: run this\nthen that"}},
		{"bad number", "Process exited with code banana\nOutput:\n", ExecOutput{Body: "Process exited with code banana\nOutput:\n"}},
		{"header without Output line", "Exit code: 1\nWall time: 0 seconds\nboom", ExecOutput{HasHeader: true, ExitCode: n(1), WallTimeSeconds: f(0), Body: "boom"}},
		{"empty", "", ExecOutput{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseExecOutput(tt.text); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got  %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestOutputForms(t *testing.T) {
	recs := []string{
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"a","output":"plain"}}`,
		`{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"b","output":[{"type":"input_text","text":"one"},{"type":"input_text","text":"two"}]}}`,
		`{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c","output":"{\"output\":\"Success.\",\"metadata\":{\"exit_code\":4,\"duration_seconds\":0.5}}"}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"d","output":{"weird":true}}}`,
	}
	var outs []*Output
	for i, l := range recs {
		r, err := DecodeLine([]byte(l), i)
		if err != nil || r.Kind != KindResponseItem || r.ResponseItem.Output == nil {
			t.Fatalf("line %d: %+v %v", i, r, err)
		}
		outs = append(outs, r.ResponseItem.Output)
	}
	if outs[0].Text != "plain" || outs[0].Metadata != nil {
		t.Errorf("string: %+v", outs[0])
	}
	if outs[1].Text != "one\ntwo" || len(outs[1].Parts) != 2 {
		t.Errorf("array: %+v", outs[1])
	}
	if m := outs[2].Metadata; m == nil || *m.ExitCode != 4 || *m.DurationSeconds != 0.5 || m.Output != "Success." {
		t.Errorf("json form: %+v", outs[2].Metadata)
	}
	if outs[3].Text != "" || string(outs[3].Raw) != `{"weird":true}` {
		t.Errorf("object: %+v", outs[3])
	}
}

// Every exec_command call in legacy-exec-end has an exec_command_end event,
// which is the preferred exit-code source; the output header agrees with it.
func TestExitCodesPreferExecCommandEnd(t *testing.T) {
	recs, _ := readFixture(t, "legacy-exec-end", "")
	n := 0
	for _, c := range JoinCalls(recs) {
		if c.Call == nil || c.Call.ResponseItem.Name != ToolExecCommand {
			continue
		}
		n++
		codes := c.ExitCodes()
		if len(codes) < 2 || codes[0].Source != ExitFromExecCommandEnd || codes[len(codes)-1].Source != ExitFromOutputHeader {
			t.Fatalf("call %s: exit codes %+v", c.CallID, codes)
		}
		if codes[0].Code != codes[len(codes)-1].Code {
			t.Errorf("call %s: sources disagree: %+v", c.CallID, codes)
		}
		var args ExecCommandArgs
		if err := c.Call.ResponseItem.DecodeArguments(&args); err != nil || !strings.HasPrefix(args.Cmd, "cmd-") || args.Workdir != "/work/project" {
			t.Errorf("call %s: arguments %+v %v", c.CallID, args, err)
		}
	}
	if n != 20 {
		t.Fatalf("%d exec_command calls, want 20", n)
	}
}

// The hand-written fixture's failed command has only a header exit code.
func TestExitCodeFromHeader(t *testing.T) {
	recs, _ := readFixture(t, "handwritten-edge-cases", "")
	calls := JoinCalls(recs)
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	code, ok := calls[0].ExitCode()
	if !ok || code != (ExitCode{1, ExitFromOutputHeader}) {
		t.Fatalf("exit code = %+v %v", code, ok)
	}
	obj, err := calls[0].Call.ResponseItem.ArgumentsObject()
	if err != nil || string(obj["cmd"]) != `"false"` {
		t.Fatalf("arguments = %v %v", obj, err)
	}
}

// apply_patch paths come from the shared extractor and match patch_apply_end.
func TestPatchChanges(t *testing.T) {
	recs, _ := readFixture(t, "legacy-edit", "")
	var patch []applypatch.Change
	var applied []applypatch.Change
	for _, c := range JoinCalls(recs) {
		if c.Call != nil && c.Call.ResponseItem.Name == ToolApplyPatch {
			patch = c.Call.ResponseItem.PatchChanges()
			for _, e := range c.Events {
				if e.Event.Kind == EventPatchApplyEnd {
					applied = Changes(e.Event.Changes)
					if e.Event.Success == nil || !*e.Event.Success {
						t.Errorf("patch_apply_end success = %v", e.Event.Success)
					}
				}
			}
		}
	}
	if len(patch) != 1 || patch[0] != (applypatch.Change{Kind: applypatch.Update, Path: "file_1.md"}) {
		t.Fatalf("patch changes = %+v", patch)
	}
	if len(applied) != 1 || applied[0].Path != "/work/project/file_1.md" || applied[0].Kind != applypatch.Update {
		t.Fatalf("applied changes = %+v", applied)
	}
	if !strings.HasSuffix(applied[0].Path, "/"+patch[0].Path) {
		t.Errorf("patch path %q does not match applied %q", patch[0].Path, applied[0].Path)
	}
}

// Every patch_apply_end in the subagent parent joins an apply_patch call.
func TestPatchApplyEndJoinsCall(t *testing.T) {
	recs, _ := readFixture(t, "legacy-subagent", "0001")
	n := 0
	for _, c := range JoinCalls(recs) {
		for _, e := range c.Events {
			if e.Event.Kind != EventPatchApplyEnd {
				continue
			}
			n++
			if c.Call == nil || c.Call.ResponseItem.Name != ToolApplyPatch || len(c.Call.ResponseItem.PatchChanges()) == 0 {
				t.Errorf("patch_apply_end %s does not join an apply_patch call with paths", c.CallID)
			}
		}
	}
	if n != 4 {
		t.Fatalf("%d patch_apply_end events joined, want 4", n)
	}
}

// Reading every real rollout under auto-etl/.tmp/codex/sessions yields no
// file-level error. Skipped when the folder is absent (it is gitignored).
func TestRealRollouts(t *testing.T) {
	root := filepath.Join("..", "..", ".tmp", "codex", "sessions")
	if _, err := os.Stat(root); err != nil {
		t.Skipf("no real rollouts at %s", root)
	}
	root, err := filepath.EvalSymlinks(root) // the folder may link elsewhere
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	err = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (strings.HasSuffix(p, ".jsonl") || strings.HasSuffix(p, ".jsonl.zst")) {
			files = append(files, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	totals := map[string]int{}
	gens := map[Generation]int{}
	var skipped, decodeErrors, unanswered int
	for _, f := range files {
		recs, sum, err := ReadFile(f)
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		gens[sum.Generation]++
		skipped += sum.LinesSkipped
		decodeErrors += sum.DecodeErrors
		for k, v := range sum.Records {
			totals[k] += v
		}
		for _, c := range JoinCalls(recs) {
			if c.Call != nil && c.Output == nil {
				unanswered++
			}
		}
	}
	keys := make([]string, 0, len(totals))
	for k := range totals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t.Logf("%7d %s", totals[k], k)
	}
	t.Logf("%d files, generations %v, %d lines skipped, %d decode errors, %d calls without output",
		len(files), gens, skipped, decodeErrors, unanswered)
}
