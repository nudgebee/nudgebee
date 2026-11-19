"""The remediation loop in an alert's Microsoft Teams thread, beside the Slack one (test_remediation_slack_parity.py):
the same keyed posts drawn as Adaptive Cards, posted once and edited in place, waiting for the alert's Teams card,
answered back to the Teams thread by its reply reference, and the thread's buttons decided by the server as the
clicker. Teams is a recording fake: nothing is sent anywhere."""

import asyncio
import json
import uuid
from datetime import datetime
from types import SimpleNamespace

import pytest
from sqlalchemy.orm import Session

from notifications_server.configs import settings
from notifications_server.models.models import SentNotifications
from notifications_server.routers import llm_callbacks
from notifications_server.services import remediation_thread as rt
from notifications_server.services.ms_teams import card_actions as ca
from notifications_server.services.ms_teams import remediation_actions as tra
from notifications_server.services.ms_teams import remediation_thread as tt
from notifications_server.services.ms_teams.bot_sender import TeamRef, TeamsBotError
from tests import test_remediation_slack_parity as slack_parity
from tests.test_remediation_slack_parity import (
    ACCOUNT,
    EVENT,
    FP,
    PLAN_TOKEN,
    RUN_TOKEN,
    TENANT,
    USER,
    options,
    state,
    thread,
)

# The Slack suite's database, Slack fake and claim fake, shared so both threads are drawn from one database.
db = slack_parity.db
slack = slack_parity.slack
cache = slack_parity.cache

GROUP, CHANNEL, ROOT = "group-1", "19:chan@thread.tacv2", "1700000000001"
CONVERSATION = f"{CHANNEL};messageid={ROOT}"
SERVICE_URL = "https://smba.example.com/teams/"
TEAM = TeamRef(
    integration_id=1, tenant_id=TENANT, aad_group_id=GROUP, thread_id="19:team", name="Ops", service_url=SERVICE_URL
)


class FakeSender:
    """The Bot Connector, recording every card and answering with fake message ids."""

    def __init__(self):
        self.sent, self.updated = [], []
        self.fail_update = None

    def send(self, service_url, conversation_id, activity):
        message_id = f"m{len(self.sent) + 1}"
        self.sent.append((conversation_id, activity.attachments[0].content, message_id))
        return message_id

    def update(self, service_url, conversation_id, activity_id, activity):
        if self.fail_update:
            raise self.fail_update
        self.updated.append((activity_id, activity.attachments[0].content))

    def check_channel(self, team, channel):
        if channel != CHANNEL:
            raise tt.ChannelNotInTeamError()


class FakeTeamsCache:
    entries = {}

    def claim_owned(self, key, ttl):
        return "token"

    def release_owned(self, key, token):
        pass

    def cache_event_entry(self, key, entry):
        FakeTeamsCache.entries[key] = entry

    def get_event_entry(self, key):
        return FakeTeamsCache.entries.get(key)

    @property
    def aio(self):
        cache = self

        class Aio:
            async def claim_card_action(self, key, ttl):
                return True

            async def release_card_action(self, key):
                pass

            async def remove_event_keys(self, key, keys):
                for k in keys:
                    (cache.entries.get(key) or {}).pop(k, None)

            async def get_event_entry(self, key):
                return cache.entries.get(key)

            async def cache_event_entry(self, key, entry):
                cache.entries[key] = entry

            async def update_event_entry(self, key, **fields):
                cache.entries.setdefault(key, {}).update(fields)

        return Aio()


@pytest.fixture
def teams(db, monkeypatch):
    sender = FakeSender()
    FakeTeamsCache.entries = {}
    monkeypatch.setattr(settings.ms_teams, "action_signing_key", "test-signing-key")
    monkeypatch.setattr(tt, "get_sender", lambda: sender)
    monkeypatch.setattr(tt, "load_teams", lambda session, tenant: [TEAM])
    monkeypatch.setattr(tt, "Cache", FakeTeamsCache)
    monkeypatch.setattr(tra, "Cache", FakeTeamsCache)
    monkeypatch.setattr(ca, "sync_engine", db)
    return sender


