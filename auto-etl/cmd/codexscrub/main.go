// codexscrub turns real Codex rollout files into fixtures that are safe to
// commit: the JSON structure, enums, numbers and tool names are kept, and
// everything else is replaced.
//
// It is allowlist-based. A string survives only when its key is on the keep
// list and its value is a known enum value; ids are remapped consistently (so
// calls still join to their outputs and a Subagent still points at its parent),
// timestamps are shifted to a fixed base, paths and patches are rewritten, and
// every other string becomes "scrubbed". An unknown field is therefore scrubbed
// by default.
//
// Tool arguments, tool output and MCP results are data, not protocol: inside
// them nothing is kept by default. Keys outside a short list are renamed and
// numbers outside a short list are zeroed.
//
// Usage:
//
//	go run ./cmd/codexscrub -out internal/parser/testdata/codex name=file.jsonl[,file2.jsonl] ...
//
// Each name becomes a directory under -out holding the scrubbed rollouts.
// Files given in one invocation share one id map and one time shift.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	uuidRe    = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	versionRe = regexp.MustCompile(`^[0-9]{1,3}\.[0-9]{1,4}\.[0-9]{1,4}$`)
	kindRe    = regexp.MustCompile(`^([a-z_]{1,40}(\.[a-z_]{1,40}){1,2}|unknown)$`)
	commitRe  = regexp.MustCompile(`\bgit\b[^|;&]*\b(commit|merge|cherry-pick)\b`)
	identRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,47}$`)
	headerRe  = regexp.MustCompile(`^\*\*\* (Add|Update|Delete) File: (.+)$`)
	moveRe    = regexp.MustCompile(`^\*\*\* Move to: (.+)$`)
	toolRe    = regexp.MustCompile(`tools\.([A-Za-z_][A-Za-z0-9_]*)\(`)
	scriptCmd = regexp.MustCompile(`cmd:\s*"((?:[^"\\]|\\.)*)"`)
	scriptHdr = regexp.MustCompile(`\*\*\* (Add|Update|Delete) File: ([^\\"'` + "`" + `\n]+)`)
	keepLine  = regexp.MustCompile(`^(Process exited with code -?\d+|Process running with session ID \d+|Exit code: -?\d+|Script (completed|failed)|Output:|Wall time:? [\d.]+ seconds|Original token count: \d+)$`)
)

// keepKeys hold enum-like values that a parser dispatches on. A value is kept
// only when it is also in enumValues.
var keepKeys = set("type", "role", "phase", "status", "history_mode", "originator", "model_provider",
	"effort", "reasoning_effort", "collaboration_mode_kind", "kind", "reason", "source",
	"thread_source", "approval_policy", "sandbox_mode", "trigger", "summary", "personality", "mode",
	"access", "network", "multi_agent_version")

// enumValues are the protocol's own vocabulary, taken from the Codex source and
// from reviewed fixtures. Anything else under a keep key is scrubbed.
var enumValues = set(
	// line and item types
	"session_meta", "response_item", "event_msg", "turn_context", "token_usage_record", "world_state",
	"compacted", "message", "reasoning", "function_call", "function_call_output", "custom_tool_call",
	"custom_tool_call_output", "web_search_call", "tool_search_call", "tool_search_output",
	"additional_tools", "local_shell_call", "input_text", "output_text", "input_image", "text",
	// events
	"token_count", "agent_message", "user_message", "task_started", "task_complete", "turn_aborted",
	"exec_command_end", "patch_apply_end", "item_completed", "web_search_end", "mcp_tool_call_end",
	"context_compacted", "thread_settings_applied", "error",
	// thread items
	"UserMessage", "AgentMessage", "Reasoning", "CommandExecution", "FileChange", "Extension", "Text",
	// roles, phases, statuses
	"user", "assistant", "developer", "system", "commentary", "final_answer", "completed", "failed",
	"in_progress", "pending", "interrupted", "declined",
	// session and turn settings
	"legacy", "paginated", "codex-tui", "codex_exec", "codex_cli_rs", "cli", "exec", "vscode",
	"subagent", "openai", "none", "auto", "minimal", "low", "medium", "high", "xhigh", "default",
	"pragmatic", "plan", "never", "on-request", "on-failure", "untrusted", "read-only",
	"workspace-write", "danger-full-access", "restricted", "enabled", "disabled", "tokens", "bytes",
	"read", "write", "v1", "v2", "managed", "harness", "special", "root", "tmpdir", "slash_tmp",
	"unified_exec_startup", "model", "tool", "skills", "path",
	// change and action kinds
	"add", "update", "delete", "search", "open_page", "find_in_page",
)

