import React from 'react';
import { render, waitFor } from '@testing-library/react';
import KubernetesPlusMinusLogsGradual from '@components/k8s/details/KubernetesPlusMinusLogsGradual';
import observability from '@api1/observability';

jest.mock('@api1/observability', () => ({ __esModule: true, default: { fetchLogs: jest.fn() } }));
// useTenantBranding calls useSession; the rest of the module (Loader's useBrandingConfig) stays real.
jest.mock('@hooks/useTenantBranding', () => ({
  ...jest.requireActual('@hooks/useTenantBranding'),
  useTenantBranding: () => ({ assistantName: 'Assistant' }),
}));
jest.mock('@ui/Toast', () => {
  const api = { success: jest.fn(), error: jest.fn(), warning: jest.fn() };
  return { toast: api, snackbar: api };
});

/*
 * #43218: '+/- Logs' fetched the surrounding lines without naming the provider, so on a
 * Loki-default cluster switched to ClickHouse it read them from Loki. The row now carries
 * the page's provider override, and the request forwards it as log_provider.
 */

const fetchLogs = observability.fetchLogs as jest.Mock;

const baseQuery = {
  data: { timestamp: String(Date.now() - 60 * 1000), message: 'boom' },
  logQuery: '{"namespaceName": "demo", "podName": "api-0"}',
};

beforeEach(() => {
  fetchLogs.mockReset();
  fetchLogs.mockResolvedValue({ data: { data: { logs_list: { logs: [] } } } });
});

it('forwards the provider override as log_provider', async () => {
  render(<KubernetesPlusMinusLogsGradual accountId='acc-1' query={{ ...baseQuery, providerOverride: 'otel_clickhouse' }} />);

  await waitFor(() => expect(fetchLogs).toHaveBeenCalled());
  expect(fetchLogs).toHaveBeenCalledWith(
    expect.objectContaining({
      account_id: 'acc-1',
      log_provider: 'otel_clickhouse',
      query_request: {
        where: { _and: [{ _binary: { namespace: { _eq: 'demo' } } }, { _binary: { pod: { _eq: 'api-0' } } }] },
      },
    })
  );
});

it('sends no log_provider when the row carries no override', async () => {
  render(<KubernetesPlusMinusLogsGradual accountId='acc-1' query={baseQuery} />);

  await waitFor(() => expect(fetchLogs).toHaveBeenCalled());
  expect(fetchLogs.mock.calls[0][0]).not.toHaveProperty('log_provider');
});
