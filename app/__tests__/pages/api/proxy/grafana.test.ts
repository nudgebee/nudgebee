// The /api/proxy/grafana/[...grafana] route forwards to the relay with the relay
// secret attached, and only the first segment (the account) is access-checked.
// Next.js decodes each segment once, so an encoded `/` or `..` inside a segment
// must not let the forwarded path leave the relay's /grafana/ routes (#43931).
jest.mock('next-auth/next', () => ({ getServerSession: jest.fn().mockResolvedValue({ user: { id: 'u1' } }) }));
jest.mock('@pages/api/auth/[...nextauth]', () => ({ authOptions: {} }));
jest.mock('@lib/sessionCookie', () => ({
  readSessionToken: jest.fn().mockResolvedValue({ sub: 'u1', tenant: { id: 't1' }, idToken: 'id-token' }),
}));
jest.mock('@lib/accountAccess', () => ({ hasAccountAccess: jest.fn().mockResolvedValue(true) }));

import handler from '@pages/api/proxy/grafana/[...grafana]';
import { hasAccountAccess } from '@lib/accountAccess';
import type { NextApiRequest, NextApiResponse } from 'next';

const RELAY = 'http://relay.test:52832';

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
  res.send = jest.fn((body: unknown) => {
    res.body = body;
    return res;
  });
  res.setHeader = jest.fn().mockReturnValue(res);
  return res as unknown as NextApiResponse & { statusCode: number; body: any };
}

// segments are what Next.js hands the route: already decoded once.
async function call(segments: string[], method = 'GET', headers: Record<string, string> = {}) {
  const res = mockRes();
  await handler({ method, query: { grafana: segments }, headers, body: { account_id: 'victim' } } as unknown as NextApiRequest, res);
  return res;
}

const accessMock = hasAccountAccess as jest.Mock;

describe('/api/proxy/grafana path handling', () => {
  const fetchMock = jest.fn();
  const savedEnv = { ...process.env };

  beforeEach(() => {
    process.env.RELAY_SERVER_ENDPOINT = RELAY;
    process.env.RELAY_SERVER_SECRET_KEY = 'relay-secret';
    fetchMock.mockReset();
    accessMock.mockReset();
    accessMock.mockResolvedValue(true);
    fetchMock.mockResolvedValue({
      ok: true,
      status: 200,
      headers: new Headers({ 'content-type': 'application/json' }),
      json: async () => ({ ok: true }),
    });
    global.fetch = fetchMock as unknown as typeof fetch;
  });

  afterAll(() => {
    process.env = savedEnv;
  });

  it('forwards an ordinary Grafana path under /grafana/', async () => {
    const res = await call(['gr-acct1', 'api', 'dashboards', 'uid', 'abc.def']);
    expect(res.statusCode).toBe(200);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const url = new URL(fetchMock.mock.calls[0][0]);
    expect(url.pathname.startsWith('/grafana/')).toBe(true);
  });

  it.each([
    ['decoded slashes and dot-segments', ['gr-acct1', '../../../proxy/config/push']],
    ['a plain dot-dot segment', ['gr-acct1', '..', '..', '..', 'proxy', 'config', 'push']],
    ['percent-encoded dots', ['gr-acct1', '%2e%2e', '%2E%2E', '%2e%2e', 'proxy', 'config', 'test']],
    ['a single dot segment', ['gr-acct1', '.', 'api']],
    ['a backslash', ['gr-acct1', '..\\..\\debug']],
    ['a slash in the account segment', ['gr-acct1/../..', 'proxy', 'resync-inventory']],
    ['a decoded question mark', ['gr-acct1', 'api', 'datasources', 'uid', 'prom?', 'resources', 'api', 'v1', 'series']],
    ['a decoded hash', ['gr-acct1', 'api', 'datasources', 'uid', 'prom#', 'resources', 'api', 'v1', 'series']],
  ])('refuses %s without calling the relay', async (_name, segments) => {
    const res = await call(segments, 'POST');
    expect(res.statusCode).toBe(400);
    expect(res.body.error).toBe('invalid_path');
    expect(fetchMock).not.toHaveBeenCalled();
  });
});

