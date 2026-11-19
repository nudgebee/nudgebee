import hmac
import logging
import os
import threading
from contextlib import asynccontextmanager

import httpx
from dotenv import load_dotenv
from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse
from filelock import FileLock, Timeout
from opentelemetry.instrumentation.fastapi import FastAPIInstrumentor
from opentelemetry.instrumentation.httpx import HTTPXClientInstrumentor
from opentelemetry.instrumentation.requests import RequestsInstrumentor
from qdrant_client.http.exceptions import ResponseHandlingException

from config import setup_logger
from controllers.document_controller import load_module_docs
from rag.core import replica_broadcast
from rag.core.documents import collection as document_collection
from rag.core.documents import (
    embedding_migration,
    kb_capability_backfill,
    kb_document_seed,
    kb_title_fill,
    module_retag_migration,
    platform_capability_sync,
)
from rag.core.utils.db_query import check_encryption_keys
from rag.core.documents.processing import (
    integration_kbs_due_for_catchup,
    mark_kb_catchup_attempt,
)
from utils.config import Config
from utils.shared import set_global_trace, release_lock

# Load .env *before* any os.environ.get below, so local development can
# override RAG_SERVER_TOKEN / RAGSERVER_PORT via .env.
load_dotenv()

os.environ["TF_ENABLE_ONEDNN_OPTS"] = "0"

RAG_SERVER_PORT = int(os.environ.get("RAGSERVER_PORT", 9999))
# Per-service bearer token gating every non-health route. Loaded at
# module import. Enforcement is OPTIONAL: when RAG_SERVER_TOKEN is set,
# the middleware requires a matching X-ACTION-TOKEN header on every
# non-health route; when it is empty (not configured), the middleware
# fails closed and rejects every non-health request (#43750). The caller
# only attaches the header when its own token is set. The header on the
# wire is X-ACTION-TOKEN (same convention as every other backend), but
# the *value* is rag-server-specific so a leak of one backend's token
# doesn't open the others. Health probes are exempt so kubelet liveness
# still works.
RAG_SERVER_TOKEN = os.environ.get("RAG_SERVER_TOKEN", "")
RAG_AUTH_EXEMPT_PATHS = {"/health"}

# Setup logging
setup_logger()
logger = logging.getLogger(__name__)

if not RAG_SERVER_TOKEN:
    logger.warning(
        "RAG_SERVER_TOKEN is empty — the auth middleware will reject every "
        "non-health request until it is set (chart nudgebee_secret / .env)."
    )

lock_dir = "./.locks"


def _start_kb_capability_backfill():
    """Backfill classification labels for KBs ingested before document
    classification existed (PR #38623) — otherwise those KBs (and every
    integration KB, whose scrapers pass no account) never get a Classification
    column until someone re-uploads them. Independent of has_collections since
    it reads which KBs exist from Postgres, not Qdrant. Off by default: unlike
    the migrations above this spends real LLM money at real KB volume; see
    rag/core/documents/kb_capability_backfill.py. Split out of
    post_startup_task to keep that function's branching within the repo's
    max-complexity lint budget.
    """
    if not kb_capability_backfill.is_enabled():
        return
    try:
        kb_capability_backfill.start_background()
        logger.info("KB capability backfill started in the background")
    except Exception as backfill_exc:  # defensive: migration must never block startup
        logger.exception(f"Could not start KB capability backfill (non-fatal): {backfill_exc}")


def _start_kb_document_seed():
    """Copy the per-page labels already on Qdrant chunks into Postgres, which owns
    them (docs/kb-label-ownership-spec.md). No LLM calls; on by default, set
    RAG_KB_DOCUMENT_SEED_ENABLED=false to turn it off.
    """
    if not kb_document_seed.is_enabled():
        return
    try:
        kb_document_seed.start_background()
        logger.info("KB document label seed started in the background")
    except Exception as seed_exc:  # defensive: must never block startup
        logger.exception(f"Could not start KB document label seed (non-fatal): {seed_exc}")


def _start_kb_title_fill():
    """Put each ServiceNow page's title on every chunk of the page. No LLM calls; on by
    default, RAG_KB_TITLE_FILL_ENABLED=false turns it off. llm-server's runbook title rule
    needs the title on whichever chunk a search hits.
    """
    if not kb_title_fill.is_enabled():
        return
    try:
        kb_title_fill.start_background()
        logger.info("KB title fill started in the background")
    except Exception as fill_exc:  # defensive: must never block startup
        logger.exception(f"Could not start KB title fill (non-fatal): {fill_exc}")


