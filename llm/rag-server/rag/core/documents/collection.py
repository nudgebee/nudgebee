import logging
import os
import time
from typing import List, Any
from urllib.parse import unquote_plus, urlsplit

import httpx
from qdrant_client.http import models
from qdrant_client.http.exceptions import ResponseHandlingException

from rag.qdrant.client import get_qdrant_client
from rag.qdrant.client import list_collections_optimized
from rag.core import replica_broadcast
from rag.core.documents import source_store
from rag.exceptions import is_not_found_error
from rag.core.log_fields import describe_query

logger = logging.getLogger(__name__)


def has_collections() -> bool:
    """
    Fast check if any collections exist in Qdrant.
    Uses optimized cached collection list.
    """
    try:
        collections = get_qdrant_client().get_collections()
        if len(collections.collections) > 0:
            logger.info(f"Found {len(collections.collections)} collections in Qdrant")
            return True
        return False
    except (
        ConnectionError,
        ResponseHandlingException,
        httpx.RequestError,
        httpx.TimeoutException,
        httpx.ConnectError,
    ) as e:
        logger.warning(f"Cannot connect to Qdrant during startup - skipping collection loading: {e}")
        logger.info("Collections will need to be loaded manually when Qdrant becomes available")
        raise
    except Exception as e:
        logger.error(f"Error checking collections existence: {e}")
        return False


def wait_for_qdrant(max_wait_seconds: int = 600, interval_seconds: int = 5) -> bool:
    """Wait for the Qdrant server to answer; True when it does.

    On a fresh install Qdrant can come up after this pod. Startup loads the
    documents only once, so without the wait they would stay missing until the
    next restart. Embedded mode (no QDRANT_URL) has nothing to wait for.
    """
    if not os.getenv("QDRANT_URL"):
        return True
    deadline = time.monotonic() + max_wait_seconds
    while True:
        try:
            get_qdrant_client().get_collections()
            return True
        except Exception as e:
            if time.monotonic() >= deadline:
                logger.warning(f"Qdrant did not answer within {max_wait_seconds}s: {e}")
                return False
            logger.info(f"Waiting for Qdrant: {e}")
        time.sleep(interval_seconds)


def forget_cached_collections() -> None:
    """Drop the cached collection list and metadata.

    The cache can live in Redis and outlive the store. After Qdrant starts
    empty, loads would trust the old list, skip creating their collection and
    retry against a missing one.
    """
    from rag.core.cache import get_collection_list_cache
    from rag.core.metadata_cache import get_metadata_cache

    get_collection_list_cache().invalidate()
    get_metadata_cache().invalidate()


def _should_include_collection(collection: Any, module: str | None) -> bool:
    """
    Check if collection should be included based on module filter.

    Args:
        collection: CollectionInfo object from list_collections_optimized()
        module: Module name to filter by (None = include all)

    Returns:
        True if collection should be included, False otherwise
    """
    if not module:
        return True
    return collection.metadata and "module" in collection.metadata and module == collection.metadata["module"]


def _build_collection_info(collection: Any) -> dict:
    """
    Build collection info dictionary from CollectionInfo object.

    Args:
        collection: CollectionInfo object from list_collections_optimized()

    Returns:
        Collection info dictionary
    """
    metadata = collection.metadata
    logger.debug(f"Collection {collection.name} metadata: {metadata}, type: {type(metadata)}")

    return {
        "name": collection.name,
        "count": collection.points_count,
        "id": collection.name,  # Use name as ID for Qdrant
        "metadata": metadata,
    }


def _log_collection_summary(response: list, module: str | None) -> None:
    """
    Log summary of collections found.

    Args:
        response: List of collection info dictionaries
        module: Module filter (if any)
    """
    if module:
        if not response:
            logger.warning(f"No collections found with module name {module}")
        else:
            logger.info(f"Found {len(response)} collections with module name {module}")
    else:
        logger.info(f"Listed {len(response)} collections")


