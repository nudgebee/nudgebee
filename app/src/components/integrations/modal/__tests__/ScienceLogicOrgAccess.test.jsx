import React from 'react';
import { render, screen, waitFor } from '@testing-library/react';
import ScienceLogicOrgAccess from '../ScienceLogicOrgAccess';
import { ENCRYPTED_MASK } from '@api1/integrations/helpers';
import apiIntegrations from '@api1/integrations';

jest.mock('@api1/integrations', () => ({
  __esModule: true,
  default: { getAutogenOptions: jest.fn() },
}));

const OWNER = '11111111-1111-1111-1111-111111111111';
const CUST = '22222222-2222-2222-2222-222222222222';
const K8S = '33333333-3333-3333-3333-333333333333';
const GONE = '44444444-4444-4444-4444-444444444444';

const accountOptions = [
  { label: 'MSP Ops', value: OWNER, group: 'AWS' },
  { label: 'Globex Web', value: CUST, group: 'Azure' },
  { label: 'Acme Prod', value: K8S, group: 'K8s' },
];
const config = { properties: { password: { is_encrypted: true }, api_key: { is_encrypted: true } } };
const formValues = {
  account_id: [K8S, CUST, OWNER],
  owner_account_id: OWNER,
  sl1_url: 'https://sl1.example.com',
  username: 'reader',
  password: ENCRYPTED_MASK,
  connection_mode: 'direct',
};
const saved = JSON.stringify([
  { account_id: K8S, organization_ids: ['4'], cluster_device_id: '424' },
  { account_id: CUST, organization_ids: ['7'] },
]);

const renderCards = (props) =>
  render(
    <ScienceLogicOrgAccess value={saved} onChange={jest.fn()} formValues={formValues} config={config} accountOptions={accountOptions} {...props} />
  );

beforeEach(() => {
  jest.clearAllMocks();
  apiIntegrations.getAutogenOptions.mockImplementation(({ autogen_func }) =>
    Promise.resolve(
      autogen_func === 'listSL1Organizations'
        ? { options: [{ label: 'Fastlane', value: '4' }], message: '' }
        : { options: [{ label: 'FL1-Open-Telemetry-Website', value: '424', group: '4' }], message: '' }
    )
  );
});

it('shows one card per selected account, by name, and loads nothing before Test Connection', () => {
  const onChange = jest.fn();
  renderCards({ unlocked: false, onChange });
  expect(screen.getByText('Acme Prod')).toBeInTheDocument();
  expect(screen.getByText('Globex Web')).toBeInTheDocument();
  expect(screen.getByText('MSP Ops')).toBeInTheDocument();
  expect(screen.getByText('Reads every SL1 organization.')).toBeInTheDocument();
  expect(screen.getByText(/Run Test Connection/)).toBeInTheDocument();
  expect(apiIntegrations.getAutogenOptions).not.toHaveBeenCalled();
  expect(onChange).not.toHaveBeenCalled();
});

it('loads organizations and clusters with the masked secret sent blank', async () => {
  renderCards({ unlocked: true });
  await waitFor(() => expect(apiIntegrations.getAutogenOptions).toHaveBeenCalledTimes(2));
  const calls = apiIntegrations.getAutogenOptions.mock.calls.map(([req]) => req);
  expect(calls.map((c) => c.autogen_func).sort()).toEqual(['listSL1Clusters', 'listSL1Organizations']);
  expect(calls[0].form_values).toMatchObject({ sl1_url: 'https://sl1.example.com', username: 'reader', password: '' });
  expect(calls[0].form_values).not.toHaveProperty('owner_account_id');
});

it('shows what SL1 or the server says when the lists cannot load', async () => {
  apiIntegrations.getAutogenOptions.mockResolvedValue({
    options: [],
    message: 'Through a forager, SL1 organizations and clusters load after the integration is saved.',
  });
  renderCards({ unlocked: true });
  expect(await screen.findByText(/load after the integration is saved/)).toBeInTheDocument();
});

it('drops access for an account taken out of the selection', () => {
  const onChange = jest.fn();
  const withGone = JSON.stringify([...JSON.parse(saved), { account_id: GONE, organization_ids: ['12'] }]);
  renderCards({ unlocked: false, onChange, value: withGone });
  expect(onChange).toHaveBeenCalledWith(saved);
});

it('warns about a customer account with no organization', () => {
  renderCards({ unlocked: false, value: JSON.stringify([{ account_id: K8S, organization_ids: ['4'] }]) });
  expect(screen.getByText('Reads nothing from SL1 until you pick an organization.')).toBeInTheDocument();
});

it('clears the saved access when every account is taken out', () => {
  const onChange = jest.fn();
  renderCards({ unlocked: false, onChange, formValues: { ...formValues, account_id: [], owner_account_id: '' } });
  expect(onChange).toHaveBeenCalledWith('');
});

it('leaves an unreadable saved list alone', () => {
  const onChange = jest.fn();
  renderCards({ unlocked: false, onChange, value: '[{' });
  expect(onChange).not.toHaveBeenCalled();
});
