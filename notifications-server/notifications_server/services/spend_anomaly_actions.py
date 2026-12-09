"""Mark a spend anomaly expected from its item in the anomaly digest.

In Slack the digest item's button opens a dialog asking why; in Teams the
item's card asks inline (services/ms_teams/card_actions.py). Either way the
anomaly is closed through api-server's anomaly_update_spend_status
(close_expected), acting as the person who clicked, and the item is marked.

The clicker's identity fails closed. api-server builds a tenant-admin context
for a request that names a tenant but no user, so a click whose Slack user does
not match exactly one user of the tenant is refused here and never sent.
"""

import json
import logging
from typing import Any, Dict, Optional

import requests
from sqlalchemy.orm import Session

from notifications_server.configs.settings import settings
from notifications_server.message_templates.blocks import CallbackChoice
from notifications_server.message_templates.slack.recommendation_nudge_digest import STRIPE_SAVINGS
from notifications_server.utils.action_requests import ActionParams
from notifications_server.utils.callbacks import ExternalActionRequestBuilder
from notifications_server.utils.transformer import SLACK_SIGNIN_SECRET

LOG = logging.getLogger(__name__)

ACTION_NAME = "mark_spend_expected"
CALLBACK_ID = "spend_anomaly_expected"
ITEM_CALLBACK_PREFIX = "spend_anomaly:"
REASON_BLOCK = "reason"
REASON_MAX = 500
RPC_PATH = "/rpc/anomaly"
HTTP_TIMEOUT = 30

NOT_A_USER = (
    "Your {platform} email does not match exactly one {brand} user of this workspace's tenant, "
    "so nothing was changed. Mark it expected from the event page instead."
)
REFUSED = "Not marked expected: you can't close anomalies on this account."
ALREADY_CLOSED = "Not marked expected: this anomaly is already closed."
NOT_FOUND = "Not marked expected: the anomaly was not found."
FAILED = "Not marked expected: something went wrong. Try again from the event page."
DONE = "Marked expected. The anomaly is closed and its baseline restarts from when it began."


class MarkSpendExpectedParams(ActionParams):
    action_name: str = ACTION_NAME
    # The tenant whose installation rendered the digest: it picks the Slack app
    # when several share a team (legacy clicks carry no api_app_id).
    tenant_id: str
    anomaly_id: str
    account_id: str
    subject: str = ""
    started: str = ""


def item_callback_id(anomaly_id: str) -> str:
    """The digest item's callback_id, which finds it again when it is marked."""
    return f"{ITEM_CALLBACK_PREFIX}{anomaly_id}"


def open_expected_dialog(*_args, **_kwargs) -> None:
    """The button's callback (a name for its signed value; clicks route by action_name)."""


def mark_expected_button(
    tenant_id: str, anomaly_id: str, account_id: str, subject: str, started: str
) -> Dict[str, Any]:
    """The digest item's Mark expected button: a legacy attachment button whose
    signed value carries the anomaly."""
    value = ExternalActionRequestBuilder.create_for_func(
        CallbackChoice(
            action=open_expected_dialog,
            action_params=MarkSpendExpectedParams(
                tenant_id=tenant_id, anomaly_id=anomaly_id, account_id=account_id, subject=subject, started=started
            ),
        ),
        "Mark expected",
        SLACK_SIGNIN_SECRET,
    ).model_dump_json()
    return {"type": "button", "name": ACTION_NAME, "text": "Mark expected", "value": value}


def is_view_submission(data) -> bool:
    return (
        isinstance(data, dict)
        and data.get("type") == "view_submission"
        and (data.get("view") or {}).get("callback_id") == CALLBACK_ID
    )


def _brand() -> str:
    return settings.urls.branding_name


def _escape(text: str) -> str:
    """mrkdwn control characters in a person's own words."""
    return text.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


