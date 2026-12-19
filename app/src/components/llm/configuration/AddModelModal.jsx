import React, { useState, useEffect } from 'react';
import { Box, Stack } from '@mui/material';
import { Modal } from '@ui/Modal';
import { Button } from '@ui/Button';
import { Label } from '@ui/Label';
import { Banner } from '@ui/Banner';
import { ds } from '@utils/colors';
import apiIntegrations from '@api1/integrations';
import { toast as snackbar } from '@ui/Toast';
import { configValue, parseFallbacks, modelUpdatePayload, modelProbeValues, credentialAccountIds } from './providerRows';
import ModelPicker from './ModelPicker';

/**
 * "Add model" to an existing credential on the v2 LLM configuration screen.
 * Additive and non-lossy: the first model on a credential becomes its primary
 * (llm_model_name); once a primary exists, each further model is appended as a
 * fallback (llm_model_fallbacks). Changing the primary is done from Edit.
 *
 * Test connection probes just this model with the credential's stored
 * secrets: the request carries the credential's integration_id and its
 * non-secret connection rows (modelProbeValues), and api-server fills in the
 * secrets from the stored rows before calling llm-server — the browser never
 * sees them. This is where a model is verified; the credential itself was
 * verified when it was added.
 *
 * Saves through modelUpdatePayload: only the model row changes (per-name
 * upsert keeps the credential's connection and auth), validation of the
 * untouched credential is skipped, and the existing account links are sent
 * back so the update can't drop them.
 */
const AddModelModal = ({ open, credential, onClose, onSaved }) => {
  const [model, setModel] = useState('');
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);
  const [testState, setTestState] = useState({ status: 'idle', message: '' });

  useEffect(() => {
    if (open) {
      setModel('');
      setError('');
      setTestState({ status: 'idle', message: '' });
    }
  }, [open]);

  const primary = credential ? (configValue(credential, 'llm_model_name') || '').trim() : '';
  const hasPrimary = !!primary;
  const asFallback = hasPrimary;
  const fallbacks = credential ? parseFallbacks(configValue(credential, 'llm_model_fallbacks')) : [];
  const provider = credential ? configValue(credential, 'llm_provider') || '' : '';
  const region = credential ? configValue(credential, 'llm_provider_region') || '' : '';

  const requireModel = () => {
    const name = model.trim();
    if (!name) {
      setError('Required');
    }
    return name;
  };

  const handleTest = () => {
    const name = requireModel();
    if (!name) {
      return;
    }
    setTestState({ status: 'testing', message: '' });
    apiIntegrations
      .testIntegrationConnectionByConfig(
        'llm',
        credentialAccountIds(credential),
        modelProbeValues(credential, name),
        credential?.source || 'user',
        credential?.id
      )
      .then((res) => {
        if (res?.success) {
          setTestState({ status: 'passed', message: res?.message || `${name} responded with these credentials` });
        } else {
          setTestState({ status: 'failed', message: res?.error || res?.message || 'Connection failed' });
        }
      })
      .catch(() => setTestState({ status: 'failed', message: 'Connection failed' }));
  };

  const handleSave = () => {
    const name = requireModel();
    if (!name) {
      return;
    }
    // First model → primary (llm_model_name); otherwise append to the
    // comma-separated fallback list, de-duping against what's already there.
    let configRow;
    if (!hasPrimary) {
      configRow = { name: 'llm_model_name', value: name };
    } else {
      if (fallbacks.includes(name) || name === primary) {
        setError('This model is already on the credential.');
        return;
      }
      configRow = { name: 'llm_model_fallbacks', value: [...fallbacks, name].join(',') };
    }

    setSaving(true);
    apiIntegrations
      .addIntegrations(modelUpdatePayload(credential, [configRow]))
      .then((res) => {
        if (res?.data?.data?.integrations_create_config?.id) {
          snackbar.success(asFallback ? `Added fallback model "${name}"` : `Set primary model "${name}"`);
          onSaved?.();
          onClose();
        } else {
          snackbar.error(res?.data?.errors?.[0]?.message || 'Failed to add model');
        }
      })
      .catch(() => snackbar.error('Failed to add model'))
      .finally(() => setSaving(false));
  };

  const footer = (
    <>
      <Button tone='ghost' onClick={onClose} disabled={saving}>
        Cancel
      </Button>
      <Button tone='primary' loading={saving} onClick={handleSave}>
        Add model
      </Button>
    </>
  );

  return (
    <Modal
      open={open}
      handleClose={saving ? () => {} : onClose}
      title='Add model'
      subtitle={credential ? `Credential: ${credential.name || '-'}` : undefined}
      width='sm'
      loader={saving}
      actionButtons={footer}
    >
      <Stack spacing={ds.space[3]}>
        <Box>
          <Label text={asFallback ? 'Fallback' : 'Primary'} tone={asFallback ? 'neutral' : 'info'} />
          <Box sx={{ mt: ds.space[1], color: ds.gray[600], fontSize: ds.text.caption }}>
            {asFallback ? `Tried after the primary model (${primary}).` : 'The first model becomes this credential’s primary.'}
          </Box>
        </Box>
        <ModelPicker
          // Remount per credential so a previous credential's catalog or
          // typed names never show for a moment on the next one.
          key={`${provider}|${region}`}
          provider={provider}
          region={region}
          value={model}
          onChange={(v) => {
            setModel(v);
            if (error) {
              setError('');
            }
            // A passed test is only as good as the model it ran with.
            setTestState((prev) => (prev.status === 'idle' ? prev : { status: 'idle', message: '' }));
          }}
          error={error || undefined}
          exclude={[primary, ...fallbacks]}
        />
        <Box>
          <Button tone='secondary' size='sm' loading={testState.status === 'testing'} onClick={handleTest}>
            Test connection
          </Button>
          <Box sx={{ mt: ds.space[1], color: ds.gray[500], fontSize: ds.text.caption }}>
            Sends a short request to this model with the credential’s stored key.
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
    </Modal>
  );
};

export default AddModelModal;
