import base64
import binascii
import hmac
import json
import logging
from datetime import datetime

from flask import request
from kombu.exceptions import OperationalError
from werkzeug.exceptions import HTTPException

from config import Configs
from db import clickhouse
from exception.collector_exceptions import (
    BadRequestError,
    InternalServerError,
    ServiceUnavailableError,
    UnauthorizedError,
)
from controllers.base import BaseController, CredCache
from middleware.utils import validate_key

INVALID_SECRET = "Invalid secret"

# Internal server-to-server auth. The api-server OpenCost-spend-sync cron drives
# ingestion on behalf of every K8s account, so it cannot present a per-agent
# Basic credential. Instead it sends the shared ACTION_API_SERVER_TOKEN (the same
# token the collector uses to call api-server) plus the target account id, and we
# resolve tenant/agent from the agent row. Header names are an internal contract
# between api-server and this collector.
INTERNAL_TOKEN_HEADER = "X-ACTION-TOKEN"
INTERNAL_ACCOUNT_HEADER = "X-NB-Account-Id"

cred_cache = CredCache()


def _caller() -> str:
    """Who is failing auth, for logs. Without this an auth failure names nobody."""
    return f"{request.remote_addr} {request.method} {request.path}"


# Request headers whose values the audit log keeps. Every other header is
# recorded by name with its value redacted: a denylist missed the internal
# X-ACTION-TOKEN, which api-server sends on every OpenCost sync, and any header
# a client adds later could carry a credential too.
AUDIT_HEADER_ALLOWLIST = frozenset(
    {
        "accept",
        "accept-encoding",
        "content-encoding",
        "content-length",
        "content-type",
        "host",
        "user-agent",
        "x-forwarded-for",
        "x-forwarded-proto",
        "x-nb-account-id",
        "x-real-ip",
        "x-request-id",
    }
)
REDACTED_HEADER_VALUE = "[redacted]"


def audit_headers(headers) -> dict:
    """The request headers as the audit log stores them: allowlisted values kept,
    every other value replaced, names always kept."""
    return {k: (v if k.lower() in AUDIT_HEADER_ALLOWLIST else REDACTED_HEADER_VALUE) for k, v in headers.items()}


class AuditLogger(BaseController):
    def __init__(self, func):
        super().__init__()
        self.func = func

    def __call__(self, *args, **kwargs):
        try:
            request_start_time = datetime.utcnow()
            response = None
            status_code = 200
            try:
                response = self.func(*args, **kwargs)
            except HTTPException as e:
                status_code = e.code
                raise e
            except Exception as e:
                status_code = 500
                raise e
            finally:
                # Log the incoming request to the audit table
                log_entry = {
                    "method": request.method,
                    "url": request.path,
                    "headers": json.dumps(audit_headers(request.headers)),
                    "client_ip": request.remote_addr,
                    "agent_id": request.agent_id if hasattr(request, "agent_id") else "",
                    "cloud_account_id": request.cloud_account_id if hasattr(request, "cloud_account_id") else "",
                }
                # Record the end time of the request
                request_end_time = datetime.utcnow()
                request_time = int((request_end_time - request_start_time).total_seconds())
                # Update the log entry with response information and request time
                log_entry["time_taken"] = request_time
                if response and len(response) > 0:
                    status_code = response[1]
                log_entry["status_code"] = status_code
                clickhouse.insert_data("agent_audit_log", [log_entry])
            return response
        except HTTPException as e:
            # A 401/400 is the client being wrong, not this service failing.
            # Logging every one at ERROR with a full traceback made agent auth
            # failures 99.8% of this service's ERROR volume (404k lines / 7d)
            # while saying nothing about who was calling. 5xx keeps the traceback.
            #
            # 503 is grouped with them: it only comes from ErrorCatcher when a
            # dependency is unreachable, which is already logged there with the
            # underlying error. A traceback of our own middleware frames adds
            # nothing, and this fires once per in-flight request for as long as
            # the dependency is down.
            if e.code and (e.code < 500 or e.code == 503):
                logging.warning(
                    "%s %s from %s -> %s",
                    request.method,
                    request.path,
                    request.remote_addr,
                    e.code,
                )
            else:
                logging.exception("Failed to handle")
            raise e
        except Exception as e:
            logging.exception("Failed to handle")
            raise e