def teams_card(engine, fingerprint=FP):
    """The alert's Teams card, as the finding send path stores it."""
    with Session(engine) as s:
        s.add(
            SentNotifications(
                id=uuid.uuid4(),
                created_at=datetime(2026, 10, 19),
                tenant_id=uuid.UUID(TENANT),
                account_id=uuid.UUID(ACCOUNT),
                fingerprint=fingerprint,
                kind="finding",
                platform="ms_teams",
                status="sent",
                team_id=GROUP,
                destination=CHANNEL,
                message_id=ROOT,
                teams_channel_id=CHANNEL,
                teams_message_id=ROOT,
                teams_metadata=json.dumps({"kind": "finding", "card": {"body": []}, "actions": {}}),
            )
        )
        s.commit()


def rows(engine, prefix):
    with Session(engine) as s:
        return [r for r in s.query(SentNotifications).all() if str(r.fingerprint or "").startswith(prefix)]


def submits(card):
    """Every Action.Submit's verified params on a card, in order, ShowCards included."""
    out = []

    def walk(node):
        if isinstance(node, dict):
            if node.get("type") == "Action.Submit":
                out.append(ca.verify(node["data"][tt.DATA], tt.ACTION, {TENANT}))
            for v in node.values():
                walk(v)
        elif isinstance(node, list):
            for v in node:
                walk(v)

    walk(card)
    return out


# --- drawing -----------------------------------------------------------------------------------------------------


def test_a_post_is_a_card_with_each_option_as_a_section_and_signed_buttons(teams):
    post = options(
        status="Waiting for a person. <https://app.example.com/investigate?id=e|open>",
        buttons=[rt.Button(kind="other", label="Other fixes…")],
    )
    post.sections = [
        rt.Section(
            text="**1 · Roll back**", button=rt.Button(kind="pick", label="Use this fix", option=1, style="primary")
        ),
        rt.Section(text="**2 · Chart**", button=rt.Button(kind="pr", label="Raise a PR", option=2)),
    ]
    card = tt.signed_card(post, state(1))
    containers = [b for b in card["body"] if b.get("type") == "Container"]
    assert len(containers) == 2
    first = containers[0]["items"][-1]["actions"][0]
    assert first["type"] == "Action.Submit" and first["style"] == "positive"
    assert "[open](https://app.example.com/investigate?id=e)" in json.dumps(card)
    other = card["actions"][0]
    assert other["type"] == "Action.ShowCard"
    reasons = other["card"]["body"][0]
    assert reasons["isMultiSelect"] and [c["value"] for c in reasons["choices"]] == tt.REPLAN_REASONS
    params = submits(card)
    assert [p["kind"] for p in params] == ["pick", "pr", "other"]
    assert params[0]["token"] == PLAN_TOKEN and params[0]["option"] == 1 and params[0]["fp"] == FP


def test_a_card_over_the_size_cap_keeps_its_first_options_and_links_the_tab(teams):
    post = options()
    post.sections = [
        rt.Section(text="x" * 2000, button=rt.Button(kind="pick", label="Use", option=i)) for i in range(1, 40)
    ]
    card = tt.signed_card(post, state(1))
    assert ca.fits(card)
    assert "Remediation tab" in json.dumps(card)


def test_a_keyed_card_is_posted_once_then_edited_in_place(db, teams):
    teams_card(db)
    assert tt.deliver(state(1)) == "posted"
    assert [s[0] for s in teams.sent] == [CONVERSATION]
    assert tt.deliver(state(2)) == "already", "the same card: not edited"
    assert tt.deliver(state(3, options(status="Approved"))) == "posted"
    assert teams.updated[0][0] == "m1" and len(teams.sent) == 1
    (marker,) = rows(db, tt.MESSAGE_PREFIX)
    assert marker.message_id == "m1" and json.loads(marker.slack_metadata)["state_seq"] == 3
    assert rows(db, rt.MESSAGE_PREFIX) == [], "Teams markers never use Slack's keys"


def test_an_older_state_is_refused(db, teams):
    teams_card(db)
    tt.deliver(state(5))
    assert tt.deliver(state(4, options(status="older"))) == "stale"


