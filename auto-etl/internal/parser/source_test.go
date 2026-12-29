package parser

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// codexTree lays the committed rollout fixtures (stored per scenario) out the
// way Codex writes them, {root}/{yyyy}/{mm}/{dd}/, and adds what the committed
// tree cannot show: a compressed rollout, a thread present as both .jsonl and
// .jsonl.zst, archived rollouts, and an archived copy of a live thread.
//
// The .zst files hold the plain bytes: discovery goes by name and never opens
// a file.
type codexTree struct {
	home     string // the Codex home: sessions/ and archived_sessions/ live here
	root     string // home/sessions
	want     map[string]string
	fixtures []string
}

const (
	zstOnlyThread  = "00000000-0000-4000-8000-0000000000a1"
	archivedThread = "00000000-0000-4000-8000-0000000000a2"
)

func newCodexTree(t *testing.T) *codexTree {
	t.Helper()
	home := t.TempDir()
	ct := &codexTree{home: home, root: filepath.Join(home, "sessions"), want: map[string]string{}}

	fixtures, err := filepath.Glob(filepath.Join("testdata", "codex", "*", "rollout-*.jsonl"))
	if err != nil || len(fixtures) == 0 {
		t.Fatalf("no committed Codex fixtures: %v", err)
	}
	sort.Strings(fixtures)
	ct.fixtures = fixtures

	days := []string{"2026/01/01", "2026/01/02", "2025/12/31"}
	for i, f := range fixtures {
		name := filepath.Base(f)
		dst := filepath.Join(ct.root, filepath.FromSlash(days[i%len(days)]), name)
		copyFile(t, f, dst)
		ct.want[rolloutThread(name)] = dst
	}

	// The first thread also exists compressed beside its plain file: found once,
	// as the plain file.
	first := ct.want[rolloutThread(filepath.Base(fixtures[0]))]
	copyFile(t, fixtures[0], first+".zst")

	// A thread that exists only compressed.
	zst := filepath.Join(ct.root, "2026", "01", "03", "rollout-2026-01-03T09-00-00-"+zstOnlyThread+".jsonl.zst")
	copyFile(t, fixtures[0], zst)
	ct.want[zstOnlyThread] = zst

	// An archived thread, compressed.
	archived := filepath.Join(home, "archived_sessions", "rollout-2025-11-30T08-00-00-"+archivedThread+".jsonl.zst")
	copyFile(t, fixtures[1], archived)
	ct.want[archivedThread] = archived

	// An archived copy of a live thread: the live file wins.
	copyFile(t, fixtures[1], filepath.Join(home, "archived_sessions", filepath.Base(fixtures[1])))

	// Noise discovery must ignore: a rollout outside the date layout, a
	// non-rollout file in a day dir, and a Claude-shaped project dir.
	copyFile(t, fixtures[2], filepath.Join(ct.root, filepath.Base(fixtures[2])))
	copyFile(t, fixtures[2], filepath.Join(ct.root, "2026", "01", "01", "notes.jsonl"))
	copyFile(t, filepath.Join("testdata", "parent-session", "session.jsonl"),
		filepath.Join(ct.root, "-home-user-project", "11111111-2222-3333-4444-555555555555.jsonl"))
	return ct
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCodexDiscoveryFindsEachRolloutOnce(t *testing.T) {
	ct := newCodexTree(t)

	files, err := Discover([]Source{CodexSource(ct.root)})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	got := map[string]string{}
	for _, f := range files {
		if f.Agent != AgentCodex {
			t.Errorf("%s: agent %q, want codex", f.Path, f.Agent)
		}
		thread := rolloutThread(filepath.Base(f.Path))
		if prev, dup := got[thread]; dup {
			t.Errorf("thread %s found twice: %s and %s", thread, prev, f.Path)
		}
		got[thread] = f.Path
	}
	for thread, want := range ct.want {
		if got[thread] != want {
			t.Errorf("thread %s: found %q, want %q", thread, got[thread], want)
		}
	}
	if len(got) != len(ct.want) {
		t.Errorf("found %d threads, want %d: %v", len(got), len(ct.want), got)
	}
	if len(ct.want) != len(ct.fixtures)+2 {
		t.Fatalf("tree setup: %d threads for %d fixtures", len(ct.want), len(ct.fixtures))
	}
}

func TestCodexDiscoveryFindsCompressedAndArchived(t *testing.T) {
	ct := newCodexTree(t)
	files, err := Discover([]Source{CodexSource(ct.root)})
	if err != nil {
		t.Fatal(err)
	}
	var zst, archived int
	for _, f := range files {
		if strings.HasSuffix(f.Path, ".jsonl.zst") {
			zst++
		}
		if strings.Contains(f.Path, string(filepath.Separator)+"archived_sessions"+string(filepath.Separator)) {
			archived++
		}
	}
	if zst != 2 {
		t.Errorf("found %d .zst rollouts, want 2 (the zst-only thread and the archived one)", zst)
	}
	if archived != 1 {
		t.Errorf("found %d archived rollouts, want 1 (the live copy of a thread wins)", archived)
	}
}

// A thread present as both .jsonl and .jsonl.zst is found once, as the plain
// file, wherever the pair sits.
func TestCodexDiscoveryPrefersPlainOverCompressed(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	src := filepath.Join("testdata", "codex", "legacy-edit")
	matches, _ := filepath.Glob(filepath.Join(src, "rollout-*.jsonl"))
	name := filepath.Base(matches[0])

	day := filepath.Join(root, "2026", "01", "01")
	copyFile(t, matches[0], filepath.Join(day, name+".zst"))
	copyFile(t, matches[0], filepath.Join(home, "archived_sessions", name))

	files, err := Discover([]Source{CodexSource(root)})
	if err != nil {
		t.Fatal(err)
	}
	// Live beats archived, even when the live copy is the compressed one.
	if len(files) != 1 || files[0].Path != filepath.Join(day, name+".zst") {
		t.Fatalf("got %v, want the live .zst only", files)
	}

	copyFile(t, matches[0], filepath.Join(day, name))
	files, err = Discover([]Source{CodexSource(root)})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != filepath.Join(day, name) {
		t.Fatalf("got %v, want the live plain .jsonl only", files)
	}
}

// A Claude tree is never scanned as Codex.
func TestCodexDiscoveryIgnoresClaudeTree(t *testing.T) {
	files, err := Discover([]Source{CodexSource("testdata")})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("Codex discovery over the Claude fixtures found %d files: %v", len(files), files)
	}
}

