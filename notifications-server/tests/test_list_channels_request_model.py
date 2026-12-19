"""
/channels/list and /users/list validate their action payload (issue #32276).

The body is a typed HasuraActionPayload, so FastAPI rejects a missing or unknown
`platform` with a 422 before the handler runs. Every platform the service
supports (including discord) and the extra keys the action gateway sends must
still validate and reach the service.
"""

import asyncio
import json
from unittest import mock

import pytest
from slack_sdk.errors import SlackApiError
from pydantic import ValidationError
from starlette.requests import Request

from notifications_server.routers import common
from notifications_server.routers.common import HasuraActionPayload
from notifications_server.services import common as common_service_module

GATEWAY_EXTRAS = {"action": {"name": "notifications_list_channels"}, "request_query": "query { ... }"}


class _FakeCommonService:
    def __init__(self, *args, **kwargs):
        pass

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def list_users(self, platform, tenant):
        return [{"platform": platform, "tenant": tenant}]


def _payload(platform, tenant="tenant-1"):
    return {"input": {"platform": platform}, "session_variables": {"tenant_id": tenant}, **GATEWAY_EXTRAS}


def _request(headers=None):
    raw = [(k.lower().encode(), v.encode()) for k, v in (headers or {}).items()]
    return Request({"type": "http", "headers": raw})


@pytest.mark.parametrize("platform", ["slack", "ms_teams", "google_chat", "discord"])
def test_supported_platforms_validate(platform):
    assert HasuraActionPayload.model_validate(_payload(platform)).input.platform == platform


def test_missing_platform_is_rejected():
    with pytest.raises(ValidationError):
        HasuraActionPayload.model_validate({"input": {}, "session_variables": {"tenant_id": "t"}})


def test_unknown_platform_is_rejected():
    with pytest.raises(ValidationError):
        HasuraActionPayload.model_validate(_payload("telegram"))


@pytest.fixture
def stub_services(monkeypatch):
    monkeypatch.setattr(
        common, "_list_channels_sync", lambda platform, tenant: [{"platform": platform, "tenant": tenant}]
    )
    monkeypatch.setattr(common, "CommonService", _FakeCommonService)


@pytest.mark.parametrize("endpoint", [common.list_channels, common.list_users])
def test_endpoint_passes_platform_and_tenant(stub_services, endpoint):
    body = HasuraActionPayload.model_validate(_payload("discord"))
    resp = asyncio.run(endpoint(_request(), body))
    assert json.loads(resp.body) == [{"platform": "discord", "tenant": "tenant-1"}]


@pytest.mark.parametrize("endpoint", [common.list_channels, common.list_users])
def test_endpoint_falls_back_to_tenant_header(stub_services, endpoint):
    body = HasuraActionPayload.model_validate({"input": {"platform": "slack"}})
    resp = asyncio.run(endpoint(_request({"tenant": "tenant-h"}), body))
    assert json.loads(resp.body) == [{"platform": "slack", "tenant": "tenant-h"}]


@pytest.mark.parametrize("platform", ["slack", "ms_teams"])
def test_a_platform_with_no_installation_says_it_is_not_connected(platform):
    service = common_service_module.CommonService.__new__(common_service_module.CommonService)
    service.session = None
    with mock.patch.object(common_service_module, "load_installations", return_value=[]):
        assert service.list_channels(platform, "tenant-1") == {"data": [], "hint": "not_connected"}


def test_discord_with_no_installation_carries_no_hint():
    # The Discord tile reads any hint as "the bot can't see channels".
    service = common_service_module.CommonService.__new__(common_service_module.CommonService)
    service.session = None
    with mock.patch.object(common_service_module, "load_installations", return_value=[]):
        assert service.list_channels("discord", "tenant-1") == {"data": []}


class _SlackResponse(dict):
    def __init__(self, code, headers):
        super().__init__(error=code)
        self.headers = headers


def _slack_service(client):
    service = common_service_module.CommonService.__new__(common_service_module.CommonService)
    service.session = mock.Mock()
    service.slack_app = mock.Mock(client=client)
    return service


def _slack_error(code, headers=None):
    return SlackApiError(code, _SlackResponse(code, headers or {}))


def _list_slack(service):
    install = mock.Mock(token="xoxb", team_id="T1")
    with mock.patch.object(common_service_module, "load_installations", return_value=[install]):
        return service.list_channels("slack", "tenant-1")


@pytest.mark.parametrize("code", ["token_revoked", "invalid_auth", "missing_scope"])
def test_a_slack_token_that_stopped_working_asks_for_a_reconnect(code):
    client = mock.Mock()
    client.channels_list.side_effect = _slack_error(code)

    result = _list_slack(_slack_service(client))

    assert result["error"]["code"] == "reconnect_required"
    assert "data" not in result


def test_any_other_slack_failure_is_an_error_not_an_empty_list():
    client = mock.Mock()
    client.channels_list.side_effect = _slack_error("internal_error")

    result = _list_slack(_slack_service(client))

    assert result["error"]["code"] == "provider_error"
    assert "data" not in result


def test_an_unexpected_failure_is_an_error_not_an_empty_list():
    service = common_service_module.CommonService.__new__(common_service_module.CommonService)
    service.session = mock.Mock()
    with mock.patch.object(common_service_module, "load_installations", side_effect=RuntimeError("db down")):
        result = service.list_channels("slack", "tenant-1")

    assert result["error"]["code"] == "internal_error"
    assert "data" not in result
    service.session.rollback.assert_called_once()


def test_a_rate_limited_slack_list_keeps_its_channels_and_says_it_is_partial():
    client = mock.Mock()
    client.channels_list.side_effect = [
        {"channels": [{"name": "ops", "id": "C1"}], "response_metadata": {"next_cursor": "next"}},
        _slack_error("ratelimited", {"Retry-After": "30"}),
    ]

    result = _list_slack(_slack_service(client))

    assert result == {"data": [{"name": "ops", "id": "C1", "is_private": False}], "hint": "partial"}


def test_a_complete_slack_list_carries_no_hint():
    client = mock.Mock()
    client.channels_list.return_value = {"channels": [{"name": "ops", "id": "C1"}]}

    assert _list_slack(_slack_service(client)) == {"data": [{"name": "ops", "id": "C1", "is_private": False}]}
