# autowatch

Monitor repo changes, trigger Claude Code agent tasks in response.

See [docs/requirements.md](docs/requirements.md) for full requirements, config schema, CLI reference, and control loop design.

## Build & Test

```bash
cd auto-watch
go build ./...
go test -race ./...
```

The `rpcserver` conformance tests include a binary-tier fixture that builds `./cmd/autowatch` via `TestMain`. This requires the `go` toolchain and takes a few seconds on the first run.

## Help, `docs` and `quickstart`

An agent with only the binary must be able to manage scheduled agents. Its sources are `--help`, `auto watch quickstart` (short, by task) and `auto watch docs` (full reference). Change them with the behaviour:

- Prose lives in `internal/cli/quickstart.md.tmpl` and `docs.md.tmpl`; the command reference in `docs` is each command's own `Long` and flags. `docs` must stay under 30,000 bytes, about what Claude's Bash tool shows of one output.
- Allowed values come from the code's lists (`model.TaskTypes`, `model.TriggerTypes`, `daemon.FailureReasons`, the Backend registry), never typed by hand.
- A new config field needs an entry in the field maps of `docs.go`; a new failure reason needs one in `failure_reasons.go`, which also supplies `next_step` in `run get --text`. `help_test.go` fails without them, for a command or flag with no text, for a JSON example that does not validate, and for a documented command that does not parse.
- Error messages name the field, the bad value and the command or edit that fixes it (`errors_test.go`).

## Event relay

The daemon runs an in-process `bus.Hub`. Connected RPC peers can call `bus.subscribe` (parameterless, broadcast-all) to receive hub events as JSON-RPC notifications. The hook-ingest endpoint (`HookIngest`) validates, stamps `hostId` (overwrite-always), broadcasts the raw event, derives `doc.changed` for registered projects, and broadcasts each derived event. `ctl.*` events relay only when `--ctl-events` is on; data-plane events always relay. Slow subscribers are dropped (connection closed) — the hub never blocks.

## Execution backends

A run's execution is **pluggable**, not welded to tmux. The daemon drives every run through the stdlib-only execution port in `auto-shared/backend` rather than talking to a session manager directly:

