# Codex rollout fixtures

Fixtures for the Codex rollout parser. Format reference: `docs/reference/codex-home-reference.md`.

## Scrubbed from real rollouts

Made with `go run ./cmd/codexscrub` (run from `auto-etl/`). The structure, protocol enums, CLI
versions and built-in tool names are real; everything else is replaced.

What still joins:

- Ids are remapped consistently within a fixture, so calls join to outputs, turns keep one id, and
  the Subagent points at its parent. Each fixture has its own id range (the fourth group of the
  UUID), so loading several fixtures together never merges two Sessions.
- A file keeps one placeholder name whether the rollout spelled it relative or absolute, so a patch
  header matches its `patch_apply_end` entry. Paths outside the working directory go under
  `/work/outside/`.
- A command keeps one placeholder (`cmd-N`) wherever it recurs. A command that made a commit
  becomes `git commit scrubbed-N`, since Sessions are linked to commits by that.
- Timestamps are shifted by one constant per fixture to start at 2026-01-01, so order, gaps and
  durations are real.

What does not survive: git remote, branch and commit hash (placeholders, the same in every fixture),
directory structure (paths are flat `file_N.ext`), model names (`model-N`), account numbers such as
rate-limit usage (zeroed), and everything inside tool arguments, tool output and MCP results except
Codex's own argument keys and a few numbers (exit code, durations, token counts). Token counts and
durations elsewhere are real.

| Directory | Generation (CLI) | Exercises |
|---|---|---|
| `legacy-edit/` | legacy (0.133) | `exec_command` and `apply_patch` calls, `patch_apply_end` |
| `legacy-exec-end/` | legacy (0.121) | `exec_command_end` events with exit codes |
| `legacy-aborted/` | legacy (0.118) | `turn_aborted` |
| `legacy-mcp/` | legacy (0.137) | MCP tool calls and `mcp_tool_call_end` |
| `legacy-subagent/` | legacy (0.133) | A parent with `spawn_agent` / `wait_agent` / `close_agent`, and one child whose `session_meta.source` names the parent. The parent spawned more children than are included |
| `paginated-first/` | paginated (0.151) | The first paginated generation: `ordinal`, `item_completed` |
| `paginated-token-records/` | paginated (0.154) | `token_usage_record` lines |
| `paginated-code-mode/` | paginated (0.164) | One code-mode `exec` script that applies a patch and runs a command; `FileChange` and `CommandExecution` items |
| `paginated-denied-edit/` | paginated (0.164) | An edit blocked by a `PreToolUse` hook |

Scrubbed code-mode scripts are rebuilt as the same sequence of tool calls, so their text is
canonical, not what the model wrote.

## Hand-written

`handwritten-edge-cases/` is one synthetic legacy file covering what the scrubber cannot carry over:
a git remote with an embedded (fake) token, a `token_count` with null `info`, an unknown line type,
an unknown item type, a torn line mid-file, a failed command, a `compacted` line whose
`replacement_history` must not become Messages, injected user content beside a real prompt, and a
resume six hours later ending in an aborted turn. Cumulative token totals are 110 then 330.

## Adding a fixture

1. `go run ./cmd/codexscrub -out internal/parser/testdata/codex <name>=<rollout.jsonl>[,<second.jsonl>]`
2. Run `go test ./internal/parser/ -run TestCodexFixturesCarryNoRealData`. It must pass before the
   fixture is committed.
3. Add a row above.

The scrubber keeps a string only when its key is on a short keep list and the value is a short
token, so a field it does not know is scrubbed. Never commit an unscrubbed rollout.

## Real rollouts for the end-to-end test

Copy real rollouts to `auto-etl/.tmp/codex/sessions/` (gitignored, same idea as
`.tmp/claude/projects`), keeping the `YYYY/MM/DD/` layout. Tests that need them skip when the
folder is absent.
