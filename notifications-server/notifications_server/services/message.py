import asyncio
import json
import logging
import time
import uuid
import redis
from pydantic import ValidationError
from dataclasses import dataclass
from datetime import datetime
from typing import Dict, Any, List, Optional

from notifications_server.utils.datetime_utils import utc_now
from asyncio import Lock
from collections import defaultdict

from slack_sdk.errors import SlackApiError
from sqlalchemy import and_, or_, select
from sqlalchemy.exc import SQLAlchemyError

from notifications_server.clients.google_chat_client import GoogleChatClient
from notifications_server.clients.google_chat_app_client import GoogleChatAppClient
from notifications_server.clients.ms_teams_client import MsTeamsClient
from notifications_server.clients.slack_client import SlackClient
from notifications_server.configs import settings

from notifications_server.models.enums import PlatformTypes
from notifications_server.schemas.message import SendMessageRequest
from notifications_server.services import delivery_records, remediation_thread
from notifications_server.services.cache import Cache, run_in_cache_thread
from notifications_server.services.delivery_errors import (
    AUTH_FAILED,
    INTERNAL_ERROR,
    INVALID_REQUEST,
    NO_DESTINATION,
    NOT_CONFIGURED,
    channel_name,
    delivery_channel_id,
    destination_fields,
    discord_failure,
    failure,
    google_chat_failure,
    retry_key,
    retry_keys,
    slack_failure,
    teams_failure,
    webhook_failure,
)
from notifications_server.services.response_helpers import (
    failed_response,
    not_sent_response,
    success_response,
    system_response,
)
from notifications_server.services.rules import (
    DEFAULT_CHANNELS,
    DEFAULT_DELIVER,
    NUBI_SOURCE,
    OPT_IN_SOURCES,
    OPTIMIZE_EVENT_BY_MESSAGE_TYPE,
    OPTIMIZE_SOURCE,
    NotificationRulesService,
    rule_sort_key,
    rule_sources,
)
from notifications_server.services import weekly_digest_report
from notifications_server.services.delivery_split import (
    account_sections,
    has_recommendations,
    latest_per_key,
    merged_parameters,
)
from notifications_server.message_templates.slack.weekly_digest_events import digest_link, digest_verdict
from notifications_server.services.slack import workspace_url
from notifications_server.services.slack.slack import retriable_slack_api_error
from notifications_server.utils.rich_text_blocks import send_blocks_with_fallback
from notifications_server.message_templates import template_mapping
from notifications_server.message_templates.google_chat.finding import get_markdown_message_template
from notifications_server.message_templates.base import is_resolved
from notifications_server.message_templates.ms_teams.finding import get_ms_teams_finding_message_template
from notifications_server.services.ms_teams import card_actions
from notifications_server.services.ms_teams import remediation_thread as teams_remediation_thread
from notifications_server.services.ms_teams.bot_sender import (
    AppNotInTeamError,
    TeamsBotError,
    card_activity,
    get_sender,
    load_team_async,
    thread_conversation_id,
)
from notifications_server.message_templates.slack.finding import (
    get_slack_finding_message,
    get_slack_resolved_finding_reply,
)
from notifications_server.message_templates.slack.webhook_sanitize import strip_interactive_slack_elements
from notifications_server.models.db_base import BaseDB
from notifications_server.models.models import (
    CloudAccount,
    SentNotifications,
    NotificationRuleMappings,
    MessagingPlatform,
    Integration,
    IntegrationConfigValue,
)
from notifications_server.services.messaging_installations import (
    MESSAGING_PLATFORMS,
    ORIGIN_LEGACY,
    WEBHOOK_PLATFORM_TYPES,
    load_google_chat_webhook_installations_async,
    load_integration_installations_async,
    load_ms_teams_webhook_installations_async,
    load_slack_webhook_installations_async,
)

LOG = logging.getLogger(__name__)
cache = Cache()


# ----------------------------- Utility functions -----------------------------


# Set on the session when a Teams card with buttons was added to it, so the
# caller knows to commit.
STORED_TEAMS_CARDS = "stored_teams_cards"


def _approval_account_id(params):
    """The account a workflow approval belongs to, when its params name one."""
    metadata = getattr(params, "workflow_metadata", None)
    return getattr(metadata, "account_id", None) if metadata else None


def get_fingerprint(type_, kwargs):
    parameters = kwargs.get("parameters", {})
    if type_ == "finding":
        return (parameters.get("finding") or {}).get("fingerprint")
    return parameters.get("fingerprint")


def is_batch_delivery(matched_rules: List[Dict[str, Any]]):
    return any(rule.get("delivery_mode") == "batch" for rule in matched_rules)


# Findings carry `priority` (DEBUG/INFO/LOW/MEDIUM/HIGH — see api-server
# services/event/types). Low-signal findings are digest-only by default:
# real-time delivery requires a matched rule that lists the priority
# explicitly in its severity filter.
REALTIME_GATED_PRIORITIES = {"debug", "info", "low"}


def _rule_severities(rule_severity) -> set:
    """Rule severity is a single value from the UI today; tolerate array-style or
    comma-separated strings so a future multi-select doesn't silently break."""
    if not rule_severity:
        return set()
    values = rule_severity
    if isinstance(values, str):
        stripped = values.strip()
        if stripped.startswith("[") and stripped.endswith("]"):
            values = [v.strip().strip("'").strip('"') for v in stripped[1:-1].split(",") if v.strip()]
        else:
            values = stripped.split(",")
    elif not isinstance(values, (list, tuple, set)):
        values = [values]
    return {str(v).strip().lower() for v in values if str(v).strip()}


def _severity_matches(rule_severity, finding_priority):
    severities = _rule_severities(rule_severity)
    if not severities:
        return True
    if not finding_priority:
        return False
    return str(finding_priority).strip().lower() in severities


def is_realtime_severity_gated(finding_priority, matched_rules: List[Dict[str, Any]]):
    priority = str(finding_priority or "").strip().lower()
    if priority not in REALTIME_GATED_PRIORITIES:
        return False
    return not any(priority in _rule_severities(rule.get("severity")) for rule in matched_rules)


def normalize_channel(channel):
    if channel is None:
        return None
    if isinstance(channel, str):
        try:
            channel = json.loads(channel)
        except Exception:
            return None
    if isinstance(channel, list) and channel:
        return channel[0]
    return channel


@dataclass
class RuleOutcome:
    """What the matched rules decide for one message. `response` is set when
    nothing is delivered (`stopped_by` names the rule that stopped it, if one
    did); otherwise `targets` are the mapping entries that receive the message,
    and `use_defaults` says whether platforms no target names still get the
    installation's default channel."""

    response: Optional[List[Dict[str, Any]]]
    targets: List[Dict[str, Any]]
    use_defaults: bool
    stopped_by: Any = None


def resolve_outcome(matched_rules, source=None, event_type=None, honour_batch=True, default_policy=None) -> RuleOutcome:
    """Every matching rule applies. Any matching suppress rule or active snooze
    stops the message on every channel; otherwise any matching batch rule queues
    it (email tasks, which have no digest, pass honour_batch=False); otherwise it
    goes to the channels of every matching rule. Approval requests are never
    stopped.

    When no deliver rule matched, the source's default policy decides: each
    platform's default channel (also when there is no policy), the policy's own
    channels, or nothing. When deliver rules matched, platforms they do not name
    get their default channel only under the first of those."""
    non_suppressible = event_type in NON_SUPPRESSIBLE_EVENT_TYPES
    now = utc_now()

    def snoozed(entry):
        return bool(entry["expires_at"]) and entry["expires_at"] > now

    # A suppressed rule with an expiry stops messages until then and does nothing after.
    matched_rules = [
        entry for entry in matched_rules if not (entry["suppressed"] and entry["expires_at"] and not snoozed(entry))
    ]

    if not non_suppressible:
        suppressing = next((entry for entry in matched_rules if entry["suppressed"]), None)
        if suppressing is not None:
            rule_name = suppressing.get("name")
            reason = (
                f'Suppressed by notification rule "{rule_name}"'
                if rule_name
                else "Notification suppressed by notification rule configuration"
            )
            extra = (
                {"rule_management_url": f"{settings.base_url}/user-management#notification-rules"}
                if settings.base_url
                else {}
            )
            response = system_response("suppressed", reason, **extra)
            return RuleOutcome([response], [], False, suppressing["rule_id"])
        snoozing = next((entry for entry in matched_rules if snoozed(entry)), None)
        if snoozing is not None:
            response = system_response("snoozed", f"Notification snoozed until {snoozing['expires_at']}")
            return RuleOutcome([response], [], False, snoozing["rule_id"])

    # The batch digest is built from the events table, so a queued automation
    # message would never be delivered.
    if honour_batch and not non_suppressible and source != AUTOMATION_SOURCE and is_batch_delivery(matched_rules):
        return RuleOutcome([system_response("queued", "Notification queued for batch delivery")], [], False)

    delivering = [
        entry
        for entry in matched_rules
        if not entry["suppressed"]
        and not snoozed(entry)
        and not (honour_batch and entry.get("delivery_mode") == "batch")
    ]
    targets = [entry for entry in delivering if entry.get("platform")]
    policy_action = (default_policy or {}).get("action", DEFAULT_DELIVER)
    if delivering:
        # An opt-in type uses default channels only for a matched rule that names no platform.
        use_defaults = policy_action == DEFAULT_DELIVER or (
            source in OPT_IN_SOURCES and any(not entry.get("platform") for entry in delivering)
        )
        return RuleOutcome(None, targets, use_defaults)
    if policy_action == DEFAULT_DELIVER or (non_suppressible and policy_action != DEFAULT_CHANNELS):
        return RuleOutcome(None, [], True)
    if policy_action == DEFAULT_CHANNELS:
        default_targets = [
            {"rule_id": None, "platform": mapping["platform"], "channels": mapping["channels"]}
            for mapping in default_policy.get("mappings") or []
        ]
        return RuleOutcome(None, default_targets, False)
    return RuleOutcome(
        [system_response("suppressed", "No notification rule matched and the default for this source is to drop")],
        [],
        False,
    )


def _distinct_rule_channels(matched_rules, platform):
    channels = []
    seen = set()
    for rule in matched_rules:
        if rule.get("platform") != platform or not rule.get("channels"):
            continue
        key = json.dumps(rule["channels"], sort_keys=True, default=str)
        if key not in seen:
            seen.add(key)
            channels.append(rule["channels"])
    return channels


async def send_in_rounds(installed_platforms, send):
    """Deliver to every target channel. Senders read one channel per installation
    (`to_channel`), so the first channel of each platform goes in one call and
    each further channel in a later call through the same installation object."""
    responses = list(await send(installed_platforms) or [])
    round_index = 0
    while True:
        pending = [
            ip for ip in installed_platforms if round_index < len(getattr(ip, "additional_channels", None) or [])
        ]
        if not pending:
            return responses
        for ip in pending:
            ip.to_channel = ip.additional_channels[round_index]
        responses.extend(await send(pending) or [])
        round_index += 1


# ----------------------------- Rule Matcher -----------------------------


def _ids_match(rule_id, payload_id):
    """Compare IDs accounting for UUID vs string type differences.
    A None rule_id is treated as a wildcard (matches any payload)."""
    if rule_id is None:
        return True
    if payload_id is None:
        return False
    return str(rule_id) == str(payload_id)


# Notification rules are keyed by category — the tabs in the UI: "troubleshoot",
# "optimize", "slo", "cloud". A finding's `source`, however, is the raw
# *ingestion* source (e.g. "prometheus", "anomaly", "ebpf", "traces", "grafana",
# "newrelic", or "automation" for workflow-stored events). Those never equal
# "troubleshoot", so matching them verbatim against rule.source sends every
# troubleshoot finding to the default channel (#28130). Map any source that is
# not itself a rule category to "troubleshoot"; "cloud"/"optimize"/"slo" findings
# keep their category. "automation" is deliberately absent: automation *rules*
# select non-finding automation messages by event type, while automation
# *findings* stay troubleshoot findings.
RULE_SOURCE_CATEGORIES = {"troubleshoot", "optimize", "slo", "cloud"}

# Finding sources that are not themselves a category but belong to one other
# than "troubleshoot". "forecast" findings are projected CPU SLO breaches, so an
# SLO rule receives them. They stay finding-shaped (filters, fingerprint) and
# are kept out of the SLO digest, which is keyed on the message source "slo".
FINDING_SOURCE_CATEGORIES = {"forecast": "slo"}

# Non-finding messages from runbook-server. They carry a top-level `event_type`
# and `parameters.account_id`; rules select them by event type.
AUTOMATION_SOURCE = "automation"

# An approval prompt suspends a workflow until a person answers, so no rule may
# silence it — a dropped prompt is a run that never finishes.
NON_SUPPRESSIBLE_EVENT_TYPES = {"automation.approval.requested"}


def _scope_matches(rule, account_id):
    """Whether a message from account_id is in the rule's scope. A rule loaded
    from a database that predates scope_mode still uses account_id, which is the
    truth there; otherwise account_id is never read. Unknown scope matches nothing."""
    if "scope_mode" in getattr(rule, "missing_columns", frozenset()):
        return _ids_match(rule.account_id, account_id)
    scope_mode = getattr(rule, "scope_mode", None)
    if scope_mode == "all":
        return True
    if scope_mode == "accounts":
        account_ids = getattr(rule, "account_ids", None)
        return bool(account_ids) and account_id is not None and str(account_id) in account_ids
    return False


_EXCEPTION_FIELDS = {
    "account_ids": "account_id",
    "namespaces": "namespace",
    "workloads": "workload",
    "aggregation_keys": "aggregation_key",
}


def _excluded(rule, account_id, namespace, workload, aggregation_key):
    """Whether the rule's exceptions leave this finding out: some group lists the
    finding's value under every key the group has. Saves store exceptions as
    lists of strings; anything else is ignored so one bad row cannot break
    matching for the whole tenant."""
    exceptions = getattr(rule, "exceptions", None)
    if not isinstance(exceptions, list):
        return False
    values = {
        "account_id": account_id,
        "namespace": namespace,
        "workload": workload,
        "aggregation_key": aggregation_key,
    }
    for group in exceptions:
        if not isinstance(group, dict) or not group:
            continue
        for key, listed in group.items():
            value = values.get(_EXCEPTION_FIELDS.get(key))
            if value is None or not isinstance(listed, list) or str(value) not in listed:
                break
        else:
            return True
    return False


