package e2e

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/datadyne-io/autodoc/internal/linkscan"
)

var updateGolden = flag.Bool("update", false, "rewrite golden files under testdata/golden")

// driftRepo builds the auto-0bna.1 fixture: one stale doc, a stale .autodoc
// folder link, and inline tags in all three mismatch states (doc changed,
// code changed, both). Every link is first made clean with real hashes and
// committed, so each entry's diff hint has a commit to point at.
func driftRepo(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	doc := func(id, title, file string) {
		writeRel(t, ws, "docs/"+file, fmt.Sprintf("---\nid: %q\ntitle: %q\nsummary: \"%s doc\"\nread_when: \"changing %s\"\n---\n\n# %s\n", id, title, title, title, title))
	}
	doc("c58c9c4b", "Greeting", "greeting.md")
	doc("0a1b2c3d", "Other", "other.md")
	doc("1e2f3a4b", "Notes", "notes.md")
	writeRel(t, ws, "pkg/a.go", "package pkg\n")
	writeRel(t, ws, "pkg/.autodoc", "[autodoc(0a1b2c3d@00000000, 00000000)]\n")
	for _, f := range []string{"doc", "both"} {
		writeRel(t, ws, "src/"+f+".ts", "// [autodoc(c58c9c4b@00000000, 00000000)]\nexport const "+f+" = 1;\n")
	}
	writeRel(t, ws, "src/scope.ts", "// [autodoc(0a1b2c3d@00000000, 00000000)]\nexport const scope = 1;\n")
	initGitRepo(t, ws)

	// Clean state: real hashes everywhere.
	for _, f := range []string{"docs/greeting.md", "docs/other.md", "docs/notes.md", "pkg/.autodoc"} {
		if _, stderr, exit := runCLI(t, ws, "fixed", f); exit != 0 {
			t.Fatalf("fixed %s: exit=%d stderr=%s", f, exit, stderr)
		}
	}
	for f, d := range map[string]string{"src/doc.ts": "greeting.md", "src/both.ts": "greeting.md", "src/scope.ts": "other.md"} {
		p := filepath.Join(ws, f)
		scope, err := linkscan.ComputeScopeHash(p, 1)
		if err != nil {
			t.Fatal(err)
		}
		d := readDoc(t, filepath.Join(ws, "docs", d))
		rewriteAutodocTag(t, p, d.Id, d.Hash, scope)
	}
	if out, _, exit := runCLI(t, ws, "fix"); exit != 0 {
		t.Fatalf("fixture not clean:\n%s", out)
	}
	runRaw(t, ws, "git", "add", "-A")
	runRaw(t, ws, "git", "commit", "-qm", "clean")

	// Drift.
	appendRel(t, ws, "docs/greeting.md", "\nMore greeting detail.\n") // doc.ts: doc changed
	if _, stderr, exit := runCLI(t, ws, "fixed", "docs/greeting.md"); exit != 0 {
		t.Fatalf("fixed greeting: %s", stderr)
	}
	appendRel(t, ws, "src/both.ts", "export const both2 = 2;\n")   // both.ts: doc and code
	appendRel(t, ws, "src/scope.ts", "export const scope2 = 2;\n") // scope.ts: code changed
	writeRel(t, ws, "pkg/a.go", "package pkg // edited\n")         // pkg/.autodoc: folder changed
	appendRel(t, ws, "docs/notes.md", "\nUnreviewed edit.\n")      // notes.md: stale doc
	runRaw(t, ws, "git", "add", "-A")
	runRaw(t, ws, "git", "commit", "-qm", "drift")
	return ws
}

