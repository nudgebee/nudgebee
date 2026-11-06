import {
  buildProviderRows,
  credentialModels,
  parseFallbacks,
  modelsAfterRemoval,
  modelUpdatePayload,
  hasProviderSecret,
  isTenantDefault,
  KNOWN_PROVIDER_TYPES,
  modelProbeValues,
  credentialAccountIds,
  hasStoredValue,
  accountDefaultState,
  accountsUpdatePayload,
} from '../providerRows';

// Build an integration row shaped the way parseIntegrationItem leaves it:
// integration_config_values already parsed into a { name, value } array.
const integ = (id, name, cfg) => ({
  id,
  name,
  integration_config_values: Object.entries(cfg).map(([k, v]) => ({ name: k, value: v })),
});

describe('parseFallbacks', () => {
  it('splits a comma-separated value, trims, and drops empties', () => {
    expect(parseFallbacks('a, b ,,c')).toEqual(['a', 'b', 'c']);
  });
  it('returns [] for empty or non-string input', () => {
    expect(parseFallbacks('')).toEqual([]);
    expect(parseFallbacks(undefined)).toEqual([]);
  });
});

describe('credentialModels', () => {
  it('lists the primary first, then each fallback', () => {
    const item = integ('c1', 'anthropic-prod', { llm_model_name: 'claude-sonnet', llm_model_fallbacks: 'claude-haiku, claude-opus' });
    expect(credentialModels(item)).toEqual([
      { name: 'claude-sonnet', role: 'primary' },
      { name: 'claude-haiku', role: 'fallback' },
      { name: 'claude-opus', role: 'fallback' },
    ]);
  });
  it('is empty for a model-less credential (Phase 1 model-optional)', () => {
    expect(credentialModels(integ('c2', 'no-model', { llm_provider: 'openai' }))).toEqual([]);
  });
});

describe('hasProviderSecret / isTenantDefault', () => {
  it('treats a provider-level secret key as configured', () => {
    expect(hasProviderSecret(integ('c1', 'x', { llm_provider_api_key: 'sk-xxx' }))).toBe(true);
    expect(hasProviderSecret(integ('c2', 'y', { llm_model_name: 'gpt' }))).toBe(false);
  });
  it('reads the tenant-default flag', () => {
    expect(isTenantDefault(integ('c1', 'x', { default_llm_provider: 'true' }))).toBe(true);
    expect(isTenantDefault(integ('c2', 'y', {}))).toBe(false);
  });
});

describe('buildProviderRows', () => {
  it('seeds all eight known providers even with no integrations', () => {
    const rows = buildProviderRows([]);
    expect(rows).toHaveLength(KNOWN_PROVIDER_TYPES.length);
    expect(rows.every((r) => r.kind === 'known' && r.credentials.length === 0)).toBe(true);
    expect(new Set(rows.map((r) => r.type))).toEqual(new Set(KNOWN_PROVIDER_TYPES));
  });

  it('groups multiple credentials under their known provider type', () => {
    const rows = buildProviderRows([
      integ('a1', 'bedrock-us', { llm_provider: 'bedrock', llm_provider_access_key: 'AKIA' }),
      integ('a2', 'bedrock-eu', { llm_provider: 'bedrock', llm_provider_access_key: 'AKIB' }),
    ]);
    const bedrock = rows.find((r) => r.type === 'bedrock');
    expect(bedrock.credentials.map((c) => c.id)).toEqual(['a1', 'a2']);
  });

  it('gives each custom integration its own row, keyed by id, after the known rows', () => {
    const rows = buildProviderRows([
      integ('x1', 'openrouter', { llm_provider: 'custom', llm_provider_api_key: 'k1' }),
      integ('x2', 'together', { llm_provider: 'custom', llm_provider_api_key: 'k2' }),
    ]);
    const customRows = rows.filter((r) => r.kind === 'custom');
    expect(customRows).toHaveLength(2);
    expect(customRows.map((r) => r.key)).toEqual(['custom-x1', 'custom-x2']);
    // Custom rows come after all eight known rows.
    expect(rows.slice(0, KNOWN_PROVIDER_TYPES.length).every((r) => r.kind === 'known')).toBe(true);
  });

  it('keeps two same-named custom credentials as separate providers (name is not unique across accounts)', () => {
    const rows = buildProviderRows([integ('x1', 'my-llm', { llm_provider: 'custom' }), integ('x2', 'my-llm', { llm_provider: 'custom' })]);
    expect(rows.filter((r) => r.kind === 'custom')).toHaveLength(2);
  });
});

