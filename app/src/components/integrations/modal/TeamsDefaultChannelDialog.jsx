import React, { useEffect, useState } from 'react';
import { Box } from '@mui/material';
import { Modal } from '@ui/Modal';
import { Select } from '@ui/Select';
import { Button } from '@ui/Button';
import { toast as snackbar } from '@ui/Toast';
import apiAccount from '@api1/account';
import apiIntegrations from '@api1/integrations';
import { ds } from 'src/utils/colors';
import { teamsChannelOptions, splitTeamsValue, teamsValue } from '@components/notifications/rules/destinations';

/**
 * Setup Center's own "Map Channel" step for an already-connected Microsoft
 * Teams install. A locked first-time user can only ever be on /setup — same
 * reason the account/alert chips above reopen their own integration in place
 * rather than linking out — so the old `window.open('/accounts/account-form...')`
 * hand-off (#13) can't be the way to pick a default channel either. Saves the
 * same way MessagingIntegrationTile's own Map Channel modal does.
 */
const TeamsDefaultChannelDialog = ({ open, onClose, onSaved }) => {
  const [installation, setInstallation] = useState(null);
  const [teamOptions, setTeamOptions] = useState([]);
  const [teamVal, setTeamVal] = useState('');
  const [channelsValues, setChannelsValues] = useState(null);
  const [isLoading, setIsLoading] = useState(false);
  const [isSaving, setIsSaving] = useState(false);

  useEffect(() => {
    if (!open) {
      setInstallation(null);
      setTeamOptions([]);
      setTeamVal('');
      setChannelsValues(null);
      return undefined;
    }
    let cancelled = false;
    setIsLoading(true);
    Promise.all([apiAccount.getMessagingInstallations('ms_teams'), apiAccount.getNotificationChannelList('ms_teams')])
      .then(([installRes, channelRes]) => {
        if (cancelled) return;
        setInstallation(installRes?.data?.[0] || null);
        setTeamOptions((channelRes?.data?.data || []).map((item) => ({ value: item.id, label: item.name, channels: item.channels })));
      })
      .catch(() => {
        if (!cancelled) snackbar.error('Failed to load Microsoft Teams channels');
      })
      .finally(() => {
        if (!cancelled) setIsLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [open]);

  const handleSave = async () => {
    if (!installation?.id || !teamVal || !channelsValues?.id) return;
    setIsSaving(true);
    try {
      const team = teamOptions.find((t) => t.value === teamVal);
      const res = await apiIntegrations.addIntegrations({
        integration_name: 'ms_teams',
        integration_config_name: installation._integration_name,
        integration_config_values: [
          { name: 'default_team_id', value: teamVal },
          { name: 'default_team_name', value: team?.label || '' },
          { name: 'default_channel_id', value: channelsValues.id },
          { name: 'default_channel_name', value: channelsValues.name || '' },
        ],
        account_ids: [],
        source: 'user',
        skip_validation: true,
        integration_id: installation.id,
      });
      if (res?.data?.data?.integrations_create_config?.id) {
        snackbar.success('Microsoft Teams default channel set');
        onSaved?.();
        onClose();
      } else {
        snackbar.error('Failed to set the default channel');
      }
    } catch {
      snackbar.error('Failed to set the default channel');
    } finally {
      setIsSaving(false);
    }
  };

  return (
    <Modal
      width='md'
      open={open}
      handleClose={onClose}
      title='Microsoft Teams - pick a default channel'
      loader={isLoading}
      actionButtons={
        <Box sx={{ display: 'flex', justifyContent: 'flex-end', gap: ds.space[3], p: `${ds.space[3]} ${ds.space[5]}` }}>
          <Button id='cancel-teams-default-channel-btn' size='md' tone='secondary' onClick={onClose} disabled={isSaving}>
            Cancel
          </Button>
          <Button
            id='save-teams-default-channel-btn'
            size='md'
            tone='primary'
            disabled={isSaving || isLoading || !installation?.id || !teamVal || !channelsValues?.id}
            onClick={handleSave}
            loading={isSaving}
          >
            Save
          </Button>
        </Box>
      }
    >
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4], padding: `${ds.space[4]} ${ds.space[5]}` }}>
        <Select
          id='setup-teams-default-channel'
          label='Channel'
          required
          value={teamVal && channelsValues?.value ? teamsValue(teamVal, channelsValues.value) : ''}
          grouped
          defaultGroupsOpen
          options={teamsChannelOptions(
            teamOptions.map((t) => ({ value: t.value, label: t.label, channels: (t.channels || []).map((c) => ({ value: c.id, label: c.name })) }))
          )}
          onChange={(next) => {
            const { teamId, channelId } = splitTeamsValue(next);
            const team = teamOptions.find((t) => t.value === teamId);
            const channel = team?.channels?.find((c) => c.id === channelId);
            setTeamVal(teamId);
            setChannelsValues(channel ? { label: channel.name, value: channel.id, name: channel.name, id: channel.id } : null);
          }}
          disabled={isLoading}
          placeholder={isLoading ? 'Loading…' : 'Select channel'}
        />
      </Box>
    </Modal>
  );
};

export default TeamsDefaultChannelDialog;