// A Codex tree is never scanned as Claude, even when it sits under the Claude
// root.
func TestClaudeDiscoveryIgnoresCodexTree(t *testing.T) {
	ct := newCodexTree(t)
	files, err := Discover([]Source{ClaudeSource(ct.home)})
	if err != nil {
		t.Fatal(err)
	}
	// Only the Claude-shaped project dir planted in the tree and the stray
	// notes.jsonl are Claude-shaped; no rollout may appear.
	for _, f := range files {
		if isRolloutName(filepath.Base(f.Path)) {
			t.Errorf("Claude discovery returned a Codex rollout: %s", f.Path)
		}
		if f.Agent != AgentClaude {
			t.Errorf("%s: agent %q, want claude", f.Path, f.Agent)
		}
	}
	if len(files) != 2 {
		t.Errorf("found %d Claude files, want 2: %v", len(files), files)
	}
}

func TestDiscoveryOfMissingRootIsEmpty(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope", "sessions")
	files, err := Discover([]Source{ClaudeSource(missing), CodexSource(missing)})
	if err != nil {
		t.Fatalf("a missing root must not be an error: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("found %v under a missing root", files)
	}
}

// Codex files are found, counted and skipped: there is no Codex parser yet.
// Claude files still parse, and carry their agent.
func TestScanSourcesCountsCodexAsNoParser(t *testing.T) {
	ct := newCodexTree(t)
	sessions, stats, err := ScanSources([]Source{
		ClaudeSource(filepath.Join("testdata", "parent-session")),
		CodexSource(ct.root),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Agent != AgentClaude {
		t.Fatalf("sessions = %+v, want the one Claude Session", sessions)
	}
	codex := stats[AgentCodex]
	if codex == nil || codex.Found != len(ct.want) || codex.NoParser != len(ct.want) || codex.Parsed != 0 {
		t.Fatalf("codex stats = %+v, want %d found and skipped", codex, len(ct.want))
	}
	if claude := stats[AgentClaude]; claude.Found != 1 || claude.Parsed != 1 {
		t.Fatalf("claude stats = %+v, want 1 found and parsed", claude)
	}
}

func TestParseSessionSetsClaudeAgent(t *testing.T) {
	s, err := ParseSession(filepath.Join("testdata", "parent-session", "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Agent != AgentClaude {
		t.Fatalf("Agent = %q, want claude", s.Agent)
	}
}

// auto-dkq.1: a file the parser cannot read is never skipped silently. It is
// listed with its reason, and lines lost from parsed files are listed too.
func TestParseFilesRecordsSkips(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.jsonl")
	if err := os.WriteFile(good, []byte("{\"type\":\"user\",\"sessionId\":\"s1\"}\nnot json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	allBad := filepath.Join(dir, "all-bad.jsonl")
	if err := os.WriteFile(allBad, []byte("not json\n{torn\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "gone.jsonl")
	src := ClaudeSource(dir)
	sessions, stats := ParseFiles([]Source{src}, []SourceFile{
		{Agent: AgentClaude, Path: good},
		{Agent: AgentClaude, Path: allBad},
		{Agent: AgentClaude, Path: missing},
	})
	if len(sessions) != 1 {
		t.Fatalf("sessions = %d, want 1", len(sessions))
	}
	st := stats[AgentClaude]
	if st.Failed != 1 || len(st.SkippedFiles) != 1 || st.SkippedFiles[0].Path != missing || st.SkippedFiles[0].Reason == "" {
		t.Fatalf("SkippedFiles = %+v (failed %d), want %s with a reason", st.SkippedFiles, st.Failed, missing)
	}
	if st.Empty != 1 {
		t.Fatalf("Empty = %d, want 1 (the file with only malformed lines)", st.Empty)
	}
	want := []SkippedLines{{Path: good, Lines: 1}, {Path: allBad, Lines: 2}}
	if !reflect.DeepEqual(st.SkippedLines, want) || st.TotalSkippedLines() != 3 {
		t.Fatalf("SkippedLines = %+v, want %+v", st.SkippedLines, want)
	}
}
