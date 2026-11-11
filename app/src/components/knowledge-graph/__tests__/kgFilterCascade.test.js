import {
  parseUniqueKey,
  formatTypeBadge,
  decodeFilterOptions,
  computeFilterOptionsClientSide,
  buildAccountOptions,
  filterValueLabels,
  TENANT_ACCOUNT_LABEL,
} from '../kgFilterCascade';

// A small v2 (columnar) payload. unique_key = {provider}:{account}:{location}:{NodeType}:{hierarchy}:{name}
// NOTE n4's key segment is "clusterX" (a k8s cluster name) but its account is ACC-A — the account
// cascade must join on node_account_map (node_id -> account), not on the key's account segment.
const ACC_A = '11111111-1111-1111-1111-111111111111';
const ACC_B = '22222222-2222-2222-2222-222222222222';

// filter buckets: [account_idx, node_type_idx, specific_type_idx]
// node_type_idx -> sorted(keys(node_types)) = [ComputeInstance(0), Service(1), Workload(2)]
// specific_type_idx -> specific_type_dict below
const payload = {
  account_ids: [ACC_A, ACC_B],
  node_types: {
    ComputeInstance: ['EC2Instance'],
    Service: ['KubernetesService'],
    Workload: ['KubernetesDeployment', 'KubernetesStatefulSet'],
  },
  label_keys: ['app', 'env'],
  attribute_keys: ['name', 'region'],
  specific_type_dict: ['KubernetesDeployment', 'KubernetesStatefulSet', 'KubernetesService', 'EC2Instance'],
  cluster_dict: ['prod', 'clusterX'],
  node_keys: [
    'k8s:acctA:loc:Workload:h:dep1',
    'k8s:acctA:loc:Workload:h:sts1',
    'aws:acctB:loc:Service:h:svc1',
    'k8s:clusterX:loc:Workload:h:dep2',
    'aws:acctA:loc:ComputeInstance:h:ec2a',
  ],
  node_ids: ['u1', 'u2', 'u3', 'u4', 'u5'],
  node_account_idx: [0, 0, 1, 0, 0],
  node_specific_type_idx: [0, 1, 2, 0, 3],
  node_cluster_idx: [0, 0, -1, 1, -1],
  node_bucket_idx: [0, 1, 2, 0, 3],
  filter_buckets: [
    [0, 2, 0],
    [0, 2, 1],
    [1, 1, 2],
    [0, 0, 3],
  ],
  label_key_buckets: [[0, 1], [0]], // "app" on filter buckets {0,1}; "env" on {0}
  attribute_key_buckets: [
    [0, 1, 2, 3],
    [0, 1, 2, 3],
  ], // "name","region" on all filter buckets
  node_count: 5,
};

const keys = (r) => Object.keys(r.nodeIdMap).sort();
const labels = (r) => r.labelMap.map((x) => x.label).sort();
const attrs = (r) => r.attributeMap.map((x) => x.label).sort();

describe('parseUniqueKey', () => {
  it('splits a canonical 6-part key', () => {
    expect(parseUniqueKey('aws:acctA:us-east-1:Workload:ns:dep1')).toEqual({
      provider: 'aws',
      account: 'acctA',
      location: 'us-east-1',
      nodeType: 'Workload',
      hierarchy: 'ns',
      name: 'dep1',
    });
  });
  it('handles keys with more than 6 colon-separated parts (e.g. sha256 digests)', () => {
    expect(parseUniqueKey('k8s:acctA:us-central1:ContainerImage:gke-release/acs_agent:sha256:2c2c1234')).toEqual({
      provider: 'k8s',
      account: 'acctA',
      location: 'us-central1',
      nodeType: 'ContainerImage',
      hierarchy: 'gke-release/acs_agent',
      name: 'sha256:2c2c1234',
    });
  });
  it('returns null for non-canonical keys', () => {
    expect(parseUniqueKey('legacy:flow:key')).toBeNull();
    expect(parseUniqueKey(undefined)).toBeNull();
  });
});

