// The ticket attachment proxy streams bytes outside forwardAction, so it carries
// its own copy of the role-or-grant gate. A custom-role holder must pass on the
// action's grant like every other ticket action; ticket-server re-checks the
// account the ticket belongs to.
//
// rpcGateway pulls in jose (browser ESM jest can't parse), so the module is
// stubbed and the gate's inputs are driven directly.
const authenticateRequest = jest.fn();
const buildSessionVariables = jest.fn();
const actionHasCustomGrant = jest.fn();
jest.mock('@lib/rpcGateway', () => ({
  authenticateRequest: (req: unknown) => authenticateRequest(req),
  buildSessionVariables: (jwt: unknown) => buildSessionVariables(jwt),
  actionHasCustomGrant: (route: unknown, perms: unknown) => actionHasCustomGrant(route, perms),
  actionAllowedByTokenScopes: () => true,
}));

import handler from '@pages/api/tickets/attachment';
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
  res.setHeader = jest.fn();
  return res as unknown as NextApiResponse & { statusCode: number; body: any };
}

const query = { account_id: 'acctA', integration_id: 'i1', source: 'jira', ticket_id: 'T-1', attachment_id: 'a1' };

async function call() {
  const res = mockRes();
  await handler({ method: 'GET', query } as unknown as NextApiRequest, res);
  return res;
}

beforeEach(() => {
  jest.clearAllMocks();
  process.env.TICKET_SERVICE_URL = 'http://ticket-server';
  authenticateRequest.mockResolvedValue({ jwt: {}, token: 'tok' });
  global.fetch = jest.fn().mockResolvedValue({ ok: false, status: 404, body: null }) as unknown as typeof fetch;
});

describe('/api/tickets/attachment gate', () => {
  it('refuses a caller with neither an admitted role nor a grant', async () => {
    buildSessionVariables.mockReturnValue({ role: '', allowed_roles: [], permissions: [], user_id: 'u', tenant_id: 't' });
    actionHasCustomGrant.mockReturnValue(false);

    expect((await call()).statusCode).toBe(403);
    expect(global.fetch).not.toHaveBeenCalled();
  });

  it('forwards a custom-role holder whose grant admits the action', async () => {
    buildSessionVariables.mockReturnValue({ role: '', allowed_roles: [], permissions: ['scoped:tickets:Read'], user_id: 'u', tenant_id: 't' });
    actionHasCustomGrant.mockReturnValue(true);

    const res = await call();

    expect(actionHasCustomGrant).toHaveBeenCalledWith(expect.anything(), ['scoped:tickets:Read']);
    expect(global.fetch).toHaveBeenCalledTimes(1);
    expect(res.statusCode).toBe(404); // the upstream's answer, not the gate's
  });
});
