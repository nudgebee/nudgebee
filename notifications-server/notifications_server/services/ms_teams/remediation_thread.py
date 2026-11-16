"""The remediation loop in an alert's Microsoft Teams thread: the same posts llm-server draws for the Slack thread
(services/remediation_thread.py), each as an Adaptive Card replied under the alert's card.

Each keyed post is one card, posted once and edited in place. Its marker row (``remediation-teams-msg:<fingerprint>:
<key>``) keeps the Teams message id, the content hash and the state_seq that drew it; the hash is over the card
before its buttons are signed, so an unchanged state doesn't edit the message. Teams has its own claim and waiting
rows, so a slow or broken Teams thread never holds back the Slack one. Every button carries signed data
(card_actions.sign) naming the plan or run token and what was clicked; the click is decided by the server as the
clicker (ms_teams/remediation_actions.py)."""

import hashlib
import json
import logging
import re
import time
import uuid
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from typing import Callable, List, Optional

from sqlalchemy import and_, or_
from sqlalchemy.exc import IntegrityError
from sqlalchemy.orm import Session

from notifications_server.configs.settings import settings
from notifications_server.models.models import SentNotifications
from notifications_server.services import delivery_records
from notifications_server.services import remediation_thread as rt
from notifications_server.services.cache import Cache
from notifications_server.services.ms_teams import card_actions
from notifications_server.services.ms_teams.answer_card import markdown_blocks
from notifications_server.services.ms_teams.bot_sender import (
    ChannelNotInTeamError,
    TeamRef,
    TeamsBotError,
    card_activity,
    get_sender,
    load_teams,
    thread_conversation_id,
)
from notifications_server.utils.datetime_utils import utc_now

LOG = logging.getLogger(__name__)

PLATFORM = "ms_teams"
MESSAGE_PREFIX = "remediation-teams-msg:"
PENDING_PREFIX = "remediation-teams-pending:"
# The card action every remediation button names, and the field its signed data rides in.
ACTION = card_actions.REMEDIATION
DATA = "nb_remediation"
# The inputs of Other fixes… and of the approval card's note.
REASONS_INPUT = "nb_remediation_reasons"
NOTE_INPUT = "nb_remediation_note"
NOTE_LIMIT = 500
# Teams answers that mean the message or the thread is gone for good.
GONE_STATUSES = {403, 404}
SLACK_LINK = re.compile(r"<(https?://[^|>\s]+)\|([^>]+)>")
# The Slack-thread outcomes, worst first: the result of a send to both threads is the worse of the two.
ORDER = ("busy", "failed", "stale", "pending", "posted", "already")


def worst(*outcomes) -> str:
    known = [o for o in outcomes if o in ORDER]
    return min(known, key=ORDER.index) if known else "already"


def thread_claim(tenant_id, fingerprint) -> str:
    """One send at a time per Teams thread; Slack's claim is separate, so neither waits on the other."""
    return rt.thread_claim(tenant_id, fingerprint) + ":" + PLATFORM


def message_marker(fingerprint, key) -> str:
    return f"{MESSAGE_PREFIX}{fingerprint}:{key}"


def investigation_url(event_id) -> str:
    return f"{settings.base_url}/investigate?id={event_id}"


# ------------------------------- the alert's thread -------------------------------


@dataclass
class Thread:
    """An alert's Teams thread: the card it hangs off and the team that card was posted in."""

    team: TeamRef
    channel: str
    root: str
    channel_name: Optional[str] = None

    @property
    def conversation_id(self) -> str:
        return thread_conversation_id(self.channel, self.root)


def latest_teams_post(session, fingerprint, tenant_id, account_id=None):
    """The newest Teams card an alert was posted as, the alert's thread, or None."""
    query = session.query(SentNotifications).filter(
        SentNotifications.fingerprint == fingerprint,
        SentNotifications.tenant_id == tenant_id,
        or_(
            delivery_records.first_post(PLATFORM),
            and_(
                delivery_records.written_before_delivery_columns(),
                SentNotifications.teams_message_id.isnot(None),
                SentNotifications.teams_metadata.isnot(None),
            ),
        ),
    )
    if account_id:
        query = query.filter(SentNotifications.account_id == account_id)
    return query.order_by(SentNotifications.created_at.desc()).first()


def _team_of(session, tenant_id, aad_group_id) -> Optional[TeamRef]:
    if not aad_group_id:
        return None
    return next((t for t in load_teams(session, tenant_id) if t.aad_group_id == aad_group_id), None)


