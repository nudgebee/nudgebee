import React from 'react';
import { render, screen, fireEvent, waitFor, act } from '@testing-library/react';
import '@testing-library/jest-dom';

jest.mock('@api1/recommendation', () => ({
  __esModule: true,
  default: {
    getK8sRecommendation: jest.fn(),
    createRecommendationJob: jest.fn(),
  },
  RECOMMENDATION_STATUS: [
    { label: 'Open', value: 'Open' },
    { label: 'In Progress', value: 'InProgress' },
    { label: 'Closed', value: 'Closed' },
  ],
}));

jest.mock('@api1/user', () => ({
  __esModule: true,
  default: {
    getUserPreferencesTablePageSize: jest.fn(() => 10),
  },
}));

jest.mock('@lib/formatter', () => ({
  titleCase: (s) => (s ? s.charAt(0).toUpperCase() + s.slice(1) : ''),
}));

jest.mock('@ui/Toast', () => ({
  __esModule: true,
  toast: { success: jest.fn(), error: jest.fn() },
}));

jest.mock('@utils/colors');

jest.mock('src/utils/actionStyles', () => ({
  action: { primary: {} },
}));

jest.mock('@shared/format/Text', () => ({
  __esModule: true,
  default: ({ value }) => <span>{value}</span>,
}));

jest.mock('@shared/format/Datetime', () => ({
  __esModule: true,
  default: ({ value }) => <span data-testid='datetime'>{String(value || '—')}</span>,
}));

jest.mock('@ui/Link', () => ({
  __esModule: true,
  Link: ({ href, children }) => (
    <a data-testid='custom-link' href={href}>
      {children}
    </a>
  ),
}));

jest.mock('@ui/ThreeDotsMenu', () => ({
  __esModule: true,
  default: ({ menuItems, data, onMenuClick }) => (
    <div data-testid='three-dots'>
      {(menuItems || []).map((mi) => (
        <button key={mi.id} data-testid={`menu-${mi.label}-${data.id}`} onClick={() => onMenuClick(mi, data)} disabled={mi.disabled}>
          {mi.label}
        </button>
      ))}
    </div>
  ),
}));

// ds/Button — id > children > aria-label for testid generation. The refresh
// control now comes from @shared/buttons/RefreshButton, which always supplies an
// id, so it resolves by id rather than by its aria-label.
jest.mock('@ui/Button', () => ({
  __esModule: true,
  Button: ({ children, onClick, disabled, id, ['aria-label']: ariaLabel }) => (
    <button data-testid={`btn-${id || (typeof children === 'string' ? children : ariaLabel || 'icon')}`} onClick={onClick} disabled={disabled}>
      {children}
    </button>
  ),
}));

jest.mock('@ui/SeverityIcon', () => ({
  __esModule: true,
  SeverityIcon: ({ level }) => <span data-testid={`severity-icon-${level}`}>sev</span>,
}));

jest.mock('@ui/Divider', () => ({
  __esModule: true,
  default: () => <hr data-testid='divider' />,
}));

jest.mock('@ui/Stat', () => ({
  __esModule: true,
  Stat: ({ label, value }) => <div data-testid={`summary-${label}`}>{value}</div>,
}));

jest.mock('@components/k8s/common/ClusterNameWithRegion', () => ({
  __esModule: true,
  default: ({ name, region }) => (
    <span data-testid='cluster-name'>
      {name}
      {region}
    </span>
  ),
}));

jest.mock('@components/k8s/common/RecommendationJobDetails', () => ({
  __esModule: true,
  default: ({ jobName }) => <div data-testid='job-details'>{jobName}</div>,
}));