// dataKeys are the argument and result keys of Codex's own tools. Inside tool
// arguments, tool output and MCP results every other key is renamed.
var dataKeys = set("cmd", "workdir", "yield_time_ms", "max_output_tokens", "sandbox_permissions",
	"justification", "prefix_rule", "tty", "session_id", "chars", "plan", "explanation", "step",
	"status", "agent_type", "message", "fork_context", "model", "reasoning_effort", "targets", "ids",
	"timeout_ms", "target", "id", "cell_id", "max_tokens", "output", "metadata", "exit_code",
	"duration_seconds", "chunk_id", "wall_time_seconds", "original_token_count", "timed_out",
	"agent_id", "nickname", "previous_status", "completed", "type", "text")

// dataNumbers are the numeric fields kept inside tool arguments and output.
var dataNumbers = set("exit_code", "duration_seconds", "wall_time_seconds", "original_token_count",
	"yield_time_ms", "max_output_tokens", "timeout_ms", "max_tokens")

// zeroNumbers are account-level numbers that are zeroed everywhere.
var zeroNumbers = set("used_percent", "balance", "window_minutes", "issue_number", "process_id", "pid", "port",
	"resets_at", "resets_in_seconds", "model_context_window", "context_window")

// falseBools are account-level flags that are cleared everywhere.
var falseBools = set("has_credits", "unlimited", "rate_limit_reached_type", "spend_control_reached")

// timeNumbers are numeric fields that hold a Unix time and are shifted.
var timeNumbers = set("create_time", "ts", "timestamp", "created", "expires", "time", "resets_in_seconds")

// keptExts are the file extensions carried onto a scrubbed path.
var keptExts = set(".go", ".md", ".txt", ".json", ".jsonl", ".py", ".ts", ".tsx", ".js", ".jsx",
	".html", ".css", ".yaml", ".yml", ".toml", ".sh", ".rs", ".sql", ".java", ".rb", ".c", ".h")

// idKeys hold identifiers that must stay consistent across lines and files.
var idKeys = set("id", "session_id", "thread_id", "turn_id", "root_turn_id", "call_id", "response_id",
	"parent_thread_id", "forked_from_id", "tool_use_id", "parent_tool_use_id", "rollout_id", "item_id")

var builtinTools = set("exec_command", "apply_patch", "exec", "write_stdin", "update_plan", "spawn_agent",
	"wait_agent", "close_agent", "wait", "request_user_input", "shell", "view_image", "web_search",
	"local_shell", "tool_search")

var builtinNamespaces = set("multi_agent_v1", "functions")

var agentRoles = set("default", "explorer", "worker")

// injectedPrefixes mark user-role text that Codex injected. They are kept so a
// parser's injected-content detection can be tested on scrubbed data.
var injectedPrefixes = []string{"<environment_context>", "# AGENTS.md instructions for", "<skill>",
	"<recommended_plugins>", "<turn_aborted>", "<subagent_notification>", "<user_shell_command>",
	"<user_instructions>", "<permissions", "<skills_instructions>", "<apps_instructions>"}

func set(v ...string) map[string]bool {
	m := make(map[string]bool, len(v))
	for _, s := range v {
		m[s] = true
	}
	return m
}

type scrubber struct {
	tag     string // unique per fixture, so ids never collide across fixtures
	cwd     string // the Session's real working directory
	ids     map[string]string
	paths   map[string]string
	cmds    map[string]string
	models  map[string]string
	shift   time.Duration
	shifted bool
}

