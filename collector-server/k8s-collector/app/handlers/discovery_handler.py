import json
import logging
import threading
import uuid
from dataclasses import asdict
from datetime import datetime, timedelta, timezone
from typing import Dict, Any, List, Optional

from apis.model.namespace_details import NamespaceDetails
from apis.model.node_details import NodeDetails
from apis.model.pod_details import PodDetails
from apis.model.workload_details import WorkloadDetails
from config import Configs
from db import database, clickhouse
from db.redis_client import acquire_discovery_lock, record_cleanup_done, should_skip_cleanup
from handlers.batch_reconcile import (
    claim_reconcile,
    gc_superseded_active_resources,
    record_batch_progress,
    snapshot_started_at,
)
from handlers.alert_rules_handler import handle_alert_rules
from handlers.kg_update import deletion_scope, record_deleted_nodes, record_deleted_workloads
from psycopg2 import extras
from utils.datetime_utils import utc_from_epoch_millis
from utils.k8s_config_redaction import redact_k8s_config

# Resource version condition: update only if incoming version >= existing version.
# Used as a WHERE clause on DO UPDATE so the condition is evaluated once per row,
# not once per column. If false, the row is not updated at all.


def _version_where(table_name: str) -> str:
    """Build a WHERE clause for ON CONFLICT DO UPDATE that skips stale updates.

    Also refuses to bring a deleted resource back with state from before its
    deletion. A tombstone records `deleted_resource_version` (and `deleted_uid`)
    in meta (see _apply_tombstones). A snapshot listed just before the delete
    carries that same resource_version, so `>=` alone would let it reactivate
    the row until the next snapshot. A same-name recreation (StatefulSet pod) has a higher
    version and a new uid, so it passes. A successful upsert replaces meta,
    which clears both markers.
    """
    t = table_name
    resurrects_deleted = (
        f"COALESCE({t}.is_active IS FALSE AND ("
        f"(EXCLUDED.meta->>'uid' IS NOT NULL AND EXCLUDED.meta->>'uid' = {t}.meta->>'deleted_uid') "
        f"OR (EXCLUDED.meta->>'resource_version' IS NOT NULL AND {t}.meta->>'deleted_resource_version' IS NOT NULL "
        f"AND (EXCLUDED.meta->>'resource_version')::bigint <= ({t}.meta->>'deleted_resource_version')::bigint)"
        f"), false)"
    )
    return (
        f"((EXCLUDED.meta->>'resource_version' IS NOT NULL AND {t}.meta->>'resource_version' IS NOT NULL AND "
        f" (EXCLUDED.meta->>'resource_version')::bigint >= ({t}.meta->>'resource_version')::bigint) "
        f"OR (EXCLUDED.meta->>'resource_version' IS NOT NULL AND {t}.meta->>'resource_version' IS NULL) "
        f"OR (EXCLUDED.meta->>'resource_version' IS NULL AND {t}.meta->>'resource_version' IS NULL)) "
        f"AND NOT {resurrects_deleted}"
    )


# Never SET a column of a cloud_resourses unique index (id, account,
# external_resource_id, resourse_id, type, region, service_name). Naming one makes
# ON CONFLICT lock the existing row FOR UPDATE even when the value is unchanged,
# which blocks the FOR KEY SHARE that every foreign-key insert into
# cloud_resource_metrics / spends takes, and the two deadlock. resourse_id needs
# no update anyway: external_resource_id is a uuid5 of it plus the account.
resources_on_conflict = (
    "ON CONFLICT(account,external_resource_id) DO UPDATE SET "
    "last_seen = EXCLUDED.last_seen, "
    "meta = EXCLUDED.meta, "
    "is_active = EXCLUDED.is_active, "
    "tags = EXCLUDED.tags, "
    "first_seen = EXCLUDED.first_seen, "
    "status = EXCLUDED.status "
    f"WHERE {_version_where('cloud_resourses')}"
)

pods_on_conflict = (
    "ON CONFLICT(cloud_account_id,tenant_id,cloud_resource_id) DO UPDATE SET "
    "last_seen = EXCLUDED.last_seen, "
    "meta = EXCLUDED.meta, "
    "is_active = EXCLUDED.is_active, "
    "labels = EXCLUDED.labels, "
    "restart_count = EXCLUDED.restart_count, "
    "node_name = EXCLUDED.node_name, "
    "creation_time = EXCLUDED.creation_time, "
    "workload_type = EXCLUDED.workload_type, "
    "workload_name = EXCLUDED.workload_name, "
    "status = EXCLUDED.status, "
    "container_status = EXCLUDED.container_status, "
    "namespace = EXCLUDED.namespace "
    f"WHERE {_version_where('k8s_pods')}"
)

workload_on_conflict = (
    "ON CONFLICT(cloud_account_id,tenant_id,cloud_resource_id) DO UPDATE SET "
    "last_seen = EXCLUDED.last_seen, "
    "meta = EXCLUDED.meta, "
    "is_active = EXCLUDED.is_active, "
    "labels = EXCLUDED.labels, "
    "total_pods = EXCLUDED.total_pods, "
    "ready_pods = EXCLUDED.ready_pods, "
    "creation_time = EXCLUDED.creation_time "
    f"WHERE {_version_where('k8s_workloads')}"
)

nodes_on_conflict = (
    "ON CONFLICT(cloud_account_id,tenant_id,cloud_resource_id) DO UPDATE SET "
    "labels = EXCLUDED.labels, "
    "meta = EXCLUDED.meta, "
    "node_flavor = EXCLUDED.node_flavor, "
    "node_region = EXCLUDED.node_region, "
    "node_type = EXCLUDED.node_type, "
    "node_zone = EXCLUDED.node_zone, "
    "node_creation_time = EXCLUDED.node_creation_time, "
    "is_active = EXCLUDED.is_active, "
    "conditions = EXCLUDED.conditions, "
    "taints = EXCLUDED.taints, "
    "cost = EXCLUDED.cost "
    f"WHERE {_version_where('k8s_nodes')}"
)

namespace_on_conflict = (
    "ON CONFLICT(tenant_id,name,cloud_account_id) DO UPDATE set "
    "is_active = EXCLUDED.is_active, "
    "workload_count = EXCLUDED.workload_count, "
    "pod_count = EXCLUDED.pod_count, "
    "creation_time = EXCLUDED.creation_time "
)

metrics_on_conflict = "ON CONFLICT(metric,cloud_resource_id,timestamp) DO UPDATE SET value = (EXCLUDED.value)"


def _safe_insert_cloud_resources(resources, on_conflict):
    """Insert cloud_resourses with fallback for constraint violations.

    cloud_resourses has three constraints:
    1. PK (id) - primary key
    2. (account, external_resource_id) - handled by ON CONFLICT
    3. (account, resourse_id, type, region, service_name) - secondary unique

    When PK or the secondary constraint fires, we fall back to row-by-row upsert.
    """
    try:
        database.insert_data("cloud_resourses", resources, on_conflict=on_conflict)
    except Exception as e:
        err_str = str(e)
        if "cloud_resourses_pkey" in err_str or "cloud_resourses_account_resourse_service_type_region_key" in err_str:
            constraint = "PK" if "cloud_resourses_pkey" in err_str else "secondary"
            logging.warning(
                "%s constraint hit on cloud_resourses, falling back to row-by-row upsert (%d resources)",
                constraint,
                len(resources),
            )
            for resource in resources:
                try:
                    database.run_query(
                        "DELETE FROM cloud_resourses WHERE account = %s AND resourse_id = %s "
                        "AND type = %s AND region = %s AND service_name = %s "
                        "AND external_resource_id != %s",
                        [
                            resource["account"],
                            resource["resourse_id"],
                            resource["type"],
                            resource["region"],
                            resource["service_name"],
                            resource["external_resource_id"],
                        ],
                    )
                    database.insert_data("cloud_resourses", [resource], on_conflict=on_conflict)
                except Exception:
                    logging.exception("Failed to upsert cloud_resourses resource %s", resource.get("id"))
        else:
            raise


def _collect_replicaset_owners(data):
    """Map (namespace, replicaset_name) -> (owner_name, owner_kind) from the
    batch's own ReplicaSet entries. ReplicaSets are skipped as resources, but
    their ownerReferences name the real controller (Deployment or Rollout) —
    exactly what pods whose owner stops at the RS need."""
    owners = {}
    for k8s_data in data:
        if not (k8s_data.get("type") and k8s_data.get("type").lower() == "replicaset"):
            continue
        rs_owner = (k8s_data.get("config") or {}).get("owner") or []
        if rs_owner and rs_owner[0] is not None and rs_owner[0].get("name"):
            owners[(k8s_data.get("namespace") or "", k8s_data.get("name") or "")] = (
                rs_owner[0].get("name") or "",
                rs_owner[0].get("kind") or "",
            )
    return owners


def _resolve_pod_owner(k8s_data, rs_owners):
    """Resolve a pod's owner past an intermediate ReplicaSet.

    The agent reports the pod's direct ownerReference; ~7% of pods arrive
    still naming the RS ("postgres-78d9cffd68"), which fragments every
    consumer keyed on workload_name. Tier 1: the batch's RS entries carry the
    true controller (name AND kind — Rollouts stay Rollouts). Tier 2: strip
    the pod-template-hash label suffix — set by the controller itself, so the
    strip is exact, not a guess; kind defaults to Deployment (the only
    mislabel risk is a Rollout RS split across batches, rare and cosmetic).
    """
    config_owner = (k8s_data.get("config") or {}).get("owner") or []
    if not (config_owner and len(config_owner) > 0 and config_owner[0] is not None):
        return None, None
    owner_name = config_owner[0].get("name") or ""
    owner_kind = config_owner[0].get("kind") or ""
    if owner_kind.lower() != "replicaset" or not owner_name:
        return owner_name, owner_kind
    mapped = rs_owners.get((k8s_data.get("namespace") or "", owner_name))
    if mapped and mapped[0]:
        return mapped
    template_hash = ((k8s_data.get("config") or {}).get("labels") or {}).get("pod-template-hash") or ""
    if template_hash and owner_name.endswith("-" + template_hash):
        return owner_name[: -(len(template_hash) + 1)], "Deployment"
    return owner_name, owner_kind


def _deduplicate_workloads_by_identity(workloads):
    """Deduplicate workloads by (cloud_account_id, namespace, name, kind), keeping last occurrence."""
    unique = {}
    for w in workloads:
        key = (w.cloud_account_id, w.namespace, w.name, w.kind)
        unique[key] = w
    return list(unique.values())


def _clean_stale_workloads(cloud_account_id, tenant_id, workloads):
    """Delete stale rows that would conflict on secondary unique constraint
    (cloud_account_id, namespace, name, kind) but have a different cloud_resource_id.

    Uses a single batch query instead of per-workload DELETE.
    """
    if not workloads:
        return

    # Build a VALUES list of (namespace, name, kind, cloud_resource_id) tuples
    # and delete any row matching identity but with a different cloud_resource_id.
    values_params = []
    placeholders = []
    for w in workloads:
        placeholders.append("(%s, %s, %s, %s)")
        values_params.extend([w.namespace, w.name, w.kind, str(w.cloud_resource_id)])

    query = database.ordered_delete(
        "k8s_workloads",
        "cloud_account_id = %s AND tenant_id = %s AND EXISTS (SELECT 1 FROM (VALUES "
        + ", ".join(placeholders)
        + ") AS v(namespace, name, kind, resource_id) "
        "WHERE k8s_workloads.namespace = v.namespace AND k8s_workloads.name = v.name "
        "AND k8s_workloads.kind = v.kind AND k8s_workloads.cloud_resource_id != v.resource_id::uuid)",
    )
    params = [cloud_account_id, tenant_id] + values_params
    database.run_query(query, params)


def generate_uuid_from_string(my_string: str) -> str:
    namespace = uuid.NAMESPACE_URL
    my_uuid = uuid.uuid5(namespace, my_string)
    return str(my_uuid)


# A deleted:true item ("tombstone") from the agent, as rows for jsonb_to_recordset.
# Discovery messages for one account are applied concurrently and retried out of
# order, so a tombstone can arrive after newer state for the same row id (a pod
# recreated under the same name), or before the first state of that row (a pod
# created and deleted within seconds).
_TOMBSTONES = "jsonb_to_recordset(%s::jsonb) AS d(tomb_id text, tomb_rv bigint, tomb_uid text)"


def _tombstone(_id: str, k8s_data: Dict[str, Any]) -> Dict[str, Any]:
    """The row id, resource_version and uid of one tombstone. A version that is
    not an integer is treated as absent, like an agent that sends none."""
    rv = k8s_data.get("resource_version")
    try:
        rv = int(rv) if rv not in (None, "") else None
    except (TypeError, ValueError):
        rv = None
    return {"tomb_id": _id, "tomb_rv": rv, "tomb_uid": k8s_data.get("uid") or None}


def _newer_tombstone(current: Optional[Dict[str, Any]], candidate: Dict[str, Any]) -> bool:
    """Whether `candidate` should replace `current` for the same id in one batch:
    the higher resource_version wins, so the result does not depend on item order."""
    if current is None:
        return True
    return (candidate["tomb_rv"] or -1) >= (current["tomb_rv"] or -1)


def _tombstone_rows(ids, tombstones) -> str:
    """JSON rows for _TOMBSTONES, one per id. An id with no tombstone details is
    applied unconditionally, which is the behaviour for agents that send neither
    resource_version nor uid."""
    tombstones = tombstones or {}
    return json.dumps([tombstones.get(i) or {"tomb_id": i, "tomb_rv": None, "tomb_uid": None} for i in ids])


def _tombstone_is_stale(meta: str) -> str:
    """SQL, true when the row whose meta is `meta` holds newer state than tombstone
    `d`: a higher resource_version, or, when the versions cannot be compared, a
    different uid (the pod was recreated under the same name, so its row id is
    the same). Never NULL."""
    return (
        f"((d.tomb_rv IS NOT NULL AND {meta}->>'resource_version' IS NOT NULL "
        f"AND ({meta}->>'resource_version')::bigint > d.tomb_rv) "
        f"OR ((d.tomb_rv IS NULL OR {meta}->>'resource_version' IS NULL) "
        f"AND d.tomb_uid IS NOT NULL AND {meta}->>'uid' IS NOT NULL AND {meta}->>'uid' <> d.tomb_uid))"
    )


def _tombstone_markers(meta: Dict[str, Any], tombstone: Optional[Dict[str, Any]]) -> None:
    """Add the markers _apply_tombstones records to a placeholder row's meta."""
    if tombstone and tombstone["tomb_rv"] is not None:
        meta["deleted_resource_version"] = tombstone["tomb_rv"]
    if tombstone and tombstone["tomb_uid"]:
        meta["deleted_uid"] = tombstone["tomb_uid"]


def _insert_tombstone_placeholders(resources, pods, workloads) -> None:
    """Insert an inactive row, carrying the tombstone's markers, for each deleted
    resource that has no row yet. Without it a tombstone applied before the
    resource's first upsert matches nothing, and the late upsert then inserts
    the deleted resource as active. Existing rows are left alone (DO NOTHING):
    _apply_tombstones handles those. Rows are sorted on their conflict key so the
    inserts lock in the same order as the upserts."""
    try:
        if resources:
            rows = sorted(resources, key=lambda r: r["external_resource_id"])
            database.insert_data("cloud_resourses", rows, on_conflict="ON CONFLICT DO NOTHING")
        if pods:
            rows = sorted((asdict(p) for p in pods), key=lambda r: r["cloud_resource_id"])
            database.insert_data("k8s_pods", rows, on_conflict="ON CONFLICT DO NOTHING")
        if workloads:
            rows = sorted((asdict(w) for w in workloads), key=lambda r: r["cloud_resource_id"])
            database.insert_data("k8s_workloads", rows, on_conflict="ON CONFLICT DO NOTHING")
    except Exception:
        # The guarded deactivation below still runs for rows that exist.
        logging.exception("Failed to insert tombstone placeholders (%d resources)", len(resources or []))


