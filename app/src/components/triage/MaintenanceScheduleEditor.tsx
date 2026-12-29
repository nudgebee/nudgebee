import React, { useMemo } from 'react';
import dayjs, { type Dayjs } from 'dayjs';
import { Box, Typography } from '@mui/material';
import AddIcon from '@mui/icons-material/Add';
import { DeleteIconRed } from '@assets';
import SafeIcon from '@shared/icons/SafeIcon';
import { Chip } from '@ui/Chip';
import { Input } from '@ui/Input';
import { Select } from '@ui/Select';
import { Button as DsButton } from '@ui/Button';
import { ToggleGroup } from '@ui/ToggleGroup';
import CustomDateTimePicker from '@shared/widgets/CustomDateTimePicker';
import { ds } from '@utils/colors';
import type { MaintenanceDay, MaintenanceOnce, MaintenanceSchedule, MaintenanceWindow } from '@api1/triage';
import {
  MAINTENANCE_DAYS,
  MAX_MAINTENANCE_WINDOWS,
  type MaintenanceMode,
  crossesMidnight,
  isValidTime,
  listTimeZones,
  newMaintenanceWindow,
  newOnceWindow,
  scheduleMode,
  wallClockMs,
} from './maintenanceSchedule';

const ONCE_FORMAT = 'YYYY-MM-DDTHH:mm';

const MODE_OPTIONS: { value: MaintenanceMode; label: string }[] = [
  { value: 'weekly', label: 'Repeats weekly' },
  { value: 'once', label: 'One time' },
];

// The picker works in dayjs values; the wall-clock digits are carried over as they are, so the
// time means the same thing in the schedule's zone whatever zone the browser is in.
const toPickerValue = (value: string): Dayjs | null => (wallClockMs(value) === null ? null : dayjs(value));
const fromPickerValue = (value: Dayjs | null): string => (value && value.isValid() ? value.format(ONCE_FORMAT) : '');

interface MaintenanceScheduleEditorProps {
  value: MaintenanceSchedule;
  onChange: (next: MaintenanceSchedule) => void;
}

