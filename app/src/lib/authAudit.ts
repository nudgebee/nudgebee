import { AsyncLocalStorage } from 'async_hooks';
import { getUserByAccountIdAndAccountProvider, getUserByUsername, getUserSuperAdminRole } from '@lib/UserService';
import { pickDefaultTenant } from '@lib/defaultTenant';
import { findTenantByDomain } from '@lib/tenantLookup';
import { getLicenseDetails } from '@lib/license';
import { cloudflareClientAddress } from '@lib/cloudflareClient';

// Sign-in, tenant-switch and refused-access entries for the Audit Log (#43412).
//
// Every sign-in path lives in this Next.js app (NextAuth providers, the SAML ACS
// and session routes, the tenant-switch branch of the jwt callback), so the
// events are emitted here and posted to services-server's /v1/audit ingest,
// which stores each row under the user and tenant named in the payload.
//
// Emission is fire-and-forget: an audit failure is logged and never fails or
// slows a sign-in.

const servicesEndpoint = process.env.SERVICE_API_SERVER_URL ?? 'http://localhost:8000';
const servicesServerToken = process.env.ACTION_API_SERVER_TOKEN ?? '';
const AUDIT_POST_TIMEOUT_MS = 3000;

// Proxies between the user and this server. In the Helm chart that is the
// ingress controller plus the nginx sidecar in the app pod; docker compose has
// only the nginx container, so it sets 1.
const DEFAULT_TRUSTED_PROXY_HOPS = 2;

export type AuthAuditStatus = 'SUCCESS' | 'FAILURE';

export type RequestMeta = {
  ip?: string;
  forwardedFor?: string;
  userAgent?: string;
};

type HeaderValue = string | string[] | undefined;
type RequestLike = {
  headers?: Record<string, HeaderValue>;
  socket?: { remoteAddress?: string };
};

export type AuthAuditEvent = {
  status: AuthAuditStatus;
  userId?: string;
  email?: string;
  // Tenant the event belongs to. When absent, it is resolved from the user's
  // tenant memberships, then from the tenant whose allowed domains match the
  // email; an event that resolves to no tenant is not recorded.
  tenantId?: string;
  provider?: string;
  // Machine-readable cause of a FAILURE, e.g. "user_suspended".
  reason?: string;
  // Set by callers that already know the actor's super-admin state.
  isSuperAdmin?: boolean;
  // The email is a claim the identity provider did not verify. It is never
  // resolved to an existing user, or anyone could file attempts under someone
  // else's name; the row is attributed by domain only.
  emailUnverified?: boolean;
  req?: RequestLike;
};

export type LoginAuditEvent = AuthAuditEvent & {
  tenantName?: string;
};

export type TenantSwitchAuditEvent = AuthAuditEvent & {
  fromTenant?: { id?: string; name?: string };
  toTenant?: { id?: string; name?: string };
};

const requestMetaStore = new AsyncLocalStorage<RequestMeta>();

function trustedProxyHops(): number {
  const parsed = parseInt(process.env.AUTH_AUDIT_TRUSTED_PROXY_HOPS ?? '', 10);
  return Number.isInteger(parsed) && parsed >= 0 ? parsed : DEFAULT_TRUSTED_PROXY_HOPS;
}

function firstHeader(value: HeaderValue): string | undefined {
  if (Array.isArray(value)) {
    return value.join(',');
  }
  return value;
}

function normalizeIp(ip: string | undefined): string | undefined {
  if (!ip) {
    return undefined;
  }
  const trimmed = ip.trim();
  // Node reports IPv4 peers on a dual-stack socket as ::ffff:a.b.c.d.
  return trimmed.startsWith('::ffff:') ? trimmed.slice('::ffff:'.length) : trimmed || undefined;
}

/**
 * Picks the client address out of the proxy chain. Each proxy appends the
 * address it received the request from, so the chain read right to left is
 * [peer that connected to us, X-Forwarded-For entries...]. Skipping the
 * `trustedHops` addresses our own proxies added leaves the address the
 * outermost trusted proxy saw. Anything further left came from the client and
 * may be forged. When the chain is shorter than expected (local dev, no proxy),
 * the leftmost address is used.
 */
export function resolveClientIp(forwardedFor: string | undefined, remoteAddress: string | undefined, trustedHops: number): string | undefined {
  const chain = (forwardedFor ?? '')
    .split(',')
    .map((part) => normalizeIp(part))
    .filter((part): part is string => !!part);
  const peer = normalizeIp(remoteAddress);
  if (peer) {
    chain.push(peer);
  }
  if (chain.length === 0) {
    return undefined;
  }
  const index = Math.max(chain.length - 1 - trustedHops, 0);
  return chain[index];
}

export function requestMetaFrom(req: RequestLike | undefined): RequestMeta {
  if (!req) {
    return {};
  }
  const headers = req.headers ?? {};
  const forwardedFor = firstHeader(headers['x-forwarded-for']);
  return {
    // Behind Cloudflare the hop count lands on Cloudflare's edge, not the user
    // (#44724), so take the client Cloudflare reports when it is in the path.
    ip: cloudflareClientAddress(req) ?? resolveClientIp(forwardedFor, req.socket?.remoteAddress, trustedProxyHops()),
    forwardedFor: forwardedFor || undefined,
    userAgent: firstHeader(headers['user-agent']) || undefined,
  };
}

