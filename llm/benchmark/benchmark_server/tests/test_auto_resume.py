"""A run orphaned by a server restart is resumed, not failed.

ORM-only paths run on SQLite. The claim/heartbeat SQL is Postgres-specific;
those tests run when BENCHMARK_TEST_PG_URL points at a Postgres they may create
a scratch schema in.
"""

import asyncio
import os
import time
import uuid
from datetime import datetime, timedelta

import pytest
from sqlalchemy import create_engine, text
from sqlalchemy.dialects.postgresql import JSONB
from sqlalchemy.ext.compiler import compiles
from sqlalchemy.orm import sessionmaker
from sqlalchemy.pool import StaticPool

from benchmark_server.models.benchmark_run import (
    Base,
    BenchmarkRun,
    BenchmarkTestResult,
)
from benchmark_server.utils import run_manager

_real_reconcile = run_manager.reconcile_waiting_tests


@compiles(JSONB, "sqlite")
def _jsonb_on_sqlite(type_, compiler, **kw):
    return "JSON"


@pytest.fixture(autouse=True)
def _no_side_effects(monkeypatch):
    monkeypatch.setattr(run_manager, "_cleanup_run_namespaces", lambda run_id: None)
    monkeypatch.setattr(run_manager, "reconcile_waiting_tests", lambda run_id: None)
    yield
    run_manager._HEARTBEAT_STOP.set()
    if run_manager._HEARTBEAT_THREAD:
        run_manager._HEARTBEAT_THREAD.join(timeout=5)
    with run_manager._OWNED_LOCK:
        run_manager._OWNED_RUNS.clear()
        run_manager._LOST_RUNS.clear()


@pytest.fixture
def sqlite_db(monkeypatch):
    engine = create_engine(
        "sqlite://", connect_args={"check_same_thread": False}, poolclass=StaticPool
    )
    Base.metadata.create_all(engine)
    Session = sessionmaker(bind=engine, expire_on_commit=False)
    monkeypatch.setattr(run_manager, "get_db", Session)
    return Session


@pytest.fixture
def pg_db(monkeypatch):
    url = os.environ.get("BENCHMARK_TEST_PG_URL")
    if not url:
        pytest.skip("BENCHMARK_TEST_PG_URL not set")
    schema = f"auto_resume_test_{uuid.uuid4().hex[:8]}"
    admin = create_engine(url)
    with admin.begin() as conn:
        conn.execute(text(f"CREATE SCHEMA {schema}"))
    engine = create_engine(url, connect_args={"options": f"-csearch_path={schema}"})
    Base.metadata.create_all(engine)
    Session = sessionmaker(bind=engine, expire_on_commit=False)
    monkeypatch.setattr(run_manager, "get_db", Session)
    yield Session
    engine.dispose()
    with admin.begin() as conn:
        conn.execute(text(f"DROP SCHEMA {schema} CASCADE"))
    admin.dispose()


def _add_run(Session, run_id="run1", **fields):
    db = Session()
    run = BenchmarkRun(
        run_id=run_id,
        agent="nubi",
        state=fields.pop("state", "running"),
        phase="running_tests",
        user_id="u",
        account_id="a",
        tenant_id="t",
        errors=[],
        started_at=datetime.now(),
        **fields,
    )
    db.add(run)
    db.commit()
    db.close()


def _add_test(Session, run_id, index, status, conversation_id=None):
    db = Session()
    db.add(
        BenchmarkTestResult(
            run_id=run_id,
            test_id=f"t{index}",
            test_index=index,
            status=status,
            conversation_id=conversation_id,
        )
    )
    db.commit()
    db.close()


def _set_heartbeat(Session, run_id, owner, seconds_ago):
    db = Session()
    db.execute(
        text(
            "UPDATE llm_benchmark_runs SET owner_id = :owner, "
            "heartbeat_at = (now() AT TIME ZONE 'utc') - (:ago * interval '1 second') "
            "WHERE run_id = :run_id"
        ),
        {"owner": owner, "ago": seconds_ago, "run_id": run_id},
    )
    db.commit()
    db.close()


def _run(Session, run_id="run1"):
    db = Session()
    run = db.get(BenchmarkRun, run_id)
    db.close()
    return run