func appendRel(t *testing.T, root, rel, text string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(root, rel), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func assertGolden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", "golden", name)
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read golden (run go test ./e2e -run %s -update to create it): %v", t.Name(), err)
	}
	if string(want) != got {
		t.Fatalf("%s differs from golden (rerun with -update if intended)\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

// entryHeader matches a to-do line: label, location, arrow, action.
var entryHeader = regexp.MustCompile(`^(DAMAGED|DOC STALE|LINK STALE|LINK ORPHANED|LINK ERROR) +(\S+)  → (.+)$`)

func TestE2EFixTextGolden(t *testing.T) {
	ws := driftRepo(t)
	out, _, exit := runCLI(t, ws, "fix")
	if exit != 1 {
		t.Fatalf("fix exit = %d, want 1", exit)
	}
	assertGolden(t, "fix_text.golden", out)

	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")

	// Every to-do header carries its location and action on one line.
	for _, l := range lines {
		if !strings.HasPrefix(l, "DOC ") && !strings.HasPrefix(l, "LINK ") && !strings.HasPrefix(l, "DAMAGED") {
			continue
		}
		m := entryHeader.FindStringSubmatch(l)
		if m == nil {
			t.Fatalf("header line lacks location → action: %q", l)
		}
		if !strings.Contains(m[3], "run: ") && !strings.Contains(m[3], "hand-edit tag to [autodoc(") {
			t.Fatalf("header action names no command or tag: %q", l)
		}
	}

	// grep STALE alone is the complete to-do list.
	got := make([]string, 0)
	for _, l := range lines {
		if strings.Contains(l, "STALE") {
			m := entryHeader.FindStringSubmatch(l)
			if m == nil {
				t.Fatalf("STALE line is not a self-contained entry: %q", l)
			}
			got = append(got, m[2])
		}
	}
	sort.Strings(got)
	want := []string{"docs/notes.md", "pkg/.autodoc:1", "src/both.ts:1", "src/doc.ts:1", "src/scope.ts:1"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("grep STALE gives %v, want %v", got, want)
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "LINK STALE  src/") && !strings.Contains(l, "(do not run auto doc fixed on this file)") {
			t.Fatalf("inline tag entry must warn against fixed: %q", l)
		}
	}

	// tail -4 is the footer: counts and workflow.
	tail := lines[len(lines)-4:]
	if !strings.HasPrefix(tail[0], "Summary: 1 stale doc(s), 4 stale link(s) across 2 doc(s) to review") ||
		!strings.HasPrefix(tail[1], "Workflow: review the doc against the change") ||
		!strings.HasPrefix(tail[2], "auto doc fixed accepts Markdown docs and .autodoc files only") ||
		tail[3] != "Guide: auto doc quickstart" {
		t.Fatalf("unexpected footer:\n%s", strings.Join(tail, "\n"))
	}
}

// TestE2EFixGuidanceRefreshesToClean follows every printed action and checks
// the repo ends clean: the printed tags are correct.
func TestE2EFixGuidanceRefreshesToClean(t *testing.T) {
	ws := driftRepo(t)
	out, _, _ := runCLI(t, ws, "fix")
	tagRe := regexp.MustCompile(`^LINK STALE +(\S+):(\d+)  → .*hand-edit tag to (\[autodoc\(\S+ \S+\)\])`)
	runRe := regexp.MustCompile(`run: (auto doc fixed \S+)$`)
	for l := range strings.SplitSeq(out, "\n") {
		if m := tagRe.FindStringSubmatch(l); m != nil {
			p := filepath.Join(ws, m[1])
			data := string(readBytes(t, p))
			old := regexp.MustCompile(`\[autodoc\([^)]*\)\]`).FindString(data)
			if err := os.WriteFile(p, []byte(strings.Replace(data, old, m[3], 1)), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if m := runRe.FindStringSubmatch(l); m != nil {
			args := strings.Fields(strings.TrimPrefix(m[1], "auto doc "))
			if _, stderr, exit := runCLI(t, ws, args...); exit != 0 {
				t.Fatalf("%s: exit=%d stderr=%s", m[1], exit, stderr)
			}
		}
	}
	if out, _, exit := runCLI(t, ws, "fix"); exit != 0 || !strings.Contains(out, "No fixes needed") {
		t.Fatalf("not clean after following every action: exit=%d\n%s", exit, out)
	}
}

func TestE2EFixJSON(t *testing.T) {
	ws := driftRepo(t)
	stdout, stderr, exit := runCLI(t, ws, "--json", "fix")
	if exit != 1 {
		t.Fatalf("fix --json exit = %d, want 1 (same as text mode); stderr=%s", exit, stderr)
	}
	var issues []map[string]any
	if err := json.Unmarshal([]byte(stdout), &issues); err != nil {
		t.Fatalf("stdout not parseable: %v\n%s", err, stdout)
	}
	byPath := map[string]map[string]any{}
	for _, iss := range issues {
		p, _ := iss["path"].(string)
		if filepath.IsAbs(p) || strings.HasPrefix(p, "..") {
			t.Fatalf("path not repo-relative: %v", iss)
		}
		byPath[p] = iss
	}
	inline := byPath["src/both.ts"]
	if inline["doc_path"] != "docs/greeting.md" || inline["current_doc_hash"] == nil || inline["current_scope_hash"] == nil {
		t.Fatalf("inline entry lacks doc/hash fields: %v", inline)
	}
	if tag, _ := inline["new_tag"].(string); !strings.HasPrefix(tag, "[autodoc(c58c9c4b@") || inline["command"] != nil {
		t.Fatalf("inline entry: want new_tag and no command, got %v", inline)
	}
	if byPath["pkg/.autodoc"]["command"] != "auto doc fixed pkg/.autodoc" {
		t.Fatalf(".autodoc entry: want command, got %v", byPath["pkg/.autodoc"])
	}
	if byPath["docs/notes.md"]["command"] != "auto doc fixed docs/notes.md" {
		t.Fatalf("doc entry: want command, got %v", byPath["docs/notes.md"])
	}

	// Clean repo: exit 0 and an empty array.
	clean := t.TempDir()
	writeRel(t, clean, "docs/a.md", "---\nid: \"aaaaaaaa\"\ntitle: \"A\"\nsummary: \"A doc\"\nread_when: \"reading a\"\n---\n\n# A\n")
	initGitRepo(t, clean)
	runCLI(t, clean, "fixed", "docs/a.md")
	if stdout, stderr, exit := runCLI(t, clean, "--json", "fix"); exit != 0 || strings.TrimSpace(stdout) != "[]" {
		t.Fatalf("clean fix --json: exit=%d stdout=%s stderr=%s", exit, stdout, stderr)
	}
}

// TestE2EStaleCountsLinks checks `stale` fails on a repo whose docs are fresh
// but whose links are stale, in text and JSON mode alike.
func TestE2EStaleCountsLinks(t *testing.T) {
	ws, docID, _ := fixedInputRepo(t)
	writeRel(t, ws, "src/greet.ts", fmt.Sprintf("// [autodoc(%s@00000000, 00000000)]\nexport const a = 1;\n", docID))
	out, stderr, exit := runCLI(t, ws, "stale")
	if exit != 1 || !strings.Contains(stderr, "1 link issue(s); run auto doc fix for details") {
		t.Fatalf("stale: exit=%d stdout=%s stderr=%s", exit, out, stderr)
	}
	stdout, _, exit := runCLI(t, ws, "--json", "stale")
	if exit != 1 || strings.TrimSpace(stdout) != "[]" {
		t.Fatalf("stale --json: exit=%d stdout=%s", exit, stdout)
	}
}

// TestE2ESurfacesStateOneWorkflow checks help text, the quickstart and the
// agent index all state the same workflow.
func TestE2ESurfacesStateOneWorkflow(t *testing.T) {
	ws, _, _ := fixedInputRepo(t)
	writeRel(t, ws, "AGENTS.md", "# Agents\n")
	runCLI(t, ws, "agents")
	index := string(readBytes(t, filepath.Join(ws, "AGENTS.md")))

	fixHelp, _, _ := runCLI(t, ws, "fix", "--help")
	fixedHelp, _, _ := runCLI(t, ws, "fixed", "--help")
	staleHelp, _, _ := runCLI(t, ws, "stale", "--help")
	quick, _, _ := runCLI(t, ws, "quickstart")
	docs, _, _ := runCLI(t, ws, "docs")

	surfaces := map[string]string{"fix --help": fixHelp, "fixed --help": fixedHelp, "quickstart": quick, "docs": docs}
	for name, text := range surfaces {
		for _, want := range []string{"accepts Markdown docs and .autodoc files only", "rerun auto doc fix until clean"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", name, want)
			}
		}
	}
	for name, text := range map[string]string{"fix --help": fixHelp, "fixed --help": fixedHelp, "stale --help": staleHelp} {
		if !strings.Contains(text, "Exit codes:") {
			t.Errorf("%s lacks exit codes", name)
		}
	}
	if !strings.Contains(index, "run `auto doc fix` and follow each entry's action") {
		t.Errorf("agent index lacks the fix instruction:\n%s", index)
	}
	if strings.Contains(index, "Check doc freshness with `auto doc stale`") {
		t.Errorf("agent index still points at stale for freshness:\n%s", index)
	}
	if strings.Contains(quick, "auto doc stale                             # 4. Verify all clean") {
		t.Errorf("quickstart still ends the workflow with stale")
	}
}
