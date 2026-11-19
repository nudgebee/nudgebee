"""Clicks on the remediation loop's cards in an alert's Microsoft Teams thread, decided by the server as the clicker.

The same server calls as the Slack thread's buttons (services/remediation_actions.py): a structured pick into the
alert's conversation with this thread as its reply reference, the execute endpoint's manual slot, a replan with the
tab's reasons and a note, api-server's resolve, and the approval card's answer. The clicker is the NudgeBee user the
Teams rule names (member email, then the admin mapping; the caller resolves it) and must belong to the workspace the
card's signed data names; the server checks everything else. Teams has no private replies in a channel, so the
outcome or a refusal is a short reply in the thread. After a click the thread is drawn again from the server's
state."""

import asyncio
import logging
import uuid
from typing import Optional

import requests

from notifications_server.configs.settings import settings
from notifications_server.services import remediation_actions as slack_actions
from notifications_server.services import remediation_thread as rt
from notifications_server.services.cache import Cache
from notifications_server.services.ms_teams import card_actions
from notifications_server.services.ms_teams import remediation_thread as teams_thread
from notifications_server.services.ms_teams.answer_card import markdown_blocks

LOG = logging.getLogger(__name__)

ANSWER = "answer"
# The approval card's claim, and the action its stored card records.
ANSWER_ACTION = "remediation_answer"
ANSWER_CHOICES = {
    "yes": ("Approve", "Approve"),
    "no": ("Deny", "Deny"),
    "norecheck": ("Deny and re-check", "Deny"),
}

EXPIRED = "These buttons have expired; use the Remediation tab."
CANT_READ = rt.CANT_READ
NOT_A_USER = (
    "Your Microsoft Teams account doesn't match a {brand} user who can act on this alert, so nothing was recorded."
    " Ask a {brand} admin to add you, then press the button again."
)
UNREACHABLE = rt.UNREACHABLE
PICK_SENT = "Sent to {brand}. It prepares option {option} and asks for approval in this thread."
PR_SENT = "Sent to {brand}. It prepares a pull request for option {option} in this thread."
MANUAL_DONE = "Recorded: you made the change. {brand} checks whether the alert clears."
REPLAN_SENT = "Asked {brand} for other fixes. They replace these when they are ready."
RESOLVED = "Resolved. The event is closed in your name."
ANSWER_GONE = "This approval was already answered or replaced."
STILL_RECORDING = "Still recording the answer to this approval."
USE_THE_CARD = "Use Approve or Deny on the approval card above."


def _brand() -> str:
    return settings.urls.branding_name


def _clicker(activity, user_email) -> str:
    return (activity.from_property.name if activity.from_property else None) or user_email or "Someone"


# ------------------------------- the approval card -------------------------------


def approval_card(follow_up: dict, entry: dict) -> dict:
    """The card of a plan step Nubi asks to run, in an alert's Teams thread: the question, then Approve and Deny
    (Approve anyway and Deny and re-check when the investigation is newer than the plan), each opening a note and a
    Submit. Its signed data names the step it answers (the follow-up's confirmation key), so an old card can never
    approve a later step."""
    recheck = bool((follow_up.get("remediation") or {}).get("recheck"))
    choices = (
        [("yes", "Approve anyway"), ("norecheck", "Deny and re-check")]
        if recheck
        else [("yes", "Approve"), ("no", "Deny")]
    )
    hint = "Each button opens an optional note; your answer counts once you submit it."
    if recheck:
        hint = "The investigation was refreshed after these fixes. " + hint
    body = markdown_blocks(teams_thread.teams_markdown(follow_up.get("question") or ""))
    body.append({"type": "TextBlock", "text": hint, "wrap": True, "isSubtle": True, "size": "Small"})
    actions = []
    for answer, label in choices:
        params = {
            "tenant_id": entry.get("tenant_id"),
            "kind": ANSWER,
            "answer": answer,
            "agent_id": follow_up.get("agent_id"),
            "message_id": follow_up.get("message_id"),
            "key": follow_up.get("confirmationKey"),
            "account_id": entry.get("account_id"),
            "session_id": entry.get("session_id"),
        }
        submit = {
            "type": "Action.Submit",
            "title": ANSWER_CHOICES[answer][1],
            "style": "positive" if answer == "yes" else "destructive",
            "data": {
                card_actions.ACTION_KEY: teams_thread.ACTION,
                teams_thread.DATA: card_actions.sign(teams_thread.ACTION, params),
            },
        }
        note = {
            "type": "Input.Text",
            # Inputs share one namespace on a card: each answer has its own note.
            "id": f"{teams_thread.NOTE_INPUT}_{answer}",
            "label": "Note (optional)",
            "isMultiline": True,
            "maxLength": teams_thread.NOTE_LIMIT,
        }
        actions.append(
            {
                "type": "Action.ShowCard",
                "title": label,
                "card": {"type": "AdaptiveCard", "body": [note], "actions": [submit]},
            }
        )
    return teams_thread._card(body, actions)


