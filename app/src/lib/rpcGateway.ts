import { type JWT } from 'next-auth/jwt';
import type { NextApiRequest } from 'next';
import {
  parse,
  type DocumentNode,
  type FieldNode,
  type OperationDefinitionNode,
  type SelectionSetNode,
  type TypeNode,
  type ValueNode,
} from 'graphql';
import { authenticateApiToken, isApiToken } from '@lib/apiToken';
import { readSessionToken } from '@lib/sessionCookie';
import { restrictSuperAdmin } from '@lib/superAdminAccess';
import { isSessionRevoked } from '@lib/sessionRevocation';
import { loadActionInputSchema, loadRpcRoutes, type RpcRoute, type SchemaFieldInfo } from '@lib/rpcRoutes';
import { elevateRoles } from '@lib/authHooks';
import { pickDefaultRole } from '@lib/rolePriority';
import { resolveSessionContext } from '@lib/sessionContext';
import { stripSuperAdminRoles } from '@lib/superAdminRoles';
import { isTokenScopeBlockedAction } from '@lib/permissionCatalog';
import { actionHasIntegrationListGrant, actionHasProviderGrant } from '@lib/integrationProviderGrants';
import { TAB_TENANT_HEADER } from '@lib/tabTenant';

// Shared primitives for the RPC-bypass path. Used by both /api/rpc
// (JSON-RPC envelope) and /api/graphql (GraphQL envelope when the bypass is
// enabled). The endpoints handle protocol shape; everything else — auth,
// route lookup, env-var URL resolution, RpcActionRequest construction,
// upstream fetch, error classification — lives here.

const routes = loadRpcRoutes();
const inputSchema = loadActionInputSchema();

// LRU cache for graphql parse() results. The frontend sends ~260 distinct
// static query shapes repeatedly; caching avoids re-tokenizing + re-parsing
// the same string on every request. Sized to 512 to cover all queries with
// headroom. Eviction is LRU via Map insertion-order (delete + re-insert on hit).
const PARSE_CACHE_MAX = 512;
const parseCache = new Map<string, DocumentNode>();

function cachedParse(query: string): DocumentNode {
  const hit = parseCache.get(query);
  if (hit) {
    parseCache.delete(query);
    parseCache.set(query, hit);
    return hit;
  }
  const doc = parse(query, { noLocation: true });
  if (parseCache.size >= PARSE_CACHE_MAX) {
    parseCache.delete(parseCache.keys().next().value!);
  }
  parseCache.set(query, doc);
  return doc;
}

// Apply RPC/GraphQL list-input coercion recursively. When a field is
// declared as a list but the caller passed a single value, wrap it in a
// single-element list — and recurse into nested objects/lists so operators
// like `_in: "x"` (schema: `_in: [String!]`) survive the bypass. Without
// this, the upstream Go decoder fails with a confusing "cannot unmarshal
// string into []string" while the RPC path coerces silently.
function coerceValue(value: unknown, info: SchemaFieldInfo | undefined): unknown {
  if (value === null || value === undefined) return value;
  if (!info) return value; // unknown field — pass through, upstream decides

  // Step 1: if the schema says list but the caller passed a scalar/object,
  // wrap it. We only wrap when the value can be a list element — primitives,
  // objects, arrays of objects. RPC does the same.
  let v = value;
  if (info.isList && !Array.isArray(v)) v = [v];

  // Step 2: recurse. Inside an array each element is the non-list type;
  // inside an object each key uses the named input type's field map.
  if (Array.isArray(v)) {
    const elementInfo: SchemaFieldInfo = { ...info, isList: false };
    return v.map((el) => coerceValue(el, elementInfo));
  }
  if (typeof v === 'object') {
    const fields = inputSchema.inputTypes.get(info.typeName);
    if (!fields) return v; // scalar named type (String, jsonb, etc.) — done
    const obj = v as Record<string, unknown>;
    const out: Record<string, unknown> = {};
    for (const [k, val] of Object.entries(obj)) {
      out[k] = coerceValue(val, fields.get(k));
    }
    return out;
  }
  return v;
}

function coerceActionInput(actionName: string, input: Record<string, unknown>): Record<string, unknown> {
  const argSchema = inputSchema.actions.get(actionName);
  if (!argSchema) return input;
  const out: Record<string, unknown> = {};
  for (const [k, v] of Object.entries(input)) {
    out[k] = coerceValue(v, argSchema.get(k));
  }
  return out;
}

export type AuthContext = {
  // The token forwarded as `Authorization: Bearer ...` to upstreams that
  // declared `forward_client_headers: true`. Empty for browser-cookie flow
  // (no Bearer token to forward); non-empty for nbctl/bearer flow.
  token: string;
  // The decoded session JWT (NextAuth cookie OR synthesized from a bearer
  // token), used to populate session_variables sent to upstream action
  // handlers.
  jwt: JWT;
};

// Thrown when the caller is authenticated but their grant set could not be
// loaded from the api-server. MUST NOT be answered with 401: that signs the
// user out, turning a transient api-server blip into a mass re-login. Its
// `name` is AuthUnavailableError's (@lib/apiToken), which every gateway route
// already answers with 503; the class exists only so identity-only callers
// (@lib/sessionToken) can tell "grants unavailable" from "credential could not
// be checked".
export class AuthorizationUnavailableError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'AuthUnavailableError';
  }
}

// Load the grant set for a cookie-flow caller and graft it onto the decoded
// JWT, which no longer carries it (#34723). API-key callers skip this: their
// session is minted by createBearerSession from the same resolveSessionContext
// (#44141), and is cached for the key with it.
async function attachSessionAuthorization(jwt: JWT): Promise<void> {
  const userId = (jwt.id as string | undefined) || (jwt.sub as string | undefined);
  const tenantId = (jwt.tenant as { id?: string } | undefined)?.id;
  if (!userId || !tenantId) {
    // No tenant on the token means there is no grant set to load; the role gate
    // downstream rejects this as `no_tenant_role`.
    jwt.roles = [];
    jwt.permissions = [];
    return;
  }
  try {
    const ctx = await resolveSessionContext(userId, tenantId);
    // Super admins reach tenants they hold no user_roles row in; their
    // elevation is a token flag the api-server cannot see. Mirrors the session
    // callback in [...nextauth].ts. With SUPER_ADMIN_ENABLED off such a token
    // never gets here: readSessionToken refuses it (restrictSuperAdmin).
    const elevated = !!(jwt.isSuperAdmin || jwt.isSuperAdminReadonly);
    jwt.roles = ctx.roles.length === 0 && elevated ? ['tenant_admin_readonly'] : ctx.roles;
    jwt.permissions = ctx.permissions;
  } catch (err: any) {
    throw new AuthorizationUnavailableError(err?.message ?? 'unable to resolve authorization payload');
  }
}

