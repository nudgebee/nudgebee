"""Buttons on Microsoft Teams cards: the signed data they carry, the stored copy
of each card that a click updates, and the actions themselves.

A click is an Action.Submit: Teams sends it as a message activity whose value
holds the button's data, with replyToId naming the card. Teams can't return a
posted card, so the card each button sits on is stored in sent_notifications
when it's sent; a click locks that row, stamps the stored card and writes the
result back to Teams."""

import asyncio
import json
import logging
import threading
import time
import uuid
from datetime import datetime, timedelta, timezone
from typing import Callable, Optional

import requests
from sqlalchemy.orm import Session

from notifications_server import sync_engine
from notifications_server.configs.settings import URLRoutes, settings
from notifications_server.models.models import SentNotifications
from notifications_server.services import auto_optimize_approval, delivery_records, workflow_approval
from notifications_server.services.cache import Cache
from notifications_server.services.ms_teams.bot_sender import TeamsBotError, card_activity, get_sender
from notifications_server.services.ms_teams.team_binding import workspaces_for
from notifications_server.services.workflow_approval import Decision
from notifications_server.utils.action_requests import ActionRequestBody, sign_action_request, verify_action_request
from notifications_server.utils.datetime_utils import utc_now
from notifications_server.utils.nb_chart import split_nb_chart_segments

LOG = logging.getLogger(__name__)

ACTION_KEY = "nb_action"
SUPPRESS = "suppress"
APPROVE = "approve"
APPROVAL_DATA = "nb_approval"
APPROVAL_CHOICE = "nb_approval_choice"
# Prefix of the ids of a card's approval controls.
APPROVAL_ID = "nb_approval"
MAX_APPROVAL_BUTTONS = 3
SUPPRESS_CHOICE = "nb_suppress_choice"
SUPPRESS_ACTION_ID = "nb_suppress"
STATUS_ID = "nb_status"
ASK_NUBI = "ask_nubi"
ASK_NUBI_DATA = "nb_ask_nubi"
ASK_NUBI_ID = "nb_ask_nubi"
# Ask Nubi's own status line, so it and Suppress's never erase each other.
ANALYSIS_STATUS_ID = "nb_analysis_status"
FEEDBACK = "feedback"
FEEDBACK_DATA = "nb_feedback"
FEEDBACK_ID = "nb_feedback"
MARK_EXPECTED = "mark_spend_expected"
# The remediation loop's cards in an alert's thread (ms_teams/remediation_thread.py).
REMEDIATION = "remediation"
MARK_EXPECTED_DATA = "nb_expected"
MARK_EXPECTED_ID = "nb_expected_"
# The reason input, one per item: inputs share one namespace on a card.
EXPECTED_REASON = "nb_expected_reason_"
EXPECTED_STATUS_ID = "nb_expected_status_"
# Analysis text past this is cut, with a link to the event in NudgeBee.
WRITEUP_LIMIT = 20_000
# Sections posted to the card's thread as they complete, in order.
ANALYSIS_SECTIONS = (
    ("summary", "Here's a quick summary while I keep digging:"),
    ("investigation", "Here's what I'm finding on the likely root cause:"),
)
ANALYSIS_MAX_POLL_FAILURES = 3
# Starting an analysis can take much of a minute; later polls are quick reads.
ANALYSIS_KICKOFF_TIMEOUT_SECONDS = 90

# Identifies the signing key, so a later key can be verified alongside this one.
KEY_ID = "1"
# How long a card's buttons stay valid. api-server's sent_notifications cleanup
# keeps a Teams card's row at least this long (teamsCardButtonDays).
MAX_AGE_SECONDS = 7 * 24 * 3600
# Teams refuses a message over about 28 KB; buttons are only added to a card
# that stays under this with them.
CARD_SIZE_LIMIT = 25_000
CLAIM_SECONDS = 120
# An action still marked in progress after this long is treated as abandoned
# (e.g. the pod handling it stopped), so it can be run again.
IN_PROGRESS_STALE_SECONDS = 600
IN_PROGRESS, DONE = "in_progress", "done"
REFUSED = object()  # the action already ran on this card
BUSY = object()  # the action is running on this card now

SUPPRESS_THIS_DURATIONS = (("1 hour", 1), ("4 hours", 4), ("24 hours", 24), ("7 days", 168))
SUPPRESS_ALL_DURATIONS = (("4 hours", 4), ("24 hours", 24), ("7 days", 168))
# Messages naming the product or the assistant hold {brand} and {assistant},
# filled by _branded when sent: the deployment's branding can change while the
# server runs (configs/branding_overrides.py).
PICK_A_DURATION = "Pick how long to suppress the alert for, then press Suppress."
ALREADY_SUPPRESSED = "This alert was already suppressed from this card."
STILL_SUPPRESSING = "Still suppressing this alert. It'll show on the card in a moment."
SUPPRESS_CARD_TOO_OLD = (
    "This card is more than 7 days old, so its Suppress menu no longer works."
    " Suppress the alert from Triage Rules in {brand}."
)

PICK_AN_OPTION = "Pick an option, then press Submit."
APPROVAL_ANSWERED = "This approval was already answered."
STILL_RECORDING = "Still recording the decision on this approval."
APPROVAL_EXPIRED = "This approval request has expired."
APPROVAL_FAILED = "Couldn't record the decision. Please try again."
STILL_ANALYZING = "Still analyzing. Results will appear in this card's thread."
ANALYSIS_FAILED = (
    "{assistant} couldn't finish analyzing this alert. To see what went wrong, [open it in {brand}]({url})"
    " and use **Refresh investigation** to run it again."
)
ANALYSIS_FAILED_LINE = "{assistant} couldn't analyze this alert. See the thread for what to do next."
ANALYSIS_BUSY = "{assistant} is analyzing a lot of alerts right now. Try again in a minute."
ANALYSIS_WAITING = "On hold: {reason}. Results will appear in this thread once it runs."
ANALYSIS_SLOW = (
    "This analysis is taking longer than usual. [Open the alert in {brand}]({url}) to see its result when it finishes."
)
ANALYSIS_SLOW_LINE = "Still analyzing. Check the event in {brand}."
ANALYSIS_LOST = "{assistant} lost track of this analysis. [Open the alert in {brand}]({url}) to see its result."
ANALYSIS_LOST_LINE = "{assistant} lost track of this analysis. See the thread."
FEEDBACK_ALREADY = "This answer was already rated."
FEEDBACK_FAILED = "Couldn't record your feedback. Please try again."
FEEDBACK_CARD_TOO_OLD = "This answer is too old to rate."
SAY_WHY_EXPECTED = "Say why this spend is expected, then press Mark expected."
STILL_MARKING = "Still marking this anomaly expected."
ALREADY_MARKED = "This anomaly was already marked expected from this card."
EXPECTED_CARD_TOO_OLD = "This digest is too old to act on. Mark the anomaly expected from its event in {brand}."
ASK_NUBI_CARD_TOO_OLD = (
    "This card is more than 7 days old, so its buttons no longer work." " Ask {assistant} about the event from {brand}."
)
APPROVAL_CARD_TOO_OLD = (
    "This card is more than 7 days old, so its buttons no longer work."
    " Answer the approval from the automation's run in {brand}."
)