def answered_card(card: dict, text: str) -> dict:
    """The approval card once answered: its question, the outcome, no buttons."""
    body = [b for b in card.get("body") or [] if not b.get("isSubtle")]
    body.append({"type": "TextBlock", "text": text, "wrap": True, "weight": "Bolder"})
    return {**card, "body": body, "actions": []}


def _recording(card: dict) -> dict:
    return card_actions.with_status(card, "Recording your answer…")


def _not_recorded(card: dict) -> dict:
    return card_actions.with_status(card, None)


def answer_outcome_text(answer: str, clicker: str, note: str) -> str:
    verb = "Approved" if answer == "yes" else "Denied" if answer == "no" else "Denied, re-check asked,"
    text = f"**{verb} by {clicker} in Microsoft Teams**"
    if note:
        text += f": “{note}”"
    return text


# ------------------------------- clicks -------------------------------


async def handle(common_service, activity, user_email, aad_tenant_id) -> None:
    """A click on one of the thread's remediation cards."""

    async def reply(text):
        await common_service.teams_reply(activity, text, aad_tenant_id)

    # Imported here: actions imports events, which imports card_actions, which dispatches here.
    from notifications_server.services.actions import validate_and_get_user_tenants

    raw = activity.value.get(teams_thread.DATA)
    allowed = await asyncio.to_thread(card_actions._allowed_for, activity)
    params = card_actions.verify(raw, teams_thread.ACTION, allowed) if raw else None
    if not params:
        if raw and card_actions.expired(raw, teams_thread.ACTION, allowed):
            return await reply(EXPIRED)
        LOG.warning("Rejecting a Teams remediation click with invalid data")
        return await reply(CANT_READ)
    tenant_id = str(params["tenant_id"])
    user_id, tenants = await asyncio.to_thread(validate_and_get_user_tenants, user_email)
    if not user_id or tenant_id not in {str(t) for t in tenants or []}:
        return await reply(NOT_A_USER.format(brand=_brand()))
    click = Click(activity, params, user_id, user_email, aad_tenant_id)
    kind = str(params.get("kind") or "")
    if kind == ANSWER:
        return await _answer(click, reply)
    handler = {
        "pick": _pick,
        "pr": _pick,
        "manual": _manual,
        "other": _replan,
        "resolve": _resolve,
        "plan": _ask,
        "recheck": _ask,
    }.get(kind)
    if handler is None:
        LOG.warning("Teams remediation click with an unknown kind %r", kind)
        return await reply(CANT_READ)
    text = await asyncio.to_thread(handler, click)
    if text:
        await reply(text)


class Click:
    """What a click on a remediation card carries, and who made it."""

    def __init__(self, activity, params: dict, user_id: str, user_email: str, aad_tenant_id):
        self.activity = activity
        self.params = params
        self.tenant_id = str(params.get("tenant_id"))
        self.user_id = user_id
        self.clicker = _clicker(activity, user_email)
        self.aad_tenant_id = aad_tenant_id
        self.conversation_id = activity.conversation.id if activity.conversation else ""
        self.message_id = activity.reply_to_id
        value = activity.value if isinstance(activity.value, dict) else {}
        note = value.get(f"{teams_thread.NOTE_INPUT}_{params.get('answer')}") or value.get(teams_thread.NOTE_INPUT)
        self.note = str(note or "").strip()[: teams_thread.NOTE_LIMIT]
        reasons = value.get(teams_thread.REASONS_INPUT) or ""
        self.reasons = [r for r in str(reasons).split(",") if r in teams_thread.REPLAN_REASONS]


