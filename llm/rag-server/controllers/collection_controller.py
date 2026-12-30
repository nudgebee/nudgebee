import json
import logging
import re
from typing import Any, Dict, List, Optional

from fastapi import APIRouter, HTTPException, Query, Response
from pydantic import BaseModel, Field

from rag.core.documents import collection as document_collection
from rag.core.documents import source_store
from rag.exceptions import is_not_found_error

router = APIRouter()
_ACCOUNT_ID = re.compile(r"[A-Za-z0-9-]+")
_MEMORY_MODULE = re.compile(r"memory_[A-Za-z0-9_-]+")
# A Qdrant point id: an unsigned integer or a UUID.
_POINT_ID = re.compile(r"\d+|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}")
logger = logging.getLogger(__name__)


@router.get("/collections")
def list_collections(module: Optional[str] = Query(None)):
    """List all collections, optionally filtered by module."""
    data = document_collection.list_collections(module=module)
    return {"data": data}


# Specific routes MUST come before generic route with path parameter
@router.get("/collections/{collection_name}/query")
def query_collection(
    collection_name: str,
    query: str = Query(""),
    limit: int = Query(10),
):
    """Query a specific collection."""
    try:
        result = document_collection.query_collection(collection_name, query, limit)
        return {"data": result}
    except Exception as e:
        if is_not_found_error(e):
            raise HTTPException(status_code=404, detail=f"Error downloading collection '{collection_name}': {str(e)}")
        raise


@router.get("/collections/{collection_name}/download")
def download_collection(collection_name: str):
    """Download a collection as JSON file."""
    try:
        collection = document_collection.get_collection(collection_name)
        if collection is None:
            raise HTTPException(status_code=404, detail=f"Collection '{collection_name}' not found")

        # Return JSON response with download headers
        content = json.dumps(collection["data"], indent=2)
        return Response(
            content=content,
            media_type="application/json",
            headers={"Content-Disposition": f"attachment; filename={collection_name}.json"},
        )
    except Exception as e:
        if is_not_found_error(e):
            logger.warning(f"Collection Not found {collection_name}: {e}")
            raise HTTPException(status_code=404, detail=f"Collection Not found - '{collection_name}': {str(e)}")
        logger.error(f"Error downloading collection {collection_name}: {e}")
        raise HTTPException(status_code=500, detail=f"Error downloading collection '{collection_name}': {str(e)}")


@router.get("/collections/{collection_name}/documents")
def list_collection_documents(
    collection_name: str,
    limit: int = Query(50, ge=1, le=200),
    offset: Optional[str] = Query(None),
):
    """List a page of a collection's documents (title and link, no content)."""
    try:
        return {"data": document_collection.list_collection_documents(collection_name, limit, offset)}
    except Exception as e:
        if is_not_found_error(e):
            raise HTTPException(status_code=404, detail=f"Collection '{collection_name}' not found")
        logger.error(f"Error listing documents of collection {collection_name}: {e}")
        raise HTTPException(status_code=500, detail=f"Error listing documents of collection '{collection_name}'")


@router.get("/memory/{account_id}/{module}/ids")
def list_memory_row_ids(
    account_id: str,
    module: str,
    limit: int = Query(500, ge=1, le=1000),
    offset: Optional[str] = Query(None),
):
    """A page of a memory collection's point ids and memory row ids, for cleaning up rows deleted in Postgres."""
    if not _MEMORY_MODULE.fullmatch(module):
        raise HTTPException(status_code=400, detail="Only memory modules are listed")
    if not _ACCOUNT_ID.fullmatch(account_id):
        raise HTTPException(status_code=400, detail="Invalid account id")
    if offset and not _POINT_ID.fullmatch(offset):
        raise HTTPException(status_code=400, detail="Invalid offset")
    collection_name = f"{account_id}_{module}"
    try:
        return {"data": document_collection.list_memory_row_ids(collection_name, limit, offset)}
    except Exception as e:
        logger.error(f"Error listing memory ids of collection {collection_name}: {e}")
        raise HTTPException(status_code=500, detail=f"Error listing memory ids of collection '{collection_name}'")


class DocumentLookupRequest(BaseModel):
    collections: List[str] = Field(default_factory=list, max_length=50)
    source_ids: List[str] = Field(default_factory=list, max_length=100)
    urls: List[str] = Field(default_factory=list, max_length=100)
    titles: List[str] = Field(default_factory=list, max_length=200)


