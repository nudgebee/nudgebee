// #44141 at the gateway: an API key admits what its owner holds and nothing else.
// The session comes from the real createBearerSession and goes through the real
// buildSessionVariables and forwardAction gate. Only the api-server's answer
// (resolveSessionContext) and the signing step are stubbed.
//
// The reported case: an owner whose only access is a custom role granting
// tickets:Read. Before #44141 their key was refused tickets_list (tickets:Read, not open
// to tenant_usage) and admitted ai_memory_list through the tenant_usage marker,
// the opposite of the browser.
jest.mock('next-auth/jwt', () => ({ getToken: jest.fn() }));
jest.mock('@lib/sessionRevocation', () => ({ isSessionRevoked: jest.fn() }));
jest.mock('@lib/sessionContext', () => ({ resolveSessionContext: jest.fn() }));
jest.mock('@lib/UserService', () => ({ getUserAuthByTokenSha256: jest.fn(), updateUserAccountAccessed: jest.fn() }));
jest.mock('@lib/internal', () => ({
  decodeSessionJWT: jest.fn(),
  decrypt: jest.fn(),
  encodeSessionJWT: jest.fn(async (user: any, _claims: any, _exp: number, _iat: number, opts: { usageMarker?: boolean } = {}) => {
    if ((user?.roles ?? []).length === 0 && opts.usageMarker !== false) user.roles.push('tenant_usage');
    return 'signed';
  }),
}));

import { createBearerSession } from '@lib/apiToken';
import { buildSessionVariables, forwardAction } from '@lib/rpcGateway';
import { resolveSessionContext } from '@lib/sessionContext';

const mockResolve = resolveSessionContext as jest.Mock;

const customRoleOnlyOwner = {
  id: 'auth-1',
  status: 'active',
  tenant_id: 't1',
  expires_at: null,
  scopes: null,
  user: { id: 'u1', status: 'active', user_roles: [] },
};

const ownerContext = {
  roles: [],
  accountIds: [],
  readOnlyAccountIds: [],
  namespacedAccountIds: [],
  namespacedReadOnlyAccountIds: [],
  k8sNamespaces: {},
  permissions: ['tickets:Read'],
  customRolesEnabled: true,
  boundGrants: {},
};

async function callWithKey(method: string) {
  const { jwt } = await createBearerSession(customRoleOnlyOwner);
  return forwardAction({
    method,
    params: {},
    sessionVariables: buildSessionVariables(jwt),
    tenantId: 't1',
    userId: 'u1',
    traceparent: '',
    requestId: 'r1',
  });
}

// Past the role/grant gate a call fails later (no upstream in a unit test), so
// "admitted" means it was not refused at the gate.
const refusedAtGate = (r: Awaited<ReturnType<typeof forwardAction>>) =>
  !r.ok && ['forbidden', 'no_tenant_role', 'token_scope_denied'].includes(r.error.kind);

beforeEach(() => {
  jest.clearAllMocks();
  delete process.env.API_KEY_SESSION_FROM_CONTEXT_DISABLED;
  mockResolve.mockResolvedValue(ownerContext);
  // An admitted call goes upstream when a local .env resolves the handler URL;
  // answer it here so the test never reaches the network.
  global.fetch = jest.fn(async () => ({
    ok: true,
    status: 200,
    headers: new Headers({ 'content-type': 'application/json' }),
    text: async () => '{}',
    json: async () => ({}),
  })) as unknown as typeof fetch;
});

const originalFetch = global.fetch;
afterAll(() => {
  global.fetch = originalFetch;
});

describe("API key gate follows the owner's grants (#44141)", () => {
  it('admits what the custom role grants', async () => {
    expect(refusedAtGate(await callWithKey('tickets_list'))).toBe(false);
  });

  it('refuses a tenant_usage action the role does not grant', async () => {
    expect(refusedAtGate(await callWithKey('ai_memory_list'))).toBe(true);
  });

  it('refuses a write the role does not grant', async () => {
    expect(refusedAtGate(await callWithKey('tickets_create'))).toBe(true);
  });

  it('behaves as before #44141 under the kill switch: the grant is refused, the marker admits', async () => {
    process.env.API_KEY_SESSION_FROM_CONTEXT_DISABLED = 'true';
    expect(refusedAtGate(await callWithKey('tickets_list'))).toBe(true);
    expect(refusedAtGate(await callWithKey('ai_memory_list'))).toBe(false);
  });
});
