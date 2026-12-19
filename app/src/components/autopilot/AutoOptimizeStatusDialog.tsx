import React, { useEffect, useState } from 'react';
import { Box, FormControlLabel, Radio, RadioGroup, Typography } from '@mui/material';
import apiAutoPilot from '@api1/autoPilot';
import { Banner } from '@ui/Banner';
import { Button } from '@ui/Button';
import { Modal } from '@ui/Modal';
import { toast as snackbar } from '@ui/Toast';
import { ds } from '@utils/colors';
import { goLiveNotice, isDryRun, isRunning, needsApproval } from './dryRunStatus';

type EnableMode = 'dry-run' | 'live';

interface AutoOptimizeStatusDialogProps {
  open: boolean;
  rule: any;
  accountId?: string;
  goLive?: boolean;
  waitingForApproval?: boolean;
  onClose: () => void;
  onChanged: () => void;
}

const AutoOptimizeStatusDialog: React.FC<AutoOptimizeStatusDialogProps> = ({
  open,
  rule,
  accountId,
  goLive = false,
  waitingForApproval,
  onClose,
  onChanged,
}) => {
  const [mode, setMode] = useState<EnableMode>('live');
  const [saving, setSaving] = useState(false);
  const disabling = !goLive && isRunning(rule);
  const enabling = !goLive && !disabling;
  const notice = goLiveNotice(rule);

  useEffect(() => {
    if (open) {
      setMode(isDryRun(rule) ? 'dry-run' : 'live');
    }
  }, [open, rule]);

  const action = goLive ? 'Go live' : disabling ? 'Disable' : 'Enable';
  const nextStatus = disabling ? 'Disabled' : enabling && mode === 'dry-run' ? 'Dryrun' : 'Active';
  const doneText = disabling ? 'disabled' : goLive ? 'is now live' : mode === 'dry-run' ? 'enabled in Dry Run' : 'enabled live';
  const failedText = `Failed to update status on autopilot "${rule?.name}"`;

  const handleSubmit = () => {
    setSaving(true);
    apiAutoPilot
      .updateAutoPilotStatus(rule.id, rule.account_id || accountId, nextStatus, nextStatus === 'Active')
      .then((res) => {
        const errors = res?.data?.errors;
        if (errors) {
          snackbar.error(errors[0]?.message || failedText);
          return;
        }
        snackbar.success(`Autopilot "${rule.name}" ${doneText}`);
        onChanged();
        onClose();
      })
      .catch(() => snackbar.error(failedText))
      .finally(() => setSaving(false));
  };

  const option = (value: EnableMode, label: string, hint: string) => (
    <FormControlLabel
      value={value}
      control={<Radio size='small' id={`enable-mode-${value}`} />}
      label={
        <Box>
          <Typography sx={{ fontSize: ds.text.body, color: ds.gray[700] }}>{label}</Typography>
          <Typography sx={{ fontSize: ds.text.small, color: ds.gray[500] }}>{hint}</Typography>
        </Box>
      }
    />
  );

  return (
    <Modal open={open} handleClose={onClose} width='sm' title={goLive ? 'Go live' : `${action} Auto Optimize`}>
      <Box sx={{ pt: ds.space[6], pb: ds.space[2], display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
        {disabling && (
          <Banner
            tone='warning'
            title={`Disable "${rule?.name}"?`}
            message={`This will stop the schedule from running. Existing recommendations are not reverted. You can re-enable any time.${
              waitingForApproval ? ' Its run waiting for approval will be cancelled, so none of its planned changes will be applied.' : ''
            }`}
            surface='section'
          />
        )}
        {goLive && (
          <Banner tone={notice.tone as 'info' | 'warning'} title={`Take "${rule?.name}" live?`} message={notice.message} surface='section' />
        )}
        {enabling && (
          <Typography sx={{ fontSize: ds.text.body, fontWeight: ds.weight.semibold, color: ds.gray[700] }}>{`Enable "${rule?.name}"?`}</Typography>
        )}
        {enabling && (
          <RadioGroup value={mode} onChange={(e) => setMode(e.target.value as EnableMode)} aria-label='Enable mode' sx={{ gap: ds.space[2] }}>
            {option('dry-run', 'Enable in Dry Run', isDryRun(rule) ? 'Was in Dry Run when disabled' : 'Logs changes, applies nothing')}
            {option('live', 'Enable live', needsApproval(rule) ? 'Changes are applied after approval' : 'Changes real workloads')}
          </RadioGroup>
        )}
      </Box>
      <Box sx={{ display: 'flex', gap: ds.space[3], mt: ds.space[6], mb: ds.space[6], justifyContent: 'flex-end' }}>
        <Button id='cancel-toggle-autopilot' tone='secondary' size='md' onClick={onClose}>
          Cancel
        </Button>
        <Button
          id='confirm-toggle-autopilot'
          tone={disabling || (goLive && notice.tone === 'warning') ? 'danger' : 'primary'}
          size='md'
          loading={saving}
          disabled={saving}
          onClick={handleSubmit}
        >
          {action}
        </Button>
      </Box>
    </Modal>
  );
};

export default AutoOptimizeStatusDialog;