describe('modelsAfterRemoval', () => {
  const withModels = integ('c1', 'cred', { llm_model_name: 'sonnet', llm_model_fallbacks: 'haiku, opus' });

  it('dropping a fallback leaves the primary and the other fallbacks', () => {
    expect(modelsAfterRemoval(withModels, { name: 'haiku', role: 'fallback' })).toEqual({ primary: 'sonnet', fallbacks: ['opus'] });
  });

  it('dropping the primary promotes the first fallback', () => {
    expect(modelsAfterRemoval(withModels, { name: 'sonnet', role: 'primary' })).toEqual({ primary: 'haiku', fallbacks: ['opus'] });
  });

  it('dropping the only model leaves the credential model-less', () => {
    const onlyPrimary = integ('c2', 'cred', { llm_model_name: 'sonnet' });
    expect(modelsAfterRemoval(onlyPrimary, { name: 'sonnet', role: 'primary' })).toEqual({ primary: '', fallbacks: [] });
  });
});

describe('modelUpdatePayload', () => {
  // Regression: the backend validates only the incoming rows, so a model-only
  // update must carry llm_provider and skip validation, and must keep the
  // credential's account links — while never resending its auth.
  it('sends the model rows plus llm_provider, skips validation, keeps account links', () => {
    const cred = {
      ...integ('c1', 'bedrock-us', { llm_provider: 'bedrock', llm_provider_access_key: 'AKIA', llm_provider_region: 'us-east-1' }),
      integrations_cloud_accounts: [{ cloud_account_id: 'acc-1', cloud_account_name: 'dev' }, { cloud_account_name: 'no-id' }],
    };
    const payload = modelUpdatePayload(cred, [{ name: 'llm_model_name', value: 'claude' }]);
    expect(payload).toEqual({
      integration_id: 'c1',
      integration_name: 'llm',
      integration_config_name: 'bedrock-us',
      account_ids: ['acc-1'],
      source: 'user',
      skip_validation: true,
      integration_config_values: [
        { name: 'llm_provider', value: 'bedrock' },
        { name: 'llm_model_name', value: 'claude' },
      ],
    });
  });

  it('never resends the credential auth or connection rows', () => {
    const cred = integ('c1', 'cred', { llm_provider: 'bedrock', llm_provider_access_key: 'AKIA', llm_provider_region: 'us-east-1' });
    const names = modelUpdatePayload(cred, [{ name: 'llm_model_fallbacks', value: '' }]).integration_config_values.map((r) => r.name);
    expect(names).toEqual(['llm_provider', 'llm_model_fallbacks']);
  });
});

describe('modelProbeValues', () => {
  it('sends the candidate model with the credential’s non-secret connection rows and never its secrets or stored models', () => {
    const cred = integ('c1', 'bedrock-us', {
      llm_provider: 'bedrock',
      llm_provider_access_key: 'AKIA',
      llm_provider_secret_key: 'secret',
      llm_provider_region: 'us-east-1',
      llm_model_name: 'old-primary',
      llm_model_fallbacks: 'old-fallback',
      llm_tier_model_summary: 'tier-model',
    });
    expect(modelProbeValues(cred, 'us.anthropic.claude-sonnet-4-6')).toEqual([
      { name: 'llm_provider', value: 'bedrock' },
      { name: 'llm_provider_region', value: 'us-east-1' },
      { name: 'llm_model_name', value: 'us.anthropic.claude-sonnet-4-6' },
    ]);
  });
});

