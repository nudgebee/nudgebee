"""Nubi in Slack only sees the NudgeBee workspaces that installed the Slack team
a message came from, never the asker's other workspaces."""

from types import SimpleNamespace
from unittest import mock

import pytest

from notifications_server.models.models import Integration, IntegrationConfigValue, MessagingPlatform
from notifications_server.services.actions import CLUSTER_NOT_FOUND
from notifications_server.services.events import Events
from notifications_server.services.messaging_installations import slack_team_owners

TENANT = "aaaaaaaa-1111-4111-8111-111111111111"
OTHER_TENANT = "bbbbbbbb-2222-4222-8222-222222222222"
THIRD_TENANT = "cccccccc-3333-4333-8333-333333333333"
ACCOUNT_ID = "dddddddd-4444-4444-8444-444444444444"
THREAD = "1700.1"


# ------------------------------- the rule -------------------------------


class _Query:
    def __init__(self, rows):
        self.rows = rows

    def filter(self, *criteria):
        return self

    def all(self):
        return self.rows


def _session(integrations=(), legacy=()):
    app_id_rows = [
        IntegrationConfigValue(integration_id=i.id, name="app_id", value=i.app_id, is_encrypted=False)
        for i in integrations
        if i.app_id
    ]

    def query(what):
        if what is Integration:
            return _Query(list(integrations))
        if what is MessagingPlatform:
            return _Query(list(legacy))
        assert what is IntegrationConfigValue
        return _Query(app_id_rows)

    return SimpleNamespace(query=query)


def _integration(tenant, app_id="A1", status="enabled"):
    return SimpleNamespace(id=f"i-{tenant}-{app_id}", tenant_id=tenant, app_id=app_id, status=status)


def _legacy(tenant, app_id="A1"):
    return SimpleNamespace(tenant_id=tenant, app_id=app_id)


def test_every_workspace_that_installed_the_team_counts():
    session = _session([_integration(TENANT), _integration(OTHER_TENANT)])
    assert slack_team_owners(session, "T1", "A1") == {TENANT, OTHER_TENANT}


def test_a_disabled_install_does_not_count():
    session = _session([_integration(TENANT), _integration(OTHER_TENANT, status="disabled")])
    assert slack_team_owners(session, "T1", "A1") == {TENANT}


def test_a_legacy_install_counts_only_without_an_integration():
    session = _session([_integration(OTHER_TENANT, status="disabled")], [_legacy(TENANT), _legacy(OTHER_TENANT)])
    assert slack_team_owners(session, "T1", "A1") == {TENANT}


def test_the_app_the_event_came_from_narrows_the_installs():
    session = _session([_integration(TENANT, "A1"), _integration(OTHER_TENANT, "A2")], [_legacy(THIRD_TENANT, "A2")])
    assert slack_team_owners(session, "T1", "A2") == {OTHER_TENANT, THIRD_TENANT}


@pytest.mark.parametrize("app_id", ["A9", None])
def test_an_app_no_install_matches_keeps_every_install(app_id):
    session = _session([_integration(TENANT, "A1"), _integration(OTHER_TENANT, None)])
    assert slack_team_owners(session, "T1", app_id) == {TENANT, OTHER_TENANT}


def test_no_team_is_no_workspace():
    assert slack_team_owners(_session([_integration(TENANT)]), "", "A1") == set()


def test_the_lookup_uses_the_events_slack_app():
    events = _events()
    del events._slack_workspaces_of
    events.common_service.app_id = "A1"
    with (
        mock.patch("notifications_server.services.events.slack_team_owners", return_value={TENANT}) as owners,
        mock.patch("notifications_server.services.events.Session"),
    ):
        assert events._slack_workspaces_of("T1") == {TENANT}
    assert owners.call_args.args[1:] == ("T1",) and owners.call_args.kwargs == {"app_id": "A1"}


# ------------------------------- the chat path -------------------------------


def _events(workspaces=(TENANT,)):
    events = Events.__new__(Events)
    events.common_service = mock.Mock()
    events.cache = mock.Mock()
    events.session = mock.Mock()
    events._slack_workspaces_of = mock.Mock(return_value=set(workspaces))
    events._process_event = mock.Mock()
    return events


def _ask(events, user_tenants):
    events._resolve_mapped_account = mock.Mock(return_value=None)
    events._get_valid_accounts = mock.Mock(return_value=[])
    events._reply_error = mock.Mock()
    with mock.patch(
        "notifications_server.services.events.validate_and_get_user_tenants", return_value=("user-1", user_tenants)
    ):
        events._request_cluster_confirmation("C1", "T1", THREAD, "dana@example.com", "U-ASKER")