def _apply_tombstones(table: str, where: str, params: list, id_col: str, rows: str, also_set: str = "", returning=""):
    """Deactivate the rows `where` selects that are not newer than their tombstone,
    and record the tombstone's resource_version and uid in meta so a stale upsert
    cannot reactivate them (see _version_where).

    Shaped like database.ordered_update -- the targets are locked FOR NO KEY
    UPDATE in LOCK_ORDER before writing -- with the tombstone rows joined once in
    that subselect, so each target reads its own tombstone instead of rescanning
    the set. The staleness check is in the locked subselect, so it is rechecked
    against the latest row version after a lock wait.

    `where` is evaluated against the table's unqualified columns. deleted_uid
    follows the highest deleted_resource_version, so the two markers always
    describe the same pod.
    """
    keys, order_by = database.LOCK_ORDER[table]
    join = " AND ".join(f"t.{k} = l.{k}" for k in keys)
    drv = "(t.meta->>'deleted_resource_version')::bigint"
    set_clause = (
        f"is_active = false{also_set}, meta = COALESCE(t.meta, '{{}}'::jsonb) || "
        f"jsonb_strip_nulls(jsonb_build_object("
        f"'deleted_resource_version', GREATEST({drv}, l.tomb_rv), "
        f"'deleted_uid', CASE WHEN l.tomb_rv IS NULL OR {drv} IS NULL OR l.tomb_rv >= {drv} "
        f"THEN l.tomb_uid END))"
    )
    query = (
        f"UPDATE {table} AS t SET {set_clause} "
        f"FROM (SELECT {', '.join(keys)}, d.tomb_rv, d.tomb_uid FROM {table} "
        f"JOIN {_TOMBSTONES} ON d.tomb_id = {id_col}::text "
        f"WHERE {where} AND NOT {_tombstone_is_stale('meta')} "
        f"ORDER BY {order_by} FOR NO KEY UPDATE OF {table}) AS l "
        f"WHERE {join}"
    )
    if returning:
        query += f" RETURNING {returning}"
    return database.run_query(query, [rows, *params])


def run_async_discovery_handler(content) -> None:
    data = content
    if isinstance(content, str):
        data = json.loads(content)

    # Validate required fields
    required_fields = ["type", "data", "tenant", "cloud_account_id"]
    for field in required_fields:
        if field not in data:
            logging.error(f"Missing required field '{field}' in discovery data")
            return

    # tenant / cloud_account_id scope EVERY downstream DB write (active_resources,
    # discovery_batch_progress, the reconcile UPDATEs). Reject empties here at the
    # single entry point rather than guarding each function — an empty value would
    # write/operate on a bogus empty-id partition. ("data" may legitimately be []
    # for an empty final batch, so it's excluded from this non-empty check.)
    if not data["tenant"] or not data["cloud_account_id"]:
        logging.error("Empty tenant or cloud_account_id in discovery data")
        return

    # "data" may legitimately be [] (see above) but never None. A null payload
    # used to reach len(data["data"]) in _process_discovery and raise TypeError,
    # which the consumer answered by rejecting the message to the DLQ. Reject it
    # here instead, where the account can be named. Coercing None to [] is NOT an
    # option: on a last batch that would diff against an empty active set and
    # mark every resource for the account deleted.
    if data["data"] is None:
        logging.error(
            "Null 'data' in discovery payload for %s/%s type %s -- discarding",
            data["cloud_account_id"],
            data["tenant"],
            data["type"],
        )
        return

    # Messages for one account run concurrently. Deadlocks between them are
    # prevented by lock order (database.LOCK_ORDER: sorted upserts, ordered
    # UPDATE/DELETE), and batched snapshots reconcile through the progress ledger
    # (batch_reconcile.py), which does not depend on serialization. Only the
    # legacy full load without a batch_id still needs the per-account lock: it
    # clears active_resources on its first message and reconciles against the
    # whole table on its last, so another full load interleaving with it would
    # deactivate live resources. The Python agent (0.0.x) still sends that shape.
    if _needs_account_lock(data):
        with acquire_discovery_lock(data["cloud_account_id"], Configs):
            with deletion_scope(data["tenant"], data["cloud_account_id"]):
                _process_discovery(data)
        return
    with deletion_scope(data["tenant"], data["cloud_account_id"]):
        _process_discovery(data)


_BATCH_KEYS = ("batch_id", "batch_sequence", "total_batches", "is_first_batch", "is_last_batch")


def _needs_account_lock(data) -> bool:
    """True for a legacy full load: full_load or batch metadata, but no batch_id."""
    is_batch_operation = data.get("full_load", False) or any(key in data for key in _BATCH_KEYS)
    return bool(is_batch_operation) and not data.get("batch_id")


# The message types _process_discovery acts on; any other type is a silent no-op.
# rabbitmq_consumers labels handler metrics with these and collapses the rest, so
# an agent sending arbitrary types cannot add metric series.
DISCOVERY_TYPES = frozenset(
    {
        "service",
        "node",
        "job",
        "status",
        "resolved_services",
        "resolved_node_issue",
        "resolved_namespace",
        "namespace",
        "alert_rules",
    }
)


def _process_discovery(data) -> None:
    """Process discovery data. Messages for one account run concurrently, except
    legacy full loads, which hold the account lock (see _needs_account_lock)."""
    data_type = data["type"].lower()
    full_load = data.get("full_load", False)
    batch_id = data.get("batch_id")
    batch_sequence = data.get("batch_sequence", 1)  # Current batch number
    total_batches = data.get("total_batches", 1)  # Total expected batches

    # Determine if this is a genuine batch operation or single resource update
    batch_keys = ["batch_id", "batch_sequence", "total_batches", "is_first_batch", "is_last_batch"]
    has_batch_metadata = any(key in data for key in batch_keys)

    logging.debug(
        f"Discovery operation - type: {data_type}, resources: {len(data['data'])}, "
        f"batch_metadata: {has_batch_metadata}, full_load: {full_load}"
    )

    # For backward compatibility and proper batch handling:
    # - If batch metadata is provided, respect the is_last_batch flag
    # - If no batch metadata and not full_load, treat as incremental update (no cleanup)
    # - If full_load is true, allow cleanup even without batch metadata
    if has_batch_metadata or full_load:
        is_last_batch = data.get("is_last_batch", batch_sequence == total_batches)
        is_first_batch = data.get("is_first_batch", batch_sequence == 1)
        logging.debug(
            f"BATCH OPERATION - first: {is_first_batch}, last: {is_last_batch}, "
            f"seq: {batch_sequence}/{total_batches}, id: {batch_id}"
        )
    else:
        # Incremental update - no cleanup operations
        is_last_batch = False
        is_first_batch = False
        logging.debug("INCREMENTAL UPDATE - cleanup operations disabled")
    # Extract metadata for resource counts to distinguish "no changes" vs "no resources"
    metadata = data.get("metadata", {})
    if len(data["data"]) > 1:
        logging.debug(f"""Got discovery data for cloud account{data["cloud_account_id"]} ,
            type {data_type}, size {len(data["data"])}, batch {batch_sequence}/{total_batches}, batch_id {batch_id}""")

    # Incremental (single) updates don't need active_resources tracking — it's only
    # consumed by cleanup on is_last_batch. Skipping avoids unnecessary DB writes.
    is_batch_operation = has_batch_metadata or full_load

    if data_type == "service":
        run_service_discovery(
            data["data"],
            data["tenant"],
            data["cloud_account_id"],
            full_load,
            is_last_batch,
            is_first_batch,
            metadata,
            is_batch_operation,
            batch_id=batch_id,
            batch_sequence=batch_sequence,
        )
    elif data_type == "node":
        run_node_discovery(
            data["data"],
            data["tenant"],
            data["cloud_account_id"],
            is_last_batch,
            is_first_batch,
            metadata,
            is_batch_operation,
            batch_id=batch_id,
            batch_sequence=batch_sequence,
        )
    elif data_type == "job":
        run_job_discovery(
            data["data"],
            data["tenant"],
            data["cloud_account_id"],
            is_last_batch,
            is_first_batch,
            metadata,
            is_batch_operation=is_batch_operation,
            batch_id=batch_id,
            batch_sequence=batch_sequence,
        )
    elif data_type == "status":
        run_status_update(data["data"], data["tenant"], data["cloud_account_id"])
    elif data_type == "resolved_services":
        run_resolved_services(data["data"], data["tenant"], data["cloud_account_id"])
    elif data_type == "resolved_node_issue":
        run_resolved_node_services(data["data"], data["tenant"], data["cloud_account_id"])
    elif data_type == "resolved_namespace":
        run_resolved_namespace(data["data"], data["tenant"], data["cloud_account_id"])
    elif data_type == "namespace":
        run_namespace_discovery(
            data["data"],
            data["tenant"],
            data["cloud_account_id"],
            full_load,
            is_last_batch,
            is_first_batch,
            metadata,
            is_batch_operation,
            batch_id=batch_id,
            batch_sequence=batch_sequence,
        )
    elif data_type == "alert_rules":
        handle_alert_rules(data["data"], data["tenant"], data["cloud_account_id"])


def run_service_discovery(
    data: List[Dict[str, Any]],
    tenant: str,
    cloud_account_id: str,
    full_load: bool = False,
    is_last_batch: bool = True,
    is_first_batch: bool = True,
    metadata: Dict[str, Any] = None,
    is_batch_operation: bool = True,
    batch_id: str = None,
    batch_sequence: int = 1,
):
    resources = []
    pods = []
    workloads = []
    deleted_resources = {}
    tombstones: Dict[str, Dict[str, Any]] = {}
    # Inactive rows for deleted resources, inserted only where no row exists yet
    # (see _insert_tombstone_placeholders).
    placeholders: tuple = ([], [], [])
    seen_ids = set()
    # Harvest RS -> controller owners before ReplicaSets are skipped below, so
    # pods whose ownerReference stops at the RS resolve to the real workload.
    rs_owners = _collect_replicaset_owners(data)
    for k8s_data in data:
        if k8s_data.get("type") and k8s_data.get("type").lower() == "replicaset":
            continue
        service_key = k8s_data["service_key"]
        _id = generate_uuid_from_string(service_key + cloud_account_id)

        if _id in seen_ids:
            logging.warning(f"Duplicate ID detected in batch: {_id} for service_key: {service_key}")
            continue
        seen_ids.add(_id)

        if k8s_data["deleted"]:
            deleted_resources[_id] = service_key
            tombstones[_id] = _tombstone(_id, k8s_data)
            _tombstone_placeholder(_id, cloud_account_id, k8s_data, tenant, tombstones[_id], placeholders, rs_owners)
            continue
        process_service_discovery(
            _id, cloud_account_id, k8s_data, pods, resources, service_key, tenant, workloads, rs_owners
        )

    # Stage this batch and decide whether to reconcile. For batched snapshots the
    # reconcile is gated on full-sequence completeness (order-independent, once per
    # snapshot, multi-pod safe); incremental updates never reconcile. See
    # stage_batch_and_should_reconcile.
    pod_resources = [r for r in resources if r.get("type") == "Pod"]
    workload_resources = [r for r in resources if r.get("type") != "Pod" and r.get("type") not in ["node", "Namespace"]]

    should_cleanup, cleanup_batch_id = stage_batch_and_should_reconcile(
        cloud_account_id,
        tenant,
        "service",
        [("Pod", pod_resources), ("workload", workload_resources)],
        batch_id,
        batch_sequence,
        is_first_batch,
        is_last_batch,
        is_batch_operation,
    )

    logging.debug(
        f"Service discovery batch {cloud_account_id}/{tenant}: {len(pod_resources)} pods, "
        f"{len(workload_resources)} workloads, {len(deleted_resources)} deleted (first={is_first_batch},"
        f" last={is_last_batch})"
    )

    update_resources(
        cloud_account_id,
        deleted_resources,
        pods,
        resources,
        tenant,
        workloads,
        full_load,
        should_cleanup,
        is_first_batch,
        metadata,
        cleanup_batch_id,
        tombstones,
        placeholders,
    )


def _tombstone_placeholder(_id, cloud_account_id, k8s_data, tenant, tombstone, placeholders, rs_owners) -> None:
    """Build the placeholder rows for one tombstone. The agent sends the deleted
    object in full, so they are built like an upsert's rows, then marked deleted.
    A tombstone too sparse to build one (an agent that sends only the key) gets
    none and is applied to existing rows only, as before."""
    pods: List[Any] = []
    resources: List[Dict[str, Any]] = []
    workloads: List[Any] = []
    try:
        process_service_discovery(
            _id, cloud_account_id, k8s_data, pods, resources, k8s_data["service_key"], tenant, workloads, rs_owners
        )
    except (KeyError, TypeError, AttributeError, ValueError):
        return
    for resource in resources:
        meta = json.loads(resource["meta"])
        _tombstone_markers(meta, tombstone)
        resource["meta"] = json.dumps(meta)
    for row in pods + workloads:
        _tombstone_markers(row.meta, tombstone)
    placeholders[0].extend(resources)
    placeholders[1].extend(pods)
    placeholders[2].extend(workloads)


def pod_container_status(status_info: Optional[Dict[str, Any]]) -> Optional[str]:
    """The status a human recognises -- what kubectl prints in its STATUS column.

    `status` on the same row is the pod PHASE, and the phase cannot express
    "running but broken": a pod in CrashLoopBackOff has phase Running and one in
    ImagePullBackOff has phase Pending. Every surface that counts or filters pods
    reads a column, so the reason has to be one too -- computing it from
    meta.status_info at query time costs a jsonb read per pod, which is minutes
    over the ~330k rows a single account accumulates (#36593).

    Precedence follows kubectl: an init container that is not done blocks the pod,
    so its reason wins over the app containers'; within each group the current
    (waiting) state wins over the last (terminated) one.

    A container that exited 0 is not a problem and is skipped, so a pod running
    alongside a completed sidecar does not read "Completed". A missing exitCode is
    treated as non-zero -- an unset value is not evidence of a clean exit.

    None when nothing is waiting or terminated -- i.e. a healthy pod -- so readers
    fall back to the phase. Also None for agents that predate status_dict being
    sent, which is the same fallback.
    """
    if not isinstance(status_info, dict):
        return None

    def state_of(container_status: Any) -> Dict[str, Any]:
        # Every level is type-checked rather than assumed: this runs on the agent
        # payload for every pod in the batch, so one malformed entry raising here
        # would drop the whole discovery message, not one pod.
        if not isinstance(container_status, dict):
            return {}
        state = container_status.get("state")
        return state if isinstance(state, dict) else {}

    def waiting_reason(container_status: Any) -> Optional[str]:
        waiting = state_of(container_status).get("waiting")
        return waiting.get("reason") if isinstance(waiting, dict) else None

    def terminated_reason(container_status: Any) -> Optional[str]:
        terminated = state_of(container_status).get("terminated")
        if not isinstance(terminated, dict) or not terminated.get("reason"):
            return None
        if str(terminated.get("exitCode", "")) == "0":
            return None
        return terminated.get("reason")

    for key in ("initContainerStatuses", "containerStatuses"):
        statuses = status_info.get(key)
        if not isinstance(statuses, list):
            continue
        for reason_of in (waiting_reason, terminated_reason):
            for container_status in statuses:
                reason = reason_of(container_status)
                if reason:
                    return reason
    return None


