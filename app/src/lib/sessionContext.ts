import { trace, SpanStatusCode } from '@opentelemetry/api';

// ---------------------------------------------------------------------------
// The session's authorization payload — loaded from the api-server instead of
// being carried in the NextAuth cookie.
//
// WHY THIS EXISTS (issue #34723). NextAuth runs `strategy: 'jwt'`, so whatever
// the session carries lives in the encrypted cookie. The payload below includes
// four account-id arrays plus a per-account namespace map, all of which grow
// with the tenant's account count — that is the cookie-size / LB header-size
// failure mode. It also froze the grant set at login (or at a 5-minute
// refresh), so a revoked role kept working until the cookie rotated.
//
// The api-server already resolves exactly this payload from the database in
// `security.NewSecurityContext`, caches it for 30 minutes, and invalidates it
// on every grant mutation (`InvalidateCacheFor{Tenant,User}`). This module makes
// the Next.js app one more consumer of that single source, via the existing
// `/v1/authz/get_security_context` RPC that llm-server and runbook-server
// already use.
//
// THIS IS NOT A SECOND AUTHORITATIVE CACHE. The map below is a read-through
// shim with a deliberately tiny TTL (seconds) whose only eviction is that TTL —
// it has no invalidation of its own, because inventing one is how the two
// caches drift apart. Its sole job is to keep a burst of requests (a page load
// fires many /api/graphql calls, plus the /api/auth/session poll) from becoming
// one RPC each.
//
// FAILURE MODE. Authorization data that cannot be loaded must never silently
// read as "this user has no roles" — that turns an api-server blip into a
// tenant-wide 403 storm. Two guards:
//   1. stale-if-error: a previously resolved value keeps being served for
//      STALE_TTL_MS past its freshness deadline whenever a refresh fails, so a
//      short api-server outage is invisible.
//   2. when nothing is cached and the fetch fails, we throw
//      SessionContextUnavailableError. Callers must surface that as
//      "unavailable" (503), never as "unauthorized" (401) or as empty grants.
// ---------------------------------------------------------------------------

export type SessionContext = {
  roles: string[];
  // Write-granted accounts (account_admin). NOT the tenant's full account list.
  accountIds: string[];
  readOnlyAccountIds: string[];
  namespacedAccountIds: string[];
  namespacedReadOnlyAccountIds: string[];
  k8sNamespaces: Record<string, string[]>;
  permissions: string[];
  customRolesEnabled: boolean;
  // Account-scoped custom-role grants per account ({account id: ["<module>:<class>"]}).
  // `permissions` only says a `scoped:` key is held somewhere; this says on
  // which accounts. Read by hasGrantOnAccount() in @lib/auth.
  boundGrants: Record<string, string[]>;
  // Integration-entry-scoped custom-role grants per integration ({integrations
  // id: ["<module>:<class>"]}), same shape as boundGrants but keyed by
  // integration entry instead of account. Read by hasIntegrationScopedPermission()
  // in @lib/auth — the per-row gate behind ListIntegrations.jsx's Edit/Delete menu.
  integrationBoundGrants: Record<string, string[]>;
};

export class SessionContextUnavailableError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'SessionContextUnavailableError';
  }
}

const apiServerUrl = (process.env.SERVICE_API_SERVER_URL ?? 'http://localhost:8000').replace(/\/+$/, '');
const servicesServerToken = process.env.ACTION_API_SERVER_TOKEN ?? '';

// Freshness window. Bounds how long a revoked grant keeps being honored *on top
// of* the api-server's own cache, so keep it in seconds — the whole point of
// sourcing from api-server is that its invalidation reaches every consumer
// promptly. Overridable for deployments that want to trade revocation latency
// for fewer RPCs.
const FRESH_TTL_MS = (() => {
  const raw = parseInt(process.env.SESSION_CONTEXT_TTL_SECONDS ?? '', 10);
  return Number.isFinite(raw) && raw > 0 ? raw * 1000 : 10 * 1000;
})();

// How long a stale value may cover for a failing api-server. Matches the
// api-server's own 30-minute security-context TTL: past that, the upstream
// would have had to re-resolve anyway, so continuing to serve is no longer
// "the value api-server would have given us".
const STALE_TTL_MS = 30 * 60 * 1000;

// Upper bound on one get_security_context call. Without it a hung (not refusing)
// api-server would hold every gateway request for this user until the socket
// times out, because stale-if-error only applies once the fetch has failed.
const FETCH_TIMEOUT_MS = 5 * 1000;

// While a stale value is covering for a failing api-server, wait this long
// before trying again, so each request is answered from the stale value instead
// of each waiting out its own failed fetch first.
const RETRY_COOLDOWN_MS = 5 * 1000;

