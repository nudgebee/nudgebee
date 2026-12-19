import React from 'react';
import { render, screen } from '@testing-library/react';
import { CredentialActions } from '../ProvidersTable';

// Shape a credential the way parseIntegrationItem leaves it (config values as
// a { name, value } array).
const cred = (cfg) => ({
  id: 'c1',
  name: 'my-cred',
  integration_config_values: Object.entries(cfg).map(([name, value]) => ({ name, value })),
});

const noop = () => {};

describe('CredentialActions — Add model affordance', () => {
  it('shows the Add model button when onAddModel is provided (known provider)', () => {
    render(<CredentialActions credential={cred({})} onEdit={noop} onDelete={noop} onAddModel={noop} />);
    expect(screen.getByRole('button', { name: /add model to my-cred/i })).toBeInTheDocument();
  });

  it('does not show it when onAddModel is omitted (custom provider)', () => {
    render(<CredentialActions credential={cred({ llm_model_name: 'claude' })} onEdit={noop} onDelete={noop} />);
    expect(screen.queryByRole('button', { name: /add (fallback )?model/i })).not.toBeInTheDocument();
  });

  it('labels it "Add fallback model" once the credential has a primary model', () => {
    render(<CredentialActions credential={cred({ llm_model_name: 'claude' })} onEdit={noop} onDelete={noop} onAddModel={noop} />);
    expect(screen.getByRole('button', { name: /add fallback model to my-cred/i })).toBeInTheDocument();
  });
});