def _finding_rule_source(source):
    if source in RULE_SOURCE_CATEGORIES:
        return source
    return FINDING_SOURCE_CATEGORIES.get(source, "troubleshoot")


def _event_type_matches(rule, source, event_type):
    """A rule for automation alone must name the event types it covers; one with
    none matches nothing (fail closed). A rule for optimize alone may name event
    types; none covers them all. A rule over several types covers every event of
    each. Other sources ignore event types."""
    if source not in (AUTOMATION_SOURCE, OPTIMIZE_SOURCE) or rule_sources(rule) != (source,):
        return True
    event_types = getattr(rule, "event_types", None)
    if source == OPTIMIZE_SOURCE and not event_types:
        return True
    if not event_types or not event_type:
        return False
    return event_type in event_types


class NotificationRuleMatcher:
    def __init__(self, rules_service: NotificationRulesService):
        self.rules_service = rules_service

    @staticmethod
    def get_filters_from_notification_payload(type_, kwargs):
        source = kwargs.get("source", "")
        params = kwargs.get("parameters", {})

        if type_ == "finding":
            finding_params = params.get("finding") or {}
            finding_source = _finding_rule_source(source)
            return (
                finding_source,
                finding_params.get("cloud_account_id") or finding_params.get("account_id"),
                finding_params.get("subject_namespace") or finding_params.get("namespace"),
                finding_params.get("subject_owner") or finding_params.get("workload"),
                finding_params.get("aggregation_key"),
            )

        if source in {AUTOMATION_SOURCE, "slo", "optimize"}:
            return (
                source,
                params.get("account_id"),
                params.get("namespace"),
                params.get("workload"),
                None,
            )
        if source == "cloud" or type_ == "integration_health":
            return (
                source,
                params.get("account_id"),
                None,
                None,
                None,
            )

        return source, None, None, None, None

    @staticmethod
    async def load_mappings(session, rule_ids):
        """{rule id as a string: its mappings}. Keys are strings: rule.id may be a
        UUID (from DB) or string (from cache deserialization), while mapping.rule_id
        is always a UUID from the DB."""
        if not rule_ids:
            return {}
        result = await session.execute(
            select(NotificationRuleMappings).filter(NotificationRuleMappings.rule_id.in_(rule_ids))
        )
        mappings_by_rule_id = {}
        for mapping in result.scalars().all():
            mappings_by_rule_id.setdefault(str(mapping.rule_id), []).append(mapping)
        return mappings_by_rule_id

    async def match_notification_rules(self, session, tenant_id, type_, kwargs, rules=None, mappings=None):
        """rules and mappings, when given, are the tenant's already-loaded rules and
        load_mappings() of them, so a caller matching many items reads them once."""
        source, account_id, namespace, workload, aggregation_key = self.get_filters_from_notification_payload(
            type_, kwargs
        )

        finding_priority = None
        if type_ == "finding":
            finding_priority = ((kwargs.get("parameters") or {}).get("finding") or {}).get("priority")
        event_type = kwargs.get("event_type")
        if source == OPTIMIZE_SOURCE:
            event_type = OPTIMIZE_EVENT_BY_MESSAGE_TYPE.get(type_)

        all_rules = rules if rules is not None else await self.rules_service.get_notification_rules(tenant_id)
        if not all_rules:
            LOG.debug("No rules found for tenant %s (source=%s), using defaults", tenant_id, source)
            return [], source

        truly_matched_rules = sorted(
            (
                rule
                for rule in all_rules
                if (
                    source in rule_sources(rule)
                    and _scope_matches(rule, account_id)
                    and (rule.namespace == namespace or rule.namespace is None)
                    and (rule.workload == workload or rule.workload is None)
                    and (rule.aggregation_key == aggregation_key or rule.aggregation_key is None)
                    and (type_ != "finding" or _severity_matches(rule.severity, finding_priority))
                    and _event_type_matches(rule, source, event_type)
                    and rule.is_active
                    and not _excluded(rule, account_id, namespace, workload, aggregation_key)
                )
            ),
            key=rule_sort_key,
        )

        if not truly_matched_rules:
            LOG.debug(
                "No rules matched for tenant %s (source=%s, account=%s), using defaults",
                tenant_id,
                source,
                account_id,
            )
            return [], source

        if mappings is None:
            mappings = await self.load_mappings(session, [rule.id for rule in truly_matched_rules])
        mappings_by_rule_id = mappings

        matched_rules = []
        for rule in truly_matched_rules:
            mappings = mappings_by_rule_id.get(str(rule.id), [])
            if mappings:
                matched_rules.extend(
                    {
                        "rule_id": rule.id,
                        "name": rule.name,
                        "suppressed": rule.is_suppressed,
                        "platform": mapping.platform,
                        "channels": mapping.channels,
                        "expires_at": rule.expires_at,
                        "delivery_mode": rule.delivery_mode,
                        "severity": rule.severity,
                    }
                    for mapping in mappings
                )
            else:
                LOG.debug(
                    "Rule %s matched but has no platform mappings — notification will use default channels",
                    rule.id,
                )
                matched_rules.append(
                    {
                        "rule_id": rule.id,
                        "name": rule.name,
                        "suppressed": rule.is_suppressed,
                        "platform": None,
                        "channels": None,
                        "expires_at": rule.expires_at,
                        "delivery_mode": rule.delivery_mode,
                        "severity": rule.severity,
                    }
                )

        if len(matched_rules) > 100:
            LOG.warning(
                "Matched %d rules for tenant %s (source=%s), truncating to 100",
                len(matched_rules),
                tenant_id,
                source,
            )
            matched_rules = matched_rules[:100]

        return matched_rules, source


# ----------------------------- Platform Senders -----------------------------


class BaseSender:
    def __init__(self, cache: Cache, slack_app=None, engine=None):
        self.cache = cache
        self.slack_app = slack_app
        self.engine = engine

    def extract_channels(self, installation: MessagingPlatform) -> List[Dict[str, Any]]:
        channels = []
        if isinstance(installation.to_channel, str):
            try:
                channels.append(json.loads(installation.to_channel))
            except Exception:
                pass
        elif isinstance(installation.to_channel, list):
            channels.extend(installation.to_channel)
        else:
            channels.append(installation.to_channel)
        return [channel for channel in channels if channel]


class SlackSender(BaseSender):
    def __init__(self, slack_app, cache: Cache):
        super().__init__(cache=cache, slack_app=slack_app)

    @staticmethod
    def get_retry_after(exc):
        try:
            retry_after = int(exc.response.headers.get("Retry-After", 15))
        except Exception:
            retry_after = 15
        LOG.info(f"Slack Rate limited. Retrying after {retry_after} seconds...")
        return retry_after

    def post_to_slack(self, tenant, installation, thread_id, **message):
        max_tries = 0
        while True:
            try:
                channels = self.extract_channels(installation)
                if not channels:
                    LOG.warning("No Slack channel resolved for tenant %s; skipping send", tenant)
                    return None
                for channel in channels:
                    channel_id = channel.get("id")
                    if thread_id:
                        response = self.slack_app.client.reply_in_thread(
                            token=installation.token, channel_id=channel_id, thread_ts=thread_id, **message
                        )
                    else:
                        response = self.slack_app.client.chat_post(
                            channel_id=channel_id, token=installation.token, **message
                        )
                    workspace_url.remember(installation)
                    return response

            except SlackApiError as exc:
                if retriable_slack_api_error(exc) and max_tries < settings.slack.max_rate_limit_retries:
                    retry_after = self.get_retry_after(exc)
                    # time.sleep is intentional: this method runs via asyncio.to_thread,
                    # so it blocks the threadpool worker, not the event loop.
                    time.sleep(retry_after)
                    max_tries += 1
                    continue
                # Slack's error code is on the response; the caller reports it.
                LOG.warning(
                    "Slack refused the post for tenant %s: %s",
                    tenant,
                    (getattr(exc.response, "data", None) or {}).get("error"),
                )
                return exc.response
            except Exception as exc:
                LOG.exception(f"Failed to send message for tenant {tenant} due to: {exc}")
                return None

    def post_to_slack_with_blocks_fallback(self, tenant, installation, **message):
        """Like post_to_slack, but bisects via send_blocks_with_fallback on a
        block-shape rejection (e.g. Slack's table character caps) instead of
        dropping the whole message. Non-threaded only."""
        blocks = message.pop("blocks", None) or []
        attachments = message.pop("attachments", None)
        channels = self.extract_channels(installation)
        if not channels:
            LOG.warning("No Slack channel resolved for tenant %s; skipping send", tenant)
            return None
        channel_id = channels[0].get("id")
        sent = []
        blocks_sent_count = 0

        def send_fn(block_list):
            nonlocal blocks_sent_count
            kwargs = dict(message)
            if block_list:
                kwargs["blocks"] = block_list
            # attachments render after blocks within a message, so they belong
            # on whichever send carries the tail of the original blocks - a
            # running count rather than object identity, since the same block
            # object can recur in the list (e.g. a shared divider constant).
            if attachments and (not blocks or blocks_sent_count + len(block_list) == len(blocks)):
                kwargs["attachments"] = attachments
            sent.append(self.slack_app.client.chat_post(channel_id=channel_id, token=installation.token, **kwargs))
            blocks_sent_count += len(block_list)

        max_tries = 0
        while True:
            try:
                if blocks:
                    send_blocks_with_fallback(blocks, send_fn)
                else:
                    send_fn(blocks)
                return sent[-1] if sent else None
            except SlackApiError as exc:
                # Retrying after a partial bisected send would duplicate it.
                if not sent and retriable_slack_api_error(exc) and max_tries < settings.slack.max_rate_limit_retries:
                    time.sleep(self.get_retry_after(exc))
                    max_tries += 1
                    continue
                # Slack's error code is on the response; the caller reports it.
                LOG.warning(
                    "Slack refused the post for tenant %s: %s",
                    tenant,
                    (getattr(exc.response, "data", None) or {}).get("error"),
                )
                return exc.response
            except Exception as exc:
                LOG.exception(f"Failed to send message for tenant {tenant} due to: {exc}")
                return None

    @staticmethod
    async def check_if_sent_already(session, fingerprint, team_id, channels, tenant_id=None):
        """The thread of this alert's first post in the target channel, from the
        last day; a repeat after that starts a new post."""
        # The same finding may have been delivered to several channels (rule
        # routing vs defaults), each with its own thread — so scan the
        # fingerprint's rows for the target channel instead of comparing only
        # the latest row.
        normalized_channel = normalize_channel(channels)
        target_channel_id = normalized_channel.get("id") if isinstance(normalized_channel, dict) else None
        if not (target_channel_id and fingerprint):
            return None

        query = (
            select(SentNotifications)
            .filter(
                SentNotifications.fingerprint == fingerprint,
                SentNotifications.created_at >= utc_now() - delivery_records.REPEAT_WINDOW,
                or_(
                    and_(
                        delivery_records.first_post("slack"),
                        SentNotifications.team_id == team_id,
                        SentNotifications.destination == target_channel_id,
                    ),
                    and_(
                        delivery_records.written_before_delivery_columns(), SentNotifications.slack_team_id == team_id
                    ),
                ),
            )
            .order_by(SentNotifications.created_at.desc())
        )
        if tenant_id:
            query = query.filter(SentNotifications.tenant_id == tenant_id)
        result = await session.execute(query)
        for notification in result.scalars():
            if notification.kind is not None:
                return notification.message_id
            if not notification.slack_metadata:
                continue
            try:
                slack_metadata = json.loads(notification.slack_metadata)
            except json.JSONDecodeError:
                LOG.warning(f"Failed to parse slack_metadata for fingerprint {fingerprint}")
                continue
            if slack_metadata.get("channel") == target_channel_id:
                return notification.slack_thread_id

        return None

    def get_new_sent_notification(self, team_id, tenant_id, slack_response, fingerprint, account_id=None):
        data = slack_response.data
        notification = SentNotifications(
            id=uuid.uuid4(),
            created_at=utc_now(),
            tenant_id=tenant_id,
            fingerprint=fingerprint,
            account_id=account_id,
            slack_thread_id=data.get("ts"),
            slack_team_id=team_id,
            slack_metadata=json.dumps(
                {
                    "channel": data.get("channel"),
                    "bot_id": data.get("message").get("bot_id"),
                }
            ),
        )
        return notification


class DiscordSender(BaseSender):
    def __init__(self, cache: Cache):
        super().__init__(cache=cache)

    async def acquire_discord_access_token(self, session, discord_installation):
        # Bot tokens are static (no refresh flow); stored encrypted, decrypt at use.
        # Isolate a decrypt failure to Discord so other platforms still deliver.
        from notifications_server.services.discord.token_store import resolve_token

        try:
            return resolve_token(discord_installation)
        except Exception as e:
            LOG.error("Failed to decrypt Discord bot token for installation %s: %s", discord_installation.id, e)
            return None

    @staticmethod
    async def check_if_sent_already(session, fingerprint, tenant_id, channel_id):
        """Message id of the original Discord post for this fingerprint+channel
        from the last day, or None — repeat findings reply to it instead of
        posting fresh messages."""
        if not fingerprint:
            return None
        result = await session.execute(
            select(SentNotifications)
            .filter(
                SentNotifications.tenant_id == tenant_id,
                SentNotifications.fingerprint == fingerprint,
                SentNotifications.created_at >= utc_now() - delivery_records.REPEAT_WINDOW,
                or_(
                    and_(delivery_records.first_post("discord"), SentNotifications.destination == str(channel_id)),
                    and_(
                        delivery_records.written_before_delivery_columns(),
                        SentNotifications.discord_channel_id == str(channel_id),
                    ),
                ),
            )
            .order_by(SentNotifications.created_at.desc())
            .limit(1)
        )
        notification = result.scalars().first()
        if notification is None:
            return None
        return notification.message_id if notification.kind is not None else notification.discord_message_id

    @staticmethod
    def get_new_sent_notification(tenant_id, channel_id, message_id, fingerprint, account_id=None):
        return SentNotifications(
            id=uuid.uuid4(),
            created_at=utc_now(),
            tenant_id=tenant_id,
            fingerprint=fingerprint,
            account_id=account_id,
            discord_channel_id=channel_id,
            discord_message_id=message_id,
        )


