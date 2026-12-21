package commands

import (
	"fmt"
	"io"
)

// Docs writes the complete command reference to w.
func Docs(w io.Writer) {
	fmt.Fprint(w, docsReference)
}

const docsReference = `# auto doc — Complete Command Reference

## Global Flags

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| ` + "`--json`" + ` | bool | false | Output in JSON format. In JSON mode, stdout is strictly parseable JSON; diagnostics go to stderr. |

---

## ` + "`auto doc init`" + `

Initialize global auto doc configuration.

**Creates:**
- ` + "`~/.auto/doc/settings.json`" + ` — global config (supports ` + "`ignores`" + ` array)
- ` + "`~/.auto/host.json`" + ` — host identification (` + "`{\"hostId\": \"<hostname>\"}`" + `)

**Flags:**

| Flag | Type | Default | Description |
|------|------|---------|-------------|
| ` + "`--project`" + ` | bool | false | Initialize project-local config instead of global |

**With ` + "`--project`" + `:**
- Creates ` + "`.auto/doc/settings.json`" + ` with defaults (docsDir, agentFiles, parallelism, ignores)
- Creates ` + "`.auto/doc/.gitignore`" + ` (tracks only settings.json)
- Creates ` + "`docs/`" + ` directory if missing
- Runs tree output and advises ` + "`auto doc fix`" + ` if stale files found
- Also runs global init if ` + "`~/.auto/doc/settings.json`" + ` doesn't exist

**Idempotent:** Running twice does not overwrite existing configs.

**Exit codes:** 0 on success.

---

## ` + "`auto doc tree`" + `

Pretty-print all discovered doc files with title and summary in a unified repo-root tree.

**Discovery:** Recursively finds all directories named ` + "`docs`" + ` in the repo, plus the configured ` + "`docsDir`" + ` as a compatibility root. Git submodules are excluded.

**Text output:** ASCII tree with title (quoted) and summary per file, followed by a count summary line (e.g. "14 docs, 3 stale").

**JSON output (` + "`--json`" + `):**
` + "```json" + `
[
  {"path": "docs/auth.md", "id": "abc12345", "title": "Auth", "summary": "Auth guide", "hash": "deadbeef"}
]
` + "```" + `

**Exit codes:** 0 always.

---

## ` + "`auto doc stale`" + `

List files where the hash doesn't match content, or files missing required frontmatter fields, and count code-doc link issues (stale, orphaned or malformed tags and ` + "`" + `.autodoc` + "`" + ` files). A quick check: for one line per to-do with its action, run ` + "`" + `auto doc fix` + "`" + `.

**Text output:** Same tree as ` + "`" + `tree` + "`" + `, but stale files show "Stale" in red instead of summary. Counts and remediation hints are printed to stderr, including ` + "`" + `N link issue(s); run auto doc fix for details` + "`" + `.

**JSON output (` + "`--json`" + `):**
` + "```json" + `
[
  {"path": "docs/old.md", "title": "Old", "summary": "", "hash": "wrong", "issues": ["missing_frontmatter", "stale_hash"]}
]
` + "```" + `

**Issue types:** ` + "`missing_frontmatter`" + `, ` + "`stale_hash`" + `, ` + "`default_title`" + `

**Exit codes:** 0 = all clean, 1 = stale docs or link issues found. The same with ` + "`" + `--json` + "`" + `, where stdout stays the array of stale docs and link issues are counted on stderr.

---

## ` + "`auto doc fix`" + `

Scan for all documentation and code-link issues and print one self-contained line per to-do: a label, the location and the action. The lines survive ` + "`" + `grep` + "`" + `, ` + "`" + `head` + "`" + ` and ` + "`" + `tail` + "`" + `: ` + "`" + `grep STALE` + "`" + ` gives the complete list of stale docs and links.

**What it checks:**
- Files that an older ` + "`" + `auto doc fixed` + "`" + ` damaged (a non-Markdown file starting with an autodoc front matter block): ` + "`" + `DAMAGED <path>:1-5 → <repair>` + "`" + `
- Missing frontmatter, stale hash, default/empty title, summary or read_when: ` + "`" + `DOC STALE <doc> → … run: auto doc fixed <doc>` + "`" + `
- ` + "`" + `[autodoc` + `(...)]` + "`" + ` code tags and ` + "`" + `.autodoc` + "`" + ` folder links: doc hash mismatch, scope hash mismatch, both (` + "`" + `LINK STALE` + "`" + `), orphaned tags (` + "`" + `LINK ORPHANED` + "`" + `), malformed and self-referencing tags (` + "`" + `LINK ERROR` + "`" + `)
- Advisory folder link suggestions: folders where 2+ files, or files spread across 2+ direct subfolders, carry inline tags to the same doc (never the repo root for a spread; not covered by a ` + "`" + `.autodoc` + "`" + ` in that folder or an ancestor). One summary line in text; the full list in ` + "`" + `--json` + "`" + `. Never fails ` + "`" + `fix` + "`" + ` on its own.

**Text output:**
` + "```" + `
DOC STALE   docs/notes.md  → review title and summary against the content, then run: auto doc fixed docs/notes.md

REVIEW docs/greeting.md  (2 stale link(s): read it once, against all of these changes)
LINK STALE  pkg/.autodoc:1  → review docs/greeting.md, then run: auto doc fixed pkg/.autodoc
  why: code under pkg/ changed since the tag was written; tag was [autodoc` + `(<id>@<old>, <old>)]
  diff: c=$(git log -1 --format=%h -S'<old tag>' -- pkg/.autodoc) && git diff $c -- pkg/
LINK STALE  src/greet.ts:1  → review docs/greeting.md, then hand-edit tag to [autodoc` + `(<id>@<doc hash>, <scope hash>)] (do not run auto doc fixed on this file)
  …
Summary: 1 stale doc(s), 2 stale link(s) across 1 doc(s) to review
Workflow: review the doc against the change → edit the doc if needed → auto doc fixed <doc.md> → refresh links (hand-edit inline tags to the printed tag; auto doc fixed <folder>/.autodoc for folder links) → rerun auto doc fix until clean
auto doc fixed accepts Markdown docs and .autodoc files only; inline tags are edited by hand. After docs change: auto doc agents
Guide: auto doc quickstart
` + "```" + `

Stale links are grouped under one ` + "`" + `REVIEW <doc>` + "`" + ` header per doc, so each doc is read once against all its changes. Each entry has a ready-to-run diff command. When the linked doc is itself stale, the entry says to fix the doc first, then rerun ` + "`" + `fix` + "`" + ` for the tag's new hashes. The sub-agent grouping hint appears only above 5 stale docs. The last four lines are always the footer.

**Behavior:**
- Auto-assigns 8-char hex doc IDs to files missing them

**JSON output (` + "`" + `--json` + "`" + `):** paths are repo-relative. ` + "`" + `action` + "`" + ` is the text printed after the arrow; ` + "`" + `command` + "`" + ` is set for docs and ` + "`" + `.autodoc` + "`" + ` files; ` + "`" + `new_tag` + "`" + ` is set for inline tags (edited by hand).
` + "```json" + `
[
  {"type": "stale_hash", "path": "docs/auth.md", "details": "Hash does not match content", "action": "review title and summary against the content, then run: auto doc fixed docs/auth.md", "command": "auto doc fixed docs/auth.md"},
  {"type": "both_mismatch", "path": "src/main.go", "line": 10, "details": "Tag at line 10: doc=deadbeef@cafebabe scope=12345678", "action": "review docs/auth.md, then hand-edit tag to …", "doc_path": "docs/auth.md", "current_doc_hash": "11223344", "current_scope_hash": "55667788", "new_tag": "[autodoc` + `(deadbeef@11223344, 55667788)]"},
  {"type": "folder_link_suggestion", "path": "pkg/cache", "details": "2 files in 1 folder(s) link doc deadbeef inline; advisory: replace with one pkg/cache/.autodoc", "files": ["pkg/cache/lru.go", "pkg/cache/ttl.go"]}
]
` + "```" + `

**Exit codes:** 0 = clean (folder link suggestions alone never fail), 1 = issues found. The same with ` + "`" + `--json` + "`" + `.

---

## ` + "`auto doc fixed <filepath>`" + `

Recalculate and write the hash for a single Markdown doc file. Also updates the search index if one exists.

**Accepted inputs:** auto doc fixed accepts Markdown docs and .autodoc files only, inside the repository. Anything else (source, data or binary files, paths outside the repo) is refused before anything is written: exit 1, nothing on stdout (also with ` + "`" + `--json` + "`" + `), the file untouched. Inline tags in source files are refreshed by hand, so for each ` + "`" + `[autodoc` + `(...)]` + "`" + ` tag in a refused file the error prints ` + "`" + `<path>:<line>  edit tag to <new tag>` + "`" + `, names the covering ` + "`" + `<folder>/.autodoc` + "`" + ` if any, and ends with "then rerun: auto doc fix". Workflow: review the doc against the change → edit the doc if needed → auto doc fixed <doc.md> → refresh links → rerun auto doc fix until clean.

**Hash algorithm:** Sort frontmatter keys alphabetically (excluding ` + "`hash`" + ` and ` + "`id`" + `), concatenate values, append body, take first 8 chars of MD5 hex digest.

**JSON output (` + "`--json`" + `):**
` + "```json" + `
{"path": "docs/auth.md", "oldHash": "aabbccdd", "newHash": "11223344"}
` + "```" + `

**Folder link files:** ` + "`auto doc fixed <folder>/.autodoc`" + ` rewrites every tag in the file to the linked doc's current hash and the folder's current scope hash — running it acknowledges the docs were reviewed against the folder's code. Tags whose doc id is unknown, and malformed lines, are left untouched and reported (exit 1); the other tags are still refreshed.

` + "```json" + `
{"path": "pkg/cache/.autodoc", "updated": [{"line": 1, "docId": "deadbeef", "oldTag": "[autodoc` + `(deadbeef@00000000, 00000000)]", "newTag": "[autodoc` + `(deadbeef@11223344, 55667788)]"}]}
` + "```" + `

**Exit codes:** 0 on success, 1 if the input is refused, or a folder link file has unknown doc ids or malformed lines.

---

## ` + "`auto doc agents`" + `

Insert auto-generated documentation indexes into agent memory files (AGENTS.md, CLAUDE.md).

**Behavior:**
- Each doc is assigned to the nearest ancestor directory containing a configured agent file
- If both AGENTS.md and CLAUDE.md exist at that level, both are updated
- Content is placed between ` + "`<!-- autodoc: start -->`" + ` / ` + "`<!-- autodoc: end -->`" + ` markers
- If no markers exist, block is appended

**JSON output (` + "`--json`" + `):** Array of updated file paths.

**Exit codes:** 0 on success.

---

## ` + "`auto doc search reindex`" + `

Build or rebuild the full-text BM25 search index from all discovered docs.

**Index location:** ` + "`.auto/doc/index/`" + `

**Indexed fields:** path, title, summary, headings (H1-H3), body (markdown-stripped).

**Behavior:** Removes stale entries not in current discovery set. Idempotent.

**Exit codes:** 0 on success.

---

## ` + "`auto doc search keyword <query>`" + `

Run a BM25 keyword search against the index. Always returns JSON.

**Output:**
` + "```json" + `
[
  {"score": 2.34, "path": "docs/auth.md", "title": "Auth", "summary": "Auth guide", "snippet": "...matching text..."}
]
` + "```" + `

**Limit:** Top 10 results by relevance score.

**Exit codes:** 0 on success.

---

## ` + "`auto doc doctor`" + `

Check configuration health and report problems with remediation hints.

**Checks:**
1. Global config (` + "`~/.auto/doc/settings.json`" + `)
2. Host config (` + "`~/.auto/host.json`" + `)
3. Project config (` + "`.auto/doc/settings.json`" + `) — validates JSON syntax
4. Docs directory exists
5. Search index exists

**Text output:** Pass/fail per check with remediation hint on failure.

**JSON output (` + "`--json`" + `):**
` + "```json" + `
[
  {"check": "global_config", "status": "pass", "message": "/home/user/.auto/doc/settings.json"},
  {"check": "search_index", "status": "fail", "message": ".auto/doc/index not found. Run ` + "`" + `auto doc search reindex` + "`" + ` to create it."}
]
` + "```" + `

**Exit codes:** 0 = all pass, 1 = any check fails.

---

## ` + "`auto doc quickstart`" + `

Output a concise end-to-end tutorial with examples. See ` + "`auto doc quickstart`" + ` for content.

---

## ` + "`auto doc docs`" + `

Output this complete command reference.

---

## Configuration

**Project config:** ` + "`.auto/doc/settings.json`" + `

` + "```json" + `
{
  "docsDir": "./docs",
  "agentFiles": ["AGENTS.md", "CLAUDE.md"],
  "parallelism": 4,
  "ignores": ["draft-*.md"]
}
` + "```" + `

**Global config:** ` + "`~/.auto/doc/settings.json`" + `

` + "```json" + `
{
  "ignores": ["vendor/**"]
}
` + "```" + `

Global ` + "`ignores`" + ` are unioned with project-local ` + "`ignores`" + `.

## Frontmatter Format

` + "```yaml" + `
---
id: "a1b2c3d4"
title: "Document Title"
summary: "One-line summary"
hash: "a1b2c3d4"
---
` + "```" + `

- ` + "`id`" + ` — 8-char hex, auto-assigned by ` + "`fix`" + `
- ` + "`title`" + ` — required, human-readable
- ` + "`summary`" + ` — required, one-line
- ` + "`hash`" + ` — 8-char hex, managed by ` + "`fixed`" + `

## Code-Doc Linking

**Inline tag** — scope is the indented block below the tag (a tag at the top of a file covers the whole file):

` + "```" + `
// [autodoc` + `(docId@docHash, scopeHash)]
` + "```" + `

**Folder link file** — a file named ` + "`.autodoc`" + ` holding one tag per line (` + "`#`" + ` comments allowed). Its scope is every code file in the folder's subtree, recursively: git-tracked plus untracked-but-not-ignored files, minus the same exclusions as the tag scanner (` + "`.md`" + `/` + "`.json`" + `/` + "`.yaml`" + `/etc., ` + "`_test.go`" + `, ` + "`vendor/`" + `, ` + "`testdata/`" + `, ` + "`node_modules/`" + ` …) and minus other ` + "`.autodoc`" + ` files. The scope hash covers each file's path and content (inline tags stripped, CRLF normalised), so adding, removing, renaming or editing a file marks the link stale. Nested ` + "`.autodoc`" + ` files are independent: files below a child count toward both.

Use a folder link when several files in a folder link the same doc — edits and doc changes then touch one line instead of one tag per file. Place it in the lowest folder that covers the files. Inline tags and folder links may coexist.

Migration: create ` + "`<folder>/.autodoc`" + ` with ` + "`[autodoc` + `(<docId>@00000000, 00000000)]`" + `, delete the inline tags for that doc under the folder, run ` + "`auto doc fixed <folder>/.autodoc`" + `.

Two-way freshness: ` + "`fix`" + ` detects when doc or code changes, reports the specific drift type, and provides exact remediation steps. ` + "`auto doc graph`" + ` reports folder links with ` + "`link_type: folder_to_doc`" + `.
`