func newScrubber(name string) *scrubber {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return &scrubber{
		tag:    fmt.Sprintf("%03x", h.Sum32()&0xfff),
		ids:    map[string]string{},
		paths:  map[string]string{},
		cmds:   map[string]string{},
		models: map[string]string{},
	}
}

func (s *scrubber) id(key, v string) string {
	if v == "" {
		return v
	}
	lower := strings.ToLower(v)
	if got, ok := s.ids[lower]; ok {
		return got
	}
	n := len(s.ids) + 1
	out := fmt.Sprintf("%s_%s_%04d", strings.TrimSuffix(key, "_id"), s.tag, n)
	if uuidRe.MatchString(v) {
		out = fmt.Sprintf("00000000-0000-4000-8%s-%012d", s.tag, n)
	}
	s.ids[lower] = out
	return out
}

// path maps a real path to a placeholder. A path under the working directory
// maps by its relative form, so the relative and absolute spellings of one file
// get the same placeholder name.
func (s *scrubber) path(p string) string {
	p = strings.TrimSpace(p)
	abs := strings.HasPrefix(p, "/")
	rel, outside := p, false
	if abs {
		if s.cwd != "" && strings.HasPrefix(p, s.cwd+"/") {
			rel = strings.TrimPrefix(p, s.cwd+"/")
		} else {
			outside = true
		}
	}
	rel = strings.TrimPrefix(rel, "./")
	fake, ok := s.paths[rel]
	if !ok {
		ext := strings.ToLower(filepath.Ext(rel))
		if !keptExts[ext] {
			ext = ""
		}
		fake = fmt.Sprintf("file_%d%s", len(s.paths)+1, ext)
		s.paths[rel] = fake
	}
	switch {
	case outside:
		return "/work/outside/" + fake
	case abs:
		return "/work/project/" + fake
	}
	return fake
}

// cmd maps a real command to a placeholder, the same one each time it recurs.
// A command that makes a commit keeps that fact, since Sessions are linked to
// commits by it.
func (s *scrubber) cmd(v string) string {
	if got, ok := s.cmds[v]; ok {
		return got
	}
	out := fmt.Sprintf("cmd-%d", len(s.cmds)+1)
	if m := commitRe.FindStringSubmatch(v); m != nil {
		out = fmt.Sprintf("git %s scrubbed-%d", m[1], len(s.cmds)+1)
	}
	s.cmds[v] = out
	return out
}

func (s *scrubber) model(v string) string {
	if got, ok := s.models[v]; ok {
		return got
	}
	out := fmt.Sprintf("model-%d", len(s.models)+1)
	s.models[v] = out
	return out
}

// timeOf shifts an RFC 3339 timestamp; ok is false when v is not one.
func (s *scrubber) timeOf(v string) (string, bool) {
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return "", false
	}
	if !s.shifted {
		s.shift = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Sub(t)
		s.shifted = true
	}
	return t.Add(s.shift).UTC().Format("2006-01-02T15:04:05.000Z"), true
}

func (s *scrubber) text(v string) string {
	for _, p := range injectedPrefixes {
		if strings.HasPrefix(v, p) {
			return p + " scrubbed"
		}
	}
	return "scrubbed"
}

func (s *scrubber) patch(v string) string {
	var out []string
	for line := range strings.SplitSeq(v, "\n") {
		t := strings.TrimSpace(line)
		switch {
		case t == "*** Begin Patch" || t == "*** End Patch" || t == "*** End of File":
			out = append(out, t)
		case headerRe.MatchString(t):
			m := headerRe.FindStringSubmatch(t)
			out = append(out, "*** "+m[1]+" File: "+s.path(m[2]))
		case moveRe.MatchString(t):
			out = append(out, "*** Move to: "+s.path(moveRe.FindStringSubmatch(t)[1]))
		case strings.HasPrefix(t, "*** Environment ID:"):
			out = append(out, "*** Environment ID: env")
		case strings.HasPrefix(line, "@@"):
			out = append(out, "@@")
		case strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") || strings.HasPrefix(line, " "):
			next := line[:1] + "line"
			if len(out) == 0 || out[len(out)-1] != next {
				out = append(out, next)
			}
		}
	}
	return strings.Join(out, "\n")
}