def _statuses(Session, run_id="run1"):
    db = Session()
    rows = db.query(BenchmarkTestResult).filter_by(run_id=run_id).all()
    db.close()
    return {r.test_index: r.status for r in rows}


# --- resume plan ----------------------------------------------------------


def test_resume_requeues_unsubmitted_tests_and_skips_the_rest(sqlite_db):
    _add_run(sqlite_db, progress_total=5)
    _add_test(sqlite_db, "run1", 0, "pass")
    _add_test(sqlite_db, "run1", 1, "fail")
    _add_test(sqlite_db, "run1", 2, "running", conversation_id="conv-2")
    _add_test(sqlite_db, "run1", 3, "running")
    _add_test(sqlite_db, "run1", 4, "pending")

    plan = run_manager._prepare_resume("run1", attempt=1)

    assert plan["skip_indices"] == "0,1,2"
    assert plan["progress_base"] == 3
    assert plan["test_ids_by_index"] == {i: f"t{i}" for i in range(5)}
    assert _statuses(sqlite_db) == {
        0: "pass",
        1: "fail",
        2: "running",
        3: "pending",
        4: "pending",
    }
    assert "resumed automatically" in _run(sqlite_db).errors[-1]["message"]


def test_resume_of_a_run_that_reserved_no_tests_runs_everything(sqlite_db):
    _add_run(sqlite_db)

    plan = run_manager._prepare_resume("run1", attempt=1)

    assert plan["skip_indices"] is None
    assert plan["progress_base"] == 0


def test_resume_that_died_before_reserving_rows_starts_progress_at_zero(sqlite_db):
    _add_run(sqlite_db, progress_total=4)

    plan = run_manager._prepare_resume("run1", attempt=1)

    assert plan["progress_base"] == 0


def test_resume_leaves_a_finished_run_alone(sqlite_db):
    _add_run(sqlite_db, state="completed")

    assert run_manager._prepare_resume("run1", attempt=1) is None


def test_giving_up_releases_the_run_even_if_cleanup_fails(sqlite_db, monkeypatch):
    _add_run(sqlite_db)
    released = []

    def broken_cleanup(run_id):
        raise RuntimeError("kubectl missing")

    monkeypatch.setattr(run_manager, "_cleanup_run_namespaces", broken_cleanup)
    monkeypatch.setattr(run_manager, "release_ownership", released.append)

    with pytest.raises(RuntimeError):
        run_manager.fail_orphaned_run("run1", "gave up")

    assert released == ["run1"]
    assert _run(sqlite_db).state == "failed"


def test_giving_up_fails_the_run_and_errors_its_in_flight_tests(sqlite_db):
    _add_run(sqlite_db)
    _add_test(sqlite_db, "run1", 0, "pass")
    _add_test(sqlite_db, "run1", 1, "running")

    run_manager.fail_orphaned_run("run1", "gave up")

    run = _run(sqlite_db)
    assert run.state == "failed"
    assert run.errors[-1]["message"] == "gave up"
    assert _statuses(sqlite_db) == {0: "pass", 1: "error"}


# --- losing a run to another worker ---------------------------------------


def test_a_process_that_lost_its_run_stops_and_forgets_finished_ones():
    with run_manager._OWNED_LOCK:
        run_manager._OWNED_RUNS.update({"taken", "done", "live"})

    run_manager._settle_owned_runs(
        ["taken", "done", "live"], {"done": "completed", "live": "running"}
    )

    assert run_manager._OWNED_RUNS == {"live"}
    assert run_manager.lost_ownership("taken")
    assert not run_manager.lost_ownership("done")
    assert run_manager.should_proceed("taken") is False


def test_a_run_released_mid_heartbeat_is_not_reported_lost():
    run_manager._settle_owned_runs(["finished"], {})

    assert not run_manager.lost_ownership("finished")


def test_heartbeat_thread_survives_a_crashing_iteration(monkeypatch):
    calls = []

    def boom():
        calls.append(1)
        raise RuntimeError("db pool exhausted")

    monkeypatch.setattr(run_manager, "_heartbeat_once", boom)
    monkeypatch.setattr(run_manager, "HEARTBEAT_SEC", 0.01)
    run_manager._ensure_heartbeat_thread()

    deadline = datetime.now() + timedelta(seconds=5)
    while len(calls) < 3 and datetime.now() < deadline:
        time.sleep(0.01)
    assert len(calls) >= 3
    assert run_manager._HEARTBEAT_THREAD.is_alive()


