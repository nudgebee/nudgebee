import React from 'react';
import { fireEvent, render, screen } from '@testing-library/react';
import AutoOptimizeVerticalRightSizingSingleConfiguration from '@components/autopilot/form/AutoOptimizeVerticalRightSizingSingleConfiguration';

jest.mock('next/router', () => ({ useRouter: () => ({ query: {}, push: jest.fn() }) }));
jest.mock('@context/DataContext', () => ({ useData: () => ({ selectedCluster: { value: 'a', cloud_provider: 'K8s' }, allCluster: [] }) }));
jest.mock('@api1/autoPlaybook', () => ({ __esModule: true, default: new Proxy({}, { get: () => jest.fn().mockResolvedValue({ data: {} }) }) }));
jest.mock('@api1/account', () => ({ __esModule: true, default: new Proxy({}, { get: () => jest.fn().mockResolvedValue({ data: {} }) }) }));
jest.mock('@api1/integrations', () => ({ __esModule: true, default: new Proxy({}, { get: () => jest.fn().mockResolvedValue({ data: {} }) }) }));
jest.mock('@api1/kubernetes', () => ({ __esModule: true, default: new Proxy({}, { get: () => jest.fn().mockResolvedValue({ data: {} }) }) }));
jest.mock('@components/autopilot/form/AutoOptimizeVerticalRightSizingForm', () => () => null);
jest.mock('@components/autopilot/form/AutoOptimizeNotificationForm', () => () => null);
jest.mock('@components/autopilot/form/AutoOptimizeActionButtons', () => () => null);
jest.mock('@components/runbooks/RunbookTargetResource', () => () => null);
jest.mock('@components/tickets/TicketFormSection', () => () => null);
jest.mock('@shared/widgets/CustomDateTimePicker', () => () => null);

const renderForm = (props = {}) =>
  render(
    <AutoOptimizeVerticalRightSizingSingleConfiguration
      closeAutoPilotSingleConfigModal={jest.fn()}
      setIsLoading={jest.fn()}
      accountOptions={[{ label: 'cluster-a', value: 'a' }]}
      defaultAccountId='a'
      autoOptimizeData={{}}
      currentData={{}}
      {...props}
    />
  );
const cron = () => (document.querySelector('input[name="updateCron"]') as HTMLInputElement).value;
const openDaily = () => fireEvent.click(screen.getByRole('radio', { name: 'Daily' }));
const hourPicker = () => document.getElementById('auto-optimize-schedule-hours') as HTMLElement;

describe('Auto Optimize schedule hours', () => {
  it('renders hours as one compact field, not a row of 24 buttons', () => {
    renderForm();
    openDaily();
    expect(hourPicker()).toBeInTheDocument();
    expect(screen.queryByRole('group', { name: 'Daily hours' })).not.toBeInTheDocument();
  });

  it('writes the picked hours into the cron, including the last hour of the day', async () => {
    renderForm();
    openDaily();
    fireEvent.click(hourPicker());
    fireEvent.click(await screen.findByText('11:00 PM'));
    expect(cron()).toBe('0 23 * * *');
    fireEvent.click(await screen.findByText('9:00 AM'));
    expect(cron()).toBe('0 9,23 * * *');
  });
});
