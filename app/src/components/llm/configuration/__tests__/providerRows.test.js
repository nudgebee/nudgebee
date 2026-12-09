import { buildProviderRows, credentialModels, parseFallbacks, hasProviderSecret, isTenantDefault, KNOWN_PROVIDER_TYPES } from '../providerRows';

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
