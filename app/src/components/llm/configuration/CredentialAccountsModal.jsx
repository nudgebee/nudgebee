import React, { useState, useEffect } from 'react';
import PropTypes from 'prop-types';
import { Stack } from '@mui/material';
import { Modal } from '@ui/Modal';
import { Button } from '@ui/Button';
import { Select } from '@ui/Select';
import { Checkbox } from '@ui/Checkbox';
import { toast as snackbar } from '@ui/Toast';
import apiIntegrations from '@api1/integrations';
import apiUser from '@api1/user';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import LLMDefaultsPromptModal from '@components/llm/LLMDefaultsPromptModal';
import { decideLLMDefaultsPrompt } from '@components/llm/llmDefaultsPrompt';
import { accountDefaultState, accountsUpdatePayload, credentialAccountIds, credentialModels, isTenantDefault } from './providerRows';

const renderAccountGroupIcon = (provider) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />;

const NO_MODEL_HINT = "Add a model first — a credential without a model can't be a default.";

/**
 * Which accounts a credential is scoped to, and whether it is the organisation
 * default or the default for its accounts — the classic modal's top section on
 * its own, with the same save-time check and popups. The account tick is sent
 * only when the user changes it, so a credential that is the default for some
 * of its accounts keeps that state when only the scope is edited.
 */
