import React from 'react';
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';

jest.mock('@api1/vm', () => ({
  __esModule: true,
  SEVERITY_ORDER: ['Critical', 'High', 'Medium', 'Low', 'Info'],
  default: { listVulnerabilities: jest.fn(), listVulnerabilityGroups: jest.fn(), listVms: jest.fn() },
}));

jest.mock('@api1/user', () => ({
  __esModule: true,
  default: { getUserPreferencesTablePageSize: jest.fn().mockReturnValue(10) },
}));

jest.mock('@utils/colors');
jest.mock('@lib/auth', () => ({ canCreateTicket: () => false, hasWriteAccess: () => false }));
jest.mock('@hooks/useTenantBranding', () => ({ useTenantBranding: () => ({ assistantName: 'Nubi' }) }));
jest.mock('@components/recommendations/security/askNubi', () => ({
  AskNubiIconButton: () => null,
  findingPromptContext: () => '',
  useAskNubiAboutSecurityFinding: () => jest.fn(),
}));
jest.mock('@components/recommendations/security/dismissal', () => ({
  dismissMenuEntry: () => ({}),
  useRecommendationDismissal: () => ({ toggle: jest.fn(), modal: null }),
}));
jest.mock('@components/recommendations/security/SecurityFindingPanel', () => ({ __esModule: true, default: () => null }));
jest.mock('@components/tickets/TicketCreatePopupForm', () => ({ __esModule: true, default: () => null }));
jest.mock('@shared/buttons/DownloadButton', () => ({ __esModule: true, default: () => null }));
jest.mock('@shared/format/Datetime', () => ({ __esModule: true, default: () => null }));
jest.mock('@ui/FilterDropdown', () => ({
  __esModule: true,
  default: (props: any) => (
    <div
      data-testid={props.id}
      data-value={props.value ?? ''}
      data-options={props.options.map((o: any) => o.value).join(',')}
      data-labels={props.options.map((o: any) => o.label).join(',')}
    >
      {props.options.map((o: any) => (
        <button key={o.value} onClick={() => props.onSelect({ target: { value: o.value } })}>
          {props.id}:{o.value}
        </button>
      ))}
      <button onClick={() => props.onSelect({ target: { value: null } })}>{props.id}:clear</button>
    </div>
  ),
}));

import VmVulnerabilities from '@components/vm/VmVulnerabilities';

const apiVm = require('@api1/vm').default;

const groups = (keys: string[]) => ({
  rows: keys.map((key) => ({ key, label: key, count: 1, max_severity_weight: 1, resource_names: [] })),
  total: keys.length,
});

describe('VmVulnerabilities landing from a Packages row', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    apiVm.listVulnerabilities.mockResolvedValue({ rows: [], total: 0 });
    apiVm.listVms.mockResolvedValue({ rows: [{ id: 'vm-quiet', name: 'quiet-1', resourse_id: 'i-quiet' }], total: 1 });
    apiVm.listVulnerabilityGroups.mockImplementation(({ grouping, cloudResourceId }: any) => {
      if (grouping === 'vm') return Promise.resolve(groups(['vm-busy']));
      if (cloudResourceId === 'vm-quiet') return Promise.resolve(groups([]));
      return Promise.resolve(groups(['openssl']));
    });
  });

  it('says a linked package with no findings has none, and keeps it in the Package filter', async () => {
    render(<VmVulnerabilities accountId='acc-1' packageName='zlib' />);

    expect(await screen.findByText('No open vulnerabilities in zlib')).toBeInTheDocument();
    expect(screen.queryByText('No vulnerabilities match these filters')).not.toBeInTheDocument();
    await waitFor(() => expect(screen.getByTestId('vm-vulnerability-package')).toHaveAttribute('data-options', 'zlib,openssl'));
    expect(screen.getByTestId('vm-vulnerability-package')).toHaveAttribute('data-value', 'zlib');
    expect(apiVm.listVulnerabilities).toHaveBeenLastCalledWith(expect.objectContaining({ packageName: 'zlib' }));
    expect(apiVm.listVms).not.toHaveBeenCalled();
  });

  it('keeps a linked package on the linked VM even when that VM has no findings, and names the VM', async () => {
    render(<VmVulnerabilities accountId='acc-1' cloudResourceId='vm-quiet' packageName='zlib' />);

    expect(await screen.findByText('No open vulnerabilities in zlib on quiet-1')).toBeInTheDocument();
    expect(screen.getByTestId('vm-vulnerability-vm')).toHaveAttribute('data-value', 'vm-quiet');
    expect(screen.getByTestId('vm-vulnerability-vm')).toHaveAttribute('data-labels', 'quiet-1,vm-busy');
    expect(screen.getByTestId('vm-vulnerability-package')).toHaveAttribute('data-value', 'zlib');
    expect(apiVm.listVms).toHaveBeenCalledWith(expect.objectContaining({ accountId: 'acc-1', resourceIds: ['vm-quiet'] }));
    expect(apiVm.listVulnerabilities).toHaveBeenLastCalledWith(expect.objectContaining({ cloudResourceId: 'vm-quiet', packageName: 'zlib' }));
  });

  it('still drops the package once the user picks a different VM that lacks it', async () => {
    apiVm.listVulnerabilityGroups.mockImplementation(({ grouping, cloudResourceId }: any) => {
      if (grouping === 'vm') return Promise.resolve(groups(['vm-busy']));
      if (cloudResourceId === 'vm-busy') return Promise.resolve(groups(['openssl']));
      return Promise.resolve(groups([]));
    });
    render(<VmVulnerabilities accountId='acc-1' cloudResourceId='vm-quiet' packageName='zlib' />);
    await screen.findByText('No open vulnerabilities in zlib on quiet-1');

    await act(async () => {
      fireEvent.click(screen.getByText('vm-vulnerability-vm:vm-busy'));
    });

    await waitFor(() => expect(screen.getByTestId('vm-vulnerability-package')).toHaveAttribute('data-value', ''));
    expect(apiVm.listVulnerabilities).toHaveBeenLastCalledWith(expect.objectContaining({ cloudResourceId: 'vm-busy', packageName: undefined }));
  });

  it('names each finding’s VM again once the VM a link arrived with is cleared', async () => {
    apiVm.listVulnerabilities.mockResolvedValue({
      rows: [
        {
          id: 'f-1',
          account_id: 'acc-1',
          resource_id: 'vm-other',
          resource_name: 'web-2',
          severity: 'High',
          severity_weight: 4,
          status: 'Open',
          account_object_id: 'o-1',
          updated_at: '2026-11-16T00:00:00Z',
          created_at: '2026-11-16T00:00:00Z',
          recommendation: { vuln_id: 'CVE-2023-5678', package: { name: 'openssl', type: 'deb', arch: 'amd64' } },
        },
      ],
      total: 1,
    });
    render(<VmVulnerabilities accountId='acc-1' cloudResourceId='vm-busy' packageName='openssl' />);
    expect(await screen.findByText('deb · amd64')).toBeInTheDocument();

    await act(async () => {
      fireEvent.click(screen.getByText('vm-vulnerability-vm:clear'));
    });

    expect(await screen.findByText('deb · amd64 · web-2')).toBeInTheDocument();
  });

  it('falls back to the filters message once a severity narrows the linked package', async () => {
    render(<VmVulnerabilities accountId='acc-1' packageName='zlib' />);
    await screen.findByText('No open vulnerabilities in zlib');

    fireEvent.click(screen.getByText('vm-vulnerability-severity:Critical'));

    expect(await screen.findByText('No vulnerabilities match these filters')).toBeInTheDocument();
  });
});
