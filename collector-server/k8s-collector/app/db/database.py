import json
import os
import random
import re
import threading
import time
from urllib.parse import urlparse, unquote, parse_qs
import psycopg2.pool
import logging
from typing import Callable, List, Union, Optional, Dict, Any, Tuple, TypeVar
from psycopg2 import sql
from config import Configs
from metrics import otel_metrics

T = TypeVar("T")

DB_POOL = None
logger = logging.getLogger(__name__)
DB_POOL_LOCK = threading.Lock()
_PUTCONN_FAIL_MSG = "Failed to return connection to pool, closing it directly"

# A deadlock aborts one of the two transactions; every statement this module runs
# is its own transaction and every discovery write is an idempotent upsert or a
# guarded UPDATE, so the victim can simply run again. The ordering below (sorted
# upserts, ordered_update/ordered_delete) is what keeps deadlocks from happening;
# this retry only covers what the ordering cannot, such as secondary unique indexes.
DEADLOCK_SQLSTATE = "40P01"
DEADLOCK_ATTEMPTS = 3

# Row-lock order per table. Every multi-row write to these tables takes its row
# locks in this order, so two writers for the same account can wait on each other
# but never in a cycle. The first element is the table's unique key (what the
# ordered subselect is joined on); the second is the ORDER BY that matches the
# order insert_data sorts upserts into within one account. Text keys sort with
# COLLATE "C" (byte order, the same as Python's str ordering); uuid keys already
# sort bytewise, which matches their lowercase hex strings.
LOCK_ORDER: Dict[str, Tuple[Tuple[str, ...], str]] = {
    "cloud_resourses": (("id",), 'external_resource_id COLLATE "C"'),
    "k8s_pods": (("cloud_resource_id", "tenant_id", "cloud_account_id"), "cloud_resource_id"),
    "k8s_workloads": (("cloud_resource_id", "tenant_id", "cloud_account_id"), "cloud_resource_id"),
    "k8s_nodes": (("cloud_resource_id", "tenant_id", "cloud_account_id"), "cloud_resource_id"),
    "k8s_namespaces": (("tenant_id", "name", "cloud_account_id"), 'name COLLATE "C"'),
    "active_resources": (
        ("cloud_account_id", "external_resource_id", "tenant_id", "resource_type"),
        'external_resource_id COLLATE "C", resource_type COLLATE "C"',
    ),
    "events": (("id",), "id"),
}

_CONFLICT_TARGET = re.compile(r"ON\s+CONFLICT\s*\(([^)]*)\)", re.IGNORECASE)


def sanitize_string_for_postgres(value):
    """
    Sanitize string values to remove null bytes that cause PostgreSQL errors.
    This handles both actual null bytes (\x00) and unicode null byte escape sequences (\\u0000).

    :param value: The value to sanitize
    :return: Sanitized value with null bytes removed
    """
    if isinstance(value, str):
        # Remove actual null bytes
        sanitized = value.replace("\x00", "")
        # Remove unicode null byte escape sequences that would be converted to null bytes by PostgreSQL JSON parser
        sanitized = sanitized.replace("\\u0000", "")
        return sanitized
    return value


def create_db_connection_pool() -> psycopg2.pool.AbstractConnectionPool:
    global DB_POOL
    if DB_POOL is None:
        with DB_POOL_LOCK:
            # Double-check locking to prevent race condition
            if DB_POOL is None:
                # Names this pool's connections in pg_stat_activity so connection use
                # can be attributed per service; libpq reads PGAPPNAME. A value already
                # set wins.
                mode = os.getenv("COLLECTOR_MODE", "both")
                os.environ.setdefault("PGAPPNAME", "k8s-collector-worker" if mode == "worker" else "k8s-collector")
                parsed_url = urlparse(Configs.COLLECTOR_DB_URL)
                query_params = parse_qs(parsed_url.query)
                sslmode = query_params.get("sslmode", ["require"])[0]
                DB_POOL = psycopg2.pool.ThreadedConnectionPool(
                    minconn=2,
                    maxconn=20,
                    database=parsed_url.path[1:],
                    user=unquote(parsed_url.username) if parsed_url.username else None,
                    password=unquote(parsed_url.password) if parsed_url.password else None,
                    host=parsed_url.hostname,
                    port=parsed_url.port,
                    sslmode=sslmode,
                    # The default-provider audit trigger maps this to the
                    # K8S_COLLECTOR_SERVICE actor when no audit context is set.
                    application_name="k8s-collector",
                )
    return DB_POOL