def test_release_never_raises(monkeypatch):
    def broken_db():
        raise RuntimeError("db down")

    monkeypatch.setattr(run_manager, "get_db", broken_db)

    run_manager.release_ownership("run1")


# --- sweeper decision -----------------------------------------------------


@pytest.fixture
def sweep(monkeypatch):
    calls = {"launched": [], "failed": []}
    monkeypatch.setattr(run_manager, "_orphaned_run_ids", lambda: ["run1"])
    monkeypatch.setattr(
        run_manager,
        "fail_orphaned_run",
        lambda run_id, msg: calls["failed"].append((run_id, msg)),
    )
    monkeypatch.setattr(
        run_manager,
        "_prepare_resume",
        lambda run_id, attempt: {"run_id": run_id, "skip_indices": "0"},
    )
    run_manager.set_resume_launcher(lambda plan: calls["launched"].append(plan))
    yield calls
    run_manager.set_resume_launcher(None)


def test_sweeper_resumes_a_claimed_orphan(monkeypatch, sweep):
    monkeypatch.setattr(run_manager, "_claim_orphaned_run", lambda run_id: 1)

    assert run_manager.resume_orphaned_runs() == 1
    assert sweep["launched"] == [{"run_id": "run1", "skip_indices": "0"}]
    assert sweep["failed"] == []


def test_sweeper_skips_a_run_another_worker_claimed(monkeypatch, sweep):
    monkeypatch.setattr(run_manager, "_claim_orphaned_run", lambda run_id: None)

    assert run_manager.resume_orphaned_runs() == 0
    assert sweep["launched"] == [] and sweep["failed"] == []


def test_sweeper_stops_resuming_after_the_attempt_limit(monkeypatch, sweep):
    monkeypatch.setattr(
        run_manager,
        "_claim_orphaned_run",
        lambda run_id: run_manager.MAX_AUTO_RESUMES + 1,
    )

    assert run_manager.resume_orphaned_runs() == 0
    assert sweep["launched"] == []
    assert sweep["failed"][0][0] == "run1"


def test_sweeper_fails_a_run_it_cannot_relaunch(monkeypatch, sweep):
    monkeypatch.setattr(run_manager, "_claim_orphaned_run", lambda run_id: 1)

    def boom(plan):
        raise ValueError("test fixtures changed")

    run_manager.set_resume_launcher(boom)

    assert run_manager.resume_orphaned_runs() == 0
    assert "test fixtures changed" in sweep["failed"][0][1]


def test_sweeper_waits_until_the_launcher_is_registered(monkeypatch, sweep):
    run_manager.set_resume_launcher(None)
    monkeypatch.setattr(
        run_manager, "_claim_orphaned_run", lambda run_id: pytest.fail("claimed")
    )

    assert run_manager.resume_orphaned_runs() == 0


# --- fixture drift --------------------------------------------------------


def test_resume_refuses_when_fixtures_moved(tmp_path):
    from benchmark_server.controllers.agent_benchmark_controller import (
        _moved_fixtures,
    )

    for name in ("a_test", "c_test"):
        (tmp_path / "fixtures" / name).mkdir(parents=True)
        (tmp_path / "fixtures" / name / "test_case.yaml").write_text("{}")

    assert _moved_fixtures(tmp_path, {0: "a_test", 1: "c_test"}) == []
    assert _moved_fixtures(tmp_path, {"0": "a_test", "1": "c_test"}) == []

    (tmp_path / "fixtures" / "b_test").mkdir()
    (tmp_path / "fixtures" / "b_test" / "test_case.yaml").write_text("{}")

    assert _moved_fixtures(tmp_path, {0: "a_test", 1: "c_test"}) == ["c_test"]


