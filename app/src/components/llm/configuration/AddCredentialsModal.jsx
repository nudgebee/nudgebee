import React, { useState, useEffect, useMemo, useCallback } from 'react';
import { Box, Stack } from '@mui/material';
import { Modal } from '@ui/Modal';
import { Button } from '@ui/Button';
import { Banner } from '@ui/Banner';
import { ds } from '@utils/colors';
import apiIntegrations from '@api1/integrations';
import { toast as snackbar } from '@ui/Toast';
import { LlmSchemaField, buildLlmConfigValues, getLlmVisibleKeys, isLlmFieldRequired } from './llmFormFields';
import { configValue, hasStoredValue, credentialAccountIds } from './providerRows';

// A credential is connection + authentication only. Exclude the fixed
// provider, the model keys (a known provider's models are managed from the
// credential row), the mapping/default keys (Advanced), the model-tuning keys
// (they belong with a model, not the credential) and the advanced tier/agent/
// fallback keys (those stay in the classic modal until the mapping editor
// ships). A custom provider carries exactly one model and has no Add model,
// so its model name is edited here.
const EXCLUDED_KEYS = new Set([
  'llm_provider',
  'llm_model_name',
  'llm_model_fallbacks',
  'account_id',
  'default_llm_provider',
  'llm_model_context_size',
  'llm_disable_thinking',
  'add_model_for_summarization',
]);
const isExcluded = (key, providerType) => {
  if (key === 'llm_model_name' && providerType === 'custom') {
    return false;
  }
  return EXCLUDED_KEYS.has(key) || key.startsWith('llm_tier_') || key.startsWith('llm_fallback_') || key.includes('summar');
};

const isSecretField = (field) => !!field?.is_encrypted;

// Same wording as the classic modal's SecretInput, so "blank = keep" reads
// the same everywhere.
const SAVED_SECRET_HINT = '✓ Configured — leave blank to keep existing';
const SAVED_SECRET_PLACEHOLDER = '••••••••';

/**
 * Add / edit the credentials of a known provider on the v2 LLM configuration
 * screen (and edit a custom provider's connection, auth and model). Creates a
 * model-less LLM integration — provider + connection + auth, no model (the
 * model-optional backend, #42075); models are attached afterwards with Add
 * model. Schema-driven off integrations_get_schema (shared with the
 * custom-provider stepper), so the fields are exactly what the backend
 * requires for `providerType` and can't drift from ValidateConfig.
 *
 * Edit mode (`credential` set): non-secret fields are prefilled from the
 * stored config; secrets are shown blank and are omitted from the payload
 * when left blank, so the stored value is kept (api-server's omit-to-keep for
 * LLM secrets, and it fills stored secrets back in for validation and for
 * Test). Only the rendered keys are sent, so a credential's models, account
 * links, default flag and advanced routing keys are untouched — those are
 * edited in Advanced (the classic modal) via onOpenAdvanced.
 *
 * Test connection sends the rendered fields. With no model in the config,
 * llm-server verifies the credential with the provider's model listing (or
 * identity call) instead of a chat ping — no generation, nothing billed.
 */
