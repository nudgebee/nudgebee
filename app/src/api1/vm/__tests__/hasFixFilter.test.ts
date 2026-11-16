import { gqlStringify, queryGraphQL } from '@lib/HttpService';
import apiVm from '../index';

jest.mock('@lib/HttpService', () => ({ queryGraphQL: jest.fn(), queryGraphQLCached: jest.fn(), gqlStringify: jest.fn(() => '{}') }));
jest.mock('@api1/home', () => ({}));
jest.mock('@api1/integrations', () => ({}));
jest.mock('@api1/kubernetes', () => ({}));
jest.mock('@api1/tickets', () => ({ listTicketsSummary: jest.fn() }));

const lastWhere = () => (gqlStringify as jest.Mock).mock.calls.at(-1)[0];

// Findings with no released fix cannot be acted on, so the list and its groupings
// take a has_fix filter the server evaluates (paging would break a client-side one).
describe('has_fix filter on the vulnerability list', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    (queryGraphQL as jest.Mock).mockResolvedValue({ data: { data: { findings: { rows: [] }, groups: { rows: [] } } } });
  });

  it('adds has_fix to the list where-clause only when asked', async () => {
    await apiVm.listVulnerabilities({ accountId: 'a1', hasFix: true });
    expect(lastWhere().has_fix).toEqual({ _eq: true });

    await apiVm.listVulnerabilities({ accountId: 'a1' });
    expect(lastWhere()).not.toHaveProperty('has_fix');
  });

  it('adds has_fix to the grouping where-clause only when asked', async () => {
    await apiVm.listVulnerabilityGroups({ accountId: 'a1', grouping: 'package', hasFix: true });
    expect(lastWhere().has_fix).toEqual({ _eq: true });

    await apiVm.listVulnerabilityGroups({ accountId: 'a1', grouping: 'package' });
    expect(lastWhere()).not.toHaveProperty('has_fix');
  });
});