def _branded(text: str, **values) -> str:
    return text.format(assistant=settings.urls.assistant_name, brand=settings.urls.branding_name, **values)


def buttons_enabled() -> bool:
    return bool(settings.ms_teams.action_signing_key)


# ------------------------------- signed data -------------------------------


def sign(action_name: str, params: dict) -> str:
    body = ActionRequestBody(
        timestamp=int(time.time()), action_name=action_name, action_params=params, origin="ms_teams"
    )
    signature = sign_action_request(body, settings.ms_teams.action_signing_key)
    return json.dumps({"kid": KEY_ID, "body": body.model_dump(exclude_none=True), "signature": signature})


def _checked(raw, action_name: str, allowed):
    """(params, age in seconds) of button data we signed for this action and for
    one of the allowed NudgeBee tenants, or None."""
    try:
        payload = json.loads(raw) if isinstance(raw, str) else raw
        if payload.get("kid") != KEY_ID:
            return None
        body = ActionRequestBody(**(payload.get("body") or {}))
        if body.action_name != action_name:
            return None
        if not verify_action_request(body, payload.get("signature") or "", settings.ms_teams.action_signing_key):
            return None
    except Exception:
        return None
    params = body.action_params or {}
    if str(params.get("tenant_id")) not in {str(t) for t in allowed or ()}:
        return None
    return params, time.time() - body.timestamp


def verify(raw, action_name: str, allowed) -> Optional[dict]:
    """The params of signed button data, or None unless it was signed by us for
    this action and one of the allowed NudgeBee tenants within MAX_AGE_SECONDS."""
    checked = _checked(raw, action_name, allowed)
    if not checked or not -300 <= checked[1] <= MAX_AGE_SECONDS:
        return None
    return checked[0]


def expired(raw, action_name: str, allowed) -> bool:
    """True for genuine button data that is too old to use."""
    checked = _checked(raw, action_name, allowed)
    return bool(checked) and checked[1] > MAX_AGE_SECONDS


def fits(card: dict) -> bool:
    return len(json.dumps(card).encode()) <= CARD_SIZE_LIMIT


# ------------------------------- card content -------------------------------


def suppress_action(finding: dict, tenant_id) -> Optional[dict]:
    """ "Suppress…" for a finding card: a time-boxed suppression of this alert, or
    of every alert with its aggregation key. Each choice is signed on its own,
    since a choice set's value is user input, not part of the button's data."""
    account_id = finding.get("cloud_account_id")
    if not (buttons_enabled() and account_id and tenant_id):
        return None
    fingerprint = str(finding.get("fingerprint") or "").strip()
    alertname = str(finding.get("aggregation_key") or "").strip()

    def choices(scope, durations, label):
        return [
            {
                "title": f"{label} · {text}",
                "value": sign(
                    SUPPRESS,
                    {
                        "event_id": finding.get("id"),
                        "fingerprint": fingerprint,
                        "alertname": alertname,
                        "account_id": account_id,
                        "tenant_id": str(tenant_id),
                        "scope": scope,
                        "duration_hours": hours,
                    },
                ),
            }
            for text, hours in durations
        ]

    options = []
    if fingerprint:
        options += choices("fingerprint", SUPPRESS_THIS_DURATIONS, "This alert")
    if alertname:
        shown = alertname if len(alertname) <= 30 else alertname[:27] + "…"
        options += choices("alertname", SUPPRESS_ALL_DURATIONS, f'All "{shown}" alerts')
    if not options:
        return None
    return {
        "type": "Action.ShowCard",
        "id": SUPPRESS_ACTION_ID,
        "title": "Suppress…",
        "card": {
            "type": "AdaptiveCard",
            "body": [
                {
                    "type": "Input.ChoiceSet",
                    "id": SUPPRESS_CHOICE,
                    "style": "compact",
                    "isRequired": True,
                    "errorMessage": "Pick how long to suppress for",
                    "choices": options,
                }
            ],
            "actions": [{"type": "Action.Submit", "title": "Suppress", "data": {ACTION_KEY: SUPPRESS}}],
        },
    }


def with_mark_expected(card: dict, params, tenant_id) -> dict:
    """A bot-sent anomaly digest with Mark expected on each spend anomaly's
    item: a reason box under a button. Only the bot can receive the click, so
    only its send adds them; a card that would outgrow Teams' limit is left
    without."""
    # Imported here: message_templates imports this module while loading.
    from notifications_server.message_templates.ms_teams.grouped_anomaly_notification import ITEM_ACTIONS_ID
    from notifications_server.message_templates.slack.grouped_anomaly_notification import (
        LABEL_ANOMALY_ID,
        AnomalyAlertSummaryParams,
    )

    # Every bot template send comes through here, SLO digests included.
    if not (buttons_enabled() and tenant_id and isinstance(params, AnomalyAlertSummaryParams)):
        return card
    targets = {}
    for alert in params.events:
        labels = alert.labels if isinstance(alert.labels, dict) else {}
        anomaly_id = str(labels.get(LABEL_ANOMALY_ID) or "")
        if anomaly_id and alert.cloud_account_id and (alert.status or "").upper() not in ("RESOLVED", "CLOSED"):
            subject = f"{alert.subject_name} in {alert.cluster}" if alert.cluster else alert.subject_name
            targets[f"{ITEM_ACTIONS_ID}{anomaly_id}"] = (anomaly_id, alert.cloud_account_id, subject)
    if not targets:
        return card

    body = []
    for item in card.get("body") or []:
        target = targets.get(item.get("id") or "") if item.get("type") == "ActionSet" else None
        if target:
            anomaly_id, account_id, subject = target
            data = sign(
                MARK_EXPECTED,
                {"tenant_id": str(tenant_id), "anomaly_id": anomaly_id, "account_id": account_id, "subject": subject},
            )
            show = {
                "type": "Action.ShowCard",
                "id": f"{MARK_EXPECTED_ID}{anomaly_id}",
                "title": "Mark expected…",
                "card": {
                    "type": "AdaptiveCard",
                    "body": [
                        {
                            "type": "Input.Text",
                            "id": f"{EXPECTED_REASON}{anomaly_id}",
                            "label": "Why is this spend expected?",
                            "placeholder": "For example: new traffic from the rollout on 14 Sep",
                            "isMultiline": True,
                            "isRequired": True,
                            "maxLength": 500,
                            "errorMessage": "Say why this spend is expected",
                        }
                    ],
                    "actions": [
                        {
                            "type": "Action.Submit",
                            "title": "Mark expected",
                            "data": {ACTION_KEY: MARK_EXPECTED, MARK_EXPECTED_DATA: data},
                        }
                    ],
                },
            }
            item = {**item, "actions": [*(item.get("actions") or []), show]}
        body.append(item)
    marked = {**card, "body": body}
    return marked if fits(marked) else card


