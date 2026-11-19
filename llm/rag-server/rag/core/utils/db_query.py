import hashlib
import logging
import threading
import time
import uuid
from collections import defaultdict

from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from sqlalchemy import create_engine, QueuePool, text

from utils.config import Config, DBConfig

logger = logging.getLogger(__name__)

# Create a thread-safe connection pool
engine = create_engine(DBConfig.url, poolclass=QueuePool, pool_size=5, max_overflow=20)

# Simple in-memory cache for integrations
_embeddings_integrations_cache: dict[str, dict] = {}


def decrypt_value(encrypted_value: str) -> str:
    """
    Decrypt an encrypted value using AES-GCM.
    Matches the Go implementation in api-server/services/common/secrets.go.

    Tries NUDGEBEE_ENCRYPTION_KEY, then NUDGEBEE_ENCRYPTION_KEY_PREVIOUS when set,
    so stored values stay readable while the key is rotated. On failure it
    returns the input unchanged (callers rely on that) and logs event=decrypt_failed.
    """
    if not encrypted_value:
        return ""

    if not Config.nudgebee_encryption_key:
        logger.error("NUDGEBEE_ENCRYPTION_KEY not set, cannot decrypt values")
        return encrypted_value

    keys = [Config.nudgebee_encryption_key]
    if Config.nudgebee_encryption_key_previous:
        keys.append(Config.nudgebee_encryption_key_previous)

    error = None
    for hex_key in keys:
        try:
            # First 12 bytes are the nonce (IV), rest is ciphertext
            encrypted_data = bytes.fromhex(encrypted_value)
            plaintext = AESGCM(bytes.fromhex(hex_key)).decrypt(encrypted_data[:12], encrypted_data[12:], None)
            return plaintext.decode("utf-8")
        except Exception as e:
            error = error or e

    logger.warning(
        "event=decrypt_failed service=rag-server store=integration_config_values error=%s",
        type(error).__name__,
        extra={"event": "decrypt_failed", "service": "rag-server", "store": "integration_config_values"},
    )
    return encrypted_value


def _key_fingerprint(hex_key: str) -> str:
    """First 8 hex chars of sha256 over the decoded key bytes; never the key."""
    if not hex_key:
        return "unset"
    try:
        return hashlib.sha256(bytes.fromhex(hex_key)).hexdigest()[:8]
    except ValueError:
        return f"invalid(len={len(hex_key)})"


def check_encryption_keys() -> None:
    """Raise when NUDGEBEE_ENCRYPTION_KEY_PREVIOUS is set but is not 64 hex chars,
    and log the key fingerprints (never the keys). Called once at startup."""
    previous = Config.nudgebee_encryption_key_previous
    if previous:
        try:
            valid = len(previous) == 64 and len(bytes.fromhex(previous)) == 32
        except ValueError:
            valid = False
        if not valid:
            raise ValueError("NUDGEBEE_ENCRYPTION_KEY_PREVIOUS must be 64 hex chars (32 bytes)")
    fields = {"encryption_key_fp": _key_fingerprint(Config.nudgebee_encryption_key)}
    if previous:
        fields["encryption_key_previous_fp"] = _key_fingerprint(previous)
    logger.info("encryption keys loaded %s", " ".join(f"{k}={v}" for k, v in fields.items()), extra=fields)


def get_confluence_integrations(cloud_account_id):
    try:
        with engine.connect() as connection:
            query = text("""
                SELECT i.id, ica.cloud_account_id, icv.name, icv.value
                FROM integrations i
                JOIN integration_config_values icv
                ON i.id = icv.integration_id
                JOIN integrations_cloud_accounts ica
                ON i.id = ica.integration_id
                WHERE i.type = 'confluence'
                AND ica.cloud_account_id = :ac_id
                """)
            params = {"ac_id": cloud_account_id}
            result = connection.execute(query, params)

            integrations = defaultdict(dict)
            for row in result:
                integration_id = row.id
                if "integration_id" not in integrations[integration_id]:
                    integrations[integration_id]["integration_id"] = integration_id
                    integrations[integration_id]["account_id"] = row.cloud_account_id
                    integrations[integration_id]["config"] = {}

                # The token is encrypted at rest (see confluence.go schema).
                # decrypt_value is best-effort: legacy plaintext rows fail
                # AES-GCM and are returned unchanged.
                if row.name == "token":
                    integrations[integration_id]["config"][row.name] = decrypt_value(row.value)
                else:
                    integrations[integration_id]["config"][row.name] = row.value

            return list(integrations.values())

    except Exception as e:
        logger.exception("Error fetching confluence integrations: %s", e)
        return []


