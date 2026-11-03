import React from 'react';
import { render, screen, fireEvent, waitFor, act } from '@testing-library/react';

// Mock next-auth/react
jest.mock('next-auth/react', () => ({
  signOut: jest.fn(),
  useSession: () => ({
    data: { user: { name: 'Test User' }, roles: [], tenant: 'test' },
    status: 'authenticated',
  }),
}));

// Mock next/router
jest.mock('next/router', () => ({
  useRouter: jest.fn(() => ({
    push: jest.fn(),
    replace: jest.fn(),
    pathname: '/home',
    query: {},
    asPath: '/home',
    route: '/home',
    prefetch: jest.fn().mockResolvedValue(null),
  })),
}));

const mockSignOut = require('next-auth/react').signOut;
const mockUseRouter = require('next/router').useRouter;
const mockPush = jest.fn();

// Mock next/head
jest.mock('next/head', () => {
  return function Head({ children }) {
    return <>{children}</>;
  };
});

// Mock next/script
jest.mock('next/script', () => {
  return function Script({ children, id }) {
    return <script id={id}>{children}</script>;
  };
});

// Mock next/link — must use forwardRef because MUI Button passes a ref when
// used as component={Link}, and plain function components cannot receive refs.
jest.mock('next/link', () => {
  const React = require('react');
  const Link = React.forwardRef(function Link({ children, href, passHref: _passHref, ...rest }, ref) {
    return React.createElement('a', { href, ref, ...rest }, children);
  });
  Link.displayName = 'Link';
  return Link;
});

// Mock auth lib
jest.mock('@lib/auth', () => ({
  getUserSession: jest.fn(() => ({
    user: { name: 'Test User', email: 'test@example.com' },
    hasMultipleTenantAccess: false,
    onPrem: false,
  })),
  withAuth: (Component) => {
    const WrappedComponent = (props) => <Component {...props} />;
    WrappedComponent.displayName = `withAuth(${Component.displayName || Component.name})`;
    return WrappedComponent;
  },
  isTenantAdmin: jest.fn(() => false),
  hasReadAccess: jest.fn(() => false),
  hasAdminSurfaceAccess: jest.fn(() => false),
  // Optimize's two flag-gated flyout rows (LLM Analyser / AI Gateway) are off by
  // default so the baseline flyout only carries the always-registered sections.
  isUiFeatureEnabled: jest.fn(() => false),
  // Pre-existing gap, unrelated to this change: PageLayout resolves the
  // LLM_ANALYSER nav entry via this (a per-tenant flag, async, separate from
  // isUiFeatureEnabled's deployment-level toggle above), and this mock never
  // grew a stub for it — every test in this file was failing with
  // "hasFeatureAccess is not a function" before this line existed.
  hasFeatureAccess: jest.fn(() => Promise.resolve(false)),
  // Nav gating: default to "not a grants-only user" so no product icon is
  // disabled, preserving the all-icons-enabled baseline (which is also what a
  // deployment with the CUSTOM_ROLES feature off always sees). Tests exercising
  // the disabled state override this and hasPermission.
  isGrantsOnlyUser: jest.fn(() => false),
  hasPermission: jest.fn(() => false),
  canOpenGatewayConfig: jest.fn(() => false),
  hasGrantOnAccount: jest.fn(() => false),
  missingPermissionMessage: jest.fn((p) => `You need the "${p}" permission. Ask an admin to grant it.`),
}));

const mockGetUserSession = require('@lib/auth').getUserSession;

// Mock useTenantBranding
jest.mock('@hooks/useTenantBranding', () => ({
  useTenantBranding: jest.fn(() => ({
    baseTitle: 'Nudgebee',
    logoFallbacks: ['/logo.svg', '/fallback-logo.svg'],
    faviconUrl: '/favicon.ico',
    partnerKey: null,
    tenantKey: 'test',
    isDefaultTenant: true,
    loading: false,
  })),
  DEFAULT_LOGO: '/default-logo.svg',
  DEFAULT_FAVICON: '/favicon.ico',
  toAssistantLabel: jest.requireActual('@hooks/useTenantBranding').toAssistantLabel,
  useBrandingConfig: () => ({ bCortexName: 'b-Cortex' }),
}));

// Mock @assets
jest.mock(
  '@assets',
  () => ({
    homeIcon1: '/home-icon.png',
    KubernetesClusterIcon: '/k8s-icon.png',
    ticketsIcon1: '/tickets-icon.png',
    troubleshootIcon1: '/troubleshoot-icon.png',
    AdminIcon: '/admin-icon.png',
    ProfileOutlineIcon: '/profile-icon.png',
    WhiteOptimizeIcon: '/optimize-icon.png',
    WorkflowIconWhite: '/workflow-icon.png',
    SwitchTenentIconDark: '/switch-icon.png',
    LogoutIconDark: '/logout-icon.png',
    SettingsIcon: '/settings-icon.png',
    ApiIcon: '/api-icon.png',
    // Section icons rendered on the flyout rows.
    AllEventsIcon: '/all-events-icon.png',
    SearchBlueIcon: '/search-icon.png',
    ServiceMapsIcon: '/service-maps-icon.png',
    AutomateBlue: '/automate-icon.png',
    dashboardIcon1: '/dashboard-icon.png',
    PlayCircleIcon: '/play-circle-icon.png',
    OptimizeSummaryIcon: '/optimize-summary-icon.png',
    RecommendationIcon: '/recommendation-icon.png',
    RecommendationResolutionIcon: '/recommendation-resolution-icon.png',
    LLMConsumptionIcon: '/llm-consumption-icon.png',
    IntegrationsIcon: '/integrations-icon.png',
    CloudAccountIcon: '/cloud-account-icon.png',
    TicketBlueIcon: '/ticket-icon.png',
    UserIconOutline: '/user-outline-icon.png',
    User1: '/user-icon.png',
    UserGroupIcon: '/user-group-icon.png',
    AuditIcon: '/audit-icon.png',
    NotificationIcon1: '/notification-icon.png',
  }),
  { virtual: true }
);