def _expected_marked(card: dict, anomaly_id: str, line: Optional[str]) -> dict:
    """The digest with one item's Mark expected removed and its status line set
    to line (or removed when None); every other item is left as it is."""
    from notifications_server.message_templates.ms_teams.grouped_anomaly_notification import ITEM_ACTIONS_ID

    body = []
    for item in card.get("body") or []:
        if item.get("id") == f"{EXPECTED_STATUS_ID}{anomaly_id}":
            continue
        if item.get("id") == f"{ITEM_ACTIONS_ID}{anomaly_id}":
            if line:
                body.append(
                    {"type": "TextBlock", "id": f"{EXPECTED_STATUS_ID}{anomaly_id}", "text": line, "wrap": True}
                )
                actions = [a for a in item.get("actions") or [] if a.get("id") != f"{MARK_EXPECTED_ID}{anomaly_id}"]
                item = {**item, "actions": actions}
            if not item.get("actions"):
                continue
        body.append(item)
    return {**card, "body": body}


def _label(option: str) -> str:
    return option.replace("_", " ").replace("-", " ").title()


def with_approval_buttons(card: dict, params, tenant_id) -> dict:
    """The card with a workflow approval's options as buttons (up to three) or a
    choice set, when params carry an approval token. Each option's data, token
    included, is signed."""
    token = getattr(params, "approval_token", None)
    options = [o for o in getattr(params, "approval_options", None) or [] if isinstance(o, str) and o.strip()]
    if not (buttons_enabled() and token and options and tenant_id):
        return card

    def signed(option):
        return sign(APPROVE, {"tenant_id": str(tenant_id), "token": token, "status": option})

    body = list(card.get("body") or [])
    if len(options) <= MAX_APPROVAL_BUTTONS:
        added = [
            {
                "type": "Action.Submit",
                "id": f"{APPROVAL_ID}_{i}",
                "title": _label(option),
                "data": {ACTION_KEY: APPROVE, APPROVAL_DATA: signed(option)},
            }
            for i, option in enumerate(options)
        ]
    else:
        body.append(
            {
                "type": "Input.ChoiceSet",
                "id": APPROVAL_CHOICE,
                "style": "compact",
                "isRequired": True,
                "errorMessage": "Pick an option",
                "choices": [{"title": _label(option), "value": signed(option)} for option in options],
            }
        )
        added = [
            {"type": "Action.Submit", "id": f"{APPROVAL_ID}_submit", "title": "Submit", "data": {ACTION_KEY: APPROVE}}
        ]
    with_buttons = {**card, "body": body, "actions": [*(card.get("actions") or []), *added]}
    # The prompt must still be delivered when its message leaves no room for the buttons.
    if not fits(with_buttons):
        LOG.info("Teams approval card is too large for its buttons")
        return card
    return with_buttons


def ask_nubi_action(finding: dict, tenant_id) -> Optional[dict]:
    """ "Ask Nubi" for a finding card: analyse the event and post the findings in
    the card's thread."""
    event_id = finding.get("id")
    account_id = finding.get("cloud_account_id")
    if not (buttons_enabled() and event_id and account_id and tenant_id):
        return None
    params = {"event_id": event_id, "account_id": account_id, "tenant_id": str(tenant_id)}
    return {
        "type": "Action.Submit",
        "id": ASK_NUBI_ID,
        "title": f"Ask {settings.urls.assistant_name}",
        "data": {ACTION_KEY: ASK_NUBI, ASK_NUBI_DATA: sign(ASK_NUBI, params)},
    }


def has_actions(card: dict) -> bool:
    ids = [a.get("id") or "" for a in card.get("actions") or []]
    # A digest's Mark expected sits in its items' action sets, not the card's.
    ids += [
        a.get("id") or ""
        for item in card.get("body") or []
        if isinstance(item, dict) and item.get("type") == "ActionSet"
        for a in item.get("actions") or []
    ]
    return any(
        i in (SUPPRESS_ACTION_ID, ASK_NUBI_ID) or i.startswith(APPROVAL_ID) or i.startswith(MARK_EXPECTED_ID)
        for i in ids
    )


def with_analysis_status(card: dict, text: Optional[str]) -> dict:
    """The card with Ask Nubi's status line set to text, or removed when None."""
    body = [item for item in card.get("body") or [] if item.get("id") != ANALYSIS_STATUS_ID]
    if text:
        body.append({"type": "TextBlock", "id": ANALYSIS_STATUS_ID, "text": text, "wrap": True, "isSubtle": True})
    return {**card, "body": body}


def without_approval(card: dict) -> dict:
    return {
        **card,
        "body": [b for b in card.get("body") or [] if b.get("id") != APPROVAL_CHOICE],
        "actions": [a for a in card.get("actions") or [] if not (a.get("id") or "").startswith(APPROVAL_ID)],
    }


def with_status(card: dict, text: Optional[str]) -> dict:
    """The card with its status line set to text, or removed when text is None."""
    body = [item for item in card.get("body") or [] if item.get("id") != STATUS_ID]
    if text:
        body.append({"type": "TextBlock", "id": STATUS_ID, "text": text, "wrap": True, "isSubtle": True})
    return {**card, "body": body}


def feedback_actions(tenant_id, account_id, answer_id, session_id) -> list:
    """👍/👎 buttons for a chat answer, or none without the signing key.
    answer_id keys the feedback, so each answer in a thread is rated on its own;
    session_id is the thread's Nubi session."""
    if not buttons_enabled():
        return []
    params = {"tenant_id": str(tenant_id), "account_id": str(account_id), "answer_id": answer_id}
    return [
        {
            "type": "Action.Submit",
            "id": f"{FEEDBACK_ID}_{key}",
            "title": title,
            "data": {
                ACTION_KEY: FEEDBACK,
                FEEDBACK_DATA: sign(FEEDBACK, {**params, "session_id": session_id, "useful": useful}),
            },
        }
        for key, title, useful in (("up", "👍 Helpful", True), ("down", "👎 Not helpful", False))
    ]


def without_feedback(card: dict) -> dict:
    return {
        **card,
        "actions": [a for a in card.get("actions") or [] if not (a.get("id") or "").startswith(FEEDBACK_ID)],
    }


def without_action(card: dict, action_id: str) -> dict:
    return {**card, "actions": [a for a in card.get("actions") or [] if a.get("id") != action_id]}


# ------------------------------- stored card -------------------------------


def card_row(tenant_id, account_id, fingerprint, channel_id, message_id, card, kind) -> Optional[SentNotifications]:
    """The sent_notifications row for a bot card, returned by the sender and
    committed with the rest of the notification. None without a message id,
    since a click or a thread reply finds its card by that id."""
    if not (message_id and channel_id):
        return None
    return SentNotifications(
        created_at=utc_now(),
        tenant_id=tenant_id,
        account_id=account_id or None,
        fingerprint=fingerprint or f"ms_teams:{message_id}",
        teams_channel_id=channel_of(channel_id),
        teams_message_id=message_id,
        teams_metadata=json.dumps({"kind": kind, "card": card, "actions": {}}),
    )