def get_servicenow_kb_integrations(cloud_account_id):
    """
    Fetch ServiceNow integrations with sync_knowledge_base enabled.
    ServiceNow integrations are tenant-level, so we fetch the tenant_id from the account
    and query integrations at tenant level.

    Args:
        cloud_account_id: The account ID to get tenant_id from

    Returns:
        List of dicts with integration_id and config.
        Password field is automatically decrypted.
    """
    try:
        with engine.connect() as connection:
            # First, get the tenant_id from the cloud account
            tenant_query = text("""
                SELECT tenant FROM cloud_accounts WHERE id = :ac_id
                """)
            tenant_result = connection.execute(tenant_query, {"ac_id": cloud_account_id})
            tenant_row = tenant_result.fetchone()

            if not tenant_row:
                logger.warning(f"No tenant found for account {cloud_account_id}")
                return []

            tenant_id = tenant_row.tenant

            # Query ServiceNow integrations at tenant level
            query = text("""
                SELECT i.id, icv.name, icv.value
                FROM integrations i
                JOIN integration_config_values icv ON i.id = icv.integration_id
                WHERE i.type = 'servicenow'
                AND i.tenant_id = :tenant_id
                AND i.status = 'enabled'
                """)
            result = connection.execute(query, {"tenant_id": tenant_id})

            integrations = defaultdict(dict)
            for row in result:
                integration_id = row.id
                if "integration_id" not in integrations[integration_id]:
                    integrations[integration_id]["integration_id"] = integration_id
                    integrations[integration_id]["config"] = {}

                # Decrypt password field (ServiceNow passwords are always encrypted)
                if row.name == "password":
                    integrations[integration_id]["config"][row.name] = decrypt_value(row.value)
                else:
                    integrations[integration_id]["config"][row.name] = row.value

            # Filter where sync_knowledge_base is enabled
            filtered = []
            for integration in integrations.values():
                sync_kb = integration.get("config", {}).get("sync_knowledge_base", "false")
                if sync_kb in ("true", "True", True, "1", 1):
                    filtered.append(integration)

            logger.info(f"Found {len(filtered)} ServiceNow KB integrations for tenant {tenant_id}")
            return filtered

    except Exception as e:
        logger.exception("Error fetching ServiceNow KB integrations: %s", e)
        return []


# Serializes the cache-miss DB fetch for the integration caches above, so a
# burst of concurrent requests for an uncached account collapses to a single
# query (the sync fetches run in FastAPI's threadpool) instead of a thundering
# herd. Cache hits don't take the lock.
_embeddings_integrations_cache_lock = threading.Lock()


def _stored_config_value(integration_id, row):
    """A config row's usable value, or None when it must be left unset.

    Secrets are stored encrypted and the row says so, the same flag llm-server
    reads (getLLMIntegrationsForAccount). Handing the stored form straight to a
    provider sends ciphertext as the credential, which comes back as "API key not
    valid" on a key that is perfectly good. decrypt_value returns its input
    unchanged when it fails, so an undecryptable secret is dropped and the caller
    falls back to configuration rather than authenticating with ciphertext.
    """
    value = row.value
    if row.is_encrypted and value:
        decrypted = decrypt_value(value)
        if decrypted == value:
            logger.warning("Integration %s: could not decrypt %s; leaving it unset", integration_id, row.name)
            return None
        return decrypted
    return value


def _get_integrations_cached(cache, lock, cloud_account_id, integration_type):
    """Return cached integration configs for an account, fetching on a miss.

    Double-checked locking: the fast path reads the cache lock-free; on a miss
    we take the lock, re-check (another thread may have filled it while we
    waited), and only then query the DB.
    """
    now = time.time()
    cache_entry = cache.get(cloud_account_id)
    if cache_entry and now - cache_entry["time"] < Config.rag_llm_provider_cache_ttl:
        logger.info(f"Returning cached {integration_type} integrations for cloud_account_id={cloud_account_id}")
        return cache_entry["data"]

    with lock:
        cache_entry = cache.get(cloud_account_id)
        if cache_entry and time.time() - cache_entry["time"] < Config.rag_llm_provider_cache_ttl:
            return cache_entry["data"]
        try:
            with engine.connect() as connection:
                query = text("""
                    SELECT i.id, ica.cloud_account_id, icv.name, icv.value, icv.is_encrypted
                    FROM integrations i
                    JOIN integration_config_values icv
                    ON i.id = icv.integration_id
                    JOIN integrations_cloud_accounts ica
                    ON i.id = ica.integration_id
                    WHERE i.type = :integration_type
                    AND ica.cloud_account_id = :ac_id
                    """)
                result = connection.execute(query, {"ac_id": cloud_account_id, "integration_type": integration_type})

                integrations = defaultdict(dict)
                for row in result:
                    integration_id = row.id
                    if "integration_id" not in integrations[integration_id]:
                        integrations[integration_id]["integration_id"] = integration_id
                        integrations[integration_id]["account_id"] = row.cloud_account_id
                        integrations[integration_id]["config"] = {}

                    value = _stored_config_value(integration_id, row)
                    if value is None:
                        continue
                    integrations[integration_id]["config"][row.name] = value

                data = list(integrations.values())
                cache[cloud_account_id] = {"data": data, "time": time.time()}
                logger.info(f"Fetched {len(integrations)} {integration_type} integrations for {cloud_account_id}")
                return data

        except Exception as e:
            logger.exception("Error fetching %s integrations: %s", integration_type, e)
            return []


