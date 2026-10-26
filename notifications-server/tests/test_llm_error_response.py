"""Tests for the ``type: "error"`` LLM callback.

The LLM server reports a failed agent run by POSTing ``/llm/response`` with
``type: "error"`` and ``response`` set to the raw upstream error string. The
router had no handler for that type, so the callback 400'd and the chat thread
was left in silence — the user who asked got no reply at all.

What these pin:
  * every (platform, type) pair the router dispatches resolves to a handler,
    with an arity matching how that platform is called
  * each platform's error handler posts the generic copy
  * the raw upstream error is never posted to the thread
  * a Slack event run with no reply_ref (nobody asked) posts nothing and
    leaves the thread's panel, card and cache alone
"""

import asyncio
import inspect

import pytest

from notifications_server.services import events as events_module
from notifications_server.services.bot_messages import (
    GENERIC_ERROR_MESSAGES,
    LLM_BUSY_MESSAGES,
    LLM_PENDING_FOLLOWUP_MESSAGE,
)
from notifications_server.services.events import Events

RAW_ERROR = "llm: bedrock InvokeModel failed: ThrottlingException (arn:aws:bedrock:us-east-1:1234:model/x)"

# llm-server's ErrConversationPendingFollowup / ErrConversationInProgress text,
# reaching this webhook as payload.response when the async chat worker's turn
# is rejected. Every notifications-server chat request is async with no
# conversation_id (see events.py:build_llm_payload), so llm-server always
# answers the initial POST with 202 regardless of what happens inside — these
# two guards only ever reach Slack via this webhook's type:"error", not via
# the synchronous _llm_error_reply path.
PENDING_FOLLOWUP_ERROR = (
    "conversation: previous turn is waiting on a followup answer; answer or cancel it before starting a new turn"
)
IN_PROGRESS_ERROR = "conversation: conversation is already in progress"

# (handler name, params after self) per platform, mirroring the router's dispatch:
# Slack is called with (payload, cached_entry, channel_id, thread_ts, team_id);
# Teams and Google Chat with (payload, cached_entry, thread_ts).
DISPATCH_TABLE = {
    "slack": (5, ["handle_followup_response", "handle_final_response", "handle_error_response"]),
    "ms_teams": (3, ["handle_teams_followup_response", "handle_teams_final_response", "handle_teams_error_response"]),
    "google_chat": (
        3,
        ["handle_gchat_followup_response", "handle_gchat_final_response", "handle_gchat_error_response"],
    ),
}


class _Payload:
    def __init__(self, response=RAW_ERROR, reply_ref="C123-1779952241.483549"):
        self.conversation_id = "event-fceff81e90893fcc4f12cb6d493f287a"
        self.type = "error"
        self.response = response
        self.reply_ref = reply_ref


class _FakeCommonService:
    def __init__(self):
        self.slack_messages = []
        self.teams_messages = []
        self.gchat_messages = []

    def slack_reply_in_thread(self, channel_id, team_id, thread_ts, message, transform_to_markdown=True):
        self.slack_messages.append(message)

    async def teams_reply_from_conversation_reference(self, conversation_ref, message, teams_id):
        self.teams_messages.append(message)

    def gchat_reply_in_thread(self, space_name, thread_name, message, tenant_id):
        self.gchat_messages.append(message)


@pytest.fixture
def svc(monkeypatch):
    # The error handlers use only common_service + the module-level cache, so
    # bypass __init__ to keep the unit test free of a live engine / Slack app.
    events = Events.__new__(Events)
    events.common_service = _FakeCommonService()
    monkeypatch.setattr(events_module.event_cache, "update_event_entry", lambda *a, **kw: None)
    return events


def test_router_dispatch_table_is_complete():
    for platform, (arity, handler_names) in DISPATCH_TABLE.items():
        for name in handler_names:
            handler = getattr(Events, name, None)
            assert handler is not None, f"{platform}: Events has no {name}"
            params = [p for p in inspect.signature(handler).parameters if p != "self"]
            assert len(params) == arity, f"{platform}: {name} takes {len(params)} args, router passes {arity}"


def test_slack_error_posts_generic_copy(svc):
    svc.handle_error_response(_Payload(), {}, "C123", "1779952241.483549", "T123")

    assert len(svc.common_service.slack_messages) == 1
    assert any(copy in svc.common_service.slack_messages[0] for copy in GENERIC_ERROR_MESSAGES)


def test_slack_pending_followup_error_gets_specific_message(svc):
    svc.handle_error_response(_Payload(response=PENDING_FOLLOWUP_ERROR), {}, "C123", "1779952241.483549", "T123")

    assert len(svc.common_service.slack_messages) == 1
    assert svc.common_service.slack_messages[0] == LLM_PENDING_FOLLOWUP_MESSAGE


def test_slack_in_progress_error_gets_busy_message(svc):
    svc.handle_error_response(_Payload(response=IN_PROGRESS_ERROR), {}, "C123", "1779952241.483549", "T123")

    assert len(svc.common_service.slack_messages) == 1
    assert svc.common_service.slack_messages[0] in LLM_BUSY_MESSAGES