def list_collections(module: str | None = None) -> List[dict]:
    """
    List collections with optimized caching.

    Uses list_collections_optimized() which returns CollectionInfo objects
    with metadata and counts already fetched and cached (30-min TTL).

    Args:
        module: Filter collections by module name

    Returns:
        List of collection info dictionaries with count and metadata
    """
    collections = list_collections_optimized()

    response = []
    total_documents = 0

    for collection in collections:
        # Skip collections that don't match module filter
        if not _should_include_collection(collection, module):
            continue

        # Build collection info dictionary
        collection_info = _build_collection_info(collection)
        response.append(collection_info)

        # Track totals
        total_documents += collection.points_count

    # Log summary
    _log_collection_summary(response, module)

    logger.info(f"Listed {len(response)} collection(s) with {total_documents:,} total documents")

    return response


def _fetch_all_documents(client, collection_name: str, limit: int) -> List[str]:
    """Fetch all documents from collection using scroll."""
    documents: List[str] = []
    offset = None

    while len(documents) < limit:
        points, next_offset = client.scroll(
            collection_name=collection_name,
            limit=min(limit - len(documents), 100),
            offset=offset,
            with_payload=True,
            with_vectors=False,
        )

        if not points:
            break

        for point in points:
            payload = point.payload or {}
            doc_content = payload.get("page_content", "")
            if doc_content:
                documents.append(doc_content)

        if next_offset is None or len(documents) >= limit:
            break
        offset = next_offset

    return documents


def _semantic_search(client, collection_name: str, query: str, account_id: str, limit: int) -> List[str]:
    """Perform semantic search on collection."""
    from rag.core.embeddings.generator import get_embeddings
    from rag.vector_store import get_vector_store

    embeddings = get_embeddings(account_id)
    store = get_vector_store(collection_name=collection_name, embedding_function=embeddings, client=client)

    k = max(5, limit)
    result_with_scores = store.similarity_search_with_relevance_scores(query, k)

    if result_with_scores:
        return [doc.page_content for doc, score in result_with_scores[:limit]]
    return []


def query_collection(collection_name: str, query: str, limit=10) -> List[str] | list[list[str]] | None:
    """
    Query a collection using semantic search or return all documents.

    Args:
        collection_name: Name of the collection to query
        query: Search query text (empty string returns all documents)
        limit: Maximum number of results to return

    Returns:
        List of document strings, or None if collection not found
    """
    logger.info(f"Querying collection {collection_name} with query {describe_query(query)}")
    logger.debug(f"Query text: {query}")

    try:
        from rag.core.metadata_cache import get_metadata_cache
        from rag.qdrant.client import list_collections_optimized

        client = get_qdrant_client()

        # Ensure cache is populated
        list_collections_optimized()

        # Get metadata from cache
        cached_meta = get_metadata_cache().get(collection_name)
        metadata: dict[str, Any] = {}
        if cached_meta:
            metadata = cached_meta["metadata"] or {}

        if query == "":
            # Empty query: Return all documents
            logger.info(f"Query is empty, returning documents from collection {collection_name}")
            return _fetch_all_documents(client, collection_name, limit)
        else:
            # Non-empty query: Perform semantic search
            logger.info(f"Performing semantic search on collection {collection_name}")
            account_id = metadata.get("account", "global")
            return _semantic_search(client, collection_name, query, account_id, limit)

    except Exception as e:
        from rag.exceptions import is_not_found_error

        if is_not_found_error(e):
            logger.warning(f"Collection {collection_name} does not exist")
            return None
        logger.error(f"Error querying collection {collection_name}: {e}")
        raise


def _forget_classification(collection_name: str) -> None:
    """Drop the classification rollup and the per-page label rows of a collection that
    was just deleted, so a collection recreated under the same name (an integration
    KB's is stable) does not show the labels of the one it replaced."""
    from rag.core.utils.db_query import delete_kb_capabilities

    delete_kb_capabilities(collection_name)


