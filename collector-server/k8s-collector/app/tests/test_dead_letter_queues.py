"""Dead-letter queues: kept only where the message is the only copy, and read.

* k8s_agent_events keeps its .dlq, and DeadLetterRecorder reads it: each
  message is folded into an hourly Postgres row, then acked. A failed write
  waits and puts the message back -- the .dlq has nowhere further to send it.
* k8s_agent_discovery and k8s_agent_spend no longer declare a .dlq: the agent
  re-sends both every cycle. Their main queues keep the dead-letter exchange
  (it must match the queues already on every broker); drops are counted.

Runs offline: heavy deps are stubbed before importing app code, same as
test_queue_declaration_arguments.py.
"""

import os
import sys
import unittest
from datetime import datetime, timezone
from unittest import mock

_ENV_DEFAULTS = {
    "ENV": "DEV",
    "COLLECTOR_MODE": "worker",
    "COLLECTOR_DB_URL": "postgresql://u:p@localhost:5432/db?sslmode=disable",
    "NUDGEBEE_ENCRYPTION_KEY": "test-key",
    "ACTION_API_SERVER_TOKEN": "",
    "SERVICE_API_SERVER_URL": "http://localhost:8000",
    "RABBIT_MQ_HOST": "localhost",
    "RABBIT_MQ_PORT": "5672",
    "RABBIT_MQ_USERNAME": "guest",
    "RABBIT_MQ_PASSWORD": "guest",
    "REDIS_SERVER_HOST": "localhost",
    "REDIS_SERVER_PORT": "6379",
    "REDIS_USER_NAME": "",
    "REDIS_USER_PASSWORD": "",
    "CLICKHOUSE_ENABLED": "false",
    "CLICKHOUSE_HOST": "",
    "CLICKHOUSE_USER": "",
    "CLICKHOUSE_PASSWORD": "",
}
for _k, _v in _ENV_DEFAULTS.items():
    os.environ.setdefault(_k, _v)

for _mod in ("redis", "psycopg2", "psycopg2.extras", "psycopg2.pool", "clickhouse_driver"):
    sys.modules.setdefault(_mod, mock.MagicMock())

_APP_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
if _APP_DIR not in sys.path:
    sys.path.insert(0, _APP_DIR)

from handlers import failed_agent_events as fae  # noqa: E402
from metrics import otel_metrics  # noqa: E402
from rabbitmq import dead_letter_recorder as dlr  # noqa: E402
from rabbitmq import rabbitmq_client as rc  # noqa: E402

_seq = 0


def _name(prefix: str) -> str:
    global _seq
    _seq += 1
    return f"{prefix}-{_seq}"


def _consumer(**kwargs) -> rc.RabbitConsumer:
    with mock.patch.object(rc, "Connection"):
        return rc.RabbitConsumer(
            exchange_name="agent-ex",
            queue_name=_name("agent-q"),
            routing_key="agent-rk",
            callback=lambda _body: None,
            retry_delay=0.01,
            **kwargs,
        )


def _recorder(record) -> dlr.DeadLetterRecorder:
    with mock.patch.object(rc, "Connection"):
        return dlr.DeadLetterRecorder(
            source_exchange="agent-ex",
            source_queue=_name("events"),
            routing_key="events",
            record=record,
            retry_delay=0.01,
        )


def _declared(consumer) -> list:
    """Names of the queues and exchanges _declare_topology declares."""
    names = []

    def capture(self, *args, **kwargs):
        names.append(self.name)

    channel = mock.MagicMock()
    consumer.connection = mock.MagicMock()
    consumer.connection.clone.return_value.channel.return_value = channel
    with mock.patch("kombu.Exchange.declare", capture), mock.patch("kombu.Queue.declare", capture):
        consumer._declare_topology()
    return names


