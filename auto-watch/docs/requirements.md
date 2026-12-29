---
hash: "145f541e"
id: "50e72364"
read_when: "planning autowatch CLI surface and task scheduling behavior"
summary: "V1 requirements for autowatch — a cron-driven daemon that monitors repositories and launches bash or Claude Code tasks in response."
title: "autowatch — Requirements"
---

# autowatch — Requirements

The command is `auto watch`. For its current behaviour, field by field and flag by flag, run `auto watch docs`: it is generated from the code. This document records the requirements and the design.

A daemon that monitors coding repositories and runs tasks on cron schedules, file creation events, and (later) GitHub events.

Not a replacement for git hooks or CI/CD. Designed for background, longer-running agent tasks like weekly reflections, cleanup jobs, and recurring shell commands like ETL pipelines.

## v1 Scope

**In scope:**
- Trigger types: cron schedules, file creation (glob-based)
- Two task types: `bash` (run a shell command) and `claude` (start a Claude Code session, in a worktree unless the task is `readonly`)
- Imperative CLI for task/trigger CRUD — commands modify `project.json` directly
- Execution: a pluggable Backend, tmux by default, herdr as an option
- Task isolation: claude tasks run in their own git worktree (or, when `readonly`, in the project directory without being able to change it); bash tasks run in the project directory
- Worktree cleanup: auto-delete after 24 hours on next tick
- Manual task execution via `auto watch task run` for testing

**Deferred (v2):**
- GitHub event triggers: PR opened/synchronized/reopened (polled via `gh pr list`), push-to-branch, issue events
- Global tasks and triggers (`--global` flag, stored in `~/.auto/watch/project.json`)
- `claude.session.ended` / local session triggers
- Codex / other agent support
- File modification / file deletion triggers (currently only file creation is detected)

### v1 Success Criteria

- Task launch: tasks start successfully in ≥95% of attempts (worktree + tmux + Claude Code all healthy)
- Logging: every trigger evaluation, task start, and task completion/failure is recorded in `logs.sqlite`
- Dedup: duplicate task launches for the same resource key are prevented while a run is in-progress

## Concepts

- **project** — a git repo registered with `auto watch`
- **trigger** — a named condition that fires (cron schedule in v1; GitHub events in v2)
- **task** — a named unit of work (bash command or claude prompt), linked to triggers

Tasks and triggers are defined separately and linked by ID. A trigger references the task IDs it should launch. This avoids duplicating task definitions when the same task should fire on multiple triggers.

## Config

### Registry: `~/.auto/projects.json`

The registered Projects, each with its id, path and remote. Shared by the auto tools. `auto watch init` adds to it. The daemon reads it again every tick.

### Host settings: `~/.auto/watch/settings.json`

Optional; no command writes it. It applies to every Project on the Host, and the daemon reads it only at start.

```json
{
  "default_backend": "tmux",
  "quarantine_after_failures": 8,
  "git_timeout": "1m"
}
```

### Project config: `.auto/watch/project.json`

Lives in each registered repo. Created by `auto watch init` when run inside a git repo. Changed by the `task` and `trigger` commands, or by hand. The daemon reads it again every tick, so no change to it needs a restart; `auto watch doctor` validates it after a hand edit.

Empty initial state after `init`:

```json
{
  "id": "my-project",
  "tasks": {},
  "triggers": {}
}
```

After configuring tasks and triggers:

```json
{
  "id": "my-project",
  "tasks": {
    "run-etl": {
      "type": "bash",
      "command": "autoetl run"
    },
    "regression-review": {
      "type": "claude",
      "prompt": "/regression-review on commits from last 24 hours"
    }
  },
  "triggers": {
    "daily": {
      "type": "cron",
      "when": "0 0 * * *",
      "tasks": ["run-etl", "regression-review"]
    }
  }
}
```

### Task types

**`bash`** — runs a shell command directly in the project directory. No worktree. Useful for ETL, cleanup scripts, and other non-code-modifying operations.

```json
{
  "type": "bash",
  "command": "autoetl run"
}
```

**`claude`** — starts a Claude Code session. By default, creates a git worktree from the default branch, launches `claude --dangerously-skip-permissions -p "<prompt>"` inside it. Scheduled runs are assumed to be executing in a trusted automation environment such as a VPC. (v2 will support PR head branches.)

```json
{
  "type": "claude",
  "prompt": "/regression-review on commits from last 24 hours"
}
```

A `claude` task with `readonly` runs in the project directory instead of a worktree, with every file in the repo, including `.git`, read-only. Use it for agents that need repo context but do not change code. `writable` lists the folders that stay writable:

```json
{
  "type": "claude",
  "prompt": "/triage-prs",
  "readonly": true,
  "writable": [".beads", "docs/reports"]
}
```

