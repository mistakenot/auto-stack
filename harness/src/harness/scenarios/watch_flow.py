"""Scenario 5: watch-flow — the real `auto watch` daemon dispatching Runs.

One ``host`` container: one seeded Host id, one ``~/.auto``, real git, real
tmux and the stub ``claude`` from ``auto-watch/internal/testutil/stubclaude``
first on PATH. No daemon runs in the background. A test registers a Project,
creates TaskDefs and a Trigger, then drives the daemon **one tick at a time**
with ``auto watch start --once`` — so the test decides when a Trigger is
evaluated and when a Run is reaped — and reads the outcome back through the
same commands a person would use: ``run list``, ``run get``, ``logs``,
``doctor`` and ``health``.

The DSL is thin. Setup helpers (``register_project``, ``create_bash_task``,
``create_claude_task``, ``create_cron_trigger``) raise if the CLI refuses;
observation helpers return parsed JSON; ``tick`` returns the raw ``Result``.
Every exec goes through ``_sh(script, service=..., cwd=...)``, so a helper for
a second service (for example a fake GitHub) is one more method that passes its
own ``service``.

The Backend a TaskDef runs on is always passed explicitly (``backend=``), and
the helpers that look at a Backend's sessions dispatch on its name
(``_SESSION_LISTERS``). Adding a Backend is one entry in ``BACKENDS`` and one
lister, not a second scenario.

The store is host-global and shared by every test in a session, and a tick
evaluates every registered Project. Tests stay independent by registering a
Project of their own and reading runs and events filtered to it.
"""

from __future__ import annotations

import base64
import json
import re
import shlex
import time
from dataclasses import dataclass
from pathlib import Path
from typing import Callable

from harness.core import Result
from harness.scenarios.base import Scenario

#: The one service that runs `auto`. Other services are added beside it.
HOST = "host"
#: Ready-file the entrypoint writes once the Host id is seeded.
READY_FILE = "/tmp/watch-flow-ready.json"
#: Parent directory of every Project a test registers.
WORKSPACE_ROOT = "/workspace"
#: Where the image installs the stub `claude`; its mode file and call records
#: live beside the executable (see the header of the stub script).
STUB_DIR = "/opt/stub-claude"
STUB_MODE_FILE = f"{STUB_DIR}/stub-claude-mode"
STUB_CALLS_DIR = f"{STUB_DIR}/stub-claude-calls"
#: File the stub writes in its working directory when it succeeds.
STUB_OUTPUT_FILE = "stub-claude-output.txt"
#: The stub's default mode.
STUB_MODE_SUCCEED = "succeed"

#: Backends this scenario can run a TaskDef on. tmux is the only one the image
#: carries today; the herdr slice adds a value here and a lister below.
BACKENDS = ("tmux",)

#: Run states that end a Run.
TERMINAL_STATES = ("completed", "failed")

#: A cron Trigger made by `cron_due_now` must be ticked inside the minute it
#: names. Fewer seconds than this left in the minute, and the helper waits for
#: the next one first.
_MINUTE_MARGIN_SECONDS = 20

_PROJECT_ID = re.compile(r"^[a-z0-9]+(?:-[a-z0-9]+)*$")


@dataclass(frozen=True)
class Project:
    """A registered Project: its id and its primary checkout in the container."""

    id: str
    path: str


@dataclass(frozen=True)
class StubCall:
    """One recorded call of the stub `claude`."""

    argv: list[str]
    cwd: str
    mode: str
    prompt: str

    @property
    def session_id(self) -> str | None:
        """The value of `--session-id`, if the stub was launched with one."""
        for i, arg in enumerate(self.argv[:-1]):
            if arg == "--session-id":
                return self.argv[i + 1]
        return None


