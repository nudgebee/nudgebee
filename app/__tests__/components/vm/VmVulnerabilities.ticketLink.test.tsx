import React from 'react';
import { act, fireEvent, render, screen } from '@testing-library/react';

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
jest.mock('@lib/auth', () => ({ canCreateTicket: () => true, hasWriteAccess: () => false }));
jest.mock('@hooks/useTenantBranding', () => ({ useTenantBranding: () => ({ assistantName: 'Nubi' }) }));
jest.mock('@components/recommendations/security/askNubi', () => ({
  AskNubiIconButton: () => null,
  findingPromptContext: () => '',
  useAskNubiAboutSecurityFinding: () => jest.fn(),
}));
jest.mock('@components/recommendations/security/dismissal', () => ({
  dismissMenuEntry: () => null,
  useRecommendationDismissal: () => ({ toggle: jest.fn(), modal: null }),
}));
jest.mock('@components/recommendations/security/SecurityFindingPanel', () => ({ __esModule: true, default: () => null }));
jest.mock('@shared/buttons/DownloadButton', () => ({ __esModule: true, default: () => null }));
jest.mock('@shared/format/Datetime', () => ({ __esModule: true, default: () => null }));
jest.mock('@ui/FilterDropdown', () => ({ __esModule: true, default: () => null }));
// The row menu as plain buttons, so the test can pick Create Ticket.
jest.mock('@ui/ThreeDotsMenu', () => ({
  __esModule: true,
  default: (props: any) => (
    <div>
      {props.menuItems.map((item: any) => (
        <button key={item.id} onClick={() => props.onMenuClick(item, props.data)}>
          {props.id}:{item.id}
        </button>
      ))}
    </div>
  ),
}));
// Exposes what the table hands the ticket form, which is what gets sent.
jest.mock('@components/tickets/TicketCreatePopupForm', () => ({
  __esModule: true,
  default: (props: any) => (
    <pre data-testid='ticket-form' data-account={props.ticketData.accountId}>
      {props.ticketData.description}
    </pre>
  ),
}));

import VmVulnerabilities, { findingHref, ticketDescription } from '@components/vm/VmVulnerabilities';

const apiVm = require('@api1/vm').default;

const finding = {
  id: 'f-1',
  account_id: 'acc-2',
  resource_id: 'vm-42',
  resource_name: 'web-2',
  severity: 'High',
  severity_weight: 4,
  status: 'Open',
  account_object_id: 'o-1',
  updated_at: '2026-11-16T00:00:00Z',
  created_at: '2026-11-16T00:00:00Z',
  recommendation: { vuln_id: 'CVE-2026-64564', package: { name: 'openssl', version: '3.0.2' }, fixed_version: '3.0.15' },
};

describe('a ticket raised from a VM vulnerability links back to the finding', () => {
  it('builds the link to the finding’s account, VM and CVE on the Vulnerabilities tab', () => {
    expect(findingHref(finding, 'https://app.example.com')).toBe(
      'https://app.example.com/vm?accountId=acc-2&vmId=vm-42&vulnId=CVE-2026-64564#vulnerabilities'
    );
  });

  it('encodes ids that are not URL-safe', () => {
    const odd = { ...finding, resource_id: 'vm a&b', recommendation: { vuln_id: 'GHSA-xx#1' } };
    const url = new URL(findingHref(odd, 'https://app.example.com'));
    expect(url.searchParams.get('vmId')).toBe('vm a&b');
    expect(url.searchParams.get('vulnId')).toBe('GHSA-xx#1');
    expect(url.hash).toBe('#vulnerabilities');
  });

  it('ends the ticket body with the link as a bare URL', () => {
    const body = ticketDescription({ ...finding, recommendation: { ...finding.recommendation, description: 'A flaw in openssl.' } });
    expect(body.split('\n').pop()).toBe(
      `**View finding**: ${window.location.origin}/vm?accountId=acc-2&vmId=vm-42&vulnId=CVE-2026-64564#vulnerabilities`
    );
    expect(body).not.toMatch(/\]\(http/);
  });

  it('sends the link for the finding’s own account from the cross-account table', async () => {
    apiVm.listVulnerabilities.mockResolvedValue({ rows: [finding], total: 1 });
    apiVm.listVulnerabilityGroups.mockResolvedValue({ rows: [], total: 0 });
    render(<VmVulnerabilities accountId={['acc-1', 'acc-2']} accountsById={{ 'acc-2': 'prod-vms' }} />);

    const createTicket = await screen.findByText('vm-vulnerability-actions-f-1:create-ticket');
    act(() => {
      fireEvent.click(createTicket);
    });

    const form = screen.getByTestId('ticket-form');
    expect(form).toHaveAttribute('data-account', 'acc-2');
    expect(form.textContent).toContain(
      `**View finding**: ${window.location.origin}/vm?accountId=acc-2&vmId=vm-42&vulnId=CVE-2026-64564#vulnerabilities`
    );
  });
});