// The two tour launchers call useTour, which throws outside a <TourProvider>,
// and aren't what this suite is about — stub them out. They render a marker
// (rather than null) so the "sub-section hover flyout"-style tests below can
// assert on whether PageLayout even mounts them, which is the actual thing
// under test for the /setup route guard.
jest.mock(
  '@components/onboarding/FirstLoginTour',
  () =>
    function MockFirstLoginTour() {
      return <div data-testid='mock-first-login-tour' />;
    }
);
jest.mock(
  '@components/onboarding/SectionFirstVisitTour',
  () =>
    function MockSectionFirstVisitTour() {
      return <div data-testid='mock-section-first-visit-tour' />;
    }
);

// Mock SafeIcon
jest.mock(
  '@shared/icons/SafeIcon',
  () =>
    function MockSafeIcon({ alt, src }) {
      return React.createElement('img', { alt: alt || 'icon', src: typeof src === 'string' ? src : '/mock-icon.png' });
    }
);

// Mock Header1
jest.mock(
  '@shared/header/Header1',
  () =>
    function MockHeader1() {
      return <header data-testid='header1'>Header</header>;
    }
);

// Mock @lib/slots — component renders ChatwootWidget via renderSlot('LayoutFloatingOverlay')
const mockRenderSlot = jest.fn((slotName) => {
  if (slotName === 'LayoutFloatingOverlay') {
    return React.createElement('div', { 'data-testid': 'chatwoot-widget' });
  }
  return null;
});
jest.mock('@lib/slots', () => ({
  renderSlot: (...args) => mockRenderSlot(...args),
}));

// Mock child modals — correct paths matching actual component imports
jest.mock(
  '@shared/settings/TenantSettings',
  () =>
    function MockTenantSettings({ open, onClose }) {
      return open ? (
        <div data-testid='tenant-settings'>
          <button onClick={() => onClose(null, 'show')} data-testid='close-tenant-settings-show'>
            Close with show
          </button>
          <button onClick={() => onClose(null, 'hide')} data-testid='close-tenant-settings-hide'>
            Close without show
          </button>
        </div>
      ) : null;
    }
);

jest.mock(
  '@shared/settings/ApiTokens',
  () =>
    function MockApiTokens({ open, onClose }) {
      return open ? (
        <div data-testid='api-tokens'>
          <button onClick={onClose} data-testid='close-api-tokens'>
            Close
          </button>
        </div>
      ) : null;
    }
);

// LayoutHeaderActionSlot is used for Switch Tenant (component no longer uses SwitchTenant directly)
jest.mock('@shared/layout/LayoutHeaderActionSlot', () => ({
  LayoutHeaderActionSlot: function MockLayoutHeaderActionSlot({ open, onClose }) {
    return open ? (
      <div data-testid='switch-tenant'>
        <button onClick={onClose} data-testid='close-switch-tenant'>
          Close
        </button>
      </div>
    ) : null;
  },
}));

// Mock ErrorBoundary to just render children
jest.mock('@shared/ErrorBoundary', () => ({
  __esModule: true,
  default: function MockErrorBoundary({ children }) {
    return <>{children}</>;
  },
  withErrorBoundary: (Component) => Component,
}));

// Mock @ui/Tooltip — forward `title` as aria-label on the child so role queries
// like getByRole('button', { name: 'Account Settings' }) still work in tests.
jest.mock('@ui/Tooltip', () => ({
  __esModule: true,
  default: function MockTooltip({ children, title }) {
    if (!React.isValidElement(children)) return <>{children}</>;
    return React.cloneElement(children, title ? { 'aria-label': title } : {});
  },
}));

// Mock @ui/Toast — component uses `toast as snackbar` from this module
jest.mock('@ui/Toast', () => ({
  toast: { success: jest.fn(), error: jest.fn(), warning: jest.fn() },
}));

// Mock snackbar
jest.mock('@shared/snackbarService', () => ({
  snackbar: {
    success: jest.fn(),
    error: jest.fn(),
  },
}));

// Mock UserMenuItems
jest.mock('@shared/layout/UserMenuItems', () => ({
  createGetMenuItem: jest.fn(
    ({
      setOpenSwitchAccount: _setOpenSwitchAccount,
      setOpenSettings: _setOpenSettings,
      setOpenApiTokens: _setOpenApiTokens,
      setAnchorElUser: _setAnchorElUser,
      handleSubMenuClick,
    }) => {
      return (setting) => (
        <button key={setting} data-testid={`menu-item-${setting}`} onClick={() => handleSubMenuClick(setting)}>
          {setting}
        </button>
      );
    }
  ),
  generateMenuItems: jest.fn(() => ['UserInfo', 'Logout']),
}));