def test_a_card_teams_lost_is_posted_again_and_its_id_rewritten(db, teams):
    teams_card(db)
    tt.deliver(state(1))
    teams.fail_update = TeamsBotError("gone", status=404)
    assert tt.deliver(state(2, options(status="changed"))) == "posted"
    (marker,) = rows(db, tt.MESSAGE_PREFIX)
    assert marker.message_id == "m2"


def test_a_send_before_the_alert_is_in_teams_waits_as_its_newest_state_then_is_drawn(db, teams):
    assert tt.deliver(state(1)) == "pending"
    assert tt.deliver(state(2, options(status="newer"))) == "pending"
    report = rt.Posts(
        tenant_id=TENANT,
        account_id=ACCOUNT,
        event_id=EVENT,
        fingerprint=FP,
        posts=[rt.Post(text="Not fixed yet", key="followup:r1", edit=True)],
    )
    assert tt.deliver(report) == "pending"
    assert tt.deliver(report) == "pending", "a report waits as one row, replaced"
    waiting = rows(db, tt.PENDING_PREFIX)
    assert sorted(r.fingerprint.rsplit(":", 1)[-1] for r in waiting) == ["r1", "state"]
    assert rows(db, rt.PENDING_PREFIX) == [], "Slack's waiting rows are untouched"
    teams_card(db)
    assert tt.flush_pending(TENANT, FP) == 2
    assert rows(db, tt.PENDING_PREFIX) == []
    texts = json.dumps([s[1] for s in teams.sent])
    assert "newer" in texts and "Not fixed yet" in texts


def test_an_alert_of_a_tenant_without_teams_is_not_kept(db, teams, monkeypatch):
    monkeypatch.setattr(tt, "load_teams", lambda session, tenant: [])
    assert tt.deliver(state(1)) == "already"
    assert rows(db, tt.PENDING_PREFIX) == []


def test_a_thread_whose_channel_left_the_team_counts_as_done(db, teams, monkeypatch):
    teams_card(db)
    monkeypatch.setattr(teams, "check_channel", lambda team, channel: (_ for _ in ()).throw(tt.ChannelNotInTeamError()))
    assert tt.deliver(state(1)) == "already"
    assert teams.sent == []


def test_both_threads_of_an_alert_are_drawn_and_the_answer_is_the_worse(db, slack, teams):
    thread(db)
    teams_card(db)
    assert rt.deliver(state(1)) == "posted"
    assert len(slack.of("post")) == 1 and len(teams.sent) == 1
    assert tt.worst("posted", "pending") == "pending" and tt.worst("already", "busy") == "busy"


def test_a_slack_only_alert_of_a_tenant_with_teams_answers_slacks_outcome_and_flushes_to_slack_only(db, slack, teams):
    thread(db)
    assert rt.deliver(state(1)) == "posted", "Teams keeping a waiting row is nothing for llm-server to retry"
    assert len(slack.of("post")) == 1 and teams.sent == []
    assert len(rows(db, tt.PENDING_PREFIX)) == 1
    calls = []
    original = tt.deliver
    tt.deliver = lambda req: calls.append(req) or original(req)
    try:
        assert rt.deliver(state(2, options(status="newer")), teams=False) == "posted"
    finally:
        tt.deliver = original
    assert calls == [], "a Slack-only delivery (Slack's own flush) never draws Teams"


# --- reply references --------------------------------------------------------------------------------------------


def test_a_teams_reply_reference_names_its_thread_and_slacks_does_not():
    assert tt.parse_reply_ref(tt.reply_ref_of(CONVERSATION)) == CONVERSATION
    assert tt.parse_reply_ref("C1-1700000000.000100") is None
    assert tt.parse_reply_ref("ms_teams:19:chan@thread.tacv2") is None, "a channel, not a thread"


