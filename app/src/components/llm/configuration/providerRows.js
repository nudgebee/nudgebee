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

const configRow = (item, name) =>
  (Array.isArray(item?.integration_config_values) ? item.integration_config_values : []).find((v) => v?.name === name);

export const configValue = (item, name) => configRow(item, name)?.value;

// Does the stored config hold a non-empty value for `name`? The list API
// redacts secret values to '' and sends a per-row `has_value` flag instead
// (api-server/services/query/metadata.go), so a secret can never be judged by
// its value. Older responses without the flag fall back to the value itself.
export const hasStoredValue = (item, name) => {
  const row = configRow(item, name);
  if (!row) {
    return false;
  }
  if (typeof row.has_value === 'boolean') {
    return row.has_value;
  }
  return row.value !== undefined && row.value !== null && String(row.value).trim() !== '';
};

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

// What a credential's models become after removing one of them. Dropping a
// fallback leaves the primary alone; dropping the primary promotes the first
// fallback (if any), otherwise the credential goes model-less. Pure, so the
// rule is unit-tested; ProvidersTable turns the result into the update payload.
export const modelsAfterRemoval = (credential, model) => {
  const primary = (configValue(credential, 'llm_model_name') || '').trim();
  const fallbacks = parseFallbacks(configValue(credential, 'llm_model_fallbacks'));
  if (model.role === 'primary') {
    return { primary: fallbacks[0] || '', fallbacks: fallbacks.slice(1) };
  }
  return { primary, fallbacks: fallbacks.filter((f) => f !== model.name) };
};

// The update payload for changing ONLY a credential's models (add / remove).
// The backend validates the incoming rows on their own — stored values are not
// merged in (only stored secrets are), so a model-only payload would fail
// "llm_provider is required" and, for bedrock/azure/sagemaker, their non-secret
// required fields. So: send the model rows plus llm_provider and skip the
// redundant re-validation of the untouched credential. Per-name upsert leaves
// the auth/connection rows alone, and the model-less-default guard
// (ensureLLMDefaultHasModel) still runs — it sits outside the skipValidation
// branches. The existing account links are sent back so the update can't drop
// them.
export const credentialAccountIds = (credential) =>
  (Array.isArray(credential?.integrations_cloud_accounts) ? credential.integrations_cloud_accounts : [])
    .map((a) => a?.cloud_account_id)
    .filter(Boolean);

// Whether the credential is the stored default for none, all, or only some of
// the given accounts (its own links by default; the flag lives per link, so an
// account not yet linked is never a default).
export const accountDefaultState = (credential, accountIds = credentialAccountIds(credential)) => {
  const marked = new Set(
    (Array.isArray(credential?.integrations_cloud_accounts) ? credential.integrations_cloud_accounts : [])
      .filter((a) => a?.cloud_account_id && a.default_llm_provider === true)
      .map((a) => a.cloud_account_id)
  );
  const count = accountIds.filter((id) => marked.has(id)).length;
  if (accountIds.length === 0 || count === 0) {
    return 'none';
  }
  return count === accountIds.length ? 'all' : 'mixed';
};

export const modelUpdatePayload = (credential, modelRows) => ({
  integration_id: credential.id,
  integration_name: 'llm',
  integration_config_name: credential.name,
  account_ids: credentialAccountIds(credential),
  source: 'user',
  skip_validation: true,
  integration_config_values: [{ name: 'llm_provider', value: configValue(credential, 'llm_provider') || '' }, ...modelRows],
});

// The update payload for changing ONLY a credential's account scope and
// defaults. Same partial-update shape as modelUpdatePayload; the ticks travel
// as top-level save fields. llm_account_default is sent only when given — an
// omitted tick leaves every link's flag as it is (api-server treats nil as
// "unchanged"), which is what keeps a mixed per-account state intact.
export const accountsUpdatePayload = (credential, accountIds, tenantDefault, accountDefault) => ({
  ...modelUpdatePayload(credential, []),
  account_ids: accountIds,
  llm_tenant_default: !!tenantDefault,
  ...(accountDefault !== undefined && { llm_account_default: !!accountDefault }),
});

// The credential-level, non-secret keys a model probe needs next to the model
// (mirrors llm-server's providerScopedKeys minus the secrets). Secrets are
// deliberately left out: the probe is sent with the credential's
// integration_id, and api-server fills them in from the stored (encrypted)
// rows — the browser never holds them.
const PROBE_CREDENTIAL_KEYS = [
  'llm_provider',
  'llm_provider_api_endpoint',
  'llm_provider_api_version',
  'llm_provider_api_type',
  'llm_provider_region',
  'llm_provider_api_style',
  'llm_provider_deployment_name',
  'llm_auth_type',
  'llm_oauth_token_url',
  'llm_oauth_client_id',
  'llm_oauth_scope',
  'llm_extra_headers',
];

// Config values for testing ONE candidate model against an existing
// credential: the credential's connection rows plus that model, and nothing
// else — no stored models, tiers or agents, so the probe runs exactly one
// (provider, model) pair.
export const modelProbeValues = (credential, model) => [
  ...PROBE_CREDENTIAL_KEYS.map((name) => ({ name, value: configValue(credential, name) || '' })).filter((r) => r.value !== ''),
  { name: 'llm_model_name', value: model },
];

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