def set_collection_scope(collection_name: str, account_id: str | None, tenant_id: str | None) -> bool:
    """Re-scope a knowledge-base collection in place: to one account, or to a tenant.

    Only the collection's metadata changes, so nothing is re-embedded. Search
    admits a collection by its ``account`` or ``tenant_id`` metadata; the other
    key is removed (Qdrant deletes a metadata key set to None). Both caches that
    hold collection metadata are cleared so search sees the new scope at once.

    Returns False, changing nothing, when the collection does not exist: a
    knowledge base whose upload failed or has not run has no collection, and
    its next upload creates one with the scope of its row.
    """
    if bool(account_id) == bool(tenant_id):
        raise ValueError("exactly one of account_id or tenant_id is required")
    client = get_qdrant_client()
    if not client.collection_exists(collection_name):
        logger.info(f"Collection {collection_name} does not exist; nothing to re-scope")
        return False
    metadata = {"account": account_id, "tenant_id": None} if account_id else {"account": None, "tenant_id": tenant_id}
    client.update_collection(collection_name, metadata=metadata)
    scope = f"account {account_id}" if account_id else f"tenant {tenant_id}"
    logger.info(f"Re-scoped collection {collection_name} to {scope}")

    from rag.core.cache import get_collection_list_cache
    from rag.core.metadata_cache import get_metadata_cache

    get_collection_list_cache().invalidate()
    get_metadata_cache().invalidate(collection_name)
    replica_broadcast.replica_broadcast(replica_broadcast.CHANGE_RAG_COLLECTIONS, collection_name)
    return True


def delete_collection(collection_name: str):
    logger.info(f"Deleting collection {collection_name}")
    gone = False
    try:
        client = get_qdrant_client()
        client.delete_collection(collection_name)
        gone = True
        logger.info(f"Deleted collection {collection_name}")

        # Invalidate cache after deletion
        from rag.core.cache import get_collection_list_cache
        from rag.core.metadata_cache import get_metadata_cache

        get_collection_list_cache().invalidate()
        get_metadata_cache().invalidate()
        replica_broadcast.replica_broadcast_all(replica_broadcast.CHANGE_RAG_COLLECTIONS)
    except ValueError:
        gone = True
        logger.warning(f"Failed to delete collection {collection_name}, as it does not exist.")
    except Exception as e:
        logger.error(f"Failed to delete collection {collection_name}: {e}")

    if gone:
        # A manual KB delete, an integration KB delete and the delete-then-recreate an
        # edit performs all pass through here (the two bulk deletes below do the same).
        _forget_classification(collection_name)


def delete_module_collections(module_name: str):
    logger.info(f"Deleting collections with module name {module_name}")
    try:
        client = get_qdrant_client()
        collections = list_collections_optimized()
        for collection in collections:
            if collection.metadata:
                if "module" in collection.metadata and module_name == collection.metadata["module"]:
                    client.delete_collection(collection.name)
                    _forget_classification(collection.name)
                    logger.info(f"Deleted collection name: {collection.name}")
        logger.info(f"Deleted all collections with module name: {module_name}")

        # Invalidate cache after deletion
        from rag.core.cache import get_collection_list_cache
        from rag.core.metadata_cache import get_metadata_cache

        get_collection_list_cache().invalidate()
        get_metadata_cache().invalidate()
        replica_broadcast.replica_broadcast_all(replica_broadcast.CHANGE_RAG_COLLECTIONS)
    except ValueError:
        logger.warning(f"Failed to delete collection {module_name}, as it does not exist.")
    except Exception as e:
        logger.error(f"Failed to delete collection {module_name}: {e}")


