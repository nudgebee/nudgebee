// Drives the real NextAuth session and jwt callbacks to prove the grant set is
// served from the api-server (@lib/sessionContext), not the cookie (#34723):
// roles, the account buckets, custom-role grants and the per-account grants the
// UI's hasGrantOnAccount reads.
jest.mock('@lib/UserService', () => ({
  getUserByUsername: jest.fn(),
  getTenantAttributes: jest.fn(),
  onboardUser: jest.fn(),
  createUserAuthAccount: jest.fn(),
  listUserTenantRoles: jest.fn(),
  updateTenantUser: jest.fn(),
  getTenantIdByName: jest.fn(),
  updateUserAccountAccessedByUsername: jest.fn(),
}));
jest.mock('@lib/authHooks', () => ({
  enrichAuthToken: jest.fn(),
  enrichSession: jest.fn(),
  onReturningOAuthSignIn: jest.fn(),
  onUnknownOAuthSignIn: jest.fn(async () => false),
  resolveLicensedTenantUser: jest.fn(),
}));
jest.mock('@lib/license', () => ({
  ...jest.requireActual('@lib/license'),
  getLicenseDetails: jest.fn(async () => ({ tier: 'enterprise' })),
}));
jest.mock('@lib/sessionContext', () => ({ resolveSessionContext: jest.fn() }));
// next-auth core and jose ship ESM that jest does not transform; jwt needs neither.
jest.mock('next-auth', () => ({ __esModule: true, default: jest.fn() }));
jest.mock('jose', () => ({ createRemoteJWKSet: jest.fn(), jwtVerify: jest.fn() }));
jest.mock('@lib/sessionRevocation', () => ({ isSessionRevoked: jest.fn(async () => false), revokeAllUserSessions: jest.fn() }));

import { authOptions } from '@pages/api/auth/[...nextauth]';
import { resolveSessionContext } from '@lib/sessionContext';

type Callback = (p: Record<string, unknown>) => Promise<Record<string, any>>;
const sessionCb = authOptions.callbacks!.session! as unknown as Callback;
const jwtCb = authOptions.callbacks!.jwt! as unknown as Callback;
const mockResolve = resolveSessionContext as jest.Mock;

const token = (extra: Record<string, unknown> = {}) => ({
  id: 'u1',
  sub: 'u1',
  email: 'ada@example.com',
  tenant: { id: 't1', name: 'Home' },
  ...extra,
});

const grantSet = {
  roles: ['account_admin_readonly'],
  accountIds: [],
  readOnlyAccountIds: ['acct-a'],
  namespacedAccountIds: [],
  namespacedReadOnlyAccountIds: [],
  k8sNamespaces: {},
  permissions: ['scoped:slo:Write'],
  customRolesEnabled: true,
  boundGrants: { 'acct-a': ['slo:Write'] },
  integrationBoundGrants: { 'pg-1': ['integrations.postgresql:Write'] },
};

describe('NextAuth session: grant set', () => {
  beforeEach(() => jest.clearAllMocks());

  it('serves the grant set the api-server resolves for (user, tenant)', async () => {
    mockResolve.mockResolvedValue(grantSet);
    // A stale grant set left in an old cookie must not be what is served.
    const session = await sessionCb({ session: { user: { email: 'ada@example.com' } }, token: token({ roles: ['tenant_admin'] }) });

    expect(mockResolve).toHaveBeenCalledWith('u1', 't1');
    expect(session.roles).toEqual(['account_admin_readonly']);
    expect(session.readOnlyAccountIds).toEqual(['acct-a']);
    expect(session.permissions).toEqual(['scoped:slo:Write']);
    expect(session.customRolesEnabled).toBe(true);
    // The per-account half of an account-scoped custom role (hasGrantOnAccount).
    expect(session.boundGrants).toEqual({ 'acct-a': ['slo:Write'] });
    // The per-entry half of an integration-scoped custom role (hasIntegrationScopedPermission).
    expect(session.integrationBoundGrants).toEqual({ 'pg-1': ['integrations.postgresql:Write'] });
    expect(session.error).toBeUndefined();
  });

  it('scopes a super admin with no roles in the tenant to read-only', async () => {
    mockResolve.mockResolvedValue({ ...grantSet, roles: [] });
    const session = await sessionCb({ session: { user: {} }, token: token({ isSuperAdminReadonly: true }) });
    expect(session.roles).toEqual(['tenant_admin_readonly']);
  });

  it('keeps the user signed in with empty grants, flagged, when the grant set cannot be loaded', async () => {
    mockResolve.mockRejectedValue(new Error('ECONNREFUSED'));
    const session = await sessionCb({ session: { user: { email: 'ada@example.com' } }, token: token() });

    expect(session.user).toEqual({ email: 'ada@example.com' });
    expect(session.tenant).toEqual({ id: 't1', name: 'Home' });
    expect(session.roles).toEqual([]);
    expect(session.permissions).toEqual([]);
    expect(session.boundGrants).toEqual({});
    expect(session.integrationBoundGrants).toEqual({});
    expect(session.error).toBe('AuthorizationUnavailable');
  });
});

describe('NextAuth jwt: an old cookie sheds its grant set', () => {
  it('drops the grant claims a pre-#34723 session still carries', async () => {
    const out = await jwtCb({
      token: token({
        iat: Math.floor(Date.now() / 1000),
        roles: ['tenant_admin'],
        accountIds: ['a'],
        readOnlyAccountIds: ['b'],
        namespacedAccountIds: [],
        namespacedReadOnlyAccountIds: [],
        k8sNamespaces: { a: ['ns'] },
        permissions: ['events:Read'],
        customRolesEnabled: true,
        permissionsResolvedAt: 1,
        accessToken: 'x',
        refreshToken: 'y',
        expiresAt: 1,
        idToken: 'kept',
      }),
    });

    expect(out.id).toBe('u1');
    expect(out.tenant).toEqual({ id: 't1', name: 'Home' });
    // Forwarded upstream by the Grafana / relay proxies; not a grant.
    expect(out.idToken).toBe('kept');
    for (const key of [
      'roles',
      'accountIds',
      'readOnlyAccountIds',
      'k8sNamespaces',
      'permissions',
      'customRolesEnabled',
      'accessToken',
      'refreshToken',
    ]) {
      expect(out).not.toHaveProperty(key);
    }
  });
});