def has_teams(session, tenant_id) -> bool:
    """Whether the tenant has a Teams team bound: only then can an alert of it be posted to Teams. One that can't be
    read counts as none, so the Slack thread's answer is never held back by it."""
    try:
        return bool(load_teams(session, tenant_id))
    except Exception:
        LOG.warning("remediation teams thread: the teams of %s were not read", tenant_id, exc_info=True)
        session.rollback()
        return False


def wanted(req: rt.Posts) -> bool:
    """Whether a send may have a Teams thread to draw: keyed, for a tenant with a Teams team. Checked before the send
    goes to the Teams pool, so a tenant without Teams never waits on it."""
    if not any(p.key for p in req.posts):
        return False
    with Session(rt.sync_engine) as session:
        return has_teams(session, rt._uuid(req.tenant_id))


# ------------------------------- the cards -------------------------------


def teams_markdown(text) -> str:
    """llm-server's markdown with its Slack-style links (<url|label>) as markdown links."""
    return SLACK_LINK.sub(lambda m: f"[{m.group(2)}]({m.group(1)})", str(text or ""))


def _signed(signer: Callable[[dict], str], params: dict) -> dict:
    return {card_actions.ACTION_KEY: ACTION, DATA: signer({k: v for k, v in params.items() if v is not None})}


def _params(button: rt.Button, post: rt.Post, req: rt.Posts) -> dict:
    return {
        "tenant_id": req.tenant_id,
        "kind": button.kind,
        "option": button.option,
        "run_id": button.run_id,
        "token": post.token,
        "fp": req.main_fingerprint or req.fingerprint or None,
    }


def _other_fixes(button: rt.Button, post: rt.Post, req: rt.Posts, signer) -> dict:
    return {
        "type": "Action.ShowCard",
        "title": button.label,
        "card": {
            "type": "AdaptiveCard",
            "body": [
                {
                    "type": "Input.ChoiceSet",
                    "id": REASONS_INPUT,
                    "label": "What's wrong with these fixes?",
                    "isMultiSelect": True,
                    "style": "expanded",
                    "choices": [{"title": r, "value": r} for r in REPLAN_REASONS],
                },
                {
                    "type": "Input.Text",
                    "id": NOTE_INPUT,
                    "label": "Note",
                    "placeholder": "Pick a reason or write a note.",
                    "isMultiline": True,
                    "maxLength": NOTE_LIMIT,
                },
            ],
            "actions": [
                {
                    "type": "Action.Submit",
                    "title": "Ask for other fixes",
                    "data": _signed(signer, _params(button, post, req)),
                }
            ],
        },
    }


def _action(button: rt.Button, post: rt.Post, req: rt.Posts, signer) -> dict:
    if button.kind == "link" or button.url:
        return {"type": "Action.OpenUrl", "title": button.label, "url": button.url or investigation_url(req.event_id)}
    if button.kind == "other":
        return _other_fixes(button, post, req, signer)
    action = {"type": "Action.Submit", "title": button.label, "data": _signed(signer, _params(button, post, req))}
    if button.style == "primary":
        action["style"] = "positive"
    elif button.style == "danger":
        action["style"] = "destructive"
    return action


def _card(body: List[dict], actions: List[dict]) -> dict:
    return {
        "type": "AdaptiveCard",
        "$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
        "version": "1.5",
        "msteams": {"width": "Full"},
        "body": body,
        "actions": actions,
    }


def _section(section: rt.Section, post, req, signer) -> dict:
    items = markdown_blocks(teams_markdown(section.text))
    if section.button:
        items.append({"type": "ActionSet", "actions": [_action(section.button, post, req, signer)]})
    return {"type": "Container", "separator": True, "spacing": "Medium", "items": items}


def _status(text) -> dict:
    return {"type": "TextBlock", "text": teams_markdown(text), "wrap": True, "isSubtle": True, "size": "Small"}


