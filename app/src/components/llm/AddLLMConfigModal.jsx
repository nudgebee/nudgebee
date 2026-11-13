import React, { useState, useEffect, useRef } from 'react';
import Tooltip from '@ui/Tooltip';
import PropTypes from 'prop-types';
import { Box, Stack, Typography, CircularProgress } from '@mui/material';
import SafeIcon from '@shared/icons/SafeIcon';
import { DeleteIconRed } from '@assets';
import ExpandMoreIcon from '@mui/icons-material/ExpandMore';
import ExpandLessIcon from '@mui/icons-material/ExpandLess';
import { Modal } from '@ui/Modal';
import { Banner } from '@ui/Banner';
import { Input } from '@ui/Input';
import { Select } from '@ui/Select';
import { ToggleGroup } from '@ui/ToggleGroup';
import { Checkbox } from '@ui/Checkbox';
import { Button } from '@ui/Button';
import { Divider } from '@ui/Divider';
import { toast as snackbar } from '@ui/Toast';
import { ds } from '@utils/colors';
import apiUser from '@api1/user';
import apiIntegrations from '@api1/integrations';
import apiAskNudgebee from '@api1/ask-nudgebee';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import { computeTierDefaults } from '@utils/tierDefaults';
import { getIntegrationDescription } from '@lib/integrationDescriptions';
import { getBrandTitle } from '@hooks/useTenantBranding';
import LLMDefaultsSummary, { needsLLMDefaultsConfirm } from './LLMDefaultsSummary';
import DecisionModelSection, {
  decisionConfigValues,
  decisionProviderChange,
  decisionStateFromConfig,
  emptyDecisionState,
  validateDecisionState,
} from './DecisionModelSection';

const renderAccountGroupIcon = (provider) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />;

const PROVIDERS = ['anthropic', 'azure', 'bedrock', 'googleai', 'huggingface', 'openai', 'sagemaker', 'vertexai', 'custom'];

const TIER_KEYS = ['reasoning', 'retrieval', 'summary'];

const TIER_LABELS = {
  reasoning: 'Reasoning',
  retrieval: 'Retrieval',
  summary: 'Summary',
};

const TIER_HINTS = {
  reasoning: 'Heavy investigation + critique. Highest-quality model recommended.',
  retrieval: 'Query / search generation. Fast / cheap model recommended.',
  summary: 'Summarisation, memory, acknowledgments. Fast / cheap model recommended.',
};

// Example model names per provider, keyed by tier — drive the placeholder
// text on tier and agent override rows so the hint matches the currently-
// selected provider instead of defaulting to a Gemini example. Each tier
// gets a capability-appropriate example: `reasoning` is the heavy model
// (highest quality, used for investigation/critique), `retrieval` is the
// mid-tier (often a newer preview model that's fast enough for query/search
// generation), `summary` is the light/stable model (cheap and reliable for
// summarisation, memory, acknowledgments).
const PROVIDER_EXAMPLES = {
  anthropic: {
    reasoning: 'claude-opus-5-5',
    retrieval: 'claude-sonnet-5-5',
    summary: 'claude-haiku-5-5',
  },
  azure: {
    reasoning: 'gpt-5.5-pro',
    retrieval: 'gpt-5.5',
    summary: 'gpt-5.4-mini',
  },
  bedrock: {
    reasoning: 'us.anthropic.claude-opus-5-5',
    retrieval: 'us.anthropic.claude-sonnet-5-5',
    summary: 'us.anthropic.claude-haiku-5-5',
  },
  googleai: {
    reasoning: 'gemini-3.1-pro-preview',
    retrieval: 'gemini-3-flash-preview',
    summary: 'gemini-3.1-flash-lite',
  },
  huggingface: {
    reasoning: 'meta-llama/Llama-3.3-70B-Instruct',
    retrieval: 'meta-llama/Llama-3.1-8B-Instruct',
    summary: 'meta-llama/Llama-3.1-8B-Instruct',
  },
  openai: {
    reasoning: 'gpt-5.5-pro',
    retrieval: 'gpt-5.5',
    summary: 'gpt-5.4-mini',
  },
  sagemaker: {
    reasoning: 'endpoint-name-reasoning',
    retrieval: 'endpoint-name-retrieval',
    summary: 'endpoint-name-summary',
  },
  vertexai: {
    reasoning: 'gemini-3.1-pro-preview',
    retrieval: 'gemini-3-flash-preview',
    summary: 'gemini-3.1-flash-lite',
  },
};

// Models pre-filled into the primary + tier fields on provider change
// (#41118). Every entry must be a current chat model the provider's API
// accepts, because Test Connection probes each tier and Save waits on it.
// Hugging Face and SageMaker are left out: their model names are the
// tenant's own repo / endpoint names, so they stay placeholder-only.
const PROVIDER_DEFAULT_MODELS = Object.fromEntries(Object.entries(PROVIDER_EXAMPLES).filter(([p]) => !['huggingface', 'sagemaker'].includes(p)));

// Per-tier and per-agent override shape. provider === '' means "inherit from
// global"; any other value triggers conditional credential fields for that
// provider. Secret fields (apiKey / accessKey / secretKey) follow the same
// omit-to-keep contract as the global secrets — see SecretInput + buildConfigValues.
//
// providerOverrideOpen controls a per-card collapse for the Provider +
// credential inputs. When false, the card shows only Model + Fallbacks and a
// "+ Override provider" affordance; when true, the override pane is rendered.
// Opens on demand, and the render block also auto-treats it open if the row
// has a saved provider override on edit-mode load — so users never hit a
// "where did my setting go" moment.
const emptyConfig = () => ({
  model: '',
  fallbacks: '',
  provider: '',
  apiKey: '',
  apiEndpoint: '',
  apiStyle: 'v1',
  apiVersion: '',
  apiType: '',
  region: '',
  contextSize: '',
  accessKey: '',
  secretKey: '',
  providerOverrideOpen: false,
});

// Sentinel value used by the per-tier and per-agent Provider dropdowns to
// represent "Inherit from global". The shared DS Select treats value === '' as
// "no selection" and renders the placeholder, so an empty-string option label
// would never display. State still stores '' for inherit — the sentinel only
// lives at the Select-binding boundary.
const INHERIT_SENTINEL = '__inherit__';

// Providers that serve operator-deployed models, where the context window
// depends on the deployment rather than a fixed published value. Only these
// expose the "Context window (tokens)" field — managed providers
// (openai/anthropic/azure/googleai) have known windows from the model map.
// 'custom' is the most deployment-dependent of all: an arbitrary gateway
// (OpenRouter, vLLM, Ollama, LiteLLM) serving model slugs the map can't know,
// so without this it would silently fall back to the 32k default.
const CUSTOM_DEPLOY_PROVIDERS = ['huggingface', 'sagemaker', 'vertexai', 'bedrock', 'custom'];
const showsContextSize = (p) => CUSTOM_DEPLOY_PROVIDERS.includes(p);

// Reasoning can only be switched off on providers that reach the model through
// the OpenAI-compatible client, which is where llm-server serializes
// chat_template_kwargs. Deliberately narrower than CUSTOM_DEPLOY_PROVIDERS:
// bedrock and sagemaker use their own clients and would store a key nothing
// reads, and managed providers control reasoning through their own APIs.
const showsDisableThinking = (p) => p === 'custom';

// Providers that can authenticate through an OAuth2 client-credentials
// gateway — llm-server injects the bearer token only on the azure / openai /
// custom client paths, so the selector is hidden for every other provider.
const OAUTH_PROVIDERS = ['custom', 'azure'];
const AZURE_API_STYLE_OPTIONS = [
  { value: 'v1', label: 'v1 (recommended)' },
  { value: 'classic', label: 'Classic (api-version)' },
];
const AZURE_MODEL_HELP =
  'Azure: enter the deployment name. Name the deployment after its model (e.g. gpt-5-mini); with a custom name, temperature, pricing and token limits are not detected for that model.';
// Field notes shared by the main model and a new fallback, so the two forms read the same.
const NOTES = {
  authType: (p) =>
    p === 'azure'
      ? 'API key sends the resource key. OAuth2 client credentials signs in as a Microsoft Entra ID service principal (needs the Cognitive Services OpenAI User role) and refreshes the token automatically.'
      : "API key sends a static key with each request. OAuth2 client credentials fetches a bearer token from your gateway's token endpoint and refreshes it automatically — for corporate AI gateways that reject static keys.",
  apiKey: 'API key for authenticating with the LLM provider. Surrounding whitespace is trimmed when you tab out of the field.',
  oauthTokenUrl: (p) =>
    p === 'azure'
      ? 'Microsoft Entra ID token endpoint for your tenant: https://login.microsoftonline.com/<tenant-id>/oauth2/v2.0/token.'
      : 'Token endpoint the client-credentials grant is POSTed to (e.g. https://api.example.com/oauth2/token).',
  oauthTokenUrlPlaceholder: (p) => (p === 'azure' ? 'https://login.microsoftonline.com/<tenant-id>/oauth2/v2.0/token' : undefined),
  oauthClientId: 'Client ID for the client-credentials grant.',
  oauthClientSecret: 'Client secret for the client-credentials grant. Stored encrypted; never shown again.',
  oauthScope: (p) =>
    p === 'azure'
      ? 'Use https://cognitiveservices.azure.com/.default for Azure OpenAI.'
      : 'Scope(s) requested with the token, space-separated (e.g. https://api.example.com/.default). Optional.',
  oauthScopePlaceholder: (p) => (p === 'azure' ? 'https://cognitiveservices.azure.com/.default' : undefined),
  apiEndpoint: (p) =>
    p === 'custom'
      ? 'Base URL including the version segment — e.g. https://openrouter.ai/api/v1. "/chat/completions" is appended to it, so omitting /v1 will 404.'
      : p === 'azure'
      ? 'Your Azure OpenAI resource endpoint, e.g. https://<resource>.openai.azure.com.'
      : 'Custom API endpoint for the LLM provider.',
  region: 'Geographic region (e.g., us-east-1).',
  accessKey: 'AWS Access Key ID for Bedrock. Surrounding whitespace is trimmed when you tab out of the field.',
  secretKey: 'AWS Secret Access Key for Bedrock. Surrounding whitespace is trimmed when you tab out of the field.',
  apiTypeCustom:
    'URL shape of the gateway. Leave unset for plain /chat/completions; pick azure or azure_ad for gateways that use /openai/deployments/{deployment}/chat/completions.',
  apiType: 'Type of the API. Optional. Use "azure" or "azure_ad" for Azure-shaped gateways.',
  apiStyle: 'v1 calls {endpoint}/openai/v1 and needs no API version. Classic calls {endpoint}/openai/deployments/{model} with an api-version.',
  apiVersion: (p) =>
    p === 'azure'
      ? 'api-version sent with every classic request (e.g. 2024-10-21).'
      : 'api-version query parameter sent with every request (e.g. 2025-01-01-preview). Most Azure-shaped gateways require it.',
  deploymentName:
    'URL deployment segment when it differs from the model name (e.g. gpt-5.6-terra_2026-07-09). The request body still carries the model name. Optional.',
  extraHeaders:
    'Sent with every LLM request — some gateways require identification headers alongside auth. Authorization and api-key cannot be set here. Optional.',
  disableThinking:
    'For self-hosted reasoning models. Some models spend their whole response budget thinking and never answer, which shows up as a very slow or failed reply. Turning reasoning off makes responses faster and more predictable; it can reduce answer quality on complex questions. Ignored by servers that do not support the setting.',
  contextSize:
    'Total input + output window. Optional — defaults to the model’s built-in window if blank. For self-hosted deployments, set this to your deployment’s max-model-len.',
  advanced: (canPrice, p) =>
    canPrice && showsContextSize(p)
      ? 'Override the built-in pricing and set a custom model context window for this tenant.'
      : canPrice
      ? 'Override the built-in pricing rates for this tenant.'
      : showsContextSize(p)
      ? "Set a custom context window for your self-hosted deployment (defaults to the model's built-in window if blank)."
      : 'Other optional settings.',
};

const CustomProviderBanner = () => (
  <Banner
    tone='info'
    title='Custom uses the OpenAI Chat Completions API'
    message={
      <>
        Point this at any service that exposes OpenAI&apos;s <code>/chat/completions</code> — OpenRouter, vLLM, Ollama, Groq, Together, DeepSeek,
        LiteLLM and most gateways do. Give the base URL <strong>including the version segment</strong> (e.g. <code>https://openrouter.ai/api/v1</code>
        ); <code>/chat/completions</code> is appended to it.
      </>
    }
  />
);

const AUTH_TYPE_OPTIONS = [
  { value: 'api_key', label: 'API key' },
  { value: 'oauth_client_credentials', label: 'OAuth2 client credentials' },
];

// URL shapes the custom provider can speak. Cleared (empty) = plain
// OpenAI-style /chat/completions. azure / azure_ad switch to Azure's
// /openai/deployments/{deployment}/chat/completions grammar — azure sends
// the key as an api-key header, azure_ad as a Bearer token.
const API_TYPE_OPTIONS = [
  { value: 'azure', label: 'Azure (api-key header)' },
  { value: 'azure_ad', label: 'Azure AD (Bearer token)' },
];

// The integration's one configured fallback (#36339): none, a reference to an
// existing configured model slot, or a fallback-owned slot with its own credentials.
const FALLBACK_MODE_OPTIONS = [
  { value: 'none', label: 'No fallback' },
  { value: 'existing', label: 'Existing configured model' },
  { value: 'new', label: 'Configure new' },
];
const fallbackOptionValue = (source, model) => `${source}|${model}`;
// Scopes that can carry a configured fallback: the integration ('') and each category.
const FALLBACK_SCOPES = ['', 'reasoning', 'retrieval', 'summary'];
// Config key of a fallback field for a scope: llm_fallback_model / llm_fallback_model_reasoning.
const fallbackKeyFor = (base, scope) => (scope ? `${base}_${scope}` : base);
// A new fallback offers every option the main model does.
const emptyFallbackNew = () => ({
  ...emptyConfig(),
  authType: 'api_key',
  oauthTokenUrl: '',
  oauthClientId: '',
  oauthClientSecret: '',
  oauthScope: '',
  extraHeaders: '',
  deploymentName: '',
  disableThinking: false,
  price: emptyPrice(),
});
const emptyFallback = () => ({ mode: 'none', ref: { source: '', model: '' }, new: emptyFallbackNew() });
const emptyFallbacks = () => Object.fromEntries(FALLBACK_SCOPES.map((scope) => [scope, emptyFallback()]));
const loadFallback = (cfg, scope) => {
  const k = (base) => cfg[fallbackKeyFor(base, scope)] || '';
  if (k('llm_fallback_ref_source')) {
    return { ...emptyFallback(), mode: 'existing', ref: { source: k('llm_fallback_ref_source'), model: k('llm_fallback_ref_model') } };
  }
  if (k('llm_fallback_provider')) {
    return {
      ...emptyFallback(),
      mode: 'new',
      new: {
        ...emptyFallbackNew(),
        provider: k('llm_fallback_provider'),
        model: k('llm_fallback_model'),
        apiEndpoint: k('llm_fallback_api_endpoint'),
        apiStyle: k('llm_fallback_api_style') || 'v1',
        apiVersion: k('llm_fallback_api_version'),
        apiType: k('llm_fallback_api_type'),
        region: k('llm_fallback_region'),
        contextSize: k('llm_fallback_context_size'),
        authType: k('llm_fallback_auth_type') || 'api_key',
        oauthTokenUrl: k('llm_fallback_oauth_token_url'),
        oauthClientId: k('llm_fallback_oauth_client_id'),
        oauthScope: k('llm_fallback_oauth_scope'),
        extraHeaders: k('llm_fallback_extra_headers'),
        deploymentName: k('llm_fallback_deployment_name'),
        disableThinking: k('llm_fallback_disable_thinking') === 'true',
      },
    };
  }
  return emptyFallback();
};
// The slot a scope's fallback belongs to — never offered as its own fallback.
const ownSlotFor = (integrationId, scope) => {
  if (!integrationId) {
    return '';
  }
  return scope ? `db:${integrationId}:tier:${scope}` : `db:${integrationId}`;
};
// A saved reference no longer listed (deleted, disabled, re-linked) is surfaced, never swapped.
const fallbackRefIsAvailable = (state, options) => {
  if (!state.ref.source || !options) {
    return true;
  }
  const value = fallbackOptionValue(state.ref.source, state.ref.model);
  return options.some((m) => fallbackOptionValue(m.llm_config_source, m.model) === value);
};

// Tier, agent and fallback rows pick their own Azure API style; only classic
// takes an API version.
const rowNeedsApiVersion = (row) => row.provider === 'azure' && row.apiStyle === 'classic';

// Connection fields a new fallback's provider cannot work without, beyond the
// secrets validateOverrideCreds checks — mirrors providerRequiredFields in
// api-server integrations/llm.go.
const requiredConnFieldError = (row) => {
  if (['azure', 'custom', 'sagemaker'].includes(row.provider) && !(row.apiEndpoint || '').trim()) {
    return 'API Endpoint is required for the selected provider';
  }
  if (rowNeedsApiVersion(row) && !(row.apiVersion || '').trim()) {
    return 'API Version is required for the Azure classic API style';
  }
  if (['bedrock', 'sagemaker'].includes(row.provider) && !(row.region || '').trim()) {
    return 'Region is required for the selected provider';
  }
  return null;
};

// providerFieldShape returns which credential inputs apply for a given provider.
// Mirrors the global section's showsApiKey / showsApiEndpoint / ... booleans so
// the tier and agent cards can render the same provider-conditional inputs.
const providerFieldShape = (p) => ({
  showsApiKey: ['anthropic', 'azure', 'googleai', 'huggingface', 'openai', 'custom', 'vertexai'].includes(p),
  showsApiEndpoint: ['azure', 'openai', 'custom', 'sagemaker', 'anthropic', 'huggingface'].includes(p),
  showsApiStyle: p === 'azure',
  showsRegion: ['bedrock', 'sagemaker'].includes(p),
  showsBedrockKeys: p === 'bedrock',
  showsApiType: ['openai', 'custom', 'huggingface'].includes(p),
});

