import React from 'react';
import { render, screen, fireEvent } from '@testing-library/react';
import AddModelModal from '../AddModelModal';
import apiIntegrations from '@api1/integrations';
import apiAskNudgebee from '@api1/ask-nudgebee';

jest.mock('@api1/integrations', () => ({
  __esModule: true,
  default: {
    testIntegrationConnectionByConfig: jest.fn(),
    addIntegrations: jest.fn(),
  },
}));

// No catalog, so the picker renders its plain text field (the catalog branch
// is covered in ModelPicker.test).
jest.mock('@api1/ask-nudgebee', () => ({
  __esModule: true,
  default: { listEvalTestedModels: jest.fn() },
}));

const credential = {
  id: 'c1',
  name: 'gemini-prod',
  source: 'user',
  integrations_cloud_accounts: [{ cloud_account_id: 'acc-1' }],
  integration_config_values: [
    { name: 'llm_provider', value: 'googleai' },
    { name: 'llm_provider_api_key', value: 'ENCRYPTED', is_encrypted: true },
    { name: 'llm_provider_region', value: '' },
  ],
};

const noop = () => {};

// Wait for the picker's text field specifically: while the catalog loads the
// picker renders the Select (a button with the same label), and typing into
// that goes nowhere.
const modelField = () => screen.findByRole('textbox', { name: /model name/i });

const typeModel = async (name) => {
  fireEvent.change(await modelField(), { target: { value: name } });
};

describe('AddModelModal', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    apiAskNudgebee.listEvalTestedModels.mockResolvedValue({ data: { models: [] } });
  });

  it('Test connection probes just this model with the credential id and no secrets', async () => {
    apiIntegrations.testIntegrationConnectionByConfig.mockResolvedValue({ success: false, error: 'model not found' });
    render(<AddModelModal open credential={credential} onClose={noop} onSaved={noop} />);
    await typeModel('gemini-3.8-flash');
    fireEvent.click(screen.getByRole('button', { name: /test connection/i }));

    expect(await screen.findByText('model not found')).toBeInTheDocument();
    const [integrationName, accountIds, values, source, integrationId] = apiIntegrations.testIntegrationConnectionByConfig.mock.calls[0];
    expect(integrationName).toBe('llm');
    expect(accountIds).toEqual(['acc-1']);
    expect(source).toBe('user');
    expect(integrationId).toBe('c1');
    expect(values).toEqual([
      { name: 'llm_provider', value: 'googleai' },
      { name: 'llm_model_name', value: 'gemini-3.8-flash' },
    ]);
    expect(apiIntegrations.addIntegrations).not.toHaveBeenCalled();
  });

  it('blocks Test and Save until a model is entered', async () => {
    render(<AddModelModal open credential={credential} onClose={noop} onSaved={noop} />);
    await modelField();
    fireEvent.click(screen.getByRole('button', { name: /test connection/i }));
    fireEvent.click(screen.getByRole('button', { name: /add model/i }));
    expect(screen.getByText('Required')).toBeInTheDocument();
    expect(apiIntegrations.testIntegrationConnectionByConfig).not.toHaveBeenCalled();
    expect(apiIntegrations.addIntegrations).not.toHaveBeenCalled();
  });

  it('saves the first model as the primary through the model-only update', async () => {
    apiIntegrations.addIntegrations.mockResolvedValue({ data: { data: { integrations_create_config: { id: 'c1' } } } });
    render(<AddModelModal open credential={credential} onClose={noop} onSaved={noop} />);
    await typeModel('gemini-3.8-flash');
    fireEvent.click(screen.getByRole('button', { name: /add model/i }));

    await modelField();
    const payload = apiIntegrations.addIntegrations.mock.calls[0][0];
    expect(payload).toEqual(
      expect.objectContaining({
        integration_id: 'c1',
        skip_validation: true,
        account_ids: ['acc-1'],
        integration_config_values: [
          { name: 'llm_provider', value: 'googleai' },
          { name: 'llm_model_name', value: 'gemini-3.8-flash' },
        ],
      })
    );
  });
});