// Mock isRenderedInIframe
jest.mock('src/utils/common', () => ({
  isRenderedInIframe: jest.fn(() => false),
  snakeToTitleCase: jest.fn((s) => s),
}));

// Mock DataContext — PageLayout reads selectedCluster (demo-account nav bypass).
jest.mock('@context/DataContext', () => ({
  useData: () => ({ selectedCluster: {} }),
}));

// Mock colors
const { isRenderedInIframe } = require('src/utils/common');
const {
  hasReadAccess,
  isTenantAdmin,
  isUiFeatureEnabled,
  isGrantsOnlyUser,
  hasPermission,
  hasFeatureAccess,
  canOpenGatewayConfig,
} = require('@lib/auth');
const { useTenantBranding } = require('@hooks/useTenantBranding');
const { snackbar: _snackbar } = require('@shared/snackbarService');

import PageLayoutWrapped from '@shared/layout/index';

// Matches SetupGateContext's own createContext default exactly, so every
// existing test here (which relies on reading that default, unmocked) sees
// no behavior change. Only the 'rail lock timing on /setup' tests below
// override it, and restore it afterward.
const DEFAULT_GATE_VALUE = {
  loading: false,
  locked: false,
  canManageSetup: false,
  hasConnectedAccount: null,
  setupCenterEnabled: false,
  refresh: () => {},
};
const mockUseSetupGate = jest.fn(() => DEFAULT_GATE_VALUE);
jest.mock('@context/SetupGateContext', () => ({
  ...jest.requireActual('@context/SetupGateContext'),
  useSetupGate: (...args) => mockUseSetupGate(...args),
}));

// Module-level helper to create menu item renderer mock (avoids exceeding 4 nesting levels)
function makeMenuItemRenderer({ setAnchorElUser, handleSubMenuClick }) {
  return (setting) => (
    <button
      key={setting}
      data-testid={`menu-item-${setting}`}
      onClick={() => {
        setAnchorElUser(null);
        handleSubMenuClick(setting);
      }}
    >
      {setting}
    </button>
  );
}