# ----------------------------- Grouped Message Handler -----------------------------


def _named(response, ip):
    """A result with the name of its destination, when its routing names it."""
    name = channel_name(ip)
    if name and isinstance(response, dict) and not response.get("destination_name"):
        response["destination_name"] = name
    return response


def rule_category(type_, payload):
    """The rule category a message falls under, for its delivery rows."""
    try:
        return NotificationRuleMatcher.get_filters_from_notification_payload(type_, payload or {})[0] or None
    except Exception:
        return (payload or {}).get("source")


# A storm refuses alerts by the thousand, so only every this-many-th refusal is logged.
REFUSED_LOG_EVERY = 100


def grouped_unit(index, group_type, item):
    """(key, message type, payload) to match one queued alert of a group. An
    anomaly is queued as its finding, so it is matched as the finding it is.
    A batch-delivery item is a finding too, under its own real source rather
    than a hardcoded one, so it re-matches the same rule that queued it."""
    if group_type == "anomaly":
        return index, "finding", {"source": "anomaly", "parameters": {"finding": item.get("parameters") or {}}}
    if group_type == "batch":
        return (
            index,
            "finding",
            {"source": item.get("source") or "", "parameters": {"finding": item.get("parameters") or {}}},
        )
    return index, group_type, item


class GroupedMessageHandler:
    def __init__(self, cache: Cache, message_service: "MessageService"):
        self.cache = cache
        self.message_service = message_service
        # reuse MessageService's _group_tasks and locks to keep behavior
        self._group_tasks = message_service._group_tasks
        self._flush_locks = message_service._flush_locks

    async def enqueue(self, payload: Dict[str, Any]):
        try:
            tenant_id = payload["tenant_id"]
            group_type = payload["type"]
            key = f"grouped:{tenant_id}:{group_type}"
            due_key = f"{key}:due"
            redis_client = self.cache.redis_client
            if not redis_client:
                return {"status": "ignored"}

            def _push():
                if redis_client.llen(key) >= settings.notifications.grouped_max_queued_items:
                    return False
                with redis_client.pipeline() as pipe:
                    pipe.lpush(key, json.dumps(payload, default=str))
                    pipe.expire(key, settings.notifications.grouped_redis_ttl_seconds)
                    pipe.execute()
                return True

            if not await run_in_cache_thread(_push):
                return await self._refuse_over_cap(key)

            delay_seconds = settings.notifications.grouped_flush_delay_seconds
            # nx=True: only the alert that creates this key sets its due time,
            # so the schedule lives in Redis and survives a restart that would
            # otherwise drop the in-memory timer below.
            await run_in_cache_thread(
                redis_client.set,
                due_key,
                int(time.time()) + delay_seconds,
                nx=True,
                ex=settings.notifications.grouped_redis_ttl_seconds,
            )

            if key not in self._group_tasks:
                # Time the timer from the stored due time, not a fresh full
                # window: after a restart the first new push would otherwise
                # push an already-due batch back by up to an hour, and the
                # sweep skips any key that has a local timer.
                due_at = await run_in_cache_thread(redis_client.get, due_key)
                try:
                    delay_seconds = max(int(due_at) - int(time.time()), 0)
                except (TypeError, ValueError):
                    pass  # due_key gone (expired between SET and GET): keep the full window
                LOG.info("Scheduling flush for %s in %d seconds", key, delay_seconds)
                task = asyncio.create_task(self._delayed_flush(key, delay_seconds))
                self._group_tasks[key] = {"task": task, "scheduled_at": utc_now()}

            length = await run_in_cache_thread(redis_client.llen, key)
            LOG.info("Enqueued grouped msg to %s (count=%d)", key, length)
            return {"status": "queued"}
        except Exception as e:
            LOG.error(f"failed to cache messages for grouping due to {e}")

    async def _refuse_over_cap(self, key):
        """The alerts already queued are kept and this one stays out of the digest. "ignored", not "failed":
        delivery history still records it, and a retry would only add to the storm."""
        redis_client = self.cache.redis_client

        def _count():
            with redis_client.pipeline() as pipe:
                pipe.incr(f"{key}:refused")
                pipe.expire(f"{key}:refused", settings.notifications.grouped_redis_ttl_seconds)
                return pipe.execute()[0]

        refused = await run_in_cache_thread(_count)
        if refused % REFUSED_LOG_EVERY == 1:
            LOG.warning("Digest %s is full: refused %d alert(s) so far", key, refused)
        return {"status": "ignored"}

    async def _delayed_flush(self, key, delay_seconds):
        try:
            LOG.debug("Starting delayed flush timer for %s (%d seconds)", key, delay_seconds)
            await asyncio.sleep(delay_seconds)
            redis_client = self.cache.redis_client
            if not redis_client:
                return
            has_live = await run_in_cache_thread(redis_client.llen, key)
            has_claimed = await run_in_cache_thread(redis_client.exists, f"{key}:claim")
            if not has_live and not has_claimed:
                LOG.info("No messages left for key %s before scheduled flush, skipping", key)
                return

            await self._flush_group(key)

        except asyncio.CancelledError:
            LOG.info("Flush task for %s was cancelled", key)
            raise
        except Exception as e:
            LOG.exception("Unexpected error in delayed flush for %s: %s", key, e)
        finally:
            self._group_tasks.pop(key, None)
            LOG.debug("Cleanup complete for delayed flush task of %s", key)

    @staticmethod
    def _unwrap_entry(raw):
        """(payload, where it is still owed or None, attempts); a brand-new entry has
        no wrapper. A retry names the channels it is owed to; one queued by an
        older pod names only platforms."""
        if isinstance(raw, dict) and "payload" in raw and "attempts" in raw:
            if raw.get("retry_destinations"):
                owed = {"destinations": retry_keys(raw["retry_destinations"])}
            elif raw.get("retry_platforms"):
                owed = {"platforms": set(raw["retry_platforms"])}
            else:
                owed = None
            return raw["payload"], owed, raw["attempts"]
        return raw, None, 0

    @staticmethod
    def _still_owed(owed, route_key):
        if not owed:
            return True
        if "destinations" in owed:
            return route_key in owed["destinations"]
        return route_key[0] in owed["platforms"]

    async def _claim_batch(self, key, claim_key):
        """RENAME atomically moves the batch out of `key`, so a push that
        lands after this can't be lost. Gated by a lease so two callers — two
        pods' local timers, a timer racing a sweep — can't both act on the
        same key: only the lease-holder tries the RENAME. The other gets
        None, unless the lease is stale, meaning the pod that held it is gone
        and this claim would otherwise sit unresumed until its TTL silently
        drops it — the same loss this fix exists to close."""
        redis_client = self.cache.redis_client
        lease_key = f"{claim_key}:claimed_at"
        now_ts = int(time.time())
        acquired = await run_in_cache_thread(
            redis_client.set, lease_key, now_ts, nx=True, ex=settings.notifications.grouped_redis_ttl_seconds
        )
        if not acquired:
            claimed_at = await run_in_cache_thread(redis_client.get, lease_key)
            try:
                stale = (
                    claimed_at is None
                    or (now_ts - int(claimed_at)) >= settings.notifications.grouped_claim_stale_seconds
                )
            except (TypeError, ValueError):
                stale = True
            if not stale:
                return None  # another pod is actively working this claim
            await run_in_cache_thread(
                redis_client.set, lease_key, now_ts, ex=settings.notifications.grouped_redis_ttl_seconds
            )

        def _rename():
            # RENAME keeps the list's TTL, which can be shorter than the wait before a stale claim is resumed.
            # Only here, not on a resume: the TTL is what ends a batch that fails on every attempt.
            with redis_client.pipeline() as pipe:
                pipe.rename(key, claim_key)
                pipe.expire(claim_key, settings.notifications.grouped_redis_ttl_seconds)
                pipe.delete(f"{key}:refused")  # the list is empty again, so the next storm logs from its first refusal
                pipe.execute()

        if not await run_in_cache_thread(redis_client.exists, claim_key):
            try:
                await run_in_cache_thread(_rename)
            except redis.exceptions.ResponseError:
                if await run_in_cache_thread(redis_client.exists, claim_key):
                    return None  # another pod's rename won; its lease, leave it
                await run_in_cache_thread(redis_client.delete, lease_key)
                return []  # nothing queued
        return await run_in_cache_thread(redis_client.lrange, claim_key, 0, -1)

    async def _release_claim(self, key, claim_key, due_key):
        """Clears the claim with nothing left to retry. A push landing in
        `key` while this flush ran couldn't set its own due time — its SET NX
        no-ops against the in-progress flush's due_key — so if `key` has
        data, re-arm due_key for a fresh window instead of deleting it and
        leaving that push with nothing watching to flush it."""
        redis_client = self.cache.redis_client

        def _execute():
            has_new_items = bool(redis_client.exists(key))
            with redis_client.pipeline() as pipe:
                pipe.delete(claim_key)
                pipe.delete(f"{claim_key}:claimed_at")
                if has_new_items:
                    new_due = int(time.time()) + settings.notifications.grouped_flush_delay_seconds
                    pipe.set(due_key, new_due, ex=settings.notifications.grouped_redis_ttl_seconds)
                else:
                    pipe.delete(due_key)
                pipe.execute()

        await run_in_cache_thread(_execute)

    @staticmethod
    async def _batch_account_names(session, tenant_id, batch):
        """{account id: name} for a batch digest — a finding carries only its
        account id. Empty on failure, so the digest falls back to the ids
        rather than not going out."""
        account_ids = set()
        for payload, _, _ in batch:
            finding = payload.get("parameters") or {}
            account_id = finding.get("cloud_account_id") or finding.get("account_id")
            # A malformed id would fail the whole uuid IN query, not just its own row.
            try:
                uuid.UUID(str(account_id))
            except ValueError:
                continue
            account_ids.add(str(account_id))
        if not account_ids:
            return {}
        try:
            # A savepoint, so a failure rolls back only this read — a full
            # rollback would expire the installations the sends below still use.
            async with session.begin_nested():
                result = await session.execute(
                    select(CloudAccount.id, CloudAccount.account_name).filter(
                        CloudAccount.id.in_(account_ids), CloudAccount.tenant == tenant_id
                    )
                )
                rows = result.all()
        except SQLAlchemyError as e:
            LOG.warning("Account names for the batch digest of tenant %s failed; showing ids: %s", tenant_id, e)
            return {}
        return {str(account_id): name for account_id, name in rows if name}

    async def _send_batch(self, session, tenant_id, orig_type, batch, routes, installed_platforms, dispatch):
        """Returns (attempted indexes, {index: retry keys of the channels still
        owed it}, raw responses, [(title, attempt, that route's responses), ...]
        to record once the session this ran in has closed)."""
        attempted_indexes = set()
        failed_destinations_by_index = defaultdict(set)
        platform_responses = []
        sent = []
        account_names = await self._batch_account_names(session, tenant_id, batch) if orig_type == "batch" else None
        for ip, channel, indexes in routes:
            route_key = retry_key(ip, channel)
            # On a retry, skip a channel that already has the item.
            effective_indexes = [i for i in indexes if self._still_owed(batch[i][1], route_key)]
            if not effective_indexes:
                continue
            attempted_indexes.update(effective_indexes)
            self.message_service.point_at(installed_platforms, ip, channel)
            events = [batch[i][0]["parameters"] for i in effective_indexes]
            if orig_type == "anomaly":
                # Mark expected's button carries the tenant whose digest it is.
                events = [{**event, "tenant_id": tenant_id} for event in events]
            if orig_type in ("anomaly", "slo_alert") and settings.notifications.digest_resolved_enabled:
                # A firing alert and its resolve in one window show once, as resolved;
                # an SLO's hourly repeats show once too. SLO items carry no updated_at,
                # so the newest queued one is the state shown.
                events = latest_per_key(events)
            params = {"events": events}
            if account_names is not None:
                params["account_names"] = account_names
            responses = (
                await self.message_service.send_template_notification(
                    session, tenant_id, {"parameters": params}, f"grouped_{orig_type}", [ip]
                )
                or []
            )
            dispatch.title = delivery_records.title_of(dispatch.kind, params)
            attempt = max(batch[i][2] for i in effective_indexes) + 1
            dispatch.attempt = max(dispatch.attempt, attempt)
            sent.append((dispatch.title, attempt, responses))
            platform_responses.extend(responses)
            failures = [r for r in responses if isinstance(r, dict) and r.get("status") == "failed"]
            if any(r.get("retryable") is not False for r in failures):
                for i in effective_indexes:
                    failed_destinations_by_index[i].add(route_key)
            elif failures:
                LOG.warning("Digest %s not delivered to %s, and sending again cannot help", orig_type, route_key)
        await MessageService._save_stored_cards(session, dispatch, platform_responses)
        return attempted_indexes, failed_destinations_by_index, platform_responses, sent

    @staticmethod
    def _build_retry_entries(key, batch, attempted_indexes, failed_destinations_by_index):
        """Items still owed to a channel, capped at task_retry_count — past that, drop rather than hold forever."""
        retry_entries = []
        for i, (payload, _, attempts) in enumerate(batch):
            if i not in attempted_indexes:
                continue  # stopped by rules this round, same as before: drop, don't hold
            still_pending = sorted(failed_destinations_by_index.get(i) or (), key=str)
            if not still_pending:
                continue  # delivered to every channel it was attempted on, or failed there for good
            platforms = sorted({platform for platform, _, _ in still_pending})
            attempts += 1
            if attempts > settings.notifications.task_retry_count:
                LOG.error(
                    "Dropping grouped alert for %s after %d failed attempts to %s",
                    key,
                    attempts,
                    platforms,
                )
                continue
            destinations = [
                {"platform": platform, "destination_id": destination_id, "channel_id": channel_id}
                for platform, destination_id, channel_id in still_pending
            ]
            # retry_platforms too: a pod still on the older code reads only that.
            retry_entries.append(
                json.dumps(
                    {
                        "payload": payload,
                        "retry_destinations": destinations,
                        "retry_platforms": platforms,
                        "attempts": attempts,
                    },
                    default=str,
                )
            )
        return retry_entries

    async def _finalize_flush(self, key, claim_key, due_key, retry_entries, platform_responses):
        """One pipeline, so a crash mid-finalize can't land only the claim
        clear and lose the retry_entries (or vice versa) — it's all or
        nothing on the Redis side."""
        if not retry_entries:
            await self._release_claim(key, claim_key, due_key)
            LOG.debug("Successfully flushed %s", key)
            return {"status": "ok"}

        redis_client = self.cache.redis_client
        retry_due = int(time.time()) + settings.notifications.grouped_flush_retry_delay_seconds

        def _execute():
            with redis_client.pipeline() as pipe:
                pipe.delete(claim_key)
                pipe.delete(f"{claim_key}:claimed_at")
                # Appends onto whatever a concurrent push already left in
                # `key` — no separate handling needed for that case here.
                pipe.rpush(key, *retry_entries)
                pipe.expire(key, settings.notifications.grouped_redis_ttl_seconds)
                pipe.set(due_key, retry_due, ex=settings.notifications.grouped_redis_ttl_seconds)
                pipe.execute()

        await run_in_cache_thread(_execute)

        LOG.warning(
            "Not all notifications sent successfully for %s (responses: %s), re-queued %d item(s) for the "
            "failed channel(s) only",
            key,
            platform_responses,
            len(retry_entries),
        )
        if key not in self._group_tasks:
            delay = max(retry_due - int(time.time()), 0)
            task = asyncio.create_task(self._delayed_flush(key, delay))
            self._group_tasks[key] = {"task": task, "scheduled_at": utc_now()}
        return {"status": "partial_failure", "delivery_status": platform_responses}

    async def _flush_group(self, key):
        async with self._flush_locks[key]:
            redis_client = self.cache.redis_client
            if not redis_client:
                LOG.error("Redis unavailable during flush for %s", key)
                return {"status": "failed", "error": "redis_unavailable"}

            due_key = f"{key}:due"
            claim_key = f"{key}:claim"
            try:
                raw_list = await self._claim_batch(key, claim_key)
            except Exception as e:
                LOG.exception("Failed reading from Redis for %s: %s", key, e)
                return {"status": "failed", "error": "Unexpected error; see server logs"}

            if raw_list is None:
                return {"status": "ok"}  # another pod actively holds the lease
            if not raw_list:
                await self._release_claim(key, claim_key, due_key)
                LOG.info("No messages to flush for key %s", key)
                return {"status": "ok"}

            LOG.info("Flushing %d messages for %s", len(raw_list), key)

            try:
                _, tenant_id, orig_type = key.split(":", 2)
                batch = [self._unwrap_entry(json.loads(item)) for item in raw_list]

                units = [grouped_unit(index, orig_type, payload) for index, (payload, _, _) in enumerate(batch)]
                dispatch = delivery_records.dispatch_for(
                    tenant_id,
                    f"grouped_{orig_type}",
                    {},
                    source=rule_category(units[0][1], units[0][2]),
                )
                async with BaseDB.async_session(self.message_service.engine)() as session:
                    installed_platforms = await self.message_service.get_installed_platforms_from_cache_or_db(
                        session, tenant_id
                    )
                    if not installed_platforms:
                        LOG.warning("No messaging platform installation for tenant %s", tenant_id)
                        await self._release_claim(key, claim_key, due_key)
                        return {"status": "ok"}

                    # Each alert is matched on its own, so every channel gets only
                    # the alerts routed to it; anomalies match as troubleshooting findings.
                    # Every grouped digest is already an hourly message, so a matching
                    # batch rule is satisfied by it: honour_batch=False routes the item
                    # to that rule's channels instead of holding it for batch delivery,
                    # which nothing here would pick up again — an anomaly or SLO alert a
                    # batch rule matched used to be dropped from its digest.
                    routes = await self.message_service.route_units(
                        session,
                        tenant_id,
                        units,
                        installed_platforms,
                        dispatch=dispatch,
                        honour_batch=False,
                    )
                    if not routes:
                        LOG.debug("Nothing to send for %s: every alert was stopped by the rules", key)
                        await self._release_claim(key, claim_key, due_key)
                        return {"status": "ok"}

                    attempted_indexes, failed_destinations_by_index, platform_responses, sent = await self._send_batch(
                        session, tenant_id, orig_type, batch, routes, installed_platforms, dispatch
                    )

                # Recorded once the session is closed, so recording never holds a second connection.
                for title, attempt, route_responses in sent:
                    dispatch.title, dispatch.attempt = title, attempt
                    await delivery_records.record_results(
                        getattr(self.message_service, "engine", None), dispatch, route_responses
                    )

                retry_entries = self._build_retry_entries(key, batch, attempted_indexes, failed_destinations_by_index)
                return await self._finalize_flush(key, claim_key, due_key, retry_entries, platform_responses)

            except Exception as e:
                LOG.exception("Error flushing group %s: %s", key, e)
                return {"status": "failed", "error": "Unexpected error; see server logs"}

    async def sweep(self):
        """Backstop for the in-memory flush timer: a due group, or a claim left by a crashed flush."""
        redis_client = self.cache.redis_client
        if not redis_client:
            return

        now_ts = int(time.time())
        cursor = 0
        while True:
            cursor, due_keys = await run_in_cache_thread(redis_client.scan, cursor, match="grouped:*:due", count=200)
            for due_key in due_keys:
                key = due_key[: -len(":due")]
                if key in self._group_tasks:
                    continue
                # An existing claim means it's already claimed (actively being
                # sent, or crashed) — the claim scan below decides that, gated
                # on lease staleness; flushing here too would resend it.
                if await run_in_cache_thread(redis_client.exists, f"{key}:claim"):
                    continue
                due_at = await run_in_cache_thread(redis_client.get, due_key)
                if due_at is not None and int(due_at) <= now_ts:
                    await self._flush_group(key)
            if cursor == 0:
                break

        cursor = 0
        while True:
            cursor, claim_keys = await run_in_cache_thread(
                redis_client.scan, cursor, match="grouped:*:claim", count=200
            )
            for claim_key in claim_keys:
                key = claim_key[: -len(":claim")]
                if key in self._group_tasks:
                    continue
                # Staleness is decided once, inside _claim_batch's lease check.
                await self._flush_group(key)
            if cursor == 0:
                break