def store(row: SentNotifications) -> None:
    """Commit a card row on its own, for cards sent outside a notification batch."""
    with Session(sync_engine) as session:
        session.add(row)
        session.commit()


def stored_card(tenant_id, channel_id, message_id) -> Optional[dict]:
    """The stored card a message id names, as {kind, card, account_id, fingerprint}, or None."""
    with Session(sync_engine) as session:
        row = (
            session.query(SentNotifications.account_id, SentNotifications.teams_metadata, SentNotifications.fingerprint)
            .filter(SentNotifications.tenant_id == tenant_id, delivery_records.teams_card(channel_id, message_id))
            .order_by(SentNotifications.created_at.desc())
            .first()
        )
    if row is None:
        return None
    meta = json.loads(row.teams_metadata or "{}")
    return {
        "kind": meta.get("kind"),
        "card": meta.get("card") or {},
        "account_id": str(row.account_id) if row.account_id else None,
        "fingerprint": row.fingerprint,
    }


def card_text(card: dict) -> str:
    """A card's readable text, one line per block or fact, without its status lines."""
    lines = []

    def walk(items):
        if not isinstance(items, list):
            return
        for item in items:
            if not isinstance(item, dict) or item.get("id") in (STATUS_ID, ANALYSIS_STATUS_ID):
                continue
            if item.get("type") == "TextBlock" and item.get("text"):
                lines.append(str(item["text"]))
            elif item.get("type") == "FactSet":
                lines.extend(
                    f"{f.get('title', '')}: {f.get('value', '')}"
                    for f in item.get("facts") or []
                    if isinstance(f, dict)
                )
            walk(item.get("items"))
            walk(item.get("columns"))

    walk(card.get("body"))
    return "\n".join(lines)


def thread_root_of(conversation_id: str) -> Optional[str]:
    """The id of the message a thread hangs off, or None outside a thread."""
    _, sep, root = (conversation_id or "").partition(";messageid=")
    return root if sep and root else None


def channel_of(conversation_id: str) -> str:
    """The channel a click came from: its conversation id without the thread suffix."""
    return (conversation_id or "").split(";messageid=")[0]


def _blocking(entry):
    """REFUSED or BUSY when a recorded action state blocks running it again."""
    if not isinstance(entry, dict):
        return None
    if entry.get("state") == DONE:
        return REFUSED
    if entry.get("state") == IN_PROGRESS and time.time() - entry.get("at", 0) < IN_PROGRESS_STALE_SECONDS:
        return BUSY
    return None


def _stamp(card_ref, action, state, mutate: Callable[[dict], dict], refuse_if_started: bool):
    """Lock the card's row, apply mutate to the stored card and record the
    action's state, then commit. card_ref is (tenant_id, channel_id, message_id).
    Returns the new card, None when there is no stored card, or REFUSED / BUSY
    when the action already ran or is running."""
    tenant_id, channel_id, message_id = card_ref
    with Session(sync_engine) as session:
        row = (
            session.query(SentNotifications)
            .filter(SentNotifications.tenant_id == tenant_id, delivery_records.teams_card(channel_id, message_id))
            .order_by(SentNotifications.created_at.desc())
            .with_for_update()
            .first()
        )
        if row is None:
            return None
        meta = json.loads(row.teams_metadata or "{}")
        actions = meta.setdefault("actions", {})
        blocked = _blocking(actions.get(action)) if refuse_if_started else None
        if blocked:
            return blocked
        if state is None:
            actions.pop(action, None)
        else:
            actions[action] = {"state": state, "at": int(time.time())}
        meta["card"] = mutate(meta.get("card") or {})
        row.teams_metadata = json.dumps(meta)
        session.commit()
        return meta["card"]


def begin(card_ref, action, mutate):
    return _stamp(card_ref, action, IN_PROGRESS, mutate, refuse_if_started=True)


def finish(card_ref, action, state, mutate):
    return _stamp(card_ref, action, state, mutate, refuse_if_started=False)


async def _show(activity, card: dict) -> None:
    """Write the stamped card back to Teams. A failure is logged; the outcome
    also goes to the card's thread."""
    try:
        await asyncio.to_thread(
            get_sender().update,
            activity.service_url,
            activity.conversation.id,
            activity.reply_to_id,
            card_activity(card),
        )
    except TeamsBotError as e:
        LOG.warning("Updating Teams card %s failed: %s", activity.reply_to_id, e)


# ------------------------------- clicks -------------------------------


def is_card_action(activity) -> bool:
    return isinstance(activity.value, dict) and bool(activity.value.get(ACTION_KEY))


def _allowed_for(activity):
    """The NudgeBee tenants a click in this conversation may act for: the team's
    owner in a channel, or the eligible workspaces in a personal or group chat."""
    with Session(sync_engine) as session:
        return workspaces_for(session, activity)


async def handle(common_service, activity, user_email, aad_tenant_id) -> None:
    action = activity.value.get(ACTION_KEY)
    if action == SUPPRESS:
        await _suppress(common_service, activity, user_email, aad_tenant_id)
    elif action == ASK_NUBI:
        await _ask_nubi(common_service, activity, user_email, aad_tenant_id)
    elif action == APPROVE:
        await _approve(common_service, activity, user_email, aad_tenant_id)
    elif action == FEEDBACK:
        await _feedback(common_service, activity, user_email, aad_tenant_id)
    elif action == MARK_EXPECTED:
        await _mark_expected(common_service, activity, user_email, aad_tenant_id)
    elif action == REMEDIATION:
        # Imported here: the remediation module builds its cards with this one.
        from notifications_server.services.ms_teams import remediation_actions

        await remediation_actions.handle(common_service, activity, user_email, aad_tenant_id)
    else:
        LOG.info("Ignoring unknown Teams card action %s", action)


