from pydantic_settings import BaseSettings
from typing import ClassVar, Dict, List
from dotenv import load_dotenv

load_dotenv()


class Settings(BaseSettings):
    COLLECTOR_DB_URL: str
    # Unused here. Optional so the chart can stop mounting the key into this service.
    NUDGEBEE_ENCRYPTION_KEY: str | None = None

    RABBIT_MQ_HOST: str
    RABBIT_MQ_PORT: str
    RABBIT_MQ_USERNAME: str
    RABBIT_MQ_PASSWORD: str

    RABBIT_MQ_EVENT_EXCHANGE: str = "k8s_agent_exchange"
    RABBIT_MQ_EVENT_QUEUE: str = "k8s_agent_events"

    RABBIT_MQ_DISCOVERY_EXCHANGE: str = "k8s_agent_exchange"
    RABBIT_MQ_DISCOVERY_QUEUE: str = "k8s_agent_discovery"

    RABBIT_MQ_KG_UPDATE_EXCHANGE: str = "kg_update_exchange"
    RABBIT_MQ_KG_UPDATE_QUEUE: str = "kg_update"
    # Gates every knowledge-graph update this collector publishes: workload and
    # node deletions, and any per-resource refs. Off unless an environment turns
    # it on, so the graph falls back to its scheduled build.
    KG_UPDATE_NOTIFICATIONS_ENABLED: bool = False

    RABBIT_MQ_EVENT_POST_PROCESS_EXCHANGE: str = "event_post_process_exchange"
    RABBIT_MQ_EVENT_POST_PROCESS_QUEUE: str = "event_post_process"

    REDIS_SERVER_HOST: str
    REDIS_SERVER_PORT: int
    REDIS_USER_NAME: str
    REDIS_USER_PASSWORD: str
    # Bounds every Redis command (seconds), so a connection that stops answering
    # fails the call instead of blocking a worker thread.
    REDIS_SOCKET_TIMEOUT: float = 5.0
    # The legacy full-load discovery lock (db.redis_client): its TTL, and how often
    # the holder renews it while a message runs. Renewal must be well inside the TTL.
    K8S_COLLECTOR_DISCOVERY_LOCK_TTL: int = 600
    K8S_COLLECTOR_DISCOVERY_LOCK_RENEW_INTERVAL: int = 200
    CLICKHOUSE_HOST: str
    CLICKHOUSE_PASSWORD: str
    CLICKHOUSE_USER: str
    CLICKHOUSE_DATABASE: str = "nudgebee"
    CLICKHOUSE_ENABLED: bool = False
    TASK_BATCH_LIMIT: int = 50
    ACTION_API_SERVER_TOKEN: str
    SERVICE_API_SERVER_URL: str = "http://services-server:8000"
    COLLECTOR_MESSAGE_SIZE_THRESHOLD_MB: int = 100
    # Close the agent's open events for a workload once all of its pods are ready
    # again. Off = the agent's findings (crashloop, OOM, ...) have no resolve path
    # at all and stay open until their resource is deleted.
    #
    # DEFAULT ON. It used to carry a known false-close rate; the history is kept here
    # because it explains the shape of the checks in close_events_for_recovered_workloads
    # and why none of them may be dropped.
    #
    # Readiness alone is a single sample and is NOT sound. Discovery is change-driven,
    # so a snapshot lands precisely on the moment a crashlooping pod flips Ready for
    # the few seconds its container runs before dying, and ready_pods == total_pods is
    # therefore observed on nearly every crash cycle. Measured on dev across the 43
    # events this closed while readiness was the only check: 39 of them (91%) were
    # closed within ten minutes of being raised, average lifetime 173 seconds, and 17
    # (40%) had the same alert fire again for the same workload within two hours --
    # i.e. the workload was still broken when we closed its alert. That is the #36550
    # failure mode ("alerts close themselves while the problem is still happening") in
    # a narrower form.
    #
    # It stayed on through that because the alternative is worse for the operator:
    # with it off, the agent's own findings (crashloop, OOM, ...) have NO resolve path
    # at all and stay open until their resource is deleted, so a workload that
    # genuinely recovered keeps a red alert indefinitely. A too-eager close re-fires
    # on the next occurrence; a missing close never corrects itself.
    #
    # Recovery is now evidence over time: all pods ready AND every container running
    # for at least RECOVERY_STABLE_WINDOW (an hour after an OOM kill), read from the
    # stored pod rows. A restart-count delta between snapshots was tried first and did
    # not hold: the Deployment's 1/1 arrives in a request with no pods to compare.
    EVENT_CLOSE_ON_WORKLOAD_RECOVERY: bool = True
    K8S_COLLECTOR_CONSUMER_MAX_WORKERS: int = 2
    K8S_COLLECTOR_CONSUMER_HEARTBEAT: int = 120
    # Drop agent messages whose cloud account is status='disabled' instead of
    # ingesting them. Off = a disabled account's agent keeps its events, discovery
    # snapshots and spend flowing, and each event still runs the full server-side
    # enrichment path (which calls back to that account's agent over the relay).
    # Set false only to rule this gate out while debugging missing ingestion.
    DROP_DISABLED_ACCOUNT_MESSAGES: bool = True
    CORE_DNS_COMPATIBILITY: ClassVar[Dict[str, List[str]]] = {
        "1.33": ["v1.12.2"],
        "1.32": ["v1.11.4"],
        "1.31": [
            "v1.11.4",
            "v1.11.3",
            "v1.11.1",
            "v1.10.1",
        ],
        "1.30": [
            "v1.11.4",
            "v1.11.3",
            "v1.11.1",
            "v1.10.1",
        ],
        "1.29": [
            "v1.11.4",
            "v1.11.3",
            "v1.11.1",
            "v1.10.1",
        ],
        "1.28": [
            "v1.10.1",
            "v1.9.3",
        ],
        "1.27": [
            "v1.10.1",
            "v1.9.3",
        ],
    }

    VPC_CNI_COMPATIBILITY: ClassVar[Dict[str, List[str]]] = {
        "1.31": [
            "v1.19.2",
            "v1.19.0",
            "v1.18.6",
            "v1.18.5",
            "v1.18.4",
            "v1.18.3",
            "v1.18.2",
            "v1.18.1",
            "v1.17.1",
            "v1.16.4",
        ],
        "1.32": ["v1.19.2"],
        "1.30": [
            "v1.19.2",
            "v1.19.0",
            "v1.18.6",
            "v1.18.5",
            "v1.18.4",
            "v1.18.3",
            "v1.18.2",
            "v1.18.1",
            "v1.17.1",
            "v1.16.4",
            "v1.16.0",
        ],
        "1.29": [
            "v1.19.2",
            "v1.19.0",
            "v1.18.6",
            "v1.18.5",
            "v1.18.4",
            "v1.18.3",
            "v1.18.2",
            "v1.18.1",
            "v1.17.1",
            "v1.16.4",
            "v1.16.3",
            "v1.16.2",
            "v1.16.0",
            "v1.15.5",
            "v1.15.4",
            "v1.14.1",
            "v1.13.4",
        ],
        "1.28": [
            "v1.19.2",
            "v1.19.0",
            "v1.18.6",
            "v1.18.5",
            "v1.18.4",
            "v1.18.3",
            "v1.18.2",
            "v1.18.1",
            "v1.17.1",
            "v1.16.4",
            "v1.16.3",
            "v1.16.2",
            "v1.16.0",
            "v1.15.5",
            "v1.15.4",
            "v1.15.3",
            "v1.15.1",
            "v1.15.0",
            "v1.14.1",
            "v1.14.0",
            "v1.13.4",
            "v1.13.3",
        ],
        "1.27": [
            "v1.19.2",
            "v1.19.0",
            "v1.18.6",
            "v1.18.5",
            "v1.18.4",
            "v1.18.3",
            "v1.18.2",
            "v1.18.1",
            "v1.17.1",
            "v1.16.4",
            "v1.16.3",
            "v1.16.2",
            "v1.16.0",
            "v1.15.5",
            "v1.15.4",
            "v1.15.3",
            "v1.15.1",
            "v1.15.0",
            "v1.14.1",
            "v1.14.0",
            "v1.13.4",
            "v1.13.3",
        ],
    }

    EBS_DRIVER_COMPATIBILITY: ClassVar[Dict[str, List[str]]] = {
        "1.30": [
            "v1.39.0",
            "v1.38.1",
            "v1.37.0",
            "v1.36.0",
            "v1.35.0",
            "v1.34.0",
            "v1.33.0",
            "v1.32.0",
            "v1.31.0",
            "v1.30.0",
            "v1.29.1",
            "v1.28.0",
            "v1.27.0",
            "v1.26.1",
        ],
        "1.28": [
            "v1.39.0",
            "v1.38.1",
            "v1.37.0",
            "v1.36.0",
            "v1.35.0",
            "v1.34.0",
            "v1.33.0",
            "v1.32.0",
            "v1.31.0",
            "v1.30.0",
            "v1.29.1",
            "v1.28.0",
            "v1.27.0",
            "v1.26.1",
            "v1.26.0",
            "v1.25.0",
            "v1.24.1",
            "v1.24.0",
            "v1.23.2",
            "v1.23.1",
            "v1.23.0",
            "v1.22.1",
            "v1.22.0",
            "v1.21.0",
            "v1.20.0",
            "v1.19.0",
            "v1.18.0",
            "v1.17.0",
        ],
        "1.32": [
            "v1.39.0",
            "v1.38.1",
            "v1.37.0",
            "v1.36.0",
            "v1.35.0",
            "v1.34.0",
            "v1.33.0",
            "v1.32.0",
            "v1.31.0",
            "v1.30.0",
            "v1.29.1",
        ],
        "1.31": [
            "v1.39.0",
            "v1.38.1",
            "v1.37.0",
            "v1.36.0",
            "v1.35.0",
            "v1.34.0",
            "v1.33.0",
            "v1.32.0",
            "v1.31.0",
            "v1.30.0",
            "v1.29.1",
        ],
        "1.29": [
            "v1.39.0",
            "v1.38.1",
            "v1.37.0",
            "v1.36.0",
            "v1.35.0",
            "v1.34.0",
            "v1.33.0",
            "v1.32.0",
            "v1.31.0",
            "v1.30.0",
            "v1.29.1",
            "v1.28.0",
            "v1.27.0",
            "v1.26.1",
            "v1.26.0",
            "v1.25.0",
            "v1.24.1",
            "v1.24.0",
            "v1.23.2",
            "v1.23.1",
            "v1.23.0",
            "v1.22.1",
            "v1.22.0",
            "v1.21.0",
            "v1.20.0",
        ],
        "1.27": [
            "v1.39.0",
            "v1.38.1",
            "v1.37.0",
            "v1.36.0",
            "v1.35.0",
            "v1.34.0",
            "v1.33.0",
            "v1.32.0",
            "v1.31.0",
            "v1.30.0",
            "v1.29.1",
            "v1.28.0",
            "v1.27.0",
            "v1.26.1",
            "v1.26.0",
            "v1.25.0",
            "v1.24.1",
            "v1.24.0",
            "v1.23.2",
            "v1.23.1",
            "v1.23.0",
            "v1.22.1",
            "v1.22.0",
            "v1.21.0",
            "v1.20.0",
            "v1.19.0",
            "v1.18.0",
            "v1.17.0",
            "v1.16.1",
            "v1.16.0",
            "v1.15.1",
            "v1.15.0",
            "v1.14.1",
            "v1.14.0",
            "v1.13.0",
            "v1.12.1",
            "v1.11.5",
        ],
    }


Configs = Settings()