export async function authenticateRequest(req: NextApiRequest): Promise<AuthContext | null> {
  let token: string | null = null;
  // Set on the PAT flow only: a PAT resolves straight to a session, so the
  // JWT comes back from the lookup rather than from the cookie.
  let apiTokenJwt: JWT | null = null;
  if (req.headers.authorization) {
    const splits = req.headers.authorization.split(' ');
    if (splits.length > 1) {
      const bearer = splits[1];
      // A raw `sk-nb-…` token is the only bearer this gateway accepts. Anything
      // else falls through to the cookie path — including the encrypted session
      // JWTs the removed /api/auth/token exchange used to mint.
      if (isApiToken(bearer)) {
        const apiTokenAuth = await authenticateApiToken(bearer);
        if (!apiTokenAuth) return null; // unknown / expired / suspended — reject
        // Forward the minted session JWT upstream, never the PAT itself:
        // actions with forward_client_headers decode this bearer.
        token = apiTokenAuth.token;
        apiTokenJwt = apiTokenAuth.jwt;
      }
    }
  }
  let jwt = await readSessionToken(req);
  const fromCookie = !!jwt && !token;
  // A presented PAT is authoritative even when the caller also carries a
  // NextAuth cookie: running as the cookie's user while forwarding the PAT's
  // session upstream would split identity across the two hops.
  if (apiTokenJwt) {
    // The cookie path is restricted in readSessionToken; an API key's session is
    // built from its tenant's role rows, so restrict it here too.
    jwt = restrictSuperAdmin(apiTokenJwt);
  }
  // Browser flow: jwt comes from the NextAuth cookie and is sufficient on
  // its own — no Bearer token is forwarded. `token` stays empty; downstream
  // forwardAction already gates Authorization-header emission on a
  // non-empty clientAuthorization, so missing token is a no-op there.
  if (!jwt) return null;
  // Cookie flow: getToken just unwraps the NextAuth cookie — it does NOT
  // consult any denylist. Without this check a captured cookie would keep
  // working post-logout. We key on the NextAuth wrapper's iat (session
  // creation / rotation time) since that's the credential the cookie
  // carries; a user-wide revocation (revoked_at > NextAuth iat) catches
  // every session this user holds.
  if (fromCookie) {
    const userId = (jwt.id as string | undefined) || (jwt.sub as string | undefined);
    const wrapperIat = typeof jwt.iat === 'number' ? (jwt.iat as number) : undefined;
    if (userId && wrapperIat !== undefined) {
      if (await isSessionRevoked(userId, null, wrapperIat)) return null;
    }
    await attachSessionAuthorization(jwt);
  }
  return { token: token ?? '', jwt };
}

// The session's tenant when the browser tab that sent `req` pinned a different
// one — i.e. the tab is still on a tenant that another tab switched away from,
// and anything it sends would pair this tenant with the old tenant's accounts
// (see @lib/tabTenant). null when they agree, or when the caller sent
// no pin: API tokens, nbctl and the server-side bypass never do.
export function staleTabTenant(req: NextApiRequest, jwt: JWT): { id: string; name: string } | null {
  const raw = req.headers[TAB_TENANT_HEADER];
  const tabTenantId = Array.isArray(raw) ? raw[0] : raw;
  if (!tabTenantId) return null;
  const tenant = (jwt.tenant as { id?: string; name?: string } | undefined) || {};
  if (tabTenantId === tenant.id) return null;
  return { id: tenant.id || '', name: tenant.name || '' };
}

// SessionVariables is the body block sent to upstream action handlers.
// Snake_case matches typical JSON-API conventions and Go's default json
// tag style. The account-ids family (previously RPC RLS inputs) has no
// consumers post-RPC; only the 4 fields below are needed.
export type SessionVariables = {
  role: string;
  allowed_roles: string[];
  // Dynamic-RBAC custom-role grants the holder carries, as `<module>:<Class>`
  // keys (see permissionCatalog.ts). Used by the gateway's action-level gate;
  // upstream Go handlers re-resolve grants from the DB (NewSecurityContext) and
  // do NOT trust this list for their own re-validation.
  permissions: string[];
  // Present only for a scoped API key: the `<module>:<Class>` keys it was limited
  // to at creation (user_auths.scopes). Every call must also match one of them.
  token_scopes?: string[];
  user_id: string;
  tenant_id: string;
};

export function buildSessionVariables(jwt: JWT): SessionVariables {
  // A super-admin role among the tenant roles came from a tenant-scoped row and
  // grants nothing: super admin comes only from jwt.isSuperAdmin* below.
  // Stripped here, at request time, so sessions minted before the fix lose it too.
  const userRoles = stripSuperAdminRoles((jwt.roles as string[]) || []);
  const tenantId = ((jwt.tenant as { id?: string } | undefined)?.id as string) || '';
  const userId = ((jwt.id || jwt.sub) as string) || '';
  // Default role: pick the highest-priority role the user holds (shared with
  // internal.ts via @lib/rolePriority). Fallback chain: user's first listed
  // role, then 'tenant_admin_readonly' as a final safety net.
  const defaultRole = pickDefaultRole(userRoles, userRoles[0] || 'tenant_admin_readonly');
  // Copy before any mutation — elevateRoles' default impl returns the input
  // array unchanged, so the promote step below would otherwise .push onto the
  // JWT's own roles slice and leak super_admin into the cached session.
  const allowedRoles = [...elevateRoles(userRoles, jwt as unknown as Record<string, unknown>)];
  // Promote super-admin sessions into allowed-roles so the api-server's role
  // extraction (services/api/actions.go:sessionAllowedRoles) sees the token
  // and elevates the security context via AddRole. Distinct tokens for full
  // vs readonly so destructive action gates (tenant_delete etc.) can reject
  // readonly. Idempotent against elevateRoles.
  if (jwt.isSuperAdmin && !allowedRoles.includes('super_admin')) {
    allowedRoles.push('super_admin');
  }
  if (jwt.isSuperAdminReadonly && !allowedRoles.includes('super_admin_readonly')) {
    allowedRoles.push('super_admin_readonly');
  }
  const vars: SessionVariables = {
    role: defaultRole,
    allowed_roles: allowedRoles,
    permissions: (jwt.permissions as string[]) || [],
    user_id: userId,
    tenant_id: tenantId,
  };
  if (Array.isArray(jwt.tokenScopes)) vars.token_scopes = jwt.tokenScopes as string[];
  return vars;
}

