package codex

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	sharedgit "github.com/mistakenot/auto-shared/git"

	"github.com/mistakenot/auto-etl/internal/jsonl"
)

// Generation is a rollout format generation.
type Generation string

// Format generations; see the reference's "Format generations". A
// history_mode the reader does not know is reported verbatim.
const (
	GenerationLegacy    Generation = "legacy"
	GenerationPaginated Generation = "paginated"
)

// Summary describes one rollout file after reading it.
type Summary struct {
	// ThreadID is the first session_meta's id; empty if there is none.
	ThreadID string `json:"thread_id"`
	// CLIVersion is the first session_meta's cli_version, for information
	// only: the generation is never derived from it.
	CLIVersion string `json:"cli_version"`
	// HistoryMode is the first session_meta's history_mode, verbatim.
	HistoryMode string `json:"history_mode"`
	// Generation is history_mode when set; otherwise paginated if any
	// paginated-only line is present (an ordinal, an item_completed event),
	// else legacy.
	Generation Generation `json:"generation"`

	// LinesRead counts every line, blank ones included.
	LinesRead int `json:"lines_read"`
	// LinesBlank counts empty or whitespace-only lines, which are not records.
	LinesBlank int `json:"lines_blank"`
	// LinesSkipped counts lines that are not a JSON object (a torn line, for
	// example). They produce no record.
	LinesSkipped int `json:"lines_skipped"`
	// DecodeErrors counts lines of a known type whose payload did not have
	// the expected shape; each became an Unknown record with DecodeError set.
	DecodeErrors int `json:"decode_errors"`
	// Records counts records by Record.TypeKey.
	Records map[string]int `json:"records"`

	FirstTimestamp time.Time `json:"first_timestamp"`
	LastTimestamp  time.Time `json:"last_timestamp"`
}

// Reader reads one rollout file record by record.
type Reader struct {
	lines     *jsonl.Reader
	closer    io.Closer
	summary   Summary
	paginated bool // a paginated-only line was seen
	metaSeen  bool
}

// Open opens a rollout file, decompressing it when its name ends in .zst.
// Close the Reader when done.
func Open(path string) (*Reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if !strings.HasSuffix(path, ".zst") {
		r := NewReader(f)
		r.closer = f
		return r, nil
	}
	zr, err := zstd.NewReader(f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("open %s: zstd: %w", path, err)
	}
	r := NewReader(zr)
	r.closer = closerFunc(func() error {
		zr.Close()
		return f.Close()
	})
	return r, nil
}

type closerFunc func() error

func (c closerFunc) Close() error { return c() }

// NewReader reads rollout lines from r, which must be uncompressed.
func NewReader(r io.Reader) *Reader {
	return &Reader{lines: jsonl.NewReader(r), summary: Summary{Records: map[string]int{}}}
}

// Close releases the file Open opened. It is a no-op for NewReader.
func (r *Reader) Close() error {
	if r.closer == nil {
		return nil
	}
	return r.closer.Close()
}

// Next returns the next record, skipping (and counting) blank and
// unparseable lines. It returns io.EOF at the end of the file, and any other
// error only when the file itself cannot be read.
func (r *Reader) Next() (Record, error) {
	for {
		line, index, err := r.lines.Next()
		if err != nil {
			return Record{}, err
		}
		r.summary.LinesRead++
		if len(bytes.TrimSpace(line)) == 0 {
			r.summary.LinesBlank++
			continue
		}
		rec, err := DecodeLine(line, index)
		if err != nil {
			r.summary.LinesSkipped++
			continue
		}
		r.observe(&rec)
		return rec, nil
	}
}

// observe folds one record into the summary.
func (r *Reader) observe(rec *Record) {
	s := &r.summary
	s.Records[rec.TypeKey()]++
	if rec.Kind == KindUnknown && rec.Unknown.DecodeError != "" {
		s.DecodeErrors++
	}
	if !rec.Timestamp.IsZero() {
		if s.FirstTimestamp.IsZero() || rec.Timestamp.Before(s.FirstTimestamp) {
			s.FirstTimestamp = rec.Timestamp
		}
		if rec.Timestamp.After(s.LastTimestamp) {
			s.LastTimestamp = rec.Timestamp
		}
	}
	if rec.Ordinal != nil || (rec.Kind == KindEvent && rec.Event.Kind == EventItemCompleted) {
		r.paginated = true
	}
	if rec.Kind == KindSessionMeta && !r.metaSeen {
		r.metaSeen = true
		s.ThreadID = rec.SessionMeta.ID
		s.CLIVersion = rec.SessionMeta.CLIVersion
		s.HistoryMode = rec.SessionMeta.HistoryMode
	}
}

