/**
 * @jest-environment node
 */
// Sign-in / tenant-switch / refused-access audit events (#43412): which tenant
// and user a row is filed under, which client address it carries, and that an
// audit failure never reaches the sign-in flow.

jest.mock('@lib/UserService', () => ({
  getUserByAccountIdAndAccountProvider: jest.fn(),
  getUserByUsername: jest.fn(),
  getUserSuperAdminRole: jest.fn(),
}));
jest.mock('@lib/tenantLookup', () => ({
  findTenantByDomain: jest.fn(),
}));
jest.mock('@lib/license', () => ({
  getLicenseDetails: jest.fn(),
}));

import {
  __test,
  authorizeFailureReason,
  buildLoginAudit,
  buildTenantSwitchAudit,
  recordTenantSwitchAudit,
  requestMetaFrom,
  resolveClientIp,
  runWithAuthRequest,
  withLoginFailureAudit,
} from '@lib/authAudit';
import { getUserByAccountIdAndAccountProvider, getUserByUsername, getUserSuperAdminRole } from '@lib/UserService';
import { findTenantByDomain } from '@lib/tenantLookup';
import { getLicenseDetails } from '@lib/license';

const mockGetUser = getUserByUsername as jest.Mock;
const mockGetUserByAccount = getUserByAccountIdAndAccountProvider as jest.Mock;
const mockSuperAdminRole = getUserSuperAdminRole as jest.Mock;
const mockFindTenant = findTenantByDomain as jest.Mock;
const mockLicense = getLicenseDetails as jest.Mock;
const mockFetch = jest.fn();

const TENANT_A = '11111111-1111-4111-8111-111111111111';
const TENANT_B = '22222222-2222-4222-8222-222222222222';
const USER = '33333333-3333-4333-8333-333333333333';

function postedAudit() {
  expect(mockFetch).toHaveBeenCalledTimes(1);
  const [url, init] = mockFetch.mock.calls[0];
  expect(url).toMatch(/\/v1\/audit$/);
  return JSON.parse(init.body).audits[0];
}

// recordX is fire-and-forget; wait for its promise chain to settle.
const flush = () => new Promise((resolve) => setTimeout(resolve, 0));

beforeEach(() => {
  jest.clearAllMocks();
  delete process.env.AUTH_AUDIT_TRUSTED_PROXY_HOPS;
  global.fetch = mockFetch as any;
  mockFetch.mockResolvedValue({ ok: true, status: 200 });
  mockSuperAdminRole.mockResolvedValue(null);
  mockGetUser.mockResolvedValue({ data: { users: [] } });
  mockGetUserByAccount.mockResolvedValue({ data: { user_auths: [] } });
  mockFindTenant.mockResolvedValue({ tenantId: '', tenantAttrs: [] });
  mockLicense.mockResolvedValue({ tenantId: '' });
  __test.resetFailureDedupe();
});

describe('resolveClientIp', () => {
  it('takes the address the outer trusted proxy saw (ingress → sidecar → app)', () => {
    // ingress-nginx overwrites X-Forwarded-For with the client; the sidecar
    // appends the ingress pod; the sidecar itself is the socket peer.
    expect(resolveClientIp('203.0.113.7, 10.0.1.5', '127.0.0.1', 2)).toBe('203.0.113.7');
  });

  it('ignores an address the client prepended', () => {
    expect(resolveClientIp('6.6.6.6, 203.0.113.7, 10.0.1.5', '127.0.0.1', 2)).toBe('203.0.113.7');
  });

  it('falls back to the leftmost address when the chain is shorter than the hop count', () => {
    expect(resolveClientIp(undefined, '::ffff:192.168.1.20', 2)).toBe('192.168.1.20');
    expect(resolveClientIp('203.0.113.7', '172.18.0.4', 2)).toBe('203.0.113.7');
  });

  it('honours a single trusted hop (docker compose)', () => {
    expect(resolveClientIp('6.6.6.6, 203.0.113.7', '172.18.0.4', 1)).toBe('203.0.113.7');
  });

  it('returns undefined with no address at all', () => {
    expect(resolveClientIp('', undefined, 2)).toBeUndefined();
  });
});

describe('requestMetaFrom', () => {
  it('reads the hop count from AUTH_AUDIT_TRUSTED_PROXY_HOPS', () => {
    process.env.AUTH_AUDIT_TRUSTED_PROXY_HOPS = '1';
    const meta = requestMetaFrom({
      headers: { 'x-forwarded-for': '6.6.6.6, 203.0.113.7', 'user-agent': 'Mozilla/5.0' },
      socket: { remoteAddress: '172.18.0.4' },
    });
    expect(meta).toEqual({ ip: '203.0.113.7', forwardedFor: '6.6.6.6, 203.0.113.7', userAgent: 'Mozilla/5.0' });
  });
});

