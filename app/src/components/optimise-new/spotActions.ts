/**
 * What "Move to Spot" offers for a spot recommendation, built from the row and
 * the cluster's spot nodes. Nothing here changes the cluster: the reader copies
 * a command or opens a ticket.
 *
 * Two branches, because moving a workload only helps when there is spot
 * capacity to move it to:
 *  - the cluster has spot nodes: a kubectl patch that adds a preferred node
 *    affinity for the label those nodes carry (and a toleration when they are
 *    tainted), so pods fall back to on-demand nodes rather than stay Pending;
 *  - it has none: the step that adds spot capacity for that kind of cluster.
 */
import type { NodeTaint, SpotCapacity } from '@api1/kubernetes/spotCapacity';
import { safeParseJSON } from './utils';

export const SPOT_CATEGORY = 'K8sSpotRecommendation';

export const isSpotRecommendation = (rec: any): boolean => rec?.category === SPOT_CATEGORY;

export interface NodeSelectorTerm {
  key: string;
  value: string;
}

// The labels a spot node carries, by provisioner. The collector classifies a
// node as spot from these same labels.
const SPOT_LABELS: NodeSelectorTerm[] = [
  { key: 'karpenter.sh/capacity-type', value: 'spot' },
  { key: 'eks.amazonaws.com/capacityType', value: 'SPOT' },
  { key: 'cloud.google.com/gke-spot', value: 'true' },
  { key: 'cloud.google.com/gke-provisioning', value: 'spot' },
  { key: 'cloud.google.com/gke-preemptible', value: 'true' },
  { key: 'kubernetes.azure.com/scalesetpriority', value: 'spot' },
  { key: 'spotinst.io/node-lifecycle', value: 'spot' },
];
const SPOT_LABEL_KEYS = new Set(SPOT_LABELS.map((l) => l.key));
// spot.io marks its spot nodes 'spot' or 'preemptible'.
const SPOT_VALUES = new Set(['spot', 'true', 'preemptible']);

const AKS_SPOT_TAINT: NodeTaint = { key: 'kubernetes.azure.com/scalesetpriority', value: 'spot', effect: 'NoSchedule' };

// Used only when the cluster's spot nodes could not be read.
const DEFAULT_TERMS: Record<string, { terms: NodeSelectorTerm[]; taints: NodeTaint[] }> = {
  EKS: { terms: [SPOT_LABELS[0], SPOT_LABELS[1]], taints: [] },
  GKE: { terms: [SPOT_LABELS[2]], taints: [] },
  AKS: { terms: [SPOT_LABELS[5]], taints: [AKS_SPOT_TAINT] },
};

export interface SpotTarget {
  terms: NodeSelectorTerm[];
  tolerations: NodeTaint[];
  /** True when read from a real spot node, false when assumed from the provider. */
  observed: boolean;
}

/**
 * The node label (and taint) to target. Read from one of the cluster's spot
 * nodes when there is one; otherwise assumed from the cluster's provider.
 */
export const spotTargetFor = (capacity: SpotCapacity | null, provider: string): SpotTarget => {
  if (capacity && capacity.spotNodes > 0) {
    const labels = capacity.sampleLabels || {};
    const term = SPOT_LABELS.find((l) => SPOT_VALUES.has(String(labels[l.key] ?? '').toLowerCase()));
    if (term) {
      return {
        terms: [{ key: term.key, value: String(labels[term.key]) }],
        tolerations: (capacity.sampleTaints || []).filter((t) => SPOT_LABEL_KEYS.has(t.key)),
        observed: true,
      };
    }
  }
  const fallback = DEFAULT_TERMS[provider] || DEFAULT_TERMS.EKS;
  return { terms: fallback.terms, tolerations: fallback.taints, observed: false };
};

export interface SpotWorkload {
  name: string;
  namespace: string;
  kind: string;
}

export const spotWorkloadOf = (rec: any): SpotWorkload => {
  const payload = safeParseJSON(rec?.recommendation) || {};
  return {
    name: String(payload?.controller_name || ''),
    namespace: String(payload?.namespace || rec?.resource_k8s_namespace || ''),
    kind: String(payload?.type || ''),
  };
};

// kubectl resource name and where the pod spec sits, per workload kind.
const KIND_PATHS: Record<string, { resource: string; podSpecPath: string[] }> = {
  Deployment: { resource: 'deployment', podSpecPath: ['spec', 'template', 'spec'] },
  ReplicaSet: { resource: 'replicaset', podSpecPath: ['spec', 'template', 'spec'] },
  Rollout: { resource: 'rollout', podSpecPath: ['spec', 'template', 'spec'] },
  CronJob: { resource: 'cronjob', podSpecPath: ['spec', 'jobTemplate', 'spec', 'template', 'spec'] },
};

