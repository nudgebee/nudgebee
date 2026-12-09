import re
from typing import Callable, List, Dict, Any, Optional, Tuple, TypeVar
from datetime import datetime, timedelta, timezone
from pydantic import BaseModel

from notifications_server.configs.settings import settings, URLRoutes
from notifications_server.message_templates.base import is_resolved
from notifications_server.services.spend_anomaly_actions import item_callback_id, mark_expected_button
from notifications_server.message_templates.slack.recommendation_nudge_digest import (
    STRIPE_HIGH,
    STRIPE_SAVINGS,
    accounts_scope,
    header_block,
    legacy_attachment,
    link_button,
    neutral_footer_attachment,
)

MAX_ANOMALY_ITEMS = 5
# The Resolved section's own cap, shared by every platform's template. With the
# two clips below a full section stays near 1,400 characters, which is what the
# single-text platforms hold back for it before truncating the firing part.
MAX_RESOLVED_ITEMS = 5
RESOLVED_TITLE_MAX = 120
RESOLVED_WHERE_MAX = 100

# Matches event.source, which every anomaly producer stamps "anomaly"
# regardless of aggregation_key (api-server/services/anomoly).
ANOMALY_SOURCE = "anomaly"

# Footer link window: sized off grouped_flush_delay_seconds (every item in a
# batch was enqueued at most that long before flush) rather than a guess, with
# a floor/buffer for low-delay dev configs and clock skew.
FOOTER_WINDOW_FLOOR = timedelta(hours=1)
FOOTER_WINDOW_BUFFER = timedelta(minutes=15)


class AnomalyAlertParams(BaseModel):
    id: str
    title: str
    source: str
    priority: str
    status: str
    subject_name: str
    subject_namespace: str
    starts_at: str
    finding_id: str
    cluster: str
    cloud_account_id: str
    updated_at: Optional[str] = None
    # Set once the anomaly clears; the Resolved section's "resolved <time>".
    ends_at: Optional[str] = None
    # The Events page filters on created_at, so the "View All" window needs it
    # for a resolved anomaly first seen long before its last starts_at.
    created_at: Optional[str] = None
    subject_type: Optional[str] = None
    subject_owner: Optional[str] = None
    # Spend anomalies carry a baseline-vs-observed sentence here (e.g. "Daily
    # spend of $208 ... exceeds baseline average of $14"); metric anomalies set
    # it equal to the title and are filtered out at render.
    description: Optional[str] = None
    # Stat labels stamped by the producer (api-server services/anomoly).
    # Evidences never reach a notification — the post-process consumer nils them
    # before publishing — so the numbers an alert shows travel on labels.
    labels: Optional[Dict[str, Any]] = None
    # The digest's tenant, set by the sender: Mark expected's button carries it.
    tenant_id: Optional[str] = None
    # Set by the router on an anomaly that had cleared and fired again
    # (`finding_returned`); its line carries the "returned" label.
    returned: Optional[bool] = None


# Amounts in the account's billing currency, percentages, and Nx multipliers in
# the producer sentence get mrkdwn bold so the observed-vs-baseline numbers pop
# (matches the mocks). The detector writes "$12.00" or "₹12.00"; an unmapped
# currency ("EUR 12.00") stays plain rather than risk bolding "DEV 01".
_STAT_PATTERN = re.compile(r"[$₹€£¥][\d,]+(?:\.\d+)?|\b\d+(?:\.\d+)?(?:%|x|×)")


def anomaly_value_line(alert: AnomalyAlertParams, bold: str = "*") -> str:
    """The evidence line under the title. Only spend anomalies carry a
    baseline-vs-observed description distinct from the title; the trailing
    z-score is producer jargon, dropped for the channel. `bold` is the
    platform's marker."""
    desc = (alert.description or "").strip()
    if not desc or desc == (alert.title or "").strip():
        return ""
    value_line = desc.split(" (z-score:")[0].strip()
    return _STAT_PATTERN.sub(lambda m: f"{bold}{m.group(0)}{bold}", value_line)


LABEL_CURRENT = "anomaly_current"
LABEL_BASELINE = "anomaly_baseline"
LABEL_ZSCORE = "anomaly_zscore"
LABEL_CHANGE = "anomaly_change"
# A spend anomaly's first-day facts (api-server anomoly/stat_labels.go).
LABEL_ANOMALY_ID = "anomaly_id"
LABEL_TOP = "anomaly_top"
LABEL_TOP_SHARE = "anomaly_top_share"
LABEL_TOP_FIRST_SEEN = "anomaly_top_first_seen"
LABEL_TOP_NEW = "anomaly_top_new"
LABEL_BILLING_GAP = "anomaly_billing_gap"
LABEL_OUR_CHANGE = "anomaly_our_change"
LABEL_OUR_CHANGE_DATE = "anomaly_our_change_date"
LABEL_CLUSTER_CHANGE = "anomaly_cluster_change"
LABEL_CLUSTER_CHANGE_DATE = "anomaly_cluster_change_date"

_MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"]


def _label(alert: AnomalyAlertParams, key: str) -> str:
    labels = alert.labels if isinstance(alert.labels, dict) else {}
    value = labels.get(key)
    return str(value).strip() if value not in (None, "") else ""


def anomaly_stats_line(alert: AnomalyAlertParams, bold: str = "*") -> str:
    """The numbers under the title, read from the producer's stat labels.
    Spend anomalies lead with z-score and the change (their observed-vs-baseline
    already rides the description); metric anomalies — whose description equals
    the title, so they have no value line at all — get current vs baseline."""
    zscore = _label(alert, LABEL_ZSCORE)
    change = _label(alert, LABEL_CHANGE)
    if zscore or change:
        parts = []
        if zscore:
            parts.append(f"Z-score {bold}{zscore}{bold}")
        if change:
            parts.append(f"{bold}{change}{bold}")
        baseline = _label(alert, LABEL_BASELINE)
        if baseline:
            parts.append(f"expected {bold}{baseline}{bold}")
        return " · ".join(parts)

    current = _label(alert, LABEL_CURRENT)
    if not current:
        return ""
    baseline = _label(alert, LABEL_BASELINE)
    if baseline:
        return f"Current {bold}{current}{bold} vs baseline {bold}{baseline}{bold}"
    return f"Current value {bold}{current}{bold}"


def _escape(text: str) -> str:
    """mrkdwn control characters in a cloud resource's name."""
    return text.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


def _day(iso: str) -> str:
    """ "14 Sep" for a YYYY-MM-DD date; the input unchanged when it is not one."""
    try:
        parsed = datetime.strptime(iso[:10], "%Y-%m-%d")
    except ValueError:
        return iso
    return f"{parsed.day} {_MONTHS[parsed.month - 1]}"


def spend_facts_lines(
    alert: AnomalyAlertParams, bold: str = "*", escape: Optional[Callable[[str], str]] = None
) -> List[str]:
    """A spend anomaly's first-day facts: where the rise was and whether that
    contributor is new, then at most one more line, first match wins: a billing
    gap just before the jump, a change of ours on the top contributor, or (when
    the top contributor is not new) the largest cluster change around the start.
    The labels are written when the anomaly first fires and never change, so the
    line says they are the first day's; the event page has the live view.
    `bold` and `escape` are the platform's; Slack's by default."""
    escape = escape or _escape
    lines = []
    top, share = _label(alert, LABEL_TOP), _label(alert, LABEL_TOP_SHARE)
    top_new = False
    if top and share:
        # ">99%" in Slack mrkdwn opens a quote, even escaped: say it in words.
        share = share.replace(">", "over ").replace("<", "under ")
        where = f"On its first day, {bold}{escape(top)}{bold} carried {bold}{escape(share)}{bold} of the rise."
        first_seen = _label(alert, LABEL_TOP_FIRST_SEEN)
        if first_seen:
            top_new = _label(alert, LABEL_TOP_NEW) == "true"
            where += f" {'New' if top_new else 'Not new'}: first seen {_day(first_seen)}."
        lines.append(where)
    gap = _label(alert, LABEL_BILLING_GAP)
    ours, cluster = _label(alert, LABEL_OUR_CHANGE), _label(alert, LABEL_CLUSTER_CHANGE)
    if gap:
        days = ", ".join(_day(d) for d in gap.split(",") if d)
        lines.append(f"Billing data is missing for {days}, so this may be late data.")
    elif ours:
        lines.append(f"One of our changes touched it: {escape(ours)} on {_day(_label(alert, LABEL_OUR_CHANGE_DATE))}.")
    elif cluster and not top_new:
        lines.append(f"Around the start: {escape(cluster)} on {_day(_label(alert, LABEL_CLUSTER_CHANGE_DATE))}.")
    return lines


class AnomalyAlertSummaryParams(BaseModel):
    events: List[AnomalyAlertParams]


def get_anomaly_aggregated_message_params(events: List[Dict[str, Any]]) -> AnomalyAlertSummaryParams:
    return AnomalyAlertSummaryParams(events=[AnomalyAlertParams(**e) for e in events])


def _parse_starts_at(starts_at: Optional[str]) -> Optional[datetime]:
    """Producer starts_at (or ends_at, created_at) as a tz-aware datetime, or
    None if absent/unparseable."""
    if not starts_at:
        return None
    try:
        dt = datetime.fromisoformat(starts_at.replace("Z", "+00:00"))
    except (TypeError, ValueError, OSError, OverflowError):
        return None
    return dt if dt.tzinfo else dt.replace(tzinfo=timezone.utc)