async def _suppress(common_service, activity, user_email, aad_tenant_id) -> None:
    # Imported here: actions_common imports events, which imports this module.
    from notifications_server.services.actions import validate_and_get_user_tenants
    from notifications_server.services.actions_common import (
        SUPPRESS_NOT_ALLOWED_MESSAGE,
        UNABLE_TO_PROCESS_REQUEST,
        USER_NOT_FOUND_MESSAGE,
        can_manage_triage_rules,
    )

    async def reply(text):
        await common_service.teams_reply(activity, text, aad_tenant_id)

    raw = activity.value.get(SUPPRESS_CHOICE)
    if not raw:
        return await reply(PICK_A_DURATION)
    allowed = await asyncio.to_thread(_allowed_for, activity)
    params = verify(raw, SUPPRESS, allowed)
    duration_hours = int((params or {}).get("duration_hours") or 0)
    if not (params and params.get("account_id") and params.get("scope") and duration_hours > 0):
        if expired(raw, SUPPRESS, allowed):
            return await reply(_branded(SUPPRESS_CARD_TOO_OLD))
        LOG.warning("Rejecting a Teams suppress click with invalid data")
        return await reply(UNABLE_TO_PROCESS_REQUEST)
    tenant_id = uuid.UUID(str(params["tenant_id"]))
    account_id = params["account_id"]

    user_id, tenants = await asyncio.to_thread(validate_and_get_user_tenants, user_email)
    if not user_id or str(tenant_id) not in {str(t) for t in tenants or []}:
        return await reply(USER_NOT_FOUND_MESSAGE)
    if not await asyncio.to_thread(can_manage_triage_rules, user_id, str(tenant_id), account_id):
        return await reply(SUPPRESS_NOT_ALLOWED_MESSAGE)

    message_id = activity.reply_to_id
    channel_id = channel_of(activity.conversation.id if activity.conversation else "")
    if not (message_id and channel_id):
        LOG.warning("Rejecting a Teams suppress click that doesn't name its card")
        return await reply(UNABLE_TO_PROCESS_REQUEST)
    card_ref = (tenant_id, channel_id, message_id)
    claim = f"{tenant_id}:{message_id}:{SUPPRESS}"
    cache = Cache()
    # The claim covers the action while it runs; once it's done, the stored card
    # refuses repeats.
    if not (await cache.aio.claim_card_action(claim, CLAIM_SECONDS)):
        return await reply(STILL_SUPPRESSING)
    try:
        await _suppress_claimed(activity, reply, card_ref, params, tenant_id, user_id, user_email)
    except Exception as e:
        LOG.exception("Suppressing from Teams failed: %s", e)
        await reply(UNABLE_TO_PROCESS_REQUEST)
    finally:
        await cache.aio.release_card_action(claim)


async def _suppress_claimed(activity, reply, card_ref, params, tenant_id, user_id, user_email) -> None:
    """The suppression itself, once the click is checked and claimed."""
    from notifications_server.services.actions_common import (
        SUPPRESS_DURATION_LABELS,
        UNABLE_TO_PROCESS_REQUEST,
        build_suppress_rule_input,
        create_suppress_rule,
    )

    account_id = params["account_id"]
    duration_hours = int(params["duration_hours"])
    started = await asyncio.to_thread(begin, card_ref, SUPPRESS, lambda c: with_status(c, "Suppressing…"))
    if started is REFUSED:
        return await reply(ALREADY_SUPPRESSED)
    if started is BUSY:
        return await reply(STILL_SUPPRESSING)
    if started is not None:
        await _show(activity, started)

    until = datetime.now(timezone.utc) + timedelta(hours=duration_hours)
    rule_input = build_suppress_rule_input(
        account_id,
        params["scope"],
        params.get("fingerprint"),
        params.get("alertname"),
        until,
        f"Suppressed via Microsoft Teams by {user_email}",
    )
    try:
        created = bool(rule_input) and await asyncio.to_thread(
            create_suppress_rule, str(tenant_id), user_id, rule_input
        )
    except Exception as e:
        LOG.warning("Creating a suppression from Teams failed: %s", e)
        created = False
    if not created:
        card = await asyncio.to_thread(finish, card_ref, SUPPRESS, None, lambda c: with_status(c, None))
        if card:
            await _show(activity, card)
        return await reply(UNABLE_TO_PROCESS_REQUEST)

    clicker = (activity.from_property.name if activity.from_property else None) or user_email
    scope_label = "this alert" if params["scope"] == "fingerprint" else f'all "{params.get("alertname")}" alerts'
    duration_label = SUPPRESS_DURATION_LABELS.get(duration_hours, f"{duration_hours}h")
    until_text = until.strftime("%d %b %Y %H:%M UTC")
    status = f"Suppressed ({scope_label} · {duration_label}) by {clicker} · until {until_text}"
    card = await asyncio.to_thread(
        finish,
        card_ref,
        SUPPRESS,
        DONE,
        lambda c: with_status(without_action(c, SUPPRESS_ACTION_ID), status),
    )
    if card:
        await _show(activity, card)
    triage_rules_url = settings.urls.cluster_details_url(
        account_id, utm_source=URLRoutes.UTMSource.TEAMS, anchor=URLRoutes.Anchors.EVENTS_TRIAGE_RULES
    )
    await reply(
        f"{clicker} suppressed {scope_label} for {duration_label}. Repeat alerts won't notify until"
        f" {until_text}. [Open Triage Rules]({triage_rules_url}) to undo."
    )


async def _mark_expected(common_service, activity, user_email, aad_tenant_id) -> None:
    """Close a spend anomaly expected from its digest item, as the clicker."""
    from notifications_server.services.actions import validate_and_get_user_tenants
    from notifications_server.services.actions_common import UNABLE_TO_PROCESS_REQUEST
    from notifications_server.services import spend_anomaly_actions as spend

    async def reply(text):
        await common_service.teams_reply(activity, text, aad_tenant_id)

    raw = activity.value.get(MARK_EXPECTED_DATA)
    allowed = await asyncio.to_thread(_allowed_for, activity)
    params = verify(raw, MARK_EXPECTED, allowed) if raw else None
    if not (params and params.get("anomaly_id")):
        if raw and expired(raw, MARK_EXPECTED, allowed):
            return await reply(_branded(EXPECTED_CARD_TOO_OLD))
        LOG.warning("Rejecting a Teams Mark expected click with invalid data")
        return await reply(UNABLE_TO_PROCESS_REQUEST)
    tenant_id = uuid.UUID(str(params["tenant_id"]))
    anomaly_id = params["anomaly_id"]
    reason = str(activity.value.get(f"{EXPECTED_REASON}{anomaly_id}") or "").strip()
    if not reason or len(reason) > spend.REASON_MAX:
        return await reply(SAY_WHY_EXPECTED)

    # The clicker's identity fails closed: api-server acts as tenant admin for a
    # request with no user, so a clicker who is not exactly one user of the
    # tenant is refused here.
    not_a_user = _branded(spend.NOT_A_USER.replace("{platform}", "Teams"))
    if not user_email:
        return await reply(not_a_user)
    user_id, tenants = await asyncio.to_thread(validate_and_get_user_tenants, user_email)
    if not user_id or str(tenant_id) not in {str(t) for t in tenants or []}:
        return await reply(not_a_user)

    message_id = activity.reply_to_id
    channel_id = channel_of(activity.conversation.id if activity.conversation else "")
    card_ref = (tenant_id, channel_id, message_id) if message_id and channel_id else None
    action = f"{MARK_EXPECTED}:{anomaly_id}"
    claim = f"{tenant_id}:{message_id}:{action}"
    cache = Cache()
    if not (await cache.aio.claim_card_action(claim, CLAIM_SECONDS)):
        return await reply(STILL_MARKING)
    try:
        if card_ref:
            started = await asyncio.to_thread(begin, card_ref, action, lambda c: c)
            if started is REFUSED:
                return await reply(ALREADY_MARKED)
            if started is BUSY:
                return await reply(STILL_MARKING)
        refusal = await asyncio.to_thread(spend.close_expected, anomaly_id, str(tenant_id), str(user_id), reason)
        if refusal:
            if card_ref:
                await asyncio.to_thread(finish, card_ref, action, None, lambda c: c)
            return await reply(refusal)
        clicker = (activity.from_property.name if activity.from_property else None) or user_email or "someone"
        line = f"**Marked expected** by {_plain(clicker)}: {_plain(reason)}"
        card = None
        if card_ref:
            card = await asyncio.to_thread(
                finish, card_ref, action, DONE, lambda c: _expected_marked(c, anomaly_id, line)
            )
        if card:
            await _show(activity, card)
        else:
            await reply(spend.DONE)
    except Exception as e:
        LOG.exception("Marking a spend anomaly expected from Teams failed: %s", e)
        await reply(UNABLE_TO_PROCESS_REQUEST)
    finally:
        await cache.aio.release_card_action(claim)