def choose_account_llm_integration(cloud_account_id, candidates):
    """The integration an account resolves against, or None for the environment defaults.

    Mirrors llm-server's chooseAccountLLMIntegration (llms/runtime/llm_default_pick.go),
    and both run llm/llm-server/agents/core/testdata/llm_default_cases.json. Each
    candidate is (id, linked to the account, marked default on the account's link,
    tenant default). The account's own default wins, otherwise the tenant default.
    Picking never depends on how many integrations an account has.
    """
    own = [c[0] for c in candidates if c[1] and c[2]]
    tenant = [c[0] for c in candidates if c[3]]
    if len(own) == 1:
        return own[0]
    if len(own) > 1:
        logger.error(
            f"LLM config: account {cloud_account_id} has {len(own)} integrations marked default; "
            "using the tenant default"
        )
    if len(tenant) == 1:
        return tenant[0]
    if len(tenant) > 1:
        logger.error(f"LLM config: tenant of account {cloud_account_id} has {len(tenant)} tenant defaults")
    return None


def get_default_llm_integration(cloud_account_id):
    """The one LLM integration this account resolves against, or None.

    Loads the candidates llm-server's selectAccountLLMIntegration loads: enabled
    integrations linked to the account, plus the tenant default whether or not it
    is linked to the account. The rule is choose_account_llm_integration.
    """
    query = text("""
        SELECT i.id,
               bool_or(ia.cloud_account_id IS NOT NULL) AS linked,
               bool_or(COALESCE(ia.default_llm_provider, false)) AS account_default,
               bool_or(COALESCE(icv.value = 'true', false)) AS tenant_default
        FROM integrations i
        LEFT JOIN integrations_cloud_accounts ia ON ia.integration_id = i.id AND ia.cloud_account_id = :ac_id
        LEFT JOIN integration_config_values icv
               ON icv.integration_id = i.id AND icv.name = 'default_llm_provider'
        WHERE i.type = 'llm' AND i.status = 'enabled'
          AND (ia.cloud_account_id IS NOT NULL
               OR (icv.value = 'true' AND i.tenant_id = (SELECT tenant FROM cloud_accounts WHERE id = :ac_id)))
        GROUP BY i.id
        """)
    try:
        with engine.connect() as connection:
            rows = connection.execute(query, {"ac_id": cloud_account_id}).fetchall()
    except Exception as exc:
        logger.error(f"Failed to select default LLM integration for {cloud_account_id}: {exc}")
        return None
    return choose_account_llm_integration(cloud_account_id, rows)


def get_llm_integration_config(integration_id):
    """The decrypted config of one LLM integration, or {} when it cannot be read.

    Read by id rather than through the account's links, because the integration an
    account uses can be the tenant default, which need not be linked to it.
    """
    query = text("""
        SELECT icv.name, icv.value, icv.is_encrypted
        FROM integration_config_values icv
        WHERE icv.integration_id = :integration_id
        """)
    try:
        with engine.connect() as connection:
            rows = connection.execute(query, {"integration_id": integration_id})
            config = {}
            for row in rows:
                value = _stored_config_value(integration_id, row)
                if value is not None and row.name:
                    config[row.name] = value
            return config
    except Exception as exc:
        logger.error(f"Failed to read LLM integration {integration_id}: {exc}")
        return {}


def get_embeddings_integrations(cloud_account_id):
    return _get_integrations_cached(
        _embeddings_integrations_cache, _embeddings_integrations_cache_lock, cloud_account_id, "embeddings"
    )


# ---------------------------------------------------------------------------
# Tenant-scoped helpers
#
# ServiceNow and Confluence integrations are tenant-level resources — the
# source data is identical across every cloud account in a tenant, so
# ingesting once per tenant (not once per account) avoids N× duplicate
# scrapes and N× storage. These helpers support that pattern:
#
#   1. ``list_active_tenants`` — which tenants have at least one active K8s
#      cloud account (the existing activity signal used by scrapers).
#   2. ``get_*_integrations_for_tenant`` — integrations at the tenant level.
#   3. ``get_tenant_id_for_account`` / ``get_first_active_account_for_tenant``
#      — bridge functions for search-time lookups and for picking an account
#      whose credentials drive tenant-level embeddings.
# ---------------------------------------------------------------------------


def list_active_tenants():
    """Return a list of tenant IDs that have at least one active K8s cloud account.

    Activity signal matches ``get_active_accounts``: account must be active
    and paired with a CONNECTED agent of type ``kubernetes``.
    """
    try:
        with engine.connect() as connection:
            query = text(
                "SELECT DISTINCT ca.tenant FROM cloud_accounts ca "
                "INNER JOIN agent a ON ca.id = a.cloud_account_id "
                "WHERE ca.status = 'active' AND a.status = 'CONNECTED' "
                "AND ca.tenant IS NOT NULL"
            )
            result = connection.execute(query)
            return [row.tenant for row in result]
    except Exception as e:
        logger.exception("Error listing active tenants: %s", e)
        return []


def get_tenant_id_for_account(cloud_account_id):
    """Resolve the tenant ID for a cloud account. Returns None if not found."""
    if not cloud_account_id:
        return None
    try:
        with engine.connect() as connection:
            query = text("SELECT tenant FROM cloud_accounts WHERE id = :ac_id")
            row = connection.execute(query, {"ac_id": cloud_account_id}).fetchone()
            return row.tenant if row else None
    except Exception as e:
        logger.exception("Error resolving tenant for account %s: %s", cloud_account_id, e)
        return None