const CACHE_MAX_ENTRIES = 10000;

type CacheEntry = { value: SessionContext; freshUntil: number; staleUntil: number };

const contextCache = new Map<string, CacheEntry>();
// Single-flight: a cold pod handling a page load would otherwise fire one
// identical RPC per concurrent request.
const inFlight = new Map<string, Promise<SessionContext>>();

function cacheKey(userId: string, tenantId: string): string {
  return `${tenantId}::${userId}`;
}

function cacheSet(key: string, value: SessionContext): void {
  // FIFO eviction — a safety net against key explosion, not a fairness
  // mechanism; entries expire on their own TTL.
  if (contextCache.size >= CACHE_MAX_ENTRIES) {
    const oldest = contextCache.keys().next().value;
    if (oldest !== undefined) contextCache.delete(oldest);
  }
  const now = Date.now();
  contextCache.set(key, { value, freshUntil: now + FRESH_TTL_MS, staleUntil: now + FRESH_TTL_MS + STALE_TTL_MS });
}

function asStringArray(value: unknown): string[] {
  return Array.isArray(value) ? value.filter((v): v is string => typeof v === 'string') : [];
}

function asStringArrayMap(value: unknown): Record<string, string[]> {
  const out: Record<string, string[]> = {};
  if (value && typeof value === 'object') {
    for (const [key, entries] of Object.entries(value)) {
      out[key] = asStringArray(entries);
    }
  }
  return out;
}

// Role keys the api-server scopes entity ids by. Mirrors the AUTH_* constants in
// api-server/services/security/security_context.go. Only used by the rollout
// fallback below — the steady-state path reads the server-built projection.
const ROLE_ACCOUNT_ADMIN = 'account_admin';
const ROLE_ACCOUNT_ADMIN_READONLY = 'account_admin_readonly';
const ROLE_K8S_NAMESPACE_ADMIN = 'k8s_namespace_admin';
const ROLE_K8S_NAMESPACE_ADMIN_READONLY = 'k8s_namespace_admin_readonly';
const SCOPED_PERMISSION_PREFIX = 'scoped:';

// ROLLOUT FALLBACK — delete once every deployment runs an api-server that emits
// `session`.
//
// During a rolling update a new app pod can reach an api-server pod that
// predates the projection and answers with `context` alone. Treating that as
// unusable would 503 every request for the length of the rollout, so derive the
// same shape from the raw context instead. This is the duplicated mapping the
// server-side projection exists to avoid, which is exactly why it is scoped to
// this fallback and not the normal path.
function deriveSessionFromContext(context: any): SessionContext | null {
  if (!context || typeof context !== 'object' || typeof context.TenantId !== 'string') {
    return null;
  }
  const roles = asStringArray(context.Roles);
  const scoped = context.ScopedEntityIds && typeof context.ScopedEntityIds === 'object' ? context.ScopedEntityIds : {};
  const idsFor = (role: string) => (roles.includes(role) ? asStringArray(scoped[role]) : []);

  const permissions = Object.entries(context.CustomPermissions ?? {})
    .filter(([, held]) => held === true)
    .map(([key]) => key);
  const scopedKeys = new Set<string>();
  const boundGrants: Record<string, string[]> = {};
  for (const [accountId, perAccount] of Object.entries(context.ScopedCustomPermissions ?? {})) {
    const held = Object.entries((perAccount as Record<string, unknown>) ?? {})
      .filter(([, isHeld]) => isHeld === true)
      .map(([key]) => key)
      .sort();
    held.forEach((key) => scopedKeys.add(key));
    if (held.length > 0) boundGrants[accountId] = held;
  }
  const integrationBoundGrants: Record<string, string[]> = {};
  for (const [integrationId, perIntegration] of Object.entries(context.ScopedIntegrationPermissions ?? {})) {
    const held = Object.entries((perIntegration as Record<string, unknown>) ?? {})
      .filter(([, isHeld]) => isHeld === true)
      .map(([key]) => key)
      .sort();
    held.forEach((key) => scopedKeys.add(key));
    if (held.length > 0) integrationBoundGrants[integrationId] = held;
  }
  for (const key of scopedKeys) {
    permissions.push(SCOPED_PERMISSION_PREFIX + key);
  }

  return {
    roles,
    accountIds: idsFor(ROLE_ACCOUNT_ADMIN),
    readOnlyAccountIds: idsFor(ROLE_ACCOUNT_ADMIN_READONLY),
    namespacedAccountIds: idsFor(ROLE_K8S_NAMESPACE_ADMIN),
    namespacedReadOnlyAccountIds: idsFor(ROLE_K8S_NAMESPACE_ADMIN_READONLY),
    k8sNamespaces: asStringArrayMap(context.K8sNamespaces),
    permissions,
    // The CUSTOM_ROLES feature flag is not on the context, so "feature off" and
    // "feature on, no grants held" are indistinguishable here. Inferring from
    // the grant count errs toward off, which leaves every dynamic-RBAC UI gate
    // inert — the pre-feature behavior. The gates are advisory; the api-server
    // still authorizes each request.
    customRolesEnabled: permissions.length > 0,
    boundGrants,
    integrationBoundGrants,
  };
}

