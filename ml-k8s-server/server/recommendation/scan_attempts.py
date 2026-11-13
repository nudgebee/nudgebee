"""One row per rightsizing scan attempt this pod consumes, in rightsizing_scan_attempts.

Each attempt writes only its own row, so overlapping attempts never overwrite each other.
A running attempt beats while it works; api-server's sweep marks one that stopped
beating (its pod died) as lost, and a later beat or end from it overwrites that.

Every write is best-effort: a database problem is logged and never changes the scan.
"""

import logging
import time
import uuid
from datetime import UTC, datetime
from typing import Any, Dict, Optional, Tuple

from sqlalchemy import create_engine, text
from sqlalchemy.engine import Engine

from server.exception import MetricsReadError, describe_read_failure
from server.metrics.api_server_metrics import ApiServerMetricsError
from server.recommendation.scan_progress import REASON_LIMIT, ScanProgress
from server.recommendation.vertical_rightsizing.services.service import CriticalRunnerException, ScanAbortedError
from server.utils.utils import DBConfig, resolve_tenant_id

logger = logging.getLogger(__name__)

# The sweep calls an attempt lost after 15 minutes without a beat.
BEAT_INTERVAL_SECONDS = 60

_ENGINE: Optional[Engine] = None


def _new_engine(url: str) -> Engine:
    # Its own small pool with short timeouts: the beat runs on the scan's event loop, so a
    # database outage may cost it seconds, never the scan's deadline.
    return create_engine(
        url,
        pool_size=1,
        max_overflow=1,
        pool_timeout=5,
        pool_recycle=DBConfig.pool_recycle,
        pool_pre_ping=True,
        isolation_level="AUTOCOMMIT",
        connect_args={"connect_timeout": 5, "options": "-c statement_timeout=5000"},
    )


def _engine() -> Engine:
    global _ENGINE
    if _ENGINE is None:
        _ENGINE = _new_engine(DBConfig.url)
    return _ENGINE


def _clip(reason: Optional[str]) -> Optional[str]:
    return None if reason is None else reason.replace("\x00", "")[:REASON_LIMIT]


def _now() -> datetime:
    return datetime.now(UTC)


class ScanAttempt(ScanProgress):
    def __init__(self, account_id: str, kind: str, scope: str) -> None:
        super().__init__()
        self.attempt_id = str(uuid.uuid4())
        self.account_id = account_id
        self.kind = kind
        self.scope = scope
        self._recorded = False
        self._last_beat = 0.0

    @classmethod
    def start(cls, account_id: str, kind: str, scope: str) -> "ScanAttempt":
        """Records a running attempt. The tenant is the account's, whatever the message said."""
        attempt = cls(account_id, kind, scope)
        tenant_id = resolve_tenant_id(account_id)
        if not tenant_id:
            logger.warning(f"Not recording {kind} rightsizing scan for account {account_id}: no tenant found")
            return attempt
        now = _now()
        attempt._recorded = attempt._write(
            "INSERT INTO rightsizing_scan_attempts"
            " (attempt_id, tenant_id, account_id, kind, scope, outcome, started_at, progress_at)"
            " VALUES (:attempt_id, :tenant_id, :account_id, :kind, :scope, 'running', :now, :now)",
            {"tenant_id": tenant_id, "account_id": account_id, "kind": kind, "scope": scope, "now": now},
        )
        attempt._last_beat = time.monotonic()
        return attempt

    def beat(self, force: bool = False) -> None:
        if not self._recorded or (not force and time.monotonic() - self._last_beat < BEAT_INTERVAL_SECONDS):
            return
        self._last_beat = time.monotonic()
        self._write(
            "UPDATE rightsizing_scan_attempts"
            " SET progress_at = :now, outcome = 'running', reason_kind = NULL, reason = NULL"
            " WHERE attempt_id = :attempt_id AND outcome IN ('running', 'lost')",
            {"now": _now()},
        )

    def end(self, error: Optional[BaseException] = None) -> None:
        """Records how the attempt ended: returned (error None) or raised `error`."""
        if not self._recorded:
            return
        outcome, reason_kind, reason = self._ending(error)
        now = _now()
        self._write(
            "UPDATE rightsizing_scan_attempts"
            " SET outcome = :outcome, reason_kind = :reason_kind, reason = :reason,"
            " ended_at = :now, progress_at = :now,"
            " workloads_total = :workloads_total, workloads_read = :workloads_read,"
            " source_failures = :source_failures, internal_errors = :internal_errors,"
            " recommendations_saved = :recommendations_saved"
            " WHERE attempt_id = :attempt_id AND outcome IN ('running', 'lost')",
            {
                "outcome": outcome,
                "reason_kind": reason_kind,
                "reason": _clip(reason),
                "now": now,
                **vars(self.counts),
            },
        )

    def _ending(self, error: Optional[BaseException]) -> Tuple[str, Optional[str], Optional[str]]:
        if self.storage_error is not None:
            return "stopped", "storage", self.storage_error
        if error is None:
            return "finished", self.note_kind, self.note_reason
        if isinstance(error, ScanAbortedError):
            return "stopped", error.kind, describe_read_failure(error, REASON_LIMIT)
        if isinstance(error, CriticalRunnerException) and self.counts.workloads_total == 0:
            return "finished", None, "no workloads to scan"
        if isinstance(error, (MetricsReadError, ApiServerMetricsError)):
            return "stopped", "source", describe_read_failure(error, REASON_LIMIT)
        return "stopped", "internal", f"{type(error).__name__}: {describe_read_failure(error, REASON_LIMIT)}"

    def _write(self, statement: str, params: Dict[str, Any]) -> bool:
        try:
            with _engine().begin() as conn:
                conn.execute(text(statement), {"attempt_id": self.attempt_id, **params})
            return True
        except Exception as e:
            logger.warning(f"Could not record rightsizing scan attempt {self.attempt_id}: {describe_read_failure(e)}")
            return False