def _catch_up_missed_kb_refresh():
    """Reload integration knowledge bases that missed a refresh.

    Split out of post_startup_task to keep it within flake8's complexity limit.
    """
    # Collections existing is not the same as being current: a pod
    # that died partway through the daily refresh leaves the ones it
    # never reached stale until the next day. Catch those up.
    due = integration_kbs_due_for_catchup(Config.kb_catchup_window_hours, Config.kb_catchup_backoff_minutes)
    if due:
        logger.info(f"{len(due)} integration knowledge base(s) missed a refresh - catching up")
        # Recorded before the load, so a pod that dies early still
        # leaves an attempt and the next one waits out the backoff.
        mark_kb_catchup_attempt(due)
        result = load_module_docs(module="knowledge_base", account_ids=None)
        logger.info(f"Catch-up loading result: {result}")
    else:
        logger.info("Found existing collections and no missed refresh - skipping document loading")


def post_startup_task():
    """Background task to load documents on startup if needed."""
    logger.info("Post startup task running - loading documents")

    # Create locks directory if it doesn't exist
    os.makedirs(lock_dir, exist_ok=True)

    # Create a lock file for startup document loading
    lock_file = f"{lock_dir}/startup_load_docs.lock"
    lock = FileLock(lock_file, timeout=0)
    # Store the lock file path for potential cleanup
    lock_path = lock.lock_file

    try:
        # Try to acquire lock (non-blocking)
        lock.acquire(blocking=False)
        logger.info("Acquired lock for startup document loading")

        try:
            document_collection.wait_for_qdrant()

            logger.info("Checking if collections exist...")
            has_collections = document_collection.has_collections()
            logger.info(f"Collection existence check completed - exists: {has_collections}")
            if not has_collections:
                # Before the cache warmer starts, or it reads the old list back.
                document_collection.forget_cached_collections()

            # Warm collection list cache asynchronously to avoid blocking startup
            def warm_cache_async():
                try:
                    logger.info("Warming collection list cache (async)...")
                    from rag.qdrant.client import list_collections_optimized

                    collections = list_collections_optimized()
                    logger.info(f"Cache warmed with {len(collections)} collections")
                except Exception as e:
                    logger.warning(f"Cache warming failed (non-critical): {e}")

            threading.Thread(target=warm_cache_async, daemon=True, name="cache-warmer").start()
            logger.info("Started background cache warming thread")

            # Retag any legacy ``docs`` / ``nudgebee_docs`` collections to
            # ``knowledge_base`` BEFORE deciding to load docs. Running it first
            # means: (a) if the retag renames collections and leaves none under
            # the old names, the has_collections check above is already accurate;
            # (b) an empty Qdrant still short-circuits to document loading below
            # without doing any work. Gated behind an env flag so it can be
            # disabled in case of regressions.
            if module_retag_migration.is_enabled() and has_collections:
                try:
                    retag_summary = module_retag_migration.retag_legacy_modules()
                    logger.info(f"Module retag migration summary: {retag_summary}")
                except Exception as retag_exc:  # defensive: migration must never block startup
                    logger.exception(f"Module retag migration failed (non-fatal): {retag_exc}")

            if not has_collections:
                logger.info("No collections found - starting document loading...")
                # Load docs with memory optimization
                result = load_module_docs(module=None, account_ids=None)
                logger.info(f"Document loading result: {result}")
            else:
                _catch_up_missed_kb_refresh()

            # Rebuild collections whose vectors came from a different embedding
            # model. Started last and on a background thread: registering is
            # cheap, but a full re-embed runs for hours and must not hold the
            # service out of readiness. Collections still queued keep returning
            # what they returned before their turn comes. Runs after the retag
            # so it sees final collection names. Off by default; see
            # rag/core/documents/embedding_migration.py.
            if embedding_migration.is_enabled() and has_collections:
                try:
                    from rag.core.embeddings.generator import get_embeddings
                    from rag.qdrant.client import get_qdrant_client

                    embedding_migration.start_background(get_qdrant_client(), get_embeddings)
                    logger.info("Embedding migration started in the background")
                except Exception as emb_exc:  # defensive: migration must never block startup
                    logger.exception(f"Could not start embedding migration (non-fatal): {emb_exc}")

            # Populate platform_capability rows before the backfill needs them.
            # Best-effort — swallows its own failures, never blocks startup.
            platform_capability_sync.sync_platform_capability_catalog()

            _start_kb_capability_backfill()
            _start_kb_document_seed()
            _start_kb_title_fill()
        except (
            ConnectionError,
            ResponseHandlingException,
            httpx.RequestError,
            httpx.TimeoutException,
            httpx.ConnectError,
        ) as e:
            logger.warning(f"Cannot connect to Qdrant during startup - skipping collection loading: {e}")
            logger.info("Collections will need to be loaded manually when Qdrant becomes available")
        except Exception as e:
            logger.exception(f"Error in startup document loading: {e}")
        finally:
            logger.info("Finished loading documents at startup")
            release_lock(lock, lock_path, "startup_load_docs")
    except Timeout:
        # Another worker is already handling the document loading
        logger.info("Startup document loading is already in progress by another worker")
    except Exception as e:
        logger.warning(f"Unexpected error in post_startup_task: {e}")


