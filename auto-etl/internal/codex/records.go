// Package codex reads one Codex rollout file into a stream of typed records.
//
// It is pure reading: it does not build Sessions or Messages (that mapping is
// the next layer, auto-cb5.3), so the mapping can be tested against records and
// other tools can reuse the reader. The format is described in
// docs/reference/codex-home-reference.md; the tolerance rules come from
// auto-etl/docs/codex-integration.md, "Compatibility requirement":
//
//   - a line that is not a JSON object (a torn line, even mid-file) is counted
//     and skipped, never failing the file;
//   - an unknown line type or payload type becomes an Unknown record carrying
//     its type name;
//   - unknown fields are ignored (and kept in Record.Payload);
//   - a missing trailing newline is fine; .jsonl.zst is read transparently.
//
// Both format generations (legacy and paginated) are read by the same code;
// the generation is reported per file in the Summary.
package codex

import (
	"encoding/json"
	"time"
)

// Kind is what a record is: one per rollout line type the reader types, plus
// Unknown.
type Kind string

// Record kinds. Each matches a rollout line type, except KindEvent (line type
// event_msg) and KindUnknown.
const (
	KindSessionMeta      Kind = "session_meta"
	KindTurnContext      Kind = "turn_context"
	KindResponseItem     Kind = "response_item"
	KindEvent            Kind = "event"
	KindTokenUsageRecord Kind = "token_usage_record" //nolint:gosec // a rollout line type, not a credential
	KindCompacted        Kind = "compacted"
	KindWorldState       Kind = "world_state"
	KindUnknown          Kind = "unknown"
)

// Line types as written in the rollout's "type" field.
const (
	lineSessionMeta      = "session_meta"
	lineTurnContext      = "turn_context"
	lineResponseItem     = "response_item"
	lineEventMsg         = "event_msg"
	lineTokenUsageRecord = "token_usage_record" //nolint:gosec // a rollout line type, not a credential
	lineCompacted        = "compacted"
	lineWorldState       = "world_state"
)

// Record is one rollout line. Exactly one of the typed pointers is set, the
// one matching Kind.
type Record struct {
	Kind Kind
	// Line is the 0-based line index in the file.
	Line int
	// Type is the line's "type" field, verbatim.
	Type string
	// Timestamp is the line's write time; zero when absent or unparseable.
	Timestamp time.Time
	// Ordinal is the line's position in paginated-history files; nil in
	// legacy files.
	Ordinal *int64
	// Payload is the line's "payload" object, verbatim, so nothing the typed
	// fields leave out is lost. The one exception: in a session_meta line,
	// the userinfo (user:token@) of every URL is removed, so a credential in
	// git.repository_url never leaves the reader.
	Payload json.RawMessage
	// Metadata is the line's optional "metadata" object, verbatim.
	Metadata json.RawMessage

	SessionMeta      *SessionMeta
	TurnContext      *TurnContext
	ResponseItem     *ResponseItem
	Event            *Event
	TokenUsageRecord *TokenUsageRecord
	Compacted        *Compacted
	WorldState       *WorldState
	Unknown          *Unknown
}

// TypeKey names the record for counting: the line type, joined with the
// payload type for response_item and event_msg lines (for example
// "response_item/function_call"), or "unknown".
func (r *Record) TypeKey() string {
	switch r.Kind {
	case KindResponseItem:
		return lineResponseItem + "/" + r.ResponseItem.Type
	case KindEvent:
		return lineEventMsg + "/" + r.Event.Type
	case KindUnknown:
		return string(KindUnknown)
	default:
		return r.Type
	}
}

// Unknown is a line whose type, or whose payload type, the reader does not
// know, or whose payload did not decode into its known shape.
type Unknown struct {
	// LineType is the line's "type".
	LineType string
	// PayloadType is the payload's "type", when it has one.
	PayloadType string
	// DecodeError is set when the type is known but the payload's shape is
	// not what the reader expects (for example a field of the wrong JSON
	// type). Empty for a genuinely unknown type.
	DecodeError string
}