describe('requestMetaFrom behind Cloudflare', () => {
  // #44724: with the default hop count, prod's chain (client, Cloudflare edge,
  // traefik, then the sidecar on loopback) resolved to the Cloudflare edge.
  it('records the client Cloudflare reports, not the edge', () => {
    delete process.env.AUTH_AUDIT_TRUSTED_PROXY_HOPS;
    const meta = requestMetaFrom({
      headers: { 'x-forwarded-for': '203.0.113.9, 162.158.235.10, 172.31.39.9', 'cf-connecting-ip': '203.0.113.9' },
      socket: { remoteAddress: '127.0.0.1' },
    });
    expect(meta.ip).toBe('203.0.113.9');
  });
});

describe('sendAuthAudit', () => {
  it('files a sign-in under the given user and tenant with the request address', async () => {
    await runWithAuthRequest({ headers: { 'x-forwarded-for': '203.0.113.7, 10.0.1.5' }, socket: { remoteAddress: '127.0.0.1' } }, () =>
      __test.sendAuthAudit(
        { status: 'SUCCESS', userId: USER, email: 'ada@example.com', tenantId: TENANT_A, provider: 'okta' },
        buildLoginAudit({ status: 'SUCCESS', email: 'ada@example.com', tenantId: TENANT_A, tenantName: 'Acme' })
      )
    );
    const audit = postedAudit();
    expect(audit).toMatchObject({
      user_id: USER,
      tenant_id: TENANT_A,
      event_category: 'USERS',
      event_type: 'USER_AUTH_LOGIN',
      event_action: 'READ',
      event_status: 'SUCCESS',
      event_actor: 'UI_SERVICE',
      event_target: 'ada@example.com',
      event_state: { username: 'ada@example.com', tenant_id: TENANT_A, tenant_name: 'Acme' },
      event_attr: { provider: 'okta', ip: '203.0.113.7', forwarded_for: '203.0.113.7, 10.0.1.5' },
    });
    expect(audit.event_attr.reason).toBeUndefined();
  });

  it("files a refused sign-in for a known user under the user's default tenant", async () => {
    mockGetUser.mockResolvedValue({
      data: {
        users: [
          {
            id: USER,
            tenants: [
              { id: TENANT_A, is_default: false },
              { id: TENANT_B, is_default: true },
            ],
            user_roles: [{ role: 'tenant_admin', entity_type: 'tenant', entity_id: TENANT_B }],
            groups: [],
          },
        ],
      },
    });
    const event = { status: 'FAILURE' as const, email: 'Ada@Example.com', provider: 'saml', reason: 'user_suspended' };
    await __test.sendAuthAudit(event, buildLoginAudit(event));
    const audit = postedAudit();
    expect(mockGetUser).toHaveBeenCalledWith({ username: 'ada@example.com' });
    expect(audit).toMatchObject({ user_id: USER, tenant_id: TENANT_B, event_status: 'FAILURE', event_attr: { reason: 'user_suspended' } });
  });

  it('files an unknown user under the tenant that owns the email domain, without a user id', async () => {
    mockFindTenant.mockResolvedValue({ tenantId: TENANT_A, tenantAttrs: [] });
    const event = { status: 'FAILURE' as const, email: 'eve@acme.com', provider: 'saml', reason: 'user_not_allowed' };
    await __test.sendAuthAudit(event, buildLoginAudit(event));
    expect(mockFindTenant).toHaveBeenCalledWith('acme.com');
    const audit = postedAudit();
    expect(audit.tenant_id).toBe(TENANT_A);
    expect(audit.user_id).toBeUndefined();
  });

  it('never resolves an unverified email to the user who owns it', async () => {
    mockGetUser.mockResolvedValue({ data: { users: [{ id: USER, tenants: [{ id: TENANT_B, is_default: true }], user_roles: [], groups: [] }] } });
    mockFindTenant.mockResolvedValue({ tenantId: TENANT_A, tenantAttrs: [] });
    const event = { status: 'FAILURE' as const, email: 'victim@acme.com', provider: 'auth0', reason: 'email_unverified', emailUnverified: true };
    await __test.sendAuthAudit(event, buildLoginAudit(event));
    expect(mockGetUser).not.toHaveBeenCalled();
    const audit = postedAudit();
    expect(audit.user_id).toBeUndefined();
    expect(audit).toMatchObject({ tenant_id: TENANT_A, event_target: 'victim@acme.com', event_attr: { reason: 'email_unverified' } });
  });

  it('resolves an LDAP uid to the user it is linked to', async () => {
    mockGetUserByAccount.mockResolvedValue({
      data: { user_auths: [{ user: { id: USER, tenants: [{ id: TENANT_B, is_default: true }], user_roles: [], groups: [] } }] },
    });
    const event = { status: 'FAILURE' as const, email: 'jdoe', provider: 'ldap', reason: 'invalid_credentials' };
    await __test.sendAuthAudit(event, buildLoginAudit(event));
    expect(mockGetUserByAccount).toHaveBeenCalledWith({ accountId: 'jdoe', accountProvider: 'ldap' });
    expect(postedAudit()).toMatchObject({ user_id: USER, tenant_id: TENANT_B, event_target: 'jdoe' });
  });

  it('files a refusal with no email (LDAP uid, Teleport) under the licensed tenant', async () => {
    mockLicense.mockResolvedValue({ tenantId: TENANT_A });
    const ldap = { status: 'FAILURE' as const, email: 'jdoe', provider: 'ldap', reason: 'invalid_credentials' };
    await __test.sendAuthAudit(ldap, buildLoginAudit(ldap));
    expect(postedAudit()).toMatchObject({ tenant_id: TENANT_A, event_target: 'jdoe' });
    mockFetch.mockClear();
    const teleport = { status: 'FAILURE' as const, provider: 'teleport', reason: 'authorization_error' };
    await __test.sendAuthAudit(teleport, buildLoginAudit(teleport));
    expect(postedAudit()).toMatchObject({ tenant_id: TENANT_A, event_target: 'unknown' });
  });

  it('records a repeated refusal from the same address once per window', async () => {
    mockFindTenant.mockResolvedValue({ tenantId: TENANT_A, tenantAttrs: [] });
    const event = {
      status: 'FAILURE' as const,
      email: 'eve@acme.com',
      reason: 'user_not_found',
      req: { headers: { 'x-forwarded-for': '203.0.113.9' } },
    };
    await __test.sendAuthAudit(event, buildLoginAudit(event));
    await __test.sendAuthAudit(event, buildLoginAudit(event));
    expect(mockFetch).toHaveBeenCalledTimes(1);
    // A different address is a different attempt.
    await __test.sendAuthAudit({ ...event, req: { headers: { 'x-forwarded-for': '203.0.113.10' } } }, buildLoginAudit(event));
    expect(mockFetch).toHaveBeenCalledTimes(2);
  });

  it('records the same refusal again once the window has passed', async () => {
    mockFindTenant.mockResolvedValue({ tenantId: TENANT_A, tenantAttrs: [] });
    const now = jest.spyOn(Date, 'now').mockReturnValue(1_000_000);
    const event = {
      status: 'FAILURE' as const,
      email: 'eve@acme.com',
      reason: 'user_not_found',
      req: { headers: { 'x-forwarded-for': '203.0.113.9' } },
    };
    await __test.sendAuthAudit(event, buildLoginAudit(event));
    now.mockReturnValue(1_000_000 + 30_000);
    await __test.sendAuthAudit(event, buildLoginAudit(event));
    expect(mockFetch).toHaveBeenCalledTimes(1);
    now.mockReturnValue(1_000_000 + 61_000);
    await __test.sendAuthAudit(event, buildLoginAudit(event));
    expect(mockFetch).toHaveBeenCalledTimes(2);
    now.mockRestore();
  });

  it('drops an event that resolves to no tenant', async () => {
    const warn = jest.spyOn(console, 'warn').mockImplementation(() => {});
    const event = { status: 'FAILURE' as const, email: 'eve@nowhere.test', reason: 'user_not_allowed' };
    await __test.sendAuthAudit(event, buildLoginAudit(event));
    expect(mockFetch).not.toHaveBeenCalled();
    expect(warn).toHaveBeenCalled();
    warn.mockRestore();
  });

  it('leaves no trace for a super admin', async () => {
    mockSuperAdminRole.mockResolvedValue('super_admin_readonly');
    const event = { status: 'SUCCESS' as const, userId: USER, tenantId: TENANT_A };
    await __test.sendAuthAudit(event, buildLoginAudit(event));
    expect(mockSuperAdminRole).toHaveBeenCalledWith(USER);
    expect(mockFetch).not.toHaveBeenCalled();
  });

  it('skips the super-admin lookup when the caller already knows', async () => {
    const event = { status: 'SUCCESS' as const, userId: USER, tenantId: TENANT_A, isSuperAdmin: true };
    await __test.sendAuthAudit(event, buildLoginAudit(event));
    expect(mockSuperAdminRole).not.toHaveBeenCalled();
    expect(mockFetch).not.toHaveBeenCalled();
  });
});

