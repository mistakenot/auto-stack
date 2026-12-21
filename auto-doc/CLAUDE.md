# autodoc

CLI tool for helping AI coding agents find, navigate and use documentation inside a repository. Built in Go (latest stable), compiled to a single binary.

Doc files are markdown with YAML frontmatter containing `id`, `title`, `summary`, `read_when`, and `hash` keys.
By default, `auto doc` discovers docs recursively across the repo:
- find directories named `docs`
- include `.md` files recursively under each

`docsDir` is still honored as a compatibility inclusion root, even when not named `docs`.

---

## Configuration

`.auto/doc/settings.json` in the repo root. If absent, all values use defaults. The `init` command creates the `.auto/doc/` directory and bootstraps `~/.auto/settings.json` if needed.

```json
{
  "docsDir": "./docs",
  "agentFiles": ["AGENTS.md", "CLAUDE.md"],
  "parallelism": 4,
  "ignores": [],
  "agentIndexIgnores": ["docs/tasks/*", "docs/experiments/*", "docs/epics/*", "docs/spikes/*"]
}
```

| Key                 | Default                                                          | Description                          |
|---------------------|------------------------------------------------------------------|--------------------------------------|
| `docsDir`           | `"./docs"`                                                       | Compatibility docs root to always include |
| `agentFiles`        | `["AGENTS.md", "CLAUDE.md"]`                                     | Agent memory files to update         |
| `parallelism`       | `4`                                                              | Number of parallel groups for `fix`  |
| `ignores`           | `[]`                                                             | Glob patterns excluded from **all** commands (discovery, `tree`, `stale`, `fix`, `search`, agent index). Use for docs that should never be tracked. |
| `agentIndexIgnores` | `["docs/tasks/*", "docs/experiments/*", "docs/epics/*", "docs/spikes/*"]` | Glob patterns excluded from the **agent index only** (`agents`). These ephemeral planning trees stay freshness-tracked by `tree`/`stale`/`fix` but don't bloat `CLAUDE.md`/`AGENTS.md`. Omit the key for defaults; set `[]` to disable. |

---

## Frontmatter Format

```yaml
---
id: "a1b2c3d4"
title: "Getting Started"
summary: "Setup instructions for new users"
read_when: "onboarding new team members"
hash: "deadbeef"
---
```

- **`id`** — Stable 8-char hex document identifier used by `[autodoc(...)]` code references
- **`title`** — Human-readable document title
- **`summary`** — One-line summary of the document's content
- **`read_when`** — Short sentence describing when an agent should read this document (not included in content hash)
- **`hash`** — Current 8-char content hash for the document, updated with `auto doc fixed`

---

## CLI Commands

### `auto doc init`

Initializes a project for `auto doc`:

