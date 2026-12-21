"""Fixtures for the watch-flow scenario.

The host container comes up once per session and runs the scenario readiness
gates before any test drives a tick. The store is host-global and a tick
evaluates every registered Project, so each test registers a Project of its own
(`project`) and reads runs and events filtered to it.

Every test that takes `project` leaves its run list, event dump, doctor and
health output and stub call records under the evidence directory, whether it
passed or failed: `harness/.evidence/watch-flow/<test>/` by default,
`$HARNESS_EVIDENCE_DIR/watch-flow/<test>/` when that is set.
"""

from __future__ import annotations

import os
import re
from pathlib import Path

import pytest

from harness.scenarios.watch_flow import BACKENDS, STUB_MODE_SUCCEED, Project, WatchFlowScenario

# harness/tests/watch_flow/conftest.py -> parents[2] == harness/
_DEFAULT_EVIDENCE_ROOT = Path(__file__).resolve().parents[2] / ".evidence"


@pytest.fixture(scope="session")
def watch_flow() -> WatchFlowScenario:
    s = WatchFlowScenario()
    s.up(build=True, timeout=600)
    yield s
    s.down()


@pytest.fixture(params=BACKENDS)
def backend(request: pytest.FixtureRequest) -> str:
    """The Backend the test's TaskDefs run on. One value today: tmux."""
    return request.param


@pytest.fixture(autouse=True)
def stub_succeeds(watch_flow: WatchFlowScenario) -> None:
    """Every test starts with the stub claude in its default mode."""
    watch_flow.set_stub_mode(STUB_MODE_SUCCEED)


def _slug(nodeid_name: str) -> str:
    """`test_bash_run[tmux]` -> `bash-run-tmux`: a valid Project id."""
    return re.sub(r"[^a-z0-9]+", "-", nodeid_name.lower().removeprefix("test_")).strip("-")


@pytest.fixture
def project(watch_flow: WatchFlowScenario, request: pytest.FixtureRequest) -> Project:
    """A freshly registered Project for this test; its evidence is saved after."""
    slug = _slug(request.node.name)
    p = watch_flow.register_project(slug)
    yield p
    root = Path(os.environ.get("HARNESS_EVIDENCE_DIR") or _DEFAULT_EVIDENCE_ROOT)
    watch_flow.save_evidence(p, root / watch_flow.name / slug)
