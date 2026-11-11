"""A daily email sent on demand (Send now) reaches its recipients even when a
rule stops the scheduled one, and "only me" reaches the caller alone. Nothing
else gets past a rule this way."""

import asyncio

from notifications_server.processors import notification as processor_module
from notifications_server.processors.notification import NotificationProcessor

TENANT = "00000000-0000-0000-0000-000000000001"
DROP = {"action": "drop", "mappings": []}
DELIVER = {"action": "deliver_defaults", "mappings": []}


def _rule(platform="email", channels=None, suppressed=False):
    return {
        "rule_id": "r1",
        "suppressed": suppressed,
        "platform": platform,
        "channels": channels,
        "expires_at": None,
        "delivery_mode": "real_time",
        "severity": None,
    }


def _rules_for(monkeypatch, task, matched, policy):
    class _NoSession:
        def __call__(self):
            return self

        async def __aenter__(self):
            return None

        async def __aexit__(self, *exc):
            return False

    class _Matcher:
        async def match_notification_rules(self, *_args):
            return matched, task["source"]

    class _Defaults:
        async def get_default_policy(self, _tenant, _source):
            return policy

    monkeypatch.setattr(processor_module.BaseDB, "async_session", staticmethod(lambda engine: _NoSession()))
    processor = NotificationProcessor.__new__(NotificationProcessor)
    processor.engine = None
    processor._rule_matcher = _Matcher()
    processor._rules_service = _Defaults()
    return asyncio.run(processor._get_configured_email_rules(TENANT, task))


def test_send_now_goes_out_when_the_default_drops_it(monkeypatch):
    task = {"source": "daily_recap", "manual": True}
    assert _rules_for(monkeypatch, task, [], DROP) == ([], [], True)


def test_send_now_goes_out_past_a_dont_send_rule(monkeypatch):
    task = {"source": "daily_recap", "manual": True}
    assert _rules_for(monkeypatch, task, [_rule(suppressed=True)], DELIVER) == ([], [], True)


def test_send_now_follows_a_send_rule_like_the_scheduled_email(monkeypatch):
    task = {"source": "daily_recap", "manual": True}
    rule = _rule(channels={"emails": ["ops@x"], "exclusion_emails": ["bob@x"]})
    assert _rules_for(monkeypatch, task, [rule], DELIVER) == (["ops@x"], ["bob@x"], True)


def test_only_me_skips_the_rules_entirely(monkeypatch):
    task = {"source": "daily_recap", "manual": True, "only_me": True}
    rule = _rule(channels={"emails": ["ops@x"], "exclusion_emails": ["me@x"]})
    assert _rules_for(monkeypatch, task, [rule], DROP) == ([], [], True)


def test_the_scheduled_daily_email_still_stops_at_dont_send(monkeypatch):
    assert _rules_for(monkeypatch, {"source": "daily_recap"}, [_rule(suppressed=True)], DELIVER) is None


def test_the_markers_only_work_for_the_daily_email(monkeypatch):
    task = {"source": "troubleshoot", "manual": True, "only_me": True}
    assert _rules_for(monkeypatch, task, [], DROP) is None


def test_only_me_without_manual_is_ignored(monkeypatch):
    task = {"source": "daily_recap", "only_me": True}
    assert _rules_for(monkeypatch, task, [], DROP) is None


def test_a_truthy_string_is_not_a_marker(monkeypatch):
    task = {"source": "daily_recap", "manual": "true"}
    assert _rules_for(monkeypatch, task, [], DROP) is None