describe('recordTenantSwitchAudit', () => {
  it('files a switch under the tenant switched into, with both tenants in the state', async () => {
    recordTenantSwitchAudit({
      status: 'SUCCESS',
      userId: USER,
      email: 'ada@example.com',
      fromTenant: { id: TENANT_A, name: 'Acme' },
      toTenant: { id: TENANT_B, name: 'Globex' },
    });
    await flush();
    expect(postedAudit()).toMatchObject({
      tenant_id: TENANT_B,
      event_category: 'USERS',
      event_type: 'TENANT_SWITCH',
      event_status: 'SUCCESS',
      event_state: { from_tenant_id: TENANT_A, from_tenant_name: 'Acme', to_tenant_id: TENANT_B, to_tenant_name: 'Globex' },
    });
  });

  it('files a refused switch under the tenant the user is in, never the requested one', async () => {
    recordTenantSwitchAudit({
      status: 'FAILURE',
      userId: USER,
      email: 'ada@example.com',
      fromTenant: { id: TENANT_A, name: 'Acme' },
      toTenant: { id: TENANT_B },
      reason: 'not_a_member',
    });
    await flush();
    expect(postedAudit()).toMatchObject({ tenant_id: TENANT_A, event_state: { to_tenant_id: TENANT_B } });
  });

  it('files a refusal for an unresolved tenant under the tenant the user is in', async () => {
    recordTenantSwitchAudit({
      status: 'FAILURE',
      userId: USER,
      email: 'ada@example.com',
      fromTenant: { id: TENANT_A, name: 'Acme' },
      toTenant: { name: 'Initech' },
      reason: 'tenant_not_accessible',
    });
    await flush();
    expect(postedAudit()).toMatchObject({
      tenant_id: TENANT_A,
      event_status: 'FAILURE',
      event_state: { to_tenant_id: null, to_tenant_name: 'Initech' },
      event_attr: { reason: 'tenant_not_accessible' },
    });
  });

  it('never throws when the audit post fails', async () => {
    const error = jest.spyOn(console, 'error').mockImplementation(() => {});
    mockFetch.mockRejectedValue(new Error('ECONNREFUSED'));
    expect(() =>
      recordTenantSwitchAudit({ status: 'SUCCESS', userId: USER, fromTenant: { id: TENANT_A }, toTenant: { id: TENANT_B } })
    ).not.toThrow();
    await flush();
    expect(error).toHaveBeenCalledWith('[auth-audit] failed to record event', expect.objectContaining({ eventType: 'TENANT_SWITCH' }));
    error.mockRestore();
  });

  it('builds a state with explicit nulls for unknown tenants', () => {
    expect(buildTenantSwitchAudit({ status: 'FAILURE' }).state).toEqual({
      from_tenant_id: null,
      from_tenant_name: null,
      to_tenant_id: null,
      to_tenant_name: null,
    });
  });
});