def delete_all_collections():
    logger.info("Deleting all collections")
    try:
        client = get_qdrant_client()
        collections = list_collections_optimized()
        for collection in collections:
            logger.info(f"Deleting collection name: {collection.name}")
            client.delete_collection(collection.name)
            _forget_classification(collection.name)

        # Invalidate cache after deletion
        from rag.core.cache import get_collection_list_cache
        from rag.core.metadata_cache import get_metadata_cache

        get_collection_list_cache().invalidate()
        get_metadata_cache().invalidate()
        replica_broadcast.replica_broadcast_all(replica_broadcast.CHANGE_RAG_COLLECTIONS)
    except Exception as e:
        logger.error(f"Failed to delete collections: {e}")


def delete_document_by_id(collection_name: str, doc_id: str) -> bool:
    """
    Delete a single document from a collection by its ID.

    Args:
        collection_name: Name of the collection
        doc_id: ID of the document to delete

    Returns:
        True if deletion was successful (or document didn't exist), False on error
    """
    logger.info(f"Deleting document {doc_id} from collection {collection_name}")
    try:
        from rag.core.metadata_cache import get_metadata_cache
        from rag.qdrant.client import list_collections_optimized

        client = get_qdrant_client()

        # Check if collection exists in cache first
        list_collections_optimized()
        if not get_metadata_cache().exists(collection_name):
            logger.warning(f"Collection {collection_name} does not exist")
            return True

        client.delete(collection_name=collection_name, points_selector=[doc_id])
        logger.info(f"Deleted document {doc_id} from collection {collection_name}")
        return True
    except Exception as e:
        logger.error(f"Failed to delete document {doc_id} from collection {collection_name}: {e}")
        return False


def get_collection(collection_name: str, limit: int | None = None) -> dict | None:
    """
    Get collection details with documents.

    Args:
        collection_name: Name of the collection
        limit: Optional limit on number of documents to return

    Returns:
        Dictionary with collection info and documents, or None if not found
    """
    logger.info(f"Getting collection {collection_name}")

    try:
        from rag.core.metadata_cache import get_metadata_cache
        from rag.qdrant.client import list_collections_optimized

        client = get_qdrant_client()

        # Ensure cache is populated
        list_collections_optimized()

        # Get collection info from cache
        cached_meta = get_metadata_cache().get(collection_name)
        if not cached_meta:
            logger.warning(f"Collection {collection_name} not found")
            return None

        # Extract metadata
        metadata = cached_meta["metadata"] or {}

        # Get points count
        points_count = cached_meta["points_count"]

        # Fetch documents
        documents_data = []
        offset = None
        docs_fetched = 0
        fetch_limit = limit if limit else points_count

        while docs_fetched < fetch_limit:
            points, next_offset = client.scroll(
                collection_name=collection_name,
                limit=min(fetch_limit - docs_fetched, 100),
                offset=offset,
                with_payload=True,
                with_vectors=False,
            )

            if not points:
                break

            for point in points:
                payload = point.payload or {}
                doc_content = payload.get("page_content", "")
                # Remove page_content from metadata
                doc_metadata = {k: v for k, v in payload.items() if k != "page_content"}

                documents_data.append(
                    {
                        "id": str(point.id),
                        "document": doc_content,
                        "metadata": doc_metadata,
                    }
                )
                docs_fetched += 1

            if next_offset is None or docs_fetched >= fetch_limit:
                break
            offset = next_offset

        logger.info(f"Collection {collection_name} loaded {len(documents_data)} documents")

        return {
            "name": collection_name,
            "count": points_count,
            "id": collection_name,
            "metadata": metadata,
            "data": documents_data,
        }

    except Exception as e:
        from rag.exceptions import is_not_found_error

        if is_not_found_error(e):
            logger.warning(f"Collection {collection_name} does not exist")
            return None
        logger.error(f"Error getting collection {collection_name}: {e}")
        raise