// Substitutes `{{ENV_VAR}}` placeholders in an action's handler URL, reporting any
// placeholder whose env var is unset or empty. Reporting them matters: substituting
// '' collapses the URL to a host-less path (`/rpc/config/rate_limits/list`), which
// is still truthy, so it sails past the `handler_unresolved` guard and dies inside
// fetch as "Failed to parse URL" — surfacing a missing-env-var config gap as
// `upstream_unreachable`, which sends you debugging a network that is fine.
function resolveHandler(handler: string): { url: string; missing: string[] } {
  const missing: string[] = [];
  const url = handler.replace(/\{\{(\w+)\}\}/g, (_, name) => {
    const value = process.env[name];
    if (!value) {
      missing.push(name);
      return '';
    }
    return value;
  });
  return { url, missing };
}

// Account-scoped grants (V798 scope-on-grant) are baked into the session as
// `scoped:<module>:<Class>` keys — see api-server ScopedPermissionPrefix /
// GetScopedPermissionKeys. Keep this value in lockstep with that Go constant.
const SCOPED_PERMISSION_PREFIX = 'scoped:';

// actionHasCustomGrant decides whether the caller's dynamic-RBAC custom grants
// authorize `route`. Pure + exported so the gateway's authorization decision is
// unit-testable in isolation (forwardAction itself does upstream I/O).
//
// Two grant flavors, both with the Write⇒Read relaxation (a `<module>:Write`
// grant satisfies a read-classified `<module>:Read` action; Write/Execute stay
// exact):
//   - Tenant-global grants (`<module>:<Class>`) authorize the action on ANY route.
//   - Account-scoped grants (`scoped:<module>:<Class>`) authorize ONLY when the
//     action routes to the query engine (`/rpc/query`), which restricts the read
//     to the granted accounts (ScopedAccountIdsForModule), or when actions.yaml
//     flags it `account_enforced: true`: its handler has been VERIFIED to check
//     every account it reads or writes against the caller's grant
//     (CanAccessAccount / CanReadAccountData / HasScopedPermission, runbook
//     ResolveReadableAccounts), or `account_agnostic: true`: its handler reads
//     and writes no account's data, so a grant bound to any account of the
//     module reaches it. Every other custom-handler action fails closed,
//     because the gateway cannot know which account it will operate on; the
//     caller falls through to the built-in role check and is denied.
//
// The flag is the opt-in ledger for account-scoped enforcement: set it ONLY in
// the change that verifies the handler, and give the action a case in the
// backend's bound-grant table (TestAccountEnforcedActionsHaveABoundGrantCase pins
// both). Removing a check without removing the flag silently widens a bound role
// to tenant-wide.
type GrantRoute = Pick<RpcRoute, 'permission' | 'handler'> & Partial<Pick<RpcRoute, 'accountEnforced' | 'accountAgnostic'>>;

export function actionHasCustomGrant(route: GrantRoute, permissions: string[]): boolean {
  const perm = route.permission;
  if (!perm) return false;
  const writeVariant = perm.endsWith(':Read') ? perm.replace(/:Read$/, ':Write') : null;
  // Tenant-global: exact key or (for a Read action) its Write variant.
  if (permissions.includes(perm) || (writeVariant !== null && permissions.includes(writeVariant))) {
    return true;
  }
  if (!route.handler.endsWith('/rpc/query') && !route.accountEnforced && !route.accountAgnostic) return false;
  return (
    permissions.includes(SCOPED_PERMISSION_PREFIX + perm) || (writeVariant !== null && permissions.includes(SCOPED_PERMISSION_PREFIX + writeVariant))
  );
}

// actionAllowedByTokenScopes is the scoped-API-key gate. It narrows, never widens:
// forwardAction applies it IN ADDITION to the role/grant gate, so a key reaches an
// action only when its owner may call it AND one of the key's scopes covers it.
// Same matcher as custom grants (Write⇒Read), so a scope means exactly what the
// same box means in the role editor. Unclassified actions fail closed, and
// credential/role management is refused outright (isTokenScopeBlockedAction).
export function actionAllowedByTokenScopes(actionName: string, route: GrantRoute, tokenScopes: string[]): boolean {
  if (isTokenScopeBlockedAction(actionName)) return false;
  return actionHasCustomGrant(route, tokenScopes);
}

export type ForwardOptions = {
  method: string;
  params: Record<string, unknown>;
  requestQuery?: string;
  sessionVariables: SessionVariables;
  tenantId: string;
  userId: string;
  // Forwarded as Authorization header when the action's forward_client_headers
  // is true (matches RPC's behavior).
  clientAuthorization?: string;
  traceparent: string;
  requestId: string;
  // Aborts the upstream fetch (and the body read) when the caller is gone.
  // The HTTP handlers wire it to the response's close event: a browser that
  // gave up on a slow panel otherwise leaves this process buffering an answer
  // nobody will read, and a burst of those is what OOM-kills the pod.
  signal?: AbortSignal;
};

// Shown when a session carries no roles at all (e.g. the user switched to a
// tenant where they have no assignment). Distinct from `forbidden`, which is
// for a user who has roles but none that permit the specific action.
export const NO_TENANT_ROLE_MESSAGE =
  "You don't have a role assigned in the current tenant. Switch to a tenant where you have access, or ask an administrator to assign you a role.";

export type ForwardError =
  | { kind: 'method_not_found'; method: string }
  | { kind: 'handler_unresolved'; method: string; handler: string; missingEnv: string[] }
  | { kind: 'no_tenant_role'; method: string }
  | { kind: 'forbidden'; method: string; role: string; allowedRoles: string[] }
  // A scoped API key called an action none of its scopes cover.
  | { kind: 'token_scope_denied'; method: string }
  | { kind: 'upstream_unreachable'; method: string; url: string; detail: string }
  // The caller disconnected (opts.signal aborted) before the upstream answered.
  // Nobody reads the response, so this is logged at info, not as an error.
  | { kind: 'client_disconnected'; method: string; url: string }
  | { kind: 'upstream_parse_failed'; method: string; url: string; detail: string }
  | { kind: 'upstream_error'; method: string; url: string; status: number; payload: unknown };

