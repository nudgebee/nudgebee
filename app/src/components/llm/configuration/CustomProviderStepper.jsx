import React, { useState, useEffect, useMemo, useCallback } from 'react';
import { Box, Stack } from '@mui/material';
import { Modal } from '@ui/Modal';
import { Input } from '@ui/Input';
import { Select } from '@ui/Select';
import { Checkbox } from '@ui/Checkbox';
import { Button } from '@ui/Button';
import { Stepper } from '@ui/Stepper';
import { Label } from '@ui/Label';
import { ds } from '@utils/colors';
import { snakeToTitleCase } from '@utils/common';
import apiIntegrations from '@api1/integrations';
import { toast as snackbar } from '@ui/Toast';
import { getSortedFieldKeys, isFieldRequired, buildProbeConfigValues } from '@components/integrations/form/schemaForm';

// A custom provider is created with these three steps. The field *set* comes
// from the backend schema (integrations_get_schema) filtered to the custom
// provider — we only decide which step each field lands in, so a schema change
// (a new custom field) surfaces automatically without editing this list.
const STEPS = ['Connection', 'Credentials', 'Model'];

// Credential-step keys (authentication + secrets); Model-step keys; everything
// else that the schema shows for a custom provider falls in Connection.
const CREDENTIAL_KEYS = new Set([
  'llm_auth_type',
  'llm_provider_api_key',
  'llm_oauth_token_url',
  'llm_oauth_client_id',
  'llm_oauth_client_secret',
  'llm_oauth_scope',
]);
const MODEL_KEYS = new Set(['llm_model_name']);

// Never render these in the stepper: llm_provider is fixed to custom; fallbacks
// aren't offered for custom providers yet; account mapping and the default flag
// are a separate step (map-to-account), not part of adding the provider.
const EXCLUDED_KEYS = new Set(['llm_provider', 'llm_model_fallbacks', 'account_id', 'default_llm_provider']);
const isExcluded = (key) => EXCLUDED_KEYS.has(key) || key.startsWith('llm_tier_') || key.startsWith('llm_fallback_');

const stepForKey = (key) => {
  if (MODEL_KEYS.has(key)) {
    return 2;
  }
  if (CREDENTIAL_KEYS.has(key)) {
    return 1;
  }
  return 0;
};

// Friendlier labels for a few enum values that don't title-case cleanly.
const ENUM_LABELS = {
  api_key: 'API key',
  oauth_client_credentials: 'OAuth2 (client credentials)',
};

const labelFor = (key, field) => field?.display_name || snakeToTitleCase(key);

/**
 * Three-step "Add custom provider" flow for the v2 LLM configuration screen.
 * Creates one custom (OpenAI-compatible) LLM integration — connection,
 * credentials and model — via integrations_create_config. Schema-driven: the
 * fields and their show/require conditions are the same ones the backend
 * enforces (shared schemaForm.js), so the form can't drift from ValidateConfig.
 */
