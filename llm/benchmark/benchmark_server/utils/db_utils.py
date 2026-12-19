import logging
import os
from typing import Optional

from sqlalchemy import create_engine, text
from sqlalchemy.orm import Session, sessionmaker

logger = logging.getLogger(__name__)

# --- Database Setup ---
DB_URL = os.environ.get("APP_DATABASE_URL", "")
db_engine = None
SessionLocal = None

if DB_URL:
    try:
        db_engine = create_engine(
            DB_URL,
            pool_size=5,
            max_overflow=5,
            pool_recycle=1800,
            pool_pre_ping=True,
        )
        SessionLocal = sessionmaker(bind=db_engine, expire_on_commit=False)
    except Exception as e:
        logger.error(f"Warning: Failed to create database engine: {e}")


def get_db() -> Optional[Session]:
    """Get a new database session. Caller must close it."""
    if not SessionLocal:
        return None
    return SessionLocal()


def init_db():
    """Create benchmark tables if they don't exist, then apply migrations."""
    if not db_engine:
        logger.warning("Cannot init DB: engine not configured (APP_DATABASE_URL)")
        return
    from benchmark_server.models.benchmark_run import Base

    Base.metadata.create_all(db_engine)
    logger.info("Benchmark DB tables initialized")

    _apply_migrations()

    # Recover any runs orphaned by previous server crash
    from benchmark_server.utils.run_manager import (
        recover_orphaned_runs,
        start_followup_sweeper,
    )

    recover_orphaned_runs()

    # Recover infra states stuck in deploying/nuking from a previous crash
    _recover_orphaned_infra()

    # Start the background sweeper: periodically reconciles waiting tests
    # with llm-server state and expires abandoned followups.
    start_followup_sweeper()


def _apply_migrations():
    """Ensure all model columns exist in the DB.

    Compares SQLAlchemy model definitions against the actual DB schema and
    adds any missing columns with ALTER TABLE.  This is a lightweight
    alternative to Alembic — sufficient for additive-only changes (new
    columns).

    Bespoke renames are handled up-front (see _rename_deprecated_columns);
    the additive scan below then treats the destination column as already
    present. Renames MUST be applied before the additive step to avoid the
    scan adding an empty destination column while the source still holds
    the data.
    """
    from sqlalchemy import inspect as sa_inspect

    from benchmark_server.models.benchmark_run import Base

    _rename_deprecated_columns()

    inspector = sa_inspect(db_engine)
    inspector.clear_cache()

    for table_name, table in Base.metadata.tables.items():
        if not inspector.has_table(table_name):
            continue  # create_all already handled it

        existing_cols = {c["name"] for c in inspector.get_columns(table_name)}
        model_cols = {col.name for col in table.columns}
        missing = model_cols - existing_cols
        if missing:
            logger.info(
                "Migration: %s has %d missing columns: %s",
                table_name,
                len(missing),
                ", ".join(sorted(missing)),
            )

        for col in table.columns:
            if col.name in existing_cols:
                continue

            # Build the column type DDL
            col_type = col.type.compile(dialect=db_engine.dialect)
            nullable = "NULL" if col.nullable else "NOT NULL"
            default = ""
            if col.server_default is not None:
                default = f" DEFAULT {col.server_default.arg}"
            elif col.default is not None and col.default.is_scalar:
                val = col.default.arg
                if isinstance(val, bool):
                    default = f" DEFAULT {str(val).lower()}"
                elif isinstance(val, (int, float)):
                    default = f" DEFAULT {val}"
                elif isinstance(val, str):
                    default = f" DEFAULT '{val}'"

            # IF NOT EXISTS makes this idempotent under the multi-worker boot
            # race: every process runs _apply_migrations, and Postgres serializes
            # the ALTERs on the table lock, so the losers no-op instead of raising
            # DuplicateColumn.
            sql = (
                f'ALTER TABLE "{table_name}" '
                f'ADD COLUMN IF NOT EXISTS "{col.name}" {col_type} {nullable}{default}'
            )

            try:
                with db_engine.begin() as conn:
                    conn.execute(text(sql))
                logger.info("Migration: added column %s.%s", table_name, col.name)
            except Exception as exc:
                logger.warning(
                    "Migration: failed to add column %s.%s: %s",
                    table_name,
                    col.name,
                    exc,
                )

        # Indexes declared on the model after the table existed. A worker that
        # loses a concurrent-startup race logs and moves on.
        for index in table.indexes:
            try:
                index.create(db_engine, checkfirst=True)
            except Exception as exc:
                logger.warning(
                    "Migration: failed to create index %s: %s", index.name, exc
                )