// SessionMeta is the thread identity line, always line 1.
type SessionMeta struct {
	ID string `json:"id"`
	// SessionID is the root thread's id; empty in older files, where ID is
	// the root. Use RootID.
	SessionID     string `json:"session_id"`
	Timestamp     string `json:"timestamp"`
	Cwd           string `json:"cwd"`
	CLIVersion    string `json:"cli_version"`
	Originator    string `json:"originator"`
	ModelProvider string `json:"model_provider"`
	// HistoryMode is "legacy", "paginated" or empty (older legacy files).
	HistoryMode   string `json:"history_mode"`
	AgentNickname string `json:"agent_nickname"`
	AgentRole     string `json:"agent_role"`
	// Source is a string ("cli", "exec", "vscode") or a Subagent object,
	// verbatim. SourceName and SubagentSpawn read it.
	Source         json.RawMessage `json:"source"`
	ParentThreadID string          `json:"parent_thread_id"`
	ForkedFromID   string          `json:"forked_from_id"`
	// Git is the repository snapshot. Its RepositoryURL is normalized with
	// auto-shared/git.NormalizeRemoteURL, so a credential embedded in the
	// URL never leaves the reader.
	Git *GitInfo `json:"git"`

	// SourceName is Source when it is a plain string.
	SourceName string `json:"-"`
	// Spawn is Source's subagent.thread_spawn object, when present.
	Spawn *ThreadSpawn `json:"-"`
}

// GitInfo is session_meta's git object.
type GitInfo struct {
	CommitHash    string `json:"commit_hash"`
	Branch        string `json:"branch"`
	RepositoryURL string `json:"repository_url"`
}

// ThreadSpawn is how a Subagent thread names its parent.
type ThreadSpawn struct {
	ParentThreadID string `json:"parent_thread_id"`
	Depth          int    `json:"depth"`
	AgentNickname  string `json:"agent_nickname"`
	AgentRole      string `json:"agent_role"`
}

// RootID is the root thread's id: SessionID, falling back to ID.
func (m *SessionMeta) RootID() string {
	if m.SessionID != "" {
		return m.SessionID
	}
	return m.ID
}

// ParentID is the parent thread of a Subagent or fork:
// source.subagent.thread_spawn.parent_thread_id, else parent_thread_id, else
// forked_from_id. Empty for a root thread.
func (m *SessionMeta) ParentID() string {
	if m.Spawn != nil && m.Spawn.ParentThreadID != "" {
		return m.Spawn.ParentThreadID
	}
	if m.ParentThreadID != "" {
		return m.ParentThreadID
	}
	return m.ForkedFromID
}

// TurnContext is the per-turn settings line.
type TurnContext struct {
	TurnID string `json:"turn_id"`
	Cwd    string `json:"cwd"`
	Model  string `json:"model"`
	Effort string `json:"effort"`
	// ApprovalPolicy is a string or {granular: {...}}, verbatim.
	ApprovalPolicy json.RawMessage `json:"approval_policy"`
	SandboxPolicy  struct {
		Type string `json:"type"`
	} `json:"sandbox_policy"`
	CurrentDate string `json:"current_date"`
	Timezone    string `json:"timezone"`
}

// ItemKind classifies a response_item payload.
type ItemKind string

// Response item kinds. ItemOther covers documented item types the reader
// does not type further (tool_search_call, tool_search_output,
// additional_tools).
const (
	ItemMessage              ItemKind = "message"
	ItemReasoning            ItemKind = "reasoning"
	ItemFunctionCall         ItemKind = "function_call"
	ItemFunctionCallOutput   ItemKind = "function_call_output"
	ItemCustomToolCall       ItemKind = "custom_tool_call"
	ItemCustomToolCallOutput ItemKind = "custom_tool_call_output"
	ItemWebSearchCall        ItemKind = "web_search_call"
	ItemOther                ItemKind = "other"
)

var itemKinds = map[string]ItemKind{
	"message":                 ItemMessage,
	"reasoning":               ItemReasoning,
	"function_call":           ItemFunctionCall,
	"function_call_output":    ItemFunctionCallOutput,
	"custom_tool_call":        ItemCustomToolCall,
	"custom_tool_call_output": ItemCustomToolCallOutput,
	"web_search_call":         ItemWebSearchCall,
	"tool_search_call":        ItemOther,
	"tool_search_output":      ItemOther,
	"additional_tools":        ItemOther,
}

