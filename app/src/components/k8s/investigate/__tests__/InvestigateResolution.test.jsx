import '@testing-library/jest-dom';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import InvestigateResolution from '@components/k8s/investigate/InvestigateResolution';
import apiRecommendations from '@api1/recommendation';

jest.mock('@api1/recommendation', () => ({ __esModule: true, default: { applyRecommendation: jest.fn() } }));
jest.mock('@api1/kubernetes', () => ({ __esModule: true, default: {} }));
jest.mock('@components/k8s/investigate/useRollbackCheck', () => ({ useRollbackCheck: () => ({ status: 'idle' }) }));

const renderFor = (aggregationKey) =>
  render(
    <InvestigateResolution
      row={{ id: 'event-1', cloud_account_id: 'account-1', aggregation_key: aggregationKey, evidences: [] }}
      handleClose={jest.fn()}
      updateInvestigateSuccessSnackBar={jest.fn()}
    />
  );

const submit = async () => {
  fireEvent.click(screen.getByRole('button', { name: 'Submit' }));
  await waitFor(() => expect(apiRecommendations.applyRecommendation).toHaveBeenCalled());
  return apiRecommendations.applyRecommendation.mock.calls[0][2];
};

const firstNumberField = () => screen.getAllByRole('spinbutton')[0];

beforeEach(() => {
  apiRecommendations.applyRecommendation.mockReset();
  apiRecommendations.applyRecommendation.mockResolvedValue({});
});

describe('the memory limit fix', () => {
  it('shows its unit', () => {
    renderFor('PodMemoryReachingLimit');
    expect(screen.getByText('Mi')).toBeInTheDocument();
  });

  it.each([
    ['2048', '2048Mi'],
    ['1.5', '1.5Mi'],
    ['1e3', '1000Mi'],
  ])('sends %s as the quantity %s', async (typed, sent) => {
    renderFor('PodMemoryReachingLimit');
    fireEvent.change(firstNumberField(), { target: { value: typed } });
    expect(await submit()).toMatchObject({ size: sent });
  });

  it('adds no unit to a restart, which has no size', async () => {
    renderFor('PodMemoryReachingLimit');
    fireEvent.click(screen.getByRole('radio', { name: 'Restart' }));
    expect(await submit()).toMatchObject({ size: '', restart: true });
  });
});

it('leaves the CPU fix in cores', async () => {
  renderFor('CPUThrottlingHigh');
  expect(screen.queryByText('Mi')).not.toBeInTheDocument();
  fireEvent.change(firstNumberField(), { target: { value: '2' } });
  expect(await submit()).toMatchObject({ size: '2' });
});

it('leaves the volume fix to the server, which adds Gi', async () => {
  renderFor('KubePersistentVolumeFillingUp');
  fireEvent.change(firstNumberField(), { target: { value: '10' } });
  expect(await submit()).toMatchObject({ size: '10' });
});
