// Tests for authenticateRequest: which of the two ways a caller can identify
// itself (raw API token, NextAuth cookie) wins and what gets forwarded upstream,
// and — for the cookie flow — that the grant set comes from the api-server, not
// the cookie (#34723).
//
// rpcGateway.test.ts deliberately does not exercise this function, so its
// stubs live here instead of being widened there.

import type { NextApiRequest } from 'next';

jest.mock('next-auth/jwt', () => ({ getToken: jest.fn() }));
jest.mock('@lib/apiToken', () => ({ isApiToken: jest.fn(), authenticateApiToken: jest.fn() }));
jest.mock('@lib/sessionRevocation', () => ({ isSessionRevoked: jest.fn(async () => false) }));
jest.mock('@lib/sessionContext', () => ({ resolveSessionContext: jest.fn() }));

import { authenticateRequest, AuthorizationUnavailableError, buildSessionVariables } from '@lib/rpcGateway';
import { getToken, type JWT } from 'next-auth/jwt';
import { authenticateApiToken, isApiToken } from '@lib/apiToken';
import { isSessionRevoked } from '@lib/sessionRevocation';
import { resolveSessionContext } from '@lib/sessionContext';

const mockGetToken = getToken as jest.Mock;
const mockIsApiToken = isApiToken as jest.Mock;
const mockAuthenticateApiToken = authenticateApiToken as jest.Mock;
const mockIsSessionRevoked = isSessionRevoked as jest.Mock;
const mockResolveSessionContext = resolveSessionContext as jest.Mock;

const PAT_JWT = { id: 'pat-user', sub: 'pat-user', tenant: { id: 'tenant-1' }, roles: ['tenant_admin'] } as unknown as JWT;
// Identity only — the cookie shape this change produces. Built fresh per test
// because authenticateRequest grafts the grant set onto the decoded token.
const cookieJwt = (extra: Record<string, unknown> = {}) =>
  ({ id: 'cookie-user', sub: 'cookie-user', iat: 1700000000, tenant: { id: 't1' }, ...extra } as unknown as JWT);

function requestWithBearer(bearer?: string): NextApiRequest {
  return { headers: bearer ? { authorization: `Bearer ${bearer}` } : {} } as unknown as NextApiRequest;
}

function grantSet(overrides: Record<string, unknown> = {}) {
  return {
    roles: ['account_admin'],
    accountIds: [],
    readOnlyAccountIds: [],
    namespacedAccountIds: [],
    namespacedReadOnlyAccountIds: [],
    k8sNamespaces: {},
    permissions: ['events:Read'],
    customRolesEnabled: true,
    boundGrants: {},
    ...overrides,
  };
}

let savedEnv: NodeJS.ProcessEnv;

beforeEach(() => {
  savedEnv = { ...process.env };
  delete process.env.SUPER_ADMIN_ENABLED;
  jest.clearAllMocks();
  mockGetToken.mockResolvedValue(null);
  mockIsApiToken.mockReturnValue(false);
  mockIsSessionRevoked.mockResolvedValue(false);
  mockResolveSessionContext.mockResolvedValue(grantSet());
});

afterEach(() => {
  process.env = savedEnv;
});

describe('authenticateRequest — raw API token', () => {
  it('forwards the minted session upstream, not the token itself', async () => {
    mockIsApiToken.mockReturnValue(true);
    mockAuthenticateApiToken.mockResolvedValue({ token: 'signed-session-jwt', jwt: PAT_JWT });

    const auth = await authenticateRequest(requestWithBearer('sk-nb-secret'));

    expect(auth).toEqual({ token: 'signed-session-jwt', jwt: PAT_JWT });
    expect(mockAuthenticateApiToken).toHaveBeenCalledWith('sk-nb-secret');
    // An API key's session carries its own roles; no grant-set load for it.
    expect(mockResolveSessionContext).not.toHaveBeenCalled();
  });

  it('rejects an unresolvable PAT instead of falling back to the cookie', async () => {
    mockIsApiToken.mockReturnValue(true);
    mockAuthenticateApiToken.mockResolvedValue(null);
    mockGetToken.mockResolvedValue(cookieJwt());

    expect(await authenticateRequest(requestWithBearer('sk-nb-revoked'))).toBeNull();
  });

  it('lets a presented PAT win over a NextAuth cookie on the same request', async () => {
    mockIsApiToken.mockReturnValue(true);
    mockAuthenticateApiToken.mockResolvedValue({ token: 'signed-session-jwt', jwt: PAT_JWT });
    mockGetToken.mockResolvedValue(cookieJwt());

    const auth = await authenticateRequest(requestWithBearer('sk-nb-secret'));

    // Running as the cookie's user while forwarding the PAT's session upstream
    // would split identity across the two hops.
    expect(auth?.jwt).toBe(PAT_JWT);
    expect(mockIsSessionRevoked).not.toHaveBeenCalled();
  });
});