export type ForwardResult = { ok: true; payload: unknown } | { ok: false; error: ForwardError };

// A timeout signal (AbortSignal.timeout) firing means the upstream was too slow,
// not that the caller left, so it is reported as unreachable and logged as such.
function abortedError(opts: ForwardOptions, url: string): ForwardError {
  if ((opts.signal?.reason as { name?: string } | undefined)?.name === 'TimeoutError') {
    return { kind: 'upstream_unreachable', method: opts.method, url, detail: 'timed out' };
  }
  return { kind: 'client_disconnected', method: opts.method, url };
}

export async function forwardAction(opts: ForwardOptions): Promise<ForwardResult> {
  const route = routes[opts.method];
  if (!route) return { ok: false, error: { kind: 'method_not_found', method: opts.method } };

  // Action-level role gate. Allow the call if the user holds ANY role that
  // the action permits, not just the active/default role — RPC's gate
  // worked on the active role because it also exposed role-switching to
  // clients, which we don't replicate. A user with `[tenant_admin_readonly,
  // account_admin]` whose `defaultRole` is `tenant_admin_readonly` would
  // otherwise be falsely denied from `account_admin`-only actions even
  // though they genuinely have account_admin. super_admin sessions bypass.
  // Scoped API key: checked first and with no bypass (super-admin, tenant-agnostic),
  // because it narrows whatever the owner could otherwise do.
  const tokenScopes = opts.sessionVariables.token_scopes;
  if (tokenScopes && !actionAllowedByTokenScopes(opts.method, route, tokenScopes)) {
    return { ok: false, error: { kind: 'token_scope_denied', method: opts.method } };
  }

  const role = opts.sessionVariables.role || '';
  const allowedRoles = opts.sessionVariables.allowed_roles || [];
  const isSuperAdmin = allowedRoles.includes('super_admin');
  // Dynamic-RBAC: the action is granted if the caller holds a custom-role
  // permission matching the action's classified key. Fails closed — an action
  // we couldn't classify (route.permission undefined) is never grantable this
  // way, only via a built-in role in allowedRoles.
  const permissions = opts.sessionVariables.permissions || [];
  // A per-provider integration grant admits its write actions here; which
  // provider it covers is decided by the API server against the stored type.
  // A type-level or entry-level integration grant admits the read-only
  // catalog actions too, the same way — the handler's ScopedRowFilter decides
  // which rows that grant actually covers.
  const hasPermission =
    actionHasCustomGrant(route, permissions) ||
    actionHasProviderGrant(opts.method, permissions) ||
    actionHasIntegrationListGrant(opts.method, permissions);
  // Tenant-agnostic actions (actions.yaml `tenant_agnostic: true`) authorize on
  // the authenticated user's identity alone, not on a role within the active
  // tenant, so both gates below are skipped for them. This is what keeps
  // `users_list_tenants` reachable for a user stranded in a tenant where they
  // hold no role: that action is exactly the call the Switch-Tenant modal makes
  // to find a tenant the user CAN switch to — gating it behind a tenant role is
  // a chicken-and-egg lockout. The upstream handler still scopes results to the
  // caller's own username, so skipping the role gate doesn't widen tenant-scoped
  // data access. super_admin bypasses both gates too.
  if (!isSuperAdmin && !route.tenantAgnostic) {
    // No roles AND no grants at all → the user genuinely has no assignment in
    // the active tenant. Report that as its own error rather than a `forbidden`
    // that would falsely name `tenant_admin_readonly` (buildSessionVariables'
    // fallback role label, not a real role the user holds).
    //
    // Keyed on holding NO grants, not on lacking a grant for THIS action. A pure
    // custom-role user who calls a non-grantable action (privilege administration
    // like userroles_upsert_group, signup, session plumbing) holds no built-in
    // role and no matching grant, so the old condition told them to "switch to a
    // tenant where you have access" — advice that is both wrong and unactionable
    // for someone who has access and simply cannot perform this one operation.
    // They fall through to `forbidden` below, which says so.
    if (allowedRoles.length === 0 && permissions.length === 0) {
      return { ok: false, error: { kind: 'no_tenant_role', method: opts.method } };
    }
    const hasAllowedRole = allowedRoles.some((r) => route.allowedRoles.has(r));
    if (!hasAllowedRole && !hasPermission) {
      return {
        ok: false,
        error: {
          kind: 'forbidden',
          method: opts.method,
          // Blank for a grants-only caller: `role` is buildSessionVariables'
          // 'tenant_admin_readonly' fallback label, not a role they hold, and
          // naming it in the denial sends them chasing a role they never had.
          // forwardErrorMessage words the message around the action instead.
          role: allowedRoles.length > 0 ? role : '',
          allowedRoles: [...route.allowedRoles],
        },
      };
    }
  }

  const { url: upstreamUrl, missing: missingEnv } = resolveHandler(route.handler);
  if (!upstreamUrl || missingEnv.length > 0) {
    return { ok: false, error: { kind: 'handler_unresolved', method: opts.method, handler: route.handler, missingEnv } };
  }

  // Apply RPC's recursive list-input coercion before forwarding. Both the
  // GraphQL bypass and JSON-RPC callers benefit: the upstream Go decoders
  // expect lists where the schema declares them, and silently producing
  // wrong-shape input is the worst failure mode here.
  const coercedInput = coerceActionInput(opts.method, opts.params);

  const upstreamBody = {
    // `permission` is the action's classified "<module>:<Class>" key (empty when
    // unclassified / non-grantable). It names the grant that covers the action,
    // so a handler checks the caller's custom grants against the account it
    // operates on without hardcoding a module — see Go RequestContext.CanAccessAccount.
    // It is a classification, not a claim: the handler still looks the grant up
    // in the caller's own security context.
    action: { name: opts.method, permission: route.permission || '' },
    input: coercedInput,
    request_query: opts.requestQuery || '',
    session_variables: opts.sessionVariables,
  };

  const upstreamHeaders: Record<string, string> = {
    'Content-Type': 'application/json',
    traceparent: opts.traceparent,
    'X-Request-ID': opts.requestId,
    // Services read these directly (not via session_variables) — see
    // actions.go (buildContextFromPayload).
    'x-tenant-id': opts.tenantId,
    'x-user-id': opts.userId,
    // The caller's effective role, so a service (e.g. the AI Gateway) can grant a
    // tenant admin tenant-wide reads — viewing another user's captured request body.
    'x-user-role': opts.sessionVariables?.role || '',
    // Every role the caller holds in this tenant; "-" = none, so a proxy dropping an empty
    // header can't push the gateway onto the x-user-role label fallback.
    'x-user-roles': (opts.sessionVariables?.allowed_roles || []).join(',') || '-',
  };
  // Apply per-action headers declared in actions.yaml's `headers:` block.
  // The yaml is authoritative — every action must explicitly declare which
  // env var its destination expects (services-server: ACTION_API_SERVER_TOKEN,
  // llm-server: LLM_SERVER_TOKEN, cloud-collector-server:
  // CLOUD_COLLECTOR_SERVER_TOKEN). No silent fallback: a missing or
  // misspelled env in the yaml results in no header sent, and the
  // destination decides based on its own leniency (e.g. llm-server allows
  // an empty token but rejects a wrong one). rpcRoutes.ts warns at startup
  // for any action that lacks a headers block so misconfigurations surface
  // early instead of failing at request time.
  for (const h of route.headers) {
    const v = process.env[h.valueFromEnv];
    if (v) upstreamHeaders[h.name] = v;
  }
  if (route.forwardClientHeaders && opts.clientAuthorization) {
    upstreamHeaders['Authorization'] = opts.clientAuthorization;
  }

  let upstream: Response;
  try {
    upstream = await fetch(upstreamUrl, {
      method: 'POST',
      headers: upstreamHeaders,
      body: JSON.stringify(upstreamBody),
      signal: opts.signal,
    });
  } catch (err: unknown) {
    if (opts.signal?.aborted) return { ok: false, error: abortedError(opts, upstreamUrl) };
    const detail = err instanceof Error ? err.message : String(err);
    return { ok: false, error: { kind: 'upstream_unreachable', method: opts.method, url: upstreamUrl, detail } };
  }

  const upstreamCT = upstream.headers.get('content-type') || '';
  let rawBody: string;
  try {
    const body = await readUpstreamBodyCapped(upstream, maxUpstreamResponseBytes());
    if (body === null) {
      // Buffering, parsing and re-serialising a body this size is what OOM-killed the app pod (a 165 MB
      // ai_get_conversation_v3): fail this one request instead of every request the pod is serving.
      const detail = `upstream response exceeded ${maxUpstreamResponseBytes()} bytes`;
      console.error('%s', `[graphql-gateway] upstream_response_too_large method=${opts.method} url=${upstreamUrl} status=${upstream.status}`);
      return {
        ok: false,
        error: {
          kind: 'upstream_error',
          method: opts.method,
          url: upstreamUrl,
          status: 502,
          payload: { message: `${opts.method} failed: ${detail}` },
        },
      };
    }
    rawBody = body;
  } catch (err: unknown) {
    if (opts.signal?.aborted) return { ok: false, error: abortedError(opts, upstreamUrl) };
    const detail = err instanceof Error ? err.message : String(err);
    return { ok: false, error: { kind: 'upstream_unreachable', method: opts.method, url: upstreamUrl, detail } };
  }

  let payload: unknown;
  if (upstreamCT.includes('application/json')) {
    // An upstream that declares JSON and then sends nothing has failed mid-response;
    // it has not sent an unparseable one. gin writes the `application/json` header
    // before json.Marshal runs, so a marshal failure (a NaN/±Inf metric sample was
    // the case that surfaced this) ships 200 + application/json + an empty body.
    // Reporting that as a parse failure aimed the message at the client, when the
    // upstream is the thing that broke.
    if (rawBody.trim() === '') {
      const detail = `upstream returned ${upstream.status} with an empty body`;
      console.error('%s', `[graphql-gateway] upstream_empty_body method=${opts.method} url=${upstreamUrl} status=${upstream.status}`);
      return {
        ok: false,
        error: {
          kind: 'upstream_error',
          method: opts.method,
          url: upstreamUrl,
          status: upstream.status,
          payload: { message: `${opts.method} failed: ${detail}` },
        },
      };
    }
    try {
      payload = JSON.parse(rawBody);
    } catch (err: unknown) {
      const detail = err instanceof Error ? err.message : String(err);
      return { ok: false, error: { kind: 'upstream_parse_failed', method: opts.method, url: upstreamUrl, detail } };
    }
  } else {
    payload = rawBody;
  }

  if (!upstream.ok) {
    return {
      ok: false,
      error: {
        kind: 'upstream_error',
        method: opts.method,
        url: upstreamUrl,
        status: upstream.status,
        payload: sanitizeUpstreamErrorPayload(payload, opts.requestId),
      },
    };
  }
  return { ok: true, payload };
}

