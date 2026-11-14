import '@testing-library/jest-dom';
import { render, screen, fireEvent } from '@testing-library/react';
import SpotActionModal from '@components/optimise-new/SpotActionModal';
import { getSpotCapacity } from '@api1/kubernetes/spotCapacity';

const push = jest.fn();
jest.mock('next/router', () => ({ useRouter: () => ({ push }) }));

let clusters: any[] = [];
jest.mock('@context/DataContext', () => ({ useData: () => ({ allCluster: clusters, selectedCluster: {} }) }));

jest.mock('@api1/kubernetes/spotCapacity', () => ({
  __esModule: true,
  getSpotCapacity: jest.fn(),
}));

jest.mock('@ui/Toast', () => ({ __esModule: true, toast: { success: jest.fn(), error: jest.fn() } }));

const getCapacity = getSpotCapacity as jest.Mock;

const rec = {
  id: 'rec-1',
  account_id: 'acct-1',
  category: 'K8sSpotRecommendation',
  rule_name: 'Spot instance recommendation',
  estimated_savings: 412,
  recommendation: JSON.stringify({ controller_name: 'checkout', namespace: 'shop', type: 'Deployment', total_pods: 3, node_flavor: 'm5.xlarge' }),
};

beforeEach(() => {
  push.mockReset();
  getCapacity.mockReset();
  clusters = [{ value: 'acct-1', k8s_provider: 'EKS', agent: { connection_status: {} } }];
});

describe('SpotActionModal', () => {
  it('offers the patch for the label the cluster’s spot nodes carry', async () => {
    getCapacity.mockResolvedValue({ spotNodes: 4, sampleLabels: { 'karpenter.sh/capacity-type': 'spot' }, sampleTaints: [] });
    const onCreateTicket = jest.fn();
    const onClose = jest.fn();
    render(<SpotActionModal open onClose={onClose} recommendation={rec} onCreateTicket={onCreateTicket} />);

    expect(await screen.findByText('Move checkout to Spot')).toBeInTheDocument();
    expect(screen.getByText('4 (karpenter.sh/capacity-type=spot)')).toBeInTheDocument();
    expect(screen.getByTestId('spot-patch-command')).toHaveTextContent('kubectl patch deployment checkout -n shop');
    expect(screen.getByTestId('spot-patch-note')).toHaveTextContent('restarts the pods one at a time');

    fireEvent.click(screen.getByRole('button', { name: 'Create Ticket' }));
    expect(onClose).toHaveBeenCalled();
    expect(onCreateTicket).toHaveBeenCalledWith(rec);
  });

  it('sends a Karpenter cluster with no spot nodes to its node pools', async () => {
    getCapacity.mockResolvedValue({ spotNodes: 0, sampleLabels: {}, sampleTaints: [] });
    clusters = [{ value: 'acct-1', k8s_provider: 'EKS', agent: { connection_status: { autoScalerType: 'karpenter' } } }];
    render(<SpotActionModal open onClose={jest.fn()} recommendation={rec} />);

    expect(await screen.findByText('Add Spot Capacity')).toBeInTheDocument();
    expect(screen.queryByTestId('spot-patch-command')).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Open Auto Scaler' }));
    expect(push).toHaveBeenCalledWith('/kubernetes/details/acct-1#optimize/auto-scaler');
  });

  it('gives an EKS cluster with no spot nodes the node group command', async () => {
    getCapacity.mockResolvedValue({ spotNodes: 0, sampleLabels: {}, sampleTaints: [] });
    render(<SpotActionModal open onClose={jest.fn()} recommendation={rec} />);

    expect(await screen.findByTestId('spot-add-capacity-command')).toHaveTextContent('eksctl create nodegroup');
    expect(screen.getByRole('button', { name: 'Copy Command' })).toBeInTheDocument();
  });

  it('still offers the move when the spot nodes cannot be read, and says what it assumed', async () => {
    getCapacity.mockResolvedValue(null);
    render(<SpotActionModal open onClose={jest.fn()} recommendation={rec} />);

    expect(await screen.findByTestId('spot-capacity-unknown')).toHaveTextContent('EKS');
    expect(screen.getByTestId('spot-patch-command')).toHaveTextContent('eks.amazonaws.com/capacityType');
  });
});