class WatchFlowScenario(Scenario):
    """One Host, real tmux, stub claude; the daemon is driven tick by tick."""

    name = "watch-flow"
    services = [HOST]

    # ── readiness gates (fail-fast, before any assertion) ────────────────────

    def check_ready(self) -> None:
        """Assert the Host is seeded and everything a Run needs is on PATH.

        The launch script every Backend runs is a bash script, and a Host
        without bash reports a Run as started that never executes — so bash is
        gated on here rather than discovered as a Run that never completes.
        """
        ready = self._sh(f"cat {READY_FILE}")
        if not ready.ok or '"hostId"' not in ready.stdout:
            raise RuntimeError(
                f"{HOST}: watch-flow ready-file missing or incomplete ({READY_FILE}): "
                f"{ready.stderr or ready.stdout}"
            )
        for tool in ("auto", "git", "bash", "tmux"):
            found = self._sh(f"command -v {tool}")
            if not found.ok:
                raise RuntimeError(f"{HOST}: {tool} is not on PATH; the image is missing it")
        claude = self._sh("command -v claude")
        if claude.stdout.strip() != f"{STUB_DIR}/claude":
            raise RuntimeError(
                f"{HOST}: `claude` resolves to {claude.stdout.strip()!r}, not the stub at "
                f"{STUB_DIR}/claude — refusing to run TaskDefs against anything else"
            )

    # ── exec ─────────────────────────────────────────────────────────────────

    def _sh(self, script: str, *, service: str = HOST, cwd: str | None = None, timeout: int = 60) -> Result:
        """Run a shell script in a service, base64-piped into `sh`.

        The base64 pipe means no argument is mangled by the outer shell quoting
        (the convention the other scenarios use).
        """
        if cwd:
            script = f"cd {shlex.quote(cwd)} && {script}"
        b64 = base64.b64encode(script.encode()).decode()
        return self.run(service, f"echo {b64} | base64 -d | sh", timeout=timeout)

    def watch(self, project: Project, *args: str, timeout: int = 60) -> Result:
        """Run `auto watch <args>` in a Project's primary checkout, unparsed."""
        argv = " ".join(shlex.quote(a) for a in args)
        return self._sh(f"auto watch {argv}", cwd=project.path, timeout=timeout)

    def _watch_ok(self, project: Project, *args: str) -> Result:
        r = self.watch(project, *args)
        if not r.ok:
            raise AssertionError(
                f"auto watch {' '.join(args)} in {project.path} failed (exit {r.exit_code}):\n"
                f"stdout: {r.stdout}\nstderr: {r.stderr}"
            )
        return r

    def _watch_json(self, project: Project, *args: str) -> object:
        """Run a watch command and parse its stdout as JSON, raising on failure.

        Stdout must be pure JSON; a parse failure is a finding, not something
        to work around.
        """
        r = self._watch_ok(project, *args)
        try:
            return json.loads(r.stdout)
        except ValueError as exc:
            raise AssertionError(
                f"auto watch {' '.join(args)} did not print JSON on stdout: {exc}\n"
                f"stdout: {r.stdout!r}\nstderr: {r.stderr!r}"
            ) from exc

    # ── setup: Project, TaskDefs, Trigger ────────────────────────────────────

    def register_project(self, project_id: str) -> Project:
        """Create a git repo with one commit and register it as a Project."""
        if not _PROJECT_ID.match(project_id):
            raise ValueError(f"project id {project_id!r} must be lowercase words joined by hyphens")
        project = Project(id=project_id, path=f"{WORKSPACE_ROOT}/{project_id}")
        made = self._sh(
            f"mkdir {shlex.quote(project.path)} && cd {shlex.quote(project.path)} && git init -q && "
            "printf '# watch-flow\\n' > README.md && git add README.md && git commit -q -m initial"
        )
        if not made.ok:
            raise AssertionError(f"cannot create the repo at {project.path}: {made.stderr or made.stdout}")
        self._watch_ok(project, "init", "--project-id", project.id)
        return project

    @staticmethod
    def _check_backend(backend: str) -> None:
        if backend not in BACKENDS:
            raise ValueError(f"backend {backend!r} is not available in this scenario; use one of {BACKENDS}")

    def create_bash_task(self, project: Project, task_id: str, command: str, *, backend: str) -> None:
        """Create a bash TaskDef that runs on `backend`."""
        self._check_backend(backend)
        self._watch_ok(project, "task", "create", "--id", task_id, "--bash", command, "--backend", backend)

    def create_claude_task(self, project: Project, task_id: str, prompt: str, *, backend: str) -> None:
        """Create a claude TaskDef that runs on `backend` (the stub answers it)."""
        self._check_backend(backend)
        self._watch_ok(project, "task", "create", "--id", task_id, "--claude", prompt, "--backend", backend)

    def create_cron_trigger(self, project: Project, trigger_id: str, cron: str, *, tasks: list[str]) -> None:
        """Create a cron Trigger and link TaskDefs to it."""
        self._watch_ok(project, "trigger", "create", "--id", trigger_id, "--cron", cron)
        for task_id in tasks:
            self._watch_ok(project, "trigger", "add-task", "--trigger", trigger_id, "--task", task_id)

    def cron_due_now(self) -> str:
        """A cron expression due in the container's current minute, and in no
        other minute this year.

        The container clock cannot be injected, so a Trigger is made due by
        naming the current minute. A new Trigger fires only when its first tick
        lands on a due minute, so the caller must tick before the minute ends;
        this waits for the next minute first when the current one is nearly
        over. Every later tick finds nothing due, which is what makes "a tick
        with nothing due" deterministic.
        """
        for _ in range(2):
            r = self._sh("date '+%S %M %H %d %m'")
            if not r.ok:
                raise AssertionError(f"cannot read the container clock: {r.stderr or r.stdout}")
            second, minute, hour, day, month = (int(x) for x in r.stdout.split())
            if 60 - second >= _MINUTE_MARGIN_SECONDS:
                return f"{minute} {hour} {day} {month} *"
            time.sleep(60 - second + 1)
        raise AssertionError("could not find a minute with enough margin to tick in")

    # ── the stub claude ──────────────────────────────────────────────────────

    def set_stub_mode(self, mode: str) -> None:
        """Select how every later call of the stub `claude` behaves."""
        r = self._sh(f"printf '%s\\n' {shlex.quote(mode)} > {STUB_MODE_FILE}")
        if not r.ok:
            raise AssertionError(f"cannot set the stub claude mode: {r.stderr or r.stdout}")

    def stub_calls(self) -> list[StubCall]:
        """Every completed call record of the stub, oldest first.

        The records are host-global, like the store; find a Run's own call with
        `stub_call_for_session`.
        """
        # One line per call: its number, then argv, cwd, mode and prompt, each
        # base64-encoded so NULs and newlines survive. The stub writes `prompt`
        # last, so a record without it is still being written and is skipped.
        script = (
            f"for d in {STUB_CALLS_DIR}/*/; do [ -f \"$d/prompt\" ] || continue; "
            'printf \'%s\' "$(basename "$d")"; '
            'for f in argv cwd mode prompt; do printf \' %s\' "$(base64 < "$d/$f" | tr -d \'\\n\')"; done; '
            "echo; done"
        )
        r = self._sh(script)
        if not r.ok:
            raise AssertionError(f"cannot read the stub claude call records: {r.stderr or r.stdout}")
        calls: list[tuple[int, StubCall]] = []
        for line in r.stdout.splitlines():
            parts = line.split(" ")
            if not parts[0].isdigit():
                continue
            argv, cwd, mode, prompt = (base64.b64decode(p).decode() for p in (parts[1:] + [""] * 4)[:4])
            calls.append(
                (
                    int(parts[0]),
                    StubCall(
                        argv=argv.removesuffix("\x00").split("\x00") if argv else [],
                        cwd=cwd.strip(),
                        mode=mode,
                        prompt=prompt,
                    ),
                )
            )
        return [call for _, call in sorted(calls, key=lambda c: c[0])]

    def stub_call_for_session(self, agent_session_id: str) -> StubCall:
        """The one stub call launched with `--session-id <agent_session_id>`."""
        matches = [c for c in self.stub_calls() if c.session_id == agent_session_id]
        if len(matches) != 1:
            raise AssertionError(
                f"want exactly one stub claude call with --session-id {agent_session_id}, got {len(matches)}: "
                f"{[c.argv for c in self.stub_calls()]}"
            )
        return matches[0]

    # ── driving the daemon ───────────────────────────────────────────────────

    def tick(self, project: Project) -> Result:
        """One daemon tick: `auto watch start --once`, run from a Project.

        A tick evaluates every registered Project, not only this one; the
        Project only supplies the working directory. It dispatches what is due,
        waits for the starts, then reaps once. Raises if the tick fails.
        """
        return self._watch_ok(project, "start", "--once")

    def tick_until_terminal(self, project: Project, run_id: int, timeout: float = 30.0) -> dict:
        """Tick until the Run is completed or failed; return it (`run get`)."""
        deadline = time.time() + timeout
        while True:
            run = self.get_run(project, run_id)
            if run["state"] in TERMINAL_STATES:
                return run
            if time.time() >= deadline:
                raise AssertionError(f"run {run_id} is still {run['state']!r} after {timeout}s of ticks: {run!r}")
            self.tick(project)
            time.sleep(0.5)

    # ── observing ────────────────────────────────────────────────────────────

    def runs(self, project: Project) -> list[dict]:
        """`auto watch run list --project <id>`: this Project's Runs, newest first."""
        payload = self._watch_json(project, "run", "list", "--project", project.id)
        if not isinstance(payload, list):
            raise AssertionError(f"run list printed {type(payload).__name__}, want a JSON array: {payload!r}")
        return payload

    def get_run(self, project: Project, run_id: int) -> dict:
        """`auto watch run get <id>`: one Run, full fidelity."""
        payload = self._watch_json(project, "run", "get", str(run_id))
        if not isinstance(payload, dict) or payload.get("id") != run_id:
            raise AssertionError(f"run get {run_id} returned an unexpected payload: {payload!r}")
        return payload

    def events(self, project: Project, limit: int = 500) -> list[dict]:
        """`auto watch logs --json --project <id>`: this Project's Events, oldest first."""
        payload = self._watch_json(project, "logs", "--json", "-n", str(limit), "--project", project.id)
        if not isinstance(payload, dict) or not isinstance(payload.get("events"), list):
            raise AssertionError(f"logs --json returned an unexpected payload: {payload!r}")
        return sorted(payload["events"], key=lambda e: e.get("id", 0))

    def run_events(self, project: Project, run_id: int, event_type: str | None = None) -> list[dict]:
        """A Run's Events, optionally of one type."""
        return [
            e
            for e in self.events(project)
            if e.get("run_id") == run_id and (event_type is None or e.get("event_type") == event_type)
        ]

    def doctor(self, project: Project) -> tuple[Result, dict]:
        """`auto watch doctor --json` in a Project: the Result and the report.

        Unparsed exit code included, because a failing check is reported by a
        non-zero exit as well as by the payload.
        """
        return self._report(self.watch(project, "doctor", "--json"), "doctor")

    def health(self, project: Project) -> tuple[Result, dict]:
        """`auto watch health --json`: the Result and the report."""
        return self._report(self.watch(project, "health", "--json"), "health")

    @staticmethod
    def _report(r: Result, name: str) -> tuple[Result, dict]:
        try:
            payload = json.loads(r.stdout)
        except ValueError as exc:
            raise AssertionError(
                f"auto watch {name} --json did not print JSON (exit {r.exit_code}): {exc}\n"
                f"stdout: {r.stdout!r}\nstderr: {r.stderr!r}"
            ) from exc
        if not isinstance(payload, dict):
            raise AssertionError(f"auto watch {name} --json printed {type(payload).__name__}, want an object")
        return r, payload

    # ── Backend sessions ─────────────────────────────────────────────────────

    def backend_sessions(self, backend: str) -> list[str]:
        """The names of every session the Backend's manager holds right now."""
        self._check_backend(backend)
        return _SESSION_LISTERS[backend](self)

    def _tmux_sessions(self) -> list[str]:
        r = self._sh("tmux list-sessions -F '#{session_name}'")
        if not r.ok:
            # tmux exits when its last session ends, so no server is no sessions.
            if "no server running" in r.stderr or "No such file or directory" in r.stderr:
                return []
            raise AssertionError(f"cannot list tmux sessions: {r.stderr or r.stdout}")
        return [line for line in r.stdout.splitlines() if line.strip()]

    # ── evidence ─────────────────────────────────────────────────────────────

    def save_evidence(self, project: Project, directory: Path) -> list[Path]:
        """Write a Project's run list, event dump, doctor and health output and
        the stub's call records into `directory`, for use as PR evidence.

        Every file is written even when a command failed: the failure is the
        evidence then. Returns the files written.
        """
        directory.mkdir(parents=True, exist_ok=True)
        captures = {
            "runs.json": self.watch(project, "run", "list", "--project", project.id),
            "events.json": self.watch(project, "logs", "--json", "-n", "500", "--project", project.id),
            "doctor.json": self.watch(project, "doctor", "--json"),
            "health.json": self.watch(project, "health", "--json"),
        }
        written = []
        for filename, r in captures.items():
            body = r.stdout
            if not r.ok:
                body += f"\n# exit {r.exit_code}\n# stderr:\n{r.stderr}"
            path = directory / filename
            path.write_text(body)
            written.append(path)
        calls = [
            {"argv": c.argv, "cwd": c.cwd, "mode": c.mode, "prompt": c.prompt}
            for c in self.stub_calls()
            if c.cwd.startswith(project.path + "/")
        ]
        path = directory / "stub-claude-calls.json"
        path.write_text(json.dumps(calls, indent=2) + "\n")
        written.append(path)
        return written


#: How to list a Backend's sessions, by Backend name.
_SESSION_LISTERS: dict[str, Callable[[WatchFlowScenario], list[str]]] = {
    "tmux": WatchFlowScenario._tmux_sessions,
}