def _utc_text(dt: datetime) -> str:
    return datetime.fromtimestamp(int(dt.timestamp()), tz=timezone.utc).strftime("%d %b %Y %I:%M %p UTC")


def _date_token(dt: datetime) -> str:
    """Slack's <!date> token: the viewer's local time, UTC text as fallback."""
    return f"<!date^{int(dt.timestamp())}^{{date_short_pretty}} {{time}}|{_utc_text(dt)}>"


def _started(starts_at: str) -> str:
    """Inline localized start time via Slack's <!date> token; raw producer
    string when it doesn't parse."""
    dt = _parse_starts_at(starts_at)
    if dt is None:
        return f"started {starts_at}" if starts_at else ""
    return f"started {_date_token(dt)}"


# An item of any grouped digest that has a Resolved section: anomalies here,
# SLOs in grouped_slo_notification.
Alert = TypeVar("Alert")


def split_resolved(alerts: List[Alert]) -> Tuple[List[Alert], List[Alert]]:
    """(firing, resolved), each in batch order. With the flag off nothing is
    split out, so every template renders exactly as it did before the section."""
    if not settings.notifications.digest_resolved_enabled:
        return alerts, []
    firing: List[Alert] = []
    resolved: List[Alert] = []
    for alert in alerts:
        (resolved if is_resolved(alert.status) else firing).append(alert)
    return firing, resolved


def counts_phrase(firing: int, resolved: int, noun: str, verb: str = "detected") -> str:
    """Headline counts: "3 anomalies detected, 2 resolved"; a digest of resolves
    only reads "2 anomalies resolved". `verb` is what the firing ones did; a
    noun that already says it ("SLO Breach Alerts") passes none."""
    fired = f"{firing} {noun} {verb}" if verb else f"{firing} {noun}"
    if not resolved:
        return fired
    if not firing:
        return f"{resolved} {noun} resolved"
    return f"{fired}, {resolved} resolved"


def returned_label(alert: AnomalyAlertParams, bold: str) -> str:
    """What follows the title of a firing anomaly that had cleared and fired
    again; empty for any other, whose line then renders as it always did.
    `bold` is the platform's marker."""
    return f" · {bold}returned{bold}" if alert.returned else ""


def _clip(text: str, limit: int) -> str:
    return text if len(text) <= limit else text[: limit - 1] + "…"


def resolved_when(ends_at: Any, slack: bool = False) -> str:
    """When a line of a Resolved section cleared, as "resolved <time>": plain
    UTC, or Slack's <!date> token. Nothing when the payload has no readable end
    time."""
    ended = _parse_starts_at(str(ends_at)) if ends_at else None
    if ended is None:
        return ""
    return f"resolved {_date_token(ended) if slack else _utc_text(ended)}"


def resolved_text(title: str, places: List[str], when: str, bold: str) -> str:
    """One compact line of a Resolved section, whatever the digest: what
    cleared, where it was and when. `bold` is the platform's marker."""
    where = _clip(" · ".join(place for place in places if place), RESOLVED_WHERE_MAX)
    return " · ".join(bit for bit in (f"{bold}{_clip(title, RESOLVED_TITLE_MAX)}{bold}", where, when) if bit)


def resolved_line(alert: AnomalyAlertParams, bold: str, when: Optional[str] = None) -> str:
    """One compact line of the Resolved section: title, where it was
    (namespace/workload, then the account — spend anomalies have no namespace)
    and when it cleared, if the payload says. `bold` is the platform's marker;
    `when` overrides the plain UTC time (Slack passes its <!date> token)."""
    subject = f"{alert.subject_namespace}/{alert.subject_name}" if alert.subject_namespace else alert.subject_name
    account = alert.cluster or alert.cloud_account_id
    places = [subject] if subject == account else [subject, account]
    if when is None:
        when = resolved_when(alert.ends_at)
    return resolved_text(alert.title or f"{alert.subject_name} anomaly", places, when, bold)


