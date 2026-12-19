import React from 'react';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import apiAutoPlaybook from '@api1/autoPlaybook';
import Vertical from '@components/autopilot/form/AutoOptimizeVerticalRightSizingSingleConfiguration';
import Horizontal from '@components/autopilot/form/AutoOptimizeHorizontalRightSizingSingleConfiguration';
import PV from '@components/autopilot/form/AutoOptimizePVRightSizingSingleConfiguration';

jest.mock('next/router', () => ({ useRouter: () => ({ query: {}, push: jest.fn() }) }));
jest.mock('@context/DataContext', () => ({ useData: () => ({ selectedCluster: { value: 'a', cloud_provider: 'K8s' }, allCluster: [] }) }));
jest.mock('@api1/autoPlaybook', () => {
  const update = jest.fn().mockResolvedValue({ data: {} });
  const api = { singleConfigUpdateAuotPilot: update };
  return { __esModule: true, default: new Proxy(api, { get: (t: any, k) => t[k] ?? jest.fn().mockResolvedValue({ data: {} }) }) };
});
jest.mock('@api1/account', () => ({ __esModule: true, default: new Proxy({}, { get: () => jest.fn().mockResolvedValue({ data: {} }) }) }));
jest.mock('@api1/integrations', () => ({ __esModule: true, default: new Proxy({}, { get: () => jest.fn().mockResolvedValue({ data: {} }) }) }));
jest.mock('@api1/kubernetes', () => ({ __esModule: true, default: new Proxy({}, { get: () => jest.fn().mockResolvedValue({ data: {} }) }) }));
jest.mock('@components/autopilot/form/AutoOptimizeVerticalRightSizingForm', () => () => null);
jest.mock('@components/autopilot/form/AutoOptimizeNotificationForm', () => () => null);
jest.mock('@components/autopilot/card/AutoOptimizeHeaderCard', () => () => null);
jest.mock('@components/runbooks/RunbookTargetResource', () => () => null);
jest.mock('@components/tickets/TicketFormSection', () => () => null);
jest.mock('@shared/widgets/CustomDateTimePicker', () => () => null);

const update = apiAutoPlaybook.singleConfigUpdateAuotPilot as jest.Mock;
const liveWithApproval = { status: 'Active', attributes: { require_approval: true } };
const staleDryRun = { status: 'Dryrun', attributes: { require_approval: true } };
const staleDisabledDryRun = { status: 'Disabled', attributes: { require_approval: true, dry_run: true } };

const renderForm = (Form: React.ComponentType<any>, rule: object) =>
  render(
    <Form
      closeAutoPilotSingleConfigModal={jest.fn()}
      setIsLoading={jest.fn()}
      accountOptions={[{ label: 'cluster-a', value: 'a' }]}
      defaultAccountId='a'
      autoOptimizeData={{ id: 'r', account_id: 'a', category: 'vertical_rightsize', resource_filter: [{ namespace: 'shop' }], ...rule }}
      currentData={{}}
    />
  );

const approval = () => screen.getByLabelText('Require approval') as HTMLInputElement;
const dryRun = () => screen.getByLabelText('Dry Run') as HTMLInputElement;
const toggle = (el: HTMLElement) => fireEvent.click(el);
const save = async () => {
  fireEvent.click(screen.getByRole('button', { name: 'Update Auto Optimize Rule' }));
  await waitFor(() => expect(update).toHaveBeenCalled());
  return update.mock.calls[0][0];
};

beforeEach(() => update.mockClear());

describe('Vertical form Require approval', () => {
  it('saves approval off with Dry Run on', async () => {
    renderForm(Vertical, liveWithApproval);
    expect(approval()).toBeChecked();
    toggle(dryRun());
    expect(approval()).not.toBeChecked();
    expect(approval()).toBeDisabled();
    expect(await save()).toMatchObject({ dryrun: true, require_approval: false });
  });

  it('keeps showing approval off when Dry Run is turned back off', async () => {
    renderForm(Vertical, liveWithApproval);
    toggle(dryRun());
    toggle(dryRun());
    expect(approval()).not.toBeChecked();
    expect(approval()).toBeEnabled();
    expect(await save()).toMatchObject({ dryrun: false, require_approval: false });
  });

  it.each([
    ['running', staleDryRun],
    ['disabled', staleDisabledDryRun],
  ])('does not bring back a stale value on a %s Dry Run rule', async (_, rule) => {
    renderForm(Vertical, rule);
    expect(approval()).not.toBeChecked();
    toggle(dryRun());
    expect(approval()).not.toBeChecked();
    expect(await save()).toMatchObject({ dryrun: false, require_approval: false });
  });

  it('warns that going live applies changes when approval stays off', () => {
    renderForm(Vertical, staleDryRun);
    toggle(dryRun());
    expect(screen.getByText('This rule will start changing real workloads on its next run.')).toBeInTheDocument();
  });

  it('lets approval be turned on while going live, and says so', async () => {
    renderForm(Vertical, staleDryRun);
    toggle(dryRun());
    toggle(approval());
    expect(screen.getByText(/Nothing is applied until an account editor approves/)).toBeInTheDocument();
    expect(await save()).toMatchObject({ dryrun: false, require_approval: true });
  });

  it('leaves a live rule gated', async () => {
    renderForm(Vertical, liveWithApproval);
    expect(await save()).toMatchObject({ dryrun: false, require_approval: true });
  });
});

describe.each([
  ['Horizontal', Horizontal],
  ['PV', PV],
])('%s form Require approval', (_, Form) => {
  it.each([
    ['running', staleDryRun],
    ['disabled', staleDisabledDryRun],
  ])('shows and saves approval off on a %s Dry Run rule', async (__, rule) => {
    renderForm(Form, rule);
    expect(approval()).not.toBeChecked();
    expect(approval()).toBeDisabled();
    expect(screen.getByText('Not needed for a dry run, which applies nothing.')).toBeInTheDocument();
    expect(await save()).toMatchObject({ dryrun: true, require_approval: false });
  });

  it('leaves a live rule gated and editable', async () => {
    renderForm(Form, liveWithApproval);
    expect(approval()).toBeChecked();
    expect(approval()).toBeEnabled();
    expect(await save()).toMatchObject({ dryrun: false, require_approval: true });
  });
});