def _plain(text: str) -> str:
    """A person's own words, shown as written rather than as markdown."""
    for ch in ("\\", "*", "_", "[", "]", "`"):
        text = text.replace(ch, "\\" + ch)
    return " ".join(text.split())


async def _approve(common_service, activity, user_email, aad_tenant_id) -> None:
    # Imported here: actions_common imports events, which imports this module.
    from notifications_server.services.actions import validate_and_get_user_tenants
    from notifications_server.services.actions_common import UNABLE_TO_PROCESS_REQUEST, USER_NOT_FOUND_MESSAGE

    async def reply(text):
        await common_service.teams_reply(activity, text, aad_tenant_id)

    raw = activity.value.get(APPROVAL_DATA) or activity.value.get(APPROVAL_CHOICE)
    if not raw:
        return await reply(PICK_AN_OPTION)
    allowed = await asyncio.to_thread(_allowed_for, activity)
    params = verify(raw, APPROVE, allowed)
    if not (params and params.get("token") and params.get("status")):
        if expired(raw, APPROVE, allowed):
            return await reply(_branded(APPROVAL_CARD_TOO_OLD))
        LOG.warning("Rejecting a Teams approval click with invalid data")
        return await reply(UNABLE_TO_PROCESS_REQUEST)
    tenant_id = uuid.UUID(str(params["tenant_id"]))

    # The approval token is the authority to decide, as on Slack; the clicker
    # must also be a user of the workspace the approval belongs to.
    user_id, tenants = await asyncio.to_thread(validate_and_get_user_tenants, user_email)
    if not user_id or str(tenant_id) not in {str(t) for t in tenants or []}:
        return await reply(USER_NOT_FOUND_MESSAGE)

    message_id = activity.reply_to_id
    channel_id = channel_of(activity.conversation.id if activity.conversation else "")
    if not (message_id and channel_id):
        LOG.warning("Rejecting a Teams approval click that doesn't name its card")
        return await reply(UNABLE_TO_PROCESS_REQUEST)
    card_ref = (tenant_id, channel_id, message_id)
    claim = f"{tenant_id}:{message_id}:{APPROVE}"
    cache = Cache()
    # The claim covers the decision while it's recorded; once it's done, the
    # stored card refuses repeats.
    if not (await cache.aio.claim_card_action(claim, CLAIM_SECONDS)):
        return await reply(STILL_RECORDING)
    try:
        await _approve_claimed(activity, reply, card_ref, params, user_email)
    except Exception as e:
        LOG.exception("Recording a Teams approval failed: %s", e)
        await reply(APPROVAL_FAILED)
    finally:
        await cache.aio.release_card_action(claim)


async def _approve_claimed(activity, reply, card_ref, params, user_email) -> None:
    """Records the decision, once the click is checked and claimed."""
    # Imported here: actions_common imports events, which imports this module.
    from notifications_server.services.actions_common import USER_NOT_FOUND_MESSAGE

    started = await asyncio.to_thread(begin, card_ref, APPROVE, lambda c: with_status(c, "Recording your decision…"))
    if started is REFUSED:
        return await reply(APPROVAL_ANSWERED)
    if started is BUSY:
        return await reply(STILL_RECORDING)
    if started is not None:
        await _show(activity, started)

    clicker = (activity.from_property.name if activity.from_property else None) or user_email
    not_decided = None
    if auto_optimize_approval.is_auto_optimize_token(params["token"]):
        decided = await asyncio.to_thread(auto_optimize_approval.decide, params["token"], params["status"], user_email)
        if decided.settled:
            outcome = f"{clicker}: {decided.message}"
        else:
            not_decided = decided.message
    else:
        decision = await asyncio.to_thread(workflow_approval.decide, params["token"], params["status"], user_email)
        if decision is Decision.DECIDED:
            outcome = f"{clicker} chose **{_label(params['status'])}**"
        elif decision is Decision.ANSWERED:
            outcome = APPROVAL_ANSWERED
        elif decision is Decision.NOT_FOUND:
            outcome = APPROVAL_EXPIRED
        elif decision is Decision.NOT_A_USER:
            not_decided = USER_NOT_FOUND_MESSAGE
        elif decision is Decision.NO_ACCESS:
            not_decided = workflow_approval.no_access_message()
        else:
            not_decided = APPROVAL_FAILED
    if not_decided:
        card = await asyncio.to_thread(finish, card_ref, APPROVE, None, lambda c: with_status(c, None))
        if card:
            await _show(activity, card)
        return await reply(not_decided)

    card = await asyncio.to_thread(finish, card_ref, APPROVE, DONE, lambda c: with_status(without_approval(c), outcome))
    if card:
        await _show(activity, card)
    await reply(outcome)


# ------------------------------- Ask Nubi -------------------------------

_active_analyses = 0
_analyses_lock = threading.Lock()


def _analysis_claim_ttl(kickoff: bool = False) -> int:
    """Outlasts one poll (the call's timeout plus the wait between polls), so a
    live worker's claim never lapses, yet a worker that dies (e.g. in a deploy)
    frees the event within a minute or two. Refreshed before each call and each
    wait."""
    slack = settings.slack
    timeout = ANALYSIS_KICKOFF_TIMEOUT_SECONDS if kickoff else slack.event_analysis_poll_timeout_seconds
    return int(timeout + slack.event_analysis_poll_seconds + 30)


def _stamp_analysis(card_ref, text):
    """Set Ask Nubi's line on the stored card. Ask Nubi is safe to repeat, so
    it records no state that refuses a click."""
    return finish(card_ref, ASK_NUBI, None, lambda c: with_analysis_status(c, text))


