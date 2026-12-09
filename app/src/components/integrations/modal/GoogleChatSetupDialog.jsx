import React, { useCallback, useEffect, useMemo, useState } from 'react';
import { Box, Typography } from '@mui/material';
import { Modal } from '@ui/Modal';
import { Button } from '@ui/Button';
import { Label } from '@ui/Label';
import { toast as snackbar } from '@ui/Toast';
import apiIntegrations from '@api1/integrations';
import GoogleChatPermissionStatus from '@components/integrations/GoogleChatPermissionStatus';
import { ds } from 'src/utils/colors';

const GOOGLE_CHAT_SPACE_TYPE = 'google_chat_space';
const SPACE_ID_PATTERN = /^spaces\/[A-Za-z0-9_-]+$/;

const configOf = (raw) => {
  try {
    const arr = typeof raw === 'string' ? JSON.parse(raw) : raw;
    return Array.isArray(arr) ? Object.fromEntries(arr.map((c) => [c?.name, c?.value])) : {};
  } catch {
    return {};
  }
};

// A GraphQL action resolves on a backend error, carrying it in the body.
const gqlErrorOf = (response) => response?.errors?.[0]?.message || response?.data?.errors?.[0]?.message || response?.message || '';

const upsertSpace = (spaceId, values, integrationId) =>
  apiIntegrations.addIntegrations({
    integration_name: GOOGLE_CHAT_SPACE_TYPE,
    integration_config_name: spaceId,
    integration_config_values: values,
    account_ids: [],
    source: 'user',
    skip_validation: true,
    ...(integrationId ? { integration_id: integrationId } : {}),
  });

/**
 * Google Chat, done from /setup. Connecting starts on Google's side: the bot,
 * once added to a space, posts a Connect card whose link carries the space id.
 * A locked user following that link is carried back here with the id intact
 * (see `setupRedirectTarget` in SetupGateContext), arriving as `pendingSpace`,
 * and binds it with the same write GoogleChatSpacesPanel's own Connect makes.
 * Picking a default space is the same `is_default` write as that panel's
 * "Set as default"; a single bound space is the default without one.
 */