def _headers(click: Click) -> dict:
    return slack_actions._llm_headers(click.tenant_id, click.user_id)


def _refusal(response) -> str:
    message = slack_actions._error_message(response)
    if response.status_code == 403:
        return f"You can't do that: {message or 'it needs write access on this account'}."
    return f"Not done: {message or 'the request was refused'}"


def _resync(click: Click, account_id, event_id) -> None:
    slack_actions.resync(click.tenant_id, account_id, event_id, click.user_id)


def _plan(click: Click):
    parsed = slack_actions.parse_plan_token(click.params.get("token"))
    option = click.params.get("option")
    if not parsed or parsed[0] != click.tenant_id or not isinstance(option, int) or option < 1:
        return None, None
    return parsed, option


def _pick(click: Click) -> Optional[str]:
    """Use this fix / Raise a PR: a structured pick into the alert's conversation, answered in this thread."""
    parsed, option = _plan(click)
    if not parsed:
        return CANT_READ
    tenant_id, account_id, event_id, plan_version = parsed
    kind = "pr" if click.params.get("kind") == "pr" else "run"
    session_id = teams_thread.EVENT_SESSION_PREFIX + (click.params.get("fp") or event_id)
    payload = {
        "query": f"Go with option {option}.",
        "account_id": account_id,
        "user_id": click.user_id,
        "session_id": session_id,
        "source": "InstantNotification",
        "platform": teams_thread.PLATFORM,
        "async": True,
        "reply_ref": teams_thread.reply_ref_of(click.conversation_id),
        "remediation_pick": {"event_id": event_id, "plan_version": plan_version, "option": option, "kind": kind},
    }
    try:
        response = requests.post(
            settings.services.llm_server + slack_actions.CHAT_PATH,
            headers=_headers(click),
            json=payload,
            timeout=slack_actions.HTTP_TIMEOUT,
        )
    except requests.RequestException as e:
        LOG.warning("Teams remediation pick: llm-server unreachable: %s", e)
        return UNREACHABLE.format(brand=_brand())
    if response.status_code != 202:
        _resync(click, account_id, event_id)
        return _refusal(response)
    # Taken: the approval it leads to comes back to this thread (the reply reference) as the approval card.
    entry = teams_thread.alert_entry(
        tenant_id, click.conversation_id, user_id=click.user_id, teams_id=click.aad_tenant_id, text=payload["query"]
    )
    if entry is not None:
        entry["session_id"] = session_id
        Cache().cache_event_entry(click.conversation_id, entry)
    sent = PR_SENT if kind == "pr" else PICK_SENT
    return sent.format(brand=_brand(), option=option)


def _manual(click: Click) -> Optional[str]:
    """Mark done: the execute endpoint's manual slot, a record (nothing runs)."""
    parsed, option = _plan(click)
    if not parsed:
        return CANT_READ
    tenant_id, account_id, event_id, plan_version = parsed
    request = {
        "account_id": account_id,
        "event_id": event_id,
        "step": option - 1,
        "slot": "manual",
        "plan_version": plan_version,
        "source": teams_thread.PLATFORM,
    }
    try:
        response = requests.post(
            settings.services.llm_server + rt.EXECUTE_PATH,
            headers=_headers(click),
            json={"input": {"request": request}},
            timeout=slack_actions.HTTP_TIMEOUT,
        )
    except requests.RequestException as e:
        LOG.warning("Teams remediation manual: llm-server unreachable: %s", e)
        return UNREACHABLE.format(brand=_brand())
    _resync(click, account_id, event_id)
    if response.status_code != 200:
        return _refusal(response)
    return MANUAL_DONE.format(brand=_brand())