def get_active_accounts_for_tenant(tenant_id):
    """Return all active K8s cloud accounts belonging to a tenant.

    Used by tenant-scoped scrapers to honour ``account_ids`` filters — the
    caller may target a specific account in the tenant, so we need the full
    set of accounts in the tenant to compute the intersection rather than
    picking an arbitrary one.
    """
    if not tenant_id:
        return []
    try:
        with engine.connect() as connection:
            query = text(
                "SELECT ca.id FROM cloud_accounts ca "
                "INNER JOIN agent a ON ca.id = a.cloud_account_id "
                "WHERE ca.status = 'active' AND a.status = 'CONNECTED' "
                "AND ca.tenant = :tenant_id"
            )
            result = connection.execute(query, {"tenant_id": tenant_id})
            return [row.id for row in result]
    except Exception as e:
        logger.exception("Error fetching active accounts for tenant %s: %s", tenant_id, e)
        return []


def get_first_active_account_for_tenant(tenant_id):
    """Pick any one active cloud account in a tenant.

    Used to source embeddings / LLM-provider config for tenant-scoped scrapes
    without introducing a separate tenant-level embeddings API. Any account
    in the tenant works because LLM integrations are typically shared, and
    the embedding text is identical across accounts for tenant-scoped data.
    """
    if not tenant_id:
        return None
    try:
        with engine.connect() as connection:
            query = text(
                "SELECT ca.id FROM cloud_accounts ca "
                "INNER JOIN agent a ON ca.id = a.cloud_account_id "
                "WHERE ca.status = 'active' AND a.status = 'CONNECTED' "
                "AND ca.tenant = :tenant_id "
                # Deterministic choice: the account picked here sets the embedding
                # model of tenant-scoped collections. It still changes if this account
                # disconnects (tracked in #40313: record the model per collection).
                "ORDER BY ca.id "
                "LIMIT 1"
            )
            row = connection.execute(query, {"tenant_id": tenant_id}).fetchone()
            return row.id if row else None
    except Exception as e:
        logger.exception("Error fetching first account for tenant %s: %s", tenant_id, e)
        return None


def _as_uuid_str(value):
    """Return ``value`` as a canonical UUID string, or None if it isn't one.

    The scope identifiers reaching search are plain strings and are compared
    against ``uuid`` columns. Sentinels like ``"global"`` or ``""`` would make
    Postgres raise ``invalid input syntax for type uuid``; screening them here
    keeps the query indexable (no ``::text`` casts) and keeps a non-UUID scope
    from looking like a database failure.
    """
    try:
        return str(uuid.UUID(str(value)))
    except (AttributeError, TypeError, ValueError):
        return None


def _kb_collection_name(row):
    """Vector-collection name a ``llm_knowledgebases`` row owns."""
    if row.integration_id:
        return f"{row.integration_id}_knowledge_base"
    return f"kb_{row.id}"


def _org_kb_visible(row, own_names):
    """Whether an organisation knowledge base (no ``account_id``) reaches this account.

    ``organisation`` reaches every account in the tenant unless the account
    switched it off; ``selected_accounts`` reaches only accounts switched on.
    ``row.override_enabled`` is this account's switch (None when it has none).
    The account's own manual knowledge base of the same name wins over it,
    except over an integration's: that name comes from the integration (#40605).
    """
    shadowed = not row.integration_id and row.name and row.name.lower() in own_names
    if not row.enabled or shadowed:
        return False
    if row.visibility == "organisation":
        return row.override_enabled is not False
    if row.visibility == "selected_accounts":
        return row.override_enabled is True
    return False


def _live_kb_names_from_rows(rows, account_uuid):
    """Collapse ``llm_knowledgebases`` rows into the searchable collection names.

    Enabled account rows contribute their collection name; disabled ones
    contribute nothing.

    Organisation knowledge bases (no ``account_id``) follow ``_org_kb_visible``.
    An integration's knowledge base is its organisation row (#40605); a
    per-account integration row is the old shape and is ignored.
    Another account's manual knowledge base never counts here: its collection is
    already hidden by its ``account`` metadata, and leaving it out keeps this
    gate equal to llm-server's visibility rule for an account query (shared
    fixture ``tests/fixtures/kb_visibility_cases.json``). A tenant-only query
    (no account) keeps account rows and hides ``selected_accounts`` ones;
    collection metadata still decides what such a query can reach.
    """
    rows = list(rows)
    own_names = {
        row.name.lower()
        for row in rows
        if account_uuid
        and row.account_id is not None
        and not row.integration_id
        and str(row.account_id) == account_uuid
        and row.name
    }
    names = set()
    for row in rows:
        if row.account_id is not None and row.integration_id:
            continue
        if account_uuid and row.account_id is not None and str(row.account_id) != account_uuid:
            continue
        if row.account_id is None:
            if _org_kb_visible(row, own_names):
                names.add(_kb_collection_name(row))
        elif row.enabled:
            names.add(_kb_collection_name(row))
    return names


