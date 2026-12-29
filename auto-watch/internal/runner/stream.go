package runner

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// StreamFile is the file in a claude run's RunDir that holds claude's stdout as
// `--output-format stream-json`: one JSON message a line, written as the run
// goes. Its system/init message says what claude started with, so a run that
// hung or was killed has that on record too.
//
// claude writes the file itself, with no filter in between: nothing that reads
// it can block the run, end it or change its exit code.
const StreamFile = "claude-stream.jsonl"

// Startup is what claude reported it started with. It is a fixed set of facts,
// never the init message itself, so nothing else claude puts there is shown.
type Startup struct {
	ClaudeVersion string `json:"claude_version"`
	Cwd           string `json:"cwd"`
	// MCPServers is null when claude did not report any list. A server that
	// was still connecting when claude started is "pending".
	MCPServers []MCPServer `json:"mcp_servers"`
	// Skills is the number of skills; null when claude did not report them.
	Skills *int `json:"skills"`
}

// MCPServer is the name of an MCP server and its connection status in claude's
// own words, such as connected, failed, pending or needs-auth.
type MCPServer struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// ReadStartup returns what the claude run in runDir started with, or nil when
// that is not on record: not a claude run, one from before it was recorded, or
// one that ended (or has not come) before claude reported it.
func ReadStartup(runDir string) (*Startup, error) {
	var startup *Startup
	err := eachStreamLine(runDir, func(line []byte) bool {
		if !bytes.Contains(line, []byte(`"init"`)) {
			return true
		}
		var msg struct {
			Type       string            `json:"type"`
			Subtype    string            `json:"subtype"`
			Version    string            `json:"claude_code_version"`
			Cwd        string            `json:"cwd"`
			MCPServers []MCPServer       `json:"mcp_servers"`
			Skills     []json.RawMessage `json:"skills"`
		}
		if json.Unmarshal(line, &msg) != nil || msg.Type != "system" || msg.Subtype != "init" {
			return true
		}
		startup = &Startup{ClaudeVersion: msg.Version, Cwd: msg.Cwd, MCPServers: msg.MCPServers}
		if msg.Skills != nil {
			n := len(msg.Skills)
			startup.Skills = &n
		}
		return false
	})
	return startup, err
}

// ReadAnswer returns what `claude -p` would have printed as text for the run in
// runDir: its final answer, after any lines that were not JSON. It is empty for
// a run that ended before its answer.
func ReadAnswer(runDir string) (string, error) {
	var plain []string
	answer := ""
	err := eachStreamLine(runDir, func(line []byte) bool {
		if line[0] != '{' {
			plain = append(plain, string(line))
			return true
		}
		if !bytes.Contains(line, []byte(`"result"`)) {
			return true
		}
		var msg struct {
			Type    string   `json:"type"`
			Subtype string   `json:"subtype"`
			IsError bool     `json:"is_error"`
			Result  string   `json:"result"`
			Errors  []string `json:"errors"`
		}
		if json.Unmarshal(line, &msg) != nil || msg.Type != "result" {
			return true
		}
		answer = msg.Result
		if answer == "" && msg.IsError {
			answer = "claude ended with " + msg.Subtype
			if len(msg.Errors) > 0 {
				answer += ": " + strings.Join(msg.Errors, "; ")
			}
		}
		return true
	})
	if answer != "" {
		plain = append(plain, answer)
	}
	return strings.Join(plain, "\n"), err
}

// AppendAnswer adds the run's final answer to its output log, which otherwise
// holds only claude's stderr. It does nothing for a run with no stream file or
// no answer, or when the log already ends with the answer.
func AppendAnswer(runDir, outputPath string) error {
	answer, err := ReadAnswer(runDir)
	if err != nil || answer == "" {
		return err
	}
	text := []byte(strings.TrimRight(answer, "\n") + "\n")
	f, err := os.OpenFile(outputPath, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o644) //nolint:gosec // a daemon-owned run file, created like launch.sh creates it
	if err != nil {
		return fmt.Errorf("open output log: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat output log: %w", err)
	}
	// The end of the log: enough to see the answer, and whether a line is open.
	tail := make([]byte, min(info.Size(), int64(len(text))))
	if _, err := f.ReadAt(tail, info.Size()-int64(len(tail))); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read output log: %w", err)
	}
	if bytes.Equal(tail, text) {
		return nil
	}
	if len(tail) > 0 && tail[len(tail)-1] != '\n' {
		text = append([]byte("\n"), text...)
	}
	if _, err := f.Write(text); err != nil {
		return fmt.Errorf("write output log: %w", err)
	}
	return nil
}

// eachStreamLine calls fn with each non-empty line of the run's stream file
// until fn returns false. A missing file has no lines. Lines have no length
// limit: one message can carry a whole file.
func eachStreamLine(runDir string, fn func(line []byte) bool) error {
	if strings.TrimSpace(runDir) == "" {
		return nil
	}
	f, err := os.Open(filepath.Join(runDir, StreamFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open claude stream: %w", err)
	}
	defer func() { _ = f.Close() }()
	reader := bufio.NewReader(f)
	for {
		line, err := reader.ReadBytes('\n')
		if line = bytes.TrimSpace(line); len(line) > 0 && !fn(line) {
			return nil
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read claude stream: %w", err)
		}
	}
}