def open_dialog(service, channel_id, team_id, slack_user_id, user_email, data, action_params) -> None:
    """Opens the reason dialog (views.open, within the click's 3-second trigger)."""
    message = data.get("message") or {}
    tenant_id = action_params.get("tenant_id") or ""
    installation = _installation(service, tenant_id, team_id)
    if installation is not None and installation.app_id:
        service.common_service.app_id = installation.app_id
    private = {
        "a": action_params.get("anomaly_id"),
        "acct": action_params.get("account_id"),
        "tn": tenant_id,
        "c": channel_id,
        "team": team_id,
        "m": message.get("ts"),
        "t": message.get("thread_ts") or message.get("ts"),
        "app": service.common_service.app_id or data.get("api_app_id"),
    }
    if installation is None:
        LOG.warning("spend anomaly: Mark expected clicked for a tenant this Slack team is not installed for")
        return _tell(service, private, slack_user_id, FAILED)
    subject = action_params.get("subject") or "This spend"
    started = action_params.get("started")
    intro = (
        f"*{_escape(subject)}*"
        + (f", since {_escape(started)}" if started else "")
        + (
            ". The anomaly closes and its baseline restarts from when it began, so this level reads as normal "
            "and a further rise still alerts."
        )
    )
    view = {
        "type": "modal",
        "callback_id": CALLBACK_ID,
        "title": {"type": "plain_text", "text": "Mark expected"},
        "submit": {"type": "plain_text", "text": "Mark expected"},
        "close": {"type": "plain_text", "text": "Cancel"},
        "private_metadata": json.dumps(private),
        "blocks": [
            {"type": "section", "text": {"type": "mrkdwn", "text": intro}},
            {
                "type": "input",
                "block_id": REASON_BLOCK,
                "label": {"type": "plain_text", "text": "Why is this expected?"},
                "element": {
                    "type": "plain_text_input",
                    "action_id": REASON_BLOCK,
                    "multiline": True,
                    "max_length": REASON_MAX,
                    "placeholder": {"type": "plain_text", "text": "For example: new traffic from the rollout"},
                },
            },
        ],
    }
    try:
        bot = service.common_service.get_slack_installation(team_id)
        service.slack_app.client.views_open(token=bot.token, trigger_id=data.get("trigger_id"), view=view)
    except Exception:
        LOG.warning("spend anomaly: the Mark expected dialog did not open", exc_info=True)
        _tell(service, private, slack_user_id, FAILED)


def _user_in_tenant(user_email: Optional[str], tenant_id: str) -> Optional[str]:
    """The tenant's user with this email, or None: no email, no user, or not of the tenant."""
    if not user_email or not tenant_id:
        return None
    # Imported here: the digest template imports this module while the package is
    # still initialising, before sync_engine exists.
    from notifications_server import sync_engine
    from notifications_server.repositories.user_repository import get_user_tenants

    email = user_email.strip()
    with Session(sync_engine) as session:
        user_id, tenants = get_user_tenants(session, email)
        if not user_id and email.lower() != email:
            # Slack keeps the case people typed; usernames are stored lower-case.
            user_id, tenants = get_user_tenants(session, email.lower())
    if not user_id or tenant_id not in {str(t) for t in tenants or []}:
        return None
    return str(user_id)


def handle_view_submission(service, data, background_tasks=None) -> Optional[Dict[str, Any]]:
    """Checks who submitted, then marks the anomaly expected after the dialog closes.

    Returns a dialog error (a response_action payload) when the submitter can't
    be identified; otherwise None, which closes the dialog."""
    view = data.get("view") or {}
    try:
        private = json.loads(view.get("private_metadata") or "{}")
    except ValueError:
        private = {}
    slack_user = (data.get("user") or {}).get("id")
    service.common_service.app_id = private.get("app") or data.get("api_app_id")
    state = ((view.get("state") or {}).get("values") or {}).get(REASON_BLOCK) or {}
    reason = str((state.get(REASON_BLOCK) or {}).get("value") or "").strip()
    if not reason:
        return {"response_action": "errors", "errors": {REASON_BLOCK: "Say why this spend is expected."}}
    if not private.get("a"):
        return {"response_action": "errors", "errors": {REASON_BLOCK: FAILED}}

    try:
        tenant_id = private.get("tn") or ""
        user_id = None
        # The tenant must be one this Slack team is installed for.
        if _installation(service, tenant_id, private.get("team")) is not None:
            _, user_email = service.get_user_email(slack_user, private.get("team"))
            user_id = _user_in_tenant(user_email, tenant_id)
    except Exception:
        LOG.warning("spend anomaly: the submitter was not identified", exc_info=True)
        user_id, tenant_id = None, ""
    if not user_id:
        return {
            "response_action": "errors",
            "errors": {REASON_BLOCK: NOT_A_USER.format(platform="Slack", brand=_brand())},
        }

    if background_tasks is not None:
        background_tasks.add_task(
            _mark_expected_background,
            service.engine,
            service.slack_app,
            service.teams_app,
            private,
            slack_user,
            tenant_id,
            user_id,
            reason,
        )
    else:
        mark_expected(service, private, slack_user, tenant_id, user_id, reason)
    return None


