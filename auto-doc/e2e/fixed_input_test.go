package e2e

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/datadyne-io/autodoc/internal/linkscan"
)

// fixedInputRepo builds the repo from the auto-6aon bug report: one complete,
// hashed doc and a source file whose inline tag carries stale hashes. It
// returns the repo root and the doc's id and current hash.
func fixedInputRepo(t *testing.T) (ws, docID, docHash string) {
	t.Helper()
	ws = t.TempDir()
	writeRel(t, ws, "docs/greeting.md", "---\ntitle: \"Greeting\"\nsummary: \"How the greeting works\"\nread_when: \"changing the greeting\"\n---\n\n# Greeting\n\nHow the greeting works.\n")
	initGitRepo(t, ws)
	if _, stderr, exit := runCLI(t, ws, "fixed", "docs/greeting.md"); exit != 0 {
		t.Fatalf("fixed doc: exit=%d stderr=%s", exit, stderr)
	}
	runCLI(t, ws, "fix") // assigns the doc id
	if _, stderr, exit := runCLI(t, ws, "fixed", "docs/greeting.md"); exit != 0 {
		t.Fatalf("fixed doc: exit=%d stderr=%s", exit, stderr)
	}
	doc := readDoc(t, filepath.Join(ws, "docs", "greeting.md"))
	if len(doc.Id) != 8 {
		t.Fatalf("expected a generated doc id, got %q", doc.Id)
	}
	return ws, doc.Id, doc.Hash
}

func writeRel(t *testing.T, root, rel, content string) string {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func readBytes(t *testing.T, p string) []byte {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// assertRefused runs `fixed <arg>` (optionally with --json) and checks the
// command fails, prints nothing on stdout, leaves the file byte-identical and
// names what `fixed` accepts.
func assertRefused(t *testing.T, ws, path, arg string, json bool) string {
	t.Helper()
	before := readBytes(t, path)
	args := []string{"fixed", arg}
	if json {
		args = []string{"--json", "fixed", arg}
	}
	stdout, stderr, exit := runCLI(t, ws, args...)
	if exit == 0 {
		t.Fatalf("fixed %s: expected non-zero exit, got 0 (stdout=%q)", arg, stdout)
	}
	if stdout != "" {
		t.Fatalf("fixed %s: expected empty stdout, got %q", arg, stdout)
	}
	if !bytes.Equal(before, readBytes(t, path)) {
		t.Fatalf("fixed %s: file changed:\nbefore %q\nafter  %q", arg, before, readBytes(t, path))
	}
	if !strings.Contains(stderr, "accepts Markdown docs and .autodoc files only") {
		t.Fatalf("fixed %s: error does not name the accepted inputs:\n%s", arg, stderr)
	}
	return stderr
}

// TestE2EFixedRefusesSourceFileWithStaleTag is the bug report's repro: a
// source file holding a stale inline tag must be refused, left byte-identical,
// and the error must print the correct new tag with its line number.
func TestE2EFixedRefusesSourceFileWithStaleTag(t *testing.T) {
	ws, docID, docHash := fixedInputRepo(t)
	src := writeRel(t, ws, "src/greet.ts", fmt.Sprintf("// [autodoc(%s@00000000, 00000000)]\nexport function greet(name: string) {\n\treturn `hello ${name}`;\n}\n", docID))

	stderr := assertRefused(t, ws, src, "src/greet.ts", false)
	scope, err := linkscan.ComputeScopeHash(src, 1)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("src/greet.ts:1  edit tag to [autodoc(%s@%s, %s)]", docID, docHash, scope)
	if !strings.Contains(stderr, want) {
		t.Fatalf("missing new tag line %q in:\n%s", want, stderr)
	}
	if !strings.Contains(stderr, "src/greet.ts is a source file") || !strings.Contains(stderr, "then rerun: auto doc fix") {
		t.Fatalf("error lacks the reason or the next step:\n%s", stderr)
	}

	// `fix` still reports the same stale link at the same line.
	out, _, _ := runCLI(t, ws, "fix")
	if !strings.Contains(out, "src/greet.ts:1") {
		t.Fatalf("expected the stale link to stay at line 1:\n%s", out)
	}
}

// TestE2EFixedRefusalPrintsEveryTag checks the refusal lists the correct new
// tag for every tag in a file holding several.
func TestE2EFixedRefusalPrintsEveryTag(t *testing.T) {
	ws, docID, docHash := fixedInputRepo(t)
	src := writeRel(t, ws, "pkg/multi.go", fmt.Sprintf(`package pkg

func first() {
    // [autodoc(%[1]s@00000000, 00000000)]
    a := 1
    _ = a
}

func second() {
    // [autodoc(%[1]s@%[2]s, 11111111)]
    b := 2
    _ = b
}

// [autodoc(abcdef12@00000000, 00000000)]
func third() {}
`, docID, docHash))

	stderr := assertRefused(t, ws, src, "pkg/multi.go", false)
	for _, line := range []int{4, 10} {
		scope, err := linkscan.ComputeScopeHash(src, line)
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("pkg/multi.go:%d  edit tag to [autodoc(%s@%s, %s)]", line, docID, docHash, scope)
		if !strings.Contains(stderr, want) {
			t.Fatalf("missing %q in:\n%s", want, stderr)
		}
	}
	if !strings.Contains(stderr, "pkg/multi.go:15  doc id abcdef12 not found") {
		t.Fatalf("expected the orphaned tag to be named:\n%s", stderr)
	}
}

func TestE2EFixedRefusesNonDocInputs(t *testing.T) {
	ws, _, _ := fixedInputRepo(t)

	cases := []struct {
		name, rel string
		content   []byte
	}{
		{"ts without tag", "src/a.ts", []byte("export const a = 1;\n")},
		{"shebang script", "bin/run", []byte("#!/usr/bin/env bash\necho hi\n")},
		{"png", "assets/logo.png", []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01, 0x02}},
		{"mixed line endings", "notes/mixed.txt", []byte("first\r\nsecond\nthird\r\n")},
		{"json", "config/app.json", []byte("{\"a\": 1}\n")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(ws, tc.rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, tc.content, 0o644); err != nil {
				t.Fatal(err)
			}
			stderr := assertRefused(t, ws, p, tc.rel, false)
			if !strings.Contains(stderr, "no [autodoc(...)] tags in this file") {
				t.Fatalf("expected a note that the file has no tags:\n%s", stderr)
			}
		})
	}
}