jest.mock('@components/tickets/TicketCreatePopupForm', () => ({
  __esModule: true,
  default: ({ open, ticketData, onSuccess, onFailure }) =>
    open ? (
      <div data-testid='ticket-modal'>
        <div data-testid='ticket-subject'>{ticketData.subject}</div>
        <div data-testid='ticket-desc'>{ticketData.description}</div>
        <button data-testid='ticket-success' onClick={() => onSuccess({ ticketId: 'T-NEW', url: 'https://t/new' })}>
          Success
        </button>
        <button data-testid='ticket-failure' onClick={() => onFailure('Bad')}>
          Failure
        </button>
      </div>
    ) : null,
}));

jest.mock('@shared/buttons/DownloadButton', () => ({
  __esModule: true,
  default: ({ onClick }) => (
    <button data-testid='download-btn' onClick={onClick}>
      DL
    </button>
  ),
}));

jest.mock('@ui/ListingLayout', () => {
  const ListingLayout = ({ children, id }) => (
    <div data-testid='listing-layout' id={id}>
      {children}
    </div>
  );
  ListingLayout.Toolbar = ({ children, actions }) => (
    <div data-testid='toolbar'>
      <div data-testid='toolbar-actions'>{actions}</div>
      {children}
    </div>
  );
  ListingLayout.Body = ({ children }) => <div data-testid='body'>{children}</div>;
  return { __esModule: true, ListingLayout };
});

jest.mock('@ui/FilterDropdown', () => ({
  __esModule: true,
  default: ({ label, options = [], value, onSelect }) => {
    const currentValue = typeof value === 'object' && value !== null ? value.value : value;
    return (
      <select
        data-testid={`filter-${label}`}
        value={currentValue || ''}
        onChange={(e) => onSelect?.({ target: { value: e.target.value } }, { value: e.target.value, label: e.target.value })}
      >
        <option value=''>--</option>
        {(options || []).map((opt, idx) => {
          const v = typeof opt === 'string' ? opt : opt.value;
          const l = typeof opt === 'string' ? opt : opt.label;
          return (
            <option key={(v || '_') + '-' + idx} value={v}>
              {l}
            </option>
          );
        })}
      </select>
    );
  },
}));

jest.mock('@shared/tables/CustomTable', () => ({
  __esModule: true,
  default: ({ id, tableData, totalRows, loading, pageNumber, onPageChange }) => (
    <div data-testid='k8s-table' id={id}>
      {loading && <div data-testid='loading'>loading</div>}
      <div data-testid='total'>{totalRows}</div>
      <div data-testid='page'>{pageNumber}</div>
      {(tableData || []).map((row, i) => (
        <div key={i} data-testid={`row-${i}`}>
          {row.map((cell, j) => (
            <span key={j} data-testid={`cell-${i}-${j}`}>
              {cell.component || cell.text}
            </span>
          ))}
        </div>
      ))}
      <button data-testid='next-page' onClick={() => onPageChange(2, 10)}>
        Next
      </button>
    </div>
  ),
}));

import KubernetesHelmUpgradeRecommendation from '@components/recommendations/KubernetesHelmUpgradeRecommendation';

const recommendationApi = require('@api1/recommendation').default;
const { toast: snackbar } = require('@ui/Toast');

const sampleRecs = [
  {
    id: 'r-1',
    severity: 'high',
    updated_at: '2026-05-15T10:00:00Z',
    recommendation: {
      chartName: 'nginx',
      release: 'web-release',
      namespace: 'default',
      outdated: true,
      deprecated: false,
      overridden: true,
      Installed: { version: '1.0.0', date: '2024-01-01T00:00:00Z' },
      Latest: { version: '1.5.0', date: '2026-04-01T00:00:00Z' },
    },
    ticket: undefined,
  },
  {
    id: 'r-2',
    severity: 'low',
    updated_at: '2026-05-15T11:00:00Z',
    recommendation: {
      chartName: 'redis',
      release: 'cache',
      namespace: 'cache-ns',
      outdated: false,
      deprecated: true,
      overridden: false,
      Installed: { version: '6.0.0', date: '2024-01-01T00:00:00Z' },
      Latest: { version: '6.0.0', date: '0001-01-01T00:00:00Z' },
    },
    ticket: { url: 'https://t/1', ticket_id: 'T-1' },
  },
];