// ResponseItem is a response_item line: the conversation itself. Which
// fields are set depends on Kind.
type ResponseItem struct {
	Kind ItemKind `json:"-"`
	// Type is the payload's "type", verbatim.
	Type string `json:"type"`
	ID   string `json:"id"`

	// message
	Role    string        `json:"role"`
	Phase   string        `json:"phase"` // assistant: commentary or final_answer
	Content []ContentPart `json:"-"`

	// reasoning: only encrypted content is ever present.
	EncryptedContent string `json:"encrypted_content"`

	// function_call, custom_tool_call and their outputs, tool_search_*
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	// Arguments is function_call's arguments: a JSON object encoded as a
	// string. tool_search_call writes the object itself; it is kept as its
	// JSON text, so DecodeArguments reads both.
	Arguments string `json:"-"`
	// Input is custom_tool_call's input: raw text, not JSON (patch text for
	// apply_patch, a script for code-mode exec).
	Input  string `json:"input"`
	Status string `json:"status"`
	// Output is set for *_output items.
	Output *Output `json:"-"`

	// web_search_call: {type: search|open_page|find_in_page, ...}, verbatim.
	Action json.RawMessage `json:"action"`

	// TurnID is internal_chat_message_metadata_passthrough's turn_id, when
	// present.
	TurnID string `json:"-"`
	// ContentItemKinds is internal_chat_message_metadata_passthrough's
	// content_item_kinds, which newer files use to tag injected content.
	ContentItemKinds []string `json:"-"`
}

// ContentPart is one part of a message's content or of an array output.
type ContentPart struct {
	// Type is input_text, output_text, input_image, ... verbatim.
	Type string `json:"type"`
	Text string `json:"text"`
}

// Output is a tool output. Codex writes it as a string, an array of
// {type: input_text} parts, or (for some tools) a string holding JSON
// {"output": ..., "metadata": {"exit_code", "duration_seconds"}}.
type Output struct {
	// Raw is the output value, verbatim.
	Raw json.RawMessage
	// Text is the string output, or the array's text parts joined with "\n".
	Text string
	// Parts is set when the output was an array.
	Parts []ContentPart
	// Metadata is set when Text is the JSON {"output", "metadata"} form.
	Metadata *OutputMetadata
}

// OutputMetadata is the metadata of a JSON-form output.
type OutputMetadata struct {
	// Output is the inner "output" string.
	Output          string   `json:"output"`
	ExitCode        *int     `json:"exit_code"`
	DurationSeconds *float64 `json:"duration_seconds"`
}

// EventKind classifies an event_msg payload.
type EventKind string

// Event kinds. EventOther covers documented events the reader does not type
// further (agent_message, user_message, context_compacted,
// thread_settings_applied, error, ...).
const (
	EventTaskStarted    EventKind = "task_started"
	EventTaskComplete   EventKind = "task_complete"
	EventTurnAborted    EventKind = "turn_aborted"
	EventTokenCount     EventKind = "token_count"
	EventExecCommandEnd EventKind = "exec_command_end"
	EventPatchApplyEnd  EventKind = "patch_apply_end"
	EventItemCompleted  EventKind = "item_completed"
	EventMCPToolCallEnd EventKind = "mcp_tool_call_end"
	EventWebSearchEnd   EventKind = "web_search_end"
	EventOther          EventKind = "other"
)

// otherEvents are documented event types the reader knows but does not type
// further: they become EventOther, not Unknown.
var otherEvents = []string{
	"agent_message", "user_message", "agent_reasoning", "context_compacted",
	"thread_settings_applied", "error", "item_started", "exec_command_begin",
	"patch_apply_begin", "mcp_tool_call_begin", "web_search_begin",
}

var eventKinds = func() map[string]EventKind {
	m := map[string]EventKind{}
	for _, k := range []EventKind{
		EventTaskStarted, EventTaskComplete, EventTurnAborted, EventTokenCount,
		EventExecCommandEnd, EventPatchApplyEnd, EventItemCompleted,
		EventMCPToolCallEnd, EventWebSearchEnd,
	} {
		m[string(k)] = k
	}
	for _, t := range otherEvents {
		m[t] = EventOther
	}
	return m
}()

