import React from 'react';
import { render, screen, fireEvent } from '@testing-library/react';
import CustomProviderStepper from '../CustomProviderStepper';
import apiIntegrations from '@api1/integrations';

jest.mock('@api1/integrations', () => ({
  __esModule: true,
  default: {
    listIntegrationSchema: jest.fn(),
    testIntegrationConnectionByConfig: jest.fn(),
    addIntegrations: jest.fn(),
  },
}));

// Minimal custom-provider schema: name (Connection), auth type + API key
// (Credentials), model (Model).
const schema = {
  required: ['llm_provider'],
  properties: {
    integration_config_name: { type: 'string', priority: 21 },
    llm_provider: { type: 'string', enum: ['anthropic', 'custom'], priority: 20 },
    llm_model_name: { type: 'string', priority: 19 },
    llm_provider_api_key: {
      type: 'string',
      is_encrypted: true,
      priority: 18,
      required_when: { llm_provider: ['anthropic', 'custom'], llm_auth_type: ['api_key'] },
    },
    llm_auth_type: {
      type: 'string',
      enum: ['api_key', 'oauth_client_credentials'],
      default: 'api_key',
      priority: 18,
      show_when: { llm_provider: ['custom', 'azure'] },
    },
    // Belongs to the Credentials step (sent next to the auth header).
    llm_extra_headers: { type: 'string', priority: 15, show_when: { llm_provider: ['custom'] } },
    // Belongs to the account-mapping step, not to adding a provider.
    add_model_for_summarization: { type: 'boolean', priority: 10 },
  },
};

const noop = () => {};

describe('CustomProviderStepper', () => {
  beforeEach(() => {
    apiIntegrations.listIntegrationSchema.mockResolvedValue({ data: { data: { integrations_get_schema: { data: schema } } } });
  });

  // Regression: the failed-test branch rendered <Label tone='error'>, an
  // invalid tone that crashed the whole section (palette.bg of undefined).
  it('renders a failed Test connection on the Model step as a message, not a crash', async () => {
    apiIntegrations.testIntegrationConnectionByConfig.mockResolvedValue({ success: false, error: 'invalid api key' });
    render(<CustomProviderStepper open onClose={noop} onCreated={noop} />);

    // Step 1 — Connection: the config name is the only required field here.
    // Extra headers are not connection; the summarization override is not
    // part of adding a provider at all.
    await screen.findByText(/integration config name/i);
    expect(screen.queryByText(/llm extra headers/i)).not.toBeInTheDocument();
    expect(screen.queryByText(/add model for summarization/i)).not.toBeInTheDocument();
    fireEvent.change(screen.getAllByRole('textbox')[0], { target: { value: 'my-gateway' } });
    fireEvent.click(screen.getByRole('button', { name: /^next/i }));

    // Step 2 — Credentials: API key (required for auth_type=api_key) and the
    // extra headers next to it.
    await screen.findByText(/llm provider api key/i);
    expect(screen.getByText(/llm extra headers/i)).toBeInTheDocument();
    expect(screen.queryByText(/add model for summarization/i)).not.toBeInTheDocument();
    fireEvent.change(document.querySelector('input[type="password"]'), { target: { value: 'sk-test' } });
    fireEvent.click(screen.getByRole('button', { name: /^next/i }));

    // Step 3 — Model: a plain text field (no catalog for a custom endpoint);
    // Test connection lives here.
    await screen.findByText(/llm model name/i);
    expect(screen.queryByTestId('llm-model-picker')).not.toBeInTheDocument();
    expect(screen.queryByText(/add model for summarization/i)).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: /test connection/i }));
    expect(await screen.findByText('invalid api key')).toBeInTheDocument();
  });
});
