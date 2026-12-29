import React from 'react';
import { act, cleanup, render, screen, waitFor } from '@testing-library/react';
import KubernetesEvents from '../KubernetesEvents';

/*
 * Event type (aggregation_key) is not K8s-specific, so the Troubleshoot Events
 * tab offers it with no account in scope, where the K8s-only filters
 * (namespace, workload, subject type) stay hidden.
 */

const applyFiltersOnRouter = jest.fn();
const getK8sEvents = jest.fn();
let mockQuery = {};

jest.mock('next/router', () => ({
  useRouter: () => ({
    events: { on: jest.fn(), off: jest.fn() },
    push: jest.fn(),
    replace: jest.fn(),
    asPath: '/troubleshoot',
    pathname: '/troubleshoot',
    query: mockQuery,
  }),
}));

jest.mock('next/dynamic', () => ({ __esModule: true, default: () => () => null }));

jest.mock('@lib/router', () => ({ applyFiltersOnRouter: (...args) => applyFiltersOnRouter(...args) }));

jest.mock('@api1/kubernetes', () => ({
  __esModule: true,
  default: {
    getK8sEvents: (...args) => getK8sEvents(...args),
    getK8sEventsCount: jest.fn(async () => ({ data: { data: { count: 0 } } })),
    getK8sEventGroupings: jest.fn(async () => ({ data: { data: [] } })),
  },
}));
jest.mock('@api1/tickets', () => ({ __esModule: true, default: { listTicketsSummary: jest.fn(async () => ({ data: { data: [] } })) } }));
jest.mock('@api1/user', () => ({ __esModule: true, default: { getUserPreferencesTablePageSize: () => 10 } }));

jest.mock('@lib/auth', () => ({
  hasWriteAccess: () => true,
  hasPermission: () => true,
  getCurrentTenant: () => ({ id: 'tenant-1' }),
  getUserSession: () => ({}),
}));

jest.mock('@hooks/useKubernetesEventFilters', () => ({
  __esModule: true,
  default: () => ({
    accounts: [],
    accountType: 'K8s',
    namespaceFilter: [],
    workloadFilter: [],
    subjectTypeFilter: [],
    aggregationKeyFilter: [{ label: 'Oom Killed', value: 'OOMKilled' }],
    sourceFilter: [],
    isOptionsLoading: {},
  }),
}));

jest.mock('@hooks/useCloudFilters', () => ({
  useEventCloudFilter: () => ({ serviceNamesFilter: [], eventNamesFilter: [], isOptionsLoading: false }),
}));

jest.mock('@shared/widgets/CustomDateTimeRangePicker', () => ({ __esModule: true, default: () => null }));

afterEach(() => {
  cleanup();
  jest.clearAllMocks();
  mockQuery = {};
});

const lastEventsQuery = () => getK8sEvents.mock.calls.at(-1)[2];

const renderTroubleshootEvents = async () => {
  await act(async () => {
    render(<KubernetesEvents isTroubleshootPage hideScopeFilters />);
  });
  await waitFor(() => expect(getK8sEvents).toHaveBeenCalled());
};

describe('KubernetesEvents event type filter on Troubleshoot with no account in scope', () => {
  beforeEach(() => {
    getK8sEvents.mockResolvedValue({ data: { data: [] } });
  });

  it('shows the Event Type filter while the K8s-only filters stay hidden', async () => {
    await renderTroubleshootEvents();
    expect(screen.getByText('Event Type')).toBeInTheDocument();
    expect(screen.queryByText('Namespace')).not.toBeInTheDocument();
    expect(screen.queryByText('Workload')).not.toBeInTheDocument();
  });

  it('applies the selected event type to the events query', async () => {
    mockQuery = { eventAggregationKey: 'OOMKilled' };
    await renderTroubleshootEvents();
    expect(lastEventsQuery().aggregation_key).toEqual(['OOMKilled']);
  });

  it('leaves aggregation_key off the query when no event type is selected', async () => {
    await renderTroubleshootEvents();
    expect(lastEventsQuery().aggregation_key).toBeUndefined();
  });
});
