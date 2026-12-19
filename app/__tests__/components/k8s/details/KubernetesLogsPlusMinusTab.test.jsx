import React from 'react';
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import KubernetesLogs from '@components/k8s/details/KubernetesLogs';
import { useData } from '@context/DataContext';
import apiAccount from '@api1/account';
import observability from '@api1/observability';
import cache from '@lib/cache';
import { logsProviderCacheKey } from '@utils/providerCacheKeys';

/*
 * #43218: the '+/- Logs' tab was added once the provider was Loki and never removed, and
 * the surrounding lines it fetched never named the provider, so after switching a
 * Loki-default cluster to ClickHouse it read them from Loki. The tab now shows only while
 * the active provider is Loki, and each row carries the provider override the fetch must
 * forward (so a ClickHouse-default cluster switched to Loki reads Loki, not its default).
 */

// One router object for every render: the query-init effect depends on router.query, so
// a fresh `{}` per render re-seeds the query on each render and never settles.
const mockRouter = {
  push: jest.fn(),
  replace: jest.fn(),
  pathname: '/',
  query: {},
  asPath: '/',
  route: '/',
  isReady: true,
  prefetch: jest.fn().mockResolvedValue(null),
};
jest.mock('next/router', () => ({
  useRouter: () => mockRouter,
}));

// KubernetesLogs pulls in useTenantBranding, which calls useSession at render.
jest.mock('next-auth/react', () => ({
  useSession: () => ({ data: null, status: 'unauthenticated' }),
}));

jest.mock('@shared/buttons/DownloadButton', () => ({
  __esModule: true,
  default: () => null,
}));

jest.mock('@shared/icons/CloudIcon', () => ({
  __esModule: true,
  default: () => null,
}));

// The real menu's MUI Popover re-measures its anchor forever under jsdom. The trigger
// and one button per item are all the provider switch needs.
jest.mock('@ui/DropdownMenu', () => ({
  DropdownMenu: ({ trigger, items = [] }) => (
    <div>
      {trigger}
      {items.map((item) => (
        <button key={item.id} id={item.id} type='button' onClick={() => item.onSelect?.()}>
          {item.label}
        </button>
      ))}
    </div>
  ),
}));

jest.mock('@context/DataContext', () => ({
  useData: jest.fn(),
}));

jest.mock('@context/NubiGlobalChatContext', () => ({
  useNubiGlobalChat: () => ({ openWithContext: jest.fn() }),
}));

jest.mock('@api1/account', () => ({
  __esModule: true,
  default: {
    getDefaultProvider: jest.fn(),
  },
}));

jest.mock('@api1/tickets', () => ({
  __esModule: true,
  default: {
    listTicketsSummary: jest.fn(),
  },
}));

jest.mock('@api1/observability', () => ({
  __esModule: true,
  default: {
    fetchLogs: jest.fn(),
    fetchLogLabels: jest.fn(),
  },
}));

// Stands in for the table: shows which expandable tabs it was handed, and the provider
// override on the first row's drilldown query (what '+/- Logs' forwards).
jest.mock('@components/k8s/common/KubernetesTable', () => ({
  __esModule: true,
  default: ({ data, expandable }) => (
    <div data-testid='logs-table-stub'>
      <span data-testid='row-count'>{data.length}</span>
      <span data-testid='tab-texts'>{(expandable?.tabs || []).map((tab) => tab.text).join('|')}</span>
      <span data-testid='provider-override'>{data?.[0]?.[0]?.drilldownQuery?.providerOverride ?? 'none'}</span>
    </div>
  ),
}));

const ticketsApi = jest.requireMock('@api1/tickets').default;

const LOG_ROW = {
  timestamp: String(Date.now() - 60 * 1000),
  message: 'GET /healthz 500',
  severity: 'error',
  labels: { namespace: 'demo', pod: 'api-0' },
};

const WITH_PLUS_MINUS = /^Log Details\|\+\/- Logs$/;
const DETAILS_ONLY = /^Log Details$/;

const providerResponse = (provider, others = []) => ({
  data: {
    data: {
      observability_get_default_provider: {
        provider,
        available_providers: [provider, ...others].map((p) => ({ provider: p })),
      },
    },
    errors: null,
  },
});

// A fresh account per test: the page caches the provider per account for an hour.
let accountSeq = 0;
const renderLogs = (props = {}) => {
  accountSeq += 1;
  const accountId = `plus-minus-acc-${accountSeq}`;
  const utils = render(
    <KubernetesLogs
      accountId={accountId}
      showQueryTextBox={false}
      showDateFilter={false}
      showPolling={false}
      dateTime={{ startTime: Date.now() - 3600 * 1000, endTime: Date.now() }}
      queryFromProps={JSON.stringify({ namespaceName: 'demo', podName: 'api-0' })}
      {...props}
    />
  );
  return { ...utils, accountId };
};

const waitForRows = async () => {
  await waitFor(() => expect(screen.getByTestId('row-count')).toHaveTextContent('1'));
};