def _document_title(metadata: dict, content: str) -> str | None:
    """Title for a stored document: metadata ``title`` (Confluence), else the
    ``Title: ...`` first line the ServiceNow scraper prepends to the text, else
    the page slug of a Confluence URL (pages scraped before ``title`` was stored)."""
    title = metadata.get("title")
    if isinstance(title, str) and title.strip():
        return title.strip()
    first_line = content.lstrip().split("\n", 1)[0]
    if first_line.startswith("Title:"):
        return first_line[len("Title:") :].strip() or None
    url = _document_url(metadata)
    if url:
        # .../pages/<page_id>/<Page+Title>
        segments = urlsplit(url).path.rstrip("/").split("/")
        if len(segments) >= 3 and segments[-3] == "pages" and not segments[-1].isdigit():
            return unquote_plus(segments[-1]).strip() or None
    return None


def _document_url(metadata: dict) -> str | None:
    url = metadata.get("url")
    return url if isinstance(url, str) and url.startswith(("http://", "https://")) else None


def _point_metadata(payload: dict) -> dict:
    # Points are upserted as {"page_content": ..., "metadata": {...}}.
    metadata = payload.get("metadata")
    return metadata if isinstance(metadata, dict) else {}


def _parse_point_id(point_id: str) -> int | str:
    return int(point_id) if point_id.isdigit() else point_id


def _document_content(payload: dict) -> str:
    """Full text of the source document. Chunked documents carry the whole
    original text on every chunk as ``metadata.parent_content``."""
    parent_content = _point_metadata(payload).get("parent_content")
    if isinstance(parent_content, str) and parent_content:
        return parent_content
    content = payload.get("page_content")
    return content if isinstance(content, str) else ""


# Chunks read from Qdrant per scroll call, and the most chunks one listing
# request reads before handing back a cursor (bounds request time on
# collections with many chunks per document).
_DOCUMENT_SCROLL_BATCH = 256
_DOCUMENT_SCAN_LIMIT = 5000


def _is_listed_point(payload: dict) -> bool:
    """One entry per source document. Unchunked points are documents.

    A chunked document (points sharing ``metadata.parent_id``) is listed through its first
    chunk only, identified by ``metadata.chunk_index`` == 0. That is a plain marker written
    at ingest; the older rule below — the chunk whose text opens ``metadata.parent_content``
    — is kept for points indexed before it existed, and because it needs a full copy of the
    document on every chunk, which is why new ingests do not write it.
    """
    metadata = _point_metadata(payload)
    if not metadata.get("parent_id"):
        return True
    chunk_index = metadata.get("chunk_index")
    if chunk_index is not None:
        return bool(chunk_index == 0)
    parent_content = metadata.get("parent_content")
    chunk = payload.get("page_content")
    if not isinstance(parent_content, str) or not isinstance(chunk, str):
        return True
    opening = chunk.strip()[:200]
    if not opening:
        # Every string starts with "", so a blank chunk would match any parent.
        return not parent_content.strip()
    return parent_content.lstrip().startswith(opening)


def list_collection_documents(collection_name: str, limit: int = 50, offset: str | None = None) -> dict:
    """
    List one page of a collection's documents as title/link entries, without content.

    Pages count documents, not chunks: chunks are scanned until ``limit``
    documents are found, the collection ends, or ``_DOCUMENT_SCAN_LIMIT`` chunks
    were read. ``next_offset`` is the Qdrant point to resume from; None means
    there is nothing left.
    """
    client = get_qdrant_client()
    cursor: Any = _parse_point_id(offset) if offset else None
    items: list[dict] = []
    scanned = 0
    while cursor is not None or scanned == 0:
        points, next_page = client.scroll(
            collection_name=collection_name,
            limit=_DOCUMENT_SCROLL_BATCH,
            offset=cursor,
            with_payload=True,
            with_vectors=False,
        )
        cursor = next_page
        for index, point in enumerate(points):
            scanned += 1
            payload = point.payload or {}
            if not _is_listed_point(payload):
                continue
            metadata = _point_metadata(payload)
            items.append(
                {
                    "id": str(point.id),
                    "title": _document_title(metadata, _document_content(payload)),
                    "url": _document_url(metadata),
                    # The scraper's own id for the page: what a Fact/SOP mark is keyed on,
                    # because unlike the point id it survives a re-sync.
                    "source_id": _source_identifier(metadata),
                }
            )
            if len(items) >= limit:
                # Scroll offsets are inclusive: resume at the next unread point.
                cursor = points[index + 1].id if index + 1 < len(points) else next_page
                return {"items": items, "next_offset": str(cursor) if cursor is not None else None}
        if not points or scanned >= _DOCUMENT_SCAN_LIMIT:
            break
    return {"items": items, "next_offset": str(cursor) if cursor is not None else None}


