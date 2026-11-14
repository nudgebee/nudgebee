// What the ScienceLogic SL1 dialog edits about its accounts: which SL1
// organizations each may read, and the SL1 cluster of a Kubernetes account.
//
// One SL1 serves a service provider's many customers. The service provider's own
// account (owner_account_id) reads every organization; a customer account reads
// the organizations organization_account_mapping lists for it, and nothing
// without an entry. The form shows one card per account selected in the dialog
// and writes the mapping back from those cards.

import { K8S } from '@components/ownership/accountProviders';

// parseOrgMapping reads organization_account_mapping as the form holds it. An
// empty value is no entries; text that is not a JSON list is null.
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

const idsOf = (value) => (Array.isArray(value) ? value : value ? [value] : []).map((v) => (v && typeof v === 'object' ? v.value : v));

// orgAccessCards is one card per selected account, in selection order, with the
// access the mapping gives it.
export const orgAccessCards = ({ selected, owner, mapping, accountOptions }) => {
  const ownerId = idsOf(owner)[0] || '';
  return idsOf(selected).map((id) => {
    const option = (accountOptions || []).find((o) => sameId(o.value, id));
    const entry = (mapping || []).find((e) => sameId(e?.account_id, id));
    return {
      accountId: id,
      name: option?.label || id,
      kubernetes: K8S(option?.group),
      owner: sameId(id, ownerId),
      orgIds: Array.isArray(entry?.organization_ids) ? entry.organization_ids.map(String) : [],
      clusterId: entry?.cluster_device_id ? String(entry.cluster_device_id) : '',
    };
  });
};

// writeOrgAccess is the mapping for the cards, as the stored JSON string. Only
// the cards' accounts keep an entry, so an account taken out of the selection
// loses its access instead of keeping it unseen. A customer with no organization
// has no entry: it reads nothing either way, and a customer entry naming only a
// cluster is refused on save. The service provider reads everything, so its
// entry carries only its cluster.
export const writeOrgAccess = (cards) => {
  const entries = [];
  cards.forEach((card) => {
    if (card.owner) {
      if (card.clusterId) entries.push({ account_id: card.accountId, cluster_device_id: card.clusterId });
      return;
    }
    if (card.orgIds.length === 0) return;
    const entry = { account_id: card.accountId, organization_ids: card.orgIds };
    if (card.clusterId) entry.cluster_device_id = card.clusterId;
    entries.push(entry);
  });
  return entries.length ? JSON.stringify(entries) : '';
};

// The connection fields the organization and cluster lists are read with.
export const SL1_CONNECTION_KEYS = ['connection_mode', 'sl1_url', 'auth_type', 'username', 'password', 'api_key', 'tls_skip_verify'];
