import React from 'react';
import { render, screen, fireEvent } from '@testing-library/react';
import AddCredentialsModal from '../AddCredentialsModal';
import apiIntegrations from '@api1/integrations';

jest.mock('@api1/integrations', () => ({
  __esModule: true,
  default: {
    listIntegrationSchema: jest.fn(),
    testIntegrationConnectionByConfig: jest.fn(),
    addIntegrations: jest.fn(),
  },
}));

// Minimal LLM schema with the anthropic-relevant fields, including the
// conditional that used to hide the API key: llm_auth_type is hidden for
// anthropic (show_when custom/azure) but defaults to api_key, and the key's
// required_when depends on it.
const schema = {
  required: ['llm_provider'],
  properties: {
    integration_config_name: { type: 'string', description: 'Unique name.', priority: 21 },
    llm_provider: { type: 'string', enum: ['anthropic', 'azure', 'custom'], priority: 20 },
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
    llm_provider_api_endpoint: {
      type: 'string',
      priority: 17,
      show_when: { llm_provider: ['azure', 'custom', 'sagemaker'] },
      required_when: { llm_provider: ['azure', 'custom', 'sagemaker'] },
    },
    // Optional for every provider — the field a user may legitimately clear.
    llm_provider_api_version: { type: 'string', priority: 16 },
  },
};

const noop = () => {};

const renderAnthropic = () => render(<AddCredentialsModal open providerType='anthropic' providerLabel='Anthropic' onClose={noop} onSaved={noop} />);

// An existing anthropic credential as the list API returns it: the secret's
// value is redacted to '' and only has_value says it is stored.
const savedCredential = {
  id: 'c1',
  name: 'anthropic-prod',
  source: 'user',
  integrations_cloud_accounts: [{ cloud_account_id: 'acc-1' }],
  integration_config_values: [
    { name: 'llm_provider', value: 'anthropic', has_value: true },
    { name: 'llm_provider_api_key', value: '', has_value: true },
    { name: 'llm_provider_api_version', value: '2024-old' },
    { name: 'llm_model_name', value: 'claude-sonnet-4-6' },
    { name: 'llm_tier_model_summary', value: 'claude-haiku-4-5' },
  ],
};

const renderEdit = (extra = {}) =>
  render(
    <AddCredentialsModal
      open
      providerType='anthropic'
      providerLabel='Anthropic'
      credential={savedCredential}
      onClose={noop}
      onSaved={noop}
      {...extra}
    />
  );

const fillAnthropicForm = async () => {
  await screen.findByText(/llm provider api key/i);
  fireEvent.change(screen.getAllByRole('textbox')[0], { target: { value: 'anthropic-prod' } });
  fireEvent.change(document.querySelector('input[type="password"]'), { target: { value: 'sk-test' } });
};