def list_memory_row_ids(collection_name: str, limit: int = 500, offset: str | None = None) -> dict:
    """
    One page of a memory collection's points as point id and memory row id.

    llm-server compares the row ids with Postgres and deletes the points of rows that
    are gone. A row can have more than one point, so each point is listed. A collection
    that does not exist holds nothing.
    """
    client = get_qdrant_client()
    try:
        points, next_page = client.scroll(
            collection_name=collection_name,
            limit=limit,
            offset=_parse_point_id(offset) if offset else None,
            with_payload=models.PayloadSelectorInclude(include=["metadata._id"]),
            with_vectors=False,
        )
    except Exception as e:
        if is_not_found_error(e):
            return {"items": [], "next_offset": None}
        raise
    items = []
    for point in points:
        row_id = _point_metadata(point.payload or {}).get("_id")
        items.append({"point_id": str(point.id), "id": str(row_id) if row_id is not None else None})
    return {"items": items, "next_offset": str(next_page) if next_page is not None else None}


# The metadata key each scrape stamps its document id on. Source storage keys every
# document on that same id, so this is the join between an indexed point and its stored
# source. A new scrape adds its key here. Public because search results must carry the
# same keys (controllers/knowledge_document.py): llm-server keys a document's Fact/SOP
# mark on them. kb_number comes before sys_id because ServiceNow gives every new article
# version a new sys_id.
SOURCE_ID_KEYS = ("source_id", "page_id", "kb_number", "sys_id")


# Points read per scroll call of a lookup, and the most one lookup reads per collection.
# Every chunk of a page carries the same id, link and title, so a lookup reads a few
# chunks per page asked for; past the limit it reports itself incomplete rather than
# letting a page it did not reach read as absent.
_DOCUMENT_LOOKUP_BATCH = 256
_DOCUMENT_LOOKUP_LIMIT = 2000


def find_collection_documents(
    collection_name: str, source_ids: list[str], urls: list[str], titles: list[str]
) -> tuple[list[dict], bool]:
    """The documents of a collection whose scraper id, link or title is one of the values
    given, as title/link entries without content, and whether every matching chunk was read.

    A filtered scroll that reads only the fields it returns, so a caller can check whether
    a collection holds a page without listing the collection.
    """
    conditions: list[Any] = []
    # A Confluence page_id is stored as a number, which a string never matches.
    numbers = [int(value) for value in source_ids if value.isdigit()]
    for key in SOURCE_ID_KEYS:
        if source_ids:
            conditions.append(models.FieldCondition(key=f"metadata.{key}", match=models.MatchAny(any=list(source_ids))))
        if numbers:
            conditions.append(models.FieldCondition(key=f"metadata.{key}", match=models.MatchAny(any=numbers)))
    if urls:
        conditions.append(models.FieldCondition(key="metadata.url", match=models.MatchAny(any=list(urls))))
    if titles:
        conditions.append(models.FieldCondition(key="metadata.title", match=models.MatchAny(any=list(titles))))
    if not conditions:
        return [], True
    fields = ["title", "url", "parent_id", "chunk_index", *SOURCE_ID_KEYS]
    client = get_qdrant_client()
    points: list[Any] = []
    cursor: Any = None
    while True:
        page, cursor = client.scroll(
            collection_name=collection_name,
            scroll_filter=models.Filter(should=conditions),
            limit=_DOCUMENT_LOOKUP_BATCH,
            offset=cursor,
            with_payload=models.PayloadSelectorInclude(include=[f"metadata.{field}" for field in fields]),
            with_vectors=False,
        )
        points += page
        if cursor is None or not page or len(points) >= _DOCUMENT_LOOKUP_LIMIT:
            break
    # One entry per document: a chunked document through its first chunk when that chunk
    # was read, else through the first of its chunks that was.
    by_document: dict[str, Any] = {}
    for point in points:
        metadata = _point_metadata(point.payload or {})
        document = str(metadata.get("parent_id") or point.id)
        if document not in by_document or metadata.get("chunk_index") == 0:
            by_document[document] = point
    items = []
    for point in by_document.values():
        metadata = _point_metadata(point.payload or {})
        items.append(
            {
                "id": str(point.id),
                "title": _document_title(metadata, ""),
                "url": _document_url(metadata),
                "source_id": _source_identifier(metadata),
            }
        )
    return items, cursor is None


