package commands

import (
	"fmt"
	"io"
)

// Quickstart writes a comprehensive usage guide to w.
func Quickstart(w io.Writer) {
	fmt.Fprint(w, quickstartDoc)
}

const quickstartDoc = `# auto doc — Documentation Management for AI Agents

Quick reference for all ` + "`auto doc`" + ` commands. Run ` + "`auto doc --help`" + ` for full details.

## Setup

### ` + "`auto doc init`" + `
Initialize a project for autodoc. Creates ` + "`.auto/doc/settings.json`" + ` config and ` + "`docs/`" + ` directory.

` + "```" + `
auto doc init
` + "```" + `

## Viewing Documentation

### ` + "`auto doc tree`" + `
Pretty-print discovered doc files with title and summary in a single repo-root tree.
Discovery scans recursively for directories named ` + "`docs`" + `, then recursively includes markdown files under each.
Configured ` + "`docsDir`" + ` is still included as a compatibility root even if it is not named ` + "`docs`" + `.

` + "```" + `
auto doc tree
` + "```" + `

Output:
` + "```" + `
./
├── docs/
│   └── getting-started.md — "Getting Started" — Setup instructions for new users
└── services/
    └── payments/
        └── docs/
            └── auth.md — "Authentication" — How to authenticate API requests
` + "```" + `

## Checking & Fixing

### ` + "`auto doc stale`" + `
Quick check: list docs whose hash doesn't match content or that miss frontmatter, and count stale code-doc links.
Exit code 0 = all clean, 1 = stale docs or link issues found. For what to do about each, run ` + "`auto doc fix`" + `.
Uses the same recursive discovery set and unified repo-root tree output as ` + "`auto doc tree`" + `.

` + "```" + `
auto doc stale
` + "```" + `

### ` + "`auto doc fix`" + `
List every doc and code-doc link issue, one self-contained line per to-do (location → action), e.g.:

` + "```" + `
DOC STALE   docs/other.md  → review title and summary against the content, then run: auto doc fixed docs/other.md
LINK STALE  pkg/.autodoc:1  → review docs/other.md, then run: auto doc fixed pkg/.autodoc
LINK STALE  src/greet.ts:1  → review docs/greeting.md, then hand-edit tag to [autodoc` + `(f7dde783@f920f1aa, 7041c8a4)] (do not run auto doc fixed on this file)
` + "```" + `

` + "`grep STALE`" + ` gives the whole to-do list; the last four lines give the counts and the workflow.
Stale links are grouped by doc, each with a ready-to-run diff, so each doc is reviewed once.
Exit code 0 = clean, 1 = issues found (also with ` + "`--json`" + `).

### ` + "`auto doc fixed <doc.md | folder/.autodoc>`" + `
` + FixedAcceptsLine + `. For a doc, it writes the current hash (run it after reviewing the doc); it also updates the search index if one exists.
Given a ` + "`.autodoc`" + ` folder link file, it rewrites every tag in it to the current doc and folder hashes.
Inline tags in source files are edited by hand to the tag ` + "`auto doc fix`" + ` prints; ` + "`fixed`" + ` refuses source files and prints the correct tags.

` + "```" + `
auto doc fixed docs/api/auth.md
auto doc fixed pkg/auth/.autodoc
` + "```" + `

## Linking Code to Docs

Two-way freshness links make ` + "`fix`" + ` report when code or its doc drifts. Two forms:

**Inline tag** — covers the indented block under the tag (top of file = whole file):
` + "```go" + `
// [autodoc` + `(<docId>@<docHash>, <scopeHash>)]
` + "```" + `

**Folder link file** — a ` + "`.autodoc`" + ` file covers every code file in its folder's subtree
(recursive; ` + "`.md`" + `/data files, ` + "`_test.go`" + `, ` + "`vendor/`" + `, ` + "`testdata/`" + ` and git-ignored files excluded).
One tag per line, ` + "`#`" + ` comments allowed:
` + "```" + `
# pkg/auth/.autodoc
[autodoc` + `(a1b2c3d4@00000000, 00000000)]
` + "```" + `

Prefer ` + "`.autodoc`" + ` when several files in a folder link the same doc: a code edit or doc
change then touches one line, not one tag per file. Put it in the lowest folder that
covers the files — anything added, renamed or edited below it marks the link stale.
Inline tags and folder links may coexist.

**Migrating** (` + "`auto doc fix`" + ` lists candidates under "Folder Link Suggestions"):
` + "```" + `
echo '[autodoc` + `(a1b2c3d4@00000000, 00000000)]' > pkg/auth/.autodoc   # 1. placeholder hashes
# 2. delete the inline [autodoc` + `(a1b2c3d4@...)] tags from files under pkg/auth/
auto doc fixed pkg/auth/.autodoc                                   # 3. write real hashes
auto doc fix                                                       # 4. verify clean
` + "```" + `

## Refreshing Links: the Workflow

` + WorkflowLine + `

1. Review the doc against the change (each ` + "`fix`" + ` entry prints a ready-to-run diff).
2. Edit the doc if it no longer matches, then run ` + "`auto doc fixed <doc.md>`" + `.
3. Refresh the links: hand-edit each inline tag to the tag ` + "`fix`" + ` prints; run ` + "`auto doc fixed <folder>/.autodoc`" + ` for folder links.
4. Rerun ` + "`auto doc fix`" + ` until it reports no fixes needed.

## Agent Integration

### ` + "`auto doc agents`" + `
Insert documentation indexes into agent memory files using marker comments for idempotent updates.
Each discovered doc is assigned to the nearest ancestor directory that contains configured agent files.
If both ` + "`AGENTS.md`" + ` and ` + "`CLAUDE.md`" + ` exist at that level (including symlinked pairs), both get the generated index block.
If no ancestor owner exists, ` + "`auto doc agents`" + ` updates existing root agent files or creates root ` + "`AGENTS.md`" + `.

` + "```" + `
auto doc agents
` + "```" + `

## Search

### ` + "`auto doc search reindex`" + `
Build or rebuild the full-text search index from all recursively discovered docs.
Indexed paths are repo-relative and stale index entries are removed on reindex.
Index is stored at ` + "`.auto/doc/index/`" + `.

Note: docs inside git submodules are excluded by default.

` + "```" + `
auto doc search reindex
` + "```" + `

### ` + "`auto doc search keyword <query>`" + `
Run a BM25 keyword search. Returns JSON array sorted by relevance score.

` + "```" + `
auto doc search keyword "authentication setup"
auto doc search keyword "config"
auto doc search keyword "database sql schema"
auto doc search keyword "router middleware protection"
auto doc search keyword "getting started installation"
` + "```" + `

Output:
` + "```json" + `
[
  {
    "score": 2.34,
    "path": "docs/api/auth.md",
    "title": "Authentication",
    "summary": "How to authenticate API requests",
    "snippet": "...configure authentication by setting the API key..."
  }
]
` + "```" + `

## Typical Workflow

` + "```" + `
auto doc init                              # 1. Initialize project
auto doc fix                               # 2. One line per to-do: location → action
auto doc fixed docs/getting-started.md     # 3. After reviewing a doc (Markdown docs and .autodoc files only)
auto doc fix                               # 4. Rerun until clean
auto doc agents                            # 5. Update agent files
auto doc search reindex                    # 6. Build search index
auto doc search keyword "auth setup"       # 7. Search docs
` + "```" + `
`