- `backend.Backend` is the port: `Name()`, `Start(ctx, *StartSpec) (Binding, error)`, `Status(ctx, binding, runDir) (Status, error)`, `Stop(ctx, binding)`, `Find(ctx, name) (Binding, bool, error)` and `List(ctx, owner) ([]Binding, error)`. A `Binding` is the opaque `(Manager, Target)` pair that says where a run executes (the same vocabulary auto-mail uses); nothing physical beyond that pair is derivable from it.
- `backend.Status` reports liveness as `StatusState` — `StatusRunning`, `StatusExited` (with `ExitCode *int`, nil when the exit was recorded but the code is unknown), or `StatusLost` (vanished without completing).
- `backend.Registry` (`NewRegistry(...backends)`, `Get(name)`) resolves a backend by name. The empty name resolves to the default, `backend.DefaultBackendName` = `"tmux"`, so configs with no `backend` field keep working. The shipped adapters are `backend.Tmux` (`Name()` → `"tmux"`) and `backend.Herdr` (`Name()` → `"herdr"`, see below); both are registered in `app.New`.
- `Find` returns the Binding of the run started under a name (`runner.ScheduledRunName`) if the manager still holds it; `List` returns every run the manager holds for an owner (the `StartSpec.Owner` a run was started with — the daemon passes `<project id>@<instance id>`, see "Crash-safe worker start"; tmux stores it as the `@auto_owner` session option, herdr query-escaped in the pane's ownership tag). No such run, and no running manager, are an empty result, never an error. A run whose command exited but whose session the manager kept is still found until `Stop`.
- `StartSpec` also carries `ProjectPath` (the Project's primary checkout, where `WorkDir` may be a worktree of it), `Label` (a display name) and `AgentSessionID` (see below). tmux ignores all three; they exist for adapters with a visible surface.
- `backend.Annotator` is an optional capability, found by type assertion: `Annotate(ctx, binding, state, message)` pushes a display state (`working` | `blocked` | `done` | `failed`) for a run. tmux does not implement it; herdr does. The daemon calls it when a run starts and when it reaches a terminal state, best-effort: its error is discarded and never fails or changes a run. Liveness always comes from `Status`, never from what was annotated.
- `backend.Prober` is an optional capability, found by type assertion: `Probe(ctx, binding, runDir)` reports the same liveness as `Status` but never changes the manager (tmux's `Status` kills a session left with a dead pane; `Probe` leaves it). tmux and herdr implement it. Read-only callers (`doctor --invariants`) use it, never `Status`; a Backend without it is `unknown` there.
- `backend.ErrStartUncertain` is returned by `Start` alongside a valid `Binding` when the adapter created a run but could not confirm the launched command is alive. The caller records the binding and lets `Status` and the deadline own it, so a possibly-live command is never re-dispatched.

### The shared completion contract

Exit semantics are identical across adapters because the wrapper, not the adapter, owns completion. `backend.WriteLaunchScript(*LaunchSpec)` writes a `launch.sh` into the run's `RunDir` that `cd`s into the work dir, tees combined stdout/stderr into the output file, runs the inner command, and writes the exit code **atomically** (temp file + rename) into `<RunDir>/exit-code` (`backend.ExitCodeFile`). `backend.ReadExit(runDir)` reads it back: a parseable integer is the code; a present-but-malformed file is "exited, code unknown" (never pins a run to running); a missing file means no exit recorded. `Status` checks this contract first and only asks the manager about session liveness when no exit was recorded. The tmux adapter also asks whether the session's pane is dead: remain-on-exit keeps a session after its wrapper dies, so a surviving session with a dead pane and no exit-code file is `StatusLost` (failed `session_lost` after the 2m lost grace), not running, and the adapter removes that dead session.

### The read-only launcher

`backend.ReadOnlyCommand(*ReadOnlySpec)` (`auto-shared/backend/readonly.go`) wraps an inner command so that it and its children see a repo read-only, `.git` included, except for the listed `Writable` folders. The result is a bash command line: pass it as `LaunchSpec.Command`, or run it with `bash -c` in the foreground (`backend.ShellJoin` builds a `Command` from an argument list). `launch.sh` stays outside the namespace, so `output.log` and `exit-code` work as for any other Run. `startWorker` and `auto watch task run` call it for a readonly TaskDef (see "TaskDef `readonly` and `writable`").

- It is a private user and mount namespace from util-linux `unshare` with a read-only bind mount, not `systemd-run -p ReadOnlyPaths=`: ending the `systemd-run` client leaves the command alive, so `Stop` would leak it. Every step is an `exec`, so `Stop` works as for an unwrapped Run.
- It fails closed: a missing writable folder, a folder that resolves outside the repo or into `.git`, a linked worktree (its git folder is elsewhere) or a failed mount exits non-zero (`backend.ReadOnlySetupExitCode`, 96, when the script itself refuses) and the inner command does not run.
- `backend.ProbeReadOnly(ctx)` performs a real launch in a temp directory and returns `Available`, or a `Reason` and `Remediation`. Ubuntu 24.04 restricts this by default through `kernel.apparmor_restrict_unprivileged_userns=1`.
- Limits: it guards against accidents, not a determined escape (a command can ask tmux, herdr or systemd to write). `sudo` does not work inside, and other users' files show as owned by `nobody`. As for any Run, `Stop` hangs up the terminal, so a process that detaches itself (`nohup`, `setsid`) survives it.
- **Tests.** `make test-readonly-e2e` (kernel and tmux; also runs `TestReadOnlyE2E*` in `auto-watch/e2e`, which drive the daemon and `task run` with the stub claude) and `make test-readonly-systemd` (needs `systemctl --user`). Both set `AUTOWATCH_E2E=1`, use no Claude and no mocks, and fail rather than skip when a prerequisite is missing. CI runs them in the `readonly-e2e` job.

### The herdr adapter

`backend.Herdr` (`auto-shared/backend/herdr.go`) runs a TaskDef with `"backend": "herdr"` (or a Host `default_backend` of `herdr`) in a pane of the Host's running herdr session, by shelling out to the `herdr` CLI (>= 0.9.0, on the daemon's PATH). It is opt-in: tmux stays the default and nothing auto-detects herdr.

- **Where a run appears.** A claude run (its `WorkDir` is a worktree of `ProjectPath`) gets a Space of its own under the Project, via `herdr worktree open --cwd <Project> --path <worktree> --label <run name> --no-focus`. A bash run (in the primary checkout) gets a tab in the Project's open Space (`herdr worktree list` finds it, then `herdr tab create`), or a Space of its own (`herdr workspace create`) when the Project has none open. Nothing takes focus. herdr reports any Space opened at the checkout as the Project's, so a second bash run lands as a tab in the Space the first was given. If the Project has no open Space, `herdr worktree open` opens the Project's Space as well, and it stays after the run.
- **Launch.** `herdr pane run <pane> '<launch.sh>'` types the launch script into the pane's interactive shell and returns at once, after the user's shell rc files. `Start` cannot confirm the script began: if an rc file prompts or never reaches a prompt, the run stays `running` with no exit recorded until its deadline reaps it (`run_timeout`).
- **Identity and discovery.** A run is identified by the `terminal_id` herdr gave its pane, which never changes and is not reused. `Status`, `Stop` and `Annotate` act on a pane only while it still has that terminal id, so the adapter never closes or reports on a pane it did not create. `Start` also sets the pane's label (`herdr pane rename`) to `autowatch:<owner>:<run name>`; `Find` and `List` read that tag from `herdr pane list`. The label is discovery only: a person renaming the pane hides the run from `Find` and `List` but changes nothing else (herdr itself leaves the label alone, through `report-agent` and agent detection). `Binding.Target` (also the run's `session_name`) is `ws=<id>,tab=<id>,pane=<id>,term=<terminal id>,owner=<owner>,name=<run name>`.
- **Status.** The exit-code file first. Otherwise `herdr pane get`: the run's pane is `StatusRunning`; `pane_not_found`, `tab_not_found`, `workspace_not_found` and `server_not_running` are `StatusLost` (a stopped server has no panes). A pane id that now names a different terminal is an **error**, not lost, as is any other failure including a missing or hung `herdr`: the daemon leaves such a run alone until its deadline, so it is neither failed `session_lost` nor dispatched a second time. Unlike tmux, herdr cannot tell a wrapper killed before it recorded an exit from one still at work (the pane's shell outlives the script), so that case waits for the deadline too.
- **Stop.** `herdr tab close` on the run's own tab, and nothing else; the adapter never calls `workspace close`. herdr closes a Space with its last tab, so a Space that holds only the run goes with it, and a Space another run or a person also has a tab in stays. Already gone is success, and a pane id that now names a different terminal is a no-op. It never removes the git worktree (the daemon does) and never starts or stops a herdr server.
- **Annotate.** `herdr pane report-agent --state <working|blocked|idle> --seq <n> [--message …] <pane>`, with `--source` and `--agent` both set to `autowatch`; `done` and `failed` both show as `idle`, told apart by the message. herdr drops a report whose `--seq` is not higher than the last, so the sequence is clock-based.
- **Timeouts.** Every herdr call is bounded (10s; `Herdr.Timeout` overrides), and the whole of `Start` shares one such budget, so a hung herdr costs a tick seconds, not minutes.
- **Socket.** The adapter passes no session flag: herdr uses the default socket (`~/.config/herdr/herdr.sock`) unless the daemon's environment carries `HERDR_SOCKET_PATH`.
- **CLI surface.** Every invocation is one typed `cli*` method in `herdr.go`, parsing herdr's JSON envelope (`{"result":…}` on stdout; `{"error":{"code":…}}` on **stderr** with exit 1). Commands used: `worktree open`, `worktree list`, `workspace create`, `tab create`, `tab close`, `pane rename`, `pane run`, `pane get`, `pane list`, `pane report-agent`.
- **Tests.** The default tests put a fake `herdr` on PATH (the test binary re-executed through a shim; see `herdr_test.go`), so CI needs no herdr. `AUTOWATCH_HERDR_E2E=1 go test ./backend/ -run TestHerdrRealCLI` (in `auto-shared`) drives the real CLI against the running herdr server (`TestHerdrRealCLI` and `TestHerdrRealCLISharedSpace`): the tests create only uniquely labelled Spaces and tabs of their own and close only those.