const DEFAULT_MAX_UPSTREAM_RESPONSE_BYTES = 50 * 1024 * 1024;

// Largest upstream body the gateway will buffer; RPC_MAX_UPSTREAM_RESPONSE_BYTES overrides the default.
export function maxUpstreamResponseBytes(): number {
  const v = Number(process.env.RPC_MAX_UPSTREAM_RESPONSE_BYTES);
  return Number.isFinite(v) && v > 0 ? v : DEFAULT_MAX_UPSTREAM_RESPONSE_BYTES;
}

// Reads the body as text, or returns null (and stops reading) once it passes maxBytes.
export async function readUpstreamBodyCapped(res: Response, maxBytes: number): Promise<string | null> {
  if (Number(res.headers.get('content-length')) > maxBytes) {
    await res.body?.cancel().catch(() => undefined);
    return null;
  }
  if (!res.body) return res.text();
  const reader = res.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    total += value.byteLength;
    if (total > maxBytes) {
      await reader.cancel().catch(() => undefined);
      return null;
    }
    chunks.push(value);
  }
  // Web APIs rather than Buffer: client bundles (auth.tsx, api1/ownership) import this module too.
  const bytes = new Uint8Array(total);
  let offset = 0;
  for (const c of chunks) {
    bytes.set(c, offset);
    offset += c.byteLength;
  }
  return new TextDecoder().decode(bytes);
}

// --- GraphQL bypass --------------------------------------------------------
// Lets /api/graphql skip RPC by parsing the incoming operation, mapping
// each top-level field to an action, and forwarding via forwardAction. Falls
// back to "not handled" for anything we don't yet support (subscriptions,
// fragments, unknown actions) so the caller can keep proxying to RPC.

