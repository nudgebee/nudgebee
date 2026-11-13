from dataclasses import dataclass
from typing import Optional

from server.exception import describe_read_failure

# The longest reason stored for a scan attempt.
REASON_LIMIT = 500


@dataclass
class ScanCounts:
    """How much of its scope a scan read, None where not known.

    A workload (a PVC, for a volume scan) is counted once: read, failed at the source, or
    failed with an internal error. The rest of the total was not reached, or had too
    little data.
    """

    workloads_total: Optional[int] = None
    workloads_read: Optional[int] = None
    source_failures: Optional[int] = None
    internal_errors: Optional[int] = None
    recommendations_saved: Optional[int] = None


class ScanProgress:
    """What a running scan reports about itself. This one reports to nobody."""

    def __init__(self) -> None:
        self.counts = ScanCounts()
        # Why a scan that finished still left something unread, if it did.
        self.note_kind: Optional[str] = None
        self.note_reason: Optional[str] = None
        self.storage_error: Optional[str] = None

    def beat(self, force: bool = False) -> None:
        """The scan is still working. Without `force`, a beat may be skipped as too soon."""

    def note(self, kind: str, reason: str) -> None:
        if self.note_kind is None:
            self.note_kind, self.note_reason = kind, reason

    def storage_failed(self, error: BaseException) -> None:
        self.storage_error = describe_read_failure(error, REASON_LIMIT)
