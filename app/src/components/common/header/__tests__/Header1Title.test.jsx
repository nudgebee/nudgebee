import React from 'react';
import { render, screen } from '@testing-library/react';
import Header1 from '../Header1';

// The header's title comes from a route → name table. A route missing from it
// renders an empty title bar (the AI Gateway page shipped that way).
//
// Hook mocks return the same object on every call, as the real providers do:
// a fresh `selectedCluster` per render rebuilds `headerItems` and re-runs the
// title effect forever.

const mockRouter = { pathname: '/ai-gateway', asPath: '/ai-gateway#monitor', query: {}, push: jest.fn() };
const mockSession = { data: { user: {} } };
const mockSetupGate = { locked: false };
const mockData = { selectedCluster: {}, allCluster: [] };
const mockBranding = { assistantName: 'Assistant', baseTitle: 'Brand', nubiIconUrl: '' };
const mockProductUpdates = { markAllSeen: jest.fn(), lastSeenAt: null, unreadCount: 0, updates: [] };

jest.mock('next/router', () => ({ useRouter: () => mockRouter }));
jest.mock('next-auth/react', () => ({ useSession: () => mockSession }));
jest.mock('@context/SetupGateContext', () => ({ useSetupGate: () => mockSetupGate }));
jest.mock('@context/DataContext', () => ({ useData: () => mockData }));
jest.mock('@hooks/useTenantBranding', () => ({ useTenantBranding: () => mockBranding }));
jest.mock('@hooks/useProductUpdates', () => ({ useProductUpdates: () => mockProductUpdates }));
jest.mock('@lib/auth', () => ({ hasWriteAccess: () => false }));
jest.mock('@lib/authHooks', () => ({ headerMenuExtras: () => [], navSections: () => [] }));
jest.mock('@api1/kubernetes', () => ({ getLatestVersions: jest.fn(() => Promise.resolve({})) }));
jest.mock('@api1/user', () => ({ migrateLegacyK8sAgentSnackbarPrefs: jest.fn(), isK8sAgentSnackbarDismissed: () => true }));
jest.mock('@api1/application-groupings', () => ({ listAllApplicationGroupNames: jest.fn(() => Promise.resolve([])) }));
jest.mock('@api1/account', () => ({ getMessagingPlatform: jest.fn(() => Promise.resolve({ data: [] })) }));
jest.mock('@shared/navigation/GlobalPageSearch', () => () => null);
jest.mock('@shared/navigation/ClusterDropDown', () => () => null);
jest.mock('@components/onboarding/GuidesMenu', () => () => null);

const renderAt = (pathname) => {
  mockRouter.pathname = pathname;
  mockRouter.asPath = pathname;
  return render(<Header1 />);
};

describe('Header1 page title', () => {
  it('shows "AI Gateway" on the AI Gateway page', () => {
    renderAt('/ai-gateway');
    expect(screen.getByText('AI Gateway')).toBeInTheDocument();
  });

  it('still resolves an existing route (Optimize)', () => {
    renderAt('/optimise');
    expect(screen.getByText('Optimize')).toBeInTheDocument();
  });
});