def process_service_discovery(
    _id, cloud_account_id, k8s_data, pods, resources, service_key, tenant, workloads, rs_owners=None
):
    cloud_resource = {
        "id": _id,
        "region": "global",
        "arn": "k8s://" + k8s_data["service_key"],
        "tenant": tenant,
        "first_seen": k8s_data["creation_time"],
        "last_seen": utc_from_epoch_millis(k8s_data["update_time"]).isoformat(),
        "resourse_id": service_key,
        "name": k8s_data["name"],
        "account": cloud_account_id,
        "cloud_provider": "K8s",
        "type": k8s_data["type"],
        "service_name": "kubernetes",
        "external_resource_id": _id,
    }
    meta = {
        "config": redact_k8s_config(k8s_data["config"]),
        "controllerKind": k8s_data["type"],
        "namespace": k8s_data["namespace"],
        "status": k8s_data.get("status", "UNKNOWN"),
        "restart_count": k8s_data.get("restart_count"),
        "total_pods": k8s_data.get("total_pods"),
        "ready_pods": k8s_data.get("ready_pods"),
        "is_helm_release": k8s_data.get("is_helm_release"),
        "node": k8s_data.get("node_name"),
        "status_info": k8s_data.get("status_dict"),
        "resource_version": k8s_data.get("resource_version"),
        # Tells a pod apart from one recreated under the same name, which shares
        # its row id (see _version_where).
        "uid": k8s_data.get("uid"),
    }
    config = k8s_data.get("config")
    if config and "owner" in config and config["owner"] and len(config["owner"]) > 0 and config["owner"][0] is not None:
        owner = config["owner"][0]
        meta["controller"] = owner.get("name")
        meta["controllerKind"] = owner.get("kind")
    cloud_resource["meta"] = json.dumps(meta)
    cloud_resource["tags"] = json.dumps((k8s_data.get("config", {}).get("labels", {}),))
    is_deleted = not k8s_data.get("deleted", False)
    if k8s_data.get("config", {}).get("metadata", {}).get("deletionTimestamp"):
        is_deleted = False
    if (
        k8s_data["type"] == "StatefulSet"
        and isinstance(k8s_data.get("status"), dict)
        and k8s_data.get("status", {}).get("replicas") == 0
    ):
        is_deleted = False
    if (
        k8s_data["status"]
        and k8s_data["type"] == "Pod"
        and k8s_data["status"].lower() in ["succeeded", "failed", "completed"]
    ):
        is_deleted = False
    common_details = {
        "tenant_id": tenant,
        "cloud_account_id": cloud_account_id,
        "cloud_resource_id": _id,
        "external_id": service_key,
        "namespace": k8s_data["namespace"],
        "is_active": is_deleted,
        "creation_time": k8s_data["creation_time"],
        "labels": k8s_data.get("config", {}).get("labels", {}),
        "meta": meta,
        "name": k8s_data.get("name", ""),
        "last_seen": utc_from_epoch_millis(k8s_data.get("update_time") or 0).isoformat(),
    }
    if k8s_data["type"] == "Pod":
        pod_details = {
            **common_details,
            "node_name": k8s_data.get("node_name", ""),
            "restart_count": k8s_data.get("restart_count", 0),
            "status": k8s_data.get("status") or "UNKNOWN",
            "container_status": pod_container_status(k8s_data.get("status_dict")),
        }
        owner_name, owner_kind = _resolve_pod_owner(k8s_data, rs_owners or {})
        if owner_name is not None:
            pod_details["workload_name"] = owner_name
            pod_details["workload_type"] = owner_kind
        pods.append(PodDetails(**pod_details))
    else:
        workload_details = {
            **common_details,
            "total_pods": k8s_data.get("total_pods", 0),
            "ready_pods": k8s_data.get("ready_pods", 0),
            "kind": k8s_data.get("type", ""),
        }
        workloads.append(WorkloadDetails(**workload_details))
    cloud_resource["is_active"] = is_deleted
    cloud_resource["status"] = "Active" if is_deleted else "Inactive"
    resources.append(cloud_resource)


def update_resources(
    cloud_account_id,
    deleted_resources,
    pods,
    resources,
    tenant,
    workloads,
    full_load: bool = False,
    should_cleanup: bool = True,
    is_first_batch: bool = True,
    metadata: Dict[str, Any] = None,
    cleanup_batch_id: str = None,
    tombstones: Optional[Dict[str, Dict[str, Any]]] = None,
    placeholders: Optional[tuple] = None,
):
    try:
        logging.debug("inserting cloud_resourses for account_id {}".format(cloud_account_id))
        # Deduplicate resources by ID to avoid duplicate key violations within the same batch
        deduplicated_resources = {}
        for resource in resources:
            resource_id = resource.get("id")
            if resource_id:
                # Keep the last occurrence (most recent) of each ID
                deduplicated_resources[resource_id] = resource

        deduped_list = list(deduplicated_resources.values())
        if len(deduped_list) < len(resources):
            logging.warning(
                f"Deduplicated {len(resources) - len(deduped_list)} duplicate resources for {cloud_account_id}. "
                f"Original: {len(resources)}, After dedup: {len(deduped_list)}"
            )

        _safe_insert_cloud_resources(deduped_list, resources_on_conflict)

        # Handle immediate deletions from current batch
        process_deleted_resources(cloud_account_id, deleted_resources, tenant, tombstones, placeholders)

        # Handle cleanup to mark deleted resources as inactive
        # Triggers on: explicit last batch OR metadata with resource counts (periodic discovery)
        if should_cleanup:
            # Skip cleanup if one already ran recently for this account (queue backlog dedup)
            skip_pod = should_skip_cleanup(cloud_account_id, "Pod", Configs)
            skip_wl = should_skip_cleanup(cloud_account_id, "workload", Configs)
            if skip_pod and skip_wl:
                logging.info(f"Skipping all cleanup for {cloud_account_id}/{tenant} — ran recently")
            else:
                logging.info(
                    f"Processing final service cleanup for {cloud_account_id}/{tenant} "
                    f"- marking absent resources as deleted"
                )
                metadata = metadata or {}
                total_pods = metadata.get("total_pods") if isinstance(metadata.get("total_pods"), int) else None
                total_workloads = (
                    metadata.get("total_workloads") if isinstance(metadata.get("total_workloads"), int) else None
                )

                if metadata:
                    logging.info(
                        f"Using metadata for cleanup - total_pods: {total_pods}, total_workloads: {total_workloads}"
                    )

                if not skip_pod:
                    reconcile_resource_type(cloud_account_id, tenant, "Pod", total_pods, cleanup_batch_id)
                if not skip_wl:
                    reconcile_resource_type(cloud_account_id, tenant, "workload", total_workloads, cleanup_batch_id)

        # Deduplicate pods and workloads by cloud_resource_id before insertion
        unique_pods = {}
        for pod in pods:
            pod_id = pod.cloud_resource_id
            if pod_id not in unique_pods:
                unique_pods[pod_id] = pod

        unique_workloads = {}
        for workload in workloads:
            wl_id = workload.cloud_resource_id
            if wl_id not in unique_workloads:
                unique_workloads[wl_id] = workload

        if len(unique_pods) < len(pods):
            logging.warning(
                f"Deduplicated {len(pods) - len(unique_pods)} duplicate pods for {cloud_account_id}. "
                f"Original: {len(pods)}, After dedup: {len(unique_pods)}"
            )
        if len(unique_workloads) < len(workloads):
            logging.warning(
                f"Deduplicated {len(workloads) - len(unique_workloads)} duplicate workloads for {cloud_account_id}. "
                f"Original: {len(workloads)}, After dedup: {len(unique_workloads)}"
            )

        process_services_updates(cloud_account_id, list(unique_pods.values()), list(unique_workloads.values()))
    except Exception:
        logging.exception("Failed to insert resources for account %s (%d resources)", cloud_account_id, len(resources))


def clear_active_resources(cloud_account_id, tenant, resource_type):
    """
    Clear existing active resources for a specific tenant/account/type.
    Called on first batch of full_load.
    """
    try:
        logging.warning(f"CLEARING ACTIVE RESOURCES for {cloud_account_id}/{tenant}/{resource_type}")
        database.run_query(
            database.ordered_delete(
                "active_resources", "cloud_account_id = %s AND tenant_id = %s AND resource_type = %s"
            ),
            [cloud_account_id, tenant, resource_type],
        )
        logging.info(f"Successfully cleared active resources for {cloud_account_id}/{tenant}/{resource_type}")
    except Exception:
        logging.exception(f"Failed to clear active resources for {cloud_account_id}/{tenant}/{resource_type}")


def store_active_resources(cloud_account_id, tenant, resources, resource_type, batch_id=None):
    """
    Store active resources from current batch into permanent table.

    batch_id tags each row with the snapshot that wrote it so the reconcile can
    diff the live set against ONLY the completed snapshot (and GC superseded
    snapshots). NULL = legacy / incremental path.

    Failures PROPAGATE on purpose: the caller records batch progress right after,
    and a progress row means "this batch's active_resources committed". Swallowing
    the error would let an incomplete snapshot reconcile and mark live resources
    inactive. Raising makes the consumer retry the (idempotent) batch and DLQ it
    if the DB stays down, leaving the snapshot incomplete (fail-closed).
    """
    # Prepare data for insertion
    active_resources_data = []
    for resource in resources:
        active_resources_data.append(
            {
                "cloud_account_id": cloud_account_id,
                "tenant_id": tenant,
                "external_resource_id": resource["external_resource_id"],
                "resourse_id": resource["resourse_id"],
                "resource_type": resource_type,
                "batch_id": batch_id,
            }
        )

    # Use ON CONFLICT to handle duplicates (in case of retries). batch_id is
    # refreshed so a resource still present in a newer snapshot adopts the
    # new batch_id (and the old snapshot's rows are GC'd post-reconcile).
    if active_resources_data:
        on_conflict = (
            "ON CONFLICT(cloud_account_id, tenant_id, external_resource_id, resource_type) DO UPDATE SET "
            "updated_at = CURRENT_TIMESTAMP, batch_id = EXCLUDED.batch_id"
        )
        database.insert_data("active_resources", active_resources_data, on_conflict=on_conflict)

    logging.debug(f"Stored {len(active_resources_data)} active resources for {resource_type}")


def stage_batch_and_should_reconcile(
    cloud_account_id,
    tenant,
    data_type,
    resource_groups,
    batch_id,
    batch_sequence,
    is_first_batch,
    is_last_batch,
    is_batch_operation,
):
    """Stage this batch's active_resources and decide whether to reconcile now.

    ``resource_groups`` is a list of ``(resource_type, resources)`` to stash into
    active_resources for this data_type (e.g. service => [("Pod", ...),
    ("workload", ...)]).

    Returns ``(should_cleanup, cleanup_batch_id)``:

    * Incremental update (no batch metadata) -> ``(False, None)``: never reconcile.
    * Batched snapshot (``batch_id`` present) -> reconcile is gated on
      FULL-SEQUENCE COMPLETENESS via the shared progress ledger and claimed
      atomically, so it fires once-per-snapshot regardless of arrival order or
      which pod/worker processed which batch. Returns ``(claimed, batch_id)``;
      when claimed, reconcile/GC must scope to ``batch_id``.
    * Legacy single-message full-load (``batch_id`` absent) -> keeps the historic
      atomic clear+store+reconcile-on-last behavior, unscoped: ``(is_last_batch,
      None)``.
    """
    if not is_batch_operation:
        return False, None

    if batch_id:
        for resource_type, resources in resource_groups:
            store_active_resources(cloud_account_id, tenant, resources, resource_type, batch_id=batch_id)
        # Record arrival AFTER storing so "progress row exists" implies "this
        # batch's active_resources committed" — the invariant completeness relies on.
        record_batch_progress(cloud_account_id, tenant, data_type, batch_id, batch_sequence, is_last_batch)
        should_cleanup = claim_reconcile(cloud_account_id, tenant, data_type, batch_id)
        return should_cleanup, batch_id

    # Legacy / no batch_id: single atomic full-load message.
    if is_first_batch:
        for resource_type, _ in resource_groups:
            clear_active_resources(cloud_account_id, tenant, resource_type)
    for resource_type, resources in resource_groups:
        store_active_resources(cloud_account_id, tenant, resources, resource_type, batch_id=None)
    return is_last_batch, None


def reconcile_resource_type(cloud_account_id, tenant, resource_type, total_count, batch_id):
    """Reconcile one resource_type for a completed snapshot: mark absent resources
    inactive, record the cleanup timestamp, and GC superseded batch rows. Callers
    gate this behind should_skip_cleanup. batch_id None = legacy/atomic path."""
    handle_active_resources_deletion(cloud_account_id, tenant, resource_type, total_count, batch_id=batch_id)
    record_cleanup_done(cloud_account_id, resource_type, Configs)
    if batch_id is not None:
        gc_superseded_active_resources(cloud_account_id, tenant, resource_type, batch_id)


