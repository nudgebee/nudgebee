import React from 'react';
import { Input } from '@ui/Input';
import { Select } from '@ui/Select';
import { Checkbox } from '@ui/Checkbox';
import { snakeToTitleCase } from '@utils/common';
import { buildProbeConfigValues, checkConditionMatch } from '@components/integrations/form/schemaForm';

/**
 * Schema-driven field rendering shared by the v2 LLM configuration forms (the
 * custom-provider stepper and the known-provider "add credentials" form). The
 * field set and its show/require rules come from integrations_get_schema via
 * schemaForm.js; this module turns one schema field into the right DS input and
 * builds the create/probe payload, so both forms render and save identically.
 */

// Friendlier labels for a few enum values that don't title-case cleanly.
export const ENUM_LABELS = {
  api_key: 'API key',
  oauth_client_credentials: 'OAuth2 (client credentials)',
};

export const labelFor = (key, field) => field?.display_name || snakeToTitleCase(key);

// Does a field apply to the current form values? Matches schemaForm's OR of
// show_when / required_when, but evaluated purely on the (default-seeded)
// values — WITHOUT schemaForm.shouldShowField's "hide when a dependency field
// is itself hidden" guard. That guard wrongly hides llm_provider_api_key for a
// known provider like anthropic: the key's required_when depends on
// llm_auth_type, which is hidden for non-custom/azure providers but defaults to
// "api_key", so the key must still show. The dependency's value (its default)
// is what matters here, not whether it is rendered.
const fieldApplies = (field, values) => {
  if (field.hidden || field.avoid_to_show) {
    return false;
  }
  if (!field.show_when && !field.required_when) {
    return true;
  }
  const showMatch = field.show_when && Object.entries(field.show_when).every(([k, vals]) => checkConditionMatch(vals, values[k]));
  const reqMatch = field.required_when && Object.entries(field.required_when).every(([k, vals]) => checkConditionMatch(vals, values[k]));
  return !!(showMatch || reqMatch);
};

// Visible field keys for the chosen provider, highest priority first. Use this
// (not schemaForm.getSortedFieldKeys) for the LLM forms — see fieldApplies.
export const getLlmVisibleKeys = (schema, values) => {
  const props = schema?.properties || {};
  return Object.keys(props)
    .filter((key) => fieldApplies(props[key], values))
    .sort((a, b) => (props[b].priority || 0) - (props[a].priority || 0));
};

// Is a field required given the current values? Mirrors schemaForm.isFieldRequired
// but, like fieldApplies, evaluates required_when on the (default-seeded) values
// rather than gating on whether the dependency field is rendered.
export const isLlmFieldRequired = (schema, values, key, field) => {
  if (key === 'account_id' || key === 'integration_config_name') {
    return true;
  }
  if (field.required_when && Object.entries(field.required_when).every(([k, vals]) => checkConditionMatch(vals, values[k]))) {
    return true;
  }
  return !!schema.required?.includes(key);
};

/**
 * One schema field rendered as the matching DS input: enum -> Select,
 * boolean -> Checkbox, encrypted -> password Input, integer -> number Input,
 * else text Input. Pure — the caller owns the value and change handling (the
 * stepper also resets its Test result on change), so it reuses this unchanged.
 */
export const LlmSchemaField = ({ fieldKey, field, value, required, error, onChange, placeholder }) => {
  const label = labelFor(fieldKey, field);
  const help = field.description;
  const v = value ?? '';

  if (Array.isArray(field.enum) && field.enum.length > 0) {
    return (
      <Select
        label={label}
        size='sm'
        required={required}
        value={v}
        onChange={(next) => onChange(next)}
        options={field.enum.map((e) => ({ label: ENUM_LABELS[e] || snakeToTitleCase(String(e)), value: e }))}
        help={help}
        error={error}
      />
    );
  }
  if (field.type === 'boolean' || field.type === 'bool') {
    return <Checkbox size='sm' checked={!!v} onChange={(next) => onChange(next)} label={label} description={help} />;
  }
  const type = field.is_encrypted ? 'password' : field.type === 'integer' ? 'number' : 'text';
  return (
    <Input
      label={label}
      size='sm'
      required={required}
      type={type}
      autoComplete={field.is_encrypted ? 'new-password' : undefined}
      placeholder={placeholder}
      value={v}
      onChange={(next) => onChange(next)}
      onBlur={() => {
        // Only write back when trimming actually changes the value — a no-op
        // blur would still run onChange (which, in the stepper, clears a passed Test).
        if (typeof v === 'string' && v !== v.trim()) {
          onChange(v.trim());
        }
      }}
      help={help}
      error={error}
    />
  );
};

/**
 * Build the config-values payload (name/value/is_encrypted) from the form's
 * currently-visible fields plus llm_provider (which drives which provider the
 * backend validates/probes but isn't rendered). Empty/untouched values are
 * dropped — avoids storing empty config rows and a String(undefined) =
 * "undefined" for a blank boolean/integer field. integration_config_name
 * travels top-level, not as a config value.
 */
export const buildLlmConfigValues = (schema, formValues, visibleKeys) => {
  const picked = {};
  for (const key of [...visibleKeys, 'llm_provider']) {
    if (key === 'integration_config_name') {
      continue;
    }
    const val = formValues[key];
    if (val !== undefined && val !== null && val !== '') {
      picked[key] = val;
    }
  }
  return buildProbeConfigValues(schema, picked, {});
};
