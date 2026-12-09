import React from 'react';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import ConfigurationManager from '../ConfigurationManager';

jest.mock('@api1/workflow', () => ({
  __esModule: true,
  default: { listConfigs: jest.fn(), saveConfig: jest.fn(), deleteConfig: jest.fn() },
}));

jest.mock('@lib/auth', () => ({
  hasPermission: () => false,
  hasWriteAccess: jest.fn(() => true),
  isTenantAdmin: () => true,
}));

import apiWorkflow from '@api1/workflow';
import { hasWriteAccess } from '@lib/auth';

const mockList = (apiWorkflow as any).listConfigs as jest.Mock;
const mockSave = (apiWorkflow as any).saveConfig as jest.Mock;
const mockDelete = (apiWorkflow as any).deleteConfig as jest.Mock;

const ACCOUNTS = [
  { value: 'acct-1', label: 'Account One' },
  { value: 'acct-2', label: 'Account Two' },
];

const openFormAndFill = async () => {
  const add = await screen.findByRole('button', { name: /Add Config/ });
  await waitFor(() => expect(add).toBeEnabled());
  fireEvent.click(add);
  fireEvent.change(await screen.findByPlaceholderText('Enter configuration key'), { target: { value: 'k' } });
  fireEvent.change(screen.getByPlaceholderText('Enter configuration value'), { target: { value: 'v' } });
};

describe('ConfigurationManager account-scoped save', () => {
  beforeEach(() => {
    mockList.mockReset().mockResolvedValue({ data: { config_list: [] } });
    mockSave.mockReset().mockResolvedValue({ data: { config_save: { id: 'new-id' } } });
  });

  it('blocks saving an account-scoped config when no account is selected', async () => {
    render(<ConfigurationManager accountOptions={ACCOUNTS} open onClose={jest.fn()} />);
    await openFormAndFill();

    expect(screen.getByText('Account is required for an account-scoped configuration')).toBeInTheDocument();
    const save = screen.getByRole('button', { name: 'Save Configuration' });
    expect(save).toBeDisabled();
    fireEvent.click(save);
    expect(mockSave).not.toHaveBeenCalled();
  });

  it('saves with the account id when one is selected', async () => {
    render(<ConfigurationManager accountOptions={[ACCOUNTS[0]]} open onClose={jest.fn()} />);
    await openFormAndFill();

    const save = screen.getByRole('button', { name: 'Save Configuration' });
    expect(save).toBeEnabled();
    fireEvent.click(save);
    await waitFor(() => expect(mockSave).toHaveBeenCalledWith('acct-1', expect.objectContaining({ key: 'k', value: 'v' })));
  });
});

// #41486: Configs opened from the Automations list ignored the account already
// selected on the page and told the user to "try refreshing".
describe('ConfigurationManager starting account', () => {
  beforeEach(() => {
    mockList.mockReset().mockResolvedValue({ data: { config_list: [] } });
  });

  it("opens on the page's account and lists its configs", async () => {
    render(<ConfigurationManager accountOptions={ACCOUNTS} defaultAccountId='acct-2' open onClose={jest.fn()} />);
    await waitFor(() => expect(mockList).toHaveBeenCalledWith('acct-2'));
    expect(screen.getByText('Account Two')).toBeInTheDocument();
    expect(await screen.findByText('No configs in this account yet')).toBeInTheDocument();
    expect(screen.queryByText(/try refreshing/)).not.toBeInTheDocument();
  });

  it("picks the page's account once the account list arrives after mount", async () => {
    const { rerender } = render(<ConfigurationManager accountOptions={[]} defaultAccountId='acct-2' open={false} onClose={jest.fn()} />);
    rerender(<ConfigurationManager accountOptions={ACCOUNTS} defaultAccountId='acct-2' open onClose={jest.fn()} />);
    await waitFor(() => expect(mockList).toHaveBeenCalledWith('acct-2'));
  });

  it("reopens on the page's account when it changed since the last open", async () => {
    const onClose = jest.fn();
    const { rerender } = render(<ConfigurationManager accountOptions={ACCOUNTS} defaultAccountId='acct-1' open onClose={onClose} />);
    await waitFor(() => expect(mockList).toHaveBeenCalledWith('acct-1'));
    rerender(<ConfigurationManager accountOptions={ACCOUNTS} defaultAccountId='acct-2' open={false} onClose={onClose} />);
    rerender(<ConfigurationManager accountOptions={ACCOUNTS} defaultAccountId='acct-2' open onClose={onClose} />);
    await waitFor(() => expect(mockList).toHaveBeenLastCalledWith('acct-2'));
  });

  it("ignores a page account the user can't write configs in", async () => {
    render(<ConfigurationManager accountOptions={ACCOUNTS} defaultAccountId='acct-other' open onClose={jest.fn()} />);
    await waitFor(() => expect(mockList).toHaveBeenCalledTimes(2));
    expect(mockList).not.toHaveBeenCalledWith('acct-other');
  });

  it('shows an empty all-accounts list instead of suggesting a refresh', async () => {
    render(<ConfigurationManager accountOptions={ACCOUNTS} open onClose={jest.fn()} />);
    expect(await screen.findByText('No account configs yet')).toBeInTheDocument();
    expect(screen.queryByText(/try refreshing/)).not.toBeInTheDocument();
  });

  it('leaves the Tenant (shared) view unchanged', async () => {
    render(<ConfigurationManager accountOptions={ACCOUNTS} open onClose={jest.fn()} />);
    fireEvent.click(await screen.findByRole('radio', { name: 'Tenant (shared)' }));
    await waitFor(() => expect(mockList).toHaveBeenCalledWith(''));
    expect(screen.queryByText('No account configs yet')).not.toBeInTheDocument();
  });
});