/**
 * Makes the request's client address available to audit events raised while
 * `fn` runs. NextAuth's callbacks do not receive the request, so the NextAuth
 * route wraps its handler in this.
 */
export function runWithAuthRequest<T>(req: RequestLike, fn: () => T): T {
  return requestMetaStore.run(requestMetaFrom(req), fn);
}

function currentRequestMeta(req: RequestLike | undefined): RequestMeta {
  return req ? requestMetaFrom(req) : requestMetaStore.getStore() ?? {};
}

type ResolvedActor = { userId?: string; tenantId?: string };

async function resolveActor(event: AuthAuditEvent): Promise<ResolvedActor> {
  let userId = event.userId;
  let tenantId = event.tenantId;
  if (tenantId && userId) {
    return { userId, tenantId };
  }
  const email = event.email?.trim().toLowerCase();
  if (!email) {
    return { userId, tenantId: tenantId ?? (await licensedTenantId()) };
  }
  let user = event.emailUnverified ? undefined : (await getUserByUsername({ username: email }))?.data?.users?.[0];
  if (!user && !event.emailUnverified && event.provider) {
    // Not an email: an LDAP uid, stored as the user's account id for that provider.
    const linked = await getUserByAccountIdAndAccountProvider({ accountId: event.email!.trim(), accountProvider: event.provider });
    user = linked?.data?.user_auths?.[0]?.user;
  }
  if (user) {
    userId = userId ?? user.id;
    tenantId = tenantId ?? pickDefaultTenant(user)?.id;
  }
  if (!tenantId) {
    const domain = email.split('@')[1] ?? '';
    tenantId = (await findTenantByDomain(domain)).tenantId || undefined;
  }
  return { userId, tenantId: tenantId ?? (await licensedTenantId()) };
}

// The tenant a self-hosted deployment is licensed to. LDAP and Teleport only
// exist on those deployments, and their refusals often carry no email (an LDAP
// uid, or no username at all for Teleport), so this keeps them recordable.
async function licensedTenantId(): Promise<string | undefined> {
  const license = await getLicenseDetails();
  return license.tenantId || undefined;
}

async function isSuperAdminActor(event: AuthAuditEvent, userId: string | undefined): Promise<boolean> {
  if (event.isSuperAdmin !== undefined) {
    return event.isSuperAdmin;
  }
  if (!userId) {
    return false;
  }
  return !!(await getUserSuperAdminRole(userId));
}

async function postAudit(audit: Record<string, unknown>): Promise<void> {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), AUDIT_POST_TIMEOUT_MS);
  try {
    const resp = await fetch(servicesEndpoint + '/v1/audit', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-ACTION-TOKEN': servicesServerToken },
      body: JSON.stringify({ audits: [audit] }),
      signal: controller.signal,
    });
    if (!resp.ok) {
      console.error('[auth-audit] services-server refused audit', { status: resp.status, eventType: audit.event_type });
    }
  } finally {
    clearTimeout(timer);
  }
}

type AuditKind = {
  category: 'USERS';
  type: 'USER_AUTH_LOGIN' | 'TENANT_SWITCH';
  state: Record<string, unknown>;
};

// A refusal is recorded at most once per window for the same event, reason,
// account and address, per app process: a scripted loop of failed attempts
// must not flood a tenant's log or the lookups behind each row.
const FAILURE_DEDUPE_WINDOW_MS = 60 * 1000;
const FAILURE_DEDUPE_MAX_KEYS = 10000;
const recentFailures = new Map<string, number>();

function isRepeatedFailure(key: string, now: number): boolean {
  const last = recentFailures.get(key);
  if (last !== undefined && now - last < FAILURE_DEDUPE_WINDOW_MS) {
    return true;
  }
  // Re-inserting keeps the map ordered by time, so expired keys are always at
  // the front: drop those, then the oldest while over capacity. Each key is
  // dropped at most once, so a flood of attempts never scans the whole map.
  recentFailures.delete(key);
  for (const [k, at] of recentFailures) {
    if (now - at < FAILURE_DEDUPE_WINDOW_MS && recentFailures.size < FAILURE_DEDUPE_MAX_KEYS) break;
    recentFailures.delete(k);
  }
  recentFailures.set(key, now);
  return false;
}

