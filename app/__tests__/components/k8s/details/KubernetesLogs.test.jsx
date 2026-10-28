import React from 'react';
import { render, screen, waitFor } from '@testing-library/react';
import KubernetesLogs, { buildStructuredQueryFromOperations, resolveLogTextField } from '@components/k8s/details/KubernetesLogs';
import { useData } from '@context/DataContext';
import apiAccount from '@api1/account';
import observability from '@api1/observability';
import apiUser from '@api1/user';

// The shared jest.setup.js router mock has no `isReady`, so it stays undefined/falsy.
// The URL-param-init effect below bails out on `!router.isReady`, which the other
// describe blocks in this file never exercise — override it locally for the
// queryFromProps-driven fetch this suite needs.
jest.mock('next/router', () => ({
  useRouter: () => ({
    push: jest.fn(),
    replace: jest.fn(),
    pathname: '/',
    query: {},
    asPath: '/',
    route: '/',
    isReady: true,
    prefetch: jest.fn().mockResolvedValue(null),
  }),
}));

// KubernetesLogs pulls in useTenantBranding, which calls useSession at render.
jest.mock('next-auth/react', () => ({
  useSession: () => ({ data: null, status: 'unauthenticated' }),
}));

jest.mock('@shared/buttons/DownloadButton', () => ({
  __esModule: true,
  default: ({ onClick }) => (
    <button data-testid='download-btn' onClick={onClick}>
      Download
    </button>
  ),
}));

jest.mock('@assets/loki.png', () => ({
  default: { src: 'loki.png' },
}));

jest.mock('@assets/LoggleIcon.png', () => ({
  default: { src: 'loggle.png' },
}));

jest.mock('@assets/SignozIcon.png', () => ({
  default: { src: 'signoz.png' },
}));

jest.mock('@assets/NubiIcon.png', () => ({
  default: { src: 'nubi.png' },
}));

// Source uses ds/ToggleGroup which renders custom DOM (not plain <button>).
// Mock it as a simple button group so the test's `getByRole('button', { name: ... })`
// queries match.
jest.mock('@ui/ToggleGroup', () => ({
  ToggleGroup: ({ options = [], onChange, value: activeValue }) => (
    <div role='group'>
      {options.map((opt) => (
        <button key={opt.value} type='button' onClick={() => onChange?.(opt.value)} aria-pressed={activeValue === opt.value}>
          {opt.label}
        </button>
      ))}
    </div>
  ),
}));

// Mock useData
jest.mock('@context/DataContext', () => ({
  useData: jest.fn(),
}));

// Log analysis opens the app-level chat drawer, whose provider lives in _app.
jest.mock('@context/NubiGlobalChatContext', () => ({
  useNubiGlobalChat: () => ({ openWithContext: jest.fn() }),
}));

// Mock apiAccount
jest.mock('@api1/account', () => ({
  __esModule: true,
  default: {
    getDefaultProvider: jest.fn(),
  },
}));

// The History modal is unmounted while closed, so opening the page must not
// fetch history — that was the second half of the ES bug (#25180).
jest.mock('@api1/user', () => ({
  __esModule: true,
  default: {
    getHistory: jest.fn(),
    getUserPreferencesTablePageSize: jest.fn(() => 10),
  },
}));

// Mock observability
jest.mock('@api1/observability', () => ({
  __esModule: true,
  default: {
    fetchLogs: jest.fn(),
    fetchLogLabels: jest.fn(),
  },
}));

describe('KubernetesLogs Loki', () => {
  const accountId = '123';

  beforeEach(() => {
    useData.mockReturnValue({
      selectedCluster: {
        agent: { connection_status: { logsConnectionProvider: 'loki' } },
        cloud_account_attrs: [],
      },
    });

    apiAccount.getDefaultProvider.mockResolvedValue({
      data: { data: { get_default_provider: { provider: 'loki' } }, errors: null },
    });

    observability.fetchLogs.mockResolvedValue({
      data: { data: { logs_list: [] } },
      error: null,
    });

    observability.fetchLogLabels.mockResolvedValue({
      data: { data: { logs_label_names: [] } },
      error: null,
    });
  });

  it('renders Builder, Code, and AI toggle buttons', async () => {
    render(
      <KubernetesLogs
        accountId={accountId}
        showQueryTextBox={true}
        showDateFilter={false}
        showPolling={false}
        dateTime={{
          startTime: new Date().getTime() - 3600 * 1000,
          endTime: new Date().getTime(),
        }}
      />
    );

    // Wait for logProvider to be set
    await waitFor(() => {
      expect(screen.getByRole('button', { name: /Builder/i })).toBeInTheDocument();
      expect(screen.getByRole('button', { name: /Code/i })).toBeInTheDocument();
      expect(screen.getByRole('button', { name: /AI/i })).toBeInTheDocument();
    });
  });
});

