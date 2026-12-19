import type { NextApiRequest, NextApiResponse } from 'next';

jest.mock('@lib/sessionToken', () => ({ resolveRequestAuth: jest.fn() }));
jest.mock('@lib/rpcGateway', () => ({ tryBypassGraphQL: jest.fn() }));
jest.mock('@lib/integrationState', () => ({ decodeIdentityState: jest.fn(), encodeIdentityState: jest.fn() }));
jest.mock('@utils/apiUtils', () => ({
  ...jest.requireActual('@utils/apiUtils'),
  generateGithubAppJwt: jest.fn(() => 'app-jwt'),
}));

import handler from '../callback';
import { resolveRequestAuth } from '@lib/sessionToken';
import { tryBypassGraphQL } from '@lib/rpcGateway';
import { decodeIdentityState, encodeIdentityState } from '@lib/integrationState';

const TENANT = 'tenant-a';

function mockRes() {
  const res: Partial<NextApiResponse> & { body?: unknown; html?: string; location?: string; statusCode?: number } = {};
  res.status = jest.fn((code: number) => {
    res.statusCode = code;
    return res as NextApiResponse;
  });
  res.json = jest.fn((body: unknown) => {
    res.body = body;
    return res as NextApiResponse;
  });
  res.setHeader = jest.fn(() => res as NextApiResponse);
  res.send = jest.fn((html: string) => {
    res.html = html;
    return res as NextApiResponse;
  });
  res.redirect = jest.fn((url: string) => {
    res.location = url;
    return res as NextApiResponse;
  }) as unknown as NextApiResponse['redirect'];
  return res;
}

function req(query: Record<string, string>): NextApiRequest {
  return { query, headers: { host: 'app.example.com', 'x-forwarded-proto': 'https' } } as unknown as NextApiRequest;
}

type FetchCall = [string, RequestInit | undefined];
const fetchMock = jest.fn();

beforeEach(() => {
  jest.clearAllMocks();
  process.env.GITHUB_APP_CLIENT_ID = 'Iv1.client';
  process.env.GITHUB_APP_CLIENT_SECRET = 'client-secret';
  global.fetch = fetchMock as unknown as typeof fetch;
  (resolveRequestAuth as jest.Mock).mockResolvedValue({ jwt: { tenant: { id: TENANT }, email: 'u@example.com' }, token: 't' });
  (encodeIdentityState as jest.Mock).mockResolvedValue('signed-with-installation');
  fetchMock.mockImplementation(async (url: string) => {
    if (url === 'https://github.com/login/oauth/access_token') {
      return { ok: true, status: 200, json: async () => ({ access_token: 'ghu_user' }) };
    }
    if (url.startsWith('https://api.github.com/app/installations/')) {
      const id = Number(url.split('/').pop());
      return { ok: true, status: 200, json: async () => ({ id, account: { login: 'acme' } }) };
    }
    return { ok: true, status: 204, json: async () => ({}) };
  });
});