// Event is an event_msg line. Which fields are set depends on Kind.
type Event struct {
	Kind EventKind `json:"-"`
	// Type is the payload's "type", verbatim.
	Type   string `json:"type"`
	TurnID string `json:"turn_id"`

	// task_started
	ModelContextWindow int64  `json:"model_context_window"`
	StartedAt          *int64 `json:"started_at"`
	// task_complete
	LastAgentMessage   string `json:"last_agent_message"`
	DurationMs         *int64 `json:"duration_ms"`
	TimeToFirstTokenMs *int64 `json:"time_to_first_token_ms"`
	// turn_aborted
	Reason string `json:"reason"`

	// token_count: nil when the event's info is null.
	TokenInfo *TokenInfo `json:"info"`

	// exec_command_end, patch_apply_end, mcp_tool_call_end, web_search_end
	CallID string `json:"call_id"`
	// exec_command_end
	Exec *CommandResult `json:"-"`
	// patch_apply_end
	Success *bool                 `json:"success"`
	Changes map[string]FileChange `json:"changes"`
	// item_completed
	Item *Item `json:"item"`
	// mcp_tool_call_end
	Invocation json.RawMessage `json:"invocation"`
	Result     json.RawMessage `json:"result"`
	// web_search_end
	Query  string          `json:"query"`
	Action json.RawMessage `json:"action"`
}

// TokenInfo is token_count's info object.
type TokenInfo struct {
	// TotalTokenUsage is cumulative for the thread: take the last, never sum.
	TotalTokenUsage    *TokenUsage `json:"total_token_usage"`
	LastTokenUsage     *TokenUsage `json:"last_token_usage"`
	ModelContextWindow int64       `json:"model_context_window"`
}

// TokenUsage is Codex's TokenUsage.
type TokenUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

// CommandResult is a finished command: an exec_command_end event or a
// CommandExecution item.
type CommandResult struct {
	// Command is the argv (["bash", "-lc", "..."]); a plain string command
	// becomes a one-element slice.
	Command          []string  `json:"-"`
	Cwd              string    `json:"cwd"`
	ExitCode         *int      `json:"exit_code"`
	Duration         *Duration `json:"duration"`
	AggregatedOutput string    `json:"aggregated_output"`
	Stdout           string    `json:"stdout"`
	Stderr           string    `json:"stderr"`
	Status           string    `json:"status"`
}

// Duration is Codex's {secs, nanos}.
type Duration struct {
	Secs  int64 `json:"secs"`
	Nanos int64 `json:"nanos"`
}

// Std returns d as a time.Duration.
func (d Duration) Std() time.Duration {
	return time.Duration(d.Secs)*time.Second + time.Duration(d.Nanos)
}

// FileChange is one file in patch_apply_end or a FileChange item, keyed by
// its path in the enclosing map.
type FileChange struct {
	// Type is add, delete or update (applypatch.Kind values).
	Type        string `json:"type"`
	UnifiedDiff string `json:"unified_diff"`
	MovePath    string `json:"move_path"`
	Content     string `json:"content"`
}

// Item is item_completed's item (paginated files).
type Item struct {
	// Type is UserMessage, AgentMessage, Reasoning, CommandExecution,
	// FileChange, Extension, ... verbatim.
	Type  string `json:"type"`
	ID    string `json:"id"`
	Phase string `json:"phase"`
	// Content is the message items' content parts.
	Content []ContentPart `json:"content"`
	// Exec is set for CommandExecution items.
	Exec *CommandResult `json:"-"`
	// Changes is set for FileChange items.
	Changes map[string]FileChange `json:"changes"`
	Status  string                `json:"status"`
}

// Item types the reader reads further.
const (
	ItemTypeCommandExecution = "CommandExecution"
	ItemTypeFileChange       = "FileChange"
)

// TokenUsageRecord is a token_usage_record line (CLI 0.153+): usage for one
// model response.
type TokenUsageRecord struct {
	ThreadID         string      `json:"thread_id"`
	SessionID        string      `json:"session_id"`
	TurnID           string      `json:"turn_id"`
	RootTurnID       string      `json:"root_turn_id"`
	ResponseID       string      `json:"response_id"`
	Usage            *TokenUsage `json:"usage"`
	TurnTokenUsage   *TokenUsage `json:"turn_token_usage"`
	ThreadTokenUsage *TokenUsage `json:"thread_token_usage"`
}

// Compacted is a compaction marker. ReplacementHistory restates earlier
// history and must not become Messages; it is kept verbatim.
type Compacted struct {
	Message            string          `json:"message"`
	ReplacementHistory json.RawMessage `json:"replacement_history"`
}

// WorldState is a world_state line (CLI 0.143+).
type WorldState struct {
	Full  bool            `json:"full"`
	State json.RawMessage `json:"state"`
}
