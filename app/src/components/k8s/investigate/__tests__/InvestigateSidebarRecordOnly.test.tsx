import '@testing-library/jest-dom';
import { render, screen, waitFor } from '@testing-library/react';
import InvestigateSidebar from '@components/k8s/investigate/InvestigateSidebar';
import apiOwnership from '@api1/ownership';

/*
 * An alert that had already ended when first read says why nobody was told.
 */

jest.mock('@api1/ownership', () => ({ __esModule: true, default: { resolveOwners: jest.fn() } }));

jest.mock('@lib/auth', () => ({
  __esModule: true,
  isTenantAdmin: jest.fn(() => false),
  hasWriteAccess: jest.fn(() => true),
  getUserSession: jest.fn(() => ({})),
}));

jest.mock('next/router', () => ({
  useRouter: () => ({ events: { on: jest.fn(), off: jest.fn() }, push: jest.fn(), replace: jest.fn(), asPath: '/investigate', query: {} }),
}));

// Nothing here is about the event's state, its actions or its history.
jest.mock('@components/k8s/investigate/InvestigateDropdown', () => ({ __esModule: true, default: () => null }));
jest.mock('@components/k8s/investigate/EventStateRows', () => ({
  __esModule: true,
  EventOccurrenceRows: () => null,
  EventStateRows: () => null,
  useEventOccurrence: () => ({}),
}));
jest.mock('@components/k8s/investigate/AlertNotifications', () => ({
  __esModule: true,
  AlertNotifications: () => null,
  useAlertDeliveries: () => ({ visible: false, rows: [], historyStart: null, error: '' }),
}));

// The viewer's own rendering is not under test; what it is handed is.
jest.mock('@shared/viewers/MarkDowns', () => ({
  __esModule: true,
  default: ({ data, canRunCode }: { data: string; canRunCode?: boolean }) => (
    <div data-testid='markdown' data-can-run-code={String(canRunCode)}>
      {data}
    </div>
  ),
}));

const resolveOwners = apiOwnership.resolveOwners as jest.Mock;

const renderSidebar = (row: object) =>
  render(
    <InvestigateSidebar
      row={{ id: 'evt-1', cloud_account_id: 'acct-1', subject_type: 'host', subject_name: 'app-01', ...row }}
      isCloud
      sourceKnown
      othersData={[]}
      alertLabels={{}}
      alertRules={[]}
      queryParam={{}}
    />
  );

const settled = () => waitFor(() => expect(screen.queryByText('Resolving…')).not.toBeInTheDocument());

describe('record-only marker', () => {
  beforeEach(() => resolveOwners.mockResolvedValue({}));

  it('tells the reader that nobody was notified', async () => {
    renderSidebar({ source: 'Azure_Monitor_Alert', labels: { nb_record_only: 'true' } });
    await settled();

    expect(screen.getByTestId('sidebar-record-only')).toHaveTextContent('Cleared before it was seen — not notified');
  });

  it('stays away from an alert that was notified', async () => {
    renderSidebar({ source: 'alertmanager', labels: { nb_record_only: 'true' } });
    await settled();

    expect(screen.queryByTestId('sidebar-record-only')).not.toBeInTheDocument();
  });
});
