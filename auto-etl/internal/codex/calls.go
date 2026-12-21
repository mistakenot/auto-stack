package codex

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/mistakenot/auto-shared/applypatch"
)

// Tool names the helpers below read further.
const (
	ToolExecCommand = "exec_command"
	ToolApplyPatch  = "apply_patch"
	ToolCodeMode    = "exec" // code-mode: the input is a JavaScript script
)

// Call is one tool call joined to its output and result events by call_id.
type Call struct {
	CallID string
	// Call is the function_call, custom_tool_call or tool_search_call
	// record. Nil when only an output or event carried this call_id (for
	// example web_search_end, whose web_search_call has no call_id).
	Call *Record
	// Output is the matching *_output record; nil if none was written (the
	// file may end mid-call).
	Output *Record
	// Events are exec_command_end, patch_apply_end, mcp_tool_call_end and
	// web_search_end events with this call_id, in file order.
	Events []*Record
}

// JoinCalls joins every call in recs to its output and events by call_id.
// Calls are returned in order of their first record. Records without a
// call_id are ignored.
func JoinCalls(recs []Record) []*Call {
	byID := map[string]*Call{}
	var calls []*Call
	get := func(id string) *Call {
		c, ok := byID[id]
		if !ok {
			c = &Call{CallID: id}
			byID[id] = c
			calls = append(calls, c)
		}
		return c
	}
	for i := range recs {
		r := &recs[i]
		switch {
		case r.Kind == KindResponseItem && r.ResponseItem.CallID != "":
			c := get(r.ResponseItem.CallID)
			if isOutputItem(r.ResponseItem.Type) {
				if c.Output == nil {
					c.Output = r
				}
			} else if c.Call == nil {
				c.Call = r
			}
		case r.Kind == KindEvent && r.Event.CallID != "":
			c := get(r.Event.CallID)
			c.Events = append(c.Events, r)
		}
	}
	return calls
}

func isOutputItem(payloadType string) bool {
	return strings.HasSuffix(payloadType, "_output")
}

// DecodeArguments decodes function_call arguments, a JSON object encoded as
// a string, into v.
func (it *ResponseItem) DecodeArguments(v any) error {
	if strings.TrimSpace(it.Arguments) == "" {
		return fmt.Errorf("%s call %s has no arguments", it.Name, it.CallID)
	}
	return json.Unmarshal([]byte(it.Arguments), v)
}

// ArgumentsObject decodes function_call arguments into their top-level keys.
func (it *ResponseItem) ArgumentsObject() (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := it.DecodeArguments(&m); err != nil {
		return nil, err
	}
	return m, nil
}

// ExecCommandArgs are exec_command's arguments.
type ExecCommandArgs struct {
	Cmd     string `json:"cmd"`
	Workdir string `json:"workdir"`
}

// PatchChanges returns the files an edit call touches, in patch order: an
// apply_patch custom_tool_call's patch text, or every apply_patch inside a
// code-mode exec script. Nil for any other call.
func (it *ResponseItem) PatchChanges() []applypatch.Change {
	if it.Kind != ItemCustomToolCall {
		return nil
	}
	switch it.Name {
	case ToolApplyPatch:
		return applypatch.Parse(it.Input)
	case ToolCodeMode:
		var out []applypatch.Change
		for _, p := range applypatch.ScriptPatches(it.Input) {
			out = append(out, p.Changes...)
		}
		return out
	}
	return nil
}