// script rebuilds a code-mode script as the same sequence of tool calls with
// scrubbed arguments.
func (s *scrubber) script(v string) string {
	locs := toolRe.FindAllStringSubmatchIndex(v, -1)
	var out []string
	for i, loc := range locs {
		name := v[loc[2]:loc[3]]
		end := len(v)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		seg := v[loc[0]:end]
		switch name {
		case "apply_patch":
			patch := []string{"*** Begin Patch"}
			for _, m := range scriptHdr.FindAllStringSubmatch(seg, -1) {
				patch = append(patch, "*** "+m[1]+" File: "+s.path(m[2]))
				if m[1] != "Delete" {
					patch = append(patch, "+line")
				}
			}
			patch = append(patch, "*** End Patch")
			out = append(out, `text(await tools.apply_patch("`+strings.Join(patch, `\n`)+`"));`)
		case "exec_command":
			orig := seg
			if m := scriptCmd.FindStringSubmatch(seg); m != nil {
				orig = m[1]
			}
			out = append(out, `text(await tools.exec_command({cmd:"`+s.cmd(orig)+`"}));`)
		default:
			if !builtinTools[name] {
				name = "other_tool"
			}
			out = append(out, `text(await tools.`+name+`({}));`)
		}
	}
	if len(out) == 0 {
		return "// scrubbed"
	}
	return strings.Join(out, "\n") + "\n"
}

// outputText keeps the structural header lines of a tool output and drops the
// body. A JSON object is scrubbed as data.
func (s *scrubber) outputText(v string) string {
	if strings.HasPrefix(strings.TrimSpace(v), "{") {
		dec := json.NewDecoder(strings.NewReader(v))
		dec.UseNumber()
		var obj map[string]any
		if dec.Decode(&obj) == nil {
			return marshal(s.object("", obj, true))
		}
	}
	var out []string
	body := false
	for line := range strings.SplitSeq(v, "\n") {
		switch {
		case keepLine.MatchString(line):
			out = append(out, line)
		case strings.HasPrefix(line, "Command: "):
			out = append(out, "Command: "+s.cmd(strings.TrimPrefix(line, "Command: ")))
		case strings.HasPrefix(line, "Chunk ID: "):
			out = append(out, "Chunk ID: chunk")
		case strings.TrimSpace(line) != "":
			body = true
		}
	}
	if body {
		out = append(out, "scrubbed")
	}
	return strings.Join(out, "\n")
}

func (s *scrubber) toolName(v string) string {
	if builtinTools[v] {
		return v
	}
	if strings.HasPrefix(v, "mcp__") {
		return "mcp__server__tool"
	}
	return "other_tool"
}

// value scrubs any JSON value. data is true inside tool arguments, tool output
// and MCP results, where nothing is kept by default.
func (s *scrubber) value(key string, v any, data bool) any {
	switch x := v.(type) {
	case map[string]any:
		return s.object(key, x, data)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = s.value(key, e, data)
		}
		return out
	case string:
		return s.str(key, x, data)
	case json.Number:
		return s.number(key, x, data)
	case bool:
		if falseBools[key] {
			return false
		}
		return x
	default:
		return v
	}
}

func (s *scrubber) number(key string, n json.Number, data bool) any {
	if zeroNumbers[key] {
		return json.Number("0")
	}
	if strings.HasSuffix(key, "_at") || strings.HasSuffix(key, "_at_ms") || timeNumbers[key] {
		f, err := n.Float64()
		if err == nil && s.shifted {
			switch {
			case f > 1e12: // milliseconds
				return json.Number(strconv.FormatInt(int64(f)+s.shift.Milliseconds(), 10))
			case f > 1e9: // seconds
				return json.Number(strconv.FormatInt(int64(f)+int64(s.shift.Seconds()), 10))
			}
		}
	}
	if data && !dataNumbers[key] {
		return json.Number("0")
	}
	return n
}

