"""Record agent events that reached k8s_agent_events.dlq.

An agent event is pushed once; if the collector cannot process it, the message
in the .dlq is the only copy. Each one is folded into an hourly row per
(account, reason) -- a count, the bytes and the first payload as a sample --
rather than a row per message: expiry and drop-head overflow dead-letter too,
so a flood on the main queue arrives here as a flood, and one row per message
would move it from the broker into Postgres.
"""

import json
import logging
import time
from datetime import datetime, timezone
from typing import Any, Mapping, Optional, Tuple

from db import database

logger = logging.getLogger(__name__)

TABLE = "k8s_agent_failed_events"
SAMPLE_MAX_BYTES = 16 * 1024
RETENTION_DAYS = 7
PURGE_INTERVAL_SECONDS = 3600

# rejected (the consumer gave up), expired (message TTL), maxlen (drop-head overflow)
KNOWN_REASONS = {"rejected", "expired", "maxlen", "delivery_limit"}

_UPSERT = f"""
INSERT INTO {TABLE} (account_id, tenant_id, reason, hour, count, bytes, sample_payload, first_seen, last_seen)
VALUES (%s, %s, %s, %s, 1, %s, %s, %s, %s)
ON CONFLICT (account_id, reason, hour) DO UPDATE SET
    count = {TABLE}.count + 1,
    bytes = {TABLE}.bytes + EXCLUDED.bytes,
    tenant_id = COALESCE({TABLE}.tenant_id, EXCLUDED.tenant_id),
    last_seen = GREATEST({TABLE}.last_seen, EXCLUDED.last_seen)
"""

_PURGE = f"DELETE FROM {TABLE} WHERE hour < now() - interval '{RETENTION_DAYS} days'"

_last_purge: Optional[float] = None


def dead_letter_reason(headers: Optional[Mapping[str, Any]]) -> str:
    """Why the broker dead-lettered the message, from its own headers."""
    headers = headers or {}
    reason = headers.get("x-first-death-reason")
    if not reason:
        deaths = headers.get("x-death")
        if isinstance(deaths, list) and deaths and isinstance(deaths[0], Mapping):
            reason = deaths[0].get("reason")
    if isinstance(reason, bytes):
        reason = reason.decode("utf-8", "replace")
    reason = str(reason or "").strip().lower()
    return reason if reason in KNOWN_REASONS else "unknown"


def _account(raw: bytes) -> Tuple[str, Optional[str]]:
    """(account_id, tenant_id) from the event; ("", None) when unreadable."""
    try:
        data = json.loads(raw)
    except (ValueError, UnicodeDecodeError):
        return "", None
    if not isinstance(data, dict):
        return "", None
    account = data.get("cloud_account_id")
    tenant = data.get("tenant")
    return (str(account) if account else ""), (str(tenant) if tenant else None)


def _sample(raw: bytes) -> str:
    text = raw[:SAMPLE_MAX_BYTES].decode("utf-8", "replace")
    if len(raw) > SAMPLE_MAX_BYTES:
        text += "...(truncated)"
    return str(database.sanitize_string_for_postgres(text))


def record(raw: bytes, headers: Optional[Mapping[str, Any]], now: Optional[datetime] = None) -> str:
    """Fold one dead-lettered event into its hourly row. Returns the reason.

    Raises on a database error; the caller puts the message back.
    """
    now = now or datetime.now(timezone.utc)
    reason = dead_letter_reason(headers)
    account_id, tenant_id = _account(raw)
    hour = now.replace(minute=0, second=0, microsecond=0)
    database.run_query(_UPSERT, [account_id, tenant_id, reason, hour, len(raw), _sample(raw), now, now])
    _purge_if_due()
    return reason


def _purge_if_due() -> None:
    """Drop rows past retention, at most once an hour per process."""
    global _last_purge
    if _last_purge is not None and time.monotonic() - _last_purge < PURGE_INTERVAL_SECONDS:
        return
    _last_purge = time.monotonic()
    try:
        database.run_query(_PURGE)
    except Exception:
        # Retention is housekeeping; the record above already landed.
        logger.warning("Could not purge old %s rows", TABLE, exc_info=True)