class TestWhichQueuesKeepDeadLetters(unittest.TestCase):
    def test_default_consumer_declares_its_dlq(self):
        consumer = _consumer()
        self.assertIn(f"{consumer.queue_name}.dlq", _declared(consumer))

    def test_replaceable_queue_declares_no_dlq_but_keeps_the_dlx(self):
        consumer = _consumer(keep_dead_letters=False)

        names = _declared(consumer)

        self.assertNotIn(f"{consumer.queue_name}.dlq", names)
        self.assertIn("agent-ex_dlx", names)
        # Same arguments as every queue already on the brokers, or a fresh
        # create would differ from the nb-collector-agent-queues policy.
        self.assertEqual(consumer._queue_arguments()["x-dead-letter-exchange"], "agent-ex_dlx")

    def test_replaceable_queue_counts_a_rejected_message_as_dropped(self):
        consumer = _consumer(keep_dead_letters=False, message_max_retries=1)
        consumer.callback = mock.Mock(side_effect=RuntimeError("boom"))
        message = mock.MagicMock(headers={})
        consumer._active_tasks_gauge.inc()

        with mock.patch.object(otel_metrics, "record_message_dropped") as dropped, mock.patch.object(
            otel_metrics, "record_message_dlq"
        ) as dlq:
            consumer._process_message_in_thread({}, message, consumer._connection_epoch)

        message.reject.assert_called_once_with(requeue=False)
        dropped.assert_called_once_with(consumer.queue_name, "max_retries")
        dlq.assert_not_called()

    def test_registered_consumers(self):
        from rabbitmq import rabbitmq_consumers

        with mock.patch.object(rabbitmq_consumers, "consume_message") as consume, mock.patch.object(
            rabbitmq_consumers.consumer_manager, "start"
        ) as start:
            rabbitmq_consumers.register_all_consumers()

        keeps = {c.args[1]: c.kwargs.get("keep_dead_letters", True) for c in consume.call_args_list}
        self.assertEqual(keeps, {"k8s_agent_discovery": False, "k8s_agent_events": True, "k8s_agent_spend": False})
        start.assert_called_once()
        self.assertEqual(start.call_args.args[0], "k8s_agent_events.dlq")


class TestDeadLetterRecorderTopology(unittest.TestCase):
    def test_reads_the_source_dlq_and_sends_it_nowhere_else(self):
        recorder = _recorder(mock.Mock())

        self.assertEqual(recorder.queue_name.split(".")[-1], "dlq")
        self.assertEqual(recorder.exchange_name, "agent-ex_dlx")
        self.assertEqual(recorder._queue_arguments(), {})
        names = _declared(recorder)
        self.assertNotIn("agent-ex_dlx_dlx", names)
        self.assertNotIn(f"{recorder.queue_name}.dlq", names)


class TestDeadLetterRecorderMessages(unittest.TestCase):
    def _run(self, recorder, message):
        recorder._active_tasks_gauge.inc()
        recorder._process_message_in_thread(None, message, recorder._connection_epoch)

    def test_recorded_message_is_acked_and_counted(self):
        record = mock.Mock(return_value="expired")
        recorder = _recorder(record)
        message = mock.MagicMock(body=b'{"a": 1}', headers={"x-first-death-reason": "expired"})

        with mock.patch.object(otel_metrics, "record_dead_letter_recorded") as recorded:
            self._run(recorder, message)

        record.assert_called_once_with(b'{"a": 1}', {"x-first-death-reason": "expired"})
        message.ack.assert_called_once()
        message.reject.assert_not_called()
        recorded.assert_called_once_with(recorder.source_queue, "expired")

    def test_failed_record_waits_then_requeues_never_rejects(self):
        """Reject would discard the only copy: the .dlq has no DLX."""
        recorder = _recorder(mock.Mock(side_effect=RuntimeError("db down")))
        message = mock.MagicMock(body=b"{}", headers={})

        with mock.patch.object(recorder._should_stop, "wait") as wait, mock.patch.object(
            otel_metrics, "record_dead_letter_record_failure"
        ) as failed:
            self._run(recorder, message)
            self._run(recorder, message)

        self.assertEqual(message.requeue.call_count, 2)
        message.ack.assert_not_called()
        message.reject.assert_not_called()
        self.assertEqual(failed.call_count, 2)
        first, second = (c.kwargs["timeout"] for c in wait.call_args_list)
        self.assertGreater(second, first, "the wait must grow while the database stays down")

    def test_backoff_is_capped_and_resets_after_a_success(self):
        recorder = _recorder(mock.Mock())
        for _ in range(5000):  # a long outage must not overflow float()
            delay = recorder._backoff()
        self.assertEqual(delay, dlr.MAX_BACKOFF_SECONDS)

        self._run(recorder, mock.MagicMock(body=b"{}", headers={}))
        self.assertEqual(recorder._backoff(), recorder.retry_delay)

    def test_undecodable_dead_letter_is_recorded_not_acked_unrecorded(self):
        """kombu's default on_decode_error ACKs -- which would drop the only copy."""
        record = mock.Mock(return_value="expired")
        recorder = _recorder(record)
        message = mock.MagicMock(body=b"\xffnot json", headers={"x-first-death-reason": "expired"})
        recorder._executor = mock.Mock()
        recorder._executor.submit.side_effect = lambda fn, *args: fn(*args)

        recorder.on_decode_error(message, ValueError("bad json"))

        record.assert_called_once_with(b"\xffnot json", {"x-first-death-reason": "expired"})
        message.ack.assert_called_once()

    def test_stale_epoch_is_not_settled(self):
        recorder = _recorder(mock.Mock(side_effect=RuntimeError("db down")))
        message = mock.MagicMock(body=b"{}", headers={})
        recorder._active_tasks_gauge.inc()

        with mock.patch.object(recorder._should_stop, "wait"):
            recorder._process_message_in_thread(None, message, recorder._connection_epoch - 1)

        message.requeue.assert_not_called()


