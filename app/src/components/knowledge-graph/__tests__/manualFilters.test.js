import { OUTSIDE_ACCOUNT, accountKey, buildAccountOptions, buildTypeOptions, matchesAny, selectedValues } from '../manualFilters';

jest.mock('@lib/auth', () => ({ getCurrentTenant: () => ({ id: 'tenant-1' }) }));

const cloudAccounts = [
  { id: 'acc-prod', account_name: 'prod', cloud_provider: 'AWS' },
  { id: 'acc-k8s', account_name: 'k8s-prod', cloud_provider: 'K8S' },
];

describe('accountKey', () => {
  it('puts a node with no account and one under the tenant id in the same bucket', () => {
    expect(accountKey('')).toBe(OUTSIDE_ACCOUNT);
    expect(accountKey('tenant-1')).toBe(OUTSIDE_ACCOUNT);
    expect(accountKey('acc-prod')).toBe('acc-prod');
  });
});

describe('buildAccountOptions', () => {
  it('lists each account the rows touch once, named from the cloud accounts', () => {
    const options = buildAccountOptions(['acc-prod', 'acc-k8s', 'acc-prod', OUTSIDE_ACCOUNT, 'acc-gone'], cloudAccounts);
    expect(options).toEqual([
      { value: 'acc-gone', label: 'acc-gone' },
      { value: 'acc-k8s', label: 'k8s-prod · K8S' },
      { value: OUTSIDE_ACCOUNT, label: 'Outside connected accounts' },
      { value: 'acc-prod', label: 'prod · AWS' },
    ]);
  });
});

describe('buildTypeOptions', () => {
  it('dedupes, drops blanks and labels each type', () => {
    expect(buildTypeOptions(['CALLS', '', 'CONNECTED_TO', 'CALLS'], (t) => t.toLowerCase())).toEqual([
      { value: 'CALLS', label: 'calls' },
      { value: 'CONNECTED_TO', label: 'connected_to' },
    ]);
  });
});

describe('selectedValues', () => {
  it('unwraps the option objects a multi-select FilterDropdown hands back', () => {
    expect(selectedValues({ target: { value: [{ value: 'a', label: 'A' }, 'b'] } })).toEqual(['a', 'b']);
    expect(selectedValues({ target: { value: null } })).toEqual([]);
  });
});

describe('matchesAny', () => {
  it('passes everything with nothing selected, otherwise needs one key selected', () => {
    expect(matchesAny([], [])).toBe(true);
    expect(matchesAny(['acc-prod'], ['acc-k8s', 'acc-prod'])).toBe(true);
    expect(matchesAny(['acc-prod'], ['acc-k8s'])).toBe(false);
    // A dependency with neither side resolved has no account to match.
    expect(matchesAny(['acc-prod'], [])).toBe(false);
  });
});
