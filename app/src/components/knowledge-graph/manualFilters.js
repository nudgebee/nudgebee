// Account / type filters shared by the Manual Declarations sections. Both
// lists are small and unpaginated, so the filters run on the loaded rows.

import { getCurrentTenant } from '@lib/auth';

// Filter key for everything outside a connected account: a node declared with
// no account (empty cloud_account_id) and a graph node partitioned under the
// tenant id.
export const OUTSIDE_ACCOUNT = '__outside__';

export const accountKey = (accountId) => (!accountId || accountId === getCurrentTenant()?.id ? OUTSIDE_ACCOUNT : accountId);

// One option per account the rows touch, named from the tenant's cloud
// accounts ("prod · AWS"); an account no longer connected shows its id.
export const buildAccountOptions = (keys, cloudAccounts) => {
  const byId = new Map(cloudAccounts.map((a) => [a.id, a]));
  return [...new Set(keys)]
    .map((key) => {
      if (key === OUTSIDE_ACCOUNT) {
        return { value: key, label: 'Outside connected accounts' };
      }
      const acc = byId.get(key);
      return { value: key, label: acc ? [acc.account_name || acc.account_number || acc.id, acc.cloud_provider].filter(Boolean).join(' · ') : key };
    })
    .sort((a, b) => a.label.localeCompare(b.label));
};

export const buildTypeOptions = (types, labelOf = (t) => t) =>
  [...new Set(types.filter(Boolean))].map((t) => ({ value: t, label: labelOf(t) })).sort((a, b) => a.label.localeCompare(b.label));

// A multi-select FilterDropdown hands back the picked option objects, not their
// values; the filters keep plain values.
export const selectedValues = (e) => (e?.target?.value || []).map((v) => v?.value ?? v);

// An empty selection passes everything; otherwise a row passes when any of its
// keys is selected.
export const matchesAny = (selected, keys) => !selected.length || keys.some((k) => selected.includes(k));
