import React from 'react';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import apiNotifications from '@api1/notification';
import Notifications from '../index';

jest.mock('@api1/notification', () => ({
  __esModule: true,
  default: {
    listRules: jest.fn(),
    upsertRule: jest.fn(),
    getDefaultPolicies: jest.fn(),
    getDailyEmailSettings: jest.fn(),
  },
}));
jest.mock('@api1/home', () => ({ __esModule: true, default: { getCloudAccounts: jest.fn(() => Promise.resolve([])) } }));
jest.mock('@api1/user', () => ({ __esModule: true, default: { getUserPreferencesTablePageSize: () => 10 } }));
jest.mock('@lib/auth', () => ({ canManage: () => true }));
jest.mock('@components/user-management/useAdminAction', () => ({ __esModule: true, default: () => undefined }));
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn() } }));
jest.mock('../rules/destinations', () => ({ ...jest.requireActual('../rules/destinations'), useDestinations: () => [] }));
jest.mock('../rules/RuleEditorModal', () => ({ __esModule: true, default: () => null }));
jest.mock('../rules/FallbackModal', () => ({ __esModule: true, default: () => null }));
jest.mock('../rules/TestNotificationModal', () => ({ __esModule: true, default: () => null }));
jest.mock('../rules/OnlySomeAccountsModal', () => ({ __esModule: true, default: () => null }));
jest.mock('../rules/DailyEmailSettingsModal', () => ({ __esModule: true, default: () => null }));
jest.mock('../rules/SendDailyEmailModal', () => ({ __esModule: true, default: () => null }));
jest.mock('../DeleteNotificationRuleModal', () => ({ __esModule: true, default: () => null }));

const api = apiNotifications as jest.Mocked<typeof apiNotifications>;

const row = (name: string, isActive: boolean) => ({
  id: `id-${name}`,
  name,
  source: 'troubleshoot',
  source_mode: 'list',
  scope_mode: 'all',
  is_suppressed: false,
  is_active: isActive,
});

const openMenu = async (name: string) => {
  fireEvent.click(await screen.findByRole('button', { name: `More actions for ${name}` }));
};

describe('rule row menu', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    api.listRules.mockResolvedValue({ rows: [row('Prod alerts', true), row('Old alerts', false)] });
    api.upsertRule.mockResolvedValue({ id: 'saved' });
    api.getDefaultPolicies.mockResolvedValue({ policies: [] });
    api.getDailyEmailSettings.mockResolvedValue({});
  });

  it('offers Turn off on an active rule and saves it inactive', async () => {
    render(<Notifications />);
    await openMenu('Prod alerts');

    expect(screen.queryByRole('menuitem', { name: 'Turn on', hidden: true })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('menuitem', { name: 'Turn off', hidden: true }));

    await waitFor(() => expect(api.upsertRule).toHaveBeenCalledTimes(1));
    expect(api.upsertRule).toHaveBeenCalledWith(expect.objectContaining({ id: 'id-Prod alerts', is_active: false }));
  });

  it('offers Turn on on an inactive rule and saves it active', async () => {
    render(<Notifications />);
    await openMenu('Old alerts');

    expect(screen.queryByRole('menuitem', { name: 'Turn off', hidden: true })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('menuitem', { name: 'Turn on', hidden: true }));

    await waitFor(() => expect(api.upsertRule).toHaveBeenCalledTimes(1));
    expect(api.upsertRule).toHaveBeenCalledWith(expect.objectContaining({ id: 'id-Old alerts', is_active: true }));
  });
});