const GoogleChatSetupDialog = ({ open, onClose, onSaved, pendingSpace, canConnect, brandTitle }) => {
  const [spaces, setSpaces] = useState([]);
  const [loading, setLoading] = useState(false);
  // Whether the space list has answered at least once — until it has, a
  // pending space can't be told apart from one that's already bound.
  const [loaded, setLoaded] = useState(false);
  const [busy, setBusy] = useState('');

  const loadSpaces = useCallback(async () => {
    setLoading(true);
    try {
      const res = await apiIntegrations.listIntegrations({ type: GOOGLE_CHAT_SPACE_TYPE, limit: 200 });
      const rows = res?.data?.data?.integrations_list?.rows || [];
      setSpaces(
        rows.map((row) => {
          const cfg = configOf(row.integration_config_values);
          return { id: row.id, spaceId: row.name, displayName: cfg.display_name || row.name, isDefault: cfg.is_default === 'true' };
        })
      );
    } catch {
      setSpaces([]);
    } finally {
      setLoading(false);
      setLoaded(true);
    }
  }, []);

  useEffect(() => {
    if (open) loadSpaces();
  }, [open, loadSpaces]);

  const pendingValid = Boolean(pendingSpace?.spaceId && SPACE_ID_PATTERN.test(pendingSpace.spaceId));
  const showPending = pendingValid && loaded && !spaces.some((s) => s.spaceId === pendingSpace.spaceId);
  const defaultSpaceId = useMemo(() => (spaces.length === 1 ? spaces[0].spaceId : spaces.find((s) => s.isDefault)?.spaceId), [spaces]);

  const handleConnect = async () => {
    setBusy(pendingSpace.spaceId);
    try {
      const res = await upsertSpace(pendingSpace.spaceId, [
        { name: 'display_name', value: pendingSpace.displayName || '' },
        { name: 'space_type', value: 'SPACE' },
      ]);
      const gqlError = gqlErrorOf(res);
      if (gqlError) {
        if (gqlError.toLowerCase().includes('already exists')) {
          snackbar.warning(
            brandTitle ? `This space is already bound to a ${brandTitle} organization.` : 'This space is already bound to another organization.'
          );
        } else {
          snackbar.error(gqlError);
        }
      } else if (res?.data?.data?.integrations_create_config?.id) {
        snackbar.success('Space connected.');
        onSaved?.();
      }
      await loadSpaces();
    } catch (err) {
      snackbar.error(err?.message || 'Failed to connect this space.');
    } finally {
      setBusy('');
    }
  };

  // One default per tenant: set the new one, then clear the old one best-effort
  // (the sender still resolves deterministically if that second write fails).
  const handleMakeDefault = async (space) => {
    setBusy(space.spaceId);
    try {
      const res = await upsertSpace(space.spaceId, [{ name: 'is_default', value: 'true' }], space.id);
      const gqlError = gqlErrorOf(res);
      if (gqlError) {
        snackbar.error(gqlError);
        return;
      }
      const previous = spaces.find((s) => s.isDefault && s.spaceId !== space.spaceId);
      if (previous) {
        try {
          await upsertSpace(previous.spaceId, [{ name: 'is_default', value: 'false' }], previous.id);
        } catch {
          // ignore
        }
      }
      snackbar.success(`“${space.displayName}” is now the default space.`);
      onSaved?.();
      await loadSpaces();
    } catch (err) {
      snackbar.error(err?.message || 'Failed to set the default space.');
    } finally {
      setBusy('');
    }
  };

  const brandBot = brandTitle ? `the ${brandTitle} bot` : 'the bot';

  return (
    <Modal
      open={open}
      handleClose={onClose}
      width='md'
      title='Connect Google Chat'
      subtitle={`Connects through ${brandBot} — nothing to sign into here.`}
      loader={loading}
      actionButtons={
        <Box sx={{ display: 'flex', justifyContent: 'flex-end', gap: ds.space[3], p: `${ds.space[3]} ${ds.space[5]}` }}>
          <Button id='close-gchat-setup-btn' tone='secondary' size='md' onClick={onClose}>
            Close
          </Button>
        </Box>
      }
    >
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4], p: ds.space[5], pt: 0 }}>
        <Typography sx={{ fontSize: ds.text.body, color: ds.gray[700], lineHeight: 1.5 }}>
          Add {brandBot} to a Google Chat space. It posts a Connect card there — open the card&apos;s link, and the space shows up here to connect.
        </Typography>
        <GoogleChatPermissionStatus />

        {showPending && (
          <Box
            data-testid='setup-gchat-pending-space'
            sx={{
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'space-between',
              gap: ds.space[3],
              p: ds.space[3],
              border: `1px solid ${ds.gray[300]}`,
              borderRadius: ds.radius.md,
            }}
          >
            <Box sx={{ minWidth: 0 }}>
              <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
                <Typography sx={{ fontSize: ds.text.body, fontWeight: ds.weight.semibold }}>
                  {pendingSpace.displayName || pendingSpace.spaceId}
                </Typography>
                <Label tone='warning' text='Pending' size='sm' />
              </Box>
              <Typography sx={{ fontSize: ds.text.small, color: ds.gray[600] }} noWrap title={pendingSpace.spaceId}>
                {pendingSpace.spaceId}
              </Typography>
            </Box>
            {canConnect ? (
              <Button id='setup-gchat-connect-btn' size='sm' tone='primary' loading={busy === pendingSpace.spaceId} onClick={handleConnect}>
                Connect
              </Button>
            ) : (
              <Typography sx={{ fontSize: ds.text.small, color: ds.gray[600] }}>Ask a tenant admin to connect</Typography>
            )}
          </Box>
        )}

        {spaces.length > 0 && (
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
            <Typography sx={{ fontSize: ds.text.small, fontWeight: ds.weight.semibold, color: ds.gray[700] }}>Connected spaces</Typography>
            {spaces.map((space, index) => (
              <Box
                key={space.spaceId}
                data-testid='setup-gchat-space'
                sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: ds.space[3], py: ds.space[1] }}
              >
                <Typography sx={{ fontSize: ds.text.body, minWidth: 0 }} noWrap title={space.spaceId}>
                  {space.displayName}
                </Typography>
                {space.spaceId === defaultSpaceId ? (
                  <Label tone='info' text='Default' size='sm' />
                ) : canConnect ? (
                  <Button
                    id={`setup-gchat-make-default-btn-${index}`}
                    size='sm'
                    tone='secondary'
                    loading={busy === space.spaceId}
                    onClick={() => handleMakeDefault(space)}
                  >
                    Make default
                  </Button>
                ) : null}
              </Box>
            ))}
          </Box>
        )}
      </Box>
    </Modal>
  );
};

export default GoogleChatSetupDialog;