### Adding a backend adapter

1. Add **one new file** in `auto-shared/backend` (e.g. `ntm.go`) with a type implementing `backend.Backend`. It is stdlib-only — `auto-shared/go.mod` carries no `require`, so no third-party imports.
2. Implement `Start` / `Status` / `Stop` liveness plus `Find` / `List` — the completion contract (`WriteLaunchScript` / `ReadExit`, the atomic exit-code file) is shared, so the adapter never re-implements exit handling.
3. For an interactive pane manager that can accept input (ntm, herdr), also implement the optional `backend.TextSender` interface (`SendText(ctx, binding, text)`); it is discovered by type assertion. A manager that can show run state implements the optional `backend.Annotator` the same way. Implement the optional `backend.Prober` (`Probe`, read-only liveness) too, or `doctor --invariants` reports that Backend's running runs as unknown. (It is deliberately not named `Sender`, which would collide with mail's caller-identity `Sender`.)
4. Register it in `app.New` by passing it to `backend.NewRegistry(&backend.Tmux{}, &backend.Ntm{}, ...)`. No daemon changes are needed; a `TaskDef` selects it by name.

### TaskDef `backend` and `timeout`

`TaskDef` (in `internal/model/types.go`) gained two optional fields:

- `backend` — the execution backend name. Empty means the Host default: the global watch setting `default_backend` if set, else `tmux`. A non-empty value must match a registered backend name, else config validation reports an `unknown_backend` error.
- `timeout` — a Go duration string (e.g. `30m`, `2h`) bounding a run. Empty means the 2h default. Validated with `time.ParseDuration`; must be `> 0`. A past-deadline run is stopped and failed with reason `timed_out`.

Both are set with `auto watch task create --timeout <duration> --backend <name>` (create replaces the TaskDef whole, so an omitted flag resets to the default) and shown by `auto watch task list` as `backend` / `timeout` (empty string in JSON, `-` in text, means the default).

### TaskDef `readonly` and `writable`

`readonly` (bool) means a claude TaskDef runs in the Project's primary checkout with the repo read-only, not in a worktree; `writable` ([]string) lists the folders that stay writable. Set with `task create --readonly --writable <folder>` (repeatable, normalised by the CLI) and shown by `task list`.

