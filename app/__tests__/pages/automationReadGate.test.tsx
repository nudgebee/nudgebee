import React from 'react';
import { render, screen } from '@testing-library/react';

// Which Automation tabs a user can open. Only a grants-only user (no built-in
// role) is gated on the workflows module, as in the sidebar; read-only roles
// read the listings (#44157).

let mockGrantsOnly = false;
let mockGrants: string[] = [];
let mockRoles: string[] = [];

jest.mock('@lib/auth', () => ({
  getUserSession: () => ({ roles: mockRoles }),
  isGrantsOnlyUser: () => mockGrantsOnly,
  hasPermission: (module: string, cls: string) => mockGrants.includes(`${module}:${cls}`),
  missingPermissionMessage: (p: string) => `You need the "${p}" permission.`,
}));
jest.mock('next/router', () => ({ useRouter: () => ({ asPath: '/automation', isReady: true, push: jest.fn() }) }));
jest.mock('@shared/AccountGuard', () => ({ withAccountGuard: (C: React.ComponentType) => C }));
jest.mock('@components/common/navigation/AnchorComponent', () => ({ __esModule: true, default: () => null }));
jest.mock('@components/common/navigation/PermissionDeniedContent', () => ({
  __esModule: true,
  default: ({ message }: { message: string }) => <div data-testid='denied'>{message}</div>,
}));
jest.mock('@components/workflow/WorkflowListing', () => ({ __esModule: true, default: () => <div data-testid='listing' /> }));
jest.mock('@components/workflow/TaskRunner', () => ({ __esModule: true, default: () => null }));
jest.mock('@components/workflow/execution-dashboard/ExecutionDashboard', () => ({ __esModule: true, default: () => null }));
jest.mock('@assets', () => ({ AutomateBlue: '', PlayCircleIcon: '', dashboardIcon1: '' }));

// eslint-disable-next-line @typescript-eslint/no-var-requires
const Automation = require('@pages/automation').default;

beforeEach(() => {
  mockGrantsOnly = false;
  mockGrants = [];
  mockRoles = [];
});

describe('the Automations tab', () => {
  it.each(['account_admin_readonly', 'tenant_admin_readonly', 'k8s_namespace_admin_readonly'])('opens for %s', (role) => {
    mockRoles = [role];
    render(<Automation />);
    expect(screen.getByTestId('listing')).toBeInTheDocument();
    expect(screen.queryByTestId('denied')).not.toBeInTheDocument();
  });

  it('is denied to a grants-only user without a workflows grant', () => {
    mockGrantsOnly = true;
    render(<Automation />);
    expect(screen.getByTestId('denied')).toHaveTextContent('workflows:Read');
  });

  it('opens for a grants-only user holding workflows:Read', () => {
    mockGrantsOnly = true;
    mockGrants = ['workflows:Read'];
    render(<Automation />);
    expect(screen.getByTestId('listing')).toBeInTheDocument();
  });
});