@router.post("/collections/documents/lookup")
def lookup_collection_documents(request: DocumentLookupRequest):
    """The documents of the given collections that one of the ids, links or titles names.

    ``complete`` is false when a collection had more matching chunks than one lookup reads,
    so a page that is not in ``items`` may still be held. A collection that does not exist
    holds nothing, so it is skipped rather than failing the lookup.
    """
    found = []
    complete = True
    for name in dict.fromkeys(request.collections):
        try:
            items, read_all = document_collection.find_collection_documents(
                name, request.source_ids, request.urls, request.titles
            )
            complete = complete and read_all
        except Exception as e:
            if is_not_found_error(e):
                continue
            logger.error(f"Error looking up documents of collection {name}: {e}")
            raise HTTPException(status_code=500, detail=f"Error looking up documents of collection '{name}'")
        found += [{"collection": name, **item} for item in items]
    return {"data": {"items": found, "complete": complete}}


@router.get("/collections/{collection_name}/documents/{document_id}")
def get_collection_document(collection_name: str, document_id: str):
    """Get one document of a collection with its content."""
    try:
        document = document_collection.get_collection_document(collection_name, document_id)
    except Exception as e:
        if is_not_found_error(e):
            raise HTTPException(status_code=404, detail=f"Collection '{collection_name}' not found")
        logger.error(f"Error getting document {document_id} of collection {collection_name}: {e}")
        raise HTTPException(status_code=500, detail=f"Error getting document of collection '{collection_name}'")
    if document is None:
        raise HTTPException(status_code=404, detail="Document not found")
    return {"data": document}


@router.get("/collections/{collection_name}/source/{content_hash}")
def get_document_source(collection_name: str, content_hash: str):
    """One document's source, exactly as it was fetched.

    What the collection holds is converted and chunked; this is the original. Served by
    content hash so a caller can ask for the version a particular load indexed, not just
    the current one.
    """
    stored = source_store.get(collection_name, content_hash)
    if stored is None:
        # Versions are pruned, so a hash from an older run legitimately disappears. The
        # caller is expected to render "source unavailable", not a broken link.
        raise HTTPException(status_code=404, detail="Source version not found")
    return {"data": stored}


@router.get("/collections/{collection_name}/runs/{run_id}/documents")
def list_run_documents(
    collection_name: str,
    run_id: str,
    limit: int = Query(50, ge=1, le=200),
    offset: Optional[str] = Query(None),
):
    """What one load captured — the documents it indexed, paginated.

    Failures are not here: a page that failed produces no point. They are recorded on the
    load-history row instead.
    """
    return {"data": source_store.documents_for_run(collection_name, run_id, limit=limit, offset=offset)}


# Generic route - MUST come after specific routes
@router.get("/collections/{collection_name}")
def get_collection(collection_name: str):
    """Get details of a specific collection."""
    collection = document_collection.get_collection(collection_name)
    if collection is None:
        raise HTTPException(status_code=404, detail=f"Collection '{collection_name}' not found")
    return {"data": collection}


@router.delete("/collections")
def delete_all_collections():
    """Delete all collections."""
    document_collection.delete_all_collections()
    return {"data": "ok"}


@router.delete("/collections/{collection_name}")
def delete_collection(collection_name: str):
    """Delete a specific collection."""
    document_collection.delete_collection(collection_name)
    return {"data": "ok"}


@router.delete("/collections/module/{module_name}")
def delete_module_collections(module_name: str):
    """Delete all collections for a specific module."""
    document_collection.delete_module_collections(module_name)
    return {"data": "ok"}


@router.post("/admin/configure-ondisk")
def configure_ondisk_storage():
    """
    Configure all collections to use on-disk storage.

    This endpoint:
    - Checks all collections for on-disk storage configuration
    - Configures collections that don't have it enabled
    - Returns detailed status of each collection

    On-disk storage significantly reduces memory usage by storing vectors on disk
    instead of in RAM.

    Returns:
        {
            "total_collections": int,
            "configured": int,
            "already_configured": int,
            "newly_configured": int,
            "failed": int,
            "details": [
                {
                    "collection": str,
                    "status": "already_configured" | "newly_configured" | "failed",
                    "on_disk": bool,
                    "error": str (only if failed)
                }
            ]
        }
    """
    try:
        from rag.qdrant.client import get_qdrant_client, _configure_ondisk_storage

        client = get_qdrant_client()
        result = _configure_ondisk_storage(client)

        return {"data": result}
    except Exception as e:
        logger.error(f"Error configuring on-disk storage: {e}", exc_info=True)
        raise HTTPException(status_code=500, detail="Failed to configure on-disk storage")