describe('withLoginFailureAudit', () => {
  beforeEach(() => {
    mockGetUser.mockResolvedValue({ data: { users: [{ id: USER, tenants: [{ id: TENANT_A, is_default: true }], user_roles: [], groups: [] }] } });
  });

  it('records a refused attempt and re-throws the original error', async () => {
    const wrapped = withLoginFailureAudit('ldap', async () => {
      throw Error('Invalid Credentials');
    });
    await expect(wrapped({ username: 'ada@example.com', password: 'x' }, {})).rejects.toThrow('Invalid Credentials');
    await flush();
    expect(postedAudit()).toMatchObject({ event_status: 'FAILURE', event_attr: { provider: 'ldap', reason: 'invalid_credentials' } });
  });

  it('records a null result as a refusal', async () => {
    const wrapped = withLoginFailureAudit('credentials', async () => null);
    await expect(wrapped({ username: 'ada@example.com' }, {})).resolves.toBeNull();
    await flush();
    expect(postedAudit()).toMatchObject({ event_status: 'FAILURE', event_attr: { reason: 'authorization_error' } });
  });

  it('records nothing on success', async () => {
    const user = { id: USER };
    const wrapped = withLoginFailureAudit('credentials', async () => user);
    await expect(wrapped({ username: 'ada@example.com' }, {})).resolves.toBe(user);
    await flush();
    expect(mockFetch).not.toHaveBeenCalled();
  });

  it('maps provider errors to stable reasons', () => {
    expect(authorizeFailureReason(Error('Invalid Passsword'))).toBe('invalid_credentials');
    expect(authorizeFailureReason(Error('NO_TENANT_ACCESS'))).toBe('no_tenant_access');
    expect(authorizeFailureReason(Error('Unable to verify teleport jwt assertion'))).toBe('authorization_error');
  });
});