const row = (id: string, key: string, account_id: string | null) => ({
  id,
  key,
  value: 'v',
  type: 'config',
  account_id,
  created_at: '2026-11-01T00:00:00Z',
  updated_at: '2026-11-01T00:00:00Z',
  created_by: 'u',
  updated_by: 'u',
});

describe('ConfigurationManager account column', () => {
  beforeEach(() => {
    // The backend merges tenant rows into an account list; the account view drops them.
    mockList.mockReset().mockImplementation(async (accountId: string) => ({
      data: {
        config_list: accountId
          ? [row(`${accountId}-k`, `key-${accountId}`, accountId), row('t', 'tenant-key', null)]
          : [row('t', 'tenant-key', null)],
      },
    }));
  });

  it('lists every account, with its name, when no account is selected', async () => {
    render(<ConfigurationManager accountOptions={ACCOUNTS} open onClose={jest.fn()} />);
    expect(await screen.findByText('key-acct-1')).toBeInTheDocument();
    expect(screen.getByText('key-acct-2')).toBeInTheDocument();
    expect(screen.getByRole('columnheader', { name: 'Account' })).toBeInTheDocument();
    expect(screen.getByText('Account One')).toBeInTheDocument();
    expect(screen.getAllByText('Account Two').length).toBeGreaterThan(0);
    expect(screen.queryByText('tenant-key')).not.toBeInTheDocument();
    expect(mockList).toHaveBeenCalledWith('acct-1');
    expect(mockList).toHaveBeenCalledWith('acct-2');
  });

  // With every account listed, the picker is empty: edits and deletes must use the row's own account.
  const openRowMenuItem = async (key: string, item: string) => {
    const tableRow = (await screen.findByText(key)).closest('tr') as HTMLElement;
    fireEvent.click(within(tableRow).getByRole('button', { name: 'More actions' }));
    fireEvent.click(await within(tableRow).findByText(item));
  };

  it("deletes a row in the all-accounts list from that row's account", async () => {
    mockDelete.mockReset().mockResolvedValue({ data: { config_delete: { message: 'ok' } } });
    render(<ConfigurationManager accountOptions={ACCOUNTS} open onClose={jest.fn()} />);
    await openRowMenuItem('key-acct-2', 'Delete');
    fireEvent.click(await screen.findByRole('button', { name: 'Delete Configuration' }));
    await waitFor(() => expect(mockDelete).toHaveBeenCalledWith('acct-2', 'key-acct-2'));
  });

  it("saves an edit in the all-accounts list to that row's account", async () => {
    mockSave.mockReset().mockResolvedValue({ data: { config_save: { id: 'acct-2-k' } } });
    render(<ConfigurationManager accountOptions={ACCOUNTS} open onClose={jest.fn()} />);
    await openRowMenuItem('key-acct-2', 'Edit');
    fireEvent.change(await screen.findByPlaceholderText('Enter configuration value'), { target: { value: 'v2' } });
    fireEvent.click(screen.getByRole('button', { name: 'Update Configuration' }));
    await waitFor(() => expect(mockSave).toHaveBeenCalledWith('acct-2', expect.objectContaining({ key: 'key-acct-2', value: 'v2' })));
  });

  it('offers no Edit/Delete on a tenant row to a writer of accounts only', async () => {
    // Write on the accounts, not on the tenant (an empty account id).
    (hasWriteAccess as jest.Mock).mockImplementation((id?: string) => !!id);
    try {
      render(<ConfigurationManager accountOptions={ACCOUNTS} open onClose={jest.fn()} />);
      const accountRow = (await screen.findByText('key-acct-1')).closest('tr') as HTMLElement;
      expect(within(accountRow).getByRole('button', { name: 'More actions' })).toBeInTheDocument();
      fireEvent.click(screen.getByRole('radio', { name: 'Tenant (shared)' }));
      const tenantRow = (await screen.findByText('tenant-key')).closest('tr') as HTMLElement;
      expect(within(tenantRow).queryByRole('button', { name: 'More actions' })).not.toBeInTheDocument();
    } finally {
      (hasWriteAccess as jest.Mock).mockImplementation(() => true);
    }
  });

  it('lists only the selected account', async () => {
    render(<ConfigurationManager accountOptions={ACCOUNTS} defaultAccountId='acct-2' open onClose={jest.fn()} />);
    expect(await screen.findByText('key-acct-2')).toBeInTheDocument();
    expect(screen.queryByText('key-acct-1')).not.toBeInTheDocument();
    expect(mockList).not.toHaveBeenCalledWith('acct-1');
  });
});