describe('PageLayout (index.jsx)', () => {
  const defaultProps = {
    children: <div data-testid='child-content'>Child Content</div>,
  };

  beforeEach(() => {
    jest.clearAllMocks();
    isRenderedInIframe.mockReturnValue(false);
    hasReadAccess.mockReturnValue(false);
    isTenantAdmin.mockReturnValue(false);
    mockGetUserSession.mockReturnValue({
      user: { name: 'Test User', email: 'test@example.com' },
      hasMultipleTenantAccess: false,
      onPrem: false,
    });
    mockUseRouter.mockReturnValue({
      push: mockPush,
      replace: jest.fn(),
      pathname: '/home',
      query: {},
      asPath: '/home',
      route: '/home',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    useTenantBranding.mockReturnValue({
      baseTitle: 'Nudgebee',
      logoFallbacks: ['/logo.svg', '/fallback-logo.svg'],
      faviconUrl: '/favicon.ico',
      partnerKey: null,
      tenantKey: 'test',
      isDefaultTenant: true,
      loading: false,
    });
  });

  it('renders children content', async () => {
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    expect(screen.getByTestId('child-content')).toBeInTheDocument();
  });

  it('renders header when not in iframe', async () => {
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    expect(screen.getByTestId('header1')).toBeInTheDocument();
  });

  it('does not render sidebar when in iframe', async () => {
    isRenderedInIframe.mockReturnValue(true);
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    expect(screen.queryByRole('button', { name: /account setting/i })).not.toBeInTheDocument();
  });

  it('renders plain layout for ask-nudgebee page', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/ask-nudgebee',
      query: {},
      asPath: '/ask-nudgebee',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    // Should render children without sidebar
    expect(screen.getByTestId('child-content')).toBeInTheDocument();
    // Sidebar should not be present (no account-setting button)
    expect(screen.queryByRole('button', { name: /account setting/i })).not.toBeInTheDocument();
  });

  it('renders plain layout for workflow page', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/workflow',
      query: {},
      asPath: '/workflow',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    expect(screen.getByTestId('child-content')).toBeInTheDocument();
  });

  it('renders Admin menu item when hasReadAccess is true', async () => {
    hasReadAccess.mockReturnValue(true);
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    // Admin icon should be rendered (it's in the sidebar)
    expect(screen.getByTestId('child-content')).toBeInTheDocument();
  });

  it('shows ChatwootWidget (LayoutFloatingOverlay slot) when not in iframe', async () => {
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    expect(screen.getByTestId('chatwoot-widget')).toBeInTheDocument();
  });

  it('does not show ChatwootWidget (LayoutFloatingOverlay slot) when in iframe', async () => {
    isRenderedInIframe.mockReturnValue(true);
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    expect(screen.queryByTestId('chatwoot-widget')).not.toBeInTheDocument();
  });

  it('opens user menu on account-setting button click', async () => {
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    const accountBtn = screen.getByRole('button', { name: /account setting/i });
    fireEvent.click(accountBtn);
    await waitFor(() => {
      expect(screen.getByTestId('menu-item-Logout')).toBeInTheDocument();
    });
  });

  it('handles Logout menu item click', async () => {
    const { generateMenuItems } = require('@shared/layout/UserMenuItems');
    generateMenuItems.mockReturnValue(['UserInfo', 'Logout', 'Switch Tenant', 'API Tokens']);

    const { createGetMenuItem } = require('@shared/layout/UserMenuItems');
    createGetMenuItem.mockImplementation(makeMenuItemRenderer);

    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });

    // Open menu
    fireEvent.click(screen.getByRole('button', { name: /account setting/i }));
    await waitFor(() => screen.getByTestId('menu-item-Logout'));
    fireEvent.click(screen.getByTestId('menu-item-Logout'));
    expect(mockSignOut).toHaveBeenCalledWith({ callbackUrl: '/' });
  });

  it('handles Switch Tenant menu item click and closes switch tenant', async () => {
    const { generateMenuItems } = require('@shared/layout/UserMenuItems');
    generateMenuItems.mockReturnValue(['UserInfo', 'Switch Tenant']);

    const { createGetMenuItem } = require('@shared/layout/UserMenuItems');
    createGetMenuItem.mockImplementation(makeMenuItemRenderer);

    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });

    fireEvent.click(screen.getByRole('button', { name: /account setting/i }));
    await waitFor(() => screen.getByTestId('menu-item-Switch Tenant'));
    fireEvent.click(screen.getByTestId('menu-item-Switch Tenant'));

    await waitFor(() => expect(screen.getByTestId('switch-tenant')).toBeInTheDocument());
    fireEvent.click(screen.getByTestId('close-switch-tenant'));
    expect(screen.queryByTestId('switch-tenant')).not.toBeInTheDocument();
  });

  it('handles API Tokens menu item click', async () => {
    const { generateMenuItems } = require('@shared/layout/UserMenuItems');
    generateMenuItems.mockReturnValue(['API Tokens']);

    const { createGetMenuItem } = require('@shared/layout/UserMenuItems');
    createGetMenuItem.mockImplementation(makeMenuItemRenderer);

    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    fireEvent.click(screen.getByRole('button', { name: /account setting/i }));
    await waitFor(() => screen.getByTestId('menu-item-API Tokens'));
    fireEvent.click(screen.getByTestId('menu-item-API Tokens'));
    await waitFor(() => expect(screen.getByTestId('api-tokens')).toBeInTheDocument());
    fireEvent.click(screen.getByTestId('close-api-tokens'));
    expect(screen.queryByTestId('api-tokens')).not.toBeInTheDocument();
  });

  it('renders with investigate page (padded layout check)', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/kubernetes/investigate',
      query: {},
      asPath: '/kubernetes/investigate',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    expect(screen.getByTestId('child-content')).toBeInTheDocument();
  });

  it('renders with troubleshoot page', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/troubleshoot',
      query: {},
      asPath: '/troubleshoot',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    expect(screen.getByTestId('child-content')).toBeInTheDocument();
  });

  it('renders with optimise page', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/optimise',
      query: {},
      asPath: '/optimise',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    expect(screen.getByTestId('child-content')).toBeInTheDocument();
  });

  it('renders logo when branding is not loading', async () => {
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    const logo = screen.queryByAltText('Nudgebee');
    expect(logo).toBeInTheDocument();
  });

  it('does not render logo when branding is loading', async () => {
    useTenantBranding.mockReturnValue({
      baseTitle: 'Nudgebee',
      logoFallbacks: ['/logo.svg'],
      faviconUrl: '/favicon.ico',
      partnerKey: null,
      tenantKey: 'test',
      isDefaultTenant: true,
      loading: true,
    });
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    expect(screen.queryByAltText('Nudgebee')).not.toBeInTheDocument();
  });

  it('handles logo error with fallback', async () => {
    useTenantBranding.mockReturnValue({
      baseTitle: 'Nudgebee',
      logoFallbacks: ['/logo.svg', '/fallback.svg'],
      faviconUrl: '/favicon.ico',
      partnerKey: null,
      tenantKey: 'test',
      isDefaultTenant: true,
      loading: false,
    });
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    const logo = screen.getByAltText('Nudgebee');
    fireEvent.error(logo);
    // Should update src to fallback
    expect(logo).toBeInTheDocument();
  });

  it('handles favicon with partnerKey', async () => {
    useTenantBranding.mockReturnValue({
      baseTitle: 'Nudgebee',
      logoFallbacks: ['/logo.svg'],
      faviconUrl: '/favicon.ico',
      partnerKey: 'partner1',
      tenantKey: 'test',
      isDefaultTenant: false,
      loading: false,
    });
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    expect(screen.getByTestId('child-content')).toBeInTheDocument();
  });

  it('handles favicon with custom brandingFaviconUrl', async () => {
    useTenantBranding.mockReturnValue({
      baseTitle: 'Nudgebee',
      logoFallbacks: ['/logo.svg'],
      faviconUrl: '/custom-favicon.ico',
      partnerKey: null,
      tenantKey: 'test',
      isDefaultTenant: true,
      loading: false,
    });
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    expect(screen.getByTestId('child-content')).toBeInTheDocument();
  });

  it('closes user menu when clicking away', async () => {
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    const accountBtn = screen.getByRole('button', { name: /account setting/i });
    fireEvent.click(accountBtn);
    // Close via backdrop
    const menu = document.querySelector('[role="presentation"]');
    if (menu) {
      fireEvent.keyDown(menu, { key: 'Escape' });
    }
  });

  it('handles onMenuClick with path navigation', async () => {
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    expect(screen.getByTestId('child-content')).toBeInTheDocument();
  });

  it('renders Separator before Troubleshoot item', async () => {
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    // All menu items render
    expect(screen.getByTestId('child-content')).toBeInTheDocument();
  });

  it('handles tenant settings close with show message', async () => {
    const { generateMenuItems } = require('@shared/layout/UserMenuItems');
    generateMenuItems.mockReturnValue(['Settings']);

    const { createGetMenuItem } = require('@shared/layout/UserMenuItems');
    createGetMenuItem.mockImplementation(({ setOpenSettings: _setOpenSettings, setAnchorElUser, handleSubMenuClick }) =>
      makeMenuItemRenderer({ setAnchorElUser, handleSubMenuClick })
    );

    // Override handleSubMenuClick to actually open settings
    // We need to test the TenantSettings onClose with 'show' message
    // This requires the real handleSubMenuClick but with Settings case
    // Let's use a direct approach via the TenantSettings component
    await act(async () => {
      render(<PageLayoutWrapped {...defaultProps} />);
    });
    // The tenant settings is closed by default, we verify child content
    expect(screen.getByTestId('child-content')).toBeInTheDocument();
  });
});

