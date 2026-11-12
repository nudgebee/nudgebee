import React, { useEffect, useMemo, useState } from 'react';
import { Box, Typography } from '@mui/material';
import { Modal } from '@ui/Modal';
import { Select } from '@ui/Select';
import { Input } from '@ui/Input';
import { Button as DsButton } from '@ui/Button';
import { toast } from '@ui/Toast';
import apiNotifications, { DailyEmailSettings } from '@api1/notification';
import { useBrandingConfig } from '@hooks/useTenantBranding';
import { ds } from '@utils/colors';
import { MAX_SUBJECT_PREFIX, cleanSubjectPrefix, hourOptions, localZoneName, subjectDate } from './dailyEmail';

interface Props {
  open: boolean;
  settings: DailyEmailSettings;
  onClose: () => void;
  onSaved: (settings: DailyEmailSettings) => void;
}

// The tenant's daily email send time and subject prefix, for all three daily emails.
const DailyEmailSettingsModal: React.FC<Props> = ({ open, settings, onClose, onSaved }) => {
  const { title } = useBrandingConfig();
  const options = useMemo(hourOptions, []);
  const [hour, setHour] = useState(String(settings.send_hour_utc));
  const [prefix, setPrefix] = useState(settings.subject_prefix);
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    if (!open) return;
    setHour(String(settings.send_hour_utc));
    setPrefix(settings.subject_prefix);
  }, [open, settings]);

  const save = async () => {
    setSaving(true);
    const res = await apiNotifications.upsertDailyEmailSettings({ send_hour_utc: Number(hour), subject_prefix: prefix.trim() });
    setSaving(false);
    if (res.error || !res.settings) {
      toast.error(res.error || 'Couldn’t save the daily email settings. Try again in a minute.');
      return;
    }
    toast.success('Daily email settings saved');
    onSaved(res.settings);
  };

  const example = [prefix.trim(), title, `· 2 clusters need attention - ${subjectDate()}`].filter(Boolean).join(' ');

  return (
    <Modal
      width='sm'
      open={open}
      handleClose={onClose}
      title='Daily email settings'
      loader={saving}
      backdropClickClose={!saving}
      actionButtons={
        <Box sx={{ display: 'flex', justifyContent: 'flex-end', gap: ds.space[3], p: `${ds.space[3]} ${ds.space[5]}` }}>
          <DsButton id='daily-email-settings-cancel' tone='secondary' onClick={onClose} disabled={saving}>
            Cancel
          </DsButton>
          <DsButton id='daily-email-settings-save' onClick={save} loading={saving}>
            Save
          </DsButton>
        </Box>
      }
    >
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4], padding: `${ds.space[4]} ${ds.space[5]}` }}>
        <Typography sx={{ fontSize: ds.text.body, color: ds.gray[600] }}>
          Applies to all three daily emails: highlights, agent status and events summary. Who gets them is set by the Daily email rule.
        </Typography>
        <Select
          id='daily-email-send-hour'
          label='Send at'
          required
          clearable={false}
          value={hour}
          options={options}
          onChange={(next) => setHour(next)}
          disabled={saving}
          instructionText={`Every day, in your time (${localZoneName()}). Each email covers the 24 hours before it’s sent. A new time starts from its next occurrence; if today’s emails haven’t gone out and the new time passed less than 6 hours ago, they go out within the hour.`}
        />
        <Input
          id='daily-email-subject-prefix'
          label='Subject prefix'
          placeholder='Optional, e.g. [Prod EU]'
          value={prefix}
          onChange={(next: string) => setPrefix(cleanSubjectPrefix(next))}
          disabled={saving}
          instructionText={`Optional, up to ${MAX_SUBJECT_PREFIX} characters. Example subject: ${example}`}
        />
      </Box>
    </Modal>
  );
};

export default DailyEmailSettingsModal;
