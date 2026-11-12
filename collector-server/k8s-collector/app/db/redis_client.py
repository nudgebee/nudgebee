"""
Redis client for distributed per-account locking in k8s-collector.

Prevents concurrent processing of discovery messages for the same cloud_account_id,
which causes PostgreSQL deadlocks on cloud_resourses INSERT ... ON CONFLICT.

Every lock holder also holds a process-local threading.Lock for the account, so
when Redis is unavailable (at acquire, or mid-run) messages on the same pod still
run one at a time. The local lock does not reach other pods: while Redis is down,
two pods can each run a message for the same account.
"""

import logging
import threading
import time
import uuid
from contextlib import contextmanager

import redis

logger = logging.getLogger(__name__)

_client = None
_client_lock = threading.Lock()
_fallback_locks: dict[str, threading.Lock] = {}
_fallback_registry_lock = threading.Lock()
# The lock the current worker thread holds, for ensure_discovery_lock_held.
_held = threading.local()

LOCK_PREFIX = "k8s-collector:discovery-lock:"
LOCK_TTL = 600  # 10 min safety TTL (if process crashes); renewed while held
LOCK_RENEW_INTERVAL = 200  # renew well inside the TTL
LOCK_WAIT_TIMEOUT = 300  # 5 min max wait for another holder
LOCK_POLL_INTERVAL = 1  # 1 sec between retries
# How long acquisition keeps retrying Redis errors before it falls back to the
# local lock. Long enough to ride out a restart or "LOADING", short enough that
# a Redis outage does not hold every message for LOCK_WAIT_TIMEOUT.
REDIS_DOWN_GRACE = 30
RENEW_RETRY_INTERVAL = 5  # retry a failed renewal this often
# Bounds every command, so a connection that stops answering fails instead of
# blocking the worker thread.
REDIS_SOCKET_TIMEOUT = 5

CLEANUP_TS_PREFIX = "k8s-collector:cleanup-ts:"
CLEANUP_MIN_INTERVAL = 60  # Skip cleanup if one ran within this many seconds

# Lua script: atomic release only if we own the lock (token matches)
RELEASE_SCRIPT = """
if redis.call("get", KEYS[1]) == ARGV[1] then
    return redis.call("del", KEYS[1])
end
return 0
"""

# Lua script: extend the TTL only if we still own the lock, so a holder never
# revives a lock that expired and was taken by another worker.
RENEW_SCRIPT = """
if redis.call("get", KEYS[1]) == ARGV[1] then
    return redis.call("pexpire", KEYS[1], ARGV[2])
end
return 0
"""


class DiscoveryLockLost(Exception):
    """The account's lock now belongs to another worker (or expired and is gone)."""


def get_redis_client(
    host: str, port: int, username: str, password: str, socket_timeout: float = REDIS_SOCKET_TIMEOUT
) -> redis.Redis | None:
    """Lazy singleton Redis client. Returns None if connection fails."""
    global _client
    if _client is not None:
        return _client
    with _client_lock:
        if _client is not None:
            return _client
        try:
            client = redis.Redis(
                host=host,
                port=port,
                username=username,
                password=password,
                socket_connect_timeout=5,
                socket_timeout=socket_timeout,
                socket_keepalive=True,
                # Ping a pooled connection idle this long before using it, so a
                # dead one is replaced instead of failing the next lock command.
                health_check_interval=30,
            )
            client.ping()
            _client = client
            logger.info("Redis connected: %s:%s", host, port)
            return _client
        except Exception:
            logger.warning("Redis unavailable, distributed locks disabled", exc_info=True)
            return None


def _client_for(redis_config) -> redis.Redis | None:
    return get_redis_client(
        redis_config.REDIS_SERVER_HOST,
        redis_config.REDIS_SERVER_PORT,
        redis_config.REDIS_USER_NAME,
        redis_config.REDIS_USER_PASSWORD,
        socket_timeout=_setting(redis_config, "REDIS_SOCKET_TIMEOUT", REDIS_SOCKET_TIMEOUT),
    )


def _setting(redis_config, name: str, default: float) -> float:
    """A numeric setting from Configs, or the module default when it is unset."""
    value = getattr(redis_config, name, None)
    return value if isinstance(value, (int, float)) and not isinstance(value, bool) and value > 0 else default


