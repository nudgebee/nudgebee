import { orgAccessCards, parseOrgMapping, writeOrgAccess } from '../scienceLogicAccounts';

const OWNER = '11111111-1111-1111-1111-111111111111';
const CUST = '22222222-2222-2222-2222-222222222222';
const K8S = '33333333-3333-3333-3333-333333333333';
const GONE = '44444444-4444-4444-4444-444444444444';

const accountOptions = [
  { label: 'MSP Ops', value: OWNER, group: 'AWS' },
  { label: 'Globex Web', value: CUST, group: 'Azure' },
  { label: 'Acme Prod', value: K8S, group: 'K8s' },
];

describe('parseOrgMapping', () => {
  it('reads a JSON list, treats empty as none and anything else as invalid', () => {
    expect(parseOrgMapping(`[{"account_id":"${CUST}","organization_ids":["4"]}]`)).toHaveLength(1);
    expect(parseOrgMapping('')).toEqual([]);
    expect(parseOrgMapping(undefined)).toEqual([]);
    expect(parseOrgMapping('{"account_id":"x"}')).toBeNull();
    expect(parseOrgMapping('[{')).toBeNull();
  });
});

describe('orgAccessCards', () => {
  const mapping = [
    { account_id: CUST.toUpperCase(), organization_ids: ['7', 9] },
    { account_id: K8S, organization_ids: ['4'], cluster_device_id: '424' },
    { account_id: GONE, organization_ids: ['12'] },
  ];

  it('is one card per selected account, by name, in selection order', () => {
    const cards = orgAccessCards({ selected: [K8S, CUST, OWNER], owner: [OWNER], mapping, accountOptions });
    expect(cards).toEqual([
      { accountId: K8S, name: 'Acme Prod', kubernetes: true, owner: false, orgIds: ['4'], clusterId: '424' },
      { accountId: CUST, name: 'Globex Web', kubernetes: false, owner: false, orgIds: ['7', '9'], clusterId: '' },
      { accountId: OWNER, name: 'MSP Ops', kubernetes: false, owner: true, orgIds: [], clusterId: '' },
    ]);
  });

  it('falls back to the id before the account list has loaded', () => {
    expect(orgAccessCards({ selected: CUST, owner: '', mapping, accountOptions: [] })[0]).toMatchObject({ name: CUST, kubernetes: false });
  });
});

describe('writeOrgAccess', () => {
  it('keeps only the cards, drops customers with no organization, and gives the owner only its cluster', () => {
    const cards = [
      { accountId: K8S, owner: false, orgIds: ['4'], clusterId: '424' },
      { accountId: CUST, owner: false, orgIds: [], clusterId: '900' },
      { accountId: OWNER, owner: true, orgIds: ['1'], clusterId: '425' },
    ];
    expect(JSON.parse(writeOrgAccess(cards))).toEqual([
      { account_id: K8S, organization_ids: ['4'], cluster_device_id: '424' },
      { account_id: OWNER, cluster_device_id: '425' },
    ]);
  });

  it('is empty when nothing is granted', () => {
    expect(writeOrgAccess([{ accountId: OWNER, owner: true, orgIds: [], clusterId: '' }])).toBe('');
    expect(writeOrgAccess([])).toBe('');
  });

  it('drops an unselected account and survives a round trip', () => {
    const raw = JSON.stringify([
      { account_id: CUST, organization_ids: ['7'] },
      { account_id: GONE, organization_ids: ['12'] },
    ]);
    const cards = orgAccessCards({ selected: [CUST], owner: '', mapping: parseOrgMapping(raw), accountOptions });
    expect(writeOrgAccess(cards)).toBe(JSON.stringify([{ account_id: CUST, organization_ids: ['7'] }]));
  });
});