def test_an_answer_for_a_lost_teams_entry_is_rebuilt_from_the_stored_card(db, teams, monkeypatch):
    teams_card(db)
    monkeypatch.setattr(llm_callbacks, "event_cache", FakeTeamsCache())
    payload = llm_callbacks.LLMResponse(
        conversation_id=f"event-{FP}",
        type="follow-up",
        response="{}",
        tenant_id=TENANT,
        reply_ref=tt.reply_ref_of(CONVERSATION),
    )
    entry, channel, thread_ts, _, account = asyncio.run(llm_callbacks.get_cached_or_fallback_entry(None, payload))
    assert thread_ts == CONVERSATION and channel is None and account == ACCOUNT
    assert entry["platform"] == "ms_teams" and entry["alert_thread"] and entry["session_id"] == f"event-{FP}"
    assert entry["conversation_reference"] == {"conversation_id": CONVERSATION, "service_url": SERVICE_URL}


def test_an_answer_for_a_teams_thread_that_cannot_be_rebuilt_is_not_routed_to_slack(db, teams, monkeypatch):
    monkeypatch.setattr(llm_callbacks, "event_cache", FakeTeamsCache())
    payload = llm_callbacks.LLMResponse(
        conversation_id=f"event-{FP}",
        type="final",
        response="x",
        tenant_id=TENANT,
        reply_ref=tt.reply_ref_of(CONVERSATION),
    )
    with pytest.raises(llm_callbacks.HTTPException):
        asyncio.run(llm_callbacks.get_cached_or_fallback_entry(None, payload))


# --- clicks ------------------------------------------------------------------------------------------------------


class Replies:
    def __init__(self):
        self.texts = []

    async def teams_reply(self, activity, text, tenant):
        self.texts.append(text)


def click(params, inputs=None, raw=None):
    value = {ca.ACTION_KEY: tt.ACTION, tt.DATA: raw or ca.sign(tt.ACTION, params), **(inputs or {})}
    return SimpleNamespace(
        value=value,
        conversation=SimpleNamespace(id=CONVERSATION),
        reply_to_id="card-1",
        from_property=SimpleNamespace(name="Priya Shah"),
        service_url=SERVICE_URL,
    )


@pytest.fixture
def clicker(monkeypatch):
    from notifications_server.services import actions

    monkeypatch.setattr(actions, "validate_and_get_user_tenants", lambda email: (USER, [TENANT]))
    monkeypatch.setattr(ca, "_allowed_for", lambda activity: {TENANT})
    resynced = []
    monkeypatch.setattr(tra.slack_actions, "resync", lambda *a: resynced.append(a))
    return resynced


class Http:
    def __init__(self, status=202, body=None):
        self.status, self.body, self.calls = status, body or {}, []

    def post(self, url, headers=None, json=None, timeout=None):
        self.calls.append((url, headers, json))
        return SimpleNamespace(status_code=self.status, json=lambda: self.body)


def test_use_this_fix_is_a_pick_answered_back_in_this_thread(db, teams, clicker, monkeypatch):
    teams_card(db)
    http = Http(202)
    monkeypatch.setattr(tra.requests, "post", http.post)
    replies = Replies()
    params = {"tenant_id": TENANT, "kind": "pick", "option": 1, "token": PLAN_TOKEN, "fp": FP}
    asyncio.run(tra.handle(replies, click(params), "priya@example.com", "aad"))
    url, headers, body = http.calls[0]
    assert url.endswith("/v1/completions/chat") and headers["x-user-id"] == USER
    assert body["reply_ref"] == tt.reply_ref_of(CONVERSATION) and body["session_id"] == f"event-{FP}"
    assert body["remediation_pick"] == {"event_id": EVENT, "plan_version": "pv-2", "option": 1, "kind": "run"}
    entry = FakeTeamsCache.entries[CONVERSATION]
    assert entry["alert_thread"] and entry["platform"] == "ms_teams" and "agent_id" not in entry
    assert "option 1" in replies.texts[0]


def test_mark_done_is_the_manual_record_from_teams(db, teams, clicker, monkeypatch):
    http = Http(200)
    monkeypatch.setattr(tra.requests, "post", http.post)
    params = {"tenant_id": TENANT, "kind": "manual", "option": 2, "token": PLAN_TOKEN}
    asyncio.run(tra.handle(Replies(), click(params), "priya@example.com", "aad"))
    request = http.calls[0][2]["input"]["request"]
    assert request["slot"] == "manual" and request["source"] == "ms_teams" and request["step"] == 1
    assert clicker, "the thread is drawn again"


