import React from 'react';
import { render, screen } from '@testing-library/react';
import { ProviderCredentials } from '../ProvidersTable';

const cred = (id, cfg) => ({
  id,
  name: id,
  integration_config_values: Object.entries(cfg).map(([name, value]) => ({ name, value })),
  integrations_cloud_accounts: [],
});

const noop = () => {};

describe('ProviderCredentials — Add model affordance (full chain)', () => {
  it('renders an Add model action on a KNOWN provider credential', () => {
    render(
      <ProviderCredentials
        provider={{ key: 'googleai', type: 'googleai', kind: 'known', label: 'Google AI', credentials: [cred('c1', { llm_model_name: 'gemini' })] }}
        onEdit={noop}
        onDelete={noop}
        onAddModel={noop}
        onRemoveModel={noop}
      />
    );
    expect(screen.getByRole('button', { name: /add fallback model to c1/i })).toBeInTheDocument();
    // The model shows inline, removable — the chip's own dismiss × is a button
    // labelled "Remove <model>".
    expect(screen.getByRole('button', { name: /remove gemini/i })).toBeInTheDocument();
  });

  it('does NOT render an Add model action on a CUSTOM provider credential', () => {
    render(
      <ProviderCredentials
        provider={{ key: 'custom-x1', type: 'custom', kind: 'custom', label: 'openrouter', credentials: [cred('x1', { llm_model_name: 'qwen' })] }}
        onEdit={noop}
        onDelete={noop}
        onAddModel={noop}
        onRemoveModel={noop}
      />
    );
    expect(screen.queryByRole('button', { name: /add (fallback )?model/i })).not.toBeInTheDocument();
    // Custom credentials carry a single model and no fallbacks — not removable here.
    expect(screen.queryByRole('button', { name: /remove qwen/i })).not.toBeInTheDocument();
  });
});