describe('GitHub App callback', () => {
  it('refuses a state that is missing or signed for another tenant', async () => {
    (decodeIdentityState as jest.Mock).mockResolvedValue({ tenant_id: 'tenant-b', user_email: 'x' });
    const res = mockRes();
    await handler(req({ installation_id: '7', state: 's' }), res as NextApiResponse);
    expect(res.statusCode).toBe(400);
    expect(tryBypassGraphQL).not.toHaveBeenCalled();
  });

  it('sends the user from the setup URL to authorize, carrying the installation in signed state', async () => {
    (decodeIdentityState as jest.Mock).mockResolvedValue({ tenant_id: TENANT, user_email: 'u@example.com' });
    const res = mockRes();
    await handler(req({ installation_id: '7', setup_action: 'install', state: 's' }), res as NextApiResponse);

    expect(encodeIdentityState).toHaveBeenCalledWith({ tenant_id: TENANT, user_email: 'u@example.com', installation_id: '7' });
    const location = new URL(res.location as string);
    expect(location.origin + location.pathname).toBe('https://github.com/login/oauth/authorize');
    expect(location.searchParams.get('client_id')).toBe('Iv1.client');
    expect(location.searchParams.get('redirect_uri')).toBe('https://app.example.com/api/integrations/github/callback');
    expect(location.searchParams.get('state')).toBe('signed-with-installation');
    expect(tryBypassGraphQL).not.toHaveBeenCalled();
  });

  it('links the signed installation with the user token, ignoring an edited installation_id, then revokes the token', async () => {
    (decodeIdentityState as jest.Mock).mockResolvedValue({ tenant_id: TENANT, user_email: 'u@example.com', installation_id: '7' });
    (tryBypassGraphQL as jest.Mock).mockResolvedValue({
      handled: true,
      status: 200,
      body: { data: { ticket_integration_create_config: { id: 'int-1' } } },
    });
    const res = mockRes();
    await handler(req({ code: 'c0de', installation_id: '999', state: 's' }), res as NextApiResponse);

    const call = (tryBypassGraphQL as jest.Mock).mock.calls[0][0];
    expect(call.variables.githubUserToken).toBe('ghu_user');
    expect(call.variables.object).toMatchObject({ password: '7', auth_type: 'application', tool: 'github' });
    expect(call.query).toContain('github_user_token: $githubUserToken');
    expect(res.html).toContain('GITHUB_AUTH_SUCCESS');
    const revoke = (fetchMock.mock.calls as FetchCall[]).find(([url]) => url === 'https://api.github.com/applications/Iv1.client/token');
    expect(revoke?.[1]?.method).toBe('DELETE');
  });

  it('tells the user when ticket-server refuses the installation, and still revokes the token', async () => {
    (decodeIdentityState as jest.Mock).mockResolvedValue({ tenant_id: TENANT, user_email: 'u@example.com', installation_id: '7' });
    (tryBypassGraphQL as jest.Mock).mockResolvedValue({
      handled: true,
      status: 200,
      body: { data: { ticket_integration_create_config: null }, errors: [{ message: 'no access', extensions: { upstream: { status: 403 } } }] },
    });
    const res = mockRes();
    await handler(req({ code: 'c0de', state: 's' }), res as NextApiResponse);

    expect(res.html).toContain('github_installation_not_accessible');
    expect((fetchMock.mock.calls as FetchCall[]).some(([url]) => url === 'https://api.github.com/applications/Iv1.client/token')).toBe(true);
  });

  it('refuses to connect when the OAuth client is not configured', async () => {
    delete process.env.GITHUB_APP_CLIENT_SECRET;
    (decodeIdentityState as jest.Mock).mockResolvedValue({ tenant_id: TENANT, user_email: 'u@example.com' });
    const res = mockRes();
    await handler(req({ installation_id: '7', state: 's' }), res as NextApiResponse);

    expect(res.html).toContain('github_app_oauth_not_configured');
    expect(res.redirect).not.toHaveBeenCalled();
    expect(tryBypassGraphQL).not.toHaveBeenCalled();
  });

  it('explains an install that is waiting for an org owner', async () => {
    (decodeIdentityState as jest.Mock).mockResolvedValue({ tenant_id: TENANT, user_email: 'u@example.com' });
    const res = mockRes();
    await handler(req({ setup_action: 'request', state: 's' }), res as NextApiResponse);

    expect(res.html).toContain('github_install_pending_approval');
  });

  it('reports a cancelled authorize instead of sending the user back to it', async () => {
    (decodeIdentityState as jest.Mock).mockResolvedValue({ tenant_id: TENANT, user_email: 'u@example.com', installation_id: '7' });
    const res = mockRes();
    await handler(req({ error: 'access_denied', state: 's' }), res as NextApiResponse);

    expect(res.html).toContain('GITHUB_AUTH_ERROR');
    expect(res.redirect).not.toHaveBeenCalled();
    expect(fetchMock).not.toHaveBeenCalled();
  });
});
