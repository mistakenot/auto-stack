// Package stubclaude installs a stub `claude` executable for tests: it costs
// nothing, makes no network or model calls, and misbehaves on demand.
//
// The stub itself is the POSIX script in this directory (file `claude`), so
// the Docker harness can copy the same file onto PATH without Go.
package stubclaude

import (
	_ "embed"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

//go:embed claude
var script []byte

// Modes the stub understands. Some take an argument after a colon, for example
// "fail:3" or "slow:2"; see the header of the `claude` script.
const (
	ModeSucceed         = "succeed"
	ModeFail            = "fail"
	ModeHang            = "hang"
	ModeWrite           = "write" // write:<path>
	ModeEmptySuccess    = "empty-success"
	ModeDieSilently     = "die-silently"
	ModePartialExitFile = "partial-exit-file"
	ModeSlow            = "slow"
)

// OutputFile is the file the stub writes in its working directory when it
// succeeds.
const OutputFile = "stub-claude-output.txt"

const (
	modeFile = "stub-claude-mode"
	callsDir = "stub-claude-calls"
)

// Stub is an installed stub `claude`.
type Stub struct {
	// Dir is the directory holding the executable; put it first on PATH.
	Dir string
}

// Call is one recorded invocation of the stub.
type Call struct {
	Argv   []string
	Cwd    string
	Prompt string
	Mode   string
}

// Install writes the stub as `claude` into binDir, which the caller must have
// placed first on PATH. With no mode set the stub succeeds.
func Install(t testing.TB, binDir string) *Stub {
	t.Helper()
	if err := os.WriteFile(filepath.Join(binDir, "claude"), script, 0o755); err != nil {
		t.Fatalf("install stub claude: %v", err)
	}
	return &Stub{Dir: binDir}
}

// SetMode selects the behaviour of every later call, through the mode file
// beside the executable. That file works where an environment variable does
// not: a tmux session takes its environment from the tmux server, not the test.
func (s *Stub) SetMode(t testing.TB, mode string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.Dir, modeFile), []byte(mode+"\n"), 0o644); err != nil {
		t.Fatalf("set stub claude mode: %v", err)
	}
}

// Calls returns the recorded invocations, oldest first.
func (s *Stub) Calls(t testing.TB) []Call {
	t.Helper()
	root := filepath.Join(s.Dir, callsDir)
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read stub claude calls: %v", err)
	}
	var ids []int
	for _, entry := range entries {
		if id, err := strconv.Atoi(entry.Name()); err == nil {
			ids = append(ids, id)
		}
	}
	sort.Ints(ids)
	calls := make([]Call, 0, len(ids))
	for _, id := range ids {
		dir := filepath.Join(root, strconv.Itoa(id))
		// The stub writes prompt last; a call without it is still being
		// recorded, and so are all later ones.
		prompt, err := os.ReadFile(filepath.Join(dir, "prompt"))
		if err != nil {
			break
		}
		call := Call{
			Cwd:    strings.TrimSpace(read(t, dir, "cwd")),
			Prompt: string(prompt),
			Mode:   read(t, dir, "mode"),
		}
		if argv := read(t, dir, "argv"); argv != "" {
			call.Argv = strings.Split(strings.TrimSuffix(argv, "\x00"), "\x00")
		}
		calls = append(calls, call)
	}
	return calls
}

func read(t testing.TB, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read stub claude record: %v", err)
	}
	return string(data)
}