A `readonly` run starts only when all of these hold. Otherwise it fails with the reason (`start_failed` in the daemon); it never falls back to a worktree or to write access.
- This Host can make the repo read-only: Linux, with unprivileged user namespaces allowed. `auto watch doctor` reports it as the `readonly` check once a registered project uses `readonly`.
- The project directory is the repo's primary checkout and is on the default branch. Uncommitted changes are fine. The branch is checked only at the start: a person can still switch it while the run reads the files.
- Every `writable` folder exists.

`auto watch run get` shows `readonly` and `writable` for each run.

`auto watch run get` also shows `startup`, what each daemon-started `claude` run reported it started with: `claude_version`, `cwd`, the name and connection status of each MCP server, and the number of `skills`. It is there while the run is still going, and after a run that failed or was stopped. It is `null` when Claude never got far enough to report it. A failed MCP server does not fail the run. `pending` means the server was still connecting when Claude started.

The messages of such a run go to `claude-stream.jsonl` in the run dir as they happen, readable by the user only, and are deleted with the run dir. The final answer reaches `output.log` only when the daemon ends the run, and never shows in the Backend's window.

Rules, each reported as a structured validation error:
- `readonly` is only for `claude` tasks (`readonly_requires_claude`), and `writable` is only valid with `readonly` (`writable_requires_readonly`).
- Each `writable` entry is a folder relative to the repo root in its normalised form (`docs`, not `./docs` or `docs/`), with no glob characters (`* ? [ ] { } \`). After resolving symlinks it must be inside the repo, and not the repo root, `.git` or anything under it (`invalid_writable`). An entry may appear only once (`duplicate_writable`).
- Whether the folder exists is not checked here, so a config stays valid on a Host where it is not there yet.

**Upgrade every daemon first.** `project.json` is decoded strictly, so a daemon older than these fields (v0.33.0 and earlier) rejects the whole project config on `unknown field "readonly"` and skips the project, including its other triggers. Upgrade and restart every daemon that serves the project before committing a config that uses `readonly` or `writable`. Configs that do not use them are unchanged.

### Trigger types

**`cron`** — fires on a cron schedule. Supports optional `onlyIfBranchHasChanged` to skip if no new commits.

```json
{
  "type": "cron",
  "when": "0 9 * * 1",
  "tasks": ["reflect-on-recent-code-sessions"],
  "onlyIfBranchHasChanged": "main"
}
```

**`file_created`** — fires when new files matching a glob pattern appear in the project directory. Poll-based: checked every 60 seconds on the daemon tick loop.

```json
{
  "type": "file_created",
  "glob": "docs/**/*.md",
  "tasks": ["review-docs"]
}
```

Behavior:
- **Baseline seeding:** on the first tick after a trigger is created, existing files are recorded as a baseline snapshot. No tasks fire during the seed tick.
- **Detection:** each subsequent tick globs the project directory, compares against the stored snapshot, and fires linked tasks if new files are found.
- **Snapshot management:** deleted files are removed from the snapshot. Re-creating a previously deleted file counts as a new creation and will fire again.
- **Glob scope:** patterns are relative to the project root. Supports `**` for recursive matching (e.g. `docs/**/*.md`).
- **Dedup key:** `file_created:<trigger-id>` — prevents duplicate active runs for the same trigger.
- **Tracking:** each file in the snapshot stores `mod_time`, `first_seen_at`, and `updated_at` in the SQLite `file_snapshots` table, for future reference and diagnostics.

**`github_pr`** (v2, deferred) — fires when a PR is opened, synchronized, or reopened. Polled via `gh pr list`. Same-repo PRs only.

```json
{
  "type": "github_pr",
  "tasks": ["code-review"]
}
```

## Prerequisites

- `tmux` installed (v3.0+)
- `claude` CLI installed and available on PATH
- Git 2.20+ (worktree support)
- `gh` CLI installed and authenticated (v2, for GitHub triggers)

`auto watch doctor` checks the first three and says how to fix what it finds (text by default, `--json` for JSON).

## CLI

### `auto watch init`

Does both global and project setup in one command:

1. **Global setup**: creates `~/.auto/watch/`, and `~/.auto/projects.json` and the Host config if they are missing.
2. **Project setup** (if cwd is a git repo):
   - Accepts optional `--project-id <id>`; defaults to the repo folder name if omitted
   - Creates `.auto/watch/project.json` with `{"id": "<project-id>", "tasks": {}, "triggers": {}}`
   - Creates or updates `.auto/watch/.gitignore` so it contains `worktrees/`
   - Registers the Project in `~/.auto/projects.json`
   - If `project.json` already exists, leaves it alone

If cwd is not a git repo, only the global setup runs and a message explains that project setup was skipped.

### `auto watch task create`

Creates or updates a task definition in the project config.

```bash
# bash task — runs a shell command
auto watch task create --id run-etl --bash "autoetl run"

# claude task — starts a Claude Code agent session
auto watch task create --id regression-review --claude "/regression-review on commits from last 24 hours"
```

Flags:
- `--id` (required) — task identifier, used to reference from triggers
- `--bash <command>` — shell command to execute (mutually exclusive with `--claude`)
- `--claude <prompt>` — Claude Code prompt (mutually exclusive with `--bash`)
- `--timeout <duration>` — optional Go duration (e.g. `30m`, `2h`) bounding each run; must be greater than zero. Default 2h.
- `--backend <name>` — optional execution Backend; must name a registered Backend. Default: `default_backend` in the Host settings, else `tmux`.
- `--readonly` — `claude` tasks only: run in the project directory with the repo read-only. Starts only on the default branch (see Task types).
- `--writable <folder>` — a folder in the repo a `--readonly` task may write to; repeat for more. The value is trimmed and normalised (`docs/` is stored as `docs`).

Exactly one of `--bash` or `--claude` must be provided. Overwrites if the task ID already exists: the TaskDef is replaced whole, so a `--timeout`, `--backend`, `--readonly` or `--writable` that is not repeated goes back to its default. An invalid value for any of them fails with an error naming the flag and writes nothing.

### `auto watch task run`

Runs a task immediately in the foreground. Useful for testing task definitions before wiring up triggers.

```bash
auto watch task run --id run-etl
```

For `bash` tasks: executes the command in the project directory, streams output.
For `claude` tasks: creates a worktree, starts Claude Code, blocks until complete. A `readonly` task runs in the project directory instead, with the same checks and the same read-only launcher as a scheduled run. The task definition is validated first. The command exits with the task's own exit code. The run is not recorded (no run, no `claude-stream.jsonl`, no `startup`), Claude prints plain text, and its `timeout` and `backend` are not used, and its worktree is removed as soon as it ends.

### `auto watch task list`

Lists all tasks defined in the project config.

```bash
auto watch task list
```

Each task shows its configured `backend`, `timeout`, `readonly` and `writable`. In `--json` all four keys are always present: an empty `backend` or `timeout` means the default is in effect, and `writable` is `[]` when unset. Text mode prints tab-separated columns (`id`, `type`, `backend`, `timeout`, failure state, readonly, `preview`); an unset value prints as `-`, and the readonly column reads `readonly` or `readonly,writable=.beads`.

### `auto watch task remove`

Removes a task definition. Warns if any triggers still reference it: such a trigger is invalid and fires none of its tasks until the task is unlinked.

```bash
auto watch task remove --id run-etl
```

### `auto watch trigger create`

Creates a trigger definition.

```bash
# cron trigger
auto watch trigger create --id daily --cron "0 0 * * *"

# cron trigger with branch-change guard
auto watch trigger create --id weekly-if-changed --cron "0 9 * * 1" --only-if-branch-changed main

# file_created trigger — fires when new files match a glob
auto watch trigger create --type file_created --glob "docs/**/*.md" --id watch-docs
```

Flags:
- `--id` (required) — trigger identifier
- `--type <type>` — trigger type: `cron` (default) or `file_created`
- `--cron <expression>` — cron schedule (required for cron triggers)
- `--glob <pattern>` — glob pattern relative to project root (required for file_created triggers)
- `--only-if-branch-changed <branch>` — only fire if the branch has new commits since last run (cron triggers only)

If the trigger ID already exists, replaces its type, schedule or glob, and branch guard, and keeps its task list. The output names the linked tasks, or prints the `add-task` command when there are none.

### `auto watch trigger add-task`

Links a task to a trigger.

```bash
auto watch trigger add-task --trigger daily --task run-etl
```

Validates that both the trigger and task exist in the project config. Appends to the trigger's task list. No-op if the task is already linked.

### `auto watch trigger remove-task`

Unlinks a task from a trigger.

```bash
auto watch trigger remove-task --trigger daily --task run-etl
```

This is also how to pause a task. A trigger left with no tasks is reported by `auto watch health`, which then exits 1. If the task was not linked, the command says so and changes nothing.

### `auto watch trigger list`

Lists all triggers with their linked tasks.

### `auto watch trigger remove`

Removes a trigger definition.

```bash
auto watch trigger remove --id daily
```

### `auto watch run list` and `auto watch run get <id>`

Runs, newest first, and one run in full. JSON by default, `--text` for text. In text, a failed run also shows `next_step`: what to do about its failure reason.

### `auto watch quickstart` and `auto watch docs`

`quickstart` is a short guide: create, test, schedule, confirm, debug, change, pause and remove a task. `docs` is the full reference in one output. An agent with only the binary must be able to manage scheduled agents from these and `--help`. Allowed values, defaults and field lists in them come from the code, and tests fail when a field, failure reason or command has no text (`internal/cli/help_test.go`).

### `auto watch start`

Starts the watch daemon, blocks.

- Outputs event stream to stdout and to `~/.auto/watch/logs.sqlite`
- Rereads the registry and every `project.json` each tick — no restart needed when projects, tasks or triggers change. `~/.auto/watch/settings.json` is read only at start.

### `auto watch doctor`

Check prerequisites and configuration health. Reports structured results. Warns about triggers with no tasks. For the current repo's `.auto/watch/project.json` it reports every validation error at once, each with its code, path, field, value and message (the check's `errors` array in `--json`); a file that does not load is one error naming the field or line.

### `auto watch logs`

Rich, LLM-friendly log search. So that Claude can help debug issues or report current state.

```bash
auto watch logs                           # last 50 events
auto watch logs -n 100                    # last 100 events
auto watch logs --project my-project      # filter by project
auto watch logs --level error             # filter by level (info, warn or error)
auto watch logs --since 24h               # time filter
auto watch logs --task code-review        # filter by task
```

### `auto watch health`

Quick check for smells:
- Tasks taking too long
- Overlapping task attempts
- Tasks that failed or had many tool errors
- Triggers with no tasks, in any registered project

### `auto watch status`

Current state with top-line stats:
- Healthy / not healthy
- List of tracked projects + their triggers
- Runs in last 24 hours: succeeded / failed

### `auto watch clean`

Does now what the daemon does each tick: removes worktrees 24 hours after their run ended (one with uncommitted changes is kept) and prunes expired runs and events. `--force` first stops every active run in every Project.

## `start` Control Loop

Ticks every 60s:

1. Load active projects (reread the registry each tick).
2. For each project:
   - Read `.auto/watch/project.json`
   - Check event log for active tasks (skip duplicates if one is still running)
   - **Cron triggers:** check if any are due based on schedule + last run time. Cron schedules are evaluated in the host's local timezone (`time.Now()`). However many due times were missed (the daemon was stopped or busy), one run is started to catch up.
   - **File-created triggers:** glob the project directory, compare against the stored file snapshot in SQLite. On the first evaluation, seed the snapshot silently. On subsequent evaluations, fire linked tasks for any new files detected.
   - For each task to launch:
     - **Claude tasks:** create a git worktree under `.auto/watch/worktrees/` (none for a `readonly` task), build the prompt with context header, start Claude Code on the task's Backend
     - **Bash tasks:** start the command on the task's Backend in the project directory (no worktree)
     - Context variables injected into claude prompts as a header block:
       - `PROJECT_ID` — the project identifier from `project.json`
       - `TRIGGER_TYPE` — `cron` or `file_created`
       - `TRIGGER_ID` — the trigger that fired
       - `RESOURCE_KEY` — the stable runtime key for what fired the trigger (`cron:<trigger-id>` or `file_created:<trigger-id>`)
       - `BRANCH` — the default branch
     - Record the Binding, worktree path (if any), start time, resource key, and cron expression in the event log
   - Check status of in-progress runs:
     - If one has exited, record outcome and mark as closed
   - **Failure handling:** a failed run is terminal and is not started again by itself. Its task waits 1, 2, 4 … 64 minutes before a trigger can start it again, and is quarantined after `quarantine_after_failures` failures of its own since its last success. Run states: `pending` → `running` → `completed` | `failed`.
   - **Worktree cleanup:** delete worktrees 24 hours after their run ended, unless they hold uncommitted changes

### Execution abstraction

Runs go through a Backend interface (`auto-shared/backend`); tmux and herdr ship. It supports:
- Start a task in a working directory with a prompt or command
- Check if a task is still running
- Get the exit status / output of a completed task
- Kill a running task

## Data Storage

- Single SQLite file at `~/.auto/watch/logs.sqlite`
- Event log tracks: task starts, completions, failures, trigger evaluations, worktree creation/cleanup
- Dedup key is **(project, task ID, resource key)** — not just task ID. For cron triggers the resource key is `cron:<trigger-id>`; for file_created triggers it is `file_created:<trigger-id>`. This means: two tasks on different triggers can run concurrently, but a second run for the same trigger is skipped while the first is still in-progress.
- File snapshot data is stored in a `file_snapshots` table keyed by (project, trigger, file_path), tracking `mod_time`, `first_seen_at`, and `updated_at`.
- Used to evaluate cron schedules (last run time per trigger)