describe('credentialAccountIds', () => {
  it('keeps only linked accounts that carry an id', () => {
    expect(credentialAccountIds({ integrations_cloud_accounts: [{ cloud_account_id: 'acc-1' }, { cloud_account_name: 'no-id' }, null] })).toEqual([
      'acc-1',
    ]);
    expect(credentialAccountIds({})).toEqual([]);
  });
});

describe('hasStoredValue', () => {
  // The list API redacts secrets to value='' and says has_value instead.
  it('trusts has_value when present, falls back to the value otherwise', () => {
    const item = {
      integration_config_values: [
        { name: 'llm_provider_api_key', value: '', has_value: true },
        { name: 'llm_provider_secret_key', value: '', has_value: false },
        { name: 'llm_provider_region', value: 'us-east-1' },
        { name: 'llm_provider_api_version', value: '' },
      ],
    };
    expect(hasStoredValue(item, 'llm_provider_api_key')).toBe(true);
    expect(hasStoredValue(item, 'llm_provider_secret_key')).toBe(false);
    expect(hasStoredValue(item, 'llm_provider_region')).toBe(true);
    expect(hasStoredValue(item, 'llm_provider_api_version')).toBe(false);
    expect(hasStoredValue(item, 'missing')).toBe(false);
    expect(hasStoredValue(null, 'llm_provider_api_key')).toBe(false);
  });
});

describe('accountDefaultState', () => {
  const withLinks = (links) => ({ integrations_cloud_accounts: links });
  it('is none / all / mixed from the per-link default flags', () => {
    expect(accountDefaultState(withLinks([]))).toBe('none');
    expect(accountDefaultState(withLinks([{ cloud_account_id: 'a' }, { cloud_account_id: 'b', default_llm_provider: false }]))).toBe('none');
    expect(
      accountDefaultState(
        withLinks([
          { cloud_account_id: 'a', default_llm_provider: true },
          { cloud_account_id: 'b', default_llm_provider: true },
        ])
      )
    ).toBe('all');
    expect(accountDefaultState(withLinks([{ cloud_account_id: 'a', default_llm_provider: true }, { cloud_account_id: 'b' }]))).toBe('mixed');
    // A link without an account id is not a link.
    expect(accountDefaultState(withLinks([{ cloud_account_name: 'ghost', default_llm_provider: true }]))).toBe('none');
    expect(accountDefaultState({})).toBe('none');
  });
});

describe('accountsUpdatePayload', () => {
  const cred = {
    ...integ('c1', 'bedrock-us', { llm_provider: 'bedrock', llm_provider_access_key: 'AKIA' }),
    integrations_cloud_accounts: [{ cloud_account_id: 'acc-1', default_llm_provider: true }],
  };

  it('is a partial update: the chosen accounts, both ticks top-level, only the llm_provider row', () => {
    expect(accountsUpdatePayload(cred, ['acc-1', 'acc-2'], true, false)).toEqual({
      integration_id: 'c1',
      integration_name: 'llm',
      integration_config_name: 'bedrock-us',
      account_ids: ['acc-1', 'acc-2'],
      source: 'user',
      skip_validation: true,
      integration_config_values: [{ name: 'llm_provider', value: 'bedrock' }],
      llm_tenant_default: true,
      llm_account_default: false,
    });
  });

  it('omits the account tick when it was not touched, so per-link defaults stay as they are', () => {
    const payload = accountsUpdatePayload(cred, ['acc-1', 'acc-2'], false, undefined);
    expect(payload).not.toHaveProperty('llm_account_default');
    expect(payload.llm_tenant_default).toBe(false);
  });
});

describe('accountDefaultState for a selection', () => {
  it('counts only stored default links among the given accounts', () => {
    const c = { integrations_cloud_accounts: [{ cloud_account_id: 'a', default_llm_provider: true }] };
    expect(accountDefaultState(c, ['a'])).toBe('all');
    expect(accountDefaultState(c, ['a', 'b'])).toBe('mixed');
    expect(accountDefaultState(c, ['b'])).toBe('none');
    expect(accountDefaultState(c, [])).toBe('none');
  });
});
