import { render, waitFor } from '@testing-library/react';
import k8sApi from '@api1/kubernetes';
import apiKubernetes1 from '@api1/kubernetes1';
import {
  KubernetesDiskIO,
  KubernetesDiskTrend,
  KubernetesNetwork,
  KubernetesRequestResponseTrend,
  KubernetesUtilizationCharts2,
} from '@components/k8s/common/KubernetesTable';

jest.mock('@api1/kubernetes1', () => ({ __esModule: true, default: { utilisationApi: jest.fn() } }));
jest.mock('@api1/kubernetes', () => ({ __esModule: true, default: { getK8sPodGroupings2: jest.fn() } }));
jest.mock('@context/NubiGlobalChatContext', () => ({ useNubiGlobalChat: () => ({ openWithContext: jest.fn() }) }));
jest.mock('@ui/Chart', () => ({ __esModule: true, default: { Line: () => <div data-testid='chart' /> } }));

// Each Utilization Trends chart must send the account however its caller supplied it: the
// Knowledge Graph passes it only as a prop, the /grouping page only inside the query. The
// gateway answers a request without one with a 502, which the chart shows as "No data".
// Each row: the chart, the API it calls, and how that API reads the account from its argument.
const charts = [
  ['KubernetesRequestResponseTrend', KubernetesRequestResponseTrend, () => apiKubernetes1.utilisationApi, (a) => a.accountId || a.account_id],
  ['KubernetesNetwork', KubernetesNetwork, () => apiKubernetes1.utilisationApi, (a) => a.accountId || a.account_id],
  ['KubernetesDiskIO', KubernetesDiskIO, () => apiKubernetes1.utilisationApi, (a) => a.accountId || a.account_id],
  ['KubernetesDiskTrend', KubernetesDiskTrend, () => apiKubernetes1.utilisationApi, (a) => a.accountId || a.account_id],
  // getK8sPodGroupings2(limit, query): reads query.accountId only.
  ['KubernetesUtilizationCharts2', KubernetesUtilizationCharts2, () => k8sApi.getK8sPodGroupings2, (_limit, q) => q.accountId],
];

describe.each(charts)('%s account id', (_name, Chart, api, readAccount) => {
  const sentAccount = async (props) => {
    render(<Chart {...props} />);
    await waitFor(() => expect(api()).toHaveBeenCalled());
    return readAccount(...api().mock.calls[0]);
  };

  beforeEach(() => {
    apiKubernetes1.utilisationApi.mockReset().mockResolvedValue([]);
    k8sApi.getK8sPodGroupings2.mockReset().mockResolvedValue({ data: { k8s_pod_groupings: [] } });
  });

  it('sends the accountId prop when the query has none (Knowledge Graph)', async () => {
    expect(await sentAccount({ accountId: 'acc-prop', query: { workload_name: 'kube-dns', namespace_name: 'kube-system' } })).toBe('acc-prop');
  });

  it('keeps the query account when the prop is missing (/grouping)', async () => {
    expect(await sentAccount({ accountId: undefined, query: { workloadName: 'cart', accountId: 'acc-query' } })).toBe('acc-query');
  });

  it('reads the snake_case account_id from the query too', async () => {
    expect(await sentAccount({ query: { workloadName: 'cart', account_id: 'acc-snake' } })).toBe('acc-snake');
  });
});