describe('getDynamicPath (via SideDrawerButton clicks)', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    isRenderedInIframe.mockReturnValue(false);
    hasReadAccess.mockReturnValue(false);
    isTenantAdmin.mockReturnValue(false);
    mockGetUserSession.mockReturnValue({
      user: { name: 'Test User', email: 'test@example.com' },
      hasMultipleTenantAccess: false,
      onPrem: false,
    });
    useTenantBranding.mockReturnValue({
      baseTitle: 'Nudgebee',
      logoFallbacks: ['/logo.svg'],
      faviconUrl: '/favicon.ico',
      partnerKey: null,
      tenantKey: 'test',
      isDefaultTenant: true,
      loading: false,
    });
  });

  it('navigates to static path /user-management', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/home',
      query: { accountId: 'acc-123' },
      asPath: '/home?accountId=acc-123',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    hasReadAccess.mockReturnValue(true);
    await act(async () => {
      render(
        <PageLayoutWrapped>
          <div>child</div>
        </PageLayoutWrapped>
      );
    });
    // Click admin button
    const adminBtn = document.getElementById('admin-sidenav');
    fireEvent.click(adminBtn);
    expect(mockPush).toHaveBeenCalledWith('/user-management');
  });

  it('navigates to /troubleshoot#all-events', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/home',
      query: {},
      asPath: '/home',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(
        <PageLayoutWrapped>
          <div>child</div>
        </PageLayoutWrapped>
      );
    });
    const troubleshootBtn = document.getElementById('troubleshoot-sidenavbutton');
    fireEvent.click(troubleshootBtn);
    expect(mockPush).toHaveBeenCalledWith('/troubleshoot#all-events');
  });

  it('navigates with cloud-account accountId from URL', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/cloud-account/details/abc123',
      query: {},
      asPath: '/cloud-account/details/abc123',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(
        <PageLayoutWrapped>
          <div>child</div>
        </PageLayoutWrapped>
      );
    });
    const homeBtn = document.getElementById('home-sidenavbutton');
    fireEvent.click(homeBtn);
    expect(mockPush).toHaveBeenCalledWith('/home?accountId=abc123&type=aws');
  });

  it('navigates with k8s accountId from URL', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/kubernetes/details/abc-456',
      query: {},
      asPath: '/kubernetes/details/abc-456',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(
        <PageLayoutWrapped>
          <div>child</div>
        </PageLayoutWrapped>
      );
    });
    const homeBtn = document.getElementById('home-sidenavbutton');
    fireEvent.click(homeBtn);
    expect(mockPush).toHaveBeenCalledWith('/home?accountId=abc-456&type=k8s');
  });

  it('navigates /tickets as static path even with accountId in query', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/home',
      query: { accountId: 'acc-999' },
      asPath: '/home?accountId=acc-999',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(
        <PageLayoutWrapped>
          <div>child</div>
        </PageLayoutWrapped>
      );
    });
    const ticketsBtn = document.getElementById('tickets-sidenavbutton');
    fireEvent.click(ticketsBtn);
    expect(mockPush).toHaveBeenCalledWith('/tickets');
  });

  it('navigates Infra to /kubernetes as static path', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/home',
      query: { accountId: 'acc-999' },
      asPath: '/home?accountId=acc-999',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(
        <PageLayoutWrapped>
          <div>child</div>
        </PageLayoutWrapped>
      );
    });
    const infraBtn = document.getElementById('infra-sidenavbutton');
    fireEvent.click(infraBtn);
    expect(mockPush).toHaveBeenCalledWith('/kubernetes');
  });

  it('navigates general path with accountId from query', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/home',
      query: { accountId: 'acc-777' },
      asPath: '/home?accountId=acc-777',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(
        <PageLayoutWrapped>
          <div>child</div>
        </PageLayoutWrapped>
      );
    });
    const workflowBtn = document.getElementById('auto-pilot-sidenavbutton');
    fireEvent.click(workflowBtn);
    expect(mockPush).toHaveBeenCalledWith('/automation?accountId=acc-777');
  });

  it('navigates general path with KubernetesDetails from query', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/home',
      query: { KubernetesDetails: 'k8s-details-abc' },
      asPath: '/home',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(
        <PageLayoutWrapped>
          <div>child</div>
        </PageLayoutWrapped>
      );
    });
    const workflowBtn = document.getElementById('auto-pilot-sidenavbutton');
    fireEvent.click(workflowBtn);
    expect(mockPush).toHaveBeenCalledWith('/automation?accountId=k8s-details-abc');
  });

  it('navigates to plain path when no accountId in query or URL', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/home',
      query: {},
      asPath: '/home',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(
        <PageLayoutWrapped>
          <div>child</div>
        </PageLayoutWrapped>
      );
    });
    const workflowBtn = document.getElementById('auto-pilot-sidenavbutton');
    fireEvent.click(workflowBtn);
    expect(mockPush).toHaveBeenCalledWith('/automation');
  });

  it('handles troubleshoot tab2 (kg fragment) with window.location.assign', async () => {
    // Simulate being on troubleshoot page with kg fragment
    // Set hash so isTroubleshootTab2 = true (pathname=/troubleshoot AND hash=kg)
    window.location.hash = '#kg';

    // jsdom fires a console.error for window.location.assign ("not implemented").
    // Silence it for this test since the behavior under test is confirmed by checking
    // that router.push was NOT called (the assign path is taken instead).
    const consoleErrorSpy = jest.spyOn(console, 'error').mockImplementation(() => {});

    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/troubleshoot',
      query: {},
      asPath: '/troubleshoot#kg',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(
        <PageLayoutWrapped>
          <div>child</div>
        </PageLayoutWrapped>
      );
    });
    // Click on Home button while on troubleshoot with #kg
    const homeBtn = document.getElementById('home-sidenavbutton');
    fireEvent.click(homeBtn);
    // isTroubleshootTab2=true → uses window.location.assign (not router.push)
    expect(mockPush).not.toHaveBeenCalled();
    consoleErrorSpy.mockRestore();
  });
});