// Bare when it is a plain token, single-quoted otherwise.
const sh = (v: string): string => (/^[A-Za-z0-9._/:@-]+$/.test(v) ? v : `'${v.replace(/'/g, "'\\''")}'`);

const nest = (path: string[], leaf: Record<string, unknown>): Record<string, unknown> =>
  path.reduceRight<Record<string, unknown>>((inner, key) => ({ [key]: inner }), leaf);

/**
 * The kubectl patch that moves the workload to spot, or null when the row does
 * not name a workload kind it can be written for.
 *
 * A merge patch: it replaces the workload's preferred node affinity list, and
 * its tolerations when it sets any, and leaves the rest of the pod spec alone.
 */
export const buildSpotPatchCommand = (workload: SpotWorkload, target: SpotTarget): string | null => {
  const kind = KIND_PATHS[workload.kind];
  if (!kind || !workload.name || !workload.namespace || target.terms.length === 0) return null;
  const podSpec: Record<string, unknown> = {
    affinity: {
      nodeAffinity: {
        preferredDuringSchedulingIgnoredDuringExecution: target.terms.map((t) => ({
          weight: 100,
          preference: { matchExpressions: [{ key: t.key, operator: 'In', values: [t.value] }] },
        })),
      },
    },
  };
  if (target.tolerations.length > 0) {
    // An empty effect is rejected by the API server; leaving it out matches every effect.
    podSpec.tolerations = target.tolerations.map((t) => ({
      key: t.key,
      operator: t.value ? 'Equal' : 'Exists',
      ...(t.value ? { value: t.value } : {}),
      ...(t.effect ? { effect: t.effect } : {}),
    }));
  }
  const json = JSON.stringify(nest(kind.podSpecPath, podSpec));
  return `kubectl patch ${kind.resource} ${sh(workload.name)} -n ${sh(workload.namespace)} --type merge -p ${sh(json)}`;
};

/** When the patched pods actually move, which depends on the kind's controller. */
export const rolloutNoteFor = (kind: string): string => {
  if (kind === 'CronJob') return 'Runs from the next schedule onwards use spot nodes; a running job is left as it is.';
  if (kind === 'ReplicaSet') return 'A ReplicaSet applies the change only to new pods: existing pods stay where they are until they are replaced.';
  return 'Running it restarts the pods one at a time.';
};

export type AddCapacityStep = { kind: 'node-pools' } | { kind: 'command'; intro: string; command: string } | { kind: 'manual'; intro: string };

// The workload's current instance types, as a starting point for the spot pool.
const flavorsOf = (rec: any): string[] => {
  const payload = safeParseJSON(rec?.recommendation) || {};
  return String(payload?.node_flavor || '')
    .split(',')
    .map((f) => f.trim())
    .filter((f) => /^[A-Za-z0-9._-]+$/.test(f));
};

/** How to add spot capacity to a cluster that has none. */
export const addCapacityStepFor = (rec: any, cluster: any): AddCapacityStep => {
  const status = cluster?.agent?.connection_status || {};
  if (status.autoScalerType === 'karpenter' || status.karpenterEnabled) return { kind: 'node-pools' };
  const flavors = flavorsOf(rec);
  const replace = 'Replace the values in angle brackets before running it.';
  switch (cluster?.k8s_provider) {
    case 'EKS':
      return {
        kind: 'command',
        intro: `Create a managed node group with capacity type SPOT. ${replace}`,
        command: `eksctl create nodegroup --cluster <cluster-name> --name spot-1 --spot --instance-types ${flavors.join(',') || '<instance-types>'}`,
      };
    case 'GKE':
      return {
        kind: 'command',
        intro: `Create a node pool of Spot VMs. ${replace}`,
        command: `gcloud container node-pools create spot-pool --cluster <cluster-name> --location <location> --spot --machine-type ${
          flavors[0] || '<machine-type>'
        }`,
      };
    case 'AKS':
      return {
        kind: 'command',
        intro: `Add a Spot node pool. AKS taints its nodes, so the move adds the matching toleration. ${replace}`,
        command: `az aks nodepool add --resource-group <resource-group> --cluster-name <cluster-name> --name spotpool --priority Spot --eviction-policy Delete --spot-max-price -1 --node-vm-size ${
          flavors[0] || '<vm-size>'
        } --node-count 1`,
      };
    default:
      return { kind: 'manual', intro: 'Add a spot node pool through your cloud provider or autoscaler.' };
  }
};