# ----------------------------- MessageService -----------------------------


class MessageService:
    def __init__(self, engine, slack_app):
        self.slack_app = slack_app
        self.engine = engine
        self.cache = cache
        self.rules_service = NotificationRulesService(self.engine)
        self.rule_matcher = NotificationRuleMatcher(self.rules_service)
        self._group_tasks: Dict[str, Dict[str, Any]] = {}
        self._flush_locks: Dict[str, Lock] = defaultdict(Lock)

        # Senders
        self.slack_sender = SlackSender(slack_app, cache)
        self.discord_sender = DiscordSender(cache)

        # grouped handler
        self.group_handler = GroupedMessageHandler(cache, self)

    # ----------------------------- High level send -----------------------------
    async def send_message(self, request: SendMessageRequest):
        # Convert to dict once for downstream code that still uses dict access
        payload = request.dict(exclude_none=True, by_alias=True)
        dispatch = self._dispatch_for(request, payload)
        send = self._send_from_nubi if request.source == NUBI_SOURCE and not request.thread else self._send
        results = await send(request, payload, dispatch)
        await delivery_records.record_results(getattr(self, "engine", None), dispatch, results)
        return results

    @staticmethod
    def _dispatch_for(request, payload):
        return delivery_records.dispatch_for(
            request.tenant_id,
            request.type,
            payload,
            source=rule_category(request.type, payload),
            dispatch_id=getattr(request, "dispatch_id", None),
            attempt=getattr(request, "attempt", None),
        )

    async def _send(self, request, payload, dispatch):
        tenant_id = request.tenant_id
        type_ = request.type
        source = request.source or ""
        thread = request.thread
        parameters = payload.get("parameters", {})

        try:
            if thread:
                # Threaded replies bypass rules, except automation messages: a
                # rule that silences task chatter has to cover threaded posts too.
                if source == AUTOMATION_SOURCE:
                    async with BaseDB.async_session(self.engine)() as session:
                        matched_rules, _ = await self.rule_matcher.match_notification_rules(
                            session, tenant_id, type_, payload
                        )
                    default_policy = await self.rule_matcher.rules_service.get_default_policy(tenant_id, source)
                    outcome = resolve_outcome(
                        matched_rules,
                        source=source,
                        event_type=payload.get("event_type"),
                        default_policy=default_policy,
                    )
                    dispatch.matched = matched_rules
                    delivery_records.routed(dispatch, outcome, payload)
                    if outcome.response is not None:
                        return outcome.response
                dispatch.requested = True  # the caller named the thread
                return await self.send_threaded_reply(tenant_id, thread, parameters, dispatch=dispatch)

            if type_ == "finding_resolved":
                # An anomaly's firing went out in a grouped digest, which records
                # no thread to reply in; its resolve joins the next digest instead.
                if settings.notifications.digest_resolved_enabled:
                    group_result = await self._maybe_enqueue_anomaly(parameters, tenant_id)
                    if group_result is not None:
                        return group_result
                return await self.send_finding_resolved_reply(tenant_id, parameters)

            if type_ == "finding_returned":
                return await self._queue_returned_anomaly(parameters, tenant_id)

            group_result = await self._maybe_handle_grouped_message(source, parameters, tenant_id, payload)
            if group_result is not None:
                return group_result

            sections = account_sections(type_, parameters)
            if sections:
                return await self.send_rollup(tenant_id, type_, payload, sections, request, dispatch=dispatch)

            async with BaseDB.async_session(self.engine)() as session:
                matched_rules, source = await self.rule_matcher.match_notification_rules(
                    session, tenant_id, type_, payload
                )
                dispatch.source = source or dispatch.source
                dispatch.matched = matched_rules

                if type_ == "finding":
                    finding_priority = (parameters.get("finding") or {}).get("priority")
                    if is_realtime_severity_gated(finding_priority, matched_rules):
                        LOG.debug(
                            "Finding gated from real-time delivery (priority=%s, tenant=%s)",
                            finding_priority,
                            tenant_id,
                        )
                        return [
                            system_response(
                                "severity_gated",
                                "Low/informational findings are digest-only by default; "
                                "add a notification rule with this severity for real-time delivery",
                            )
                        ]

                default_policy = await self.rule_matcher.rules_service.get_default_policy(tenant_id, source)
                outcome = resolve_outcome(
                    matched_rules, source=source, event_type=payload.get("event_type"), default_policy=default_policy
                )
                delivery_records.routed(dispatch, outcome, payload)
                if outcome.response is not None:
                    return await self._handle_stopped_outcome(type_, source, tenant_id, parameters, outcome.response)

                installed_platforms = await self.get_installed_platforms_from_cache_or_db(session, tenant_id)
                installed_platforms = self._scope_to_retry_platforms(
                    installed_platforms, getattr(request, "retry_platforms", None)
                )
                if not installed_platforms:
                    return [not_sent_response("system", NO_DESTINATION)]

                self.get_channels_from_request_or_defaults(
                    installed_platforms, outcome.targets, source, payload, use_defaults=outcome.use_defaults
                )
                await self._apply_gchat_default_fallback(session, tenant_id, installed_platforms, payload)
                self._scope_to_retry_destinations(installed_platforms, getattr(request, "retry_destinations", None))
                if not any(ip.to_channel for ip in installed_platforms):
                    return [not_sent_response("system", NO_DESTINATION)]

                fingerprint = get_fingerprint(type_, payload)
                return await send_in_rounds(
                    installed_platforms,
                    lambda platforms: self.trigger_notification(
                        session, fingerprint, platforms, payload, parameters, [], tenant_id, type_, dispatch=dispatch
                    ),
                )

        except Exception:
            LOG.exception("Can't send message, tenant_id=%s, type=%s", tenant_id, type_)
            return [failure("system", INTERNAL_ERROR)]

    async def _send_from_nubi(self, request, payload, dispatch):
        """A message a person sent from Nubi goes to the channels they named and
        nowhere else: no rule, snooze or default channel applies to it."""
        dispatch.requested = True
        if not payload.get("channels"):
            return [not_sent_response("system", NO_DESTINATION)]
        try:
            return await self._deliver_to_requested_channels(request, payload, dispatch)
        except Exception:
            LOG.exception("Can't send a message from Nubi (tenant %s)", request.tenant_id)
            return [failure("system", INTERNAL_ERROR)]

    async def _deliver_to_requested_channels(self, request, payload, dispatch):
        tenant_id = request.tenant_id
        parameters = payload.get("parameters", {})
        async with BaseDB.async_session(self.engine)() as session:
            installed_platforms = await self.get_installed_platforms_from_cache_or_db(session, tenant_id)
            installed_platforms = self._scope_to_retry_platforms(
                installed_platforms, getattr(request, "retry_platforms", None)
            )
            self.get_channels_from_request_or_defaults(
                installed_platforms, [], NUBI_SOURCE, payload, use_defaults=False
            )
            self._scope_to_retry_destinations(installed_platforms, getattr(request, "retry_destinations", None))
            if not any(ip.to_channel for ip in installed_platforms):
                return [not_sent_response("system", NO_DESTINATION)]

            fingerprint = get_fingerprint(request.type, payload)
            return await send_in_rounds(
                installed_platforms,
                lambda platforms: self.trigger_notification(
                    session, fingerprint, platforms, payload, parameters, [], tenant_id, request.type, dispatch=dispatch
                ),
            )

    async def _maybe_handle_grouped_message(self, source, parameters, tenant_id, kwargs):
        if source and source.lower() == "slo":
            if is_resolved(parameters.get("status")):
                # A recovered SLO is a line of the digest's Resolved section and
                # nothing else. With the section off, or when it cannot be
                # queued, it is dropped: carried on, it would go out as a breach.
                if not settings.notifications.digest_resolved_enabled:
                    return [system_response("dropped", "The SLO digest lists resolved SLOs only when enabled")]
                return await self.group_handler.enqueue(kwargs) or [
                    failed_response("system", INTERNAL_ERROR, error_code="grouping_failed", retryable=False)
                ]
            return await self.group_handler.enqueue(kwargs)

        return await self._maybe_enqueue_anomaly(parameters, tenant_id)

    async def _maybe_enqueue_anomaly(self, parameters, tenant_id, returned=False):
        """Queue an anomaly finding, firing, resolved or returned, for the
        grouped anomaly digest. None when the finding is not an anomaly."""
        finding = parameters.get("finding") or {}
        finding_source = finding.get("source", "")
        if finding_source and finding_source.lower() == "anomaly":
            if returned:
                finding = {**finding, "returned": True}
            anomaly = {
                "source": "anomaly",
                "type": "anomaly",
                "tenant_id": tenant_id,
                "parameters": finding,
            }
            return await self.group_handler.enqueue(anomaly)

        return None

    async def _handle_stopped_outcome(self, type_, source, tenant_id, parameters, response):
        """response is what resolve_outcome decided for a message it won't
        deliver now. A finding held for batch delivery is queued for the
        digest instead of dropped; every other stop (suppressed, snoozed,
        dropped) returns as resolve_outcome already decided it."""
        if type_ == "finding" and response and response[0].get("status") == "queued":
            queued = await self._enqueue_batch_finding(source, tenant_id, parameters)
            if queued is None:
                # Not stored (Redis down or cooling down): fail it so the consumer retries
                # the message, rather than ack a finding no digest will ever hold.
                return [failed_response("system", INTERNAL_ERROR, error_code="grouping_failed", retryable=True)]
            return queued
        return response

    async def _enqueue_batch_finding(self, source, tenant_id, parameters):
        """A finding matched a rule set to hourly batch delivery — hold it for
        the grouped digest instead of dropping it. Its real source travels
        with it so the flush re-matches it against the same rule, the way
        _flush_group already re-matches every grouped item."""
        finding = parameters.get("finding") or {}
        batch_item = {
            "source": source,
            "type": "batch",
            "tenant_id": tenant_id,
            "parameters": finding,
        }
        return await self.group_handler.enqueue(batch_item)

    async def _queue_returned_anomaly(self, parameters, tenant_id):
        """An anomaly that had cleared and fired again joins the next digest,
        labelled. No other source has a message for a return."""
        finding_source = (parameters.get("finding") or {}).get("source") or ""
        if finding_source.lower() != "anomaly":
            return [system_response("dropped", "A returned finding is only announced in the anomaly digest")]
        group_result = await self._maybe_enqueue_anomaly(parameters, tenant_id, returned=True)
        if group_result is not None:
            return group_result
        # enqueue logs its own failure and returns None; say so rather than
        # report the anomaly as unsupported.
        return [failure("system", INTERNAL_ERROR)]

    async def _post_waiting_remediation_teams_cards(self, tenant_id, fingerprint):
        """Remediation posts that arrived before the alert had a Teams card go in its thread now."""
        try:
            await asyncio.to_thread(teams_remediation_thread.flush_pending, tenant_id, fingerprint)
        except Exception as e:
            LOG.warning("Posting waiting remediation Teams posts for %s failed: %s", fingerprint, e)

    async def _post_waiting_remediation_cards(self, tenant_id, fingerprint):
        """Remediation posts that arrived before the alert had a Slack thread (#40734) go in it now."""
        try:
            await asyncio.to_thread(remediation_thread.flush_pending, tenant_id, fingerprint)
        except Exception as e:
            LOG.warning("Posting waiting remediation posts for %s failed: %s", fingerprint, e)

    async def trigger_notification(
        self,
        session,
        fingerprint,
        installed_platforms,
        kwargs,
        parameters,
        platform_responses,
        tenant_id,
        type_,
        dispatch=None,
    ):
        if type_ == "finding":
            new_sent_notifications, platform_responses = await self.send_finding_notification(
                session, tenant_id, parameters, fingerprint, installed_platforms
            )
            delivery_records.fill_all(new_sent_notifications, dispatch, platform_responses)
            if new_sent_notifications and await MessageService._save_after_send(session, new_sent_notifications):
                # Remediation posts may be waiting for this alert's new Slack or Teams thread.
                if any(n.slack_thread_id for n in new_sent_notifications):
                    await self._post_waiting_remediation_cards(tenant_id, fingerprint)
                if any(n.teams_message_id and n.platform == "ms_teams" for n in new_sent_notifications):
                    await self._post_waiting_remediation_teams_cards(tenant_id, fingerprint)
        elif type_ in template_mapping:
            platform_responses = await self.send_template_notification(
                session, tenant_id, kwargs, type_, installed_platforms
            )
            await MessageService._save_stored_cards(session, dispatch, platform_responses)
        else:
            LOG.warning("No template found for notification type '%s' — notification not delivered", type_)
            platform_responses = [failure("system", INVALID_REQUEST)]
        return platform_responses

    # ----------------------------- Installation loading -----------------------------
    async def get_installed_platforms_from_cache_or_db(self, session, tenant_id):
        if self.cache and self.cache.redis_client:
            installed_platforms = await self.cache.aio.get_installations(tenant_id)
            if installed_platforms is not None:
                return installed_platforms

        installed_platforms = await self.get_installed_platforms(session, tenant_id=tenant_id)
        # Detached, like the cached copies: a rollback later in the send would
        # otherwise expire the rows under the senders still to run.
        for ip in installed_platforms:
            if session is not None and ip in session:
                session.expunge(ip)

        if installed_platforms and self.cache and self.cache.redis_client:
            await self.cache.aio.cache_installations(tenant_id, installed_platforms)

        if installed_platforms:
            return installed_platforms

        return []

    @staticmethod
    def _scope_to_retry_platforms(installed_platforms, retry_platforms):
        """Narrow delivery to the platforms that failed last attempt. Set on
        request by NotificationProcessor.send_notification when it re-queues a
        partially-failed send — the platforms that already succeeded must not
        be delivered to again on retry."""
        if not retry_platforms:
            return installed_platforms
        return [ip for ip in installed_platforms if ip.platform in retry_platforms]

    @staticmethod
    def _scope_to_retry_destinations(installed_platforms, retry_destinations):
        """Narrow delivery to the channels that failed last attempt with an error
        worth retrying, set by NotificationProcessor when it re-queues the send.
        A channel that already got the message, or failed for good, is skipped."""
        if not retry_destinations:
            return
        wanted = retry_keys(retry_destinations)
        for ip in installed_platforms:
            channels = [ip.to_channel] + list(getattr(ip, "additional_channels", None) or [])
            kept = [channel for channel in channels if channel and retry_key(ip, channel) in wanted]
            ip.to_channel = kept[0] if kept else None
            ip.additional_channels = kept[1:]

    @staticmethod
    async def _failed_send(session, ip, exc):
        """The result for a send to one destination that raised. A database
        error leaves the session unusable until it is rolled back; any other
        error leaves it alone, keeping cards already stored for other channels."""
        LOG.error("Sending through %s installation %s failed", ip.platform, ip.id, exc_info=exc)
        result = failure(ip.platform, INTERNAL_ERROR, **destination_fields(ip))
        if session is not None and isinstance(exc, SQLAlchemyError):
            try:
                await session.rollback()
            except Exception:
                LOG.exception("Rolling back after the failed send failed")
        return result

    @staticmethod
    async def _save_stored_cards(session, dispatch=None, results=()):
        """Commit the Teams card rows the template senders added, with their
        delivery columns."""
        rows = (getattr(session, "info", None) or {}).pop(STORED_TEAMS_CARDS, None)
        if not rows:
            return
        delivery_records.fill_all(rows, dispatch, results)
        await MessageService._save_after_send(session)

    @staticmethod
    async def _release_connection(session):
        """End a transaction that has only read, so its connection goes back to the
        pool instead of being held through a post that can take seconds. One holding
        a write is left for the send's own commit."""
        if session is None or session.new or session.dirty or session.deleted:
            return
        if session.info.get(STORED_TEAMS_CARDS) or not session.in_transaction():
            return
        if session.sync_session.expire_on_commit:
            return
        try:
            await session.commit()
        except SQLAlchemyError:
            LOG.warning("Ending a read-only transaction before a post failed", exc_info=True)

    @staticmethod
    async def _save_after_send(session, rows=()):
        """Commit rows recorded for posts that already went out. A failure is
        logged, not raised: raising would send the posts again on retry."""
        try:
            if rows:
                session.add_all(rows)
            await session.commit()
            return True
        except Exception:
            LOG.exception("Saving the records of posts already sent failed")
            await session.rollback()
            return False

    # ----------------------------- Rule and channel helpers -----------------------------
    async def match_notification_rules(self, session, tenant_id, type_, kwargs):
        return await self.rule_matcher.match_notification_rules(session, tenant_id, type_, kwargs)

    @staticmethod
    async def get_installed_platforms(session, **kwargs):
        filter_conditions = {key: value for key, value in kwargs.items() if value is not None}
        result = await session.execute(select(MessagingPlatform).filter_by(**filter_conditions))
        # Google Chat and MS Teams are integrations-only now; ignore any stale legacy
        # messaging_platforms row of theirs so it can't be delivered to.
        installs = [ip for ip in result.scalars().all() if ip.platform not in ("google_chat", "ms_teams")]
        for ip in installs:
            ip._origin = ORIGIN_LEGACY
        tenant_id = filter_conditions.get("tenant_id")
        if tenant_id is None:
            return installs
        # Slack/MS Teams migrating to integrations: an integration install (one per
        # tenant) wins over the legacy messaging_platforms row of the same platform.
        requested = filter_conditions.get("platform")
        target_platforms = [requested] if requested in MESSAGING_PLATFORMS else list(MESSAGING_PLATFORMS)
        integration_installs = []
        for platform in target_platforms:
            integration_installs += await load_integration_installations_async(session, tenant_id, platform)
        # Google Chat (service-account model): bound spaces live in `integrations`
        # (google_chat_space), not messaging_platforms. Synthesize one transient
        # install so Google Chat participates in rule/default routing like every other
        # platform. The default space is resolved fresh per send in
        # _apply_gchat_default_fallback — deliberately left off this (cached) install so
        # changing the default takes effect without waiting for cache expiry.
        if requested in (None, "google_chat"):
            gchat = await MessageService._build_google_chat_installation(session, tenant_id)
            if gchat is not None:
                integration_installs.append(gchat)
        # Webhook targets: many per tenant, no legacy counterpart, routed per-target
        # in get_channels_from_request_or_defaults (never a tenant default).
        if requested is None or requested in WEBHOOK_PLATFORM_TYPES:
            integration_installs += await load_ms_teams_webhook_installations_async(session, tenant_id)
            integration_installs += await load_slack_webhook_installations_async(session, tenant_id)
            integration_installs += await load_google_chat_webhook_installations_async(session, tenant_id)
        if not integration_installs:
            return installs
        overridden = {ip.platform for ip in integration_installs}
        return [ip for ip in installs if ip.platform not in overridden] + integration_installs

    async def route_units(self, session, tenant_id, units, installed_platforms, dispatch=None, honour_batch=True):
        """Match each unit — (key, message type, payload) for one account or one
        alert — on its own and group the keys by the channel they go to. Returns
        [(installation, channel, [keys])]; stopped units go nowhere. dispatch
        collects the rules that routed or stopped any unit. honour_batch=False
        is for the batch digest's own flush: a unit already held for batch
        delivery must route to its rule's channels here, not be held again."""
        # The tenant's rules, mappings and defaults are the same for every unit: read them
        # once. Rules and defaults first: on a cache miss each opens its own session, which
        # must not overlap this one holding a connection for the mappings query.
        rules = await self.rule_matcher.rules_service.get_notification_rules(tenant_id)
        policies = await self.rule_matcher.rules_service.get_default_policies(tenant_id)
        mappings = await self.rule_matcher.load_mappings(session, [rule.id for rule in rules])
        gchat_default = {}
        channels = {}
        for key, type_, payload in units:
            matched_rules, source = await self.rule_matcher.match_notification_rules(
                session, tenant_id, type_, payload, rules=rules, mappings=mappings
            )
            default_policy = self.rule_matcher.rules_service.policy_for(policies, source)
            outcome = resolve_outcome(
                matched_rules,
                source=source,
                event_type=payload.get("event_type"),
                honour_batch=honour_batch,
                default_policy=default_policy,
            )
            if dispatch is not None:
                dispatch.matched.extend(matched_rules)
                dispatch.targets.extend(outcome.targets)
                dispatch.stopped_by = dispatch.stopped_by or outcome.stopped_by
            if outcome.response is not None:
                continue
            self.get_channels_from_request_or_defaults(
                installed_platforms, outcome.targets, source, payload, use_defaults=outcome.use_defaults
            )
            await self._apply_gchat_default_fallback(
                session, tenant_id, installed_platforms, payload, resolved=gchat_default
            )
            for ip in installed_platforms:
                for channel in [ip.to_channel] + list(getattr(ip, "additional_channels", None) or []):
                    if not channel:
                        continue
                    channel_key = (str(ip.id), ip.platform, json.dumps(channel, sort_keys=True, default=str))
                    channels.setdefault(channel_key, (ip, channel, []))[2].append(key)
        return list(channels.values())

    @staticmethod
    def point_at(installed_platforms, ip, channel):
        """Aim delivery at one channel of one installation only."""
        for other in installed_platforms:
            other.to_channel = None
            other.additional_channels = []
        ip.to_channel = channel

    async def send_rollup(self, tenant_id, type_, payload, sections, request=None, dispatch=None):
        """Send a message covering several accounts: one message per channel, each
        with only the accounts routed to that channel."""
        parameters = payload.get("parameters") or {}
        unit = {key: payload[key] for key in ("source", "type", "channels") if payload.get(key)}
        units = [(account_id, type_, {**unit, "parameters": {"account_id": account_id}}) for account_id in sections]
        if dispatch is not None:
            dispatch.requested = bool(payload.get("channels"))
        async with BaseDB.async_session(self.engine)() as session:
            installed_platforms = await self.get_installed_platforms_from_cache_or_db(session, tenant_id)
            if not installed_platforms:
                return [not_sent_response("system", NO_DESTINATION)]
            routes = await self.route_units(session, tenant_id, units, installed_platforms, dispatch=dispatch)
            if not routes:
                return [system_response("suppressed", "Every account in this message was left out by the rules")]
            routes = [route for route in routes if has_recommendations(parameters, route[2])]
            if not routes:
                return [system_response("dropped", "No account routed to a channel has anything to send")]
            routes = self._scope_routes_to_retry(routes, request)
            responses = []
            for ip, channel, account_ids in routes:
                self.point_at(installed_platforms, ip, channel)
                responses.extend(
                    await self.send_template_notification(
                        session, tenant_id, {"parameters": merged_parameters(parameters, account_ids)}, type_, [ip]
                    )
                    or []
                )
            await MessageService._save_stored_cards(session, dispatch, responses)
            return responses

    @staticmethod
    def _scope_routes_to_retry(routes, request):
        """The rollup routes a retry still has to deliver: the channels that
        failed last attempt with an error worth retrying."""
        retry_platforms = getattr(request, "retry_platforms", None)
        if retry_platforms:
            routes = [route for route in routes if route[0].platform in retry_platforms]
        retry_destinations = getattr(request, "retry_destinations", None)
        if retry_destinations:
            wanted = retry_keys(retry_destinations)
            routes = [route for route in routes if retry_key(route[0], route[1]) in wanted]
        return routes

    @staticmethod
    def get_channels_from_request_or_defaults(installed_platforms, matched_rules, source, kwargs, use_defaults=True):
        """Set each installation's target channel(s) from the rules that receive
        the message. A platform no rule names gets its default channel only when
        use_defaults; further channels on one platform go in additional_channels."""
        all_channels = kwargs.get("channels", {})

        for ip in installed_platforms:
            platform = ip.platform
            ip.additional_channels = []

            # Webhooks route only to the target a rule names by id in its channels
            # JSON; no rule -> to_channel stays None -> skipped (no tenant default).
            # A directed send (explicit `channels`) reaches a webhook target only
            # when it names that target's id under the webhook's platform.
            if platform in WEBHOOK_PLATFORM_TYPES:
                if all_channels:
                    ip.to_channel = MessageService._requested_webhook_target(ip, all_channels.get(platform))
                    continue
                ip.to_channel = next(
                    (
                        rule["channels"]
                        for rule in matched_rules
                        if rule.get("platform") == platform
                        and isinstance(rule.get("channels"), dict)
                        and rule["channels"].get("webhook_target_id") is not None
                        and str(rule["channels"]["webhook_target_id"]) == str(ip.id)
                    ),
                    None,
                )
                continue

            to_channel = all_channels.get(platform) if all_channels else None

            if all_channels and to_channel is None:
                ip.to_channel = None
                continue

            if to_channel is not None:
                ip.to_channel = MessageService.get_payload_channel(
                    ip, matched_rules, platform, to_channel, use_defaults
                )
            else:
                rule_channels = _distinct_rule_channels(matched_rules, platform)
                if rule_channels:
                    ip.to_channel = rule_channels[0]
                    ip.additional_channels = rule_channels[1:]
                else:
                    ip.to_channel = ip.channels if use_defaults else None

    @staticmethod
    def _requested_webhook_target(ip, requested):
        """The channel for webhook target `ip` when a directed send names its id,
        in the shape a rule gives it; None otherwise."""
        for entry in requested or []:
            target_id = entry.get("id") if isinstance(entry, dict) else entry
            if target_id is not None and str(target_id) == str(ip.id):
                return {"webhook_target_id": str(ip.id), "name": getattr(ip, "team_name", None)}
        return None

    @staticmethod
    def get_payload_channel(ip, matched_rules, platform, to_channel, use_defaults=True):
        if to_channel:
            return to_channel

        rule_channels = _distinct_rule_channels(matched_rules, platform)
        if rule_channels:
            return rule_channels[0]
        return ip.channels if use_defaults else None

    @staticmethod
    def _normalize_teams_channels(ip):
        """Normalize Teams channel format for API calls. Used by both finding and template senders."""
        teams_channels = normalize_channel(ip.to_channel)
        if isinstance(teams_channels, dict) and "channels" not in teams_channels:
            teams_channels = {
                "team_id": teams_channels.pop("team_id", None) or ip.team_id,
                "channels": [teams_channels],
            }
        return teams_channels

    # ----------------------------- Finding / template senders -----------------------------
    async def send_finding_notification(self, session, tenant_id, parameters, fingerprint, installed_platforms):
        finding = parameters.get("finding")

        # One row per platform that threads (Slack, Discord) — collecting only the
        # last one would break dedup for the other platform.
        new_sent_notifications = []
        platform_responses = []

        for ip in installed_platforms:
            if not ip.to_channel:
                continue

            handler = self._get_finding_sender(ip.platform)
            if not handler:
                LOG.warning("Unable to identify platform %s with installation id %s", ip.platform, ip.id)
                continue

            # One destination's error must not stop the others or hide what they got.
            try:
                await MessageService._release_connection(session)
                response_data, sent_notification = await handler(session, tenant_id, ip, finding, fingerprint)
            except Exception as exc:
                response_data, sent_notification = await MessageService._failed_send(session, ip, exc), None
            if sent_notification:
                new_sent_notifications.append(sent_notification)
            if response_data:
                platform_responses.append(_named(response_data, ip))

        return new_sent_notifications, platform_responses

    def _get_finding_sender(self, platform):
        return {
            PlatformTypes.SLACK.value: self._send_finding_to_slack,
            PlatformTypes.MS_TEAMS.value: self._send_finding_to_teams,
            PlatformTypes.MS_TEAMS_WEBHOOK.value: self._send_finding_to_teams_webhook,
            PlatformTypes.SLACK_WEBHOOK.value: self._send_finding_to_slack_webhook,
            PlatformTypes.GOOGLE_CHAT.value: self._send_finding_to_gchat,
            PlatformTypes.GOOGLE_CHAT_WEBHOOK.value: self._send_finding_to_gchat_webhook,
            PlatformTypes.DISCORD.value: self._send_finding_to_discord,
        }.get(platform)

    async def _send_finding_to_slack(self, session, tenant_id, ip, finding, fingerprint):
        if not delivery_channel_id(ip, ip.to_channel):
            return failure("slack", NOT_CONFIGURED, team_id=ip.team_id, **destination_fields(ip)), None

        # Look up the thread at the channel the message is actually posted to
        # (rule-routed channel or default), not the installation default.
        thread_id = None
        if getattr(ip, "thread_repeats", True):
            thread_id = await self.slack_sender.check_if_sent_already(
                session, fingerprint, ip.team_id, ip.to_channel, tenant_id
            )
            await MessageService._release_connection(session)
        message, output_blocks, attachments = get_slack_finding_message(self.slack_app, ip, finding)

        # Empty text/blocks must be OMITTED: with no blocks Slack renders a
        # non-empty text as a duplicate heading, and slack_sdk drops None
        # kwargs cleanly (the hybrid finding card is attachment-only).
        slack_response = await asyncio.to_thread(
            self.slack_sender.post_to_slack,
            tenant_id,
            ip,
            thread_id,
            text=message or None,
            blocks=output_blocks or None,
            attachments=attachments,
            display_as_bot=True,
        )

        if not (slack_response and slack_response.status_code == 200 and slack_response.data.get("ok")):
            return slack_failure(slack_response, team_id=ip.team_id, **destination_fields(ip)), None

        account_id = finding.get("cloud_account_id") if finding else None
        sent_notification = None

        if not thread_id and fingerprint:
            sent_notification = self.slack_sender.get_new_sent_notification(
                ip.team_id, tenant_id, slack_response, fingerprint, account_id
            )

        response_data = success_response(
            "slack",
            team_id=ip.team_id,
            channel_id=slack_response.data.get("channel"),
            message_ts=slack_response.data.get("ts"),
            thread_id=thread_id,
        )
        if sent_notification is not None:
            response_data[delivery_records.SEND_PATH_ROW] = True

        return response_data, sent_notification

    async def send_finding_resolved_reply(self, tenant_id, parameters):
        """Thread-only closure when a notified finding clears: green reply in
        the Slack thread(s) recorded in SentNotifications, at the channel the
        firing message actually went to. Dropped silently when the firing
        message was never sent; the resolved_notified stamp dedupes repeated
        resolve webhooks. Slack-only — other platforms keep no thread record
        usable here."""
        finding = parameters.get("finding") or {}
        fingerprint = finding.get("fingerprint")
        account_id = finding.get("cloud_account_id")
        if not (tenant_id and fingerprint):
            return [system_response("dropped", "Resolved finding lacks a fingerprint")]

        async with BaseDB.async_session(self.engine)() as session:
            # Only a Slack first post has a thread to reply in; skip the rest in the query.
            query = select(SentNotifications).filter(
                SentNotifications.tenant_id == tenant_id,
                SentNotifications.fingerprint == fingerprint,
                SentNotifications.created_at >= utc_now() - delivery_records.RESOLVED_WINDOW,
                delivery_records.slack_first_post(),
            )
            if account_id:
                query = query.filter_by(account_id=account_id)
            query = query.order_by(SentNotifications.created_at.desc())
            rows = (await session.execute(query)).scalars().all()
            rows = [row for row in rows if row.slack_thread_id and row.slack_team_id and row.slack_metadata]
            if not rows:
                return [system_response("dropped", "No delivered firing message for this finding")]

            installs = await self.get_installed_platforms(
                session, tenant_id=tenant_id, platform=PlatformTypes.SLACK.value
            )
            installs_by_team = {ip.team_id: ip for ip in installs}
            await MessageService._release_connection(session)

            responses = []
            stamped = False
            replied_channels = set()
            for row in rows:
                try:
                    slack_metadata = json.loads(row.slack_metadata)
                except json.JSONDecodeError:
                    continue
                if not isinstance(slack_metadata, dict):
                    continue
                channel_id = slack_metadata.get("channel")
                ip = installs_by_team.get(row.slack_team_id)
                # With thread_repeats off a channel holds one top-level message per
                # repeat; only the newest (rows are newest first) gets the reply.
                channel_key = (row.slack_team_id, channel_id)
                if channel_key in replied_channels:
                    continue
                replied_channels.add(channel_key)
                if slack_metadata.get("resolved_notified") or not (channel_id and ip):
                    continue

                # Isolate per-thread failures (revoked token, deleted channel,
                # rate limit) so one bad thread doesn't abort the fan-out.
                _, _, attachments = get_slack_resolved_finding_reply(finding)
                try:
                    slack_response = await asyncio.to_thread(
                        self.slack_app.client.reply_in_thread,
                        token=ip.token,
                        channel_id=channel_id,
                        thread_ts=row.slack_thread_id,
                        attachments=attachments,
                        display_as_bot=True,
                    )
                except Exception as exc:
                    LOG.warning("Failed to post resolved reply to thread %s: %s", row.slack_thread_id, exc)
                    slack_response = getattr(exc, "response", None)
                    responses.append(
                        slack_failure(
                            slack_response,
                            team_id=row.slack_team_id,
                            thread_id=row.slack_thread_id,
                            routed_by=row.routed_by,
                            destination_name=row.destination_name,
                            **destination_fields(ip, channel_id),
                        )
                    )
                    continue

                if not (slack_response and slack_response.status_code == 200 and slack_response.data.get("ok")):
                    responses.append(
                        slack_failure(
                            slack_response,
                            team_id=row.slack_team_id,
                            thread_id=row.slack_thread_id,
                            routed_by=row.routed_by,
                            destination_name=row.destination_name,
                            **destination_fields(ip, channel_id),
                        )
                    )
                    continue

                row.slack_metadata = json.dumps({**slack_metadata, "resolved_notified": True})
                session.add(row)
                stamped = True
                responses.append(
                    success_response(
                        "slack",
                        team_id=row.slack_team_id,
                        channel_id=channel_id,
                        message_ts=slack_response.data.get("ts"),
                        thread_id=row.slack_thread_id,
                        routed_by=row.routed_by,
                        destination_name=row.destination_name,
                    )
                )

            if stamped:
                await MessageService._save_after_send(session)

        return responses or [system_response("dropped", "Resolved reply already delivered")]

    async def _post_teams_card_as_bot(self, session, tenant_id, team_id, channel_id, card, root_message_id=None):
        """Post a card through the bot to a channel of an installed team, or as a
        reply under root_message_id. Returns the Teams message id."""
        team = await load_team_async(session, tenant_id, team_id)
        if team is None:
            raise AppNotInTeamError()
        await MessageService._release_connection(session)
        sender = get_sender()
        await asyncio.to_thread(sender.check_channel, team, channel_id)
        conversation_id = thread_conversation_id(channel_id, root_message_id) if root_message_id else channel_id
        return await asyncio.to_thread(sender.send, team.service_url, conversation_id, card_activity(card))

    async def _send_teams_template_as_bot(self, session, ip, card):
        """Post to the mapping's first channel."""
        teams_channels = self._normalize_teams_channels(ip)
        channels_list = teams_channels.get("channels", []) if isinstance(teams_channels, dict) else []
        channel_id = channels_list[0].get("id") if channels_list else None
        team_id = teams_channels.get("team_id") if isinstance(teams_channels, dict) else None
        if not (team_id and channel_id):
            return failure("ms_teams", NOT_CONFIGURED, **destination_fields(ip))
        try:
            message_id = await self._post_teams_card_as_bot(session, ip.tenant_id, team_id, channel_id, card)
        except TeamsBotError as e:
            LOG.warning("Teams bot send to team %s failed: %s", team_id, e)
            return teams_failure(e, team_id=team_id, **destination_fields(ip))
        return success_response("ms_teams", team_id=team_id, channel_id=channel_id, message_ts=message_id)

    async def _send_finding_to_teams(self, session, tenant_id, ip, finding, fingerprint):
        # A failure is returned too, so its reason reaches the delivery status.
        card = get_ms_teams_finding_message_template(finding, ip.tenant_id)
        response = await self._send_teams_template_as_bot(session, ip, card)
        if response.get("status") != "success":
            return response, None
        # Stored so a click can update it and a reply in its thread can read it.
        row = card_actions.card_row(
            ip.tenant_id,
            finding.get("cloud_account_id"),
            fingerprint,
            response.get("channel_id"),
            response.get("message_ts"),
            card,
            "finding",
        )
        if row is not None:
            response[delivery_records.SEND_PATH_ROW] = True
        return response, row

    async def _send_finding_to_teams_webhook(self, session, tenant_id, ip, finding, _):
        """POST a finding card to ip.webhook_url. Returns (response, None) — webhooks
        don't thread, so no sent_notification row."""
        if not getattr(ip, "webhook_url", None):
            return failure("ms_teams_webhook", NOT_CONFIGURED, **destination_fields(ip)), None

        response = await asyncio.to_thread(
            MsTeamsClient.post_to_ms_teams_webhook,
            ip.webhook_url,
            get_ms_teams_finding_message_template(finding),
            tenant_id,
        )
        if not (response is not None and 200 <= response.status_code < 300):
            return webhook_failure("ms_teams_webhook", response, **destination_fields(ip)), None

        return success_response("ms_teams_webhook", channel_id=str(ip.id)), None

    async def _send_finding_to_slack_webhook(self, session, tenant_id, ip, finding, _):
        """POST a finding card to ip.webhook_url. Reuses the slack finding
        template, minus anything needing the app's interactivity endpoint (see
        strip_interactive_slack_elements) - webhooks don't thread, so no
        sent_notification row."""
        if not getattr(ip, "webhook_url", None):
            return failure("slack_webhook", NOT_CONFIGURED, **destination_fields(ip)), None

        message, output_blocks, attachments = get_slack_finding_message(self.slack_app, ip, finding)
        payload = strip_interactive_slack_elements(
            {"text": message or None, "blocks": output_blocks or None, "attachments": attachments or None}
        )
        payload = {key: value for key, value in payload.items() if value}

        response = await asyncio.to_thread(
            SlackClient.post_to_slack_webhook,
            ip.webhook_url,
            payload,
            tenant_id,
        )
        if not (response is not None and 200 <= response.status_code < 300):
            return webhook_failure("slack_webhook", response, **destination_fields(ip)), None

        return success_response("slack_webhook", channel_id=str(ip.id)), None

    @staticmethod
    async def _build_google_chat_installation(session, tenant_id):
        """A single transient Google Chat install for the tenant (service-account
        model), or None when the SA isn't configured or no space is bound. Carries no
        channel — the default space is applied per send in _apply_gchat_default_fallback."""
        if not tenant_id or not GoogleChatAppClient.is_enabled():
            return None
        result = await session.execute(
            select(Integration.id)
            .where(
                Integration.tenant_id == tenant_id,
                Integration.type == "google_chat_space",
                Integration.status != "disabled",
            )
            .limit(1)
        )
        if result.first() is None:
            return None
        ip = MessagingPlatform()
        ip.platform = "google_chat"
        ip.tenant_id = tenant_id
        ip.channels = None
        return ip

    @staticmethod
    async def _resolve_default_gchat_space(session, tenant_id):
        """Tenant's default Google Chat space (single binding = implicit default; else
        the one flagged is_default='true'). Returns the space id or None."""
        result = await session.execute(
            select(Integration).where(
                Integration.tenant_id == tenant_id,
                Integration.type == "google_chat_space",
                Integration.status != "disabled",
            )
        )
        bindings = result.scalars().all()
        if not bindings:
            return None
        if len(bindings) == 1:
            return bindings[0].name
        by_id = {binding.id: binding.name for binding in bindings}
        # Deterministic pick if the single-default invariant is ever violated
        # (e.g. a partial set-default write left two rows flagged).
        cfg = await session.execute(
            select(IntegrationConfigValue)
            .where(
                IntegrationConfigValue.integration_id.in_(list(by_id.keys())),
                IntegrationConfigValue.name == "is_default",
                IntegrationConfigValue.value == "true",
            )
            .order_by(IntegrationConfigValue.integration_id)
        )
        row = cfg.scalars().first()
        return by_id.get(row.integration_id) if row else None

    async def _apply_gchat_default_fallback(self, session, tenant_id, installed_platforms, payload, resolved=None):
        """Route to the tenant's default Google Chat space when a notification names no
        destination: no matched rule and no channel in the request payload. Skips when
        the payload explicitly scopes channels (a targeted send that excludes gchat).
        resolved, when given, holds the space across calls, so it is looked up once."""
        if (payload or {}).get("channels"):
            return
        pending = [ip for ip in installed_platforms if ip.platform == "google_chat" and not ip.to_channel]
        if not pending:
            return
        if resolved is not None and "space" in resolved:
            default_space = resolved["space"]
        else:
            default_space = await self._resolve_default_gchat_space(session, tenant_id)
            if resolved is not None:
                resolved["space"] = default_space
        if not default_space:
            return
        for ip in pending:
            ip.to_channel = {"id": default_space}

    async def _send_finding_to_gchat(self, session, tenant_id, ip, finding, _):
        if not GoogleChatAppClient.is_enabled():
            return failure("google_chat", NOT_CONFIGURED, **destination_fields(ip)), None

        result = await asyncio.to_thread(
            GoogleChatAppClient.post_message,
            ip.to_channel,
            get_markdown_message_template(finding),
            tenant_id,
        )

        if result.get("success"):
            return (
                success_response(
                    "google_chat",
                    channel_id=result.get("channel_id"),
                    message_ts=result.get("message_ts"),
                ),
                None,
            )

        return google_chat_failure(result, **destination_fields(ip)), None

    async def _send_finding_to_gchat_webhook(self, session, tenant_id, ip, finding, _):
        """POST a finding card to ip.webhook_url. Reuses the plain-text/markdown
        finding template (no interactive elements exist in it) - webhooks don't
        thread, so no sent_notification row."""
        if not getattr(ip, "webhook_url", None):
            return failure("google_chat_webhook", NOT_CONFIGURED, **destination_fields(ip)), None

        response = await asyncio.to_thread(
            GoogleChatClient.post_to_google_chat_webhook,
            ip.webhook_url,
            get_markdown_message_template(finding),
            tenant_id,
        )
        if not (response is not None and 200 <= response.status_code < 300):
            return webhook_failure("google_chat_webhook", response, **destination_fields(ip)), None

        return success_response("google_chat_webhook", channel_id=str(ip.id)), None

    async def _send_finding_to_discord(self, session, tenant_id, ip, finding, fingerprint):
        token = await self.discord_sender.acquire_discord_access_token(session, ip)
        if not token:
            return failure("discord", AUTH_FAILED, **destination_fields(ip)), None

        from notifications_server.clients.discord_client import DiscordClient
        from notifications_server.message_templates.discord.finding import get_discord_finding_message

        discord_payload = get_discord_finding_message(finding)

        # ip.to_channel is a {name, id} dict set by get_channels_from_request_or_defaults;
        # normalize it to extract the bare channel ID string.
        channel = normalize_channel(ip.to_channel)
        channel_id = channel.get("id") if isinstance(channel, dict) else channel

        if not channel_id:
            LOG.error("No channel provided for Discord message")
            return failure("discord", NOT_CONFIGURED, **destination_fields(ip)), None

        # Repeat findings reply to the original message (Slack-thread parity)
        # instead of posting a fresh top-level message each time.
        thread_id = None
        if getattr(ip, "thread_repeats", True):
            thread_id = await self.discord_sender.check_if_sent_already(session, fingerprint, tenant_id, channel_id)
            await MessageService._release_connection(session)
        if thread_id:
            result = await asyncio.to_thread(
                DiscordClient.reply_in_thread,
                token=token,
                channel_id=channel_id,
                thread_ts=thread_id,
                **discord_payload,
            )
        else:
            result = await asyncio.to_thread(
                DiscordClient.chat_post, token=token, channel_id=channel_id, **discord_payload
            )

        if result and result.get("ok"):
            sent_notification = None
            if not thread_id and fingerprint:
                sent_notification = self.discord_sender.get_new_sent_notification(
                    tenant_id,
                    channel_id,
                    result.get("ts"),
                    fingerprint,
                    finding.get("cloud_account_id") if finding else None,
                )
            response_data = success_response(
                "discord", channel_id=channel_id, message_ts=result.get("ts"), thread_id=thread_id
            )
            if sent_notification is not None:
                response_data[delivery_records.SEND_PATH_ROW] = True
            return (
                response_data,
                sent_notification,
            )

        return discord_failure(result or {}, **destination_fields(ip)), None

    async def send_template_notification(self, session, tenant, kwargs, notification_type, installed_platforms):
        platform_responses = []

        try:
            common_params_func = template_mapping[notification_type]["common_params"]
            raw_params = kwargs.get("parameters", {})
            try:
                param_value = common_params_func(**raw_params)
            except ValidationError as e:
                # The payload itself is wrong, so sending it again cannot help. The
                # rejected values stay out of the log: they carry customer content.
                problems = [(".".join(map(str, err["loc"])), err["type"]) for err in e.errors()]
                LOG.warning("Invalid %s payload, not sending: %s", notification_type, problems)
                return [failure("system", INVALID_REQUEST)]

            if param_value is None:
                LOG.info("Skipping %s notification — no actionable items after filtering", notification_type)
                return platform_responses

            for ip in installed_platforms:
                if not ip.to_channel:
                    continue

                # Webhooks reuse the app-install templates (only the transport, and for
                # Slack the interactivity, differ).
                if ip.platform == PlatformTypes.MS_TEAMS_WEBHOOK.value:
                    template_key = PlatformTypes.MS_TEAMS.value
                elif ip.platform == PlatformTypes.SLACK_WEBHOOK.value:
                    template_key = PlatformTypes.SLACK.value
                elif ip.platform == PlatformTypes.GOOGLE_CHAT_WEBHOOK.value:
                    template_key = PlatformTypes.GOOGLE_CHAT.value
                else:
                    template_key = ip.platform
                template_func = template_mapping[notification_type].get(template_key)
                if not template_func:
                    LOG.warning(
                        "No template found for platform %s with installation id %s for type %s",
                        ip.platform,
                        ip.id,
                        notification_type,
                    )
                    continue

                # One destination's error must not stop the others or hide what they got.
                try:
                    await MessageService._release_connection(session)
                    response = await self.send_template_messages_to_platforms(
                        ip, template_func, param_value, session, tenant
                    )
                except Exception as exc:
                    response = await MessageService._failed_send(session, ip, exc)
                if response:
                    platform_responses.append(_named(response, ip))

        except Exception as exc:
            LOG.exception(f"Failed to send message: {exc}")
            return platform_responses + [failure("system", INTERNAL_ERROR)]

        return platform_responses

    async def send_template_messages_to_platforms(self, ip, template_func, param_value, session, tenant):
        match ip.platform:
            case PlatformTypes.SLACK.value:
                return await self.send_slack_template_notification(ip, template_func, param_value, tenant, session)
            case PlatformTypes.MS_TEAMS.value:
                return await self.send_teams_template_notification(ip, template_func, param_value, session, tenant)
            case PlatformTypes.MS_TEAMS_WEBHOOK.value:
                return await self.send_teams_webhook_template_notification(ip, template_func, param_value, tenant)
            case PlatformTypes.SLACK_WEBHOOK.value:
                return await self.send_slack_webhook_template_notification(ip, template_func, param_value, tenant)
            case PlatformTypes.GOOGLE_CHAT.value:
                return await self.send_google_chat_template_notification(
                    ip, template_func, param_value, session, tenant
                )
            case PlatformTypes.GOOGLE_CHAT_WEBHOOK.value:
                return await self.send_google_chat_webhook_template_notification(ip, template_func, param_value, tenant)
            case PlatformTypes.DISCORD.value:
                return await self.send_discord_template_notification(ip, template_func, param_value, session, tenant)
            case _:
                LOG.warning("Unable to identify platform %s with installation id %s", ip.platform, ip.id)
                return None

    async def send_slack_template_notification(self, ip, template_func, param_value, tenant, session=None):
        if not delivery_channel_id(ip, ip.to_channel):
            return failure("slack", NOT_CONFIGURED, team_id=ip.team_id, **destination_fields(ip))
        response = await asyncio.to_thread(
            self.slack_sender.post_to_slack_with_blocks_fallback, tenant, ip, **template_func(param_value)
        )
        if response and response.status_code == 200 and not response.data.get("error"):
            channel_id = response.data.get("channel")
            message_ts = response.data.get("ts")
            await self.attach_weekly_digest_pdf(session, ip, param_value, channel_id, message_ts)
            return success_response("slack", team_id=ip.team_id, channel_id=channel_id, message_ts=message_ts)
        return slack_failure(response, team_id=ip.team_id, **destination_fields(ip))

    async def attach_weekly_digest_pdf(self, session, ip, param_value, channel_id, message_ts):
        """Attach the full review as a PDF, in a thread under the summary.

        Threaded rather than posted to the channel so the weekly message stays
        one item in the channel and the report hangs off it.

        Entirely best-effort: the summary and its link have already been
        delivered by the time this runs, and a review nobody can generate a PDF
        for is still a review. Every failure path logs and returns.
        """
        # Only the weekly digest carries a period_start; every other
        # template falls straight through.
        period_start = getattr(param_value, "period_start", None)
        tenant_id = getattr(param_value, "organization_id", None)
        if not (session and period_start and tenant_id and channel_id and message_ts):
            LOG.info(
                "weekly digest: skipping PDF (session=%s period_start=%s tenant=%s channel=%s ts=%s)",
                bool(session),
                period_start,
                tenant_id,
                channel_id,
                message_ts,
            )
            return

        try:
            digest = await weekly_digest_report.fetch_digest(session, tenant_id, period_start)
            await MessageService._release_connection(session)
            if not digest:
                LOG.info("weekly digest: no stored digest for %s/%s, skipping the PDF", tenant_id, period_start)
                return

            context = weekly_digest_report.build_context(
                digest,
                verdict=digest_verdict(param_value),
                period_label=getattr(param_value, "period_label", "") or period_start,
                accounts=getattr(param_value, "accounts_named", 0),
            )
            pdf = await asyncio.to_thread(weekly_digest_report.build_pdf, context)
            if not pdf:
                # The Slack footer promises an attachment and carries no link,
                # so a failed render would otherwise leave the review with no
                # route at all. Fall back to posting the link in the thread.
                await asyncio.to_thread(
                    self.slack_sender.post_to_slack,
                    tenant_id,
                    ip,
                    message_ts,
                    text=f"Full review: {digest_link(param_value)}",
                )
                return

            filename = weekly_digest_report.report_filename(period_start)
            # The PDF goes up as bytes rather than via a temp file: SlackClient's
            # `fname` is forwarded straight to files_upload_v2's `file`, which
            # takes a path or the content itself. The parameter keeps its name
            # because the wrapper's other caller passes a path.
            await asyncio.to_thread(
                self.slack_app.client.file_upload,
                token=ip.token,
                title=f"Weekly digest · {context['period_label']}",
                fname=pdf,
                filename=filename,
                channel=channel_id,
                thread_ts=message_ts,
                initial_comment="Full review attached.",
            )
            LOG.info("weekly digest: attached %s (%d bytes) to %s", filename, len(pdf), channel_id)
        except Exception:
            LOG.exception("weekly digest: attaching the PDF failed; the summary was delivered")

    async def send_teams_template_notification(self, ip, template_func, param_value, session, tenant):
        card = card_actions.with_approval_buttons(template_func(param_value), param_value, ip.tenant_id)
        # Only the bot can receive a click, so Mark expected is added here and not
        # in the template the webhook send shares.
        card = card_actions.with_mark_expected(card, param_value, ip.tenant_id)
        response = await self._send_teams_template_as_bot(session, ip, card)
        # A card with buttons is stored, so a click can update it. It's committed
        # by the caller with the rest of the notification (trigger_notification).
        if session is not None and response.get("status") == "success" and card_actions.has_actions(card):
            row = card_actions.card_row(
                ip.tenant_id,
                _approval_account_id(param_value),
                None,
                response.get("channel_id"),
                response.get("message_ts"),
                card,
                "approval",
            )
            if row is not None:
                session.add(row)
                # Kept by reference: a later post in the send autoflushes this row out of session.new.
                session.info.setdefault(STORED_TEAMS_CARDS, []).append(row)
                response[delivery_records.SEND_PATH_ROW] = True
        return response

    async def send_teams_webhook_template_notification(self, ip, template_func, param_value, tenant):
        """Template send via webhook: same ms_teams card, POSTed to ip.webhook_url."""
        if not getattr(ip, "webhook_url", None):
            return failure("ms_teams_webhook", NOT_CONFIGURED, **destination_fields(ip))

        response = await asyncio.to_thread(
            MsTeamsClient.post_to_ms_teams_webhook, ip.webhook_url, template_func(param_value), tenant
        )

        if response is not None and 200 <= response.status_code < 300:
            return success_response("ms_teams_webhook", channel_id=str(ip.id))

        return webhook_failure("ms_teams_webhook", response, **destination_fields(ip))

    async def send_slack_webhook_template_notification(self, ip, template_func, param_value, tenant):
        """Template send via webhook: same slack template, minus interactive
        elements the webhook has no app behind to service, POSTed to
        ip.webhook_url."""
        if not getattr(ip, "webhook_url", None):
            return failure("slack_webhook", NOT_CONFIGURED, **destination_fields(ip))

        payload = strip_interactive_slack_elements(template_func(param_value))

        response = await asyncio.to_thread(SlackClient.post_to_slack_webhook, ip.webhook_url, payload, tenant)

        if response is not None and 200 <= response.status_code < 300:
            return success_response("slack_webhook", channel_id=str(ip.id))

        return webhook_failure("slack_webhook", response, **destination_fields(ip))

    async def send_google_chat_template_notification(self, ip, template_func, param_value, session, tenant_id):
        if not GoogleChatAppClient.is_enabled():
            return failure("google_chat", NOT_CONFIGURED, **destination_fields(ip))

        result = await asyncio.to_thread(
            GoogleChatAppClient.post_message,
            normalize_channel(ip.to_channel),
            template_func(param_value),
            tenant_id,
        )

        if result.get("success"):
            return success_response(
                "google_chat",
                channel_id=result.get("channel_id"),
                message_ts=result.get("message_ts"),
            )

        return google_chat_failure(result, **destination_fields(ip))

    async def send_google_chat_webhook_template_notification(self, ip, template_func, param_value, tenant):
        """Template send via webhook: same google_chat template, POSTed to
        ip.webhook_url."""
        if not getattr(ip, "webhook_url", None):
            return failure("google_chat_webhook", NOT_CONFIGURED, **destination_fields(ip))

        response = await asyncio.to_thread(
            GoogleChatClient.post_to_google_chat_webhook, ip.webhook_url, template_func(param_value), tenant
        )

        if response is not None and 200 <= response.status_code < 300:
            return success_response("google_chat_webhook", channel_id=str(ip.id))

        return webhook_failure("google_chat_webhook", response, **destination_fields(ip))

    async def send_discord_template_notification(self, ip, template_func, param_value, session, tenant):
        token = await self.discord_sender.acquire_discord_access_token(session, ip)
        if not token:
            return failure("discord", AUTH_FAILED, **destination_fields(ip))

        from notifications_server.clients.discord_client import DiscordClient

        # ip.to_channel may be a {name, id} dict; normalize to the bare channel id.
        channel = normalize_channel(ip.to_channel)
        channel_id = channel.get("id") if isinstance(channel, dict) else channel
        if not channel_id:
            return failure("discord", NOT_CONFIGURED, **destination_fields(ip))

        result = await asyncio.to_thread(
            DiscordClient.chat_post, token=token, channel_id=channel_id, **template_func(param_value)
        )

        if result and result.get("ok"):
            return success_response("discord", channel_id=channel_id, message_ts=result.get("ts"))

        return discord_failure(result or {}, **destination_fields(ip))

    # ----------------------------- Threaded Reply Methods (always generic) -----------------------------
    async def send_threaded_reply(self, tenant_id, thread, parameters, dispatch=None):
        """Send a generic threaded reply using templates. Bypasses notification rules."""
        from notifications_server.message_templates.slack.generic import (
            get_generic_message_params,
            get_slack_generic_message_template,
        )
        from notifications_server.message_templates.ms_teams.generic import get_ms_teams_generic_message_template
        from notifications_server.message_templates.google_chat.generic import get_google_chat_generic_message_template

        message_text = parameters.get("message")
        message_ts, channel_id, platform, team_id = self._extract_thread_params(thread)

        # Check required fields (team_id is only required for MS Teams)
        missing = [
            k
            for k, v in {
                "message_text": message_text,
                "message_ts": message_ts,
                "channel_id": channel_id,
                "platform": platform,
            }.items()
            if not v
        ]

        if missing:
            LOG.warning("Threaded reply is missing %s", ", ".join(missing))
            return [failure(platform or "unknown", INVALID_REQUEST)]

        # MS Teams requires team_id
        if platform == PlatformTypes.MS_TEAMS.value and not team_id:
            LOG.warning("Teams threaded reply has no team_id")
            return [failure(platform, INVALID_REQUEST)]

        # Fail fast on an empty tenant_id: get_installed_platforms drops None filters,
        # so a missing tenant would run an unscoped cross-tenant query.
        if not tenant_id:
            return [failure(platform, INVALID_REQUEST)]

        try:
            async with BaseDB.async_session(self.engine)() as session:
                installs = await self.get_installed_platforms(session, tenant_id=tenant_id, platform=platform)
                ip = next((p for p in installs if p.platform == platform), None)
                if not ip:
                    return [not_sent_response(platform, NO_DESTINATION)]

                # Forward the whole parameter set, as the top-level path does. The
                # generic template decides an approval purely from approval_token and
                # renders the buttons (and the message metadata carrying the decision)
                # from it — narrowing to `message` left threaded approvals unanswerable.
                generic_params = get_generic_message_params(**parameters)

                template_factories = {
                    PlatformTypes.SLACK.value: get_slack_generic_message_template,
                    PlatformTypes.MS_TEAMS.value: get_ms_teams_generic_message_template,
                    PlatformTypes.GOOGLE_CHAT.value: get_google_chat_generic_message_template,
                }

                if platform not in template_factories:
                    return [failure(platform, INVALID_REQUEST)]

                template = template_factories[platform](generic_params)
                if platform == PlatformTypes.MS_TEAMS.value:
                    template = card_actions.with_approval_buttons(template, generic_params, ip.tenant_id)

                handlers = {
                    PlatformTypes.SLACK.value: lambda: self._send_slack_threaded_reply(
                        ip, channel_id, message_ts, template
                    ),
                    PlatformTypes.MS_TEAMS.value: lambda: self._send_teams_threaded_reply(
                        session, ip, team_id, channel_id, message_ts, template, dispatch=dispatch
                    ),
                    PlatformTypes.GOOGLE_CHAT.value: lambda: self._send_gchat_threaded_reply(
                        session, ip, channel_id, message_ts, template
                    ),
                }

                await MessageService._release_connection(session)
                return await handlers[platform]()

        except Exception as exc:
            LOG.exception("Failed to send threaded reply: %s", exc)
            return [failure(platform or "unknown", INTERNAL_ERROR, channel_id=channel_id)]

    @staticmethod
    def _extract_thread_params(thread):
        """Extract thread parameters from dict or object."""
        if isinstance(thread, dict):
            return thread.get("message_ts"), thread.get("channel_id"), thread.get("platform"), thread.get("team_id")
        return (
            getattr(thread, "message_ts", None),
            getattr(thread, "channel_id", None),
            getattr(thread, "platform", None),
            getattr(thread, "team_id", None),
        )

    async def _send_slack_threaded_reply(self, ip, channel_id, thread_ts, template):
        """Send Slack threaded reply using generic template."""
        ip.to_channel = [{"id": channel_id}]

        # Template contains 'text', 'blocks', and 'unfurl_links'
        response = await asyncio.to_thread(
            self.slack_sender.post_to_slack, tenant=ip.tenant_id, installation=ip, thread_id=thread_ts, **template
        )

        if response and getattr(response, "status_code", None) == 200 and response.data and response.data.get("ok"):
            return [
                success_response(
                    "slack",
                    team_id=ip.team_id,
                    channel_id=channel_id,
                    message_ts=response.data.get("ts"),
                    thread_ts=thread_ts,
                )
            ]

        return [slack_failure(response, team_id=ip.team_id, thread_ts=thread_ts, **destination_fields(ip))]

    async def _send_teams_threaded_reply(
        self, session, ip, team_id, channel_id, parent_message_id, template, dispatch=None
    ):
        """Send MS Teams threaded reply using generic template (adaptive card)."""
        try:
            message_id = await self._post_teams_card_as_bot(
                session, ip.tenant_id, team_id, channel_id, template, root_message_id=parent_message_id
            )
        except TeamsBotError as e:
            LOG.warning("Teams bot thread reply in team %s failed: %s", team_id, e)
            return [
                teams_failure(
                    e, team_id=team_id, parent_message_id=parent_message_id, **destination_fields(ip, channel_id)
                )
            ]
        response = success_response(
            "ms_teams",
            team_id=team_id,
            channel_id=channel_id,
            message_ts=message_id,
            parent_message_id=parent_message_id,
        )
        if card_actions.has_actions(template):
            row = card_actions.card_row(ip.tenant_id, None, None, channel_id, message_id, template, "approval")
            if row is not None:
                response[delivery_records.SEND_PATH_ROW] = True
                delivery_records.fill(row, dispatch, team_id=team_id, thread_id=parent_message_id)
                # The card is already posted: a failed save only means clicks on it
                # reply in the thread, so it doesn't fail the send.
                try:
                    session.add(row)
                    await session.commit()
                except Exception as e:
                    await session.rollback()
                    LOG.warning("Storing Teams approval card %s failed: %s", message_id, e)
        return [response]

    @staticmethod
    def _convert_gchat_message_to_thread_name(message_name, space_id):
        """
        Convert a Google Chat message name to thread name.

        Message name format: spaces/{space}/messages/{thread_id}.{message_id}
        Thread name format: spaces/{space}/threads/{thread_id}

        If already a thread name, returns as-is.
        Returns None if a valid thread name cannot be constructed.
        """
        if not message_name:
            return None

        # Already a thread name
        if "/threads/" in message_name:
            return message_name

        # Convert message name to thread name
        if "/messages/" in message_name:
            # Extract: spaces/{space}/messages/{msg_id} -> spaces/{space}, {msg_id}
            parts = message_name.split("/messages/")
            space_part = parts[0]  # spaces/{space}
            msg_id = parts[1] if len(parts) > 1 else ""

            # Thread ID is the first part before the dot (e.g., "abc.xyz" -> "abc")
            thread_id = msg_id.split(".")[0] if msg_id else ""

            if thread_id and space_part:
                return f"{space_part}/threads/{thread_id}"

            # Malformed message name (e.g., ends with /messages/ or missing space part)
            return None

        # Fallback: assume it's just the thread ID, requires space_id to construct full path
        if space_id:
            return f"{space_id}/threads/{message_name}"

        # Cannot construct valid thread name without space_id
        return None

    async def _send_gchat_threaded_reply(self, session, ip, space_id, message_ts, template):
        """Send Google Chat threaded reply using generic template (plain text)."""
        if not GoogleChatAppClient.is_enabled():
            return [failure("google_chat", NOT_CONFIGURED, **destination_fields(ip, space_id))]

        # Convert message name to thread name for replying
        thread_name = self._convert_gchat_message_to_thread_name(message_ts, space_id)

        # Template is plain text string
        result = await asyncio.to_thread(
            GoogleChatAppClient.post_message,
            space_id,
            template,
            ip.tenant_id,
            thread_name,
        )

        if result and result.get("success"):
            return [
                success_response(
                    "google_chat",
                    channel_id=space_id,
                    message_ts=result.get("message_ts"),
                    thread_name=thread_name,
                )
            ]

        return [google_chat_failure(result or {}, **destination_fields(ip, space_id))]
