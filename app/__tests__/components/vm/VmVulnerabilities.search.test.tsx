import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import VmVulnerabilities from '@components/vm/VmVulnerabilities';
import apiVm from '@api1/vm';

jest.mock('@api1/vm', () => ({
  __esModule: true,
  SEVERITY_ORDER: ['Critical', 'High'],
  default: { listVulnerabilities: jest.fn(), listVulnerabilityGroups: jest.fn(), listVms: jest.fn() },
}));
jest.mock('@hooks/useTenantBranding', () => ({ useTenantBranding: () => ({ assistantName: 'Nubi' }) }));
jest.mock('@components/recommendations/security/askNubi', () => ({
  AskNubiIconButton: () => null,
  findingPromptContext: () => '',
  useAskNubiAboutSecurityFinding: () => jest.fn(),
}));
jest.mock('@components/tickets/TicketCreatePopupForm', () => ({ __esModule: true, default: () => null }));
jest.mock('next-auth/react', () => ({ useSession: () => ({ data: null }) }));
jest.mock('next/router', () => ({ useRouter: () => ({ push: jest.fn(), query: {} }) }));

const CVE = 'CVE-2026-78904';

const typeSearch = (text: string) => {
  const box = screen.getByPlaceholderText('Search By Vulnerability ID');
  fireEvent.change(box, { target: { value: text } });
  fireEvent.keyDown(box, { key: 'Enter' });
};

// #44761: a CVE id typed on the Vulnerabilities tab narrows the findings, in
// the flat list and in a grouped row's drill-down.
describe('VmVulnerabilities vulnerability id search', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    (apiVm.listVulnerabilities as jest.Mock).mockResolvedValue({ rows: [], total: 0 });
    (apiVm.listVulnerabilityGroups as jest.Mock).mockResolvedValue({
      rows: [{ key: 'vm-1', label: 'web-1', count: 1, max_severity_weight: 5, resource_names: [] }],
      total: 1,
    });
  });

  it('narrows the flat list by the typed id, trimmed, and says nothing matches', async () => {
    render(<VmVulnerabilities accountId='acc' />);
    await screen.findByText('No open vulnerabilities');

    typeSearch(`  ${CVE} `);

    await waitFor(() => expect(apiVm.listVulnerabilities).toHaveBeenLastCalledWith(expect.objectContaining({ vulnSearch: CVE, offset: 0 })));
    expect(await screen.findByText('No vulnerabilities match these filters')).toBeInTheDocument();
  });

  it('drops the search when it is cleared', async () => {
    render(<VmVulnerabilities accountId='acc' />);
    await screen.findByText('No open vulnerabilities');
    typeSearch(CVE);
    await waitFor(() => expect(apiVm.listVulnerabilities).toHaveBeenLastCalledWith(expect.objectContaining({ vulnSearch: CVE })));

    fireEvent.click(screen.getByLabelText('clear search'));

    await waitFor(() => expect(apiVm.listVulnerabilities).toHaveBeenLastCalledWith(expect.objectContaining({ vulnSearch: undefined })));
    expect(await screen.findByText('No open vulnerabilities')).toBeInTheDocument();
  });

  it('drops an applied search when the box is emptied by hand', async () => {
    render(<VmVulnerabilities accountId='acc' />);
    await screen.findByText('No open vulnerabilities');
    typeSearch(CVE);
    await waitFor(() => expect(apiVm.listVulnerabilities).toHaveBeenLastCalledWith(expect.objectContaining({ vulnSearch: CVE })));

    fireEvent.change(screen.getByPlaceholderText('Search By Vulnerability ID'), { target: { value: '' } });

    await waitFor(() => expect(apiVm.listVulnerabilities).toHaveBeenLastCalledWith(expect.objectContaining({ vulnSearch: undefined })));
  });

  it('keeps the search in a grouped row and in its drill-down', async () => {
    render(<VmVulnerabilities accountId='acc' />);
    await screen.findByText('No open vulnerabilities');
    typeSearch(CVE);
    fireEvent.click(screen.getByRole('radio', { name: 'VM' }));

    await waitFor(() =>
      expect(apiVm.listVulnerabilityGroups).toHaveBeenCalledWith(expect.objectContaining({ grouping: 'vm', includeVms: true, vulnSearch: CVE }))
    );

    fireEvent.click(await screen.findByRole('button', { name: 'Expand row' }));

    // Without the search the expanded VM would list every finding on it, not
    // the one finding its row counted.
    await waitFor(() =>
      expect(apiVm.listVulnerabilities).toHaveBeenCalledWith(expect.objectContaining({ cloudResourceId: 'vm-1', vulnSearch: CVE }))
    );
  });
});