@pytest.mark.parametrize(
    "error", [RuntimeError("user lookup failed"), asyncio.CancelledError()]
)
def test_a_resumed_run_that_crashes_is_failed_not_left_running(
    tmp_path, monkeypatch, error
):
    import threading as th

    from benchmark_server.controllers import agent_benchmark_controller as ctl

    (tmp_path / "fixtures" / "a_test").mkdir(parents=True)
    (tmp_path / "fixtures" / "a_test" / "test_case.yaml").write_text("{}")
    failed = []

    async def crash(*args, **kwargs):
        raise error

    monkeypatch.setattr(ctl, "_resolve_agent_dir", lambda agent: tmp_path)
    monkeypatch.setattr(ctl, "run_agent_benchmark_and_notify", crash)
    monkeypatch.setattr(
        run_manager, "fail_orphaned_run", lambda run_id, msg: failed.append(run_id)
    )

    ctl._launch_resumed_run(
        {
            "run_id": "run1",
            "agent": "nubi",
            "user_id": "u",
            "account_id": "a",
            "tenant_id": "t",
            "skip_indices": None,
            "progress_base": 0,
            "test_ids_by_index": {0: "a_test"},
        }
    )
    for t in th.enumerate():
        if t.name == "benchmark-resume-run1":
            t.join(timeout=5)

    assert failed == ["run1"]


# --- orchestrator ---------------------------------------------------------


def test_resumed_orchestrator_counts_progress_from_where_it_stopped(monkeypatch):
    from benchmark_server import orchestrator

    progress = []
    monkeypatch.setattr(orchestrator, "_load_agent_config", lambda p: {"agent": "x"})
    monkeypatch.setattr(orchestrator, "is_unattended_run", lambda run_id: False)
    monkeypatch.setattr(
        orchestrator,
        "find_test_cases",
        lambda *a, **kw: [("f3", "t3", 3), ("f4", "t4", 4)],
    )
    monkeypatch.setattr(orchestrator, "load_test_case", lambda fp: {"__id__": fp})
    monkeypatch.setattr(orchestrator, "reserve_test_rows", lambda *a: 0)
    monkeypatch.setattr(orchestrator, "add_error", lambda *a: None)
    monkeypatch.setattr(
        orchestrator, "update_progress", lambda *a: progress.append(a[1:3])
    )
    o = orchestrator.TestOrchestrator(parallel_workers=1)
    monkeypatch.setattr(
        o, "_setup_session", lambda *a, **kw: (_ for _ in ()).throw(RuntimeError())
    )
    monkeypatch.setattr(o, "_finalize", lambda *a, **kw: None)

    o.run("/x", "run1", "a", "t", "u", skip_indices="0,1,2", progress_base=3)

    assert progress[0] == (3, 5)


def test_resume_with_nothing_left_is_not_an_error(monkeypatch):
    from benchmark_server import orchestrator

    errors = []
    monkeypatch.setattr(orchestrator, "_load_agent_config", lambda p: {"agent": "x"})
    monkeypatch.setattr(orchestrator, "is_unattended_run", lambda run_id: False)
    monkeypatch.setattr(orchestrator, "find_test_cases", lambda *a, **kw: [])
    monkeypatch.setattr(orchestrator, "add_error", lambda *a: errors.append(a))

    ok = orchestrator.TestOrchestrator(parallel_workers=1).run(
        "/x", "run1", "a", "t", "u", skip_indices="0,1"
    )

    assert ok is True and errors == []


# --- claim and heartbeat (Postgres) ---------------------------------------


def test_claim_takes_a_stale_orphan_exactly_once(pg_db, monkeypatch):
    _add_run(pg_db)
    _set_heartbeat(pg_db, "run1", "dead-pod", seconds_ago=600)

    monkeypatch.setattr(run_manager, "process_owner_id", lambda: "worker-a")
    assert run_manager._orphaned_run_ids() == ["run1"]
    assert run_manager._claim_orphaned_run("run1") == 1

    monkeypatch.setattr(run_manager, "process_owner_id", lambda: "worker-b")
    assert run_manager._orphaned_run_ids() == []
    assert run_manager._claim_orphaned_run("run1") is None
    assert _run(pg_db).owner_id == "worker-a"


def test_claim_leaves_a_live_run_alone(pg_db, monkeypatch):
    _add_run(pg_db)
    _set_heartbeat(pg_db, "run1", "live-pod", seconds_ago=10)
    monkeypatch.setattr(run_manager, "process_owner_id", lambda: "worker-a")

    assert run_manager._orphaned_run_ids() == []
    assert run_manager._claim_orphaned_run("run1") is None