function parseSessionContext(payload: any): SessionContext | null {
  const session = payload?.session;
  if (!session || typeof session !== 'object') {
    return deriveSessionFromContext(payload?.context);
  }
  return {
    roles: asStringArray(session.roles),
    accountIds: asStringArray(session.account_ids),
    readOnlyAccountIds: asStringArray(session.readonly_account_ids),
    namespacedAccountIds: asStringArray(session.namespaced_account_ids),
    namespacedReadOnlyAccountIds: asStringArray(session.namespaced_readonly_account_ids),
    k8sNamespaces: asStringArrayMap(session.k8s_namespaces),
    permissions: asStringArray(session.permissions),
    customRolesEnabled: session.custom_roles_enabled === true,
    boundGrants: asStringArrayMap(session.bound_grants),
    integrationBoundGrants: asStringArrayMap(session.integration_bound_grants),
  };
}

async function fetchSessionContext(userId: string, tenantId: string): Promise<SessionContext> {
  const tracer = trace.getTracer('session-context');
  const span = tracer.startSpan('resolveSessionContext');
  try {
    const resp = await fetch(apiServerUrl + '/v1/authz/get_security_context', {
      method: 'post',
      headers: {
        'Content-Type': 'application/json',
        'X-ACTION-TOKEN': servicesServerToken,
      },
      body: JSON.stringify({ tenant_id: tenantId, user_id: userId }),
      signal: AbortSignal.timeout(FETCH_TIMEOUT_MS),
    });
    if (!resp.ok) {
      throw new SessionContextUnavailableError(`get_security_context returned ${resp.status}`);
    }
    const parsed = parseSessionContext(await resp.json());
    if (!parsed) {
      throw new SessionContextUnavailableError('get_security_context response carried no session projection');
    }
    span.setStatus({ code: SpanStatusCode.OK });
    return parsed;
  } catch (e: any) {
    span.recordException(e);
    span.setStatus({ code: SpanStatusCode.ERROR, message: e?.message });
    throw e;
  } finally {
    span.end();
  }
}

/**
 * Resolve a user's authorization payload for a tenant.
 *
 * Throws SessionContextUnavailableError when the api-server cannot be reached
 * and no value (fresh or stale) is cached. Callers MUST distinguish that from
 * "authenticated but unauthorized" — see the failure-mode note above.
 */
export async function resolveSessionContext(userId: string, tenantId: string): Promise<SessionContext> {
  if (!userId || !tenantId) {
    throw new SessionContextUnavailableError('session context requires both a user id and a tenant id');
  }

  const key = cacheKey(userId, tenantId);
  const entry = contextCache.get(key);
  const now = Date.now();
  if (entry && now < entry.freshUntil) {
    return entry.value;
  }

  const pending = inFlight.get(key);
  if (pending) {
    return pending;
  }

  const request = fetchSessionContext(userId, tenantId)
    .then((ctx) => {
      cacheSet(key, ctx);
      return ctx;
    })
    .catch((err) => {
      // stale-if-error. Deliberately does NOT extend staleUntil: the window is
      // measured from the last SUCCESSFUL resolve, so a permanently broken
      // api-server cannot keep a stale grant set alive indefinitely.
      const stale = contextCache.get(key);
      const now = Date.now();
      if (stale && now < stale.staleUntil) {
        console.warn('sessionContext: serving stale authorization payload; api-server unreachable', err?.message);
        // Hold off the next attempt briefly (never past staleUntil) so requests
        // in the meantime are served from the stale value without a fetch.
        stale.freshUntil = Math.min(now + RETRY_COOLDOWN_MS, stale.staleUntil);
        return stale.value;
      }
      if (stale) {
        contextCache.delete(key);
      }
      throw err instanceof SessionContextUnavailableError ? err : new SessionContextUnavailableError(String(err?.message ?? err));
    })
    .finally(() => {
      inFlight.delete(key);
    });

  inFlight.set(key, request);
  return request;
}

/** Test seam — drops every cached entry. */
export function __resetSessionContextCache(): void {
  contextCache.clear();
  inFlight.clear();
}
