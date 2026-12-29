---
hash: "84c1fd77"
id: "8e0b15ba"
read_when: "parsing Codex session files, deciding what an ETL should read from ~/.codex, integrating Codex hooks, or launching Codex non-interactively"
summary: "Reference for the OpenAI Codex CLI home directory (~/.codex): every file and directory, the rollout session JSONL format, the SQLite stores, hooks configuration and trust, and the codex exec contract, with parser rules for ingesting Codex Sessions."
title: "Codex Home Directory Reference"
---

# Codex Home Directory Reference

Reference for the on-disk layout of the OpenAI Codex CLI home directory, `$CODEX_HOME` (default `~/.codex`). The Claude Code counterpart is [claude-project-files-schema.md](claude-project-files-schema.md).

## Capture details

| | |
|---|---|
| Captured | 2026-12-21 |
| Installed CLI | `codex-cli 0.164.0` |
| Installed app-server daemon | 0.179.0 (self-updates separately from the CLI) |
| Source read | `openai/codex` at commit `e22a98b` (2026-12-21), newer than both installed binaries |
| Session corpus examined | Rollout files written by CLI versions 0.115 to 0.164 |

How to read this document:

- **Observed** facts come from one Codex home directory and from `--help` output. Proportions are given only to show relative frequency.
- **Source** facts come from reading the Rust source, cited as paths under `codex-rs/`. They describe the behaviour at `e22a98b`, which can differ from what wrote older files.
- Most of this was captured without launching Codex. A short live check with `codex exec` on 0.164.0 then confirmed the points listed under [Live check](#live-check-on-01640).
- The SQLite schemas and several directories are Codex internals and change often. See [Stability](#stability).

## Layout at a glance

| Path | Purpose | Kind | Ingest or orchestrate? |
|---|---|---|---|
| `sessions/` | Rollout files, one JSONL per thread | State | Ingest: the source of truth |
| `archived_sessions/` | Archived rollouts (absent until something is archived) | State | Ingest if present |
| `state_5.sqlite` | Thread metadata index built from rollouts | State | Optional enrichment, read-only |
| `thread_history_1.sqlite` | Paged projection of some rollouts | State | Skip |
| `logs_2.sqlite` | Diagnostic tracing, about 10 days | State | Skip |
| `goals_1.sqlite`, `memories_1.sqlite`, `queue_1.sqlite` | Thread goals, memory pipeline, queued inputs | State | Skip unless those features are used |
| `history.jsonl` | The user's typed prompts | State, sensitive | Not needed when rollouts are read |
| `session_index.jsonl` | Thread names | State | Fallback for names |
| `config.toml` | User config, project trust, hook trust hashes | State, may hold secrets | Orchestrate; never copy wholesale |
| `auth.json` | Credentials | Secret | Never read or copy |
| `hooks.json` | User-level hook declarations | State | Orchestrate |
| `rules/` | Exec policy rules (`*.rules`, Starlark) | State | Orchestrate |
| `skills/` | Bundled system skills and (deprecated) user skills | State | Orchestrate |
| `memories/` | Memory feature artifacts, when enabled | State, sensitive | Ingest only deliberately |
| `thread-writer-locks/` | One lock file per thread being written | Runtime | Orchestrate: live-thread signal |
| `app-server-control/`, `app-server-daemon/` | Daemon socket, pid files, stderr logs | Runtime | Orchestrate: liveness |
| `packages/` | Self-managed binary releases | Cache | Ignore; the bulk of the disk use |
| `plugins/`, `.tmp/`, `cache/` | Installed plugins, plugin checkouts, catalogs | Cache | Ignore |
| `tmp/`, `shell_snapshots/`, `log/` | Per-process scratch, shell snapshots, text logs | Ephemeral | Ignore |
| `tui-*` directories | Per-thread TUI hints | Runtime | Ignore |
| `models_cache.json`, `version.json` | Model list cache, update-check cache | Cache | Ignore |
| `installation_id`, `.sandbox_migration`, `.personality_migration`, `.hook-trust/`, `.sqlite-maintenance.lock` | Ids, one-shot markers, locks | Marker | Ignore |

Size: `packages/` dominates, since each binary release is several hundred MB; `sessions/` is small by comparison.

## Session files: `sessions/`

### Location and naming

```
$CODEX_HOME/sessions/{YYYY}/{MM}/{DD}/rollout-{YYYY-MM-DDThh-mm-ss}-{thread_id}.jsonl
```

- The date path and the timestamp in the name use **local time** (`rollout/src/recorder.rs`).
- The id in the name equals `session_meta.id` inside the file (true for every examined file).
- A reverted thread is written as `..._{rollout_id}.jsonl`. Source only; not observed.
- Files can be zstd-compressed to `.jsonl.zst` (`rollout/src/compression.rs`). None observed.
- Sessions always live under `$CODEX_HOME`; no setting relocates them.

### Lifecycle

- The file is created on the first persisted line, not at process start.
- Each line is one `write_all` followed by a flush. A reader of a live file can still meet a torn final line; on reopen Codex appends a newline after one, so a torn line can end up mid-file. None observed.
- **Resume appends to the same file** with no new `session_meta`. One file can hold several runs separated by time gaps.
- Fork creates a new file. Source only.
- A thread being written holds `thread-writer-locks/{thread_id}.lock`.

### Line envelope

Every line is one JSON object (`RolloutLine`, `history/src/lib.rs`; wire enum `RolloutItemWire`, `history/src/rollout_payload.rs`):

```
{ "timestamp": "<UTC, ms>", "type": "<line type>", "payload": { ... }, "ordinal"?: <int>, "metadata"?: { ... } }
```

- `timestamp` is taken at write time and never went backwards in the corpus.
- `ordinal` exists only in paginated-history files, contiguous from 0.

| `type` | Share of lines | Contents |
|---|---|---|
| `response_item` | 67% | The conversation: messages, tool calls and outputs, reasoning |
| `event_msg` | 30% | Turn lifecycle, token counts, command and patch results |
| `turn_context` | 2% | Per-turn settings |
| `session_meta` | one per file, always line 1 | Thread identity |
| `token_usage_record` | under 1% (CLI 0.153+) | Per-response token usage |
| `world_state` | under 1% (CLI 0.143+) | `{full, state}` environment state |
| `compacted` | rare | `{message, replacement_history[]}` |

Defined in source, not observed: `dynamic_tools_updated`, `inter_agent_communication`, `retained_context`, `security_risk_score`, `realtime_item`. Which items are persisted is decided in `rollout/src/policy.rs`.

### `session_meta`

`SessionMeta` (`protocol/src/protocol.rs`), plus a `git` object on the line.

| Field | Notes |
|---|---|
| `id` | Thread id |
| `session_id` | Id of the root thread. Absent in older files: fall back to `id` |
| `timestamp`, `cwd`, `cli_version` | |
| `originator` | `codex-tui`, `codex_exec`, `codex_cli_rs` |
| `source` | String (`cli`, `exec`, `vscode`) or a Subagent object, below |
| `model_provider` | Provider only; the model name is in `turn_context` |
| `git` | `{commit_hash, branch, repository_url}`. Treat `repository_url` as possibly credential-bearing and normalize it |
| `history_mode` | `legacy` or `paginated` |
| `agent_nickname`, `agent_role` | Set for Subagents |
| `base_instructions`, `context_window`, `thread_source`, `runtime_workspace_roots`, `creator_*` | |

Subagent link:

```
"source": { "subagent": { "thread_spawn": { "parent_thread_id": "...", "depth": 1, "agent_nickname": "...", "agent_role": "..." } } }
```

Source also defines `forked_from_id`, `parent_thread_id`, `history_base` and `subagent_history_start_ordinal`; none observed.

### `turn_context`

One per turn (`protocol/src/protocol.rs`): `turn_id`, `cwd`, `model`, `effort`, `approval_policy` (string or `{granular: {...}}`), `sandbox_policy.type` (`read-only`, `workspace-write`, `danger-full-access`), `permission_profile`, `collaboration_mode`, `summary`, `personality`, `current_date`, `timezone`. Older files also carry `user_instructions` and `truncation_policy`.

`task_started`, `turn_context` and `task_complete` share a `turn_id`.

### `response_item`

`ResponseItem` (`protocol/src/models.rs`). `payload.type` values, most frequent first:

| `payload.type` | Fields |
|---|---|
| `function_call` | `name`, `namespace?`, `arguments` (a JSON **string**), `call_id` |
| `function_call_output` | `call_id`, `output` |
| `reasoning` | `encrypted_content`; `summary` empty and `content` null in every observed item |
| `message` | `role`, `content[]`, `phase?` |
| `custom_tool_call` | `name`, `input` (raw text, not JSON), `status`, `call_id` |
| `custom_tool_call_output` | `call_id`, `output` |
| `web_search_call` | `action` (`search`, `open_page`, `find_in_page`); no `call_id` |
| `tool_search_call`, `tool_search_output`, `additional_tools` | Rare |

- Calls and outputs join on `call_id`. Every observed call had exactly one output, and the call came first.
- Output is usually a string. It can also be an array of `{type: "input_text"}` parts, or a JSON string `{"output": ..., "metadata": {"exit_code", "duration_seconds"}}`.

Messages:

| `role` | Content part type | Meaning |
|---|---|---|
| `user` | `input_text` | Real input **or** injected context (see below) |
| `developer` | `input_text` | Always harness content |
| `assistant` | `output_text` | `phase` is `commentary` or `final_answer` |

No `system` role was observed. Source also defines `input_image` and `input_audio` parts.

### `event_msg`

| `payload.type` | Key fields |
|---|---|
| `token_count` | `info{total_token_usage, last_token_usage, model_context_window}` (`info` may be null), `rate_limits` |
| `agent_message` | `message`, `phase` (legacy files) |
| `user_message` | `message`, `images`, `local_images` (legacy files) |
| `task_started` | `turn_id`, `model_context_window`, `started_at?` |
| `task_complete` | `turn_id`, `last_agent_message`, `duration_ms?`, `time_to_first_token_ms?` |
| `turn_aborted` | `reason` (only `interrupted` observed) |
| `exec_command_end` | `call_id`, `command`, `cwd`, `exit_code`, `duration{secs,nanos}`, output fields. No longer persisted by current source |
| `patch_apply_end` | `call_id`, `success`, `changes{<absolute path>: {type: add\|delete\|update, unified_diff, move_path}}` |
| `item_completed` | `turn_id`, `item{type: UserMessage \| AgentMessage \| Reasoning \| CommandExecution \| FileChange \| Extension}` (paginated files) |
| `web_search_end`, `mcp_tool_call_end` | `call_id`, query or invocation, result |
| `context_compacted`, `thread_settings_applied`, `error` | |

### Token usage

`TokenUsage` (`protocol/src/protocol.rs`): `input_tokens`, `cached_input_tokens`, `cache_write_input_tokens` (newer files), `output_tokens`, `reasoning_output_tokens`, `total_tokens`.

- `token_count.info.total_token_usage` is **cumulative for the thread**. Take the last value; never sum.
- `token_usage_record` gives per-response usage: `{thread_id, turn_id, session_id, response_id, usage, turn_token_usage, thread_token_usage}`.

### Tools

| Tool | Kind | Arguments |
|---|---|---|
| `exec_command` | function | `cmd`, `workdir?`, `yield_time_ms?`, `max_output_tokens?`, `sandbox_permissions?`, `justification?`, `tty?` |
| `apply_patch` | custom | Raw patch text |
| `exec` | custom ("code mode") | JavaScript that calls `tools.exec_command`, `tools.apply_patch`, and others |
| `write_stdin` | function | `session_id` (number), `chars?`, `yield_time_ms` |
| `update_plan` | function | `plan[]`, `explanation?` |
| `spawn_agent`, `wait_agent`, `close_agent` | function, namespace `multi_agent_v1` | `agent_type`, `message`, ... / `targets[]`, `timeout_ms` / `target` |
| `request_user_input` | function | |
| `mcp__<server>__<tool>` | function | Per tool |

`exec_command` was by far the most used tool, then `apply_patch`, then code-mode `exec`.

`exec_command` output is a text header, then the output:

```
Command: ...
Chunk ID: ...
Wall time: ...
Process exited with code N        (or: Process running with session ID N)
Original token count: ...
Output:
...
```

Code-mode `exec` output begins `Script completed` or `Script failed`. Commands and patches made inside the script are not separate tool calls, so they must be extracted from the script text or from `item_completed` events.

### `apply_patch` grammar

From `apply-patch/src/parser.rs`:

```
*** Begin Patch
[*** Environment ID: X]
*** Add File: <path>          followed by "+" lines
*** Delete File: <path>
*** Update File: <path>
[*** Move to: <new path>]
@@ <context>
 / + / - lines
[*** End of File]
*** End Patch
```

The parser has a lenient mode that trims whitespace and accepts heredoc-wrapped patches. To extract paths without a full parse:

```
^\*\*\* (Add|Delete|Update) File: (.+)$
^\*\*\* Move to: (.+)$
```

### Injected content

Not every `user` message is something a person typed.

- Every `developer` message is harness content (permissions, skills and apps instructions, base prompt).
- A `user` text part is injected when it starts with one of: `<environment_context>`, `# AGENTS.md instructions for`, `<skill>`, `<recommended_plugins>`, `<turn_aborted>`, `<subagent_notification>`, `<user_shell_command>`, `<user_instructions>`. The authoritative list is in `core/src/context/contextual_user_message.rs`.
- Newer files tag each part in `internal_chat_message_metadata_passthrough.content_item_kinds`: `user.text` is real input; kinds such as `agents_md.instructions` and `environments.environment_context` are injected.

### Format generations

| CLI version | Change |
|---|---|
| 0.115 to 0.143 | Legacy: `user_message` / `agent_message` events, `patch_apply_end`, `web_search_end` |
| 0.143 | `world_state` lines appear |
| 0.151 | `history_mode: paginated` and `ordinal`; `item_completed` replaces the user and agent message events; most tool calls go through code-mode `exec` |
| 0.153 | `token_usage_record` lines |
| 0.164 | `additional_tools` items |

A parser must handle both the legacy and the paginated generation, and fixtures should include each.

### Ids

| Id | Where | Meaning |
|---|---|---|
| Thread id | `session_meta.id`, file name | One rollout file |
| Session id | `session_meta.session_id` | The root thread's id, shared by its Subagents |
| `turn_id`, `root_turn_id` | Turn events, `turn_context` | One turn |
| `call_id` | Tool calls and outputs | Joins a call to its output |
| `response_id` | `token_usage_record` | One model response |

### Parser rules

1. Read line by line. Skip a line that fails to parse; do not abort the file. Accept `.jsonl.zst`.
2. The first `session_meta` defines the Session. Use `session_id`, falling back to `id`.
3. The parent link is `source.subagent.thread_spawn.parent_thread_id`, else `parent_thread_id` or `forked_from_id`.
4. Dispatch on `type`, then `payload.type`. Ignore unknown values without failing.
5. Build Messages from `response_item` of type `message` only. The `user_message` and `agent_message` events and the `item_completed` user and agent items duplicate them.
6. Treat `developer` messages as system content. Treat a `user` message as real only if no part matches an injected prefix, or `content_item_kinds` contains `user.*`.
7. Concatenate `input_text` and `output_text` parts. Use `phase` to tell `final_answer` from `commentary`.
8. Join calls to outputs on `call_id`. Parse `function_call.arguments` as JSON; `custom_tool_call.input` is raw text.
9. Exit code, in order of preference: `exec_command_end.exit_code`, `item_completed` `CommandExecution`, the output JSON `metadata.exit_code`, the `Process exited with code N` header line.
10. File paths: `patch_apply_end.changes` keys or `FileChange.changes`, else the patch headers in the `apply_patch` input or in patch text inside code-mode scripts. The shared extractor `auto-shared/applypatch` reads both (`Parse`, `ScriptPatches`); use it rather than a local regex.
11. Model, effort, approval and sandbox come from the latest `turn_context` for the turn. `model_provider` comes from `session_meta`.
12. Tokens: prefer `token_usage_record.usage` per response; else the last `token_count.info.total_token_usage`. Skip events whose `info` is null.
13. Do not ingest `compacted.replacement_history` as Messages: it restates earlier history. Record a compaction marker.
14. A turn runs from `task_started` to `task_complete` or `turn_aborted`, keyed by `turn_id`. A file may end mid-turn.
15. Reasoning text is not available: items carry only encrypted content.

## SQLite stores

All are owned by the `codex-state` crate; file names are constants in `state/src/sqlite.rs`. The numeric suffix is a schema generation: a breaking change ships as a new file name, and ordinary changes are additive migrations. `CODEX_SQLITE_HOME` or the `sqlite_home` setting moves them out of `$CODEX_HOME`.

Open them read-only. They run in WAL mode and may be in use by a live process.

### `state_5.sqlite`: thread metadata index

| Table | Contents |
|---|---|
| `threads` | One row per thread: `id`, `rollout_path`, created and updated times, `source`, `model_provider`, `model`, `reasoning_effort`, `cwd`, `title`, `name`, `preview`, `first_user_message`, `sandbox_policy`, `approval_mode`, `tokens_used`, `archived`, `archived_at`, git sha, branch and origin URL, `cli_version`, agent nickname and role, `memory_mode`, `history_mode`, `is_pinned`, section and project fields, `originator` |
| `thread_spawn_edges` | Parent to child thread links with a status |
| `thread_read_receipts`, `thread_sections`, `backfill_state` | UI state and backfill progress |

- It is an index, not the source of truth: most columns can be derived from the rollout.
- It can lag the rollouts: some rollout files had no row, and no row lacked a file.
- **Only here:** `archived` and `archived_at`, `name`, `title`, `preview`, `is_pinned`, sections and projects, spawn-edge status, read receipts.
- The git origin URL column may hold a credential-bearing URL; normalize before storing it anywhere.

### `thread_history_1.sqlite`: paged projection

Tables `thread_items`, `thread_turns`, `thread_history_projection_state`. It holds items only for threads in `paginated` history mode (a small minority of threads when captured), each row pointing back to an ordinal and byte offsets in the rollout. It cannot replace parsing the JSONL.

Source describes a feature, off by default, that rewrites legacy rollouts into paginated form (`rollout_migration.rs`).

### `logs_2.sqlite`: diagnostic tracing

Process-level log rows with level and target. Retention is 10 days and a 64 MiB budget, with a per-process row cap. Rows carried no thread id when captured. Of little use beyond a weak "a Codex process ran" signal.

### `goals_1.sqlite`, `memories_1.sqlite`, `queue_1.sqlite`

Thread goals, the memory pipeline's stage outputs and jobs, and queued user inputs. All keyed by thread id; all empty when captured.

## Flat files

| File | Line schema | Notes |
|---|---|---|
| `history.jsonl` | `{session_id, ts, text}` | The user's typed prompts. Guarded by an advisory lock, trimmed past `history.max_bytes`. Controlled by `history.persistence = save-all \| none`. Sensitive |
| `session_index.jsonl` | `{id, thread_name, updated_at}` | Append-only; the last line for an id wins |
| `models_cache.json` | `{fetched_at, etag, client_version, identity, models[]}` | Short-lived cache. `identity` was not inspected and may hold account details |
| `version.json` | `{latest_version, last_checked_at, dismissed_version}` | Update-check cache |
| `installation_id` | A UUID | Sent as request metadata |
| `auth.json` | Not opened | Credentials. Mode 600. Never copy |

## Configuration

### `config.toml`

Layer order, lowest to highest (`config/src/loader/mod.rs`): system `/etc/codex`, user `$CODEX_HOME/config.toml`, a profile file `$CODEX_HOME/<name>.config.toml`, a `config.toml` in the working directory, `.codex/config.toml` in ancestor directories, the repo root `.codex/config.toml`, then runtime flags.

Keys that matter to tooling:

| Key | Purpose |
|---|---|
| `model`, `model_reasoning_effort`, `model_provider`, `model_providers` | Model selection |
| `approval_policy`, `sandbox_mode`, `sandbox_workspace_write` | Permissions |
| `profile`, `profiles` | Named setting bundles |
| `projects."<path>".trust_level` | Project trust; gates project config, hooks and `AGENTS.md` |
| `hooks`, `hooks.state."<key>"` | Inline hooks, and per-handler trust hashes |
| `features` | Feature flags, including `hooks` |
| `history.persistence`, `history.max_bytes` | Prompt history |
| `memories` | Memory feature tuning |
| `mcp_servers`, `plugins`, `marketplaces`, `skills` | Extensions |
| `sqlite_home`, `log_dir` | Relocation |
| `notify`, `otel` | Notifications and telemetry |

- **Project layers are loaded but disabled when the project is untrusted.**
- A project config cannot set provider or base-URL keys, `notify`, `profile(s)` or `otel` (a denylist in the loader).
- Both trust prompts and hook trust write to the user `config.toml`, so it is a contended file when many Codex processes run.

### Project instructions

`AGENTS.override.md`, then `AGENTS.md`, then any `project_doc_fallback_filenames`, in each directory from the project root (marked by `.git`) down to the working directory. Skipped entirely for an untrusted project (`core/src/agents_md.rs`).

### Skills

Search roots (`ext/skills/src/host_roots.rs`):

| Root | Scope |
|---|---|
| `.agents/skills` in each directory from the working directory up to the project root | Repo |
| `<project>/.codex/skills` | Repo |
| `~/.agents/skills` | User |
| `$CODEX_HOME/skills` | User, deprecated |
| `$CODEX_HOME/skills/.system` | Bundled with the binary |
| `/etc/codex/skills` | Admin |
| Plugin skill roots | Plugin |

Only `name` (64 characters at most), `description` and `metadata.short-description` are read from `SKILL.md` frontmatter. An optional `agents/openai.yaml` adds interface, dependency and policy settings.

### Exec policy: `rules/`

Starlark `*.rules` files collected from every config layer's `rules/` directory; the default file is `rules/default.rules`. Other files in the directory are ignored.

### Memories: `memories/`

Off by default. When enabled, Codex reads idle rollouts chosen through the state database, extracts per-rollout summaries with a model, and writes `raw_memories.md`, `rollout_summaries/`, `memory_summary.md` and `MEMORY.md` under `memories/`, with a git baseline. These are model-written digests of Sessions and are as sensitive as the Sessions themselves.

## Hooks

### Declaration

`hooks.json` in any config layer's directory: `$CODEX_HOME/hooks.json`, a project's `.codex/hooks.json`, and managed hooks in system requirements. A `[hooks]` table in `config.toml` also works. Layers are appended, so every matching hook runs; nothing overrides.

```json
{ "hooks": { "<Event>": [ { "matcher": "...", "hooks": [ { "type": "command", "command": "...", "timeout": 60 } ] } ] } }
```

- Handler fields: `type` (`command` or `mcp_tool`), `command`, `timeout` (seconds), `async`, `statusMessage`, `onFailure` (`continue` or `block`).
- Unknown top-level keys are rejected.
- Matcher: empty or `*` matches all; a value of only letters, digits, `_` and `|` is an exact-match list; anything else is a regex.

### Events

Fourteen at `e22a98b` (`hooks/src/lib.rs`, `protocol/src/hooks.rs`):

`SessionStart`, `SessionEnd`, `UserPromptSubmit`, `PreToolUse`, `PermissionRequest`, `PostToolUse`, `PreCompact`, `PostCompact`, `PreModelRequest`, `PostModelRequest`, `SubagentStart`, `SubagentStop`, `Stop`, `Interrupt`.

`SessionEnd` and `Interrupt` default to a 1 second timeout, capped at 3; the others default to 600.

### Trust

A project hook runs only when both hold:

1. The project is trusted (`projects."<path>".trust_level`).
2. The **user** `config.toml` has `hooks.state."<absolute hooks file>:<event>:<group>:<handler>".trusted_hash` matching the handler.

The hash is a SHA-256 over the sorted JSON of `{event_name, matcher, hooks: [handler]}`. **Any edit to a handler changes the hash and the hook silently stops running** until it is trusted again. `.hook-trust/` is a separate, legacy baseline for plugin hook files.

For automation, `codex exec --dangerously-bypass-hook-trust` skips the check.

### Payload (stdin)

Common fields: `session_id`, `turn_id`, `transcript_path` (nullable), `cwd`, `hook_event_name`, `model`, `permission_mode`. There is no `thread_id` field.

| Event | Extra fields |
|---|---|
| `PreToolUse` | `tool_name`, `tool_input`, `tool_use_id`, and optionally `agent_id`, `agent_type`, `workspace_roots` |
| `PostToolUse` | The same, plus `tool_response` |
| `SessionStart` | `source` (`startup`, `resume`, `clear`, `compact`, `fork`) |
| `UserPromptSubmit` | `prompt` |
| `Stop` | `stop_hook_active`, `last_assistant_message` |
| `SubagentStop` | `agent_transcript_path` |
| `PreCompact`, `PostCompact` | `trigger` |

Tool shapes:

| Tool | `tool_name` | `tool_input` |
|---|---|---|
| Shell | `Bash` | `{"command": "<command string>"}` |
| File edit | `apply_patch` | `{"command": "<full patch text>"}` |
| MCP | `mcp__<server>__<tool>` | Per tool |
| Subagent spawn | `spawn_agent` | |

`Write` and `Edit` are accepted as matcher aliases but never appear as `tool_name`. File paths for an edit must be parsed from the patch text.

Inside a spawned Subagent, payloads carry `agent_id` (the child thread id) and `agent_type`; `session_id` remains the root Session's. `SessionStart` and `Stop` are replaced by `SubagentStart` and `SubagentStop`.

### Response

Output is validated against a strict schema: unknown fields fail it.

| Result | Effect |
|---|---|
| Exit 0, empty stdout | Allow |
| Exit 2 with text on stderr | Block (`PreToolUse`, `PermissionRequest`, `PostToolUse`, `UserPromptSubmit`, `Stop`) |
| Any other exit code | Failure; fails open unless the handler sets `onFailure: block` |

To deny a tool call from `PreToolUse`:

```json
{ "hookSpecificOutput": { "hookEventName": "PreToolUse", "permissionDecision": "deny", "permissionDecisionReason": "<non-empty>" } }
```

The reason must be non-empty. `{"decision": "block", "reason": "..."}` also works. `hookSpecificOutput.additionalContext` adds context on `PreToolUse`, `PostToolUse`, `SessionStart`, `UserPromptSubmit` and `SubagentStart`.

### Environment

- Hook commands inherit the Codex process environment, minus a restricted list. No Session variable is injected for them.
- Tool subprocesses get `CODEX_THREAD_ID`, `CODEX_SESSION_ID`, `CODEX_TOOL_CALL_ID`, and `CODEX_SANDBOX` variables.

### Live check on 0.164.0

Three short `codex exec --json` runs in a scratch repository, with a project `hooks.json` that logged every payload.

| Point | Result |
|---|---|
| Launch | `codex exec --json ... "<prompt>" </dev/null` runs without hanging |
| Session id | `thread_id` in the first `thread.started` event equals the hook `session_id`; `transcript_path` is set from `SessionStart`, exists, and its name contains the id |
| Hook trust | `--dangerously-bypass-hook-trust` ran a new, untrusted project `hooks.json` |
| Events seen | `SessionStart`, `UserPromptSubmit`, `PreToolUse`, `PostToolUse`, `Stop`, `SessionEnd` (with a `reason` field) |
| Edit payload | `tool_name: "apply_patch"`, `tool_input: {"command": "*** Begin Patch\n*** Add File: <absolute path>\n+...\n*** End Patch"}`. The path in the header was **absolute** |
| Shell payload | `tool_name: "Bash"`, `tool_input: {"command": "<command>"}`; `tool_response` is the output text |
| Deny | A `PreToolUse` hook printing the `permissionDecision: "deny"` object with a reason, exit 0, blocked the edit: no file was written and the model received `Command blocked by PreToolUse hook: <reason>` |
| Hook environment | No `CODEX_*` variable was present. Hooks inherit the launching process's environment, so a Codex started from inside another agent sees that agent's session variables |
| Hooks versus rollout | One code-mode `exec` call in the rollout produced two `PreToolUse`/`PostToolUse` pairs (the patch and the shell command). Hooks see the inner tools; the rollout records one script plus `item_completed` events |
| `--json` items | `agent_message`, `file_change` (`changes[{path, kind}]`), `command_execution` (`command`, `aggregated_output`, `exit_code`, `status`). Warnings arrive as items of type `error` |
| `turn.completed.usage` | `input_tokens`, `cached_input_tokens`, `cache_write_input_tokens`, `output_tokens`, `reasoning_output_tokens` |
| Failure | A run whose turn fails exits 1, with `error` events (reconnect attempts) and `turn.failed` in the stream. A denied edit still exits 0 |

## Non-interactive use: `codex exec`

From `codex exec --help` on 0.164.0.

```
codex exec --json [flags] "<prompt>" </dev/null
```

| Need | How |
|---|---|
| Prompt | Positional argument, or `-` to read stdin. **`-p` is `--profile`, not prompt** |
| Avoid a hang | Redirect stdin: with a prompt given and stdin not a terminal, it reads stdin to end of file |
| Working directory | `-C` / `--cd` |
| Permissions | `-s read-only\|workspace-write\|danger-full-access`, or `--dangerously-bypass-approvals-and-sandbox` |
| Machine-readable events | `--json` |
| Final message to a file | `-o` / `--output-last-message` |
| Structured output | `--output-schema` |
| Other | `-m`, `-c key=value`, `--skip-git-repo-check`, `--ephemeral`, `--ignore-user-config`, `--add-dir` |
| Continue a thread | `codex exec resume [ID \| --last]`, `fork` |

- **The caller cannot choose the Session id.** Read `thread_id` from the first `thread.started` event, then find the rollout by globbing for that id under `sessions/`.
- `--json` event types: `thread.started`, `turn.started`, `turn.completed` (with usage), `turn.failed`, `item.started`, `item.updated`, `item.completed`, `error`.
- Exit code 1 covers a failed or interrupted turn and an error event. An approval request is rejected with a warning and the run continues.

## Running many Codex processes

Processes sharing one home coordinate through:

- a shared app-server daemon over a socket outside the home, with a fallback to an embedded server;
- SQLite WAL mode, with one process elected for maintenance by `.sqlite-maintenance.lock`;
- one exclusive writer lock per thread in `thread-writer-locks/`;
- advisory locks on `history.jsonl` and `session_index.jsonl`;
- install and plugin-sync locks.

Contended files are `history.jsonl`, the SQLite WAL files and `config.toml`.

## What to ingest

1. **Rollout JSONL** (and `.jsonl.zst`). Complete and self-describing.
2. **`state_5.sqlite` `threads`**, read-only, joined on thread id, for names, archived and pinned flags and spawn edges. Tolerate a missing or renamed file, new columns and missing rows.
3. **`session_index.jsonl`** as a fallback for names.
4. Nothing else. Never `auth.json`; not `history.jsonl` or `memories/` without a deliberate decision.

## Upgrade notes: 0.164.0 to 0.179.0

What changes when the CLI moves from the captured version to 0.179.0 (published 2026-12-17), from the published release notes for 0.175.0 to 0.179.0 and the source at `e22a98b`. Release notes for 0.165 to 0.174 were not reviewed, and nothing here was tested by upgrading.

### Version skew is normal

The app-server daemon updates separately from the CLI and can be newer. The SQLite stores are shared, so a newer daemon applies its migrations to them before the CLI is upgraded; older binaries tolerate migrations they do not know.

### Session files

- Existing rollout files are left as they are. The feature that rewrites legacy rollouts into the paginated form (`background_paginated_rollout_migration`) is off by default and under development.
- New Sessions are written in the paginated generation that began at 0.151: no `user_message` or `agent_message` events, `item_completed` instead, most tool calls through code mode. Current source also no longer persists `exec_command_end`.
- Rollout compression to `.jsonl.zst` exists in source; when it triggers was not determined.
- 0.179.0 reuses the thread's initial git snapshot in the rollout header and repairs interrupted thread archives during rollout scans.

### Automation and hooks

| Version | Change | What to do |
|---|---|---|
| 0.175.0 | `-c` / `--config` deprecated and restricted to legacy configuration keys | Use dedicated flags or `config.toml` for other settings |
| 0.175.0 | `codex cloud` and `codex apply` removed; `codex exec --cloud` added | Replace any use of the removed commands |
| 0.175.0 | Plugins can declare hooks in `plugin.json`, using the existing approval flow | Expect another source of hooks |
| 0.177.0 | Hook-controlled shell and patch arguments no longer leak into model metadata | None |
| 0.177.3 | The default model in the bundled catalog changed | Sessions with no model configured record a different model |
| 0.178.0 | `codex exec --json` reports previously missing tool calls, hook prompts and Subagent activity, and labels warnings | A consumer of the event stream must tolerate new event and item types |
| 0.178.0 | `codex exec resume` and `fork` keep the saved model, provider and effort, and append piped input to an explicit prompt | Keep redirecting stdin from `/dev/null` |
| 0.178.0 | Opt-in workspace roots in hook inputs | None; additive |
| 0.179.0 | A sandboxed command retried without sandbox restrictions needs separate approval | Expect more rejected approvals in non-interactive runs that keep the sandbox |
| 0.179.0 | Subagent flags for new local `codex exec` threads | None; additive |

### Check after upgrading

- **Hook trust.** Trust hashes are computed from each handler's content and stored in the user `config.toml`. No change to the hash format was found, but a change would make project hooks stop running silently. Confirm one hook still fires.
- **Disk.** Each standalone release is several hundred MB under `packages/`, and old releases can linger.
- **This document.** Re-capture the version table, and re-check `codex exec --help` for renamed or removed flags.

## Stability

| Surface | Stability |
|---|---|
| Rollout line envelope and `response_item` shapes | Additive across CLI 0.115 to 0.164, with one generation change at 0.151 |
| SQLite schemas | Internal. 64 migrations to `state_5` at capture; the file is renamed on a breaking change |
| Hook payload and response schema | Defined by a strict schema in source; new events have been added |
| `codex exec` flags | Flags have been renamed and removed between versions; check `--help` for the installed version |
| App-server protocol (`thread/list`, `thread/read`) | The documented contract, with exported JSON and TypeScript schemas under `app-server-protocol/schema/`. Not used for this capture |

## Not verified

- Behaviour of the installed 0.164.0 where it differs from the newer source read.
- Whether a hand-written `trusted_hash` is accepted.
- Subagent hook payloads (`agent_id`, `agent_type`), which the live check did not exercise.
- Whether torn lines occur in live rollout files.
- The fork and revert file layout, and whether a Subagent file repeats its parent's context.
- When rollout compression triggers, and how images are externalised.
- Why some rollouts have no row in `state_5.sqlite`.