const lastFetchLogsRequest = () => observability.fetchLogs.mock.calls[observability.fetchLogs.mock.calls.length - 1][0];

const switchProviderTo = async (container, provider) => {
  await waitFor(() => expect(container.querySelector('#log-provider-switcher')).toBeInTheDocument());
  fireEvent.click(container.querySelector('#log-provider-switcher'));
  await waitFor(() => expect(document.getElementById(`log-provider-option-${provider}`)).toBeInTheDocument());
  await act(async () => {
    fireEvent.click(document.getElementById(`log-provider-option-${provider}`));
  });
};

describe('KubernetesLogs +/- Logs tab (#43218)', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    useData.mockReturnValue({
      selectedCluster: {
        agent: { connection_status: { logsConnectionProvider: 'loki' } },
        cloud_account_attrs: [],
      },
    });
    ticketsApi.listTicketsSummary.mockResolvedValue({ data: { tickets: [] } });
    observability.fetchLogs.mockResolvedValue({
      data: { data: { logs_list: { logs: [LOG_ROW] } } },
      error: null,
    });
    observability.fetchLogLabels.mockResolvedValue({ data: { data: { logs_list_labels: [] } }, error: null });
  });

  it('drops the tab after switching a Loki-default cluster to ClickHouse', async () => {
    apiAccount.getDefaultProvider.mockResolvedValue(providerResponse('loki', ['otel_clickhouse']));
    const { container } = renderLogs();

    await waitForRows();
    expect(screen.getByTestId('tab-texts')).toHaveTextContent(WITH_PLUS_MINUS);
    expect(screen.getByTestId('provider-override')).toHaveTextContent('none');

    await switchProviderTo(container, 'otel_clickhouse');
    await waitFor(() => expect(lastFetchLogsRequest().log_provider).toBe('otel_clickhouse'));
    await waitForRows();
    await waitFor(() => expect(screen.getByTestId('tab-texts')).toHaveTextContent(DETAILS_ONLY));
  });

  it('drops the tab for a provider it cannot serve, and brings it back once on return to Loki', async () => {
    apiAccount.getDefaultProvider.mockResolvedValue(providerResponse('loki', ['signoz']));
    const { container } = renderLogs();

    await waitForRows();
    expect(screen.getByTestId('tab-texts')).toHaveTextContent(WITH_PLUS_MINUS);

    await switchProviderTo(container, 'signoz');
    await waitFor(() => expect(lastFetchLogsRequest().log_provider).toBe('signoz'));
    await waitForRows();
    await waitFor(() => expect(screen.getByTestId('tab-texts')).toHaveTextContent(DETAILS_ONLY));

    observability.fetchLogs.mockClear();
    await switchProviderTo(container, 'loki');
    await waitFor(() => expect(observability.fetchLogs).toHaveBeenCalled());
    expect(lastFetchLogsRequest()).not.toHaveProperty('log_provider');
    await waitForRows();
    await waitFor(() => expect(screen.getByTestId('tab-texts')).toHaveTextContent(WITH_PLUS_MINUS));
  });

  it('hides the tab on a ClickHouse-default cluster', async () => {
    apiAccount.getDefaultProvider.mockResolvedValue(providerResponse('otel_clickhouse', ['loki']));
    renderLogs();

    await waitForRows();
    await waitFor(() => expect(screen.getByTestId('tab-texts')).toHaveTextContent(DETAILS_ONLY));
    expect(lastFetchLogsRequest()).not.toHaveProperty('log_provider');
  });

  it('shows the tab after a ClickHouse-default cluster switches to Loki, and forwards loki to it', async () => {
    apiAccount.getDefaultProvider.mockResolvedValue(providerResponse('otel_clickhouse', ['loki']));
    const { container } = renderLogs();

    await waitForRows();
    await waitFor(() => expect(screen.getByTestId('tab-texts')).toHaveTextContent(DETAILS_ONLY));

    await switchProviderTo(container, 'loki');
    await waitFor(() => expect(lastFetchLogsRequest().log_provider).toBe('loki'));
    await waitForRows();
    await waitFor(() => expect(screen.getByTestId('tab-texts')).toHaveTextContent(WITH_PLUS_MINUS));
    expect(screen.getByTestId('provider-override')).toHaveTextContent('loki');
  });

  it('hides the tab when the caller turns it off', async () => {
    apiAccount.getDefaultProvider.mockResolvedValue(providerResponse('loki'));
    renderLogs({ showPlusMinusTab: false });

    await waitForRows();
    expect(screen.getByTestId('tab-texts')).toHaveTextContent(DETAILS_ONLY);
  });

  it('caches the resolved provider under the shared logs key', async () => {
    apiAccount.getDefaultProvider.mockResolvedValue(providerResponse('loki'));
    const { accountId } = renderLogs();

    await waitForRows();
    expect(cache.get(logsProviderCacheKey(accountId))).toEqual(expect.objectContaining({ provider: 'loki' }));
  });
});