async function sendAuthAudit(event: AuthAuditEvent, kind: AuditKind): Promise<void> {
  // Captured before the first await: the request's async context is still the
  // caller's here, and the payload must not depend on lookups finishing first.
  const meta = currentRequestMeta(event.req);
  if (event.status === 'FAILURE') {
    const key = [kind.type, event.reason, event.email?.toLowerCase() ?? event.userId, meta.ip].join('|');
    if (isRepeatedFailure(key, Date.now())) {
      return;
    }
  }
  const { userId, tenantId } = await resolveActor(event);
  if (!tenantId) {
    // A row without a tenant cannot appear in any tenant's Audit Log.
    console.warn('[auth-audit] no tenant for event; not recorded', {
      eventType: kind.type,
      status: event.status,
      reason: event.reason,
      email: event.email,
      ip: meta.ip,
    });
    return;
  }
  // Super admins leave no access trace: the same rule as the NextAuth signIn
  // event and audit.CreateAudit.
  if (await isSuperAdminActor(event, userId)) {
    return;
  }

  const attr: Record<string, unknown> = {};
  if (event.provider) attr.provider = event.provider;
  if (event.reason) attr.reason = event.reason;
  if (meta.ip) attr.ip = meta.ip;
  if (meta.forwardedFor) attr.forwarded_for = meta.forwardedFor;
  if (meta.userAgent) attr.user_agent = meta.userAgent;

  await postAudit({
    ...(userId ? { user_id: userId } : {}),
    tenant_id: tenantId,
    event_time: new Date().toISOString(),
    event_category: kind.category,
    event_type: kind.type,
    event_state: kind.state,
    event_actor: 'UI_SERVICE',
    event_target: event.email || userId || 'unknown',
    event_action: 'READ',
    event_status: event.status,
    event_attr: attr,
  });
}

function fireAndForget(work: Promise<void>, eventType: string): void {
  work.catch((err) => {
    console.error('[auth-audit] failed to record event', { eventType, error: err?.message ?? String(err) });
  });
}

export function buildLoginAudit(event: LoginAuditEvent): AuditKind {
  return {
    category: 'USERS',
    type: 'USER_AUTH_LOGIN',
    state: {
      ...(event.email ? { username: event.email } : {}),
      ...(event.tenantId ? { tenant_id: event.tenantId } : {}),
      ...(event.tenantName ? { tenant_name: event.tenantName } : {}),
    },
  };
}

export function buildTenantSwitchAudit(event: TenantSwitchAuditEvent): AuditKind {
  // USERS, not TENANTS: the Audit Log shows TENANTS as "Accounts" (#32868), and
  // filing both access events together lets one filter show all of them.
  return {
    category: 'USERS',
    type: 'TENANT_SWITCH',
    state: {
      ...(event.email ? { username: event.email } : {}),
      from_tenant_id: event.fromTenant?.id ?? null,
      from_tenant_name: event.fromTenant?.name ?? null,
      to_tenant_id: event.toTenant?.id ?? null,
      to_tenant_name: event.toTenant?.name ?? null,
    },
  };
}

/** Records a sign-in (SUCCESS) or a refused sign-in (FAILURE). Never throws. */
export function recordLoginAudit(event: LoginAuditEvent): void {
  fireAndForget(sendAuthAudit(event, buildLoginAudit(event)), 'USER_AUTH_LOGIN');
}

/**
 * Records a tenant switch. A completed switch is filed under the tenant entered,
 * where membership has been verified. A refused one is filed under the tenant
 * the user is in: the target id comes from the browser, so filing there would
 * let any user write rows into any tenant's log.
 */
export function recordTenantSwitchAudit(event: TenantSwitchAuditEvent): void {
  const tenantId = event.tenantId ?? (event.status === 'SUCCESS' ? event.toTenant?.id : event.fromTenant?.id);
  fireAndForget(sendAuthAudit({ ...event, tenantId }, buildTenantSwitchAudit(event)), 'TENANT_SWITCH');
}

// The errors the credential providers throw, mapped to stable reason codes.
// Anything else is recorded as "authorization_error".
const AUTHORIZE_ERROR_REASONS: Record<string, string> = {
  'Invalid Passsword': 'invalid_credentials',
  'Invalid Password': 'invalid_credentials',
  'Invalid Credentials': 'invalid_credentials',
  'Invalid Username': 'invalid_credentials',
  'Invalid Email format': 'invalid_credentials',
  NO_TENANT_ACCESS: 'no_tenant_access',
};

export function authorizeFailureReason(err: unknown): string {
  const message = err instanceof Error ? err.message : String(err ?? '');
  return AUTHORIZE_ERROR_REASONS[message] ?? 'authorization_error';
}

/**
 * Wraps a credentials provider's authorize() so a refused attempt is recorded
 * before NextAuth turns it into a sign-in error. The original error, or the
 * null result, is passed through unchanged.
 */
export function withLoginFailureAudit<C extends Record<string, unknown> | undefined, R>(
  provider: string,
  authorize: (credentials: C, req: any) => Promise<R>
): (credentials: C, req: any) => Promise<R> {
  return async (credentials, req) => {
    const username = typeof credentials?.username === 'string' ? credentials.username : undefined;
    try {
      const result = await authorize(credentials, req);
      if (!result) {
        recordLoginAudit({ status: 'FAILURE', email: username, provider, reason: 'authorization_error' });
      }
      return result;
    } catch (err) {
      recordLoginAudit({ status: 'FAILURE', email: username, provider, reason: authorizeFailureReason(err) });
      throw err;
    }
  };
}

// Exposed for tests: resolves once the event is posted or dropped.
export const __test = { sendAuthAudit, resetFailureDedupe: () => recentFailures.clear() };
