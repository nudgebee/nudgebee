"""Reader for a .dlq: record each dead-lettered message, then ack it.

A RabbitConsumer whose queue is ``{source}.dlq`` on ``{exchange}_dlx``. It
reuses the connection handling, topology recovery and epoch-checked settling of
the base class and replaces only what happens to a message:

* recorded -> ack, counted by reason;
* the record fails (Postgres down) -> wait, then put the message back.

There is nothing to reject to: the .dlq has no dead-letter exchange of its own,
so a reject would discard the only copy. The wait grows with consecutive
failures, so an outage costs a retry every MAX_BACKOFF_SECONDS rather than a
tight requeue loop; the .dlq's own size cap (RabbitMQ policy nb-collector-dlq)
bounds what piles up meanwhile.
"""

import logging
import threading
from typing import Any, Callable, Mapping, Optional

from kombu import Message

from metrics import otel_metrics
from rabbitmq.rabbitmq_client import RabbitConsumer

logger = logging.getLogger(__name__)

MAX_BACKOFF_SECONDS = 60.0
MAX_BACKOFF_EXPONENT = 16


class DeadLetterRecorder(RabbitConsumer):
    def __init__(
        self,
        source_exchange: str,
        source_queue: str,
        routing_key: str,
        record: Callable[[bytes, Optional[Mapping[str, Any]]], str],
        retry_delay: float = 5.0,
    ):
        self.source_queue = source_queue
        self.record = record
        self._failures = 0
        self._failures_lock = threading.Lock()
        super().__init__(
            exchange_name=f"{source_exchange}_dlx",
            queue_name=f"{source_queue}.dlq",
            routing_key=routing_key,
            callback=lambda _body: None,
            message_ttl=None,
            retry_delay=retry_delay,
            # One at a time: a failing database should stall one message, not
            # bounce the whole prefetch window.
            max_workers=1,
            keep_dead_letters=False,
        )

    def _dead_letter_exchange(self) -> Optional[str]:
        # The .dlq is the end of the line; the size cap comes from the policy.
        return None

    def _backoff(self) -> float:
        with self._failures_lock:
            # Capped: the delay tops out long before this, and an unbounded
            # exponent overflows float() after ~1000 failures (a long outage).
            self._failures = min(self._failures + 1, MAX_BACKOFF_EXPONENT)
            return float(min(self.retry_delay * (2 ** (self._failures - 1)), MAX_BACKOFF_SECONDS))

    def on_decode_error(self, message: Message, exc: Exception) -> None:
        """Record a dead letter kombu could not decode, instead of losing it.

        Expired and overflowed messages reach the .dlq without ever having been
        decoded by the main consumer, so a body that is not valid JSON, or a
        content type outside the accept list, first shows up here. kombu's
        default handler logs and ACKs -- discarding the only copy. The recorder
        only needs the raw bytes, so hand it to the same worker path.
        """
        logger.warning("Undecodable dead letter on %s (%s); recording its raw body", self.queue_name, exc)
        self._active_tasks_gauge.inc()
        try:
            self._executor.submit(self._process_message_in_thread, None, message, self._connection_epoch)
        except RuntimeError:
            # Executor shut down: leave it unacked; the broker requeues it when
            # the connection closes.
            self._active_tasks_gauge.dec()

    def _process_message_in_thread(self, body: Any, message: Message, epoch: int) -> None:
        try:
            try:
                raw = message.body
                if isinstance(raw, str):
                    raw = raw.encode("utf-8", "replace")
                reason = self.record(raw, message.headers)
            except Exception:
                otel_metrics.record_dead_letter_record_failure(self.source_queue)
                delay = self._backoff()
                logger.exception(
                    "Could not record a dead-lettered %s message; requeueing in %.1fs", self.source_queue, delay
                )
                # Wait on the stop event so a terminating pod is not held here.
                self._should_stop.wait(timeout=delay)
                self._requeue(message, epoch)
                return

            with self._failures_lock:
                self._failures = 0
            try:
                if self._settle(message, epoch):
                    otel_metrics.record_dead_letter_recorded(self.source_queue, reason)
            except Exception:
                # Recorded but not acked: it comes back and is counted twice in
                # its hourly row, which is the cheaper error.
                logger.warning("ACK failed on %s after recording; forcing reconnect", self.queue_name)
                self._force_reconnect()
        finally:
            self._active_tasks_gauge.dec()

    def _requeue(self, message: Message, epoch: int) -> None:
        if epoch != self._connection_epoch:
            # The channel is gone and the broker has requeued it already.
            return
        try:
            message.requeue()
        except Exception:
            logger.warning("Requeue failed on %s; forcing reconnect", self.queue_name)
            self._force_reconnect()
