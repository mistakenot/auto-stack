package commands

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/datadyne-io/autodoc/internal/frontmatter"
	"github.com/datadyne-io/autodoc/internal/linkscan"
	"github.com/datadyne-io/autodoc/internal/testutil"
)

func TestFixWritesMissingDocID(t *testing.T) {
	ws := testutil.NewWorkspace(t)

	path := ws.WriteFile("docs/guide.md", `---
title: "Guide"
summary: "How to use the guide"
hash: "7ad7f070"
---

# Guide
`)
	ws.InitGitRepo()

	var buf bytes.Buffer
	if err := Fix(&buf, ws.Dir, "docs", 2, []string{"AGENTS.md"}, nil); err == nil {
		t.Fatal("expected error for doc issues")
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc := frontmatter.Parse(string(data))
	if len(doc.Id) != 8 {
		t.Fatalf("expected generated 8-char doc id, got %q", doc.Id)
	}
}

func TestFixWritesMissingDocIDInNestedDocsRoot(t *testing.T) {
	ws := testutil.NewWorkspace(t)

	path := ws.WriteFile("auto-etl/docs/guide.md", `---
title: "Guide"
summary: "Nested guide"
hash: "7ad7f070"
---

# Guide
`)
	ws.InitGitRepo()

	var buf bytes.Buffer
	if err := Fix(&buf, ws.Dir, "docs", 2, []string{"AGENTS.md"}, nil); err == nil {
		t.Fatal("expected error for doc issues")
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc := frontmatter.Parse(string(data))
	if len(doc.Id) != 8 {
		t.Fatalf("expected generated 8-char doc id, got %q", doc.Id)
	}
}

func TestFixReportsScopeHashMismatch(t *testing.T) {
	ws := testutil.NewWorkspace(t)
	ws.InitGitRepo()
	docHash := createDocWithID(t, ws, "docs/cache.md", "deadbeef")

	ws.WriteSourceFile("pkg/cache/lru.go", strings.TrimLeft(`
package cache

func read() {
    // [autodoc(deadbeef@DOC_HASH, 00000000)]
    value := 1
    _ = value
}
`, "\n"))
	rewriteFile(t, ws.Path("pkg/cache/lru.go"), "DOC_HASH", docHash)
	ws.GitAddAll()

	var buf bytes.Buffer
	err := Fix(&buf, ws.Dir, "docs", 2, []string{"AGENTS.md"}, nil)
	if err == nil {
		t.Fatal("expected error for scope hash mismatch")
	}

	out := buf.String()
	if !strings.Contains(out, "LINK STALE  pkg/cache/lru.go:") {
		t.Fatalf("missing scope mismatch block:\n%s", out)
	}
}

func TestFixReportsDocHashMismatch(t *testing.T) {
	ws := testutil.NewWorkspace(t)
	ws.InitGitRepo()
	createDocWithID(t, ws, "docs/cache.md", "deadbeef")

	ws.WriteSourceFile("pkg/cache/lru.go", strings.TrimLeft(`
package cache

func read() {
    // [autodoc(deadbeef@00000000, 00000000)]
    value := 1
    _ = value
}
`, "\n"))
	scopeHash, err := linkscan.ComputeScopeHash(ws.Path("pkg/cache/lru.go"), 4)
	if err != nil {
		t.Fatalf("ComputeScopeHash: %v", err)
	}
	rewriteFile(t, ws.Path("pkg/cache/lru.go"), "00000000)]", scopeHash+")]")
	ws.GitAddAll()

	var buf bytes.Buffer
	err = Fix(&buf, ws.Dir, "docs", 2, []string{"AGENTS.md"}, nil)
	if err == nil {
		t.Fatal("expected error for doc hash mismatch")
	}

	out := buf.String()
	if !strings.Contains(out, "why: doc changed since the tag was written") {
		t.Fatalf("missing doc mismatch block:\n%s", out)
	}
}

func TestFixReportsBothMismatch(t *testing.T) {
	ws := testutil.NewWorkspace(t)
	ws.InitGitRepo()
	createDocWithID(t, ws, "docs/cache.md", "deadbeef")

	ws.WriteSourceFile("pkg/cache/lru.go", strings.TrimLeft(`
package cache

func read() {
    // [autodoc(deadbeef@00000000, 11111111)]
    value := 1
    _ = value
}
`, "\n"))
	ws.GitAddAll()

	var buf bytes.Buffer
	err := Fix(&buf, ws.Dir, "docs", 2, []string{"AGENTS.md"}, nil)
	if err == nil {
		t.Fatal("expected error for both mismatch")
	}

	out := buf.String()
	if !strings.Contains(out, "why: doc and code changed since the tag was written") {
		t.Fatalf("missing both-mismatch block:\n%s", out)
	}
}

func TestFixReportsOrphanedTag(t *testing.T) {
	ws := testutil.NewWorkspace(t)
	ws.InitGitRepo()
	createDocWithID(t, ws, "docs/cache.md", "deadbeef")

	ws.WriteSourceFile("pkg/cache/lru.go", strings.TrimLeft(`
package cache

func read() {
    // [autodoc(cafecafe@00000000, 00000000)]
    value := 1
}
`, "\n"))
	ws.GitAddAll()

	var buf bytes.Buffer
	err := Fix(&buf, ws.Dir, "docs", 2, []string{"AGENTS.md"}, nil)
	if err == nil {
		t.Fatal("expected error for orphaned tag")
	}

	out := buf.String()
	if !strings.Contains(out, "doc id cafecafe not found") {
		t.Fatalf("missing orphaned-tag block:\n%s", out)
	}
}

func TestFixReportsMalformedTagAndReturnsError(t *testing.T) {
	ws := testutil.NewWorkspace(t)
	ws.InitGitRepo()
	createDocWithID(t, ws, "docs/cache.md", "deadbeef")

	ws.WriteSourceFile("pkg/cache/lru.go", strings.TrimLeft(`
package cache

func read() {
    // [autodoc(deadbeef@bad, short)]
    value := 1
}
`, "\n"))
	ws.GitAddAll()

	var buf bytes.Buffer
	err := Fix(&buf, ws.Dir, "docs", 2, []string{"AGENTS.md"}, nil)
	if err == nil {
		t.Fatal("expected malformed-tag error")
	}

	out := buf.String()
	if !strings.Contains(out, "malformed tag; rewrite it as") {
		t.Fatalf("missing malformed block:\n%s", out)
	}
}

func TestFixGroupsDocIssues(t *testing.T) {
	ws := testutil.NewWorkspace(t)
	for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
		ws.WriteDoc(n+".md", n, "Summary "+n, "# "+n)
	}
	ws.InitGitRepo()

	var buf bytes.Buffer
	err := Fix(&buf, ws.Dir, "docs", 2, []string{"AGENTS.md"}, nil)
	if err == nil {
		t.Fatal("expected error for doc issues")
	}

	out := buf.String()
	if !strings.Contains(out, "group 1 of 2: docs/a.md docs/c.md docs/e.md") || !strings.Contains(out, "group 2 of 2:") {
		t.Fatalf("missing grouping output:\n%s", out)
	}
}

// TestFixSkipsSubAgentGroupsForFewDocs checks the sub-agent preamble only
// appears above the threshold.
func TestFixSkipsSubAgentGroupsForFewDocs(t *testing.T) {
	ws := testutil.NewWorkspace(t)
	ws.WriteDoc("a.md", "a", "Summary A", "# A")
	ws.InitGitRepo()

	var buf bytes.Buffer
	_ = Fix(&buf, ws.Dir, "docs", 4, nil, nil)
	if out := buf.String(); strings.Contains(out, "sub-agent") || strings.Contains(out, "group 1") {
		t.Fatalf("unexpected sub-agent preamble for one doc:\n%s", out)
	}
}

func TestFixLinkFreshnessUsesRepoRelativeDocPath(t *testing.T) {
	ws := testutil.NewWorkspace(t)
	ws.InitGitRepo()
	createRepoDocWithID(t, ws, "auto-etl/docs/cache.md", "deadbeef")

	ws.WriteSourceFile("pkg/cache/lru.go", strings.TrimLeft(`
package cache

func read() {
    // [autodoc(deadbeef@00000000, 00000000)]
    value := 1
    _ = value
}
`, "\n"))
	scopeHash, err := linkscan.ComputeScopeHash(ws.Path("pkg/cache/lru.go"), 4)
	if err != nil {
		t.Fatalf("ComputeScopeHash: %v", err)
	}
	rewriteFile(t, ws.Path("pkg/cache/lru.go"), "00000000)]", scopeHash+")]")
	ws.GitAddAll()

	var buf bytes.Buffer
	err = Fix(&buf, ws.Dir, "docs", 2, []string{"AGENTS.md"}, nil)
	if err == nil {
		t.Fatal("expected error for link issues")
	}

	out := buf.String()
	if !strings.Contains(out, "review auto-etl/docs/cache.md, then hand-edit tag to") {
		t.Fatalf("expected repo-relative doc path in output:\n%s", out)
	}
}

func TestFixReportsSelfReferencingMarkdownTag(t *testing.T) {
	ws := testutil.NewWorkspace(t)
	ws.WriteFile("docs/self.md", strings.TrimLeft(`
---
id: "deadbeef"
title: "Self"
summary: "Self doc"
hash: "00000000"
---
<!-- [autodoc(deadbeef@cafebabe, 00000000)] -->

# Self
`, "\n"))
	ws.InitGitRepo()

	var buf bytes.Buffer
	err := Fix(&buf, ws.Dir, "docs", 2, []string{"AGENTS.md"}, nil)
	if err == nil {
		t.Fatal("expected error for self-referencing tag")
	}

	out := buf.String()
	if !strings.Contains(out, "tag points at the doc it sits in") {
		t.Fatalf("missing self-reference block:\n%s", out)
	}
}

func TestFixReportsEmptyReadWhen(t *testing.T) {
	ws := testutil.NewWorkspace(t)
	ws.WriteDoc("guide.md", "Guide", "How to use the guide", "# Guide")
	ws.InitGitRepo()

	var buf bytes.Buffer
	err := Fix(&buf, ws.Dir, "docs", 2, []string{"AGENTS.md"}, nil)
	if err == nil {
		t.Fatal("expected error for doc issues")
	}

	out := buf.String()
	if !strings.Contains(out, "read_when") {
		t.Fatalf("expected read_when instruction in output:\n%s", out)
	}
}

func TestFixNoIssueWhenReadWhenPresent(t *testing.T) {
	ws := testutil.NewWorkspace(t)
	ws.InitGitRepo()
	ws.WriteDocWithReadWhen("guide.md", "Guide", "How to use the guide", "updating the guide", "# Guide")

	guidePath := ws.Path("docs/guide.md")
	if err := Fixed(guidePath, "", ""); err != nil {
		t.Fatalf("Fixed: %v", err)
	}

	var buf bytes.Buffer
	err := Fix(&buf, ws.Dir, "docs", 2, []string{"AGENTS.md"}, nil)
	if err != nil {
		t.Fatalf("expected no issues, got error: %v\noutput:\n%s", err, buf.String())
	}
}

func createDocWithID(t *testing.T, ws *testutil.Workspace, relPath, id string) string {
	t.Helper()
	path := ws.WriteDocWithId(strings.TrimPrefix(relPath, "docs/"), id, "Cache", "Cache docs", "", "# Cache")
	if err := Fixed(path, "", ""); err != nil {
		t.Fatalf("Fixed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return frontmatter.Parse(string(data)).Hash
}

func createRepoDocWithID(t *testing.T, ws *testutil.Workspace, repoRelPath, id string) string {
	t.Helper()
	path := ws.WriteFile(repoRelPath, frontmatter.Serialize(&frontmatter.Doc{
		Id:      id,
		Title:   "Cache",
		Summary: "Cache docs",
		Hash:    "",
		Body:    "\n# Cache\n",
	}))
	if err := Fixed(path, "", ""); err != nil {
		t.Fatalf("Fixed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return frontmatter.Parse(string(data)).Hash
}

func rewriteFile(t *testing.T, path, old, new string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(data), old, new, 1)
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestFixLinkToStaleDocSaysFixDocFirst checks a link whose doc is itself
// stale does not print a new tag (its doc hash is about to change) but says
// to fix the doc first and rerun fix.
func TestFixLinkToStaleDocSaysFixDocFirst(t *testing.T) {
	ws := testutil.NewWorkspace(t)
	ws.InitGitRepo()
	ws.WriteDocWithId("cache.md", "deadbeef", "Cache", "Cache docs", "00000000", "# Cache")
	ws.WriteSourceFile("pkg/cache/lru.go", "// [autodoc(deadbeef@00000000, 00000000)]\npackage cache\n")
	ws.GitAddAll()

	var buf bytes.Buffer
	if err := Fix(&buf, ws.Dir, "docs", 2, nil, nil); err == nil {
		t.Fatal("expected issues")
	}
	out := buf.String()
	want := "LINK STALE  pkg/cache/lru.go:1  → review docs/cache.md, run: auto doc fixed docs/cache.md, then rerun auto doc fix for this tag's new hashes"
	if !strings.Contains(out, want) || strings.Contains(out, "hand-edit tag to") {
		t.Fatalf("want %q and no new tag:\n%s", want, out)
	}
}