def test_slack_in_progress_error_names_the_other_asker_when_known(svc):
    """When the in-progress turn belongs to someone else, the busy reply must
    name them and not claim it's the reader's own request (#42744 follow-up)."""
    svc.common_service.get_slack_user_display_name = lambda team_id, user_id: "Pinkesh"
    cached_entry = {"slack_user_id": "U_SAHIL", "in_progress_asker": "U_PINKESH"}

    svc.handle_error_response(_Payload(response=IN_PROGRESS_ERROR), cached_entry, "C123", "1779952241.483549", "T123")

    assert svc.common_service.slack_messages[0] not in LLM_BUSY_MESSAGES
    assert "Pinkesh" in svc.common_service.slack_messages[0]
    assert svc.common_service.slack_messages[0].startswith("<@U_SAHIL> ")


def test_slack_in_progress_error_stays_generic_for_own_request(svc):
    """Same asker as the in-progress turn: it genuinely is their own earlier
    request, so the generic "your previous request" copy stays accurate."""
    svc.common_service.get_slack_user_display_name = lambda team_id, user_id: "Sahil"
    cached_entry = {"slack_user_id": "U_SAHIL", "in_progress_asker": "U_SAHIL"}

    svc.handle_error_response(_Payload(response=IN_PROGRESS_ERROR), cached_entry, "C123", "1779952241.483549", "T123")

    assert svc.common_service.slack_messages[0][len("<@U_SAHIL> ") :] in LLM_BUSY_MESSAGES


def test_slack_error_mentions_the_asker(svc):
    svc.handle_error_response(_Payload(), {"slack_user_id": "U42"}, "C123", "1779952241.483549", "T123")

    assert svc.common_service.slack_messages[0].startswith("<@U42> ")


def test_slack_event_error_without_reply_ref_is_silent(svc, monkeypatch):
    side_effects = []
    monkeypatch.setattr(
        events_module.slack_progress, "stop_progress_stream", lambda *a, **kw: side_effects.append("progress")
    )
    monkeypatch.setattr(events_module.event_cache, "update_event_entry", lambda *a, **kw: side_effects.append("cache"))
    monkeypatch.setattr(Events, "_mark_finding_card_status", lambda *a, **kw: side_effects.append("card"))

    svc.handle_error_response(_Payload(reply_ref=None), {"slack_user_id": "U42"}, "C123", "1779952241.483549", "T123")

    assert svc.common_service.slack_messages == []
    assert side_effects == []


def test_slack_non_event_error_without_reply_ref_still_replies(svc):
    payload = _Payload(reply_ref=None)
    payload.conversation_id = "C123-1779952241.483549"

    svc.handle_error_response(payload, {"slack_user_id": "U42"}, "C123", "1779952241.483549", "T123")

    assert len(svc.common_service.slack_messages) == 1
    assert svc.common_service.slack_messages[0].startswith("<@U42> ")


def test_teams_error_posts_generic_copy(svc):
    asyncio.run(svc.handle_teams_error_response(_Payload(), {"conversation_reference": {"id": "19:abc"}}, "19:abc"))

    assert len(svc.common_service.teams_messages) == 1
    assert svc.common_service.teams_messages[0] in GENERIC_ERROR_MESSAGES


def test_teams_error_without_conversation_reference_is_dropped(svc):
    asyncio.run(svc.handle_teams_error_response(_Payload(), {}, "19:abc"))

    assert svc.common_service.teams_messages == []


def test_gchat_error_posts_generic_copy(svc):
    svc.handle_gchat_error_response(_Payload(), {"space_name": "spaces/S", "tenant_id": "t1"}, "spaces/S/threads/T")

    assert len(svc.common_service.gchat_messages) == 1
    assert svc.common_service.gchat_messages[0] in GENERIC_ERROR_MESSAGES


def test_gchat_error_without_space_is_dropped(svc):
    svc.handle_gchat_error_response(_Payload(), {"tenant_id": "t1"}, "spaces/S/threads/T")

    assert svc.common_service.gchat_messages == []


@pytest.mark.parametrize(
    "call",
    [
        lambda s: s.handle_error_response(_Payload(), {"slack_user_id": "U42"}, "C1", "ts", "T1"),
        lambda s: asyncio.run(
            s.handle_teams_error_response(_Payload(), {"conversation_reference": {"id": "19:abc"}}, "19:abc")
        ),
        lambda s: s.handle_gchat_error_response(_Payload(), {"space_name": "spaces/S", "tenant_id": "t1"}, "t"),
    ],
    ids=["slack", "ms_teams", "google_chat"],
)
def test_raw_upstream_error_never_reaches_the_thread(svc, call):
    call(svc)

    posted = svc.common_service.slack_messages + svc.common_service.teams_messages + svc.common_service.gchat_messages
    assert posted, "handler posted nothing"
    for message in posted:
        assert RAW_ERROR not in message
        assert "bedrock" not in message.lower()
        assert "arn:aws" not in message.lower()