def select_data(
    table_name: str, columns: List[str] = [], conditions: Dict[str, Any] = {}, cursor_factory=None
) -> List[Any]:
    # NOTE: columns and condition keys are intentionally passed through as raw
    # SQL fragments — callers in this collector legitimately pass JSON-extract
    # expressions like "(meta ->> 'name' :: text)" (see handlers/transformer.py).
    # All callers in this module use static literals; do NOT pass user-supplied
    # strings as columns/conditions/table_name without an allowlist.
    conn = None
    try:
        conn = create_db_connection_pool().getconn()
        with conn.cursor(cursor_factory=cursor_factory) as cur:
            if not columns:
                columns = ["*"]
            column_str = ", ".join(columns)

            query = f"SELECT {column_str} FROM {table_name}"
            if conditions:
                condition_str = " AND ".join([f"{k}=%s" for k in conditions.keys()])
                query += f" WHERE {condition_str}"
                values = tuple(conditions.values())
                cur.execute(query, values)
            else:
                cur.execute(query)

            rows: List[Any] = cur.fetchall()

            logger.debug(f"Selected data from {table_name} table")

            return rows
    except Exception as e:
        logger.exception(f"Error selecting data from {table_name} table: {e}")
        # A failed statement aborts the transaction; roll it back so this
        # connection isn't returned to the pool in a poisoned state.
        if conn:
            try:
                conn.rollback()
            except Exception:
                pass
        raise
    finally:
        if conn:
            try:
                create_db_connection_pool().putconn(conn)
            except Exception:
                logger.exception(_PUTCONN_FAIL_MSG)
                try:
                    conn.close()
                except Exception:
                    pass


def _is_deadlock(exc: BaseException) -> bool:
    return getattr(exc, "pgcode", None) == DEADLOCK_SQLSTATE


def _run_with_deadlock_retry(conn, operation: str, attempt_fn: Callable[[], T]) -> T:
    """Run one transaction, running it again (after rollback) when Postgres picks
    it as a deadlock victim. Any other error, or a deadlock on the last attempt,
    propagates to the caller's existing error handling."""
    for attempt in range(1, DEADLOCK_ATTEMPTS + 1):
        try:
            result = attempt_fn()
            if attempt > 1:
                otel_metrics.record_db_deadlock_retry(operation, "recovered")
            return result
        except Exception as e:
            if not _is_deadlock(e):
                raise
            if attempt == DEADLOCK_ATTEMPTS:
                otel_metrics.record_db_deadlock_retry(operation, "exhausted")
                raise
            conn.rollback()
            otel_metrics.record_db_deadlock_retry(operation, "retried")
            logger.warning("Deadlock on %s (attempt %d/%d), retrying", operation, attempt, DEADLOCK_ATTEMPTS)
            time.sleep(random.uniform(0.05, 0.5))
    raise AssertionError("unreachable: the last attempt returns or raises")


def ordered_update(table: str, set_clause: str, where: str, returning: str = "") -> str:
    """Build an UPDATE that row-locks its targets in LOCK_ORDER before writing.

    A plain `UPDATE ... WHERE <cond>` locks rows in whatever order the scan finds
    them, which can cycle with a sorted upsert on the same rows. Here the targets
    are selected and locked FOR NO KEY UPDATE in key order first (the planner
    cannot pull a subquery with ORDER BY and FOR UPDATE up, so the lock is taken
    above the sort), then updated by joining on the unique key. FOR NO KEY UPDATE
    is the mode the update itself takes; FOR UPDATE would also block the KEY SHARE
    a foreign-key insert takes on the row.

    `where` is evaluated inside the subselect against unqualified columns.
    `returning` must qualify columns with `t.` because the subselect exposes the
    same names.
    """
    keys, order_by = LOCK_ORDER[table]
    join = " AND ".join(f"t.{k} = l.{k}" for k in keys)
    query = (
        f"UPDATE {table} AS t SET {set_clause} "
        f"FROM (SELECT {', '.join(keys)} FROM {table} WHERE {where} ORDER BY {order_by} FOR NO KEY UPDATE) AS l "
        f"WHERE {join}"
    )
    if returning:
        query += f" RETURNING {returning}"
    return query


def ordered_delete(table: str, where: str) -> str:
    """Build a DELETE that row-locks its targets in LOCK_ORDER before deleting.

    Same reasoning as ordered_update. DELETE takes FOR UPDATE on each row anyway,
    so locking in that mode first changes the order, not the strength.
    """
    keys, order_by = LOCK_ORDER[table]
    join = " AND ".join(f"t.{k} = l.{k}" for k in keys)
    return (
        f"DELETE FROM {table} AS t "
        f"USING (SELECT {', '.join(keys)} FROM {table} WHERE {where} ORDER BY {order_by} FOR UPDATE) AS l "
        f"WHERE {join}"
    )


def conflict_sort_key(on_conflict: str) -> Optional[Callable[[Dict[str, Any]], Tuple]]:
    """Sort key over the ON CONFLICT target columns, or None when there are none.

    Upserting rows in this order makes every writer lock the rows it shares with
    another writer in the same order, so two concurrent upserts cannot deadlock on
    each other. str() matches COLLATE "C" for text and bytewise order for uuid;
    None sorts last.
    """
    match = _CONFLICT_TARGET.search(on_conflict or "")
    if not match:
        return None
    columns = [c.strip(' "`') for c in match.group(1).split(",") if c.strip()]
    if not columns:
        return None

    def key(row: Dict[str, Any]) -> Tuple:
        return tuple((row.get(c) is None, "" if row.get(c) is None else str(row.get(c))) for c in columns)

    return key


