import { isKubernetesAccount, linkedAccountsOf, orgAccessRows, parseOrgMapping } from '../scienceLogicAccounts';

const OWNER = '11111111-1111-1111-1111-111111111111';
const CUST = '22222222-2222-2222-2222-222222222222';
const GONE = '33333333-3333-3333-3333-333333333333';

describe('parseOrgMapping', () => {
  it('reads a JSON list, treats empty as none and anything else as invalid', () => {
    expect(parseOrgMapping(`[{"account_id":"${CUST}","organization_ids":["4"]}]`)).toHaveLength(1);
    expect(parseOrgMapping('')).toEqual([]);
    expect(parseOrgMapping(undefined)).toEqual([]);
    expect(parseOrgMapping('{"account_id":"x"}')).toBeNull();
    expect(parseOrgMapping('[{')).toBeNull();
  });
});

describe('orgAccessRows', () => {
  const mapping = [
    { account_id: CUST, organization_ids: ['4', 9] },
    { account_id: GONE, organization_ids: ['12'] },
    { account_id: OWNER.toUpperCase(), organization_ids: ['1'] },
  ];

  it('marks the owner, linked entries and entries that are ignored because the account is not linked', () => {
    const rows = orgAccessRows({ mapping, owner: OWNER, linkedIds: [OWNER, CUST] });
    expect(rows).toEqual([
      { accountId: OWNER, orgs: 'all', status: 'owner' },
      { accountId: CUST, orgs: ['4', '9'], status: 'linked' },
      { accountId: GONE, orgs: ['12'], status: 'not_linked' },
    ]);
  });

  it('reads a single-select owner held as an array, and an unlinked owner sees nothing', () => {
    const rows = orgAccessRows({ mapping: [], owner: [OWNER], linkedIds: [CUST] });
    expect(rows).toEqual([{ accountId: OWNER, orgs: 'all', status: 'not_linked' }]);
  });
});

describe('isKubernetesAccount', () => {
  const options = [
    { value: CUST, group: 'K8s' },
    { value: OWNER, group: 'GCP' },
  ];
  it('is true only for a cluster', () => {
    expect(isKubernetesAccount(CUST, options)).toBe(true);
    expect(isKubernetesAccount(OWNER, options)).toBe(false);
    expect(isKubernetesAccount(GONE, options)).toBe(false);
  });
});

describe('linkedAccountsOf', () => {
  it('reads the saved links and their per-account default', () => {
    const editData = {
      integrations_cloud_accounts: [
        { cloud_account_id: OWNER, cloud_account_name: 'Provider', default_metrics_provider: false },
        { cloud_account_id: CUST, default_metrics_provider: true },
      ],
    };
    expect(linkedAccountsOf(editData)).toEqual([
      { id: OWNER, name: 'Provider', isDefault: false },
      { id: CUST, name: CUST, isDefault: true },
    ]);
    expect(linkedAccountsOf(undefined)).toEqual([]);
  });
});