def handle_active_resources_deletion(  # noqa: C901
    cloud_account_id, tenant, resource_type, total_resources_count=None, batch_id=None
):
    """
    Handle deleted resources detection using permanent active_resources table.
    Called on last batch of discovery operations.

    Args:
        total_resources_count: If provided, represents the total count of resources from discovery.
                              If 0, means no resources exist and allows complete cleanup.
                              If None, means incremental update and skips complete cleanup.
        batch_id: When set (batched snapshot), the "active set" is scoped to rows
                  tagged with this batch_id, so the diff runs against ONLY the
                  completed snapshot — never a partially-arrived one. NULL =
                  legacy/atomic path (diff against all rows for the type).
    """
    try:
        logging.info(
            f"PROCESSING RESOURCE DELETIONS for {cloud_account_id}/{tenant}/{resource_type}, "
            f"total_count: {total_resources_count}, batch_id: {batch_id}"
        )

        # Get all active resources from the permanent table
        active_resources_query = """
            SELECT DISTINCT external_resource_id, resourse_id
            FROM active_resources
            WHERE cloud_account_id = %s
            AND tenant_id = %s
            AND resource_type = %s
        """
        active_resources_params = [cloud_account_id, tenant, resource_type]
        if batch_id is not None:
            active_resources_query += " AND batch_id = %s"
            active_resources_params.append(batch_id)

        active_resources = database.run_query(active_resources_query, active_resources_params)

        # Messages for the account are not serialized, so an incremental update
        # for a resource created after the agent took this snapshot can land
        # before the reconcile does. That resource is newer than the snapshot,
        # not absent from the cluster: only rows last seen before the snapshot
        # are deactivated. Pods, workloads and Jobs carry an agent last_seen on
        # both tables they live in; nodes and namespaces do not, and are
        # reactivated by their next update instead.
        started_at = snapshot_started_at(batch_id)
        seen_guard = " AND last_seen < %s" if started_at else ""
        seen_params = [started_at] if started_at else []

        if len(active_resources) > 0:
            # Create IN clauses for resources that are active
            external_ids = [r[0] for r in active_resources]
            resource_ids = [r[1] for r in active_resources]

            # Update cloud_resources based on resource type. Each branch RETURNs the
            # ids it just flipped active->inactive; those ids -- and only those -- drive
            # the event close below.
            deactivated_resource_ids = []
            if resource_type == "Pod":
                deactivated_resource_ids = [
                    r[0]
                    for r in database.run_query(
                        database.ordered_update(
                            "cloud_resourses",
                            "is_active = false, status = 'Inactive'",
                            "account = %s AND external_resource_id != ALL(%s) "
                            "AND is_active IS NOT FALSE AND type = 'Pod'" + seen_guard,
                            returning="t.id",
                        ),
                        [cloud_account_id, external_ids] + seen_params,
                    )
                ]
                # Only update k8s_pods for Pod resources
                # Cast text array to uuid[] so the index on cloud_resource_id (uuid) is used
                database.run_query(
                    database.ordered_update(
                        "k8s_pods",
                        "is_active = false",
                        "cloud_account_id = %s AND tenant_id = %s "
                        "AND cloud_resource_id != ALL(%s::uuid[]) AND is_active = true" + seen_guard,
                    ),
                    [cloud_account_id, tenant, external_ids] + seen_params,
                )
            elif resource_type == "workload":
                deactivated_resource_ids = [
                    r[0]
                    for r in database.run_query(
                        database.ordered_update(
                            "cloud_resourses",
                            "is_active = false, status = 'Inactive'",
                            "account = %s AND external_resource_id != ALL(%s) "
                            "AND is_active IS NOT FALSE "
                            "AND type NOT IN ('Pod', 'node', 'Namespace', 'External', 'Job', 'CronJob')" + seen_guard,
                            returning="t.id",
                        ),
                        [cloud_account_id, external_ids] + seen_params,
                    )
                ]
                record_deleted_workloads(
                    database.run_query(
                        database.ordered_update(
                            "k8s_workloads",
                            "is_active = false",
                            "cloud_account_id = %s AND tenant_id = %s "
                            "AND cloud_resource_id != ALL(%s::uuid[]) AND is_active = true "
                            "AND kind NOT IN ('Job', 'CronJob')" + seen_guard,
                            returning="t.cloud_resource_id, t.kind",
                        ),
                        [cloud_account_id, tenant, external_ids] + seen_params,
                    )
                )
            elif resource_type == "Job":
                deactivated_resource_ids = [
                    r[0]
                    for r in database.run_query(
                        database.ordered_update(
                            "cloud_resourses",
                            "is_active = false, status = 'Inactive'",
                            "account = %s AND external_resource_id != ALL(%s) "
                            "AND is_active IS NOT FALSE AND type IN ('Job', 'CronJob')" + seen_guard,
                            returning="t.id",
                        ),
                        [cloud_account_id, external_ids] + seen_params,
                    )
                ]
                record_deleted_workloads(
                    database.run_query(
                        database.ordered_update(
                            "k8s_workloads",
                            "is_active = false",
                            "cloud_account_id = %s AND tenant_id = %s "
                            "AND cloud_resource_id != ALL(%s::uuid[]) AND is_active = true "
                            "AND kind IN ('Job', 'CronJob')" + seen_guard,
                            returning="t.cloud_resource_id, t.kind",
                        ),
                        [cloud_account_id, tenant, external_ids] + seen_params,
                    )
                )
            elif resource_type == "Namespace":
                database.run_query(
                    database.ordered_update(
                        "k8s_namespaces",
                        "is_active = false",
                        "cloud_account_id = %s AND tenant_id = %s AND name != ALL(%s) AND is_active = true",
                    ),
                    [cloud_account_id, tenant, resource_ids],
                )
            elif resource_type == "node":
                deactivated_resource_ids = [
                    r[0]
                    for r in database.run_query(
                        database.ordered_update(
                            "cloud_resourses",
                            "is_active = false, status = 'Inactive'",
                            "account = %s AND external_resource_id != ALL(%s) "
                            "AND is_active IS NOT FALSE AND type = 'node'",
                            returning="t.id",
                        ),
                        [cloud_account_id, external_ids],
                    )
                ]
                record_deleted_nodes(
                    database.run_query(
                        database.ordered_update(
                            "k8s_nodes",
                            "is_active = false",
                            "cloud_account_id = %s AND tenant_id = %s "
                            "AND cloud_resource_id != ALL(%s::uuid[]) AND is_active = true",
                            returning="t.name",
                        ),
                        [cloud_account_id, tenant, external_ids],
                    )
                )
            else:  # service or other types
                deactivated_resource_ids = [
                    r[0]
                    for r in database.run_query(
                        database.ordered_update(
                            "cloud_resourses",
                            "is_active = false, status = 'Inactive'",
                            "account = %s AND external_resource_id != ALL(%s) "
                            "AND is_active IS NOT FALSE AND type != 'External'",
                            returning="t.id",
                        ),
                        [cloud_account_id, external_ids],
                    )
                ]

            # Close the events that belonged to the resources this pass just
            # deactivated.
            #
            # Keyed on cloud_resource_id, NOT service_key. `events.service_key` and
            # `active_resources.resourse_id` describe the same object in three mutually
            # incompatible formats -- the agent's findings write "<ns>/<name>", discovery
            # writes "<ns>/<Kind>/<name>", and the webhook subject mappers write
            # "<ns>:<Kind>:<name>" -- so `service_key != ALL(active_ids)` was true for
            # EVERY row and each pass closed the account's entire open event list,
            # including events whose resource was alive and still firing (measured: 0
            # key matches on every account, ~3.3k agent events closed per week with no
            # resolve behind any of them). cloud_resource_id is the one identifier both
            # sides already agree on.
            #
            # The ids come from the RETURNING clauses above, so the close is scoped to
            # the resource type being reconciled and to resources that genuinely
            # transitioned active -> inactive in this pass. A Job snapshot can no longer
            # close a Pod's event, and a still-present resource is never touched.
            if deactivated_resource_ids:
                close_events_with_history(
                    cloud_account_id=cloud_account_id,
                    where_conditions="cloud_resource_id = ANY(%s::uuid[])",
                    params=[deactivated_resource_ids],
                    closing_reason="resource_inactive",
                    metadata={
                        "method": "discovery_cleanup",
                        "resource_type": resource_type,
                        "trigger": "resource_inactive_or_deleted",
                    },
                )

            logging.debug(f"Processed deleted resources against {len(active_resources)} active resources")
        else:
            # No active resources found in the active_resources table
            # This is a dangerous state - we need to be very careful about bulk cleanup

            # Check if we have explicit metadata indicating zero resources
            if total_resources_count is not None and total_resources_count == 0:
                # Discovery explicitly reported 0 resources - safe to cleanup all
                logging.info(
                    f"Discovery reported 0 {resource_type} resources for {cloud_account_id}/{tenant} "
                    f"- marking all existing resources as deleted"
                )
            elif total_resources_count is None:
                # No metadata provided - this could be older data format or incremental update
                # Skip complete cleanup to avoid false positives
                logging.warning(
                    f"No resource count metadata provided for {cloud_account_id}/{tenant}/{resource_type} "
                    f"and active_resources table is empty - skipping complete cleanup to prevent "
                    f"false deletion of resources (likely older data format or incremental update)"
                )
                return
            else:
                # Discovery reported resources but active_resources table is empty - likely inconsistency
                # This could happen with older data formats or if active_resources tracking failed
                logging.warning(
                    f"Discovery reported {total_resources_count} {resource_type} resources but active_resources table "
                    f"is empty for {cloud_account_id}/{tenant} - skipping complete cleanup "
                    f"(possible data format inconsistency or tracking failure)"
                )
                return

            # Only execute bulk cleanup if we're certain it's safe based on explicit zero count metadata
            # Mark all resources of this type as inactive since discovery explicitly reported zero resources
            deactivated_resource_ids = []
            if resource_type == "Pod":
                deactivated_resource_ids = [
                    r[0]
                    for r in database.run_query(
                        database.ordered_update(
                            "cloud_resourses",
                            "is_active = false, status = 'Inactive'",
                            "account = %s AND is_active IS NOT FALSE AND type = 'Pod'" + seen_guard,
                            returning="t.id",
                        ),
                        [cloud_account_id] + seen_params,
                    )
                ]
                database.run_query(
                    database.ordered_update(
                        "k8s_pods",
                        "is_active = false",
                        "cloud_account_id = %s AND tenant_id = %s AND is_active = true" + seen_guard,
                    ),
                    [cloud_account_id, tenant] + seen_params,
                )
            elif resource_type == "workload":
                deactivated_resource_ids = [
                    r[0]
                    for r in database.run_query(
                        database.ordered_update(
                            "cloud_resourses",
                            "is_active = false, status = 'Inactive'",
                            "account = %s AND is_active IS NOT FALSE "
                            "AND type NOT IN ('Pod', 'node', 'Namespace', 'External', 'Job', 'CronJob')" + seen_guard,
                            returning="t.id",
                        ),
                        [cloud_account_id] + seen_params,
                    )
                ]
                record_deleted_workloads(
                    database.run_query(
                        database.ordered_update(
                            "k8s_workloads",
                            "is_active = false",
                            "cloud_account_id = %s AND tenant_id = %s AND is_active = true "
                            "AND kind NOT IN ('Job', 'CronJob')" + seen_guard,
                            returning="t.cloud_resource_id, t.kind",
                        ),
                        [cloud_account_id, tenant] + seen_params,
                    )
                )
            elif resource_type == "Job":
                deactivated_resource_ids = [
                    r[0]
                    for r in database.run_query(
                        database.ordered_update(
                            "cloud_resourses",
                            "is_active = false, status = 'Inactive'",
                            "account = %s AND is_active IS NOT FALSE AND type IN ('Job', 'CronJob')" + seen_guard,
                            returning="t.id",
                        ),
                        [cloud_account_id] + seen_params,
                    )
                ]
                record_deleted_workloads(
                    database.run_query(
                        database.ordered_update(
                            "k8s_workloads",
                            "is_active = false",
                            "cloud_account_id = %s AND tenant_id = %s AND is_active = true "
                            "AND kind IN ('Job', 'CronJob')" + seen_guard,
                            returning="t.cloud_resource_id, t.kind",
                        ),
                        [cloud_account_id, tenant] + seen_params,
                    )
                )
            elif resource_type == "node":
                deactivated_resource_ids = [
                    r[0]
                    for r in database.run_query(
                        database.ordered_update(
                            "cloud_resourses",
                            "is_active = false, status = 'Inactive'",
                            "account = %s AND is_active IS NOT FALSE AND type = 'node'",
                            returning="t.id",
                        ),
                        [cloud_account_id],
                    )
                ]
                record_deleted_nodes(
                    database.run_query(
                        database.ordered_update(
                            "k8s_nodes",
                            "is_active = false",
                            "cloud_account_id = %s AND tenant_id = %s AND is_active = true",
                            returning="t.name",
                        ),
                        [cloud_account_id, tenant],
                    )
                )
            elif resource_type == "Namespace":
                database.run_query(
                    database.ordered_update(
                        "k8s_namespaces",
                        "is_active = false",
                        "cloud_account_id = %s AND tenant_id = %s AND is_active = true",
                    ),
                    [cloud_account_id, tenant],
                )

            # Close the events of the resources this bulk pass deactivated.
            #
            # Same cloud_resource_id keying, and for the same reason, as the
            # active-resource path above: this branch used to close every open event
            # on the account whenever ONE resource type reported zero resources, so a
            # cluster that simply runs no Jobs would clear its pod, node and webhook
            # alerts on every Job snapshot. Scoping to the ids the deactivation
            # UPDATEs just returned keeps the blast radius to the type being
            # reconciled. Namespace passes touch no cloud_resourses rows and so close
            # nothing, which is correct -- the resources inside a deleted namespace
            # disappear in their own type's pass.
            if deactivated_resource_ids:
                close_events_with_history(
                    cloud_account_id=cloud_account_id,
                    where_conditions="cloud_resource_id = ANY(%s::uuid[])",
                    params=[deactivated_resource_ids],
                    closing_reason="all_resources_deleted",
                    metadata={
                        "method": "discovery_cleanup",
                        "resource_type": resource_type,
                        "trigger": "all_resources_deleted",
                        "total_resources": 0,
                    },
                )

            logging.warning(
                f"Deactivated {len(deactivated_resource_ids)} {resource_type} resources for "
                f"{cloud_account_id} and closed their events - discovery reported none of this type"
            )

    except Exception:
        logging.exception(f"Failed to process deleted resources for {cloud_account_id}/{tenant}/{resource_type}")


def handle_full_load_deleted_resources(cloud_account_id, active_resources, tenant):
    if len(active_resources) > 0:
        logging.debug(f"Processing inactive resources for {cloud_account_id}, {len(active_resources)}")

        # Extract resource IDs for parameterized queries
        resource_keys = list(active_resources.keys())

        # Update cloud_resources where resources are not in the active list
        deactivated_resource_ids = [
            r[0]
            for r in database.run_query(
                "UPDATE cloud_resourses "
                "SET is_active = false, status = 'Inactive' "
                "WHERE account = %s AND external_resource_id != ALL(%s) "
                "AND is_active IS NOT FALSE AND \"type\" = 'External' "
                "RETURNING id",
                [cloud_account_id, resource_keys],
            )
        ]

        # Close the events of the resources this pass deactivated. Same
        # cloud_resource_id keying as handle_active_resources_deletion -- see the
        # comment there for why service_key can never be used for this.
        if deactivated_resource_ids:
            close_events_with_history(
                cloud_account_id=cloud_account_id,
                where_conditions="cloud_resource_id = ANY(%s::uuid[])",
                params=[deactivated_resource_ids],
                closing_reason="resource_inactive",
                metadata={
                    "method": "full_load_cleanup",
                    "resource_type": "External",
                    "trigger": "resource_inactive_or_deleted",
                },
            )

        # Update k8s_pods where resources are not in the active list
        database.run_query(
            "UPDATE k8s_pods "
            "SET is_active = false "
            "WHERE cloud_account_id = %s AND tenant_id = %s AND cloud_resource_id::text != ALL(%s) "
            "AND is_active = true",
            [cloud_account_id, tenant, resource_keys],
        )

        # Update k8s_workloads where resources are not in the active list
        database.run_query(
            "UPDATE k8s_workloads "
            "SET is_active = false "
            "WHERE cloud_account_id = %s AND tenant_id = %s AND cloud_resource_id::text != ALL(%s) "
            "AND is_active = true",
            [cloud_account_id, tenant, resource_keys],
        )


def process_services_updates(cloud_account_id, pods, workloads):
    if len(pods) > 0:
        logging.debug("inserting k8s_pods for account_id {}".format(cloud_account_id))
        database.insert_data("k8s_pods", [asdict(p) for p in pods], on_conflict=pods_on_conflict)
    if len(workloads) > 0:
        logging.debug("inserting k8s_workloads for account_id {}".format(cloud_account_id))
        deduped_workloads = _deduplicate_workloads_by_identity(workloads)
        _clean_stale_workloads(cloud_account_id, deduped_workloads[0].tenant_id, deduped_workloads)
        database.insert_data("k8s_workloads", [asdict(p) for p in deduped_workloads], on_conflict=workload_on_conflict)
        close_events_for_recovered_workloads(cloud_account_id, deduped_workloads)


# How long every container of a workload's pods must have been running before the
# workload counts as recovered. The same value, for the same reason, as the agent's
# own recovery rule (podCrashLoopStableWindow in the k8s-agent's
# runner/pkg/triggers/predicates.go): the kubelet caps the CrashLoopBackOff delay at
# 5 minutes, so a container that is only cycling restarts well inside 10 minutes.
# Change the two together, or the collector closes alerts the agent will not re-raise.
RECOVERY_STABLE_WINDOW = timedelta(minutes=10)
# After an OOM kill the agent raises at most one finding per hour for the workload
# (pod_oom_killed: 1h rate limit, hour bucket), and nothing resets that early. A
# memory leak that kills the container every 20-40 minutes is Ready for most of each
# cycle, so a 10-minute window would close its alert mid-loop and the next kill
# would be suppressed. Wait out the agent's hour instead.
RECOVERY_STABLE_WINDOW_AFTER_OOM = timedelta(minutes=60)


