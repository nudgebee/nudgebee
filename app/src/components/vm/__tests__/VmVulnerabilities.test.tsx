import { render, screen, waitFor, fireEvent } from '@testing-library/react';
import VmVulnerabilities from '@components/vm/VmVulnerabilities';
import apiVm from '@api1/vm';

jest.mock('@api1/vm', () => ({
  __esModule: true,
  SEVERITY_ORDER: ['Critical', 'High', 'Medium', 'Low', 'Info'],
  default: { listVulnerabilities: jest.fn(), listVulnerabilityGroups: jest.fn() },
}));
jest.mock('@ui/FilterDropdown', () => ({
  __esModule: true,
  default: ({ id, onSelect }: any) => (
    <button data-testid={id} onClick={() => onSelect({ target: { value: 'Dismissed' } })}>
      {id}
    </button>
  ),
}));
jest.mock('@shared/tables/CustomTable', () => ({ __esModule: true, default: () => null }));
jest.mock('@shared/buttons/DownloadButton', () => ({ __esModule: true, default: () => null }));
jest.mock('@shared/links/TicketLink', () => ({ __esModule: true, default: () => null }));
jest.mock('@components/tickets/TicketCreatePopupForm', () => ({ __esModule: true, default: () => null }));
jest.mock('@components/recommendations/security/SecurityFindingPanel', () => ({ __esModule: true, default: () => null }));
jest.mock('@components/recommendations/security/askNubi', () => ({
  AskNubiIconButton: () => null,
  findingPromptContext: jest.fn(),
  useAskNubiAboutSecurityFinding: () => jest.fn(),
}));
jest.mock('@components/recommendations/security/dismissal', () => ({
  dismissMenuEntry: jest.fn(),
  useRecommendationDismissal: () => ({ dialogs: null }),
}));
jest.mock('@hooks/useTenantBranding', () => ({ useTenantBranding: () => ({ assistantName: 'Nubi' }) }));
jest.mock('@lib/auth', () => ({ canCreateTicket: () => false, hasWriteAccess: () => true }));

const findingCalls = () => (apiVm.listVulnerabilities as jest.Mock).mock.calls.map((call) => call[0]);
const lastFindingCall = () => findingCalls().at(-1);

describe('VmVulnerabilities no-fix filter', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    (apiVm.listVulnerabilities as jest.Mock).mockResolvedValue({ rows: [], total: 0 });
    (apiVm.listVulnerabilityGroups as jest.Mock).mockResolvedValue({ rows: [], total: 0 });
  });

  it('hides findings with no fix by default', async () => {
    render(<VmVulnerabilities accountId='a1' />);
    await waitFor(() => expect(lastFindingCall()).toBeDefined());
    expect(lastFindingCall().hasFix).toBe(true);
  });

  it.each([
    ['a CVE', { vulnId: 'CVE-2024-1' }],
    ['a package', { packageName: 'openssl' }],
    ['a severity', { initialSeverity: 'Critical' }],
    ['a VM', { cloudResourceId: 'vm-1' }],
  ])('starts with no-fix findings shown when the page arrives scoped to %s', async (_label, scope) => {
    render(<VmVulnerabilities accountId='a1' {...scope} />);
    await waitFor(() => expect(lastFindingCall()).toBeDefined());
    expect(lastFindingCall().hasFix).toBeUndefined();
  });

  it('applies the filter to the Open view only, not to Dismissed findings', async () => {
    render(<VmVulnerabilities accountId='a1' />);
    await waitFor(() => expect(lastFindingCall().hasFix).toBe(true));

    fireEvent.click(screen.getByTestId('vm-vulnerability-status'));
    await waitFor(() => expect(lastFindingCall().status).toEqual(['Dismissed']));
    expect(lastFindingCall().hasFix).toBeUndefined();
    expect(screen.queryByLabelText('Show findings with no fix')).not.toBeInTheDocument();
  });
});