describe('formatTypeBadge', () => {
  it('drops the provider brand prefix when the row shows that provider icon', () => {
    expect(formatTypeBadge('KubernetesConfigMap', 'k8s', true)).toBe('Config Map');
    expect(formatTypeBadge('KubernetesServiceAccount', 'k8s', true)).toBe('Service Account');
    expect(formatTypeBadge('AzureVirtualMachine', 'azure', true)).toBe('Virtual Machine');
    expect(formatTypeBadge('PagerDutyUser', 'pagerduty', true)).toBe('User');
    expect(formatTypeBadge('SelfHostedVM', 'selfhosted', true)).toBe('VM');
  });
  it('keeps the prefix when no icon names the provider', () => {
    // Nudgebee's own identity nodes (provider "external") get no icon, so the
    // brand is the only thing separating them from GitHub/PagerDuty identities.
    expect(formatTypeBadge('NudgebeeUser', 'external', false)).toBe('Nudgebee User');
    expect(formatTypeBadge('KubernetesConfigMap', 'k8s', false)).toBe('Kubernetes Config Map');
  });
  it('spaces acronym types the way the Node Type filter does (#42122)', () => {
    // AWS specific_types carry no "AWS" prefix, so only the spacing applies.
    expect(formatTypeBadge('KMSKey', 'aws', true)).toBe('KMS Key');
    expect(formatTypeBadge('IAMRole', 'aws', true)).toBe('IAM Role');
    expect(formatTypeBadge('S3Bucket', 'aws', true)).toBe('S3 Bucket');
    expect(formatTypeBadge('EC2Instance', 'aws', true)).toBe('EC2 Instance');
    expect(formatTypeBadge('RDSInstance', 'aws', true)).toBe('RDS Instance');
    expect(formatTypeBadge('DynamoDBTable', 'aws', true)).toBe('DynamoDB Table');
    expect(formatTypeBadge('PagerDutyUser', 'pagerduty', false)).toBe('PagerDuty User');
    expect(formatTypeBadge('Workload', 'k8s', true)).toBe('Workload');
  });
  it('never strips down to an empty label, and only on a word boundary', () => {
    expect(formatTypeBadge('Kubernetes', 'k8s', true)).toBe('Kubernetes');
    expect(formatTypeBadge('GCPlatformThing', 'gcp', true)).toBe('GC Platform Thing');
    expect(formatTypeBadge('', 'k8s', true)).toBe('');
    expect(formatTypeBadge(undefined, 'k8s', true)).toBe('');
  });
});

describe('decodeFilterOptions', () => {
  const d = decodeFilterOptions(payload);
  it('rebuilds the node maps from columns + dicts', () => {
    expect(d.nodeIdMap).toEqual({
      'k8s:acctA:loc:Workload:h:dep1': 'u1',
      'k8s:acctA:loc:Workload:h:sts1': 'u2',
      'aws:acctB:loc:Service:h:svc1': 'u3',
      'k8s:clusterX:loc:Workload:h:dep2': 'u4',
      'aws:acctA:loc:ComputeInstance:h:ec2a': 'u5',
    });
    expect(d.nodeClusterMap).toEqual({
      'k8s:acctA:loc:Workload:h:dep1': 'prod',
      'k8s:acctA:loc:Workload:h:sts1': 'prod',
      'k8s:clusterX:loc:Workload:h:dep2': 'clusterX',
    });
    expect(d.nodeSpecificTypeMap['aws:acctA:loc:ComputeInstance:h:ec2a']).toBe('EC2Instance');
    // account join map is keyed by node id (raw account uuid value)
    expect(d.nodeAccountMap).toEqual({ u1: ACC_A, u2: ACC_A, u3: ACC_B, u4: ACC_A, u5: ACC_A });
  });
  it('exposes the merged node_types as list + map, and bucket coverage', () => {
    expect(d.nodeTypeList.sort()).toEqual(['ComputeInstance', 'Service', 'Workload']);
    expect(d.specificTypesByNodeType.Workload).toEqual(['KubernetesDeployment', 'KubernetesStatefulSet']);
    expect(d.labelKeys).toEqual(['app', 'env']);
    expect(d.nodeBucketId).toEqual({
      'k8s:acctA:loc:Workload:h:dep1': 0,
      'k8s:acctA:loc:Workload:h:sts1': 1,
      'aws:acctB:loc:Service:h:svc1': 2,
      'k8s:clusterX:loc:Workload:h:dep2': 0,
      'aws:acctA:loc:ComputeInstance:h:ec2a': 3,
    });
  });
});

describe('computeFilterOptionsClientSide (over a decoded baseline)', () => {
  const baseline = decodeFilterOptions(payload);

  it('no filter → all nodes, all keys', () => {
    const r = computeFilterOptionsClientSide(baseline, {});
    expect(Object.keys(r.nodeIdMap)).toHaveLength(5);
    expect(labels(r)).toEqual(['app', 'env']);
    expect(attrs(r)).toEqual(['name', 'region']);
  });

  it('scopes nodes by broad node type', () => {
    const r = computeFilterOptionsClientSide(baseline, { broadNodeTypes: ['Workload'] });
    expect(keys(r)).toEqual(['k8s:acctA:loc:Workload:h:dep1', 'k8s:acctA:loc:Workload:h:sts1', 'k8s:clusterX:loc:Workload:h:dep2']);
  });

  it('scopes nodes by specific type', () => {
    const r = computeFilterOptionsClientSide(baseline, { specificTypes: ['KubernetesDeployment'] });
    expect(keys(r)).toEqual(['k8s:acctA:loc:Workload:h:dep1', 'k8s:clusterX:loc:Workload:h:dep2']);
  });

  it('scopes by account via node_id (k8s cluster node included)', () => {
    const r = computeFilterOptionsClientSide(baseline, { accountIds: [ACC_A] });
    expect(keys(r)).toEqual([
      'aws:acctA:loc:ComputeInstance:h:ec2a',
      'k8s:acctA:loc:Workload:h:dep1',
      'k8s:acctA:loc:Workload:h:sts1',
      'k8s:clusterX:loc:Workload:h:dep2',
    ]);
  });

  it('Option B: label/attr keys scope to the filtered node set (account ACC-B → no labels)', () => {
    const r = computeFilterOptionsClientSide(baseline, { accountIds: [ACC_B] });
    expect(keys(r)).toEqual(['aws:acctB:loc:Service:h:svc1']);
    // "app"/"env" only exist on ACC-A Workloads → hidden; attributes exist everywhere → shown.
    expect(labels(r)).toEqual([]);
    expect(attrs(r)).toEqual(['name', 'region']);
  });

  it('Option B: Workload selection keeps both labels (present on Workload filter buckets)', () => {
    const r = computeFilterOptionsClientSide(baseline, { broadNodeTypes: ['Workload'] });
    expect(labels(r)).toEqual(['app', 'env']);
  });
});