// Copied per call: the component writes new tickets into this array.
const mockResponse = (items = sampleRecs) => ({
  data: { recommendation: [...items], recommendation_aggregate: { aggregate: { count: items.length } } },
});

describe('KubernetesHelmUpgradeRecommendation (integration)', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    recommendationApi.getK8sRecommendation.mockResolvedValue(mockResponse());
    recommendationApi.createRecommendationJob.mockResolvedValue({});
  });

  it('does not fetch when accountId missing', async () => {
    render(<KubernetesHelmUpgradeRecommendation accountId={undefined} />);
    await act(async () => {});
    expect(recommendationApi.getK8sRecommendation).not.toHaveBeenCalled();
  });

  it('fetches recommendations on mount with default Open status', async () => {
    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);

    await waitFor(() => expect(recommendationApi.getK8sRecommendation).toHaveBeenCalled());
    const call = recommendationApi.getK8sRecommendation.mock.calls[0][0];
    expect(call).toMatchObject({
      accountId: 'acc-1',
      ruleName: 'helm_chart_upgrade',
      category: 'InfraUpgrade',
      status: ['Open'],
      limit: 10,
      offset: 0,
      fetchTicket: true,
    });
  });

  it('renders Stat summary with total count', async () => {
    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);

    await waitFor(() => expect(screen.getByTestId('summary-Total Recommendations')).toBeInTheDocument());
    expect(screen.getByTestId('summary-Total Recommendations')).toHaveTextContent('2');
  });

  it('renders rows with chart names + release + versions', async () => {
    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);

    await waitFor(() => expect(screen.getByText('nginx')).toBeInTheDocument());
    expect(screen.getByText('redis')).toBeInTheDocument();
    expect(screen.getByText('web-release')).toBeInTheDocument();
    expect(screen.getByText('1.0.0')).toBeInTheDocument();
    expect(screen.getByText('1.5.0')).toBeInTheDocument();
  });

  it('shows truthy issue flags (Outdated, Overridden) as text', async () => {
    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);

    await waitFor(() => expect(screen.getByText('Outdated, Overridden')).toBeInTheDocument());
    expect(screen.getByText('Deprecated')).toBeInTheDocument();
  });

  it('renders existing ticket link when rec has ticket', async () => {
    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);

    await waitFor(() => expect(screen.getAllByTestId('custom-link').length).toBeGreaterThan(0));
    const links = screen.getAllByTestId('custom-link');
    expect(links.some((l) => l.getAttribute('href') === 'https://t/1')).toBe(true);
  });

  it('disables Create Ticket menu when ticket already exists', async () => {
    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);

    await waitFor(() => expect(screen.getByTestId('menu-Create Ticket-r-1')).toBeInTheDocument());
    expect(screen.getByTestId('menu-Create Ticket-r-1')).not.toBeDisabled();
    expect(screen.getByTestId('menu-Create Ticket-r-2')).toBeDisabled();
  });

  it('opens ticket modal on Create Ticket menu click with description', async () => {
    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);
    await waitFor(() => expect(screen.getByTestId('menu-Create Ticket-r-1')).toBeInTheDocument());

    fireEvent.click(screen.getByTestId('menu-Create Ticket-r-1'));

    expect(screen.getByTestId('ticket-modal')).toBeInTheDocument();
    expect(screen.getByTestId('ticket-subject')).toHaveTextContent('K8s Cluster Version Upgrade Issue');
    expect(screen.getByTestId('ticket-desc').textContent).toMatch(/\*\*Chart Name\*\*: nginx/);
    expect(screen.getByTestId('ticket-desc').textContent).toMatch(/\*\*Latest Version\*\*: 1\.5\.0/);
  });

  it('shows the new ticket on its row after ticket success, without refetching', async () => {
    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);
    await waitFor(() => expect(screen.getByTestId('menu-Create Ticket-r-1')).toBeInTheDocument());
    fireEvent.click(screen.getByTestId('menu-Create Ticket-r-1'));
    recommendationApi.getK8sRecommendation.mockClear();

    fireEvent.click(screen.getByTestId('ticket-success'));

    expect(await screen.findByText('T-NEW')).toHaveAttribute('href', 'https://t/new');
    expect(screen.getByTestId('menu-Create Ticket-r-1')).toBeDisabled();
    expect(recommendationApi.getK8sRecommendation).not.toHaveBeenCalled();
  });

  it('snackbar error on ticket failure', async () => {
    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);
    await waitFor(() => expect(screen.getByTestId('menu-Create Ticket-r-1')).toBeInTheDocument());
    fireEvent.click(screen.getByTestId('menu-Create Ticket-r-1'));

    fireEvent.click(screen.getByTestId('ticket-failure'));

    expect(snackbar.error).toHaveBeenCalledWith(expect.stringContaining('Bad'));
  });

  it('refetches with status filter on change', async () => {
    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);
    await waitFor(() => expect(recommendationApi.getK8sRecommendation).toHaveBeenCalled());
    recommendationApi.getK8sRecommendation.mockClear();

    fireEvent.change(screen.getByTestId('filter-Status'), { target: { value: 'Closed' } });

    await waitFor(() => expect(recommendationApi.getK8sRecommendation).toHaveBeenCalled());
    expect(recommendationApi.getK8sRecommendation.mock.calls[0][0].status).toEqual(['Closed']);
  });

  it('paginates and updates offset on next page', async () => {
    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);
    await waitFor(() => expect(recommendationApi.getK8sRecommendation).toHaveBeenCalled());
    recommendationApi.getK8sRecommendation.mockClear();

    fireEvent.click(screen.getByTestId('next-page'));

    await waitFor(() => expect(recommendationApi.getK8sRecommendation).toHaveBeenCalled());
    expect(recommendationApi.getK8sRecommendation.mock.calls[0][0].offset).toBe(10);
  });

  it('triggers refresh on Refresh button click', async () => {
    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);
    await waitFor(() => expect(recommendationApi.getK8sRecommendation).toHaveBeenCalled());
    recommendationApi.getK8sRecommendation.mockClear();

    fireEvent.click(screen.getByTestId('btn-helm-upgrade-refresh'));

    await waitFor(() => expect(recommendationApi.getK8sRecommendation).toHaveBeenCalled());
  });

  it('triggers Generate scan job on Generate button click', async () => {
    const alertSpy = jest.spyOn(window, 'alert').mockImplementation(() => {});
    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);

    await waitFor(() => expect(screen.getByTestId('btn-triggerRecommendation')).toBeInTheDocument());
    fireEvent.click(screen.getByTestId('btn-triggerRecommendation'));

    await waitFor(() => expect(recommendationApi.createRecommendationJob).toHaveBeenCalledWith('acc-1', 'helm_chart_upgrade'));
    expect(alertSpy).toHaveBeenCalledWith(expect.stringContaining('Scan Triggered'));
    alertSpy.mockRestore();
  });

  it('shows loading state during fetch', async () => {
    let resolveFn;
    recommendationApi.getK8sRecommendation.mockReturnValueOnce(
      new Promise((resolve) => {
        resolveFn = resolve;
      })
    );

    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);
    await waitFor(() => expect(screen.getByTestId('loading')).toBeInTheDocument());

    await act(async () => {
      resolveFn(mockResponse([]));
    });

    await waitFor(() => expect(screen.queryByTestId('loading')).not.toBeInTheDocument());
  });

  it('handles empty list gracefully', async () => {
    recommendationApi.getK8sRecommendation.mockResolvedValue(mockResponse([]));

    render(<KubernetesHelmUpgradeRecommendation accountId='acc-1' />);

    await waitFor(() => expect(screen.getByTestId('total')).toHaveTextContent('0'));
    expect(screen.queryByTestId('row-0')).not.toBeInTheDocument();
  });
});