// providerFieldShape plus the main model's auth, deployment and Azure-gateway inputs.
const fallbackFieldShape = (n) => {
  const shape = providerFieldShape(n.provider);
  const azureShapedCustom = n.provider === 'custom' && ['azure', 'azure_ad'].includes((n.apiType || '').toLowerCase());
  const showsOAuthOption = OAUTH_PROVIDERS.includes(n.provider);
  return {
    ...shape,
    showsApiVersion: rowNeedsApiVersion(n) || azureShapedCustom,
    showsDeploymentName: azureShapedCustom,
    showsOAuthOption,
    oauthSelected: showsOAuthOption && n.authType === 'oauth_client_credentials',
  };
};

/**
 * Custom Add/Edit modal for the LLM Configuration. Writes flat config keys
 * into the LLM integration record (no JSON blob):
 *
 *   Global:       llm_provider, llm_model_name, llm_model_fallbacks
 *   Per tier:     llm_tier_provider_<tier>, llm_tier_model_<tier>,
 *                 llm_tier_model_fallbacks_<tier>
 *                 (provider is inherited from global; we still write it
 *                 because the resolver's tier layer requires both
 *                 provider+model to fire)
 *   Per agent:    llm_provider_<agent>, llm_model_name_<agent>,
 *                 llm_model_fallbacks_<agent>
 *
 * The api-server LLM schema needs entries for the tier and per-agent keys
 * for saves to validate — that's a follow-up. The modal renders correctly
 * regardless.
 */

// Password-typed input for secret values (API key, AWS access/secret).
// Deliberately has NO reveal toggle: the backend redacts secret values in
// integrations_list, so the UI never has the stored value to show.
// `isConfigured` reflects whether a secret is already set on the row being
// edited (derived from the per-row `has_value` flag the backend returns —
// see api-server/services/query/metadata.go); when set, the input renders
// a "✓ Configured — leave blank to keep existing" helper so the user
// understands an empty submit means "no change", not "clear". Typing any
// value overrides the existing secret on save.
const SecretInput = ({ label, value = '', onChange, onBlur, isConfigured, helperText, error, required }) => {
  const isEmpty = value.trim() === '';
  const showConfiguredHint = isConfigured && isEmpty;
  return (
    <Input
      label={label}
      size='sm'
      type='password'
      autoComplete='new-password'
      value={value}
      onChange={onChange}
      onBlur={onBlur}
      placeholder={showConfiguredHint ? '••••••••' : undefined}
      error={error}
      help={
        showConfiguredHint ? (
          <>
            <Box component='span' sx={{ color: 'var(--ds-green-600)', fontWeight: 'var(--ds-font-weight-semibold)' }}>
              ✓
            </Box>{' '}
            Configured — leave blank to keep existing
          </>
        ) : (
          helperText
        )
      }
      // When configured, the field is no longer required at the form-validation
      // level — the stored secret stays. The user can still type a replacement.
      required={required && !isConfigured}
    />
  );
};

SecretInput.propTypes = {
  label: PropTypes.string.isRequired,
  value: PropTypes.string.isRequired,
  onChange: PropTypes.func.isRequired,
  onBlur: PropTypes.func,
  isConfigured: PropTypes.bool,
  helperText: PropTypes.string,
  error: PropTypes.string,
  required: PropTypes.bool,
};

// Collapsed "Advanced options" header: the main model's and a new fallback's.
const AdvancedOptionsToggle = ({ open, onToggle, controls, summary }) => (
  <Box
    onClick={onToggle}
    onKeyDown={(e) => {
      if (e.key === ' ' || e.key === 'Enter') {
        e.preventDefault();
        onToggle();
      }
    }}
    tabIndex={0}
    role='button'
    aria-expanded={open}
    aria-controls={controls}
    sx={{
      display: 'flex',
      alignItems: 'center',
      cursor: 'pointer',
      py: 'var(--ds-space-2)',
      color: 'var(--ds-text-secondary)',
      fontWeight: 'var(--ds-font-weight-semibold)',
      fontSize: 'var(--ds-text-small)',
      userSelect: 'none',
      '&:focus-visible': {
        outline: '2px solid var(--ds-text-secondary)',
        outlineOffset: '2px',
      },
    }}
  >
    {open ? <ExpandLessIcon fontSize='small' /> : <ExpandMoreIcon fontSize='small' />}
    <Box component='span' sx={{ ml: 'var(--ds-space-1)' }}>
      Advanced options
    </Box>
    <Box
      component='span'
      sx={{
        ml: 'var(--ds-space-2)',
        color: 'var(--ds-text-tertiary)',
        fontWeight: 'var(--ds-font-weight-regular)',
        fontSize: 'var(--ds-text-caption)',
      }}
    >
      {summary}
    </Box>
  </Box>
);

AdvancedOptionsToggle.propTypes = {
  open: PropTypes.bool.isRequired,
  onToggle: PropTypes.func.isRequired,
  controls: PropTypes.string.isRequired,
  summary: PropTypes.string.isRequired,
};

// FallbackModelEditor edits one configured fallback (#36339): the integration's
// (scope '') or a category's. 'existing' references a configured slot; 'new' owns its fields.
const FallbackModelEditor = ({
  scope,
  state,
  options,
  optionsError,
  errors,
  secretsConfigured,
  pricingRows,
  onModeChange,
  onPickRef,
  onUpdateNew,
}) => {
  const idFor = (base) => (scope ? `${base}-${scope}` : base);
  const refValue = state.ref.source ? fallbackOptionValue(state.ref.source, state.ref.model) : '';
  const refAvailable = fallbackRefIsAvailable(state, options);
  const shape = fallbackFieldShape(state.new);
  const canPrice = Boolean(state.new.provider && state.new.model.trim());
  const [showAdvanced, setShowAdvanced] = useState(false);
  const p = state.new.provider;
  const trimOnBlur = (field) => () => {
    const v = state.new[field] || '';
    if (v.trim() !== v) onUpdateNew(field, v.trim());
  };
  return (
    <Stack spacing='var(--ds-space-2)'>
      <ToggleGroup
        id={idFor('llm-fallback-mode')}
        selection='single'
        size='sm'
        ariaLabel={scope ? `${TIER_LABELS[scope]} fallback model` : 'Fallback model'}
        value={state.mode}
        onChange={onModeChange}
        options={FALLBACK_MODE_OPTIONS}
      />
      {state.mode === 'existing' && (
        <Select
          id={idFor('llm-fallback-existing-model')}
          label='Configured model'
          size='sm'
          required
          value={refValue}
          onChange={onPickRef}
          placeholder={options === null ? 'Loading configured models…' : 'Select a configured model'}
          options={[
            ...(options || []).map((m) => ({
              value: fallbackOptionValue(m.llm_config_source, m.model),
              label: `${m.model} · ${m.provider} · ${m.config_name || m.llm_config_source}`,
            })),
            ...(refAvailable || !refValue
              ? []
              : [{ value: refValue, label: `${state.ref.model} · ${state.ref.source} (unavailable)`, disabled: true }]),
          ]}
          error={optionsError || (state.ref.source ? errors.ref : undefined) || undefined}
          help={(() => {
            const picked = (options || []).find((m) => fallbackOptionValue(m.llm_config_source, m.model) === refValue);
            return picked
              ? `Runs through “${picked.config_name || picked.llm_config_source}” (${
                  picked.llm_config_source
                }) with that configuration’s own provider and credentials — nothing is copied.`
              : 'Only models every selected account can use are listed. The fallback uses that configuration’s provider and credentials.';
          })()}
        />
      )}
      {state.mode === 'new' && (
        <>
          <Select
            id={idFor('llm-fallback-new-provider')}
            label='Provider'
            size='sm'
            required
            value={state.new.provider}
            onChange={(value) => onUpdateNew('provider', value)}
            options={PROVIDERS}
            help='The fallback keeps its own credentials; nothing is inherited from the primary.'
          />
          <Input
            label='Model'
            size='sm'
            required
            value={state.new.model}
            data-testid={idFor('llm-fallback-new-model')}
            placeholder={state.new.provider ? `e.g. ${(PROVIDER_EXAMPLES[state.new.provider] || {}).retrieval || 'model name'}` : undefined}
            onChange={(value) => onUpdateNew('model', value)}
            help={state.new.provider === 'azure' ? AZURE_MODEL_HELP : undefined}
            error={state.new.provider ? errors.model || undefined : undefined}
          />
          {state.new.provider && errors.creds && <Box sx={{ color: 'var(--ds-red-600)', fontSize: 'var(--ds-text-caption)' }}>✗ {errors.creds}</Box>}
          {p === 'custom' && <CustomProviderBanner />}
          {shape.showsOAuthOption && (
            <Select
              id={idFor('llm-fallback-new-auth-type')}
              label='Authentication'
              size='sm'
              value={state.new.authType}
              onChange={(value) => onUpdateNew('authType', value)}
              options={AUTH_TYPE_OPTIONS}
              help={NOTES.authType(p)}
            />
          )}
          {shape.showsApiKey && !shape.oauthSelected && (
            <SecretInput
              label='API Key'
              value={state.new.apiKey}
              onChange={(value) => onUpdateNew('apiKey', value)}
              onBlur={trimOnBlur('apiKey')}
              isConfigured={secretsConfigured[fallbackKeyFor('llm_fallback_api_key', scope)]}
              helperText={NOTES.apiKey}
              required
            />
          )}
          {shape.oauthSelected && (
            <>
              <Input
                label='OAuth2 Token URL'
                size='sm'
                required
                value={state.new.oauthTokenUrl}
                data-testid={idFor('llm-fallback-new-oauth-token-url')}
                onChange={(value) => onUpdateNew('oauthTokenUrl', value)}
                onBlur={trimOnBlur('oauthTokenUrl')}
                error={errors.oauthTokenUrl || undefined}
                placeholder={NOTES.oauthTokenUrlPlaceholder(p)}
                help={NOTES.oauthTokenUrl(p)}
              />
              <Input
                label='OAuth2 Client ID'
                size='sm'
                required
                value={state.new.oauthClientId}
                onChange={(value) => onUpdateNew('oauthClientId', value)}
                onBlur={trimOnBlur('oauthClientId')}
                help={NOTES.oauthClientId}
              />
              <SecretInput
                label='OAuth2 Client Secret'
                value={state.new.oauthClientSecret}
                onChange={(value) => onUpdateNew('oauthClientSecret', value)}
                onBlur={trimOnBlur('oauthClientSecret')}
                isConfigured={secretsConfigured[fallbackKeyFor('llm_fallback_oauth_client_secret', scope)]}
                helperText={NOTES.oauthClientSecret}
                required
              />
              <Input
                label='OAuth2 Scope'
                size='sm'
                value={state.new.oauthScope}
                onChange={(value) => onUpdateNew('oauthScope', value)}
                onBlur={trimOnBlur('oauthScope')}
                placeholder={NOTES.oauthScopePlaceholder(p)}
                help={NOTES.oauthScope(p)}
              />
            </>
          )}
          {shape.showsApiEndpoint && (
            <Input
              label='API Endpoint'
              size='sm'
              value={state.new.apiEndpoint}
              data-testid={idFor('llm-fallback-new-endpoint')}
              onChange={(value) => onUpdateNew('apiEndpoint', value)}
              onBlur={trimOnBlur('apiEndpoint')}
              required={['azure', 'custom', 'sagemaker'].includes(p)}
              help={NOTES.apiEndpoint(p)}
            />
          )}
          {shape.showsRegion && (
            <Input
              label='Region'
              size='sm'
              required
              value={state.new.region}
              onChange={(value) => onUpdateNew('region', value)}
              onBlur={trimOnBlur('region')}
              help={NOTES.region}
            />
          )}
          {shape.showsBedrockKeys && (
            <>
              <SecretInput
                label='AWS Access Key'
                value={state.new.accessKey}
                onChange={(value) => onUpdateNew('accessKey', value)}
                onBlur={trimOnBlur('accessKey')}
                isConfigured={secretsConfigured[fallbackKeyFor('llm_fallback_access_key', scope)]}
                helperText={NOTES.accessKey}
                required
              />
              <SecretInput
                label='AWS Secret Key'
                value={state.new.secretKey}
                onChange={(value) => onUpdateNew('secretKey', value)}
                onBlur={trimOnBlur('secretKey')}
                isConfigured={secretsConfigured[fallbackKeyFor('llm_fallback_secret_key', scope)]}
                helperText={NOTES.secretKey}
                required
              />
            </>
          )}
          {shape.showsApiType && state.new.provider === 'custom' && (
            <Select
              label='API Type'
              size='sm'
              value={state.new.apiType}
              onChange={(value) => onUpdateNew('apiType', value)}
              options={API_TYPE_OPTIONS}
              placeholder='Default (OpenAI-style)'
              help={NOTES.apiTypeCustom}
            />
          )}
          {shape.showsApiType && state.new.provider !== 'custom' && (
            <Input label='API Type' size='sm' value={state.new.apiType} onChange={(value) => onUpdateNew('apiType', value)} help={NOTES.apiType} />
          )}
          {shape.showsApiStyle && (
            <Select
              label='API Style'
              size='sm'
              value={state.new.apiStyle}
              onChange={(value) => onUpdateNew('apiStyle', value)}
              options={AZURE_API_STYLE_OPTIONS}
              help={NOTES.apiStyle}
            />
          )}
          {shape.showsApiVersion && (
            <Input
              label='API Version'
              size='sm'
              required={rowNeedsApiVersion(state.new)}
              value={state.new.apiVersion}
              onChange={(value) => onUpdateNew('apiVersion', value)}
              help={NOTES.apiVersion(p)}
            />
          )}
          {shape.showsDeploymentName && (
            <Input
              label='Deployment Name'
              size='sm'
              value={state.new.deploymentName}
              onChange={(value) => onUpdateNew('deploymentName', value)}
              help={NOTES.deploymentName}
            />
          )}
          {shape.showsOAuthOption && (
            <Input
              label='Extra request headers (JSON)'
              size='sm'
              type='textarea'
              rows={3}
              value={state.new.extraHeaders}
              onChange={(value) => onUpdateNew('extraHeaders', value)}
              onBlur={trimOnBlur('extraHeaders')}
              error={errors.extraHeaders || undefined}
              placeholder='{"projectId": "abc-123"}'
              help={NOTES.extraHeaders}
            />
          )}
          {(canPrice || showsContextSize(state.new.provider) || showsDisableThinking(state.new.provider)) && (
            <Box>
              <AdvancedOptionsToggle
                open={showAdvanced}
                onToggle={() => setShowAdvanced((v) => !v)}
                controls={idFor('llm-fallback-advanced-options')}
                summary={NOTES.advanced(canPrice, p)}
              />
              {showAdvanced && (
                <Stack id={idFor('llm-fallback-advanced-options')} spacing='var(--ds-space-2)' sx={{ mt: 'var(--ds-space-2)' }}>
                  {showsDisableThinking(state.new.provider) && (
                    <Checkbox
                      id={idFor('llm-fallback-new-disable-thinking')}
                      size='sm'
                      checked={state.new.disableThinking}
                      onChange={(value) => onUpdateNew('disableThinking', value)}
                      label='Turn off model reasoning'
                      description={NOTES.disableThinking}
                    />
                  )}
                  {canPrice && (
                    <PricingFields
                      idPrefix={idFor('llm-fallback-new')}
                      provider={state.new.provider}
                      price={state.new.price}
                      recordedImageSupport={recordedImageSupportFor(pricingRows, state.new.provider, state.new.model)}
                      onChange={(field, value) => onUpdateNew('price', { ...state.new.price, [field]: value })}
                    />
                  )}
                  {showsContextSize(state.new.provider) && (
                    <Input
                      label='Model context window (tokens)'
                      size='sm'
                      type='number'
                      inputMode='numeric'
                      value={state.new.contextSize}
                      onChange={(value) => onUpdateNew('contextSize', value)}
                      onBlur={trimOnBlur('contextSize')}
                      help={NOTES.contextSize}
                    />
                  )}
                </Stack>
              )}
            </Box>
          )}
        </>
      )}
    </Stack>
  );
};

FallbackModelEditor.propTypes = {
  scope: PropTypes.string.isRequired,
  state: PropTypes.object.isRequired,
  options: PropTypes.array,
  optionsError: PropTypes.string,
  errors: PropTypes.object.isRequired,
  secretsConfigured: PropTypes.object.isRequired,
  pricingRows: PropTypes.array.isRequired,
  onModeChange: PropTypes.func.isRequired,
  onPickRef: PropTypes.func.isRequired,
  onUpdateNew: PropTypes.func.isRequired,
};

const emptyPrice = () => ({
  input: '',
  output: '',
  cachedInput: '',
  cacheCreation: '',
  threshold: '',
  inputLong: '',
  outputLong: '',
  supportsImage: false, // unticked keeps the recorded verdict; it does not mean "text only"
});

// Image support already on file for this model (built-in or the tenant's own).
const recordedImageSupportFor = (pricingRows, provider, model) =>
  pricingRows.find((p) => p.provider_name === provider && p.model_name === (model || '').trim())?.supports_image_input;

// Image support + optional rates for one (provider, model): the main model's, or a new fallback's.
const PricingFields = ({ idPrefix, provider, price, recordedImageSupport, onChange }) => (
  <>
    <Checkbox
      id={`${idPrefix}-supports-image`}
      size='sm'
      checked={price.supportsImage || recordedImageSupport === true}
      disabled={recordedImageSupport === true}
      onChange={(v) => onChange('supportsImage', v)}
      label='Supports image input'
      description={
        recordedImageSupport === true
          ? 'Already recorded as supported for this model.'
          : 'Tick if this model accepts images such as screenshots and graphs. Without it, attached images are dropped before the model sees them. Leave unticked to keep the current setting.'
      }
    />
    <Input
      label='Input rate (USD per 1M tokens)'
      size='sm'
      type='number'
      value={price.input}
      onChange={(v) => onChange('input', v)}
      placeholder='e.g. 0.40'
      help={
        provider === 'custom'
          ? 'Optional. We ship no rate for custom endpoints, so without this the model reports $0 spend.'
          : 'Optional. Overrides the built-in rate for this tenant. Any long-context tier or cache rate you leave blank is preserved — edit it from Admin → AI & Tools → Budgets & Limits → Model Pricing.'
      }
    />
    <Input
      label='Output rate (USD per 1M tokens)'
      size='sm'
      type='number'
      value={price.output}
      onChange={(v) => onChange('output', v)}
      placeholder='e.g. 0.60'
    />
    <Input
      label='Cached input rate (USD per 1M tokens)'
      size='sm'
      type='number'
      value={price.cachedInput}
      onChange={(v) => onChange('cachedInput', v)}
      placeholder='e.g. 0.10'
      help='Optional. Most providers discount prompt tokens served from cache. Leave blank to bill them at the input rate.'
    />
    <Input
      label='Cache creation rate (USD per 1M tokens)'
      size='sm'
      type='number'
      value={price.cacheCreation}
      onChange={(v) => onChange('cacheCreation', v)}
      placeholder='e.g. 0.50'
      help='Optional. Charged when tokens are first written to cache — Anthropic bills 1.25x input; OpenAI-compatible providers do not charge it.'
    />
    <Input
      label='Input rate above threshold (USD per 1M)'
      size='sm'
      type='number'
      value={price.inputLong}
      onChange={(v) => onChange('inputLong', v)}
      placeholder='e.g. 0.80'
    />
    <Input
      label='Output rate above threshold (USD per 1M)'
      size='sm'
      type='number'
      value={price.outputLong}
      onChange={(v) => onChange('outputLong', v)}
      placeholder='e.g. 1.20'
    />
    <Input
      label='Long-context threshold (prompt tokens)'
      size='sm'
      type='number'
      value={price.threshold}
      onChange={(v) => onChange('threshold', v)}
      placeholder='e.g. 200000'
      help='Optional. Some providers charge more above a prompt size — Gemini Pro doubles above 200k. Leave blank for flat pricing; fill all three to set a tier.'
    />
  </>
);