def test_other_fixes_sends_the_reasons_and_note_from_the_card(db, teams, clicker, monkeypatch):
    http = Http(200)
    monkeypatch.setattr(tra.requests, "post", http.post)
    params = {"tenant_id": TENANT, "kind": "other", "token": PLAN_TOKEN}
    inputs = {tt.REASONS_INPUT: "Too risky,Bogus", tt.NOTE_INPUT: " after the freeze "}
    asyncio.run(tra.handle(Replies(), click(params, inputs), "priya@example.com", "aad"))
    request = http.calls[0][2]["input"]["request"]
    assert request["reasons"] == ["Too risky"] and request["note"] == "after the freeze"


@pytest.mark.parametrize("kind", ["plan", "recheck"])
def test_prepare_the_fix_asks_for_a_plan_as_the_clicker(db, teams, clicker, monkeypatch, kind):
    http = Http(200)
    monkeypatch.setattr(tra.requests, "post", http.post)
    replies = Replies()
    asyncio.run(
        tra.handle(replies, click({"tenant_id": TENANT, "kind": kind, "token": PLAN_TOKEN}), "priya@example.com", "aad")
    )
    request = http.calls[0][2]["input"]["request"]
    assert request["mode"] == kind and request["event_id"] == EVENT


def test_resolve_is_api_servers_resolve_as_the_clicker(db, teams, clicker, monkeypatch):
    http = Http(200)
    monkeypatch.setattr(tra.requests, "post", http.post)
    params = {"tenant_id": TENANT, "kind": "resolve", "token": RUN_TOKEN}
    asyncio.run(tra.handle(Replies(), click(params), "priya@example.com", "aad"))
    body = http.calls[0][2]
    assert body["session_variables"] == {"tenant_id": TENANT, "user_id": USER}


def test_a_clicker_who_is_not_a_user_of_the_workspace_records_nothing(db, teams, clicker, monkeypatch):
    from notifications_server.services import actions

    monkeypatch.setattr(actions, "validate_and_get_user_tenants", lambda email: (None, []))
    http = Http(202)
    monkeypatch.setattr(tra.requests, "post", http.post)
    replies = Replies()
    asyncio.run(
        tra.handle(replies, click({"tenant_id": TENANT, "kind": "pick", "option": 1, "token": PLAN_TOKEN}), "x", "aad")
    )
    assert http.calls == [] and "doesn't match" in replies.texts[0]


def test_unreadable_or_expired_buttons_record_nothing(db, teams, clicker, monkeypatch):
    http = Http(202)
    monkeypatch.setattr(tra.requests, "post", http.post)
    replies = Replies()
    asyncio.run(tra.handle(replies, click({}, raw="not signed"), "x", "aad"))
    with pytest.MonkeyPatch.context() as m:
        m.setattr(ca.time, "time", lambda: 0)
        old = ca.sign(tt.ACTION, {"tenant_id": TENANT, "kind": "pick", "option": 1, "token": PLAN_TOKEN})
    asyncio.run(tra.handle(replies, click({}, raw=old), "x", "aad"))
    assert http.calls == [] and replies.texts == [tra.CANT_READ, tra.EXPIRED]


# --- the approval card -------------------------------------------------------------------------------------------

FOLLOW_UP = {
    "question": "Run `kubectl rollout undo deploy/api`?",
    "confirmationKey": "run_step:pv-2:0:apply",
    "agent_id": "agent-1",
    "message_id": "msg-1",
}
ENTRY = {"tenant_id": TENANT, "account_id": ACCOUNT, "session_id": f"event-{FP}", "alert_thread": True}