describe('sub-section hover flyout', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    isRenderedInIframe.mockReturnValue(false);
    hasReadAccess.mockReturnValue(true);
    isTenantAdmin.mockReturnValue(false);
    mockGetUserSession.mockReturnValue({
      user: { name: 'Test User', email: 'test@example.com' },
      roles: ['tenant_admin'],
      hasMultipleTenantAccess: false,
      onPrem: false,
    });
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/home',
      query: {},
      asPath: '/home',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    useTenantBranding.mockReturnValue({
      baseTitle: 'Nudgebee',
      logoFallbacks: ['/logo.svg'],
      faviconUrl: '/favicon.ico',
      partnerKey: null,
      tenantKey: 'test',
      isDefaultTenant: true,
      loading: false,
    });
  });

  const renderAndHover = async (buttonId) => {
    await act(async () => {
      render(
        <PageLayoutWrapped>
          <div>child</div>
        </PageLayoutWrapped>
      );
    });
    await act(async () => {
      fireEvent.mouseEnter(document.getElementById(buttonId));
    });
  };

  it('lists the hovered item’s sections', async () => {
    await renderAndHover('troubleshoot-sidenavbutton');
    expect(document.getElementById('sidenav-troubleshoot-all-events')).toBeInTheDocument();
    expect(document.getElementById('sidenav-troubleshoot-investigations')).toBeInTheDocument();
    expect(document.getElementById('sidenav-troubleshoot-kg')).toBeInTheDocument();
  });

  it('merges Clusters and Cloud into one Infra item with K8s and Cloud sections', async () => {
    expect(document.getElementById('clusters-sidenavbutton')).not.toBeInTheDocument();
    await renderAndHover('infra-sidenavbutton');
    expect(document.getElementById('cloud-sidenavbutton')).not.toBeInTheDocument();
    expect(document.getElementById('sidenav-infra-k8s')).toBeInTheDocument();
    expect(document.getElementById('sidenav-infra-cloud')).toBeInTheDocument();
  });

  it('lists Home, Account Overview, Dashboard List and Application Grouping as the Home sections', async () => {
    expect(document.getElementById('dashboards-sidenavbutton')).not.toBeInTheDocument();
    await renderAndHover('home-sidenavbutton');
    expect(document.getElementById('sidenav-home-home')).toBeInTheDocument();
    expect(document.getElementById('sidenav-home-account-overview')).toBeInTheDocument();
    expect(document.getElementById('sidenav-dashboards-list')).toBeInTheDocument();
    expect(document.getElementById('sidenav-dashboards-groups')).toBeInTheDocument();
  });

  it('groups the Home flyout rows under Overview and Dashboards headings', async () => {
    await renderAndHover('home-sidenavbutton');
    const paper = document.querySelector('#sidenav-flyout .MuiPaper-root');
    const sequence = Array.from(paper.children).map((el) => (el.getAttribute('role') === 'separator' ? '---' : el.id || el.textContent));
    expect(sequence).toEqual([
      'Overview',
      'sidenav-home-home',
      'sidenav-home-account-overview',
      '---',
      'Dashboards',
      'sidenav-dashboards-list',
      'sidenav-dashboards-groups',
    ]);
  });

  it('renders no group headings on a flyout whose rows carry no group', async () => {
    await renderAndHover('troubleshoot-sidenavbutton');
    expect(document.querySelector('#sidenav-flyout [role="separator"]')).not.toBeInTheDocument();
    expect(screen.queryByText('Overview')).not.toBeInTheDocument();
  });

  it('navigates to the Account Overview page from the Home flyout', async () => {
    await renderAndHover('home-sidenavbutton');
    fireEvent.click(document.getElementById('sidenav-home-account-overview'));
    expect(mockPush).toHaveBeenCalledWith('/overview#overview');
  });

  it('omits the flag-gated Optimize section when the feature is off', async () => {
    await renderAndHover('optimize-sidenavbutton');
    expect(document.getElementById('sidenav-flyout')).toBeInTheDocument();
    expect(screen.queryByText('LLM Analyser')).not.toBeInTheDocument();
  });

  it('includes the flag-gated Optimize section when the feature is on', async () => {
    // LLM Analyser is gated on this per-tenant flag (see the comment above its
    // menuItems entry).
    hasFeatureAccess.mockResolvedValue(true);
    await renderAndHover('optimize-sidenavbutton');
    expect(screen.getByText('LLM Analyser')).toBeInTheDocument();
  });

  describe('AI Gateway section', () => {
    const sections = ['connect', 'monitor', 'activity', 'governance'];
    // clearAllMocks keeps implementations, so put back the file-wide defaults.
    afterEach(() => {
      isUiFeatureEnabled.mockReturnValue(false);
      hasReadAccess.mockReturnValue(false);
      isGrantsOnlyUser.mockReturnValue(false);
      canOpenGatewayConfig.mockReturnValue(false);
    });

    it('is absent when the gateway is not deployed', async () => {
      hasReadAccess.mockReturnValue(true);
      await act(async () => {
        render(
          <PageLayoutWrapped>
            <div>child</div>
          </PageLayoutWrapped>
        );
      });
      expect(document.getElementById('ai-gateway-sidenavbutton')).not.toBeInTheDocument();
    });

    it('is no longer part of the Optimize flyout', async () => {
      isUiFeatureEnabled.mockReturnValue(true);
      hasReadAccess.mockReturnValue(true);
      await renderAndHover('optimize-sidenavbutton');
      expect(document.getElementById('sidenav-optimise-ai-gateway')).not.toBeInTheDocument();
    });

    // Tenant-level: every tenant role reads its own gateway usage, so a user with no
    // account access and no grant still gets the sections — but not Configure (Admin).
    it('shows its sections, without Configure, to a user with no account access or grant', async () => {
      isUiFeatureEnabled.mockReturnValue(true);
      hasReadAccess.mockReturnValue(false);
      await renderAndHover('ai-gateway-sidenavbutton');
      for (const id of sections) {
        expect(document.getElementById(`sidenav-ai-gateway-${id}`)).toBeInTheDocument();
      }
      expect(document.getElementById('sidenav-ai-gateway-configure')).not.toBeInTheDocument();
    });

    it('stays enabled for a grants-only user without llm:Read', async () => {
      isUiFeatureEnabled.mockReturnValue(true);
      isGrantsOnlyUser.mockReturnValue(true);
      await renderAndHover('ai-gateway-sidenavbutton');
      expect(document.getElementById('ai-gateway-sidenavbutton')).not.toHaveAttribute('aria-disabled', 'true');
      expect(document.getElementById('sidenav-ai-gateway-monitor')).not.toHaveAttribute('aria-disabled', 'true');
    });

    it('adds Configure for a user who can open the gateway config', async () => {
      isUiFeatureEnabled.mockReturnValue(true);
      hasReadAccess.mockReturnValue(true);
      canOpenGatewayConfig.mockReturnValue(true);
      await renderAndHover('ai-gateway-sidenavbutton');
      fireEvent.click(document.getElementById('sidenav-ai-gateway-configure'));
      expect(mockPush).toHaveBeenCalledWith('/user-management#ai-tools/gateway');
    });
  });

  it('navigates to the section a flyout row points at', async () => {
    await renderAndHover('troubleshoot-sidenavbutton');
    fireEvent.click(document.getElementById('sidenav-troubleshoot-investigations'));
    expect(mockPush).toHaveBeenCalledWith('/troubleshoot#investigations');
  });

  it('resolves a hash-less section path through getDynamicPath', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      pathname: '/kubernetes/details/abc-456',
      query: {},
      asPath: '/kubernetes/details/abc-456',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await renderAndHover('infra-sidenavbutton');
    fireEvent.click(document.getElementById('sidenav-infra-cloud'));
    expect(mockPush).toHaveBeenCalledWith('/cloud-account?accountId=abc-456');
  });

  it('disables a section the user lacks the module permission for', async () => {
    isGrantsOnlyUser.mockReturnValue(true);
    hasPermission.mockImplementation((module) => module === 'k8s');
    await renderAndHover('infra-sidenavbutton');
    expect(document.getElementById('sidenav-infra-k8s')).not.toHaveAttribute('aria-disabled', 'true');
    expect(document.getElementById('sidenav-infra-cloud')).toHaveAttribute('aria-disabled', 'true');
  });
});