def render(post: rt.Post, req: rt.Posts, signer: Callable[[dict], str]) -> dict:
    """A post as an Adaptive Card: its text, one container per section with its button, its status line and its
    buttons. A card over Teams' size cap loses sections from the end, then text, for a link to the Remediation tab."""
    head = markdown_blocks(teams_markdown(post.text))
    sections = [_section(s, post, req, signer) for s in post.sections or []]
    footer = [_status(post.status)] if post.status else []
    actions = [_action(b, post, req, signer) for b in post.buttons or []]
    card = _card(head + sections + footer, actions)
    if card_actions.fits(card):
        return card
    more = _status(f"More is on the Remediation tab: [open it]({investigation_url(req.event_id)}).")
    while sections:
        sections.pop()
        card = _card(head + sections + [more] + footer, actions)
        if card_actions.fits(card):
            return card
    text = teams_markdown(post.text)
    while len(text) > 200:
        text = text[: len(text) // 2] + "…"
        card = _card(markdown_blocks(text) + [more] + footer, actions)
        if card_actions.fits(card):
            return card
    return _card([more] + footer, actions)


def _unsigned(params: dict) -> str:
    return json.dumps(params, sort_keys=True)


def content_hash(post: rt.Post, req: rt.Posts) -> str:
    """The hash of a post's card before its buttons are signed: a signature carries the time, so hashing the signed
    card would edit every message on every send."""
    body = json.dumps(render(post, req, _unsigned), sort_keys=True, separators=(",", ":"))
    return hashlib.sha256(body.encode()).hexdigest()


def signed_card(post: rt.Post, req: rt.Posts) -> dict:
    return render(post, req, lambda params: card_actions.sign(ACTION, params))


# The tab's replan reasons, in its order (as Slack's modal offers them).
REPLAN_REASONS = [
    "Different cause",
    "Too risky",
    "Needs a change window",
    "We fix this another way",
    "Add a step",
    "Already done",
]


# ------------------------------- delivering -------------------------------


def deliver(req: rt.Posts) -> str:
    """Draw req's keyed posts in the alert's Teams thread: "posted", "already" (nothing changed, or the alert is not
    in Teams), "pending" (not posted to Teams yet: kept for when it is), "stale", "busy" or "failed"."""
    if not any(p.key for p in req.posts):
        return "already"  # unkeyed sends are the legacy step messages, never drawn in Teams
    tenant = rt._uuid(req.tenant_id)
    with Session(rt.sync_engine) as session:
        row = latest_teams_post(session, req.fingerprint, tenant, rt._uuid(req.account_id))
        if row is None:
            if has_teams(session, tenant):
                _store_pending(session, req)
                return "pending"
            return "already"
        channel = row.destination or card_actions.channel_of(row.teams_channel_id or "")
        root = row.message_id or row.teams_message_id
        team = _team_of(session, tenant, row.team_id)
        channel_name = row.destination_name
    if team is None or not (channel and root):
        LOG.info("remediation teams thread for %s: its team is no longer connected", req.event_id)
        return "already"  # lasting: nothing to retry
    thread = Thread(team=team, channel=channel, root=root, channel_name=channel_name)
    try:
        get_sender().check_channel(team, channel)
    except ChannelNotInTeamError:
        LOG.info("remediation teams thread for %s: its channel is not the team's any more", req.event_id)
        return "already"
    except TeamsBotError as e:
        LOG.warning("remediation teams thread for %s: the channel was not checked: %s", req.event_id, e)
        return "failed"
    cache = Cache()
    claim = thread_claim(req.tenant_id, req.fingerprint)
    token = cache.claim_owned(claim, rt.CLAIM_SECONDS)
    if token is None:
        if req.state_seq is not None:
            with Session(rt.sync_engine) as session:
                _store_pending(session, req)
        return "busy"
    try:
        outcome = _deliver_keyed(req, thread)
        _drain_newer_state(req, thread)
        return outcome
    finally:
        cache.release_owned(claim, token)


def _deliver_keyed(req: rt.Posts, thread: Thread) -> str:
    tenant = rt._uuid(req.tenant_id)
    keys = [message_marker(req.fingerprint, p.key) for p in req.posts if p.key]
    with Session(rt.sync_engine) as session:
        markers = {
            row.fingerprint: (row.id, row.message_id, rt._marker_state(row), row.created_at)
            for row in session.query(SentNotifications)
            .filter(SentNotifications.tenant_id == tenant, SentNotifications.fingerprint.in_(keys))
            .filter(SentNotifications.kind == delivery_records.REMEDIATION_MARKER)
            .all()
        }
        if req.state_seq is not None and any(
            int(state.get("state_seq") or 0) > req.state_seq for _, _, state, _ in markers.values()
        ):
            return "stale"
        rt._note_episode(session, req, thread.team.aad_group_id)
    sent = delivery_records.Dispatch(
        tenant_id=tenant,
        kind=delivery_records.REMEDIATION,
        account_id=rt._uuid(req.account_id),
        fingerprint=req.fingerprint or None,
        event_id=delivery_records.as_uuid(req.event_id),
    )
    rows = []
    tried = went = 0
    for post in req.posts:
        if not post.key:
            continue
        marker = message_marker(req.fingerprint, post.key)
        digest = content_hash(post, req)
        found = markers.get(marker)
        if found is None:
            if post.only_if_posted:
                continue
            marker_id = uuid.uuid4()
            try:
                with Session(rt.sync_engine) as session:
                    session.add(
                        SentNotifications(
                            id=marker_id,
                            created_at=utc_now(),
                            tenant_id=tenant,
                            account_id=rt._uuid(req.account_id),
                            fingerprint=marker,
                            kind=delivery_records.REMEDIATION_MARKER,
                            platform=PLATFORM,
                            team_id=thread.team.aad_group_id,
                            slack_metadata=json.dumps({"state_seq": req.state_seq}),
                        )
                    )
                    session.commit()
            except IntegrityError:
                return "busy"
            tried += 1
            message_id = _post(thread, post, req, sent, rows)
            if message_id is None:
                with Session(rt.sync_engine) as session:
                    session.query(SentNotifications).filter_by(id=marker_id).delete()
                    session.commit()
                continue
            went += 1
            _save_marker(marker_id, message_id, thread, req.state_seq, digest)
            continue
        marker_id, message_id, state, created_at = found
        if not message_id and created_at and created_at > utc_now() - timedelta(seconds=rt.CLAIM_SECONDS):
            return "busy"
        if not post.edit and message_id:
            continue
        if message_id and state.get("hash") == digest:
            if req.state_seq is not None and state.get("state_seq") != req.state_seq:
                _save_marker(marker_id, message_id, thread, req.state_seq, digest)
            continue
        tried += 1
        new_id = _edit(thread, message_id, post, req, sent, rows)
        if new_id is None:
            continue
        went += 1
        _save_marker(marker_id, new_id, thread, req.state_seq, digest)
    for row in rows:
        row.destination_name = thread.channel_name
    delivery_records.record_sync(rows, engine=rt.sync_engine)
    if tried and not went:
        return "failed"
    return "posted" if went else "already"


def _save_marker(marker_id, message_id, thread: Thread, state_seq, digest) -> None:
    with Session(rt.sync_engine) as session:
        row = session.get(SentNotifications, marker_id)
        if row is None:
            return
        row.message_id, row.destination, row.thread_id = message_id, thread.channel, thread.root
        row.slack_metadata = json.dumps({"state_seq": state_seq, "hash": digest})
        session.commit()


def _record(rows, sent, thread: Thread, post: rt.Post, message_id=None, error: Optional[TeamsBotError] = None):
    try:
        columns = {
            "platform": PLATFORM,
            "team_id": thread.team.aad_group_id,
            "destination": thread.channel,
            "thread_id": thread.root,
            "title": delivery_records.title_of(delivery_records.AUTOMATION, {"message": post.text}),
        }
        if error is None:
            rows.append(delivery_records.new_row(sent, delivery_records.SENT, message_id=message_id, **columns))
        else:
            rows.append(
                delivery_records.new_row(
                    sent, delivery_records.FAILED, reason=str(error), error_code=str(error.status or ""), **columns
                )
            )
    except Exception:
        LOG.warning("Recording a remediation Teams post failed", exc_info=True)


def _post(thread: Thread, post: rt.Post, req: rt.Posts, sent, rows) -> Optional[str]:
    """Posts one card in the thread; its message id, or None when Teams took none of it."""
    try:
        message_id = get_sender().send(
            thread.team.service_url, thread.conversation_id, card_activity(signed_card(post, req))
        )
    except TeamsBotError as e:
        LOG.warning("remediation teams thread for %s: a post failed: %s", req.event_id, e)
        _record(rows, sent, thread, post, error=e)
        return None
    _record(rows, sent, thread, post, message_id=message_id)
    return message_id or None


def _edit(thread: Thread, message_id, post: rt.Post, req: rt.Posts, sent, rows) -> Optional[str]:
    """Edits one card in place; a message Teams no longer has is posted again. Its message id after, or None."""
    if not message_id:
        return _post(thread, post, req, sent, rows)
    try:
        get_sender().update(
            thread.team.service_url, thread.conversation_id, message_id, card_activity(signed_card(post, req))
        )
        return message_id
    except TeamsBotError as e:
        if e.status in GONE_STATUSES:
            LOG.info("remediation teams thread for %s: message %s is gone, posting it again", req.event_id, message_id)
            return _post(thread, post, req, sent, rows)
        LOG.warning("remediation teams thread for %s: an edit failed: %s", req.event_id, e)
        return None


# ------------------------------- waiting for the thread -------------------------------


def _pending_key(req: rt.Posts) -> str:
    """The waiting row of a send: one for the thread's newest state, and one per follow-up report (a send without a
    state number), each replaced by the next send of its kind."""
    if req.state_seq is not None:
        return f"{PENDING_PREFIX}{req.fingerprint}:{rt.STATE_PENDING}"
    key = next((p.key for p in req.posts if p.key), "")
    return f"{PENDING_PREFIX}{req.fingerprint}:{key}"


def _store_pending(session, req: rt.Posts) -> None:
    """Keep req until the alert is posted to Teams. Its waiting time counts from this send: in Teams, waiting is the
    normal case for an alert not posted there yet, so an alert posted to Teams a day after its first send still gets
    its newest state."""
    tenant = rt._uuid(req.tenant_id)
    fingerprint = _pending_key(req)
    queued = req.model_copy(update={"queued_at": time.time()}).model_dump_json()
    row = (
        session.query(SentNotifications)
        .filter_by(tenant_id=tenant, fingerprint=fingerprint)
        .filter(delivery_records.of_kind(delivery_records.REMEDIATION_PENDING))
        .first()
    )
    if row is not None:
        if req.state_seq is not None:
            try:
                waiting = rt.Posts.model_validate_json(row.slack_metadata or "{}")
            except ValueError:
                waiting = None
            if waiting is not None and (waiting.state_seq or 0) > req.state_seq:
                return  # a newer state already waits
        row.slack_metadata = queued
        session.commit()
        return
    session.add(
        SentNotifications(
            id=uuid.uuid4(),
            created_at=utc_now(),
            tenant_id=tenant,
            account_id=rt._uuid(req.account_id),
            fingerprint=fingerprint,
            kind=delivery_records.REMEDIATION_PENDING,
            platform=PLATFORM,
            status=delivery_records.PENDING,
            slack_metadata=queued,
        )
    )
    try:
        session.commit()
    except IntegrityError:
        session.rollback()


def _take_newer_state(tenant_id, fingerprint, shown_seq) -> Optional[rt.Posts]:
    """Takes the thread's waiting state send when it is newer than shown_seq; one no newer is dropped."""
    with Session(rt.sync_engine) as session:
        row = (
            session.query(SentNotifications)
            .filter_by(tenant_id=rt._uuid(tenant_id), fingerprint=f"{PENDING_PREFIX}{fingerprint}:{rt.STATE_PENDING}")
            .filter(delivery_records.of_kind(delivery_records.REMEDIATION_PENDING))
            .first()
        )
        if row is None:
            return None
        try:
            waiting = rt.Posts.model_validate_json(row.slack_metadata or "{}")
        except ValueError:
            waiting = None
        session.delete(row)
        session.commit()
    if waiting is None or waiting.state_seq is None or (shown_seq is not None and waiting.state_seq <= shown_seq):
        return None
    return waiting


def _drain_newer_state(req: rt.Posts, thread: Thread) -> None:
    """Under the claim, after req: draws the newer states that waited while it was posting."""
    shown = req.state_seq
    for _ in range(rt.DRAIN_LIMIT):
        newer = _take_newer_state(req.tenant_id, req.fingerprint, shown)
        if newer is None:
            return
        try:
            _deliver_keyed(newer, thread)
        except Exception:
            LOG.warning("remediation teams thread for %s: a newer state was not drawn", req.event_id, exc_info=True)
            with Session(rt.sync_engine) as session:
                _store_pending(session, newer)
            return
        shown = newer.state_seq


def flush_pending(tenant_id, fingerprint) -> int:
    """Draw the sends that waited for this alert's Teams card, in the Teams thread only. A row is kept unless its
    send went in, changed nothing, or waited too long. Returns how many were posted."""
    if not (tenant_id and fingerprint):
        return 0
    with Session(rt.sync_engine) as session:
        if not rt.loop_on(session, tenant_id):
            return 0
        waiting = (
            session.query(SentNotifications)
            .filter(
                SentNotifications.tenant_id == rt._uuid(tenant_id),
                SentNotifications.fingerprint.startswith(f"{PENDING_PREFIX}{fingerprint}:", autoescape=True),
                delivery_records.of_kind(delivery_records.REMEDIATION_PENDING),
            )
            .order_by(SentNotifications.created_at)
            .all()
        )
        sends = [(row.id, row.slack_metadata, row.created_at) for row in waiting]
    posted = 0
    oldest = utc_now() - rt.PENDING_LIFETIME
    for row_id, meta, created_at in sends:
        try:
            req = rt.Posts.model_validate_json(meta or "{}")
            queued_at = req.queued_at or created_at.replace(tzinfo=timezone.utc).timestamp()
            expired = datetime.fromtimestamp(queued_at, timezone.utc).replace(tzinfo=None) < oldest
            outcome = "expired" if expired else deliver(req)
        except Exception as e:
            LOG.warning("remediation teams thread for %s: a waiting send failed: %s", fingerprint, e)
            continue
        if outcome not in ("posted", "already", "expired", "stale"):
            continue
        posted += outcome == "posted"
        with Session(rt.sync_engine) as session:
            session.query(SentNotifications).filter_by(id=row_id).delete()
            session.commit()
    return posted


# ------------------------------- the thread's conversation -------------------------------

# A Teams thread's reply reference, sent with a request so its answer comes back to that thread: the prefix and the
# thread's conversation id (<channel>;messageid=<root>). Slack's is <channel>-<thread ts>.
REPLY_REF_PREFIX = "ms_teams:"
EVENT_SESSION_PREFIX = "event-"


def reply_ref_of(conversation_id) -> str:
    return REPLY_REF_PREFIX + str(conversation_id or "")


def parse_reply_ref(reply_ref) -> Optional[str]:
    """The Teams thread a reply reference names (its conversation id), or None for any other reference."""
    ref = str(reply_ref or "").strip()
    if not ref.startswith(REPLY_REF_PREFIX):
        return None
    conversation_id = ref[len(REPLY_REF_PREFIX) :]
    return conversation_id if card_actions.thread_root_of(conversation_id) else None


def alert_of_thread(session, tenant_id, conversation_id) -> Optional[dict]:
    """The alert card a Teams thread hangs off, from the database (never the chat cache): {fingerprint, account_id,
    team_id, service_url}, or None outside an alert's thread or when its team is no longer connected."""
    root = card_actions.thread_root_of(conversation_id)
    if not (tenant_id and root):
        return None
    channel = card_actions.channel_of(conversation_id)
    row = (
        session.query(SentNotifications)
        .filter(
            SentNotifications.tenant_id == rt._uuid(tenant_id),
            delivery_records.teams_card(channel, root),
        )
        .order_by(SentNotifications.created_at.desc())
        .first()
    )
    if row is None or not row.fingerprint or not row.account_id:
        return None
    if (json.loads(row.teams_metadata or "{}") or {}).get("kind") != "finding":
        return None
    team = _team_of(session, row.tenant_id, row.team_id)
    if team is None:
        return None
    return {
        "fingerprint": row.fingerprint,
        "account_id": str(row.account_id),
        "team_id": team.aad_group_id,
        "service_url": team.service_url,
    }


def alert_entry(tenant_id, conversation_id, user_id=None, teams_id=None, text="") -> Optional[dict]:
    """The chat cache entry of an alert's Teams thread with the loop on: its messages go to the alert's own
    conversation (event-<fingerprint>), and llm-server's answers come back to the thread by its reply reference.
    Built from the database, so a lost cache entry is rebuilt the same way. None outside an alert's thread."""
    with Session(rt.sync_engine) as session:
        alert = alert_of_thread(session, tenant_id, conversation_id)
    if alert is None:
        return None
    return {
        "event_id": None,
        "text": text,
        "user_id": user_id,
        "account_id": alert["account_id"],
        "tenant_id": str(tenant_id),
        "is_thread": True,
        "alert_thread": True,
        "fingerprint": alert["fingerprint"],
        "session_id": EVENT_SESSION_PREFIX + alert["fingerprint"],
        "platform": PLATFORM,
        "conversation_id": conversation_id,
        "teams_id": teams_id,
        "reply_ref": reply_ref_of(conversation_id),
        "conversation_reference": {"conversation_id": conversation_id, "service_url": alert["service_url"]},
    }