def _rename_deprecated_columns():
    """One-shot column renames the additive-only scan can't handle.

    Each rename entry runs a single ALTER TABLE RENAME COLUMN inside a
    guarded IF-EXISTS block, so subsequent server starts are no-ops. Safe
    to leave in place — the operation is idempotent (missing source or
    already-present destination both short-circuit inside the DO block).

    Add new entries here when renaming a persisted column. Non-Postgres
    dialects are not covered by this helper — they still need to hand-
    rename before upgrading.
    """
    # text is imported at module scope (line 5) so it's already in this
    # function's global scope; re-importing locally is explicit for readers
    # scanning just this function.
    from sqlalchemy import inspect as sa_inspect, text  # noqa: F811

    if not db_engine or db_engine.dialect.name != "postgresql":
        return

    renames = [
        # (table, old_name, new_name) — new_name must match the current model.
        ("benchmark_runs", "log_provider_override", "k8s_orchestrator_mode"),
    ]

    # Value-level compatibility: the old `log_provider_override` column stored
    # "k8s" (meaning "force kubectl log fetching") — a legacy concept tied to
    # the removed override plumbing. The new `k8s_orchestrator_mode` column
    # accepts a different, disjoint value set (delegating / direct / lean /
    # native). Preserving "k8s" as-is under the new column would break
    # Literal validation on the next rerun (Pydantic 422). Nulling it out is
    # semantically honest — the new field's concept (orchestrator variant
    # selection) is disjoint from the old one (log backend override), so a
    # rerun should fall back to Default (defer to env) rather than inherit
    # a fabricated mode. Applied both for the rename-only path and the
    # both-columns-present reconciliation. Currently a single value; a list
    # in the WHERE stays trivial to extend if another legacy value appears.
    incompatible_legacy_value = "k8s"

    inspector = sa_inspect(db_engine)
    inspector.clear_cache()
    for table, old, new in renames:
        if not inspector.has_table(table):
            continue

        # Multi-instance safety: pods can start up concurrently during a
        # rolling deploy. Pre-lock column reads give a stale view — pod A can
        # complete the rename/drop between pod B's inspector read and pod B's
        # lock acquisition, and pod B would then run RENAME/DROP against a
        # column that no longer exists (fatal). Take ACCESS EXCLUSIVE upfront
        # and re-inspect columns inside the transaction, so late-arriving
        # instances see the freshly-migrated schema and safely skip. The lock
        # also handles the pre-existing reconcile-path concern (row-exclusive
        # → access-exclusive upgrade deadlocks against concurrent readers).
        try:
            with db_engine.begin() as conn:
                conn.execute(text(f'LOCK TABLE "{table}" IN ACCESS EXCLUSIVE MODE'))
                current_cols = {c["name"] for c in sa_inspect(conn).get_columns(table)}
                if old not in current_cols:
                    continue  # another instance completed the migration
                if new in current_cols:
                    # Both columns present — an interrupted rename or a manual
                    # backfill. Copy non-nulls from old to new and drop old.
                    null_legacy_sql = (
                        f'UPDATE "{table}" SET "{old}" = NULL WHERE "{old}" = :legacy'
                    )
                    copy_sql = (
                        f'UPDATE "{table}" SET "{new}" = "{old}" '
                        f'WHERE "{new}" IS NULL AND "{old}" IS NOT NULL'
                    )
                    drop_sql = f'ALTER TABLE "{table}" DROP COLUMN "{old}"'
                    null_result = conn.execute(
                        text(null_legacy_sql), {"legacy": incompatible_legacy_value}
                    )
                    if null_result.rowcount:
                        logger.info(
                            "Migration: nulled %d row(s) in %s.%s "
                            "carrying legacy value %r (incompatible with new schema)",
                            null_result.rowcount,
                            table,
                            old,
                            incompatible_legacy_value,
                        )
                    conn.execute(text(copy_sql))
                    conn.execute(text(drop_sql))
                    logger.info(
                        "Migration: backfilled + dropped %s.%s "
                        "(destination %s already existed)",
                        table,
                        old,
                        new,
                    )
                else:
                    # Rename-only path.
                    rename_sql = (
                        f'ALTER TABLE "{table}" RENAME COLUMN "{old}" TO "{new}"'
                    )
                    null_legacy_sql = (
                        f'UPDATE "{table}" SET "{new}" = NULL WHERE "{new}" = :legacy'
                    )
                    conn.execute(text(rename_sql))
                    null_result = conn.execute(
                        text(null_legacy_sql), {"legacy": incompatible_legacy_value}
                    )
                    if null_result.rowcount:
                        logger.info(
                            "Migration: nulled %d row(s) in %s.%s "
                            "carrying legacy value %r (incompatible with new schema)",
                            null_result.rowcount,
                            table,
                            new,
                            incompatible_legacy_value,
                        )
                    logger.info("Migration: renamed column %s.%s → %s", table, old, new)
        except Exception as exc:
            logger.warning(
                "Migration: failed to migrate %s.%s → %s: %s",
                table,
                old,
                new,
                exc,
            )