def close_events_for_recovered_workloads(
    cloud_account_id: str,
    workloads: List[Any],
    stable_at: Optional[datetime] = None,
):
    """Close the agent's open events for workloads whose pods are all ready again.

    This is the only recovery signal the agent's own findings have. Matchers like
    report_crash_loop / pod_oom_killed are fire-and-forget: they re-fire at most once
    an hour while the problem persists and never send a RESOLVED, so without this an
    event stays open forever once the resource-deletion path stops closing it by
    accident.

    "Recovered" is `ready_pods == total_pods` on the workload the event is linked to,
    with `total_pods > 0` so a scaled-to-zero workload does not read as healthy,
    AND none of the workload's live pods is unready (see _workloads_with_unready_pods:
    the counts alone read a stuck rollout as healthy),
    AND every container of every live pod has been running for at least
    RECOVERY_STABLE_WINDOW (see _workloads_not_yet_stable).
    Deliberately NOT the pod phase: a pod stuck in CrashLoopBackOff reports
    `status.phase = Running` between restarts, which is what made the legacy
    status-diff path (run_status_update) close crashloop events on a live crashloop.

    Readiness is narrower than phase but was NOT immune to the same defect: a
    crashlooping pod is genuinely Ready for the seconds its container runs, and the
    agent reports the Deployment's readyReplicas flipping to 1/1 on exactly that
    moment. Observed: a Deployment whose container exits after two seconds had its
    alert closed within a minute of being raised, again and again, without ever
    having a working replica.

    A restart-count delta between consecutive snapshots did not fix that, and cannot:
    the agent sends Pod, ReplicaSet and Deployment changes as separate requests, so
    the Deployment's 1/1 arrives with no pods beside it to compare. The running
    container's start time does not need a second snapshot -- the kubelet stamps a
    fresh one on every restart -- and it is read from the stored pod rows, so it
    holds whichever request arrives first.

    Scoped to `kubernetes_api_server`, the source whose findings are derived from
    workload health and which has no resolve delivery of its own. Every other source
    (prometheus, datadog, pagerduty, cloud alarms) sends its own resolve and owns its
    own lifecycle; closing those here would overrule the producer.

    Scoped further to `finding_type = 'issue'`. That source also carries
    `configuration_change` findings ("this resource was changed"), which describe an
    event in the past rather than a condition that can recover -- a healthy workload
    is the NORMAL state for them, so recovery closed them within seconds of being
    raised and they never appeared as open at all. Observed live after the first
    deploy of this function: two config-change events closed 9 seconds and 0 seconds
    after they were created.

    Only events that START BEFORE the snapshot was taken are closed. `last_seen` is
    the agent's own observation time (update_time on the wire), not the time this
    batch was consumed, so a snapshot that sat in the queue cannot close an event
    describing a failure that began after the snapshot was taken. A wall-clock grace
    period cannot express that: the agent's 1h rate limit means a live crashloop's
    event is routinely older than any grace window worth having, so a grace would
    admit exactly the stale-snapshot close it was meant to stop. Workloads with no
    usable observation time are skipped rather than closed on an unknown anchor.

    Note the interaction with that same rate limit: if a workload recovers, we close,
    and it breaks again inside the limiter's window, the agent will not re-fire until
    the window expires -- so a recurrence can be invisible for up to an hour. That is
    a property of the agent's limiter, not of this close (the sweep this replaces
    closed the same events twice as often), but it is the reason to close on an
    observed recovery only, never on the mere absence of a re-fire.
    """
    if not Configs.EVENT_CLOSE_ON_WORKLOAD_RECOVERY:
        return
    recovered = [w for w in workloads if w.total_pods > 0 and w.ready_pods == w.total_pods]
    if not recovered:
        return
    unready = _workloads_with_unready_pods(cloud_account_id, recovered)
    recovered = [w for w in recovered if (w.namespace, w.name) not in unready]
    if not recovered:
        return

    observed_at = None
    for w in recovered:
        seen = _naive_utc(w.last_seen)
        # utc_from_epoch_millis(0) is the "agent sent no update_time" sentinel.
        if seen is None or seen.year <= 1970:
            continue
        observed_at = seen if observed_at is None else min(observed_at, seen)
    if observed_at is None:
        logging.warning(
            "Skipping recovery close for %s: %d recovered workloads carry no observation time",
            cloud_account_id,
            len(recovered),
        )
        return

    at = stable_at or observed_at
    unstable = _workloads_not_yet_stable(cloud_account_id, recovered, at)
    held = [w for w in recovered if (w.namespace, w.name) in unstable]
    _recheck_when_stable(cloud_account_id, held, unstable, observed_at, at)
    recovered = [w for w in recovered if (w.namespace, w.name) not in unstable]
    if not recovered:
        return

    close_events_with_history(
        cloud_account_id=cloud_account_id,
        where_conditions=(
            "cloud_resource_id = ANY(%s::uuid[]) "
            "AND source = 'kubernetes_api_server' "
            "AND finding_type = 'issue' "
            "AND starts_at < %s"
        ),
        params=[[w.cloud_resource_id for w in recovered], observed_at],
        closing_reason="workload_recovered",
        metadata={"method": "discovery", "trigger": "all_pods_ready"},
    )


# One pending re-check per (account, workload resource id); see _recheck_when_stable.
_pending_rechecks: set = set()
_pending_rechecks_lock = threading.Lock()
RECOVERY_RECHECK_SLACK = timedelta(seconds=30)


def _recheck_when_stable(
    cloud_account_id: str,
    held: List[Any],
    stable_from: Dict[Any, Optional[datetime]],
    observed_at: datetime,
    at: datetime,
):
    """Run the recovery close again for each workload in `held` when its pods' window ends.

    The report that says "all pods ready" always comes inside the stable window: it is
    too new to pass, and a healthy workload sends nothing more, so without this its
    alert stayed open until the next snapshot: 10-40 minutes after the pods were
    ready, 60-90 after an OOM kill (#42892).

    Only workloads with an open event to close get a re-check, at most one pending
    each. It runs when the stored pod rows say the window ends (`stable_from`, the
    latest pod's), or RECOVERY_STABLE_WINDOW later when they cannot say (a pod not
    ready yet, or not stored yet). A re-check that still holds schedules the next one
    the same way, so a pod that restarted, or a Ready report that arrived during a
    rollout before the real one, moves the re-check instead of ending it. Every time is
    on the agent's clock: `at` plus the time waited, never this process's clock. The
    event cutoff stays at `observed_at` (only events that started before the agent saw
    the workload ready can close), and no re-check runs later than the OOM window
    plus one stable window after it, so a workload that never settles goes back to
    waiting for the next report.
    """
    if not held:
        return
    rows = database.run_query(
        "SELECT DISTINCT cloud_resource_id::text FROM events WHERE cloud_account_id = %s "
        "AND cloud_resource_id = ANY(%s::uuid[]) AND source = 'kubernetes_api_server' "
        "AND finding_type = 'issue' AND status != 'CLOSED' AND starts_at < %s",
        [cloud_account_id, [w.cloud_resource_id for w in held], observed_at],
    )
    with_events = {r[0] for r in rows or []}
    last = observed_at + RECOVERY_STABLE_WINDOW_AFTER_OOM + RECOVERY_STABLE_WINDOW + RECOVERY_RECHECK_SLACK
    for w in held:
        when = stable_from.get((w.namespace, w.name)) or at + RECOVERY_STABLE_WINDOW
        when += RECOVERY_RECHECK_SLACK
        key = (cloud_account_id, str(w.cloud_resource_id))
        if key[1] not in with_events or when > last:
            continue
        with _pending_rechecks_lock:
            if key in _pending_rechecks:
                continue
            _pending_rechecks.add(key)

        def recheck(w=w, key=key, when=when):
            # Released first, so a re-check that still holds can schedule the next one.
            with _pending_rechecks_lock:
                _pending_rechecks.discard(key)
            try:
                close_events_for_recovered_workloads(cloud_account_id, [w], stable_at=when)
            except Exception:
                logging.exception("Recovery re-check failed for %s", cloud_account_id)

        # In-process timer, lost on restart (falls back to the next snapshot) and it reads
        # "no newer pod row" as "still up", so a lost pod report can close a workload that restarted in
        # the window. Upgrade path: the agent sends its own RESOLVED when its recovery predicate passes.
        timer = threading.Timer((when - at).total_seconds(), recheck)
        timer.daemon = True
        try:
            timer.start()
        except Exception:
            with _pending_rechecks_lock:
                _pending_rechecks.discard(key)
            logging.exception("Recovery re-check not scheduled for %s", cloud_account_id)


def _naive_utc(value: Any) -> Optional[datetime]:
    """A datetime or ISO-8601 string as naive UTC, or None when it is neither.

    utc_from_epoch_millis already produces naive UTC and events.starts_at is
    `timestamp` (no zone), so an aware value would make Postgres reinterpret the naive
    column through the session TimeZone -- a silent offset -- and comparing an aware
    with a naive value raises.
    """
    if isinstance(value, str):
        try:
            value = datetime.fromisoformat(value)
        except ValueError:
            return None
    if not isinstance(value, datetime):
        return None
    parsed: datetime = value
    if parsed.tzinfo is not None:
        parsed = parsed.astimezone(timezone.utc).replace(tzinfo=None)
    return parsed


def _pod_is_stable(status_info: Any, observed_at: datetime) -> Optional[bool]:
    """Whether every container of a pod has run, ready, for the whole stable window.

    True when it has, False when a container is not ready, not running, or started
    inside the window, None when the stored status cannot answer -- no container list
    or an unreadable start time.
    """
    stable_from = _pod_stable_from(status_info)
    return None if stable_from is None else stable_from <= observed_at


def _pod_stable_from(status_info: Any) -> Optional[datetime]:
    """When every container of a pod will have run, ready, for the whole stable window.

    datetime.max when a container is not ready or not running, None when the stored
    status cannot answer (see _pod_is_stable).

    The window is RECOVERY_STABLE_WINDOW, or RECOVERY_STABLE_WINDOW_AFTER_OOM for a
    container whose last exit was an OOM kill. Init containers are not inspected,
    as in the agent: they exit in a healthy pod, and one stuck crashlooping keeps the
    regular containers from running, which fails this check anyway.

    Reads both shapes agents store in meta.status_info: the Go agent sends the
    Kubernetes PodStatus (`containerStatuses`, `startedAt`, `lastState`) and the
    Python agent the client library's dict (`container_statuses`, `started_at`,
    `last_state`).
    """
    if not isinstance(status_info, dict):
        return None
    statuses = status_info.get("containerStatuses") or status_info.get("container_statuses")
    if not isinstance(statuses, list) or not statuses:
        return None
    stable_from = datetime.min
    for status in statuses:
        if not isinstance(status, dict):
            return None
        if status.get("ready") is not True:
            return datetime.max
        state = status.get("state")
        running = state.get("running") if isinstance(state, dict) else None
        if not isinstance(running, dict):
            return datetime.max
        started = _naive_utc(running.get("startedAt") or running.get("started_at"))
        if started is None:
            return None
        last_state = status.get("lastState") or status.get("last_state")
        terminated = last_state.get("terminated") if isinstance(last_state, dict) else None
        oom = isinstance(terminated, dict) and terminated.get("reason") == "OOMKilled"
        window = RECOVERY_STABLE_WINDOW_AFTER_OOM if oom else RECOVERY_STABLE_WINDOW
        stable_from = max(stable_from, started + window)
    return stable_from


def _workloads_not_yet_stable(
    cloud_account_id: str, workloads: List[Any], observed_at: datetime
) -> Dict[Any, Optional[datetime]]:
    """(namespace, name) of the given workloads that have not been stable for long enough,
    each mapped to when its stored pods will be (None when they cannot say: a pod not
    ready, unreadable, or no stored pod).

    A workload is held when any of its live pods fails _pod_is_stable at the time the
    agent observed the workload ready, cannot answer, or when it has no stored pod.

    Reads the stored pod rows rather than the pods in the incoming request: the agent
    sends a Deployment's change and its pods' changes as separate requests, in no fixed
    order, so the request that says "1/1 ready" usually carries no pods. A stored row
    that lags behind still carries the recent start or the exit that holds the close;
    one that runs ahead only adds a later start.

    Unknown holds, as it does in the agent's own rule: a status that cannot say the
    containers have been running is not evidence that they have. That leaves agents
    too old to send the container status with no recovery close at all -- their
    alerts stay open until the resource is deleted, the behaviour before this close
    existed -- which is logged per request so it does not pass for a working check.

    Same scoping as _workloads_with_unready_pods: namespace + workload name, live and
    unfinished pods only.
    """
    wanted = {(w.namespace, w.name) for w in workloads}
    # tenant_id + `is_active IS NOT FALSE` match idx_k8s_pods_active_account_namespace.
    rows = database.run_query(
        "SELECT namespace, workload_name, meta->'status_info' FROM k8s_pods "
        "WHERE cloud_account_id = %s AND tenant_id = %s AND is_active IS NOT FALSE "
        "AND namespace = ANY(%s) AND workload_name = ANY(%s) "
        "AND lower(status) NOT IN ('completed', 'succeeded', 'failed')",
        [
            cloud_account_id,
            workloads[0].tenant_id,
            list({ns for ns, _ in wanted}),
            list({name for _, name in wanted}),
        ],
    )
    stable_from: Dict[Any, datetime] = {}
    unknown: set = set()
    for namespace, workload_name, status_info in rows or []:
        key = (namespace, workload_name)
        if key not in wanted:
            continue
        pod = _pod_stable_from(status_info)
        if pod is None:
            unknown.add(key)
        else:
            stable_from[key] = max(stable_from.get(key, datetime.min), pod)
    unknown |= wanted - stable_from.keys()
    held: Dict[Any, Optional[datetime]] = {
        key: (None if when == datetime.max else when) for key, when in stable_from.items() if when > observed_at
    }
    held.update(dict.fromkeys(unknown))
    if unknown:
        logging.warning(
            "Holding recovery close for %s: %d workloads have a pod with no usable container status stored, "
            "or no stored pod (agent too old to send it, or pods not stored yet)",
            cloud_account_id,
            len(unknown),
        )
    return held


def _workloads_with_unready_pods(cloud_account_id: str, workloads: List[Any]) -> set:
    """(namespace, name) of the given workloads that still own a live pod that is not ready.

    The workload's own counts cannot see a stuck rollout: the agent sends
    `total_pods = spec.replicas` and `ready_pods = status.readyReplicas`, so while a
    new ReplicaSet's pod sits in ImagePullBackOff the old ReplicaSet's pods keep the
    Deployment at 2/2 and it reads as recovered -- which closed the ImagePullBackOff
    event of a pod that was still failing (observed on production, hello-world).
    The pod rows are written from the same batch just before this runs, so they are
    the current view.

    For a pod, the agent's `ready_pods` is its count of READY CONTAINERS and
    `total_pods` is always 1, so ready < total misses a pod whose sidecar is ready
    and whose main container is not. Ready containers are compared with the
    containers in the pod spec instead; on production that agrees with the pod's
    Ready condition on every live row, and unlike that condition it is present
    for older agents too.

    Matched on namespace + name, not kind: _resolve_pod_owner's fallback labels a
    pod "Deployment" when its ReplicaSet is not in the batch, which would hide an
    Argo Rollout's unready pod. A same-named workload of another kind only keeps
    events open longer, which is the safe direction.

    Completed / succeeded / failed pods are skipped: they are finished, not
    unhealthy, and discovery already treats them as inactive (see the is_deleted
    handling in process_service_discovery).
    """
    rows = database.run_query(
        "SELECT DISTINCT namespace, workload_name FROM k8s_pods "
        "WHERE cloud_account_id = %s AND is_active "
        "AND namespace = ANY(%s) AND workload_name = ANY(%s) "
        "AND lower(status) NOT IN ('completed', 'succeeded', 'failed') "
        "AND jsonb_typeof(meta->'ready_pods') = 'number' "
        "AND jsonb_typeof(meta->'config'->'containers') = 'array' "
        "AND (meta->>'ready_pods')::int < jsonb_array_length(meta->'config'->'containers')",
        [
            cloud_account_id,
            list({w.namespace for w in workloads}),
            list({w.name for w in workloads}),
        ],
    )
    return {(r[0], r[1]) for r in rows or []}


