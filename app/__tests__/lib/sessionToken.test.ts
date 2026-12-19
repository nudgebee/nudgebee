// resolveRequestJwt / resolveRequestAuth serve identity to the integration OAuth
// routes. When the grant set cannot be loaded (#34723) they fall back to the
// cookie, but must not hand back a grant set an older cookie still carries.

import type { NextApiRequest } from 'next';

jest.mock('next-auth/jwt', () => ({ getToken: jest.fn() }));
jest.mock('@lib/apiToken', () => ({ isApiToken: jest.fn(() => false), authenticateApiToken: jest.fn() }));
jest.mock('@lib/sessionRevocation', () => ({ isSessionRevoked: jest.fn(async () => false) }));
jest.mock('@lib/sessionContext', () => ({ resolveSessionContext: jest.fn() }));

import { getToken } from 'next-auth/jwt';
import { resolveSessionContext } from '@lib/sessionContext';
import { resolveRequestAuth, resolveRequestJwt } from '@lib/sessionToken';
import { canManageMessagingPlatforms } from '@lib/messagingPlatforms';

const mockGetToken = getToken as jest.Mock;
const mockResolve = resolveSessionContext as jest.Mock;
const req = { headers: {} } as unknown as NextApiRequest;

// A cookie minted before #34723, still carrying a (possibly revoked) grant set.
const legacyCookie = () => ({
  id: 'u1',
  sub: 'u1',
  iat: 1700000000,
  email: 'ada@example.com',
  tenant: { id: 't1' },
  roles: ['tenant_admin'],
  permissions: ['messagingplatforms:Write'],
});

beforeEach(() => {
  jest.clearAllMocks();
  delete process.env.SUPER_ADMIN_ENABLED;
});

describe('identity resolution while the grant set is unavailable', () => {
  beforeEach(() => {
    mockGetToken.mockImplementation(async () => legacyCookie());
    mockResolve.mockRejectedValue(new Error('ECONNREFUSED'));
  });

  it('still returns the caller identity', async () => {
    const jwt = await resolveRequestJwt(req);
    expect(jwt?.email).toBe('ada@example.com');
    expect(jwt?.tenant).toEqual({ id: 't1' });
  });

  it('does not admit on a grant set left in the cookie', async () => {
    const auth = await resolveRequestAuth(req);
    expect(auth?.jwt.roles).toEqual([]);
    expect(auth?.jwt.permissions).toEqual([]);
    expect(canManageMessagingPlatforms(auth!.jwt)).toBe(false);
  });
});

describe('identity resolution with the grant set available', () => {
  it('admits on the grant set the api-server returns', async () => {
    mockGetToken.mockImplementation(async () => ({ ...legacyCookie(), roles: [], permissions: [] }));
    mockResolve.mockResolvedValue({ roles: ['tenant_admin'], permissions: [] });
    const auth = await resolveRequestAuth(req);
    expect(canManageMessagingPlatforms(auth!.jwt)).toBe(true);
  });
});
