import React from 'react';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import CredentialAccountsModal from '../CredentialAccountsModal';
import apiIntegrations from '@api1/integrations';
import apiUser from '@api1/user';

jest.mock('@api1/integrations', () => ({
  __esModule: true,
  default: { checkLLMDefaults: jest.fn(), addIntegrations: jest.fn() },
}));
jest.mock('@api1/user', () => ({ __esModule: true, default: { listAccounts: jest.fn() } }));
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn(), warning: jest.fn() } }));
jest.mock('@shared/icons/CloudIcon', () => () => null);
// One checkbox per option stands in for the grouped multi-select.
jest.mock('@ui/Select', () => ({
  Select: ({ label, options, value, onChange }) => (
    <fieldset aria-label={label}>
      {options.map((o) => (
        <label key={o.value}>
          <input
            type='checkbox'
            aria-label={`account ${o.label}`}
            checked={(value || []).includes(o.value)}
            onChange={(e) => onChange(e.target.checked ? [...value, o.value] : value.filter((v) => v !== o.value))}
          />
          {o.label}
        </label>
      ))}
    </fieldset>
  ),
}));

const cleanReport = {
  env_configured: true,
  tenant_default: { id: 'other', name: 'other' },
  affected: [],
  replaced_account_defaults: [],
  blocked: [],
};

const credential = (links, cfg = { llm_provider: 'googleai', llm_model_name: 'gemini' }) => ({
  id: 'c1',
  name: 'gemini-main',
  source: 'user',
  integration_config_values: Object.entries(cfg).map(([name, value]) => ({ name, value })),
  integrations_cloud_accounts: links,
});

const accounts = [
  { id: 'acc-1', account_name: 'dev', cloud_provider: 'aws' },
  { id: 'acc-2', account_name: 'prod', cloud_provider: 'aws' },
  { id: 'acc-3', account_name: 'k8s', cloud_provider: 'kubernetes' },
];

const saveBtn = () => screen.getByRole('button', { name: 'Save' });
const promptSave = () => document.getElementById('llm-defaults-prompt-save-btn');
const accountBox = () => screen.queryByRole('checkbox', { name: /default for the selected accounts/i });
const tenantBox = () => screen.getByRole('checkbox', { name: /organisation default/i });

beforeEach(() => {
  jest.clearAllMocks();
  apiUser.listAccounts.mockResolvedValue(accounts);
  apiIntegrations.checkLLMDefaults.mockResolvedValue(cleanReport);
  apiIntegrations.addIntegrations.mockResolvedValue({ data: { data: { integrations_create_config: { id: 'c1' } } } });
});

const renderModal = (cred, onSaved = jest.fn()) => {
  render(<CredentialAccountsModal open credential={cred} onClose={() => {}} onSaved={onSaved} />);
  return onSaved;
};