// Changes returns a patch_apply_end or FileChange map as applypatch
// changes, sorted by path so the result is deterministic.
func Changes(m map[string]FileChange) []applypatch.Change {
	out := make([]applypatch.Change, 0, len(m))
	for path, fc := range m {
		out = append(out, applypatch.Change{Kind: applypatch.Kind(fc.Type), Path: path, MovePath: fc.MovePath})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// --- exec output headers ---

// ExecOutput is a tool output split into its header and body. Three header
// shapes are read:
//
//	exec_command:  [Command: ...] Chunk ID: ... / Wall time: N seconds /
//	               Process exited with code N | Process running with session ID N /
//	               Original token count: N / Output:
//	apply_patch:   Exit code: N / Wall time: N seconds / Output:
//	code-mode exec: Script completed | Script failed / Wall time N seconds / Output:
type ExecOutput struct {
	// HasHeader is false when text does not start with a known header; Body
	// is then the whole text.
	HasHeader          bool
	Command            string
	ChunkID            string
	WallTimeSeconds    *float64
	ExitCode           *int
	RunningSessionID   *int64
	OriginalTokenCount *int64
	// ScriptStatus is "completed" or "failed" for a code-mode exec output.
	ScriptStatus string
	// Body is the text after the "Output:" line.
	Body string
}

// ParseExecOutput splits a tool output's header from its body. It never
// fails: text with no recognisable header is returned as the body.
func ParseExecOutput(text string) ExecOutput {
	var out ExecOutput
	rest := text
	inCommand := false
	others := 0 // header lines other than Command
	for rest != "" {
		line, next, _ := strings.Cut(rest, "\n")
		line = strings.TrimSuffix(line, "\r")
		switch {
		case line == "Output:" && others > 0:
			out.HasHeader = true
			out.Body = next
			return out
		case out.readHeaderLine(line):
			inCommand = strings.HasPrefix(line, "Command: ")
			if !inCommand {
				others++
			}
		case inCommand:
			out.Command += "\n" + line // a multi-line command
		case others > 0:
			// A header with no Output: line, then text: keep it as the body.
			out.HasHeader = true
			out.Body = rest
			return out
		default:
			return ExecOutput{Body: text}
		}
		rest = next
	}
	if others == 0 {
		return ExecOutput{Body: text}
	}
	out.HasHeader = true
	return out
}

// readHeaderLine reads one header line into out, reporting whether it was one.
func (out *ExecOutput) readHeaderLine(line string) bool {
	switch {
	case strings.HasPrefix(line, "Command: "):
		out.Command = strings.TrimPrefix(line, "Command: ")
	case strings.HasPrefix(line, "Chunk ID: "):
		out.ChunkID = strings.TrimPrefix(line, "Chunk ID: ")
	case strings.HasPrefix(line, "Wall time"):
		// "Wall time: 0.1 seconds" or, in code mode, "Wall time 0.3 seconds"
		v := strings.TrimPrefix(strings.TrimPrefix(line, "Wall time"), ":")
		v = strings.TrimSuffix(strings.TrimSpace(v), " seconds")
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return false
		}
		out.WallTimeSeconds = &f
	case strings.HasPrefix(line, "Process exited with code "):
		n, err := strconv.Atoi(strings.TrimPrefix(line, "Process exited with code "))
		if err != nil {
			return false
		}
		out.ExitCode = &n
	case strings.HasPrefix(line, "Exit code: "):
		n, err := strconv.Atoi(strings.TrimPrefix(line, "Exit code: "))
		if err != nil {
			return false
		}
		out.ExitCode = &n
	case strings.HasPrefix(line, "Process running with session ID "):
		n, err := strconv.ParseInt(strings.TrimPrefix(line, "Process running with session ID "), 10, 64)
		if err != nil {
			return false
		}
		out.RunningSessionID = &n
	case strings.HasPrefix(line, "Original token count: "):
		n, err := strconv.ParseInt(strings.TrimPrefix(line, "Original token count: "), 10, 64)
		if err != nil {
			return false
		}
		out.OriginalTokenCount = &n
	case line == "Script completed":
		out.ScriptStatus = "completed"
	case line == "Script failed":
		out.ScriptStatus = "failed"
	default:
		return false
	}
	return true
}

// --- exit codes ---

// ExitCodeSource names where an exit code was read, most preferred first.
type ExitCodeSource string

// The four exit-code sources, in order of preference (parser rule 9 of the
// reference).
const (
	ExitFromExecCommandEnd ExitCodeSource = "exec_command_end"
	ExitFromCommandItem    ExitCodeSource = "item_completed"
	ExitFromOutputMetadata ExitCodeSource = "output_metadata"
	ExitFromOutputHeader   ExitCodeSource = "output_header"
)

// ExitCode is one exit code and where it came from.
type ExitCode struct {
	Code   int
	Source ExitCodeSource
}

// ExitCodes returns every exit code recorded for a call, most preferred
// first: exec_command_end events, the output's JSON metadata, then the
// output's header line.
//
// The second source, an item_completed CommandExecution, does not carry a
// call_id (its id is "exec-..."): it records a command run inside a code-mode
// script and joins to its turn, not to a call. Read it with ItemExitCode.
func (c *Call) ExitCodes() []ExitCode {
	var out []ExitCode
	for _, e := range c.Events {
		if e.Event.Kind == EventExecCommandEnd && e.Event.Exec != nil && e.Event.Exec.ExitCode != nil {
			out = append(out, ExitCode{*e.Event.Exec.ExitCode, ExitFromExecCommandEnd})
		}
	}
	if c.Output == nil || c.Output.ResponseItem.Output == nil {
		return out
	}
	o := c.Output.ResponseItem.Output
	if o.Metadata != nil && o.Metadata.ExitCode != nil {
		out = append(out, ExitCode{*o.Metadata.ExitCode, ExitFromOutputMetadata})
	}
	if h := ParseExecOutput(o.Text); h.ExitCode != nil {
		out = append(out, ExitCode{*h.ExitCode, ExitFromOutputHeader})
	}
	return out
}

// ExitCode returns the most preferred exit code for a call.
func (c *Call) ExitCode() (ExitCode, bool) {
	codes := c.ExitCodes()
	if len(codes) == 0 {
		return ExitCode{}, false
	}
	return codes[0], true
}

// ItemExitCode returns the exit code of an item_completed CommandExecution
// event.
func ItemExitCode(ev *Event) (ExitCode, bool) {
	if ev == nil || ev.Item == nil || ev.Item.Exec == nil || ev.Item.Exec.ExitCode == nil {
		return ExitCode{}, false
	}
	return ExitCode{*ev.Item.Exec.ExitCode, ExitFromCommandItem}, true
}
