package codex

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

const fixtures = "../parser/testdata/codex"

// fixture returns the one rollout in a fixture directory, or the one whose
// name ends in suffix when there are several.
func fixture(t *testing.T, dir, suffix string) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(fixtures, dir, "*"+suffix+".jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("fixture %s/*%s: %v %v", dir, suffix, files, err)
	}
	return files[0]
}

func readFixture(t *testing.T, dir, suffix string) ([]Record, Summary) {
	t.Helper()
	recs, sum, err := ReadFile(fixture(t, dir, suffix))
	if err != nil {
		t.Fatal(err)
	}
	return recs, sum
}

// Exact record counts for every committed fixture. They equal the counts of
// (type, payload.type) over each file's parseable lines, so a change here
// means the reader dropped, merged or invented a record.
func TestFixtureRecordCounts(t *testing.T) {
	tests := []struct {
		dir, suffix string
		generation  Generation
		lines       int
		skipped     int
		calls       int
		records     map[string]int
	}{
		{"handwritten-edge-cases", "", GenerationLegacy, 21, 1, 1, map[string]int{
			"session_meta": 1, "turn_context": 2, "compacted": 1, "unknown": 2,
			"event_msg/task_started": 2, "event_msg/task_complete": 1, "event_msg/token_count": 3, "event_msg/turn_aborted": 1,
			"response_item/message": 5, "response_item/function_call": 1, "response_item/function_call_output": 1,
		}},
		{"legacy-aborted", "", GenerationLegacy, 11, 0, 0, map[string]int{
			"session_meta": 1, "turn_context": 1,
			"event_msg/task_started": 1, "event_msg/token_count": 1, "event_msg/turn_aborted": 1, "event_msg/user_message": 1,
			"response_item/message": 4, "response_item/reasoning": 1,
		}},
		{"legacy-edit", "", GenerationLegacy, 33, 0, 4, map[string]int{
			"session_meta": 1, "turn_context": 1,
			"event_msg/agent_message": 3, "event_msg/patch_apply_end": 1, "event_msg/task_complete": 1, "event_msg/task_started": 1,
			"event_msg/token_count": 5, "event_msg/user_message": 1,
			"response_item/custom_tool_call": 1, "response_item/custom_tool_call_output": 1, "response_item/function_call": 3,
			"response_item/function_call_output": 3, "response_item/message": 6, "response_item/reasoning": 5,
		}},
		{"legacy-exec-end", "", GenerationLegacy, 128, 0, 20, map[string]int{
			"session_meta": 1, "turn_context": 3,
			"event_msg/agent_message": 10, "event_msg/exec_command_end": 20, "event_msg/task_complete": 3, "event_msg/task_started": 3,
			"event_msg/token_count": 12, "event_msg/user_message": 3, "event_msg/web_search_end": 3,
			"response_item/function_call": 20, "response_item/function_call_output": 20, "response_item/message": 15,
			"response_item/reasoning": 12, "response_item/web_search_call": 3,
		}},
		{"legacy-mcp", "", GenerationLegacy, 39, 0, 7, map[string]int{
			"session_meta": 1, "turn_context": 1,
			"event_msg/agent_message": 4, "event_msg/mcp_tool_call_end": 1, "event_msg/task_complete": 1, "event_msg/task_started": 1,
			"event_msg/token_count": 4, "event_msg/user_message": 1,
			"response_item/function_call": 7, "response_item/function_call_output": 7, "response_item/message": 7, "response_item/reasoning": 4,
		}},
		{"legacy-subagent", "0001", GenerationLegacy, 363, 0, 88, map[string]int{
			"session_meta": 1, "turn_context": 6,
			"event_msg/agent_message": 26, "event_msg/mcp_tool_call_end": 1, "event_msg/patch_apply_end": 4, "event_msg/task_complete": 5,
			"event_msg/task_started": 6, "event_msg/token_count": 41, "event_msg/turn_aborted": 1, "event_msg/user_message": 13,
			"response_item/custom_tool_call": 4, "response_item/custom_tool_call_output": 4, "response_item/function_call": 83,
			"response_item/function_call_output": 83, "response_item/message": 51, "response_item/reasoning": 32,
			"response_item/tool_search_call": 1, "response_item/tool_search_output": 1,
		}},
		{"legacy-subagent", "0064", GenerationLegacy, 54, 0, 14, map[string]int{
			"session_meta": 1, "turn_context": 1,
			"event_msg/agent_message": 4, "event_msg/task_complete": 1, "event_msg/task_started": 1, "event_msg/token_count": 5,
			"event_msg/user_message":      1,
			"response_item/function_call": 14, "response_item/function_call_output": 14, "response_item/message": 7, "response_item/reasoning": 5,
		}},
		{"paginated-code-mode", "", GenerationPaginated, 26, 0, 1, map[string]int{
			"session_meta": 1, "turn_context": 1, "token_usage_record": 2, "world_state": 1,
			"event_msg/item_completed": 5, "event_msg/task_complete": 1, "event_msg/task_started": 1,
			"event_msg/thread_settings_applied": 1, "event_msg/token_count": 2,
			"response_item/additional_tools": 1, "response_item/custom_tool_call": 1, "response_item/custom_tool_call_output": 1,
			"response_item/message": 8,
		}},
		{"paginated-denied-edit", "", GenerationPaginated, 24, 0, 1, map[string]int{
			"session_meta": 1, "turn_context": 1, "token_usage_record": 2, "world_state": 1,
			"event_msg/item_completed": 3, "event_msg/task_complete": 1, "event_msg/task_started": 1,
			"event_msg/thread_settings_applied": 1, "event_msg/token_count": 2,
			"response_item/additional_tools": 1, "response_item/custom_tool_call": 1, "response_item/custom_tool_call_output": 1,
			"response_item/message": 8,
		}},
		{"paginated-first", "", GenerationPaginated, 28, 0, 2, map[string]int{
			"session_meta": 1, "turn_context": 1, "world_state": 1,
			"event_msg/item_completed": 7, "event_msg/task_complete": 1, "event_msg/task_started": 1, "event_msg/token_count": 3,
			"response_item/custom_tool_call": 2, "response_item/custom_tool_call_output": 2, "response_item/message": 7,
			"response_item/reasoning": 2,
		}},
		{"paginated-token-records", "", GenerationPaginated, 15, 0, 0, map[string]int{
			"session_meta": 1, "turn_context": 1, "token_usage_record": 1, "world_state": 1,
			"event_msg/item_completed": 2, "event_msg/task_complete": 1, "event_msg/task_started": 1, "event_msg/token_count": 1,
			"response_item/message": 6,
		}},
	}
	covered := map[string]bool{}
	for _, tt := range tests {
		t.Run(tt.dir+tt.suffix, func(t *testing.T) {
			path := fixture(t, tt.dir, tt.suffix)
			covered[path] = true
			recs, sum, err := ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if sum.Generation != tt.generation {
				t.Errorf("generation = %q, want %q", sum.Generation, tt.generation)
			}
			if sum.LinesRead != tt.lines || sum.LinesSkipped != tt.skipped || sum.DecodeErrors != 0 || sum.LinesBlank != 0 {
				t.Errorf("lines read/skipped/decode errors/blank = %d/%d/%d/%d, want %d/%d/0/0",
					sum.LinesRead, sum.LinesSkipped, sum.DecodeErrors, sum.LinesBlank, tt.lines, tt.skipped)
			}
			if got, want := len(recs), tt.lines-tt.skipped; got != want {
				t.Errorf("%d records, want %d", got, want)
			}
			assertCounts(t, sum.Records, tt.records)
			calls := 0
			for _, c := range JoinCalls(recs) {
				if c.Call == nil {
					continue
				}
				calls++
				if c.Output == nil {
					t.Errorf("call %s (%s) has no output", c.CallID, c.Call.ResponseItem.Name)
				}
			}
			if calls != tt.calls {
				t.Errorf("%d calls, want %d", calls, tt.calls)
			}
			first, last := recs[0].Timestamp, recs[len(recs)-1].Timestamp
			if !sum.FirstTimestamp.Equal(first) || !sum.LastTimestamp.Equal(last) {
				t.Errorf("timestamps %v..%v, want %v..%v", sum.FirstTimestamp, sum.LastTimestamp, first, last)
			}
		})
	}
	all, _ := filepath.Glob(filepath.Join(fixtures, "*", "*.jsonl"))
	for _, f := range all {
		if !covered[f] {
			t.Errorf("fixture %s has no row in this table", f)
		}
	}
}

func assertCounts(t *testing.T, got, want map[string]int) {
	t.Helper()
	keys := map[string]bool{}
	for k := range got {
		keys[k] = true
	}
	for k := range want {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	for _, k := range sorted {
		if got[k] != want[k] {
			t.Errorf("records[%s] = %d, want %d", k, got[k], want[k])
		}
	}
}

// The hand-written fixture's tolerance cases: a torn line, an unknown line
// type, an unknown item type, a null token_count info, a git remote carrying a
// fake credential, and a compacted line.
func TestHandwrittenEdgeCases(t *testing.T) {
	recs, sum := readFixture(t, "handwritten-edge-cases", "")
	if sum.LinesSkipped != 1 {
		t.Fatalf("skipped %d lines, want the 1 torn line", sum.LinesSkipped)
	}
	for _, r := range recs {
		if r.Line == 9 {
			t.Fatalf("the torn line (index 9) produced a record: %+v", r)
		}
	}
	var unknowns []Unknown
	var nullInfo, compacted int
	for _, r := range recs {
		switch r.Kind {
		case KindUnknown:
			unknowns = append(unknowns, *r.Unknown)
		case KindEvent:
			if r.Event.Kind == EventTokenCount && r.Event.TokenInfo == nil {
				nullInfo++
			}
		case KindCompacted:
			compacted++
			if r.Compacted.Message == "" || !bytes.Contains(r.Compacted.ReplacementHistory, []byte("must not become a Message")) {
				t.Errorf("compacted = %+v", r.Compacted)
			}
		}
	}
	want := []Unknown{
		{LineType: "a_line_type_from_the_future"},
		{LineType: "response_item", PayloadType: "an_item_type_from_the_future"},
	}
	if len(unknowns) != 2 || unknowns[0] != want[0] || unknowns[1] != want[1] {
		t.Errorf("unknowns = %+v, want %+v", unknowns, want)
	}
	if nullInfo != 1 || compacted != 1 {
		t.Errorf("null-info token counts = %d, compacted = %d; want 1 and 1", nullInfo, compacted)
	}

	meta := recs[0].SessionMeta
	if meta == nil || meta.RootID() != meta.ID || meta.SourceName != "exec" || meta.ParentID() != "" {
		t.Fatalf("session_meta = %+v", meta)
	}
	if meta.Git == nil || meta.Git.RepositoryURL != "https://example.invalid/org/repo" {
		t.Errorf("repository_url = %+v, want the normalized URL", meta.Git)
	}
	if bytes.Contains(recs[0].Payload, []byte("fake-token")) || !bytes.Contains(recs[0].Payload, []byte(`"https://example.invalid/org/repo.git"`)) {
		t.Errorf("payload keeps the credential or lost the URL: %s", recs[0].Payload)
	}

	// Cumulative totals are 110 then 330: the last one is the thread total.
	var last *TokenUsage
	for _, r := range recs {
		if r.Kind == KindEvent && r.Event.TokenInfo != nil {
			last = r.Event.TokenInfo.TotalTokenUsage
		}
	}
	if last == nil || last.TotalTokens != 330 {
		t.Errorf("last total token usage = %+v, want 330", last)
	}
}

func TestSubagentLink(t *testing.T) {
	recs, _ := readFixture(t, "legacy-subagent", "0064")
	meta := recs[0].SessionMeta
	if meta.Spawn == nil || meta.ParentID() != "00000000-0000-4000-8252-000000000001" || meta.Spawn.Depth != 1 || meta.Spawn.AgentRole != "explorer" {
		t.Fatalf("spawn = %+v, parent %q", meta.Spawn, meta.ParentID())
	}
	if meta.RootID() != meta.ID {
		t.Errorf("RootID = %q: session_id is null, so it falls back to id", meta.RootID())
	}
}

func TestPaginatedRecords(t *testing.T) {
	recs, sum := readFixture(t, "paginated-code-mode", "")
	if sum.HistoryMode != "paginated" || sum.CLIVersion == "" {
		t.Errorf("summary = %+v", sum)
	}
	var ordinals, commands, fileChanges, usage int
	for _, r := range recs {
		if r.Ordinal != nil {
			ordinals++
		}
		if r.Kind == KindTokenUsageRecord && r.TokenUsageRecord.Usage != nil && r.TokenUsageRecord.ResponseID != "" {
			usage++
		}
		if r.Kind != KindEvent || r.Event.Kind != EventItemCompleted {
			continue
		}
		switch r.Event.Item.Type {
		case ItemTypeCommandExecution:
			commands++
			if code, ok := ItemExitCode(r.Event); !ok || code.Code != 0 || code.Source != ExitFromCommandItem {
				t.Errorf("CommandExecution exit code = %+v %v", code, ok)
			}
			if got := r.Event.Item.Exec.Command; len(got) != 3 || got[2] != "cmd-1" {
				t.Errorf("command = %q", got)
			}
		case ItemTypeFileChange:
			fileChanges++
			ch := Changes(r.Event.Item.Changes)
			if len(ch) != 1 || ch[0].Path != "/work/project/file_6.txt" || ch[0].Kind != "add" {
				t.Errorf("FileChange = %+v", ch)
			}
		}
	}
	if ordinals != len(recs) || commands != 1 || fileChanges != 1 || usage != 2 {
		t.Errorf("ordinals %d/%d, commands %d, file changes %d, usage records %d", ordinals, len(recs), commands, fileChanges, usage)
	}
}

// An absent history_mode means legacy, unless paginated lines are present.
func TestGenerationWithoutHistoryMode(t *testing.T) {
	meta := `{"timestamp":"2026-01-01T00:00:00Z","type":"session_meta","payload":{"id":"t"}}`
	tests := []struct {
		name, input string
		want        Generation
	}{
		{"no lines", "", GenerationLegacy},
		{"legacy lines", meta + "\n", GenerationLegacy},
		{"ordinal", meta + "\n" + `{"type":"world_state","ordinal":1,"payload":{}}`, GenerationPaginated},
		{"item_completed", meta + "\n" + `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"Reasoning"}}}`, GenerationPaginated},
		{"explicit mode wins", `{"type":"session_meta","payload":{"id":"t","history_mode":"legacy"}}` + "\n" + `{"type":"world_state","ordinal":1,"payload":{}}`, GenerationLegacy},
		{"future mode verbatim", `{"type":"session_meta","payload":{"id":"t","history_mode":"columnar"}}`, Generation("columnar")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewReader(strings.NewReader(tt.input))
			for {
				if _, err := r.Next(); errors.Is(err, io.EOF) {
					break
				} else if err != nil {
					t.Fatal(err)
				}
			}
			if got := r.Summary().Generation; got != tt.want {
				t.Errorf("generation = %q, want %q", got, tt.want)
			}
		})
	}
}

// Tolerance at the line level: no trailing newline, blank lines, CRLF, a torn
// final line, unknown fields, a field of the wrong type and a non-object line.
func TestTolerance(t *testing.T) {
	input := strings.Join([]string{
		`{"type":"session_meta","payload":{"id":"t","brand_new_field":{"x":1}},"brand_new_envelope":true}`,
		``,
		`{"type":"turn_context","payload":{"turn_id":"u","model":"m"}}` + "\r",
		`[1,2,3]`,
		`"just a string"`,
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"u","model_context_window":"huge"}}`,
		`{"type":"event_msg","payload":{"type":"an_event_from_the_future"}}`,
		`{"type":"event_msg","payload":{"type":"agent_message","message":"documented, untyped"}}`,
		`{"type":"event_msg","payload":{"ty`,
	}, "\n") // no trailing newline, and the last line is torn
	recs, sum := readAll(t, strings.NewReader(input))
	if sum.LinesRead != 9 || sum.LinesBlank != 1 || sum.LinesSkipped != 3 || sum.DecodeErrors != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	kinds := make([]string, len(recs))
	for i, r := range recs {
		kinds[i] = r.TypeKey()
	}
	want := "session_meta turn_context unknown unknown event_msg/agent_message"
	if got := strings.Join(kinds, " "); got != want {
		t.Fatalf("records = %s, want %s", got, want)
	}
	if recs[1].TurnContext.Model != "m" || recs[1].Line != 2 {
		t.Errorf("turn_context = %+v at line %d", recs[1].TurnContext, recs[1].Line)
	}
	if u := recs[2].Unknown; u.PayloadType != "task_started" || u.DecodeError == "" {
		t.Errorf("wrong-typed field: %+v", u)
	}
	if u := recs[3].Unknown; u.PayloadType != "an_event_from_the_future" || u.DecodeError != "" {
		t.Errorf("unknown event: %+v", u)
	}
	if recs[4].Event.Kind != EventOther {
		t.Errorf("agent_message kind = %q, want other", recs[4].Event.Kind)
	}
}

// A session_meta payload that fails to decode is kept as an Unknown record,
// and must be redacted all the same.
func TestSessionMetaDecodeFailureIsRedacted(t *testing.T) {
	line := `{"type":"session_meta","payload":{"id":"t","cli_version":123,"git":{"repository_url":"https://user:token@example.com/o/r.git"}}}`
	rec, err := DecodeLine([]byte(line), 0)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Kind != KindUnknown || rec.Unknown.DecodeError == "" {
		t.Fatalf("record = %s %+v, want Unknown with a decode error", rec.Kind, rec.Unknown)
	}
	if strings.Contains(string(rec.Payload), "token") {
		t.Fatalf("credential kept in payload: %s", rec.Payload)
	}
	if !strings.Contains(string(rec.Payload), "https://example.com/o/r.git") {
		t.Fatalf("payload lost the remote: %s", rec.Payload)
	}
}

func readAll(t *testing.T, in io.Reader) ([]Record, Summary) {
	t.Helper()
	r := NewReader(in)
	var recs []Record
	for {
		rec, err := r.Next()
		if errors.Is(err, io.EOF) {
			return recs, r.Summary()
		}
		if err != nil {
			t.Fatal(err)
		}
		recs = append(recs, rec)
	}
}

// A .jsonl.zst rollout reads exactly like its plain form.
func TestReadsZstd(t *testing.T) {
	plain := fixture(t, "legacy-edit", "")
	raw, err := os.ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zst := filepath.Join(t.TempDir(), filepath.Base(plain)+".zst")
	if err := os.WriteFile(zst, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	_, want, err := ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	recs, got, err := ReadFile(zst)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 33 || got.LinesRead != want.LinesRead {
		t.Fatalf("zst read %d records, %d lines; plain read %d lines", len(recs), got.LinesRead, want.LinesRead)
	}
	assertCounts(t, got.Records, want.Records)
}

func TestReadFileMissing(t *testing.T) {
	if _, _, err := ReadFile(filepath.Join(t.TempDir(), "nope.jsonl")); err == nil {
		t.Fatal("a missing file must be an error")
	}
}

func FuzzDecodeLine(f *testing.F) {
	files, _ := filepath.Glob(filepath.Join(fixtures, "*", "*.jsonl"))
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			f.Fatal(err)
		}
		for i, line := range bytes.Split(raw, []byte("\n")) {
			if i%7 == 0 { // a sample keeps the corpus small
				f.Add(line)
			}
		}
	}
	f.Add([]byte(`{"type":"session_meta","payload":{"id":"x","source":{"subagent":{"thread_spawn":{}}},"git":{"repository_url":"https://u:p@h/x"}}}`))
	f.Add([]byte(`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","command":"ls"}}}`))
	f.Add([]byte(`{"type":null,"payload":[]}`))
	f.Add([]byte(`{"type":"session_meta","payload":{"cli_version":123,"git":{"repository_url":"https://u:p@h/x"}}}`))
	f.Fuzz(func(t *testing.T, line []byte) {
		rec, err := DecodeLine(line, 0)
		if err != nil {
			return
		}
		_ = rec.TypeKey()
		if rec.Type == lineSessionMeta && urlUserinfo.Match(rec.Payload) {
			t.Fatalf("credential kept in %s payload: %s", rec.Kind, rec.Payload)
		}
		if rec.Kind == KindSessionMeta {
			if g := rec.SessionMeta.Git; g != nil && urlUserinfo.MatchString(g.RepositoryURL) {
				t.Fatalf("credential kept in repository_url: %q", g.RepositoryURL)
			}
		}
		if rec.Kind == KindResponseItem {
			_ = rec.ResponseItem.PatchChanges()
			if o := rec.ResponseItem.Output; o != nil {
				_ = ParseExecOutput(o.Text)
			}
			_ = ScriptToolCalls(rec.ResponseItem.Input)
		}
	})
}
