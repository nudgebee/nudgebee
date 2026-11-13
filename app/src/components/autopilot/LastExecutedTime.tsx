import React from 'react';
import { Typography } from '@mui/material';
import Tooltip from '@ui/Tooltip';
import DateTime, { formatClock } from '@shared/format/Datetime';
import { ds } from '@utils/colors';

interface Props {
  lastExecutedTime?: string | null;
  lastScheduleTime?: string | null;
}

// A scheduled run that finds nothing to apply leaves last_executed_time empty,
// so an empty value alone reads the same as a schedule that never fired.
// last_schedule_time is written on every run, so show it when nothing has
// executed yet.
export default function LastExecutedTime({ lastExecutedTime, lastScheduleTime }: Props) {
  if (lastExecutedTime || !lastScheduleTime) {
    return <DateTime value={lastExecutedTime || null} />;
  }
  // "Checked" sits outside DateTime so a narrow column breaks the line before
  // the time ("3h 12m ago") instead of inside it.
  return (
    <Tooltip title={`Last checked ${formatClock(lastScheduleTime)}. No changes have been applied yet.`}>
      <span data-testid='auto-optimize-last-checked'>
        <Typography component='span' sx={{ color: ds.gray[500], fontSize: ds.text.small, fontWeight: ds.weight.regular }}>
          Checked
        </Typography>{' '}
        <DateTime value={lastScheduleTime} showTooltip={false} sxSecondary sx={{ whiteSpace: 'nowrap' }} />
      </span>
    </Tooltip>
  );
}
