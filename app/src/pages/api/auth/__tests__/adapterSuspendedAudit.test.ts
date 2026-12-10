/**
 * @jest-environment node
 */
// A suspended user is refused in the signIn callback for every provider, and
// the refusal reaches the Audit Log (#43412). Before, a linked OAuth account
// (Google, Okta, …) was refused in the adapter's account lookup and a magic
// link in the token check, both of which NextAuth runs before signIn, so no row
// was written. These tests drive the real adapter, the real signIn callback and
// the real audit sender; only fetch and the backend lookups are stubbed.
jest.mock('@lib/UserService', () => ({
  getUserByUsername: jest.fn(),
  getUserByAccountIdAndAccountProvider: jest.fn(),
  getUserByUsernameAndAccountProviderAndCredential: jest.fn(),
  deleteUserAuth: jest.fn(),
  createUserAuthAccount: jest.fn(),
  updateUserAccountAccessedByUsername: jest.fn(),
  updateUserStatus: jest.fn(),
  getUserSuperAdminRole: jest.fn(async () => null),
  getTenantAttributes: jest.fn(async () => []),
  onboardUser: jest.fn(),
  getAccountByTenant: jest.fn(async () => ({ errored: false, data: { cloud_accounts: [] } })),
  resolveUserCustomPermissions: jest.fn(async () => ({ permissions: [], enabled: false, boundGrants: {} })),
}));
jest.mock('@lib/authHooks', () => ({
  enrichAuthToken: jest.fn(),
  enrichSession: jest.fn(),
  onReturningOAuthSignIn: jest.fn(),
  onUnknownOAuthSignIn: jest.fn(async () => false),
  resolveLicensedTenantUser: jest.fn(),
}));
// next-auth core and jose ship ESM that jest does not transform; neither is needed here.
jest.mock('next-auth', () => ({ __esModule: true, default: jest.fn() }));
jest.mock('jose', () => ({ createRemoteJWKSet: jest.fn(), jwtVerify: jest.fn() }));
jest.mock('@lib/sessionRevocation', () => ({ isSessionRevoked: jest.fn(), revokeAllUserSessions: jest.fn() }));

import type { Account, User } from 'next-auth';
import { authOptions } from '@pages/api/auth/[...nextauth]';
import {
  createUserAuthAccount,
  deleteUserAuth,
  getUserByAccountIdAndAccountProvider,
  getTenantAttributes,
  getUserByUsername,
  getUserByUsernameAndAccountProviderAndCredential,
  onboardUser,
  updateUserAccountAccessedByUsername,
  updateUserStatus,
} from '@lib/UserService';
import { onReturningOAuthSignIn } from '@lib/authHooks';
import { __test as authAuditTest } from '@lib/authAudit';

const TENANT = '11111111-1111-4111-8111-111111111111';
const USER = '33333333-3333-4333-8333-333333333333';
const EMAIL = 'ada@example.com';

const userRow = (status: string) => ({
  id: USER,
  username: EMAIL,
  status,
  created_at: '2026-01-01T00:00:00Z',
  user_auths: [{ id: 'auth-1' }],
  tenants: [{ id: TENANT, name: 'Acme', is_default: true }],
  user_roles: [{ role: 'tenant_admin', entity_type: 'tenant', entity_id: TENANT }],
  groups: [],
});

const adapter = authOptions.adapter!;
const signIn = authOptions.callbacks!.signIn! as unknown as (p: { user: User; account: Account; profile?: unknown }) => Promise<boolean | string>;

const fetchMock = jest.fn(async () => ({ ok: true, status: 200 }));
const postedAudits = () =>
  fetchMock.mock.calls.filter((call: any[]) => String(call[0]).endsWith('/v1/audit')).map((call: any[]) => JSON.parse(call[1].body).audits[0]);
// recordLoginAudit is fire-and-forget; let its lookups and the post settle.
const settle = async () => {
  for (let i = 0; i < 5; i++) await new Promise((resolve) => setImmediate(resolve));
};

beforeEach(() => {
  jest.clearAllMocks();
  // Identical refusals are recorded once a minute; each case starts fresh.
  authAuditTest.resetFailureDedupe();
  global.fetch = fetchMock as any;
  (getUserByUsername as jest.Mock).mockResolvedValue({ data: { users: [userRow('suspended')] } });
});