describe('CredentialAccountsModal', () => {
  it('prefills the linked accounts and a mixed per-account default as indeterminate', async () => {
    renderModal(
      credential([
        { cloud_account_id: 'acc-1', default_llm_provider: true },
        { cloud_account_id: 'acc-2', default_llm_provider: false },
      ])
    );
    expect(await screen.findByRole('checkbox', { name: 'account dev' })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: 'account prod' })).toBeChecked();
    expect(screen.getByRole('checkbox', { name: 'account k8s' })).not.toBeChecked();
    expect(screen.getByText(/currently the default for some of the selected accounts/i)).toBeInTheDocument();
    expect(tenantBox()).not.toBeChecked();
  });

  it('saves the scope without touching the account tick: no llm_account_default in the check or the payload', async () => {
    const onSaved = renderModal(credential([{ cloud_account_id: 'acc-1', default_llm_provider: true }, { cloud_account_id: 'acc-2' }]));
    fireEvent.click(await screen.findByRole('checkbox', { name: 'account k8s' }));
    fireEvent.click(saveBtn());
    await waitFor(() => expect(apiIntegrations.addIntegrations).toHaveBeenCalledTimes(1));
    expect(apiIntegrations.checkLLMDefaults).toHaveBeenCalledWith({
      op: 'save',
      integration_id: 'c1',
      account_ids: ['acc-1', 'acc-2', 'acc-3'],
      llm_tenant_default: false,
    });
    const payload = apiIntegrations.addIntegrations.mock.calls[0][0];
    expect(payload).toMatchObject({
      integration_id: 'c1',
      account_ids: ['acc-1', 'acc-2', 'acc-3'],
      skip_validation: true,
      llm_tenant_default: false,
    });
    expect(payload).not.toHaveProperty('llm_account_default');
    expect(payload.integration_config_values).toEqual([{ name: 'llm_provider', value: 'googleai' }]);
    expect(onSaved).toHaveBeenCalled();
  });

  it('sends the account tick once the user sets it', async () => {
    renderModal(credential([{ cloud_account_id: 'acc-1' }]));
    await screen.findByRole('checkbox', { name: 'account dev' });
    fireEvent.click(accountBox());
    fireEvent.click(saveBtn());
    await waitFor(() => expect(apiIntegrations.addIntegrations).toHaveBeenCalledTimes(1));
    expect(apiIntegrations.checkLLMDefaults.mock.calls[0][0]).toMatchObject({ llm_account_default: true });
    expect(apiIntegrations.addIntegrations.mock.calls[0][0]).toMatchObject({ llm_account_default: true });
  });

  it('hides the account tick with no accounts selected and disables both ticks on a model-less credential', async () => {
    renderModal(credential([], { llm_provider: 'googleai' }));
    await screen.findByRole('checkbox', { name: 'account dev' });
    expect(accountBox()).not.toBeInTheDocument();
    expect(tenantBox()).toBeDisabled();
    expect(screen.getAllByText(/add a model first/i).length).toBeGreaterThan(0);
  });

  it('a blocked report shows the summary with Back only and never saves', async () => {
    apiIntegrations.checkLLMDefaults.mockResolvedValue({
      ...cleanReport,
      tenant_default: null,
      blocked: [{ account_id: 'acc-2', account_name: 'prod' }],
    });
    renderModal(credential([{ cloud_account_id: 'acc-2' }]));
    await screen.findByRole('checkbox', { name: 'account dev' });
    fireEvent.click(saveBtn());
    expect(await screen.findByTestId('llm-defaults-blocked')).toBeInTheDocument();
    expect(document.getElementById('llm-defaults-prompt-ok-btn')).toBeInTheDocument();
    expect(promptSave()).toBeNull();
    expect(apiIntegrations.addIntegrations).not.toHaveBeenCalled();
  });

  it('replacing the tenant default asks first, then saves with the tick', async () => {
    apiIntegrations.checkLLMDefaults.mockResolvedValue({ ...cleanReport, replaces_tenant_default: { id: 'other', name: 'other' } });
    const onSaved = renderModal(credential([]));
    await screen.findByRole('checkbox', { name: 'account dev' });
    fireEvent.click(tenantBox());
    fireEvent.click(saveBtn());
    expect(await screen.findByTestId('llm-defaults-replaces-tenant')).toBeInTheDocument();
    expect(apiIntegrations.addIntegrations).not.toHaveBeenCalled();
    fireEvent.click(promptSave());
    await waitFor(() => expect(apiIntegrations.addIntegrations).toHaveBeenCalledTimes(1));
    expect(apiIntegrations.addIntegrations.mock.calls[0][0]).toMatchObject({ llm_tenant_default: true, account_ids: [] });
    expect(onSaved).toHaveBeenCalled();
  });
});

describe('CredentialAccountsModal — untouched "default for all" survives a popup', () => {
  it('keeps the account tick out of the save even after the "no tenant default" popup', async () => {
    apiIntegrations.checkLLMDefaults.mockResolvedValue({ ...cleanReport, tenant_default: null });
    renderModal(
      credential([
        { cloud_account_id: 'acc-1', default_llm_provider: true },
        { cloud_account_id: 'acc-2', default_llm_provider: true },
      ])
    );
    fireEvent.click(await screen.findByRole('checkbox', { name: 'account k8s' }));
    fireEvent.click(saveBtn());
    await waitFor(() => expect(promptSave()).toBeInTheDocument());
    // Adding an account makes it mixed, so the popup offers the box; left unticked, nothing is sent.
    expect(document.getElementById('llm-defaults-prompt-account-default')).not.toBeChecked();
    fireEvent.click(promptSave());
    await waitFor(() => expect(apiIntegrations.addIntegrations).toHaveBeenCalledTimes(1));
    expect(apiIntegrations.checkLLMDefaults).toHaveBeenCalledTimes(2);
    for (const call of apiIntegrations.checkLLMDefaults.mock.calls) {
      expect(call[0]).not.toHaveProperty('llm_account_default');
    }
    expect(apiIntegrations.addIntegrations.mock.calls[0][0]).not.toHaveProperty('llm_account_default');
  });
});

describe('CredentialAccountsModal — the untouched account tick reflects the current selection', () => {
  it('turns "all" into mixed when an account is added, and saves without the tick', async () => {
    renderModal(credential([{ cloud_account_id: 'acc-1', default_llm_provider: true }]));
    await screen.findByRole('checkbox', { name: 'account dev' });
    expect(accountBox()).toBeChecked();
    fireEvent.click(screen.getByRole('checkbox', { name: 'account prod' }));
    expect(accountBox()).not.toBeChecked();
    expect(screen.getByText(/currently the default for some of the selected accounts/i)).toBeInTheDocument();
    fireEvent.click(saveBtn());
    await waitFor(() => expect(apiIntegrations.addIntegrations).toHaveBeenCalledTimes(1));
    expect(apiIntegrations.addIntegrations.mock.calls[0][0]).not.toHaveProperty('llm_account_default');
  });
});
