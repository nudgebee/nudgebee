import React from 'react';
import { act, render } from '@testing-library/react';
import AutoOptimizeTabs from '@components/autopilot/tables/AutoOptimizeTabs';

let listingProps: any;
let approvalsProps: any;
const demo = { cloud_provider: 'K8s', label: 'Demo', value: 'demo' };
const realClusters = [{ cloud_provider: 'K8s', label: 'cluster-a', value: 'a' }, { cloud_provider: 'K8s', label: 'cluster-b', value: 'b' }, demo];
let mockSelectedCluster: any = { cloud_provider: 'K8s', value: 'a' };
let mockAllCluster: any[] | null = realClusters;

jest.mock('@components/autopilot/tables/AutoOptimizeListingTable', () => (props: any) => {
  listingProps = props;
  return null;
});
jest.mock('@components/autopilot/tables/AutoPilotApprovalsTable', () => (props: any) => {
  approvalsProps = props;
  return null;
});
jest.mock('@components/autopilot/form/AutoOptimizeVerticalRightSizingSingleConfiguration', () => () => null);
jest.mock('@components/autopilot/form/AutoOptimizeContinuousVerticalRightSizingSingleConfiguration', () => () => null);
jest.mock('@components/autopilot/form/AutoOptimizeHorizontalRightSizingSingleConfiguration', () => () => null);
jest.mock('@components/autopilot/form/AutoOptimizePVRightSizingSingleConfiguration', () => () => null);
jest.mock('@api1/account', () => ({ __esModule: true, default: { getNotificationChannelList: jest.fn() } }));
jest.mock('@api1/user', () => ({ __esModule: true, default: { getLastAccountIdForProvider: () => null } }));
jest.mock('@shared/layout/UpdateDataContext', () => ({ useUpdateAllClusterOption: () => jest.fn() }));
jest.mock('@context/DataContext', () => ({
  useData: () => ({
    selectedCluster: mockSelectedCluster,
    allCluster: mockAllCluster,
  }),
}));
jest.mock('@lib/auth', () => ({ getCurrentTenant: () => ({ id: 't' }) }));

const KEY = 'nudgebee:auto-optimize:accounts:v1:t';
const pick = (values: string[]) => act(() => listingProps.onAccountChange(values));
const saved = () => JSON.parse(localStorage.getItem(KEY) || '{}').accounts;

describe('AutoOptimizeTabs listing accounts', () => {
  beforeEach(() => {
    localStorage.clear();
    mockSelectedCluster = { cloud_provider: 'K8s', value: 'a' };
    mockAllCluster = realClusters;
  });

  it('never offers demo beside real accounts, so Select All stays a valid query', () => {
    render(<AutoOptimizeTabs subTab={0} />);
    expect(listingProps.accountOptions.map((o: any) => o.value)).toEqual(['a', 'b']);
  });

  it('lists demo rows when the tenant has no real account', () => {
    mockAllCluster = [demo];
    mockSelectedCluster = demo;
    render(<AutoOptimizeTabs subTab={0} />);
    expect(listingProps.selectedAccountIds).toEqual(['demo']);
  });

  it('keeps all accounts when Demo is the header cluster of a tenant with real accounts', () => {
    mockSelectedCluster = demo;
    render(<AutoOptimizeTabs subTab={0} />);
    expect(listingProps.selectedAccountIds).toEqual([]);
  });

  it.each([
    ['still loading', null],
    ['failed to empty', []],
    ['failed to demo only', [demo]],
  ])('keeps the saved selection while accounts are %s', (_state, clusters) => {
    localStorage.setItem(KEY, JSON.stringify({ accounts: ['a', 'b'] }));
    mockAllCluster = clusters;
    render(<AutoOptimizeTabs subTab={0} />);
    expect(saved()).toEqual(['a', 'b']);
  });

  it('starts on all accounts, not the session cluster', () => {
    render(<AutoOptimizeTabs subTab={0} />);
    expect(listingProps.selectedAccountIds).toEqual([]);
  });

  it('groups the filter options by provider', () => {
    render(<AutoOptimizeTabs subTab={0} />);
    expect(listingProps.accountOptions[0]).toMatchObject({ label: 'cluster-a', value: 'a', group: 'K8S' });
  });

  it('remembers the selection for the next visit', () => {
    const { unmount } = render(<AutoOptimizeTabs subTab={0} />);
    pick(['a', 'b']);
    expect(listingProps.selectedAccountIds).toEqual(['a', 'b']);
    expect(saved()).toEqual(['a', 'b']);
    unmount();
    render(<AutoOptimizeTabs subTab={0} />);
    expect(listingProps.selectedAccountIds).toEqual(['a', 'b']);
  });

  it('drops a saved account the user can no longer see', () => {
    localStorage.setItem(KEY, JSON.stringify({ accounts: ['a', 'gone'] }));
    render(<AutoOptimizeTabs subTab={0} />);
    expect(listingProps.selectedAccountIds).toEqual(['a']);
    expect(saved()).toEqual(['a']);
  });

  it('carries a single pick over to the Approvals tab, and not a multi pick', () => {
    const { rerender } = render(<AutoOptimizeTabs subTab={0} />);
    pick(['b', 'a']);
    rerender(<AutoOptimizeTabs subTab={1} />);
    expect(approvalsProps.accountId).toBe('a');
    rerender(<AutoOptimizeTabs subTab={0} />);
    pick(['b']);
    rerender(<AutoOptimizeTabs subTab={1} />);
    expect(approvalsProps.accountId).toBe('b');
  });

  it('leaves the listing alone when Approvals picks an account', () => {
    const { rerender } = render(<AutoOptimizeTabs subTab={0} />);
    pick(['a', 'b']);
    rerender(<AutoOptimizeTabs subTab={1} />);
    act(() => approvalsProps.onAccountChange({ target: { value: 'b' } }));
    rerender(<AutoOptimizeTabs subTab={0} />);
    expect(listingProps.selectedAccountIds).toEqual(['a', 'b']);
  });
});