def _source_identifier(metadata: dict) -> str | None:
    """The id this document was stored under, or None when the scrape stamped none."""
    for key in SOURCE_ID_KEYS:
        value = metadata.get(key)
        # 0 is a legitimate id; "" and None are not. Truthiness alone would drop the
        # first, and `is not None` alone would keep the second and look a blank id up.
        if value is None or value == "":
            continue
        return str(value)
    return None


def stored_source_for(collection_name: str, metadata: dict) -> dict | None:
    """The newest stored source of the page a chunk belongs to, found by the id its
    points carry; None when the scrape kept none or it holds no content. One lookup for
    everything that reads a page's source, so the Docs page and the agent's read agree."""
    if not isinstance(metadata, dict):
        return None
    # Every id the page carries, not just the first: a ServiceNow article synced before
    # kb_number joined SOURCE_ID_KEYS has its source stored under its sys_id.
    for key in SOURCE_ID_KEYS:
        value = metadata.get(key)
        if value is None or value == "":
            continue
        stored = source_store.get_by_source_id(collection_name, str(value))
        if stored and stored.get("content"):
            return stored
    return None


def get_collection_document(collection_name: str, point_id: str) -> dict | None:
    """Return one document with its full content, or None when the point is gone
    (point ids are content hashes, so a re-sync can replace them)."""
    points = get_qdrant_client().retrieve(
        collection_name=collection_name,
        ids=[_parse_point_id(point_id)],
        with_payload=True,
        with_vectors=False,
    )
    if not points:
        return None
    payload = points[0].payload or {}
    metadata = _point_metadata(payload)
    content = _document_content(payload)
    content_source = "indexed"

    # A chunked document indexed after `parent_content` was dropped carries only this
    # chunk's text — a page renders as the ~400 characters of its first fragment. The
    # verbatim document lives in source storage, keyed by the id the chunk already
    # carries, so prefer it and say plainly when it is missing.
    # What the text is, so a reader is shown a rendered page rather than its markup.
    # Anything we serve from the index has already been converted on the way in;
    # only a stored source is still in the form the site returned it.
    content_type = "text/markdown"

    if metadata.get("parent_id") and not metadata.get("parent_content"):
        stored = stored_source_for(collection_name, metadata)
        if stored:
            content = stored["content"]
            content_source = "source"
            content_type = stored.get("content_type") or "text/html"
        else:
            content_source = "fragment"

    return {
        "id": str(points[0].id),
        "title": _document_title(metadata, content),
        "url": _document_url(metadata),
        "source_id": _source_identifier(metadata),
        "content": content,
        # Which of the three the text above is, so a reader is never shown a fragment
        # that looks like a whole document.
        "content_source": content_source,
        "content_type": content_type,
    }