describe('KubernetesLogs Signoz', () => {
  const accountId = '123';

  beforeEach(() => {
    useData.mockReturnValue({
      selectedCluster: {
        agent: { connection_status: { logsConnectionProvider: 'signoz' } },
        cloud_account_attrs: [],
      },
    });

    apiAccount.getDefaultProvider.mockResolvedValue({
      data: { data: { get_default_provider: { provider: 'signoz' } }, errors: null },
    });

    observability.fetchLogs.mockResolvedValue({
      data: { data: { logs_list: [] } },
      error: null,
    });

    observability.fetchLogLabels.mockResolvedValue({
      data: { data: { logs_list_labels: [] } },
      error: null,
    });
  });

  it('renders Builder', async () => {
    render(
      <KubernetesLogs
        accountId={accountId}
        showQueryTextBox={true}
        showDateFilter={false}
        showPolling={false}
        dateTime={{
          startTime: new Date().getTime() - 3600 * 1000,
          endTime: new Date().getTime(),
        }}
      />
    );

    // Wait for logProvider to be set. Queried by text rather than by role: the
    // accessible-name computation runs getComputedStyle over the emotion styles
    // the earlier suite left in document.head, which jsdom cannot parse.
    await waitFor(() => {
      expect(screen.getByText('Builder')).toBeInTheDocument();
    });
  });
});

// The History button used to be hidden for ES while api-server recorded
// log_query_es rows all along, so ES users had history they could never open.
describe('KubernetesLogs ES', () => {
  const accountId = '123';

  beforeEach(() => {
    useData.mockReturnValue({
      selectedCluster: {
        agent: { connection_status: { logsConnectionProvider: 'ES' } },
        cloud_account_attrs: [],
      },
    });

    apiAccount.getDefaultProvider.mockResolvedValue({
      data: { data: { get_default_provider: { provider: 'ES' } }, errors: null },
    });

    observability.fetchLogs.mockResolvedValue({
      data: { data: { logs_list: [] } },
      error: null,
    });

    observability.fetchLogLabels.mockResolvedValue({
      data: { data: { logs_list_labels: [] } },
      error: null,
    });
  });

  it('renders the History button', async () => {
    const { container } = render(
      <KubernetesLogs
        accountId={accountId}
        showQueryTextBox={true}
        showDateFilter={false}
        showPolling={true}
        dateTime={{
          startTime: new Date().getTime() - 3600 * 1000,
          endTime: new Date().getTime(),
        }}
      />
    );

    await waitFor(() => {
      expect(container.querySelector('button[aria-label="History"]')).toBeInTheDocument();
    });
    expect(apiUser.getHistory).not.toHaveBeenCalled();
  });
});

// #42123: a request that fails upstream (HTTP 200, `logs_list: null` + a GraphQL-style
// `errors` array) must not render as "No Data Available" — that reads as an empty
// result when the request never succeeded.
describe('KubernetesLogs load error (#42123)', () => {
  const accountId = '123';

  beforeEach(() => {
    useData.mockReturnValue({
      selectedCluster: {
        agent: { connection_status: { logsConnectionProvider: 'ES' } },
        cloud_account_attrs: [],
      },
    });

    apiAccount.getDefaultProvider.mockResolvedValue({
      data: { data: { observability_get_default_provider: { provider: 'ES' } }, errors: null },
    });

    observability.fetchLogs.mockResolvedValue({
      data: {
        data: { logs_list: null },
        errors: [{ message: 'index is required for dsl query', path: ['logs_list'] }],
      },
      error: null,
    });

    observability.fetchLogLabels.mockResolvedValue({
      data: { data: { logs_list_labels: [] } },
      error: null,
    });
  });

  it('shows the upstream failure reason with a retry action instead of the empty state', async () => {
    render(
      <KubernetesLogs
        accountId={accountId}
        showQueryTextBox={true}
        showDateFilter={false}
        showPolling={false}
        dateTime={{
          startTime: new Date().getTime() - 3600 * 1000,
          endTime: new Date().getTime(),
        }}
        queryFromProps={JSON.stringify({ namespaceName: 'nudgebee', workloadName: 'workflow-server' })}
      />
    );

    await waitFor(() => {
      expect(observability.fetchLogs).toHaveBeenCalled();
    });
    await waitFor(() => {
      expect(screen.getByText(/index is required for dsl query/i)).toBeInTheDocument();
    });
    expect(screen.queryByText(/no data available/i)).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: /retry/i })).toBeInTheDocument();
  });
});