class TestDeadLetterReason(unittest.TestCase):
    def test_first_death_reason_header(self):
        self.assertEqual(fae.dead_letter_reason({"x-first-death-reason": "maxlen"}), "maxlen")

    def test_falls_back_to_x_death(self):
        headers = {"x-death": [{"reason": b"rejected", "queue": "k8s_agent_events", "count": 1}]}
        self.assertEqual(fae.dead_letter_reason(headers), "rejected")

    def test_unknown_or_missing(self):
        self.assertEqual(fae.dead_letter_reason(None), "unknown")
        self.assertEqual(fae.dead_letter_reason({"x-first-death-reason": "something-new"}), "unknown")


class TestRecord(unittest.TestCase):
    NOW = datetime(2026, 11, 10, 14, 37, 12, tzinfo=timezone.utc)

    def setUp(self):
        fae._last_purge = None

    def _record(self, raw, headers=None):
        with mock.patch.object(fae.database, "run_query") as run_query:
            reason = fae.record(raw, headers or {"x-first-death-reason": "rejected"}, now=self.NOW)
        return reason, run_query

    def test_folds_into_the_hourly_row_for_the_account(self):
        raw = b'{"cloud_account_id": "acc-1", "tenant": "ten-1", "finding": {}}'

        reason, run_query = self._record(raw)

        self.assertEqual(reason, "rejected")
        query, params = run_query.call_args_list[0].args
        self.assertIn("ON CONFLICT (account_id, reason, hour)", query)
        self.assertEqual(
            params[:5], ["acc-1", "ten-1", "rejected", datetime(2026, 11, 10, 14, tzinfo=timezone.utc), len(raw)]
        )
        self.assertEqual(params[5], raw.decode())

    def test_unreadable_payload_still_recorded_without_account(self):
        _reason, run_query = self._record(b"\xff not json")

        params = run_query.call_args_list[0].args[1]
        self.assertEqual(params[0], "")
        self.assertIsNone(params[1])

    def test_sample_is_truncated(self):
        raw = b'{"cloud_account_id": "a", "x": "' + b"y" * (fae.SAMPLE_MAX_BYTES * 2) + b'"}'

        _reason, run_query = self._record(raw)

        params = run_query.call_args_list[0].args[1]
        self.assertTrue(params[5].endswith("...(truncated)"))
        self.assertLessEqual(len(params[5]), fae.SAMPLE_MAX_BYTES + len("...(truncated)"))
        self.assertEqual(params[4], len(raw), "bytes counts the whole message, not the sample")

    def test_purges_at_most_once_an_hour(self):
        _r, first = self._record(b"{}")
        _r, second = self._record(b"{}")

        self.assertEqual(first.call_count, 2, "upsert + purge on the first record")
        self.assertEqual(second.call_count, 1, "upsert only within the purge interval")
        self.assertIn("DELETE FROM k8s_agent_failed_events", first.call_args_list[1].args[0])

    def test_database_error_propagates(self):
        with mock.patch.object(fae.database, "run_query", side_effect=RuntimeError("db down")):
            with self.assertRaises(RuntimeError):
                fae.record(b"{}", {})


if __name__ == "__main__":
    unittest.main()