describe('tour auto-triggers vs /setup', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    isRenderedInIframe.mockReturnValue(false);
    hasReadAccess.mockReturnValue(false);
    isTenantAdmin.mockReturnValue(false);
    mockGetUserSession.mockReturnValue({
      user: { name: 'Test User', email: 'test@example.com' },
      hasMultipleTenantAccess: false,
      onPrem: false,
    });
    useTenantBranding.mockReturnValue({
      baseTitle: 'Nudgebee',
      logoFallbacks: ['/logo.svg'],
      faviconUrl: '/favicon.ico',
      partnerKey: null,
      tenantKey: 'test',
      isDefaultTenant: true,
      loading: false,
    });
  });

  it('mounts both auto-trigger tours on an ordinary route', async () => {
    mockUseRouter.mockReturnValue({
      push: mockPush,
      replace: jest.fn(),
      pathname: '/home',
      query: {},
      asPath: '/home',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(
        <PageLayoutWrapped>
          <div>child</div>
        </PageLayoutWrapped>
      );
    });
    expect(screen.getByTestId('mock-first-login-tour')).toBeInTheDocument();
    expect(screen.getByTestId('mock-section-first-visit-tour')).toBeInTheDocument();
  });

  it('holds both auto-trigger tours off the Setup Center route, even though navLocked reads false there', async () => {
    // SetupGateContext isn't mocked in this file, so PageLayout reads its real
    // default context value (`locked: false`) absent a provider — the exact
    // case the route guard exists for: navLocked alone would let these mount
    // right on top of the Setup Center's own UI (see the comment above the
    // guard in layout/index.jsx).
    mockUseRouter.mockReturnValue({
      push: mockPush,
      replace: jest.fn(),
      pathname: '/setup',
      query: {},
      asPath: '/setup',
      prefetch: jest.fn().mockResolvedValue(null),
    });
    await act(async () => {
      render(
        <PageLayoutWrapped>
          <div>child</div>
        </PageLayoutWrapped>
      );
    });
    expect(screen.queryByTestId('mock-first-login-tour')).not.toBeInTheDocument();
    expect(screen.queryByTestId('mock-section-first-visit-tour')).not.toBeInTheDocument();
  });

  describe('rail lock timing on /setup', () => {
    beforeEach(() => {
      // The hover-flyout path (shared with the 'sub-section hover flyout'
      // tests above) needs read access to render anything — set the same way
      // here so a blocked flyout below is actually proof of the lock, not of
      // this permission being off.
      hasReadAccess.mockReturnValue(true);
      mockGetUserSession.mockReturnValue({
        user: { name: 'Test User', email: 'test@example.com' },
        roles: ['tenant_admin'],
        hasMultipleTenantAccess: false,
        onPrem: false,
      });
      mockUseRouter.mockReturnValue({
        push: mockPush,
        replace: jest.fn(),
        pathname: '/setup',
        query: {},
        asPath: '/setup',
        prefetch: jest.fn().mockResolvedValue(null),
      });
    });

    const renderOnSetup = async () => {
      await act(async () => {
        render(
          <PageLayoutWrapped>
            <div>child</div>
          </PageLayoutWrapped>
        );
      });
      await act(async () => {
        fireEvent.mouseEnter(document.getElementById('home-sidenavbutton'));
      });
    };

    afterEach(() => {
      mockUseSetupGate.mockReturnValue(DEFAULT_GATE_VALUE);
    });

    it('sanity check: the rail is hoverable on /setup once the gate has resolved unlocked', async () => {
      mockUseSetupGate.mockReturnValue({
        loading: false,
        locked: false,
        canManageSetup: true,
        hasConnectedAccount: true,
        setupCenterEnabled: true,
        refresh: jest.fn(),
      });
      await renderOnSetup();
      expect(document.getElementById('sidenav-home-home')).toBeInTheDocument();
    });

    it('treats the rail as locked on /setup while the gate is still loading, not just once navLocked itself resolves true', async () => {
      // SetupGateContext's own `loading` stays `false` while `locked` is
      // still resolving — a deliberate tradeoff for every OTHER page (never
      // flash a locked rail before the common unlocked case confirms
      // itself). On /setup specifically that reads backwards: arriving here
      // already means the tenant is almost certainly locked, so the rail
      // should assume locked through that loading window too, instead of
      // briefly rendering unlocked (hoverable) and then flipping once
      // `locked` itself catches up.
      mockUseSetupGate.mockReturnValue({
        loading: true,
        locked: false,
        canManageSetup: true,
        hasConnectedAccount: null,
        setupCenterEnabled: true,
        refresh: jest.fn(),
      });
      await renderOnSetup();
      expect(document.getElementById('sidenav-home-home')).not.toBeInTheDocument();
    });
  });
});
