package applypatch

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// fixtureDir holds the committed, scrubbed Codex rollouts (auto-cb5.1). They
// live in auto-etl; this test reads them in place so the extractor is checked
// against the same files the rollout reader is.
const fixtureDir = "../../auto-etl/internal/parser/testdata/codex"

// TestCommittedFixtures checks the extractor against Codex's own record of
// each edit: for every apply_patch call and code-mode exec script in the
// committed rollouts, the paths read from the patch text must equal the
// paths Codex reported for that call (patch_apply_end changes, or the
// FileChange items of the same turn for code mode), after relativizing to
// the Session's working directory.
func TestCommittedFixtures(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(fixtureDir, "*", "*.jsonl"))
	if len(files) == 0 {
		t.Skipf("no Codex fixtures under %s", fixtureDir)
	}
	var patchCalls, scriptCalls int
	for _, f := range files {
		r := readRollout(t, f)
		for id, input := range r.patchInputs {
			if _, ok := r.reported[id]; !ok {
				continue // denied or failed: Codex reported no changes
			}
			patchCalls++
			got := relAll(Paths(Parse(input)), r.cwd)
			want := relAll(r.reported[id], r.cwd)
			if !equalSets(got, want) {
				t.Errorf("%s: apply_patch %s: paths %v, Codex reported %v", filepath.Base(filepath.Dir(f)), id, got, want)
			}
		}
		for turn, scripts := range r.scripts {
			if _, ok := r.fileChanges[turn]; !ok {
				continue // no edit completed in this turn
			}
			if knownScrubGaps[filepath.Base(filepath.Dir(f))+"/"+turn] {
				continue
			}
			var got []string
			for _, s := range scripts {
				for _, p := range ScriptPatches(s) {
					got = append(got, Paths(p.Changes)...)
					scriptCalls++
				}
			}
			got = relAll(got, r.cwd)
			want := relAll(r.fileChanges[turn], r.cwd)
			if !equalSets(got, want) {
				t.Errorf("%s: code-mode turn %s: paths %v, FileChange items %v", filepath.Base(filepath.Dir(f)), turn, got, want)
			}
		}
	}
	if patchCalls == 0 || scriptCalls == 0 {
		t.Errorf("fixtures exercised %d apply_patch calls and %d script patches; want both > 0", patchCalls, scriptCalls)
	}
	t.Logf("checked %d apply_patch calls and %d code-mode script patches", patchCalls, scriptCalls)
}

// knownScrubGaps are code-mode turns whose scrubbed script lost its patch
// headers. The fixture scrubber rebuilds each apply_patch call from the
// headers inside the call's own parentheses, so a patch the model passed in
// a variable comes out as an empty patch while the FileChange item still
// names the file. ScriptPatches follows such variables (see the
// "variable assigned a template" case in script_test.go); the fixture cannot
// show it.
var knownScrubGaps = map[string]bool{
	"paginated-first/00000000-0000-4000-81f3-000000000003": true,
}

type rollout struct {
	cwd         string
	patchInputs map[string]string   // call_id -> apply_patch input
	reported    map[string][]string // call_id -> patch_apply_end change paths
	scripts     map[string][]string // turn_id -> code-mode exec inputs
	fileChanges map[string][]string // turn_id -> FileChange item paths
}

func readRollout(t *testing.T, path string) rollout {
	t.Helper()
	fh, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	r := rollout{
		patchInputs: map[string]string{},
		reported:    map[string][]string{},
		scripts:     map[string][]string{},
		fileChanges: map[string][]string{},
	}
	sc := bufio.NewScanner(fh)
	sc.Buffer(nil, 16<<20)
	for sc.Scan() {
		var line struct {
			Type    string `json:"type"`
			Payload struct {
				Type    string                     `json:"type"`
				Cwd     string                     `json:"cwd"`
				Name    string                     `json:"name"`
				CallID  string                     `json:"call_id"`
				Input   string                     `json:"input"`
				Changes map[string]json.RawMessage `json:"changes"`
				Item    struct {
					Type    string                     `json:"type"`
					Changes map[string]json.RawMessage `json:"changes"`
				} `json:"item"`
				TurnID   string `json:"turn_id"`
				Metadata struct {
					TurnID string `json:"turn_id"`
				} `json:"internal_chat_message_metadata_passthrough"`
			} `json:"payload"`
		}
		if json.Unmarshal(sc.Bytes(), &line) != nil {
			continue // torn and unknown lines are the reader's concern
		}
		p := line.Payload
		switch {
		case line.Type == "session_meta" && r.cwd == "":
			r.cwd = p.Cwd
		case p.Type == "custom_tool_call" && p.Name == "apply_patch":
			r.patchInputs[p.CallID] = p.Input
		case p.Type == "custom_tool_call" && p.Name == "exec":
			r.scripts[p.Metadata.TurnID] = append(r.scripts[p.Metadata.TurnID], p.Input)
		case p.Type == "patch_apply_end":
			r.reported[p.CallID] = keys(p.Changes)
		case p.Type == "item_completed" && p.Item.Type == "FileChange":
			r.fileChanges[p.TurnID] = append(r.fileChanges[p.TurnID], keys(p.Item.Changes)...)
		}
	}
	return r
}