def run_query(
    query: Union[str, sql.SQL, sql.Composable],
    values: Optional[List[Any]] = None,
    cursor_factory=None,
) -> List[Any]:
    conn = None
    try:
        conn = create_db_connection_pool().getconn()

        def attempt() -> List[Any]:
            results = []
            with conn.cursor(cursor_factory=cursor_factory) as cur:
                if values:
                    cur.execute(query, values)
                else:
                    cur.execute(query)
                try:
                    if cur.rowcount > 0:
                        results = cur.fetchall()
                except psycopg2.ProgrammingError:
                    logger.debug(f"No Resultset, likely update/insert, rowcount: {cur.rowcount}, query: {query}")
                    results = []
                conn.commit()
            return results

        results = _run_with_deadlock_retry(conn, "query", attempt)
        logger.debug(f"Executed query: {query}")
        return results
    except Exception as e:
        logger.exception(f"Error executing query: {query}, Error: {e}")
        # Roll back the aborted transaction before the connection is returned to
        # the pool, otherwise the next consumer of this connection fails every
        # query with InFailedSqlTransaction. Mirrors insert_data's handling.
        if conn:
            try:
                conn.rollback()
            except Exception:
                pass
        raise e
    finally:
        if conn:
            try:
                create_db_connection_pool().putconn(conn)
            except Exception:
                logger.exception(_PUTCONN_FAIL_MSG)
                try:
                    conn.close()
                except Exception:
                    pass


def escape_string(string: str) -> str:
    return string.replace("'", "''")


def dict_to_insert_query(table_name: str, data: List[Dict[str, Any]], on_conflict="") -> Tuple[str, List[Any]]:
    """
    Generates a parameterized SQL INSERT query from a list of dictionaries.

    :param table_name: Name of the table.
    :param data: List of dictionaries, where keys are column names and values are the data to insert.
    :param on_conflict: The ON CONFLICT clause for handling duplicates (optional).
    :return: A tuple containing the query string and the parameters as a list of tuples.

    SECURITY: table_name, column names (data[*].keys()), and on_conflict are
    inlined into the SQL string, not bound via %s. All callers in this module
    pass static literals; do NOT pass user-supplied strings without an
    allowlist. Values inside the dicts are parameter-bound and safe.
    """
    if not data:
        raise ValueError("Data list cannot be empty.")

    columns = list(data[0].keys())

    # Build the SQL insert query template with placeholders for parameterized query
    query = f"INSERT INTO {table_name} ({', '.join(columns)}) VALUES "

    # Create placeholders for each value set (e.g., (%s, %s, %s))
    value_placeholders = "(" + ", ".join(["%s"] * len(columns)) + ")"
    query += ", ".join([value_placeholders] * len(data))

    # Add the ON CONFLICT clause if provided
    if on_conflict:
        query += f" {on_conflict}"

    # Gather the values for parameterization
    parameters = []
    for d in data:
        values = []
        for col in columns:
            value = d.get(col)
            if isinstance(value, dict) or isinstance(value, list):
                # Convert dict to JSON string and sanitize
                json_str = json.dumps(value)
                json_str = sanitize_string_for_postgres(json_str)
                values.append(json_str)
            else:
                # Sanitize string values to remove null bytes
                sanitized_value = sanitize_string_for_postgres(value)
                values.append(sanitized_value)
        parameters.extend(values)

    return query, parameters


def insert_data(table_name: str, data: List[Dict[str, Any]], batch_size: int = 1000, on_conflict: str = "") -> None:
    conn = None
    try:
        conn = create_db_connection_pool().getconn()
        # Sort the whole set before chunking so the chunks, which share one
        # transaction, also lock in a single order. Python's sort is stable, so
        # rows with the same key keep their relative order.
        sort_key = conflict_sort_key(on_conflict)
        if sort_key is not None:
            data = sorted(data, key=sort_key)

        def attempt() -> None:
            with conn.cursor() as cur:
                # Split the data into batches
                batches = [data[i : i + batch_size] for i in range(0, len(data), batch_size)]

                # Insert each batch of data
                for batch in batches:
                    # Build the SQL insert query
                    query, parameters = dict_to_insert_query(table_name, batch, on_conflict)

                    # Execute the query
                    cur.execute(query, parameters)

                conn.commit()

        _run_with_deadlock_retry(conn, table_name, attempt)
        logger.debug(f"Inserted data into {table_name} table")

    except Exception as e:
        logger.exception(f"Error inserting data into {table_name} table: {e}")
        if conn:
            conn.rollback()
        raise
    finally:
        if conn:
            try:
                create_db_connection_pool().putconn(conn)
            except Exception:
                logger.exception(_PUTCONN_FAIL_MSG)
                try:
                    conn.close()
                except Exception:
                    pass