def get_live_kb_collection_names(account_id, tenant_id):
    """Vector-collection names still backed by a live knowledge base.

    Returns the set of collection names that ``account_id`` / ``tenant_id`` may
    search, derived from surviving ``llm_knowledgebases`` rows:

    - manual KBs      → ``kb_<kb_id>``                  (knowledgebase_controller)
    - integration KBs → ``<integration_id>_knowledge_base`` (scraper)

    The gate is ``status != 'archived'``, not ``status = 'active'``. Archived is
    the only status that means "this content should stop being served";
    ``processing`` and ``error`` are transient load states on a KB whose
    previously-indexed documents are still the best we have. Requiring 'active'
    would blank a customer's whole Confluence KB out of search on one failed
    nightly scrape — a worse failure than the stale collections this filter
    exists to remove.

    Integration rows additionally require their integration to still exist and
    be ``enabled``. Row status alone would get there eventually — llm-server's
    kb_sync archives KBs of ineligible integrations — but that reconcile is
    asynchronous, and search must not serve a disabled integration's content
    while it catches up.

    Rows the user has switched off (``kb.enabled = false``) are excluded. An
    integration's knowledge base is one organisation row (#40605), switched off
    per account through ``llm_kb_account_overrides``; a per-account integration
    row is the old shape and contributes nothing. See ``_live_kb_names_from_rows``.

    Organisation knowledge bases (``account_id`` NULL) are found through the
    tenant clause; restriction, switch-off and the name clash with the
    account's own knowledge bases are applied in ``_org_kb_visible``. Their
    collections carry ``tenant_id`` metadata, so this gate is what keeps a
    restricted one away from the other accounts of the tenant.

    Alert playbook rows (``kb_type = 'alert_playbook'``) are internal state of
    event analysis with no collection: they are left out here, so one never
    counts as a live KB and never shadows an organisation KB's name.

    Returns ``None`` when the scope can't be resolved (neither identifier is a
    UUID) or the query fails. Search excludes KB-backed collections in that case;
    exact document reads reject access rather than assuming eligibility.
    """
    account_uuid = _as_uuid_str(account_id)
    tenant_uuid = _as_uuid_str(tenant_id)
    if not account_uuid and not tenant_uuid:
        return None
    try:
        with engine.connect() as connection:
            # kb.enabled is NOT filtered in SQL: a disabled own manual KB still
            # shadows an organisation KB of the same name (_live_kb_names_from_rows).
            query = text("""
                SELECT kb.id, kb.integration_id, kb.account_id, kb.enabled, kb.name, kb.visibility,
                       o.enabled AS override_enabled
                FROM llm_knowledgebases kb
                LEFT JOIN integrations i ON kb.integration_id = i.id
                LEFT JOIN llm_kb_account_overrides o ON o.kb_id = kb.id AND o.account_id = :account_id
                WHERE kb.status != 'archived'
                  AND kb.kb_type <> 'alert_playbook'
                  AND (kb.account_id = :account_id OR kb.tenant_id = :tenant_id)
                  AND (kb.integration_id IS NULL OR i.status = 'enabled')
            """)
            result = connection.execute(query, {"account_id": account_uuid, "tenant_id": tenant_uuid})
            return _live_kb_names_from_rows(result, account_uuid)
    except Exception as e:
        logger.exception("Error fetching live knowledge bases for account %s / tenant %s: %s", account_id, tenant_id, e)
        return None


def get_confluence_integrations_for_tenant(tenant_id):
    """Fetch Confluence integrations for an entire tenant.

    Joins through ``integrations_cloud_accounts`` → ``cloud_accounts`` so
    this works regardless of whether ``integrations.tenant_id`` is populated
    for the Confluence row (the column is populated for ServiceNow; Confluence
    uses the account pivot). Returns one entry per distinct integration.
    """
    if not tenant_id:
        return []
    try:
        with engine.connect() as connection:
            query = text("""
                SELECT DISTINCT i.id, icv.name, icv.value
                FROM integrations i
                JOIN integration_config_values icv ON i.id = icv.integration_id
                JOIN integrations_cloud_accounts ica ON i.id = ica.integration_id
                JOIN cloud_accounts ca ON ica.cloud_account_id = ca.id
                WHERE i.type = 'confluence' AND ca.tenant = :tenant_id
            """)
            result = connection.execute(query, {"tenant_id": tenant_id})

            integrations: dict = defaultdict(dict)
            for row in result:
                integration_id = row.id
                if "integration_id" not in integrations[integration_id]:
                    integrations[integration_id]["integration_id"] = integration_id
                    integrations[integration_id]["tenant_id"] = tenant_id
                    integrations[integration_id]["config"] = {}
                # The token is encrypted at rest (see confluence.go schema).
                # decrypt_value is best-effort: legacy plaintext rows fail
                # AES-GCM and are returned unchanged.
                if row.name == "token":
                    integrations[integration_id]["config"][row.name] = decrypt_value(row.value)
                else:
                    integrations[integration_id]["config"][row.name] = row.value

            return list(integrations.values())
    except Exception as e:
        logger.exception("Error fetching Confluence integrations for tenant %s: %s", tenant_id, e)
        return []