def test_unowned_and_finished_runs_are_not_orphans(pg_db, monkeypatch):
    _add_run(pg_db, run_id="legacy")
    _add_run(pg_db, run_id="done", state="completed")
    _set_heartbeat(pg_db, "done", "dead-pod", seconds_ago=600)
    monkeypatch.setattr(run_manager, "process_owner_id", lambda: "worker-a")

    assert run_manager._orphaned_run_ids() == []


def test_each_claim_counts_an_attempt(pg_db, monkeypatch):
    _add_run(pg_db)
    for attempt, owner in ((1, "worker-a"), (2, "worker-b")):
        _set_heartbeat(pg_db, "run1", "dead-pod", seconds_ago=600)
        monkeypatch.setattr(run_manager, "process_owner_id", lambda o=owner: o)
        assert run_manager._claim_orphaned_run("run1") == attempt


def test_release_clears_only_our_own_ownership(pg_db, monkeypatch):
    _add_run(pg_db)
    monkeypatch.setattr(run_manager, "process_owner_id", lambda: "worker-a")
    run_manager.take_ownership("run1")
    run = _run(pg_db)
    assert run.owner_id == "worker-a" and run.heartbeat_at is not None

    monkeypatch.setattr(run_manager, "process_owner_id", lambda: "worker-b")
    run_manager.release_ownership("run1")
    assert _run(pg_db).owner_id == "worker-a"

    monkeypatch.setattr(run_manager, "process_owner_id", lambda: "worker-a")
    run_manager.release_ownership("run1")
    run = _run(pg_db)
    assert run.owner_id is None and run.heartbeat_at is None


def test_heartbeat_keeps_an_owned_run_fresh(pg_db, monkeypatch):
    _add_run(pg_db)
    monkeypatch.setattr(run_manager, "process_owner_id", lambda: "worker-a")
    monkeypatch.setattr(run_manager, "HEARTBEAT_SEC", 0.05)
    run_manager.take_ownership("run1")
    _set_heartbeat(pg_db, "run1", "worker-a", seconds_ago=600)

    def heartbeat_age():
        db = pg_db()
        try:
            return db.execute(
                text(
                    "SELECT EXTRACT(EPOCH FROM (now() AT TIME ZONE 'utc') - heartbeat_at) "
                    "FROM llm_benchmark_runs WHERE run_id = 'run1'"
                )
            ).scalar()
        finally:
            db.close()

    deadline = datetime.now() + timedelta(seconds=5)
    while heartbeat_age() > 60 and datetime.now() < deadline:
        time.sleep(0.05)
    assert heartbeat_age() < 60


def test_heartbeat_notices_another_worker_took_the_run(pg_db, monkeypatch):
    _add_run(pg_db)
    monkeypatch.setattr(run_manager, "process_owner_id", lambda: "worker-a")
    monkeypatch.setattr(run_manager, "HEARTBEAT_SEC", 0.05)
    run_manager.take_ownership("run1")
    _set_heartbeat(pg_db, "run1", "worker-b", seconds_ago=0)

    deadline = datetime.now() + timedelta(seconds=5)
    while not run_manager.lost_ownership("run1") and datetime.now() < deadline:
        time.sleep(0.05)
    assert run_manager.lost_ownership("run1")
    assert _run(pg_db).owner_id == "worker-b"


def test_claim_refreshes_updated_at(pg_db, monkeypatch):
    _add_run(pg_db)
    db = pg_db()
    db.execute(
        text(
            "UPDATE llm_benchmark_runs SET updated_at = now() - interval '1 hour' "
            "WHERE run_id = 'run1'"
        )
    )
    db.commit()
    db.close()
    _set_heartbeat(pg_db, "run1", "dead-pod", seconds_ago=600)
    monkeypatch.setattr(run_manager, "process_owner_id", lambda: "worker-a")
    old_updated_at = _run(pg_db).updated_at

    run_manager._claim_orphaned_run("run1")

    assert _run(pg_db).updated_at > old_updated_at