def _recover_orphaned_infra():
    """Mark any infra stuck in 'deploying'/'nuking' as failed after server restart."""
    if not db_engine:
        return
    try:
        from benchmark_server.models.benchmark_run import BenchmarkInfraState

        session = SessionLocal()
        try:
            stuck = (
                session.query(BenchmarkInfraState)
                .filter(BenchmarkInfraState.status.in_(["deploying", "nuking"]))
                .all()
            )
            for row in stuck:
                prev = row.status
                row.status = "failed" if prev == "deploying" else "nuke_failed"
                row.error = f"Server restarted while {prev}"
                logger.warning(
                    "Recovered orphaned infra state: agent=%s was '%s' → '%s'",
                    row.agent,
                    prev,
                    row.status,
                )
            if stuck:
                session.commit()
                logger.info("Recovered %d orphaned infra state(s)", len(stuck))
        except Exception:
            session.rollback()
            logger.exception("Failed to recover orphaned infra states")
        finally:
            session.close()
    except Exception:
        logger.exception("Error in _recover_orphaned_infra")


def get_user_email(user_id: str) -> Optional[str]:
    """
    Fetches the email address for a given user_id from the 'users' table.
    """
    if not user_id:
        logger.error("get_user_email: user_id is required")
        return None

    if not db_engine:
        logger.error(
            "get_user_email: Database engine not initialized. Check APP_DATABASE_URL."
        )
        return None

    try:
        with db_engine.connect() as connection:
            query = text("SELECT username FROM users WHERE id = :user_id")
            result = connection.execute(query, {"user_id": user_id}).fetchone()

            if result and result[0]:
                return str(result[0])
            else:
                logger.warning(f"No user found with id: {user_id}")
                return None
    except Exception as e:
        logger.exception(f"Failed to fetch email for user_id {user_id}: {e}")
        return None


def search_user_ids_by_email(pattern: str) -> list:
    """Find user IDs whose username/email contains the pattern."""
    if not pattern or not db_engine:
        return []
    try:
        with db_engine.connect() as conn:
            result = conn.execute(
                text("SELECT id FROM users WHERE LOWER(username) LIKE :p"),
                {"p": f"%{pattern.lower()}%"},
            ).fetchall()
            return [str(r[0]) for r in result]
    except Exception:
        return []
