jest.mock('next-auth/jwt', () => ({ getToken: jest.fn() }));
jest.mock('@lib/internal', () => ({ decodeSessionJWT: jest.fn(), decrypt: jest.fn() }));
jest.mock('@lib/sessionRevocation', () => ({ isSessionRevoked: jest.fn() }));
jest.mock('@lib/clientErrorReporter', () => ({ reportClientError: jest.fn() }));
jest.mock('@lib/auth', () => ({ hasWriteAccess: () => true }));
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn() } }));
jest.mock('@shared/format/Datetime', () => ({ __esModule: true, default: () => null }));

import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import type { InternalAxiosRequestConfig } from 'axios';
import type { JWT } from 'next-auth/jwt';
import { getClient } from '@lib/HttpService';
import { tryBypassGraphQL } from '@lib/rpcGateway';
import { toast } from '@ui/Toast';
import { ScanRefreshButton } from '../ScanRefreshButton';

const jwt = { roles: ['tenant_admin'], tenant: { id: 't1' }, id: 'u1' } as unknown as JWT;
const traceparent = '00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01';

function upstreamAnswers(status: number, body: unknown) {
  global.fetch = jest.fn(async () => ({
    ok: status < 400,
    status,
    headers: new Headers({ 'content-type': 'application/json; charset=utf-8' }),
    text: async () => JSON.stringify(body),
  })) as unknown as typeof fetch;
}

// Stands in for the browser's POST to /api/graphql, so the gateway and
// queryGraphQL both run for real: that is where a refusal stops being a rejection.
async function postToGateway(config: InternalAxiosRequestConfig) {
  const { query, variables } = JSON.parse(config.data);
  const result = await tryBypassGraphQL({ query, variables, jwt, traceparent, requestId: 'r1' });
  if (!result.handled) throw new Error(`gateway did not handle the request: ${result.reason}`);
  return { data: result.body, status: result.status, statusText: 'OK', headers: {}, config };
}

function clickRefresh(accountId = 'account-1') {
  render(<ScanRefreshButton accountId={accountId} jobName='krr_scan' idPrefix='rs' />);
  fireEvent.click(screen.getByTestId('rs-trigger-scan'));
}

describe('ScanRefreshButton', () => {
  const originalFetch = global.fetch;
  const originalAdapter = getClient().defaults.adapter;

  beforeEach(() => {
    jest.clearAllMocks();
    process.env.SERVICE_API_SERVER_URL = 'http://api-server';
    getClient().defaults.adapter = postToGateway;
  });

  afterEach(() => {
    global.fetch = originalFetch;
    getClient().defaults.adapter = originalAdapter;
  });

  it('confirms a scan the server accepted', async () => {
    upstreamAnswers(200, { data: [] });
    clickRefresh();
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith('Scan triggered. New data will appear shortly.'));
    expect(toast.error).not.toHaveBeenCalled();
  });

  it('shows the reason the server refused the scan, with no retry advice', async () => {
    const reason = 'account is not an active Kubernetes account with a connected agent';
    upstreamAnswers(400, { message: reason });
    clickRefresh();
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith('Scan not started', { description: reason }));
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('keeps a server failure generic and offers a retry', async () => {
    upstreamAnswers(500, { message: 'internal server error' });
    clickRefresh();
    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith('Scan not started', { description: 'Service is temporarily unavailable. Please retry.' })
    );
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('does not claim success when the request gets no answer', async () => {
    jest.spyOn(console, 'error').mockImplementation(() => undefined);
    getClient().defaults.adapter = async (config) => {
      throw Object.assign(new Error('Network Error'), { code: 'ERR_NETWORK', request: {}, config });
    };
    clickRefresh();
    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith('Scan not started', { description: 'Could not reach the server. Please try again.' })
    );
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('treats a 5xx from in front of the gateway as a server failure', async () => {
    jest.spyOn(console, 'error').mockImplementation(() => undefined);
    getClient().defaults.adapter = async (config) => {
      throw Object.assign(new Error('Bad Gateway'), { response: { status: 502, data: '<html>Bad Gateway</html>' }, config });
    };
    clickRefresh();
    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith('Scan not started', { description: 'Service is temporarily unavailable. Please retry.' })
    );
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('lets the button be pressed again after a refusal', async () => {
    upstreamAnswers(400, { message: 'refused' });
    clickRefresh();
    await waitFor(() => expect(toast.error).toHaveBeenCalled());
    await waitFor(() => expect(screen.getByTestId('rs-trigger-scan')).not.toBeDisabled());
  });

  it('still reports success on the demo account, which never calls the server', async () => {
    global.fetch = jest.fn() as unknown as typeof fetch;
    clickRefresh('demo');
    await waitFor(() => expect(toast.success).toHaveBeenCalled());
    expect(global.fetch).not.toHaveBeenCalled();
  });

  it('lets a status line note the current scan before this one is queued', async () => {
    const order: string[] = [];
    global.fetch = jest.fn(async () => {
      order.push('queue');
      return { ok: true, status: 200, headers: new Headers({ 'content-type': 'application/json' }), text: async () => JSON.stringify({ data: [] }) };
    }) as unknown as typeof fetch;
    const beforeQueue = jest.fn(async () => {
      order.push('before');
    });
    const onQueued = jest.fn(() => order.push('queued'));

    render(<ScanRefreshButton accountId='account-1' jobName='krr_scan' idPrefix='rs' beforeQueue={beforeQueue} onQueued={onQueued} />);
    fireEvent.click(screen.getByTestId('rs-trigger-scan'));

    await waitFor(() => expect(onQueued).toHaveBeenCalled());
    expect(order).toEqual(['before', 'queue', 'queued']);
  });
});
