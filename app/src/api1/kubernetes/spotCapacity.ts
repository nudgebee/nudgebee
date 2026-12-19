import { queryGraphQL, gqlStringify } from '@lib/HttpService';
import { safeJSONParse } from 'src/utils/common';

/** What a cluster's spot nodes look like, read from one of them. */
export interface SpotCapacity {
  /** Active nodes the collector classified as spot. */
  spotNodes: number;
  /** Labels of one spot node, so a patch can select on the label the cluster really uses. */
  sampleLabels: Record<string, string>;
  /** That node's taints. */
  sampleTaints: NodeTaint[];
}

export interface NodeTaint {
  key: string;
  value: string;
  effect: string;
}

// The agent sends taints as a flat "key=value:Effect,..." string; tolerate an
// array of objects too, since the column is typed JSON.
export const parseTaints = (raw: unknown): NodeTaint[] => {
  if (Array.isArray(raw)) {
    return raw
      .filter((t) => t && typeof t.key === 'string' && t.key)
      .map((t) => ({ key: t.key, value: typeof t.value === 'string' ? t.value : '', effect: typeof t.effect === 'string' ? t.effect : '' }));
  }
  if (typeof raw !== 'string') return [];
  return raw
    .split(',')
    .map((part) => part.trim())
    .filter(Boolean)
    .map((part) => {
      const [keyValue, effect = ''] = part.split(':');
      const [key, value = ''] = keyValue.split('=');
      return { key: key.trim(), value: value.trim(), effect: effect.trim() };
    })
    .filter((t) => t.key);
};

// k8s_nodes.node_type is normalised by the collector across Karpenter, EKS node
// groups, AKS, GKE and spot.io, so one equality finds every kind of spot node.
const GET_SPOT_NODES = `
query k8s_spot_nodes {
  k8s_nodes: k8s_nodes_v2(where: __WHERE__, limit: 1) {
    rows {
      labels
      taints
    }
  }
  k8s_nodes_aggregate: k8s_nodes_groupings_v2(where: __WHERE__) {
    rows {
      count
    }
  }
}`;

const CACHE_TTL_MS = 5 * 60 * 1000;
const cache = new Map<string, { at: number; value: Promise<SpotCapacity | null> }>();

const fetchSpotCapacity = async (accountId: string): Promise<SpotCapacity | null> => {
  const where = {
    cloud_account_id: { _eq: accountId },
    node_type: { _eq: 'spot' },
    _or: [{ is_active: { _eq: true } }, { is_active: { _is_null: true } }],
  };
  const response: any = await queryGraphQL(GET_SPOT_NODES.replaceAll('__WHERE__', gqlStringify(where)), 'k8s_spot_nodes', {});
  const data = response?.data?.data;
  if (!data || response?.data?.errors?.length) return null;
  const count = Number(data.k8s_nodes_aggregate?.rows?.[0]?.count);
  if (!Number.isFinite(count)) return null;
  const node = data.k8s_nodes?.rows?.[0];
  const labels = typeof node?.labels === 'string' ? safeJSONParse(node.labels) : node?.labels;
  return {
    spotNodes: count,
    sampleLabels: labels && typeof labels === 'object' ? labels : {},
    sampleTaints: parseTaints(typeof node?.taints === 'string' && /^\s*\[/.test(node.taints) ? safeJSONParse(node.taints) : node?.taints),
  };
};

/**
 * The cluster's spot capacity, or null when it could not be read (no account,
 * the demo cluster, a failed query). Callers treat null as unknown, never as
 * "no spot nodes". The result is shared for a few minutes so a listing and the
 * modal it opens make one request between them.
 */
export const getSpotCapacity = (accountId: string): Promise<SpotCapacity | null> => {
  if (!accountId || accountId === 'demo') return Promise.resolve(null);
  const hit = cache.get(accountId);
  if (hit && Date.now() - hit.at < CACHE_TTL_MS) return hit.value;
  const value = fetchSpotCapacity(accountId).catch(() => null);
  cache.set(accountId, { at: Date.now(), value });
  // A failed read is not worth keeping: the next caller tries again.
  // Only drop this request's own entry: a newer request may have replaced it.
  value.then((v) => {
    if (v == null && cache.get(accountId)?.value === value) cache.delete(accountId);
  });
  return value;
};
