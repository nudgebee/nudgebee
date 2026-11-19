// The session's authorization payload now comes from the api-server rather than
// the NextAuth cookie (#34723). That makes this shim the single choke point
// where an api-server hiccup could turn into either a tenant-wide 403 storm or a
// stale grant that outlives its revocation — so the caching and failure
// behaviour below is the load-bearing part, not an optimisation detail.

import { resolveSessionContext, SessionContextUnavailableError, __resetSessionContextCache } from '@lib/sessionContext';

const USER = 'user-1';
const TENANT = 'tenant-1';

function sessionPayload(overrides: Record<string, unknown> = {}) {
  return {
    context: { TenantId: TENANT, UserId: USER },
    session: {
      roles: ['account_admin'],
      account_ids: ['acct-write'],
      readonly_account_ids: ['acct-read'],
      namespaced_account_ids: [],
      namespaced_readonly_account_ids: [],
      k8s_namespaces: { 'acct-ns': ['kube-system'] },
      permissions: ['events:Read', 'scoped:slo:Write'],
      custom_roles_enabled: true,
      bound_grants: { 'acct-write': ['slo:Write'] },
      integration_bound_grants: { 'pg-1': ['integrations.postgresql:Write'] },
      ...overrides,
    },
  };
}

function okResponse(body: unknown) {
  return { ok: true, status: 200, json: async () => body };
}

let fetchMock: jest.Mock;

beforeEach(() => {
  __resetSessionContextCache();
  fetchMock = jest.fn();
  global.fetch = fetchMock as unknown as typeof fetch;
});

