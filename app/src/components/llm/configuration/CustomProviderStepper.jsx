import React, { useState, useEffect, useMemo, useCallback } from 'react';
import { Box, Stack } from '@mui/material';
import { Modal } from '@ui/Modal';
import { Button } from '@ui/Button';
import { Stepper } from '@ui/Stepper';
import { Banner } from '@ui/Banner';
import { ds } from '@utils/colors';
import apiIntegrations from '@api1/integrations';
import { toast as snackbar } from '@ui/Toast';
import { LlmSchemaField, buildLlmConfigValues, getLlmVisibleKeys, isLlmFieldRequired } from './llmFormFields';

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
  // Sent on every request next to the auth header, so it is part of how the
  // gateway is authenticated, not of where it is.
  'llm_extra_headers',
]);
const MODEL_KEYS = new Set(['llm_model_name']);

// Never render these in the stepper: llm_provider is fixed to custom; fallbacks
// aren't offered for custom providers yet; account mapping and the default flag
// are a separate step (map-to-account), not part of adding the provider; the
// summarization model override belongs with that mapping step too.
const EXCLUDED_KEYS = new Set(['llm_provider', 'llm_model_fallbacks', 'account_id', 'default_llm_provider', 'add_model_for_summarization']);
const isExcluded = (key) => EXCLUDED_KEYS.has(key) || key.startsWith('llm_tier_') || key.startsWith('llm_fallback_') || key.includes('summar');

const stepForKey = (key) => {
  if (MODEL_KEYS.has(key)) {
    return 2;
  }
  if (CREDENTIAL_KEYS.has(key)) {
    return 1;
  }
  return 0;
};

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
    return getLlmVisibleKeys(schema, formValues).filter((key) => !isExcluded(key));
  }, [schema, formValues]);

  const keysForStep = useCallback((s) => visibleKeys.filter((key) => stepForKey(key) === s), [visibleKeys]);

  // Required, currently-visible fields in a step must be filled before leaving
  // it. integration_config_name lives in Connection and is always required.
  const validateStep = (s) => {
    const next = {};
    for (const key of keysForStep(s)) {
      const field = schema.properties[key];
      if (isLlmFieldRequired(schema, formValues, key, field)) {
        const v = formValues[key];
        if (v === undefined || v === null || String(v).trim() === '') {
          next[key] = 'Required';
        }
      }
    }
    setErrors((prev) => ({ ...prev, ...next }));
    return Object.keys(next).length === 0;
  };

  // Config values for Test / Create, from the currently-visible fields (so a
  // switched-away field — e.g. the API key after choosing OAuth — isn't sent).
  const buildValues = () => buildLlmConfigValues(schema, formValues, visibleKeys);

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
          {/* The model stays a plain text field here: a custom endpoint can
              serve anything, so the eval-tested catalog (known providers'
              ModelPicker) would only mislead. */}
          {keysForStep(step).map((key) => (
            <LlmSchemaField
              key={key}
              fieldKey={key}
              field={schema.properties[key]}
              value={formValues[key]}
              required={isLlmFieldRequired(schema, formValues, key, schema.properties[key])}
              error={errors[key]}
              onChange={(v) => setValue(key, v)}
            />
          ))}
          {keysForStep(step).length === 0 && <Box sx={{ color: ds.gray[500] }}>Nothing to fill in on this step.</Box>}

          {step === STEPS.length - 1 && (
            <>
              <Box>
                <Button tone='secondary' size='sm' loading={testState.status === 'testing'} onClick={handleTest}>
                  Test connection
                </Button>
                {/* A Banner, not a Label: Label is a status pill (capitalize,
                    350px, ellipsis) and mangles a backend error sentence. */}
                {testState.status === 'passed' && (
                  <Box sx={{ mt: ds.space[2] }}>
                    <Banner tone='success' surface='section' message={testState.message} />
                  </Box>
                )}
                {testState.status === 'failed' && (
                  <Box sx={{ mt: ds.space[2] }}>
                    <Banner tone='critical' surface='section' message={testState.message} />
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
