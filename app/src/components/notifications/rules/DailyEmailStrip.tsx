import React from 'react';
import { Box, Typography } from '@mui/material';
import { Button as DsButton } from '@ui/Button';
import { ds } from '@utils/colors';

interface Props {
  off: boolean;
  sendTime: string;
  nextSend: string;
  canEdit: boolean;
  canSend: boolean;
  onSettings: () => void;
  onTurnOn: () => void;
  onSendNow: () => void;
}

// Shown above the rules table for the Daily email type, with or without a rule:
// when the daily email goes out, and the way to change it or send it now.
const DailyEmailStrip: React.FC<Props> = ({ off, sendTime, nextSend, canEdit, canSend, onSettings, onTurnOn, onSendNow }) => (
  <Box sx={{ px: ds.space[5], pt: ds.space[3] }}>
    <Box
      id='daily-email-strip'
      sx={{
        display: 'flex',
        alignItems: 'center',
        flexWrap: 'wrap',
        gap: `${ds.space[1]} ${ds.space[2]}`,
        padding: `${ds.space[1]} ${ds.space[1]} ${ds.space[1]} ${ds.space[3]}`,
        borderRadius: ds.radius.md,
        backgroundColor: ds.background[200],
        fontSize: ds.text.body,
        color: ds.gray[600],
      }}
    >
      <Box component='span' sx={{ flex: 1, minWidth: 220, lineHeight: 1.7 }}>
        <Typography component='span' sx={{ fontSize: ds.text.body, fontWeight: ds.weight.semibold, color: ds.gray[700] }}>
          {off ? 'The daily email is off.' : `Sent every day at ${sendTime}`}
        </Typography>
        {off ? ' You can still send it whenever you want.' : ` (your time). Next one: ${nextSend}.`}
      </Box>
      {canEdit && (
        <DsButton id={off ? 'daily-email-turn-on' : 'daily-email-settings-open'} tone='ghost' size='sm' onClick={off ? onTurnOn : onSettings}>
          {off ? 'Turn on' : 'Settings'}
        </DsButton>
      )}
      {canSend && (
        <DsButton id='daily-email-send-now' tone='secondary' size='sm' onClick={onSendNow}>
          Send now
        </DsButton>
      )}
    </Box>
  </Box>
);

export default DailyEmailStrip;