def test_a_step_approval_in_an_alert_thread_is_the_signed_card(teams):
    assert tra.followup_card_needed(FOLLOW_UP, ENTRY)
    assert not tra.followup_card_needed({**FOLLOW_UP, "confirmationKey": "kubectl_execute:x"}, ENTRY)
    assert not tra.followup_card_needed(FOLLOW_UP, {**ENTRY, "alert_thread": False})
    card = tra.approval_card(FOLLOW_UP, ENTRY)
    assert [a["title"] for a in card["actions"]] == ["Approve", "Deny"]
    params = submits(card)
    assert [p["answer"] for p in params] == ["yes", "no"]
    assert {p["key"] for p in params} == {"run_step:pv-2:0:apply"}
    recheck = tra.approval_card({**FOLLOW_UP, "remediation": {"recheck": True}}, ENTRY)
    assert [a["title"] for a in recheck["actions"]] == ["Approve anyway", "Deny and re-check"]


def stored_approval(engine, card):
    tra.store_approval_card(ENTRY, CONVERSATION, "card-1", card)


def answer_click(answer="yes", note="in the window"):
    params = {
        "tenant_id": TENANT,
        "kind": "answer",
        "answer": answer,
        "agent_id": "agent-1",
        "message_id": "msg-1",
        "key": "run_step:pv-2:0:apply",
        "account_id": ACCOUNT,
        "session_id": f"event-{FP}",
    }
    return click(params, {f"{tt.NOTE_INPUT}_{answer}": note})


@pytest.fixture
def shown(monkeypatch):
    cards = []

    async def show(activity, card):
        cards.append(card)

    monkeypatch.setattr(ca, "_show", show)
    return cards


@pytest.mark.parametrize(
    "status, outcome, buttons_kept",
    [
        (202, "Approved by Priya Shah in Microsoft Teams", False),
        (409, tra.ANSWER_GONE, False),
        (503, None, True),
    ],
)
def test_an_approval_answer_names_its_step_and_only_a_409_retires_the_card(
    db, teams, clicker, shown, monkeypatch, status, outcome, buttons_kept
):
    card = tra.approval_card(FOLLOW_UP, ENTRY)
    stored_approval(db, card)
    FakeTeamsCache.entries[CONVERSATION] = {"agent_id": "a", "message_id": "m"}
    http = Http(status, {"errors": [{"message": "remediation: your note could not be recorded"}]})
    monkeypatch.setattr(tra.requests, "post", http.post)
    replies = Replies()
    asyncio.run(tra.handle(replies, answer_click(), "priya@example.com", "aad"))
    body = http.calls[0][2]
    assert body["expected_confirmation_key"] == "run_step:pv-2:0:apply" and body["agent_id"] == "agent-1"
    assert body["reason"] == "in the window" and body["reply_ref"] == tt.reply_ref_of(CONVERSATION)
    last = shown[-1]
    assert bool(last["actions"]) is buttons_kept
    if outcome:
        assert outcome in json.dumps(last)
        assert "agent_id" not in FakeTeamsCache.entries[CONVERSATION]
    else:
        assert "note could not be recorded" in replies.texts[-1]


def test_a_second_answer_on_an_answered_card_is_refused(db, teams, clicker, shown, monkeypatch):
    stored_approval(db, tra.approval_card(FOLLOW_UP, ENTRY))
    http = Http(202)
    monkeypatch.setattr(tra.requests, "post", http.post)
    replies = Replies()
    asyncio.run(tra.handle(replies, answer_click(), "priya@example.com", "aad"))
    asyncio.run(tra.handle(replies, answer_click("no"), "sam@example.com", "aad"))
    assert len(http.calls) == 1 and replies.texts[-1] == tra.ANSWER_GONE


# --- the thread's messages -----------------------------------------------------------------------------------------


@pytest.fixture
def events(db, teams, monkeypatch):
    from unittest import mock

    from notifications_server.services import events as events_module
    from notifications_server.services.ms_teams import thinking as teams_thinking

    async def no_thinking(*a, **k):
        return None

    monkeypatch.setattr(teams_thinking, "replace", no_thinking)
    monkeypatch.setattr(teams_thinking, "begin", no_thinking)
    monkeypatch.setattr(events_module, "event_cache", FakeTeamsCache())
    monkeypatch.setattr(events_module, "get_sender", lambda: teams)
    service = events_module.Events(mock.Mock(), None, None)
    service.cache = FakeTeamsCache()
    service.common_service.teams_reply = Replies().teams_reply
    service.session = mock.Mock(get_bind=lambda: db)
    return service