const CustomProviderStepper = ({ open, onClose, onCreated }) => {
  const [schema, setSchema] = useState(null);
  const [loadingSchema, setLoadingSchema] = useState(false);
  const [formValues, setFormValues] = useState({});
  const [step, setStep] = useState(0);
  const [errors, setErrors] = useState({});
  const [submitting, setSubmitting] = useState(false);
  const [testState, setTestState] = useState({ status: 'idle', message: '' });

  // Fetch the LLM schema once per open and seed the form: provider fixed to
  // custom, plus each field's declared default (so e.g. llm_auth_type starts at
  // api_key and the right credential fields show from the first render).
  useEffect(() => {
    if (!open) {
      return;
    }
    setStep(0);
    setErrors({});
    setTestState({ status: 'idle', message: '' });
    // Clear any prior run's values/schema up front, so a failed fetch can't
    // leave a stale, resubmittable form behind the loader.
    setSchema(null);
    setFormValues({});
    setLoadingSchema(true);
    apiIntegrations
      .listIntegrationSchema({ integration_name: 'llm', source: 'user' })
      .then((res) => {
        const config = res?.data?.data?.integrations_get_schema?.data;
        if (!config || !config.properties) {
          snackbar.error('Could not load the provider form');
          return;
        }
        setSchema(config);
        const seed = { llm_provider: 'custom' };
        for (const [key, prop] of Object.entries(config.properties)) {
          if (prop.default !== undefined && prop.default !== '') {
            seed[key] = prop.default;
          }
        }
        setFormValues(seed);
      })
      .catch(() => snackbar.error('Could not load the provider form'))
      .finally(() => setLoadingSchema(false));
  }, [open]);

  const setValue = useCallback((key, value) => {
    setFormValues((prev) => ({ ...prev, [key]: value }));
    setErrors((prev) => (prev[key] ? { ...prev, [key]: undefined } : prev));
    setTestState((prev) => (prev.status === 'idle' ? prev : { status: 'idle', message: '' }));
  }, []);

  // All custom-visible fields in priority order, minus the ones the stepper
  // owns elsewhere. Recomputed as the form changes so conditional fields
  // (OAuth vs API key) appear/disappear with llm_auth_type.
  const visibleKeys = useMemo(() => {
    if (!schema) {
      return [];
    }
    return getSortedFieldKeys(schema, formValues).filter((key) => !isExcluded(key));
  }, [schema, formValues]);

  const keysForStep = useCallback((s) => visibleKeys.filter((key) => stepForKey(key) === s), [visibleKeys]);

  const renderField = (key) => {
    const field = schema.properties[key];
    if (!field) {
      return null;
    }
    const label = labelFor(key, field);
    const required = isFieldRequired(schema, formValues, key, field);
    const value = formValues[key] ?? '';
    const help = field.description;
    const error = errors[key];

    if (Array.isArray(field.enum) && field.enum.length > 0) {
      return (
        <Select
          key={key}
          label={label}
          size='sm'
          required={required}
          value={value}
          onChange={(v) => setValue(key, v)}
          options={field.enum.map((e) => ({ label: ENUM_LABELS[e] || snakeToTitleCase(String(e)), value: e }))}
          help={help}
          error={error}
        />
      );
    }
    if (field.type === 'boolean' || field.type === 'bool') {
      return <Checkbox key={key} size='sm' checked={!!value} onChange={(v) => setValue(key, v)} label={label} description={help} />;
    }
    const type = field.is_encrypted ? 'password' : field.type === 'integer' ? 'number' : 'text';
    return (
      <Input
        key={key}
        label={label}
        size='sm'
        required={required}
        type={type}
        autoComplete={field.is_encrypted ? 'new-password' : undefined}
        value={value}
        onChange={(v) => setValue(key, v)}
        onBlur={() => {
          // Only write back when trimming actually changes the value — a no-op
          // blur would still run setValue and reset a passed Test to idle.
          if (typeof value === 'string' && value !== value.trim()) {
            setValue(key, value.trim());
          }
        }}
        help={help}
        error={error}
      />
    );
  };

  // Required, currently-visible fields in a step must be filled before leaving
  // it. integration_config_name lives in Connection and is always required.
  const validateStep = (s) => {
    const next = {};
    for (const key of keysForStep(s)) {
      const field = schema.properties[key];
      if (isFieldRequired(schema, formValues, key, field)) {
        const v = formValues[key];
        if (v === undefined || v === null || String(v).trim() === '') {
          next[key] = 'Required';
        }
      }
    }
    setErrors((prev) => ({ ...prev, ...next }));
    return Object.keys(next).length === 0;
  };

  // Config values for Test / Create: the visible fields (so a switched-away
  // field — e.g. the API key after choosing OAuth — isn't sent), transformed the
  // same way the probe/save path does. Empty / untouched fields are dropped (as
  // AddLLMConfigModal.buildConfigValues does) so we don't store empty config
  // rows — and, for a boolean/integer field, don't send the string "undefined".
  // llm_provider is added back explicitly (it drives which provider the backend
  // validates/probes, but the stepper fixes it to custom rather than rendering
  // it); integration_config_name travels top-level, not as a config value.
  const buildValues = () => {
    const picked = {};
    for (const key of [...visibleKeys, 'llm_provider']) {
      // integration_config_name is a top-level field, not a config value.
      // buildProbeConfigValues drops it too, but excluding it here keeps this
      // function correct on its own rather than relying on that internal strip.
      if (key === 'integration_config_name') {
        continue;
      }
      const v = formValues[key];
      if (v !== undefined && v !== null && v !== '') {
        picked[key] = v;
      }
    }
    return buildProbeConfigValues(schema, picked, {});
  };

  const handleTest = () => {
    setTestState({ status: 'testing', message: '' });
    apiIntegrations
      .testIntegrationConnectionByConfig('llm', [], buildValues(), 'user')
      .then((res) => {
        if (res?.success) {
          setTestState({ status: 'passed', message: res?.message || 'Connection succeeded' });
        } else {
          setTestState({ status: 'failed', message: res?.error || res?.message || 'Connection failed' });
        }
      })
      .catch(() => setTestState({ status: 'failed', message: 'Connection failed' }));
  };

  const handleSubmit = () => {
    if (!validateStep(2)) {
      return;
    }
    const name = (formValues.integration_config_name || '').trim();
    if (!name) {
      setStep(0);
      setErrors((prev) => ({ ...prev, integration_config_name: 'Required' }));
      return;
    }
    setSubmitting(true);
    apiIntegrations
      .addIntegrations({
        integration_name: 'llm',
        account_ids: [],
        integration_config_name: name,
        skip_validation: false,
        source: 'user',
        integration_config_values: buildValues(),
      })
      .then((res) => {
        if (res?.data?.data?.integrations_create_config?.id) {
          snackbar.success(`Added custom provider "${name}"`);
          onCreated?.();
          onClose();
        } else {
          snackbar.error(res?.data?.errors?.[0]?.message || 'Failed to add provider');
        }
      })
      .catch(() => snackbar.error('Failed to add provider'))
      .finally(() => setSubmitting(false));
  };

  const handleNext = () => {
    if (validateStep(step)) {
      setStep((s) => Math.min(s + 1, STEPS.length - 1));
    }
  };

  const footer = (
    <>
      {step > 0 && (
        <Button tone='secondary' onClick={() => setStep((s) => s - 1)} disabled={submitting}>
          Back
        </Button>
      )}
      <Button tone='ghost' onClick={onClose} disabled={submitting}>
        Cancel
      </Button>
      {step === STEPS.length - 1 ? (
        <Button tone='primary' loading={submitting} onClick={handleSubmit}>
          Add provider
        </Button>
      ) : (
        <Button tone='primary' onClick={handleNext}>
          Next
        </Button>
      )}
    </>
  );

  return (
    <Modal
      open={open}
      handleClose={submitting ? () => {} : onClose}
      title='Add custom provider'
      subtitle='Connect any OpenAI-compatible service (OpenRouter, vLLM, Ollama, Together, LiteLLM, a corporate gateway).'
      width='md'
      loader={loadingSchema || submitting}
      actionButtons={footer}
    >
      <Box sx={{ mb: ds.space[4] }}>
        <Stepper steps={STEPS.map((title) => ({ id: title.toLowerCase(), label: title }))} current={step} orientation='horizontal' />
      </Box>

      {schema && (
        <Stack spacing={ds.space[3]}>
          {keysForStep(step).map((key) => renderField(key))}
          {keysForStep(step).length === 0 && <Box sx={{ color: ds.gray[500] }}>Nothing to fill in on this step.</Box>}

          {step === STEPS.length - 1 && (
            <>
              <Box>
                <Button tone='secondary' size='sm' loading={testState.status === 'testing'} onClick={handleTest}>
                  Test connection
                </Button>
                {testState.status === 'passed' && (
                  <Box sx={{ mt: ds.space[2] }}>
                    <Label text={testState.message} tone='success' />
                  </Box>
                )}
                {testState.status === 'failed' && (
                  <Box sx={{ mt: ds.space[2] }}>
                    <Label text={testState.message} tone='error' />
                  </Box>
                )}
              </Box>
              {/* The wizard only adds the provider. Mapping it to accounts and
                  making it a default is the separate "map to account" step; until
                  that ships, do it from the provider's Edit. */}
              <Box sx={{ color: ds.gray[500], fontSize: ds.text.caption }}>
                This adds the provider only — map it to accounts and set a default from its Edit afterwards.
              </Box>
            </>
          )}
        </Stack>
      )}
    </Modal>
  );
};

export default CustomProviderStepper;
