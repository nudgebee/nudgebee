import React, { useState, useEffect } from 'react';
import PropTypes from 'prop-types';
import { Box } from '@mui/material';
import { Modal } from '@ui/Modal';
import { Button } from '@ui/Button';
import { toast as snackbar } from '@ui/Toast';
import { ds } from '@utils/colors';
import apiIntegrations from '@api1/integrations';
import LLMDefaultsSummary from '@components/llm/LLMDefaultsSummary';

/**
 * Delete confirmation for a v2 credential. Asks api-server what the delete
 * does to each account first and shows it; Delete stays disabled while that is
 * unknown or when accounts would be left with no LLM (api-server refuses that
 * delete anyway — this just says so before the click).
 */
const DeleteCredentialDialog = ({ credential, onClose, onDeleted }) => {
  const [impact, setImpact] = useState({ loading: true });
  const [deleting, setDeleting] = useState(false);

  useEffect(() => {
    if (!credential?.id) {
      return;
    }
    let cancelled = false;
    setImpact({ loading: true });
    apiIntegrations
      .checkLLMDefaults({ op: 'delete', integration_id: credential.id })
      .then((report) => !cancelled && setImpact(report ? { report } : { error: 'Could not check which accounts this affects' }))
      .catch((err) => !cancelled && setImpact({ error: err?.message || 'Could not check which accounts this affects' }));
    return () => {
      cancelled = true;
    };
  }, [credential?.id]);

  const refused = (impact.report?.blocked || []).length > 0;
  const blocked = impact.loading || !!impact.error || refused;

  const handleDelete = () => {
    setDeleting(true);
    apiIntegrations
      .deleteIntegrations({ integration_config_name: credential.name, integration_name: 'llm', source: credential.source || 'user' })
      .then((res) => {
        if (res?.data?.data?.integrations_delete_config?.status === 'success') {
          snackbar.success(`Deleted "${credential.name}"`);
          onDeleted?.();
        } else {
          snackbar.error(res?.data?.errors?.[0]?.message || `Failed to delete "${credential.name}"`);
        }
      })
      .catch(() => snackbar.error(`Failed to delete "${credential.name}"`))
      .finally(() => setDeleting(false));
  };

  return (
    <Modal
      open={!!credential}
      handleClose={deleting ? () => {} : onClose}
      title='Delete LLM credential'
      width='md'
      loader={deleting}
      actionButtons={
        <>
          <Button id='delete-credential-cancel-btn' tone='secondary' onClick={onClose} disabled={deleting}>
            {refused ? 'Close' : 'Cancel'}
          </Button>
          {!refused && (
            <Button id='delete-credential-confirm-btn' tone='danger' loading={deleting} disabled={blocked} onClick={handleDelete}>
              Delete
            </Button>
          )}
        </>
      }
    >
      {!refused && `Are you sure you want to delete "${credential?.name || ''}"? This action cannot be undone.`}
      {impact.loading && <Box sx={{ mt: ds.space[2], color: ds.gray[600] }}>Checking which accounts this affects…</Box>}
      {impact.error && <Box sx={{ mt: ds.space[2], color: ds.gray[600] }}>{impact.error}</Box>}
      {impact.report && (
        <Box data-testid='delete-credential-llm-impact' sx={{ mt: refused ? 0 : ds.space[4] }}>
          <LLMDefaultsSummary report={impact.report} action='delete' />
        </Box>
      )}
    </Modal>
  );
};

DeleteCredentialDialog.propTypes = {
  credential: PropTypes.object.isRequired,
  onClose: PropTypes.func.isRequired,
  onDeleted: PropTypes.func,
};

export default DeleteCredentialDialog;
