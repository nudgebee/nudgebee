import { addCapacityStepFor, buildSpotPatchCommand, isSpotRecommendation, rolloutNoteFor, spotTargetFor, spotWorkloadOf } from '../spotActions';
import { parseTaints } from '@api1/kubernetes/spotCapacity';

const rec = (payload: Record<string, unknown>, extra: Record<string, unknown> = {}) => ({
  id: 'rec-1',
  account_id: 'acct-1',
  category: 'K8sSpotRecommendation',
  rule_name: 'Spot instance recommendation',
  recommendation: JSON.stringify(payload),
  ...extra,
});

const capacity = (labels: Record<string, string>, taints = '') => ({ spotNodes: 3, sampleLabels: labels, sampleTaints: parseTaints(taints) });

describe('spotTargetFor', () => {
  it('targets the label the cluster’s spot nodes really carry', () => {
    const target = spotTargetFor(capacity({ 'eks.amazonaws.com/capacityType': 'SPOT', 'kubernetes.io/os': 'linux' }), 'EKS');
    expect(target).toEqual({ terms: [{ key: 'eks.amazonaws.com/capacityType', value: 'SPOT' }], tolerations: [], observed: true });
  });

  it('tolerates the spot taint on the node but not unrelated taints', () => {
    const target = spotTargetFor(
      capacity({ 'kubernetes.azure.com/scalesetpriority': 'spot' }, 'kubernetes.azure.com/scalesetpriority=spot:NoSchedule,dedicated=gpu:NoSchedule'),
      'AKS'
    );
    expect(target.tolerations).toEqual([{ key: 'kubernetes.azure.com/scalesetpriority', value: 'spot', effect: 'NoSchedule' }]);
  });

  it('assumes the provider’s labels when the spot nodes could not be read', () => {
    expect(spotTargetFor(null, 'EKS').terms.map((t) => t.key)).toEqual(['karpenter.sh/capacity-type', 'eks.amazonaws.com/capacityType']);
    expect(spotTargetFor(null, 'GKE')).toEqual({ terms: [{ key: 'cloud.google.com/gke-spot', value: 'true' }], tolerations: [], observed: false });
    expect(spotTargetFor(null, 'AKS').tolerations).toHaveLength(1);
  });
});

describe('buildSpotPatchCommand', () => {
  const karpenter = spotTargetFor(capacity({ 'karpenter.sh/capacity-type': 'spot' }), 'EKS');

  it('adds a preferred node affinity on the deployment pod template', () => {
    const cmd = buildSpotPatchCommand(spotWorkloadOf(rec({ controller_name: 'checkout', namespace: 'shop', type: 'Deployment' })), karpenter);
    expect(cmd).toBe(
      `kubectl patch deployment checkout -n shop --type merge -p '{"spec":{"template":{"spec":{"affinity":{"nodeAffinity":{"preferredDuringSchedulingIgnoredDuringExecution":[{"weight":100,"preference":{"matchExpressions":[{"key":"karpenter.sh/capacity-type","operator":"In","values":["spot"]}]}}]}}}}}}'`
    );
  });

  it('patches a CronJob through its job template', () => {
    const cmd = buildSpotPatchCommand({ name: 'nightly', namespace: 'batch', kind: 'CronJob' }, karpenter) || '';
    expect(JSON.parse(cmd.split(' -p ')[1].slice(1, -1)).spec.jobTemplate.spec.template.spec.affinity).toBeDefined();
  });

  it('carries the toleration when the spot nodes are tainted', () => {
    const aks = spotTargetFor(
      capacity({ 'kubernetes.azure.com/scalesetpriority': 'spot' }, 'kubernetes.azure.com/scalesetpriority=spot:NoSchedule'),
      'AKS'
    );
    const cmd = buildSpotPatchCommand({ name: 'api', namespace: 'web', kind: 'Rollout' }, aks) || '';
    expect(cmd.startsWith('kubectl patch rollout api -n web --type merge')).toBe(true);
    expect(JSON.parse(cmd.split(' -p ')[1].slice(1, -1)).spec.template.spec.tolerations).toEqual([
      { key: 'kubernetes.azure.com/scalesetpriority', operator: 'Equal', value: 'spot', effect: 'NoSchedule' },
    ]);
  });

  it('writes no command for a kind it does not know or a row without a name', () => {
    expect(buildSpotPatchCommand({ name: 'x', namespace: 'y', kind: '' }, karpenter)).toBeNull();
    expect(buildSpotPatchCommand({ name: '', namespace: 'y', kind: 'Deployment' }, karpenter)).toBeNull();
  });

  it('quotes a name that is not a plain token', () => {
    expect(buildSpotPatchCommand({ name: 'a b', namespace: 'shop', kind: 'Deployment' }, karpenter)).toContain("deployment 'a b' -n shop");
  });
});

