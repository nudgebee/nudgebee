"""Seed Postgres with the per-page labels that already sit on Qdrant chunks.

Postgres owns a page's classifier labels (llm_kb_capability_entries,
entry_type = 'kb_document'; docs/kb-label-ownership-spec.md). Pages labelled before
that table existed carry their labels only in the chunks' vector payload, so this
copies them across — once, with no LLM call, so nothing is charged and nothing is
re-classified.

One row per labelled page of every integration KB collection and one per manual KB
(``kb_<id>`` is a single document), keyed exactly as llm-server keys a label
(document_key.label_key). When a page's chunks disagree, the first text chunk in
document order speaks for it; figure chunks never do while a text chunk is labelled.
``source_version`` is the hash of the page's text as the loader computed it: the text
chunk's ``parent_id`` for a split page, or the chunk's own id for a page that fit in
one chunk (the id IS that hash). It is NULL where it cannot be recovered and for
manual KBs, whose rows are deleted on every data change instead of compared. ON
CONFLICT updates an existing row whose labels differ, so a row follows its page's chunks
(db_query.upsert_kb_document_labels): nothing else writes these rows.

Only KBs that are active and enabled, with a resolvable account, are listed
(kb_capability_backfill._pending_knowledgebases): a KB that is disabled when the seed
runs is not seeded, so enable it, or run the seed again, before this job is removed.

This is the ONE sanctioned read of labels from Qdrant (docs/kb-label-ownership-spec.md):
a copy for the documents modal, to be deleted once that writer ships.

ON by default (RAG_KB_DOCUMENT_SEED_ENABLED=false turns it off). It runs at every
startup, not once: each run reads every labelled chunk's metadata (never page text),
writes the rows that are missing or stale, and makes no LLM call.

Labels stamped after startup do not wait for the next restart:
processing.refresh_kb_collection_summary, which runs after every ingest, prune and
backfill, derives the same rows (keep_page_point / rows_from_pages) in the scan it
already makes for the collection rollup. This module's startup run catches up whatever
that path missed. Both are deleted once a single writer puts labels into Postgres directly.
"""

import logging
import os
import re
import threading
from typing import Any, Dict, List, Optional

from rag.core.documents.document_key import label_key

logger = logging.getLogger(__name__)

SCROLL_BATCH = 512
INSERT_BATCH = 500
_KINDS = ("sop", "knowledge")
# Everything the seed needs from a chunk, and nothing else: a legacy chunk's payload can
# carry the whole page's text, which a scroll with the full payload would drag along.
PAYLOAD_FIELDS = [
    f"metadata.{key}"
    for key in (
        "kind",
        "shape",
        "capabilities",
        "source_id",
        "page_id",
        "kb_number",
        "sys_id",
        "url",
        "parent_id",
        "is_figure",
        "chunk_index",
        "line_number",
    )
]


def is_enabled() -> bool:
    return os.environ.get("RAG_KB_DOCUMENT_SEED_ENABLED", "true").strip().lower() == "true"


def _position(metadata: Dict[str, Any]) -> int:
    # An explicit None chunk_index must fall through to line_number, which dict.get's default would not.
    value = metadata.get("chunk_index")
    if value is None:
        value = metadata.get("line_number")
    try:
        return int(value or 0)
    except (TypeError, ValueError):
        return 0


def _capability_names(value: Any) -> List[str]:
    """The capability names a chunk carries; anything but a list of strings is not one (a bare
    string would otherwise be split into single characters)."""
    return [c for c in value if isinstance(c, str)] if isinstance(value, list) else []


def _labelled_points(client, collection_name: str):
    from qdrant_client import models

    scroll_filter = models.Filter(
        must=[models.FieldCondition(key="metadata.kind", match=models.MatchAny(any=list(_KINDS)))]
    )
    offset = None
    while True:
        batch, offset = client.scroll(
            collection_name=collection_name,
            scroll_filter=scroll_filter,
            limit=SCROLL_BATCH,
            offset=offset,
            with_payload=models.PayloadSelectorInclude(include=PAYLOAD_FIELDS),
            with_vectors=False,
        )
        yield from batch
        if offset is None or not batch:
            return