// Summary returns the file summary so far; after io.EOF it covers the whole
// file. Generation is decided from everything read up to now.
func (r *Reader) Summary() Summary {
	s := r.summary
	s.Records = make(map[string]int, len(r.summary.Records))
	maps.Copy(s.Records, r.summary.Records)
	switch {
	case s.HistoryMode != "":
		s.Generation = Generation(s.HistoryMode)
	case r.paginated:
		s.Generation = GenerationPaginated
	default:
		s.Generation = GenerationLegacy
	}
	return s
}

// ReadFile reads a whole rollout file. The error is set only when the file
// cannot be opened or read; bad lines are counted in the Summary instead.
func ReadFile(path string) ([]Record, Summary, error) {
	r, err := Open(path)
	if err != nil {
		return nil, Summary{}, err
	}
	defer func() { _ = r.Close() }()
	var recs []Record
	for {
		rec, err := r.Next()
		if errors.Is(err, io.EOF) {
			return recs, r.Summary(), nil
		}
		if err != nil {
			return recs, r.Summary(), fmt.Errorf("read %s: %w", path, err)
		}
		recs = append(recs, rec)
	}
}

// --- line decoding ---

// errNotObject marks a line that is not a JSON object.
var errNotObject = errors.New("line is not a JSON object")

type envelope struct {
	Timestamp json.RawMessage `json:"timestamp"`
	Type      json.RawMessage `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	Ordinal   json.RawMessage `json:"ordinal"`
	Metadata  json.RawMessage `json:"metadata"`
}

// DecodeLine decodes one rollout line. It fails only when the line is not a
// JSON object; any object becomes a record, Unknown when its type is not
// known or its payload does not have the expected shape. index is the
// 0-based line index stored in Record.Line. It never panics.
func DecodeLine(line []byte, index int) (Record, error) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return Record{}, errNotObject
	}
	var env envelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return Record{}, fmt.Errorf("%w: %w", errNotObject, err)
	}
	rec := Record{
		Line:      index,
		Timestamp: parseTime(env.Timestamp),
		Ordinal:   parseOrdinal(env.Ordinal),
		Payload:   env.Payload,
		Metadata:  env.Metadata,
	}
	if !isJSONString(env.Type) {
		rec.unknown("", "line type is not a string")
		return rec, nil
	}
	_ = json.Unmarshal(env.Type, &rec.Type)
	if err := rec.decodePayload(); err != nil {
		rec.unknown(payloadType(env.Payload), err.Error())
	}
	return rec, nil
}

// unknown turns rec into an Unknown record.
func (rec *Record) unknown(payloadType, decodeErr string) {
	*rec = Record{
		Kind: KindUnknown, Line: rec.Line, Type: rec.Type, Timestamp: rec.Timestamp,
		Ordinal: rec.Ordinal, Payload: rec.Payload, Metadata: rec.Metadata,
		Unknown: &Unknown{LineType: rec.Type, PayloadType: payloadType, DecodeError: decodeErr},
	}
}

// decodePayload fills the typed field for rec.Type. An unknown line or
// payload type yields an Unknown record and no error; an error means the
// type is known but the payload's shape is not.
func (rec *Record) decodePayload() error {
	payload := rec.Payload
	if len(bytes.TrimSpace(payload)) == 0 {
		payload = json.RawMessage("null")
	}
	switch rec.Type {
	case lineSessionMeta:
		// Redact first, so an Unknown record from a failed decode keeps no credential.
		rec.Payload = redactCredentials(rec.Payload)
		m, err := decodeSessionMeta(payload)
		if err != nil {
			return err
		}
		rec.Kind, rec.SessionMeta = KindSessionMeta, m
	case lineTurnContext:
		var tc TurnContext
		if err := json.Unmarshal(payload, &tc); err != nil {
			return err
		}
		rec.Kind, rec.TurnContext = KindTurnContext, &tc
	case lineResponseItem:
		pt := payloadType(payload)
		kind, ok := itemKinds[pt]
		if !ok {
			rec.unknown(pt, "")
			return nil
		}
		it, err := decodeResponseItem(payload, kind)
		if err != nil {
			return err
		}
		rec.Kind, rec.ResponseItem = KindResponseItem, it
	case lineEventMsg:
		pt := payloadType(payload)
		kind, ok := eventKinds[pt]
		if !ok {
			rec.unknown(pt, "")
			return nil
		}
		ev, err := decodeEvent(payload, kind)
		if err != nil {
			return err
		}
		rec.Kind, rec.Event = KindEvent, ev
	case lineTokenUsageRecord:
		var t TokenUsageRecord
		if err := json.Unmarshal(payload, &t); err != nil {
			return err
		}
		rec.Kind, rec.TokenUsageRecord = KindTokenUsageRecord, &t
	case lineCompacted:
		var c Compacted
		if err := json.Unmarshal(payload, &c); err != nil {
			return err
		}
		rec.Kind, rec.Compacted = KindCompacted, &c
	case lineWorldState:
		var w WorldState
		if err := json.Unmarshal(payload, &w); err != nil {
			return err
		}
		rec.Kind, rec.WorldState = KindWorldState, &w
	default:
		rec.unknown(payloadType(payload), "")
	}
	return nil
}

func decodeSessionMeta(payload json.RawMessage) (*SessionMeta, error) {
	var m SessionMeta
	if err := json.Unmarshal(payload, &m); err != nil {
		return nil, err
	}
	src := bytes.TrimSpace(m.Source)
	switch {
	case len(src) > 0 && src[0] == '"':
		_ = json.Unmarshal(src, &m.SourceName)
	case len(src) > 0 && src[0] == '{':
		var s struct {
			Subagent struct {
				ThreadSpawn *ThreadSpawn `json:"thread_spawn"`
			} `json:"subagent"`
		}
		if json.Unmarshal(src, &s) == nil {
			m.Spawn = s.Subagent.ThreadSpawn
		}
	}
	if m.Git != nil {
		m.Git.RepositoryURL = sharedgit.NormalizeRemoteURL(m.Git.RepositoryURL)
	}
	return &m, nil
}

// urlUserinfo matches the user[:password]@ part of a URL.
var urlUserinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/\s"@\\]+@`)

