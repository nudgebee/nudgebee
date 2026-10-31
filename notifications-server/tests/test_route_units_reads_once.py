"""A digest flush routes every alert on its own, but the tenant's rules, their
mappings, the default policies and the default Google Chat space are the same for
all of them, so route_units reads each once per flush, not once per alert."""

import asyncio
import uuid
from types import SimpleNamespace

from notifications_server.services.message import MessageService, NotificationRuleMatcher
from notifications_server.services.rules import NotificationRulesService
from tests.test_forecast_finding_routing import _rule

TENANT = "tenant-1"
CHANNEL_A = {"id": "C-A"}
CHANNEL_B = {"id": "C-B"}
RULE_A, RULE_B = uuid.uuid4(), uuid.uuid4()
# Cached rules carry string ids; mapping rows from the DB carry UUIDs.
RULES = [
    _rule(str(RULE_A), "troubleshoot", scope_mode="accounts", account_ids=["acc-1"]),
    _rule(str(RULE_B), "troubleshoot", scope_mode="accounts", account_ids=["acc-2"]),
]
MAPPINGS = [
    SimpleNamespace(rule_id=RULE_A, platform="slack", channels=CHANNEL_A),
    SimpleNamespace(rule_id=RULE_B, platform="slack", channels=CHANNEL_B),
]


class _CountingRules:
    def __init__(self):
        self.calls = {"rules": 0, "policies": 0, "policy": 0}

    async def get_notification_rules(self, _tenant_id):
        self.calls["rules"] += 1
        return RULES

    async def get_default_policies(self, _tenant_id):
        self.calls["policies"] += 1
        return {}

    async def get_default_policy(self, _tenant_id, _source):
        self.calls["policy"] += 1
        return None

    policy_for = staticmethod(NotificationRulesService.policy_for)


class _Session:
    def __init__(self):
        self.queries = 0

    async def execute(self, _query):
        self.queries += 1
        return SimpleNamespace(scalars=lambda: SimpleNamespace(all=lambda: MAPPINGS))


def _unit(index, account_id):
    finding = {"id": f"evt-{index}", "cloud_account_id": account_id, "aggregation_key": "PodCrashLooping"}
    return (index, "finding", {"source": "troubleshoot", "parameters": {"finding": finding}})


def test_a_flush_reads_the_tenants_routing_once():
    rules = _CountingRules()
    service = MessageService.__new__(MessageService)
    service.rule_matcher = NotificationRuleMatcher(rules)
    lookups = []

    async def default_space(_session, _tenant_id):
        lookups.append(True)
        return "spaces/DEFAULT"

    service._resolve_default_gchat_space = default_space
    slack = SimpleNamespace(id="slack-1", platform="slack", channels={"id": "C-DEFAULT"}, to_channel=None)
    gchat = SimpleNamespace(id="gchat-1", platform="google_chat", channels=None, to_channel=None)
    session = _Session()
    units = [_unit(i, "acc-1" if i % 2 else "acc-2") for i in range(6)]

    routes = asyncio.run(service.route_units(session, TENANT, units, [slack, gchat], honour_batch=False))

    by_channel = {(ip.platform, (channel or {}).get("id")): keys for ip, channel, keys in routes}
    assert by_channel[("slack", "C-A")] == [1, 3, 5]
    assert by_channel[("slack", "C-B")] == [0, 2, 4]
    assert rules.calls == {"rules": 1, "policies": 1, "policy": 0}
    assert session.queries == 1  # every rule's mappings, in one query
    assert len(lookups) == 1  # the default Google Chat space, once
