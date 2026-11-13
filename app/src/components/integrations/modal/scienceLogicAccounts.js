// What the ScienceLogic SL1 dialog shows about its linked accounts: which SL1
// organizations each may read.
//
// One SL1 serves a service provider's many customers. The service provider's own
// account (owner_account_id) reads every organization; a customer account reads
// the organizations organization_account_mapping lists for it, and only while it
// is linked to the integration. An entry for an account that is not linked is
// kept but does nothing, so the dialog says so.

// parseOrgMapping reads organization_account_mapping as the form holds it. An
// empty value is no entries; text that is not a JSON list is null (the save
// reports the exact problem).
export const parseOrgMapping = (raw) => {
  const text = typeof raw === 'string' ? raw.trim() : '';
  if (!text) return [];
  try {
    const parsed = JSON.parse(text);
    return Array.isArray(parsed) ? parsed : null;
  } catch {
    return null;
  }
};

const sameId = (a, b) => typeof a === 'string' && typeof b === 'string' && a.toLowerCase() === b.toLowerCase();

const ownerIdOf = (owner) => (Array.isArray(owner) ? owner[0] : owner) || '';

// orgAccessRows lists the service provider account and every mapping entry with
// whether it applies: 'owner' (reads every organization), 'linked', or
// 'not_linked' (ignored until the account is linked).
export const orgAccessRows = ({ mapping, owner, linkedIds }) => {
  const isLinked = (id) => (linkedIds || []).some((l) => sameId(l, id));
  const ownerId = ownerIdOf(owner);
  const rows = [];
  if (ownerId) {
    rows.push({ accountId: ownerId, orgs: 'all', status: isLinked(ownerId) ? 'owner' : 'not_linked' });
  }
  (mapping || []).forEach((entry) => {
    const accountId = entry?.account_id;
    if (!accountId || sameId(accountId, ownerId)) return;
    const orgs = Array.isArray(entry.organization_ids) ? entry.organization_ids.map(String) : [];
    rows.push({ accountId, orgs, status: isLinked(accountId) ? 'linked' : 'not_linked' });
  });
  return rows;
};

// linkedAccountsOf is the saved links: an organization entry applies only to an
// account that is linked.
export const linkedAccountsOf = (editData) =>
  (editData?.integrations_cloud_accounts || []).map((acc) => ({
    id: acc.cloud_account_id,
    name: acc.cloud_account_name || acc.cloud_account_id,
  }));