def process_deleted_resources(cloud_account_id, deleted_resources, tenant, tombstones=None, placeholders=None):
    """Apply tombstones: deactivate each deleted resource and close its events.

    `tombstones` maps an id to its _tombstone() details and `placeholders` holds
    the rows to insert for deleted resources that have no row yet. The
    cloud_resourses update decides: only the ids it actually deactivated go on
    to k8s_pods / k8s_workloads and to event closing. A tombstone older than the
    stored row (applied after a recreated pod's upsert, or after a newer state)
    therefore neither hides the live pod nor closes its events.
    """
    if len(deleted_resources) > 0:
        if placeholders:
            _insert_tombstone_placeholders(*placeholders)
        rows = _tombstone_rows(deleted_resources, tombstones)
        applied = {
            r[0]
            for r in _apply_tombstones(
                "cloud_resourses",
                "account = %s AND external_resource_id = ANY(%s)",
                [cloud_account_id, list(deleted_resources)],
                "external_resource_id",
                rows,
                also_set=", status = 'Inactive'",
                returning="t.external_resource_id",
            )
            or []
        }
        if len(applied) < len(deleted_resources):
            logging.info(
                f"Skipped {len(deleted_resources) - len(applied)} tombstones for {cloud_account_id}: "
                f"newer state is stored, or no row exists"
            )
        deleted_resources = {k: v for k, v in deleted_resources.items() if k in applied}
        if not deleted_resources:
            return
        logging.debug(f"Deleting resources {cloud_account_id}, {len(deleted_resources)}")
        service_keys = list(deleted_resources.values())
        resource_ids = list(deleted_resources.keys())
        rows = _tombstone_rows(deleted_resources, tombstones)

        # Close events with history tracking
        # Note: Don't store deleted_resources list in metadata to avoid TOAST bloat
        #
        # Matched on cloud_resource_id FIRST, service_key second. `service_key`
        # alone closed nothing for agent-sourced events: discovery writes
        # `<ns>/<Kind>/<name>` while the agent's own findings write `<ns>/<name>`
        # (event_handler.py `_resolve_prometheus_subject` / the finding path), so
        # the two never matched and a deleted workload kept its alerts open
        # forever -- 2,288 of them on production, against 1,509 resources that no
        # longer exist. Same format mismatch #36551 fixed for
        # handle_active_resources_deletion; this path was left on the old key.
        #
        # `resource_ids` are the keys of deleted_resources, which are the
        # cloud_resourses PKs (`_id` = uuid5(service_key + account), written as
        # both `id` and `external_resource_id` in process_service_discovery), so
        # the id needs no lookup -- it is the same value the two UPDATEs below
        # already use.
        #
        # service_key is KEPT as an OR arm, not replaced: on Robusta clusters the
        # two formats do agree and that arm is the only thing closing those events
        # (`service_deleted` closes 384 events in 21 days on production). Unlike
        # the `!= ALL(...)` predicate that caused #36550, `= ANY(...)` matches only
        # the resources this deletion actually named, so it cannot over-close.
        close_events_with_history(
            cloud_account_id=cloud_account_id,
            where_conditions="(cloud_resource_id = ANY(%s::uuid[]) OR service_key = ANY(%s))",
            params=[resource_ids, service_keys],
            closing_reason="resource_deleted",
            metadata={
                "method": "process_deleted_resources",
                "deleted_count": len(deleted_resources),
                "trigger": "discovery_reported_deletion",
            },
        )

        _apply_tombstones(
            "k8s_pods",
            "cloud_account_id = %s AND tenant_id = %s AND cloud_resource_id = ANY(%s::uuid[])",
            [cloud_account_id, tenant, resource_ids],
            "cloud_resource_id",
            rows,
        )

        _apply_workload_tombstones(cloud_account_id, tenant, resource_ids, rows)


def run_node_discovery(  # noqa: C901
    data: List[Dict[str, Any]],
    tenant: str,
    cloud_account_id: str,
    is_last_batch: bool = True,
    is_first_batch: bool = True,
    metadata: Dict[str, Any] = None,
    is_batch_operation: bool = True,
    batch_id: str = None,
    batch_sequence: int = 1,
):
    resources = []
    metrics = []
    nodes = []
    deleted_resources = []
    all_resources_ids = []

    # Batch-fetch node costs upfront: 1 query instead of 1-per-node
    flavor_region_pairs = set()
    for k8s_data in data:
        if k8s_data.get("deleted"):
            continue
        node_labels = k8s_data.get("node_info", {}).get("labels", {})
        flavor = node_labels.get("node.kubernetes.io/instance-type")
        if flavor:
            region = node_labels.get("topology.kubernetes.io/region", "us-east-1")
            flavor_region_pairs.add((flavor, region))

    cost_map = {}
    if flavor_region_pairs:
        sorted_pairs = sorted(flavor_region_pairs)
        placeholders = ",".join(["(%s,%s)"] * len(sorted_pairs))
        cost_query = (
            f"SELECT resource_type, resource_region, resource_cost"
            f" FROM cloud_resource_details"
            f" WHERE (resource_type, resource_region) IN ({placeholders})"
        )
        cost_params = [val for pair in sorted_pairs for val in pair]
        cost_results = database.run_query(cost_query, cost_params, cursor_factory=extras.RealDictCursor)
        for row in cost_results:
            cost_map[(row["resource_type"], row["resource_region"])] = row["resource_cost"]

    for k8s_data in data:
        cloud_resource_id = generate_uuid_from_string(k8s_data["name"] + cloud_account_id)
        if k8s_data.get("deleted", False):
            deleted_resources.append(cloud_resource_id)
            continue
        else:
            all_resources_ids.append(cloud_resource_id)
        node = {
            "tenant_id": tenant,
            "cloud_account_id": cloud_account_id,
            "cloud_resource_id": cloud_resource_id,
            "name": k8s_data["name"],
            "is_active": not k8s_data.get("deleted", False),
            "node_creation_time": k8s_data.get("node_creation_time"),
        }
        cloud_resource = parse_node_discovery(cloud_account_id, cloud_resource_id, k8s_data, tenant)
        meta = {
            "node_info": k8s_data["node_info"],
            "pods": k8s_data.get("pods"),
            "pods_count": k8s_data.get("pods_count"),
            "external_ip": k8s_data.get("external_ip"),
            "internal_ip": k8s_data.get("internal_ip"),
            "taints": k8s_data.get("taints"),
            "conditions": k8s_data.get("conditions"),
            "resource_version": k8s_data.get("resource_version"),
        }

        node["internal_ip"] = k8s_data.get("internal_ip")
        node["taints"] = k8s_data.get("taints")
        node["external_ip"] = k8s_data.get("external_ip")
        node["conditions"] = k8s_data.get("conditions")
        cloud_resource["tags"] = json.dumps(k8s_data.get("node_info", {}).get("labels"))
        node["labels"] = k8s_data.get("node_info", {}).get("labels")
        cloud_resource["is_active"] = not k8s_data.get("deleted", False)
        date = datetime.combine(datetime.fromtimestamp(k8s_data["updated_at"] / 1000), datetime.min.time())
        parse_node_metrics(tenant, cloud_account_id, date, k8s_data, meta, metrics)
        node["node_type"] = extract_node_type(k8s_data)
        labels = k8s_data.get("node_info", {}).get("labels", {})
        instance_type = labels.get("node.kubernetes.io/instance-type")
        if instance_type:
            node["node_flavor"] = instance_type

        node_region = labels.get("topology.kubernetes.io/region")
        if node_region:
            node["node_region"] = node_region

        if "node_flavor" in node:
            region = node.get("node_region", "us-east-1")
            cost = cost_map.get((node["node_flavor"], region))
            if cost is not None:
                node["cost"] = cost

        zone = labels.get("topology.kubernetes.io/zone")
        if zone:
            node["node_zone"] = zone
        node["memory_capacity"] = meta.get("memory_capacity")
        node["cpu_capacity"] = meta.get("cpu_capacity")
        node["memory_allocatable"] = meta.get("memory_allocatable")
        node["cpu_allocatable"] = meta.get("cpu_allocatable")
        node["cpu_limits"] = meta.get("cpu_limits")
        node["memory_limits"] = meta.get("memory_limits")
        node["meta"] = meta

        cloud_resource["meta"] = json.dumps(meta)
        resources.append(cloud_resource)
        nodes.append(NodeDetails(**node))

    # Stage + gated reconcile (completeness-based for batched snapshots, see
    # stage_batch_and_should_reconcile).
    should_cleanup, cleanup_batch_id = stage_batch_and_should_reconcile(
        cloud_account_id,
        tenant,
        "node",
        [("node", resources)],
        batch_id,
        batch_sequence,
        is_first_batch,
        is_last_batch,
        is_batch_operation,
    )

    logging.debug(
        f"Node discovery batch {cloud_account_id}/{tenant}: {len(nodes)} active nodes, {len(deleted_resources)} "
        f"deleted nodes (first={is_first_batch}, last={is_last_batch})"
    )

    try:
        logging.debug("inserting node cloud_resourses for account_id {}".format(cloud_account_id))
        # Deduplicate node resources by ID to avoid duplicate key violations
        deduplicated_resources = {}
        for resource in resources:
            resource_id = resource.get("id")
            if resource_id:
                deduplicated_resources[resource_id] = resource

        deduped_list = list(deduplicated_resources.values())
        if len(deduped_list) < len(resources):
            logging.warning(
                f"Deduplicated {len(resources) - len(deduped_list)} duplicate node resources for {cloud_account_id}. "
                f"Original: {len(resources)}, After dedup: {len(deduped_list)}"
            )

        _safe_insert_cloud_resources(deduped_list, resources_on_conflict)

        # Deduplicate nodes by cloud_resource_id before insertion
        if len(nodes) > 0:
            unique_nodes = {}
            for node in nodes:
                node_id = node.cloud_resource_id
                if node_id not in unique_nodes:
                    unique_nodes[node_id] = node

            if len(unique_nodes) < len(nodes):
                logging.warning(
                    f"Deduplicated {len(nodes) - len(unique_nodes)} duplicate nodes for {cloud_account_id}. "
                    f"Original: {len(nodes)}, After dedup: {len(unique_nodes)}"
                )

            database.insert_data("k8s_nodes", [asdict(n) for n in unique_nodes.values()], on_conflict=nodes_on_conflict)
        if len(metrics) > 0:
            database.insert_data(
                table_name="cloud_resource_metrics",
                data=metrics,
                on_conflict=metrics_on_conflict,
            )
            try:
                data_list = [m for m in metrics]
                for d in data_list:
                    d["timestamp"] = datetime.strptime(d["timestamp"], "%Y-%m-%d %H:%M:%S")
                    d["tags"] = "{}" if d["tags"] is None else json.dumps(d["tags"])
                clickhouse.insert_data("metrics", data_list)
            except Exception:
                logging.exception(f"Failed to insert row in clickhouse {data_list}")

        # Handle immediate deletions first (nodes explicitly marked as deleted)
        extract_disabled_nodes(cloud_account_id, deleted_resources, tenant)

        # Handle cleanup to mark deleted nodes as inactive
        if should_cleanup:
            logging.info(
                f"Processing final node cleanup for {cloud_account_id}/{tenant} " f"- marking absent nodes as deleted"
            )
            # Extract total count from metadata if available - only use if explicitly provided
            metadata = metadata or {}
            total_nodes = metadata.get("total_nodes") if isinstance(metadata.get("total_nodes"), int) else None

            if metadata:
                logging.info(f"Using metadata for node cleanup - total_nodes: {total_nodes}")

            if should_skip_cleanup(cloud_account_id, "node", Configs):
                logging.info(f"Skipping node cleanup for {cloud_account_id}/{tenant} — ran recently")
            else:
                reconcile_resource_type(cloud_account_id, tenant, "node", total_nodes, cleanup_batch_id)
    except Exception:
        logging.exception(f"Failed to insert row {json.dumps(resources, default=str)}")


def extract_node_type(k8s_data):
    node_type = "on-demand"
    if k8s_data.get("node_info", {}).get("labels", {}).get("karpenter.sh/capacity-type"):
        node_type = k8s_data.get("node_info", {}).get("labels", {}).get("karpenter.sh/capacity-type").lower()
    elif k8s_data.get("node_info", {}).get("labels", {}).get("eks.amazonaws.com/capacityType"):
        node_type = k8s_data.get("node_info", {}).get("labels", {}).get("eks.amazonaws.com/capacityType").lower()
    elif k8s_data.get("node_info", {}).get("labels", {}).get("kubernetes.azure.com/scalesetpriority"):
        node_type = k8s_data.get("node_info", {}).get("labels", {}).get("kubernetes.azure.com/scalesetpriority").lower()
    elif k8s_data.get("node_info", {}).get("labels", {}).get("cloud.google.com/gke-provisioning"):
        gke_node_type = k8s_data.get("node_info", {}).get("labels", {}).get("cloud.google.com/gke-provisioning").lower()
        if gke_node_type == "spot":
            node_type = gke_node_type
    if k8s_data.get("node_info", {}).get("labels", {}).get("spotinst.io/node-lifecycle"):
        node_type = k8s_data.get("node_info", {}).get("labels", {}).get("spotinst.io/node-lifecycle").lower()
        if node_type == "preemptible":
            node_type = "spot"
        elif node_type == "od":
            node_type = "on-demand"
    return node_type


def extract_disabled_nodes(cloud_account_id, deleted_resources, tenant):
    delete_resources(cloud_account_id, deleted_resources)
    if len(deleted_resources) > 0:
        resource_ids = list(deleted_resources)
        record_deleted_nodes(
            database.run_query(
                database.ordered_update(
                    "k8s_nodes",
                    "is_active = false",
                    "cloud_account_id = %s AND tenant_id = %s AND cloud_resource_id = ANY(%s::uuid[]) "
                    "AND is_active = true",
                    returning="t.name",
                ),
                [cloud_account_id, tenant, resource_ids],
            )
        )


def handle_full_load_node_updates(tenant, cloud_account_id, nodes_data):
    node_ids = list(nodes_data)
    record_deleted_nodes(
        database.run_query(
            database.ordered_update(
                "k8s_nodes",
                "is_active = false",
                "cloud_account_id = %s AND tenant_id = %s AND cloud_resource_id != ALL(%s) AND is_active = true",
                returning="t.name",
            ),
            [cloud_account_id, tenant, node_ids],
        )
    )

    database.run_query(
        database.ordered_update(
            "cloud_resourses",
            "is_active = false, status = 'Inactive'",
            "account = %s AND external_resource_id != ALL(%s) AND is_active = true",
        ),
        [cloud_account_id, node_ids],
    )