func TestE2EFixedRefusesPathOutsideRepo(t *testing.T) {
	ws, _, _ := fixedInputRepo(t)
	outside := writeRel(t, t.TempDir(), "elsewhere.md", "# Not in the repo\n")
	stderr := assertRefused(t, ws, outside, outside, false)
	if !strings.Contains(stderr, "outside the repository") {
		t.Fatalf("expected an outside-the-repo reason:\n%s", stderr)
	}
}

func TestE2EFixedJSONRefusal(t *testing.T) {
	ws, docID, _ := fixedInputRepo(t)
	src := writeRel(t, ws, "src/greet.ts", fmt.Sprintf("// [autodoc(%s@00000000, 00000000)]\nexport const a = 1;\n", docID))
	stderr := assertRefused(t, ws, src, "src/greet.ts", true)
	if !strings.Contains(stderr, "edit tag to [autodoc(") {
		t.Fatalf("--json refusal should carry the same guidance:\n%s", stderr)
	}
}

// TestE2EFixedRefusalNamesFolderLink checks a refused source file under a
// folder with a .autodoc names the folder link command too.
func TestE2EFixedRefusalNamesFolderLink(t *testing.T) {
	ws, docID, _ := fixedInputRepo(t)
	writeRel(t, ws, "pkg/.autodoc", fmt.Sprintf("[autodoc(%s@00000000, 00000000)]\n", docID))
	src := writeRel(t, ws, "pkg/inner/code.go", "package inner\n")
	stderr := assertRefused(t, ws, src, "pkg/inner/code.go", false)
	if !strings.Contains(stderr, "auto doc fixed pkg/.autodoc") {
		t.Fatalf("expected the folder link command:\n%s", stderr)
	}
}

// TestE2EFixedKeepsMarkdownAndFolderLinkBehaviour guards the two accepted inputs.
func TestE2EFixedKeepsMarkdownAndFolderLinkBehaviour(t *testing.T) {
	ws, docID, _ := fixedInputRepo(t)
	writeRel(t, ws, "pkg/code.go", "package pkg\n")
	writeRel(t, ws, "pkg/.autodoc", fmt.Sprintf("[autodoc(%s@00000000, 00000000)]\n", docID))
	if stdout, stderr, exit := runCLI(t, ws, "fixed", "pkg/.autodoc"); exit != 0 || !strings.Contains(stdout, "Updated pkg/.autodoc:1") {
		t.Fatalf("fixed .autodoc: exit=%d stdout=%s stderr=%s", exit, stdout, stderr)
	}
	writeRel(t, ws, "README.md", "---\ntitle: \"Readme\"\nsummary: \"Top readme\"\n---\n\n# Readme\n")
	if stdout, stderr, exit := runCLI(t, ws, "fixed", "README.md"); exit != 0 || !strings.Contains(stdout, "Updated hash for README.md") {
		t.Fatalf("fixed README.md: exit=%d stdout=%s stderr=%s", exit, stdout, stderr)
	}
}

// TestE2EFixedPreservesLineEndings checks a Markdown doc with mixed line
// endings keeps each line's ending: only the hash value changes.
func TestE2EFixedPreservesLineEndings(t *testing.T) {
	ws, _, _ := fixedInputRepo(t)
	p := writeRel(t, ws, "docs/mixed.md", "---\nhash: \"00000000\"\nsummary: \"Mixed\"\ntitle: \"Mixed\"\n---\n\nline one\r\nline two\nline three\r\n")
	if _, stderr, exit := runCLI(t, ws, "fixed", "docs/mixed.md"); exit != 0 {
		t.Fatalf("fixed: exit=%d stderr=%s", exit, stderr)
	}
	got := string(readBytes(t, p))
	if !strings.HasSuffix(got, "\n---\n\nline one\r\nline two\nline three\r\n") {
		t.Fatalf("line endings changed: %q", got)
	}
	if strings.Contains(got, "00000000") {
		t.Fatalf("hash not refreshed: %q", got)
	}
}

// TestE2EFixReportsDamagedFile checks a non-Markdown file carrying the front
// matter block the old `fixed` wrote is reported by `fix` with the repair.
func TestE2EFixReportsDamagedFile(t *testing.T) {
	ws, _, _ := fixedInputRepo(t)
	writeRel(t, ws, "src/broken.ts", "---\nhash: \"20dd6848\"\nsummary: \"\"\ntitle: \"\"\n---\nexport const a = 1;\n")
	out, _, exit := runCLI(t, ws, "fix")
	if exit == 0 {
		t.Fatalf("expected fix to fail on a damaged file:\n%s", out)
	}
	want := "DAMAGED     src/broken.ts:1-5  → "
	if !strings.Contains(out, want) || !strings.Contains(out, "git restore -- src/broken.ts") {
		t.Fatalf("expected %q with a repair hint:\n%s", want, out)
	}
}
