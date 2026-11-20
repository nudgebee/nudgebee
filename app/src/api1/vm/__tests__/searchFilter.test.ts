import { queryGraphQL } from '@lib/HttpService';
import apiVm from '../index';

jest.mock('@lib/HttpService', () => ({
  queryGraphQL: jest.fn().mockResolvedValue({ data: { data: { vms: { rows: [] }, packages: { rows: [] } } } }),
  gqlStringify: jest.requireActual('@lib/HttpService').gqlStringify,
  escapeLikePattern: jest.requireActual('@lib/HttpService').escapeLikePattern,
}));
jest.mock('@api1/home', () => ({}));
jest.mock('@api1/integrations', () => ({}));
jest.mock('@api1/kubernetes', () => ({}));
jest.mock('@api1/tickets', () => ({}));

const query = queryGraphQL as jest.Mock;

const builtQueryFor = async (list: 'listVms' | 'listPackages', search: string) => {
  query.mockClear();
  await apiVm[list]({ accountId: `acct-${list}-${search}`, search });
  return query.mock.calls[0][0] as string;
};

// Typing `%` or `_` in the VM or package search must match literally, not act as an ILIKE
// wildcard that returns every row. Regression guard for #41436.
describe.each(['listVms', 'listPackages'] as const)('%s search escapes ILIKE wildcards', (list) => {
  it('escapes a typed % so it is not a match-all wildcard', async () => {
    const q = await builtQueryFor(list, '%');
    // The typed % is escaped (\%); only the wrapping %…% stay as wildcards.
    expect(q).toContain('_ilike:"%\\\\%%"');
  });

  it('escapes a typed _ so it is matched literally', async () => {
    const q = await builtQueryFor(list, '_');
    expect(q).toContain('_ilike:"%\\\\_%"');
  });

  it('leaves ordinary text as a plain contains pattern', async () => {
    const q = await builtQueryFor(list, 'openssl');
    expect(q).toContain('_ilike:"%openssl%"');
    expect(q).not.toContain('\\');
  });
});

// The Vulnerabilities tab's search finds a CVE by typing its id (#44761). The
// flat list and the grouped views must both narrow by it, a partial id must
// match, and a link's exact vulnId scope must still hold alongside it.
describe.each([
  ['listVulnerabilities', (args: Record<string, string>) => apiVm.listVulnerabilities({ accountId: 'acct', ...args })],
  ['listVulnerabilityGroups', (args: Record<string, string>) => apiVm.listVulnerabilityGroups({ accountId: 'acct', grouping: 'vm', ...args })],
] as const)('%s vulnerability id search', (name, list) => {
  const builtQuery = async (args: Record<string, string>) => {
    query.mockClear();
    // A fresh account per call: identical queries are served from the read cache.
    await list({ ...args, accountId: `acct-${name}-${JSON.stringify(args)}` });
    return query.mock.calls[0][0] as string;
  };

  it('narrows to ids containing the typed text', async () => {
    const q = await builtQuery({ vulnSearch: '2026-78904' });
    expect(q).toContain('vuln_id:{_ilike:"%2026-78904%"}');
  });

  it('escapes a typed % or _ so it is matched literally', async () => {
    expect(await builtQuery({ vulnSearch: '%' })).toContain('vuln_id:{_ilike:"%\\\\%%"}');
    expect(await builtQuery({ vulnSearch: '_' })).toContain('vuln_id:{_ilike:"%\\\\_%"}');
  });

  it('keeps an exact vulnId scope alongside the search', async () => {
    const q = await builtQuery({ vulnId: 'CVE-2026-78904', vulnSearch: '2026' });
    expect(q).toContain('vuln_id:{_eq:"CVE-2026-78904",_ilike:"%2026%"}');
  });

  it('sends no vuln_id filter when neither is set', async () => {
    expect(await builtQuery({})).not.toContain('vuln_id:');
  });
});
