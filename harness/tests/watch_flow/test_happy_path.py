"""watch-flow happy path: the real daemon schedules and completes a Run.

Four cases, each on its own Project and each parameterised by Backend:

1. a bash TaskDef on a cron Trigger is dispatched by one tick and reaped by a
   later one;
2. a claude TaskDef completes in a worktree under the Session id the daemon
   assigned;
3. a tick with nothing due dispatches nothing;
4. `auto watch doctor` and `auto watch health` report no failures afterwards.

No fault injection here: every Run in this file is expected to succeed.
"""

from __future__ import annotations

from harness.scenarios.watch_flow import STUB_OUTPUT_FILE, Project, WatchFlowScenario

#: Long enough that the Run outlives the tick that dispatched it (a tick reaps
#: once, 250ms after its starts), so dispatch and reap are seen on separate ticks.
BASH_COMMAND = "sleep 3; echo hello-from-watch-flow"
BASH_MARKER = "hello-from-watch-flow"
CLAUDE_PROMPT = "Tidy the docs folder."


def _dispatch_one(watch_flow: WatchFlowScenario, project: Project) -> dict:
    """Tick once and return the single Run the tick dispatched for the Project."""
    watch_flow.tick(project)
    runs = watch_flow.runs(project)
    assert len(runs) == 1, f"want exactly one run after the dispatching tick, got {runs!r}"
    return runs[0]


def _bash_project(watch_flow: WatchFlowScenario, project: Project, backend: str) -> None:
    """One bash TaskDef on a cron Trigger that is due now."""
    watch_flow.create_bash_task(project, "say-hello", BASH_COMMAND, backend=backend)
    watch_flow.create_cron_trigger(project, "due-now", watch_flow.cron_due_now(), tasks=["say-hello"])


def test_bash_run_is_dispatched_then_reaped(watch_flow: WatchFlowScenario, project: Project, backend: str) -> None:
    """Case 1: one tick dispatches a bash TaskDef, a later tick reaps it."""
    _bash_project(watch_flow, project, backend)

    # Tick 1 dispatches: the Run is running on the Backend and not yet reaped.
    listed = _dispatch_one(watch_flow, project)
    run_id = listed["id"]
    assert listed["state"] == "running", f"want the run still running after the dispatching tick: {listed!r}"
    assert listed["task"] == "say-hello" and listed["trigger"] == "due-now"
    assert listed["backend"] == backend

    running = watch_flow.get_run(project, run_id)
    assert running["binding"]["manager"] == backend
    session = running["binding"]["target"]
    assert session in watch_flow.backend_sessions(backend), (
        f"the running run's session {session!r} is not held by {backend}: {watch_flow.backend_sessions(backend)!r}"
    )
    assert watch_flow.run_events(project, run_id, "task_started"), "no task_started event after the dispatching tick"
    assert not watch_flow.run_events(project, run_id, "task_completed"), "the run was reaped by the dispatching tick"

    # A later tick reaps it.
    done = watch_flow.tick_until_terminal(project, run_id)
    assert done["state"] == "completed", f"want completed: {done!r}"
    assert done["exit_code"] == 0
    assert done["failure_reason"] is None
    assert BASH_MARKER in done["output_tail"], f"the command's output was not captured: {done['output_tail']!r}"
    # A bash TaskDef runs in the primary checkout, with no worktree.
    assert not done["worktree_path"]

    assert len(watch_flow.run_events(project, run_id, "task_started")) == 1
    completed = watch_flow.run_events(project, run_id, "task_completed")
    assert len(completed) == 1, f"want one task_completed event, got {completed!r}"
    assert completed[0]["metadata"]["exit_code"] == 0
    assert not watch_flow.run_events(project, run_id, "task_failed")

    # No session is left behind.
    assert session not in watch_flow.backend_sessions(backend), f"session {session!r} outlived its run"
    assert watch_flow.backend_sessions(backend) == [], "the Backend still holds a session after the only run ended"