def test_a_step_approval_is_posted_as_the_card_and_drops_the_threads_cached_ids(db, events, teams):
    FakeTeamsCache.entries[CONVERSATION] = {**ENTRY, "agent_id": "old-agent", "message_id": "old-msg"}
    entry = {**ENTRY, "conversation_reference": {"conversation_id": CONVERSATION, "service_url": SERVICE_URL}}
    payload = SimpleNamespace(response=json.dumps(FOLLOW_UP))
    asyncio.run(events.handle_teams_followup_response(payload, entry, CONVERSATION))
    conversation, card, message_id = teams.sent[0]
    assert conversation == CONVERSATION and [a["title"] for a in card["actions"]] == ["Approve", "Deny"]
    cached = FakeTeamsCache.entries[CONVERSATION]
    assert "agent_id" not in cached and "message_id" not in cached, "no cached id answers this approval"
    assert ca.stored_card(uuid.UUID(TENANT), CHANNEL, message_id)["kind"] == "remediation"


def test_a_typed_message_in_an_alert_thread_joins_the_alerts_conversation(db, events, teams, monkeypatch):
    teams_card(db)
    sent = []

    async def process(activity, entry, text, tenant, skip_confirmation_message=False):
        sent.append(entry)

    async def user(alert, email):
        return USER

    monkeypatch.setattr(events, "_process_teams_message", process)
    monkeypatch.setattr(events, "_alert_account_user_async", user)
    monkeypatch.setattr(events, "_extract_conversation_reference", lambda a: {"conversation_id": CONVERSATION})
    alert = {"tenant_id": TENANT, "account_id": ACCOUNT, "fingerprint": FP, "context": "KubePodCrashLooping"}
    activity = SimpleNamespace(conversation=SimpleNamespace(id=CONVERSATION))
    assert asyncio.run(events._handle_teams_alert_thread(activity, alert, "can you fix this?", "aad", "p@example.com"))
    (entry,) = sent
    assert entry["session_id"] == f"event-{FP}" and entry["reply_ref"] == tt.reply_ref_of(CONVERSATION)
    assert entry["user_id"] == USER and entry["alert_thread"]


def test_a_typed_message_while_an_approval_waits_is_pointed_to_the_card(db, events, teams, monkeypatch):
    from notifications_server.services import events as events_module

    async def refuse(payload, headers):
        raise events_module.LLMServerError(
            400, {"errors": [{"message": "conversation is waiting for a followup response"}]}
        )

    replies = Replies()
    events.common_service.teams_reply = replies.teams_reply
    monkeypatch.setattr(events, "async_query_llm_server", refuse)
    monkeypatch.setattr(events_module, "is_conversation_pending_followup_error", lambda body: True)
    entry = {**ENTRY, "user_id": USER, "conversation_id": CONVERSATION, "conversation_reference": {}}
    activity = SimpleNamespace(conversation=SimpleNamespace(id=CONVERSATION))
    asyncio.run(events._process_teams_message(activity, entry, "yes", "aad"))
    assert replies.texts[-1] == tra.USE_THE_CARD, "llm-server says an approval waits; the card answers it"


# --- two accounts reporting the same alert ---------------------------------------------------------------------


def test_a_teams_thread_never_draws_another_accounts_waiting_state(db, teams):
    from tests.test_remediation_slack_parity import OTHER_ACCOUNT

    teams_card(db)
    other = rt.Posts(
        tenant_id=TENANT,
        account_id=OTHER_ACCOUNT,
        event_id=EVENT,
        fingerprint=FP,
        posts=[options(status="the other account's plan")],
        state_seq=99,
    )
    assert tt.deliver(other) == "pending", "that account has no Teams card: its state waits"
    assert tt.deliver(state(1)) == "posted"
    drawn = json.dumps([s[1] for s in teams.sent] + [u[1] for u in teams.updated])
    assert "the other account's plan" not in drawn, "never drawn in this account's thread"
    (waiting,) = rows(db, tt.PENDING_PREFIX)
    assert OTHER_ACCOUNT in waiting.fingerprint, "and still waits for its own thread"
