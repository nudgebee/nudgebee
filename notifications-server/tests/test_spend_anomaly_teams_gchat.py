"""A spend anomaly's item in the Teams and Google Chat anomaly digests: the
numbers and first-day facts Slack shows, a Details link, and in a Teams card
sent by the bot, Mark expected, which closes it as the person who clicked."""

import asyncio
import json
import uuid
from types import SimpleNamespace
from unittest import mock

import pytest

from notifications_server.configs import settings
from notifications_server.message_templates.google_chat.grouped_anomaly_notification import (
    get_grouped_anomaly_alerts_gchat_template,
)
from notifications_server.message_templates.ms_teams.grouped_anomaly_notification import (
    ITEM_ACTIONS_ID,
    get_grouped_anomaly_alerts_ms_teams_template,
)
from notifications_server.message_templates.slack.grouped_anomaly_notification import (
    get_anomaly_aggregated_message_params,
)
from notifications_server.services import actions as actions_module
from notifications_server.services import spend_anomaly_actions as spend
from notifications_server.services.ms_teams import card_actions as ca

ANOMALY = "8422a701-a0a2-443b-8fc0-692a4360de4a"
TENANT = "5c0a2b6e-0d7b-4e57-9d0a-3c4f7a1f9b10"
ACCOUNT = "a1a1a1a1-0000-4000-8000-000000000001"
SERVICE_URL = "https://smba.example.com/teams/"


@pytest.fixture(autouse=True)
def signing_key(monkeypatch):
    monkeypatch.setattr(settings.ms_teams, "action_signing_key", "test-signing-key")


def _spend_event(event_id="e1", **labels):
    return {
        "id": event_id,
        "title": "Cloud Spend Anomaly: Networking in gcp-dev increased by 752.8%",
        "source": "anomaly",
        "priority": "HIGH",
        "status": "FIRING",
        "subject_name": "Networking",
        "subject_namespace": "gcp-dev",
        "starts_at": "2026-09-15T02:00:00Z",
        "finding_id": ANOMALY,
        "cluster": "gcp-dev",
        "cloud_account_id": ACCOUNT,
        "tenant_id": TENANT,
        "description": "Daily spend of ₹2061.86 for Networking in account gcp-dev exceeds baseline average of ₹241.78",
        "labels": {
            "anomaly_zscore": "75.07",
            "anomaly_change": "+₹1820.07 (+752.8%)",
            "anomaly_baseline": "₹241.78",
            "anomaly_id": ANOMALY,
            "anomaly_top": "edge_egress*",
            "anomaly_top_share": ">99%",
            "anomaly_top_first_seen": "2026-06-02",
            **labels,
        },
    }


def _metric_event():
    event = _spend_event("e2")
    event.update(title="CPU anomaly on web", description="CPU anomaly on web", labels={"anomaly_current": "92%"})
    return event


def _params(*events):
    return get_anomaly_aggregated_message_params(list(events))


def _texts(card):
    return "\n".join(b.get("text", "") for b in card["body"] if b.get("type") == "TextBlock")


def _item_actions(card, key=ANOMALY):
    return next(b for b in card["body"] if b.get("id") == f"{ITEM_ACTIONS_ID}{key}")


# ------------------------------- Teams card -------------------------------


def test_teams_item_shows_the_numbers_and_first_day_facts():
    text = _texts(get_grouped_anomaly_alerts_ms_teams_template(_params(_spend_event())))
    assert "Daily spend of **₹2061.86** for Networking" in text
    assert "Z-score **75.07** · **+₹1820.07 (+752.8%)** · expected **₹241.78**" in text
    assert r"On its first day, **edge\_egress\*** carried **over 99%** of the rise. Not new: first seen 2 Jun." in text


def test_teams_digest_line_follows_the_slack_order():
    event = _spend_event(
        anomaly_cluster_change="checkout in shop-prod: replicas 2 → 6", anomaly_cluster_change_date="2026-09-13"
    )
    assert "Around the start: checkout in shop-prod: replicas 2 → 6 on 13 Sep." in _texts(
        get_grouped_anomaly_alerts_ms_teams_template(_params(event))
    )


def test_teams_item_links_to_its_event_and_the_template_has_no_mark_expected():
    card = get_grouped_anomaly_alerts_ms_teams_template(_params(_spend_event()))
    actions = _item_actions(card)["actions"]
    assert [a["type"] for a in actions] == ["Action.OpenUrl"], "the webhook send shares this template"
    assert actions[0]["title"] == "Details" and "e1" in actions[0]["url"] and "utm=teams" in actions[0]["url"]
    assert not ca.has_actions(card)