def parse_node_metrics(tenant_id, cloud_account_id, date, k8s_data, meta, metrics):
    if "memory_capacity" in k8s_data:
        metrics.append(
            get_metric_data(
                tenant_id, cloud_account_id, k8s_data["name"], date, "memory_capacity", cloud_account_id, k8s_data
            )
        )
        meta["memory_capacity"] = k8s_data["memory_capacity"]
    if "memory_allocatable" in k8s_data:
        metrics.append(
            get_metric_data(
                tenant_id, cloud_account_id, k8s_data["name"], date, "memory_allocatable", cloud_account_id, k8s_data
            )
        )
        meta["memory_allocatable"] = k8s_data["memory_allocatable"]
    if "memory_allocated" in k8s_data:
        metrics.append(
            get_metric_data(
                tenant_id, cloud_account_id, k8s_data["name"], date, "memory_allocated", cloud_account_id, k8s_data
            )
        )
        meta["memory_allocated"] = k8s_data["memory_allocated"]
    if "cpu_capacity" in k8s_data:
        metrics.append(
            get_metric_data(
                tenant_id, cloud_account_id, k8s_data["name"], date, "cpu_capacity", cloud_account_id, k8s_data
            )
        )
        meta["cpu_capacity"] = k8s_data["cpu_capacity"]
    if "cpu_allocatable" in k8s_data:
        metrics.append(
            get_metric_data(
                tenant_id, cloud_account_id, k8s_data["name"], date, "cpu_allocatable", cloud_account_id, k8s_data
            )
        )
        meta["cpu_allocatable"] = k8s_data["cpu_allocatable"]
    if "cpu_allocated" in k8s_data:
        metrics.append(
            get_metric_data(
                tenant_id, cloud_account_id, k8s_data["name"], date, "cpu_allocated", cloud_account_id, k8s_data
            )
        )
        meta["cpu_allocated"] = k8s_data["cpu_allocated"]
    if "pods_count" in k8s_data:
        metrics.append(
            get_metric_data(
                tenant_id, cloud_account_id, k8s_data["name"], date, "pods_count", cloud_account_id, k8s_data
            )
        )
        meta["pods_count"] = k8s_data["pods_count"]
    if "cpu_limits" in k8s_data:
        metrics.append(
            get_metric_data(
                tenant_id, cloud_account_id, k8s_data["name"], date, "cpu_limits", cloud_account_id, k8s_data
            )
        )
        meta["cpu_limits"] = k8s_data["cpu_limits"]
    if "memory_limits" in k8s_data:
        metrics.append(
            get_metric_data(
                tenant_id, cloud_account_id, k8s_data["name"], date, "memory_limits", cloud_account_id, k8s_data
            )
        )
        meta["memory_limits"] = k8s_data["memory_limits"]


def parse_node_discovery(cloud_account_id, cloud_resource_id, k8s_data, tenant):
    cloud_resource = {
        "id": cloud_resource_id,
        "region": "global",
        "arn": "k8s://" + k8s_data["name"],
        "tenant": tenant,
        "first_seen": k8s_data["node_creation_time"],
        "last_seen": utc_from_epoch_millis(k8s_data["updated_at"]).isoformat(),
        "resourse_id": k8s_data["name"],
        "name": k8s_data["name"],
        "account": cloud_account_id,
        "cloud_provider": "K8s",
        "type": "node",
        "service_name": "kubernetes",
        "external_resource_id": cloud_resource_id,
    }
    return cloud_resource


def _apply_workload_tombstones(cloud_account_id, tenant, resource_ids, rows) -> None:
    """Apply tombstones to k8s_workloads in two passes: rows already inactive
    (a reconcile got there first) only gain the markers, so the stale-upsert
    guard holds here as it does in cloud_resourses; active rows are deactivated
    and reported to the knowledge graph, which wants each deletion once."""
    scope = "cloud_account_id = %s AND tenant_id = %s AND cloud_resource_id = ANY(%s::uuid[]) AND "
    params = [cloud_account_id, tenant, resource_ids]
    _apply_tombstones("k8s_workloads", scope + "is_active IS NOT TRUE", params, "cloud_resource_id", rows)
    record_deleted_workloads(
        _apply_tombstones(
            "k8s_workloads",
            scope + "is_active = true",
            params,
            "cloud_resource_id",
            rows,
            returning="t.cloud_resource_id, t.kind",
        )
    )


def delete_resources(cloud_account_id, deleted_resources):
    if len(deleted_resources) > 0:
        resource_ids = list(deleted_resources)
        database.run_query(
            database.ordered_update(
                "cloud_resourses",
                "is_active = false, status = 'Inactive'",
                "account = %s AND external_resource_id = ANY(%s)",
            ),
            [cloud_account_id, resource_ids],
        )


def _job_rows(_id, cloud_account_id, k8s_data, tenant):
    """The cloud_resourses row and the k8s_workloads fields for one Job item."""
    # The agent names this value `updated_at` for Jobs and CronJobs but
    # `update_time` for Deployments/StatefulSets/DaemonSets (jobDict vs
    # serviceDict). Resolve it once, accept either name, and use it for both
    # halves of the record -- they used to read different keys, so the
    # cloud_resourses row was correct while the k8s_workloads row fell through
    # to `or 0` and landed at 1970-01-01. On dev that was every Job (82) and
    # every CronJob (4), while no other kind was affected. Accepting either
    # name fixes agents that are already deployed.
    seen_at_ms = k8s_data.get("update_time") or k8s_data.get("updated_at") or 0
    cloud_resource = {
        "id": _id,
        "region": "global",
        "arn": "k8s://" + k8s_data["service_key"],
        "tenant": tenant,
        "first_seen": k8s_data["created_at"],
        "last_seen": utc_from_epoch_millis(seen_at_ms).isoformat(),
        "resourse_id": k8s_data["service_key"],
        "name": k8s_data["name"],
        "account": cloud_account_id,
        "cloud_provider": "K8s",
        "type": k8s_data["type"],
        "service_name": "kubernetes",
        "external_resource_id": _id,
    }

    meta = {
        "job_data": k8s_data["job_data"],
        "controllerKind": k8s_data["type"],
        "namespace": k8s_data["namespace"],
        "resource_version": k8s_data.get("resource_version"),
        "uid": k8s_data.get("uid"),
    }
    if "cpu_req" in k8s_data:
        meta["cpu_req"] = k8s_data["cpu_req"]
    if "mem_req" in k8s_data:
        meta["mem_req"] = k8s_data["mem_req"]
    if "labels" in k8s_data["job_data"]:
        cloud_resource["tags"] = json.dumps(k8s_data["job_data"]["labels"])
    if "status" in k8s_data:
        meta["status"] = k8s_data["status"]
    if "completions" in k8s_data:
        meta["completions"] = k8s_data["completions"]

    cloud_resource["is_active"] = not k8s_data["deleted"]
    cloud_resource["meta"] = json.dumps(meta)

    job = {
        "tenant_id": tenant,
        "cloud_account_id": cloud_account_id,
        "cloud_resource_id": _id,
        "external_id": k8s_data["service_key"],
        "namespace": k8s_data["namespace"],
        "is_active": not k8s_data.get("is_deleted", False),
        "creation_time": k8s_data.get("created_at"),
        "labels": k8s_data.get("config", {}).get("labels", {}),
        "meta": meta,
        "name": k8s_data.get("name", ""),
        "last_seen": utc_from_epoch_millis(seen_at_ms).isoformat(),
        "kind": k8s_data.get("type", ""),
    }
    return cloud_resource, job


def run_job_discovery(
    data: List[Dict[str, Any]],
    tenant: str,
    cloud_account_id: str,
    is_last_batch: bool = True,
    is_first_batch: bool = True,
    metadata: Dict[str, Any] = None,
    full_load: bool = False,
    is_batch_operation: bool = True,
    batch_id: str = None,
    batch_sequence: int = 1,
):
    resources = []
    metrics = []
    deleted_resources = []
    tombstones: Dict[str, Dict[str, Any]] = {}
    jobs = []
    resources = {}
    duplicate_count = 0
    # Placeholder rows for deleted Jobs with no row yet (see
    # _insert_tombstone_placeholders), keyed by id.
    placeholders: Dict[str, Any] = {}
    for k8s_data in data:
        _id = generate_uuid_from_string(k8s_data["service_key"] + cloud_account_id)
        if k8s_data["deleted"]:
            tombstone = _tombstone(_id, k8s_data)
            if _id not in tombstones:
                deleted_resources.append(_id)
            if _newer_tombstone(tombstones.get(_id), tombstone):
                tombstones[_id] = tombstone
                try:
                    cloud_resource, job = _job_rows(_id, cloud_account_id, k8s_data, tenant)
                except (KeyError, TypeError, AttributeError, ValueError):
                    # Too sparse to build a row: applied to existing rows only.
                    continue
                _tombstone_markers(job["meta"], tombstone)
                cloud_resource["meta"] = json.dumps(job["meta"])
                job["is_active"] = False
                placeholders[_id] = (cloud_resource, WorkloadDetails(**job))
            continue
        cloud_resource, job = _job_rows(_id, cloud_account_id, k8s_data, tenant)
        if _id not in resources:
            resources[_id] = cloud_resource
            jobs.append((WorkloadDetails(**job)))
        else:
            duplicate_count += 1

    if duplicate_count > 0:
        logging.warning(
            f"Dropped {duplicate_count} duplicate jobs from agent for {cloud_account_id} "
            f"(received {len(data)}, unique {len(resources)})"
        )

    # Stage + gated reconcile (completeness-based for batched snapshots, see
    # stage_batch_and_should_reconcile).
    should_cleanup, cleanup_batch_id = stage_batch_and_should_reconcile(
        cloud_account_id,
        tenant,
        "job",
        [("Job", list(resources.values()))],
        batch_id,
        batch_sequence,
        is_first_batch,
        is_last_batch,
        is_batch_operation,
    )

    logging.debug(
        f"Job discovery batch {cloud_account_id}/{tenant}: {len(jobs)} active jobs, "
        f"{len(deleted_resources)} deleted (first={is_first_batch}, last={is_last_batch})"
    )

    update_jobs(
        cloud_account_id,
        deleted_resources,
        jobs,
        metrics,
        list(resources.values()),
        tenant,
        full_load,
        should_cleanup,
        is_first_batch,
        metadata,
        cleanup_batch_id,
        tombstones,
        list(placeholders.values()),
    )


def update_jobs(
    cloud_account_id,
    deleted_resources,
    jobs,
    metrics,
    resources,
    tenant,
    full_load: bool = False,
    should_cleanup: bool = True,
    is_first_batch: bool = True,
    metadata: Dict[str, Any] = None,
    cleanup_batch_id: str = None,
    tombstones: Optional[Dict[str, Dict[str, Any]]] = None,
    placeholders: Optional[list] = None,
):
    try:
        logging.debug("inserting job cloud_resourses for account_id {}".format(cloud_account_id))
        _safe_insert_cloud_resources(resources, resources_on_conflict)

        # Handle immediate deletions from current batch, skipping any older than
        # the stored row (see process_deleted_resources).
        if len(deleted_resources) > 0:
            if placeholders:
                _insert_tombstone_placeholders([r for r, _ in placeholders], [], [j for _, j in placeholders])
            rows = _tombstone_rows(deleted_resources, tombstones)
            resource_ids = [
                r[0]
                for r in _apply_tombstones(
                    "cloud_resourses",
                    "account = %s AND external_resource_id = ANY(%s)",
                    [cloud_account_id, list(deleted_resources)],
                    "external_resource_id",
                    rows,
                    also_set=", status = 'Inactive'",
                    returning="t.external_resource_id",
                )
                or []
            ]
            if resource_ids:
                _apply_tombstones(
                    "k8s_workloads",
                    "cloud_account_id = %s AND tenant_id = %s AND cloud_resource_id = ANY(%s::uuid[])",
                    [cloud_account_id, tenant, resource_ids],
                    "cloud_resource_id",
                    _tombstone_rows(resource_ids, tombstones),
                )

        # Handle cleanup to mark deleted jobs as inactive
        if should_cleanup:
            logging.info(
                f"Processing final job cleanup for {cloud_account_id}/{tenant} " f"- marking absent jobs as deleted"
            )
            # Extract total count from metadata if available - only use if explicitly provided
            metadata = metadata or {}
            total_jobs = metadata.get("total_jobs") if isinstance(metadata.get("total_jobs"), int) else None

            if metadata:
                logging.info(f"Using metadata for job cleanup - total_jobs: {total_jobs}")

            if should_skip_cleanup(cloud_account_id, "Job", Configs):
                logging.info(f"Skipping job cleanup for {cloud_account_id}/{tenant} — ran recently")
            else:
                reconcile_resource_type(cloud_account_id, tenant, "Job", total_jobs, cleanup_batch_id)

        if len(jobs) > 0:
            logging.debug("inserting k8s_workloads for account_id {}".format(cloud_account_id))
            # Deduplicate jobs by cloud_resource_id before insertion
            unique_jobs = {}
            for job in jobs:
                job_id = job.cloud_resource_id
                if job_id not in unique_jobs:
                    unique_jobs[job_id] = job

            if len(unique_jobs) < len(jobs):
                logging.warning(
                    f"Deduplicated {len(jobs) - len(unique_jobs)} duplicate jobs for {cloud_account_id}. "
                    f"Original: {len(jobs)}, After dedup: {len(unique_jobs)}"
                )

            # Also deduplicate by secondary constraint (namespace, name, kind) and clean stale rows
            deduped_jobs = _deduplicate_workloads_by_identity(list(unique_jobs.values()))
            _clean_stale_workloads(cloud_account_id, tenant, deduped_jobs)
            database.insert_data("k8s_workloads", [asdict(p) for p in deduped_jobs], on_conflict=workload_on_conflict)
    except Exception:
        logging.exception(
            "Failed to insert jobs for account %s (%d jobs, %d resources)", cloud_account_id, len(jobs), len(resources)
        )


def run_namespace_discovery(
    data: List[Dict[str, Any]],
    tenant: str,
    cloud_account_id: str,
    full_load: bool = False,
    is_last_batch: bool = True,
    is_first_batch: bool = True,
    metadata: Dict[str, Any] = None,
    is_batch_operation: bool = True,
    batch_id: str = None,
    batch_sequence: int = 1,
):
    namespaces = []
    namespace_resources = []

    for k8s_data in data:
        # A namespace the API server has begun deleting keeps appearing in every
        # snapshot -- for months, when a finalizer is stuck -- and the agent
        # hardcodes `deleted: false` for all of them, so `deleted` alone never
        # retires one. Its contents are already reaped (no default ServiceAccount,
        # no kube-root-ca.crt ConfigMap), so it is gone for every practical
        # purpose and must not be offered as a live namespace. The agent has sent
        # status.phase all along (runner/pkg/discovery/converters.go
        # convertNamespace) and we simply dropped it. `or "Active"` rather than
        # a .get() default so a missing key and an explicit null both fall back,
        # keeping an agent too old to send phase behaving exactly as before.
        is_live = not k8s_data.get("deleted", False) and (k8s_data.get("phase") or "Active") != "Terminating"

        namespace = {
            "name": k8s_data["name"],
            "tenant_id": tenant,
            "cloud_account_id": cloud_account_id,
            "creation_time": k8s_data["creation_time"],
            "workload_count": k8s_data["workload_count"],
            "pod_count": k8s_data["pod_count"],
            "is_active": is_live,
        }

        # Create a mock resource for active resources tracking
        namespace_resource = {
            "external_resource_id": k8s_data["name"],
            "resourse_id": k8s_data["name"],
            "type": "Namespace",
        }

        namespaces.append(NamespaceDetails(**namespace))
        if is_live:
            namespace_resources.append(namespace_resource)

    # Stage + gated reconcile (completeness-based for batched snapshots, see
    # stage_batch_and_should_reconcile).
    should_cleanup, cleanup_batch_id = stage_batch_and_should_reconcile(
        cloud_account_id,
        tenant,
        "namespace",
        [("Namespace", namespace_resources)],
        batch_id,
        batch_sequence,
        is_first_batch,
        is_last_batch,
        is_batch_operation,
    )

    deleted_count = len([n for n in namespaces if not n.is_active])
    active_count = len(namespace_resources)
    logging.debug(
        f"Namespace discovery batch {cloud_account_id}/{tenant}: {active_count} active namespaces, "
        f"{deleted_count} deleted (first={is_first_batch}, last={is_last_batch})"
    )

    if len(namespaces) > 0:
        # Deduplicate namespaces by cloud_resource_id (using name + cloud_account_id as identifier)
        unique_namespaces = {}
        for namespace in namespaces:
            # Use a combination of tenant, cloud_account_id and name as unique key
            ns_key = f"{namespace.tenant_id}#{namespace.cloud_account_id}#{namespace.name}"
            if ns_key not in unique_namespaces:
                unique_namespaces[ns_key] = namespace

        if len(unique_namespaces) < len(namespaces):
            logging.warning(
                f"Deduplicated {len(namespaces) - len(unique_namespaces)} duplicate namespaces for {cloud_account_id}. "
                f"Original: {len(namespaces)}, After dedup: {len(unique_namespaces)}"
            )

        database.insert_data(
            "k8s_namespaces", [asdict(n) for n in unique_namespaces.values()], on_conflict=namespace_on_conflict
        )

    # Handle cleanup to mark deleted namespaces as inactive
    if should_cleanup:
        logging.info(
            f"Processing final namespace cleanup for {cloud_account_id}/{tenant} - marking absent namespaces "
            f"as deleted"
        )
        # Extract total count from metadata if available - only use if explicitly provided
        metadata = metadata or {}
        total_namespaces = (
            metadata.get("total_namespaces") if isinstance(metadata.get("total_namespaces"), int) else None
        )

        if metadata:
            logging.info(f"Using metadata for namespace cleanup - total_namespaces: {total_namespaces}")

        if should_skip_cleanup(cloud_account_id, "Namespace", Configs):
            logging.info(f"Skipping namespace cleanup for {cloud_account_id}/{tenant} — ran recently")
        else:
            reconcile_resource_type(cloud_account_id, tenant, "Namespace", total_namespaces, cleanup_batch_id)