describe('AddCredentialsModal', () => {
  beforeEach(() => {
    jest.clearAllMocks();
    apiIntegrations.listIntegrationSchema.mockResolvedValue({ data: { data: { integrations_get_schema: { data: schema } } } });
  });

  it('shows the API key for anthropic (hidden-but-defaulted llm_auth_type) and no model field', async () => {
    renderAnthropic();
    expect(await screen.findByText(/llm provider api key/i)).toBeInTheDocument();
    expect(screen.queryByText(/llm model name/i)).not.toBeInTheDocument();
    expect(screen.queryByText(/llm auth type/i)).not.toBeInTheDocument();
  });

  it('Test connection sends the credential fields only — no model — and shows a failure as a message', async () => {
    apiIntegrations.testIntegrationConnectionByConfig.mockResolvedValue({ success: false, error: 'invalid api key' });
    renderAnthropic();
    await fillAnthropicForm();
    fireEvent.click(screen.getByRole('button', { name: /test connection/i }));

    expect(await screen.findByText('invalid api key')).toBeInTheDocument();
    const [integrationName, accountIds, values, source, integrationId] = apiIntegrations.testIntegrationConnectionByConfig.mock.calls[0];
    expect(integrationName).toBe('llm');
    expect(accountIds).toEqual([]);
    expect(source).toBe('user');
    expect(integrationId).toBeUndefined();
    expect(values).toEqual(
      expect.arrayContaining([
        expect.objectContaining({ name: 'llm_provider', value: 'anthropic' }),
        expect.objectContaining({ name: 'llm_provider_api_key', value: 'sk-test' }),
      ])
    );
    expect(values.map((r) => r.name)).not.toContain('llm_model_name');
    expect(apiIntegrations.addIntegrations).not.toHaveBeenCalled();
  });

  it('keeps Save inert when the schema failed to load', async () => {
    apiIntegrations.listIntegrationSchema.mockRejectedValue(new Error('boom'));
    renderAnthropic();
    const save = await screen.findByRole('button', { name: /add credentials/i });
    expect(save).toBeDisabled();
    fireEvent.click(save);
    expect(apiIntegrations.addIntegrations).not.toHaveBeenCalled();
    expect(screen.queryByRole('button', { name: /test connection/i })).not.toBeInTheDocument();
  });

  it('blocks Test and Save until the required fields are filled', async () => {
    renderAnthropic();
    await screen.findByText(/llm provider api key/i);
    fireEvent.click(screen.getByRole('button', { name: /test connection/i }));
    fireEvent.click(screen.getByRole('button', { name: /add credentials/i }));
    expect(screen.getAllByText('Required').length).toBeGreaterThan(0);
    expect(apiIntegrations.testIntegrationConnectionByConfig).not.toHaveBeenCalled();
    expect(apiIntegrations.addIntegrations).not.toHaveBeenCalled();
  });

  describe('edit mode', () => {
    it('prefills the name, leaves the saved key blank and keeps it when saving', async () => {
      apiIntegrations.addIntegrations.mockResolvedValue({ data: { data: { integrations_create_config: { id: 'c1' } } } });
      renderEdit();
      await screen.findByText(/llm provider api key/i);
      expect(screen.getAllByRole('textbox')[0].value).toBe('anthropic-prod');
      expect(document.querySelector('input[type="password"]').value).toBe('');
      expect(screen.getByText(/configured — leave blank to keep existing/i)).toBeInTheDocument();
      expect(document.querySelector('input[type="password"]').placeholder).toBe('••••••••');
      expect(screen.queryByText(/llm model name/i)).not.toBeInTheDocument();
      expect(screen.getByRole('button', { name: /^save$/i })).toBeInTheDocument();

      fireEvent.click(screen.getByRole('button', { name: /^save$/i }));
      await screen.findByText(/llm provider api key/i);
      const payload = apiIntegrations.addIntegrations.mock.calls[0][0];
      expect(payload).toEqual(
        expect.objectContaining({
          integration_id: 'c1',
          integration_config_name: 'anthropic-prod',
          account_ids: ['acc-1'],
          skip_validation: false,
          source: 'user',
        })
      );
      const names = payload.integration_config_values.map((r) => r.name);
      expect(names).toContain('llm_provider');
      // Blank secret → omitted → the backend keeps the stored key. Models and
      // tier keys are never part of this form, so they stay untouched too.
      expect(names).not.toContain('llm_provider_api_key');
      expect(names).not.toContain('llm_model_name');
      expect(names).not.toContain('llm_tier_model_summary');
    });

    it('replaces the key when a new one is typed and tests with the credential id', async () => {
      apiIntegrations.testIntegrationConnectionByConfig.mockResolvedValue({ success: true, message: 'ok' });
      renderEdit();
      await screen.findByText(/llm provider api key/i);
      fireEvent.change(document.querySelector('input[type="password"]'), { target: { value: 'sk-new' } });
      fireEvent.click(screen.getByRole('button', { name: /test connection/i }));

      expect(await screen.findByText('ok')).toBeInTheDocument();
      const [, accountIds, values, source, integrationId] = apiIntegrations.testIntegrationConnectionByConfig.mock.calls[0];
      expect(accountIds).toEqual(['acc-1']);
      expect(source).toBe('user');
      expect(integrationId).toBe('c1');
      expect(values).toEqual(expect.arrayContaining([expect.objectContaining({ name: 'llm_provider_api_key', value: 'sk-new' })]));
    });

    // Regression (fresh-context review): a cleared non-secret field used to be
    // dropped from the payload, so the stored value silently survived "Save".
    it('sends an emptied non-secret field as "" so the stored value is cleared, and keeps a blank secret omitted', async () => {
      apiIntegrations.addIntegrations.mockResolvedValue({ data: { data: { integrations_create_config: { id: 'c1' } } } });
      renderEdit();
      const version = await screen.findByLabelText(/llm provider api version/i);
      expect(version.value).toBe('2024-old');
      fireEvent.change(version, { target: { value: '' } });
      fireEvent.click(screen.getByRole('button', { name: /^save$/i }));

      await screen.findByLabelText(/llm provider api version/i);
      const rows = apiIntegrations.addIntegrations.mock.calls[0][0].integration_config_values;
      expect(rows).toEqual(expect.arrayContaining([{ name: 'llm_provider_api_version', value: '', is_encrypted: false }]));
      expect(rows.map((r) => r.name)).not.toContain('llm_provider_api_key');
    });

    it('still requires the key when the stored row says it has no value', async () => {
      const unset = {
        ...savedCredential,
        integration_config_values: [
          { name: 'llm_provider', value: 'anthropic', has_value: true },
          { name: 'llm_provider_api_key', value: '', has_value: false },
        ],
      };
      render(<AddCredentialsModal open providerType='anthropic' providerLabel='Anthropic' credential={unset} onClose={noop} onSaved={noop} />);
      await screen.findByText(/llm provider api key/i);
      expect(screen.queryByText(/configured — leave blank/i)).not.toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: /^save$/i }));
      expect(screen.getByText('Required')).toBeInTheDocument();
      expect(apiIntegrations.addIntegrations).not.toHaveBeenCalled();
    });

    it('hands off to the classic modal from Advanced', async () => {
      const onOpenAdvanced = jest.fn();
      renderEdit({ onOpenAdvanced });
      await screen.findByText(/llm provider api key/i);
      fireEvent.click(screen.getByRole('button', { name: /advanced/i }));
      expect(onOpenAdvanced).toHaveBeenCalledWith(savedCredential);
    });

    it('edits a custom provider’s model name alongside its connection', async () => {
      apiIntegrations.addIntegrations.mockResolvedValue({ data: { data: { integrations_create_config: { id: 'c2' } } } });
      const custom = {
        id: 'c2',
        name: 'my-gateway',
        source: 'user',
        integration_config_values: [
          { name: 'llm_provider', value: 'custom' },
          { name: 'llm_provider_api_endpoint', value: 'https://openrouter.ai/api/v1', has_value: true },
          { name: 'llm_provider_api_key', value: '', has_value: true },
          { name: 'llm_model_name', value: 'liquid/lfm-2.5-2.6b:free' },
        ],
      };
      render(<AddCredentialsModal open providerType='custom' providerLabel='Custom' credential={custom} onClose={noop} onSaved={noop} />);
      const model = await screen.findByLabelText(/llm model name/i);
      expect(model.value).toBe('liquid/lfm-2.5-2.6b:free');
      expect(screen.getByLabelText(/llm provider api endpoint/i).value).toBe('https://openrouter.ai/api/v1');
      fireEvent.change(model, { target: { value: 'qwen/qwen3-235b-a22b' } });
      fireEvent.click(screen.getByRole('button', { name: /^save$/i }));

      await screen.findByLabelText(/llm model name/i);
      const payload = apiIntegrations.addIntegrations.mock.calls[0][0];
      expect(payload.integration_id).toBe('c2');
      expect(payload.integration_config_values).toEqual(
        expect.arrayContaining([
          expect.objectContaining({ name: 'llm_model_name', value: 'qwen/qwen3-235b-a22b' }),
          expect.objectContaining({ name: 'llm_provider_api_endpoint', value: 'https://openrouter.ai/api/v1' }),
        ])
      );
      expect(payload.integration_config_values.map((r) => r.name)).not.toContain('llm_provider_api_key');
    });
  });

  it('saves a model-less credential', async () => {
    apiIntegrations.addIntegrations.mockResolvedValue({ data: { data: { integrations_create_config: { id: 'new-1' } } } });
    renderAnthropic();
    await fillAnthropicForm();
    fireEvent.click(screen.getByRole('button', { name: /add credentials/i }));

    await screen.findByText(/llm provider api key/i);
    const payload = apiIntegrations.addIntegrations.mock.calls[0][0];
    expect(payload).toEqual(
      expect.objectContaining({ integration_name: 'llm', integration_config_name: 'anthropic-prod', skip_validation: false, account_ids: [] })
    );
    expect(payload.integration_config_values.map((r) => r.name)).toEqual(expect.arrayContaining(['llm_provider', 'llm_provider_api_key']));
    expect(payload.integration_config_values.map((r) => r.name)).not.toContain('llm_model_name');
  });
});