def _mark_expected_background(engine, slack_app, teams_app, private, slack_user, tenant_id, user_id, reason):
    """Runs after Slack has the response, when the request's services are
    already closed: builds its own, on the app that rendered the digest."""
    from notifications_server.services.actions_common import SlackActionsBaseService

    service = SlackActionsBaseService(engine, slack_app, teams_app)
    try:
        service.common_service.app_id = private.get("app")
        mark_expected(service, private, slack_user, tenant_id, user_id, reason)
    finally:
        service.close()


def _installation(service, tenant_id: str, team_id: Optional[str]):
    """The tenant's Slack installation, when it is the one for this Slack team; else None."""
    if not tenant_id or not team_id:
        return None
    from notifications_server.services.messaging_installations import load_installation

    installation = load_installation(service.session, tenant_id, "slack")
    if installation is None or (installation.team_id and installation.team_id != team_id):
        return None
    return installation


def close_expected(anomaly_id: str, tenant_id: str, user_id: str, reason: str) -> Optional[str]:
    """Closes the anomaly expected as this user. None when it was closed;
    otherwise the sentence to tell them. The caller has already matched the
    user to the tenant: never call it without one, since api-server acts as
    tenant admin for a request with no user."""
    try:
        response = requests.post(
            f"{settings.services.api_server.rstrip('/')}{RPC_PATH}",
            json={
                "action": {"name": "anomaly_update_spend_status"},
                "input": {"request": {"anomaly_id": anomaly_id, "status": "accepted", "reason": reason}},
                "session_variables": {"tenant_id": tenant_id, "user_id": user_id},
            },
            headers={"X-ACTION-TOKEN": settings.action_api_server_token},
            timeout=HTTP_TIMEOUT,
        )
    except requests.RequestException as e:
        LOG.warning("spend anomaly: api-server unreachable: %s", e)
        return FAILED
    if response.status_code == 403:
        return REFUSED
    if response.status_code == 409:
        return ALREADY_CLOSED
    if response.status_code == 404:
        return NOT_FOUND
    if response.status_code != 200:
        LOG.warning("spend anomaly: Mark expected refused (%s): %s", response.status_code, response.text[:300])
        return FAILED
    return None


def mark_expected(service, private, slack_user, tenant_id: str, user_id: str, reason: str) -> None:
    """Closes the anomaly as the submitter, then marks its digest item."""
    if not (tenant_id and user_id):
        # Never sent without a user: api-server would act as tenant admin.
        return _tell(service, private, slack_user, NOT_A_USER.format(platform="Slack", brand=_brand()))
    refusal = close_expected(private.get("a"), tenant_id, user_id, reason)
    if refusal:
        return _tell(service, private, slack_user, refusal)
    if not mark_item(service, private, slack_user, reason):
        _tell(service, private, slack_user, DONE)


def mark_item(service, private, slack_user, reason: str) -> bool:
    """Marks the anomaly's item in the digest: no button, green, who and why.

    The message is read again first and only that item changes, so two people
    deciding two items of one digest do not overwrite each other."""
    channel, team, message_ts = private.get("c"), private.get("team"), private.get("m")
    if not (channel and team and message_ts):
        return False
    attachments = service.common_service.get_message_attachments(
        channel, team, private.get("t") or message_ts, message_ts
    )
    if not attachments:
        return False
    target = item_callback_id(private.get("a") or "")
    found = False
    for attachment in attachments:
        if attachment.get("callback_id") != target:
            continue
        found = True
        attachment["color"] = STRIPE_SAVINGS
        attachment["actions"] = [a for a in attachment.get("actions") or [] if a.get("name") != ACTION_NAME]
        if not attachment["actions"]:
            attachment.pop("actions")
        # Under the title, not at the end: Slack folds a long item behind "Show
        # more", and the decision is what the channel should see.
        lines = (attachment.get("text") or "").split("\n")
        lines.insert(1, f"*Marked expected* by <@{slack_user}>: {_escape(reason)}")
        attachment["text"] = "\n".join(lines)
    if not found:
        return False
    return bool(service.common_service.update_slack_message_attachments(channel, team, message_ts, attachments))


def _tell(service, private, slack_user, text: str) -> None:
    """Tell the submitter alone."""
    try:
        service.common_service.post_slack_ephemeral_response(
            private.get("c"), private.get("team"), slack_user, text, private.get("t")
        )
    except Exception:
        LOG.warning("spend anomaly: the submitter could not be told", exc_info=True)