def get_grouped_anomaly_alerts_template(input_data: List[AnomalyAlertParams]) -> Dict[str, Any]:
    if isinstance(input_data, AnomalyAlertSummaryParams):
        alerts: List[AnomalyAlertParams] = input_data.events
    else:
        alerts = input_data

    firing, resolved = split_resolved(alerts)
    account_names = {alert.cloud_account_id: (alert.cluster or alert.cloud_account_id) for alert in alerts}
    noun = "anomaly" if (len(firing) or len(resolved)) == 1 else "anomalies"
    headline = f"{counts_phrase(len(firing), len(resolved), noun)} {accounts_scope(list(account_names.values()))}"

    blocks: List[Dict[str, Any]] = [header_block(headline), {"type": "divider"}]

    attachments = []
    for alert in firing[:MAX_ANOMALY_ITEMS]:
        title = alert.title or f"{alert.subject_name} anomaly"
        lines = [f"*{title}*{returned_label(alert, '*')}"]
        value_line = anomaly_value_line(alert)
        if value_line:
            lines.append(value_line)
        stats_line = anomaly_stats_line(alert)
        if stats_line:
            lines.append(stats_line)
        lines.extend(spend_facts_lines(alert))

        subject = f"{alert.subject_name} ({alert.subject_namespace})" if alert.subject_namespace else alert.subject_name
        facts_bits = [
            f"{alert.priority.title()} priority" if alert.priority else "",
            subject,
            f"Acct: {alert.cluster or alert.cloud_account_id}",
            _started(alert.starts_at),
        ]
        lines.append(" · ".join(bit for bit in facts_bits if bit))

        actions = None
        if alert.id:
            details_url = settings.urls.investigate_url(
                alert.cloud_account_id, alert.id, utm_source=URLRoutes.UTMSource.SLACK
            )
            actions = [link_button("Details", details_url, style="primary")]

        attachment = legacy_attachment(STRIPE_HIGH, title, text="\n".join(lines), actions=actions)
        anomaly_id = _label(alert, LABEL_ANOMALY_ID)
        if anomaly_id and alert.cloud_account_id and alert.tenant_id:
            # A spend anomaly can be marked expected from here; the callback_id
            # finds this item again when it is.
            attachment["actions"] = (attachment.get("actions") or []) + [
                mark_expected_button(
                    alert.tenant_id,
                    anomaly_id,
                    alert.cloud_account_id,
                    f"{alert.subject_name} in {alert.cluster}" if alert.cluster else alert.subject_name,
                    "",
                )
            ]
            attachment["callback_id"] = item_callback_id(anomaly_id)
        attachments.append(attachment)

    remaining = len(firing) - MAX_ANOMALY_ITEMS
    resolved_remaining = len(resolved) - MAX_RESOLVED_ITEMS
    footer_actions = None
    if remaining > 0 or resolved_remaining > 0:
        # Every shown item already has its own "Details" button; a "View All"
        # link only earns its place once some anomalies didn't fit.
        unique_account_ids = sorted({alert.cloud_account_id for alert in alerts if alert.cloud_account_id})
        now = datetime.now(timezone.utc)
        flush_delay = timedelta(seconds=settings.notifications.grouped_flush_delay_seconds)
        window_start = now - max(flush_delay, FOOTER_WINDOW_FLOOR) - FOOTER_WINDOW_BUFFER
        # Some anomalies (e.g. spend, or delayed detections) can carry a starts_at
        # well before the flush window; widen window_start so "View All" doesn't
        # filter them out of the Troubleshoot view.
        earliest_starts_at = [dt for dt in (_parse_starts_at(alert.starts_at) for alert in alerts) if dt]
        # The linked page filters on created_at, which for a resolved anomaly can
        # sit days before a starts_at that moved with every detection cycle.
        earliest_starts_at += [dt for dt in (_parse_starts_at(alert.created_at) for alert in resolved) if dt]
        # An unset timestamp arrives as year 1. It says nothing about when the
        # anomaly started, and it cannot be shifted back by the buffer.
        earliest_starts_at = [dt for dt in earliest_starts_at if dt.year > 1]
        if earliest_starts_at:
            window_start = min(window_start, min(earliest_starts_at) - FOOTER_WINDOW_BUFFER)
        footer_actions = [
            link_button(
                "View All Anomalies",
                settings.urls.troubleshoot_url(
                    unique_account_ids,
                    sources=[ANOMALY_SOURCE],
                    start_time_ms=int(window_start.timestamp() * 1000),
                    end_time_ms=int(now.timestamp() * 1000),
                    utm_source=URLRoutes.UTMSource.SLACK,
                ),
                style="primary",
            )
        ]
    if remaining > 0:
        attachments.append(
            neutral_footer_attachment(
                text=f"_+{remaining} more anomalies detected_", actions=footer_actions, fallback="View all anomalies"
            )
        )

    if resolved:
        resolved_lines = ["*Resolved*"]
        for alert in resolved[:MAX_RESOLVED_ITEMS]:
            resolved_lines.append(f"• {resolved_line(alert, '*', resolved_when(alert.ends_at, slack=True))}")
        if resolved_remaining > 0:
            resolved_lines.append(f"_+{resolved_remaining} more resolved_")
        # One "View All" per message: the firing footer carries it when there is one.
        attachments.append(
            legacy_attachment(
                STRIPE_SAVINGS,
                "Resolved anomalies",
                text="\n".join(resolved_lines),
                actions=None if remaining > 0 else footer_actions,
            )
        )

    return {
        "text": headline,
        "blocks": blocks[:50],
        "attachments": attachments[:20],
        "unfurl_links": False,
    }
