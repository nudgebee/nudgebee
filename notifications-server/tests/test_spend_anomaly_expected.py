"""A spend anomaly's item in the Slack anomaly digest: its first-day facts, read
from labels (evidence never reaches notifications), and Mark expected, which
closes it as the person who clicked and marks only that item."""

import json
from types import SimpleNamespace
from unittest import mock

import requests

from notifications_server.configs import settings
from notifications_server.message_templates.slack.grouped_anomaly_notification import (
    get_anomaly_aggregated_message_params,
    get_grouped_anomaly_alerts_template,
)
from notifications_server.message_templates.slack.recommendation_nudge_digest import STRIPE_HIGH, STRIPE_SAVINGS
from notifications_server.services import spend_anomaly_actions as sa

ANOMALY = "8422a701-a0a2-443b-8fc0-692a4360de4a"
TENANT = "5c0a2b6e-0d7b-4e57-9d0a-3c4f7a1f9b10"
USER = "0b6f4f0a-52a1-4d5e-9b53-6d2f1c1f7a11"


def _spend_event(**labels):
    """What api-server publishes for a new spend anomaly: no evidences, the
    numbers and first-day facts on labels."""
    return {
        "id": "e1",
        "title": "Cloud Spend Anomaly: Networking in gcp-dev increased by 752.8%",
        "source": "anomaly",
        "priority": "HIGH",
        "status": "FIRING",
        "subject_name": "Networking",
        "subject_namespace": "gcp-dev",
        "starts_at": "2026-09-15T02:00:00Z",
        "finding_id": ANOMALY,
        "cluster": "gcp-dev",
        "cloud_account_id": "a1",
        "tenant_id": TENANT,
        "description": (
            "Daily spend of ₹2061.86 for Networking in account gcp-dev exceeds baseline average of ₹241.78"
            " (z-score: 75.07)"
        ),
        "has_evidences": True,
        "labels": {
            "anomaly_zscore": "75.07",
            "anomaly_change": "+₹1820.07 (+752.8%)",
            "anomaly_baseline": "₹241.78",
            **labels,
        },
    }


def _render(*events):
    return get_grouped_anomaly_alerts_template(get_anomaly_aggregated_message_params(list(events)))