export type ParsedField = {
  name: string; // action name (= GraphQL field name)
  alias: string; // response key (alias if present, else field name)
  input: Record<string, unknown>;
  // The GraphQL selection set on this top-level field. Used to prune the
  // upstream response so the bypass returns only the fields the query asked
  // for, matching RPC's selection-pruning behavior.
  selectionSet?: SelectionSetNode;
};

export type ParsedOperation = { ok: true; type: 'query' | 'mutation'; fields: ParsedField[] } | { ok: false; reason: string };

function resolveValue(value: ValueNode, variables: Record<string, unknown> | undefined): unknown {
  switch (value.kind) {
    case 'Variable':
      return variables?.[value.name.value];
    case 'IntValue':
      return parseInt(value.value, 10);
    case 'FloatValue':
      return parseFloat(value.value);
    case 'StringValue':
      return value.value;
    case 'BooleanValue':
      return value.value;
    case 'NullValue':
      return null;
    case 'EnumValue':
      return value.value;
    case 'ListValue':
      return value.values.map((v) => resolveValue(v, variables));
    case 'ObjectValue': {
      const obj: Record<string, unknown> = {};
      for (const f of value.fields) obj[f.name.value] = resolveValue(f.value, variables);
      return obj;
    }
    default:
      return null;
  }
}

function isNonNullType(t: TypeNode): boolean {
  return t.kind === 'NonNullType';
}

export function parseOperation(query: string, variables: Record<string, unknown> | undefined): ParsedOperation {
  let doc;
  try {
    doc = cachedParse(query);
  } catch (err: unknown) {
    const detail = err instanceof Error ? err.message : String(err);
    return { ok: false, reason: `parse_failed: ${detail}` };
  }
  const ops = doc.definitions.filter((d) => d.kind === 'OperationDefinition') as OperationDefinitionNode[];
  if (ops.length === 0) return { ok: false, reason: 'no_operation' };
  if (ops.length > 1) return { ok: false, reason: 'multi_operation' };
  const op = ops[0];
  if (op.operation === 'subscription') return { ok: false, reason: 'subscription_unsupported' };
  if (doc.definitions.some((d) => d.kind === 'FragmentDefinition')) {
    return { ok: false, reason: 'fragments_unsupported' };
  }

  // Apply default values from the operation's variableDefinitions, then check
  // that every required (non-null, no-default) variable is supplied. RPC
  // does both at validation time; without this the bypass would silently
  // forward `undefined` (which JSON-stringifies away) and let the upstream
  // see an empty field — at best a confusing 400, at worst a query scoped
  // to "no account" if the missing var was a tenant id.
  const effectiveVars: Record<string, unknown> = { ...variables };
  for (const vd of op.variableDefinitions || []) {
    const name = vd.variable.name.value;
    const provided = variables && Object.prototype.hasOwnProperty.call(variables, name) && variables[name] !== undefined;
    if (!provided) {
      if (vd.defaultValue) {
        effectiveVars[name] = resolveValue(vd.defaultValue, undefined);
      } else if (isNonNullType(vd.type)) {
        // Reject up front so the caller sees a clear "missing required
        // variable" diagnostic rather than a downstream decode error.
        return { ok: false, reason: `missing_required_variable:$${name}` };
      }
    }
  }

  const fields: ParsedField[] = [];
  for (const sel of op.selectionSet.selections) {
    if (sel.kind !== 'Field') return { ok: false, reason: `non_field_selection_${sel.kind}` };
    const field = sel as FieldNode;
    const name = field.name.value;
    const alias = field.alias?.value || name;
    const input: Record<string, unknown> = {};
    for (const arg of field.arguments || []) input[arg.name.value] = resolveValue(arg.value, effectiveVars);
    fields.push({ name, alias, input, selectionSet: field.selectionSet });
  }
  if (fields.length === 0) return { ok: false, reason: 'no_fields' };
  return { ok: true, type: op.operation, fields };
}

// Prune a JSON value to the shape requested by a GraphQL selection set —
// matches what RPC does to action responses today. Without this, bypass
// would leak any field the upstream returns even if the GraphQL query didn't
// ask for it (extra wire bytes, plus possible exposure of fields the schema
// hides from the frontend).
//
// Known limitation: __typename injection isn't implemented. The audit found
// no __typename usage in frontend queries, so this is fine in practice.
export function applySelection(sel: SelectionSetNode | undefined, value: unknown): unknown {
  if (!sel) return value; // scalar leaf — nothing to prune
  if (value === null || value === undefined) return value;
  if (Array.isArray(value)) return value.map((v) => applySelection(sel, v));
  if (typeof value !== 'object') return value;
  const obj = value as Record<string, unknown>;
  const out: Record<string, unknown> = {};
  for (const s of sel.selections) {
    if (s.kind !== 'Field') continue; // fragments are rejected upstream by parseOperation
    const fieldName = s.name.value;
    const key = s.alias?.value || fieldName;
    if (!(fieldName in obj)) continue;
    out[key] = applySelection(s.selectionSet, obj[fieldName]);
  }
  return out;
}

export type GraphQLBypassResult =
  | {
      handled: true;
      status: number;
      body: {
        data: Record<string, unknown> | null;
        errors?: Array<{ message: string; path?: string[]; extensions?: Record<string, unknown> }>;
      };
    }
  | { handled: false; reason: string };