func keys(m map[string]json.RawMessage) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func relAll(paths []string, cwd string) []string {
	var out []string
	for _, p := range paths {
		if cwd != "" {
			if rel, err := filepath.Rel(cwd, p); err == nil && filepath.IsAbs(p) && !strings.HasPrefix(rel, "..") {
				p = rel
			}
		}
		out = append(out, p)
	}
	return out
}

func equalSets(a, b []string) bool {
	set := func(xs []string) []string {
		m := map[string]bool{}
		for _, x := range xs {
			m[x] = true
		}
		out := make([]string, 0, len(m))
		for x := range m {
			out = append(out, x)
		}
		sort.Strings(out)
		return out
	}
	sa, sb := set(a), set(b)
	if len(sa) != len(sb) {
		return false
	}
	for i := range sa {
		if sa[i] != sb[i] {
			return false
		}
	}
	return true
}

// realRolloutDir is the gitignored folder of real Codex rollouts used by the
// etl end-to-end tests (see the fixtures README). The test below skips when
// it is absent and prints only counts, never Session content.
const realRolloutDir = "../../auto-etl/.tmp/codex/sessions"

// TestRealRollouts runs the same check as TestCommittedFixtures over real
// rollouts, when present. A code-mode turn may also edit files through
// exec_command (a shell redirect), which no patch names, so for scripts the
// check is that every FileChange path is found, and the test fails only when
// an apply_patch call or a script patch names a path Codex did not report.
func TestRealRollouts(t *testing.T) {
	var files []string
	// The trailing separator lets the folder be a symlink to ~/.codex/sessions.
	_ = filepath.WalkDir(realRolloutDir+string(filepath.Separator), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".jsonl") {
			files = append(files, p)
		}
		return nil
	})
	if len(files) == 0 {
		t.Skipf("no real rollouts under %s", realRolloutDir)
	}
	var (
		calls, callsMatched, callsExtra int
		turns, turnsMatched, turnsExtra int
		turnsMissing, scriptsUnresolved int
	)
	for _, f := range files {
		r := readRollout(t, f)
		for id, input := range r.patchInputs {
			rep, ok := r.reported[id]
			if !ok {
				continue
			}
			calls++
			got, want := relAll(Paths(Parse(input)), r.cwd), relAll(rep, r.cwd)
			switch {
			case equalSets(got, want):
				callsMatched++
			case !subset(got, want):
				callsExtra++
			}
		}
		for turn, scripts := range r.scripts {
			fc, ok := r.fileChanges[turn]
			if !ok {
				continue
			}
			turns++
			var got []string
			for _, s := range scripts {
				for _, p := range ScriptPatches(s) {
					if p.Text == "" {
						scriptsUnresolved++
					}
					got = append(got, Paths(p.Changes)...)
				}
			}
			got, want := relAll(got, r.cwd), relAll(fc, r.cwd)
			switch {
			case equalSets(got, want):
				turnsMatched++
			case !subset(got, want):
				turnsExtra++
			default:
				turnsMissing++
			}
		}
	}
	t.Logf("%d files; apply_patch calls: %d, %d match, %d name an unreported path", len(files), calls, callsMatched, callsExtra)
	t.Logf("code-mode turns with FileChange: %d, %d match, %d miss a path, %d name an unreported path; unresolved script patches: %d",
		turns, turnsMatched, turnsMissing, turnsExtra, scriptsUnresolved)
	if callsExtra > 0 || turnsExtra > 0 {
		t.Errorf("extractor named paths Codex did not report: %d apply_patch calls, %d code-mode turns", callsExtra, turnsExtra)
	}
}

func subset(a, b []string) bool {
	m := map[string]bool{}
	for _, x := range b {
		m[x] = true
	}
	for _, x := range a {
		if !m[x] {
			return false
		}
	}
	return true
}