class TestDigestItem:
    def test_first_day_facts_and_the_button(self):
        out = _render(
            _spend_event(
                anomaly_id=ANOMALY,
                anomaly_top="shared-vpc",
                anomaly_top_share=">99%",
                anomaly_top_first_seen="2026-06-02",
                anomaly_billing_gap="2026-09-12,2026-09-13",
            )
        )
        item = out["attachments"][0]
        assert ("On its first day, *shared-vpc* carried *over 99%* of the rise." " Not new: first seen 2 Jun.") in item[
            "text"
        ]
        assert "Billing data is missing for 12 Sep, 13 Sep, so this may be late data." in item["text"]
        assert item["callback_id"] == f"spend_anomaly:{ANOMALY}"
        assert [a["text"] for a in item["actions"]] == ["Details", "Mark expected"]
        value = json.loads(item["actions"][1]["value"])
        assert value["body"]["action_name"] == "mark_spend_expected"
        assert value["body"]["action_params"]["anomaly_id"] == ANOMALY
        assert value["body"]["action_params"]["subject"] == "Networking in gcp-dev"
        assert value["body"]["action_params"]["tenant_id"] == TENANT

    def test_no_button_without_the_digest_tenant(self):
        event = _spend_event(anomaly_id=ANOMALY)
        event.pop("tenant_id")
        assert [a["text"] for a in _render(event)["attachments"][0]["actions"]] == ["Details"]

    def test_resource_names_cannot_mention_people(self):
        text = _render(_spend_event(anomaly_top="<!channel>", anomaly_top_share="92%"))["attachments"][0]["text"]
        assert "*&lt;!channel&gt;* carried" in text

    def test_text_like_dev_01_is_not_bolded(self):
        event = _spend_event()
        event["description"] = "Daily spend of $5.00 for EC2 in account DEV 01 exceeds baseline average of $1.00"
        text = _render(event)["attachments"][0]["text"]
        assert "account DEV 01 exceeds" in text and "*$5.00*" in text

    def test_a_new_top_contributor_says_so(self):
        out = _render(
            _spend_event(
                anomaly_top="edge-egress",
                anomaly_top_share="92%",
                anomaly_top_first_seen="2026-09-14",
                anomaly_top_new="true",
            )
        )
        assert "*edge-egress* carried *92%* of the rise. New: first seen 14 Sep." in out["attachments"][0]["text"]

    def test_our_change_on_the_top_contributor_follows_where(self):
        text = _render(
            _spend_event(
                anomaly_top="pool-node-a",
                anomaly_top_share="92%",
                anomaly_our_change="vm_right_sizing applied to pool-node-a",
                anomaly_our_change_date="2026-09-13",
                anomaly_cluster_change="checkout in shop-prod: replicas 2 → 6",
                anomaly_cluster_change_date="2026-09-13",
            )
        )["attachments"][0]["text"]
        assert "One of our changes touched it: vm_right_sizing applied to pool-node-a on 13 Sep." in text
        assert "Around the start" not in text, "one more line at most"

    def test_a_billing_gap_comes_before_our_change(self):
        text = _render(
            _spend_event(
                anomaly_billing_gap="2026-09-12",
                anomaly_our_change="vm_right_sizing applied to pool-node-a",
                anomaly_our_change_date="2026-09-13",
            )
        )["attachments"][0]["text"]
        assert "Billing data is missing for 12 Sep" in text
        assert "One of our changes" not in text

    def test_a_cluster_change_only_when_the_top_contributor_is_not_new(self):
        labels = dict(
            anomaly_top="pool-node-a",
            anomaly_top_share="92%",
            anomaly_top_first_seen="2026-03-01",
            anomaly_cluster_change="checkout in shop-prod: replicas 2 → 6",
            anomaly_cluster_change_date="2026-09-13",
        )
        text = _render(_spend_event(**labels))["attachments"][0]["text"]
        assert "Around the start: checkout in shop-prod: replicas 2 → 6 on 13 Sep." in text
        labels.update(anomaly_top_first_seen="2026-09-14", anomaly_top_new="true")
        assert "Around the start" not in _render(_spend_event(**labels))["attachments"][0]["text"]

    def test_amounts_in_any_currency_are_bold(self):
        text = _render(_spend_event())["attachments"][0]["text"]
        assert "Daily spend of *₹2061.86* for Networking" in text
        assert "baseline average of *₹241.78*" in text

    def test_metric_anomalies_get_no_button(self):
        event = _spend_event()
        event.pop("labels")
        item = _render(event)["attachments"][0]
        assert not str(item.get("callback_id", "")).startswith("spend_anomaly:")
        assert [a["text"] for a in item["actions"]] == ["Details"]


def _service(email="sai@example.com", attachments=None):
    common = SimpleNamespace(
        app_id=None,
        get_slack_installation=mock.Mock(return_value=SimpleNamespace(tenant_id=TENANT, token="xoxb")),
        get_message_attachments=mock.Mock(return_value=attachments),
        update_slack_message_attachments=mock.Mock(return_value=True),
        post_slack_ephemeral_response=mock.Mock(),
    )
    return SimpleNamespace(
        common_service=common,
        get_user_email=mock.Mock(return_value=(None, email)),
        session=mock.Mock(),
        engine="engine",
        slack_app="slack",
        teams_app="teams",
        close=mock.Mock(),
    )


INSTALLED = SimpleNamespace(app_id="A1", team_id="T1", tenant_id=TENANT)


def _submission(reason="new traffic from the rollout"):
    private = {
        "a": ANOMALY,
        "acct": "a1",
        "tn": TENANT,
        "c": "C1",
        "team": "T1",
        "m": "171.1",
        "t": "171.1",
        "app": "A1",
    }
    return {
        "type": "view_submission",
        "user": {"id": "U1"},
        "view": {
            "callback_id": sa.CALLBACK_ID,
            "private_metadata": json.dumps(private),
            "state": {"values": {"reason": {"reason": {"value": reason}}}},
        },
    }