export async function tryBypassGraphQL(opts: {
  query: string;
  variables: Record<string, unknown> | undefined;
  jwt: JWT;
  clientAuthorization?: string;
  traceparent: string;
  requestId: string;
  // See bypassGraphQLAsServer.tenantOverride. Only the server bypass
  // path threads this; the HTTP path leaves it undefined and relies on
  // the cookie JWT's tenant binding.
  tenantOverride?: string;
  // See ForwardOptions.signal.
  signal?: AbortSignal;
}): Promise<GraphQLBypassResult> {
  const parsed = parseOperation(opts.query, opts.variables);
  if (!parsed.ok) return { handled: false, reason: parsed.reason };

  // Bail before forwarding if any field's action isn't routable — we want
  // a clean handled:false rather than a partial response. The caller (e.g.
  // /api/graphql) turns this into a 502 with the unknown action name.
  for (const f of parsed.fields) {
    if (!routes[f.name]) return { handled: false, reason: `unknown_action:${f.name}` };
  }

  const sessionVariables = buildSessionVariables(opts.jwt);
  // Apply tenantOverride before deriving the effective tenantId. This must
  // happen on `sessionVariables.tenant_id` (not just the local var below)
  // so any downstream code that re-reads sessionVariables sees the override
  // too. Empty strings are ignored — the override is opt-in.
  if (opts.tenantOverride) {
    sessionVariables.tenant_id = opts.tenantOverride;
  }
  const tenantId = sessionVariables.tenant_id;
  const userId = sessionVariables.user_id;

  const results = await Promise.all(
    parsed.fields.map((f) =>
      forwardAction({
        method: f.name,
        // Coercion is now applied inside forwardAction so /api/rpc gets
        // the same treatment.
        params: f.input,
        // Pass the original GraphQL query so handlers that still parse
        // request_query for column selection keep working.
        requestQuery: opts.query,
        sessionVariables,
        tenantId,
        userId,
        clientAuthorization: opts.clientAuthorization,
        traceparent: opts.traceparent,
        requestId: opts.requestId,
        signal: opts.signal,
      })
    )
  );

  const traceId = traceIdFromTraceparent(opts.traceparent);
  const data: Record<string, unknown> = {};
  const errors: Array<{ message: string; path?: string[] }> = [];
  parsed.fields.forEach((f, i) => {
    const r = results[i];
    if (r.ok) {
      data[f.alias] = applySelection(f.selectionSet, r.payload);
    } else {
      data[f.alias] = null;
      const err: { message: string; path?: string[]; extensions?: Record<string, unknown> } = {
        message: forwardErrorMessage(r.error),
        path: [f.alias],
      };
      if (r.error.kind === 'forbidden') {
        err.extensions = { code: 'FORBIDDEN', role: r.error.role, allowedRoles: r.error.allowedRoles };
      } else if (r.error.kind === 'no_tenant_role') {
        err.extensions = { code: 'NO_TENANT_ROLE' };
      } else if (r.error.kind === 'token_scope_denied') {
        err.extensions = { code: 'TOKEN_SCOPE_DENIED' };
      } else if (r.error.kind === 'upstream_error') {
        err.extensions = { upstream: { status: r.error.status, body: r.error.payload } };
      }
      // The upstream stamps this trace_id on its log lines, so a generic message
      // ("database connection failed") can be matched to the logged cause.
      if (traceId) err.extensions = { ...err.extensions, trace_id: traceId };
      errors.push(err);
    }
  });

  return {
    handled: true,
    status: 200, // GraphQL convention: errors live in the body, not the status code
    body: { data, ...(errors.length ? { errors } : {}) },
  };
}

// Synthetic admin JWT for server-side callers (NextAuth callbacks,
// server-only API routes). The `admin` role + empty tenant/user ids
// route the upstream `buildContextFromRpcPayload` to the dedicated
// super-admin branch (`NewSecurityContextForSuperAdmin()`), which keeps
// `tenantId == ""` so the query engine skips its auto-injected
// `tenant_id = current_tenant` filter (service.go:59). isSuperAdmin=true
// on the JWT also adds super_admin to allowed-roles, which bypasses
// forwardAction's action-level role gate.
//
// Previously the ids were the nil UUID to satisfy a hypothetical
// uuid-parse path; in practice that path is never hit because the
// admin branch above short-circuits before any DB lookup, and the
// nil-UUID was the root cause of `tenants_list WHERE id = '00000000-…'`
// silently returning zero rows in cross-tenant lookups (e.g. switch
// tenant for super admin).
const SERVER_ADMIN_JWT = {
  isSuperAdmin: true,
  roles: ['admin'],
  tenant: { id: '' },
  id: '',
  sub: '',
  accountIds: [],
  readOnlyAccountIds: [],
  namespacedAccountIds: [],
  namespacedReadOnlyAccountIds: [],
} as unknown as JWT;

// Entry point for queryGraphQL() running on the server. Wraps
// tryBypassGraphQL with a synthetic admin session so callers that go
// through getGQLEndpoint() directly — NextAuth callbacks, server-only
// API routes — share the same code path as /api/graphql. Returns
// handled:false for anything the gateway can't translate (unknown
// actions, subscriptions, parse errors); the caller surfaces this as
// an error.
export function bypassGraphQLAsServer(opts: {
  query: string;
  variables: Record<string, unknown> | undefined;
  traceparent: string;
  requestId: string;
  // Server-only trusted override for the effective tenant. When set and
  // non-empty, the in-process upstream sees `tenant_id=<override>` instead
  // of the SERVER_ADMIN_JWT's empty tenant. This makes the actions.go
  // bridge build a `NewSecurityContextForTenantAdmin(tenantId)` context
  // (roles: account_admin + tenant_admin) instead of a roles-empty
  // super-admin one, so on-behalf-of-tenant writes (e.g. bootstrap
  // `tenant_attribute_upsert`) authorize correctly AND land with a real
  // tenant_id (the column is uuid NOT NULL + FK to tenant). Callers MUST
  // source this from a trusted server-only value (license.tenantId, etc.)
  // — never from a client-supplied header.
  tenantOverride?: string;
  // See ForwardOptions.signal. Server callers pass AbortSignal.timeout(...)
  // to bound a call that must not hold up the request it runs inside.
  signal?: AbortSignal;
}): Promise<GraphQLBypassResult> {
  return tryBypassGraphQL({
    query: opts.query,
    variables: opts.variables,
    jwt: SERVER_ADMIN_JWT,
    traceparent: opts.traceparent,
    requestId: opts.requestId,
    tenantOverride: opts.tenantOverride,
    signal: opts.signal,
  });
}

// Trace id field of a W3C traceparent (`00-<trace_id>-<span_id>-<flags>`); '' when malformed.
export function traceIdFromTraceparent(traceparent: string | undefined): string {
  const traceId = traceparent?.split('-')[1] ?? '';
  return /^[0-9a-f]{32}$/.test(traceId) ? traceId : '';
}