@asynccontextmanager
async def lifespan(app: FastAPI):
    """
    Lifespan context manager for FastAPI startup and shutdown events.
    Replaces @app.on_event("startup") and @app.on_event("shutdown").
    """
    # Startup
    check_encryption_keys()
    set_global_trace()
    # Propagate the traceparent on outbound HTTP (embedding / LLM providers,
    # document scraping) so downstream services continue the same trace.
    RequestsInstrumentor().instrument()
    HTTPXClientInstrumentor().instrument()
    logger.info("FastAPI application starting up...")

    # Start the post-startup task in background thread
    thread = threading.Thread(target=post_startup_task, daemon=True)
    thread.start()

    # Every replica holds per-pod caches, so every replica must hear about
    # changes made on other pods and in other services (#40807).
    replica_broadcast.start_replica_broadcast_subscriber()

    yield

    # Shutdown
    logger.info("FastAPI application shutting down...")


def create_app() -> FastAPI:
    """Create and configure the FastAPI application."""
    app = FastAPI(
        title="RAG Server",
        description="Retrieval Augmented Generation Server with Qdrant",
        version="1.0.0",
        lifespan=lifespan,
    )
    # Extract the inbound traceparent and start a server span so this service
    # continues the caller's distributed trace instead of starting a new root.
    FastAPIInstrumentor().instrument_app(app)

    @app.middleware("http")
    async def require_action_token(request: Request, call_next):
        # Normalize trailing slashes so /health and /health/ both bypass
        # auth — kubelet probes and some clients append a slash.
        raw_path = request.url.path
        path = raw_path.rstrip("/") if raw_path != "/" else "/"
        if path in RAG_AUTH_EXEMPT_PATHS:
            return await call_next(request)
        # Fail closed: with no token configured, reject every non-exempt
        # request rather than letting it through. The chart always provisions
        # RAG_SERVER_TOKEN, so this only trips a misconfigured deployment.
        # The empty-token state is logged once at startup, so don't log per
        # request here — a scanned endpoint would otherwise flood the logs.
        if not RAG_SERVER_TOKEN:
            return JSONResponse(
                status_code=401,
                content={"error": "RAG_SERVER_TOKEN not configured"},
            )
        provided = request.headers.get("X-ACTION-TOKEN", "")
        if not hmac.compare_digest(provided, RAG_SERVER_TOKEN):
            return JSONResponse(
                status_code=401,
                content={"error": "invalid or missing X-ACTION-TOKEN"},
            )
        return await call_next(request)

    # Register routers from controllers
    from controllers import (
        health,
        collection_controller,
        migration_controller,
        knowledgebase_controller,
        document_controller,
        search_controller,
        cache_controller,
    )

    app.include_router(health.router, tags=["health"])
    app.include_router(collection_controller.router, tags=["collections"])
    app.include_router(migration_controller.router, tags=["migration"])
    app.include_router(knowledgebase_controller.router, prefix="/api/v1", tags=["knowledgebase"])
    app.include_router(document_controller.router, tags=["documents"])
    app.include_router(search_controller.router, tags=["search"])
    app.include_router(cache_controller.router, tags=["cache"])

    return app


# Create application instance
app = create_app()

if __name__ == "__main__":
    # This block is for running the server directly with `python server.py` for local debugging
    import uvicorn

    logger.info("Starting Uvicorn server for debugging...")

    # Use the same logging config for uvicorn that setup_logger() loaded
    log_config_file = os.getenv("LOGGING_CONFIG_FILE")
    if not log_config_file:
        log_config_file = os.path.join(os.path.dirname(__file__), "config", "logging.json")

    logger.info(f"Using logging config: {log_config_file}")

    uvicorn.run(
        "server:app",
        host="0.0.0.0",
        port=RAG_SERVER_PORT,
        reload=False,
        workers=1,  # Single worker for Qdrant persistent mode
        log_config=log_config_file,  # Use same config as application
    )