class TestSubmit:
    def test_an_unmatched_user_is_refused_in_the_dialog_and_nothing_is_sent(self):
        post = mock.Mock()
        with (
            mock.patch.object(sa, "_installation", return_value=INSTALLED),
            mock.patch.object(sa, "_user_in_tenant", return_value=None),
            mock.patch.object(sa.requests, "post", post),
        ):
            result = sa.handle_view_submission(_service(), _submission())
        assert result["response_action"] == "errors"
        assert "does not match exactly one" in result["errors"]["reason"]
        post.assert_not_called()

    def test_a_tenant_this_slack_team_is_not_installed_for_is_refused(self):
        post = mock.Mock()
        with (
            mock.patch.object(sa, "_installation", return_value=None),
            mock.patch.object(sa, "_user_in_tenant", return_value=USER),
            mock.patch.object(sa.requests, "post", post),
        ):
            result = sa.handle_view_submission(_service(), _submission())
        assert result["response_action"] == "errors"
        post.assert_not_called()

    def test_email_case_is_ignored(self):
        lookups = mock.Mock(side_effect=[(None, []), (USER, [TENANT])])
        with mock.patch("notifications_server.repositories.user_repository.get_user_tenants", lookups):
            assert sa._user_in_tenant(" Sai@Example.com ", TENANT) == USER
        assert lookups.call_args_list[1].args[1] == "sai@example.com"

    def test_a_reason_is_required(self):
        result = sa.handle_view_submission(_service(), _submission(reason="  "))
        assert result["response_action"] == "errors"

    def test_never_sent_without_a_user(self):
        post = mock.Mock()
        service = _service()
        with mock.patch.object(sa.requests, "post", post):
            sa.mark_expected(service, json.loads(_submission()["view"]["private_metadata"]), "U1", TENANT, "", "why")
        post.assert_not_called()
        service.common_service.post_slack_ephemeral_response.assert_called_once()

    def test_marks_as_the_clicker_and_changes_only_that_item(self, monkeypatch):
        monkeypatch.setattr(settings, "action_api_server_token", "svc-token")
        monkeypatch.setattr(settings.services, "api_server", "http://api-server/")
        fresh = [
            {
                "callback_id": "spend_anomaly:other",
                "color": STRIPE_HIGH,
                "text": "Other\n*Marked expected* by <@U2>: theirs",
            },
            {
                "callback_id": f"spend_anomaly:{ANOMALY}",
                "color": STRIPE_HIGH,
                "text": "Networking",
                "actions": [{"text": "Details", "url": "u"}, {"name": "mark_spend_expected", "text": "Mark expected"}],
            },
        ]
        request_service = _service()
        service = _service(attachments=fresh)
        post = mock.Mock(return_value=SimpleNamespace(status_code=200, text="{}"))
        tasks = SimpleNamespace(add_task=lambda fn, *a: fn(*a))
        with (
            mock.patch.object(sa, "_installation", return_value=INSTALLED),
            mock.patch.object(sa, "_user_in_tenant", return_value=USER),
            mock.patch.object(sa.requests, "post", post),
            mock.patch(
                "notifications_server.services.actions_common.SlackActionsBaseService", return_value=service
            ) as built,
        ):
            result = sa.handle_view_submission(request_service, _submission("new traffic & <rollout>"), tasks)
        assert result is None
        # The task runs after the response, on services of its own, on the digest's app.
        built.assert_called_once_with("engine", "slack", "teams")
        assert service.common_service.app_id == "A1"
        service.close.assert_called_once()
        request_service.common_service.update_slack_message_attachments.assert_not_called()

        assert post.call_args.args[0] == "http://api-server/rpc/anomaly", "a trailing slash on the base is not doubled"
        body = post.call_args.kwargs["json"]
        assert body["session_variables"] == {"tenant_id": TENANT, "user_id": USER}
        assert body["input"]["request"] == {
            "anomaly_id": ANOMALY,
            "status": "accepted",
            "reason": "new traffic & <rollout>",
        }
        assert post.call_args.kwargs["headers"] == {"X-ACTION-TOKEN": "svc-token"}

        service.common_service.get_message_attachments.assert_called_once_with("C1", "T1", "171.1", "171.1")
        updated = service.common_service.update_slack_message_attachments.call_args.args[3]
        assert updated[0]["text"] == "Other\n*Marked expected* by <@U2>: theirs", "another item's decision is kept"
        assert updated[1]["color"] == STRIPE_SAVINGS
        assert updated[1]["actions"] == [{"text": "Details", "url": "u"}]
        assert updated[1]["text"].split("\n")[1] == "*Marked expected* by <@U1>: new traffic &amp; &lt;rollout&gt;"

    def test_a_refusal_is_told_and_the_item_stays(self, monkeypatch):
        monkeypatch.setattr(settings.services, "api_server", "http://api-server")
        service = _service(attachments=[])
        post = mock.Mock(return_value=SimpleNamespace(status_code=403, text="{}"))
        with mock.patch.object(sa.requests, "post", post):
            sa.mark_expected(service, json.loads(_submission()["view"]["private_metadata"]), "U1", TENANT, USER, "why")
        service.common_service.update_slack_message_attachments.assert_not_called()
        assert service.common_service.post_slack_ephemeral_response.call_args.args[3] == sa.REFUSED

    def test_unreachable_api_server_is_told(self, monkeypatch):
        monkeypatch.setattr(settings.services, "api_server", "http://api-server")
        service = _service()
        with mock.patch.object(sa.requests, "post", side_effect=requests.ConnectionError("down")):
            sa.mark_expected(service, json.loads(_submission()["view"]["private_metadata"]), "U1", TENANT, USER, "why")
        assert service.common_service.post_slack_ephemeral_response.call_args.args[3] == sa.FAILED