// Database-driver error signatures. A raw driver error (from any of the many
// Go handlers that return err.Error() on a DB failure) leaks schema, SQL and
// sometimes row data back to the browser. We redact a message to a generic one
// ONLY when it carries one of these signatures, so ordinary validation
// messages ("account_id is required") are left untouched.
const DB_ERROR_SIGNATURES: RegExp[] = [
  /\bpq:/i, // lib/pq, e.g. "pq: duplicate key value violates ..."
  /\bpgx\b/i, // pgx driver
  /\bSQLSTATE\b/i, // Postgres SQLSTATE codes
  /\bsql:\s/i, // Go database/sql, e.g. "sql: no rows in result set"
  /\bDB::Exception\b/, // ClickHouse
  /\bCode:\s*\d+\b[\s\S]*\bException\b/, // ClickHouse "Code: 47. DB::Exception"
  /\bduplicate key value violates\b/i,
  /\bviolates (foreign key|unique|not-null|check) constraint\b/i,
  /\b(relation|column|table) "[^"]+" does not exist\b/i,
  /\bsyntax error at or near\b/i,
];

function looksLikeDbError(message: string): boolean {
  return DB_ERROR_SIGNATURES.some((re) => re.test(message));
}

// sanitizeErrorMessage replaces a database-driver error with a generic message,
// keeping the request ref so support can find the real detail in the logs. A
// message with no driver signature is returned unchanged.
export function sanitizeErrorMessage(message: string, ref?: string): string {
  if (typeof message !== 'string' || !looksLikeDbError(message)) return message;
  return ref ? `A database error occurred on the server (ref: ${ref}).` : 'A database error occurred on the server.';
}

function sanitizeErrorEnvelopeItem(item: unknown, ref?: string): unknown {
  if (typeof item === 'string') return sanitizeErrorMessage(item, ref);
  if (!item || typeof item !== 'object') return item;
  const obj = item as Record<string, unknown>;
  const out: Record<string, unknown> = { ...obj };
  if (typeof out.message === 'string') out.message = sanitizeErrorMessage(out.message, ref);
  if (typeof out.error === 'string') out.error = sanitizeErrorMessage(out.error, ref);
  if (Array.isArray(out.errors)) {
    out.errors = out.errors.map((e) =>
      e && typeof e === 'object' && typeof (e as { message?: unknown }).message === 'string'
        ? { ...(e as object), message: sanitizeErrorMessage((e as { message: string }).message, ref) }
        : e
    );
  }
  return out;
}

// sanitizeUpstreamErrorPayload walks the error envelopes our Go services emit
// (`{message}`, `{error}`, `{errors:[{message}]}`, `[{message}]`, or a bare
// string) and redacts any database-driver detail. It is applied once, where
// forwardAction captures an upstream error body, so every consumer — the
// JSON-RPC `data.payload`, the GraphQL `extensions.upstream.body`, and the
// message extractUpstreamErrorDetail pulls out — sees the redacted form.
export function sanitizeUpstreamErrorPayload(payload: unknown, ref?: string): unknown {
  if (Array.isArray(payload)) return payload.map((item) => sanitizeErrorEnvelopeItem(item, ref));
  return sanitizeErrorEnvelopeItem(payload, ref);
}

function forwardErrorMessage(err: ForwardError): string {
  switch (err.kind) {
    case 'method_not_found':
      return `Method not found: ${err.method}`;
    case 'handler_unresolved':
      // The missing variable names go to the server log only — the client message
      // stays generic, as it does for the other upstream-side failures.
      console.error('%s', `[graphql-gateway] handler_unresolved method=${err.method} handler=${err.handler} missingEnv=${err.missingEnv.join(',')}`);
      return `Handler URL unresolved for ${err.method}`;
    case 'no_tenant_role':
      return NO_TENANT_ROLE_MESSAGE;
    case 'forbidden':
      return err.role ? `Role '${err.role}' is not permitted to invoke '${err.method}'` : `Your permissions do not allow '${err.method}'`;
    case 'token_scope_denied':
      return tokenScopeDeniedMessage(err.method);
    case 'upstream_unreachable':
      console.error('%s', `[graphql-gateway] upstream_unreachable method=${err.method} url=${err.url} detail=${err.detail}`);
      return `Upstream unreachable for ${err.method}`;
    case 'client_disconnected':
      console.log('%s', `[graphql-gateway] client_disconnected method=${err.method} url=${err.url}`);
      return `Client disconnected before ${err.method} answered`;
    case 'upstream_parse_failed':
      console.error('%s', `[graphql-gateway] upstream_parse_failed method=${err.method} url=${err.url} detail=${err.detail}`);
      return `Upstream response parse failed for ${err.method}`;
    case 'upstream_error':
      return extractUpstreamErrorDetail(err.payload) || genericMessageForStatus(err.status);
  }
}

export function tokenScopeDeniedMessage(method: string): string {
  return `This API key's scopes do not allow '${method}'. Create a key with the needed module scope in Settings → API Tokens.`;
}

function genericMessageForStatus(status: number): string {
  if (status === 429) return 'Rate limit exceeded. Please retry shortly.';
  if (status === 403) return 'You do not have permission to perform this action.';
  if (status === 401) return 'Authentication required. Please sign in again.';
  if (status >= 500) return 'Service is temporarily unavailable. Please retry.';
  return 'Request failed. Please retry.';
}

// Handles `{message}`, `{error}`, `{errors:[{message}]}`, and `[{message}]`
// (api-server's common.Error shape, plus the `{error}` shape some handlers
// use for structured success/error responses) envelopes our Go services
// emit; degenerate JSON (`{}` / `[]` / `null`) is treated as no-detail so
// the caller falls through to a per-status generic.
function extractUpstreamErrorDetail(payload: unknown): string {
  if (Array.isArray(payload) && payload.length > 0) {
    const first = (payload[0] as { message?: unknown } | undefined)?.message;
    if (typeof first === 'string' && first.length > 0) return first;
  }
  if (payload && typeof payload === 'object') {
    const obj = payload as { message?: unknown; error?: unknown; errors?: Array<{ message?: unknown } | undefined> };
    if (typeof obj.message === 'string' && obj.message.length > 0) return obj.message;
    if (typeof obj.error === 'string' && obj.error.length > 0) return obj.error;
    if (Array.isArray(obj.errors) && obj.errors.length > 0) {
      const first = obj.errors[0]?.message;
      if (typeof first === 'string' && first.length > 0) return first;
    }
  }
  if (typeof payload === 'string' && payload.length > 0) return payload.slice(0, 500);
  try {
    const serialized = JSON.stringify(payload);
    if (!serialized || serialized === '{}' || serialized === '[]' || serialized === 'null') return '';
    return serialized.slice(0, 500);
  } catch {
    return '';
  }
}