def test_startup_migration_adds_the_idempotency_index(pg_db, monkeypatch):
    from benchmark_server.utils import db_utils

    engine = pg_db.kw["bind"]
    with engine.begin() as conn:
        conn.execute(text("DROP INDEX uq_llm_benchmark_runs_tenant_idempotency"))
    monkeypatch.setattr(db_utils, "db_engine", engine)

    db_utils._apply_migrations()

    with engine.connect() as conn:
        found = conn.execute(
            text(
                "SELECT count(*) FROM pg_indexes "
                "WHERE indexname = 'uq_llm_benchmark_runs_tenant_idempotency'"
            )
        ).scalar()
    assert found == 1


def test_a_racing_duplicate_key_keeps_the_first_run(pg_db):
    first = run_manager.create_run("nubi", tenant_id="t", idempotency_key="k")
    second = run_manager.create_run("nubi", tenant_id="t", idempotency_key="k")
    other_tenant = run_manager.create_run("nubi", tenant_id="t2", idempotency_key="k")

    assert run_manager.find_run_by_idempotency_key("k", "t") == first
    assert _run(pg_db, second) is None
    assert run_manager.find_run_by_idempotency_key("k", "t2") == other_tenant


# --- unattended runs skip the agent's questions ---------------------------


def _waiting(cid="conv-1", agent="agent-1"):
    from benchmark_server.utils.llm_client import LLMResult

    return LLMResult(
        status="WAITING",
        data={"data": {"conversation_id": cid}},
        followups=[{"question": "Which namespace?", "agent_id": agent}],
    )


@pytest.fixture
def skips(monkeypatch):
    from benchmark_server import orchestrator
    from benchmark_server.utils.llm_client import LLMResult

    calls = []

    def fake_skip(cid, agent_id, account_id, tenant_id, user_id):
        calls.append((cid, agent_id))
        return LLMResult(status="COMPLETED", data={"data": {"conversation_id": cid}})

    monkeypatch.setattr(orchestrator, "skip_followup", fake_skip)
    return calls


class _Session:
    account_id, tenant_id, user_id = "a", "t", "u"


def test_unattended_run_skips_an_unanswered_question(skips):
    from benchmark_server import orchestrator

    result = orchestrator._skip_unanswered_questions(
        _waiting(), {"__id__": "97"}, _Session(), {"unattended": True}
    )

    assert skips == [("conv-1", "agent-1")]
    assert result.status == "COMPLETED"


def test_dashboard_run_still_waits_for_a_person(skips):
    from benchmark_server import orchestrator

    waiting = _waiting()
    result = orchestrator._skip_unanswered_questions(
        waiting, {"__id__": "97"}, _Session(), {"unattended": False}
    )

    assert skips == [] and result is waiting


def test_a_fixture_can_opt_out_of_skipping(skips):
    from benchmark_server import orchestrator

    waiting = _waiting()
    result = orchestrator._skip_unanswered_questions(
        waiting,
        {"__id__": "97", "auto_skip_questions": False},
        _Session(),
        {"unattended": True},
    )

    assert skips == [] and result is waiting


def test_skipping_stops_after_three_questions(monkeypatch):
    from benchmark_server import orchestrator

    calls = []

    def keeps_asking(cid, agent_id, *a):
        calls.append(cid)
        return _waiting(cid)

    monkeypatch.setattr(orchestrator, "skip_followup", keeps_asking)

    result = orchestrator._skip_unanswered_questions(
        _waiting(), {"__id__": "97"}, _Session(), {"unattended": True}
    )

    assert len(calls) == 3 and result.status == "WAITING"


def test_skip_followup_sends_a_dismiss_then_polls(monkeypatch):
    from benchmark_server.utils import llm_client

    sent, polled = [], []

    class _Resp:
        status_code = 200
        text = "{}"

    def fake_post(url, headers, data, timeout):
        import json

        sent.append((url, json.loads(data)))
        return _Resp()

    monkeypatch.setattr(llm_client.requests, "post", fake_post)
    monkeypatch.setattr(
        llm_client,
        "_poll_for_result",
        lambda initial, *a: polled.append(initial)
        or llm_client.LLMResult(status="COMPLETED"),
    )

    result = llm_client.skip_followup("conv-1", "agent-1", "a", "t", "u")

    url, body = sent[0]
    assert url.endswith("/v1/completions/chat")
    assert body["resolution"] == "dismiss"
    assert (body["conversation_id"], body["agent_id"]) == ("conv-1", "agent-1")
    assert polled == [{"data": {"conversation_id": "conv-1"}}]
    assert result.status == "COMPLETED"