def _version(point, metadata: Dict[str, Any]) -> Optional[str]:
    """The page-text hash a text chunk carries, or None when it is a figure chunk."""
    if metadata.get("is_figure"):
        return None
    parent = metadata.get("parent_id")
    if isinstance(parent, str) and parent:
        return parent
    return str(point.id).replace("-", "")


def keep_page_point(best: Dict[str, tuple], collection_name: str, point) -> None:
    """Fold one labelled chunk into ``best``, which keeps the chunk that speaks for each page."""
    payload = point.payload if isinstance(point.payload, dict) else {}
    metadata = payload.get("metadata")
    if not isinstance(metadata, dict):
        return  # one malformed legacy point must not fail the whole collection
    url = metadata.get("url")
    key = label_key(collection_name, metadata, url if isinstance(url, str) else None)
    if not key:
        return
    # A text chunk outranks a figure chunk; then the lowest position wins.
    rank = (bool(metadata.get("is_figure")), _position(metadata))
    if key not in best or rank < best[key][0]:
        best[key] = (rank, point, metadata)


def rows_from_pages(collection_name: str, best: Dict[str, tuple]) -> List[Dict[str, Any]]:
    """One label row per page ``keep_page_point`` collected (one row for a manual KB)."""
    manual = collection_name.startswith("kb_")
    return [
        {
            "collection_name": collection_name,
            "document_key": key,
            "kind": metadata["kind"],
            "shape": metadata.get("shape"),
            "capabilities": _capability_names(metadata.get("capabilities")),
            "source_version": None if manual else _version(point, metadata),
        }
        for key, (_, point, metadata) in best.items()
    ]


def page_rows(client, collection_name: str) -> List[Dict[str, Any]]:
    """One label row per keyable, labelled page of a collection (one row for a manual KB)."""
    best: Dict[str, tuple] = {}
    for point in _labelled_points(client, collection_name):
        keep_page_point(best, collection_name, point)
    return rows_from_pages(collection_name, best)


def run(client) -> Dict[str, int]:
    from rag.core.documents.kb_capability_backfill import _pending_knowledgebases
    from rag.core.utils.db_query import get_db_now, upsert_kb_document_labels

    summary = {"collections_scanned": 0, "pages_seen": 0, "rows_inserted": 0, "stale_rows_dropped": 0, "errors": 0}
    try:
        collections = _pending_knowledgebases()
    except Exception:
        logger.exception("kb_document_seed: could not list knowledgebases, aborting this run")
        summary["errors"] += 1
        return summary
    try:
        existing = {c.name for c in client.get_collections().collections}
    except Exception:
        logger.exception("kb_document_seed: could not list the Qdrant collections, aborting this run")
        summary["errors"] += 1
        return summary
    try:
        started_at = get_db_now()
    except Exception:
        # Without a start time the stale-row delete cannot tell a fresh row from an old one, so it is skipped.
        logger.exception("kb_document_seed: could not read the database time; stale rows are not dropped this run")
        started_at = None
    for kb in collections:
        summary["collections_scanned"] += 1
        try:
            if kb.name not in existing:
                continue
            rows = page_rows(client, kb.name)
            summary["pages_seen"] += len(rows)
            for start in range(0, len(rows), INSERT_BATCH):
                summary["rows_inserted"] += upsert_kb_document_labels(rows[start : start + INSERT_BATCH])
            if started_at is not None:
                summary["stale_rows_dropped"] += drop_stale_sys_id_rows(kb.name, rows, started_at)
        except Exception:
            summary["errors"] += 1
            logger.exception("kb_document_seed: %s failed", kb.name)
    logger.info("kb_document_seed: done - %s", summary)
    return summary


_KB_ARTICLE_IN_URL = re.compile(r"sysparm_article=(KB\w+)")


def _scroll_kb_numbers(client, collection: str, field: str, ids: List[str], fields: List[str], read) -> Dict[str, str]:
    """sys_id -> KB number from the points of ``collection`` whose ``field`` is one of ``ids``;
    ``read`` turns a payload into ``(sys_id, kb_number)``."""
    from qdrant_client import models

    out: Dict[str, str] = {}
    offset = None
    while True:
        points, offset = client.scroll(
            collection_name=collection,
            scroll_filter=models.Filter(must=[models.FieldCondition(key=field, match=models.MatchAny(any=ids))]),
            limit=SCROLL_BATCH,
            offset=offset,
            with_payload=models.PayloadSelectorInclude(include=fields),
            with_vectors=False,
        )
        for point in points:
            sys_id, kb_number = read(point.payload or {})
            if sys_id and kb_number and kb_number.strip():
                out[sys_id] = kb_number.strip()
        if offset is None or not points:
            return out


