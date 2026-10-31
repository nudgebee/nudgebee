"""Routes and callbacks that make blocking calls (database, Slack, Google Chat,
Bot Framework) run them off the event loop, so a stalled provider can't freeze
/health and the consumer."""

import asyncio
import threading
from types import SimpleNamespace
from unittest import mock

import pytest
from fastapi import BackgroundTasks

from notifications_server.routers import common, llm_callbacks
from notifications_server.schemas.message import GetThreadMessagesRequest


class _RecordingCommonService:
    """Stands in for CommonService: every method records the thread it ran on."""

    built = []

    def __init__(self, **_):
        self.created_on = threading.get_ident()
        self.calls = {}
        self.closed_on = None
        _RecordingCommonService.built.append(self)

    def __enter__(self):
        return self

    def __exit__(self, *_):
        self.closed_on = threading.get_ident()
        return False


def _recorded(name):
    def call(self, **kwargs):
        self.calls[name] = threading.get_ident()
        return {"success": True, "channel_id": "C1", "thread_ts": "1.0", "messages": []}

    return call


# Routes pass CommonService methods by reference, so the stand-in needs them as class attributes.
for _name in (
    "create_channel",
    "add_channel_members",
    "send_channel_message",
    "send_direct_message",
    "add_reaction",
    "google_chat_permission_status",
    "get_thread_messages",
):
    setattr(_RecordingCommonService, _name, _recorded(_name))


def _request():
    return SimpleNamespace(headers={"tenant": "t1"})


ROUTES = [
    ("create_channel", lambda: common.create_channel(_request(), {"platform": "slack", "name": "ops"})),
    (
        "add_channel_members",
        lambda: common.add_channel_members(_request(), {"platform": "slack", "channel_id": "C1", "user_ids": ["U1"]}),
    ),
    (
        "send_channel_message",
        lambda: common.send_channel_message(
            _request(), {"platform": "slack", "channel_id": "C1", "session_id": "s1", "text": "hi"}
        ),
    ),
    (
        "send_direct_message",
        lambda: common.send_direct_message(_request(), {"platform": "slack", "user_id": "U1", "text": "hi"}),
    ),
    (
        "add_reaction",
        lambda: common.add_reaction(
            _request(), {"platform": "slack", "channel_id": "C1", "message_id": "1.0", "emoji": "eyes"}
        ),
    ),
    (
        "google_chat_permission_status",
        lambda: common.google_chat_permission_status_endpoint(_request(), {}),
    ),
    (
        "get_thread_messages",
        lambda: common.get_thread_messages(
            _request(), GetThreadMessagesRequest(tenant_id="t1", channel_id="C1", thread_ts="1.0")
        ),
    ),
]


@pytest.mark.parametrize("method, call_route", ROUTES, ids=[r[0] for r in ROUTES])
def test_common_service_routes_run_off_the_event_loop(method, call_route):
    _RecordingCommonService.built = []

    async def run():
        await call_route()
        return threading.get_ident()

    with mock.patch.object(common, "CommonService", _RecordingCommonService):
        loop_thread = asyncio.run(run())

    (service,) = _RecordingCommonService.built
    assert service.calls[method] != loop_thread, f"{method} ran on the event loop's thread"
    assert service.created_on == service.calls[method] == service.closed_on


@pytest.mark.parametrize("event", ["bound", "unbound"])
def test_google_chat_binding_notice_runs_off_the_event_loop(event):
    threads = []

    def record(*_, **__):
        threads.append(threading.get_ident())
        return {"success": True}

    async def run():
        await common.notify_google_chat_binding({"space_id": "spaces/A", "event": event})
        return threading.get_ident()

    with mock.patch.multiple(
        common.GoogleChatAppClient,
        is_enabled=mock.Mock(return_value=True),
        post_message=mock.Mock(side_effect=record),
        leave_space=mock.Mock(side_effect=record),
    ):
        loop_thread = asyncio.run(run())

    assert threads and loop_thread not in threads


@pytest.mark.parametrize(
    "route, client_method",
    [
        (common.join_google_chat_space, "join_space"),
        (common.google_chat_membership_status, "membership_status"),
    ],
)
def test_google_chat_space_probes_run_off_the_event_loop(route, client_method):
    threads = []

    def record(*_):
        threads.append(threading.get_ident())
        return {"status": "already_member"}

    async def run():
        await route({"space_id": "spaces/A"})
        return threading.get_ident()

    with mock.patch.multiple(
        common.GoogleChatAppClient,
        is_enabled=mock.Mock(return_value=True),
        **{client_method: mock.Mock(side_effect=record)},
    ):
        loop_thread = asyncio.run(run())

    assert threads and loop_thread not in threads


@pytest.mark.parametrize(
    "handler_name",
    ["handle_teams_final_response", "handle_teams_followup_response", "handle_teams_error_response"],
)
def test_teams_llm_replies_run_off_the_event_loop(handler_name):
    _RecordingCommonService.built = []
    ran = {}

    async def handler(self, payload, cached_entry, thread_ts):
        ran["thread"] = threading.get_ident()
        ran["service"] = self.common_service
        ran["args"] = (payload, cached_entry, thread_ts)

    payload = llm_callbacks.LLMResponse(conversation_id="conv-1", type="final", response="done")
    cached_entry = {"platform": "ms_teams"}

    async def deliver():
        tasks = BackgroundTasks()
        tasks.add_task(
            llm_callbacks._run_teams_handler,
            getattr(llm_callbacks.Events, handler_name),
            payload,
            cached_entry,
            "conv-1",
        )
        await tasks()
        return threading.get_ident()

    with (
        mock.patch.object(llm_callbacks, "CommonService", _RecordingCommonService),
        mock.patch.object(llm_callbacks.Events, handler_name, handler),
    ):
        loop_thread = asyncio.run(deliver())

    (service,) = _RecordingCommonService.built
    assert ran["thread"] != loop_thread, "the Teams handler must not run on the event loop's thread"
    assert ran["service"] is service
    assert service.created_on == ran["thread"] == service.closed_on
    assert ran["args"] == (payload, cached_entry, "conv-1")


def test_the_llm_callback_hands_teams_replies_to_the_off_loop_runner():
    async def cached(*_):
        return {"platform": "ms_teams"}, None, "conv-1", None, None

    async def body():
        return b'{"conversation_id": "conv-1", "type": "final", "response": "done"}'

    tasks = BackgroundTasks()
    with (
        mock.patch.object(llm_callbacks, "CommonService", _RecordingCommonService),
        mock.patch.object(llm_callbacks, "get_cached_or_fallback_entry", cached),
    ):
        asyncio.run(llm_callbacks.handle_llm_response(SimpleNamespace(body=body), tasks))

    (task,) = tasks.tasks
    assert task.func is llm_callbacks._run_teams_handler
    assert task.args[0] is llm_callbacks.Events.handle_teams_final_response
