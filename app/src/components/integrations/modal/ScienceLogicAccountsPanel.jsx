import React from 'react';
import { Box, Typography } from '@mui/material';
import { Label } from '@ui/Label';
import { ds } from 'src/utils/colors';
import { linkedAccountsOf, orgAccessRows, parseOrgMapping } from './scienceLogicAccounts';

const statusLabel = {
  owner: { tone: 'info', text: 'Service provider · all organizations' },
  linked: { tone: 'success', text: 'Linked' },
  not_linked: { tone: 'warning', text: 'Not linked · ignored' },
};

// ScienceLogicAccountsPanel sits under the ScienceLogic SL1 form and shows the
// organization access each account has, and whether that entry applies.
const ScienceLogicAccountsPanel = ({ editData, formValues, accountOptions }) => {
  const accounts = linkedAccountsOf(editData);
  const nameOf = (id) => accounts.find((a) => a.id === id)?.name || accountOptions?.find((o) => o.value === id)?.label || id;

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
    </Box>
  );
};

export default ScienceLogicAccountsPanel;
