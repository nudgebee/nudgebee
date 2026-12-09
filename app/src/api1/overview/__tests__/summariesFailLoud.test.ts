import { queryGraphQL } from '@lib/HttpService';
import apiOverview from '../index';

jest.mock('@lib/HttpService', () => ({ queryGraphQL: jest.fn(), gqlStringify: jest.fn(() => '{}') }));
jest.mock('@api1/vm', () => ({ OPEN_STATUSES: ['Open'], VM_VULNERABILITY_RULE: 'vm_vulnerability' }));
const listSpendWindows = jest.fn();
jest.mock('@api1/spend-windows', () => ({
  ...jest.requireActual('@api1/spend-windows'),
  __esModule: true,
  default: { listSpendWindows: (args: unknown) => listSpendWindows(args) },
}));

// A GraphQL error used to fold into the zeroed defaults, so a failed rollup
// rendered as "$0 spend, 0 resources" on every cloud card and "No open package
// vulnerabilities" on every VM card. The caller must be able to tell.
describe('account overview summaries fail loudly', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    listSpendWindows.mockResolvedValue([]);
  });

  it('throws when the cloud rollup comes back with GraphQL errors', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { errors: [{ message: 'permission denied' }] } });
    await expect(apiOverview.listCloudAccountSummaries(['a'])).rejects.toThrow('permission denied');
  });

  it('throws when the spend windows fail, rather than showing $0', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { data: {} } });
    listSpendWindows.mockRejectedValue(new Error('spend denied'));
    await expect(apiOverview.listCloudAccountSummaries(['a'])).rejects.toThrow('spend denied');
  });

  it('throws when the VM rollup has no data envelope at all', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: {} });
    await expect(apiOverview.listVmAccountSummaries(['a'])).rejects.toThrow(/Failed to load VM account summaries/);
  });

  it('still zero-fills accounts that are simply absent from a successful response', async () => {
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { data: {} } });
    listSpendWindows.mockResolvedValue([
      {
        accountId: 'a',
        currency: 'USD',
        dataThrough: '2026-10-25',
        mtdSpend: 5,
        mtdCharges: 5,
        mtdAdjustments: 0,
        mtdCredits: 0,
        lmSamePeriodSpend: 4,
        lmFullSpend: 6,
        ytdSpend: 50,
        runRateDaily: 0.2,
        projectedMonthEnd: 6.2,
        changeVsSamePeriodPct: 25,
      },
    ]);
    const out = await apiOverview.listCloudAccountSummaries(['a', 'b']);
    expect(listSpendWindows).toHaveBeenCalledWith({ accountIds: ['a', 'b'], withYtd: true });
    expect(out.a).toMatchObject({ mtdSpend: 5, lastMonthSpend: 6, ytdSpend: 50, projectedMonthEnd: 6.2, dataThrough: '2026-10-25', currency: 'USD' });
    expect(out.b).toMatchObject({ accountId: 'b', mtdSpend: 0, resourceCount: 0, dataThrough: null, projectedMonthEnd: null });
  });
});