const CredentialAccountsModal = ({ open, credential, onClose, onSaved }) => {
  const [accounts, setAccounts] = useState([]);
  const [accountsLoading, setAccountsLoading] = useState(false);
  const [selectedIds, setSelectedIds] = useState([]);
  const [tenantDefault, setTenantDefault] = useState(false);
  // null until the user changes the account tick; then their value.
  const [accountTickSet, setAccountTickSet] = useState(null);
  const [prompt, setPrompt] = useState(null);
  const [report, setReport] = useState(null);
  const [checking, setChecking] = useState(false);
  const [saving, setSaving] = useState(false);

  const hasModel = credentialModels(credential).length > 0;
  const hasAccounts = selectedIds.length > 0;
  // Untouched, the box shows what saving would leave stored for the current
  // selection — a newly added account is not a default, so "all" turns mixed.
  const storedState = accountDefaultState(credential, selectedIds);
  const touched = accountTickSet !== null;
  const accountTick = { value: touched ? accountTickSet : storedState === 'all', mixed: !touched && storedState === 'mixed', touched };

  useEffect(() => {
    if (!open || !credential) {
      return;
    }
    setSelectedIds(credentialAccountIds(credential));
    setTenantDefault(isTenantDefault(credential));
    setAccountTickSet(null);
    setPrompt(null);
    setReport(null);
  }, [open, credential]);

  useEffect(() => {
    if (!open) {
      return;
    }
    let cancelled = false;
    (async () => {
      setAccountsLoading(true);
      try {
        const res = await apiUser.listAccounts();
        if (cancelled) {
          return;
        }
        if (!Array.isArray(res)) {
          snackbar.error('Failed to load cloud accounts');
          return;
        }
        setAccounts(res.map((a) => ({ id: a.id, name: a.account_name, cloud_provider: a.cloud_provider })));
      } catch {
        if (!cancelled) {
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

  // undefined = leave every link's flag as it is. promptTick is the box the
  // "no tenant default yet" popup offered, only when it was offered.
  const accountTickToSend = (promptTick) => {
    if (!hasAccounts) {
      return undefined;
    }
    if (promptTick === true) {
      return true;
    }
    return accountTick.touched ? accountTick.value : undefined;
  };

  const performSave = async (td, ad) => {
    setSaving(true);
    try {
      const res = await apiIntegrations.addIntegrations(accountsUpdatePayload(credential, selectedIds, td, ad));
      if (res?.data?.data?.integrations_create_config?.id) {
        snackbar.success(`Updated accounts for "${credential.name}"`);
        setPrompt(null);
        onSaved?.();
      } else {
        snackbar.error(res?.data?.errors?.[0]?.message || `Failed to update "${credential.name}"`);
      }
    } catch (err) {
      snackbar.error(err?.message || `Failed to update "${credential.name}"`);
    } finally {
      setSaving(false);
    }
  };

  const handleSave = async (td, promptTick, skipFirstPrompt = false) => {
    const ad = accountTickToSend(promptTick);
    setChecking(true);
    let next;
    try {
      next = await apiIntegrations.checkLLMDefaults({
        op: 'save',
        integration_id: credential.id,
        account_ids: selectedIds,
        llm_tenant_default: td,
        ...(ad !== undefined && { llm_account_default: ad }),
      });
    } catch (err) {
      snackbar.error(err?.message || 'Could not check the LLM defaults');
      return;
    } finally {
      setChecking(false);
    }
    if (!next) {
      snackbar.error('Could not check the LLM defaults');
      return;
    }
    const decision = decideLLMDefaultsPrompt(next, {
      tenantDefault: td,
      accountDefault: ad === undefined ? accountTick.value : ad,
      hasAccounts,
      skipFirstPrompt,
    });
    if (decision) {
      setReport(next);
      setPrompt(decision);
      return;
    }
    await performSave(td, ad);
  };

  const busy = checking || saving;
  const mixedUntouched = accountTick.mixed;

  return (
    <>
      <Modal
        open={open}
        onClose={busy ? () => {} : onClose}
        title={`Accounts — ${credential?.name || ''}`}
        subtitle='Which accounts can use this credential, and whether it is a default.'
        width='md'
        loader={accountsLoading}
        actionButtons={
          <>
            <Button id='credential-accounts-cancel-btn' tone='ghost' onClick={onClose} disabled={busy}>
              Cancel
            </Button>
            <Button
              id='credential-accounts-save-btn'
              tone='primary'
              loading={busy}
              disabled={accountsLoading}
              onClick={() => handleSave(tenantDefault, undefined)}
            >
              Save
            </Button>
          </>
        }
      >
        <Stack spacing='var(--ds-space-4)'>
          <Select
            multiple
            size='sm'
            loading={accountsLoading}
            options={accounts.map((a) => ({ value: a.id, label: a.name || a.id, group: a.cloud_provider || 'Other' }))}
            grouped
            groupIcon={renderAccountGroupIcon}
            value={selectedIds}
            onChange={(ids) => setSelectedIds(ids)}
            label='Accounts'
            help={
              hasAccounts
                ? 'Only the selected accounts can use this credential.'
                : 'No accounts selected: every account in the organisation can use this credential.'
            }
          />
          <Checkbox
            id='credential-tenant-default'
            size='sm'
            checked={tenantDefault}
            onChange={setTenantDefault}
            disabled={!hasModel}
            label='Use as the organisation default'
            description={
              hasModel
                ? "Accounts that don't have their own default use this credential. Only one credential can be the organisation default."
                : NO_MODEL_HINT
            }
          />
          {hasAccounts && (
            <Checkbox
              id='credential-account-default'
              size='sm'
              checked={accountTick.value}
              indeterminate={mixedUntouched}
              onChange={(v) => setAccountTickSet(v)}
              disabled={!hasModel}
              label='Use as the default for the selected accounts'
              description={
                !hasModel
                  ? NO_MODEL_HINT
                  : mixedUntouched
                  ? 'Currently the default for some of the selected accounts. Tick to make it the default for all of them, untick to clear it, or leave as is.'
                  : 'The selected accounts use this credential even if the organisation default is different. Each account has only one default.'
              }
            />
          )}
        </Stack>
      </Modal>
      <LLMDefaultsPromptModal
        prompt={prompt}
        report={report}
        saving={busy}
        onBack={() => setPrompt(null)}
        onChange={(patch) => setPrompt((p) => ({ ...p, ...patch }))}
        onConfirm={(td, ad) => {
          const promptTick = prompt.askAccountDefault ? ad : undefined;
          setTenantDefault(td);
          if (prompt.kind === 'first') {
            handleSave(td, promptTick, true);
          } else {
            performSave(td, accountTickToSend(promptTick));
          }
        }}
      />
    </>
  );
};

CredentialAccountsModal.propTypes = {
  open: PropTypes.bool.isRequired,
  credential: PropTypes.object,
  onClose: PropTypes.func.isRequired,
  onSaved: PropTypes.func,
};

export default CredentialAccountsModal;
