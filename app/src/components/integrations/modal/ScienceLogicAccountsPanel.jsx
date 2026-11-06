import React, { useEffect, useRef, useState } from 'react';
import { Box, FormControlLabel, Typography } from '@mui/material';
import { Switch } from '@ui/Switch';
import { Label } from '@ui/Label';
import { toast as snackbar } from '@ui/Toast';
import apiIntegrations from '@api1/integrations';
import { invalidateProviderCache } from '@utils/providerCacheKeys';
import { parseHttpResponseBodyMessage } from '@utils/common';
import { ds } from 'src/utils/colors';
import { buildAgentProviderTogglePayload } from './agentProviderToggle';
import { SL1_DEFAULT_KEY, isKubernetesAccount, linkedAccountsOf, orgAccessRows, parseOrgMapping } from './scienceLogicAccounts';

const statusLabel = {
  owner: { tone: 'info', text: 'Service provider · all organizations' },
  linked: { tone: 'success', text: 'Linked' },
  not_linked: { tone: 'warning', text: 'Not linked · ignored' },
};

// ScienceLogicAccountsPanel sits under the ScienceLogic SL1 form: one switch per
// linked account for "use SL1 as this account's metrics provider", and the
// organization access each account has. Each switch saves that one account's
// choice at once, so it is disabled while the form has unsaved changes (the
// toggle saves against the links as they are stored).
const ScienceLogicAccountsPanel = ({ editData, integrationName, formValues, accountOptions, isSubmitting, setIsSubmitting, onSaved }) => {
  const [accounts, setAccounts] = useState(() => linkedAccountsOf(editData));
  const savedValues = useRef(null);

  useEffect(() => {
    setAccounts(linkedAccountsOf(editData));
  }, [editData]);

  // The form's values as first loaded; any difference is an unsaved change.
  const snapshot = JSON.stringify(formValues || {});
  if (savedValues.current === null && formValues && Object.keys(formValues).length > 0) {
    savedValues.current = snapshot;
  }
  const dirty = savedValues.current !== null && savedValues.current !== snapshot;
  const saved = Boolean(editData?.id);

  const nameOf = (id) => accounts.find((a) => a.id === id)?.name || accountOptions?.find((o) => o.value === id)?.label || id;

  const handleToggle = async (accountId, isDefault) => {
    setIsSubmitting(true);
    try {
      const res = await apiIntegrations.addIntegrations(
        buildAgentProviderTogglePayload({
          editData,
          integrationName,
          accountIds: accounts.map((a) => a.id),
          cloudAccountId: accountId,
          providerKey: SL1_DEFAULT_KEY,
          newValue: isDefault,
        })
      );
      if (res?.data?.data?.integrations_create_config) {
        setAccounts((prev) => prev.map((a) => (a.id === accountId ? { ...a, isDefault } : a)));
        invalidateProviderCache(accountId, SL1_DEFAULT_KEY);
        onSaved?.();
        snackbar.success(
          isDefault ? 'ScienceLogic SL1 is now this account’s metrics provider' : 'ScienceLogic SL1 is no longer this account’s metrics provider'
        );
      } else {
        snackbar.error(`${parseHttpResponseBodyMessage(res?.data)}`);
      }
    } catch {
      snackbar.error('Failed to update the metrics provider for this account');
    } finally {
      setIsSubmitting(false);
    }
  };

  const mapping = parseOrgMapping(formValues?.organization_account_mapping);
  const rows = orgAccessRows({ mapping: mapping || [], owner: formValues?.owner_account_id, linkedIds: accounts.map((a) => a.id) });

  const sectionTitle = { fontSize: 'var(--ds-text-body-lg)', fontWeight: 'var(--ds-font-weight-medium)', mb: ds.space[1] };
  const help = { fontSize: 'var(--ds-text-small)', color: ds.gray[400], mb: ds.space[3] };
  const card = { py: ds.space[3], px: ds.space[4], mb: ds.space[2], borderRadius: ds.radius.sm, border: `1px solid ${ds.brand[200]}` };

  return (
    <Box sx={{ mt: ds.space[6] }} data-testid='sl1-accounts-panel'>
      <Typography sx={sectionTitle}>Organization access</Typography>
      <Typography sx={help}>Saved links decide which entries apply. An entry for an account that is not linked does nothing.</Typography>
      {mapping === null && (
        <Typography sx={{ ...help, color: ds.red[500] }}>Organization access is not a valid JSON list yet; saving will say what is wrong.</Typography>
      )}
      {rows.length === 0 && mapping !== null && (
        <Typography sx={help}>No service provider account and no organization entries yet: no linked account can read SL1 metrics.</Typography>
      )}
      {rows.map((row) => (
        <Box key={row.accountId} sx={{ ...card, display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: ds.space[3] }}>
          <Box>
            <Typography sx={{ fontSize: 'var(--ds-text-body)' }}>{nameOf(row.accountId)}</Typography>
            <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[400] }}>
              {row.orgs === 'all' ? 'Every SL1 organization' : `SL1 organizations ${row.orgs.join(', ')}`}
            </Typography>
          </Box>
          <Label tone={statusLabel[row.status].tone}>{statusLabel[row.status].text}</Label>
        </Box>
      ))}

      <Typography sx={{ ...sectionTitle, mt: ds.space[5] }}>Metrics provider per account</Typography>
      <Typography sx={help}>
        Turn on ScienceLogic SL1 as the metrics provider for each account that should read it. Nothing switches on its own.
      </Typography>
      {!saved && <Typography sx={help}>Save the integration first, then reopen it to choose accounts.</Typography>}
      {saved && dirty && <Typography sx={{ ...help, color: ds.amber[600] }}>Save your changes first; these switches save on their own.</Typography>}
      {saved &&
        accounts.map((acc) => (
          <Box key={acc.id} sx={card}>
            <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between' }}>
              <Typography sx={{ fontSize: 'var(--ds-text-body)' }}>{acc.name}</Typography>
              <FormControlLabel
                control={
                  <Switch
                    checked={acc.isDefault}
                    onChange={(e) => handleToggle(acc.id, e.target.checked)}
                    size='sm'
                    disabled={isSubmitting || dirty}
                    data-testid={`sl1-default-${acc.id}`}
                  />
                }
                label={acc.isDefault ? 'SL1' : 'Off'}
                labelPlacement='start'
                sx={{ mr: 0, gap: ds.space[2] }}
              />
            </Box>
            {isKubernetesAccount(acc.id, accountOptions) && (
              <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[400], mt: ds.space[1] }}>
                Kubernetes pages and alert metric cards on this account will read ScienceLogic SL1, which does not provide their metrics yet, so they
                will say so. Rightsizing and forecasts are not available from SL1.
              </Typography>
            )}
          </Box>
        ))}
    </Box>
  );
};

export default ScienceLogicAccountsPanel;
