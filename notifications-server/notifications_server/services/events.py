import asyncio
import html
import json
import logging
import re
import uuid
from typing import Any, List, Optional, Set

import aiohttp
import requests

from botbuilder.core import TurnContext
from botbuilder.schema import Activity, ActivityTypes

from sqlalchemy import and_, or_
from sqlalchemy.orm import Session

from notifications_server.configs import settings
from notifications_server.configs.settings import ACCOUNT_SECURITY_CONTEXT, LLM_CHAT_ENDPOINT
from notifications_server.message_templates.blocks import MarkdownBlock, ContextBlock
from notifications_server.models.models import ChannelAccountMapping, SentNotifications
from notifications_server.services.cache import Cache
from notifications_server.services import channel_analysis, delivery_records
from notifications_server.services.channel_context import ChannelContextService
from notifications_server.services.common import THREAD_CONTEXT_MARKER, latest_slack_notification
from notifications_server.services.messaging_installations import (
    load_installation_by_team,
    slack_team_owners,
)
from notifications_server.services.ms_teams import card_actions, connect_link
from notifications_server.services.ms_teams import remediation_actions as teams_remediation
from notifications_server.services.ms_teams import remediation_thread as teams_remediation_thread
from notifications_server.services.ms_teams import thinking as teams_thinking
from notifications_server.services.ms_teams.answer_card import answer_card
from notifications_server.services.ms_teams.bot_sender import TeamsBotError, card_activity, get_sender
from notifications_server.services.ms_teams.activity import in_team, mentions_bot
from notifications_server.services.ms_teams.team_binding import workspaces_for
from notifications_server.services.slack_images import collect_slack_images
from notifications_server.services import slack_progress
from notifications_server.services.actions import (
    validate_and_get_user_tenants,
    CLUSTER_NOT_FOUND,
)
from notifications_server.services.bot_messages import (
    get_account_selection_prompt,
    get_account_selected_confirmation,
    get_account_already_selected,
    get_account_not_accessible_message,
    get_account_pick_not_yours,
    get_thread_account_not_accessible,
    get_user_not_found_message,
    get_llm_busy_message,
    get_llm_offline_message,
    get_llm_pending_followup_message,
    get_session_expired_message,
    get_empty_message_response,
    get_followup_confirmation,
    get_followup_selection_confirmation,
    get_generic_error_message,
    get_processing_confirmation,
    get_feedback_thanks_message,
    get_exit_message,
    is_conversation_in_progress_error,
    is_conversation_pending_followup_error,
    is_budget_exceeded_error,
    get_budget_exceeded_message,
)
from notifications_server.clients.google_chat_app_client import GoogleChatAppClient
from notifications_server.repositories.account_repository import (
    get_active_accounts_with_connected_agents,
    get_account_by_id,
)
from notifications_server.repositories.google_chat_binding_repository import (
    find_google_chat_binding,
)
from notifications_server.repositories.user_repository import get_llm_conversation_by_session
from notifications_server.utils.transformer import Transformer
from notifications_server.utils.rich_text_blocks import (
    batch_slack_groups,
    render_rich_segments,
    send_blocks_with_fallback,
    to_slack_dicts,
)

LOG = logging.getLogger(__name__)
event_cache = Cache()

# Constants
MAGNIFYING_GLASS_REACTION_ERROR = "Failed to add magnifying glass reaction: %s"
SLACK_TEXT_BLOCK_LIMIT = settings.slack.text_block_limit
FOLLOWUP_OPTIONS_THRESHOLD = settings.slack.followup_options_threshold
# Slack static_select hard-caps at 100 options; reject-payload territory beyond that.
SLACK_STATIC_SELECT_MAX_OPTIONS = 100
# Slack's hard cap on blocks in a single message is 50; handle_final_response
# batches atomic content groups (one chart, one table, one text chunk) up to
# this (deliberately lower) limit instead of always sending one Slack message
# per group. Kept a power of two so a rejected message can be evenly bisected
# down to the single offending block (see utils.rich_text_blocks.send_blocks_with_fallback).
SLACK_MAX_BLOCKS_PER_MESSAGE = 32
# How much of an alert card goes to Nubi as context for a question in its thread.
TEAMS_ALERT_CONTEXT_LIMIT = 4000
# How an inbound Google Chat space interaction is dispatched (see
# Events._resolve_gchat_disposition). The join and message paths render each
# disposition differently, but the bound-vs-unbound decision is identical.
GCHAT_SIGNUP = "signup"
GCHAT_CONNECT = "connect"
GCHAT_SERVE = "serve"
_SENTENCE_PATTERN = re.compile(r"(?<=[.!?])\s+")
_DELIMITER_PATTERN = re.compile(r"([,;:])\s+")
# Matches llm-server's events.SessionIdPrefixEvent — the prefix its
# event-investigation pipeline uses to key a conversation by event fingerprint
# (parentConversationId = SessionIdPrefixEvent + eventFingerprint). Reusing the
# same prefix+key here lets an @mention in a bound incident channel append to
# that same conversation instead of starting an unrelated one.
EVENT_CONVERSATION_SESSION_PREFIX = "event-"
NO_ALERT_ACCOUNT_ACCESS = "You don't have access to this alert's account, so I can't discuss it."
TEAMS_APPROVAL_NOT_POSTED = (
    "I need your approval for the next step, but its card couldn't be posted here. Ask me again in a moment."
)
TEAMS_DUPLICATE_POINTER = (
    "This alert is a duplicate: its fixes and approvals are in the main alert's thread. Ask there."
)
# llm-server answers an async chat with 202 once it has routed the question,
# which can include an LLM call, so the read gets more room than the connect.
LLM_CHAT_TIMEOUT = (10, 60)
LLM_CHAT_CLIENT_TIMEOUT = aiohttp.ClientTimeout(sock_connect=10, sock_read=60)
ACCOUNT_CONTEXT_CLIENT_TIMEOUT = aiohttp.ClientTimeout(sock_connect=10, sock_read=30)


class LLMServerError(aiohttp.ClientError):
    """
    Raised by the async LLM-server call when the server responds with a non-2xx
    status. Unlike aiohttp's ClientResponseError, this carries the parsed JSON
    error body so callers can surface specific failures (e.g. budget exceeded).
    Subclasses aiohttp.ClientError so existing `except aiohttp.ClientError`
    handlers keep catching it.
    """

    def __init__(self, status, error_response=None):
        self.status = status
        self.error_response = error_response
        super().__init__(f"LLM Server returned status {status}: {error_response}")