def get_servicenow_kb_integrations_for_tenant(tenant_id):
    """Fetch ServiceNow KB integrations for a tenant.

    Mirrors ``get_servicenow_kb_integrations`` but accepts tenant_id directly
    (no cloud_account → tenant lookup), and applies the same sync_knowledge_base
    gating + password decryption.
    """
    if not tenant_id:
        return []
    try:
        with engine.connect() as connection:
            query = text("""
                SELECT i.id, icv.name, icv.value
                FROM integrations i
                JOIN integration_config_values icv ON i.id = icv.integration_id
                WHERE i.type = 'servicenow'
                AND i.tenant_id = :tenant_id
                AND i.status = 'enabled'
            """)
            result = connection.execute(query, {"tenant_id": tenant_id})

            integrations: dict = defaultdict(dict)
            for row in result:
                integration_id = row.id
                if "integration_id" not in integrations[integration_id]:
                    integrations[integration_id]["integration_id"] = integration_id
                    integrations[integration_id]["tenant_id"] = tenant_id
                    integrations[integration_id]["config"] = {}
                if row.name == "password":
                    integrations[integration_id]["config"][row.name] = decrypt_value(row.value)
                else:
                    integrations[integration_id]["config"][row.name] = row.value

            filtered = []
            for integration in integrations.values():
                sync_kb = integration.get("config", {}).get("sync_knowledge_base", "false")
                if sync_kb in ("true", "True", True, "1", 1):
                    filtered.append(integration)
            logger.info(f"Found {len(filtered)} ServiceNow KB integrations for tenant {tenant_id}")
            return filtered
    except Exception as e:
        logger.exception("Error fetching ServiceNow KB integrations for tenant %s: %s", tenant_id, e)
        return []


# Single-entry cache for the platform_capability half of llm_kb_capability_entries:
# global, not account-keyed (see the migration comment — the capability set
# is a property of what's deployed, not of any one account), so there's only
# ever one cache slot rather than the per-account dicts above.
_capability_catalog_cache: dict | None = None
_capability_catalog_cache_lock = threading.Lock()
_CAPABILITY_CATALOG_CACHE_TTL_SECONDS = 300


def get_capability_catalog() -> list[dict]:
    """Return the platform's real, classified capabilities (agent tools +
    workflow tasks) — the entry_type = 'platform_capability' rows of
    ``llm_kb_capability_entries``, written by llm-server
    (tools/core/capability_catalog.go), read here directly over this
    module's existing metastore connection rather than a call back into
    llm-server (no reverse-direction HTTP dependency exists anywhere in this
    codebase; see the migration's comment for why this mirrors the
    integrations-config reads above instead of introducing one).

    llm_kb_capability_entries also holds this module's own entry_type =
    'kb_collection' rows (see set_kb_collection_summary below) and llm-server's
    entry_type = 'kb_document_mark' rows (a user's Fact/SOP decision, never
    read or written from here) — the WHERE clause is what keeps this call's
    result to platform_capability rows alone.

    A capability with scope 'unclassified' is included, not filtered out —
    callers must treat it the same as 'no capability exists', never as
    narrow. On any read failure, returns an empty list (fail closed: no
    known capabilities to ground a mention against is safer than a partial
    or stale list silently standing in for the real one).
    """
    global _capability_catalog_cache
    now = time.time()
    if _capability_catalog_cache and now - _capability_catalog_cache["time"] < _CAPABILITY_CATALOG_CACHE_TTL_SECONDS:
        fresh: list[dict] = _capability_catalog_cache["data"]
        return fresh

    with _capability_catalog_cache_lock:
        if (
            _capability_catalog_cache
            and time.time() - _capability_catalog_cache["time"] < _CAPABILITY_CATALOG_CACHE_TTL_SECONDS
        ):
            cached: list[dict] = _capability_catalog_cache["data"]
            return cached
        try:
            with engine.connect() as connection:
                query = text(
                    "SELECT name, surface, scope, description FROM llm_kb_capability_entries "
                    "WHERE entry_type = 'platform_capability'"
                )
                rows = connection.execute(query)
                catalog = [
                    {"name": row.name, "surface": row.surface, "scope": row.scope, "description": row.description}
                    for row in rows
                ]
            _capability_catalog_cache = {"data": catalog, "time": time.time()}
            logger.info(f"Loaded {len(catalog)} capabilities from llm_kb_capability_entries")
            return catalog
        except Exception as e:
            logger.exception("Error fetching capability catalog: %s", e)
            return []


def set_kb_collection_summary(
    collection_name: str, kinds: list[str], shapes: list[str], capabilities: list[str]
) -> None:
    """Write a collection's entry_type = 'kb_collection' rollup row of
    ``llm_kb_capability_entries``: every kind, shape and grounded capability the
    labelled chunks of the collection carry. A collection with no labelled chunk
    has no row, so an empty rollup deletes it.

    The row is derived data, recomputed by documents/processing.py
    refresh_kb_collection_summary from the labels on the chunks' vector payload
    (which is what says whether a chunk is classified, and what RAG's
    metadata_filter matches at query time) — it only feeds the Knowledge Base
    tab. Best-effort: a failure is logged and swallowed rather than failing
    ingestion; the row is rebuilt by the next refresh or the backfill.
    """
    try:
        with engine.connect() as connection:
            with connection.begin():
                if not (kinds or shapes or capabilities):
                    connection.execute(
                        text(
                            "DELETE FROM llm_kb_capability_entries "
                            "WHERE entry_type = 'kb_collection' AND collection_name = :collection_name"
                        ),
                        {"collection_name": collection_name},
                    )
                    return
                connection.execute(
                    text("""
                        INSERT INTO llm_kb_capability_entries
                            (entry_type, collection_name, kinds, shapes, capabilities, updated_at)
                        VALUES
                            ('kb_collection', :collection_name, :kinds, :shapes, :capabilities, NOW())
                        ON CONFLICT (collection_name) WHERE entry_type = 'kb_collection' DO UPDATE
                        SET kinds = EXCLUDED.kinds,
                            shapes = EXCLUDED.shapes,
                            capabilities = EXCLUDED.capabilities,
                            updated_at = NOW()
                        """),
                    {
                        "collection_name": collection_name,
                        "kinds": kinds,
                        "shapes": shapes,
                        "capabilities": capabilities,
                    },
                )
    except Exception as e:
        logger.exception("Error writing the KB classification summary of collection %s: %s", collection_name, e)