func (s *scrubber) str(key, v string, data bool) string {
	if v == "" {
		return v
	}
	if idKeys[key] || uuidRe.MatchString(v) {
		return s.id(key, v)
	}
	if t, ok := s.timeOf(v); ok {
		return t
	}
	switch key {
	case "cwd", "workdir":
		return "/work/project"
	case "cmd", "command":
		return s.cmd(v)
	case "agent_role", "agent_type":
		if agentRoles[v] {
			return v
		}
		return "role"
	}
	if data {
		if (key == "status" || key == "type" || key == "reasoning_effort") && enumValues[v] {
			return v
		}
		return "scrubbed"
	}
	if keepKeys[key] && enumValues[v] {
		return v
	}
	switch key {
	case "cli_version":
		if versionRe.MatchString(v) {
			return v
		}
	case "content_item_kinds":
		if kindRe.MatchString(v) {
			return v
		}
	case "model":
		return s.model(v)
	case "name":
		return s.toolName(v)
	case "namespace":
		if builtinNamespaces[v] {
			return v
		}
		return "namespace"
	case "agent_nickname":
		return "agent"
	case "path", "move_path":
		return s.path(v)
	case "repository_url":
		return "https://example.invalid/org/repo"
	case "commit_hash":
		return "0000000000000000000000000000000000000000"
	case "branch":
		return "branch"
	case "timezone":
		return "UTC"
	case "current_date":
		return "2026-01-01"
	case "output", "aggregated_output":
		return s.outputText(v)
	case "text", "message", "last_agent_message":
		return s.text(v)
	}
	return "scrubbed"
}

func (s *scrubber) object(parent string, m map[string]any, data bool) map[string]any {
	out := make(map[string]any, len(m))
	name, _ := m["name"].(string)
	typ, _ := m["type"].(string)
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys) // deterministic id, path and key numbering
	renamed := 0
	for _, orig := range keys {
		v := m[orig]
		k := s.key(orig, data, &renamed)
		switch {
		case data:
			out[k] = s.value(k, v, true)
		case k == "output" && strings.HasSuffix(typ, "_output"):
			out[k] = s.toolOutput(v)
		case k == "arguments":
			out[k] = s.arguments(v)
		case k == "result" || k == "structuredContent":
			out[k] = s.value(k, v, true)
		case k == "input" && typ == "custom_tool_call":
			in, _ := v.(string)
			switch name {
			case "apply_patch":
				out[k] = s.patch(in)
			case "exec":
				out[k] = s.script(in)
			default:
				out[k] = "scrubbed"
			}
		case k == "changes":
			out[k] = s.changes(v)
		case k == "state" && parent == "payload":
			out[k] = map[string]any{"scrubbed": true} // world_state
		case k == "command":
			if arr, ok := v.([]any); ok && len(arr) > 0 {
				// ["/bin/bash", "-lc", "<command>"]: the last element is the
				// command, the same text the call's arguments carry.
				last, _ := arr[len(arr)-1].(string)
				out[k] = []any{"bash", "-lc", s.cmd(last)}
			} else {
				out[k] = s.value(k, v, false)
			}
		case k == "replacement_history" || k == "parsed_cmd" || k == "tools" || k == "text_elements":
			out[k] = []any{}
		default:
			out[k] = s.value(k, v, false)
		}
	}
	return out
}