def test_only_service_key_runs_are_unattended(sqlite_db):
    workflow = run_manager.create_run("nubi", tenant_id="t", unattended=True)
    dashboard = run_manager.create_run("nubi", tenant_id="t")

    assert run_manager.is_unattended_run(workflow) is True
    assert run_manager.is_unattended_run(dashboard) is False


def test_service_key_login_marks_the_caller_unattended(monkeypatch):
    from benchmark_server.middleware import auth

    monkeypatch.setenv("BENCHMARK_SERVICE_KEY", "k")
    monkeypatch.setenv("BENCHMARK_SERVICE_USER_ID", "svc-user")

    assert auth._extract_user_from_service_key("k").via_service_key is True
    assert auth.AuthUser(user_id="person").via_service_key is False


# --- a test that expects a question scores the question --------------------


def test_a_test_expecting_a_question_scores_the_question():
    from benchmark_server import orchestrator

    assert (
        orchestrator._question_as_answer(_waiting(), {"expects_question": True})
        == "Which namespace?"
    )


def test_other_tests_never_treat_a_question_as_the_answer():
    from benchmark_server import orchestrator

    assert orchestrator._question_as_answer(_waiting(), {}) is None


def test_a_finished_answer_is_scored_as_usual():
    from benchmark_server import orchestrator
    from benchmark_server.utils.llm_client import LLMResult

    done = LLMResult(status="COMPLETED", data={"data": {}})

    assert orchestrator._question_as_answer(done, {"expects_question": True}) is None


def test_the_clarification_test_is_marked_as_expecting_a_question():
    from pathlib import Path

    from llm.agents.common.fixtures import load_test_case

    fixture = (
        Path(__file__).resolve().parents[2]
        / "llm/agents/nubi/fixtures/97_logs_clarification_needed/test_case.yaml"
    )

    assert load_test_case(str(fixture))["expects_question"] is True


def test_a_failed_skip_comes_back_as_an_error_not_a_crash(monkeypatch):
    from benchmark_server import orchestrator
    from benchmark_server.utils.llm_client import ErrorCategory, LLMResult

    monkeypatch.setattr(
        orchestrator,
        "skip_followup",
        lambda *a: LLMResult(
            error_category=ErrorCategory.NETWORK, error_message="timed out"
        ),
    )

    result = orchestrator._skip_unanswered_questions(
        _waiting(), {"__id__": "97"}, _Session(), {"unattended": True}
    )

    assert result.error_category == ErrorCategory.NETWORK and result.data is None


# --- runs that must finish on their own -------------------------------------


class _Resp:
    status_code = 200

    def __init__(self, body):
        self._body = body

    def json(self):
        return self._body


def test_a_wait_with_no_pending_question_keeps_polling(monkeypatch):
    from benchmark_server.utils import llm_client

    question = {"question": "Allow this change?", "agent_id": "a1"}
    pending = iter([[], [question]])
    monkeypatch.setattr(llm_client.time, "sleep", lambda s: None)
    monkeypatch.setattr(llm_client, "_service_token", lambda: "")
    monkeypatch.setattr(llm_client, "_transform_conversation_response", lambda c: c)
    monkeypatch.setattr(llm_client, "_extract_followup_data", lambda c: None)
    monkeypatch.setattr(llm_client, "_extract_all_followups", lambda c: next(pending))
    monkeypatch.setattr(
        llm_client.requests,
        "post",
        lambda *a, **k: _Resp({"data": {"status": "WAITING"}}),
    )

    result = llm_client._poll_for_result(
        {"data": {"conversation_id": "c1"}}, "a", "t", "u", timeout=60, poll_interval=0
    )

    assert result.status == "WAITING" and result.followups == [question]


def _reconcile(monkeypatch, conversation):
    from benchmark_server.utils import llm_client

    monkeypatch.setattr(llm_client, "fetch_conversation", lambda *a: conversation)
    monkeypatch.setattr(run_manager, "_stamp_answer_duration", lambda *a: None)
    return _real_reconcile("run1", nudge_complete=False)