def upsert_kb_document_labels(rows: list[dict]) -> int:
    """Write entry_type = 'kb_document' rows: insert the missing ones and bring an existing
    row up to date when its labels differ from the ones its page's chunks now carry.

    The chunks' vector payload is the only classifier output, and this rag-server code is
    the only writer of these rows, so a row is a copy of the payload, kept current by the
    startup seed and by every ``refresh_kb_collection_summary``. A page that is
    re-classified therefore changes its row too. A figure-only page carries no
    source_version and leaves a known one in place.

    Each row is ``{collection_name, document_key, kind, shape, capabilities, source_version}``
    (source_version None = "version unknown"). A second run over the same labels changes
    nothing.

    Returns the number of rows written (inserted or changed). Raises on a database error:
    the caller retries or logs, and a swallowed failure would look like a run that wrote
    nothing.
    """
    if not rows:
        return 0
    # ON CONFLICT DO UPDATE cannot touch the same row twice in one statement, so a batch
    # carries one row per key: the first, unless a later one has capabilities and it has none.
    unique: dict = {}
    for row in rows:
        key = (row["collection_name"], row["document_key"])
        if key not in unique or (row.get("capabilities") and not unique[key].get("capabilities")):
            unique[key] = row
    # A fixed key order, so two writers upserting overlapping pages (the startup seed and a refresh)
    # take their row locks in the same order and cannot deadlock.
    rows = sorted(unique.values(), key=lambda r: (r["collection_name"], r["document_key"]))
    values, params = [], {}
    for i, row in enumerate(rows):
        values.append(
            f"('kb_document', :collection_name_{i}, :document_key_{i}, :kinds_{i}, :shapes_{i}, "
            f":capabilities_{i}, :source_version_{i}, NOW())"
        )
        params[f"collection_name_{i}"] = row["collection_name"]
        params[f"document_key_{i}"] = row["document_key"]
        params[f"kinds_{i}"] = [row["kind"]]
        params[f"shapes_{i}"] = [row["shape"]] if row.get("shape") else []
        params[f"capabilities_{i}"] = row.get("capabilities") or []
        params[f"source_version_{i}"] = row.get("source_version")
    # One statement per batch, one round trip; rowcount is the rows inserted plus the
    # rows whose labels changed.
    statement = (
        "INSERT INTO llm_kb_capability_entries "
        "(entry_type, collection_name, document_key, kinds, shapes, capabilities, source_version, updated_at) "
        f"VALUES {', '.join(values)} "
        "ON CONFLICT (collection_name, document_key) WHERE entry_type = 'kb_document' DO UPDATE "
        "SET kinds = EXCLUDED.kinds, shapes = EXCLUDED.shapes, capabilities = EXCLUDED.capabilities, "
        "source_version = COALESCE(EXCLUDED.source_version, llm_kb_capability_entries.source_version), "
        "updated_at = NOW() "
        "WHERE (llm_kb_capability_entries.kinds, llm_kb_capability_entries.shapes, "
        "llm_kb_capability_entries.capabilities) IS DISTINCT FROM "
        "(EXCLUDED.kinds, EXCLUDED.shapes, EXCLUDED.capabilities) "
        "OR (EXCLUDED.source_version IS NOT NULL "
        "AND llm_kb_capability_entries.source_version IS DISTINCT FROM EXCLUDED.source_version)"
    )
    with engine.connect() as connection:
        with connection.begin():
            result = connection.execute(text(statement), params)
            return result.rowcount or 0


def list_sys_id_keyed_marks() -> list[str]:
    """Fact/SOP mark keys still stored as ``<collection>|<ServiceNow sys_id>`` (32 hex
    characters), from before the KB number became a ServiceNow article's key. Most recently
    changed first, so when two versions of one article both carry a mark, the newer choice is
    the one that moves. Raises on a database error."""
    with engine.connect() as connection:
        rows = connection.execute(
            text(
                "SELECT document_key FROM llm_kb_capability_entries "
                "WHERE entry_type = 'kb_document_mark' AND document_key ~ '[|][0-9a-f]{32}$' "
                "GROUP BY document_key ORDER BY MAX(updated_at) DESC"
            )
        )
        return [row.document_key for row in rows]