1. Create `.auto/doc/settings.json` with defaults (if it doesn't exist)
2. Create `./docs` directory (if it doesn't exist)
3. Create `~/.auto/settings.json` with current host info if it doesn't exist yet
4. Run `auto doc tree` to show current state
5. If files are missing correct frontmatter, advise the user to run `auto doc fix`

### `auto doc tree`

Pretty-prints all doc files with title and summary in tree format.

```
./
├── docs/
│   ├── getting-started.md — "Getting Started" — Setup instructions for new users
│   └── architecture.md — "Architecture" — Overview of system design and components
└── services/
    └── payments/
        └── docs/
            └── endpoints.md — "API Endpoints" — List of available endpoints
```

`auto doc tree` always shows a single unified repo-root view.
Git submodule docs are excluded by default.

### `auto doc stale`

Lists files where `hash` doesn't match the computed hash, or files missing frontmatter / required keys, and counts code-doc link issues (`N link issue(s); run auto doc fix for details`, on stderr). A quick check; `auto doc fix` says what to do.

Same tree format as `auto doc tree`, but displays **Stale** in red instead of the summary.
Paths are repo-relative in the unified repo-root tree. Link counting needs a git work tree and is skipped outside one.

| Exit Code | Meaning                                   |
|-----------|-------------------------------------------|
| `0`       | No stale docs and no link issues          |
| `1`       | Stale docs or link issues found (also with `--json`) |

### `auto doc agents`

Inserts documentation indexes into agent memory files.

**Behavior:**

1. Discover all docs recursively using the same set as `tree`/`stale`/`fix`/`search reindex`.
2. For each doc, find the nearest ancestor directory that contains one or more configured agent files.
3. If multiple configured agent files exist at that nearest level (for example both `AGENTS.md` and `CLAUDE.md`, or one symlinked to the other), update all of them with the same generated index block.
4. If no ancestor owner exists, use existing root-level configured files; if none exist, create root fallback owner (`agentFiles[0]`).
5. Look for the `autodoc: start` / `autodoc: end` HTML marker comments (written out in full in the generated block; never quote them literally in prose, or `agents` treats the quote as the block).
6. Replace content between markers with the generated block. If no markers exist, append to end of file.

**Generated block structure:**

```markdown
(start marker comment)
## Documentation Index

*Auto-generated by `auto doc`. Do not edit manually.*

- Run `auto doc quickstart` before first use to learn the workflow.
- Search docs with `auto doc search keyword <query>`.
- Check doc and code-doc link freshness: run `auto doc fix` and follow each entry's action (`auto doc fixed` takes Markdown docs and .autodoc files only).
- Link code to docs with `[autodoc()]` tags, or one `.autodoc` file per folder — run `auto doc quickstart` for details.

- [Architecture](docs/architecture.md): Overview of system design
- [Getting Started](docs/getting-started.md): Setup instructions

**api**

- [Authentication](docs/api/auth.md): How to authenticate API requests
- [API Endpoints](docs/api/endpoints.md): List of available endpoints

**guides**

- [Setup Guide](docs/guides/setup.md): How to set up the project
(end marker comment)
```

The index follows llms.txt conventions: each entry is a markdown link with the summary as description. Files are grouped under **bold** parent directory headers and sorted by filename within each group. Paths are repo-relative and collision-free across multiple docs roots.

### `auto doc fix`

Lists every issue as ONE self-contained line, `<LABEL> <location>  → <action>`, because agents read it through `grep`, `head` and `tail` (epic auto-0bna usage data). Labels: `DAMAGED`, `DOC STALE`, `LINK STALE`, `LINK ORPHANED`, `LINK ERROR`; `grep STALE` is the whole to-do list. Detail lines (`why:`, a ready-to-run `diff:`) may follow but are never needed to act.

1. Assigns missing doc ids (8-char hex).
2. Reports non-Markdown files damaged by an older `fixed` (front matter block at the top) with the repair.
3. One `DOC STALE` line per doc needing attention (missing front matter, stale hash, default title, empty summary/read_when), ending `run: auto doc fixed <doc>`. Above 5 docs, a sub-agent grouping hint (`parallelism` groups).
4. Validates `[autodoc(...)]` inline tags, Markdown-embedded tags and `.autodoc` folder links. Stale links are grouped under one `REVIEW <doc>` header per doc. Inline tags: `hand-edit tag to <full new tag> (do not run auto doc fixed on this file)`, in all three mismatch states. `.autodoc`: `run: auto doc fixed <folder>/.autodoc`. If the linked doc is itself stale, the entry says to fix the doc first and rerun.
5. Advisory folder link suggestions (never failing): one summary line; the full list in `--json`.
6. Footer, always the last 4 lines: counts, the workflow, what `fixed` accepts, `Guide: auto doc quickstart`.

The workflow every surface states (`commands.WorkflowLine`): review the doc against the change → edit the doc if needed → `auto doc fixed <doc.md>` → refresh links (hand-edit inline tags to the printed tag; `auto doc fixed <folder>/.autodoc`) → rerun `auto doc fix` until clean.

Exit 0 when clean, 1 with issues — also with `--json`, whose entries carry repo-relative `path`, `line`, `action`, `command` (docs, `.autodoc`), `doc_path`, `current_doc_hash`, `current_scope_hash`, `new_tag` (inline tags). Text output is pinned by the golden file `e2e/testdata/golden/fix_text.golden` (regenerate with `go test ./e2e -run TestE2EFixTextGolden -update`).

### `auto doc fixed <doc.md | folder/.autodoc>`

Accepts Markdown docs and `.autodoc` files only, inside the repository (`internal/commands/fixed_guard.go`, checked before any write). For a doc, recalculates and writes the 8-char content hash. Given a `.autodoc` folder link file, rewrites every tag in it to the current doc hash and folder scope hash.

Anything else is refused (exit 1, nothing on stdout, file byte-identical). Inline tags stay hand-edited, so the refusal prints `<path>:<line>  edit tag to <new tag>` for each tag in the file, names a covering `.autodoc`, and ends with "then rerun: auto doc fix". Writes preserve line endings.

---

## Code-Doc Links

- **Inline tag** — `[autodoc(docId@docHash, scopeHash)]` in a code comment; scope is the indented block below it.
- **Folder link file** — `.autodoc` in any folder, one tag per line, `#` comments allowed. Scope is every code file in the folder's subtree (recursive), minus the scanner's exclusions (`.md`/data files, `_test.go`, `vendor/`, `testdata/`, git-ignored) and other `.autodoc` files. The hash covers paths + contents, so add/rename/delete also stale the link. Refresh with `auto doc fixed <folder>/.autodoc`.
- Tag scanning and folder scopes both read git-tracked **and** untracked-but-not-ignored files, so a new tag or `.autodoc` is checked before it's staged.
- Implementation: `internal/linkscan/folder.go` (parse + scope hash), `internal/commands/fixed_folder.go` (`fixed`), `internal/commands/folder_suggest.go` (migration hint). `auto-graph` expands folder links to one edge per covered file.

---

## Build

After any code change, run all tests then run `make install` from the repo root to rebuild and install the single `auto` binary to `~/.local/bin/auto` (the doc tool ships as `auto doc`).

## Testing

Comprehensive unit tests. Each test fixture creates its own temporary workspace with doc files, runs commands, asserts output, and tears down on completion.

<!-- autodoc: start -->
## Documentation Index

*Auto-generated by `autodoc`. Do not edit manually.*

- Run `auto doc quickstart` before first use to learn the workflow.
- Search docs with `auto doc search keyword <query>`.
- Check doc and code-doc link freshness: run `auto doc fix` and follow each entry's action (`auto doc fixed` takes Markdown docs and .autodoc files only).
- Link code to docs with `[autodoc()]` tags, or one `.autodoc` file per folder — run `auto doc quickstart` for details.

**auto-doc/docs**

- [autodoc Implementation Plan](auto-doc/docs/PLAN.md): Step-by-step TDD implementation plan for the autodoc CLI: commands, config, frontmatter, and BM25 search. Read when: implementing autodoc CLI features using test-driven development
- [BM25 Keyword Search](auto-doc/docs/bm25-search.md): Full-text keyword search over docs using BM25 scoring via Bluge. Read when: implementing full-text search indexing for documentation
- [Feedback](auto-doc/docs/feedback.md): Agent feedback loops for tracking which docs were useful during tasks. Read when: implementing feedback systems to track documentation usage by agents
- [Full Text Search](auto-doc/docs/indexing.md): Research notes on BM25 search implementation using Bluge. Read when: researching search indexing strategies and BM25 implementation approaches
- [Markdown-Embedded Autodoc Tags Technical Design](auto-doc/docs/markdown-embedded-tags-tech-design.md): Technical design for dropping [autodoc()] links inside any markdown file as HTML comments, with header-depth-based scope selection for freshness checks across doc-to-doc dependencies. Read when: implementing two-way freshness links between documentation files
- [Recursive Docs Discovery Technical PRD](auto-doc/docs/recursive-docs-discovery-tech-design.md): Technical PRD for autodoc to discover all `docs` directories recursively and index markdown files recursively under each. Read when: implementing recursive documentation discovery across monorepo structures
- [Semantic Search](auto-doc/docs/semantic-search.md): Research notes on semantic search using hugot and Go-native embeddings. Read when: exploring semantic search and embedding-based retrieval for documentation
- [Two-Way Freshness End-to-End Guide](auto-doc/docs/two-way-freshness-guide.md): Walkthrough of the full lifecycle for keeping docs and code in sync using autodoc two-way freshness links. Read when: using two-way freshness links to keep documentation and code synchronized
- [Two-Way Freshness Review](auto-doc/docs/two-way-freshness-review.md): Edge case analysis and user-perspective review of the two-way freshness design covering tag parsing, duplicate IDs, and scope hashing. Read when: reviewing edge cases and user experience in two-way freshness implementation
- [Two-Way Freshness: Technical Solution](auto-doc/docs/two-way-freshness-solution.md): Implementation details for two-way code-doc freshness checks in autodoc. Read when: implementing two-way freshness checking between code and documentation
- [Two-Way Freshness Technical Design](auto-doc/docs/two-way-freshness-tech-design.md): Technical design for implementing two-way freshness between docs and code tags in autodoc. Read when: designing two-way freshness mechanisms for documentation and code
- [Two-Way Freshness](auto-doc/docs/two-way-freshness.md): Design for bidirectional hash-based links between code and docs to detect and fix drift in either direction. Read when: understanding bidirectional code-documentation freshness and drift detection
- [Autodoc v1 Changes](auto-doc/docs/v1-changes.md): Gap analysis between user journey vision and current autodoc, with changes needed for v1. Read when: planning autodoc v1 release and implementation phases

**auto-doc/docs/features**

- [Doc Tags and List Filtering Requirements](auto-doc/docs/features/requirements.md): Requirements for adding frontmatter tags and tag-based list/filter output in autodoc. Read when: adding document tagging and filtering functionality to autodoc
<!-- autodoc: end -->