def _age_test(Session, seconds):
    db = Session()
    db.query(BenchmarkTestResult).filter_by(run_id="run1").update(
        {"updated_at": datetime.now() - timedelta(seconds=seconds)},
        synchronize_session=False,
    )
    db.commit()
    db.close()


def test_a_wait_with_no_pending_question_is_still_running(sqlite_db, monkeypatch):
    from benchmark_server.utils.llm_client import LLMResult

    _add_run(sqlite_db)
    _add_test(sqlite_db, "run1", 0, "waiting", conversation_id="c1")

    _reconcile(monkeypatch, LLMResult(status="WAITING", followups=[]))

    assert _statuses(sqlite_db) == {0: "running"}


def test_an_unattended_run_gives_up_on_a_test_stuck_too_long(sqlite_db, monkeypatch):
    from benchmark_server.utils.llm_client import LLMResult

    monkeypatch.delenv("BENCHMARK_HARD_TIMEOUT_SEC", raising=False)
    _add_run(sqlite_db, unattended=True)
    _add_test(sqlite_db, "run1", 0, "running", conversation_id="c1")
    _age_test(sqlite_db, run_manager.UNATTENDED_HARD_TIMEOUT_SEC + 60)

    _reconcile(monkeypatch, LLMResult(status="IN_PROGRESS"))

    assert _statuses(sqlite_db) == {0: "timeout"}


def test_a_dashboard_run_keeps_waiting_for_a_person(sqlite_db, monkeypatch):
    from benchmark_server.utils.llm_client import LLMResult

    monkeypatch.delenv("BENCHMARK_HARD_TIMEOUT_SEC", raising=False)
    _add_run(sqlite_db)
    _add_test(sqlite_db, "run1", 0, "running", conversation_id="c1")
    _age_test(sqlite_db, run_manager.UNATTENDED_HARD_TIMEOUT_SEC + 60)

    _reconcile(monkeypatch, LLMResult(status="IN_PROGRESS"))

    assert _statuses(sqlite_db) == {0: "running"}


class _InlineThread:
    def __init__(self, target, args=(), daemon=None):
        self._target, self._args = target, args

    def start(self):
        self._target(*self._args)


def test_finishing_a_run_emails_the_report_once(sqlite_db, monkeypatch):
    sent = []
    monkeypatch.setattr(run_manager, "_send_report_email", sent.append)
    monkeypatch.setattr(run_manager.threading, "Thread", _InlineThread)
    _add_run(sqlite_db)
    _add_test(sqlite_db, "run1", 0, "pass")

    assert run_manager.complete_run("run1") is True
    assert run_manager.complete_run("run1") is True

    assert sent == ["run1"]


def test_a_run_with_a_waiting_test_sends_nothing_yet(sqlite_db, monkeypatch):
    sent = []
    monkeypatch.setattr(run_manager, "_send_report_email", sent.append)
    monkeypatch.setattr(run_manager.threading, "Thread", _InlineThread)
    _add_run(sqlite_db)
    _add_test(sqlite_db, "run1", 0, "waiting")

    assert run_manager.complete_run("run1") is False
    assert sent == []


def test_the_report_goes_to_the_runs_owner_and_ccs(sqlite_db, monkeypatch):
    import os as _os

    from benchmark_server.utils import db_utils, email_utils

    _add_run(sqlite_db, cc_emails=["cc@example.com"])
    report = {
        "metadata": {"run_name": "Weekly Nubi benchmark", "agent": "nubi"},
        "summary": {"overall_accuracy": 91.5},
    }
    monkeypatch.setattr(run_manager, "get_report", lambda run_id: report)
    monkeypatch.setattr(db_utils, "get_user_email", lambda uid: f"{uid}@example.com")
    sent = []

    def _capture(to, subject, body, attachments, cc):
        sent.append((to, subject, cc, _os.path.exists(attachments[0])))

    monkeypatch.setattr(email_utils, "_send_email_sync", _capture)

    run_manager._send_report_email("run1")

    assert sent == [
        (
            "u@example.com",
            "Weekly Nubi benchmark Benchmark Report - 91.5% Accuracy",
            ["cc@example.com"],
            True,
        )
    ]
