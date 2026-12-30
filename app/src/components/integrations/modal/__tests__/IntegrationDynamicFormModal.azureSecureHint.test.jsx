import React from 'react';
import { render, screen, waitFor, fireEvent } from '@testing-library/react';
import IntegrationDynamicFormModal from '../IntegrationDynamicFormModal';
import apiIntegrations from '@api1/integrations';

// After an Azure Monitor webhook is added, the URL popup points to Azure's
// Secure Webhook, which the server checks once the Entra fields are saved.

jest.mock('@api1/integrations', () => ({
  __esModule: true,
  default: {
    listIntegrationSchema: jest.fn(),
    addIntegrations: jest.fn(),
  },
}));
jest.mock('@api1/user', () => ({ __esModule: true, default: { listAccounts: jest.fn().mockResolvedValue([]) } }));
jest.mock('@api1/tickets', () => ({ __esModule: true, default: {} }));
jest.mock('@api1/kubernetes', () => ({ __esModule: true, default: {} }));
jest.mock('@api1/observability', () => ({ __esModule: true, default: {} }));
jest.mock('@hooks/useTenantBranding', () => ({ getBrandTitle: () => 'Brand', useBrandingConfig: () => ({}) }));
jest.mock('../VmAgentCredentialsDialog', () => () => null);
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn(), info: jest.fn(), warning: jest.fn() } }));

const schema = {
  type: 'object',
  required: [],
  properties: {
    integration_config_name: { type: 'string', display_name: 'Integration Config Name', description: 'Name', priority: 1 },
  },
};

const addWebhook = async (integrationName) => {
  apiIntegrations.addIntegrations.mockResolvedValue({
    data: { data: { integrations_create_config: { id: 'wh-1', configs: [{ name: 'token', value: 'abc123' }] } } },
  });
  render(<IntegrationDynamicFormModal integrationName={integrationName} openModal handleClose={jest.fn()} title='Add' />);
  fireEvent.change(await screen.findByRole('textbox'), { target: { value: 'my-webhook' } });
  fireEvent.click(screen.getByRole('button', { name: 'Save Webhook' }));
  await waitFor(() => expect(apiIntegrations.addIntegrations).toHaveBeenCalled());
};

beforeEach(() => {
  jest.clearAllMocks();
  apiIntegrations.listIntegrationSchema.mockResolvedValue({ data: { data: { integrations_get_schema: { data: schema } } } });
});

it('shows the Secure Webhook hint after adding an Azure Monitor webhook', async () => {
  await addWebhook('azure_monitor_webhook');

  const hint = await screen.findByTestId('new-webhook-secure-hint');
  expect(hint).toHaveTextContent('Secure Webhook action in Azure');
  expect(screen.getByText(/\/api\/webhooks\/azure-monitor\?token=abc123/)).toBeInTheDocument();
});

it('shows no Secure Webhook hint for other webhooks', async () => {
  await addWebhook('datadog_webhook');

  await screen.findByText(/\/api\/webhooks\/datadog\?token=abc123/);
  expect(screen.queryByTestId('new-webhook-secure-hint')).not.toBeInTheDocument();
});