// Builder-mode "Operations" (line filters) were dropped from the submitted
// query_request — only label chips were sent. These lock in the conversion into
// log-text pseudo-field clauses that the provider maps to a line filter.
//
// The field name is a PARAMETER, not a constant. The cases below omit it and so pin
// the fallback (`content`), which is what an api-server predating #39573 serves. This
// comment used to call `content` "the key the log sources map to line filters" — it is
// a key on Loki and nowhere else, which is the bug #39573 fixes.
describe('buildStructuredQueryFromOperations', () => {
  it('converts a backend-token operation into a content clause', () => {
    expect(buildStructuredQueryFromOperations([{ id: 1, op: '_contains', value: 'raman' }])).toEqual([
      { _binary: { content: { _contains: 'raman' } } },
    ]);
  });

  it('maps legacy UI operator strings to backend tokens', () => {
    expect(buildStructuredQueryFromOperations([{ id: 1, op: 'REGEX', value: 'err.*' }])).toEqual([{ _binary: { content: { _regex: 'err.*' } } }]);
  });

  it('skips empty-value and unmapped-operator rows but keeps falsy non-null values', () => {
    const warn = jest.spyOn(console, 'warn').mockImplementation(() => {});
    expect(
      buildStructuredQueryFromOperations([
        { id: 1, op: '_contains', value: '   ' },
        { id: 2, op: '_contains', value: '' },
        { id: 3, op: 'bogus_op', value: 'x' },
        { id: 4, op: '_nlike', value: 'debug' },
        { id: 5, op: '_contains', value: 0 },
        { id: 6, op: '_contains', value: false },
      ])
    ).toEqual([
      { _binary: { content: { _nlike: 'debug' } } },
      { _binary: { content: { _contains: 0 } } },
      { _binary: { content: { _contains: false } } },
    ]);
    warn.mockRestore();
  });

  it('returns an empty array for no operations', () => {
    expect(buildStructuredQueryFromOperations([])).toEqual([]);
    expect(buildStructuredQueryFromOperations(undefined)).toEqual([]);
  });

  // The fix: the emitted key follows the vocabulary the backend advertises.
  it('emits the supplied log-text field instead of the legacy one', () => {
    expect(buildStructuredQueryFromOperations([{ id: 1, op: '_contains', value: 'raman' }], 'message')).toEqual([
      { _binary: { message: { _contains: 'raman' } } },
    ]);
  });
});

// resolveLogTextField decides which spelling all three emitters use. `canonical_fields`
// is absent on an api-server predating #39573, on a provider-cache entry written before
// it, and in the several suites that mock getDefaultProvider as `{data:{data:null}}` —
// so every absence case must land on the legacy spelling rather than throw.
describe('resolveLogTextField', () => {
  it('uses `message` when the backend advertises it', () => {
    expect(resolveLogTextField(['app', 'message', 'namespace', 'pod'])).toBe('message');
  });

  it('falls back to `content` when the advertised vocabulary omits it', () => {
    expect(resolveLogTextField(['app', 'namespace', 'pod'])).toBe('content');
  });

  it.each([
    ['undefined', undefined],
    ['null', null],
    ['an empty list', []],
    ['a non-array', 'message'],
  ])('falls back to `content` for %s', (_label, input) => {
    expect(resolveLogTextField(input)).toBe('content');
  });
});