def _from_chunk(payload: Dict[str, Any]):
    metadata = payload.get("metadata") or {}
    return metadata.get("sys_id"), str(metadata.get("kb_number") or "")


def _from_stored_source(payload: Dict[str, Any]):
    match = _KB_ARTICLE_IN_URL.search(str(payload.get("url") or ""))
    return payload.get("source_id"), match.group(1) if match else ""


def rekey_servicenow_marks(client) -> int:
    """Move Fact/SOP marks stored under a ServiceNow sys_id to the article's KB number.

    sys_id changes with every article version; the KB number does not, so marks are now
    keyed on it (document_key.SOURCE_ID_KEYS). Only Qdrant knows which KB number a sys_id
    belongs to, which is why this runs here: first from the indexed chunks, then, for a
    version no longer indexed, from the stored source, whose URL names the article
    (``sysparm_article=KB…``). A sys_id found in neither is left as it is. Idempotent: once
    moved, nothing matches on the next run.
    """
    from rag.core.documents.source_store import source_collection_name
    from rag.core.utils.db_query import list_sys_id_keyed_marks, rekey_kb_document_marks

    # Keys arrive most recently changed first; pairs keep that order so the newer mark wins.
    keys = list_sys_id_keyed_marks()
    by_collection: Dict[str, List[str]] = {}
    for key in keys:
        collection, sys_id = key.rsplit("|", 1)
        by_collection.setdefault(collection, []).append(sys_id)
    found: Dict[str, str] = {}
    for collection, sys_ids in by_collection.items():
        kb_numbers: Dict[str, str] = {}
        if client.collection_exists(collection):
            kb_numbers = _scroll_kb_numbers(
                client, collection, "metadata.sys_id", sys_ids, ["metadata.sys_id", "metadata.kb_number"], _from_chunk
            )
        missing = [s for s in sys_ids if s not in kb_numbers]
        source = source_collection_name(collection)
        if missing and client.collection_exists(source):
            kb_numbers.update(
                _scroll_kb_numbers(client, source, "source_id", missing, ["source_id", "url"], _from_stored_source)
            )
        found.update({f"{collection}|{s}": f"{collection}|{kb_numbers[s]}" for s in sys_ids if s in kb_numbers})
    pairs = [(key, found[key]) for key in keys if key in found]
    changed = rekey_kb_document_marks(pairs)
    logger.info("kb_document_seed: moved %d ServiceNow marks to KB numbers (%d found)", changed, len(pairs))
    return changed


_KB_NUMBER_KEY = re.compile(r"[|]KB[^|]*$")


def drop_stale_sys_id_rows(collection_name: str, rows: List[Dict[str, Any]], started_at) -> int:
    """Delete the collection's label rows still keyed by ServiceNow sys_id that the seed did not just write.

    Called after the rows are written, so a page that is still live keeps its row and only the
    dead duplicates go. It acts only when the seed wrote KB-number keys for the collection (a
    ServiceNow KB) and never on an empty read, so an unreadable index cannot clear the rows. A row written
    since ``started_at`` (by the refresh after an ingest, while this run was scanning) is left for the next run.
    """
    live = [row["document_key"] for row in rows]
    if not any(_KB_NUMBER_KEY.search(key) for key in live):
        return 0
    from rag.core.utils.db_query import delete_stale_sys_id_kb_documents

    return delete_stale_sys_id_kb_documents(collection_name, live, started_at)


def start_background() -> threading.Thread:
    """Run on a daemon thread so startup is not held up by the scroll."""

    def _worker() -> None:
        try:
            from rag.qdrant.client import get_qdrant_client

            client = get_qdrant_client()
            try:
                rekey_servicenow_marks(client)
            except Exception:  # the label seed below must still run
                logger.exception("kb_document_seed: moving ServiceNow marks failed; it runs again on the next restart")
            run(client)
        except Exception:  # never take the process down from a daemon thread
            logger.exception("kb_document_seed: failed; it runs again on the next restart")

    thread = threading.Thread(target=_worker, daemon=True, name="kb-document-seed")
    thread.start()
    return thread