const AddCredentialsModal = ({ open, providerType, providerLabel, credential, onClose, onSaved, onOpenAdvanced }) => {
  const isEdit = !!credential?.id;
  const [schema, setSchema] = useState(null);
  const [loadingSchema, setLoadingSchema] = useState(false);
  const [formValues, setFormValues] = useState({});
  const [errors, setErrors] = useState({});
  const [submitting, setSubmitting] = useState(false);
  const [testState, setTestState] = useState({ status: 'idle', message: '' });

  useEffect(() => {
    if (!open || !providerType) {
      return;
    }
    setErrors({});
    setTestState({ status: 'idle', message: '' });
    setSchema(null);
    setFormValues({});
    setLoadingSchema(true);
    // Reopened for another credential before this response lands? Drop it —
    // otherwise the earlier credential's values would land in the later form.
    let cancelled = false;
    apiIntegrations
      .listIntegrationSchema({ integration_name: 'llm', source: 'user' })
      .then((res) => {
        if (cancelled) {
          return;
        }
        const config = res?.data?.data?.integrations_get_schema?.data;
        if (!config || !config.properties) {
          snackbar.error('Could not load the credentials form');
          return;
        }
        setSchema(config);
        // Schema defaults first (so e.g. llm_auth_type starts at api_key), then
        // the stored non-secret values when editing. Secrets stay blank: the
        // stored value never round-trips through the browser.
        const seed = { llm_provider: providerType };
        for (const [key, prop] of Object.entries(config.properties)) {
          if (prop.default !== undefined && prop.default !== '') {
            seed[key] = prop.default;
          }
        }
        if (credential) {
          seed.integration_config_name = credential.name || '';
          for (const [key, prop] of Object.entries(config.properties)) {
            const stored = configValue(credential, key);
            if (!isSecretField(prop) && stored !== undefined && stored !== null && stored !== '') {
              seed[key] = stored;
            }
          }
        }
        setFormValues(seed);
      })
      .catch(() => {
        if (!cancelled) {
          snackbar.error('Could not load the credentials form');
        }
      })
      .finally(() => {
        if (!cancelled) {
          setLoadingSchema(false);
        }
      });
    return () => {
      cancelled = true;
    };
  }, [open, providerType, credential]);

  const setValue = useCallback((key, value) => {
    setFormValues((prev) => ({ ...prev, [key]: value }));
    setErrors((prev) => (prev[key] ? { ...prev, [key]: undefined } : prev));
    // A passed test is only as good as the values it ran with.
    setTestState((prev) => (prev.status === 'idle' ? prev : { status: 'idle', message: '' }));
  }, []);

  const visibleKeys = useMemo(() => {
    if (!schema) {
      return [];
    }
    return getLlmVisibleKeys(schema, formValues).filter((key) => !isExcluded(key, providerType));
  }, [schema, formValues, providerType]);

  // A secret the credential already holds: blank means "keep", so it is not
  // required here and the stored value satisfies the backend's check. Judged
  // by the row's has_value flag — the list API redacts the value itself.
  const hasSavedSecret = (key, field) => isEdit && isSecretField(field) && hasStoredValue(credential, key);

  // Test and Save send the same rendered fields (plus llm_provider). Blank
  // values are dropped — which is what omit-to-keep needs for secrets, but in
  // edit mode a non-secret field the user emptied must reach the backend as
  // '' or the stored value would silently survive (omitted keys are left
  // untouched by the per-name upsert).
  const buildValues = () => {
    const rows = buildLlmConfigValues(schema, formValues, visibleKeys);
    if (!isEdit) {
      return rows;
    }
    const sent = new Set(rows.map((r) => r.name));
    for (const key of visibleKeys) {
      const field = schema.properties[key];
      if (key === 'integration_config_name' || isSecretField(field) || sent.has(key)) {
        continue;
      }
      const v = formValues[key];
      const blank = v === undefined || v === null || String(v).trim() === '';
      if (blank && hasStoredValue(credential, key)) {
        rows.push({ name: key, value: '', is_encrypted: false });
      }
    }
    return rows;
  };

  const validate = () => {
    const next = {};
    for (const key of visibleKeys) {
      const field = schema.properties[key];
      if (isLlmFieldRequired(schema, formValues, key, field) && !hasSavedSecret(key, field)) {
        const v = formValues[key];
        if (v === undefined || v === null || String(v).trim() === '') {
          next[key] = 'Required';
        }
      }
    }
    setErrors(next);
    return Object.keys(next).length === 0;
  };

  const source = credential?.source || 'user';
  const accountIds = isEdit ? credentialAccountIds(credential) : [];

  const handleTest = () => {
    // No schema (the fetch failed and a toast said so): nothing to validate or send.
    if (!schema || !validate()) {
      return;
    }
    setTestState({ status: 'testing', message: '' });
    apiIntegrations
      .testIntegrationConnectionByConfig('llm', accountIds, buildValues(), source, isEdit ? credential.id : undefined)
      .then((res) => {
        if (res?.success) {
          setTestState({ status: 'passed', message: res?.message || `${providerLabel || 'The provider'} accepted these credentials` });
        } else {
          setTestState({ status: 'failed', message: res?.error || res?.message || 'Connection failed' });
        }
      })
      .catch(() => setTestState({ status: 'failed', message: 'Connection failed' }));
  };

  const handleSubmit = () => {
    if (!schema || !validate()) {
      return;
    }
    const name = (formValues.integration_config_name || '').trim();
    if (!name) {
      setErrors((prev) => ({ ...prev, integration_config_name: 'Required' }));
      return;
    }
    setSubmitting(true);
    apiIntegrations
      .addIntegrations({
        ...(isEdit && { integration_id: credential.id }),
        integration_name: 'llm',
        account_ids: accountIds,
        integration_config_name: name,
        skip_validation: false,
        source,
        integration_config_values: buildValues(),
      })
      .then((res) => {
        if (res?.data?.data?.integrations_create_config?.id) {
          snackbar.success(isEdit ? `Saved credentials "${name}"` : `Added credentials "${name}"`);
          onSaved?.();
          onClose();
        } else {
          snackbar.error(res?.data?.errors?.[0]?.message || (isEdit ? 'Failed to save credentials' : 'Failed to add credentials'));
        }
      })
      .catch(() => snackbar.error(isEdit ? 'Failed to save credentials' : 'Failed to add credentials'))
      .finally(() => setSubmitting(false));
  };

  const footer = (
    <>
      {isEdit && onOpenAdvanced && (
        <Button tone='ghost' onClick={() => onOpenAdvanced(credential)} disabled={submitting}>
          Advanced…
        </Button>
      )}
      <Button tone='ghost' onClick={onClose} disabled={submitting}>
        Cancel
      </Button>
      <Button tone='primary' loading={submitting} disabled={!schema} onClick={handleSubmit}>
        {isEdit ? 'Save' : 'Add credentials'}
      </Button>
    </>
  );

  return (
    <Modal
      open={open}
      handleClose={submitting ? () => {} : onClose}
      title={`${isEdit ? 'Edit' : 'Add'} ${providerLabel || 'provider'} credentials`}
      subtitle={
        isEdit
          ? 'Connection and authentication. Accounts and defaults are under Accounts; advanced routing is under Advanced.'
          : 'Connection and authentication only — add models to this credential afterwards.'
      }
      width='md'
      loader={loadingSchema || submitting}
      actionButtons={footer}
    >
      {schema && (
        <Stack spacing={ds.space[3]}>
          {visibleKeys.map((key) => {
            const field = schema.properties[key];
            const saved = hasSavedSecret(key, field);
            return (
              <LlmSchemaField
                key={key}
                fieldKey={key}
                field={saved ? { ...field, description: SAVED_SECRET_HINT } : field}
                placeholder={saved ? SAVED_SECRET_PLACEHOLDER : undefined}
                value={formValues[key]}
                required={!saved && isLlmFieldRequired(schema, formValues, key, field)}
                error={errors[key]}
                onChange={(v) => setValue(key, v)}
              />
            );
          })}

          <Box>
            <Button tone='secondary' size='sm' loading={testState.status === 'testing'} onClick={handleTest}>
              Test connection
            </Button>
            <Box sx={{ mt: ds.space[1], color: ds.gray[500], fontSize: ds.text.caption }}>
              {providerType === 'custom'
                ? 'Sends a short request to the model with these credentials.'
                : 'Checks the credentials with the provider (a model listing, not a generation — nothing is billed). Each model is verified when you add it.'}
            </Box>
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
        </Stack>
      )}
    </Modal>
  );
};

export default AddCredentialsModal;