// marshal encodes a scrubbed value; a value that cannot be encoded becomes an
// empty object rather than leaking anything.
func marshal(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// key scrubs an object key. An id used as a key is remapped. Inside data only
// Codex's own argument and result keys are kept; elsewhere a key that is not a
// plain identifier is renamed. Renamed keys are numbered within their object.
func (s *scrubber) key(k string, data bool, renamed *int) string {
	if uuidRe.MatchString(k) {
		return s.id("id", k)
	}
	if (data && dataKeys[k]) || (!data && identRe.MatchString(k)) {
		return k
	}
	*renamed++
	return fmt.Sprintf("key_%d", *renamed)
}

// toolOutput scrubs a tool output that is a string or a list of text parts.
func (s *scrubber) toolOutput(v any) any {
	switch x := v.(type) {
	case string:
		return s.outputText(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			part, ok := e.(map[string]any)
			if !ok {
				out[i] = s.value("output", e, true)
				continue
			}
			clean := s.object("output", part, true)
			if t, ok := part["text"].(string); ok {
				clean["text"] = s.outputText(t)
			}
			out[i] = clean
		}
		return out
	}
	return s.value("output", v, true)
}

// arguments scrubs a tool call's arguments as data, keeping the keys Codex's
// own tools use. A JSON string stays a JSON string.
func (s *scrubber) arguments(v any) any {
	in, ok := v.(string)
	if !ok {
		return s.value("arguments", v, true)
	}
	dec := json.NewDecoder(strings.NewReader(in))
	dec.UseNumber()
	var obj any
	if err := dec.Decode(&obj); err != nil {
		return "{}"
	}
	return marshal(s.value("arguments", obj, true))
}

// changes rewrites the path keys of a patch_apply_end or FileChange map (or the
// path fields of a list).
func (s *scrubber) changes(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return s.value("changes", v, false)
	}
	out := make(map[string]any, len(m))
	for p, c := range m {
		out[s.path(p)] = s.value("change", c, false)
	}
	return out
}

func (s *scrubber) file(in, outDir string) (string, error) {
	f, err := os.Open(in)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	var buf bytes.Buffer
	var threadID, first string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 256*1024*1024)
	for sc.Scan() {
		dec := json.NewDecoder(bytes.NewReader(sc.Bytes()))
		dec.UseNumber()
		var line map[string]any
		if err := dec.Decode(&line); err != nil {
			continue // a torn line is not carried over
		}
		if ts, ok := line["timestamp"].(string); ok && !s.shifted {
			s.timeOf(ts) // the first line fixes the shift for the whole group
		}
		if p, ok := line["payload"].(map[string]any); ok && line["type"] == "session_meta" {
			if cwd, ok := p["cwd"].(string); ok {
				s.cwd = strings.TrimRight(cwd, "/")
			}
		}
		clean := s.object("", line, false)
		if p, ok := clean["payload"].(map[string]any); ok && clean["type"] == "session_meta" && threadID == "" {
			threadID, _ = p["id"].(string)
		}
		if first == "" {
			first, _ = clean["timestamp"].(string)
		}
		b, err := json.Marshal(clean)
		if err != nil {
			return "", err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	if threadID == "" {
		return "", fmt.Errorf("%s: no session_meta line", in)
	}
	stamp := "2026-01-01T00-00-00"
	if t, err := time.Parse("2006-01-02T15:04:05.000Z", first); err == nil {
		stamp = t.Format("2006-01-02T15-04-05")
	}
	out := filepath.Join(outDir, "rollout-"+stamp+"-"+threadID+".jsonl")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}
	return out, os.WriteFile(out, buf.Bytes(), 0o644)
}

func main() {
	outRoot := flag.String("out", "", "directory to write fixture directories into")
	flag.Parse()
	if *outRoot == "" || flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: codexscrub -out DIR name=rollout.jsonl[,rollout2.jsonl] ...")
		os.Exit(2)
	}
	for _, arg := range flag.Args() {
		name, files, ok := strings.Cut(arg, "=")
		if !ok || name == "" || files == "" {
			fmt.Fprintf(os.Stderr, "codexscrub: %q is not name=file[,file]\n", arg)
			os.Exit(2)
		}
		s := newScrubber(name)
		var written []string
		for in := range strings.SplitSeq(files, ",") {
			out, err := s.file(in, filepath.Join(*outRoot, name))
			if err != nil {
				fmt.Fprintf(os.Stderr, "codexscrub: %v\n", err)
				os.Exit(1)
			}
			written = append(written, out)
		}
		sort.Strings(written)
		for _, w := range written {
			fmt.Println(w)
		}
	}
}
