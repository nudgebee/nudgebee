import json
import logging
import os
import zlib

from flask import request
from flask_restx import Resource

from exception.collector_exceptions import BadRequestError, PayloadTooLargeError
from middleware.auth_token_middleware import AuthTokenMiddleware, ErrorCatcher, AuditLogger

# The most an upload may hold, raw and after gunzip. Every upload is published
# whole to RabbitMQ, whose default max_message_size is 16 MiB, so a bigger one
# was already lost at publish; capping here loses nothing that got through and
# stops a small gzip bomb from expanding to gigabytes and OOM-killing the pod.
_DEFAULT_MAX_UPLOAD_BYTES = 16 * 1024 * 1024
_CHUNK = 64 * 1024


def _max_upload_bytes() -> int:
    raw = os.environ.get("COLLECTOR_MAX_UPLOAD_BYTES", "").strip()
    if not raw:
        return _DEFAULT_MAX_UPLOAD_BYTES
    try:
        value = int(raw)
    except ValueError:
        value = 0
    if value <= 0:
        logging.warning("invalid COLLECTOR_MAX_UPLOAD_BYTES=%r, using %d", raw, _DEFAULT_MAX_UPLOAD_BYTES)
        return _DEFAULT_MAX_UPLOAD_BYTES
    return value


MAX_UPLOAD_BYTES = _max_upload_bytes()


def _gunzip_capped(data: bytes, limit: int) -> bytes:
    """gunzip ``data`` without ever holding more than ``limit`` + one chunk of output.

    Input is fed in _CHUNK slices too: zlib's unconsumed_tail is a fresh copy of
    whatever input is left, so handing it the whole body re-copies the rest of
    it for every chunk of output. Handles concatenated gzip members like
    gzip.decompress does. A stream that ends before its last member does is
    truncated and raises EOFError.
    """
    out = bytearray()
    view = memoryview(data)
    pos = 0
    while True:
        d = zlib.decompressobj(16 + zlib.MAX_WBITS)
        while not d.eof and pos < len(view):
            buf: bytes | memoryview = view[pos : pos + _CHUNK]
            pos += len(buf)
            while buf and not d.eof:
                out += d.decompress(buf, _CHUNK)
                if len(out) > limit:
                    raise PayloadTooLargeError(f"Upload exceeds {limit} bytes once decompressed")
                buf = d.unconsumed_tail
        if not d.eof:
            raise EOFError("gzip stream is truncated")
        # Input past this member's end came back in unused_data; start the next one there.
        pos -= len(d.unused_data)
        if pos >= len(view):
            return bytes(out)


def read_json_body():
    """Parse the request body as JSON, gunzipping it first when it is gzip-encoded.

    A body that arrives empty, cut off or garbled is the client's problem and
    answers 400. It used to surface as a 500 with a traceback: an agent that
    gives up mid-upload leaves an empty body behind, and the error log blamed
    this service for it.

    A body over MAX_UPLOAD_BYTES, raw or once gunzipped, answers 413, which the
    agent does not retry. The cap is set on this request only, not app-wide:
    /v1/task results go to the DB, not the broker, and must not get its limit.
    """
    limit = MAX_UPLOAD_BYTES
    # Set before the body is read. Werkzeug answers 413 on a Content-Length over
    # it, and stops a chunked body without one there -- silently, so allow one
    # byte more and check the length here to tell "too big" from "cut off".
    request.max_content_length = limit + 1
    raw = request.get_data()  # cached: get_json below reuses it
    if len(raw) > limit:
        raise PayloadTooLargeError(f"Upload exceeds {limit} bytes")
    if request.headers.get("Content-Encoding") != "gzip":
        return request.get_json()
    try:
        return json.loads(_gunzip_capped(raw, limit).decode("utf-8"))
    except (OSError, EOFError, zlib.error, ValueError) as e:
        raise BadRequestError(f"Unreadable gzip JSON body: {e}") from e


class BaseApi(Resource):
    def __init__(self, api=None, *args, **kwargs):
        super().__init__(api, *args, **kwargs)
        self._controller = None
        self

    @staticmethod
    def build_response(data, status_code=200, headers=None) -> tuple:
        body = {
            "data": data,
        }

        lambda_headers = {
            "Content-Type": "application/json",
        }
        if headers is not None:
            lambda_headers.update(**headers)
        return (body, status_code, lambda_headers)

    @property
    def controller(self):
        if not self._controller:
            self._controller = self._get_controller_class()()
        return self._controller

    def _get_controller_class(self):
        raise NotImplementedError


class BaseAuthApi(BaseApi):
    """
    This is base api which helps to validate the token
    """

    decorators = [ErrorCatcher, AuthTokenMiddleware, AuditLogger]