class TestRouter:
    """The dialog's refusal reaches Slack as the response body; everything else
    keeps the empty ack."""

    def _post(self, payload, result):
        import asyncio

        from fastapi import BackgroundTasks

        from notifications_server.routers import actions as router_module

        service = mock.Mock()
        service.execute_action.return_value = result
        request = SimpleNamespace(headers={}, body=mock.AsyncMock(return_value=json.dumps(payload).encode()))
        with (
            mock.patch.object(router_module, "internal_token_valid", return_value=True),
            mock.patch.object(router_module, "SlackInteractiveActionsService", return_value=service),
        ):
            return asyncio.run(router_module.handle_slack_interactive_action(request, BackgroundTasks()))

    def test_dialog_errors_are_the_response(self):
        errors = {"response_action": "errors", "errors": {"reason": "no"}}
        response = self._post(_submission(), errors)
        assert response.status_code == 200
        assert json.loads(response.body) == errors

    def test_other_actions_keep_the_empty_ack(self):
        response = self._post({"type": "block_actions", "actions": [{"value": "x"}]}, {"anything": True})
        assert response.status_code == 200
        assert response.body == b""


class TestDigestFlush:
    """The sender stamps the digest's tenant on each anomaly; without it the
    item has no Mark expected button."""

    def test_flushed_spend_item_carries_the_button(self, monkeypatch):
        from tests.test_anomaly_digest_resolved import _event, _queued, pin_environment, render
        from tests.test_delivery_split import OPS, PROD, TENANT as FLUSH_TENANT, _deliver, _flush, _service

        pin_environment(monkeypatch.setattr)
        event = _event(
            1, account=PROD, labels={"anomaly_id": ANOMALY, "anomaly_top": "edge", "anomaly_top_share": "92%"}
        )
        service = _service({PROD: [_deliver(OPS)]}, monkeypatch)
        _flush(service, [_queued(event)])
        ((_type, _channel, params),) = service.sent

        assert params["events"][0]["tenant_id"] == FLUSH_TENANT
        item = render("slack", params["events"])["attachments"][0]
        assert item["callback_id"] == f"spend_anomaly:{ANOMALY}"
        assert [a["text"] for a in item["actions"]] == ["Details", "Mark expected"]
