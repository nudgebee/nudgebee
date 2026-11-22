"""Ingestion bodies that arrive empty, cut off or garbled answer 400, not 500.

An agent that gives up mid-upload (its HTTP client times out at 60s) leaves
the server holding an empty body. gzip.decompress(b"") is b"", json.loads of
that raised JSONDecodeError, and ErrorCatcher turned it into a 500 with an
ERROR traceback: the server was blamed for the client's abandoned upload.
"""

import gzip
import json
import os
import sys

import pytest

_ENV_DEFAULTS = {
    "ENV": "DEV",
    "COLLECTOR_MODE": "server",
    "COLLECTOR_DB_URL": "postgresql://u:p@localhost:5432/db?sslmode=disable",
    "NUDGEBEE_ENCRYPTION_KEY": "test-key",
    "ACTION_API_SERVER_TOKEN": "",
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

_APP_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
if _APP_DIR not in sys.path:
    sys.path.insert(0, _APP_DIR)

from flask import Flask  # noqa: E402

import apis.base.api as base_api  # noqa: E402
from apis.base.api import read_json_body  # noqa: E402
from exception.collector_exceptions import BadRequestError, PayloadTooLargeError  # noqa: E402

_app = Flask(__name__)
_PAYLOAD = {"type": "Pod", "items": [{"name": "a"}]}
_GZIP = {"Content-Encoding": "gzip", "Content-Type": "application/json"}


def _read(data: bytes, headers: dict):
    with _app.test_request_context("/", method="POST", data=data, headers=headers):
        return read_json_body()


def test_gzip_json_is_parsed():
    assert _read(gzip.compress(json.dumps(_PAYLOAD).encode()), _GZIP) == _PAYLOAD


def test_plain_json_is_parsed():
    assert _read(json.dumps(_PAYLOAD).encode(), {"Content-Type": "application/json"}) == _PAYLOAD


@pytest.mark.parametrize(
    "body",
    [
        pytest.param(b"", id="empty-abandoned-upload"),
        pytest.param(gzip.compress(json.dumps(_PAYLOAD).encode())[:20], id="truncated-gzip"),
        pytest.param(b"not gzip at all", id="not-gzip"),
        pytest.param(gzip.compress(b"{not json"), id="gzip-of-non-json"),
        pytest.param(gzip.compress(b"\xff\xfe\xfa"), id="gzip-of-non-utf8"),
    ],
)
def test_unreadable_gzip_body_is_a_400(body):
    with pytest.raises(BadRequestError) as exc:
        _read(body, _GZIP)
    assert exc.value.code == 400


# --- size cap (#44887) -------------------------------------------------------

_CAP = 64 * 1024


@pytest.fixture
def small_cap(monkeypatch):
    monkeypatch.setattr(base_api, "MAX_UPLOAD_BYTES", _CAP)


def _json_of_size(n: int) -> bytes:
    """A JSON document exactly n bytes long."""
    body = json.dumps({"pad": ""}).encode()
    return json.dumps({"pad": "x" * (n - len(body))}).encode()


def test_gzip_bomb_is_a_413_without_full_decompression(small_cap, monkeypatch):
    # 20 MiB of zeros gzips to ~20 KiB, under the raw cap. Expanding a bomb
    # like this whole is what OOM-killed the pod.
    bomb = gzip.compress(b"0" * (20 * 1024 * 1024), compresslevel=9)
    assert len(bomb) < _CAP
    grown = []
    real = base_api.zlib.decompressobj

    class _Spy:
        def __init__(self, *a):
            self._d = real(*a)

        def decompress(self, data, max_length):
            chunk = self._d.decompress(data, max_length)
            grown.append(len(chunk))
            return chunk

        def __getattr__(self, name):
            return getattr(self._d, name)

    monkeypatch.setattr(base_api.zlib, "decompressobj", _Spy)
    with pytest.raises(PayloadTooLargeError) as exc:
        _read(bomb, _GZIP)
    assert exc.value.code == 413
    # Stopped just past the cap, not after 20 MiB.
    assert sum(grown) <= _CAP + base_api._CHUNK


def test_raw_gzip_body_over_the_cap_is_a_413(small_cap):
    # Incompressible bytes: the raw body itself is over the cap.
    raw = os.urandom(_CAP + 1)
    with pytest.raises(Exception) as exc:
        _read(raw, _GZIP)
    assert exc.value.code == 413


def test_chunked_body_over_the_cap_is_a_413(small_cap):
    # No Content-Length (chunked upload; gunicorn sets wsgi.input_terminated):
    # Werkzeug truncates at the limit rather than raising, so this must still be
    # a 413, not a 400 for a "truncated" body.
    raw = os.urandom(_CAP * 4)
    environ = {"wsgi.input_terminated": True}
    with _app.test_request_context("/", method="POST", data=raw, headers=_GZIP, environ_overrides=environ):
        from flask import request

        request.environ.pop("CONTENT_LENGTH", None)
        with pytest.raises(Exception) as exc:
            read_json_body()
    assert exc.value.code == 413


def test_plain_json_over_the_cap_is_a_413(small_cap):
    with pytest.raises(Exception) as exc:
        _read(_json_of_size(_CAP + 1), {"Content-Type": "application/json"})
    assert exc.value.code == 413


def test_plain_json_exactly_at_the_cap_is_parsed(small_cap):
    body = _json_of_size(_CAP)
    assert _read(body, {"Content-Type": "application/json"}) == json.loads(body)


def test_gzip_json_exactly_at_the_cap_is_parsed(small_cap):
    body = _json_of_size(_CAP)
    assert _read(gzip.compress(body), _GZIP) == json.loads(body)


def test_gzip_json_one_byte_over_the_cap_is_a_413(small_cap):
    with pytest.raises(PayloadTooLargeError):
        _read(gzip.compress(_json_of_size(_CAP + 1)), _GZIP)


def test_concatenated_gzip_members_are_parsed():
    doc = json.dumps(_PAYLOAD).encode()
    half = len(doc) // 2
    assert _read(gzip.compress(doc[:half]) + gzip.compress(doc[half:]), _GZIP) == _PAYLOAD


def test_cap_defaults_to_the_broker_limit(monkeypatch):
    monkeypatch.delenv("COLLECTOR_MAX_UPLOAD_BYTES", raising=False)
    assert base_api._max_upload_bytes() == 16 * 1024 * 1024
    monkeypatch.setenv("COLLECTOR_MAX_UPLOAD_BYTES", "1048576")
    assert base_api._max_upload_bytes() == 1048576
    for bad in ("abc", "0", "-5"):
        monkeypatch.setenv("COLLECTOR_MAX_UPLOAD_BYTES", bad)
        assert base_api._max_upload_bytes() == 16 * 1024 * 1024


def test_concatenated_members_spanning_input_chunks_are_parsed():
    # Members larger than one input slice, so a member ends mid-slice and the
    # next must start from unused_data, not from the slice boundary.
    doc = json.dumps({"pad": os.urandom(150 * 1024).hex()}).encode()
    cut = len(doc) // 3
    body = gzip.compress(doc[:cut]) + gzip.compress(doc[cut:])
    assert len(body) > 2 * base_api._CHUNK
    assert _read(body, _GZIP) == json.loads(doc)


def test_garbage_after_a_gzip_member_is_a_400():
    with pytest.raises(BadRequestError):
        _read(gzip.compress(json.dumps(_PAYLOAD).encode()) + b"trailing junk", _GZIP)