describe('authenticateRequest — cookie flow', () => {
  it('ignores a non-PAT bearer and authenticates on the cookie', async () => {
    // The /api/auth/token exchange is gone, so the encrypted session JWTs it
    // used to mint are no longer a credential. They must not authenticate, and
    // must not break a caller who also holds a valid cookie.
    mockGetToken.mockResolvedValue(cookieJwt());

    const auth = await authenticateRequest(requestWithBearer('deadbeefciphertext'));

    expect(auth?.token).toBe('');
    expect(auth?.jwt.id).toBe('cookie-user');
    expect(mockAuthenticateApiToken).not.toHaveBeenCalled();
  });

  it('rejects a non-PAT bearer outright when there is no cookie', async () => {
    mockGetToken.mockResolvedValue(null);

    expect(await authenticateRequest(requestWithBearer('deadbeefciphertext'))).toBeNull();
  });

  it('still runs the logout denylist check, before any grant load', async () => {
    mockGetToken.mockResolvedValue(cookieJwt());
    mockIsSessionRevoked.mockResolvedValue(true);

    expect(await authenticateRequest(requestWithBearer())).toBeNull();
    expect(mockIsSessionRevoked).toHaveBeenCalledWith('cookie-user', null, 1700000000);
    expect(mockResolveSessionContext).not.toHaveBeenCalled();
  });

  it('loads roles and permissions from the api-server, not the cookie', async () => {
    // A stale grant set left in an old cookie must not be what the gateway sees.
    mockGetToken.mockResolvedValue(cookieJwt({ roles: ['tenant_admin'], permissions: ['secrets:Write'] }));

    const auth = await authenticateRequest(requestWithBearer());

    expect(mockResolveSessionContext).toHaveBeenCalledWith('cookie-user', 't1');
    expect(auth?.jwt.roles).toEqual(['account_admin']);
    expect(auth?.jwt.permissions).toEqual(['events:Read']);

    // And they reach the upstream envelope the api-server authorizes on.
    const sv = buildSessionVariables(auth!.jwt);
    expect(sv.allowed_roles).toContain('account_admin');
    expect(sv.allowed_roles).not.toContain('tenant_admin');
    expect(sv.permissions).toEqual(['events:Read']);
    expect(sv.tenant_id).toBe('t1');
  });

  // A super admin viewing a tenant they hold no user_roles row in resolves to an
  // empty role set; their reach is a token flag the api-server cannot see.
  it('scopes an elevated caller with no tenant roles to read-only while super admin is on', async () => {
    process.env.SUPER_ADMIN_ENABLED = 'true';
    mockGetToken.mockResolvedValue(cookieJwt({ isSuperAdmin: true }));
    mockResolveSessionContext.mockResolvedValue(grantSet({ roles: [] }));

    const auth = await authenticateRequest(requestWithBearer());

    expect(auth?.jwt.roles).toEqual(['tenant_admin_readonly']);
  });

  it('refuses a super-admin cookie outright while super admin is off, without loading grants', async () => {
    mockGetToken.mockResolvedValue(cookieJwt({ isSuperAdmin: true }));

    expect(await authenticateRequest(requestWithBearer())).toBeNull();
    expect(mockResolveSessionContext).not.toHaveBeenCalled();
  });

  it('does not invent roles for a non-elevated caller who holds none', async () => {
    mockGetToken.mockResolvedValue(cookieJwt());
    mockResolveSessionContext.mockResolvedValue(grantSet({ roles: [] }));

    const auth = await authenticateRequest(requestWithBearer());

    expect(auth?.jwt.roles).toEqual([]);
  });

  // The distinction that keeps an api-server blip from signing everyone out:
  // gateway routes answer an AuthUnavailableError-named error with 503, whereas
  // a null return is a 401.
  it('throws AuthorizationUnavailableError, named AuthUnavailableError, when the grant set cannot be loaded', async () => {
    mockGetToken.mockResolvedValue(cookieJwt());
    mockResolveSessionContext.mockRejectedValue(new Error('ECONNREFUSED'));

    const err = await authenticateRequest(requestWithBearer()).catch((e) => e);
    expect(err).toBeInstanceOf(AuthorizationUnavailableError);
    expect(err.name).toBe('AuthUnavailableError');
  });

  it('yields an empty grant set without an upstream call when the token has no tenant', async () => {
    mockGetToken.mockResolvedValue(cookieJwt({ tenant: undefined }));

    const auth = await authenticateRequest(requestWithBearer());

    expect(mockResolveSessionContext).not.toHaveBeenCalled();
    expect(auth?.jwt.roles).toEqual([]);
    expect(auth?.jwt.permissions).toEqual([]);
  });
});