class _Renewer:
    """Keeps a held lock's TTL fresh in a background thread until stopped.

    Sets ``lost`` when a renewal finds the lock is no longer ours. A renewal that
    fails because Redis is unreachable is retried: the local lock still serializes
    this pod, and once Redis answers again the next renewal says whether the lock
    survived.
    """

    def __init__(self, client, key: str, token: str, account_id: str, ttl: float, interval: float):
        self._client = client
        self._key = key
        self._token = token
        self._account_id = account_id
        self.account_id = account_id
        self._ttl_ms = int(ttl * 1000)
        self._interval = interval
        self._stop = threading.Event()
        self.lost = threading.Event()
        self._thread = threading.Thread(target=self._run, name=f"discovery-lock-renew-{account_id}", daemon=True)

    def start(self) -> "_Renewer":
        self._thread.start()
        return self

    def stop(self) -> None:
        self._stop.set()
        self._thread.join(timeout=REDIS_SOCKET_TIMEOUT + 1)

    def _run(self) -> None:
        wait = self._interval
        failing = False
        while not self._stop.wait(wait):
            try:
                renewed = self._client.eval(RENEW_SCRIPT, 1, self._key, self._token, self._ttl_ms)
            except Exception as exc:
                if not failing:
                    logger.warning("Redis error renewing discovery lock for %s, retrying: %s", self._account_id, exc)
                failing = True
                wait = RENEW_RETRY_INTERVAL
                continue
            if not renewed:
                logger.error("Discovery lock for %s was lost before release; stopping", self._account_id)
                self.lost.set()
                return
            if failing:
                logger.info("Renewed discovery lock for %s after Redis errors", self._account_id)
            failing = False
            wait = self._interval


def ensure_discovery_lock_held() -> None:
    """Raise DiscoveryLockLost if this thread's discovery lock has passed to another
    worker. Call before a step that must not run concurrently for the account. A
    no-op when the thread holds no lock, or only the local one."""
    renewer = getattr(_held, "renewer", None)
    if renewer is not None and renewer.lost.is_set():
        logger.error(
            "Discovery lock for %s lost; stopping the legacy full load (the agent re-sends it)", renewer.account_id
        )
        raise DiscoveryLockLost(f"discovery lock for account {renewer.account_id} was lost")


@contextmanager
def acquire_discovery_lock(account_id: str, redis_config):
    """Acquire the per-account lock. Blocks until available or timeout.

    Takes the process-local lock first, then the Redis lock, and renews the Redis
    lock while the caller runs. If Redis stays unreachable for REDIS_DOWN_GRACE,
    the caller runs under the local lock alone.
    """
    deadline = time.monotonic() + LOCK_WAIT_TIMEOUT
    local = _local_lock(account_id)
    if not local.acquire(timeout=LOCK_WAIT_TIMEOUT):
        raise TimeoutError(
            f"Could not acquire local discovery lock for account {account_id} within {LOCK_WAIT_TIMEOUT}s"
        )
    try:
        client = _client_for(redis_config)
        if client is None:
            yield
            return

        ttl = _setting(redis_config, "K8S_COLLECTOR_DISCOVERY_LOCK_TTL", LOCK_TTL)
        interval = _setting(redis_config, "K8S_COLLECTOR_DISCOVERY_LOCK_RENEW_INTERVAL", LOCK_RENEW_INTERVAL)
        if interval >= ttl:
            interval = ttl / 3
        key = LOCK_PREFIX + account_id
        token = str(uuid.uuid4())

        if not _acquire_redis_lock(client, key, token, account_id, ttl, deadline):
            yield
            return

        logger.debug("Acquired discovery lock for account %s", account_id)
        renewer = _Renewer(client, key, token, account_id, ttl, interval).start()
        _held.renewer = renewer
        try:
            yield
        finally:
            _held.renewer = None
            renewer.stop()
            try:
                client.eval(RELEASE_SCRIPT, 1, key, token)
            except Exception:
                logger.warning("Failed to release discovery lock for account %s", account_id, exc_info=True)
    finally:
        local.release()


