import React, { useCallback, useEffect, useState } from 'react';
import PropTypes from 'prop-types';
import { Box, Typography } from '@mui/material';
import Card from '@ui/Card';
import { Chip } from '@ui/Chip';
import { Skeleton } from '@ui/Skeleton';
import { EmptyState } from '@ui/EmptyState';
import SearchInput from '@ui/SearchInput';
import { snackbar } from '@shared/snackbarService';
import { formatClockCompact } from '@shared/format/Datetime';
import k8sApi from '@api1/kubernetes';
import { AlertPlaybookPanel } from '@components/k8s/investigate/AlertPlaybookDrawer';
import { Button } from '@ui/Button';
import { ds } from '@utils/colors';

// b-Cortex → Knowledge → Alert playbooks (#44035): every alert of the account that investigations learned a playbook
// for. A row opens the playbook, where account admins correct it.

const mutedSx = { fontSize: ds.text.small, color: ds.gray[600] };
// oneLine is a definition as plain text for the list (no code-span backticks), cut to a line or two.
const oneLine = (text) => {
  const t = String(text || '').replace(/`/g, '');
  return t.length > 180 ? `${t.slice(0, 179)}…` : t;
};
const shortDate = (v) => formatClockCompact(v);

const AlertPlaybooksTab = ({ accountId }) => {
  const [list, setList] = useState(null);
  const [query, setQuery] = useState('');
  const [openKey, setOpenKey] = useState('');

  const load = useCallback(async () => {
    try {
      const res = await k8sApi.listAlertPlaybooks(accountId);
      setList(res?.playbooks || []);
    } catch (err) {
      snackbar.error(err?.message || 'Could not read the playbooks.');
      setList([]);
    }
  }, [accountId]);

  useEffect(() => {
    setList(null);
    setOpenKey(''); // another account: its playbooks, not the one open before
    if (accountId) load();
  }, [accountId, load]);

  if (!accountId) {
    return <EmptyState title='Pick an account' description='Alert playbooks are kept per account.' />;
  }
  if (list === null) return <Skeleton size='title' />;
  if (list.length === 0) {
    return (
      <EmptyState
        title='No alert playbooks yet'
        description='When investigations of a repeating alert find its cause, what they learned is kept here and given to the next investigation.'
      />
    );
  }
  // Inside the b-Cortex modal a drawer would open behind it: the playbook replaces the list, with a way back.
  if (openKey) {
    return (
      <Box data-testid='alert-playbook-detail'>
        <Button tone='link' size='sm' onClick={() => setOpenKey('')} data-testid='alert-playbooks-back'>
          ← All playbooks
        </Button>
        <AlertPlaybookPanel accountId={accountId} playbookKey={openKey} onChanged={load} />
      </Box>
    );
  }
  const q = query.trim().toLowerCase();
  const shown = q ? list.filter((p) => p.key.includes(q) || (p.definition || '').toLowerCase().includes(q)) : list;

  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3] }} data-testid='alert-playbooks-tab'>
      <Typography sx={mutedSx}>
        What investigations learned about each repeating alert. The next investigation of an alert checks its findings first; open one to read it, and
        (account admins) edit an entry or mark it wrong.
      </Typography>
      <SearchInput value={query} onChange={setQuery} onClear={() => setQuery('')} label='Search alerts' />
      {shown.map((p) => (
        <Card key={p.key} variant='outlined' size='sm' interactive onClick={() => setOpenKey(p.key)} data-testid={`alert-playbook-row-${p.key}`}>
          <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: ds.space[2], flexWrap: 'wrap' }}>
            <Typography sx={{ fontSize: ds.text.body, fontWeight: ds.weight.semibold, color: ds.gray[700] }}>{p.key}</Typography>
            <Typography sx={mutedSx}>Updated {shortDate(p.updated_at)}</Typography>
          </Box>
          {p.definition && <Typography sx={{ ...mutedSx, mt: ds.space[1] }}>{oneLine(p.definition)}</Typography>}
          <Box sx={{ display: 'flex', gap: ds.space[2], flexWrap: 'wrap', mt: ds.space[2] }}>
            <Chip variant='tag' size='xs'>{`${p.findings} finding${p.findings === 1 ? '' : 's'}`}</Chip>
            {p.refound > 0 && (
              <Chip variant='status' size='xs' tone='success'>
                {`${p.refound} re-found`}
              </Chip>
            )}
            {p.marked_wrong > 0 && (
              <Chip variant='status' size='xs' tone='critical'>
                {`${p.marked_wrong} marked wrong`}
              </Chip>
            )}
            {p.reviewed - p.marked_wrong > 0 && (
              <Chip variant='status' size='xs' tone='info'>
                {`${p.reviewed - p.marked_wrong} edited`}
              </Chip>
            )}
            <Chip variant='tag' size='xs'>{`${p.checks} checks · ${p.notes} notes`}</Chip>
          </Box>
        </Card>
      ))}
      {shown.length === 0 && <Typography sx={mutedSx}>No alert matches “{query}”.</Typography>}
    </Box>
  );
};

AlertPlaybooksTab.propTypes = {
  accountId: PropTypes.string,
};

export default AlertPlaybooksTab;
