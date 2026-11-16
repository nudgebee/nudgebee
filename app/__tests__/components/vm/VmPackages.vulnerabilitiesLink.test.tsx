import React from 'react';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';

jest.mock('@api1/vm', () => ({
  __esModule: true,
  SEVERITY_ORDER: ['Critical', 'High', 'Medium', 'Low', 'Info'],
  default: { listPackages: jest.fn() },
}));

jest.mock('@api1/user', () => ({
  __esModule: true,
  default: { getUserPreferencesTablePageSize: jest.fn().mockReturnValue(10) },
}));

jest.mock('@utils/colors');

jest.mock('@shared/buttons/DownloadButton', () => ({ __esModule: true, default: () => null }));
jest.mock('@shared/format/Datetime', () => ({ __esModule: true, default: () => null }));
jest.mock('@ui/FilterDropdown', () => ({
  __esModule: true,
  default: ({ id, onSelect }: any) => <button data-testid={id} onClick={() => onSelect({ target: { value: 'vm-2' } })} />,
}));

import VmPackages from '@components/vm/VmPackages';

const apiVm = require('@api1/vm').default;

const pkg = (name: string, source_name: string, resource_ids: string[]) => ({
  os_family: 'ubuntu',
  os_version: '22.04',
  pkg_type: 'deb',
  name,
  version: '3.0.2-0ubuntu1.18',
  arch: 'amd64',
  epoch: null,
  source_name,
  source_version: '3.0.2-0ubuntu1.18',
  resource_ids,
  last_seen_at: '2026-11-16T00:00:00Z',
});

const hrefOf = (name: string) => screen.getByRole('link', { name }).getAttribute('href');

describe('VmPackages link to vulnerabilities', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    apiVm.listPackages.mockResolvedValue({
      rows: [pkg('openssl', 'openssl', ['vm-1', 'vm-2']), pkg('libssl3', 'openssl', ['vm-1'])],
      total: 2,
    });
  });

  it('opens the fleet-wide findings for the package a row names', async () => {
    render(<VmPackages accountId='acc-1' vmNames={{ 'vm-1': 'web-1', 'vm-2': 'web-2' }} />);

    expect(await screen.findByRole('link', { name: 'openssl' })).toBeInTheDocument();
    expect(hrefOf('openssl')).toBe('/vm?accountId=acc-1&packageName=openssl#vulnerabilities');
  });

  it('links a binary package to the source package its findings are filed under', async () => {
    render(<VmPackages accountId='acc-1' />);

    expect(await screen.findByRole('link', { name: 'libssl3' })).toBeInTheDocument();
    expect(hrefOf('libssl3')).toBe('/vm?accountId=acc-1&packageName=openssl#vulnerabilities');
  });

  it('keeps the VM the table is filtered to', async () => {
    render(<VmPackages accountId='acc-1' vmNames={{ 'vm-1': 'web-1', 'vm-2': 'web-2' }} />);
    await screen.findByRole('link', { name: 'openssl' });

    fireEvent.click(screen.getByTestId('vm-packages-vm'));

    await waitFor(() => expect(apiVm.listPackages).toHaveBeenLastCalledWith(expect.objectContaining({ cloudResourceId: 'vm-2' })));
    await waitFor(() => expect(hrefOf('openssl')).toBe('/vm?accountId=acc-1&packageName=openssl&vmId=vm-2#vulnerabilities'));
  });

  it('keeps the VM an expanded inventory row is pinned to', async () => {
    render(<VmPackages accountId='acc-1' cloudResourceId='vm-1' embedded />);

    expect(await screen.findByRole('link', { name: 'openssl' })).toBeInTheDocument();
    expect(hrefOf('openssl')).toBe('/vm?accountId=acc-1&packageName=openssl&vmId=vm-1#vulnerabilities');
  });
});
