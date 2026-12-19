import dayjs from 'dayjs';
import { getEndDateError } from '@components/autopilot/form/endDateValidation';

const now = dayjs('2026-11-04T12:00:00Z');
const start = dayjs('2026-11-04T11:30:00Z');

describe('getEndDateError', () => {
  it('allows no End Date', () => {
    expect(getEndDateError(null, start, null, now)).toBe('');
  });

  it('refuses an End Date before the Start Date', () => {
    expect(getEndDateError(dayjs('2026-11-02T10:00:00Z'), start, null, now)).toMatch(/End Date/);
  });

  it('refuses an End Date already in the past, even after the Start Date', () => {
    expect(getEndDateError(dayjs('2026-11-04T11:45:00Z'), start, null, now)).toBe('End Date must be in the future');
  });

  it('refuses a future End Date that is not after a later Start Date', () => {
    const laterStart = dayjs('2026-11-06T00:00:00Z');
    expect(getEndDateError(dayjs('2026-11-05T00:00:00Z'), laterStart, null, now)).toBe('End Date must be after the Start Date');
  });

  it('refuses changing a saved End Date to another past date', () => {
    expect(getEndDateError(dayjs('2026-11-03T10:00:00Z'), start, '2026-11-02T10:00:00Z', now)).toBe('End Date must be in the future');
  });

  it('keeps a rule past its End Date editable when the date is untouched', () => {
    const saved = '2026-11-02T10:00:00.123456Z';
    expect(getEndDateError(dayjs(saved), start, saved, now)).toBe('');
  });

  it('accepts a valid End Date', () => {
    expect(getEndDateError(dayjs('2026-11-05T10:00:00Z'), start, null, now)).toBe('');
  });

  it('ignores an unreadable Start Date', () => {
    expect(getEndDateError(dayjs('2026-11-05T10:00:00Z'), dayjs('not a date'), null, now)).toBe('');
  });

  it('names an unparsable date rather than failing on submit', () => {
    expect(getEndDateError(dayjs('not a date'), start, null, now)).toBe('Enter a valid End Date');
  });
});