async def _ask_nubi(common_service, activity, user_email, aad_tenant_id) -> None:
    # Imported here: actions_common imports events, which imports this module.
    from notifications_server.services.actions import validate_and_get_user_tenants
    from notifications_server.services.actions_common import UNABLE_TO_PROCESS_REQUEST, USER_NOT_FOUND_MESSAGE

    global _active_analyses

    async def reply(text):
        await common_service.teams_reply(activity, text, aad_tenant_id)

    raw = activity.value.get(ASK_NUBI_DATA)
    allowed = await asyncio.to_thread(_allowed_for, activity)
    params = verify(raw, ASK_NUBI, allowed) if raw else None
    if not (params and params.get("event_id") and params.get("account_id")):
        if raw and expired(raw, ASK_NUBI, allowed):
            return await reply(_branded(ASK_NUBI_CARD_TOO_OLD))
        LOG.warning("Rejecting a Teams Ask Nubi click with invalid data")
        return await reply(UNABLE_TO_PROCESS_REQUEST)
    tenant_id = uuid.UUID(str(params["tenant_id"]))

    # As on Slack, anyone in the workspace can ask: the alert is already
    # visible in this channel.
    user_id, tenants = await asyncio.to_thread(validate_and_get_user_tenants, user_email)
    if not user_id or str(tenant_id) not in {str(t) for t in tenants or []}:
        return await reply(USER_NOT_FOUND_MESSAGE)

    message_id = activity.reply_to_id
    channel_id = channel_of(activity.conversation.id if activity.conversation else "")
    if not (message_id and channel_id):
        LOG.warning("Rejecting a Teams Ask Nubi click that doesn't name its card")
        return await reply(UNABLE_TO_PROCESS_REQUEST)
    event_id = params["event_id"]
    cache = Cache()
    token = uuid.uuid4().hex
    if not (await cache.aio.claim_teams_analysis(event_id, _analysis_claim_ttl(kickoff=True), token)):
        return await reply(STILL_ANALYZING)
    with _analyses_lock:
        if _active_analyses >= settings.slack.event_analysis_max_pollers:
            busy = True
        else:
            busy = False
            _active_analyses += 1
    if busy:
        await cache.aio.release_teams_analysis(event_id, token)
        return await reply(_branded(ANALYSIS_BUSY))

    started = False
    card_ref = (tenant_id, channel_id, message_id)
    try:
        card = await asyncio.to_thread(_stamp_analysis, card_ref, "Analyzing… results will appear in this thread.")
        if card:
            await _show(activity, card)
        job = {
            "activity": activity,
            "aad_tenant_id": aad_tenant_id,
            "tenant_id": str(tenant_id),
            "user_id": user_id,
            "event_id": event_id,
            "account_id": params["account_id"],
            "card_ref": card_ref,
            "token": token,
            "deadline": time.monotonic() + settings.slack.event_analysis_max_minutes * 60,
        }
        # The analysis can run for many minutes, so it doesn't hold the inbound
        # handler's threadpool worker.
        _start_analysis(job)
        started = True
    finally:
        if not started:
            await cache.aio.release_teams_analysis(event_id, token)
            with _analyses_lock:
                _active_analyses -= 1
            await asyncio.to_thread(_clear_analysis_stamp, card_ref)


def _start_analysis(job) -> None:
    threading.Thread(target=_run_analysis, args=(job,), daemon=True, name=f"teams-analysis-{job['event_id']}").start()


def _clear_analysis_stamp(card_ref) -> None:
    """Best effort: don't leave "Analyzing…" on a card nothing is analysing."""
    try:
        _stamp_analysis(card_ref, None)
    except Exception as e:
        LOG.warning("Clearing the Teams analysis line failed: %s", e)


def _run_analysis(job) -> None:
    global _active_analyses
    try:
        asyncio.run(_analyze(job))
    except Exception as e:
        LOG.exception("Teams event analysis for %s failed: %s", job["event_id"], e)
        _clear_analysis_stamp(job["card_ref"])
    finally:
        Cache().release_teams_analysis(job["event_id"], job["token"])
        with _analyses_lock:
            _active_analyses -= 1


CHART_NOTE = "_Chart: open the investigation in {brand} to view it._"


def _charts_as_notes(text: str) -> str:
    """The text with each nb-chart block replaced by a one-line note: a Teams
    message has no chart element, and the chart's JSON spec would otherwise
    post as raw text (and use up the size limit)."""
    note = _branded(CHART_NOTE)
    return "".join(note if segment.is_chart else segment.text for segment in split_nb_chart_segments(text))


def _cut(text: str, event_id) -> str:
    """The text within WRITEUP_LIMIT bytes (Teams limits a message's size, not
    its characters), ending with a link to the rest."""
    data = text.encode()
    if len(data) <= WRITEUP_LIMIT:
        return text
    head = data[:WRITEUP_LIMIT].decode(errors="ignore").rstrip()
    if head.count("```") % 2:
        head += "\n```"  # close a cut code block, so the link isn't inside it
    from notifications_server.services.actions_common import investigation_url

    return f"{head}\n\n… [See the full analysis in {settings.urls.branding_name}]({investigation_url(event_id)})"


async def _take_result(result, progress, post, stamp, rerun, event_id) -> bool:
    """Post what a poll result newly completed. True once the analysis ended."""
    from notifications_server.services.actions_common import final_writeup, investigation_url

    sent = progress["sent"]
    statuses = result.get("task_statuses") or {}
    status = (result.get("status") or "").upper()
    failed = _branded(ANALYSIS_FAILED, url=investigation_url(event_id))
    if progress["first"] and status == "FAILED":
        # It failed before this ask: run it again rather than report that failure.
        progress["first"] = False
        reason = await rerun()
        if reason is None:
            return False
        await post(reason)
        await stamp(_branded(ANALYSIS_FAILED_LINE))
        return True
    if progress["first"] and status == "COMPLETED":
        # Finished earlier (a repeat ask, or an analysis reused for a repeat of
        # the alert): its sections are not posted one by one; the write-up
        # below goes out whole, since this job posted no investigation.
        sent.update(field for field, _ in ANALYSIS_SECTIONS)
    progress["first"] = False
    posted = progress.setdefault("posted", set())
    for field, preamble in ANALYSIS_SECTIONS:
        if field not in sent and statuses.get(field) == "COMPLETED":
            if await post(result.get(field), preamble):
                sent.add(field)
                posted.add(field)
    if statuses.get("detailed_response") == "COMPLETED":
        content, preamble = final_writeup(
            result.get("detailed_response"),
            result.get("investigation"),
            result.get("summary"),
            investigation_posted="investigation" in posted,
        )
        if await post(content, preamble):
            await stamp(f"Analyzed by {settings.urls.assistant_name}. See the thread.")
            return True
    elif status == "FAILED":
        await post(failed)
        await stamp(_branded(ANALYSIS_FAILED_LINE))
        return True
    reason = result.get("status_reason") or ""
    if status == "IN_PROGRESS" and reason.startswith("waiting") and progress.get("waiting") != reason:
        # A parked run says why it waits, in the words the event page shows.
        if await post(ANALYSIS_WAITING.format(reason=reason)):
            progress["waiting"] = reason
    return False