- **Start.** `startWorker` and `auto watch task run` both call `runner.CheckReadonly`: the Project path is a primary checkout, it is on the default branch (dirty is fine), every writable folder exists, and `backend.ProbeReadOnly` passes. A failure goes through `failRun` (`start_failed`, normal backoff). There is no fallback to a worktree or to write access. The branch check is point-in-time: a person can still switch branch during the run.
- **No worktree.** A readonly run has an empty `worktree_path`, so do not take `task_type` `claude` to mean "has a worktree".
- **Record.** The `task_reserved` Event's metadata carries `readonly` and `writable` for a readonly run, and `run get` reads them from there (`null` when that Event is gone).
- **Doctor.** The `readonly` check appears only when a registered Project has a readonly TaskDef, and fails with the probe's reason and remediation.
- **Validated on every path.** `task run` and the `task.dispatch` RPC validate the TaskDef before running it, as the Triggers do, so a hand-edited `writable` without `readonly` is refused.
- **Validation** is `validateReadonly` in `internal/config/readonly.go`, part of `ValidateTaskEntry`, which takes the Project's checkout path because `writable` entries are resolved through symlinks against it. Folder existence is deliberately not checked.
- **Rollout.** `LoadProjectConfig` rejects unknown fields, so a daemon at v0.33.0 or older skips the whole Project once its config uses either field. Both are `omitempty`; keep any new TaskDef field that way.

### Host default: `default_backend`

`~/.auto/watch/settings.json` (`config.SettingsPath()`, optional) holds Host-level watch settings: `default_backend` (below), `quarantine_after_failures` (see "Failure backoff and quarantine") and `git_timeout` (see "git timeout").

```json
{ "default_backend": "tmux" }
```

A TaskDef with no `backend` field runs on this Backend; a TaskDef's own `backend` always wins; with neither, tmux. The Backend is never auto-detected. The daemon reads the setting once at `auto watch start`, so restart the daemon after changing it. An unknown value stops the start with an `unknown_backend` error naming the registered Backends and the file to fix. `auto watch doctor` reports the same error as its failing `watch_settings` check: both call `config.ResolveSettings`, the one load-and-validate path, so they cannot drift.

### git timeout: `git_timeout`

