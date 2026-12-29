import React from 'react';
import { render, screen } from '@testing-library/react';
import AdminConnections from '@components/user-management/AdminConnections';
import apiKubernetes from '@api1/kubernetes';
import apiHome from '@api1/home';

jest.mock('next/router', () => ({ useRouter: () => ({ push: jest.fn(), query: {}, asPath: '/user-management#overview' }) }));
jest.mock('@api1/kubernetes', () => ({ __esModule: true, default: { listk8ClusterData: jest.fn() } }));
jest.mock('@api1/home', () => ({ __esModule: true, default: { getCloudAccounts: jest.fn() } }));

const healthyK8sStatus = {
  relayConnection: true,
  prometheusConnection: true,
  logsConnection: true,
  opencostConnection: true,
  nodeAgentConnection: true,
};

// #41126: a Disconnected/Degraded row says why, and links to the account's health page.
describe('AdminConnections — reasons on non-healthy rows', () => {
  beforeEach(() => {
    apiKubernetes.listk8ClusterData.mockResolvedValue({
      cloudaccount_k8s_aggregate: [
        { account_id: 'k8s-ok', account_name: 'prod-cluster', agent: { status: 'CONNECTED', connection_status: healthyK8sStatus } },
        {
          account_id: 'k8s-amber',
          account_name: 'staging-cluster',
          agent: {
            status: 'CONNECTED',
            connection_status: { ...healthyK8sStatus, prometheusConnection: false, prometheusConnectionError: 'connection refused' },
          },
        },
      ],
    });
    apiHome.getCloudAccounts.mockResolvedValue([
      {
        id: 'gcp-1',
        account_name: 'billing-project',
        cloud_provider: 'GCP',
        agents: [{ status: 'NOT_CONNECTED', status_message: 'failed to read BigQuery row: context canceled' }],
      },
      { id: 'vm-1', account_name: 'on-prem-fleet', cloud_provider: 'SelfHosted', agents: [] },
    ]);
  });

  it("shows a disconnected cloud account's sync error and links to its health page", async () => {
    render(<AdminConnections />);
    expect(await screen.findByText('failed to read BigQuery row: context canceled')).toBeInTheDocument();
    expect(document.querySelector('#admin-connections-reason-gcp-1')).toHaveTextContent('failed to read BigQuery row: context canceled');
    expect(document.querySelector('#admin-connections-health-link-gcp-1 a')).toHaveAttribute('href', '/agentHealth?accountId=gcp-1#agent');
  });

  it('says no agent has connected for a self-hosted account, linking to the Proxy Agent tab', async () => {
    render(<AdminConnections />);
    expect(await screen.findByText('No agent has connected yet')).toBeInTheDocument();
    expect(document.querySelector('#admin-connections-health-link-vm-1 a')).toHaveAttribute('href', '/agentHealth?accountId=vm-1#proxy-agent');
  });

  it('names the failing component on a degraded cluster', async () => {
    render(<AdminConnections />);
    expect(await screen.findByText('Prometheus: connection refused')).toBeInTheDocument();
    expect(document.querySelector('#admin-connections-health-link-k8s-amber a')).toHaveAttribute('href', '/agentHealth?accountId=k8s-amber#agent');
  });

  it('shows no reason or link on a healthy row', async () => {
    render(<AdminConnections />);
    await screen.findByText('prod-cluster');
    expect(document.querySelector('#admin-connections-reason-k8s-ok')).toBeNull();
    expect(document.querySelector('#admin-connections-health-link-k8s-ok')).toBeNull();
  });
});
