import React from 'react';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import DeleteCredentialDialog from '../DeleteCredentialDialog';
import apiIntegrations from '@api1/integrations';

jest.mock('@api1/integrations', () => ({
  __esModule: true,
  default: { checkLLMDefaults: jest.fn(), deleteIntegrations: jest.fn() },
}));
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn(), warning: jest.fn() } }));

const credential = { id: 'c1', name: 'gemini-main', source: 'user' };
const clean = { env_configured: true, tenant_default: null, affected: [], replaced_account_defaults: [], blocked: [] };

beforeEach(() => {
  jest.clearAllMocks();
  apiIntegrations.deleteIntegrations.mockResolvedValue({ data: { data: { integrations_delete_config: { status: 'success' } } } });
});

describe('DeleteCredentialDialog', () => {
  it('checks the impact first; Delete is disabled until the check returns, then deletes by name', async () => {
    let resolve;
    apiIntegrations.checkLLMDefaults.mockReturnValue(new Promise((r) => (resolve = r)));
    const onDeleted = jest.fn();
    render(<DeleteCredentialDialog credential={credential} onClose={() => {}} onDeleted={onDeleted} />);
    expect(apiIntegrations.checkLLMDefaults).toHaveBeenCalledWith({ op: 'delete', integration_id: 'c1' });
    expect(screen.getByRole('button', { name: 'Delete' })).toBeDisabled();
    resolve(clean);
    await waitFor(() => expect(screen.getByRole('button', { name: 'Delete' })).toBeEnabled());
    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    await waitFor(() => expect(onDeleted).toHaveBeenCalled());
    expect(apiIntegrations.deleteIntegrations).toHaveBeenCalledWith({
      integration_config_name: 'gemini-main',
      integration_name: 'llm',
      source: 'user',
    });
  });

  it('a blocked report leaves only Close and shows the accounts that would have no LLM', async () => {
    apiIntegrations.checkLLMDefaults.mockResolvedValue({ ...clean, blocked: [{ account_id: 'a', account_name: 'prod' }] });
    render(<DeleteCredentialDialog credential={credential} onClose={() => {}} onDeleted={() => {}} />);
    expect(await screen.findByTestId('llm-defaults-blocked')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Delete' })).not.toBeInTheDocument();
    expect(document.getElementById('delete-credential-cancel-btn')).toHaveTextContent('Close');
    expect(apiIntegrations.deleteIntegrations).not.toHaveBeenCalled();
  });
});