def test_the_picker_offers_only_the_installing_workspaces():
    events = _events()
    _ask(events, [OTHER_TENANT, TENANT])
    events._slack_workspaces_of.assert_called_with("T1")
    assert events._resolve_mapped_account.call_args.args[3] == [TENANT]
    assert events._get_valid_accounts.call_args.args[1] == [TENANT]


@pytest.mark.parametrize("workspaces", [(OTHER_TENANT,), ()])
def test_a_user_outside_the_installing_workspaces_gets_nothing(workspaces):
    events = _events(workspaces)
    _ask(events, [TENANT])
    events._resolve_mapped_account.assert_not_called()
    events._get_valid_accounts.assert_not_called()
    events._reply_error.assert_called_once()


def _message(events, cached):
    events.cache.get_event_entry.return_value = cached
    events._thread_sender = mock.Mock(return_value="user-1")
    events._handle_new_conversation = mock.Mock()
    events._alert_of_thread = mock.Mock(return_value=None)
    event = {"text": "why is checkout slow?"}
    events.execute_event("T1", "Ev1", {}, "dana@example.com", "C1", THREAD, THREAD, event, "U-ASKER")


def _cached(tenant):
    return {"text": "q", "account_id": ACCOUNT_ID, "tenant_id": tenant, "user_id": "user-1", "slack_user_id": "U-ASKER"}


def test_a_thread_on_an_installing_workspace_continues():
    events = _events()
    _message(events, _cached(TENANT))
    events._process_event.assert_called_once()
    events._handle_new_conversation.assert_not_called()


def test_a_thread_on_another_workspace_starts_over():
    events = _events()
    _message(events, _cached(OTHER_TENANT))
    events._process_event.assert_not_called()
    events.cache.remove_event_entry.assert_called_once_with(THREAD)
    events._handle_new_conversation.assert_called_once()


def test_a_saved_conversation_on_another_workspace_is_not_resumed():
    events = _events()
    events._thread_sender = mock.Mock(return_value="user-1")
    conversation = {"account_id": ACCOUNT_ID, "tenant_id": OTHER_TENANT}
    with (
        mock.patch("notifications_server.services.events.Session"),
        mock.patch("notifications_server.services.events.get_llm_conversation_by_session", return_value=conversation),
    ):
        resumed = events._check_history_for_conversation("C1", "q", {}, "Ev1", "T1", THREAD, "dana@example.com", "U1")
    assert resumed is False
    events.cache.cache_event_entry.assert_not_called()
    events._process_event.assert_not_called()


def test_a_join_session_on_another_workspace_is_refused():
    events = _events()
    events.cache.get_event_entry.return_value = _cached(OTHER_TENANT)
    events._thread_sender = mock.Mock(return_value="user-1")
    events._refuse_thread_sender = mock.Mock()
    events._process_incident_channel_session_event(
        "C1", {}, "Ev1", {"session_id": "s1"}, False, "U-ASKER", "T1", "q", THREAD, "dana@example.com", "user-1"
    )
    events._refuse_thread_sender.assert_called_once()
    events.cache.update_event_entry.assert_not_called()
    events._process_event.assert_not_called()


def test_a_pick_from_another_workspace_is_refused():
    events = _events()
    events.cache.get_event_entry.return_value = {"slack_user_id": "U-ASKER", "offered_account_ids": [ACCOUNT_ID]}
    account = {"id": ACCOUNT_ID, "account_name": "elsewhere", "tenant": OTHER_TENANT}
    with (
        mock.patch("notifications_server.services.events.Session"),
        mock.patch("notifications_server.services.events.get_account_by_id", return_value=account),
    ):
        events.update_account_for_event(f"select_cluster_option--{ACCOUNT_ID}", "C1", "T1", "U-ASKER", THREAD)
    events.common_service.slack_reply_in_thread.assert_called_once_with("C1", "T1", THREAD, CLUSTER_NOT_FOUND)
    events.cache.update_event_entry.assert_not_called()
    events._process_event.assert_not_called()


def test_a_followup_on_another_workspace_is_refused():
    events = _events()
    events.cache.get_event_entry.return_value = {**_cached(OTHER_TENANT), "followup_msg_ts": "1700.2"}
    events._alert_of_thread = mock.Mock(return_value=None)
    events._submit_followup = mock.Mock()
    events.reply = mock.Mock()
    events.update_followup_for_event({"action_id": "followup--yes"}, "C1", "T1", "U-ASKER", THREAD, "1700.2", "d@x.io")
    events._submit_followup.assert_not_called()
    events.reply.assert_called_once()