// redactCredentials removes credentials from session_meta's verbatim
// payload: the userinfo of every URL in it, which covers git.repository_url
// however its keys are cased or repeated. A URL without userinfo is left
// byte-for-byte as written.
func redactCredentials(payload json.RawMessage) json.RawMessage {
	if !urlUserinfo.Match(payload) {
		return payload
	}
	return urlUserinfo.ReplaceAll(payload, []byte("$1"))
}

func decodeResponseItem(payload json.RawMessage, kind ItemKind) (*ResponseItem, error) {
	var it ResponseItem
	if err := json.Unmarshal(payload, &it); err != nil {
		if kind != ItemOther {
			return nil, err
		}
		// A documented item the reader does not type further: keep what
		// joins it (type, call_id) and leave the rest in Payload.
		var minimal struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		}
		_ = json.Unmarshal(payload, &minimal)
		it = ResponseItem{Type: minimal.Type, CallID: minimal.CallID}
	}
	it.Kind = kind
	var aux struct {
		Arguments   json.RawMessage `json:"arguments"`
		Content     json.RawMessage `json:"content"`
		Output      json.RawMessage `json:"output"`
		Passthrough struct {
			TurnID           string          `json:"turn_id"`
			ContentItemKinds json.RawMessage `json:"content_item_kinds"`
		} `json:"internal_chat_message_metadata_passthrough"`
	}
	if err := json.Unmarshal(payload, &aux); err != nil && kind != ItemOther {
		return nil, err
	}
	if args := bytes.TrimSpace(aux.Arguments); len(args) > 0 && !bytes.Equal(args, []byte("null")) {
		if args[0] == '"' {
			_ = json.Unmarshal(args, &it.Arguments)
		} else {
			it.Arguments = string(args)
		}
	}
	it.TurnID = aux.Passthrough.TurnID
	_ = json.Unmarshal(aux.Passthrough.ContentItemKinds, &it.ContentItemKinds)
	if kind == ItemMessage {
		parts, err := decodeParts(aux.Content)
		if err != nil {
			return nil, fmt.Errorf("message content: %w", err)
		}
		it.Content = parts
	}
	if len(aux.Output) > 0 {
		it.Output = decodeOutput(aux.Output)
	}
	return &it, nil
}