def test_claude_run_completes_in_a_worktree_under_its_session_id(
    watch_flow: WatchFlowScenario, project: Project, backend: str
) -> None:
    """Case 2: a claude TaskDef completes; the row's agent_session_id is the
    --session-id the agent was launched with; it ran in a worktree."""
    watch_flow.create_claude_task(project, "tidy-docs", CLAUDE_PROMPT, backend=backend)
    watch_flow.create_cron_trigger(project, "due-now", watch_flow.cron_due_now(), tasks=["tidy-docs"])

    listed = _dispatch_one(watch_flow, project)
    run_id = listed["id"]
    assert listed["backend"] == backend
    agent_session_id = listed["agent_session_id"]
    assert agent_session_id, f"a claude run must carry an agent_session_id: {listed!r}"

    done = watch_flow.tick_until_terminal(project, run_id)
    assert done["state"] == "completed", f"want completed: {done!r}"
    assert done["exit_code"] == 0
    assert done["task_type"] == "claude"

    # The stub recorded exactly one call under that Session id, and both rungs
    # of the run resource report the same id.
    call = watch_flow.stub_call_for_session(agent_session_id)
    assert call.session_id == agent_session_id
    assert done["agent_session_id"] == agent_session_id
    assert watch_flow.runs(project)[0]["agent_session_id"] == agent_session_id
    assert CLAUDE_PROMPT in call.prompt, f"the TaskDef's prompt did not reach the agent: {call.prompt!r}"

    # It ran in a worktree of the Project, not in the primary checkout.
    worktree = done["worktree_path"]
    assert worktree, f"a claude run must record its worktree: {done!r}"
    assert call.cwd == worktree, f"the agent ran in {call.cwd!r}, the run row says {worktree!r}"
    assert call.cwd != project.path
    assert call.cwd.startswith(project.path + "/")
    listed_worktrees = watch_flow._sh("git worktree list --porcelain", cwd=project.path).stdout
    assert f"worktree {worktree}\n" in listed_worktrees, f"{worktree} is not a git worktree of the Project"
    # The stub's output file landed in the worktree and nowhere near the checkout.
    assert watch_flow._sh(f"test -f {worktree}/{STUB_OUTPUT_FILE}").ok
    assert not watch_flow._sh(f"test -e {project.path}/{STUB_OUTPUT_FILE}").ok

    assert len(watch_flow.run_events(project, run_id, "task_completed")) == 1
    assert done["binding"]["target"] not in watch_flow.backend_sessions(backend)


def test_tick_with_nothing_due_dispatches_nothing(
    watch_flow: WatchFlowScenario, project: Project, backend: str
) -> None:
    """Case 3: once the Trigger has fired, a further tick starts no Run."""
    _bash_project(watch_flow, project, backend)
    run_id = _dispatch_one(watch_flow, project)["id"]
    watch_flow.tick_until_terminal(project, run_id)

    runs_before = watch_flow.runs(project)
    events_before = watch_flow.events(project)

    tick = watch_flow.tick(project)

    assert watch_flow.runs(project) == runs_before, "a tick with nothing due changed the Project's runs"
    new_events = watch_flow.events(project)[len(events_before) :]
    dispatched = [e for e in new_events if e["event_type"] in ("task_reserved", "task_started")]
    assert not dispatched, f"a tick with nothing due dispatched: {dispatched!r}"
    assert f"project={project.id} " not in "".join(
        line for line in tick.stdout.splitlines(keepends=True) if "task_" in line
    ), f"the tick reported task activity for the Project:\n{tick.stdout}"
    assert watch_flow.backend_sessions(backend) == []


def test_doctor_and_health_report_no_failures_after_runs(
    watch_flow: WatchFlowScenario, project: Project, backend: str
) -> None:
    """Case 4: after a bash Run and a claude Run, doctor and health are clean."""
    watch_flow.create_bash_task(project, "say-hello", BASH_COMMAND, backend=backend)
    watch_flow.create_claude_task(project, "tidy-docs", CLAUDE_PROMPT, backend=backend)
    watch_flow.create_cron_trigger(project, "due-now", watch_flow.cron_due_now(), tasks=["say-hello", "tidy-docs"])

    watch_flow.tick(project)
    runs = watch_flow.runs(project)
    assert sorted(r["task"] for r in runs) == ["say-hello", "tidy-docs"], f"want one run per TaskDef: {runs!r}"
    for r in runs:
        done = watch_flow.tick_until_terminal(project, r["id"])
        assert done["state"] == "completed" and done["exit_code"] == 0, f"want completed with exit 0: {done!r}"

    result, report = watch_flow.doctor(project)
    assert result.ok, f"auto watch doctor exited {result.exit_code}:\n{result.stdout}\n{result.stderr}"
    assert report["status"] == "ok"
    by_status: dict[str, list[str]] = {}
    for check in report["checks"]:
        by_status.setdefault(check["status"], []).append(check["name"])
    assert "fail" not in by_status, f"doctor reports failing checks: {by_status['fail']!r}"
    # No daemon runs between ticks here, which doctor rightly warns about; it is
    # the only thing it may warn about.
    assert by_status.get("warn", []) in ([], ["daemon_process"]), f"unexpected doctor warnings: {by_status!r}"
    assert "unknown" not in by_status, f"doctor could not evaluate: {by_status['unknown']!r}"
    assert backend in report["stats"]["backends"]["registered"]
    assert report["stats"]["runs"]["active"] == 0

    result, report = watch_flow.health(project)
    assert result.ok, f"auto watch health exited {result.exit_code}:\n{result.stdout}\n{result.stderr}"
    assert report["issues"] == [], f"health reports issues: {report['issues']!r}"