// #40701: integration and tenant-owned nodes carry account ids that are not cloud accounts.
describe('buildAccountOptions', () => {
  const TENANT = 'tenant-1';
  const GH = 'gh-integration-id';
  const GL = 'gl-integration-id';
  const PD = 'pd-integration-id';
  const ORPHAN = 'unparseable-account-id';
  const decoded = decodeFilterOptions({
    account_ids: [ACC_A, GH, GL, PD, TENANT, ORPHAN],
    node_keys: [
      'aws:acctA:loc:ComputeInstance:h:ec2a',
      'github:Github-Test::Repository::api',
      'gitlab:GitLab-test::Repository::web',
      'pagerduty:PagerDuty-test::Service::checkout',
      `external:${TENANT}::UserAccount::alice`,
      'legacy:key',
    ],
    node_ids: ['n1', 'n2', 'n3', 'n4', 'n5', 'n6'],
    node_account_idx: [0, 1, 2, 3, 4, 5],
  });
  const accounts = [
    { id: ACC_A, account_name: 'iteration-aws-test-185', cloud_provider: 'AWS' },
    { id: ACC_B, account_name: 'no-nodes', cloud_provider: 'GCP' },
  ];

  it('lists every account that owns nodes, integrations grouped under their provider', () => {
    const options = buildAccountOptions(accounts, decoded.accountIds, decoded.accountSources, TENANT);
    expect(options.map(({ label, value, group }) => ({ label, value, group }))).toEqual([
      { label: 'iteration-aws-test-185', value: ACC_A, group: 'AWS' },
      { label: 'Github-Test', value: GH, group: 'GitHub' },
      { label: 'GitLab-test', value: GL, group: 'GitLab' },
      { label: 'PagerDuty-test', value: PD, group: 'PagerDuty' },
      { label: TENANT_ACCOUNT_LABEL, value: TENANT, group: 'Other' },
      { label: ORPHAN, value: ORPHAN, group: 'Other' },
    ]);
  });

  it('names the tenant-owned entry from its key when the tenant id is unknown', () => {
    const options = buildAccountOptions(accounts, decoded.accountIds, decoded.accountSources, undefined);
    expect(options.find((o) => o.value === TENANT)).toMatchObject({ label: TENANT_ACCOUNT_LABEL, searchText: 'users groups' });
  });

  it('returns nothing before filter options load', () => {
    expect(buildAccountOptions(accounts, undefined, undefined, TENANT)).toEqual([]);
  });
});

describe('filterValueLabels', () => {
  // GCP's us-east1 (South Carolina) and AWS's us-east-1 (N. Virginia) differ by one dash.
  const values = ['global', 'us-east1', 'us-east-1', 'untagged'];
  const valueProviders = { global: ['aws', 'gcp'], 'us-east1': ['gcp'], 'us-east-1': ['aws', 'selfhosted'] };

  it('tags each value with its clouds when the values span more than one cloud', () => {
    expect(filterValueLabels(values, valueProviders)).toEqual({
      global: 'global · AWS, GCP',
      'us-east1': 'us-east1 · GCP',
      'us-east-1': 'us-east-1 · AWS, Self-hosted',
    });
  });

  it('tags nothing when every value comes from one cloud', () => {
    expect(filterValueLabels(['us-east-1', 'us-west-2'], { 'us-east-1': ['aws'], 'us-west-2': ['aws'] })).toEqual({});
  });

  it('ignores providers that are not clouds, so a namespace list stays plain', () => {
    // Namespaces come from Kubernetes and from nodes declared outside any account.
    expect(filterValueLabels(['default', 'payments'], { default: ['k8s'], payments: ['external', 'k8s'] })).toEqual({});
    // A mixed list tags only the values a cloud holds, and only with the cloud.
    expect(filterValueLabels(['web-1', 'checkout', 'bucket'], { 'web-1': ['aws', 'k8s'], checkout: ['k8s'], bucket: ['gcp'] })).toEqual({
      'web-1': 'web-1 · AWS',
      bucket: 'bucket · GCP',
    });
  });

  it('tags nothing when the response has no providers (an older backend)', () => {
    expect(filterValueLabels(values, undefined)).toEqual({});
  });

  it('does not take an inherited property name for a cloud', () => {
    expect(filterValueLabels(['a', 'b'], { a: ['aws'], b: ['constructor'] })).toEqual({});
  });
});