def _replan(click: Click) -> Optional[str]:
    """Other fixes…: a replan with the tab's reasons and the note, both from the card's inputs."""
    parsed = slack_actions.parse_plan_token(click.params.get("token"))
    if not parsed or parsed[0] != click.tenant_id:
        return CANT_READ
    tenant_id, account_id, event_id, _ = parsed
    if not (click.reasons or click.note):
        return "Pick a reason or write a note, then press Ask for other fixes."
    request = {
        "account_id": account_id,
        "event_id": event_id,
        "mode": "replan",
        "reasons": click.reasons,
        "note": click.note,
    }
    try:
        response = requests.post(
            settings.services.llm_server + slack_actions.PLAN_PATH,
            headers=_headers(click),
            json={"input": {"request": request}},
            timeout=slack_actions.HTTP_TIMEOUT,
        )
    except requests.RequestException as e:
        LOG.warning("Teams remediation replan: llm-server unreachable: %s", e)
        return UNREACHABLE.format(brand=_brand())
    _resync(click, account_id, event_id)
    if response.status_code >= 300:
        return f"Not asked: {slack_actions._error_message(response) or 'the request was refused'}"
    return REPLAN_SENT.format(brand=_brand())


def _ask(click: Click) -> Optional[str]:
    """Prepare the fix (no fixes yet) or Prepare new fixes (out of date): the tab's plan or re-check request."""
    parsed = slack_actions.parse_plan_token(click.params.get("token"))
    if not parsed or parsed[0] != click.tenant_id:
        return CANT_READ
    tenant_id, account_id, event_id, _ = parsed
    request = {"account_id": account_id, "event_id": event_id, "mode": slack_actions.ASK_MODES[click.params["kind"]]}
    try:
        response = requests.post(
            settings.services.llm_server + slack_actions.PLAN_PATH,
            headers=_headers(click),
            json={"input": {"request": request}},
            timeout=slack_actions.HTTP_TIMEOUT,
        )
    except requests.RequestException as e:
        LOG.warning("Teams remediation ask: llm-server unreachable: %s", e)
        return UNREACHABLE.format(brand=_brand())
    _resync(click, account_id, event_id)
    if response.status_code >= 300:
        return f"Not asked: {slack_actions._error_message(response) or 'the request was refused'}"
    return slack_actions.ASK_SENT.format(brand=_brand())


def _resolve(click: Click) -> Optional[str]:
    """Resolve: api-server's events_apply_remediation_resolve, as the clicker."""
    parsed = slack_actions.parse_run_token(click.params.get("token"))
    if not parsed or parsed[0] != click.tenant_id:
        return CANT_READ
    tenant_id, account_id, event_id, run_id = parsed
    try:
        response = requests.post(
            settings.services.api_server + slack_actions.TRIAGE_PATH,
            json={
                "action": {"name": slack_actions.RESOLVE_ACTION},
                "input": {"account_id": account_id, "event_id": event_id, "run_id": run_id},
                "session_variables": {"tenant_id": tenant_id, "user_id": click.user_id},
            },
            headers={"X-ACTION-TOKEN": settings.action_api_server_token},
            timeout=slack_actions.HTTP_TIMEOUT,
        )
    except requests.RequestException as e:
        LOG.warning("Teams remediation resolve: api-server unreachable: %s", e)
        return UNREACHABLE.format(brand=_brand())
    _resync(click, account_id, event_id)
    if response.status_code == 409:
        reason = slack_actions._error_message(response) or "the alert changed since"
        return f"This fix can't be confirmed any more: {reason}"
    if response.status_code != 200:
        return _refusal(response)
    return RESOLVED


# ------------------------------- the approval card's answer -------------------------------


