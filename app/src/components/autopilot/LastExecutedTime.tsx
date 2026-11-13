import React from 'react';
import Tooltip from '@ui/Tooltip';
import DateTime, { formatClock } from '@shared/format/Datetime';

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
  return (
    <Tooltip title={`Last checked ${formatClock(lastScheduleTime)}. No changes have been applied yet.`}>
      <span data-testid='auto-optimize-last-checked'>
        <DateTime value={lastScheduleTime} prefix='Checked' showTooltip={false} sxSecondary />
      </span>
    </Tooltip>
  );
}