describe('resolveSessionContext', () => {
  it('maps the api-server session projection onto the session shape', async () => {
    fetchMock.mockResolvedValue(okResponse(sessionPayload()));

    const ctx = await resolveSessionContext(USER, TENANT);

    expect(ctx).toEqual({
      roles: ['account_admin'],
      accountIds: ['acct-write'],
      readOnlyAccountIds: ['acct-read'],
      namespacedAccountIds: [],
      namespacedReadOnlyAccountIds: [],
      k8sNamespaces: { 'acct-ns': ['kube-system'] },
      permissions: ['events:Read', 'scoped:slo:Write'],
      customRolesEnabled: true,
      boundGrants: { 'acct-write': ['slo:Write'] },
      integrationBoundGrants: { 'pg-1': ['integrations.postgresql:Write'] },
    });

    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toContain('/v1/authz/get_security_context');
    expect(JSON.parse(init.body)).toEqual({ tenant_id: TENANT, user_id: USER });
    // Service-to-service guard — /v1/authz is not a public route.
    expect(init.headers['X-ACTION-TOKEN']).toBeDefined();
    // Bounded, so a hung api-server cannot hold the gateway request open.
    expect(init.signal).toBeInstanceOf(AbortSignal);
  });

  it('serves the cached payload within the freshness window', async () => {
    fetchMock.mockResolvedValue(okResponse(sessionPayload()));

    await resolveSessionContext(USER, TENANT);
    await resolveSessionContext(USER, TENANT);

    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it('collapses concurrent resolves into one upstream call', async () => {
    fetchMock.mockResolvedValue(okResponse(sessionPayload()));

    const [a, b, c] = await Promise.all([
      resolveSessionContext(USER, TENANT),
      resolveSessionContext(USER, TENANT),
      resolveSessionContext(USER, TENANT),
    ]);

    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(a).toEqual(b);
    expect(b).toEqual(c);
  });

  it('caches per (user, tenant) so a tenant switch re-resolves', async () => {
    fetchMock.mockResolvedValueOnce(okResponse(sessionPayload())).mockResolvedValueOnce(okResponse(sessionPayload({ roles: ['tenant_admin'] })));

    const first = await resolveSessionContext(USER, TENANT);
    const second = await resolveSessionContext(USER, 'tenant-2');

    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(first.roles).toEqual(['account_admin']);
    expect(second.roles).toEqual(['tenant_admin']);
  });

  // stale-if-error. Without this a brief api-server outage strips every user's
  // grants at once, which reads as a mass permission revocation.
  it('keeps serving the last good payload when a refresh fails', async () => {
    jest.useFakeTimers();
    try {
      fetchMock.mockResolvedValueOnce(okResponse(sessionPayload()));
      const fresh = await resolveSessionContext(USER, TENANT);

      jest.advanceTimersByTime(60 * 1000); // past the freshness window
      fetchMock.mockRejectedValue(new Error('ECONNREFUSED'));

      const stale = await resolveSessionContext(USER, TENANT);
      expect(stale).toEqual(fresh);
    } finally {
      jest.useRealTimers();
    }
  });

  // While stale covers an outage, requests must not each wait out their own
  // failed fetch: the next attempt is held off for a short cooldown.
  it('does not retry on every request while serving stale', async () => {
    jest.useFakeTimers();
    try {
      fetchMock.mockResolvedValueOnce(okResponse(sessionPayload()));
      await resolveSessionContext(USER, TENANT);

      jest.advanceTimersByTime(60 * 1000);
      fetchMock.mockRejectedValue(new Error('ECONNREFUSED'));
      await resolveSessionContext(USER, TENANT);
      await resolveSessionContext(USER, TENANT);
      expect(fetchMock).toHaveBeenCalledTimes(2);

      jest.advanceTimersByTime(6 * 1000); // past the cooldown
      await resolveSessionContext(USER, TENANT);
      expect(fetchMock).toHaveBeenCalledTimes(3);
    } finally {
      jest.useRealTimers();
    }
  });

  // The stale window is measured from the last SUCCESSFUL resolve, so a
  // permanently broken api-server cannot keep a revoked grant set alive.
  it('stops serving stale once the stale window has passed', async () => {
    jest.useFakeTimers();
    try {
      fetchMock.mockResolvedValueOnce(okResponse(sessionPayload()));
      await resolveSessionContext(USER, TENANT);

      jest.advanceTimersByTime(2 * 60 * 60 * 1000);
      fetchMock.mockRejectedValue(new Error('ECONNREFUSED'));

      await expect(resolveSessionContext(USER, TENANT)).rejects.toThrow(SessionContextUnavailableError);
    } finally {
      jest.useRealTimers();
    }
  });

  // Never resolve to "no grants" on a failure — callers must be able to tell
  // "unavailable" (retry / 503) from "unauthorized" (sign out).
  it('throws rather than returning an empty grant set when nothing is cached', async () => {
    fetchMock.mockRejectedValue(new Error('ECONNREFUSED'));

    await expect(resolveSessionContext(USER, TENANT)).rejects.toThrow(SessionContextUnavailableError);
  });

  it('throws on a non-2xx response', async () => {
    fetchMock.mockResolvedValue({ ok: false, status: 500, json: async () => ({}) });

    await expect(resolveSessionContext(USER, TENANT)).rejects.toThrow(SessionContextUnavailableError);
  });

  // Rollout fallback. A new app pod can reach an api-server pod that predates
  // the projection; deriving from the raw context is what stops that window
  // from 503-ing every request.
  it('derives the payload from the raw context when the projection is absent', async () => {
    fetchMock.mockResolvedValue(
      okResponse({
        context: {
          TenantId: TENANT,
          UserId: USER,
          // Tenant-wide account list — must not leak into accountIds.
          AccountIds: ['acct-write', 'acct-read', 'acct-other'],
          Roles: ['account_admin', 'k8s_namespace_admin'],
          ScopedEntityIds: {
            account_admin: ['acct-write'],
            // Held in the scope map but not in Roles — not a grant.
            account_admin_readonly: ['acct-read'],
            k8s_namespace_admin: ['acct-ns'],
          },
          K8sNamespaces: { 'acct-ns': ['kube-system'] },
          CustomPermissions: { 'notifications:Write': true, 'events:Delete': false },
          ScopedCustomPermissions: { 'acct-write': { 'events:Read': true } },
          ScopedIntegrationPermissions: { 'pg-1': { 'integrations.postgresql:Write': true } },
        },
      })
    );

    const ctx = await resolveSessionContext(USER, TENANT);

    expect(ctx.roles).toEqual(['account_admin', 'k8s_namespace_admin']);
    expect(ctx.accountIds).toEqual(['acct-write']);
    expect(ctx.readOnlyAccountIds).toEqual([]);
    expect(ctx.namespacedAccountIds).toEqual(['acct-ns']);
    expect(ctx.k8sNamespaces).toEqual({ 'acct-ns': ['kube-system'] });
    expect(ctx.permissions.sort()).toEqual(['notifications:Write', 'scoped:events:Read', 'scoped:integrations.postgresql:Write']);
    expect(ctx.boundGrants).toEqual({ 'acct-write': ['events:Read'] });
    expect(ctx.integrationBoundGrants).toEqual({ 'pg-1': ['integrations.postgresql:Write'] });
    expect(ctx.customRolesEnabled).toBe(true);
  });

  it('leaves the custom-roles gates inert when the fallback finds no grants', async () => {
    fetchMock.mockResolvedValue(okResponse({ context: { TenantId: TENANT, UserId: USER, Roles: ['tenant_admin'] } }));

    const ctx = await resolveSessionContext(USER, TENANT);

    expect(ctx.roles).toEqual(['tenant_admin']);
    expect(ctx.customRolesEnabled).toBe(false);
  });

  it('throws when the response carries neither a projection nor a usable context', async () => {
    fetchMock.mockResolvedValue(okResponse({}));

    await expect(resolveSessionContext(USER, TENANT)).rejects.toThrow(SessionContextUnavailableError);
  });

  it('rejects without hitting the network when identity is incomplete', async () => {
    await expect(resolveSessionContext('', TENANT)).rejects.toThrow(SessionContextUnavailableError);
    await expect(resolveSessionContext(USER, '')).rejects.toThrow(SessionContextUnavailableError);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('tolerates missing and malformed array fields', async () => {
    fetchMock.mockResolvedValue(
      okResponse({
        session: { roles: null, account_ids: ['a', 5, null], k8s_namespaces: { acct: 'not-an-array' } },
      })
    );

    const ctx = await resolveSessionContext(USER, TENANT);

    expect(ctx.roles).toEqual([]);
    expect(ctx.accountIds).toEqual(['a']);
    expect(ctx.k8sNamespaces).toEqual({ acct: [] });
    expect(ctx.boundGrants).toEqual({});
    expect(ctx.integrationBoundGrants).toEqual({});
    expect(ctx.customRolesEnabled).toBe(false);
  });
});