def _acquire_redis_lock(client, key: str, token: str, account_id: str, ttl: float, deadline: float) -> bool:
    """SET NX the lock, waiting for another holder until deadline.

    Returns True once it holds the lock, False when Redis has been unreachable for
    REDIS_DOWN_GRACE (the caller falls back to the local lock), and raises
    TimeoutError when another holder keeps it past the deadline.
    """
    down_since = None
    # A SET that errored may still have been applied. Until a check shows the key
    # is not ours, a SET NX that finds the key taken may be finding our own lock.
    maybe_applied = False
    while True:
        try:
            if client.set(key, token, nx=True, ex=int(ttl)):
                return True
            down_since = None
            if maybe_applied and _owns(client, key, token):
                return True
        except (redis.ConnectionError, redis.TimeoutError) as exc:
            # Ask whether the key is ours before retrying, so we never wait on
            # our own lock.
            maybe_applied = True
            if _owns(client, key, token):
                return True
            now = time.monotonic()
            if down_since is None:
                down_since = now
            if now - down_since >= REDIS_DOWN_GRACE:
                logger.warning(
                    "Redis unreachable for %ss acquiring discovery lock for %s; continuing under the local lock: %s",
                    REDIS_DOWN_GRACE,
                    account_id,
                    exc,
                )
                # Do not leave a possibly applied SET holding the account for a TTL.
                _release_if_owned(client, key, token, account_id)
                return False
            logger.warning("Redis error acquiring discovery lock for %s, retrying: %s", account_id, exc)

        if time.monotonic() >= deadline:
            raise TimeoutError(f"Could not acquire discovery lock for account {account_id} within {LOCK_WAIT_TIMEOUT}s")
        time.sleep(LOCK_POLL_INTERVAL)


def _release_if_owned(client, key: str, token: str, account_id: str) -> None:
    """Delete key if it holds token. Best effort: on error the key expires via its TTL."""
    try:
        client.eval(RELEASE_SCRIPT, 1, key, token)
    except Exception:
        logger.debug("Could not clear a possibly applied discovery lock for %s", account_id, exc_info=True)


def _owns(client, key: str, token: str) -> bool:
    try:
        value = client.get(key)
    except Exception:
        return False
    if isinstance(value, bytes):
        value = value.decode()
    return bool(value == token)


def should_skip_cleanup(account_id: str, resource_type: str, redis_config) -> bool:
    """Return True if cleanup for this account+type ran recently and should be skipped.

    Prevents redundant cleanup runs when the queue is backlogged with multiple
    "last batch" messages for the same account. The upsert path still runs —
    only the expensive cleanup (handle_active_resources_deletion) is skipped.
    """
    client = _client_for(redis_config)
    if client is None:
        return False  # Can't check — always run cleanup

    key = f"{CLEANUP_TS_PREFIX}{account_id}:{resource_type}"
    try:
        last_ts = client.get(key)
        if last_ts is not None:
            elapsed = time.time() - float(last_ts)
            if elapsed < CLEANUP_MIN_INTERVAL:
                logger.info(
                    "Skipping cleanup for %s/%s — last ran %.0fs ago (min interval %ds)",
                    account_id,
                    resource_type,
                    elapsed,
                    CLEANUP_MIN_INTERVAL,
                )
                return True
    except Exception:
        logger.debug("Failed to check cleanup timestamp, will run cleanup", exc_info=True)
    return False


def record_cleanup_done(account_id: str, resource_type: str, redis_config) -> None:
    """Record that cleanup completed for this account+type."""
    client = _client_for(redis_config)
    if client is None:
        return

    key = f"{CLEANUP_TS_PREFIX}{account_id}:{resource_type}"
    try:
        client.set(key, str(time.time()), ex=CLEANUP_MIN_INTERVAL * 2)
    except Exception:
        logger.debug("Failed to record cleanup timestamp", exc_info=True)


def _local_lock(account_id: str) -> threading.Lock:
    """The process-local lock for an account, held alongside the Redis lock."""
    lock = _fallback_locks.get(account_id)
    if lock is None:
        with _fallback_registry_lock:
            if account_id not in _fallback_locks:
                _fallback_locks[account_id] = threading.Lock()
            lock = _fallback_locks[account_id]
    return lock