PricingFields.propTypes = {
  idPrefix: PropTypes.string.isRequired,
  provider: PropTypes.string.isRequired,
  price: PropTypes.object.isRequired,
  recordedImageSupport: PropTypes.bool,
  onChange: PropTypes.func.isRequired,
};

const AddLLMConfigModal = ({ open, onClose, editData, onSaved, accountId }) => {
  const isEdit = !!editData?.id;

  // Account multi-select.
  const [accounts, setAccounts] = useState([]);
  const [accountsLoading, setAccountsLoading] = useState(false);
  const [selectedAccountIds, setSelectedAccountIds] = useState([]);
  // The two defaults (spec: llm/llm-server/docs/llm-default-provider-spec.md).
  // An account uses its own default, else the tenant default, else the platform
  // LLM. No accounts selected means the config is available to every account.
  const [tenantDefault, setTenantDefault] = useState(false);
  const [accountDefault, setAccountDefault] = useState(false);
  // On Save the backend reports what the change does to each account
  // (integrations_check_llm_defaults); defaultsPrompt holds the popup built from
  // it: 'blocked' (accounts would have no LLM), 'first' (the tenant has no
  // default yet) or 'confirm' (a default is replaced, accounts move, or the
  // config becomes organisation-wide).
  const [checkingDefaults, setCheckingDefaults] = useState(false);
  const [defaultsPrompt, setDefaultsPrompt] = useState(null);
  // Mirrors the `open` prop in a ref so handleSave's async coverage check can
  // tell, AFTER an await, whether the modal was closed in the meantime.
  // Reading the closed-over `open` prop directly would not work: the running
  // handleSave call captured `open`'s value at click time, and a later
  // re-render (with open=false) creates a NEW closure that this call never
  // sees — only a ref mutated by its own effect reflects the live value.
  const openRef = useRef(open);
  useEffect(() => {
    openRef.current = open;
    if (!open) {
      setDefaultsPrompt(null);
      setCheckingDefaults(false);
    }
  }, [open]);

  // Agent list — fetched dynamically from llm-server's registered agents so
  // the dropdown stays in sync without enumerating agents in Go or
  // hardcoding them in the frontend.
  const [knownAgents, setKnownAgents] = useState([]);
  const [agentsLoading, setAgentsLoading] = useState(false);

  // Global fields.
  const [configName, setConfigName] = useState('');
  const [provider, setProvider] = useState('');
  const [model, setModel] = useState('');
  const [fallbacks, setFallbacks] = useState('');
  // Legacy comma-separated fallback list: only shown when the loaded integration
  // already has one, so existing configs keep working and stay editable.
  const [legacyFallbacksPresent, setLegacyFallbacksPresent] = useState({});
  // Configured fallbacks by scope ('' = integration, or a category): 'existing'
  // references a configured slot by its llm_config_source id; 'new' owns its fields.
  const [fallbackCfg, setFallbackCfg] = useState(emptyFallbacks());
  // Configured models usable by EVERY selected account (a reference must resolve
  // for all of them at runtime). null = not loaded yet.
  const [fallbackOptions, setFallbackOptions] = useState(null);
  const [fallbackOptionsError, setFallbackOptionsError] = useState('');

  // Provider-specific credentials (shape mirrors integrations/llm.go schema —
  // see ShowWhen/RequiredWhen rules there for each field's provider mapping).
  const [apiKey, setApiKey] = useState('');
  const [apiEndpoint, setApiEndpoint] = useState('');
  const [apiVersion, setApiVersion] = useState('');
  const [region, setRegion] = useState('');
  const [contextSize, setContextSize] = useState('');
  const [accessKey, setAccessKey] = useState('');
  const [secretKey, setSecretKey] = useState('');
  const [apiType, setApiType] = useState('');
  const [deploymentName, setDeploymentName] = useState('');
  const [apiStyle, setApiStyle] = useState('v1');
  const [adapterId, setAdapterId] = useState('');
  const [requireAdapterId, setRequireAdapterId] = useState('');

  // OAuth2 client-credentials auth (corporate AI gateways that reject static
  // keys) + extra per-request headers. Only offered for OAUTH_PROVIDERS.
  const [authType, setAuthType] = useState('api_key');
  const [oauthTokenUrl, setOauthTokenUrl] = useState('');
  const [oauthClientId, setOauthClientId] = useState('');
  const [oauthClientSecret, setOauthClientSecret] = useState('');
  const [oauthScope, setOauthScope] = useState('');
  const [extraHeaders, setExtraHeaders] = useState('');

  // Track which secret fields are currently configured on the loaded
  // integration, keyed by field name. The backend redacts secret values in
  // integrations_list (returns value='' for matching field names) and
  // includes a per-row `has_value` boolean — that's what populates this map.
  // For backward compatibility with an older list response where `has_value`
  // is missing, we fall back to "value is a non-empty string".
  //
  // Used for two things only:
  //   1. Form validation: a configured secret satisfies its required-field
  //      check even when the input is blank (omit-to-keep).
  //   2. Field hint: SecretInput shows "✓ Configured — leave blank to keep"
  //      when the field is configured and the input is empty.
  //
  // The actual secret value never enters this map. The UI cannot decrypt or
  // reveal stored credentials at any time.
  const [secretsConfigured, setSecretsConfigured] = useState({});

  // Per-tier fields (just model + fallbacks; provider inherited from global).
  const [tiers, setTiers] = useState({
    reasoning: emptyConfig(),
    retrieval: emptyConfig(),
    summary: emptyConfig(),
  });

  // Per-agent overrides — array of { agent, model, fallbacks, provider, apiKey,
  // apiEndpoint, apiVersion, apiType, region, accessKey, secretKey, collapsed }
  // rows. provider === '' = inherit from global; collapsed controls the card
  // expand/collapse state.
  const [agentRows, setAgentRows] = useState([]);

  // Decision model (#40902): the integration's decision slot and per-decision settings.
  const [decisionCfg, setDecisionCfg] = useState(emptyDecisionState);

  // Free-text filter applied to agent override cards. Only shown when there
  // are more than 3 rows — at small counts the filter just adds noise.
  const [agentFilter, setAgentFilter] = useState('');

  // initialOverrideKeys captures every llm_tier_* and llm_*_<agent> override
  // key that was present in the integration when the modal was opened. On
  // save we diff this against what's still in the form (tiers, agentRows) and
  // emit an empty value for any key that's been cleared — the backend
  // interprets empty non-secret LLM keys as DELETE so the row goes away. Without
  // this, clearing a tier model and saving would silently keep the stored row.
  const [initialOverrideKeys, setInitialOverrideKeys] = useState(new Set());

  const [saving, setSaving] = useState(false);
  const [testing, setTesting] = useState(false);

  // testStatus gates Save on a successful Test Connection. State machine:
  //   'idle'    — initial state for new integrations; also reset when any
  //               connection-relevant field (provider/model/secrets/endpoint
  //               /region) changes
  //   'pending' — Test is running
  //   'passed'  — last Test succeeded for the current field values
  //   'failed'  — last Test failed for the current field values
  //
  // Save is allowed only when testStatus === 'passed'. On edit, the initial
  // state bootstraps to 'passed' if the loaded integration's healthStatus
  // is CONNECTED — the user shouldn't be forced to re-test just to rename
  // an already-working config. Any conn-field edit drops it back to 'idle'.
  const [testStatus, setTestStatus] = useState('idle');
  const [testMessage, setTestMessage] = useState('');

  // Pricing rows, loaded once when the modal opens; used to read the recorded
  // image-input support for the chosen model. Empty array is a safe fallback.
  const [pricingRows, setPricingRows] = useState([]);

  // Collapse for the "Advanced options" section (per-tenant pricing overrides
  // + model context window). Both blocks are optional overrides most users
  // leave blank — surfacing them by default clutters the primary form. Kept
  // together under one toggle rather than two adjacent collapsibles.
  const [showAdvanced, setShowAdvanced] = useState(false);
  const [disableThinking, setDisableThinking] = useState(false);

  // Load the cloud-account list once when the modal opens.
  useEffect(() => {
    if (!open) {
      return;
    }
    let cancelled = false;
    (async () => {
      try {
        setAccountsLoading(true);
        const res = await apiUser.listAccounts();
        if (cancelled) {
          return;
        }
        if (!Array.isArray(res)) {
          // listAccounts has historically returned [] on error rather than
          // throwing. Surface the empty-on-failure case so the operator
          // notices rather than seeing a silently empty dropdown.
          snackbar.error('Failed to load cloud accounts');
          return;
        }
        setAccounts(res.map((a) => ({ id: a.id, name: a.account_name, cloud_provider: a.cloud_provider })));
      } catch (err) {
        if (!cancelled) {
          // eslint-disable-next-line no-console
          console.error('AddLLMConfigModal: listAccounts failed', err);
          snackbar.error('Failed to load cloud accounts');
        }
      } finally {
        if (!cancelled) {
          setAccountsLoading(false);
        }
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [open]);

  // Load pricing rows once on modal open. A failed fetch is non-fatal.
  useEffect(() => {
    if (!open) {
      return;
    }
    let cancelled = false;
    (async () => {
      try {
        const res = await apiAskNudgebee.listModelPricing();
        if (cancelled) {
          return;
        }
        // Same resolve-with-errors contract as elsewhere in this file
        // (see the tier/cache carry-forward at handleSave). Missing pricing
        // is not fatal.
        if (res?.errors && res.errors.length > 0) {
          setPricingRows([]);
          return;
        }
        setPricingRows(Array.isArray(res?.data?.prices) ? res.data.prices : []);
      } catch {
        if (!cancelled) {
          setPricingRows([]);
        }
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [open]);

  // Fetch the dynamic agent list from llm-server (via ai_list_agents) when
  // the modal opens. The agent registry lives in llm-server, so this avoids
  // hardcoding any agent names on the frontend or in api-server.
  useEffect(() => {
    if (!open || !accountId) {
      return;
    }
    let cancelled = false;
    (async () => {
      try {
        setAgentsLoading(true);
        // Internal agents (event_triage) are listed too: no picker offers them, but
        // they can have their own model.
        const res = await apiAskNudgebee.listAgents({ accountId, includeInternal: true });
        // Fail-closed on GraphQL errors so the operator notices a partial
        // failure and doesn't end up with an empty agent-override dropdown.
        const gqlErrors = res?.data?.errors;
        if (Array.isArray(gqlErrors) && gqlErrors.length > 0) {
          if (!cancelled) {
            const msg = gqlErrors[0]?.message || 'Failed to load agent list';
            snackbar.error(msg);
          }
          return;
        }
        const raw = res?.data?.data?.ai_list_agents?.data || [];
        const items = raw
          // Match useAgentConfiguration.ts — only surface agents that are
          // currently enabled. Disabled agents won't be invoked even if
          // configured, so they shouldn't appear in the override dropdown.
          .filter((a) => a?.status === 'enabled')
          .map((a) => {
            // The key must be the agent's canonical registered name — it becomes
            // the `llm_model_name_<key>` / `llm_provider_<key>` config suffix
            // that llm-server's ResolveLLMConfig looks up by agentName (GetName()).
            // aliases[0] is a human-readable display name (e.g. "Code Analyzer &
            // Fixer") and was previously used as the key, which saved the
            // override under a name the resolver never looks up — the per-agent
            // model silently fell back to the global config.
            const key = a?.name;
            if (!key) {
              return null;
            }
            return { key, label: a?.aliases?.[0] || a?.name || key, description: a?.description || '' };
          })
          .filter(Boolean);
        if (!cancelled) {
          setKnownAgents(items);
        }
      } catch (err) {
        if (!cancelled) {
          // eslint-disable-next-line no-console
          console.error('AddLLMConfigModal: listAgents failed', err);
          snackbar.error('Failed to load agent list');
        }
      } finally {
        if (!cancelled) {
          setAgentsLoading(false);
        }
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [open, accountId]);

  // Existing-model fallback options: the configured slots every selected account
  // can resolve (runtime resolves the reference per account). Each scope then
  // drops its own slot (ownSlotFor) — falling back to itself is a no-op.
  const selectedAccountsKey = selectedAccountIds.slice().sort().join(',');
  const anyExistingFallback = Object.values(fallbackCfg).some((f) => f.mode === 'existing');
  useEffect(() => {
    if (!open || !anyExistingFallback) {
      setFallbackOptions(null);
      setFallbackOptionsError('');
      return;
    }
    let cancelled = false;
    (async () => {
      try {
        // No accounts selected: the config is organisation-wide, so it may only
        // fall back to organisation-wide configs or the tenant default.
        const perAccount =
          selectedAccountIds.length > 0
            ? await Promise.all(selectedAccountIds.map((id) => apiAskNudgebee.listModels(id)))
            : [await apiAskNudgebee.listTenantModels()];
        if (cancelled) {
          return;
        }
        const failed = perAccount.some((r) => r?.errors?.length || !r?.data);
        if (failed) {
          setFallbackOptions([]);
          setFallbackOptionsError('Could not load the configured models.');
          return;
        }
        const rowsFor = (res) => (res.data.models || []).filter((m) => m.llm_config_source && !m.llm_config_source.endsWith(':all'));
        const [first, ...others] = perAccount.map(rowsFor);
        const keysOf = (rows) => new Set(rows.map((m) => fallbackOptionValue(m.llm_config_source, m.model)));
        const otherKeys = others.map(keysOf);
        const seen = new Set();
        const shared = first.filter((m) => {
          const key = fallbackOptionValue(m.llm_config_source, m.model);
          if (seen.has(key) || !otherKeys.every((k) => k.has(key))) {
            return false;
          }
          seen.add(key);
          return true;
        });
        setFallbackOptions(shared);
        setFallbackOptionsError('');
      } catch {
        if (!cancelled) {
          setFallbackOptions([]);
          setFallbackOptionsError('Could not load the configured models.');
        }
      }
    })();
    return () => {
      cancelled = true;
    };
    // selectedAccountsKey stands in for selectedAccountIds (a new array each render).
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, anyExistingFallback, selectedAccountsKey]);

  // Reset / pre-fill the form whenever the modal opens or editData changes.
  useEffect(() => {
    if (!open) {
      return;
    }
    if (isEdit && editData) {
      // Build a name→value lookup from the integration's config rows. Also
      // track per-row `has_value` so secret fields (which the backend
      // redacts to value='') can still be rendered as "Configured".
      const cfg = {};
      const hasValueByName = {};
      const values = editData.integration_config_values;
      if (Array.isArray(values)) {
        values.forEach((v) => {
          if (v && v.name) {
            cfg[v.name] = v.value;
            // Prefer the backend-supplied has_value flag (post-redaction
            // contract). Fall back to "value is non-empty" so the modal
            // still works against an older list response that didn't yet
            // include has_value.
            hasValueByName[v.name] = typeof v.has_value === 'boolean' ? v.has_value : typeof v.value === 'string' && v.value !== '';
          }
        });
      } else if (values && typeof values === 'object') {
        Object.assign(cfg, values);
      }

      setSelectedAccountIds(
        Array.isArray(editData.integrations_cloud_accounts)
          ? editData.integrations_cloud_accounts.map((a) => a?.cloud_account_id).filter(Boolean)
          : []
      );
      // Tenant default: the integration's own default_llm_provider config value.
      // Account default: ticked when this config is the default of every
      // account it is linked to.
      setTenantDefault(cfg.default_llm_provider === 'true' || cfg.default_llm_provider === true);
      const links = Array.isArray(editData.integrations_cloud_accounts) ? editData.integrations_cloud_accounts : [];
      setAccountDefault(links.length > 0 && links.every((a) => a?.default_llm_provider === true));
      setConfigName(editData.name || '');
      setProvider(cfg.llm_provider || '');
      setModel(cfg.llm_model_name || '');
      setFallbacks(cfg.llm_model_fallbacks || '');
      setLegacyFallbacksPresent(
        Object.fromEntries(
          FALLBACK_SCOPES.map((scope) => [scope, !!(cfg[scope ? `llm_tier_model_fallbacks_${scope}` : 'llm_model_fallbacks'] || '').trim()])
        )
      );
      setFallbackCfg(Object.fromEntries(FALLBACK_SCOPES.map((scope) => [scope, loadFallback(cfg, scope)])));
      // Secret fields: keep the form input blank. The stored value is never
      // surfaced — the SecretInput renders "✓ Configured" when blank +
      // secretsConfigured[name] is true. User-typed values override on save.
      setApiKey('');
      setApiEndpoint(cfg.llm_provider_api_endpoint || '');
      setApiVersion(cfg.llm_provider_api_version || '');
      setRegion(cfg.llm_provider_region || '');
      setContextSize(cfg.llm_model_context_size || '');
      // Auto-expand Advanced options if a custom context window or extra
      // headers are already saved — hiding them inside a collapsed section on
      // edit-mode load would make the values invisible until the user thinks
      // to click Advanced.
      // Compared case-insensitively against the stored string: the column is
      // citext, so a hand-edited row may carry "True".
      const thinkingDisabled = String(cfg.llm_disable_thinking ?? '').toLowerCase() === 'true';
      setDisableThinking(thinkingDisabled);
      setShowAdvanced(!!cfg.llm_model_context_size || !!cfg.llm_extra_headers || thinkingDisabled);
      setAccessKey('');
      setSecretKey('');
      setApiType(cfg.llm_provider_api_type || '');
      setDeploymentName(cfg.llm_provider_deployment_name || '');
      setApiStyle(cfg.llm_provider_api_style || 'v1');
      setAdapterId(cfg.llm_provider_adapter_id || '');
      setRequireAdapterId(cfg.llm_provider_require_adapter_id || '');
      setAuthType(cfg.llm_auth_type || 'api_key');
      setOauthTokenUrl(cfg.llm_oauth_token_url || '');
      setOauthClientId(cfg.llm_oauth_client_id || '');
      setOauthClientSecret(''); // secret — blank in form; secretsConfigured tracks "✓"
      setOauthScope(cfg.llm_oauth_scope || '');
      setExtraHeaders(cfg.llm_extra_headers || '');
      // Capture every secret-shaped key (global, per-tier, per-agent) so the
      // tier and agent cards can render "✓ Configured" hints on their own
      // SecretInputs after edit-mode load. The set keys here mirror the names
      // we read in buildConfigValues / pushSecret below.
      const secretsCfg = {
        llm_provider_api_key: !!hasValueByName.llm_provider_api_key,
        llm_provider_access_key: !!hasValueByName.llm_provider_access_key,
        llm_provider_secret_key: !!hasValueByName.llm_provider_secret_key,
        llm_oauth_client_secret: !!hasValueByName.llm_oauth_client_secret,
      };
      FALLBACK_SCOPES.forEach((scope) => {
        ['llm_fallback_api_key', 'llm_fallback_access_key', 'llm_fallback_secret_key', 'llm_fallback_oauth_client_secret'].forEach((base) => {
          const key = fallbackKeyFor(base, scope);
          secretsCfg[key] = !!hasValueByName[key];
        });
      });
      ['reasoning', 'retrieval', 'summary'].forEach((t) => {
        secretsCfg[`llm_tier_api_key_${t}`] = !!hasValueByName[`llm_tier_api_key_${t}`];
        secretsCfg[`llm_tier_access_key_${t}`] = !!hasValueByName[`llm_tier_access_key_${t}`];
        secretsCfg[`llm_tier_secret_key_${t}`] = !!hasValueByName[`llm_tier_secret_key_${t}`];
      });
      Object.keys(hasValueByName).forEach((k) => {
        if (k.startsWith('llm_provider_api_key_') || k.startsWith('llm_provider_access_key_') || k.startsWith('llm_provider_secret_key_')) {
          secretsCfg[k] = !!hasValueByName[k];
        }
      });
      secretsCfg.llm_tier_api_key_decision = !!hasValueByName.llm_tier_api_key_decision;
      setSecretsConfigured(secretsCfg);
      setDecisionCfg(decisionStateFromConfig(cfg));

      // Per-tier load. A tier's provider field is "Inherit" (empty in form
      // state) when the saved llm_tier_provider_<tier> matches the global
      // llm_provider — that's the legacy "provider mirrors global" write we
      // emit when the user hasn't overridden the provider. A different saved
      // provider means an explicit per-tier provider override; populate it.
      const globalProvider = cfg.llm_provider || '';
      const tierFor = (t) => {
        const savedProvider = cfg[`llm_tier_provider_${t}`] || '';
        // Inherit when empty or equal to global — so existing tenants that
        // saved tier_provider = global_provider don't surface a stale override.
        const isInherit = savedProvider === '' || savedProvider === globalProvider;
        return {
          model: cfg[`llm_tier_model_${t}`] || '',
          fallbacks: cfg[`llm_tier_model_fallbacks_${t}`] || '',
          provider: isInherit ? '' : savedProvider,
          apiKey: '', // secret — always blank in form; secretsConfigured tracks "✓"
          apiEndpoint: cfg[`llm_tier_api_endpoint_${t}`] || '',
          apiStyle: cfg[`llm_tier_api_style_${t}`] || 'v1',
          apiVersion: cfg[`llm_tier_api_version_${t}`] || '',
          apiType: cfg[`llm_tier_api_type_${t}`] || '',
          region: cfg[`llm_tier_region_${t}`] || '',
          contextSize: cfg[`llm_tier_context_size_${t}`] || '',
          accessKey: '',
          secretKey: '',
          // Auto-open the override pane on load when a non-global provider
          // was saved — otherwise the user would think their setting vanished.
          providerOverrideOpen: !isInherit,
        };
      };
      setTiers({
        reasoning: tierFor('reasoning'),
        retrieval: tierFor('retrieval'),
        summary: tierFor('summary'),
      });

      // Reconstruct agent rows by scanning for any llm_model_name_<agent> keys.
      // Same inherit-when-matches-global semantics as tiers above.
      const recoveredAgents = [];
      Object.keys(cfg).forEach((key) => {
        if (key.startsWith('llm_model_name_') && key !== 'llm_model_name') {
          const agentKey = key.slice('llm_model_name_'.length);
          // Skip the legacy summary_agent block — that's its own thing.
          if (agentKey === 'summary_agent') {
            return;
          }
          const savedProvider = cfg[`llm_provider_${agentKey}`] || '';
          const isInherit = savedProvider === '' || savedProvider === globalProvider;
          recoveredAgents.push({
            agent: agentKey,
            model: cfg[key] || '',
            fallbacks: cfg[`llm_model_fallbacks_${agentKey}`] || '',
            provider: isInherit ? '' : savedProvider,
            apiKey: '',
            apiEndpoint: cfg[`llm_provider_api_endpoint_${agentKey}`] || '',
            apiStyle: cfg[`llm_provider_api_style_${agentKey}`] || 'v1',
            apiVersion: cfg[`llm_provider_api_version_${agentKey}`] || '',
            apiType: cfg[`llm_provider_api_type_${agentKey}`] || '',
            region: cfg[`llm_provider_region_${agentKey}`] || '',
            contextSize: cfg[`llm_model_context_size_${agentKey}`] || '',
            accessKey: '',
            secretKey: '',
            collapsed: true, // default to collapsed on load; expand on user click
            // Open the inner override pane when a saved override exists, so
            // users see their setting immediately on expanding the card.
            providerOverrideOpen: !isInherit,
          });
        }
      });
      setAgentRows(recoveredAgents);

      // Snapshot the set of tier / agent override keys present at load time
      // so we can detect cleared/removed ones at save time (see
      // buildConfigValues — those get emitted with empty value and the
      // backend DELETEs the row).
      //
      // Secret-shaped keys are excluded — they follow omit-to-keep semantics
      // and must never be emitted with value="". The prefix check must NOT
      // require a trailing underscore: the GLOBAL `llm_provider_api_key` is
      // just as much a secret as the per-agent `llm_provider_api_key_<agent>`.
      // Without the broader prefix match, the global key sneaks into the seed
      // set, gets emitted with value="" at save/test time, and the backend's
      // RequiredWhen validator rejects with
      // `llm_provider_api_key is required when llm_provider is "googleai"`
      // even though the stored secret is still valid.
      const isLLMSecretKey = (key) =>
        key.startsWith('llm_provider_api_key') ||
        key.startsWith('llm_provider_access_key') ||
        key.startsWith('llm_provider_secret_key') ||
        key.startsWith('llm_provider_session_token') ||
        key.startsWith('llm_oauth_client_secret') ||
        key.startsWith('llm_fallback_api_key') ||
        key.startsWith('llm_fallback_access_key') ||
        key.startsWith('llm_fallback_secret_key') ||
        key.startsWith('llm_fallback_oauth_client_secret');
      const seedKeys = new Set();
      Object.keys(cfg).forEach((key) => {
        if (isLLMSecretKey(key)) {
          return;
        }
        if (
          key.startsWith('llm_tier_') ||
          // The configured fallback's keys: switching mode or clearing it must
          // delete the ones no longer written.
          key.startsWith('llm_fallback_') ||
          (key.startsWith('llm_provider_') && key !== 'llm_provider') ||
          (key.startsWith('llm_model_name_') && key !== 'llm_model_name') ||
          (key.startsWith('llm_model_fallbacks_') && key !== 'llm_model_fallbacks') ||
          // per-agent context (llm_model_context_size_<agent>) AND the global
          // llm_model_context_size — so switching a model to a managed provider
          // (field hidden, save gated off) clears the now-stale window.
          key.startsWith('llm_model_context_size_') ||
          key === 'llm_model_context_size' ||
          // Auth-mode keys: clearing them on save (e.g. switching back to
          // API-key auth, or to a provider with no OAuth support) empties
          // the stored rows so llm-server falls back to api_key.
          key === 'llm_auth_type' ||
          key.startsWith('llm_oauth_') ||
          key === 'llm_extra_headers' ||
          // Switching to a provider with no reasoning switch must clear the
          // stored flag, or it silently keeps applying to the new model.
          key === 'llm_disable_thinking'
        ) {
          seedKeys.add(key);
        }
      });
      setInitialOverrideKeys(seedKeys);

      // Bootstrap testStatus from the loaded integration's last health
      // probe. Only the explicit CONNECTED healthStatus counts — the
      // earlier `status === 'enabled'` fallback was too permissive:
      // `status === 'enabled'` only means the integration row is active
      // in the registry, it does NOT imply the last live probe passed.
      // An integration whose key was just rotated externally / quota
      // revoked / provider 5xx'ing would still come back enabled, and
      // bootstrapping testStatus to 'passed' there would let the user
      // re-save a broken config without re-testing.
      //
      // Any subsequent conn-field edit drops this back to 'idle' via
      // setConnField (see below).
      const wasConnected = editData?.healthStatus === 'CONNECTED' || editData?.health_status === 'CONNECTED';
      setTestStatus(wasConnected ? 'passed' : 'idle');
      setTestMessage('');
    } else {
      setSelectedAccountIds([]);
      setTenantDefault(false);
      setAccountDefault(false);
      setConfigName('');
      setProvider('');
      setModel('');
      setFallbacks('');
      setLegacyFallbacksPresent({});
      setFallbackCfg(emptyFallbacks());
      setApiKey('');
      setApiEndpoint('');
      setApiVersion('');
      setRegion('');
      setContextSize('');
      setAccessKey('');
      setSecretKey('');
      setApiType('');
      setDeploymentName('');
      setApiStyle('v1');
      setAdapterId('');
      setRequireAdapterId('');
      setAuthType('api_key');
      setOauthTokenUrl('');
      setOauthClientId('');
      setOauthClientSecret('');
      setOauthScope('');
      setExtraHeaders('');
      setSecretsConfigured({});
      setInitialOverrideKeys(new Set());
      setDecisionCfg(emptyDecisionState());
      setTiers({
        reasoning: emptyConfig(),
        retrieval: emptyConfig(),
        summary: emptyConfig(),
      });
      setAgentRows([]);
      setShowAdvanced(false);
      setTestStatus('idle');
      setTestMessage('');
    }
  }, [open, isEdit, editData]);

  // setConnField wraps a state setter for a connection-relevant field so any
  // user edit resets testStatus to 'idle' — Save is then re-blocked until the
  // user runs Test Connection again. The conn-relevant fields are: provider,
  // model, all secrets (apiKey/accessKey/secretKey), endpoint, region, version,
  // api type. Fallbacks / tier overrides / agent overrides / config name don't
  // affect connectivity and use the raw setters.
  //
  // Intentionally does NOT trim. Aggressive onChange-time trim would make
  // typing a space mid-edit impossible. Visible-trim happens on onBlur via
  // `trimOnBlur` below; save-time trim is handled by buildConfigValues
  // (`value.trim()`).
  const setConnField = (setter) => (value) => {
    setter(value);
    setTestStatus('idle');
    setTestMessage('');
  };

  // trimOnBlur returns an onBlur handler that strips leading/trailing
  // whitespace from the field's current value and writes back via setter
  // only when the trimmed value differs (avoids redundant re-renders). Used
  // for fields where pasted whitespace is almost always noise — secrets,
  // endpoint URLs, region codes. The save-time trim in buildConfigValues is
  // the real guarantee; this onBlur is the visible feedback so the user can
  // see "yes, the trailing whitespace I pasted was cleaned" before they
  // click Test.
  const trimOnBlur = (current, setter) => () => {
    const trimmed = (current || '').replace(/^\s+|\s+$/g, '');
    if (trimmed !== current) {
      setter(trimmed);
    }
  };

  // Provider-change handler: in addition to resetting testStatus (via
  // setConnField), clear all dependent state slots because they're
  // provider-specific. Switching openai → bedrock should not carry the openai
  // API key into the now-hidden bedrock access/secret slots, and certainly
  // should not let them ride into buildConfigValues() if the user later flips
  // back. The model and fallbacks are also wiped because a model name from one
  // provider is virtually never valid for another.
  const handleProviderChange = (value) => {
    setProvider(value);
    // Primary + tier auto-fill (#35174): curated per-provider defaults from
    // PROVIDER_DEFAULT_MODELS (#41118). Primary is
    // the mid-cost retrieval-tier model — most call sites are untagged
    // and running the flagship on every one of them was the cost-inflation
    // pattern this ticket is fixing. Reasoning tier is set explicitly to
    // the flagship (opt-in for heavy investigation), summary to the
    // cheapest (opt-in for cheap tasks). Retrieval tier is left blank so
    // it inherits from primary — no need to name the same model twice.
    const tierDefaults = computeTierDefaults(value, PROVIDER_DEFAULT_MODELS);
    setModel(tierDefaults.retrieval);
    setFallbacks('');
    setApiKey('');
    setApiEndpoint('');
    setApiVersion('');
    setRegion('');
    setContextSize('');
    setAccessKey('');
    setSecretKey('');
    setApiType('');
    setDeploymentName('');
    setApiStyle('v1');
    setAdapterId('');
    setRequireAdapterId('');
    setAuthType('api_key');
    setOauthTokenUrl('');
    setOauthClientId('');
    setOauthClientSecret('');
    setOauthScope('');
    setExtraHeaders('');
    // Reset the "✓ Configured" indicators too. Without this, an edit-flow
    // provider switch (e.g. openai → azure) would leave secretsConfigured
    // populated for the OLD provider's secret fields and the save-gate
    // would treat the new provider's blank credentials as already
    // configured, letting the form submit without re-entry.
    // The configured fallback is its own slot, independent of the primary's
    // provider, so its "✓ Configured" flags survive the switch.
    setSecretsConfigured((prev) =>
      Object.fromEntries(Object.entries(prev).filter(([k]) => k.startsWith('llm_fallback_') || k === 'llm_tier_api_key_decision'))
    );
    // Category-tier and per-agent overrides reference provider-specific
    // model names (e.g. gemini-3-flash-preview, claude-3-5-sonnet,
    // gpt-4o). They are invalid for the new provider, so clear both so
    // the user is forced to pick fresh models if they want to keep
    // tier/agent overrides. initialOverrideKeys is intentionally kept
    // intact — the save-diff against it will then emit empty values for
    // every loaded override key, which the backend interprets as DELETE,
    // cleaning up the stale rows from the old provider.
    //
    // reasoning gets the flagship explicitly (opt-in tier for heavy
    // investigation); summary gets the cheapest. retrieval is left blank
    // because primary is already the retrieval model — inheriting keeps
    // the saved config lean.
    setTiers({
      reasoning: { ...emptyConfig(), model: tierDefaults.reasoning },
      retrieval: emptyConfig(),
      summary: { ...emptyConfig(), model: tierDefaults.summary },
    });
    setAgentRows([]);
    setTestStatus('idle');
    setTestMessage('');
  };

  // Tier and agent override edits change the set of (provider, model) pairs
  // the next Test Connection will probe. Any mutation here must therefore
  // reset testStatus to 'idle' so the user is forced to re-run Test before
  // Save re-enables — otherwise a "passed" status from a prior config could
  // carry over even after the user typed a new tier/agent model that was
  // never probed. Same invariant as setConnField for the global fields.
  // Reset every credential field when the override provider changes — old
  // values are for a different provider's auth scheme and would mislead the
  // user (a stale Bedrock access_key sitting around after switching to
  // GoogleAI). Save-side tombstoning still purges any DB row that was loaded.
  const credResetForProvider = {
    apiKey: '',
    apiEndpoint: '',
    apiStyle: 'v1',
    apiVersion: '',
    apiType: '',
    region: '',
    accessKey: '',
    secretKey: '',
  };
  const updateTier = (tier, field, value) => {
    setTiers((prev) => ({
      ...prev,
      [tier]: {
        ...prev[tier],
        [field]: value,
        ...(field === 'provider' ? credResetForProvider : {}),
      },
    }));
    setTestStatus('idle');
    setTestMessage('');
  };

  const updateAgentRow = (idx, field, value) => {
    setAgentRows((prev) =>
      prev.map((row, i) =>
        i === idx
          ? {
              ...row,
              [field]: value,
              ...(field === 'provider' ? credResetForProvider : {}),
            }
          : row
      )
    );
    setTestStatus('idle');
    setTestMessage('');
  };

  // Revert handlers — close the override pane, clear the provider + creds so
  // the row goes back to inheriting from global. Save-side tombstoning then
  // clears any stale DB row.
  const revertTierOverride = (tier) => {
    setTiers((prev) => ({
      ...prev,
      [tier]: {
        ...prev[tier],
        provider: '',
        ...credResetForProvider,
        providerOverrideOpen: false,
      },
    }));
    setTestStatus('idle');
    setTestMessage('');
  };

  const revertAgentOverride = (idx) => {
    setAgentRows((prev) =>
      prev.map((row, i) =>
        i === idx
          ? {
              ...row,
              provider: '',
              ...credResetForProvider,
              providerOverrideOpen: false,
            }
          : row
      )
    );
    setTestStatus('idle');
    setTestMessage('');
  };

  const updateFallback = (scope, patch) => {
    setFallbackCfg((prev) => ({ ...prev, [scope]: { ...prev[scope], ...patch } }));
    setTestStatus('idle');
    setTestMessage('');
  };

  const pickFallbackRef = (scope, value) => {
    const [source, ...rest] = (value || '').split('|');
    updateFallback(scope, { ref: { source: source || '', model: rest.join('|') } });
  };

  const updateFallbackNew = (scope, field, value) => {
    setFallbackCfg((prev) => ({
      ...prev,
      [scope]: {
        ...prev[scope],
        // A provider change keeps only the model.
        new: field === 'provider' ? { ...emptyFallbackNew(), model: prev[scope].new.model, provider: value } : { ...prev[scope].new, [field]: value },
      },
    }));
    if (field === 'provider') {
      // A stored key belongs to the previous provider; never let it ride along.
      setSecretsConfigured((prev) => ({
        ...prev,
        [fallbackKeyFor('llm_fallback_api_key', scope)]: false,
        [fallbackKeyFor('llm_fallback_access_key', scope)]: false,
        [fallbackKeyFor('llm_fallback_secret_key', scope)]: false,
        [fallbackKeyFor('llm_fallback_oauth_client_secret', scope)]: false,
      }));
    }
    setTestStatus('idle');
    setTestMessage('');
  };

  const removeAgentRow = (idx) => {
    setAgentRows((prev) => prev.filter((_, i) => i !== idx));
    // Removing a row shrinks the probe set; testStatus stays valid in the
    // sense that the previously-passed superset still covers the smaller
    // set, but we conservatively reset so the user re-confirms the
    // smaller config explicitly. Cheap to re-test.
    setTestStatus('idle');
    setTestMessage('');
  };

  const addAgentRow = () => {
    // Adding an empty row doesn't change the probe set until the user
    // fills it in (validation would prevent Save anyway), but we reset
    // testStatus eagerly so the footer status line flips to "Run Test
    // Connection before saving" immediately and the user isn't confused
    // by a stale "Connection verified" hint.
    setAgentRows((prev) => [
      ...prev,
      {
        agent: '',
        model: '',
        fallbacks: '',
        provider: '',
        apiKey: '',
        apiEndpoint: '',
        apiStyle: 'v1',
        apiVersion: '',
        apiType: '',
        region: '',
        accessKey: '',
        secretKey: '',
        collapsed: false, // newly added row starts expanded so the user can fill it in
        providerOverrideOpen: false, // override pane is opt-in
      },
    ]);
    setTestStatus('idle');
    setTestMessage('');
  };

  // Agents already chosen — used to disable them in other rows' agent dropdowns.
  const usedAgents = new Set(agentRows.map((r) => r.agent).filter(Boolean));

  // Provider-aware example model names for tier/agent override placeholders.
  // Falls back to a neutral hint if the provider isn't in PROVIDER_EXAMPLES.
  const providerExample = PROVIDER_EXAMPLES[provider] || {
    reasoning: 'model name',
    retrieval: 'model name',
    summary: 'model name',
  };

  // Conditional credential visibility — mirrors integrations/llm.go ShowWhen rules.
  const showsApiKey = ['anthropic', 'azure', 'googleai', 'huggingface', 'openai', 'custom', 'vertexai'].includes(provider);
  const showsApiEndpoint = ['azure', 'openai', 'custom', 'sagemaker', 'anthropic', 'huggingface'].includes(provider);
  const azureShapedCustom = provider === 'custom' && ['azure', 'azure_ad'].includes((apiType || '').toLowerCase());
  const showsApiVersion = provider === 'azure' ? apiStyle === 'classic' : azureShapedCustom;
  const showsRegion = ['bedrock', 'sagemaker'].includes(provider);
  const showsBedrockKeys = provider === 'bedrock';
  const showsApiType = ['openai', 'custom', 'huggingface'].includes(provider);
  const showsAdapter = provider === 'huggingface';
  const showsOAuthOption = OAUTH_PROVIDERS.includes(provider);
  const oauthSelected = showsOAuthOption && authType === 'oauth_client_credentials';

  // A secret field counts as "present" if either the user typed a non-empty
  // value OR an existing stored secret was reported by the backend
  // (secretsConfigured[name] = true). The form lets Edit-without-touching-
  // fields proceed because the backend's omit-to-keep semantics will
  // preserve the stored value when the field isn't included in the payload.
  const hasSecret = (current, configuredKey) => current.trim() !== '' || !!secretsConfigured[configuredKey];
  const credsReady =
    (!showsApiKey || oauthSelected || hasSecret(apiKey, 'llm_provider_api_key')) &&
    (!oauthSelected || (oauthTokenUrl.trim() !== '' && oauthClientId.trim() !== '' && hasSecret(oauthClientSecret, 'llm_oauth_client_secret'))) &&
    (!showsBedrockKeys || (hasSecret(accessKey, 'llm_provider_access_key') && hasSecret(secretKey, 'llm_provider_secret_key')));

  // credKeyFor builds the scope-qualified secret name (e.g.
  // 'llm_tier_api_key_reasoning', 'llm_provider_api_key_aws_debug') so
  // secretsConfigured lookups match the load-time seed.
  const validateOverrideCreds = (row, credKeyFor) => {
    if (!row.provider) {
      return null;
    }
    const shape = providerFieldShape(row.provider);
    if (shape.showsApiKey && !hasSecret(row.apiKey || '', credKeyFor('api_key'))) {
      return 'API Key is required for the selected provider';
    }
    if (shape.showsBedrockKeys) {
      if (!hasSecret(row.accessKey || '', credKeyFor('access_key'))) {
        return 'AWS Access Key is required for Bedrock';
      }
      if (!hasSecret(row.secretKey || '', credKeyFor('secret_key'))) {
        return 'AWS Secret Key is required for Bedrock';
      }
    }
    if (rowNeedsApiVersion(row) && !(row.apiVersion || '').trim()) {
      return 'API Version is required for the Azure classic API style';
    }
    return null;
  };

  // validateModelName: shape check for any model field.
  //   - non-empty after trim (the "field is required" case is the caller's
  //     responsibility; this only fires when value is non-empty)
  //   - no internal whitespace (no real provider model name has spaces in it)
  // Returns null when valid, an error message otherwise.
  const validateModelName = (value) => {
    if (!value || !value.trim()) {
      return null;
    }
    if (/\s/.test(value.trim())) {
      return 'Model name cannot contain spaces';
    }
    return null;
  };

  // validateFallbacks: shape check for any fallback-list field.
  //   - if empty, that's fine — fallbacks are optional
  //   - must be a comma-separated list
  //   - each token must be non-empty after trim and have no internal spaces
  //   - no duplicate tokens within the list
  //   - no token equal to the primary model (would be a no-op)
  const validateFallbacks = (value, primary) => {
    const trimmed = (value || '').trim();
    if (trimmed === '') {
      return null;
    }
    const tokens = trimmed.split(',').map((t) => t.trim());
    if (tokens.some((t) => t === '')) {
      return 'Fallbacks list has an empty entry — remove trailing/extra commas';
    }
    if (tokens.some((t) => /\s/.test(t))) {
      return 'Fallback model names cannot contain spaces';
    }
    const seen = new Set();
    for (const t of tokens) {
      if (seen.has(t)) {
        return `Fallbacks list has a duplicate entry: ${t}`;
      }
      seen.add(t);
    }
    if (primary && tokens.includes(primary.trim())) {
      return 'Fallbacks list cannot include the primary model';
    }
    return null;
  };

  // validateOAuthTokenUrl: must be an http(s) URL when set (the required-empty
  // case is credsReady's job).
  const validateOAuthTokenUrl = (value) => {
    const trimmed = (value || '').trim();
    if (trimmed === '') {
      return null;
    }
    return /^https?:\/\/.+/.test(trimmed) ? null : 'Token URL must be a valid http(s) URL';
  };

  // validateExtraHeaders: optional, but when set it must be a JSON object of
  // string values, and must not try to smuggle in an auth header — the
  // backend rejects those too (llm-server manages Authorization / api-key).
  const validateExtraHeaders = (value) => {
    const trimmed = (value || '').trim();
    if (trimmed === '') {
      return null;
    }
    let parsed;
    try {
      parsed = JSON.parse(trimmed);
    } catch {
      return 'Must be a JSON object, e.g. {"projectId": "abc-123"}';
    }
    if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) {
      return 'Must be a JSON object, e.g. {"projectId": "abc-123"}';
    }
    for (const [k, v] of Object.entries(parsed)) {
      if (typeof v !== 'string') {
        return `Header "${k}" must have a string value`;
      }
      if (k.toLowerCase() === 'authorization' || k.toLowerCase() === 'api-key') {
        return `"${k}" cannot be set here — authentication headers are managed by the auth settings`;
      }
    }
    return null;
  };

  // Per-field validation messages. Computed once per render so the helperText
  // / Save-gate can read them without recomputing.
  //
  // tierProviderModel and agentProviderModel guard the half-set case: setting
  // a tier/agent provider override without a matching model would write
  // llm_tier_provider_<tier> with no llm_tier_model_<tier>, which the backend
  // resolver silently no-ops with a "half-set" Warn log. Easier to catch at
  // form time than to diagnose a missing override at runtime.
  //
  // tierCreds and agentCreds gate Save when a row has a non-global provider
  // override but is missing the credentials that provider requires. Without
  // this gate the user could Save a Bedrock-tier override with no AWS keys
  // and only discover the misconfig on the next runtime call's 401.
  // Options each scope may reference: shared by every selected account, minus the scope's own slot.
  const fallbackOptionsFor = (scope) => fallbackOptions && fallbackOptions.filter((m) => m.llm_config_source !== ownSlotFor(editData?.id, scope));
  const fallbackErrorsFor = (scope) => {
    const f = fallbackCfg[scope];
    if (f.mode === 'existing') {
      if (!f.ref.source) {
        return { ref: 'Select a configured model' };
      }
      return {
        ref: fallbackRefIsAvailable(f, fallbackOptionsFor(scope))
          ? null
          : 'This model is no longer available to every selected account — pick another',
      };
    }
    if (f.mode === 'new') {
      const n = f.new;
      const credKey = (c) => fallbackKeyFor(`llm_fallback_${c}`, scope);
      const { oauthSelected, showsOAuthOption } = fallbackFieldShape(n);
      const oauthCreds =
        !n.oauthTokenUrl.trim() || !n.oauthClientId.trim() || !hasSecret(n.oauthClientSecret, credKey('oauth_client_secret'))
          ? 'OAuth2 Token URL, Client ID and Client Secret are required'
          : null;
      return {
        provider: n.provider ? null : 'Provider is required',
        model: !n.model.trim() ? 'Model is required' : validateModelName(n.model),
        creds: (oauthSelected ? oauthCreds : validateOverrideCreds(n, credKey)) || requiredConnFieldError(n),
        oauthTokenUrl: oauthSelected ? validateOAuthTokenUrl(n.oauthTokenUrl) : null,
        extraHeaders: showsOAuthOption ? validateExtraHeaders(n.extraHeaders) : null,
      };
    }
    return {};
  };
  const fallbackErrors = Object.fromEntries(FALLBACK_SCOPES.map((scope) => [scope, fallbackErrorsFor(scope)]));

  const errors = {
    model: validateModelName(model),
    fallbacks: validateFallbacks(fallbacks, model),
    oauthTokenUrl: oauthSelected ? validateOAuthTokenUrl(oauthTokenUrl) : null,
    extraHeaders: validateExtraHeaders(extraHeaders),
    tierModels: {
      reasoning: validateModelName(tiers.reasoning.model),
      retrieval: validateModelName(tiers.retrieval.model),
      summary: validateModelName(tiers.summary.model),
    },
    tierFallbacks: {
      reasoning: validateFallbacks(tiers.reasoning.fallbacks, tiers.reasoning.model || model),
      retrieval: validateFallbacks(tiers.retrieval.fallbacks, tiers.retrieval.model || model),
      summary: validateFallbacks(tiers.summary.fallbacks, tiers.summary.model || model),
    },
    tierProviderModel: {
      reasoning: tiers.reasoning.provider && !tiers.reasoning.model.trim() ? 'Model is required when an override Provider is set' : null,
      retrieval: tiers.retrieval.provider && !tiers.retrieval.model.trim() ? 'Model is required when an override Provider is set' : null,
      summary: tiers.summary.provider && !tiers.summary.model.trim() ? 'Model is required when an override Provider is set' : null,
    },
    tierCreds: {
      reasoning: validateOverrideCreds(tiers.reasoning, (c) => `llm_tier_${c}_reasoning`),
      retrieval: validateOverrideCreds(tiers.retrieval, (c) => `llm_tier_${c}_retrieval`),
      summary: validateOverrideCreds(tiers.summary, (c) => `llm_tier_${c}_summary`),
    },
    agentRows: agentRows.map((row) => ({
      model: row.model ? validateModelName(row.model) : null,
      fallbacks: validateFallbacks(row.fallbacks, row.model || model),
      providerModel: row.provider && !row.model.trim() ? 'Model is required when an override Provider is set' : null,
      // Cred validation gates on provider, not agent name. When the user
      // hasn't picked an agent yet, the secretsConfigured lookup misses on
      // the empty suffix, so any required secret defaults to "not configured"
      // — which is correct for a new row with no stored secret to inherit.
      creds: validateOverrideCreds(row, (c) => `llm_provider_${c}_${row.agent || ''}`),
    })),
  };
  const decisionErrors = validateDecisionState(decisionCfg, !!secretsConfigured.llm_tier_api_key_decision);
  const hasAnyError =
    Object.keys(decisionErrors).length > 0 ||
    !!errors.model ||
    !!errors.fallbacks ||
    !!errors.oauthTokenUrl ||
    !!errors.extraHeaders ||
    Object.values(fallbackErrors).some((e) => Object.values(e).some(Boolean)) ||
    Object.values(errors.tierModels).some(Boolean) ||
    Object.values(errors.tierFallbacks).some(Boolean) ||
    Object.values(errors.tierProviderModel).some(Boolean) ||
    Object.values(errors.tierCreds).some(Boolean) ||
    errors.agentRows.some((r) => r.model || r.fallbacks || r.providerModel || r.creds);

  const formComplete = configName.trim() !== '' && provider !== '' && model.trim() !== '' && credsReady && !hasAnyError;
  // canTest is a less-strict gate — Save needs Test to have passed, but Test
  // itself only needs the form to be filled in. Without this separation the
  // user would be stuck in a chicken-and-egg state on a new integration:
  // Test disabled because of testStatus !== 'passed', Save also disabled, no
  // way to make progress.
  const canTest = formComplete;
  const canSubmit = formComplete && testStatus === 'passed';

  // The defaults travel as their own save fields (llm_tenant_default,
  // llm_account_default), not as config values.
  const buildConfigValues = () => {
    const out = [
      { name: 'llm_provider', value: provider },
      { name: 'llm_model_name', value: model.trim() },
    ];
    if (fallbacks.trim()) {
      out.push({ name: 'llm_model_fallbacks', value: fallbacks.trim() });
    }
    // Provider-specific credential values — only write fields that apply to
    // the chosen provider so we don't pollute the config blob with empty keys
    // from previously-selected providers.
    //
    // Secret-field semantics (omit-to-keep): when the user typed a non-empty
    // value, push it as plaintext with is_encrypted=false. The backend
    // encrypts on save when the schema declares IsEncrypted=true (see
    // api-server/services/integrations/llm.go). When the field is blank, we
    // OMIT it from the payload entirely — the backend's
    // CreateIntegrationConfig save loop skips the upsert for an LLM
    // integration's secret field when the value is missing, preserving the
    // existing stored row intact. The UI never has the stored value to
    // re-send, and we don't want to round-trip ciphertext through the
    // browser.
    const pushPlain = (cond, name, value) => {
      if (cond && value && value.trim() !== '') {
        out.push({ name, value: value.trim(), is_encrypted: false });
      }
    };
    const pushSecret = (cond, name, value) => {
      // Omit-to-keep: empty + show-condition means "user didn't change it",
      // omit entirely so the backend preserves the stored secret. A typed
      // value goes as plaintext; the backend's IsEncrypted=true schema flag
      // triggers common.Encrypt before the INSERT.
      //
      // Null-guard on value: React state always inits these to '' so in
      // normal flow value is a string, but a future refactor could pass an
      // undefined (e.g. an uncontrolled field) and value.trim() would throw
      // before the omit-empty branch runs.
      if (!cond || !value || value.trim() === '') {
        return;
      }
      out.push({ name, value: value.trim(), is_encrypted: false });
    };
    pushSecret(showsApiKey && !oauthSelected, 'llm_provider_api_key', apiKey);
    // Auth mode: written whenever the provider offers the selector, so
    // switching back to API key persists 'api_key' rather than leaving a
    // stale oauth_client_credentials row behind.
    if (showsOAuthOption) {
      out.push({ name: 'llm_auth_type', value: authType, is_encrypted: false });
    }
    pushPlain(oauthSelected, 'llm_oauth_token_url', oauthTokenUrl);
    pushPlain(oauthSelected, 'llm_oauth_client_id', oauthClientId);
    pushSecret(oauthSelected, 'llm_oauth_client_secret', oauthClientSecret);
    pushPlain(oauthSelected, 'llm_oauth_scope', oauthScope);
    pushPlain(showsOAuthOption, 'llm_extra_headers', extraHeaders);
    pushPlain(showsApiEndpoint, 'llm_provider_api_endpoint', apiEndpoint);
    pushPlain(showsApiVersion, 'llm_provider_api_version', apiVersion);
    pushPlain(showsRegion, 'llm_provider_region', region);
    pushPlain(showsContextSize(provider), 'llm_model_context_size', contextSize);
    pushPlain(showsDisableThinking(provider), 'llm_disable_thinking', disableThinking ? 'true' : '');
    pushSecret(showsBedrockKeys, 'llm_provider_access_key', accessKey);
    pushSecret(showsBedrockKeys, 'llm_provider_secret_key', secretKey);
    pushPlain(showsApiType, 'llm_provider_api_type', apiType);
    pushPlain(azureShapedCustom, 'llm_provider_deployment_name', deploymentName);
    pushPlain(provider === 'azure', 'llm_provider_api_style', apiStyle);
    pushPlain(showsAdapter, 'llm_provider_adapter_id', adapterId);
    pushPlain(showsAdapter, 'llm_provider_require_adapter_id', requireAdapterId);
    // Configured fallbacks (integration + each category): a reference (credentials stay
    // in the referenced slot) or its own slot. Keys of the mode not written are deleted below.
    FALLBACK_SCOPES.forEach((scope) => {
      const f = fallbackCfg[scope];
      const k = (base) => fallbackKeyFor(base, scope);
      if (f.mode === 'existing' && f.ref.source) {
        out.push({ name: k('llm_fallback_ref_source'), value: f.ref.source });
        out.push({ name: k('llm_fallback_ref_model'), value: f.ref.model });
      }
      if (f.mode === 'new' && f.new.provider) {
        const n = f.new;
        const shape = fallbackFieldShape(n);
        out.push({ name: k('llm_fallback_provider'), value: n.provider });
        out.push({ name: k('llm_fallback_model'), value: n.model.trim() });
        pushSecret(shape.showsApiKey && !shape.oauthSelected, k('llm_fallback_api_key'), n.apiKey);
        if (shape.showsOAuthOption) {
          out.push({ name: k('llm_fallback_auth_type'), value: n.authType, is_encrypted: false });
        }
        pushPlain(shape.oauthSelected, k('llm_fallback_oauth_token_url'), n.oauthTokenUrl);
        pushPlain(shape.oauthSelected, k('llm_fallback_oauth_client_id'), n.oauthClientId);
        pushSecret(shape.oauthSelected, k('llm_fallback_oauth_client_secret'), n.oauthClientSecret);
        pushPlain(shape.oauthSelected, k('llm_fallback_oauth_scope'), n.oauthScope);
        pushPlain(shape.showsOAuthOption, k('llm_fallback_extra_headers'), n.extraHeaders);
        pushPlain(shape.showsDeploymentName, k('llm_fallback_deployment_name'), n.deploymentName);
        pushPlain(showsDisableThinking(n.provider), k('llm_fallback_disable_thinking'), n.disableThinking ? 'true' : '');
        pushPlain(shape.showsApiEndpoint, k('llm_fallback_api_endpoint'), n.apiEndpoint);
        pushPlain(shape.showsApiStyle, k('llm_fallback_api_style'), n.apiStyle);
        pushPlain(shape.showsApiVersion, k('llm_fallback_api_version'), n.apiVersion);
        pushPlain(shape.showsRegion, k('llm_fallback_region'), n.region);
        pushSecret(shape.showsBedrockKeys, k('llm_fallback_access_key'), n.accessKey);
        pushSecret(shape.showsBedrockKeys, k('llm_fallback_secret_key'), n.secretKey);
        pushPlain(shape.showsApiType, k('llm_fallback_api_type'), n.apiType);
        pushPlain(showsContextSize(n.provider), k('llm_fallback_context_size'), n.contextSize);
      }
    });
    // Per-tier — write provider + model + fallbacks, plus credentials when the
    // tier overrides the provider. When the user picked "Inherit" (form
    // provider is empty), we still write the tier_provider key as the global
    // provider — the resolver requires both provider and model to fire the
    // tier layer.
    TIER_KEYS.forEach((tier) => {
      const t = tiers[tier];
      if (t.model.trim() === '') {
        return;
      }
      const tierProvider = t.provider || provider;
      out.push({ name: `llm_tier_provider_${tier}`, value: tierProvider });
      out.push({ name: `llm_tier_model_${tier}`, value: t.model.trim() });
      if (t.fallbacks.trim()) {
        out.push({ name: `llm_tier_model_fallbacks_${tier}`, value: t.fallbacks.trim() });
      }
      // Context window is a property of the tier's model — written regardless of
      // provider override; empty clears it (backend treats empty as DELETE).
      pushPlain(showsContextSize(t.provider || provider), `llm_tier_context_size_${tier}`, t.contextSize);
      // Inherited rows (empty t.provider) reuse global creds.
      if (t.provider) {
        const shape = providerFieldShape(t.provider);
        pushSecret(shape.showsApiKey, `llm_tier_api_key_${tier}`, t.apiKey);
        pushPlain(shape.showsApiEndpoint, `llm_tier_api_endpoint_${tier}`, t.apiEndpoint);
        pushPlain(shape.showsApiStyle, `llm_tier_api_style_${tier}`, t.apiStyle);
        pushPlain(rowNeedsApiVersion(t), `llm_tier_api_version_${tier}`, t.apiVersion);
        pushPlain(shape.showsRegion, `llm_tier_region_${tier}`, t.region);
        pushSecret(shape.showsBedrockKeys, `llm_tier_access_key_${tier}`, t.accessKey);
        pushSecret(shape.showsBedrockKeys, `llm_tier_secret_key_${tier}`, t.secretKey);
        pushPlain(shape.showsApiType, `llm_tier_api_type_${tier}`, t.apiType);
      }
    });
    // Per-agent — same pattern as tiers.
    agentRows.forEach((row) => {
      if (!row.agent || row.model.trim() === '') {
        return;
      }
      const agentProvider = row.provider || provider;
      out.push({ name: `llm_provider_${row.agent}`, value: agentProvider });
      out.push({ name: `llm_model_name_${row.agent}`, value: row.model.trim() });
      if (row.fallbacks.trim()) {
        out.push({ name: `llm_model_fallbacks_${row.agent}`, value: row.fallbacks.trim() });
      }
      // Context window is a property of the agent's model; empty clears it.
      pushPlain(showsContextSize(row.provider || provider), `llm_model_context_size_${row.agent}`, row.contextSize);
      if (row.provider) {
        const shape = providerFieldShape(row.provider);
        pushSecret(shape.showsApiKey, `llm_provider_api_key_${row.agent}`, row.apiKey);
        pushPlain(shape.showsApiEndpoint, `llm_provider_api_endpoint_${row.agent}`, row.apiEndpoint);
        pushPlain(shape.showsApiStyle, `llm_provider_api_style_${row.agent}`, row.apiStyle);
        pushPlain(rowNeedsApiVersion(row), `llm_provider_api_version_${row.agent}`, row.apiVersion);
        pushPlain(shape.showsRegion, `llm_provider_region_${row.agent}`, row.region);
        pushSecret(shape.showsBedrockKeys, `llm_provider_access_key_${row.agent}`, row.accessKey);
        pushSecret(shape.showsBedrockKeys, `llm_provider_secret_key_${row.agent}`, row.secretKey);
        pushPlain(shape.showsApiType, `llm_provider_api_type_${row.agent}`, row.apiType);
      }
    });
    // Decision model slot and per-decision settings.
    out.push(...decisionConfigValues(decisionCfg));
    // Emit explicit empty values for tier / agent override keys that were
    // present when the modal opened but are no longer in `out`. This signals
    // DELETE on the backend save path so cleared tier models / removed
    // agent rows don't linger in the DB and reappear on next edit.
    const currentNames = new Set(out.map((v) => v.name));
    initialOverrideKeys.forEach((name) => {
      if (!currentNames.has(name)) {
        out.push({ name, value: '', is_encrypted: false });
      }
    });
    return out;
  };

  const renderFallbackEditor = (scope) => (
    <FallbackModelEditor
      scope={scope}
      state={fallbackCfg[scope]}
      options={fallbackOptionsFor(scope)}
      optionsError={fallbackOptionsError}
      errors={fallbackErrors[scope]}
      secretsConfigured={secretsConfigured}
      pricingRows={pricingRows}
      onModeChange={(mode) => updateFallback(scope, { mode })}
      onPickRef={(value) => pickFallbackRef(scope, value)}
      onUpdateNew={(field, value) => updateFallbackNew(scope, field, value)}
    />
  );

  const handleTest = async () => {
    if (!canTest) {
      return;
    }
    setTesting(true);
    setTestStatus('pending');
    setTestMessage('');
    try {
      // Always use the by-config path so the probe reflects what the user has
      // currently typed, not the stored DB row. On edit we pass
      // `editData.id` so the backend can augment any blank secret fields
      // with the stored (encrypted) values before probing — that's how
      // omit-to-keep on secrets stays compatible with "Test before Save".
      //
      // The previous by-id branch was the bug your edit-flow Test was hitting:
      // editing the model name and clicking Test would still verify the
      // stored model name, masking your typo.
      const result = await apiIntegrations.testIntegrationConnectionByConfig(
        'llm',
        selectedAccountIds,
        buildConfigValues(),
        editData?.source || 'user',
        isEdit ? editData?.id : undefined
      );
      if (result?.success) {
        setTestStatus('passed');
        setTestMessage(result.message || 'Connection successful');
        snackbar.success(result.message || 'Connection successful');
      } else {
        const errMsg = result?.error || result?.message || 'Connection failed';
        setTestStatus('failed');
        setTestMessage(errMsg);
        snackbar.error(errMsg);
      }
    } catch (err) {
      // eslint-disable-next-line no-console
      console.error('AddLLMConfigModal: testConnection threw', err);
      setTestStatus('failed');
      setTestMessage('Failed to test connection');
      snackbar.error('Failed to test connection');
    } finally {
      setTesting(false);
    }
  };

  // Optional price for the model being configured. Offered here because a
  // custom endpoint has no built-in rate, so without it the very first thing
  // the config does is report $0 spend. Written through the same RPC the
  // Model Pricing tab uses — two entry points, one write path, so they cannot
  // drift.
  const [price, setPrice] = useState(emptyPrice());
  // The modal is mounted permanently and only toggled via `open`, so pricing
  // state survives a dismiss. Without this reset, a rate typed for one model is
  // still populated when the modal is reopened for a different one — and would
  // be saved against it.
  useEffect(() => {
    if (open) return;
    setPrice(emptyPrice());
  }, [open]);

  // Only meaningful once there is a (provider, model) to attach a rate to.
  const canPrice = Boolean(provider && model && model.trim());
  // A verdict already on file for this model (built-in or this tenant's own).
  // When it is true there is nothing to declare, and writing it would only
  // copy the built-in rates into a tenant row for no gain.
  const recordedImageSupport = recordedImageSupportFor(pricingRows, provider, model);

  // Saved after the config, and never allowed to fail the config save: the
  // credentials are the point of this modal, and a rejected price should not
  // roll back a provider the user just set up correctly.
  const savePrice = async ({ provider, model, price: pr, what }) => {
    if (!provider || !model.trim()) return;
    const declareImageSupport = pr.supportsImage && recordedImageSupportFor(pricingRows, provider, model) !== true;
    const input = Number(pr.input);
    const output = Number(pr.output);
    // Declaring image support with no rates still needs a row; it reuses the model's existing rates below.
    const flagOnly = declareImageSupport && pr.input === '' && pr.output === '';
    // Pricing is optional, so both blank means "not pricing this model". One
    // blank is a half-filled form: returning silently would discard what the
    // user did type with no feedback.
    if (pr.input === '' && pr.output === '') {
      // Every other rate hangs off input/output, so filling only a cache or
      // tier field and leaving these blank would discard that input silently.
      if ([pr.cachedInput, pr.cacheCreation, pr.threshold, pr.inputLong, pr.outputLong].some((v) => v !== '')) {
        snackbar.error(`${what} not saved — an input and an output rate are required before the other pricing fields apply.`);
        return;
      }
      if (!flagOnly) {
        return;
      }
    }
    if (!flagOnly && (pr.input === '' || pr.output === '')) {
      snackbar.error(
        `${what} not saved — enter both an input and an output rate. Set it from Admin → AI & Tools → Budgets & Limits → Model Pricing.`
      );
      return;
    }
    if (!Number.isFinite(input) || !Number.isFinite(output) || input < 0 || output < 0) {
      snackbar.error(
        `${what} not saved — rates must be zero or a positive number. Set it from Admin → AI & Tools → Budgets & Limits → Model Pricing.`
      );
      return;
    }
    // Cache rates are independently optional; an omitted one falls back to the input rate.
    if ([pr.cachedInput, pr.cacheCreation].some((v) => v !== '' && !(Number(v) >= 0))) {
      snackbar.error(
        `${what} not saved — cache rates must be zero or a positive number. Set it from Admin → AI & Tools → Budgets & Limits → Model Pricing.`
      );
      return;
    }

    // All three tier fields or none. A threshold without rates (or rates
    // without a threshold) stores a tier that never fires — it reads as
    // configured but bills every long prompt at the short rate.
    const tierFilled = [pr.threshold, pr.inputLong, pr.outputLong].filter((v) => v !== '').length;
    if (tierFilled !== 0 && tierFilled !== 3) {
      snackbar.error(`${what} not saved — long-context pricing needs a threshold and both long-context rates, or leave all three blank.`);
      return;
    }
    const threshold = Number(pr.threshold);
    const inputLong = Number(pr.inputLong);
    const outputLong = Number(pr.outputLong);
    if (tierFilled === 3 && (!Number.isFinite(threshold) || threshold <= 0 || !(inputLong >= 0) || !(outputLong >= 0))) {
      snackbar.error(`${what} not saved — the threshold must be a positive token count and long-context rates zero or above.`);
      return;
    }
    const price = {
      model_name: model.trim(),
      provider_name: provider,
      cost_per_million_input_tokens: input,
      cost_per_million_output_tokens: output,
    };
    if (declareImageSupport) {
      price.supports_image_input = true;
    }

    if (tierFilled === 3) {
      price.context_threshold_tokens = threshold;
      price.cost_per_million_input_tokens_long_ctx = inputLong;
      price.cost_per_million_output_tokens_long_ctx = outputLong;
    }
    if (pr.cachedInput !== '') price.cost_per_million_cached_input_tokens = Number(pr.cachedInput);
    if (pr.cacheCreation !== '') price.cost_per_million_cache_creation_tokens = Number(pr.cacheCreation);

    // Anything left blank is carried over from the model's existing price. The
    // upsert replaces the whole row, so a flat price over a tiered model (every
    // Gemini Pro) would null its threshold and bill long prompts at the short
    // rate — and the same replacement would drop a cache discount, billing every
    // cached token at full input rate.
    const carryTier = tierFilled !== 3;
    const carryCache = pr.cachedInput === '' || pr.cacheCreation === '';
    if (carryTier || carryCache) {
      try {
        const existing = await apiAskNudgebee.listModelPricing();
        // listModelPricing resolves with { data, errors } rather than rejecting,
        // so a failed fetch has to be turned into one. Left as-is, prices would
        // read as empty, the carry-forward would quietly no-op, and the upsert
        // would null the tier it exists to preserve — the exact silent data loss
        // this block guards against.
        if (existing.errors && existing.errors.length > 0) {
          throw new Error(existing.errors[0].message || 'could not read existing pricing');
        }
        const match = (existing.data.prices || [])
          .filter((p) => p.provider_name === provider && p.model_name === model.trim())
          // A tenant's own row wins over the built-in, as the server resolves.
          .sort((a, b) => Number(a.is_built_in) - Number(b.is_built_in))[0];
        if (match) {
          // The upsert replaces the whole row, so ceilings set from Model Pricing would be wiped. Built-in ones stay unpinned.
          if (!match.is_built_in) {
            if (typeof match.max_output_tokens === 'number') {
              price.max_output_tokens = match.max_output_tokens;
            }
            if (typeof match.max_context_tokens === 'number') {
              price.max_context_tokens = match.max_context_tokens;
            }
          }
          // Otherwise the 0/0 placeholder would replace the model's real rates.
          if (flagOnly) {
            price.cost_per_million_input_tokens = match.cost_per_million_input_tokens;
            price.cost_per_million_output_tokens = match.cost_per_million_output_tokens;
          }
          if (carryTier && match.context_threshold_tokens) {
            price.context_threshold_tokens = match.context_threshold_tokens;
            price.cost_per_million_input_tokens_long_ctx = match.cost_per_million_input_tokens_long_ctx;
            price.cost_per_million_output_tokens_long_ctx = match.cost_per_million_output_tokens_long_ctx;
          }
          if (pr.cachedInput === '' && match.cost_per_million_cached_input_tokens != null) {
            price.cost_per_million_cached_input_tokens = match.cost_per_million_cached_input_tokens;
          }
          if (pr.cacheCreation === '' && match.cost_per_million_cache_creation_tokens != null) {
            price.cost_per_million_cache_creation_tokens = match.cost_per_million_cache_creation_tokens;
          }
        }
      } catch (err) {
        // Losing an existing tier or cache rate silently is worse than not pricing at all.
        console.error('could not read existing pricing', err);
        snackbar.error(`Provider saved, but ${what.toLowerCase()} was skipped — set it from Admin → AI & Tools → Budgets & Limits → Model Pricing.`);
        return;
      }
    }

    const res = await apiAskNudgebee.upsertModelPricing([price]);
    if (res?.errors?.length) {
      snackbar.error(`Provider saved, but ${what.toLowerCase()} was not: ${res.errors[0]?.message || 'unknown error'}`);
    }
  };

  const savePriceIfProvided = async () => {
    await savePrice({ provider, model, price, what: 'Pricing' });
    for (const scope of FALLBACK_SCOPES) {
      const f = fallbackCfg[scope];
      if (f.mode === 'new' && f.new.provider) {
        await savePrice({ ...f.new, what: scope ? `${TIER_LABELS[scope]} fallback pricing` : 'Fallback pricing' });
      }
    }
  };

  const checkDefaults = (td, ad) =>
    apiIntegrations.checkLLMDefaults({
      op: 'save',
      integration_id: isEdit ? editData.id : '',
      account_ids: selectedAccountIds,
      llm_tenant_default: td,
      ...(selectedAccountIds.length > 0 && { llm_account_default: ad }),
    });

  // handleSave asks the backend what this save does to each account and shows
  // at most one popup before saving. skipFirstPrompt is set once the user has
  // answered the "no tenant default yet" popup, so it is not asked twice.
  const handleSave = async (td = tenantDefault, ad = accountDefault, skipFirstPrompt = false) => {
    if (!canSubmit) {
      return;
    }
    setCheckingDefaults(true);
    let report;
    try {
      report = await checkDefaults(td, ad);
    } catch (err) {
      snackbar.error(err?.message || 'Could not check the LLM defaults');
      return;
    } finally {
      setCheckingDefaults(false);
    }
    if (!openRef.current) {
      // Closed while the check was in flight — don't show a popup or save.
      return;
    }
    if (!report) {
      snackbar.error('Could not check the LLM defaults');
      return;
    }
    if ((report.blocked || []).length > 0) {
      setDefaultsPrompt({ kind: 'blocked', report, td, ad });
      return;
    }
    if (!skipFirstPrompt && !report.tenant_default && !td) {
      // No tenant default yet: offer it, ticked when there is no platform LLM to fall back to.
      setDefaultsPrompt({ kind: 'first', report, td: !report.env_configured, ad, askAccountDefault: selectedAccountIds.length > 0 && !ad });
      return;
    }
    if (needsLLMDefaultsConfirm(report)) {
      setDefaultsPrompt({ kind: 'confirm', report, td, ad });
      return;
    }
    await performSave(td, ad);
  };

  const performSave = async (td, ad) => {
    setSaving(true);
    try {
      const payload = {
        ...(isEdit && editData?.id && { integration_id: editData.id }),
        integration_name: 'llm',
        integration_config_name: configName.trim(),
        account_ids: selectedAccountIds,
        source: editData?.source || 'user',
        integration_config_values: buildConfigValues(),
        llm_tenant_default: td,
        ...(selectedAccountIds.length > 0 && { llm_account_default: ad }),
      };
      const response = await apiIntegrations.addIntegrations(payload);
      // GraphQL errors are returned at response.data.errors (axios wraps the
      // HTTP body in response.data; the body itself has the GraphQL-spec
      // `data` and `errors` keys). The previous check looked at
      // response.errors which is always undefined, so every backend error —
      // including useful validation messages like
      // "account 'X' already has a 'llm' integration" — surfaced as the
      // generic "Failed to save LLM Provider" toast.
      const gqlErrors = response?.data?.errors;
      if (Array.isArray(gqlErrors) && gqlErrors.length > 0) {
        // eslint-disable-next-line no-console
        console.error('AddLLMConfigModal: save error', response);
        snackbar.error(gqlErrors[0]?.message || 'Failed to save LLM Provider');
        return;
      }
      const configs = response?.data?.data?.integrations_create_config?.configs || [];
      if (configs.length === 0) {
        // eslint-disable-next-line no-console
        console.error('AddLLMConfigModal: save returned empty configs', response);
        snackbar.error('Failed to save LLM Provider');
        return;
      }
      snackbar.success(isEdit ? 'LLM Provider updated' : 'LLM Provider added');
      await savePriceIfProvided();
      if (onSaved) {
        onSaved();
      }
      onClose();
    } catch (err) {
      // eslint-disable-next-line no-console
      console.error('AddLLMConfigModal: save threw', err);
      snackbar.error('Failed to save LLM configuration');
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal
      open={open}
      onClose={onClose}
      title={isEdit ? 'Edit LLM Provider' : 'Add LLM Provider'}
      subtitle={getIntegrationDescription('LLM')}
      width='md'
    >
      <Box>
        {/* ---------- Global section ---------- */}
        <Stack spacing='var(--ds-space-4)'>
          <Select
            multiple
            size='sm'
            loading={accountsLoading}
            options={accounts.map((a) => ({ value: a.id, label: a.name || a.id, group: a.cloud_provider || 'Other' }))}
            grouped
            groupIcon={renderAccountGroupIcon}
            value={selectedAccountIds}
            onChange={(ids) => {
              setSelectedAccountIds(ids);
              if (ids.length === 0) {
                setAccountDefault(false);
              }
            }}
            label='Accounts'
            help={
              selectedAccountIds.length === 0
                ? 'No accounts selected: every account in the organisation can use this config.'
                : 'Only the selected accounts can use this config.'
            }
          />

          <Checkbox
            id='llm-config-tenant-default'
            size='sm'
            checked={tenantDefault}
            onChange={setTenantDefault}
            label='Use as the organisation default'
            description="Accounts that don't have their own default use this config. Only one config can be the organisation default."
          />

          {selectedAccountIds.length > 0 && (
            <Checkbox
              id='llm-config-account-default'
              size='sm'
              checked={accountDefault}
              onChange={setAccountDefault}
              label='Use as the default for the selected accounts'
              description='The selected accounts use this config even if the organisation default is different. Each account has only one default.'
            />
          )}

          <Input
            label='Integration Config Name'
            size='sm'
            value={configName}
            onChange={setConfigName}
            help='Unique name to identify this integration configuration.'
            required
          />

          <Select
            label='LLM Provider'
            size='sm'
            value={provider}
            onChange={handleProviderChange}
            options={PROVIDERS}
            help='Name of the LLM provider. Changing it clears the model and credential fields.'
            required
          />

          <Input
            label='LLM Model Name'
            size='sm'
            value={model}
            onChange={setConnField(setModel)}
            onBlur={trimOnBlur(model, setModel)}
            error={errors.model}
            help={provider === 'azure' ? AZURE_MODEL_HELP : 'Name of the primary model (e.g., gpt-5.5, claude-sonnet-5-5, gemini-3-flash-preview).'}
            required
          />

          {legacyFallbacksPresent[''] && (
            <Input
              label='Additional fallback models (legacy)'
              size='sm'
              value={fallbacks}
              onChange={setConnField(setFallbacks)}
              onBlur={trimOnBlur(fallbacks, setFallbacks)}
              error={errors.fallbacks}
              data-testid='llm-legacy-fallbacks'
              help='Same-provider models tried in order with the primary’s credentials, before the fallback model below. Kept for this existing configuration; clear it to stop using it.'
            />
          )}

          {/* Provider-specific credentials — visibility driven by selected provider */}
          {provider === 'custom' && <CustomProviderBanner />}
          {showsOAuthOption && (
            <Select
              label='Authentication'
              size='sm'
              value={authType}
              onChange={setConnField(setAuthType)}
              options={AUTH_TYPE_OPTIONS}
              help={NOTES.authType(provider)}
            />
          )}
          {showsApiKey && !oauthSelected && (
            <SecretInput
              label='API Key'
              value={apiKey}
              onChange={setConnField(setApiKey)}
              onBlur={trimOnBlur(apiKey, setApiKey)}
              isConfigured={secretsConfigured.llm_provider_api_key}
              helperText={NOTES.apiKey}
              required
            />
          )}
          {oauthSelected && (
            <>
              <Input
                label='OAuth2 Token URL'
                size='sm'
                value={oauthTokenUrl}
                onChange={setConnField(setOauthTokenUrl)}
                onBlur={trimOnBlur(oauthTokenUrl, setOauthTokenUrl)}
                error={errors.oauthTokenUrl}
                placeholder={NOTES.oauthTokenUrlPlaceholder(provider)}
                help={NOTES.oauthTokenUrl(provider)}
                required
              />
              <Input
                label='OAuth2 Client ID'
                size='sm'
                value={oauthClientId}
                onChange={setConnField(setOauthClientId)}
                onBlur={trimOnBlur(oauthClientId, setOauthClientId)}
                help={NOTES.oauthClientId}
                required
              />
              <SecretInput
                label='OAuth2 Client Secret'
                value={oauthClientSecret}
                onChange={setConnField(setOauthClientSecret)}
                onBlur={trimOnBlur(oauthClientSecret, setOauthClientSecret)}
                isConfigured={secretsConfigured.llm_oauth_client_secret}
                helperText={NOTES.oauthClientSecret}
                required
              />
              <Input
                label='OAuth2 Scope'
                size='sm'
                value={oauthScope}
                onChange={setConnField(setOauthScope)}
                onBlur={trimOnBlur(oauthScope, setOauthScope)}
                placeholder={NOTES.oauthScopePlaceholder(provider)}
                help={NOTES.oauthScope(provider)}
              />
            </>
          )}
          {showsApiEndpoint && (
            <Input
              label='API Endpoint'
              size='sm'
              value={apiEndpoint}
              onChange={setConnField(setApiEndpoint)}
              onBlur={trimOnBlur(apiEndpoint, setApiEndpoint)}
              help={NOTES.apiEndpoint(provider)}
              required={['azure', 'sagemaker', 'huggingface', 'custom'].includes(provider)}
            />
          )}
          {showsRegion && (
            <Input
              label='Region'
              size='sm'
              value={region}
              onChange={setConnField(setRegion)}
              onBlur={trimOnBlur(region, setRegion)}
              help={NOTES.region}
              required
            />
          )}
          {showsBedrockKeys && (
            <>
              <SecretInput
                label='AWS Access Key *'
                value={accessKey}
                onChange={setConnField(setAccessKey)}
                onBlur={trimOnBlur(accessKey, setAccessKey)}
                isConfigured={secretsConfigured.llm_provider_access_key}
                helperText={NOTES.accessKey}
                required
              />
              <SecretInput
                label='AWS Secret Key *'
                value={secretKey}
                onChange={setConnField(setSecretKey)}
                onBlur={trimOnBlur(secretKey, setSecretKey)}
                isConfigured={secretsConfigured.llm_provider_secret_key}
                helperText={NOTES.secretKey}
                required
              />
            </>
          )}
          {showsApiType && provider === 'custom' && (
            <Select
              label='API Type'
              size='sm'
              value={apiType}
              onChange={setConnField(setApiType)}
              options={API_TYPE_OPTIONS}
              placeholder='Default (OpenAI-style)'
              help={NOTES.apiTypeCustom}
            />
          )}
          {showsApiType && provider !== 'custom' && (
            <Input label='API Type' size='sm' value={apiType} onChange={setConnField(setApiType)} help={NOTES.apiType} />
          )}
          {provider === 'azure' && (
            <Select
              label='API Style'
              size='sm'
              value={apiStyle}
              onChange={setConnField(setApiStyle)}
              options={AZURE_API_STYLE_OPTIONS}
              help={NOTES.apiStyle}
            />
          )}
          {showsApiVersion && (
            <Input
              label='API Version'
              size='sm'
              value={apiVersion}
              onChange={setConnField(setApiVersion)}
              help={NOTES.apiVersion(provider)}
              required={provider === 'azure'}
            />
          )}
          {azureShapedCustom && (
            <Input label='Deployment Name' size='sm' value={deploymentName} onChange={setConnField(setDeploymentName)} help={NOTES.deploymentName} />
          )}
          {showsOAuthOption && (
            <Input
              label='Extra request headers (JSON)'
              size='sm'
              type='textarea'
              rows={3}
              value={extraHeaders}
              onChange={setConnField(setExtraHeaders)}
              onBlur={trimOnBlur(extraHeaders, setExtraHeaders)}
              error={errors.extraHeaders}
              placeholder='{"projectId": "abc-123"}'
              help={NOTES.extraHeaders}
            />
          )}
          {showsAdapter && (
            <>
              <Input label='Adapter ID' size='sm' value={adapterId} onChange={setAdapterId} help='Adapter ID for a fine-tuned model. Optional.' />
              <Input
                label='Require Adapter ID'
                size='sm'
                value={requireAdapterId}
                onChange={setRequireAdapterId}
                help='Whether an adapter ID is required.'
              />
            </>
          )}
          {(canPrice || showsContextSize(provider)) && (
            <Box>
              <AdvancedOptionsToggle
                open={showAdvanced}
                onToggle={() => setShowAdvanced((v) => !v)}
                controls='llm-advanced-options'
                summary={NOTES.advanced(canPrice, provider)}
              />
              {showAdvanced && (
                <Stack id='llm-advanced-options' spacing='var(--ds-space-2)' sx={{ mt: 'var(--ds-space-2)' }}>
                  {showsDisableThinking(provider) && (
                    <Checkbox
                      id='llm-config-disable-thinking'
                      size='sm'
                      checked={disableThinking}
                      onChange={setDisableThinking}
                      label='Turn off model reasoning'
                      description={NOTES.disableThinking}
                    />
                  )}
                  {canPrice && (
                    <PricingFields
                      idPrefix='llm-config'
                      provider={provider}
                      price={price}
                      recordedImageSupport={recordedImageSupport}
                      onChange={(field, value) => setPrice((prev) => ({ ...prev, [field]: value }))}
                    />
                  )}
                  {showsContextSize(provider) && (
                    <Input
                      label='Model context window (tokens)'
                      size='sm'
                      type='number'
                      inputMode='numeric'
                      value={contextSize}
                      onChange={setContextSize}
                      onBlur={trimOnBlur(contextSize, setContextSize)}
                      help={NOTES.contextSize}
                    />
                  )}
                </Stack>
              )}
            </Box>
          )}
        </Stack>

        <Divider />

        {/* ---------- Fallback model ---------- */}
        <Typography variant='subtitle2' sx={{ fontWeight: 'var(--ds-font-weight-semibold)', mb: 'var(--ds-space-2)' }}>
          Fallback model
        </Typography>
        <Typography variant='caption' sx={{ display: 'block', mb: 'var(--ds-space-3)', color: 'var(--ds-gray-500)' }}>
          Used when the primary model fails (quota, outage, timeouts). It runs with its own provider and credentials — pick a model you have already
          configured, or configure a new one.
        </Typography>
        <Box sx={{ mb: 'var(--ds-space-4)' }}>{renderFallbackEditor('')}</Box>

        <Divider />

        {/* ---------- Categories ---------- */}
        <Typography variant='subtitle2' sx={{ fontWeight: 'var(--ds-font-weight-semibold)', mb: 'var(--ds-space-2)' }}>
          Categories
        </Typography>
        <Typography variant='caption' sx={{ display: 'block', mb: 'var(--ds-space-3)', color: 'var(--ds-gray-500)' }}>
          Per-category overrides. Leave Provider as <strong>Inherit</strong> to use the global setting above; pick a different provider to route this
          category to a separate LLM.
        </Typography>
        <Stack spacing='var(--ds-space-3)' sx={{ mb: 'var(--ds-space-4)' }}>
          {TIER_KEYS.map((tierKey) => {
            const t = tiers[tierKey];
            const overrideProvider = t.provider || '';
            const shape = providerFieldShape(overrideProvider);
            const tierExample = (PROVIDER_EXAMPLES[overrideProvider || provider] || {})[tierKey] || providerExample[tierKey];
            // Auto-open the override pane whenever a cred or half-set error
            // exists, so the user can SEE what's wrong even if they closed it.
            const overridePaneOpen = t.providerOverrideOpen || !!errors.tierCreds[tierKey] || !!errors.tierProviderModel[tierKey];
            return (
              <Box
                key={tierKey}
                sx={{
                  border: '1px solid',
                  borderColor: 'var(--ds-gray-300)',
                  borderRadius: 'var(--ds-radius-sm)',
                  p: 'var(--ds-space-3)',
                }}
              >
                <Tooltip title={TIER_HINTS[tierKey]} placement='top'>
                  <Box sx={{ fontWeight: 'var(--ds-font-weight-semibold)', mb: 'var(--ds-space-2)' }}>{TIER_LABELS[tierKey]}</Box>
                </Tooltip>
                <Stack spacing='var(--ds-space-2)'>
                  <Input
                    label='Model'
                    size='sm'
                    value={t.model}
                    placeholder={model || `e.g. ${tierExample}`}
                    onChange={(value) => updateTier(tierKey, 'model', value)}
                    help={overrideProvider === 'azure' ? AZURE_MODEL_HELP : undefined}
                    error={errors.tierModels[tierKey] || errors.tierProviderModel[tierKey]}
                  />
                  {legacyFallbacksPresent[tierKey] && (
                    <Input
                      label='Fallbacks (legacy)'
                      size='sm'
                      value={t.fallbacks}
                      placeholder='comma-separated'
                      onChange={(value) => updateTier(tierKey, 'fallbacks', value)}
                      error={errors.tierFallbacks[tierKey]}
                      help='Same-provider models tried in order before this category’s fallback model. Clear it to stop using it.'
                    />
                  )}
                  <Box>
                    <Typography
                      variant='caption'
                      sx={{ display: 'block', mb: 'var(--ds-space-1)', color: 'var(--ds-gray-700)', fontWeight: 'var(--ds-font-weight-semibold)' }}
                    >
                      Fallback model
                    </Typography>
                    <Typography variant='caption' sx={{ display: 'block', mb: 'var(--ds-space-2)', color: 'var(--ds-gray-500)' }}>
                      Optional. Replaces the fallback model above for {TIER_LABELS[tierKey].toLowerCase()} calls; leave as No fallback to use that
                      one.
                    </Typography>
                    {renderFallbackEditor(tierKey)}
                  </Box>
                  {showsContextSize(t.provider || provider) && (
                    <Input
                      label='Context window (tokens)'
                      size='sm'
                      type='number'
                      inputMode='numeric'
                      value={t.contextSize}
                      placeholder={contextSize || "inherits model's default"}
                      onChange={(value) => updateTier(tierKey, 'contextSize', value)}
                      help="This model's total input+output window. Optional — blank uses the model's built-in default."
                    />
                  )}
                  {!overridePaneOpen ? (
                    <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 'var(--ds-space-2)' }}>
                      <Typography variant='caption' sx={{ color: 'var(--ds-gray-500)' }}>
                        Provider, credentials inherit from global ({provider || 'set global provider above'}).
                      </Typography>
                      <Button
                        tone='ghost'
                        size='sm'
                        onClick={() => updateTier(tierKey, 'providerOverrideOpen', true)}
                        data-testid={`tier-override-open-${tierKey}`}
                      >
                        + Override provider
                      </Button>
                    </Box>
                  ) : (
                    <>
                      <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', mt: 'var(--ds-space-2)' }}>
                        <Typography variant='caption' sx={{ color: 'var(--ds-gray-700)', fontWeight: 'var(--ds-font-weight-semibold)' }}>
                          Override
                        </Typography>
                        <Button tone='ghost' size='sm' onClick={() => revertTierOverride(tierKey)} data-testid={`tier-override-revert-${tierKey}`}>
                          × Revert to inherit
                        </Button>
                      </Box>
                      <Select
                        size='sm'
                        label='Provider'
                        value={t.provider || INHERIT_SENTINEL}
                        onChange={(value) => updateTier(tierKey, 'provider', value === INHERIT_SENTINEL ? '' : value)}
                        options={[
                          { value: INHERIT_SENTINEL, label: provider ? `Inherit (${provider}, from global)` : 'Inherit (set global provider first)' },
                          ...PROVIDERS.map((p) => ({ value: p, label: p })),
                        ]}
                      />
                      {overrideProvider && errors.tierCreds[tierKey] && (
                        <Box sx={{ color: 'var(--ds-red-600)', fontSize: 'var(--ds-text-caption)' }}>✗ {errors.tierCreds[tierKey]}</Box>
                      )}
                      {overrideProvider && shape.showsApiKey && (
                        <SecretInput
                          label='API Key'
                          value={t.apiKey}
                          onChange={(value) => updateTier(tierKey, 'apiKey', value)}
                          isConfigured={secretsConfigured[`llm_tier_api_key_${tierKey}`]}
                        />
                      )}
                      {overrideProvider && shape.showsApiEndpoint && (
                        <Input label='API Endpoint' size='sm' value={t.apiEndpoint} onChange={(value) => updateTier(tierKey, 'apiEndpoint', value)} />
                      )}
                      {overrideProvider && shape.showsApiStyle && (
                        <Select
                          label='API Style'
                          size='sm'
                          value={t.apiStyle}
                          onChange={(value) => updateTier(tierKey, 'apiStyle', value)}
                          options={AZURE_API_STYLE_OPTIONS}
                        />
                      )}
                      {overrideProvider && rowNeedsApiVersion(t) && (
                        <Input
                          label='API Version'
                          size='sm'
                          required
                          value={t.apiVersion}
                          onChange={(value) => updateTier(tierKey, 'apiVersion', value)}
                        />
                      )}
                      {overrideProvider && shape.showsRegion && (
                        <Input label='Region' size='sm' value={t.region} onChange={(value) => updateTier(tierKey, 'region', value)} />
                      )}
                      {overrideProvider && shape.showsBedrockKeys && (
                        <>
                          <SecretInput
                            label='AWS Access Key'
                            value={t.accessKey}
                            onChange={(value) => updateTier(tierKey, 'accessKey', value)}
                            isConfigured={secretsConfigured[`llm_tier_access_key_${tierKey}`]}
                          />
                          <SecretInput
                            label='AWS Secret Key'
                            value={t.secretKey}
                            onChange={(value) => updateTier(tierKey, 'secretKey', value)}
                            isConfigured={secretsConfigured[`llm_tier_secret_key_${tierKey}`]}
                          />
                        </>
                      )}
                      {shape.showsApiType && (
                        <Input label='API Type' size='sm' value={t.apiType} onChange={(value) => updateTier(tierKey, 'apiType', value)} />
                      )}
                    </>
                  )}
                </Stack>
              </Box>
            );
          })}
        </Stack>

        <Divider />

        {/* ---------- Decision models ---------- */}
        <Box sx={{ mb: 'var(--ds-space-4)' }}>
          <DecisionModelSection
            state={decisionCfg}
            errors={decisionErrors}
            apiKeyConfigured={!!secretsConfigured.llm_tier_api_key_decision}
            onChange={(field, value) => setDecisionCfg((prev) => ({ ...prev, [field]: value }))}
            onProviderChange={(provider) => setDecisionCfg((prev) => decisionProviderChange(prev, provider))}
            renderSecretInput={(props) => <SecretInput {...props} />}
          />
        </Box>

        <Divider />

        {/* ---------- Agent Overrides ---------- */}
        <Typography variant='subtitle2' sx={{ fontWeight: 'var(--ds-font-weight-semibold)', mb: 'var(--ds-space-2)' }}>
          Agent Overrides
        </Typography>
        <Typography variant='caption' sx={{ display: 'block', mb: 'var(--ds-space-3)', color: 'var(--ds-gray-500)' }}>
          For specific agents that need a different model — or a different provider — than their category default. Agent overrides take precedence
          over category settings.
        </Typography>

        {agentRows.length === 0 ? (
          <Box
            sx={{
              p: 'var(--ds-space-4)',
              textAlign: 'center',
              border: '1px dashed',
              borderColor: 'var(--ds-gray-300)',
              borderRadius: 'var(--ds-radius-sm)',
              mb: 'var(--ds-space-4)',
              color: 'var(--ds-gray-500)',
              fontSize: 'var(--ds-text-body)',
            }}
          >
            No agent overrides configured.
          </Box>
        ) : (
          <>
            {(agentRows.length > 3 || agentFilter) && (
              <Box sx={{ mb: 'var(--ds-space-3)' }}>
                <Input size='sm' placeholder='Filter agents…' value={agentFilter} onChange={setAgentFilter} />
              </Box>
            )}
            <Stack spacing='var(--ds-space-2)' sx={{ mb: 'var(--ds-space-4)' }}>
              {agentRows.map((row, idx) => {
                if (agentFilter && row.agent && !row.agent.toLowerCase().includes(agentFilter.toLowerCase())) {
                  return null;
                }
                const overrideProvider = row.provider || '';
                const shape = providerFieldShape(overrideProvider);
                const providerLabel = row.provider || (provider ? `Inherit (${provider})` : 'Inherit');
                const collapsed = row.collapsed && row.agent && row.model;
                // Auto-open the override pane on any cred or half-set error so
                // the user sees what's wrong even when they closed the section.
                const agentOverridePaneOpen = row.providerOverrideOpen || !!errors.agentRows[idx]?.creds || !!errors.agentRows[idx]?.providerModel;
                return (
                  <Box
                    key={`agent-row-${idx}`}
                    sx={{
                      border: '1px solid',
                      borderColor: 'var(--ds-gray-300)',
                      borderRadius: 'var(--ds-radius-sm)',
                      p: 'var(--ds-space-3)',
                    }}
                  >
                    {collapsed ? (
                      <Box
                        role='button'
                        tabIndex={0}
                        sx={{
                          display: 'flex',
                          alignItems: 'center',
                          gap: 'var(--ds-space-3)',
                          cursor: 'pointer',
                        }}
                        onClick={() => updateAgentRow(idx, 'collapsed', false)}
                        data-testid={`agent-row-expand-${idx}`}
                      >
                        <Box sx={{ fontWeight: 'var(--ds-font-weight-semibold)', flex: '0 0 auto' }}>{row.agent}</Box>
                        <Box sx={{ color: 'var(--ds-gray-500)', fontSize: 'var(--ds-text-body)', flex: 1 }}>
                          {providerLabel} · {row.model}
                        </Box>
                        <Button
                          tone='ghost'
                          size='sm'
                          icon={<ExpandMoreIcon />}
                          onClick={(e) => {
                            e.stopPropagation();
                            updateAgentRow(idx, 'collapsed', false);
                          }}
                          aria-label='Expand'
                        />
                        <Button
                          tone='ghost'
                          size='sm'
                          icon={<SafeIcon src={DeleteIconRed} alt='delete' width={14} height={14} />}
                          onClick={(e) => {
                            e.stopPropagation();
                            removeAgentRow(idx);
                          }}
                          data-testid={`remove-agent-row-${idx}`}
                          aria-label='Remove row'
                        />
                      </Box>
                    ) : (
                      <Stack spacing='var(--ds-space-2)'>
                        <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
                          <Box sx={{ flex: 1 }}>
                            <Select
                              size='sm'
                              label='Agent'
                              value={row.agent}
                              onChange={(value) => updateAgentRow(idx, 'agent', value)}
                              disabled={agentsLoading}
                              placeholder={agentsLoading ? '(loading agents…)' : '(select agent)'}
                              options={knownAgents.map((a) => ({
                                value: a.key,
                                label: a.label,
                                disabled: a.key !== row.agent && usedAgents.has(a.key),
                              }))}
                            />
                          </Box>
                          {row.agent && row.model && (
                            <Button
                              tone='ghost'
                              size='sm'
                              icon={<ExpandLessIcon />}
                              onClick={() => updateAgentRow(idx, 'collapsed', true)}
                              aria-label='Collapse'
                            />
                          )}
                          <Button
                            tone='ghost'
                            size='sm'
                            icon={<SafeIcon src={DeleteIconRed} alt='delete' width={14} height={14} />}
                            onClick={() => removeAgentRow(idx)}
                            data-testid={`remove-agent-row-${idx}`}
                            aria-label='Remove row'
                          />
                        </Box>
                        <Input
                          label='Model'
                          size='sm'
                          value={row.model}
                          placeholder={`e.g. ${providerExample.reasoning}`}
                          onChange={(value) => updateAgentRow(idx, 'model', value)}
                          help={overrideProvider === 'azure' ? AZURE_MODEL_HELP : undefined}
                          error={errors.agentRows[idx]?.model || errors.agentRows[idx]?.providerModel}
                        />
                        <Input
                          label='Fallbacks'
                          size='sm'
                          value={row.fallbacks}
                          placeholder='comma-separated'
                          onChange={(value) => updateAgentRow(idx, 'fallbacks', value)}
                          error={errors.agentRows[idx]?.fallbacks}
                        />
                        {showsContextSize(row.provider || provider) && (
                          <Input
                            label='Context window (tokens)'
                            size='sm'
                            type='number'
                            inputMode='numeric'
                            value={row.contextSize}
                            placeholder={contextSize || "inherits model's default"}
                            onChange={(value) => updateAgentRow(idx, 'contextSize', value)}
                            help="This model's total input+output window. Optional — blank uses the model's built-in default."
                          />
                        )}
                        {!agentOverridePaneOpen ? (
                          <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 'var(--ds-space-2)' }}>
                            <Typography variant='caption' sx={{ color: 'var(--ds-gray-500)' }}>
                              Provider, credentials inherit from global ({provider || 'set global provider above'}).
                            </Typography>
                            <Button
                              tone='ghost'
                              size='sm'
                              onClick={() => updateAgentRow(idx, 'providerOverrideOpen', true)}
                              data-testid={`agent-override-open-${idx}`}
                            >
                              + Override provider
                            </Button>
                          </Box>
                        ) : (
                          <>
                            <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', mt: 'var(--ds-space-2)' }}>
                              <Typography variant='caption' sx={{ color: 'var(--ds-gray-700)', fontWeight: 'var(--ds-font-weight-semibold)' }}>
                                Override
                              </Typography>
                              <Button tone='ghost' size='sm' onClick={() => revertAgentOverride(idx)} data-testid={`agent-override-revert-${idx}`}>
                                × Revert to inherit
                              </Button>
                            </Box>
                            <Select
                              size='sm'
                              label='Provider'
                              value={row.provider || INHERIT_SENTINEL}
                              onChange={(value) => updateAgentRow(idx, 'provider', value === INHERIT_SENTINEL ? '' : value)}
                              options={[
                                {
                                  value: INHERIT_SENTINEL,
                                  label: provider ? `Inherit (${provider}, from global)` : 'Inherit (set global provider first)',
                                },
                                ...PROVIDERS.map((p) => ({ value: p, label: p })),
                              ]}
                            />
                            {overrideProvider && errors.agentRows[idx]?.creds && (
                              <Box sx={{ color: 'var(--ds-red-600)', fontSize: 'var(--ds-text-caption)' }}>✗ {errors.agentRows[idx].creds}</Box>
                            )}
                            {overrideProvider && shape.showsApiKey && (
                              <SecretInput
                                label='API Key'
                                value={row.apiKey}
                                onChange={(value) => updateAgentRow(idx, 'apiKey', value)}
                                isConfigured={secretsConfigured[`llm_provider_api_key_${row.agent}`]}
                              />
                            )}
                            {overrideProvider && shape.showsApiEndpoint && (
                              <Input
                                label='API Endpoint'
                                size='sm'
                                value={row.apiEndpoint}
                                onChange={(value) => updateAgentRow(idx, 'apiEndpoint', value)}
                              />
                            )}
                            {overrideProvider && shape.showsApiStyle && (
                              <Select
                                label='API Style'
                                size='sm'
                                value={row.apiStyle}
                                onChange={(value) => updateAgentRow(idx, 'apiStyle', value)}
                                options={AZURE_API_STYLE_OPTIONS}
                              />
                            )}
                            {overrideProvider && rowNeedsApiVersion(row) && (
                              <Input
                                label='API Version'
                                size='sm'
                                required
                                value={row.apiVersion}
                                onChange={(value) => updateAgentRow(idx, 'apiVersion', value)}
                              />
                            )}
                            {overrideProvider && shape.showsRegion && (
                              <Input label='Region' size='sm' value={row.region} onChange={(value) => updateAgentRow(idx, 'region', value)} />
                            )}
                            {overrideProvider && shape.showsBedrockKeys && (
                              <>
                                <SecretInput
                                  label='AWS Access Key'
                                  value={row.accessKey}
                                  onChange={(value) => updateAgentRow(idx, 'accessKey', value)}
                                  isConfigured={secretsConfigured[`llm_provider_access_key_${row.agent}`]}
                                />
                                <SecretInput
                                  label='AWS Secret Key'
                                  value={row.secretKey}
                                  onChange={(value) => updateAgentRow(idx, 'secretKey', value)}
                                  isConfigured={secretsConfigured[`llm_provider_secret_key_${row.agent}`]}
                                />
                              </>
                            )}
                            {overrideProvider && shape.showsApiType && (
                              <Input label='API Type' size='sm' value={row.apiType} onChange={(value) => updateAgentRow(idx, 'apiType', value)} />
                            )}
                          </>
                        )}
                      </Stack>
                    )}
                  </Box>
                );
              })}
            </Stack>
          </>
        )}

        <Button id='add-agent-override-row-btn' tone='secondary' size='md' onClick={addAgentRow}>
          + Add agent override
        </Button>

        {/* ---------- Footer ---------- */}
        {/*
          Layout matches the reference integration modals (PagerDuty / ServiceNow):
          right-aligned button group [Cancel] [Test Connection] [Save]. A small
          inline status indicator sits to the left, showing the testStatus state
          so the user can see at a glance why Save is or isn't enabled.

          Save is gated on testStatus === 'passed' (see canSubmit above). The
          gate is bootstrapped to 'passed' on edit of a CONNECTED integration so
          label-only edits don't force a re-test; any conn-field edit drops it
          back to 'idle' via setConnField.
        */}
        <Box sx={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 'var(--ds-space-4)', mt: 'var(--ds-space-5)' }}>
          <Box sx={{ flex: 1, minHeight: ds.space.mul(2, 3), fontSize: 'var(--ds-text-body)', color: 'var(--ds-gray-500)' }}>
            {hasAnyError && (
              <Box component='span' sx={{ color: 'var(--ds-red-600)', fontWeight: 'var(--ds-font-weight-semibold)' }}>
                ✗ Please fix the highlighted errors above to enable Test Connection.
              </Box>
            )}
            {!hasAnyError && testStatus === 'passed' && (
              <Box component='span' sx={{ color: 'var(--ds-green-600)', fontWeight: 'var(--ds-font-weight-semibold)' }}>
                ✓ Connection verified — Save is enabled
              </Box>
            )}
            {!hasAnyError && testStatus === 'failed' && (
              // whiteSpace: 'pre-line' so the multi-line `\n  - ` bullets
              // built by buildAggregateProbeError in api-server render as
              // separate lines instead of collapsing to a single run-on
              // string. The aggregate-error work in the backend is wasted
              // without this — multiple failures would otherwise be
              // unreadable.
              <Box
                component='span'
                sx={{ color: 'var(--ds-red-600)', fontWeight: 'var(--ds-font-weight-semibold)', whiteSpace: 'pre-line', display: 'block' }}
              >
                ✗ {testMessage || 'Connection test failed — fix the configuration and re-test'}
              </Box>
            )}
            {!hasAnyError && testStatus === 'idle' && formComplete && <Box component='span'>Run Test Connection before saving.</Box>}
            {!hasAnyError && testStatus === 'pending' && <Box component='span'>Testing connection…</Box>}
          </Box>
          <Box sx={{ display: 'flex', gap: 'var(--ds-space-2)' }}>
            <Button id='add-llm-config-cancel-btn' tone='secondary' size='md' onClick={onClose} disabled={saving}>
              Cancel
            </Button>
            <Button
              id='add-llm-config-test-btn'
              tone='secondary'
              size='md'
              onClick={handleTest}
              disabled={!canTest || saving || testing}
              loading={testing}
            >
              {testing ? 'Testing…' : 'Test Connection'}
            </Button>
            <Button
              id='add-llm-config-save-btn'
              tone='primary'
              size='md'
              onClick={() => handleSave()}
              disabled={!canSubmit || saving || testing || checkingDefaults}
              loading={saving || checkingDefaults}
            >
              {saving ? 'Saving…' : checkingDefaults ? 'Checking…' : isEdit ? 'Save' : 'Add LLM Provider'}
            </Button>
          </Box>
        </Box>
      </Box>
      {accountsLoading && (
        <Box sx={{ position: 'absolute', top: ds.space[2], right: ds.space.mul(2, 7) }}>
          <CircularProgress size={16} />
        </Box>
      )}
      {defaultsPrompt && (
        <Modal
          width='sm'
          open
          onClose={() => setDefaultsPrompt(null)}
          title={
            defaultsPrompt.kind === 'blocked'
              ? 'Accounts would have no LLM'
              : defaultsPrompt.kind === 'first'
              ? defaultsPrompt.report.env_configured
                ? 'Make this the organisation default?'
                : 'Your organisation has no default LLM'
              : 'Save and change defaults?'
          }
          actionButtons={
            defaultsPrompt.kind === 'blocked' ? (
              <Button id='llm-defaults-prompt-ok-btn' tone='secondary' size='md' onClick={() => setDefaultsPrompt(null)}>
                Back
              </Button>
            ) : (
              <>
                <Button id='llm-defaults-prompt-back-btn' tone='secondary' size='md' onClick={() => setDefaultsPrompt(null)} disabled={saving}>
                  Back
                </Button>
                <Button
                  id='llm-defaults-prompt-save-btn'
                  tone='primary'
                  size='md'
                  loading={saving || checkingDefaults}
                  onClick={() => {
                    const { kind, td, ad } = defaultsPrompt;
                    setDefaultsPrompt(null);
                    setTenantDefault(td);
                    setAccountDefault(ad);
                    if (kind === 'first') {
                      handleSave(td, ad, true);
                    } else {
                      performSave(td, ad);
                    }
                  }}
                >
                  Save
                </Button>
              </>
            )
          }
        >
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
            {defaultsPrompt.kind === 'first' && (
              <>
                <Typography sx={{ fontSize: ds.text.body, color: ds.gray[700], lineHeight: 1.5 }}>
                  {defaultsPrompt.report.env_configured
                    ? `Accounts that don't have their own default currently use the LLM provided by ${getBrandTitle()}. Make this config the organisation default to switch them to it.`
                    : "Your organisation doesn't have a default LLM yet. Accounts that don't have their own default can't use AI features until you set one. You can make this config the default below."}
                </Typography>
                <Checkbox
                  id='llm-defaults-prompt-tenant-default'
                  size='sm'
                  checked={defaultsPrompt.td}
                  onChange={(v) => setDefaultsPrompt((p) => ({ ...p, td: v }))}
                  label='Use this config as the organisation default'
                />
                {defaultsPrompt.askAccountDefault && (
                  <Checkbox
                    id='llm-defaults-prompt-account-default'
                    size='sm'
                    checked={defaultsPrompt.ad}
                    onChange={(v) => setDefaultsPrompt((p) => ({ ...p, ad: v }))}
                    label='Use as the default for the selected accounts'
                  />
                )}
              </>
            )}
            <LLMDefaultsSummary report={defaultsPrompt.report} action='save' />
          </Box>
        </Modal>
      )}
    </Modal>
  );
};

AddLLMConfigModal.propTypes = {
  open: PropTypes.bool.isRequired,
  onClose: PropTypes.func.isRequired,
  editData: PropTypes.object,
  onSaved: PropTypes.func,
  // Used to scope the ai_list_agents fetch for the per-agent override dropdown.
  accountId: PropTypes.string,
};

export default AddLLMConfigModal;