def get_metric_data(
    tenant_id: str, cloud_account_id: str, resource_id: str, date: datetime, key: str, cloud_id: str, data: Dict
) -> Dict[str, Any]:
    cloud_resource_metric = {
        "cloud_resource_id": generate_uuid_from_string(resource_id + cloud_id),
        "timestamp": date.strftime("%Y-%m-%d %H:%M:%S"),
        "metric": str(key),
        "metric_type": "g",
        "tags": {"name": resource_id, "type": "node"},
        "value": data[key],
        "cloud_account_id": cloud_account_id,
        "tenant_id": tenant_id,
    }
    return cloud_resource_metric


def get_active_resources(tenant: str, cloud_account_id: str, filter_params: Dict) -> list[dict[str, Any]]:
    if "type" not in filter_params:
        raise RuntimeError("Please specify resource type")
    types = filter_params["type"]
    active_resource = []
    if "events" in types:
        active_resource.extend(get_open_issues(tenant, cloud_account_id))
        return active_resource
    if "Namespace" in types:
        active_resource.extend(get_active_namespaces(tenant, cloud_account_id))
        return active_resource
    if "node" in types:
        active_resource.extend(get_active_nodes(tenant, cloud_account_id))
        return active_resource
    if "Job" in types:
        active_resource.extend(get_active_job(tenant, cloud_account_id))
        return active_resource

    active_resource.extend(get_active_pod(cloud_account_id))
    active_resource.extend(get_active_workload(tenant, cloud_account_id))
    return active_resource


def generate_service(d, meta):
    config = {}
    ready_pods = 0
    total_pods = 0
    restart_count = 0
    status = None
    if "config" in meta:
        config = meta["config"]
    if "ready_pods" in meta:
        ready_pods = meta["ready_pods"]
    if "total_pods" in meta:
        total_pods = meta["total_pods"]
    if "status" in meta:
        status = meta["status"]
    if "restart_count" in meta:
        restart_count = meta["restart_count"]
    t = {
        "name": d[0],
        "type": d[1],
        "namespace": meta["namespace"],
        "config": config,
        "ready_pods": ready_pods,
        "total_pods": total_pods,
        "service_key": d[5],
        "status": status,
        "restart_count": restart_count,
    }
    return t


def generate_node_type(name, meta):
    t = {
        "name": name,
        "conditions": meta["conditions"],
        "node_info": meta["node_info"],
        "pods_count": 0,
        "internal_ip": meta["internal_ip"],
        "external_ip": meta["external_ip"],
        "memory_capacity": 0,
        "memory_allocatable": 0,
        "memory_allocated": 0,
        "cpu_capacity": 0,
        "cpu_allocatable": 0,
        "cpu_allocated": 0,
    }
    if "taints" in meta:
        t["taints"] = meta["taints"]
    if "memory_capacity" in meta:
        t["memory_capacity"] = meta["memory_capacity"]
    if "memory_allocatable" in meta:
        t["memory_allocatable"] = meta["memory_allocatable"]
    if "memory_allocated" in meta:
        t["memory_allocated"] = meta["memory_allocated"]
    if "cpu_capacity" in meta:
        t["cpu_capacity"] = meta["cpu_capacity"]
    if "cpu_allocatable" in meta:
        t["cpu_allocatable"] = meta["cpu_allocatable"]
    if "cpu_allocated" in meta:
        t["cpu_allocated"] = meta["cpu_allocated"]
    if "pods_count" in meta:
        t["pods_count"] = meta["pods_count"]
    return t


def generate_job_type(name, service_key, meta):
    t = {"name": name, "service_key": service_key, "namespace": meta["namespace"]}
    if "job_data" in meta:
        t["job_data"] = meta["job_data"]
    if "cpu_req" in meta:
        t["cpu_req"] = meta["cpu_req"]
    if "mem_req" in meta:
        t["mem_req"] = meta["mem_req"]
    if "status" in meta:
        t["status"] = meta["status"]
    if "completions" in meta:
        t["completions"] = meta["completions"]
    return t


def get_open_issues(tenant: str, cloud_account_id: str) -> list[dict[str, Any]]:
    select_sql = (
        "SELECT subject_type, CASE WHEN service_key IS NULL OR service_key = '' THEN subject_name ELSE service_key "
        "END AS service_key FROM events WHERE status != 'CLOSED' AND cloud_account_id = %s AND tenant = %s "
        "GROUP BY cloud_account_id, tenant, subject_type, service_key, subject_name"
    )
    rows = database.run_query(select_sql, [cloud_account_id, tenant])
    open_issues = []
    for row in rows:
        issue = {"type": row[0], "service_key": row[1]}
        open_issues.append(issue)
    return open_issues


def get_active_namespaces(tenant: str, cloud_account_id: str) -> list[dict[str, Any]]:
    select_sql = "SELECT name FROM k8s_namespaces WHERE is_active = true AND cloud_account_id = %s AND tenant_id = %s"
    rows = database.run_query(select_sql, [cloud_account_id, tenant])
    active_namespace = []
    for row in rows:
        namespace = {"name": row[0]}
        active_namespace.append(namespace)
    return active_namespace


def get_active_pod(cloud_account_id: str) -> list[dict[str, Any]]:
    select_sql = "SELECT external_id, name, meta FROM k8s_pods WHERE is_active = true AND cloud_account_id = %s"
    resource_type = "pod"
    rows = database.run_query(select_sql, [cloud_account_id], cursor_factory=extras.RealDictCursor)
    active_pods = []
    for row in rows:
        meta = row.get("meta", {})
        t = parse_active_service(meta, row, resource_type)
        active_pods.append(t)
    return active_pods


def get_active_job(tenant: str, cloud_account_id: str) -> list[dict[str, Any]]:
    select_sql = (
        "SELECT external_id, name, meta, kind FROM k8s_workloads "
        "WHERE is_active = true AND cloud_account_id = %s AND tenant_id = %s AND kind = 'Job'"
    )

    rows = database.run_query(select_sql, [cloud_account_id, tenant], cursor_factory=extras.RealDictCursor)
    active_workloads = []
    for row in rows:
        resource_type = row["kind"]
        meta = row.get("meta", {})
        t = parse_active_service(meta, row, resource_type)
        active_workloads.append(t)
    return active_workloads


def get_active_workload(tenant: str, cloud_account_id: str) -> list[dict[str, Any]]:
    select_sql = (
        "SELECT external_id, name, meta, kind FROM k8s_workloads "
        "WHERE is_active = true AND cloud_account_id = %s AND tenant_id = %s"
    )

    rows = database.run_query(select_sql, [cloud_account_id, tenant], cursor_factory=extras.RealDictCursor)
    active_workloads = []
    for row in rows:
        resource_type = row["kind"]
        meta = row.get("meta", {})
        t = parse_active_service(meta, row, resource_type)
        active_workloads.append(t)
    return active_workloads


def get_active_nodes(tenant: str, cloud_account_id: str) -> list[dict[str, Any]]:
    select_sql = "SELECT name, meta FROM k8s_nodes WHERE is_active = true AND cloud_account_id = %s AND tenant_id = %s"

    rows = database.run_query(select_sql, [cloud_account_id, tenant], cursor_factory=extras.RealDictCursor)
    active_nodes = []
    for row in rows:
        meta = row.get("meta", {})
        t = generate_node_type(row["name"], meta)
        active_nodes.append(t)
    return active_nodes


def parse_active_service(meta, row, resource_type):
    t = {
        "name": row.get("name"),
        "type": resource_type,
        "namespace": meta["namespace"],
        "service_key": row.get("external_id"),
    }
    if "config" in row["meta"]:
        t["config"] = meta["config"]
    if "ready_pods" in meta:
        t["ready_pods"] = meta["ready_pods"]
    if "total_pods" in meta:
        t["total_pods"] = meta["total_pods"]
    if "status" in meta:
        t["status"] = meta["status"]
    if "restart_count" in meta:
        t["restart_count"] = meta["restart_count"]
    if "job_data" in meta:
        t["job_data"] = meta["job_data"]
    if "cpu_req" in meta:
        t["cpu_req"] = meta["cpu_req"]
    if "mem_req" in meta:
        t["mem_req"] = meta["mem_req"]
    if "status" in meta:
        t["status"] = meta["status"]
    if "completions" in meta:
        t["completions"] = meta["completions"]
    return t


def close_events_with_history(
    cloud_account_id: str,
    where_conditions: str,
    params: List[Any],
    closing_reason: str,
    metadata: Dict[str, Any] = None,
):
    """
    Helper to close events and track history with rich context.

    Args:
        cloud_account_id: Cloud account ID
        where_conditions: SQL WHERE clause conditions (e.g., "service_key = ANY(%s)")
        params: Query parameters
        closing_reason: Reason for closure (e.g., "workload_deleted", "service_inactive", "node_removed")
        metadata: Additional context (e.g., {"deleted_services": [...], "method": "discovery"})
    """
    import hashlib

    # Build parameterized queries - cloud_account_id is the first param, then caller's params
    all_params = [cloud_account_id] + params

    # Get affected events before closing them
    select_query = (
        "SELECT id, tenant, cloud_account_id, status "
        f"FROM events WHERE cloud_account_id = %s AND {where_conditions} AND status != 'CLOSED'"
    )

    try:
        affected_events = database.run_query(select_query, all_params, cursor_factory=extras.RealDictCursor)

        # Batch insert history for all events at once (avoid N+1 queries)
        if affected_events:
            history_records = []
            for event in affected_events:
                old_value = event.get("status", "FIRING")
                new_value = "CLOSED"

                # Generate deterministic ID (same logic as Go)
                old_json = json.dumps(old_value, sort_keys=True)
                new_json = json.dumps(new_value, sort_keys=True)
                fingerprint = f"{event['id']}|status|{old_json}|{new_json}"
                history_id = hashlib.sha256(fingerprint.encode()).hexdigest()[:32]

                history_records.append(
                    {
                        "id": history_id,
                        "event_id": event["id"],
                        "tenant_id": event.get("tenant"),
                        "cloud_account_id": event.get("cloud_account_id"),
                        "change_type": "status",
                        "old_value": json.dumps(old_value),
                        "new_value": json.dumps(new_value),
                        "change_reason": closing_reason,
                        "metadata": json.dumps(metadata) if metadata else None,
                    }
                )

            # Batch insert all history records in one query (replaces N individual inserts)
            if history_records:
                try:
                    database.insert_data("event_history", history_records, on_conflict="ON CONFLICT (id) DO NOTHING")
                except Exception:
                    logging.exception("Failed to batch insert event history")
                    # Don't fail - history is not critical, continue with closure

        # Now close the events
        # Reconcile, deletions and recovered workloads close events for the same
        # account concurrently with different predicates; locking the rows in id
        # order keeps those closes from deadlocking each other.
        update_query = database.ordered_update(
            "events",
            "status = 'CLOSED', ends_at = now()",
            f"cloud_account_id = %s AND {where_conditions} AND status != 'CLOSED'",
        )
        database.run_query(update_query, all_params)

        logging.debug(
            f"Closed {len(affected_events)} events with reason: {closing_reason}",
            extra={"cloud_account_id": cloud_account_id, "closing_reason": closing_reason},
        )

    except Exception:
        logging.exception(f"Failed to close events with history tracking for reason: {closing_reason}")
        raise


def run_status_update(data: Dict[str, Any], tenant: str, cloud_account_id: str):
    service_keys = []
    for value in data:
        # "running" is NOT a recovery signal: a pod stuck in CrashLoopBackOff reports
        # phase=Running between restarts, so accepting it closed live crashloop events
        # the moment the legacy agent reported a status change. "succeeded" is terminal
        # and safe. Workload-level recovery is handled by
        # close_events_for_recovered_workloads, which uses ready_pods/total_pods.
        if "new_status" in value and value["new_status"].lower() == "succeeded":
            service_keys.append(value["service_key"])

    if len(service_keys) == 0:
        return

    # Close events with history tracking
    close_events_with_history(
        cloud_account_id=cloud_account_id,
        where_conditions="service_key = ANY(%s) AND source != 'prometheus'",
        params=[service_keys],
        closing_reason="workload_status_resolved",
        metadata={
            "method": "discovery",
            "resolved_workloads": service_keys,
            "trigger": "workload_status_succeeded_or_running",
        },
    )


def run_resolved_services(service_keys: List[str], tenant: str, cloud_account_id: str):
    if len(service_keys) == 0:
        return

    # Close events with history tracking
    # Note: Don't store deleted_services list in metadata to avoid TOAST bloat
    close_events_with_history(
        cloud_account_id=cloud_account_id,
        where_conditions="service_key = ANY(%s) AND source != 'prometheus'",
        params=[service_keys],
        closing_reason="service_deleted",
        metadata={"method": "discovery", "deleted_count": len(service_keys), "trigger": "service_no_longer_exists"},
    )


def run_resolved_namespace(namespace: List[str], tenant: str, cloud_account_id: str):
    if len(namespace) == 0:
        return

    database.run_query(
        database.ordered_update(
            "k8s_namespaces",
            "is_active = false",
            "cloud_account_id = %s AND name = ANY(%s) AND tenant_id = %s",
        ),
        [cloud_account_id, namespace, tenant],
    )


def run_resolved_node_services(service_keys: List[str], tenant: str, cloud_account_id: str):
    if len(service_keys) == 0:
        return

    # Close events with history tracking
    # Note: Don't store removed_nodes list in metadata to avoid TOAST bloat
    close_events_with_history(
        cloud_account_id=cloud_account_id,
        where_conditions="subject_name = ANY(%s) AND source != 'prometheus'",
        params=[service_keys],
        closing_reason="node_removed",
        metadata={"method": "discovery", "removed_count": len(service_keys), "trigger": "node_no_longer_exists"},
    )