async def _answer(click: Click, reply) -> None:
    """Approve or Deny on the approval card: the card is claimed first, llm-server takes the answer only while the
    agent still waits on the step the card names (expected_confirmation_key), and the card says who answered only
    once it was taken. Only a 409 (no longer waiting on that step) takes the buttons away; any other failure leaves
    them, so a waiting approval stays answerable here."""
    params = click.params
    answer = params.get("answer")
    if answer not in ANSWER_CHOICES or not (params.get("agent_id") and params.get("key") and params.get("session_id")):
        return await reply(CANT_READ)
    channel = card_actions.channel_of(click.conversation_id)
    if not (click.message_id and channel):
        return await reply(CANT_READ)
    card_ref = (uuid.UUID(click.tenant_id), channel, click.message_id)
    claim = f"{click.tenant_id}:{click.message_id}:{ANSWER_ACTION}"
    cache = Cache()
    if not await cache.aio.claim_card_action(claim, card_actions.CLAIM_SECONDS):
        return await reply(STILL_RECORDING)
    try:
        started = await asyncio.to_thread(card_actions.begin, card_ref, ANSWER_ACTION, _recording)
        if started is card_actions.REFUSED:
            return await reply(ANSWER_GONE)
        if started is card_actions.BUSY:
            return await reply(STILL_RECORDING)
        if started is not None:
            await card_actions._show(click.activity, started)
        status, message = await asyncio.to_thread(_send_answer, click, answer)
        if status is not None and 200 <= status < 300:
            outcome = answer_outcome_text(answer, click.clicker, click.note)
            card = await asyncio.to_thread(
                card_actions.finish, card_ref, ANSWER_ACTION, card_actions.DONE, lambda c: answered_card(c, outcome)
            )
            await cache.aio.remove_event_keys(click.conversation_id, ["agent_id", "message_id"])
        elif status == 409:
            outcome = ANSWER_GONE
            card = await asyncio.to_thread(
                card_actions.finish, card_ref, ANSWER_ACTION, card_actions.DONE, lambda c: answered_card(c, outcome)
            )
            await cache.aio.remove_event_keys(click.conversation_id, ["agent_id", "message_id"])
        else:
            outcome = message
            card = await asyncio.to_thread(card_actions.finish, card_ref, ANSWER_ACTION, None, _not_recorded)
        if card:
            await card_actions._show(click.activity, card)
        if outcome != answer_outcome_text(answer, click.clicker, click.note):
            await reply(outcome)
    except Exception as e:
        LOG.exception("Recording a Teams remediation answer failed: %s", e)
        await reply(card_actions.APPROVAL_FAILED)
    finally:
        await cache.aio.release_card_action(claim)


def _send_answer(click: Click, answer: str):
    """The follow-up answer through the chat path, which checks the step: (HTTP status or None, text to show)."""
    params = click.params
    payload = {
        # Deny and re-check sends a plain "no": the server queues the re-check when the investigation is newer.
        "query": "yes" if answer == "yes" else "no",
        "account_id": params.get("account_id"),
        "user_id": click.user_id,
        "session_id": params.get("session_id"),
        "source": "InstantNotification",
        "platform": teams_thread.PLATFORM,
        "async": True,
        "agent_id": params.get("agent_id"),
        "message_id": params.get("message_id"),
        "expected_confirmation_key": params.get("key"),
        "reply_ref": teams_thread.reply_ref_of(click.conversation_id),
    }
    if click.note:
        payload["reason"] = click.note
    try:
        response = requests.post(
            settings.services.llm_server + slack_actions.CHAT_PATH,
            headers=_headers(click),
            json=payload,
            timeout=slack_actions.HTTP_TIMEOUT,
        )
    except requests.RequestException as e:
        LOG.warning("Teams remediation answer: llm-server unreachable: %s", e)
        return None, UNREACHABLE.format(brand=_brand())
    if 200 <= response.status_code < 300 or response.status_code == 409:
        return response.status_code, ""
    return response.status_code, _refusal(response)


def is_remediation_click(activity) -> bool:
    value = activity.value if isinstance(activity.value, dict) else {}
    return value.get(card_actions.ACTION_KEY) == teams_thread.ACTION


def store_approval_card(entry: dict, conversation_id: str, message_id: str, card: dict) -> None:
    """Store a posted approval card, so its click can claim and update it."""
    from notifications_server.services import delivery_records

    row = card_actions.card_row(
        rt._uuid(entry.get("tenant_id")),
        rt._uuid(entry.get("account_id")),
        None,
        conversation_id,
        message_id,
        card,
        "remediation",
    )
    if row is None:
        return
    row.id = uuid.uuid4()
    try:
        card_actions.store(delivery_records.fill(row))
    except Exception as e:
        LOG.warning("Storing a Teams approval card %s failed; its buttons won't record: %s", message_id, e)


def followup_card_needed(follow_up: dict, entry: Optional[dict]) -> bool:
    """Whether a follow-up is a plan step's approval asked in an alert's Teams thread."""
    key = str((follow_up or {}).get("confirmationKey") or "")
    return bool(entry and entry.get("alert_thread") and key.startswith("run_step:"))