def test_the_bot_adds_mark_expected_to_spend_items_only():
    params = _params(_spend_event(), _metric_event())
    card = ca.with_mark_expected(get_grouped_anomaly_alerts_ms_teams_template(params), params, TENANT)
    show = _item_actions(card)["actions"][-1]
    assert show["type"] == "Action.ShowCard" and show["id"] == f"{ca.MARK_EXPECTED_ID}{ANOMALY}"
    reason = show["card"]["body"][0]
    assert reason["id"] == f"{ca.EXPECTED_REASON}{ANOMALY}" and reason["isRequired"] and reason["maxLength"] == 500
    data = show["card"]["actions"][0]["data"]
    assert data[ca.ACTION_KEY] == ca.MARK_EXPECTED
    signed = ca.verify(data[ca.MARK_EXPECTED_DATA], ca.MARK_EXPECTED, TENANT)
    assert signed == {
        "tenant_id": TENANT,
        "anomaly_id": ANOMALY,
        "account_id": ACCOUNT,
        "subject": "Networking in gcp-dev",
    }
    assert [a["type"] for a in _item_actions(card, "e2")["actions"]] == ["Action.OpenUrl"], "a metric anomaly"
    assert ca.has_actions(card), "so the bot send stores the card for the click"


def test_no_mark_expected_on_a_resolved_or_closed_item_whatever_its_case():
    for status in ("resolved", "Closed"):
        event = {**_spend_event(), "status": status}
        params = _params(event)
        card = get_grouped_anomaly_alerts_ms_teams_template(params)
        assert not ca.has_actions(ca.with_mark_expected(card, params, TENANT)), status


def test_no_mark_expected_without_a_signing_key_or_a_tenant():
    params = _params(_spend_event())
    card = get_grouped_anomaly_alerts_ms_teams_template(params)
    assert ca.with_mark_expected(card, params, None) == card
    settings.ms_teams.action_signing_key = ""
    assert ca.with_mark_expected(card, params, TENANT) == card


def test_the_bot_sends_an_slo_digest_as_its_template_renders_it():
    from notifications_server.message_templates.ms_teams.grouped_slo_notification import (
        get_grouped_slo_alerts_ms_teams_template,
    )
    from notifications_server.message_templates.slack.grouped_slo_notification import (
        get_slo_aggregated_message_params,
    )
    from notifications_server.services.message import MessageService
    from tests.test_slo_digest_resolved import _event as _slo_event

    params = get_slo_aggregated_message_params([_slo_event(1), _slo_event(2)])
    session = mock.Mock(info={})
    sent = {"status": "success", "channel_id": "19:ops", "message_ts": "1800"}
    with mock.patch.object(MessageService, "_send_teams_template_as_bot", mock.AsyncMock(return_value=sent)) as send:
        response = asyncio.run(
            MessageService.__new__(MessageService).send_teams_template_notification(
                SimpleNamespace(tenant_id=TENANT), get_grouped_slo_alerts_ms_teams_template, params, session, TENANT
            )
        )
    assert response is sent
    assert send.call_args.args[2] == get_grouped_slo_alerts_ms_teams_template(params)
    session.add.assert_not_called()


# ------------------------------- Teams click -------------------------------


@pytest.fixture
def store(monkeypatch):
    from sqlalchemy import create_engine
    from sqlalchemy.orm import Session
    from sqlalchemy.pool import StaticPool

    from notifications_server.models.models import Base, SentNotifications

    engine = create_engine("sqlite:///:memory:", connect_args={"check_same_thread": False}, poolclass=StaticPool)
    Base.metadata.create_all(engine, tables=[SentNotifications.__table__])
    monkeypatch.setattr(ca, "sync_engine", engine)
    params = _params(_spend_event())
    card = ca.with_mark_expected(get_grouped_anomaly_alerts_ms_teams_template(params), params, TENANT)
    row = ca.card_row(uuid.UUID(TENANT), None, None, "19:ops", "1700", card, "approval")
    row.id = uuid.uuid4()
    with Session(engine) as session:
        session.add(row)
        session.commit()

    def stored():
        with Session(engine) as session:
            return json.loads(session.query(SentNotifications).one().teams_metadata)

    return SimpleNamespace(card=card, stored=stored)


def _click(card, reason="Planned migration", name="Dana"):
    data = _item_actions(card)["actions"][-1]["card"]["actions"][0]["data"]
    return SimpleNamespace(
        value={**data, f"{ca.EXPECTED_REASON}{ANOMALY}": reason},
        reply_to_id="1700",
        service_url=SERVICE_URL,
        conversation=SimpleNamespace(id="19:ops;messageid=1700"),
        from_property=SimpleNamespace(name=name),
    )