def rekey_kb_document_marks(pairs: list[tuple[str, str]]) -> int:
    """Move each mark from its old key to its new one, keeping the user's choice. Where the
    same tenant or account already has a mark under the new key, that newer mark wins and
    the old row is dropped. Returns the number of rows moved or dropped. Raises on a
    database error."""
    changed = 0
    with engine.connect() as connection:
        with connection.begin():
            # Replicas starting together run this one at a time, so each sees the other's moves.
            connection.execute(text("SELECT pg_advisory_xact_lock(hashtext('kb_document_mark_rekey'))"))
            for old, new in pairs:
                params = {"old": old, "new": new}
                changed += (
                    connection.execute(
                        text(
                            "DELETE FROM llm_kb_capability_entries o "
                            "WHERE o.entry_type = 'kb_document_mark' AND o.document_key = :old "
                            "AND EXISTS (SELECT 1 FROM llm_kb_capability_entries n "
                            "WHERE n.entry_type = 'kb_document_mark' AND n.document_key = :new "
                            "AND n.tenant_id = o.tenant_id AND n.account_id IS NOT DISTINCT FROM o.account_id)"
                        ),
                        params,
                    ).rowcount
                    or 0
                )
                changed += (
                    connection.execute(
                        text(
                            "UPDATE llm_kb_capability_entries SET document_key = :new, updated_at = NOW() "
                            "WHERE entry_type = 'kb_document_mark' AND document_key = :old"
                        ),
                        params,
                    ).rowcount
                    or 0
                )
    return changed


def get_db_now():
    """The database's current time, in the same timezone-less form as ``updated_at`` (which
    defaults to NOW()), so it compares with that column exactly. Raises on a database error."""
    with engine.connect() as connection:
        return connection.execute(text("SELECT NOW()::timestamp")).scalar()


def delete_stale_sys_id_kb_documents(collection_name: str, live_keys: list[str], started_at) -> int:
    """Drop ``kb_document`` label rows of one collection keyed ``<collection>|<ServiceNow sys_id>``
    (32 hex characters) that are not among ``live_keys``, the keys the label seed just wrote, and
    that were last written before ``started_at``, when the seed began. A row another writer
    (the refresh after an ingest) wrote since then is newer and stays.

    ServiceNow articles are keyed by KB number since the key change, and the seed wrote the new
    row beside the old one. llm-server reads only the current key, so a sys_id row the seed did
    not write is never read again and only doubles the counts. A row for a page that is still
    live is in ``live_keys`` and stays. Idempotent. Returns the rows deleted. Raises on a
    database error.
    """
    with engine.connect() as connection:
        with connection.begin():
            result = connection.execute(
                text(
                    "DELETE FROM llm_kb_capability_entries "
                    "WHERE entry_type = 'kb_document' AND collection_name = :collection_name "
                    "AND document_key ~ '[|][0-9a-f]{32}$' AND NOT (document_key = ANY(:live_keys)) "
                    "AND updated_at < :started_at"
                ),
                {"collection_name": collection_name, "live_keys": live_keys, "started_at": started_at},
            )
            return result.rowcount or 0


def get_kb_summary_collection_names() -> set[str]:
    """Every collection that has an entry_type = 'kb_collection' row. The backfill
    uses it to find collections whose chunks are labelled but whose row is missing.

    Raises on a database error: an empty set is a meaningful answer ("no rollups
    yet"), so a failed read must not be mistaken for one.
    """
    with engine.connect() as connection:
        rows = connection.execute(
            text("SELECT collection_name FROM llm_kb_capability_entries WHERE entry_type = 'kb_collection'")
        )
        return {row.collection_name for row in rows}


def has_kb_collection_summary(collection_name: str) -> bool:
    """Whether a collection has a rollup row. False on a database error: the
    caller only uses it to decide whether a row needs correcting, and leaving
    a stale row is the harmless side of a failed read."""
    try:
        with engine.connect() as connection:
            return (
                connection.execute(
                    text(
                        "SELECT 1 FROM llm_kb_capability_entries "
                        "WHERE entry_type = 'kb_collection' AND collection_name = :collection_name"
                    ),
                    {"collection_name": collection_name},
                ).first()
                is not None
            )
    except Exception as e:
        logger.exception("Error checking the KB classification summary of collection %s: %s", collection_name, e)
        return False


def delete_kb_capabilities(collection_name: str, keep_documents: bool = False) -> None:
    """Drop a knowledge-base collection's entry_type = 'kb_collection' row and, unless
    ``keep_documents``, its per-page entry_type = 'kb_document' label rows.

    Called when the collection itself is deleted (a KB delete, an integration KB
    delete), so a recreated collection never shows the labels of the one it replaced.
    A recreate that must keep the labels (a tag-only edit, a wiped Qdrant being
    rebuilt) passes ``keep_documents``: Postgres owns the page labels and re-embedding
    stamps them back without a classification call.

    Best-effort: the collection is already gone by the time this runs, so a
    failure is logged rather than failing the delete.
    """
    entry_types = ["kb_collection"] if keep_documents else ["kb_collection", "kb_document"]
    try:
        with engine.connect() as connection:
            with connection.begin():
                connection.execute(
                    text(
                        "DELETE FROM llm_kb_capability_entries "
                        "WHERE entry_type = ANY(:entry_types) AND collection_name = :collection_name"
                    ),
                    {"collection_name": collection_name, "entry_types": entry_types},
                )
    except Exception as e:
        logger.exception("Error deleting the KB classification summary of collection %s: %s", collection_name, e)
