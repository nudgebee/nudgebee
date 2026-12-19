"""One module's document load must not hold the daily refresh open forever.

The loaders have no deadline of their own and the all-modules refresh holds a
single lock until they all return, so one hang left every later refresh
answering "already running" until the pod restarted.
"""

import threading
import time

import pytest

from controllers import document_controller as dc
from utils.config import Config


@pytest.fixture
def hung_loader():
    """A loader that blocks until the test is done with it.

    Sleeping for a fixed span would leave the abandoned thread running after
    the test returned, so each test releases its loader on the way out.
    """
    release = threading.Event()
    entered = threading.Event()

    def loader(account_ids, force):
        entered.set()
        release.wait(60)

    try:
        yield loader, entered
    finally:
        release.set()


def test_a_hung_loader_is_abandoned(monkeypatch, hung_loader):
    monkeypatch.setattr(Config, "load_module_timeout_seconds", 1)
    loader, entered = hung_loader

    started = time.monotonic()
    assert dc._load_one_module("hangs", loader, None, False) is False
    assert entered.is_set(), "the loader did run"
    assert time.monotonic() - started < 10, "gave up instead of waiting for the loader"


def test_the_next_module_still_loads_after_one_hangs(monkeypatch, hung_loader):
    monkeypatch.setattr(Config, "load_module_timeout_seconds", 1)
    loader, _ = hung_loader
    ran = []

    def quick(account_ids, force):
        ran.append("quick")

    dc._load_one_module("hangs", loader, None, False)
    assert dc._load_one_module("quick", quick, None, False) is True
    assert ran == ["quick"]


def test_a_loaders_error_still_reaches_the_caller(monkeypatch):
    """_load_all_docs logs and moves on per module; swallowing here would hide that."""
    monkeypatch.setattr(Config, "load_module_timeout_seconds", 30)

    def boom(account_ids, force):
        raise RuntimeError("loader blew up")

    with pytest.raises(RuntimeError, match="loader blew up"):
        dc._load_one_module("boom", boom, None, False)


def test_an_abandoned_loader_that_later_fails_says_so(monkeypatch):
    """The caller has moved on by then, so this log is the only record of it."""
    monkeypatch.setattr(Config, "load_module_timeout_seconds", 1)
    release = threading.Event()
    errors = []

    class RecordingLogger:
        def error(self, msg, *args, **kwargs):
            errors.append(msg)

        def info(self, msg, *args, **kwargs):
            pass

        def warning(self, msg, *args, **kwargs):
            pass

    monkeypatch.setattr(dc, "logger", RecordingLogger())

    def late_boom(account_ids, force):
        release.wait(60)
        raise RuntimeError("fell over after we gave up")

    try:
        assert dc._load_one_module("late", late_boom, None, False) is False
        release.set()
        deadline = time.monotonic() + 10
        while time.monotonic() < deadline:
            if any("fell over after we gave up" in m for m in errors):
                break
            time.sleep(0.05)
    finally:
        release.set()

    assert any("fell over after we gave up" in m for m in errors), errors


# A restart partway through the daily refresh left the knowledge bases it had
# not reached stale until the next day: collections existed, so the startup
# load skipped. kb_catchup_due decides whether a starting pod should catch up.
# Pure, so these run without a database.
from rag.core.documents.processing import kb_catchup_due  # noqa: E402

WINDOW_H = 24
BACKOFF_M = 60


def test_a_knowledge_base_that_missed_a_refresh_is_due():
    assert kb_catchup_due([(30.0, 120.0)], WINDOW_H, BACKOFF_M)


def test_one_that_never_loaded_is_due():
    # hours_since_load is None when last_loaded_at is NULL.
    assert kb_catchup_due([(None, 120.0)], WINDOW_H, BACKOFF_M)


def test_one_with_no_attempt_recorded_is_due():
    # minutes_since_attempt would be None if updated_at were ever NULL. It is
    # NOT NULL today, but this function cannot see that constraint.
    assert kb_catchup_due([(30.0, None)], WINDOW_H, BACKOFF_M)


def test_a_recently_loaded_one_is_not_due():
    assert not kb_catchup_due([(10.1, 600.0)], WINDOW_H, BACKOFF_M)


def test_a_recent_attempt_holds_off_the_retry():
    """The loop guard: a pod that died mid-load recorded the attempt, so the
    next one waits rather than reloading on every restart."""
    assert not kb_catchup_due([(30.0, 5.0)], WINDOW_H, BACKOFF_M)


def test_nothing_to_catch_up_is_not_due():
    assert not kb_catchup_due([], WINDOW_H, BACKOFF_M)


def test_one_due_among_several_is_enough():
    rows = [(1.0, 600.0), (30.0, 600.0), (2.0, 600.0)]
    assert kb_catchup_due(rows, WINDOW_H, BACKOFF_M)
