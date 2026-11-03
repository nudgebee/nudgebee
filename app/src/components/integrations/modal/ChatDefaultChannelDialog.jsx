import React, { useEffect, useState } from 'react';
import { Box, Typography } from '@mui/material';
import { Modal } from '@ui/Modal';
import { Select } from '@ui/Select';
import { Button } from '@ui/Button';
import { toast as snackbar } from '@ui/Toast';
import apiAccount from '@api1/account';
import apiIntegrations from '@api1/integrations';
import { ds } from 'src/utils/colors';

/**
 * Setup Center's own "Map Channel" step for an already-connected Slack or
 * Discord install — the flat-channel-list counterpart of
 * `TeamsDefaultChannelDialog`. A locked first-time user can only be on /setup,
 * so this saves in place rather than handing off to /accounts/account-form.
 * Saves exactly as MessagingIntegrationTile's own Map Channel modal does:
 * integration installs store `default_channel_id`/`default_channel_name`
 * config values, legacy `messaging_platforms` rows store a `{name, id}` blob.
 */
const ChatDefaultChannelDialog = ({ provider, displayName, open, onClose, onSaved }) => {
  const [installation, setInstallation] = useState(null);
  // More than one install of this app: which one the channel list belongs to
  // is ambiguous, so — like MessagingIntegrationTile, which only ever handles
  // exactly one — nothing is picked here rather than writing to the first.
  const [multipleInstalls, setMultipleInstalls] = useState(false);
  const [channelOptions, setChannelOptions] = useState([]);
  const [channelVal, setChannelVal] = useState('');
  // Discord only: why the channel list is empty (bot in no server, or no
  // permission to see channels), and where to invite it.
  const [channelListHint, setChannelListHint] = useState(null);
  const [isLoading, setIsLoading] = useState(false);
  const [isSaving, setIsSaving] = useState(false);

  useEffect(() => {
    if (!open || !provider) {
      setInstallation(null);
      setMultipleInstalls(false);
      setChannelOptions([]);
      setChannelVal('');
      setChannelListHint(null);
      return undefined;
    }
    let cancelled = false;
    setIsLoading(true);
    Promise.all([apiAccount.getMessagingInstallations(provider), apiAccount.getNotificationChannelList(provider)])
      .then(([installRes, channelRes]) => {
        if (cancelled) return;
        const installs = installRes?.data || [];
        setInstallation(installs.length === 1 ? installs[0] : null);
        setMultipleInstalls(installs.length > 1);
        setChannelOptions((channelRes?.data?.data || []).map((item) => ({ value: item.id, label: item.name })));
        setChannelListHint(
          provider === 'discord' && channelRes?.data?.hint ? { hint: channelRes.data.hint, inviteUrl: channelRes.data.invite_url } : null
        );
      })
      .catch(() => {
        if (!cancelled) snackbar.error(`Failed to load ${displayName} channels`);
      })
      .finally(() => {
        if (!cancelled) setIsLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [open, provider, displayName]);

  const handleSave = async () => {
    const channel = channelOptions.find((o) => o.value === channelVal);
    if (!installation?.id || !channel) return;
    setIsSaving(true);
    try {
      let saved;
      if (installation._origin === 'integration') {
        const res = await apiIntegrations.addIntegrations({
          integration_name: provider,
          integration_config_name: installation._integration_name,
          integration_config_values: [
            { name: 'default_channel_id', value: channel.value },
            { name: 'default_channel_name', value: channel.label || '' },
          ],
          account_ids: [],
          source: 'user',
          skip_validation: true,
          integration_id: installation.id,
        });
        saved = Boolean(res?.data?.data?.integrations_create_config?.id);
      } else {
        const res = await apiAccount.updateMessagingPlatform(installation.id, JSON.stringify({ name: channel.label, id: channel.value }));
        saved = res?.data?.affected_rows === 1;
      }
      if (saved) {
        snackbar.success(`${displayName} default channel set`);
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

  const showDiscordHint = provider === 'discord' && !isLoading && channelOptions.length === 0 && channelListHint;

  return (
    <Modal
      width='md'
      open={open}
      handleClose={onClose}
      title={`${displayName} — pick a default channel`}
      loader={isLoading}
      actionButtons={
        <Box sx={{ display: 'flex', justifyContent: 'flex-end', gap: ds.space[3], p: `${ds.space[3]} ${ds.space[5]}` }}>
          <Button id='cancel-chat-default-channel-btn' size='md' tone='secondary' onClick={onClose} disabled={isSaving}>
            Cancel
          </Button>
          <Button
            id='save-chat-default-channel-btn'
            size='md'
            tone='primary'
            disabled={isSaving || isLoading || !installation?.id || !channelVal}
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
          id='setup-chat-default-channel'
          label='Channel'
          required
          value={channelVal}
          options={channelOptions}
          onChange={setChannelVal}
          disabled={isLoading || multipleInstalls}
          placeholder={isLoading ? 'Loading…' : 'Select channel'}
        />
        {multipleInstalls && (
          <Typography data-testid='setup-chat-multiple-installs' sx={{ fontSize: ds.text.body, color: ds.gray[700], lineHeight: 1.5 }}>
            {`More than one ${displayName} install is connected, so a default channel can't be picked here. Keep one install, then pick its channel.`}
          </Typography>
        )}
        {showDiscordHint && (
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3] }}>
            <Typography sx={{ fontSize: ds.text.body, color: ds.brand[500], lineHeight: 1.5 }}>
              {channelListHint.hint === 'bot_not_in_any_server'
                ? 'The bot is not a member of any Discord server yet. Invite it to a server to see its channels here.'
                : 'The bot is in a server but cannot see any text channels. Grant it View Channels and Send Messages permissions.'}
            </Typography>
            {channelListHint.inviteUrl && (
              <Button
                id='setup-discord-invite-btn'
                size='sm'
                tone='secondary'
                onClick={() => window.open(channelListHint.inviteUrl, '_blank', 'noopener')}
              >
                Open Discord Invite Page
              </Button>
            )}
          </Box>
        )}
      </Box>
    </Modal>
  );
};

export default ChatDefaultChannelDialog;