@router.post("/admin/export-qdrant-collections")
def export_qdrant_collections():
    """
    Export all collections from Qdrant.

    This endpoint exports all collections with their complete data
    (vectors, documents, metadata) for migration to another Qdrant instance.

    Use case: Migrating from embedded Qdrant to standalone Qdrant server.

    Returns:
        {
            "total_collections": int,
            "exported_collections": int,
            "failed_collections": int,
            "collections": [
                {
                    "name": str,
                    "metadata": dict,
                    "ids": list,
                    "documents": list,
                    "embeddings": list,
                    "metadatas": list
                }
            ],
            "errors": list
        }
    """
    try:
        from rag.migration.qdrant_exporter import QdrantExporter

        logger.info("Starting Qdrant collections export")
        exporter = QdrantExporter()
        result = exporter.export_all_collections(batch_size=100)

        if result["failed_collections"] > 0:
            logger.warning(f"Export completed with {result['failed_collections']} failures")

        logger.info(
            f"Export complete: {result['exported_collections']}/{result['total_collections']} collections exported"
        )

        return {"data": result}

    except Exception as e:
        logger.error(f"Error exporting Qdrant collections: {e}", exc_info=True)
        raise HTTPException(status_code=500, detail="Failed to export Qdrant collections")


@router.post("/admin/import-qdrant-collections")
def import_qdrant_collections(import_data: dict):
    """
    Import collections into Qdrant.

    This endpoint imports collections from export data into Qdrant.
    Collections are created with on_disk=True for both vectors and HNSW index.

    Use case: Completing migration from embedded Qdrant to standalone Qdrant server.

    Request body: Export data from /admin/export-qdrant-collections endpoint

    Returns:
        {
            "total_collections": int,
            "imported_collections": int,
            "failed_collections": int,
            "details": [
                {
                    "collection": str,
                    "status": "success" | "failed",
                    "points_imported": int,
                    "error": str (only if failed)
                }
            ]
        }
    """
    try:
        from rag.migration.qdrant_importer import QdrantImporter

        logger.info("Starting Qdrant collections import")

        if "collections" not in import_data:
            raise HTTPException(status_code=400, detail="Invalid import data: missing 'collections' field")

        importer = QdrantImporter()
        collections = import_data["collections"]

        result: Dict[str, Any] = {
            "total_collections": len(collections),
            "imported_collections": 0,
            "failed_collections": 0,
            "details": [],
        }

        for collection_data in collections:
            collection_name = collection_data.get("name")
            if not collection_name:
                logger.warning("Skipping collection without name")
                result["failed_collections"] += 1
                result["details"].append(
                    {"collection": "unknown", "status": "failed", "error": "Missing collection name"}
                )
                continue

            try:
                logger.info(f"Importing collection: {collection_name}")
                success = importer.import_collection(collection_data, batch_size=100)

                if success:
                    points_count = len(collection_data.get("ids", []))
                    result["imported_collections"] += 1
                    result["details"].append(
                        {"collection": collection_name, "status": "success", "points_imported": points_count}
                    )
                    logger.info(f"Successfully imported collection: {collection_name}")
                else:
                    result["failed_collections"] += 1
                    result["details"].append(
                        {"collection": collection_name, "status": "failed", "error": "Import returned false"}
                    )

            except Exception as e:
                logger.error(f"Error importing collection {collection_name}: {e}", exc_info=True)
                result["failed_collections"] += 1
                result["details"].append(
                    {"collection": collection_name, "status": "failed", "error": "Collection import failed"}
                )

        logger.info(
            f"Import complete: {result['imported_collections']}/{result['total_collections']} collections imported"
        )

        return {"data": result}

    except HTTPException:
        raise
    except Exception as e:
        logger.error(f"Error importing Qdrant collections: {e}", exc_info=True)
        raise HTTPException(status_code=500, detail="Failed to import Qdrant collections")