Every git command (all of it goes through `runGitWithOutput` in `internal/gitx`) runs under `exec.CommandContext` with a per-command deadline and `GIT_TERMINAL_PROMPT=0`, so a hung git (network fetch, credential prompt, lock wait) is killed instead of stalling the dispatch tick, which runs git inline under `dispatchMu`. Each gitx function takes a `ctx`; `gitx.WithTimeout(ctx, d)` sets the per-command bound, else `gitx.DefaultTimeout` (60s) applies. The daemon wraps every call in `Service.gitContext`, bounded by the global watch setting `git_timeout` (a positive Go duration in `~/.auto/watch/settings.json`, e.g. `{"git_timeout": "2m"}`; read once at `auto watch start` and by `auto watch clean`; an invalid value stops the start and fails doctor's `watch_settings` check through `config.ResolveSettings`).

A timeout is a `*gitx.TimeoutError` naming the command, the directory and the remediation. It fails only the dispatch that hit it: in a claude start (`DefaultBranch`, `AddWorktree`) it goes through `failRun`, so a `task_failed` Watch Event and the normal backoff; for an `onlyIfBranchHasChanged` cron it is the Trigger's `system_warning` and the Trigger is skipped this tick; in `IsDirty` the worktree is kept (`worktree_kept_dirty`). Those events carry `git_command`, `git_timeout` and `remediation` in their metadata. A fallback chain (`DefaultBranch`, `OriginRemote`) stops at the first timeout rather than paying one per fallback, and a caller's cancellation is returned as `context.Canceled`, never as a timeout.

### Agent Session id

For a claude run the daemon assigns the Session id itself (a random UUID) before `Start`, launches the agent with `claude --session-id <uuid>`, and stores the id in the `agent_session_id` column on the run (store schema v4), so a run row links to its Session on any Backend. It is shown as `agent_session_id` in `run list`, `run get` and the RPC run payload; bash runs and runs from before v4 have none (`null` in the CLI JSON).

The daemon launches claude with `--output-format stream-json --verbose` and stdout redirected to `claude-stream.jsonl` in the run dir (`internal/runner/stream.go`; mode 0600, it holds tool output). `run get` reads `startup` (Claude version, cwd, MCP servers with status, skill count) from its `system/init` message, so a hung or killed run has it too. An MCP server that was still connecting at that moment stays `pending`. `output.log` gets only claude's stderr while the run is live; when the daemon ends the run it appends the final answer (`appendAnswer`), so `output_tail` and `error_message` read as before. Nothing sits between claude and the file, so the record cannot block a run or change its exit code; if the file cannot be created the run goes ahead as plain text with `startup: null`. Copy only named facts out of the init message, never the message itself. `auto watch task run` has no run dir and keeps claude's plain text output.

## Crash-safe worker start

A run's start records **intent before effect**, so a daemon crash or a failed store write mid-start never leaves a session or a worktree that no run row points at.

- `startWorker` writes the deterministic session name (`runner.ScheduledRunName`), runtime dir, output and exit paths, worktree path, branch, Backend name and agent Session id to the still-`pending` row (`store.RecordRunIntent`, existing columns only) **before** it creates the worktree and before `Backend.Start`. `UpdateRunStarted` then moves the row to `running` and records the Binding.
- **Reap's pending branch** (a run still `pending` after 5 minutes) finds the run's session by name with `Backend.Find` (counted only if `Backend.List` also shows it under this daemon's owner tag, since run names repeat across stores), stops it, removes the worktree, and only then fails the run. If the session cannot be confirmed gone (`Find` or `Stop` errors) the run stays `pending`, so its TaskDef is not dispatched beside a live session; one `system_warning` is logged per run and error and the next tick retries. A stopped session is logged as `pending_session_stopped`. An unregistered Backend is warned about and the run is failed without a stop.
- **Startup reconcile** (`Service.ReconcileOrphans`, run by `Tick` until one pass completes cleanly): for every registered Backend and every known Project (registered, or named by a stored run), `Backend.List` for this daemon's owner tag is compared with the active run rows; a session that no running run's Binding and no active run's name claims is stopped (the name claim also covers a manager whose Target for a live run can change after `Start`, such as a moved herdr pane) and logged as `orphan_session_stopped`. A pending run's session is left to Reap. A `List` or `Stop` failure is a `system_warning`, logged once per distinct failure rather than every tick, and the pass is retried next tick.
- **Ownership is scoped to the store's instance id.** Each watch store has a stable instance id: 16 hex characters, generated on first use and kept in `<db path>.instance-id` beside the database (`store.InstanceID`, no schema change). A run is started with `StartSpec.Owner` = `<project id>@<instance id>` (`Service.sessionOwner`), and the daemon only ever lists, adopts and stops sessions carrying its own tag. The daemon lock is per store, so a second daemon with another store (a dev build, an alternate `HOME`) can know the same Project and share one tmux server: its sessions, and sessions tagged by an older build with the bare Project id, are never stopped by reconcile or by the pending reap. Run names are not instance-scoped, so when another instance already holds a run's session name the start is failed (`start_failed`) before `Backend.Start` is called, rather than started over it. An instance id file that cannot be read, is malformed, or cannot be created stops `auto watch start` with an error naming the file and the fix, and `auto watch doctor` reports the same condition as a failing `instance_id` check; the file is never replaced by a silently new id.
- **`startWorker` is safe to repeat**: a session already running under the run's name is adopted (no second `Start`), a worktree already at the run's path is reused, and the agent Session id the first attempt recorded is kept.

The named crash points (`daemon.CrashAfterReserve`, `CrashAfterIntent`, `CrashAfterWorktreeCreate`, `CrashAfterSessionStart`, `CrashBeforeRowUpdate`) exist for tests only: `SetCrashHook` (in `export_test.go`) lets a test panic at one, and `crash_safe_start_test.go` restarts a fresh `Service` over the same store to check there is one terminal run and no orphan.

## Cron Trigger evaluation

A cron Trigger is evaluated level-based, not on the exact minute: it is due when the schedule's next due minute after `trigger_state.last_due_minute` is at or before the tick (`evaluateCron` in `internal/daemon/cron_catchup.go`). A tick that lands late — the daemon was down, restarting or busy — still fires it.

- **Catch up once.** However many due minutes were missed, one fire is dispatched, `last_due_minute` moves to the latest due minute at or before the tick, and a `trigger_catch_up` event records `first_missed_due`, `latest_due`, `skipped` and `stale`.
- **24h lookback.** When the oldest missed due minute is more than 24h old the event is a `warn` with `stale: true`, and `skipped` is a lower bound (only the last 24h are counted).
- **First evaluation fires nothing for the past.** A Trigger with no stored state fires only if the tick is itself a due minute; otherwise the tick minute is stored as the starting cursor.
- `onlyIfBranchHasChanged` is checked at the catch-up tick against `last_branch_sha`; an unchanged branch advances the cursor and fires nothing.
- An edited `when` is read against the old cursor, so the first tick after an edit can fire once as a catch-up.

## Inspecting runs

The `run` resource exposes stored runs. **JSON by default**, `--text` for a human-readable table/record.

- `auto watch run list` — runs newest first; metadata rung (ids + the fields you scan first). Filters: `--state` (pending|running|completed|failed), `--task`, `--trigger`, `--project`, `--reason` (a failure reason, see below), and `--since` (duration like `30m`/`2h` or an ISO timestamp). `--state` and `--reason` validate against their closed vocabularies and fail fast listing the valid values.
- `auto watch run get <id>` — one run, full fidelity: every stored field plus `binding{manager,target}`, `agent_session_id`, `runtime_dir`, `output_path`, `exit_path`, `deadline_at`, `startup`, and a byte-capped `output_tail`. A missing id prints `run <id> not found — list runs with: auto watch run list` and exits non-zero.

**Failure reasons** (a failed run's `failure_reason`, the `--reason` filter values, and the `watch.task.failed` bus `reason`): `exit_nonzero`, `session_lost`, `timed_out`, `start_failed`, `exit_unrecorded`, `backend_unavailable`, `cancelled`.

`backend_unavailable` marks a run that reached its deadline while its `backend` was not in the daemon's registry (an older binary after a rollback, a disabled adapter, a mistyped row). The daemon cannot observe or stop such a run: before the deadline Reap logs one `system_warning` per run naming the missing and the registered backends; at the deadline it fails the run **without** calling `Stop`, so a session may still be live under that manager. `task.cancel` and `clean --force` also fail such a run without `Stop` and log a `system_warning` saying so.

`cancelled` marks a run ended by `auto watch clean --force`. That reason is stored and filterable but never goes on the bus, because `clean` runs outside the daemon.

## Health and the heartbeat

The daemon writes `~/.auto/watch/heartbeat.json` (`config.HeartbeatPath()`) at the end of **every** tick: `{pid, last_tick_at, last_ok_tick_at, last_error}`. That includes the single tick of `auto watch start --once`. `last_ok_tick_at` advances only on a successful tick, so a daemon that systemctl still reports active but is wedged (failing every tick) shows a stale value — health, not systemctl, is the source of truth. The write is atomic (temp + rename).

`auto watch health` reports runtime warnings (text by default, `--json` for JSON; exits non-zero when any issue is present). Alongside the existing `old_running_run` / `old_pending_run` / repeated-failure / dedup checks it now reports:

- `stale_heartbeat` — the heartbeat file is missing/unreadable, or no successful tick has been recorded in over 3 minutes (carries the age and `last_error`).
- `low_disk` — under 1 GiB free on the filesystem holding `~/.auto/watch` (a past crash-loop cause).
- `backend_unavailable` — a running run whose backend is not registered in this build; it blocks its TaskDef until its deadline. The message carries the remediation.
- `stop_unconfirmed` — a past-deadline run whose backend `Stop` could not be confirmed is kept running (so no overlapping run starts) and flagged until Stop succeeds or the backend reports it gone.

## Failure backoff and quarantine

A TaskDef's failure streak is stored per (Project, TaskDef) in the `task_failure_state` table (store schema v5): consecutive failures (every reason), task failures (the task's own only), last failure time, quarantined-at, and a hash of the definition it was earned against. It is written in the **same transaction** that marks a run terminal (`store.MarkRunTerminalWithStreak`, called through `Service.markTerminal`), and the dispatch gate (`Service.dispatchBlocked` in `internal/daemon/backoff.go`) reads it from the store on every Trigger evaluation. Nothing is held in memory, so the streak survives a daemon restart.

- **Backoff.** After n consecutive failures no Trigger dispatches the TaskDef for min(2^(n-1), 64) minutes after the last failure (1, 2, 4 … 64). A skip is a `task_backoff` Event. Every failure reason counts toward backoff except `cancelled`.
- **Quarantine.** Only failures of the task itself count: `exit_nonzero`, `exit_unrecorded` and `timed_out` (`taskFailure` in `backoff.go`). Infrastructure failures — `start_failed`, `session_lost`, `backend_unavailable`, and a pending run abandoned without starting — back the TaskDef off but never quarantine it and do not count toward the threshold, so a tmux outage heals by itself once Start works again. The task failure that brings `task_failures` (task failures since the last success, not necessarily in a row) to `quarantine_after_failures` (global watch setting in `~/.auto/watch/settings.json`, default 8 — about two hours of backoff; read once at `auto watch start`; a negative value stops the start and fails doctor's `watch_settings` check, both through `config.ResolveSettings`) quarantines the TaskDef: no Trigger dispatches it. It is reported once, as a `task_quarantined` Event and a `watch.task.quarantined` bus event, both carrying the remediation; skips after that are silent. `auto watch health` lists it as a `task_quarantined` issue until it is lifted.
- **One failure costs no other fire.** A TaskDef that cannot start does not stop the other TaskDefs of its Trigger, or the Project's later Triggers, on that tick. This holds for every Trigger type.
- **Owed fires.** A cursor-advancing Trigger (file_created, branch-changed cron) records an owed fire with reason `backoff` or `quarantined`, so the fire is delivered once the TaskDef is eligible again.
- **Inspect.** `auto watch task list` shows `consecutive_failures`, `task_failures`, `quarantined`, `last_failure_at`, `quarantined_at` and `next_eligible_at` per TaskDef (text mode: a `-` / `failing(n)` / `quarantined(n)` column before the preview). It never creates the store.
- **Clear.** Three things clear the streak, quarantine included. A clear zeroes the row in place and keeps its definition hash (the row is created, stamped, by `Dispatch` before it reserves a run), so a run that fails after another run of the same TaskDef succeeded still lands on a stamped row:
  - `auto watch task unquarantine <project> <task>` (JSON by default, `--text`). It writes the store directly and logs `task_unquarantined`; the running daemon picks it up on the next tick. It also clears a streak that is only backing off, and is a successful no-op on a healthy TaskDef; an unknown Project or TaskDef fails.
  - A successful run. A manual `task.run` of a quarantined TaskDef is allowed (the RPC path is not gated); if it fails the quarantine stays and is not reported again.
  - A changed definition: the TaskDef's type, command, prompt, `readonly` or `writable` differs from the one the streak was earned against (`daemon.TaskConfigHash`), logged as `task_streak_cleared`. Changing only `backend` or `timeout` keeps the streak.

## Doctor

`auto watch doctor` is the quick, read-only check of a Host: no network, no git fetch, every external call bounded (3s), the store opened read-only and never migrated. Text by default, `--json` for `{status, checks, stats}`. It exits non-zero when any check is `fail`. Each check is `{name, status, message, remediation}` with status `ok` | `warn` | `fail` | `unknown`; `unknown` means the check could not be evaluated (no systemctl, store locked) and never fails the command.

**Start blockers.** Every condition that makes `auto watch start` exit is a `fail` check, so a restart loop under systemd (`Restart=always`) is explained without the daemon running:

- `settings`, `host_config` — the project registry and Host config (the start preflight's fatal checks).
- `watch_settings` — `~/.auto/watch/settings.json` unreadable, `default_backend` naming an unregistered Backend, a negative `quarantine_after_failures`, or a `git_timeout` that is not a positive duration. Same message and remediation as the start (`config.ResolveSettings`).
- `watch_dir` — `~/.auto/watch` (or its nearest existing ancestor) is not a writable directory.
- `instance_id` — the store's instance id file (`<db path>.instance-id`) exists but cannot be read or is malformed. `auto watch start` exits on the same condition with the same message (both call `store.ReadInstanceID`); a file not generated yet is ok.
- `store` — the store cannot be opened or its schema read. A store that does not exist yet is `ok` (start creates it).
- `hook_addr`, `rpc_addr` — with no daemon running, something already answers on the hook-ingest address or the RPC address, or the RPC socket path is a non-socket file. Checked by dialing, never by binding. The addresses come from `--hook-addr` / `--rpc-addr` on `doctor`, else the installed unit's `ExecStart`, else the defaults.

`tmux`, `claude`, `git`, `daemon_unit` and `project_config` are also reported, but the start only warns on them.

**Daemon liveness.**

- `daemon_service` — the installed unit's state from `systemctl show` (active state, restart count, last exit status). `fail` when the unit is restarting repeatedly (`auto-restart`) or `failed`; `warn` when inactive, or active after 3 or more automatic restarts; `ok` with no unit installed; `unknown` without systemctl or a reachable service manager.
- `daemon_process` — the pid file against the live process, with the daemon lock as the authority on whether a daemon runs. A daemon that is not running is a `warn`.
- `heartbeat` — the `stale_heartbeat` rule of `auto watch health` (`daemon.EvaluateHeartbeat`, shared, 3 minutes). Stale while a daemon holds the lock is `fail` (running but not ticking); stale with no daemon is `warn`; a fresh heartbeat carrying `last_error` is `warn`.

**Stats** (`stats` in JSON, a short block in text) never fail the command. A stat that could not be read is `null` and named under `stats.unavailable` with the reason.

- `backends` — `registered`, the effective `default` and its `default_source` (`settings` | `builtin` | `invalid`).
- `store` — `path`, `schema_version`, `size_bytes` (including the WAL). `disk` — `free_bytes` on the watch dir.
- `runs` — `active`, `pending`, `running`, `oldest_running_age_seconds`, `past_deadline`.
- `failures_24h` and `owed_fires` — `total` and `by_reason`.
- `backoff.task_defs` — TaskDefs inside a failure-backoff window right now (read from `task_failure_state`). `quarantined` — `total` and `task_defs`, each with `project_id`, `task_id`, `task_failures`, `quarantined_at` and the `remediation` command. Both are `null` on a store from before schema v5 (doctor never migrates).
- `projects` — `registered`, `usable`, `skipped`.

**Invariants.** `auto watch doctor --invariants` replaces the quick checks with a read-only comparison of the store against the real world, as evidence an agent can attach: JSON on stdout always (`{status, checked_at, checks, violations}`), exit 1 on any violation. Each check is `ok` | `violated` | `unknown`; a Backend call that errors (a flaky tmux or herdr) or a locked store is `unknown`, reported but never a violation. Each violation is the shared validate() shape (`code`, `path`, `field`, `message`, `value`) plus `run_id`, `project_id`, `task_id` and `remediation`. It never stops, removes or fixes anything (`internal/doctor/invariants.go`).

- `running_runs_live` — `running_run_session_lost`: the Backend's read-only `Probe` reports the session gone with no exit recorded, past the 2m lost grace plus a tick. `running_run_past_deadline`: still running a tick after its deadline. A recorded exit not yet reaped is ok.
- `pending_runs_fresh` — `pending_run_stale`: pending longer than `daemon.PendingStartTimeout` (5m, the point at which Reap ends it) plus a tick.
- `single_active_run` — `duplicate_active_run`: two active runs for one (Project, TaskDef, resource key).
- `orphan_sessions` — `orphan_session`: a session carrying this store's owner tag that no active run claims. It is the startup reconcile's own lookup (`daemon.FindOrphanSessions`), read-only, run twice so a run starting mid-check is not reported.
- `orphan_worktrees` — `orphan_worktree`: a directory under a known Project's `.auto/watch/worktrees/` that no run row names.
- `orphan_run_dirs` — `orphan_run_dir`: a numeric `~/.auto/watch/runs/<id>` with no row (the daemon only sweeps these after 24h).
- `expired_worktrees` — `expired_worktree`: a run that ended longer than `daemon.WorktreeTTL` (24h) plus a tick ago still has its worktree on disk, unless the daemon kept it on purpose: a `worktree_kept_dirty` Event, or, since event retention can prune that Event before the next tick logs it again, a dirty `git status` (the question the daemon asks). A worktree git cannot read is `unknown`.

Locks are out of scope: interactive Workers hold them with no run row. The timing constants (`TickInterval`, `PendingStartTimeout`, `WorktreeTTL`, `LostGrace`) live in `internal/daemon/orphans.go` and are shared with Reap, Clean and `auto watch health`.

`auto watch health` stays the runtime-warning command. New doctor checks go in `internal/doctor` (`diagnose.go` start blockers, `liveness.go`, `stats.go`); when a new fail-fast is added to `newStartCmd`, add its check there too.

## Debugging a failed run

```bash
auto watch run list --state failed        # find the failed run id
auto watch run get <id>                    # inspect reason, exit_code, binding, output_tail
# then read the full captured output (for claude: its errors, then the final answer once the run has ended):
cat "$(auto watch run get <id> | jq -r .output_path)"
# claude runs: every message, also while the run is live
tail -f "$(auto watch run get <id> | jq -r .runtime_dir)/claude-stream.jsonl"
```

`auto watch run get <id> --text` also prints `next_step` for the failure reason. `run get` carries `output_tail` for a quick look and `output_path` for the full output; `failure_reason` and `exit_code` classify what went wrong.

## Fake GitHub for tests

`internal/testutil/fakegithub` is an in-memory fake of the GitHub REST API (PR list, PR, issue timeline) for tests of anything that polls GitHub. Inject state through its domain verbs (`OpenPR`, `Review`, `Merge`, …) rather than writing the watch store, and read what the code under test asked for from `Requests()`. It has ETags, pagination, rate-limit headers, a settable clock and fault modes (500, rate limits, hang, stale, slow). Go tests use `fakegithub.Start(t)`; the Docker harness can run `internal/testutil/fakegithub/cmd/fakegithub`, which serves the same verbs over HTTP under `/_control`. Test infrastructure only: product code must not import it. See [its README](internal/testutil/fakegithub/README.md) for the verbs, the fault modes and how to add a verb or endpoint.

<!-- autodoc: start -->
## Documentation Index

*Auto-generated by `autodoc`. Do not edit manually.*

- Run `auto doc quickstart` before first use to learn the workflow.
- Search docs with `auto doc search keyword <query>`.
- Check doc and code-doc link freshness: run `auto doc fix` and follow each entry's action (`auto doc fixed` takes Markdown docs and .autodoc files only).
- Link code to docs with `[autodoc()]` tags, or one `.autodoc` file per folder — run `auto doc quickstart` for details.

**auto-watch/docs**

- [Future Concerns](auto-watch/docs/future-concerns.md): Deferred architectural concerns for auto-watch covering SQLite migration strategy, task output capture, and multi-instance safety, each with a trigger stage and suggested fix. Read when: planning autowatch demo or production deployment
- [autowatch — Requirements](auto-watch/docs/requirements.md): V1 requirements for autowatch — a cron-driven daemon that monitors repositories and launches bash or Claude Code tasks in response. Read when: planning autowatch CLI surface and task scheduling behavior
- [autowatch — Technical Solution](auto-watch/docs/solution.md): Implementation plan for autowatch v1, covering project structure, trigger types, executor design, daemon loop, SQLite state store, and CLI surface. Read when: implementing autowatch daemon architecture and trigger evaluation
- [autowatch v1 Technical Solution](auto-watch/docs/v1-solution.md): Implementation spec for autowatch v1: cron-triggered task scheduling, tmux-backed execution, SQLite run logging, and daemon lifecycle management. Read when: implementing autowatch v1 init, config, and daemon tick loop
<!-- autodoc: end -->













