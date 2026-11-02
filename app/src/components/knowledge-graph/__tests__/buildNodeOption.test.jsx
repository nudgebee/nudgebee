// Node filter options (#41140): type-ahead finds a node by its type, as the badge
// shows it or as one word, not only by name/namespace/cluster/region.
import { buildNodeOption } from '../KnowledgeGraph';

const DAEMONSET = 'k8s:dev-cluster:us-central1:Workload:monitoring:node-exporter';
const DEPLOYMENT = 'k8s:dev-cluster:us-central1:Workload:payments:checkout-api';
const EC2 = 'aws:acct-a:us-east-1:ComputeInstance:vpc-0abc:web-1';
const IAM_ROLE = 'aws:acct-a:global:IAMRole:none:ec2-ssm-role';
const CONFIG_MAP = 'k8s:prod-cluster:us-west1:ConfigMap:default:app-settings';
const KMS_KEY = 'aws:acct-a:eu-west-1:KMSKey:none:alias-app';

const clusterMap = { [DAEMONSET]: 'dev-cluster', [DEPLOYMENT]: 'dev-cluster' };
const specificTypeMap = {
  [DAEMONSET]: 'KubernetesDaemonSet',
  [DEPLOYMENT]: 'KubernetesDeployment',
  [EC2]: 'EC2Instance',
  [CONFIG_MAP]: 'KubernetesConfigMap',
};

const options = [DAEMONSET, DEPLOYMENT, EC2, IAM_ROLE, CONFIG_MAP, KMS_KEY].map((key) => buildNodeOption(key, key, clusterMap, specificTypeMap, {}));

// Same haystack FilterDropdown searches: the trimmed query against the visible label plus `searchText`.
const search = (q) => options.filter((o) => `${o.label} ${o.searchText || ''}`.toLowerCase().includes(q.trim().toLowerCase())).map((o) => o.value);

it('keeps the badge on the specific type', () => {
  expect(options.map((o) => o.badge)).toEqual(['Daemon Set', 'Deployment', 'EC2 Instance', 'IAM Role', 'Config Map', 'KMS Key']);
});

it.each([
  ['daemonset', [DAEMONSET]],
  ['Daemon Set', [DAEMONSET]],
  ['DAEMONSET', [DAEMONSET]],
  ['deployment', [DEPLOYMENT]],
  ['EC2 Instance', [EC2]],
  ['IAM Role', [IAM_ROLE]],
  // #42122: the spaced names the Node Type filter shows, typed in any case.
  ['config map', [CONFIG_MAP]],
  ['ConfigMap', [CONFIG_MAP]],
  ['kubernetes config map', [CONFIG_MAP]],
  ['kms key', [KMS_KEY]],
  ['iam role', [IAM_ROLE]],
])('finds a node by its type: %s', (q, expected) => {
  expect(search(q)).toEqual(expected);
});

// Membership only: FilterDropdown ranks name matches (the IAM role) above searchText-only ones.
it('finds EC2 instances by "EC2", as well as names that contain it', () => {
  expect(search('EC2').sort()).toEqual([EC2, IAM_ROLE].sort());
});

it.each([
  ['node-exporter', [DAEMONSET]],
  ['  CHECKOUT-API  ', [DEPLOYMENT]],
  ['payments', [DEPLOYMENT]],
  ['dev-cluster', [DAEMONSET, DEPLOYMENT]],
  ['us-east-1', [EC2]],
])('still finds a node by name, namespace, cluster or region: %s', (q, expected) => {
  expect(search(q)).toEqual(expected);
});