// Schedule of a maintenance-window triage rule: a time zone plus either weekly rows of days
// and a start/end time (an end at or before the start runs into the next day), or one start
// and end date-time for a single, unplanned window.
const MaintenanceScheduleEditor: React.FC<MaintenanceScheduleEditorProps> = ({ value, onChange }) => {
  const zoneOptions = useMemo(() => {
    const zones = listTimeZones();
    // Keep a saved zone selectable even when this browser does not list it.
    if (value.timezone && !zones.includes(value.timezone)) zones.unshift(value.timezone);
    return zones.map((z) => ({ value: z, label: z.replace(/_/g, ' '), searchText: z }));
  }, [value.timezone]);

  const mode = scheduleMode(value);
  const windows = value.windows ?? [];

  // The weekly rows are kept while "One time" is chosen, so switching back loses nothing; only
  // the chosen mode is sent to the server (serializeSchedule).
  const switchMode = (next: MaintenanceMode) => {
    if (next === mode) return;
    if (next === 'once') {
      onChange({ ...value, once: newOnceWindow(value.timezone) });
      return;
    }
    onChange({ timezone: value.timezone, windows: windows.length ? windows : [newMaintenanceWindow()] });
  };

  // A half-typed date is invalid; skipping it lets the picker keep the text while it is typed.
  const updateOnce = (field: keyof MaintenanceOnce, next: Dayjs | null) => {
    if (next && !next.isValid()) return;
    onChange({ ...value, once: { start: '', end: '', ...value.once, [field]: fromPickerValue(next) } });
  };

  const updateWindow = (index: number, patch: Partial<MaintenanceWindow>) =>
    onChange({ ...value, windows: windows.map((w, i) => (i === index ? { ...w, ...patch } : w)) });

  const toggleDay = (index: number, day: MaintenanceDay) => {
    const days = windows[index].days;
    updateWindow(index, { days: days.includes(day) ? days.filter((d) => d !== day) : [...days, day] });
  };

  const removeWindow = (index: number) => onChange({ ...value, windows: windows.filter((_, i) => i !== index) });
  const addWindow = () => onChange({ ...value, windows: [...windows, newMaintenanceWindow()] });

  return (
    <Box display='flex' flexDirection='column' gap={ds.space[4]} data-testid='maintenance-schedule-editor'>
      <Box display='flex' flexDirection='column' gap={ds.space[1]}>
        <ToggleGroup selection='single' size='sm' value={mode} onChange={switchMode} options={MODE_OPTIONS} ariaLabel='Schedule type' />
        <Typography variant='caption' sx={{ color: ds.gray[600] }} data-testid='maintenance-mode-help'>
          {mode === 'once'
            ? 'For unplanned maintenance. The rule stops matching once the end time has passed.'
            : 'For planned maintenance that happens at the same times every week.'}
        </Typography>
      </Box>

      <Select
        label='Time zone'
        required
        size='sm'
        value={value.timezone || null}
        options={zoneOptions}
        onChange={(next) => onChange({ ...value, timezone: next })}
      />

      {mode === 'once' ? (
        <Box sx={{ display: 'flex', gap: ds.space[3], alignItems: 'flex-start' }} data-testid='maintenance-once'>
          <CustomDateTimePicker
            id='maintenance-once-start'
            label='Start'
            required
            size='sm'
            value={toPickerValue(value.once?.start ?? '')}
            onChange={(next: Dayjs | null) => updateOnce('start', next)}
          />
          <CustomDateTimePicker
            id='maintenance-once-end'
            label='End'
            required
            size='sm'
            value={toPickerValue(value.once?.end ?? '')}
            onChange={(next: Dayjs | null) => updateOnce('end', next)}
            helperText={`Times are in ${value.timezone || 'the chosen time zone'}`}
          />
        </Box>
      ) : null}

      {mode === 'weekly' &&
        windows.map((w, i) => {
          const timesValid = isValidTime(w.start) && isValidTime(w.end) && w.start.trim() !== w.end.trim();
          return (
            <Box
              key={i}
              data-testid={`maintenance-window-${i}`}
              sx={{
                display: 'flex',
                flexDirection: 'column',
                gap: ds.space[2],
                p: ds.space[3],
                border: `1px solid ${ds.gray[200]}`,
                borderRadius: ds.radius.lg,
              }}
            >
              <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: ds.space[2] }}>
                <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: ds.space[1] }} role='group' aria-label={`Window ${i + 1} days`}>
                  {MAINTENANCE_DAYS.map((d) => (
                    <Chip key={d.value} variant='filter' size='xs' selected={w.days.includes(d.value)} onClick={() => toggleDay(i, d.value)}>
                      {d.label}
                    </Chip>
                  ))}
                </Box>
                <DsButton
                  tone='ghost'
                  size='xs'
                  composition='icon-only'
                  icon={<SafeIcon src={DeleteIconRed} alt='remove' width={14} height={14} />}
                  aria-label={`Remove window ${i + 1}`}
                  disabled={windows.length <= 1}
                  onClick={() => removeWindow(i)}
                />
              </Box>
              <Box sx={{ display: 'flex', gap: ds.space[3], alignItems: 'flex-start' }}>
                <Input label='Start' value={w.start} onChange={(next) => updateWindow(i, { start: next })} size='sm' placeholder='HH:MM' />
                <Input label='End' value={w.end} onChange={(next) => updateWindow(i, { end: next })} size='sm' placeholder='HH:MM' />
              </Box>
              {timesValid && crossesMidnight(w) ? (
                <Typography variant='caption' sx={{ color: ds.gray[600] }}>
                  Ends at {w.end} the next day
                </Typography>
              ) : null}
            </Box>
          );
        })}

      {mode === 'weekly' ? (
        <Box>
          <DsButton tone='secondary' size='sm' icon={<AddIcon />} onClick={addWindow} disabled={windows.length >= MAX_MAINTENANCE_WINDOWS}>
            Add window
          </DsButton>
        </Box>
      ) : null}
    </Box>
  );
};

export default MaintenanceScheduleEditor;