describe('/api/proxy/grafana client headers', () => {
  const fetchMock = jest.fn();

  beforeEach(() => {
    process.env.RELAY_SERVER_ENDPOINT = RELAY;
    process.env.RELAY_SERVER_SECRET_KEY = 'relay-secret';
    fetchMock.mockReset();
    fetchMock.mockResolvedValue({
      ok: true,
      status: 200,
      headers: new Headers({ 'content-type': 'application/json' }),
      json: async () => ({ ok: true }),
    });
    global.fetch = fetchMock as unknown as typeof fetch;
    accessMock.mockReset();
    accessMock.mockResolvedValue(true);
  });

  it('forwards Grafana request headers and drops ones the relay acts on', async () => {
    await call(['gr-acct1', 'api', 'dashboards', 'uid', 'abc'], 'GET', {
      'x-grafana-org-id': '1',
      'x-dashboard-uid': 'abc',
      'x-nb-agent-type': 'proxy',
      'x-nb-datasource-id': 'ds-other',
      'x-nb-account-id': 'acct-other',
      'x-tenant-id': 't-other',
      'x-user-id': 'u-other',
      'x-secret-key': 'guess',
      'x-forwarded-for': '10.0.0.1',
    });
    const sent = new Headers(fetchMock.mock.calls[0][1].headers);
    expect(sent.get('x-grafana-org-id')).toBe('1');
    expect(sent.get('x-dashboard-uid')).toBe('abc');
    expect(sent.get('x-nb-agent-type')).toBeNull();
    expect(sent.get('x-nb-datasource-id')).toBeNull();
    expect(sent.get('x-forwarded-for')).toBeNull();
    expect(sent.get('x-nb-account-id')).toBe('acct1');
    expect(sent.get('x-tenant-id')).toBe('t1');
    expect(sent.get('x-user-id')).toBe('u1');
    expect(sent.get('x-secret-key')).toBe('relay-secret');
  });
});

describe('/api/proxy/grafana access level', () => {
  beforeEach(() => {
    process.env.RELAY_SERVER_ENDPOINT = RELAY;
    process.env.RELAY_SERVER_SECRET_KEY = 'relay-secret';
    global.fetch = jest.fn().mockResolvedValue({
      ok: true,
      status: 200,
      headers: new Headers({ 'content-type': 'application/json' }),
      json: async () => ({ ok: true }),
    }) as unknown as typeof fetch;
    accessMock.mockReset();
  });

  it.each([
    ['GET', ['gr-acct1', 'api', 'datasources'], 'read'],
    ['POST', ['gr-acct1', 'api', 'ds', 'query'], 'read'],
    ['POST', ['gr-acct1', 'api', 'datasources', 'uid', 'prom', 'resources', 'api', 'v1', 'series'], 'read'],
    ['POST', ['gr-acct1', 'api', 'datasources', 'uid', 'loki', 'resources', 'loki', 'api', 'v1', 'label', 'app', 'values'], 'read'],
    ['POST', ['gr-acct1', 'api', 'datasources', 'uid', 'am', 'resources', 'api', 'v2', 'silences'], 'update'],
    ['POST', ['gr-acct1', 'api', 'dashboards', 'db'], 'update'],
    ['PUT', ['gr-acct1', 'api', 'datasources', 'uid', 'prom'], 'update'],
    ['DELETE', ['gr-acct1', 'api', 'datasources', 'uid', 'prom'], 'update'],
    ['POST', ['gr-acct1', 'api', 'datasources', 'proxy', 'uid', 'prom', 'api', 'v1', 'admin', 'tsdb', 'delete_series'], 'update'],
  ])('%s %j asks for %s access', async (method, segments, permission) => {
    accessMock.mockResolvedValue(true);
    await call(segments as string[], method as string);
    expect(accessMock).toHaveBeenCalledWith('u1', 't1', 'acct1', expect.any(String), permission);
  });

  it('refuses a write from a user without write access, without calling the relay', async () => {
    accessMock.mockImplementation(async (_u, _t, _a, _tp, permission) => permission === 'read');
    const res = await call(['gr-acct1', 'api', 'datasources', 'uid', 'prom'], 'PUT');
    expect(res.statusCode).toBe(403);
    expect(global.fetch).not.toHaveBeenCalled();
  });
});
