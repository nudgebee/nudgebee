import { columnValue, parseRelayList, readErrorText, toCrdDetails, toCrdRow } from '../KubernetesCRDs';

const crd = {
  metadata: { name: 'autoscalingrunnersets.actions.github.com', creationTimestamp: '2026-01-01T00:00:00Z' },
  spec: {
    group: 'actions.github.com',
    scope: 'Namespaced',
    names: { kind: 'AutoscalingRunnerSet', plural: 'autoscalingrunnersets' },
    versions: [
      { name: 'v1beta1', served: true, storage: false },
      {
        name: 'v1alpha1',
        served: true,
        storage: true,
        additionalPrinterColumns: [
          { name: 'Maximum Runners', jsonPath: '.spec.maxRunners' },
          { name: 'Age', jsonPath: '.metadata.creationTimestamp' },
          { name: 'Hidden', jsonPath: '.spec.x', priority: 1 },
        ],
      },
    ],
  },
};

describe('CRDs tab', () => {
  it('queries the stored version and keeps its default printer columns', () => {
    expect(toCrdRow(crd)).toMatchObject({
      kind: 'AutoscalingRunnerSet',
      plural: 'autoscalingrunnersets',
      version: 'v1alpha1',
      columns: [{ name: 'Maximum Runners', path: 'spec.maxRunners' }],
    });
  });
  it('reads snake_case printer columns', () => {
    const versions = [{ name: 'v1', storage: true, additional_printer_columns: [{ name: 'A', json_path: '.a' }] }];
    expect(toCrdRow({ ...crd, spec: { ...crd.spec, versions } }).columns).toEqual([{ name: 'A', path: 'a' }]);
  });
  it('shows a dash for a missing value, keeps zero', () => {
    expect(columnValue({ a: 0 }, 'a')).toBe('0');
    expect(columnValue({}, 'a')).toBe('-');
  });
  it('finds camelCase column paths on snake_case objects', () => {
    expect(columnValue({ spec: { max_runners: 8 } }, 'spec.maxRunners')).toBe('8');
    expect(columnValue({ status: { current_runners: 0 } }, 'status.currentRunners')).toBe('0');
  });
  it('builds details, reading snake_case names and hiding the last-applied annotation', () => {
    const details = toCrdDetails({
      metadata: {
        name: 'a.b',
        labels: { app: 'x' },
        annotations: { 'kubectl.kubernetes.io/last-applied-configuration': '{}', note: 'y' },
      },
      spec: {
        names: { plural: 'as', short_names: ['a', 'aa'] },
        versions: [
          { name: 'v1', served: true },
          { name: 'v0', served: false },
        ],
      },
    });
    const byName = Object.fromEntries(details.map((d) => [d.name, d]));
    expect(byName['Short Names'].value).toBe('a, aa');
    expect(byName.Versions.value).toBe('v1');
    expect(byName.Categories.value).toBe('-');
    expect(byName.Labels.labels).toEqual(['app=x']);
    expect(byName.Annotations.labels).toEqual(['note=y']);
  });
  it('unwraps the relay list', () => {
    const wrap = (data) => ({ data: { findings: [{ evidence: [{ data }] }] } });
    expect(parseRelayList(wrap(JSON.stringify([{ data: [crd] }]))).items).toEqual([crd]);
    expect(parseRelayList(wrap(JSON.stringify([{ data: JSON.stringify([crd]) }]))).items).toEqual([crd]);
  });
  it('passes the agent error through', () => {
    expect(parseRelayList({ data: { error: 'forbidden' } })).toEqual({ error: 'forbidden' });
    expect(parseRelayList({}).error).toBeTruthy();
  });
  it('says what to grant when RBAC refuses the read', () => {
    const forbidden =
      'list vmanomalies: vmanomalies.operator.victoriametrics.com is forbidden: User "system:serviceaccount:a:b" cannot list resource "vmanomalies"';
    const text = readErrorText('vmanomalies', 'operator.victoriametrics.com', forbidden);
    expect(text.title).toBe('The agent is not allowed to read vmanomalies');
    expect(text.message).toContain('operator.victoriametrics.com');
    expect(text.message).toContain('runner.customResourceRead.enabled: true');
    expect(text.message).toContain('runner.customClusterRoleRules');
  });
  it('passes any other error through', () => {
    expect(readErrorText('CRDs', 'apiextensions.k8s.io', 'The request failed.')).toEqual({
      title: 'Could not read CRDs',
      message: 'The request failed.',
    });
  });
});
