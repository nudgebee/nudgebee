/**
 * Pure data-shaping for the LLM configuration v2 provider hierarchy
 * (LLM_CONFIG_V2). Kept free of React so the grouping — the bug-prone part —
 * can be unit-tested without rendering. ProvidersTable.jsx owns the rendering
 * and imports from here. Mirrors how PR2a split schemaForm.js out of its modal.
 *
 * Storage shape (flat): one `integrations` row per credential, with its
 * provider type, secrets and model carried as `integration_config_values`
 * ({ name, value }) rows. The hierarchy this screen shows —
 * Provider -> Credentials -> Models — is a *view* over that flat model, not a
 * new table (see docs/architecture-decisions.md, "map hierarchy onto flat
 * integrations model").
 */

// Display names for the llm_provider enum (api-server integrations/llm.go).
export const PROVIDER_LABELS = {
  anthropic: 'Anthropic',
  azure: 'Azure OpenAI',
  bedrock: 'Amazon Bedrock',
  googleai: 'Google AI',
  huggingface: 'Hugging Face',
  openai: 'OpenAI',
  custom: 'Custom (OpenAI-compatible)',
  sagemaker: 'Amazon SageMaker',
  vertexai: 'Vertex AI',
};

// The eight provider kinds Nudgebee natively supports (the non-custom values
// of the llm_provider enum). Seeded as rows even when the tenant has no
// credential for them yet, so every supported provider is discoverable from
// this screen. `custom` is deliberately absent — a custom provider is defined
// by its own connection, so each custom credential becomes its own row.
export const KNOWN_PROVIDER_TYPES = ['anthropic', 'azure', 'bedrock', 'googleai', 'huggingface', 'openai', 'sagemaker', 'vertexai'];

// Provider-level secret config keys. A configuration counts as "credential
// configured" when any of these rows exist on it — per-tier / per-agent /
// fallback secrets carry suffixes and belong to those slots, not here.
export const PROVIDER_SECRET_KEYS = ['llm_provider_api_key', 'llm_provider_access_key', 'llm_provider_secret_key', 'llm_oauth_client_secret'];

export const configValue = (item, name) =>
  (Array.isArray(item?.integration_config_values) ? item.integration_config_values : []).find((v) => v?.name === name)?.value;

export const hasProviderSecret = (item) =>
  (Array.isArray(item?.integration_config_values) ? item.integration_config_values : []).some((v) => PROVIDER_SECRET_KEYS.includes(v?.name));

export const isTenantDefault = (item) => configValue(item, 'default_llm_provider') === 'true';

// Split a comma-separated llm_model_fallbacks value exactly the way llm-server
// does (strings.Split on ",", trimmed, empties dropped — see
// llms/runtime/llm_config.go parseFallbackModels) so the UI's notion of a
// credential's models matches what the resolver actually loads.
export const parseFallbacks = (raw) =>
  typeof raw === 'string'
    ? raw
        .split(',')
        .map((m) => m.trim())
        .filter(Boolean)
    : [];

// A credential's models: its primary (llm_model_name) first, then each
// fallback. A credential may carry no model yet (model-optional, Phase 1) —
// then this is empty and the UI shows the "no model" state.
export const credentialModels = (item) => {
  const models = [];
  const primary = (configValue(item, 'llm_model_name') || '').trim();
  if (primary) {
    models.push({ name: primary, role: 'primary' });
  }
  for (const fallback of parseFallbacks(configValue(item, 'llm_model_fallbacks'))) {
    models.push({ name: fallback, role: 'fallback' });
  }
  return models;
};

/**
 * Fold the flat integration list into the provider hierarchy's top-level rows.
 *
 * - Known providers group their integrations as credentials and are always
 *   present, even with zero credentials (so an operator can see what's
 *   supported). They are keyed by provider type.
 * - Each custom integration is its own provider row, keyed by integration id
 *   — not by name, because a name is unique only per account (two accounts can
 *   hold a custom credential with the same name), so keying by name would
 *   merge genuinely separate providers.
 *
 * Known rows come first (alphabetical by label), then custom rows
 * (alphabetical by label).
 */
export const buildProviderRows = (integrations) => {
  const known = new Map(
    KNOWN_PROVIDER_TYPES.map((type) => [type, { key: type, type, kind: 'known', label: PROVIDER_LABELS[type] || type, credentials: [] }])
  );
  const customRows = [];

  for (const item of Array.isArray(integrations) ? integrations : []) {
    const type = configValue(item, 'llm_provider') || 'custom';
    if (known.has(type)) {
      known.get(type).credentials.push(item);
    } else {
      customRows.push({ key: `custom-${item.id}`, type: 'custom', kind: 'custom', label: item.name || 'Custom provider', credentials: [item] });
    }
  }

  const knownRows = [...known.values()].sort((a, b) => a.label.localeCompare(b.label));
  customRows.sort((a, b) => a.label.localeCompare(b.label));
  return [...knownRows, ...customRows];
};