describe('suspended user, linked OAuth account', () => {
  const google = { type: 'oauth', provider: 'google', providerAccountId: 'google-123' } as Account;

  beforeEach(() => {
    (getUserByAccountIdAndAccountProvider as jest.Mock).mockResolvedValue({ data: { user_auths: [{ user: userRow('suspended') }] } });
  });

  it('the account lookup hands the user to signIn instead of refusing it', async () => {
    const user = await adapter.getUserByAccount!({ provider: 'google', providerAccountId: 'google-123' });
    expect(user).toMatchObject({ id: USER, email: EMAIL });
  });

  it('signIn refuses with the suspended message and writes a Failure row', async () => {
    const user = (await adapter.getUserByAccount!({ provider: 'google', providerAccountId: 'google-123' })) as User;
    await expect(signIn({ user, account: google, profile: { email_verified: true } })).rejects.toThrow('User Account is suspended');
    expect(onReturningOAuthSignIn).not.toHaveBeenCalled();

    await settle();
    expect(postedAudits()).toEqual([
      expect.objectContaining({
        user_id: USER,
        tenant_id: TENANT,
        event_type: 'USER_AUTH_LOGIN',
        event_status: 'FAILURE',
        event_target: EMAIL,
        event_attr: expect.objectContaining({ provider: 'google', reason: 'user_suspended' }),
      }),
    ]);
  });

  it('a failed user lookup does not let the suspended user in through tenant onboarding', async () => {
    const user = (await adapter.getUserByAccount!({ provider: 'google', providerAccountId: 'google-123' })) as User;
    (getUserByUsername as jest.Mock).mockResolvedValue({ errors: [{ message: 'upstream timeout' }] });
    (getTenantAttributes as jest.Mock).mockResolvedValue([{ name: 'allowed_domains', value: '["example.com"]', tenant_id: TENANT }]);
    (onboardUser as jest.Mock).mockResolvedValue({ data: { id: USER } });
    (createUserAuthAccount as jest.Mock).mockResolvedValue({ data: { id: 'auth-2' } });
    await expect(signIn({ user, account: google, profile: { email_verified: true } })).rejects.toThrow('User Account is suspended');
    expect(onboardUser).not.toHaveBeenCalled();
  });

  it('an active linked user still signs in', async () => {
    (getUserByUsername as jest.Mock).mockResolvedValue({ data: { users: [userRow('active')] } });
    await expect(signIn({ user: { id: USER, email: EMAIL } as User, account: google, profile: { email_verified: true } })).resolves.toBe(true);
    await settle();
    expect(postedAudits()).toEqual([]);
  });
});

describe('suspended user, magic link', () => {
  const emailAccount = { type: 'email', provider: 'email', providerAccountId: EMAIL } as Account;
  const linkFor = (status: string) => ({
    data: { user_auths: [{ id: 'auth-1', credential: 'hashed-token', expires_at: '2099-01-01T00:00:00Z', user: userRow(status) }] },
  });

  it('a valid link is consumed and handed to signIn, without marking a sign-in', async () => {
    (getUserByUsernameAndAccountProviderAndCredential as jest.Mock).mockResolvedValue(linkFor('suspended'));
    const invite = await adapter.useVerificationToken!({ identifier: EMAIL, token: 'hashed-token' });
    expect(invite).toMatchObject({ identifier: EMAIL });
    expect(deleteUserAuth).toHaveBeenCalledWith('auth-1');
    expect(createUserAuthAccount).not.toHaveBeenCalled();
    expect(updateUserAccountAccessedByUsername).not.toHaveBeenCalled();
    expect(updateUserStatus).not.toHaveBeenCalled();
  });

  it('a wrong token is still rejected', async () => {
    (getUserByUsernameAndAccountProviderAndCredential as jest.Mock).mockResolvedValue(linkFor('suspended'));
    await expect(adapter.useVerificationToken!({ identifier: EMAIL, token: 'other-token' })).resolves.toBeNull();
    expect(deleteUserAuth).not.toHaveBeenCalled();
  });

  it('signIn refuses with the suspended message and writes a Failure row', async () => {
    await expect(signIn({ user: { id: EMAIL, email: EMAIL } as User, account: emailAccount })).rejects.toThrow('User Account is suspended');
    await settle();
    expect(postedAudits()).toEqual([
      expect.objectContaining({
        user_id: USER,
        tenant_id: TENANT,
        event_status: 'FAILURE',
        event_attr: expect.objectContaining({ provider: 'email', reason: 'user_suspended' }),
      }),
    ]);
  });
});
