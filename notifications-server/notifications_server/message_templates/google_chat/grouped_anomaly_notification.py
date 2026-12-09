from collections import defaultdict
from typing import List, Dict, Any
from datetime import datetime

from notifications_server.configs.settings import URLRoutes, public_ip, settings
from notifications_server.message_templates.base import Emojis
from notifications_server.message_templates.slack.grouped_anomaly_notification import (
    MAX_RESOLVED_ITEMS,
    AnomalyAlertParams,
    anomaly_stats_line,
    anomaly_value_line,
    counts_phrase,
    resolved_line,
    returned_label,
    spend_facts_lines,
    split_resolved,
)

MAX_TEXT_LENGTH = 3800


def truncate_text(text: str, max_len: int = MAX_TEXT_LENGTH) -> str:
    return text if len(text) <= max_len else text[: max_len - 3] + "..."


def gchat_escape(text: str) -> str:
    """Characters in a resource's name that Chat would read as a link or bold."""
    return text.replace("<", "‹").replace(">", "›").replace("*", "∗")


def get_grouped_anomaly_alerts_gchat_template(input_data: Any) -> Dict[str, Any]:
    lines: List[str] = []

    # Support both raw list and wrapper
    if not input_data:
        return {"text": "✅ No Anomaly Alerts to report"}

    alerts: List[AnomalyAlertParams]
    if hasattr(input_data, "events"):
        alerts = input_data.events
    elif isinstance(input_data, list):
        alerts = input_data
    else:
        raise TypeError("Expected AnomalyAlertSummaryParams or list[AnomalyAlertParams]")

    firing, resolved = split_resolved(alerts)
    grouped: Dict[str, List[AnomalyAlertParams]] = defaultdict(list)
    for alert in firing:
        grouped[alert.cloud_account_id].append(alert)

    resolved_only = bool(resolved) and not firing
    emoji = Emojis.Resolved.value if resolved_only else Emojis.Alert.value
    counts = counts_phrase(len(firing), len(resolved), "Anomalies")
    total_accounts = len({alert.cloud_account_id for alert in alerts})

    lines.append(f"{emoji} *{counts} across {total_accounts} accounts*\n")

    for cloud_account_id, acct_alerts in grouped.items():
        cluster_name = acct_alerts[0].cluster or "Cluster"
        url = f"{public_ip()}/kubernetes/details/{cloud_account_id}?tab=2&subtab=6#events/anomaly"
        lines.append(f"*Account:* <{url}|{cluster_name}>")

        for alert in acct_alerts:
            try:
                ts = int(datetime.fromisoformat(alert.starts_at.replace("Z", "")).timestamp())
                human = datetime.fromtimestamp(ts).strftime("%d %b %Y %I:%M %p")
            except ValueError:
                human = alert.starts_at

            title = alert.title or f"{alert.subject_name} anomaly"

            lines.append(f"• *{title}*{returned_label(alert, '*')}")
            # The numbers and first-day facts the producer stamps on labels, as
            # the Slack digest shows them.
            evidence = [anomaly_value_line(alert), anomaly_stats_line(alert)] + spend_facts_lines(
                alert, "*", gchat_escape
            )
            lines.extend(f"  {line}" for line in evidence if line)
            lines.append(f"  - Namespace: *{alert.subject_namespace}* | Type: *{alert.subject_type or 'N/A'}*")
            lines.append(f"  - Priority: *{alert.priority}* | Status: *{alert.status}*")
            lines.append(f"  - Started at: {human}")
            if alert.id and alert.cloud_account_id:
                details = settings.urls.investigate_url(
                    alert.cloud_account_id, alert.id, utm_source=URLRoutes.UTMSource.GCHAT
                )
                lines.append(f"  <{details}|Details>")
            lines.append("")

    if not resolved_only:
        lines.append(
            f"{Emojis.Event.value} Review detected anomalies and investigate impacted workloads in your clusters."
        )

    message = "\n".join(lines)
    if not resolved:
        return {"text": truncate_text(message)}

    # The section is short and bounded (capped items, clipped lines), so it is
    # held back whole and only the firing part above it is ever truncated.
    section = [f"{Emojis.Resolved.value} *Resolved*"]
    section += [f"• {resolved_line(alert, '*')}" for alert in resolved[:MAX_RESOLVED_ITEMS]]
    if len(resolved) > MAX_RESOLVED_ITEMS:
        section.append(f"+{len(resolved) - MAX_RESOLVED_ITEMS} more resolved")
    tail = "\n\n" + "\n".join(section)
    return {"text": truncate_text(message.rstrip("\n"), MAX_TEXT_LENGTH - len(tail)) + tail}
