"""Incident RCA labels on indexed Confluence pages (#42424, similar past incidents).

An integration's ``incident_rca_trees`` names page trees that hold incident RCAs (cause and fix of past incidents).
Those pages are indexed like any other; after every sync their chunks carry ``metadata.doc_role = "incident_rca"``
so llm-server's similar-incidents search can ask for them with a metadata filter, and a page that left the trees
loses the label.

The label is written onto the stored chunks after the embed step rather than onto the new documents: the embed step
skips chunks that are already stored, so only an in-place write reaches every page, old and new, in one place.
"""

import logging
from typing import Any, Iterable, List, Set, Tuple

from qdrant_client.models import FieldCondition, Filter, FilterSelector, MatchAny, MatchValue

logger = logging.getLogger(__name__)

RCA_DOC_ROLE = "incident_rca"
DOC_ROLE_KEY = "doc_role"


def configured_rca_trees(config) -> List[str]:
    """Page IDs from the integration's ``incident_rca_trees`` value (comma-separated). api-server resolves pasted
    URLs to IDs at save, so only IDs arrive here."""
    return [p.strip() for p in (config.get("incident_rca_trees") or "").split(",") if p.strip()]


def collect_rca_page_ids(confluence, roots: Iterable[str], fetch_page) -> Tuple[Set[str], int, bool]:
    """The IDs of every page in the RCA trees: each root and every page beneath it. Returns the IDs, how many roots
    could not be read, and whether every child listing succeeded. Only child listings are fetched, not bodies: the
    bodies were synced with the rest of the knowledge base."""
    ids: Set[str] = set()
    failed = 0
    complete = True
    for root in roots:
        if not fetch_page(confluence, root):
            failed += 1
            continue
        queue = [str(root)]
        while queue:
            page_id = queue.pop(0)
            if page_id in ids:
                continue
            ids.add(page_id)
            try:
                children = confluence.get_child_pages(page_id) or []
            except Exception as e:
                logger.warning(f"incident RCA trees: could not list the child pages of {page_id}: {e}")
                complete = False
                continue
            for child in children:
                child_id = child.get("id")
                if child_id and str(child_id) not in ids:
                    queue.append(str(child_id))
    return ids, failed, complete


def _page_id_conditions(ids: Set[str]) -> List[Any]:
    # A Confluence page_id may be stored as a string or, for some scrape paths, as a number; MatchAny takes one type.
    strs = sorted(ids)
    conds: List[Any] = [FieldCondition(key="metadata.page_id", match=MatchAny(any=strs))]
    ints = [int(i) for i in strs if i.isdigit()]
    if ints:
        conds.append(FieldCondition(key="metadata.page_id", match=MatchAny(any=ints)))
    return conds


def publish_page_roles(client, collection_name: str, rca_ids: Set[str], clear_stale: bool = True) -> None:
    """Label the chunks of the RCA pages, and, when clear_stale, take the label off chunks of pages no longer in the
    trees. A walk that could not read every tree passes clear_stale=False: the pages it missed are still in a tree.

    Raises on a Qdrant error; the caller logs it, since a failed label must not fail the sync.
    """
    labelled = FieldCondition(key=f"metadata.{DOC_ROLE_KEY}", match=MatchValue(value=RCA_DOC_ROLE))
    if rca_ids:
        client.set_payload(
            collection_name=collection_name,
            payload={DOC_ROLE_KEY: RCA_DOC_ROLE},
            points=FilterSelector(filter=Filter(should=_page_id_conditions(rca_ids))),
            key="metadata",
            wait=True,
        )
        stale = Filter(must=[labelled], must_not=_page_id_conditions(rca_ids))
    else:
        stale = Filter(must=[labelled])
    if not clear_stale:
        return
    client.delete_payload(
        collection_name=collection_name,
        keys=[f"metadata.{DOC_ROLE_KEY}"],
        points=FilterSelector(filter=stale),
        wait=True,
    )


def sync_page_roles(get_client, confluence, config, collection_name: str, fetch_page) -> dict:
    """After a sync: compute the RCA pages and publish their labels. Never raises; returns what it did."""
    roots = configured_rca_trees(config)
    result = {"roots": len(roots), "pages": 0, "failed_roots": 0, "error": ""}
    try:
        client = get_client()
        if not client.collection_exists(collection_name):
            return result
        ids, failed, complete = collect_rca_page_ids(confluence, roots, fetch_page) if roots else (set(), 0, True)
        result["pages"], result["failed_roots"] = len(ids), failed
        if roots and failed == len(roots):
            # Every RCA tree unreadable: keep the labels from the last good sync rather than clearing them all.
            result["error"] = "no incident RCA tree could be read"
            return result
        # Part of a tree unread: label what was found, but clear nothing, since the missed pages may still be in it.
        clear_stale = failed == 0 and complete
        if not clear_stale:
            result["error"] = "some incident RCA pages could not be listed; stale labels kept until a complete sync"
        publish_page_roles(client, collection_name, ids, clear_stale=clear_stale)
    except Exception as e:
        logger.exception(f"incident RCA trees: could not label pages in {collection_name}")
        result["error"] = str(e)
    return result
