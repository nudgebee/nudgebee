import dayjs, { type Dayjs } from 'dayjs';

// Mirrors validateEndDate in the optimizer service. A saved end date always passes,
// so a rule past its end date stays editable.
export const getEndDateError = (end?: Dayjs | null, start?: Dayjs | null, savedEndAt?: string | null, now: Dayjs = dayjs()): string => {
  if (!end) return '';
  if (!end.isValid()) return 'Enter a valid End Date';
  if (savedEndAt && end.isSame(dayjs(savedEndAt), 'second')) return '';
  if (!end.isAfter(now)) return 'End Date must be in the future';
  if (start?.isValid() && !end.isAfter(start)) return 'End Date must be after the Start Date';
  return '';
};