class Events:
    def __init__(self, common_service, slack_app, db_session):
        self.slack_app = slack_app
        self.session = db_session
        self.cache = event_cache
        self.common_service = common_service

    @staticmethod
    def _session_id(channel_id, thread_ts):
        return f"{channel_id}-{thread_ts}"

    @staticmethod
    def _teams_session_id(conversation_id, message_id):
        """Generate unique session ID for Teams conversations using conversation_id and first message_id"""
        return f"{conversation_id}-_-{message_id}"

    @staticmethod
    def _has_pending_text_followup(cached_entry) -> bool:
        # A free-text follow-up is "pending" when the previous turn rendered a
        # follow-up question (followup_msg_ts set) and the LLM is awaiting a
        # response keyed by agent_id/message_id. Both the button-click and the
        # @mention text-reply paths route through _submit_followup using these
        # keys; missing any of them means the next mention should start a fresh
        # chat turn instead.
        if not cached_entry:
            return False
        return all(cached_entry.get(k) for k in ("followup_msg_ts", "agent_id", "message_id"))

    @staticmethod
    def clean_slack_text(text: str) -> str:
        # Slack wraps mentions, channel refs and URLs alike in <...>. Mentions carry
        # nothing the LLM needs (_stash_thread_mentions captures them first), but a
        # pasted URL is often the subject of the question, so it has to survive.
        return re.sub(
            r"<mailto:(?P<mailto>[^|<>]+)\|[^>]+>|<(?P<url>(?i:https?)://[^|<>]+)(?:\|[^>]*)?>|<[^>]+>",
            lambda m: m.group("mailto") or html.unescape(m.group("url") or "") or "",
            text or "",
        ).strip()

    def safe_add_reaction(self, channel_id, team_id, ts, reaction="mag"):
        try:
            self.common_service.add_slack_reactions(channel_id, team_id, ts, reaction)
        except Exception as e:
            LOG.debug(MAGNIFYING_GLASS_REACTION_ERROR, e)

    def reply(self, channel_id, team_id, thread_ts, message):
        try:
            self.common_service.slack_reply_in_thread(channel_id, team_id, thread_ts, message)
        except Exception as e:
            LOG.error("Failed to send Slack message: %s", e)

    @staticmethod
    def build_blocks(message, buttons=None, user_id=None):
        blocks = [{"type": "section", "text": {"type": "mrkdwn", "text": message}}]
        if buttons:
            blocks.append({"type": "actions", "elements": buttons})
        if user_id:
            blocks += Transformer.to_slack(ContextBlock(text=f"<@{user_id}>"))
        return blocks

    @staticmethod
    def build_llm_payload(
        cached_entry, thread_ts, query_override=None, channel_context=None, channel_context_refs=None
    ):
        payload = {
            "query": query_override or cached_entry["text"],
            "account_id": cached_entry["account_id"],
            "user_id": cached_entry["user_id"],
            "session_id": cached_entry["session_id"],
            "source": "InstantNotification",
            "platform": "slack",
            "async": True,
        }
        # Per-question correlator, always this exact physical thread — unlike
        # session_id, which a bound incident channel deliberately reuses across
        # every future @mention so they share one LLM conversation (see
        # CommonService._persist_channel_account_mapping). llm-server echoes
        # this back unchanged on its /llm/response webhook so
        # llm_callbacks.py:_handle_event_conversation can reply into the thread
        # a question actually came from instead of guessing from session_id
        # alone. team_id/account_id ride along separately via
        # get_channel_and_ts_from_sent_notifications there, not through this
        # field. Older cached entries predate channel_id, so guard with .get().
        channel_id = cached_entry.get("channel_id")
        if channel_id and thread_ts:
            payload["reply_ref"] = f"{channel_id}-{thread_ts}"
        # Snapshotted now: a later message in the same thread overwrites this
        # shared entry's slack_user_id before this answer comes back (#42744).
        # Own field, not folded into reply_ref -- that's rsplit("-", 1)'d elsewhere.
        asker_ref = cached_entry.get("slack_user_id")
        if asker_ref:
            payload["asker_ref"] = asker_ref
        # Deliberately its own field: channel conversation is third-party text and
        # must stay distinguishable from what the user actually asked. Never fold
        # it into `query`.
        if channel_context:
            payload["channel_context"] = channel_context
        if channel_context_refs:
            payload["channel_context_refs"] = channel_context_refs
        return payload

    def _slack_bot_token(self, team_id):
        try:
            with Session(self.session.get_bind()) as session:
                installation = load_installation_by_team(session, team_id, "slack", app_id=self.common_service.app_id)
            return installation.token if installation else None
        except Exception as e:
            LOG.warning("Failed to resolve Slack bot token for team %s: %s", team_id, e)
            return None

    def _stash_thread_images(self, event, team_id, thread_ts):
        """Download any images attached to this turn and cache them for the LLM
        payload. Always overwrites (with an empty list when there are none) so an
        image-less turn does not resend a previous turn's image."""
        images, skipped = [], []
        files = event.get("files") or []
        if files:
            token = self._slack_bot_token(team_id)
            if token:
                images, skipped = collect_slack_images(
                    files,
                    token,
                    max_count=settings.slack.image_max_per_message,
                    max_size_mb=settings.slack.image_max_size_mb,
                )
            else:
                LOG.warning("Slack images present but no bot token for team %s; skipping images", team_id)
        self.cache.cache_thread_images(thread_ts, images)
        if skipped:
            LOG.info("Skipped %d Slack image(s) for thread %s: %s", len(skipped), thread_ts, "; ".join(skipped))

    def _stash_thread_mentions(self, event, thread_ts):
        """Remember who this turn pointed at, before the text is cleaned.

        clean_slack_text strips <@…> mention tokens (though not URLs), so by
        the time retrieval sees the question the user ids are gone. Written on
        every turn — including an empty list — so a later turn does not
        inherit a prior one's targets.
        """
        self.cache.cache_thread_mentions(thread_ts, channel_analysis.extract_people(event.get("text", "")))

    def _attach_images(self, payload, thread_ts):
        """Attach any cached images for this thread to the outgoing LLM payload,
        then clear the cache so paths that don't re-stash (button/dropdown
        followups, account-selection re-processing) can't resend a prior turn's
        image."""
        images = self.cache.get_thread_images(thread_ts)
        if images:
            payload["images"] = images
            self.cache.cache_thread_images(thread_ts, [])

    @staticmethod
    def _validate_context_response_for_account_ids(context_account_ids, response):
        if isinstance(response, dict) and "context" in response and isinstance(response["context"], dict):
            account_ids = response["context"].get("AccountIds", [])
            if account_ids and isinstance(account_ids, list):
                context_account_ids.update(account_ids)
        else:
            logging.warning("Unexpected response structure for context API while fetching AccountIds")

    def execute_event(
        self, team_id, event_id, event_context, user_email, channel_id, thread_ts, event_ts, event, slack_user_id
    ):
        try:
            self.safe_add_reaction(channel_id, team_id, event_ts, "mag")

            text = self.clean_slack_text(event.get("text", ""))
            if not text or text == " ":
                self._reply_error(
                    channel_id,
                    team_id,
                    thread_ts,
                    get_empty_message_response(),
                )
                return

            self._stash_thread_images(event, team_id, thread_ts)
            self._stash_thread_mentions(event, thread_ts)

            # A message in an alert's thread is about that alert, so it runs on the alert's account, and whoever
            # can't access that account is told so, on every message, not only the thread's first. With the
            # remediation loop on it joins the alert's own conversation, whatever an earlier turn cached.
            alert = None
            if thread_ts != event_ts:
                alert = self._alert_of_thread(team_id, channel_id, thread_ts)
                if alert and alert["loop_on"]:
                    self._handle_alert_thread(alert, channel_id, team_id, thread_ts, text, user_email, slack_user_id)
                    return
                if alert and not self._alert_account_user(alert, user_email):
                    self._refuse_thread_sender(channel_id, team_id, thread_ts, NO_ALERT_ACCOUNT_ACCESS)
                    return

            cached_entry = self.cache.get_event_entry(thread_ts)

            if cached_entry:
                # A cached entry can exist without account_id/tenant_id if account
                # resolution never completed (e.g. the account-context call failed
                # or the user never finished cluster selection). Re-trigger account
                # resolution immediately instead of falling through to
                # _process_event, which would just reply "session expired" and
                # force the user to mention the bot a third time. A thread on a
                # workspace that didn't install this Slack team starts over too.
                if not (cached_entry.get("account_id") and cached_entry.get("tenant_id")) or str(
                    cached_entry["tenant_id"]
                ) not in self._slack_workspaces_of(team_id):
                    self.cache.remove_event_entry(thread_ts)
                    self._handle_new_conversation(
                        channel_id,
                        text,
                        event_context,
                        event_id,
                        team_id,
                        thread_ts,
                        user_email,
                        thread_ts != event_ts,
                        slack_user_id,
                        alert=alert,
                    )
                    return

                user_id = self._thread_sender(cached_entry, user_email)
                if not user_id:
                    self._refuse_thread_sender(channel_id, team_id, thread_ts)
                    return
                if cached_entry.get("user_id") != user_id:
                    self.cache.update_event_entry(thread_ts, user_id=user_id)
                    cached_entry["user_id"] = user_id

                if slack_user_id and cached_entry.get("slack_user_id") != slack_user_id:
                    # Whoever held the slot just before this new sender arrives is the
                    # best available signal for "who's turn is actually in progress" --
                    # query_llm_server always gets a 202 regardless of whether llm-server
                    # accepts the run, so there's no reliable "accepted for real" moment
                    # to stamp this from on the send side (#42744 follow-up).
                    previous_asker = cached_entry.get("slack_user_id")
                    self.cache.update_event_entry(
                        thread_ts, slack_user_id=slack_user_id, in_progress_asker=previous_asker
                    )
                    cached_entry["slack_user_id"] = slack_user_id
                    cached_entry["in_progress_asker"] = previous_asker

                if self._has_pending_text_followup(cached_entry):
                    self._submit_followup(cached_entry, channel_id, team_id, thread_ts, slack_user_id, text)
                    return

                self._process_event(channel_id, text, team_id, thread_ts, "chat")
                return

            is_thread_request = thread_ts != event_ts

            if self._check_history_for_conversation(
                channel_id,
                text,
                event_context,
                event_id,
                team_id,
                thread_ts,
                user_email,
                slack_user_id,
                is_thread_request,
            ):
                return

            LOG.debug(f"New conversation {text} with {thread_ts}")

            self._handle_new_conversation(
                channel_id,
                text,
                event_context,
                event_id,
                team_id,
                thread_ts,
                user_email,
                is_thread_request,
                slack_user_id,
                alert=alert,
            )

        except Exception as e:
            LOG.error("Error executing event: %s", e)

    def _alert_of_thread(self, team_id, channel_id, thread_ts):
        """The alert a Slack thread hangs off, as {tenant_id, account_id, fingerprint, loop_on}, from the
        sent_notifications row its message wrote; None outside an alert's thread, or for an alert with no
        account recorded. Never fatal."""
        # Runs on every threaded message: one indexed lookup by thread (V1056), and the tenant's flag only
        # for an alert thread.
        from notifications_server.services.remediation_thread import loop_on

        try:
            with Session(self.session.get_bind()) as session:
                rows = (
                    session.query(
                        SentNotifications.tenant_id,
                        SentNotifications.account_id,
                        SentNotifications.fingerprint,
                        SentNotifications.slack_metadata,
                        SentNotifications.kind,
                    )
                    .filter(
                        or_(
                            and_(
                                delivery_records.first_post("slack"),
                                SentNotifications.team_id == team_id,
                                SentNotifications.message_id == thread_ts,
                                SentNotifications.destination == channel_id,
                            ),
                            and_(
                                delivery_records.written_before_delivery_columns(),
                                SentNotifications.slack_team_id == team_id,
                                SentNotifications.slack_thread_id == thread_ts,
                            ),
                        )
                    )
                    .all()
                )
                for row in rows:
                    if row.kind is not None or (
                        not str(row.fingerprint or "").startswith("remediation-")
                        and json.loads(row.slack_metadata or "{}").get("channel") == channel_id
                    ):
                        if not row.account_id:
                            continue
                        return {
                            "tenant_id": str(row.tenant_id),
                            "account_id": str(row.account_id),
                            "fingerprint": row.fingerprint,
                            "loop_on": loop_on(session, row.tenant_id),
                        }
        except Exception as e:
            LOG.warning("Looking up the alert under Slack thread %s failed: %s", thread_ts, e)
        return None

    def _handle_alert_thread(self, alert, channel_id, team_id, thread_ts, text, user_email, slack_user_id):
        """Send a message in an alert's thread to the alert's own conversation, event-<fingerprint>, on the
        alert's account, as the person who wrote it: the conversation the alert's web chat continues, where
        llm-server's remediation agent reads the alert's plan and acts on a step once the person confirms."""
        if alert.get("loop_on") and self._point_to_main_thread(alert, channel_id, team_id, thread_ts):
            return
        user_id = self._alert_account_user(alert, user_email)
        if not user_id:
            self._refuse_thread_sender(channel_id, team_id, thread_ts, NO_ALERT_ACCOUNT_ACCESS)
            return
        session_id = f"{EVENT_CONVERSATION_SESSION_PREFIX}{alert['fingerprint']}"
        cached_entry = self.cache.get_event_entry(thread_ts)
        if (
            cached_entry
            and cached_entry.get("session_id") == session_id
            and self._has_pending_text_followup(cached_entry)
        ):
            self.cache.update_event_entry(thread_ts, user_id=user_id, slack_user_id=slack_user_id)
            cached_entry = {**cached_entry, "user_id": user_id, "slack_user_id": slack_user_id}
            self._submit_followup(cached_entry, channel_id, team_id, thread_ts, slack_user_id, text)
            return
        self.cache.cache_event_entry(
            thread_ts,
            {
                "event_id": None,
                "event_context": None,
                "text": text,
                "user_id": user_id,
                "account_id": alert["account_id"],
                "tenant_id": alert["tenant_id"],
                "is_thread": True,
                # The thread is the alert's cards; the agent reads the plan itself (get_remediation_plan), so
                # the transcript is not sent. A confirmation here is answered as the replying person
                # (_submit_followup), never as whoever wrote first.
                "alert_thread": True,
                "slack_user_id": slack_user_id,
                "channel_id": channel_id,
                "team_id": team_id,
                "session_id": session_id,
                "platform": "slack",
                "app_id": self.common_service.app_id,
            },
        )
        self._process_event(channel_id, text, team_id, thread_ts, "chat")

    def _point_to_main_thread(self, alert, channel_id, team_id, thread_ts) -> bool:
        """A message in a duplicate's thread (#40734): the episode's fixes and approvals live in its main alert's
        thread, so it gets a one-line pointer there instead of a conversation of its own. False (the message goes on
        as before) when this is no duplicate's thread or the main alert has no Slack thread."""
        from notifications_server.services.remediation_thread import episode_main

        try:
            with Session(self.session.get_bind()) as session:
                main = episode_main(session, alert["tenant_id"], alert["fingerprint"], alert["account_id"])
                if not main:
                    return False
                row = latest_slack_notification(
                    session, main, uuid.UUID(str(alert["tenant_id"])), uuid.UUID(str(alert["account_id"]))
                )
                main_channel = json.loads(row.slack_metadata or "{}").get("channel") if row else None
                main_ts = row.slack_thread_id if row else None
        except Exception as e:
            LOG.warning("Looking up the main alert of thread %s failed: %s", thread_ts, e)
            return False
        if not (main_channel and main_ts):
            return False
        link = f"https://slack.com/archives/{main_channel}/p{str(main_ts).replace('.', '')}"
        self.reply(
            channel_id,
            team_id,
            thread_ts,
            f"This alert is a duplicate: its fixes and approvals are in <{link}|the main alert's thread>."
            " Ask there.",
        )
        return True

    def _alert_account_user(self, alert, user_email):
        """user_email's user id when they can access the alert's account, else None: an alert belongs to its
        account, so no other account stands in for one they can't access."""
        user_id, tenants = validate_and_get_user_tenants(user_email)
        if (
            user_id
            and alert["tenant_id"] in {str(t) for t in tenants or []}
            and self._validate_user_access_to_account(user_id, alert["tenant_id"], alert["account_id"])
        ):
            return user_id
        return None

    async def _alert_account_user_async(self, alert, user_email):
        user_id, tenants = validate_and_get_user_tenants(user_email)
        if (
            user_id
            and alert["tenant_id"] in {str(t) for t in tenants or []}
            and await self._validate_user_access_to_account_async(user_id, alert["tenant_id"], alert["account_id"])
        ):
            return user_id
        return None

    def _alert_thread_replier(self, cached_entry, slack_user_id):
        """The user Identity Sync links to slack_user_id in the alert's tenant, or None. Never fatal."""
        if not slack_user_id:
            return None
        try:
            from notifications_server.services.remediation_thread import linked_user

            with Session(self.session.get_bind()) as session:
                return linked_user(session, cached_entry.get("tenant_id"), slack_user_id)
        except Exception as e:
            LOG.warning("Resolving the replier in an alert thread failed: %s", e)
            return None

    def _check_history_for_conversation(
        self, channel_id, text, context, event_id, team_id, thread_ts, user_email, slack_user_id, is_thread=False
    ):
        session_id = self._session_id(channel_id, thread_ts)
        with Session(self.session.get_bind()) as session:
            conversation = get_llm_conversation_by_session(session, session_id)
        if not conversation or str(conversation["tenant_id"]) not in self._slack_workspaces_of(team_id):
            return False

        user_id = self._thread_sender(conversation, user_email)
        if not user_id:
            self._refuse_thread_sender(channel_id, team_id, thread_ts)
            return True

        self.cache.cache_event_entry(
            thread_ts,
            {
                "event_id": event_id,
                "event_context": context,
                "text": text,
                "user_id": user_id,
                "account_id": conversation["account_id"],
                "tenant_id": conversation["tenant_id"],
                # Carried so a resumed conversation still retrieves at thread
                # scope; without it a threaded mention would silently fall back
                # to the wider channel window.
                "is_thread": is_thread,
                "slack_user_id": slack_user_id,
                "channel_id": channel_id,
                "team_id": team_id,
                "session_id": session_id,
                "platform": "slack",
                # Carried so a later async follow-up (delivered via the
                # llm-server webhook, which has no Slack event of its own to
                # read api_app_id from) still resolves the bot that actually
                # owns this thread when multiple Slack apps share a team_id.
                "app_id": self.common_service.app_id,
            },
        )

        self._process_event(channel_id, text, team_id, thread_ts, "chat")
        return True

    def _handle_new_conversation(
        self, channel_id, text, context, event_id, team_id, thread_ts, user_email, is_thread, slack_user_id, alert=None
    ):
        try:
            user_id, _ = validate_and_get_user_tenants(user_email)

            # Check pre-existing session created during /channels/join. An alert's thread runs on the alert's
            # account instead, whatever the channel is bound to.
            incident_channel_session = None if alert else self.cache.get_channel_session_mapping(channel_id, team_id)
            has_session = incident_channel_session and incident_channel_session.get("session_id")

            if has_session:
                return self._process_incident_channel_session_event(
                    channel_id,
                    context,
                    event_id,
                    incident_channel_session,
                    is_thread,
                    slack_user_id,
                    team_id,
                    text,
                    thread_ts,
                    user_email,
                    user_id,
                )

            session_id = self._session_id(channel_id, thread_ts)
            LOG.info(f"Generated new session_id: {session_id} for channel: {channel_id}")

            event_entry = {
                "event_id": event_id,
                "event_context": context,
                "text": text,
                "user_id": user_id,
                "is_thread": is_thread,
                "slack_user_id": slack_user_id,
                "channel_id": channel_id,
                "team_id": team_id,
                "session_id": session_id,
                "platform": "slack",
                # See _check_history_for_conversation for why this is cached.
                "app_id": self.common_service.app_id,
            }
            self.cache.cache_event_entry(thread_ts, event_entry)
            if alert:
                self._handle_selected_account({"id": alert["account_id"]}, channel_id, team_id, thread_ts)
                return
            self._request_cluster_confirmation(channel_id, team_id, thread_ts, user_email, slack_user_id)

        except Exception as e:
            LOG.error("Failed to handle new chat event: %s", e, exc_info=True)

    def _process_incident_channel_session_event(
        self,
        channel_id,
        context,
        event_id,
        incident_channel_session: dict[str, Any] | None,
        is_thread,
        slack_user_id,
        team_id,
        text,
        thread_ts,
        user_email,
        user_id: str | None,
    ):
        session_id = incident_channel_session["session_id"]
        LOG.debug(f"Using pre-existing session_id from /channels/join: {session_id} for channel: {channel_id}")

        existing_entry = self.cache.get_event_entry(session_id)

        if existing_entry:
            LOG.debug(f"Reusing cached event entry from /channels/join for session: {session_id}")

            # The channel's conversation runs on its bound account, as whoever writes. update_event_entry skips a
            # None user_id, so one with no user here would otherwise run as the channel's previous writer.
            bound = existing_entry.get("account_id") and existing_entry.get("tenant_id")
            if bound and (
                str(existing_entry["tenant_id"]) not in self._slack_workspaces_of(team_id)
                or not self._thread_sender(existing_entry, user_email)
            ):
                self._refuse_thread_sender(channel_id, team_id, thread_ts)
                return

            # Update existing entry
            self.cache.update_event_entry(
                session_id,
                event_id=event_id,
                event_context=context,
                text=text,
                user_id=user_id,
                is_thread=is_thread,
                slack_user_id=slack_user_id,
                session_id=f"{EVENT_CONVERSATION_SESSION_PREFIX}{session_id}",
                app_id=self.common_service.app_id,
            )

            # Cache updated entry under thread_ts
            updated_entry = self.cache.get_event_entry(session_id)
            if updated_entry:
                self.cache.cache_event_entry(thread_ts, updated_entry)

            # If account/tenant is known → process event
            if existing_entry.get("account_id") and existing_entry.get("tenant_id"):
                url = (
                    f"{settings.base_url}/ask-nudgebee?accountId={existing_entry['account_id']}"
                    f"&session_id={EVENT_CONVERSATION_SESSION_PREFIX}{session_id}"
                )
                self.common_service.slack_reply_in_thread_with_context(
                    channel_id,
                    team_id,
                    thread_ts,
                    "Got it! Let me look into that for you.",
                    f"<@{slack_user_id}> \t <{url}|{settings.base_url}>",
                )
                self._process_event(channel_id, text, team_id, thread_ts, "chat")
            else:
                # Account/tenant unknown → ask cluster confirmation
                self._request_cluster_confirmation(channel_id, team_id, thread_ts, user_email, slack_user_id)

            return

        # No existing entry for this session_id → create one
        event_entry = {
            "event_id": event_id,
            "event_context": context,
            "text": text,
            "user_id": user_id,
            "is_thread": is_thread,
            "slack_user_id": slack_user_id,
            "channel_id": channel_id,
            "team_id": team_id,
            "session_id": session_id,
            "platform": "slack",
            "app_id": self.common_service.app_id,
        }
        self.cache.cache_event_entry(thread_ts, event_entry)
        self._request_cluster_confirmation(channel_id, team_id, thread_ts, user_email, slack_user_id)

    def _request_cluster_confirmation(self, channel_id, team_id, thread_ts, user_email, slack_user_id=None):
        try:
            user_id, tenants = validate_and_get_user_tenants(user_email)
            # A Slack chat only ever sees the workspaces that installed its Slack team, never the asker's
            # other workspaces.
            workspaces = self._slack_workspaces_of(team_id)
            tenants = [t for t in tenants or [] if str(t) in workspaces]
            if not user_id or not tenants:
                LOG.warning("No account found for user email: %s", user_email)
                self._reply_error(
                    channel_id,
                    team_id,
                    thread_ts,
                    get_user_not_found_message(),
                )
                return

            mapped_account = self._resolve_mapped_account("slack", channel_id, user_id, tenants)
            if mapped_account:
                self._handle_selected_account(mapped_account, channel_id, team_id, thread_ts)
                return

            valid_accounts = self._get_valid_accounts(user_id, tenants)

            if len(valid_accounts) == 1:
                self._handle_selected_account(valid_accounts[0], channel_id, team_id, thread_ts)
                return

            # Get user's display name for personalized greeting
            user_display_name = None
            if slack_user_id:
                user_display_name = self.common_service.get_slack_user_display_name(team_id, slack_user_id)

            blocks, _ = self._get_cluster_confirmation_blocks(valid_accounts, user_display_name)
            self.cache.update_event_entry(thread_ts, offered_account_ids=[acc["id"] for acc in valid_accounts])

            selection_msg_ts = self.common_service.slack_reply_in_thread_as_blocks(
                channel_id, team_id, thread_ts, blocks
            )

            # Store the selection message timestamp for later update
            if selection_msg_ts:
                self.cache.update_event_entry(thread_ts, selection_msg_ts=selection_msg_ts)

        except Exception as e:
            LOG.error("Failed to request cluster confirmation: %s", e, exc_info=True)

    def _slack_workspaces_of(self, team_id) -> set:
        """The NudgeBee tenants that installed the Slack app in this Slack team, as strings."""
        with Session(self.session.get_bind()) as session:
            return slack_team_owners(session, team_id, app_id=self.common_service.app_id)

    @staticmethod
    def _bound_session_id(mapping):
        """Extract the event-investigation session id (e.g. event.fingerprint)
        a channel-account mapping was bound with, if any. Stored in
        channel_metadata rather than a column — see
        CommonService._persist_channel_account_mapping."""
        try:
            return json.loads(mapping.channel_metadata or "{}").get("session_id")
        except Exception:
            LOG.warning(f"Failed to parse channel_metadata for mapping {mapping.id}")
            return None

    def _resolve_mapped_account(self, platform, channel_id, user_id, tenants):
        for tenant_id in tenants:
            mapping = self._get_channel_account_mapping(tenant_id, platform, channel_id)
            if not mapping:
                continue

            if self._validate_user_access_to_account(user_id, tenant_id, str(mapping.account_id)):
                LOG.debug(f"Using channel mapping: channel={channel_id} -> account={mapping.account_id}")
                return {"id": str(mapping.account_id), "bound_session_id": self._bound_session_id(mapping)}

            LOG.warning(f"User {user_id} does not have access to mapped account {mapping.account_id}")

        return None

    async def _resolve_mapped_account_async(self, platform, channel_id, user_id, tenants):
        for tenant_id in tenants:
            mapping = self._get_channel_account_mapping(tenant_id, platform, channel_id)
            if not mapping:
                continue

            if await self._validate_user_access_to_account_async(user_id, tenant_id, str(mapping.account_id)):
                LOG.debug(f"Using channel mapping: channel={channel_id} -> account={mapping.account_id}")
                return {"id": str(mapping.account_id)}

            LOG.warning(f"User {user_id} does not have access to mapped account {mapping.account_id}")

        return None

    def _get_valid_accounts(self, user_id, tenants):
        with Session(self.session.get_bind()) as session:
            cloud_accounts = get_active_accounts_with_connected_agents(session, tenants)
        context_account_ids = self._get_context_account_ids(user_id, tenants)
        return [acc for acc in cloud_accounts if acc["id"] in context_account_ids]

    async def _get_valid_accounts_async(self, user_id, tenants):
        with Session(self.session.get_bind()) as session:
            cloud_accounts = get_active_accounts_with_connected_agents(session, tenants)
        context_account_ids = await self._get_context_account_ids_async(user_id, tenants)
        return [acc for acc in cloud_accounts if acc["id"] in context_account_ids]

    async def _get_context_account_ids_async(self, user_id, tenants):
        context_ids = set()

        async def fetch_context_for_tenant(tenant):
            try:
                url = settings.services.api_server + ACCOUNT_SECURITY_CONTEXT
                payload = {"user_id": user_id, "tenant_id": tenant}
                headers = {"X-ACTION-TOKEN": settings.action_api_server_token}

                async with aiohttp.ClientSession(timeout=ACCOUNT_CONTEXT_CLIENT_TIMEOUT) as session:
                    async with session.post(url, json=payload, headers=headers) as response:
                        response.raise_for_status()
                        data = await response.json()
                        return data
            except Exception as e:
                LOG.warning("Failed to fetch context for tenant %s: %s", tenant, e)
                return None

        results = await asyncio.gather(
            *[fetch_context_for_tenant(tenant) for tenant in tenants], return_exceptions=True
        )

        for result in results:
            if result and not isinstance(result, Exception):
                self._validate_context_response_for_account_ids(context_ids, result)

        return context_ids

    def _get_context_account_ids(self, user_id, tenants):
        return asyncio.run(self._get_context_account_ids_async(user_id, tenants))

    def _handle_selected_account(self, account, channel_id, team_id, thread_ts):
        account_name, account_id = self._fetch_and_update_account_details_by_id(
            account["id"], channel_id, team_id, thread_ts
        )
        if not (account_name and account_id):
            return

        cached_entry = self.cache.get_event_entry(thread_ts)
        if not cached_entry:
            self.reply(
                channel_id,
                team_id,
                thread_ts,
                get_session_expired_message(),
            )
            return

        session_id = f"{channel_id}-{thread_ts}"
        bound_session_id = account.get("bound_session_id")
        if bound_session_id:
            # This channel is bound to a specific investigation conversation
            # (see CommonService._persist_channel_account_mapping) — route this
            # and every future @mention in the channel to it instead of a fresh,
            # unrelated chat session.
            session_id = f"{EVENT_CONVERSATION_SESSION_PREFIX}{bound_session_id}"
            self.cache.update_event_entry(thread_ts, session_id=session_id)
            cached_entry["session_id"] = session_id

        url = f"{settings.base_url}/ask-nudgebee?accountId={account_id}&session_id={session_id}"
        confirmation_message = (
            f"{get_account_selected_confirmation(account_name)}\n<{url}|View in {settings.urls.branding_name}>"
        )

        self.common_service.slack_reply_in_thread(
            channel_id,
            team_id,
            thread_ts,
            confirmation_message,
        )

        self._process_event(channel_id, cached_entry["text"], team_id, thread_ts, "chat")

    def _get_channel_account_mapping(self, tenant_id, platform, channel_id):
        try:
            with Session(self.session.get_bind()) as session:
                mapping = (
                    session.query(ChannelAccountMapping)
                    .filter_by(
                        tenant_id=tenant_id,
                        platform=platform,
                        channel_id=channel_id,
                    )
                    .first()
                )
                return mapping
        except Exception as e:
            LOG.warning(f"Failed to fetch channel mapping: {e}")
            return None

    def _validate_user_access_to_account(self, user_id, tenant_id, account_id):
        try:
            context_account_ids = self._get_context_account_ids(user_id, [tenant_id])
            return account_id in context_account_ids
        except Exception as e:
            LOG.warning(f"Failed to validate user access to account {account_id}: {e}")
            return False

    async def _validate_user_access_to_account_async(self, user_id, tenant_id, account_id):
        try:
            context_account_ids = await self._get_context_account_ids_async(user_id, [tenant_id])
            return account_id in context_account_ids
        except Exception as e:
            LOG.warning(f"Failed to validate user access to account {account_id}: {e}")
            return False

    def _thread_sender(self, cached_entry, user_email):
        """user_email's user id when they can access the account the thread runs on, else None. Every message
        and answer in a thread runs as whoever wrote it, with their own access, not as whoever wrote first."""
        user_id, tenants = validate_and_get_user_tenants(user_email)
        tenant_id, account_id = cached_entry.get("tenant_id"), cached_entry.get("account_id")
        if (
            user_id
            and tenant_id in (tenants or [])
            and self._validate_user_access_to_account(user_id, tenant_id, account_id)
        ):
            return user_id
        return None

    async def _thread_sender_async(self, cached_entry, user_email):
        user_id, tenants = validate_and_get_user_tenants(user_email)
        tenant_id, account_id = cached_entry.get("tenant_id"), cached_entry.get("account_id")
        if (
            user_id
            and tenant_id in (tenants or [])
            and await self._validate_user_access_to_account_async(user_id, tenant_id, account_id)
        ):
            return user_id
        return None

    def _refuse_thread_sender(self, channel_id, team_id, thread_ts, message=None):
        """Tell a Slack sender who can't access the thread's account so. Their message's images were stashed
        before the check, and a follow-up pick doesn't stash its own, so they are dropped here rather than sent
        with someone else's next answer."""
        self.cache.cache_thread_images(thread_ts, [])
        self._reply_error(channel_id, team_id, thread_ts, message or get_thread_account_not_accessible())

    def _get_offered_account(self, cached_entry, account_id):
        """The picked account, or None unless the picker offered it for this question."""
        if account_id not in (cached_entry.get("offered_account_ids") or []):
            LOG.warning(f"Picked account {account_id} was not offered for this question")
            return None
        with Session(self.session.get_bind()) as session:
            return get_account_by_id(session, account_id)

    def _get_cluster_confirmation_blocks(self, valid_accounts, user_name=None):
        """Returns (blocks, prompt_message). prompt_message is None when no accounts are available."""
        if valid_accounts:
            prompt_message = get_account_selection_prompt(user_name)

            # Use dropdown for more than 2 options, buttons for 2 or fewer
            if len(valid_accounts) > 2:
                dropdown = {
                    "type": "static_select",
                    "placeholder": {"type": "plain_text", "text": "Select an account..."},
                    "action_id": "select_account_dropdown",
                    "options": [
                        {
                            "text": {"type": "plain_text", "text": acc["account_name"]},
                            "value": acc["id"],
                        }
                        for acc in valid_accounts
                    ],
                }
                return self.build_blocks(prompt_message, [dropdown]), prompt_message
            else:
                buttons = [
                    {
                        "type": "button",
                        "text": {"type": "plain_text", "text": acc["account_name"]},
                        "value": acc["account_name"],
                        "action_id": f"select_cluster_option--{acc['id']}",
                    }
                    for acc in valid_accounts
                ]
                return self.build_blocks(prompt_message, buttons), prompt_message
        else:
            return self.build_blocks(get_account_not_accessible_message()), None

    def update_account_for_event(self, action_id, channel_id, team_id, slack_user_id, thread_ts):
        try:
            cached_entry = self.cache.get_event_entry(thread_ts)
            if not cached_entry:
                self.reply(channel_id, team_id, thread_ts, get_session_expired_message())
                return

            if cached_entry.get("account_id") is not None:
                self.common_service.slack_reply_in_thread_with_context(
                    channel_id,
                    team_id,
                    thread_ts,
                    get_account_already_selected(),
                    f"<@{slack_user_id}>",
                )
                return

            asker = cached_entry.get("slack_user_id")
            if not slack_user_id or slack_user_id != asker:
                self.common_service.post_slack_ephemeral_response(
                    channel_id,
                    team_id,
                    slack_user_id,
                    get_account_pick_not_yours(f"<@{asker}>" if asker else None),
                    thread_ts=thread_ts,
                )
                return

            account = self._get_offered_account(cached_entry, action_id.split("--")[1])
            if not account or str(account.get("tenant")) not in self._slack_workspaces_of(team_id):
                self.common_service.slack_reply_in_thread(channel_id, team_id, thread_ts, CLUSTER_NOT_FOUND)
                return
            account_name, account_id = account["account_name"], account["id"]
            self.cache.update_event_entry(thread_ts, tenant_id=account["tenant"], account_id=account_id)

            # Update the selection message instead of sending a new one
            selection_msg_ts = cached_entry.get("selection_msg_ts")
            url = f"{settings.base_url}/ask-nudgebee?accountId={account_id}&session_id={channel_id}-{thread_ts}"

            confirmation_message = (
                f"Got it! Working with *{account_name}*. <{url}|View in {settings.urls.branding_name}>"
            )

            if selection_msg_ts:
                # Replace the selection message with confirmation
                self.common_service.update_slack_message(
                    channel_id,
                    team_id,
                    selection_msg_ts,
                    confirmation_message,
                    unfurl_links=False,
                )
            else:
                # Fallback: send new message if we don't have the original ts
                self.common_service.slack_reply_in_thread(
                    channel_id,
                    team_id,
                    thread_ts,
                    confirmation_message,
                    unfurl_links=False,
                )

            self._process_event(channel_id, self.cache.get_event_entry(thread_ts)["text"], team_id, thread_ts, "chat")
        except Exception as e:
            LOG.error("Failed to update account for event: %s", e)
            self._reply_error(
                channel_id, team_id, thread_ts, "Hmm, couldn't connect to the account. Try again in a bit?"
            )

    def update_followup_for_event(
        self, action_data, channel_id, team_id, slack_user_id, thread_ts, clicked_msg_ts=None, user_email=None
    ):
        try:
            action_id = action_data.get("action_id", "")
            if "selected_option" in action_data:
                response_option = action_data["selected_option"]["value"]
            else:
                response_option = action_id.split("--")[1]
            cached_entry = self.cache.get_event_entry(thread_ts)
            pending_msg_ts = cached_entry.get("followup_msg_ts") if cached_entry else None
            # A missing entry still falls through so _submit_followup can tell the
            # user the session expired. Otherwise ignore the click unless it came
            # from the message the cache currently considers the live follow-up:
            # no pending follow-up (already answered / retired), or a leftover
            # button on an earlier, superseded clarification whose in-place edit
            # didn't land — either way it must not answer the current turn.
            if cached_entry and (not pending_msg_ts or (clicked_msg_ts and clicked_msg_ts != pending_msg_ts)):
                LOG.info("followup click with no matching pending follow-up for %s; ignoring", thread_ts)
                return
            # A pick in an alert's thread answers on the alert's account, so it is held to the same access
            # check as a message there.
            alert = self._alert_of_thread(team_id, channel_id, thread_ts)
            if alert and not self._alert_account_user(alert, user_email):
                self._reply_error(channel_id, team_id, thread_ts, NO_ALERT_ACCOUNT_ACCESS)
                return
            if cached_entry and str(cached_entry.get("tenant_id")) not in self._slack_workspaces_of(team_id):
                self.reply(channel_id, team_id, thread_ts, get_session_expired_message())
                return
            # Answered as whoever picks, before the pick is taken, so one who can't access the thread's account
            # leaves the question waiting for someone who can.
            if cached_entry:
                user_id = self._thread_sender(cached_entry, user_email)
                if not user_id:
                    self._reply_error(channel_id, team_id, thread_ts, get_thread_account_not_accessible())
                    return
                self.cache.update_event_entry(thread_ts, user_id=user_id, slack_user_id=slack_user_id)
                cached_entry = {**cached_entry, "user_id": user_id, "slack_user_id": slack_user_id}
            self._submit_followup(cached_entry, channel_id, team_id, thread_ts, slack_user_id, response_option)
        except Exception as e:
            LOG.error("Failed to update followup: %s", e)
            self._reply_error(channel_id, team_id, thread_ts, "Hmm, I couldn't process that. Mind trying again?")

    def _submit_followup(
        self,
        cached_entry,
        channel_id,
        team_id,
        thread_ts,
        slack_user_id,
        response_option,
        reason=None,
        replacement_message=None,
    ):
        """Answers the thread's pending follow-up with response_option. reason is the optional note of an answer to
        a remediation approval card (sent as the request's reason); replacement_message replaces the question's
        message instead of the default confirmation."""
        if not cached_entry:
            self.reply(channel_id, team_id, thread_ts, get_session_expired_message())
            return

        # In an alert's thread an answer may approve a step of the alert's plan (#40734), so it is sent as the
        # person who answers: the user Identity Sync links to their Slack id, as the plan cards' buttons do.
        if cached_entry.get("alert_thread"):
            replier = self._alert_thread_replier(cached_entry, slack_user_id)
            if not replier:
                self.reply(
                    channel_id,
                    team_id,
                    thread_ts,
                    "Your Slack account isn't linked to a user here, so I can't take your answer. "
                    "Link it in Identity Sync.",
                )
                return
            cached_entry = {**cached_entry, "user_id": replier}

        if not (cached_entry.get("user_id") and cached_entry.get("tenant_id")):
            LOG.error(
                "Cannot submit followup for %s: missing user_id/tenant_id on cached entry",
                thread_ts,
            )
            self.reply(channel_id, team_id, thread_ts, get_generic_error_message())
            return

        is_event_followup = bool(cached_entry.get("event_analysis_followup"))
        payload = self.build_llm_payload(cached_entry, thread_ts, query_override=response_option)
        payload.update(
            {
                "agent_id": cached_entry.get("agent_id"),
                "message_id": cached_entry.get("message_id"),
            }
        )
        if reason:
            payload["reason"] = reason
        if is_event_followup:
            # Resume the analysis's own `event-<fingerprint>` conversation, not
            # this thread's chat session. No reply_ref / chat panel: the
            # event-analysis poller still watching /v1/analyze/event is the sole
            # output path, and a reply_ref would make the resume's completion
            # webhook post the write-up a second time.
            payload["session_id"] = cached_entry.get("followup_session_id") or payload["session_id"]
            payload.pop("reply_ref", None)
            payload.pop("asker_ref", None)
        headers = {"x-tenant-id": cached_entry["tenant_id"], "x-user-id": cached_entry["user_id"]}

        followup_msg_ts = cached_entry.get("followup_msg_ts") if cached_entry else None
        followup_question = cached_entry.get("followup_question") if cached_entry else None

        if replacement_message:
            pass
        elif followup_msg_ts and followup_question:
            replacement_message = get_followup_selection_confirmation(followup_question, response_option)
        else:
            replacement_message = get_followup_confirmation(response_option)

        if followup_msg_ts:
            confirmation_blocks = Transformer.to_slack(MarkdownBlock(text=replacement_message))
            confirmation_blocks += Transformer.to_slack(ContextBlock(text=f"<@{slack_user_id}>"))
            updated = self.common_service.update_slack_message_with_blocks(
                channel_id, team_id, followup_msg_ts, confirmation_blocks
            )
            if not updated:
                self.common_service.slack_reply_in_thread_with_context(
                    channel_id, team_id, thread_ts, replacement_message, f"<@{slack_user_id}>"
                )
        else:
            self.common_service.slack_reply_in_thread_with_context(
                channel_id, team_id, thread_ts, replacement_message, f"<@{slack_user_id}>"
            )

        # Once the follow-up is consumed, clear the pending-followup keys so the
        # next @mention in this thread is treated as a fresh turn rather than
        # being re-routed to the same agent_id/message_id. event_followup_src_msg_id
        # is left in place — it's the "already surfaced" marker and the followup
        # row can stay WAITING for a tick after the answer, so clearing it would
        # let the poller re-post the same question.
        self.cache.remove_event_keys(
            thread_ts,
            [
                "followup_msg_ts",
                "followup_question",
                "agent_id",
                "message_id",
                "followup_session_id",
                "event_analysis_followup",
            ],
        )

        self._attach_images(payload, thread_ts)

        if not is_event_followup:
            slack_progress.start_progress_poller(self.common_service, cached_entry, thread_ts, payload["session_id"])
        # Errors are replied to here rather than re-raised: the @mention caller
        # (execute_event) only logs exceptions, which would leave the thread
        # silent after the panel vanished.
        try:
            self.query_llm_server(payload, headers)
        except requests.RequestException as e:
            LOG.debug(f"Query to LLM failed: {e}")
            slack_progress.stop_progress_stream(self.common_service, cached_entry, channel_id, team_id, thread_ts)
            status = getattr(getattr(e, "response", None), "status_code", None)
            error_response = self._safe_error_response(e)
            other_asker_name = self._other_asker_name(cached_entry, cached_entry.get("slack_user_id"), team_id)
            self.common_service.slack_reply_in_thread(
                channel_id, team_id, thread_ts, self._llm_error_reply(status, error_response, other_asker_name)
            )
        except Exception as e:
            LOG.debug(f"Query to LLM failed: {e}")
            slack_progress.stop_progress_stream(self.common_service, cached_entry, channel_id, team_id, thread_ts)
            self.common_service.slack_reply_in_thread(channel_id, team_id, thread_ts, get_llm_offline_message())

    def _fetch_and_update_account_details_by_id(self, account_id, channel_id, team_id, thread_ts):
        with Session(self.session.get_bind()) as session:
            account = get_account_by_id(session, account_id)

        if not account:
            self.common_service.slack_reply_in_thread(channel_id, team_id, thread_ts, CLUSTER_NOT_FOUND)
            return None, None

        self.cache.update_event_entry(thread_ts, tenant_id=account.get("tenant"), account_id=account.get("id"))
        return account.get("account_name"), account.get("id")

    def _build_channel_context(self, cached_entry, channel_id, team_id, thread_ts, query_text):
        """Retained conversation from this channel, when it is being watched.

        Scope follows where the question was asked. Inside a thread, the thread
        is the context and Slack's own transcript already covers it, so the
        thread is excluded from the wider channel read and only the evidence the
        previous turn rested on is carried forward. A channel-level mention has
        no thread to anchor to and falls back to a ranked time window.

        Never fatal — a failure here means Nubi answers without channel context,
        which is the pre-existing behaviour.
        """
        in_thread = bool(cached_entry.get("is_thread"))
        # For a thread, query_text is the whole transcript, with the user's
        # latest message first and the rest of the conversation after a marker.
        # Only that first part is the question: overrides, the self-contained
        # gate and keyword search all read intent from it, and running them over
        # an entire thread would OR every word in the conversation into the
        # search and match most of the channel.
        question = (query_text or "").split(THREAD_CONTEXT_MARKER, 1)[0].strip()
        try:
            with ChannelContextService(engine=self.session.get_bind(), common_service=self.common_service) as svc:
                block, used, refs = svc.build(
                    tenant_id=cached_entry.get("tenant_id"),
                    team_id=team_id,
                    channel_id=channel_id,
                    query_text=question,
                    exclude_thread_id=thread_ts,
                    thread_id=thread_ts if in_thread else None,
                    carry_message_ids=cached_entry.get("channel_context_used"),
                    referenced_user_ids=self.cache.get_thread_mentions(thread_ts),
                )
        except Exception:
            LOG.exception("Failed to build channel context for %s/%s", team_id, channel_id)
            return None, None
        # Kept with the conversation, not the message rows: which messages an
        # answer rested on is per-thread state that should expire with the
        # thread's session rather than outlive it in the database.
        self.cache.update_event_entry(thread_ts, channel_context_used=used)
        return block, refs

    def _process_event(self, channel_id, cleaned_string, team_id, thread_ts, _type):
        cached_entry = self.cache.get_event_entry(thread_ts)
        if not cached_entry:
            self.reply(channel_id, team_id, thread_ts, get_session_expired_message())
            return

        # Failsafe: execute_event already re-triggers account resolution when a
        # cached entry is missing account_id/tenant_id, so this should only be
        # reached via an edge case or race. No reply here to avoid a redundant/
        # confusing message on top of whatever execute_event already sent.
        if not (cached_entry.get("account_id") and cached_entry.get("tenant_id")):
            self.cache.remove_event_entry(thread_ts)
            return

        # If it's a thread: fetch full conversation and update cache. Not in an alert's thread, whose
        # messages are the alert's own cards.
        if cached_entry.get("is_thread") and not cached_entry.get("alert_thread"):
            conversation, sent_messages = self.common_service.get_slack_conversation(
                channel_id, thread_ts, team_id, cached_entry
            )

            if not conversation:
                self.reply(channel_id, team_id, thread_ts, "Hmm, I couldn't fetch the conversation. Mind trying again?")
                return

            self.cache.update_event_entry(thread_ts, text=conversation, sent_messages=sent_messages)
            cleaned_string = conversation
            cached_entry = self.cache.get_event_entry(thread_ts)

        if not cached_entry:
            self.reply(channel_id, team_id, thread_ts, get_session_expired_message())
            return

        # Panel opens as soon as the turn is known-valid, before the (potentially
        # slow, DB-backed) channel-context build and LLM payload assembly below —
        # otherwise the user sees nothing during that stretch.
        slack_progress.start_progress_poller(
            self.common_service, cached_entry, thread_ts, cached_entry.get("session_id", "")
        )

        try:
            channel_context, channel_context_refs = self._build_channel_context(
                cached_entry, channel_id, team_id, thread_ts, cleaned_string
            )
            payload = self.build_llm_payload(
                cached_entry,
                thread_ts,
                query_override=cleaned_string,
                channel_context=channel_context,
                channel_context_refs=channel_context_refs,
            )

            headers = {
                "x-tenant-id": cached_entry["tenant_id"],
                "x-user-id": cached_entry["user_id"],
            }

            self._attach_images(payload, thread_ts)
            self.query_llm_server(payload, headers)
        except requests.RequestException as e:
            LOG.debug(f"Query to LLM failed: {e}")
            slack_progress.stop_progress_stream(self.common_service, cached_entry, channel_id, team_id, thread_ts)
            status = getattr(getattr(e, "response", None), "status_code", None)
            error_response = self._safe_error_response(e)
            other_asker_name = self._other_asker_name(cached_entry, cached_entry.get("slack_user_id"), team_id)
            self.common_service.slack_reply_in_thread(
                channel_id, team_id, thread_ts, self._llm_error_reply(status, error_response, other_asker_name)
            )
        except Exception as e:
            LOG.debug(f"Query to LLM failed: {e}")
            slack_progress.stop_progress_stream(self.common_service, cached_entry, channel_id, team_id, thread_ts)
            self.common_service.slack_reply_in_thread(channel_id, team_id, thread_ts, get_llm_offline_message())

    @staticmethod
    def _with_llm_auth(headers):
        return {**headers, settings.llm_server_token_header: settings.llm_server_token}

    @staticmethod
    def _llm_payload_summary(payload):
        # The payload carries the user's question, channel history and images;
        # log ids and sizes only, never the content.
        return (
            f"session_id={payload.get('session_id')} account_id={payload.get('account_id')} "
            f"source={payload.get('source')} query_len={len(payload.get('query') or '')} "
            f"channel_context_len={len(payload.get('channel_context') or [])} "
            f"images={len(payload.get('images') or [])}"
        )

    @staticmethod
    def query_llm_server(payload, headers):
        result = None
        try:
            LOG.info("Sending request to LLM Server: %s", Events._llm_payload_summary(payload))
            url = settings.services.llm_server + LLM_CHAT_ENDPOINT
            result = requests.post(url, headers=Events._with_llm_auth(headers), json=payload, timeout=LLM_CHAT_TIMEOUT)
            result.raise_for_status()
        except requests.RequestException as e:
            LOG.error(
                "Failed to send request to LLM Server: %s, Response: %s",
                e,
                result.json() if result is not None else "No response",
            )
            raise
        except Exception as e:
            LOG.error("Unexpected error processing LLM response: %s", e)

    @staticmethod
    async def async_query_llm_server(payload, headers):
        try:
            LOG.info("Sending async request to LLM Server: %s", Events._llm_payload_summary(payload))
            url = settings.services.llm_server + LLM_CHAT_ENDPOINT
            async with aiohttp.ClientSession(timeout=LLM_CHAT_CLIENT_TIMEOUT) as session:
                async with session.post(url, headers=Events._with_llm_auth(headers), json=payload) as response:
                    if response.status >= 400:
                        error_response = None
                        try:
                            error_response = await response.json()
                        except Exception:
                            error_response = None
                        LOG.error(
                            "Failed to send async request to LLM Server: status=%s, Response: %s",
                            response.status,
                            error_response if error_response is not None else "No response",
                        )
                        raise LLMServerError(response.status, error_response)
        except aiohttp.ClientError as e:
            LOG.error("Failed to send async request to LLM Server: %s", e)
            raise
        except Exception as e:
            LOG.error("Unexpected error processing async LLM response: %s", e)

    @staticmethod
    def _llm_error_reply(status, error_response, other_asker_name=None):
        """
        Pick the user-facing reply for a failed LLM-server request.

        Budget exhaustion is detected primarily by HTTP status (429), mirroring
        the web app's ``mapUpstreamError``; the body sniff is a fallback for when
        the status code is unavailable. Pending-followup gets its own message,
        not "in progress" -- it's stalled on the user, not busy.
        """
        if is_conversation_pending_followup_error(error_response):
            return get_llm_pending_followup_message()
        if is_conversation_in_progress_error(error_response):
            return get_llm_busy_message(other_asker_name)
        if status == 429 or is_budget_exceeded_error(error_response):
            return get_budget_exceeded_message(error_response)
        return get_llm_offline_message()

    @staticmethod
    def _safe_error_response(e):
        """
        Best-effort parse of an LLM-server error body from a RequestException.

        Returns None when there is no response or the body is not valid JSON
        (e.g. an HTML error page from a proxy/load balancer on a 502/504). This
        must not raise: it runs inside an ``except`` block, and a JSONDecodeError
        here would escape past the outer ``except Exception`` fallback.
        """
        response = getattr(e, "response", None)
        if response is None:
            return None
        try:
            return response.json()
        except Exception:
            return None

    def update_llm_chat_feedback(self, payload, channel_id, team_id, thread_ts):
        try:
            cached_entry = self.cache.get_event_entry(thread_ts)
            if not cached_entry:
                return
            useful = payload.get("useful")
            if useful:
                notes = "User liked the Response"
            else:
                notes = "User disliked the Response"

            tenant_id = cached_entry.get("tenant_id")
            user_id = cached_entry.get("user_id")
            if not tenant_id or not user_id:
                # Without these, services-server rejects the request as unauthorized
                # (empty tenant/user can't pass HasAccountAccess). Bail before the POST
                # so we don't generate 4xx noise on a payload we know will be refused.
                LOG.warning("ai_feedback skipped: missing tenant_id or user_id in cached entry")
                return
            # AiFeedbackCreateRequest is a flat input type; do NOT wrap under "data".
            # (The earlier RPC mutation passed feedback_object={data:{...}} as the
            # $object variable, which was a long-standing schema mismatch — that path
            # silently no-op'd because RPC rejected it. Going direct gives us the
            # opportunity to send the right shape.)
            feedback_request = {
                "session_id": self._session_id(channel_id, thread_ts),
                "module": "new-investigation",
                "question": "",
                "llm_response": "",
                "user_corrected_response": "",
                "additional_notes": notes,
                "conversation_id": cached_entry["conversation_id"],
                "cloud_account_id": cached_entry["account_id"],
                "useful": useful,
            }
            # Post directly to services-server using the standard action envelope.
            # Matches the handler at api-server/services/api/actions_ai_feedback.go
            # (ai_feedback_create case), so we don't need a parallel REST endpoint
            # to be defined upstream.
            requests.post(
                settings.services.api_server + "/rpc/ai",
                json={
                    "action": {"name": "ai_feedback_create"},
                    "input": {"request": feedback_request},
                    "session_variables": {
                        "tenant_id": tenant_id,
                        "user_id": user_id,
                    },
                },
                headers={"X-ACTION-TOKEN": settings.action_api_server_token},
                timeout=10,
            )
            self.common_service.slack_reply_in_thread(channel_id, team_id, thread_ts, get_feedback_thanks_message())
        except Exception as e:
            LOG.error("Failed to update LLM chat feedback: %s", e)

    @staticmethod
    def call_event_analysis_api(event_id, account_id, user_id, tenant_id, timeout=1200, regenerate=False):
        try:
            # Call LLM server's event analysis endpoint directly
            url = settings.services.llm_server + "/v1/analyze/event"

            payload = {
                "input": {
                    "event_id": event_id,
                    "account_id": account_id,
                    "user_id": user_id,
                    "source": "InstantNotification",
                    "regenerate": regenerate,
                    "update_evidences": True,
                }
            }

            headers = Events._with_llm_auth(
                {"x-tenant-id": tenant_id, "x-user-id": user_id, "Content-Type": "application/json"}
            )

            LOG.info(f"Calling LLM server event analysis API: {url}")
            result = requests.post(url, headers=headers, json=payload, timeout=timeout)
            result.raise_for_status()

            response_data = result.json()
            return response_data.get("data", {})

        except Exception as e:
            LOG.error(f"Failed to call LLM server event analysis: {e}")
            raise

    def _reply_error(self, channel_id, team_id, thread_ts, message):
        if not message:
            message = "Something went wrong. Please try again later."
        try:
            self.common_service.slack_reply_in_thread(channel_id, team_id, thread_ts, f"{message}")
        except Exception as e:
            LOG.error("Failed to send error message to Slack: %s", e)

    def _other_asker_name(self, cached_entry: Optional[dict], this_asker: Optional[str], team_id: str) -> Optional[str]:
        """Display name of whoever's turn is actually in progress, when that's
        someone other than this_asker (the person about to be told to wait)."""
        in_progress_asker = cached_entry.get("in_progress_asker") if cached_entry else None
        if not in_progress_asker or in_progress_asker == this_asker:
            return None
        return self.common_service.get_slack_user_display_name(team_id, in_progress_asker)

    @staticmethod
    def _response_asker(payload, cached_entry: Optional[dict]) -> Optional[str]:
        """Who to <@mention>. Prefers payload.asker_ref over cached_entry's
        slack_user_id, which a later message in the same thread may have
        overwritten by the time this response arrives (#42744)."""
        asker_ref = getattr(payload, "asker_ref", None)
        if asker_ref:
            return asker_ref
        return cached_entry.get("slack_user_id") if cached_entry else None

    @staticmethod
    def _add_user_context_to_blocks(output_blocks: list, cached_entry: dict) -> list:
        if cached_entry and cached_entry.get("slack_user_id"):
            LOG.debug(f"Adding user context block for slack_user_id: {cached_entry['slack_user_id']}")
            context_blocks = Transformer.to_slack(ContextBlock(text=f"<@{cached_entry['slack_user_id']}>"))
            output_blocks += context_blocks
        else:
            LOG.debug("No slack_user_id found; skipping user context block.")
        return output_blocks

    @staticmethod
    def split_text(text: str, max_len: int = SLACK_TEXT_BLOCK_LIMIT) -> list[str]:
        if len(text) <= max_len:
            return [text.strip()]

        # Split on lines first and keep them joined with "\n" so headings/
        # bullets stay on their own line. _SENTENCE_PATTERN's "\s+" also
        # matches newlines, so splitting the whole text by sentence (as this
        # used to do) and rejoining fragments with a single space silently
        # collapsed every line break in a chunked message. Sentence/word
        # splitting is now only a fallback for a single line that alone
        # exceeds max_len, where there's no line break to preserve anyway.
        lines = text.split("\n")
        chunks, current = [], ""

        for line in lines:
            if len(line) > max_len:
                if current:
                    chunks.append(current.strip())
                    current = ""
                for sentence in re.split(_SENTENCE_PATTERN, line):
                    if len(sentence) > max_len:
                        words = sentence.split()
                        for word in words:
                            current = Events._split_chunk_on_words(chunks, current, max_len, word)
                    else:
                        current = Events._split_chunks(chunks, current, max_len, sentence)
                continue

            current = Events._split_chunks_on_lines(chunks, current, max_len, line)

        if current:
            chunks.append(current.strip())

        return chunks

    @staticmethod
    def _split_chunk_on_words(chunks, current, max_len, word):
        if len(word) > max_len:
            if current:
                chunks.append(current.strip())
            current = word
        else:
            current = Events._split_chunks(chunks, current, max_len, word)
        return current

    @staticmethod
    def _split_chunks(chunks, current, max_len, txt):
        if len(current) + len(txt) + 1 > max_len:
            if current:
                chunks.append(current.strip())
            current = txt
        else:
            current += (" " if current else "") + txt
        return current

    @staticmethod
    def _split_chunks_on_lines(chunks, current, max_len, line):
        if len(current) + len(line) + 1 > max_len:
            if current:
                chunks.append(current.strip())
            current = line
        else:
            current += ("\n" if current else "") + line
        return current

    @staticmethod
    def _plain_text_leaf(text: str) -> List[dict]:
        """Leftover-plain-text renderer passed to render_rich_segments: chunks
        by line (Events.split_text, falling back to sentence/word splitting
        only for a single line that alone exceeds the block limit) rather
        than generic.py's char-slice chunking, since this path is a
        fire-and-forget background reply with no fixed block budget to
        respect."""
        converted = Transformer.markdown_to_slack_markdown(text)
        blocks = [MarkdownBlock(text=chunk) for chunk in Events.split_text(converted) if chunk.strip()]
        return to_slack_dicts(blocks)

    def _send_message_with_fallback(self, channel_id: str, team_id: str, thread_ts: str, blocks: List[dict]) -> None:
        """Send ``blocks`` as one Slack message, bisecting and retrying in
        halves on a block-shape-specific rejection (see
        utils.rich_text_blocks.send_blocks_with_fallback). Any other failure
        (rate limiting, an expired token, a network blip, ...) propagates to
        handle_final_response's outer handler, which already sends the
        generic error reply once."""
        send_blocks_with_fallback(
            blocks,
            lambda b: self.common_service.slack_reply_in_thread(channel_id, team_id, thread_ts, b, False),
        )

    def _mark_finding_card_status(self, payload, channel_id: str, team_id: str, thread_ts: str, outcome: str):
        """Best-effort: flips the "Ask Nubi to Analyse!" finding card's status
        line once this webhook sees the analysis actually finish (``outcome``
        "completed"/"failed", mirroring
        actions_common._finalize_card_after_analysis's outcome mapping).

        Only meaningful for the event-analysis flow (conversation_id prefixed
        EVENT_CONVERSATION_SESSION_PREFIX): only there does
        llm_callbacks._handle_event_conversation resolve thread_ts from
        get_channel_and_ts_from_sent_notifications, making it the finding
        card's own message ts. A plain @mention reusing this prefix carries
        its own reply_ref instead, overriding thread_ts before this handler
        sees it -- so it safely falls through _has_finding_attachment below
        rather than touching the wrong message."""
        if not (payload.conversation_id or "").startswith(EVENT_CONVERSATION_SESSION_PREFIX):
            return
        from notifications_server.services import actions_common  # deferred: actions_common imports Events

        status_line = actions_common._analyzed_status_line() if outcome == "completed" else None
        try:
            live = self.common_service.get_message_attachments(channel_id, team_id, thread_ts, thread_ts)
            if live and actions_common._has_finding_attachment(live):
                self.common_service.update_slack_message_attachments(
                    channel_id, team_id, thread_ts, actions_common._with_status_line(live, status_line)
                )
        except Exception as e:
            LOG.debug("Failed to update finding card status after analysis: %s", e)

    def handle_watch_registered(self, payload, cached_entry, channel_id: str, thread_ts: str, team_id: str):
        """Claim the 'watching…' indicator for this watch. Does not post — the
        turn's own final response does (see _post_watch_indicator)."""
        watch_id = getattr(payload, "watch_id", None)
        if not watch_id:
            LOG.debug("watch_registered received without watch_id; skipping")
            return

        try:
            # One atomic SET NX carrying the full coordinates: proves Redis is
            # healthy (never claim what we can't later resolve), dedups concurrent
            # registrations, and leaves no window where the key exists without its
            # channel/thread. False -> skip; the reply fallback stands.
            #
            # Deliberately not posted here. This callback fires while the agent
            # is still composing, ~20s before its answer reaches the thread, so
            # posting now strands "Watching…" above the message it refers to.
            # Record the intent against the thread instead; handle_final_response
            # posts it once the answer is out, where it reads as the last word.
            claimed = self.cache.cache_watch_status(
                watch_id,
                {
                    "channel_id": channel_id,
                    "thread_ts": thread_ts,
                    "status_msg_ts": "PENDING",
                    "team_id": team_id,
                    "platform": "slack",
                },
                nx=True,
            )
            if not claimed:
                LOG.debug(
                    "watch_registered: watch_id=%s already claimed or Redis unavailable; skipping indicator", watch_id
                )
                return

            event_cache.update_event_entry(thread_ts, pending_watch_id=watch_id)
            LOG.debug("Deferred watch in-progress indicator for watch_id=%s until final response", watch_id)
        except Exception as e:
            self.cache.remove_watch_status(watch_id)
            LOG.warning("Failed to claim watch in-progress indicator for watch_id=%s: %s", watch_id, e)

    def _post_watch_indicator(self, watch_id: str, channel_id: str, team_id: str, thread_ts: str) -> None:
        """Post the deferred "watching…" message and record its ts so the watch's
        terminal callback can delete it. Skipped when the watch already finished
        (its status entry is gone), so a watch that beats the final response back
        can't leave an indicator pointing at nothing."""
        try:
            if not self.cache.get_watch_status(watch_id):
                LOG.debug("watch_id=%s already terminated; not posting indicator", watch_id)
                return
            status_text = "🔭 *Watching…* I'll update this message as soon as it's done."
            blocks = Transformer.to_slack(MarkdownBlock(text=status_text))
            status_msg_ts = self.common_service.slack_reply_in_thread_as_blocks(channel_id, team_id, thread_ts, blocks)
            if not status_msg_ts:
                # Post failed -> drop claim + marker so the terminal callback
                # just replies and later turns don't retry.
                self.cache.remove_watch_status(watch_id)
                event_cache.remove_event_keys(thread_ts, ["pending_watch_id"])
                return
            self.cache.cache_watch_status(
                watch_id,
                {
                    "channel_id": channel_id,
                    "thread_ts": thread_ts,
                    "status_msg_ts": status_msg_ts,
                    "team_id": team_id,
                    "platform": "slack",
                },
            )
            # remove_event_keys, not update_event_entry(...=None): the latter
            # drops None values, so it can't clear a field (see cache.py).
            event_cache.remove_event_keys(thread_ts, ["pending_watch_id"])
            LOG.debug("Posted watch in-progress indicator for watch_id=%s (ts=%s)", watch_id, status_msg_ts)
        except Exception as e:
            # Drop claim + marker, else every later turn in the thread retries
            # this and orphans another "Watching…".
            self.cache.remove_watch_status(watch_id)
            event_cache.remove_event_keys(thread_ts, ["pending_watch_id"])
            LOG.warning("Failed to post watch in-progress indicator for watch_id=%s: %s", watch_id, e)

    def handle_final_response(self, payload, cached_entry, channel_id: str, thread_ts: str, team_id: str):
        # If this final closes out a watch, post the result as a new message (so
        # Slack actually notifies) and retire the "watching…" placeholder after.
        watch_id = getattr(payload, "watch_id", None)
        watch_status = self.cache.get_watch_status(watch_id) if watch_id else None
        try:
            # llm-server's per-stage webhooks (no reply_ref) duplicate what the
            # actions_common poller already posts -- only a real @mention reply
            # (has reply_ref) should reach here.
            if (payload.conversation_id or "").startswith(EVENT_CONVERSATION_SESSION_PREFIX) and not payload.reply_ref:
                return

            # Live-turn side effect, keyed on thread_ts not on the watch: a
            # watch's terminal callback must not settle another turn's panel.
            if not watch_id:
                slack_progress.stop_progress_stream(self.common_service, cached_entry, channel_id, team_id, thread_ts)
            response_text = payload.response
            view_url = self._diagram_view_url(cached_entry)

            slack_groups = render_rich_segments(
                response_text,
                self._plain_text_leaf,
                view_url,
                upload_image=lambda filename, contents: self.common_service.upload_file_for_inline_embed(
                    team_id, filename, contents
                ),
            )

            if not slack_groups:
                # response_text was empty/whitespace-only, so nothing survived the
                # chunk.strip() filter - still send one message so the thread gets
                # a reply. (render_mermaid_code always returns >=1 block, so this
                # can only happen when there was no mermaid segment either.)
                slack_groups = [Transformer.to_slack(MarkdownBlock(text=response_text.strip()))]

            asker = self._response_asker(payload, cached_entry)
            if asker:
                slack_groups[-1] = slack_groups[-1] + Transformer.to_slack(ContextBlock(text=f"<@{asker}>"))

            messages = batch_slack_groups(slack_groups, SLACK_MAX_BLOCKS_PER_MESSAGE)

            for blocks in messages:
                self._send_message_with_fallback(channel_id, team_id, thread_ts, blocks)

            self._mark_finding_card_status(payload, channel_id, team_id, thread_ts, outcome="completed")

            # Retire the "watching…" placeholder, but only once the result has
            # actually landed. A chat.update fires no Slack notification, so a
            # watch the user asked to be told about would resolve silently in a
            # thread they stopped reading; posting the result as a new message
            # pings them and lands it in thread order. Delete after the post,
            # never before — a delete-then-failed-post leaves them with nothing.
            status_msg_ts = watch_status.get("status_msg_ts") if watch_status else None
            if status_msg_ts and status_msg_ts != "PENDING":
                self.common_service.delete_slack_message(channel_id, team_id, status_msg_ts)

            # A watch registered during this turn deferred its indicator to here
            # (see handle_watch_registered) so it lands under the answer instead
            # of above it. Only for the turn's own final — the watch's terminal
            # callback carries watch_id and is the thing that removes it.
            pending_watch_id = cached_entry.get("pending_watch_id") if cached_entry else None
            if not watch_id and pending_watch_id:
                self._post_watch_indicator(pending_watch_id, channel_id, team_id, thread_ts)

            # Same reason as stop_progress_stream above — a watch terminating
            # mid-turn must not mark an unrelated in-flight turn COMPLETED.
            if cached_entry and not watch_id:
                event_cache.update_event_entry(thread_ts, status="COMPLETED")
                event_cache.remove_event_keys(thread_ts, ["in_progress_asker"])
                LOG.debug("Conversation marked as COMPLETED.")

            if len(messages) > 1:
                LOG.debug(f"Response was split into {len(messages)} messages due to size limit")
        except Exception as e:
            LOG.error(f"Failed to process LLM server response: {e}")
            asker = self._response_asker(payload, cached_entry)
            mention = f"<@{asker}> " if asker else ""
            self.reply(
                channel_id,
                team_id,
                thread_ts,
                f"{mention}Hey! The investigation finished, but I can't show results. Try again.",
            )
            self._mark_finding_card_status(payload, channel_id, team_id, thread_ts, outcome="failed")
        finally:
            # Always drop the tracked status (error path included) so a failed edit
            # or "PENDING" leftover can't orphan the key for its full 25h TTL.
            if watch_status:
                self.cache.remove_watch_status(watch_id)

    @staticmethod
    def _diagram_view_url(cached_entry: Optional[dict]) -> Optional[str]:
        """URL to view a Mermaid diagram rendered in the web app, when we have
        enough context to build one (same link used for follow-up options)."""
        account_id = cached_entry.get("account_id") if cached_entry else None
        session_id = cached_entry.get("session_id") if cached_entry else None
        if not (account_id and session_id):
            return None
        return f"{settings.base_url}/ask-nudgebee?accountId={account_id}&session_id={session_id}"

    @staticmethod
    def _build_followup_action_elements(followup_options, cached_entry):
        """Returns (elements, shown_count). `shown_count` is None when every
        option is shown, otherwise the number actually rendered — so the
        caller can tell the user more options exist beyond what's shown."""
        account_id = cached_entry.get("account_id") if cached_entry else None
        session_id = cached_entry.get("session_id") if cached_entry else None

        if len(followup_options) > FOLLOWUP_OPTIONS_THRESHOLD and account_id and session_id:
            url = f"{settings.base_url}/ask-nudgebee?accountId={account_id}&session_id={session_id}"
            # Slack caps static_select option text/value at 75 chars, and rejects the whole
            # payload if truncation collapses two options into the same value — dedup after
            # truncating, and recompute the shown count from what's left rather than assuming
            # it's still exactly the pre-truncation slice length.
            sanitized_options = list(
                dict.fromkeys(
                    Transformer.apply_length_limit(str(option), 75)
                    for option in followup_options[:FOLLOWUP_OPTIONS_THRESHOLD]
                    if option is not None
                )
            )
            return [
                {
                    "type": "static_select",
                    "placeholder": {"type": "plain_text", "text": "Select an option"},
                    "options": [
                        {"text": {"type": "plain_text", "text": opt}, "value": opt} for opt in sanitized_options
                    ],
                    "action_id": "select_followup_option_dropdown",
                },
                {
                    "type": "button",
                    "text": {"type": "plain_text", "text": f"See all {len(followup_options)} options"},
                    "url": url,
                    "action_id": "open_followup_in_ui",
                },
            ], len(sanitized_options)

        if len(followup_options) <= 3:
            return [
                {
                    "type": "button",
                    "text": {"type": "plain_text", "text": option},
                    "value": option,
                    "action_id": f"select_followup_option--{option}",
                }
                for option in followup_options
            ], None

        # Cap at Slack's hard limit as a safety net in case the UI-link branch
        # above was skipped (e.g., cached_entry missing account_id/session_id).
        truncated = len(followup_options) > SLACK_STATIC_SELECT_MAX_OPTIONS
        return [
            {
                "type": "static_select",
                "placeholder": {"type": "plain_text", "text": "Select an option"},
                "options": [
                    {"text": {"type": "plain_text", "text": option}, "value": option}
                    for option in followup_options[:SLACK_STATIC_SELECT_MAX_OPTIONS]
                ],
                "action_id": "select_followup_option_dropdown",
            }
        ], (SLACK_STATIC_SELECT_MAX_OPTIONS if truncated else None)

    @staticmethod
    def _remediation_approval_card(follow_up, cached_entry):
        """The buttons of a remediation step's approval asked in an alert's thread (#40734): Approve and Deny (Approve
        anyway and Deny and re-check when the investigation is newer than the plan), each opening a note modal
        (remediation_actions.py). None for any other follow-up, which keeps its own options."""
        key = str(follow_up.get("confirmationKey") or "")
        if not (cached_entry and cached_entry.get("alert_thread") and key.startswith("run_step:")):
            return None
        recheck = bool((follow_up.get("remediation") or {}).get("recheck"))
        choices = (
            [("yes", "Approve anyway", "primary"), ("norecheck", "Deny and re-check", "danger")]
            if recheck
            else [("yes", "Approve", "primary"), ("no", "Deny", "danger")]
        )
        elements = [
            {
                "type": "button",
                "text": {"type": "plain_text", "text": label},
                "action_id": f"remediation_answer_{answer}",
                "value": json.dumps({"k": "answer", "a": answer}),
                "style": style,
            }
            for answer, label, style in choices
        ]
        hint = "_Each button opens a short form with an optional note; your answer counts once you submit it._"
        if recheck:
            hint = "_The investigation was refreshed after these fixes. " + hint[1:]
        return Transformer.to_slack(ContextBlock(text=hint)) + [{"type": "actions", "elements": elements}]

    def handle_followup_response(self, payload, cached_entry, channel_id: str, thread_ts: str, team_id: str):
        try:
            slack_progress.stop_progress_stream(self.common_service, cached_entry, channel_id, team_id, thread_ts)
            follow_up = json.loads(payload.response)
            # The question is llm-server markdown ("**name**"); Slack's mrkdwn bolds with single asterisks. Converted
            # once, so the answered card's "I asked" quote shows it the same way.
            followup_question = Transformer.markdown_to_slack_markdown(str(follow_up.get("question") or ""))
            followup_options = follow_up.get("followupOptions", [])
            agent_id = follow_up.get("agent_id", "")
            message_id = follow_up.get("message_id", "")

            blocks = Transformer.to_slack(MarkdownBlock(text=followup_question))
            approval = self._remediation_approval_card(follow_up, cached_entry)
            if approval is not None:
                blocks += approval
            elif followup_options:
                elements, shown = self._build_followup_action_elements(followup_options, cached_entry)
                if shown is not None:
                    blocks += Transformer.to_slack(
                        ContextBlock(text=f"_Showing {shown} of {len(followup_options)} options._")
                    )
                blocks.append({"type": "actions", "elements": elements})
            else:
                # Free-text follow-up: Slack has no inline input field, so tell the user
                # they should reply by @mentioning the bot in this thread with their answer.
                blocks += Transformer.to_slack(
                    ContextBlock(text="_Reply by mentioning me in this thread with your answer._")
                )

            # An event-analysis clarification (surfaced from the event-<fingerprint> conversation by
            # actions_common._surface_event_clarification, not a real llm-server webhook) carries its own
            # investigation link on the payload -- the final write-up always has one, but this path otherwise
            # posted with none at all when the clarification was the first thing shown in the thread.
            investigation_url = getattr(payload, "investigation_url", None)
            if investigation_url:
                blocks += Transformer.to_slack(
                    ContextBlock(text=f"<{investigation_url}|View in {settings.urls.branding_name}>")
                )

            if cached_entry:
                event_cache.update_event_entry(thread_ts, agent_id=agent_id, message_id=message_id)
                # An "Ask Nubi to Analyse!" run resumes a distinct
                # `event-<fingerprint>` conversation, not this thread's chat
                # session — record which one so _submit_followup answers the
                # right conversation and takes the event-analysis code path.
                # Not for a message in an alert's thread (#40734): its answer goes back as a reply in this thread,
                # with its reply_ref, which is how llm-server knows the answer came from Slack.
                if (payload.conversation_id or "").startswith("event-") and not cached_entry.get("alert_thread"):
                    event_cache.update_event_entry(
                        thread_ts,
                        followup_session_id=payload.session_id or payload.conversation_id,
                        event_analysis_followup=True,
                    )
                asker = self._response_asker(payload, cached_entry)
                if asker:
                    blocks += Transformer.to_slack(ContextBlock(text=f"<@{asker}>"))

            followup_msg_ts = self.common_service.slack_reply_in_thread_as_blocks(
                channel_id, team_id, thread_ts, blocks
            )

            if followup_msg_ts:
                event_cache.update_event_entry(
                    thread_ts, followup_msg_ts=followup_msg_ts, followup_question=followup_question
                )

        except (json.JSONDecodeError, KeyError) as e:
            LOG.warning(f"Failed to parse follow-up response as JSON: {e}. Using raw response.")
            self.reply(channel_id, team_id, thread_ts, payload.response)
        except Exception as e:
            # Mirrors handle_final_response/handle_error_response's outer catch.
            # Without this, a failure while posting the follow-up (e.g. the
            # resolved Slack installation is the wrong app when two bots share
            # a team_id, or any other Slack API error) propagated uncaught up
            # to the /llm/response route, which turned it into a 500 that
            # llm-server only logs at Debug. The question never reached the
            # thread, so the user had no way to answer it and the conversation
            # sat WAITING indefinitely.
            LOG.error(f"Failed to send follow-up question to Slack: {e}", exc_info=True)
            asker = self._response_asker(payload, cached_entry)
            message = get_generic_error_message()
            if asker:
                message = f"<@{asker}> {message}"
            try:
                self.reply(channel_id, team_id, thread_ts, message)
            except Exception as reply_err:
                LOG.error(f"Failed to send fallback error message to Slack: {reply_err}", exc_info=True)

    def handle_error_response(self, payload, cached_entry, channel_id: str, thread_ts: str, team_id: str):
        """Tell the thread the run failed. ``payload.response`` is a raw
        upstream error string, never posted verbatim -- sniffed here for the
        pending-followup/in-progress guards to pick an accurate message
        instead of the generic one."""
        # Same rule as handle_final_response: an event run without reply_ref was
        # started by the alert pipeline or the Analyse poller, not by a question,
        # so nobody here is waiting on it (the poller posts its own failure; the
        # router has already logged this one).
        if (payload.conversation_id or "").startswith(EVENT_CONVERSATION_SESSION_PREFIX) and not payload.reply_ref:
            return

        slack_progress.stop_progress_stream(self.common_service, cached_entry, channel_id, team_id, thread_ts)

        asker = self._response_asker(payload, cached_entry)
        if is_conversation_pending_followup_error(payload.response):
            message = get_llm_pending_followup_message()
        elif is_conversation_in_progress_error(payload.response):
            # The rejected message isn't the in-progress one -- whoever's turn
            # this busy reply names is still running, so its claim stays.
            message = get_llm_busy_message(self._other_asker_name(cached_entry, asker, team_id))
        else:
            message = get_generic_error_message()
            if cached_entry:
                event_cache.remove_event_keys(thread_ts, ["in_progress_asker"])
        if asker:
            message = f"<@{asker}> {message}"

        self.reply(channel_id, team_id, thread_ts, message)
        self._mark_finding_card_status(payload, channel_id, team_id, thread_ts, outcome="failed")

        if cached_entry:
            event_cache.update_event_entry(thread_ts, status="FAILED")

    # ==================== Teams Response Handlers ====================

    async def handle_teams_final_response(self, payload, cached_entry, conversation_id: str):
        try:
            response_text = payload.response
            conversation_ref = cached_entry.get("conversation_reference")
            teams_account_id = cached_entry.get("teams_id")

            if not conversation_ref:
                LOG.error("No conversation reference found in cached entry for Teams response")
                return

            if not await self._deliver_teams_answer(cached_entry, conversation_id, response_text):
                await self.common_service.teams_reply_from_conversation_reference(
                    conversation_ref, response_text, teams_account_id
                )

            await event_cache.aio.update_event_entry(conversation_id, status="COMPLETED")
            LOG.debug("Teams conversation marked as COMPLETED.")

        except Exception as e:
            LOG.error(f"Failed to process Teams LLM response: {e}")
            if cached_entry.get("conversation_reference"):
                await self.common_service.teams_reply_from_conversation_reference(
                    cached_entry.get("conversation_reference"),
                    "Hey! The investigation finished, but I can't show results. Try again.",
                    cached_entry.get("teams_id"),
                )

    async def handle_teams_followup_response(self, payload, cached_entry, conversation_id: str):
        try:
            follow_up = json.loads(payload.response)
            followup_question = f"{follow_up.get('question', '')}"
            followup_options = follow_up.get("followupOptions", [])
            agent_id = follow_up.get("agent_id", "")
            message_id = follow_up.get("message_id", "")

            conversation_ref = cached_entry.get("conversation_reference")
            teams_account_id = cached_entry.get("teams_id")

            if not conversation_ref:
                LOG.error("No conversation reference found in cached entry for Teams followup")
                return

            if teams_remediation.followup_card_needed(follow_up, cached_entry):
                await self._post_teams_approval_card(follow_up, cached_entry, conversation_id)
                return

            if followup_options:
                # Create Adaptive Card with clickable buttons for follow-up options
                adaptive_card = self.common_service.create_teams_followup_card(followup_question, followup_options)
                if not await teams_thinking.replace(conversation_id, conversation_ref, card_activity(adaptive_card)):
                    await self.common_service.teams_reply_with_card_from_conversation_reference(
                        conversation_ref, adaptive_card, teams_account_id
                    )
            elif not await teams_thinking.replace(
                conversation_id, conversation_ref, Activity(type=ActivityTypes.message, text=followup_question)
            ):
                # No options, just send the question as text
                await self.common_service.teams_reply_from_conversation_reference(
                    conversation_ref, followup_question, teams_account_id
                )

            if cached_entry:
                await event_cache.aio.update_event_entry(conversation_id, agent_id=agent_id, message_id=message_id)

        except (json.JSONDecodeError, KeyError) as e:
            LOG.warning(f"Failed to parse Teams follow-up response as JSON: {e}. Using raw response.")
            conversation_ref = cached_entry.get("conversation_reference")
            if conversation_ref and not await teams_thinking.replace(
                conversation_id, conversation_ref, Activity(type=ActivityTypes.message, text=payload.response)
            ):
                await self.common_service.teams_reply_from_conversation_reference(
                    conversation_ref, payload.response, cached_entry.get("teams_id")
                )

    async def _post_teams_approval_card(self, follow_up, cached_entry, conversation_id: str):
        """A plan step's approval in an alert's Teams thread: the signed approval card, in place of the Thinking
        card when there is one. Only that card answers it: the agent and message ids an earlier follow-up cached
        in the thread are dropped, and these are never cached, so no unsigned button or typed reply answers it."""
        ref = cached_entry.get("conversation_reference") or {}
        card = teams_remediation.approval_card(follow_up, cached_entry)
        activity = card_activity(card)
        await event_cache.aio.remove_event_keys(conversation_id, ["agent_id", "message_id"])
        message_id = await teams_thinking.replace(conversation_id, ref, activity)
        if not message_id:
            try:
                message_id = await asyncio.to_thread(
                    get_sender().send, ref.get("service_url"), ref.get("conversation_id"), activity
                )
            except TeamsBotError as e:
                LOG.warning("Posting a Teams approval card in %s failed: %s", conversation_id, e)
                await self.common_service.teams_reply_from_conversation_reference(
                    ref, TEAMS_APPROVAL_NOT_POSTED, cached_entry.get("teams_id")
                )
                return
        if message_id:
            await asyncio.to_thread(
                teams_remediation.store_approval_card, cached_entry, ref.get("conversation_id"), message_id, card
            )

    async def handle_teams_error_response(self, payload, cached_entry, conversation_id: str):
        """Tell the Teams thread the run failed. ``payload.response`` is a raw
        upstream error string, so it is logged by the caller and never posted."""
        conversation_ref = cached_entry.get("conversation_reference")
        if not conversation_ref:
            LOG.error("No conversation reference found in cached entry for Teams error response")
            return

        try:
            message = get_generic_error_message()
            if not await teams_thinking.replace(
                conversation_id, conversation_ref, Activity(type=ActivityTypes.message, text=message)
            ):
                await self.common_service.teams_reply_from_conversation_reference(
                    conversation_ref, message, cached_entry.get("teams_id")
                )
            await event_cache.aio.update_event_entry(conversation_id, status="FAILED")
        except Exception as e:
            LOG.error("Failed to send Teams error reply: %s", e)

    async def _deliver_teams_answer(self, cached_entry, thread_ts, text) -> bool:
        """Send Nubi's answer as a card, in place of the Thinking card when there
        is one. False when it wasn't sent, so the caller sends it as text."""
        ref = cached_entry.get("conversation_reference") or {}
        card = answer_id = None
        if settings.ms_teams.answer_cards_enabled:
            try:
                card, answer_id = self._teams_answer_card(cached_entry, text)
            except Exception as e:
                LOG.warning("Rendering a Teams answer card failed, sending text: %s", e)
        activity = card_activity(card) if card else Activity(type=ActivityTypes.message, text=text)
        message_id = await teams_thinking.replace(thread_ts, ref, activity)
        if not message_id and not card:
            return False
        if not message_id:
            try:
                message_id = await asyncio.to_thread(
                    get_sender().send, ref.get("service_url"), ref.get("conversation_id"), activity
                )
            except TeamsBotError as e:
                LOG.warning("Sending a Teams answer card in %s failed: %s", thread_ts, e)
                return False
        if card and answer_id:
            self._store_teams_answer(cached_entry, ref, message_id, card)
        return True

    @staticmethod
    def _teams_answer_card(cached_entry, text):
        """(card, answer_id) for an answer, or (None, None) when it's too big for one.
        answer_id is None when the card has no feedback buttons."""
        account_id, session_id = cached_entry.get("account_id"), cached_entry.get("session_id")
        url = f"{settings.base_url}/ask-nudgebee?accountId={account_id}&session_id={session_id}"
        view = [{"type": "Action.OpenUrl", "title": f"View in {settings.urls.branding_name}", "url": url}]
        answer_id = uuid.uuid4().hex
        feedback = []
        if account_id and session_id and cached_entry.get("tenant_id"):
            feedback = card_actions.feedback_actions(cached_entry["tenant_id"], account_id, answer_id, session_id)
        card = answer_card(text, view + feedback)
        if feedback and not card_actions.fits(card):
            card, feedback = answer_card(text, view), []
        if not card_actions.fits(card):
            return None, None
        return card, (answer_id if feedback else None)

    @staticmethod
    def _store_teams_answer(cached_entry, ref, message_id, card) -> None:
        """Store an answer card with feedback buttons, so a click can update it."""
        row = card_actions.card_row(
            cached_entry.get("tenant_id"),
            cached_entry.get("account_id"),
            None,
            ref.get("conversation_id"),
            message_id,
            card,
            "answer",
        )
        if row is None:
            return
        try:
            card_actions.store(delivery_records.fill(row))
        except Exception as e:
            LOG.warning("Storing Teams answer card %s failed; its feedback buttons won't update: %s", message_id, e)

    # ==================== Teams Bot Messaging Methods ====================

    @staticmethod
    def _extract_activity_info(activity: Activity):
        conversation_id = activity.conversation.id
        aad_user_id = activity.from_property.aad_object_id if activity.from_property else None
        message_text = activity.text or ""
        message_id = activity.id
        channel_data = activity.channel_data or {}
        teams_account_id = (
            isinstance(channel_data, dict)
            and isinstance(channel_data.get("tenant"), dict)
            and channel_data["tenant"].get("id")
        ) or None
        return conversation_id, aad_user_id, message_text, message_id, teams_account_id

    @staticmethod
    def _is_bot_message(activity: Activity) -> bool:
        return activity.from_property and activity.from_property.role == "bot"

    @staticmethod
    def _is_cluster_selection(activity: Activity) -> bool:
        return bool(activity.value and isinstance(activity.value, dict) and "cluster" in activity.value)

    @staticmethod
    def _is_followup_selection(activity: Activity) -> bool:
        return bool(
            activity.value
            and isinstance(activity.value, dict)
            and activity.value.get("action_type") == "select_followup_option"
        )

    async def _teams_workspaces(self, activity) -> Set[str]:
        """The workspaces this Teams conversation may act in: the team's owner in
        a channel (none while the team isn't connected), or in a personal or
        group chat every workspace with a team connected in its Microsoft tenant."""

        def load():
            with Session(self.session.get_bind()) as session:
                return workspaces_for(session, activity)

        return await asyncio.to_thread(load)

    async def _reply_team_not_connected(self, activity, teams_account_id):
        """In a team that isn't connected: a connect link for whoever mentioned the
        bot, when they can have one, or how to get the team connected."""
        if mentions_bot(activity) and not card_actions.is_card_action(activity):
            url, reason = await connect_link.mention_link(activity)
        else:
            url, reason = None, None
        if url:
            card = self.common_service.create_teams_connect_card(url)
        elif reason == connect_link.RATE_LIMITED:
            await self.common_service.teams_reply(activity, connect_link.LINK_ALREADY_SENT, teams_account_id)
            return
        else:
            card = self.common_service.create_teams_not_connected_card()
        await self.common_service.teams_reply_with_card(activity, card, teams_account_id)

    async def _reply_unidentified_user(self, activity, aad_user_id, teams_account_id):
        LOG.warning(f"Unable to get email for Teams user {aad_user_id}")
        await self.common_service.teams_reply(
            activity,
            get_user_not_found_message(),
            teams_account_id,
        )

    async def _reply_empty_message(self, activity, teams_account_id):
        await self.common_service.teams_reply(activity, get_empty_message_response(), teams_account_id)

    async def _handle_exit(self, activity, thread_ts, teams_account_id):
        await self.cache.aio.remove_event_entry(thread_ts)
        await self.common_service.teams_reply(activity, get_exit_message(), teams_account_id)

    async def _handle_processing_error(self, activity, exception, teams_account_id):
        LOG.exception(f"Error handling Teams message event: {exception}")
        try:
            await self.common_service.teams_reply(
                activity,
                "Oops — I ran into a hiccup processing that. \nCan you try again in a moment?",
                teams_account_id,
            )
        except Exception as reply_error:
            LOG.error(f"Failed to send error reply to Teams: {reply_error}")

    async def handle_message_event(self, activity: Activity):
        teams_account_id = None
        try:
            conversation_id, aad_user_id, message_text, message_id, teams_account_id = self._extract_activity_info(
                activity
            )

            if self._is_bot_message(activity):
                LOG.debug("Skipping bot's own message")
                return

            workspaces = await self._teams_workspaces(activity)
            if in_team(activity) and not workspaces:
                await self._reply_team_not_connected(activity, teams_account_id)
                return

            user_email = await self.common_service.get_teams_user_info(aad_user_id, teams_account_id, activity)
            if not user_email:
                await self._reply_unidentified_user(activity, aad_user_id, teams_account_id)
                return

            thread_ts = conversation_id

            if card_actions.is_card_action(activity):
                await card_actions.handle(self.common_service, activity, user_email, teams_account_id)
                return

            # A message in an alert's thread is about that alert, so it runs on the alert's account, and whoever
            # can't access that account is told so, on every message or pick, not only the thread's first.
            alert = self._teams_alert_of_thread(conversation_id, workspaces)
            if alert and not await self._alert_account_user_async(alert, user_email):
                await self.common_service.teams_reply(activity, NO_ALERT_ACCOUNT_ACCESS, teams_account_id)
                return

            if self._is_cluster_selection(activity):
                await self._handle_teams_cluster_selection_and_query_llm(
                    activity, activity.value["cluster"], thread_ts, teams_account_id, workspaces
                )
                return

            if self._is_followup_selection(activity):
                followup_option = activity.value.get("followup_option")
                if followup_option:
                    await self._handle_teams_followup_selection_and_query_llm(
                        activity, followup_option, thread_ts, teams_account_id, user_email, workspaces
                    )
                else:
                    LOG.warning("Follow-up selection activity received without a followup_option value.")
                return

            cleaned_text = message_text.strip()
            if not cleaned_text:
                await self._reply_empty_message(activity, teams_account_id)
                return

            if cleaned_text in ["exit", "/exit"]:
                await self._handle_exit(activity, thread_ts, teams_account_id)
                return

            if alert and await asyncio.to_thread(self._teams_loop_on, alert):
                if await self._handle_teams_alert_thread(activity, alert, cleaned_text, teams_account_id, user_email):
                    return

            cached_entry = await self.cache.aio.get_event_entry(thread_ts)
            if cached_entry and cached_entry.get("account_id") and str(cached_entry.get("tenant_id")) in workspaces:
                LOG.debug(f"Continuing existing Teams conversation for {conversation_id}")
                user_id = await self._thread_sender_async(cached_entry, user_email)
                if not user_id:
                    await self.common_service.teams_reply(
                        activity, get_thread_account_not_accessible(), teams_account_id
                    )
                    return
                await self.cache.aio.update_event_entry(thread_ts, text=cleaned_text, user_id=user_id)
                cached_entry = {**cached_entry, "user_id": user_id}
                await self._process_teams_message(activity, cached_entry, cleaned_text, teams_account_id)
                return

            await self._request_account_confirmation_and_cache_event(
                aad_user_id,
                activity,
                cleaned_text,
                conversation_id,
                message_id,
                teams_account_id,
                thread_ts,
                user_email,
                workspaces,
                alert=alert,
            )

        except Exception as e:
            await self._handle_processing_error(activity, e, teams_account_id)

    async def _request_account_confirmation_and_cache_event(
        self,
        aad_user_id,
        activity,
        cleaned_text,
        conversation_id,
        message_id,
        teams_account_id,
        thread_ts,
        user_email,
        workspaces,
        alert=None,
    ):
        user_id, tenants = validate_and_get_user_tenants(user_email)
        # A team channel sees only the team's workspace; a personal or group chat,
        # the asker's workspaces that have a team connected in this Microsoft tenant.
        tenants = [t for t in tenants or [] if str(t) in workspaces]

        if not user_id or not tenants:
            LOG.warning("No Nudgebee account found for Teams user email: %s", user_email)
            await self.common_service.teams_reply(
                activity,
                get_user_not_found_message(),
                teams_account_id,
            )
            return

        conversation_ref = self._extract_conversation_reference(activity)
        session_id = self._teams_session_id(conversation_id, message_id)

        event_entry = {
            "event_id": message_id,
            "text": cleaned_text,
            "user_id": user_id,
            "aad_user_id": aad_user_id,
            "conversation_id": conversation_id,
            "teams_id": teams_account_id,
            "session_id": session_id,
            "platform": "ms_teams",
            "conversation_reference": conversation_ref,
        }
        await self.cache.aio.cache_event_entry(thread_ts, event_entry)

        # handle_message_event has checked the asker can access the alert's account.
        if alert:
            await self.cache.aio.update_event_entry(thread_ts, alert_context=alert["context"])
            await self._handle_mapped_account_teams(
                {"id": alert["account_id"]}, thread_ts, activity, cleaned_text, teams_account_id
            )
            return

        mapped_account = await self._resolve_mapped_account_async(
            "ms_teams", card_actions.channel_of(conversation_id), user_id, tenants
        )
        if mapped_account:
            await self._handle_mapped_account_teams(mapped_account, thread_ts, activity, cleaned_text, teams_account_id)
            return

        valid_accounts = await self._get_valid_accounts_async(user_id, tenants)

        if valid_accounts:
            await self.cache.aio.update_event_entry(
                thread_ts, offered_account_ids=[acc["id"] for acc in valid_accounts]
            )
            card = self.common_service.create_teams_cluster_selection_card(valid_accounts)
            await self.common_service.teams_reply_with_card(activity, card, teams_account_id)
            LOG.debug(f"Sent account selection card with {len(valid_accounts)} options to Teams user")
        else:
            await self.common_service.teams_reply(
                activity,
                get_account_not_accessible_message(),
                teams_account_id,
            )

    def _teams_alert_of_thread(self, conversation_id, workspaces):
        """The alert card a Teams thread hangs off, as {tenant_id, account_id,
        context}, or None outside an alert's thread, or for an alert with no
        account recorded. Only the conversation's workspaces are looked in.
        Never fatal."""
        root = card_actions.thread_root_of(conversation_id)
        if not root:
            return None
        stored, tenant_id = None, None
        try:
            for tenant_id in sorted(workspaces):
                stored = card_actions.stored_card(tenant_id, card_actions.channel_of(conversation_id), root)
                if stored:
                    break
        except Exception as e:
            LOG.warning("Looking up the Teams card under thread %s failed: %s", conversation_id, e)
            return None
        if not stored or stored["kind"] != "finding" or not stored["account_id"]:
            return None
        return {
            "tenant_id": tenant_id,
            "account_id": stored["account_id"],
            "fingerprint": stored.get("fingerprint"),
            "context": card_actions.card_text(stored["card"])[:TEAMS_ALERT_CONTEXT_LIMIT],
        }

    def _teams_loop_on(self, alert) -> bool:
        """Whether the remediation loop is on for an alert's tenant (its Teams thread then joins the alert's
        conversation). Never fatal: a flag that can't be read counts as off here, so the thread works as before."""
        if not alert.get("fingerprint"):
            return False
        try:
            from notifications_server.services.remediation_thread import loop_on

            with Session(self.session.get_bind()) as session:
                return loop_on(session, alert["tenant_id"])
        except Exception as e:
            LOG.warning("Reading the remediation loop flag for a Teams thread failed: %s", e)
            return False

    async def _handle_teams_alert_thread(self, activity, alert, text, teams_account_id, user_email) -> bool:
        """A message in an alert's Teams thread with the loop on goes to the alert's own conversation
        (event-<fingerprint>) as the person who wrote it, as in Slack. While an approval waits, llm-server refuses a new
        message and the person is pointed to the card (_process_teams_message). A duplicate's thread points to the main
        alert's. False when the thread can't be joined (its team is no longer connected): the message then goes on as
        before."""
        conversation_id = activity.conversation.id
        if await asyncio.to_thread(self._teams_duplicate_of, alert):
            await self.common_service.teams_reply(activity, TEAMS_DUPLICATE_POINTER, teams_account_id)
            return True
        user_id = await self._alert_account_user_async(alert, user_email)
        entry = await asyncio.to_thread(
            teams_remediation_thread.alert_entry, alert["tenant_id"], conversation_id, user_id, teams_account_id, text
        )
        if entry is None:
            return False
        entry["alert_context"] = alert.get("context")
        entry["conversation_reference"] = self._extract_conversation_reference(activity)
        await self.cache.aio.cache_event_entry(conversation_id, entry)
        await self._process_teams_message(activity, entry, text, teams_account_id)
        return True

    def _teams_duplicate_of(self, alert) -> bool:
        """Whether an alert's thread is a duplicate's whose main alert has a Teams thread: its fixes and approvals are
        there, as in Slack (_point_to_main_thread). False when the main alert isn't in Teams: the thread works as
        before."""
        from notifications_server.services.remediation_thread import episode_main

        try:
            with Session(self.session.get_bind()) as session:
                main = episode_main(session, alert["tenant_id"], alert["fingerprint"], alert["account_id"])
                if not main:
                    return False
                return (
                    teams_remediation_thread.latest_teams_post(session, main, uuid.UUID(str(alert["tenant_id"])))
                    is not None
                )
        except Exception as e:
            LOG.warning("Looking up the main alert of a Teams thread failed: %s", e)
            return False

    @staticmethod
    def _extract_conversation_reference(activity):
        ref = TurnContext.get_conversation_reference(activity)
        return {
            "conversation_id": ref.conversation.id if ref.conversation else None,
            "service_url": ref.service_url,
            "channel_id": ref.channel_id,
            "bot_id": ref.bot.id if ref.bot else None,
            "user_id": ref.user.id if ref.user else None,
            "user_name": ref.user.name if ref.user else None,
        }

    async def _handle_mapped_account_teams(self, account, thread_ts, activity, cleaned_text, teams_account_id):
        account_id = account["id"]
        with Session(self.session.get_bind()) as session:
            account_details = get_account_by_id(session, account_id)

        if not account_details:
            await self.common_service.teams_reply(activity, CLUSTER_NOT_FOUND, teams_account_id)
            return

        account_name = account_details.get("account_name")
        mapped_tenant_id = account_details.get("tenant")

        # Update cache state
        await self.cache.aio.update_event_entry(thread_ts, tenant_id=mapped_tenant_id, account_id=account_id)
        updated_entry = await self.cache.aio.get_event_entry(thread_ts)
        session_id = updated_entry.get("session_id", thread_ts)

        # UI URL
        url = f"{settings.base_url}/ask-nudgebee?accountId={account_id}&session_id={session_id}"
        message = (
            f"Sure thing! Looking into {account_name} right away.\n\n[View in {settings.urls.branding_name}]({url})"
        )

        await self.common_service.teams_reply(activity, message, teams_account_id)

        # Process the original message
        if cleaned_text:
            await self._process_teams_message(
                activity, updated_entry, cleaned_text, teams_account_id, skip_confirmation_message=True
            )

    async def _handle_teams_cluster_selection_and_query_llm(
        self, activity, cluster_id, thread_ts, teams_account_id, workspaces
    ):
        try:
            cached_entry = await self.cache.aio.get_event_entry(thread_ts)

            if not cached_entry:
                LOG.warning(f"No cached entry found for thread {thread_ts}")
                await self.common_service.teams_reply(activity, get_session_expired_message(), teams_account_id)
                return

            if cached_entry.get("account_id"):
                if not await self._show_teams_account_picked(activity, cached_entry, cached_entry["account_id"]):
                    await self.common_service.teams_reply(activity, get_account_already_selected(), teams_account_id)
                return

            clicker = activity.from_property.aad_object_id if activity.from_property else None
            if not clicker or clicker != cached_entry.get("aad_user_id"):
                asker_name = (cached_entry.get("conversation_reference") or {}).get("user_name")
                await self.common_service.teams_reply(
                    activity, get_account_pick_not_yours(asker_name), teams_account_id
                )
                return

            account = self._get_offered_account(cached_entry, cluster_id)
            if not account or str(account.get("tenant")) not in workspaces:
                await self.common_service.teams_reply(activity, CLUSTER_NOT_FOUND, teams_account_id)
                return

            account_name = account.get("account_name")
            account_id = account.get("id")
            tenant_id = account.get("tenant")

            await self.cache.aio.update_event_entry(thread_ts, tenant_id=tenant_id, account_id=account_id)

            # Get the cached entry to access session_id for UI link
            updated_entry = await self.cache.aio.get_event_entry(thread_ts)
            session_id = updated_entry.get("session_id", thread_ts)

            url = f"{settings.base_url}/ask-nudgebee?accountId={account_id}&session_id={session_id}"
            picked = self.common_service.create_teams_account_picked_card(account_name, url)
            if not await self.common_service.teams_update_clicked_card(activity, picked):
                confirmation = get_account_selected_confirmation(account_name)
                message_with_link = f"{confirmation}\n\n[View in {settings.urls.branding_name}]({url})"
                await self.common_service.teams_reply(activity, message_with_link, teams_account_id)
            original_text = updated_entry.get("text", "")

            if original_text:
                await self._process_teams_message(
                    activity, updated_entry, original_text, teams_account_id, skip_confirmation_message=True
                )

        except Exception as e:
            LOG.error(f"Failed to handle Teams account selection: {e}")
            await self.common_service.teams_reply(
                activity, "Hmm, couldn't connect to the account. Try again in a bit?", teams_account_id
            )

    async def _show_teams_account_picked(self, activity, cached_entry, account_id) -> bool:
        """Turn the clicked picker into "Working with <account>"."""
        with Session(self.session.get_bind()) as session:
            account = get_account_by_id(session, account_id)
        if not account:
            return False
        session_id = cached_entry.get("session_id", "")
        url = f"{settings.base_url}/ask-nudgebee?accountId={account_id}&session_id={session_id}"
        card = self.common_service.create_teams_account_picked_card(account.get("account_name"), url)
        return await self.common_service.teams_update_clicked_card(activity, card)

    async def _handle_teams_followup_selection_and_query_llm(
        self, activity, followup_option, thread_ts, teams_account_id, user_email, workspaces
    ):
        cached_entry, thinking = None, False
        try:
            cached_entry = await self.cache.aio.get_event_entry(thread_ts)

            if not cached_entry or str(cached_entry.get("tenant_id")) not in workspaces:
                LOG.warning(f"No cached entry found for thread {thread_ts}")
                await self.common_service.teams_reply(activity, get_session_expired_message(), teams_account_id)
                return

            user_id = await self._thread_sender_async(cached_entry, user_email)
            if not user_id:
                await self.common_service.teams_reply(activity, get_thread_account_not_accessible(), teams_account_id)
                return
            await self.cache.aio.update_event_entry(thread_ts, user_id=user_id)
            cached_entry = {**cached_entry, "user_id": user_id}

            payload = {
                "query": followup_option,
                "account_id": cached_entry["account_id"],
                "user_id": cached_entry["user_id"],
                "session_id": cached_entry["session_id"],
                "source": "InstantNotification",
                "async": True,
                "agent_id": cached_entry.get("agent_id"),
                "message_id": cached_entry.get("message_id"),
            }
            if cached_entry.get("alert_context"):
                payload["channel_context"] = cached_entry["alert_context"]

            headers = {
                "x-tenant-id": cached_entry["tenant_id"],
                "x-user-id": cached_entry["user_id"],
            }

            # Send confirmation message
            await self.common_service.teams_reply(
                activity, get_followup_confirmation(followup_option).replace("*", "**"), teams_account_id
            )
            thinking = await teams_thinking.begin(thread_ts, cached_entry.get("conversation_reference"))

            # Query LLM server with selected option
            await self.async_query_llm_server(payload, headers)
            if thinking:
                await teams_thinking.start_poller(thread_ts)

        except aiohttp.ClientError as e:
            # An older follow-up's button while a step's approval waits: only the approval card answers it.
            pending = (cached_entry or {}).get("alert_thread") and is_conversation_pending_followup_error(
                getattr(e, "error_response", None)
            )
            text = teams_remediation.USE_THE_CARD if pending else "Hmm, I couldn't process that. Mind trying again?"
            if not pending:
                LOG.error(f"Failed to handle Teams followup selection: {e}")
            await self._teams_reply_in_thinking(activity, cached_entry or {}, text, teams_account_id, thinking)
        except Exception as e:
            LOG.error(f"Failed to handle Teams followup selection: {e}")
            await self._teams_reply_in_thinking(
                activity,
                cached_entry or {},
                "Hmm, I couldn't process that. Mind trying again?",
                teams_account_id,
                thinking,
            )

    async def _process_teams_message(
        self, activity, cached_entry, message_text, teams_account_id, skip_confirmation_message=False
    ):
        thinking = False
        try:
            alert_context = cached_entry.get("alert_context")
            payload = {
                "query": message_text,
                "account_id": cached_entry["account_id"],
                "user_id": cached_entry["user_id"],
                "session_id": cached_entry["session_id"],
                "source": "InstantNotification",
                "platform": "ms_teams",
                "async": True,
            }
            if alert_context:
                payload["channel_context"] = alert_context
            if cached_entry.get("reply_ref"):
                # An alert thread's answers come back to it by this, not by the alert's shared conversation.
                payload["reply_ref"] = cached_entry["reply_ref"]
            headers = {
                "x-tenant-id": cached_entry["tenant_id"],
                "x-user-id": cached_entry["user_id"],
            }

            thread_ts = cached_entry["conversation_id"]
            thinking = await teams_thinking.begin(thread_ts, cached_entry.get("conversation_reference"))
            if not thinking and not skip_confirmation_message:
                await self.common_service.teams_reply(activity, get_processing_confirmation(), teams_account_id)

            await self.async_query_llm_server(payload, headers)
            if thinking:
                await teams_thinking.start_poller(thread_ts)

        except aiohttp.ClientError as e:
            LOG.error(f"Failed to process Teams message: {e}")
            status = getattr(e, "status", None)
            error_response = getattr(e, "error_response", None)
            reply = self._llm_error_reply(status, error_response)
            if cached_entry.get("alert_thread") and is_conversation_pending_followup_error(error_response):
                reply = teams_remediation.USE_THE_CARD  # llm-server waits on the approval card's answer
            await self._teams_reply_in_thinking(activity, cached_entry, reply, teams_account_id, thinking)
        except Exception as e:
            LOG.error(f"Failed to process Teams message: {e}")
            await self._teams_reply_in_thinking(
                activity, cached_entry, get_llm_offline_message(), teams_account_id, thinking
            )

    async def _teams_reply_in_thinking(self, activity, cached_entry, text, teams_account_id, thinking):
        """Reply in place of the Thinking card this turn posted, or as a new message."""
        if not thinking or not await teams_thinking.replace(
            cached_entry.get("conversation_id"),
            cached_entry.get("conversation_reference"),
            Activity(type=ActivityTypes.message, text=text),
        ):
            await self.common_service.teams_reply(activity, text, teams_account_id)

    async def handle_conversation_update(self, activity: Activity):
        try:
            conversation_id = activity.conversation.id

            # Check if bot was added to conversation
            if activity.members_added:
                for member in activity.members_added:
                    if member.id == activity.recipient.id:  # Bot was added
                        LOG.info(f"Bot added to Teams conversation {conversation_id}")
                        # Send welcome message
                        await self.common_service.teams_send_welcome_message(activity)
                    else:
                        LOG.info(f"Member {member.name} added to conversation {conversation_id}")

            # Check if bot was removed from conversation
            if activity.members_removed:
                for member in activity.members_removed:
                    if member.id == activity.recipient.id:  # Bot was removed
                        LOG.info(f"Bot removed from Teams conversation {conversation_id}")
                    else:
                        LOG.info(f"Member {member.name} removed from conversation {conversation_id}")

        except Exception as e:
            LOG.exception(f"Error handling Teams conversation update: {e}")

    # ==================== Google Chat Bot Messaging Methods ====================

    async def handle_google_chat_event(self, event_data: dict):
        """Main entry point for Google Chat events. Routes by event type."""
        event_type = event_data.get("type")
        try:
            if event_type == "MESSAGE":
                await self._handle_gchat_message(event_data)
            elif event_type == "CARD_CLICKED":
                await self._handle_gchat_card_click(event_data)
            elif event_type == "ADDED_TO_SPACE":
                self._handle_gchat_added_to_space(event_data)
            elif event_type == "REMOVED_FROM_SPACE":
                self._handle_gchat_removed_from_space(event_data)
            else:
                LOG.debug("Unhandled Google Chat event type: %s", event_type)
        except Exception as e:
            LOG.exception("Error handling Google Chat event type=%s: %s", event_type, e)
            raise

    def _handle_gchat_removed_from_space(self, event_data: dict):
        """Drop the binding when the bot is removed from a space so the listing and
        notification routing stay accurate. api-server owns the delete."""
        space_name = (event_data.get("space") or {}).get("name")
        if not space_name:
            return
        try:
            requests.post(
                f"{settings.services.api_server}/v1/integration/google-chat/unbind",
                json={"space_id": space_name},
                headers={"X-ACTION-TOKEN": settings.action_api_server_token},
                timeout=10,
            )
            LOG.info("Requested Google Chat binding cleanup for removed space %s", space_name)
        except Exception as e:
            LOG.warning("Failed to clean up Google Chat binding for removed space %s: %s", space_name, e)

    @staticmethod
    def _resolve_incident_binding(incident_binding, tenant_id):
        """Resolve an incident-thread binding written by the join workflow action.

        Honored only when the binding's tenant matches the validated bound tenant, so
        reusing the incident's session/account never widens the binding security
        boundary. Returns (session_id, account_id) — both None when not applicable.
        """
        if (
            incident_binding
            and incident_binding.get("session_id")
            and incident_binding.get("tenant_id")
            and tenant_id
            and str(incident_binding.get("tenant_id")) == str(tenant_id)
        ):
            return incident_binding["session_id"], incident_binding.get("account_id")
        return None, None

    def _resolve_gchat_disposition(self, space_name, user_email):
        """Decide how to handle an inbound Google Chat interaction in a space.

        Returns ``(kind, tenant_id, user_id)`` where ``kind`` is one of:
          * ``GCHAT_SIGNUP``  — the sender has no Nudgebee account; prompt sign-up.
          * ``GCHAT_SERVE``   — the space is bound to one of the sender's tenants;
            converse, scoped to that tenant (``tenant_id``). The binding is the
            security boundary, so the sender only ever sees that tenant's accounts.
          * ``GCHAT_CONNECT`` — the sender has an account but the space is unbound,
            or bound to a tenant they don't belong to; prompt to connect the space.

        ``tenant_id``/``user_id`` are only meaningful for SERVE/CONNECT. The binding
        lookup is deliberately allowed to raise so callers fail closed instead of
        mistaking a DB error for "no binding".
        """
        if not user_email:
            return GCHAT_SIGNUP, None, None
        user_id, tenants = validate_and_get_user_tenants(user_email)
        if not user_id or not tenants:
            return GCHAT_SIGNUP, None, None
        with Session(self.session.get_bind()) as session:
            binding = find_google_chat_binding(session, space_name)
        if binding and str(binding.tenant_id) in [str(t) for t in tenants]:
            return GCHAT_SERVE, str(binding.tenant_id), str(user_id)
        return GCHAT_CONNECT, None, str(user_id)

    async def _handle_gchat_message(self, event_data: dict):
        """Process an incoming Google Chat message."""
        try:
            user_email = event_data.get("user", {}).get("email")
            message_data = event_data.get("message", {})
            space_name = event_data.get("space", {}).get("name")
            thread_name = message_data.get("thread", {}).get("name")
            message_name = message_data.get("name")
            message_text = (message_data.get("argumentText") or message_data.get("text", "")).strip()

            # Check for existing conversation in cache (handles continuing conversations,
            # same as Slack's cached_entry check)
            cached_entry = await self.cache.aio.get_event_entry(thread_name)
            if cached_entry and cached_entry.get("account_id"):
                LOG.debug("Continuing existing Google Chat conversation for thread %s", thread_name)
                user_id = await self._thread_sender_async(cached_entry, user_email)
                if not user_id:
                    self.common_service.gchat_reply_in_thread(
                        space_name, thread_name, get_thread_account_not_accessible(), cached_entry.get("tenant_id")
                    )
                    return
                await self.cache.aio.update_event_entry(thread_name, text=message_text, user_id=user_id)
                cached_entry = await self.cache.aio.get_event_entry(thread_name)
                tenant_id = cached_entry["tenant_id"]
                await self._process_gchat_message(cached_entry, message_text, space_name, thread_name, tenant_id)
                return

            # Decide how to handle this space: sign up (no account), connect
            # (account but unbound / bound to another tenant), or serve (bound to
            # one of the user's tenants). The binding is the security boundary —
            # a served user only ever sees the bound tenant's accounts.
            try:
                kind, tenant_id, user_id = self._resolve_gchat_disposition(space_name, user_email)
            except Exception:
                # Fail closed: a lookup error must not downgrade a bound (secured)
                # space to a permissive path — drop the message instead.
                LOG.exception("Google Chat disposition lookup failed for space %s; dropping message", space_name)
                return

            if kind == GCHAT_SIGNUP:
                self.common_service.gchat_reply_with_card(
                    space_name, thread_name, self.common_service.create_gchat_welcome_card(), None
                )
                return

            if kind == GCHAT_CONNECT:
                self._send_connect_card(space_name, thread_name, event_data)
                return

            # GCHAT_SERVE: the space is bound to one of the user's tenants.
            scoped_tenants = [tenant_id]

            if not message_text:
                self.common_service.gchat_reply_in_thread(
                    space_name, thread_name, get_empty_message_response(), tenant_id
                )
                return

            if message_text.lower() in ("exit", "/exit"):
                await self.cache.aio.remove_event_entry(thread_name)
                self.common_service.gchat_reply_in_thread(space_name, thread_name, get_exit_message(), tenant_id)
                return

            # Incident-thread binding (parity with Slack /channels/join): if this
            # thread was anchored by a "Join Notification Channel" workflow action,
            # follow-ups carry the incident's session + account so the bot answers
            # with the incident's context instead of starting a fresh conversation.
            incident_binding = await self.cache.aio.get_channel_session_mapping(thread_name, space_name)
            incident_session_id, incident_account_id = self._resolve_incident_binding(incident_binding, tenant_id)
            session_id = incident_session_id or thread_name

            # Cache the event entry
            event_entry = {
                "event_id": message_name,
                "text": message_text,
                "user_id": user_id,
                "user_email": user_email,
                "user_display_name": event_data.get("user", {}).get("displayName"),
                "space_name": space_name,
                "thread_name": thread_name,
                "session_id": session_id,
                "platform": "google_chat",
                "tenant_id": tenant_id,
            }
            await self.cache.aio.cache_event_entry(thread_name, event_entry)

            if incident_account_id:
                # Account is known from the incident binding — skip account selection.
                await self._handle_gchat_mapped_account(
                    {"id": incident_account_id}, thread_name, space_name, tenant_id, message_text
                )
            else:
                await self._handle_gchat_new_conversation(
                    user_id, scoped_tenants, space_name, thread_name, tenant_id, message_text
                )

        except Exception as e:
            LOG.exception("Error handling Google Chat message: %s", e)
            raise

    async def _handle_gchat_new_conversation(self, user_id, tenants, space_name, thread_name, tenant_id, message_text):
        """Handle a new Google Chat conversation: resolve account and query LLM."""
        mapped_account = await self._resolve_mapped_account_async("google_chat", space_name, user_id, tenants)
        if mapped_account:
            await self._handle_gchat_mapped_account(mapped_account, thread_name, space_name, tenant_id, message_text)
            return

        valid_accounts = await self._get_valid_accounts_async(user_id, tenants)
        if not valid_accounts:
            self.common_service.gchat_reply_in_thread(
                space_name, thread_name, get_account_not_accessible_message(), tenant_id
            )
            return

        if len(valid_accounts) == 1:
            await self._handle_gchat_mapped_account(valid_accounts[0], thread_name, space_name, tenant_id, message_text)
            return

        await self.cache.aio.update_event_entry(thread_name, offered_account_ids=[acc["id"] for acc in valid_accounts])
        self._request_gchat_account_confirmation(space_name, thread_name, valid_accounts, tenant_id)

    async def _handle_gchat_card_click(self, event_data: dict):
        """Process a card button click from Google Chat."""
        try:
            action = event_data.get("common", {}).get("invokedFunction")
            parameters = event_data.get("common", {}).get("parameters", {})

            space_name = event_data.get("space", {}).get("name")
            thread_name = event_data.get("message", {}).get("thread", {}).get("name")

            # Card clicks always have a cached entry from the original message
            cached_entry = await self.cache.aio.get_event_entry(thread_name)
            if not cached_entry or not cached_entry.get("tenant_id"):
                LOG.warning("No cached entry for Google Chat card click in thread %s", thread_name)
                return

            tenant_id = cached_entry["tenant_id"]

            if action == "select_account":
                clicker_email = (event_data.get("user") or {}).get("email")
                await self._handle_gchat_account_selection(
                    parameters, space_name, thread_name, tenant_id, cached_entry, clicker_email
                )
            elif action == "select_followup":
                await self._handle_gchat_followup_selection(
                    parameters,
                    space_name,
                    thread_name,
                    tenant_id,
                    cached_entry,
                    (event_data.get("user") or {}).get("email"),
                )
            else:
                LOG.debug("Unhandled Google Chat card action: %s", action)

        except Exception as e:
            LOG.exception("Error handling Google Chat card click: %s", e)
            raise

    async def _handle_gchat_account_selection(
        self, parameters, space_name, thread_name, tenant_id, cached_entry, clicker_email
    ):
        """Handle account selection card click in Google Chat."""
        account_id = parameters.get("account_id")
        if not account_id:
            LOG.warning("select_account card click without account_id")
            return

        if cached_entry.get("account_id"):
            self.common_service.gchat_reply_in_thread(
                space_name, thread_name, get_account_already_selected(), tenant_id
            )
            return

        asker_email = cached_entry.get("user_email")
        if not (clicker_email and asker_email and clicker_email.lower() == asker_email.lower()):
            self.common_service.gchat_reply_in_thread(
                space_name, thread_name, get_account_pick_not_yours(cached_entry.get("user_display_name")), tenant_id
            )
            return

        account = self._get_offered_account(cached_entry, account_id)
        if not account:
            self.common_service.gchat_reply_in_thread(space_name, thread_name, CLUSTER_NOT_FOUND, tenant_id)
            return

        account_name = account.get("account_name")
        account_tenant = account.get("tenant")
        await self.cache.aio.update_event_entry(thread_name, tenant_id=account_tenant, account_id=account_id)

        updated_entry = await self.cache.aio.get_event_entry(thread_name)
        session_id = updated_entry.get("session_id", thread_name)
        url = f"{settings.base_url}/ask-nudgebee?accountId={account_id}&session_id={session_id}"
        confirmation = get_account_selected_confirmation(account_name)
        message = f"{confirmation}\n<{url}|View in {settings.urls.branding_name}>"
        self.common_service.gchat_reply_in_thread(space_name, thread_name, message, account_tenant)

        original_text = updated_entry.get("text", "")
        if original_text:
            await self._process_gchat_message(updated_entry, original_text, space_name, thread_name, account_tenant)

    async def _handle_gchat_followup_selection(
        self, parameters, space_name, thread_name, tenant_id, cached_entry, clicker_email
    ):
        """Handle follow-up option selection card click in Google Chat."""
        followup_option = parameters.get("option")
        if not followup_option:
            LOG.warning("select_followup card click without option")
            return

        user_id = await self._thread_sender_async(cached_entry, clicker_email)
        if not user_id:
            self.common_service.gchat_reply_in_thread(
                space_name, thread_name, get_thread_account_not_accessible(), tenant_id
            )
            return
        await self.cache.aio.update_event_entry(thread_name, user_id=user_id)
        cached_entry = {**cached_entry, "user_id": user_id}

        self.common_service.gchat_reply_in_thread(
            space_name, thread_name, get_followup_confirmation(followup_option), tenant_id
        )

        payload = {
            "query": followup_option,
            "account_id": cached_entry["account_id"],
            "user_id": cached_entry["user_id"],
            "session_id": cached_entry["session_id"],
            "source": "InstantNotification",
            "async": True,
            "agent_id": cached_entry.get("agent_id"),
            "message_id": cached_entry.get("message_id"),
        }
        headers = {
            "x-tenant-id": cached_entry.get("tenant_id", tenant_id),
            "x-user-id": cached_entry["user_id"],
        }
        await self.async_query_llm_server(payload, headers)

    def _handle_gchat_added_to_space(self, event_data: dict):
        """On bot-join: greet a bound space's members; otherwise prompt the joiner
        to sign up (no Nudgebee account) or connect the space (account, but the
        space is unbound or bound to a tenant they're not in)."""
        try:
            space_name = (event_data.get("space") or {}).get("name")
            user_email = (event_data.get("user") or {}).get("email")

            try:
                kind, tenant_id, _user_id = self._resolve_gchat_disposition(space_name, user_email)
            except Exception:
                # Fail closed (see _handle_gchat_message): a lookup error must not
                # pick a card from partial state — skip this event.
                LOG.exception("Google Chat disposition lookup failed for space %s; skipping ADDED_TO_SPACE", space_name)
                return

            if kind == GCHAT_SIGNUP:
                self.common_service.gchat_reply_with_card(
                    space_name, None, self.common_service.create_gchat_welcome_card(), None
                )
                LOG.info("Sent sign-up card to Google Chat space %s (no Nudgebee account)", space_name)
                return

            if kind == GCHAT_CONNECT:
                self._send_connect_card(space_name, None, event_data)
                LOG.info("Sent connect card to unbound/cross-tenant Google Chat space %s", space_name)
                return

            # GCHAT_SERVE: bound to the joiner's tenant. Greet without the sign-up
            # CTA; account selection happens on the first @mention.
            self.common_service.gchat_reply_in_thread(
                space_name,
                None,
                (
                    f"Hi! I'm connected to your {settings.urls.branding_name} organization — "
                    "@mention me with a question and I'll dig in."
                ),
                tenant_id,
            )
            LOG.info("Sent connected greeting to bound Google Chat space %s", space_name)
        except Exception as e:
            LOG.exception("Error handling Google Chat ADDED_TO_SPACE: %s", e)
            raise

    def _send_connect_card(self, space_name, thread_name, event_data):
        """Post the bind-this-space card to a space that has no tenant binding."""
        if not GoogleChatAppClient.is_enabled():
            LOG.warning(
                "Cannot post Google Chat connect card to space %s — " "GOOGLE_CHAT_SA_KEY is not configured.",
                space_name,
            )
            return
        display_name = (event_data.get("space") or {}).get("displayName", "") if event_data else ""
        card = self.common_service.create_gchat_connect_card(space_name, display_name)
        GoogleChatAppClient.post_message(
            space=space_name,
            message=card,
            tenant=None,
            thread_name=thread_name,
        )

    def _request_gchat_account_confirmation(self, space_name, thread_name, valid_accounts, tenant_id):
        """Send account selection card to Google Chat thread."""
        card = self.common_service.create_gchat_cluster_selection_card(valid_accounts)
        self.common_service.gchat_reply_with_card(space_name, thread_name, card, tenant_id)
        LOG.debug("Sent account selection card with %d options to Google Chat", len(valid_accounts))

    async def _handle_gchat_mapped_account(self, account, thread_name, space_name, tenant_id, message_text):
        """Handle a pre-mapped or single-account scenario for Google Chat."""
        account_id = account["id"]
        with Session(self.session.get_bind()) as session:
            account_details = get_account_by_id(session, account_id)

        if not account_details:
            self.common_service.gchat_reply_in_thread(space_name, thread_name, CLUSTER_NOT_FOUND, tenant_id)
            return

        account_name = account_details.get("account_name")
        mapped_tenant_id = account_details.get("tenant")

        await self.cache.aio.update_event_entry(thread_name, tenant_id=mapped_tenant_id, account_id=account_id)
        updated_entry = await self.cache.aio.get_event_entry(thread_name)
        session_id = updated_entry.get("session_id", thread_name)

        url = f"{settings.base_url}/ask-nudgebee?accountId={account_id}&session_id={session_id}"
        confirmation = get_account_selected_confirmation(account_name)
        message = f"{confirmation}\n<{url}|View in {settings.urls.branding_name}>"
        self.common_service.gchat_reply_in_thread(space_name, thread_name, message, mapped_tenant_id)

        if message_text:
            await self._process_gchat_message(updated_entry, message_text, space_name, thread_name, mapped_tenant_id)

    async def _process_gchat_message(self, cached_entry, message_text, space_name, thread_name, tenant_id):
        """Send processing confirmation and query LLM for Google Chat."""
        try:
            self.common_service.gchat_reply_in_thread(space_name, thread_name, get_processing_confirmation(), tenant_id)

            payload = {
                "query": message_text,
                "account_id": cached_entry["account_id"],
                "user_id": cached_entry["user_id"],
                "session_id": cached_entry.get("session_id", thread_name),
                "source": "InstantNotification",
                "platform": "google_chat",
                "async": True,
            }
            headers = {
                "x-tenant-id": cached_entry.get("tenant_id", tenant_id),
                "x-user-id": cached_entry["user_id"],
            }
            await self.async_query_llm_server(payload, headers)

        except aiohttp.ClientError as e:
            LOG.error("Failed to process Google Chat message: %s", e)
            status = getattr(e, "status", None)
            error_response = getattr(e, "error_response", None)
            self.common_service.gchat_reply_in_thread(
                space_name, thread_name, self._llm_error_reply(status, error_response), tenant_id
            )
        except Exception as e:
            LOG.error("Failed to process Google Chat message: %s", e)
            self.common_service.gchat_reply_in_thread(space_name, thread_name, get_llm_offline_message(), tenant_id)

    # ==================== Google Chat LLM Response Handlers ====================

    def handle_gchat_final_response(self, payload, cached_entry, thread_name: str):
        """Post LLM final response text to Google Chat thread."""
        try:
            response_text = payload.response
            space_name = cached_entry.get("space_name")
            tenant_id = cached_entry.get("tenant_id")

            if not space_name or not tenant_id:
                LOG.error("Missing space_name or tenant_id in cached entry for Google Chat response")
                return

            self.common_service.gchat_reply_in_thread(space_name, thread_name, response_text, tenant_id)
            event_cache.update_event_entry(thread_name, status="COMPLETED")
            LOG.debug("Google Chat conversation marked as COMPLETED.")

        except Exception as e:
            LOG.error("Failed to process Google Chat LLM response: %s", e)
            space_name = cached_entry.get("space_name")
            tenant_id = cached_entry.get("tenant_id")
            if space_name and tenant_id:
                self.common_service.gchat_reply_in_thread(
                    space_name,
                    thread_name,
                    "Hey! The investigation finished, but I can't show results. Try again.",
                    tenant_id,
                )

    def handle_gchat_followup_response(self, payload, cached_entry, thread_name: str):
        """Post follow-up card with options to Google Chat thread."""
        try:
            follow_up = json.loads(payload.response)
            followup_question = follow_up.get("question", "")
            followup_options = follow_up.get("followupOptions", [])
            agent_id = follow_up.get("agent_id", "")
            message_id = follow_up.get("message_id", "")

            space_name = cached_entry.get("space_name")
            tenant_id = cached_entry.get("tenant_id")

            if not space_name or not tenant_id:
                LOG.error("Missing space_name or tenant_id in cached entry for Google Chat followup")
                return

            if followup_options:
                card = self.common_service.create_gchat_followup_card(followup_question, followup_options)
                self.common_service.gchat_reply_with_card(space_name, thread_name, card, tenant_id)
            else:
                self.common_service.gchat_reply_in_thread(space_name, thread_name, followup_question, tenant_id)

            if cached_entry:
                event_cache.update_event_entry(thread_name, agent_id=agent_id, message_id=message_id)

        except (json.JSONDecodeError, KeyError) as e:
            LOG.warning("Failed to parse Google Chat follow-up response as JSON: %s. Using raw response.", e)
            space_name = cached_entry.get("space_name")
            tenant_id = cached_entry.get("tenant_id")
            if space_name and tenant_id:
                self.common_service.gchat_reply_in_thread(space_name, thread_name, payload.response, tenant_id)

    def handle_gchat_error_response(self, payload, cached_entry, thread_name: str):
        """Tell the Google Chat thread the run failed. ``payload.response`` is a raw
        upstream error string, so it is logged by the caller and never posted."""
        space_name = cached_entry.get("space_name")
        tenant_id = cached_entry.get("tenant_id")

        if not space_name or not tenant_id:
            LOG.error("Missing space_name or tenant_id in cached entry for Google Chat error response")
            return

        try:
            self.common_service.gchat_reply_in_thread(space_name, thread_name, get_generic_error_message(), tenant_id)
            event_cache.update_event_entry(thread_name, status="FAILED")
        except Exception as e:
            LOG.error("Failed to send Google Chat error reply: %s", e)
