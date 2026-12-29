// The /api/proxy/relay/[relay] route's endpoint allowlist. The segment is
// interpolated into the upstream fetch URL, so unknown segments must be rejected —
// but every segment the app actually posts to has to survive the gate. Dropping
// `ws` from the allowlist is what broke the pod shell (#36589), and nothing failed
// until a user opened a terminal.
//
// next-auth and the auth route pull in browser ESM that jest can't parse, and none
// of it matters here: every case below is decided before or at the auth step, so
// the modules are stubbed and auth is left failing on purpose. A segment that
// reaches the 401 has passed the allowlist, which is the whole assertion.
jest.mock('next-auth/jwt', () => ({ getToken: jest.fn().mockResolvedValue(null) }));
jest.mock('next-auth/next', () => ({ getServerSession: jest.fn().mockResolvedValue(null) }));
jest.mock('@pages/api/auth/[...nextauth]', () => ({ authOptions: {} }));
jest.mock('@lib/internal', () => ({ decrypt: jest.fn(), decodeSessionJWT: jest.fn() }));
jest.mock('@lib/HttpService', () => ({ queryGraphQL: jest.fn() }));
jest.mock('@lib/accountAccess', () => ({ hasAccountAccess: jest.fn().mockResolvedValue(true) }));

import handler from '@pages/api/proxy/relay/[relay]';
import type { NextApiRequest, NextApiResponse } from 'next';

function mockRes() {
  const res: Record<string, unknown> = {};
  res.statusCode = 200;
  res.status = jest.fn((code: number) => {
    res.statusCode = code;
    return res;
  });
  res.json = jest.fn((body: unknown) => {
    res.body = body;
    return res;
  });
  // The handler chains off setHeader on the success path
  // (`res.status(200).setHeader(...).setHeader(...).json(...)`), so the mock has to
  // return the response rather than undefined.
  res.setHeader = jest.fn().mockReturnValue(res);
  return res as unknown as NextApiResponse & { statusCode: number; body: any };
}

async function call(relay: unknown) {
  const res = mockRes();
  await handler({ method: 'POST', query: { relay }, headers: {}, body: {} } as unknown as NextApiRequest, res);
  return res;
}

describe('/api/proxy/relay/[relay] allowlist', () => {
  // The segment every relay caller in the app posts to: XtermTerminal.jsx sends `/ws`
  // for all four of start/exec/read/close.
  it.each(['ws'])('lets through the %s segment the app posts to', async (relay) => {
    const res = await call(relay);
    expect(res.body).not.toEqual(expect.objectContaining({ error: 'invalid_relay_endpoint' }));
    expect(res.statusCode).toBe(401);
  });

  // `request` and `grafana` forwarded any agent action for any role (finding 11).
  it.each([['request'], ['grafana'], ['register'], ['../secret'], [''], [undefined]])('rejects the %s segment', async (relay) => {
    const res = await call(relay);
    expect(res.statusCode).toBe(400);
    expect(res.body.error).toBe('invalid_relay_endpoint');
  });
});

// The relay reaches the cluster directly (pod shell, kubectl) with no RPC action to match
// a key scope against, so a scoped API key must be refused before any account check.
describe('/api/proxy/relay/[relay] scoped API keys', () => {
  const internal = jest.requireMock('@lib/internal') as { decrypt: jest.Mock; decodeSessionJWT: jest.Mock };
  const accountAccess = jest.requireMock('@lib/accountAccess') as { hasAccountAccess: jest.Mock };

  async function callWithBearer(payload: Record<string, unknown>) {
    internal.decrypt.mockResolvedValue('session-jwt');
    internal.decodeSessionJWT.mockResolvedValue({ payload: { user_id: 'u1', tenant_id: 't1', ...payload } });
    accountAccess.hasAccountAccess.mockClear();
    const res = mockRes();
    await handler(
      {
        method: 'POST',
        query: { relay: 'ws' },
        headers: { authorization: 'Bearer enc' },
        body: { account_id: 'a1' },
      } as unknown as NextApiRequest,
      res
    );
    return res;
  }

  it('refuses a scoped key with 403 before checking account access', async () => {
    const res = await callWithBearer({ token_scopes: ['k8s:Read'] });
    expect(res.statusCode).toBe(403);
    expect(res.body.error).toBe('token_scope_denied');
    expect(accountAccess.hasAccountAccess).not.toHaveBeenCalled();
  });

  it('lets a full-access key through to the account check', async () => {
    await callWithBearer({});
    expect(accountAccess.hasAccountAccess).toHaveBeenCalled();
  });
});

// The pod shell runs any command in the pod, so every ws action needs write access
// to the account, not read (#43742). The UI hides the terminal from read-only users;
// this is the server-side check that matches it.
describe('/api/proxy/relay/[relay] pod shell needs write access', () => {
  const internal = jest.requireMock('@lib/internal') as { decrypt: jest.Mock; decodeSessionJWT: jest.Mock };
  const accountAccess = jest.requireMock('@lib/accountAccess') as { hasAccountAccess: jest.Mock };
  const fetchMock = jest.fn();
  const realFetch = global.fetch;

  beforeEach(() => {
    internal.decrypt.mockResolvedValue('session-jwt');
    internal.decodeSessionJWT.mockResolvedValue({ payload: { user_id: 'u1', tenant_id: 't1' } });
    // validate_access as it answers a read-only account role: read yes, update no.
    accountAccess.hasAccountAccess.mockReset();
    accountAccess.hasAccountAccess.mockImplementation(
      async (_userId: string, _tenantId: string, _accountId: string, _traceParent: string, permission: string = 'read') => permission === 'read'
    );
    fetchMock.mockReset();
    global.fetch = fetchMock as unknown as typeof fetch;
  });

  afterAll(() => {
    global.fetch = realFetch;
  });

  async function callWs(body: Record<string, unknown>) {
    const res = mockRes();
    await handler({ method: 'POST', query: { relay: 'ws' }, headers: { authorization: 'Bearer enc' }, body } as unknown as NextApiRequest, res);
    return res;
  }

  // The four actions XtermTerminal.jsx sends.
  it.each([
    { account_id: 'a1', action: 'start', namespace: 'ns', name: 'pod' },
    { account_id: 'a1', action: 'exec', session_id: 's1', command: 'env\r' },
    { account_id: 'a1', action: 'read', session_id: 's1' },
    { account_id: 'a1', action: 'close', session_id: 's1' },
  ])('refuses a read-only user with 403 on $action and never reaches the relay', async (body) => {
    const res = await callWs(body);
    expect(accountAccess.hasAccountAccess).toHaveBeenCalledWith('u1', 't1', 'a1', expect.any(String), 'update');
    expect(res.statusCode).toBe(403);
    expect(res.body.error).toBe('forbidden');
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('forwards to the relay for a user with write access', async () => {
    accountAccess.hasAccountAccess.mockResolvedValue(true);
    fetchMock.mockResolvedValue({ ok: true, status: 200, json: async () => ({ session_id: 's1' }) });
    const res = await callWs({ account_id: 'a1', action: 'start', namespace: 'ns', name: 'pod' });
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock.mock.calls[0][0]).toMatch(/\/ws$/);
    expect(res.statusCode).toBe(200);
    expect(res.body).toEqual({ session_id: 's1' });
  });
});