// decodeParts reads a content array; a bare string becomes one text part.
func decodeParts(raw json.RawMessage) ([]ContentPart, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return []ContentPart{{Type: "text", Text: s}}, nil
	}
	var parts []ContentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, err
	}
	return parts, nil
}

// decodeOutput reads a tool output in any of its forms. It never fails: an
// output of an unexpected shape keeps only Raw.
func decodeOutput(raw json.RawMessage) *Output {
	out := &Output{Raw: raw}
	trimmed := bytes.TrimSpace(raw)
	switch {
	case len(trimmed) == 0:
	case trimmed[0] == '"':
		_ = json.Unmarshal(trimmed, &out.Text)
		out.Metadata = decodeOutputMetadata(out.Text)
	case trimmed[0] == '[':
		if json.Unmarshal(trimmed, &out.Parts) == nil {
			texts := make([]string, 0, len(out.Parts))
			for _, p := range out.Parts {
				texts = append(texts, p.Text)
			}
			out.Text = strings.Join(texts, "\n")
		}
	}
	return out
}

// decodeOutputMetadata reads the {"output": ..., "metadata": {...}} form.
func decodeOutputMetadata(text string) *OutputMetadata {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, "{") || !strings.Contains(t, `"metadata"`) {
		return nil
	}
	var v struct {
		Output   *string         `json:"output"`
		Metadata *OutputMetadata `json:"metadata"`
	}
	if json.Unmarshal([]byte(t), &v) != nil || v.Output == nil || v.Metadata == nil {
		return nil
	}
	v.Metadata.Output = *v.Output
	return v.Metadata
}

func decodeEvent(payload json.RawMessage, kind EventKind) (*Event, error) {
	var ev Event
	if err := json.Unmarshal(payload, &ev); err != nil {
		return nil, err
	}
	ev.Kind = kind
	switch kind {
	case EventExecCommandEnd:
		res, err := decodeCommandResult(payload)
		if err != nil {
			return nil, err
		}
		ev.Exec = res
	case EventItemCompleted:
		if ev.Item != nil && ev.Item.Type == ItemTypeCommandExecution {
			var aux struct {
				Item json.RawMessage `json:"item"`
			}
			if err := json.Unmarshal(payload, &aux); err != nil {
				return nil, err
			}
			res, err := decodeCommandResult(aux.Item)
			if err != nil {
				return nil, err
			}
			ev.Item.Exec = res
		}
	}
	return &ev, nil
}

func decodeCommandResult(raw json.RawMessage) (*CommandResult, error) {
	var res CommandResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, err
	}
	var aux struct {
		Command json.RawMessage `json:"command"`
	}
	if err := json.Unmarshal(raw, &aux); err != nil {
		return nil, err
	}
	cmd := bytes.TrimSpace(aux.Command)
	switch {
	case len(cmd) == 0:
	case cmd[0] == '"':
		var s string
		if err := json.Unmarshal(cmd, &s); err != nil {
			return nil, err
		}
		res.Command = []string{s}
	default:
		if err := json.Unmarshal(cmd, &res.Command); err != nil {
			return nil, fmt.Errorf("command: %w", err)
		}
	}
	return &res, nil
}

// payloadType returns the payload's "type" when it is a string.
func payloadType(payload json.RawMessage) string {
	var p struct {
		Type json.RawMessage `json:"type"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return ""
	}
	var s string
	if json.Unmarshal(p.Type, &s) != nil {
		return ""
	}
	return s
}

// isJSONString reports whether raw is a JSON string.
func isJSONString(raw json.RawMessage) bool {
	var s string
	return json.Unmarshal(raw, &s) == nil && len(bytes.TrimSpace(raw)) > 0 && bytes.TrimSpace(raw)[0] == '"'
}

func parseTime(raw json.RawMessage) time.Time {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func parseOrdinal(raw json.RawMessage) *int64 {
	var n int64
	if len(raw) == 0 || json.Unmarshal(raw, &n) != nil {
		return nil
	}
	return &n
}