def _run(activity, *, user=("user-1", [TENANT]), refusal=None, claimed=True):
    common = SimpleNamespace(teams_reply=mock.AsyncMock())
    sender = mock.Mock()
    with (
        mock.patch.object(ca, "_tenant_for", return_value=uuid.UUID(TENANT)),
        mock.patch.object(actions_module, "validate_and_get_user_tenants", return_value=user),
        mock.patch.object(spend, "close_expected", return_value=refusal) as close,
        mock.patch.object(ca.Cache, "claim_card_action", return_value=claimed),
        mock.patch.object(ca.Cache, "release_card_action") as release,
        mock.patch.object(ca, "get_sender", return_value=sender),
    ):
        asyncio.run(ca.handle(common, activity, "dana@example.com", "aad-tenant"))
    return SimpleNamespace(
        replies=[c.args[1] for c in common.teams_reply.call_args_list], sender=sender, close=close, release=release
    )


def test_marking_expected_closes_it_as_the_clicker_and_marks_only_that_item(store):
    result = _run(_click(store.card))
    assert result.close.call_args.args == (ANOMALY, TENANT, "user-1", "Planned migration")
    assert result.replies == []
    shown = result.sender.update.call_args.args[3].attachments[0].content
    status = next(b for b in shown["body"] if b.get("id") == f"{ca.EXPECTED_STATUS_ID}{ANOMALY}")
    assert status["text"] == "**Marked expected** by Dana: Planned migration"
    assert [a["title"] for a in _item_actions(shown)["actions"]] == ["Details"], "the button is gone, the link stays"
    assert store.stored()["actions"][f"{ca.MARK_EXPECTED}:{ANOMALY}"]["state"] == ca.DONE
    assert result.release.called


def test_names_and_reasons_show_as_written_not_as_markdown(store):
    result = _run(_click(store.card, reason="*not* [a link]", name="Dana_*x*"))
    shown = result.sender.update.call_args.args[3].attachments[0].content
    status = next(b for b in shown["body"] if b.get("id") == f"{ca.EXPECTED_STATUS_ID}{ANOMALY}")
    assert status["text"] == r"**Marked expected** by Dana\_\*x\*: \*not\* \[a link\]"


def test_a_second_click_after_marking_is_refused(store):
    _run(_click(store.card))
    again = _run(_click(store.card))
    assert again.replies == [ca.ALREADY_MARKED] and not again.close.called


def test_a_reason_is_required(store):
    result = _run(_click(store.card, reason="   "))
    assert result.replies == [ca.SAY_WHY_EXPECTED] and not result.close.called


def test_someone_who_is_not_a_user_of_the_tenant_is_refused_and_nothing_is_sent(store):
    for user in ((None, []), ("user-2", ["another-tenant"])):
        result = _run(_click(store.card), user=user)
        assert not result.close.called
        assert result.replies[0].startswith("Your Teams email does not match")


def test_a_click_without_an_email_is_refused_before_any_lookup(store):
    common = SimpleNamespace(teams_reply=mock.AsyncMock())
    with (
        mock.patch.object(ca, "_tenant_for", return_value=uuid.UUID(TENANT)),
        mock.patch.object(actions_module, "validate_and_get_user_tenants") as lookup,
        mock.patch.object(spend, "close_expected") as close,
    ):
        asyncio.run(ca.handle(common, _click(store.card), None, "aad-tenant"))
    assert not lookup.called and not close.called
    assert common.teams_reply.call_args.args[1].startswith("Your Teams email does not match")


def test_a_refusal_is_told_and_the_item_can_be_tried_again(store):
    refused = _run(_click(store.card), refusal=spend.REFUSED)
    assert refused.replies == [spend.REFUSED] and not refused.sender.update.called
    assert f"{ca.MARK_EXPECTED}:{ANOMALY}" not in store.stored()["actions"]
    assert _run(_click(store.card)).close.called


def test_tampered_data_is_refused(store):
    activity = _click(store.card)
    forged = json.loads(activity.value[ca.MARK_EXPECTED_DATA])
    forged["body"]["action_params"]["anomaly_id"] = "someone-elses"
    activity.value[ca.MARK_EXPECTED_DATA] = json.dumps(forged)
    result = _run(activity)
    assert not result.close.called and result.replies


# ------------------------------- Google Chat -------------------------------


def test_gchat_item_shows_the_numbers_facts_and_a_details_link():
    text = get_grouped_anomaly_alerts_gchat_template(
        _params(_spend_event(anomaly_top="<!all> vpc", anomaly_top_share="92%"))
    )["text"]
    assert "Z-score *75.07* · *+₹1820.07 (+752.8%)* · expected *₹241.78*" in text
    assert "On its first day, *‹!all› vpc* carried *92%* of the rise." in text
    assert "|Details>" in text and "utm=gchat" in text