class AuthTokenMiddleware(BaseController):
    def __init__(self, func):
        super().__init__()
        self.func = func

    def get_secret_from_db(self, key):
        with self.postgres_connection() as conn:
            with conn.cursor() as cursor:
                # Use parameterized query to prevent SQL injection (key comes from user input)
                cursor.execute(
                    "select cloud_account_id,tenant,id,access_secret_v2 from agent where type = 'k8s' "
                    "and access_key = %s",
                    (key,),
                )
                resp = cursor.fetchone()
        if resp:
            return {
                "id": resp[0],
                "tenant": resp[1],
                "agent_id": resp[2],
                "access_secret_v2": resp[3],
            }
        else:
            logging.warning(
                "Agent auth failed: no matching k8s agent (%s)",
                _caller(),
            )
            raise UnauthorizedError("Invalid key")

    def get_agent_by_account_id(self, account_id):
        with self.postgres_connection() as conn:
            with conn.cursor() as cursor:
                cursor.execute(
                    "select cloud_account_id,tenant,id from agent where type = 'k8s' and cloud_account_id = %s",
                    (account_id,),
                )
                resp = cursor.fetchone()
        if resp:
            return {"id": resp[0], "tenant": resp[1], "agent_id": resp[2]}
        raise UnauthorizedError("Invalid account id")

    def authenticate_internal(self) -> bool:
        """Server-to-server auth for the api-server OpenCost-spend-sync cron.

        Returns True when the request carried a valid internal token (and request
        scope has been populated); False when no internal token was present so the
        caller falls back to per-agent Basic auth. A present-but-invalid token
        raises rather than falling through, so a bad internal call can't be retried
        as Basic auth.
        """
        token = request.headers.get(INTERNAL_TOKEN_HEADER)
        if not token:
            return False
        # Fail closed if the shared token is unconfigured — otherwise an empty
        # header would match an empty config and bypass auth.
        if not Configs.ACTION_API_SERVER_TOKEN or not hmac.compare_digest(token, Configs.ACTION_API_SERVER_TOKEN):
            raise UnauthorizedError(INVALID_SECRET)
        account_id = request.headers.get(INTERNAL_ACCOUNT_HEADER)
        if not account_id:
            raise BadRequestError(f"{INTERNAL_ACCOUNT_HEADER} header missing")
        agent = self.get_agent_by_account_id(account_id)
        request.cloud_account_id = agent["id"]
        request.tenant = agent["tenant"]
        request.agent_id = agent["agent_id"]
        return True

    def __call__(self, *args, **kwargs):
        if self.authenticate_internal():
            return self.func(*args, **kwargs)

        if not request.headers.get("Authorization"):
            raise BadRequestError("Authorization header missing")

        api_secret = request.headers.get("Authorization")
        # removeprefix, NOT lstrip: str.lstrip(chars) strips a character SET, so
        # lstrip("Basic ") ate any leading B/a/s/i/c/space from the credential
        # itself. Five of those are in the base64 alphabet, so roughly 1 in 13
        # agents enrolled with a credential that silently lost its first
        # character and could never authenticate -- while the relay, which parses
        # independently, accepted the same credential and reported the agent
        # CONNECTED. Confirmed live: the same credential returned 401, and 200
        # when prefixed with a byte lstrip would not eat.
        # .strip() first so a header with leading whitespace still matches the
        # prefix -- the old lstrip tolerated that because space was in its set.
        api_secret = api_secret.strip().removeprefix("Basic ").strip()
        try:
            # Decode the base64-encoded credentials
            try:
                decoded_credentials = base64.b64decode(api_secret).decode("utf-8")
                # Split on the first colon only — the secret itself may contain colons
                # (e.g. base64url tokens), and splitting on every colon raises ValueError.
                key, api_secret = decoded_credentials.split(":", 1)
            except (ValueError, binascii.Error, UnicodeDecodeError):
                logging.warning("Agent auth failed: malformed credentials (%s)", _caller())
                raise UnauthorizedError(INVALID_SECRET)

            if key is None or api_secret is None:
                raise BadRequestError("Invalid cred format provided")

            value = cred_cache.get_if_fresh(key)
            if value is None:
                value = self.get_secret_from_db(key)
                cred_cache.save_value(key=key, value=value)
            if not value:
                raise UnauthorizedError(INVALID_SECRET)
            # v2 bcrypt is the only supported path — legacy v1 AES was
            # removed in B3 after DB confirmed no active agents on it.
            access_secret_v2 = value.get("access_secret_v2") or ""
            if not access_secret_v2:
                logging.warning(
                    "Agent auth failed: agent %s has no access_secret_v2 (%s)",
                    value.get("agent_id"),
                    _caller(),
                )
                raise UnauthorizedError(INVALID_SECRET)
            if not validate_key(api_secret, access_secret_v2):
                logging.warning(
                    "Agent auth failed: secret mismatch for agent %s (%s)",
                    value.get("agent_id"),
                    _caller(),
                )
                raise UnauthorizedError(INVALID_SECRET)

            # add global attributes which can be accessed in the requests
            request.cloud_account_id = value["id"]
            request.tenant = value["tenant"]
            request.agent_id = value["agent_id"]
        except UnauthorizedError:
            raise
        except Exception:
            # Log the real cause before flattening it. Every auth failure used to
            # surface as "Invalid secret" regardless of what actually went wrong --
            # a malformed header, a decode error, a database outage -- which is why
            # the lstrip bug above went unnoticed: operators saw "Invalid secret"
            # for credentials that were provably correct. The response is
            # unchanged; only the server-side log gains the reason.
            logging.exception("agent auth failed while parsing or verifying credentials")
            raise UnauthorizedError(INVALID_SECRET)
        return self.func(*args, **kwargs)


class ErrorCatcher(BaseController):
    def __init__(self, func):
        super().__init__()
        self.func = func

    def __call__(self, *args, **kwargs):
        try:
            func_return = self.func(*args, **kwargs)
        except HTTPException as exc:
            logging.warning(exc)
            raise exc
        except OperationalError as e:
            # Every ingestion endpoint publishes to RabbitMQ inline, so a broker
            # that is down or mid-reschedule surfaces here. Answering 500
            # "Something went wrong" pointed the on-call at this service and
            # told the agent nothing; 503 says "not me, come back". The agent
            # retries this with backoff -- a 500 it just drops.
            logging.warning("message broker unavailable: %s", e)
            raise ServiceUnavailableError("Message broker unavailable, retry later")
        except Exception as e:
            logging.exception(e)
            raise InternalServerError("Something went wrong")
        return func_return