async def _analyze(job) -> None:
    """Poll the event analysis, post each section to the card's thread as it
    completes, then mark the card. regenerate is False, so this only reads
    llm-server's state; an analysis that had finished before the job (a repeat
    ask, or one reused for a repeat of the alert) posts the whole write-up, as
    on Slack."""
    from notifications_server import slack_app
    from notifications_server.services.actions_common import (
        analysis_refusal,
        investigation_url,
        rerun_failed_event_analysis,
    )
    from notifications_server.services.common import CommonService
    from notifications_server.services.events import Events

    activity, event_id = job["activity"], job["event_id"]
    service = CommonService(engine=sync_engine, slack_app=slack_app)
    cache = Cache()

    async def post(content, preamble=""):
        content = (content or "").strip()
        if not content:
            return True
        text = _cut(_charts_as_notes(f"{preamble}\n\n{content}" if preamble else content), event_id)
        return await service.teams_reply(activity, text, job["aad_tenant_id"])

    async def stamp(text):
        card = await asyncio.to_thread(_stamp_analysis, job["card_ref"], text)
        if card:
            await _show(activity, card)

    try:
        progress = {"sent": set(), "posted": set(), "first": True}
        failures, calls = 0, 0
        token = job["token"]

        async def rerun():
            await cache.aio.refresh_teams_analysis(event_id, _analysis_claim_ttl(kickoff=True), token)
            return await asyncio.to_thread(
                rerun_failed_event_analysis,
                event_id,
                job["account_id"],
                job["user_id"],
                job["tenant_id"],
                ANALYSIS_KICKOFF_TIMEOUT_SECONDS,
            )

        while time.monotonic() < job["deadline"]:
            kickoff = calls == 0
            await cache.aio.refresh_teams_analysis(event_id, _analysis_claim_ttl(kickoff=kickoff), token)
            timeout = (
                ANALYSIS_KICKOFF_TIMEOUT_SECONDS if kickoff else settings.slack.event_analysis_poll_timeout_seconds
            )
            calls += 1
            try:
                result = await asyncio.to_thread(
                    Events.call_event_analysis_api,
                    event_id,
                    job["account_id"],
                    job["user_id"],
                    job["tenant_id"],
                    timeout,
                )
            except Exception as e:
                refused = analysis_refusal(e)
                if refused:
                    await post(refused)
                    await stamp(_branded(ANALYSIS_FAILED_LINE))
                    return
                LOG.debug("Teams event analysis poll failed: %s", e)
                result = None
            if not isinstance(result, dict):
                # A slow start isn't a failure: the next poll finds the analysis running.
                if not kickoff:
                    failures += 1
                if failures >= ANALYSIS_MAX_POLL_FAILURES:
                    break
            else:
                failures = 0
                if await _take_result(result, progress, post, stamp, rerun, event_id):
                    return
            await cache.aio.refresh_teams_analysis(event_id, _analysis_claim_ttl(), token)
            await asyncio.sleep(settings.slack.event_analysis_poll_seconds)
        url = investigation_url(event_id)
        if failures >= ANALYSIS_MAX_POLL_FAILURES:
            await post(_branded(ANALYSIS_LOST, url=url))
            await stamp(_branded(ANALYSIS_LOST_LINE))
        else:
            await post(_branded(ANALYSIS_SLOW, url=url))
            await stamp(_branded(ANALYSIS_SLOW_LINE))
    finally:
        service.close()


# ------------------------------- feedback -------------------------------


def _post_feedback(params, tenant_id, user_id) -> bool:
    """Record the rating in api-server, as Slack's feedback does. False when it
    wasn't recorded."""
    from notifications_server.repositories.user_repository import get_llm_conversation_by_session

    with Session(sync_engine) as session:
        conversation = get_llm_conversation_by_session(session, params["session_id"])
    if not conversation:
        LOG.warning("No Nubi conversation for a Teams feedback click on session %s", params["session_id"])
        return False
    useful = bool(params["useful"])
    request = {
        "session_id": params["answer_id"],
        "module": "new-investigation",
        "question": "",
        "llm_response": "",
        "user_corrected_response": "",
        "additional_notes": "User liked the Response" if useful else "User disliked the Response",
        "conversation_id": conversation["id"],
        "cloud_account_id": params["account_id"],
        "useful": useful,
    }
    try:
        response = requests.post(
            settings.services.api_server + "/rpc/ai",
            json={
                "action": {"name": "ai_feedback_create"},
                "input": {"request": request},
                "session_variables": {"tenant_id": str(tenant_id), "user_id": str(user_id)},
            },
            headers={"X-ACTION-TOKEN": settings.action_api_server_token},
            timeout=10,
        )
    except requests.RequestException as e:
        LOG.warning("Recording Teams feedback failed: %s", e)
        return False
    if not response.ok:
        LOG.warning("api-server refused Teams feedback: %s", response.status_code)
    return response.ok


async def _feedback(common_service, activity, user_email, aad_tenant_id) -> None:
    # Imported here: actions_common imports events, which imports this module.
    from notifications_server.services.actions import validate_and_get_user_tenants
    from notifications_server.services.actions_common import UNABLE_TO_PROCESS_REQUEST, USER_NOT_FOUND_MESSAGE

    async def reply(text):
        await common_service.teams_reply(activity, text, aad_tenant_id)

    raw = activity.value.get(FEEDBACK_DATA)
    allowed = await asyncio.to_thread(_allowed_for, activity)
    params = verify(raw, FEEDBACK, allowed) if raw else None
    if not (params and params.get("answer_id") and params.get("account_id") and params.get("session_id")):
        if raw and expired(raw, FEEDBACK, allowed):
            return await reply(FEEDBACK_CARD_TOO_OLD)
        LOG.warning("Rejecting a Teams feedback click with invalid data")
        return await reply(UNABLE_TO_PROCESS_REQUEST)
    tenant_id = uuid.UUID(str(params["tenant_id"]))

    user_id, tenants = await asyncio.to_thread(validate_and_get_user_tenants, user_email)
    if not user_id or str(tenant_id) not in {str(t) for t in tenants or []}:
        return await reply(USER_NOT_FOUND_MESSAGE)

    message_id = activity.reply_to_id
    channel_id = channel_of(activity.conversation.id if activity.conversation else "")
    if not (message_id and channel_id):
        LOG.warning("Rejecting a Teams feedback click that doesn't name its card")
        return await reply(UNABLE_TO_PROCESS_REQUEST)
    card_ref = (tenant_id, channel_id, message_id)
    claim = f"{tenant_id}:{message_id}:{FEEDBACK}"
    cache = Cache()
    if not (await cache.aio.claim_card_action(claim, CLAIM_SECONDS)):
        return await reply(FEEDBACK_ALREADY)
    try:
        started = await asyncio.to_thread(begin, card_ref, FEEDBACK, lambda c: c)
        if started is REFUSED or started is BUSY:
            return await reply(FEEDBACK_ALREADY)
        if not await asyncio.to_thread(_post_feedback, params, tenant_id, user_id):
            await asyncio.to_thread(finish, card_ref, FEEDBACK, None, lambda c: c)
            return await reply(FEEDBACK_FAILED)
        clicker = (activity.from_property.name if activity.from_property else None) or user_email
        outcome = f"{'👍' if params['useful'] else '👎'} Rated by {clicker}. Thanks for the feedback."
        card = await asyncio.to_thread(
            finish, card_ref, FEEDBACK, DONE, lambda c: with_status(without_feedback(c), outcome)
        )
        if card:
            await _show(activity, card)
        else:
            await reply(outcome)
    except Exception as e:
        LOG.exception("Recording Teams feedback failed: %s", e)
        await reply(FEEDBACK_FAILED)
    finally:
        await cache.aio.release_card_action(claim)