describe('spotWorkloadOf', () => {
  it('reads an already-parsed payload and falls back to the row namespace', () => {
    expect(spotWorkloadOf({ recommendation: { controller_name: 'c', type: 'Deployment' }, resource_k8s_namespace: 'ns' })).toEqual({
      name: 'c',
      namespace: 'ns',
      kind: 'Deployment',
    });
  });
});

describe('addCapacityStepFor', () => {
  const r = rec({ controller_name: 'checkout', namespace: 'shop', type: 'Deployment', node_flavor: 'm5.xlarge,m5a.xlarge' });

  it('sends a Karpenter cluster to its node pools', () => {
    expect(addCapacityStepFor(r, { k8s_provider: 'EKS', agent: { connection_status: { autoScalerType: 'karpenter' } } })).toEqual({
      kind: 'node-pools',
    });
  });

  it('gives each provider its own command, seeded with the current instance types', () => {
    const eks = addCapacityStepFor(r, { k8s_provider: 'EKS' });
    expect(eks.kind === 'command' && eks.command).toBe(
      'eksctl create nodegroup --cluster <cluster-name> --name spot-1 --spot --instance-types m5.xlarge,m5a.xlarge'
    );
    const gke = addCapacityStepFor(r, { k8s_provider: 'GKE' });
    expect(gke.kind === 'command' && gke.command).toContain('--spot --machine-type m5.xlarge');
    const aks = addCapacityStepFor(r, { k8s_provider: 'AKS' });
    expect(aks.kind === 'command' && aks.command).toContain('--priority Spot');
  });

  it('falls back to a written step when the provider is unknown', () => {
    expect(addCapacityStepFor(r, null).kind).toBe('manual');
  });
});

describe('parseTaints', () => {
  it('reads the agent’s flat string and an array alike', () => {
    expect(parseTaints('a=b:NoSchedule, c:NoExecute')).toEqual([
      { key: 'a', value: 'b', effect: 'NoSchedule' },
      { key: 'c', value: '', effect: 'NoExecute' },
    ]);
    expect(parseTaints([{ key: 'a', value: 'b', effect: 'NoSchedule' }])).toEqual([{ key: 'a', value: 'b', effect: 'NoSchedule' }]);
    expect(parseTaints(null)).toEqual([]);
  });
});

it('recognises a spot recommendation by its category', () => {
  expect(isSpotRecommendation(rec({}))).toBe(true);
  expect(isSpotRecommendation({ category: 'RightSizing' })).toBe(false);
});

describe('rolloutNoteFor', () => {
  it('says when the pods actually move for each kind', () => {
    expect(rolloutNoteFor('Deployment')).toContain('restarts the pods');
    expect(rolloutNoteFor('ReplicaSet')).toContain('only to new pods');
    expect(rolloutNoteFor('CronJob')).toContain('next schedule');
  });
});

it('targets a GKE preemptible node by its own label', () => {
  expect(spotTargetFor({ spotNodes: 1, sampleLabels: { 'cloud.google.com/gke-preemptible': 'true' }, sampleTaints: [] }, 'GKE').terms).toEqual([
    { key: 'cloud.google.com/gke-preemptible', value: 'true' },
  ]);
});

it('leaves out an empty toleration value or effect', () => {
  const target = {
    terms: [{ key: 'karpenter.sh/capacity-type', value: 'spot' }],
    tolerations: [{ key: 'spotinst.io/node-lifecycle', value: '', effect: '' }],
    observed: true,
  };
  const cmd = buildSpotPatchCommand({ name: 'api', namespace: 'web', kind: 'Deployment' }, target) || '';
  expect(JSON.parse(cmd.split(' -p ')[1].slice(1, -1)).spec.template.spec.tolerations).toEqual([
    { key: 'spotinst.io/node-lifecycle', operator: 'Exists' },
  ]);
});
