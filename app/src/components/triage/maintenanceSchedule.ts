import type { MaintenanceDay, MaintenanceOnce, MaintenanceSchedule, MaintenanceWindow } from '@api1/triage';

// Rule type and action of a maintenance-window triage rule (#44131). An alert that matches
// the rule and fires inside one of its windows sends no notifications; its priority is unchanged.
export const MAINTENANCE_RULE_TYPE = 'maintenance_window';
export const MAINTENANCE_ACTION = 'pause_notifications';

// The server refuses more than this many windows on one rule.
export const MAX_MAINTENANCE_WINDOWS = 14;

// The server refuses a one-time window longer than this.
export const MAX_ONCE_DAYS = 14;

// A new one-time window lasts this long by default.
const DEFAULT_ONCE_HOURS = 2;

// "Repeats weekly" (schedule.windows) or "One time" (schedule.once).
export type MaintenanceMode = 'weekly' | 'once';

export const MAINTENANCE_DAYS: { value: MaintenanceDay; label: string }[] = [
  { value: 'mon', label: 'Mon' },
  { value: 'tue', label: 'Tue' },
  { value: 'wed', label: 'Wed' },
  { value: 'thu', label: 'Thu' },
  { value: 'fri', label: 'Fri' },
  { value: 'sat', label: 'Sat' },
  { value: 'sun', label: 'Sun' },
];

const DAY_ORDER: Record<string, number> = Object.fromEntries(MAINTENANCE_DAYS.map((d, i) => [d.value, i]));
const DAY_LABEL: Record<string, string> = Object.fromEntries(MAINTENANCE_DAYS.map((d) => [d.value, d.label]));

const HHMM = /^([01]\d|2[0-3]):[0-5]\d$/;

export const isValidTime = (t: string): boolean => HHMM.test(t.trim());

// Used when the browser cannot list its time zones (Intl.supportedValuesOf is missing on
// older engines). The saved zone is always added by the caller, so editing still works.
const FALLBACK_TIME_ZONES = [
  'UTC',
  'America/Los_Angeles',
  'America/Denver',
  'America/Chicago',
  'America/New_York',
  'America/Sao_Paulo',
  'Europe/London',
  'Europe/Berlin',
  'Europe/Paris',
  'Africa/Johannesburg',
  'Asia/Dubai',
  'Asia/Kolkata',
  'Asia/Singapore',
  'Asia/Shanghai',
  'Asia/Tokyo',
  'Australia/Sydney',
];

export function listTimeZones(): string[] {
  let zones: string[] = [];
  try {
    const supported = (Intl as unknown as { supportedValuesOf?: (key: string) => string[] }).supportedValuesOf;
    zones = typeof supported === 'function' ? supported('timeZone') : [];
  } catch {
    zones = [];
  }
  if (!zones.length) zones = FALLBACK_TIME_ZONES;
  // Some engines leave UTC out of the list; it is the most common choice for ops schedules.
  return zones.includes('UTC') ? zones : ['UTC', ...zones];
}

export function defaultTimeZone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC';
  } catch {
    return 'UTC';
  }
}

export const newMaintenanceWindow = (): MaintenanceWindow => ({ days: ['sun'], start: '02:00', end: '06:00' });

export const newMaintenanceSchedule = (timezone: string = defaultTimeZone()): MaintenanceSchedule => ({
  timezone,
  windows: [newMaintenanceWindow()],
});

export const scheduleMode = (schedule: MaintenanceSchedule): MaintenanceMode => (schedule.once ? 'once' : 'weekly');

// One-time times are wall-clock values in the schedule's zone, "YYYY-MM-DDTHH:MM", with no
// offset. They are never converted through the browser's zone.
const LOCAL_DATETIME = /^(\d{4})-(\d{2})-(\d{2})T([01]\d|2[0-3]):([0-5]\d)$/;
const MINUTE_MS = 60 * 1000;
const HOUR_MS = 60 * MINUTE_MS;
const DAY_MS = 24 * HOUR_MS;

// wallClockMs reads a wall-clock value as if it were UTC, so two values in the same zone can be
// compared and subtracted. Null when it is not a real "YYYY-MM-DDTHH:MM" date-time.
export function wallClockMs(value: string): number | null {
  const m = LOCAL_DATETIME.exec((value || '').trim());
  if (!m) return null;
  const [y, mo, d, h, mi] = m.slice(1).map(Number);
  const ms = Date.UTC(y, mo - 1, d, h, mi);
  const check = new Date(ms);
  if (check.getUTCFullYear() !== y || check.getUTCMonth() !== mo - 1 || check.getUTCDate() !== d) return null;
  return ms;
}

const fromWallClockMs = (ms: number): string => new Date(ms).toISOString().slice(0, 16);

// nowInTimeZone is the current wall-clock time in a zone, rounded down to the minute.
export function nowInTimeZone(timezone: string, now: Date = new Date()): string {
  try {
    const parts = new Intl.DateTimeFormat('en-US', {
      timeZone: timezone || 'UTC',
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      hourCycle: 'h23',
    }).formatToParts(now);
    const get = (type: string) => parts.find((p) => p.type === type)?.value ?? '';
    // Some engines print midnight as "24" even with h23.
    const hour = get('hour') === '24' ? '00' : get('hour');
    const value = `${get('year')}-${get('month')}-${get('day')}T${hour}:${get('minute')}`;
    if (wallClockMs(value) !== null) return value;
  } catch {
    // Unknown zone: fall through to UTC.
  }
  return fromWallClockMs(Math.floor(now.getTime() / MINUTE_MS) * MINUTE_MS);
}

// newOnceWindow: starts now (in the schedule's zone) and lasts two hours.
export function newOnceWindow(timezone: string, now: Date = new Date()): MaintenanceOnce {
  const start = nowInTimeZone(timezone, now);
  return { start, end: fromWallClockMs((wallClockMs(start) as number) + DEFAULT_ONCE_HOURS * HOUR_MS) };
}

// parseSchedule reads a rule's schedule as the server returns it (object, or a JSON string
// for safety), or null when the rule has none / it is not shaped like one.
export function parseSchedule(raw: unknown): MaintenanceSchedule | null {
  let value = raw;
  if (typeof value === 'string') {
    try {
      value = JSON.parse(value);
    } catch {
      return null;
    }
  }
  if (!value || typeof value !== 'object' || Array.isArray(value)) return null;
  const obj = value as Record<string, unknown>;
  const timezone = typeof obj.timezone === 'string' ? obj.timezone : '';
  if (obj.once && typeof obj.once === 'object' && !Array.isArray(obj.once)) {
    const once = obj.once as Record<string, unknown>;
    return {
      timezone,
      once: { start: typeof once.start === 'string' ? once.start : '', end: typeof once.end === 'string' ? once.end : '' },
    };
  }
  if (!Array.isArray(obj.windows)) return null;
  return {
    timezone,
    windows: obj.windows
      .filter((w): w is Record<string, unknown> => Boolean(w) && typeof w === 'object')
      .map((w) => ({
        days: Array.isArray(w.days) ? (w.days.filter((d) => typeof d === 'string' && d in DAY_ORDER) as MaintenanceDay[]) : [],
        start: typeof w.start === 'string' ? w.start : '',
        end: typeof w.end === 'string' ? w.end : '',
      })),
  };
}

// validateOnce: both times present, start before end, at most 14 days, and the end still
// ahead of the current time in the schedule's zone.
function validateOnce(once: MaintenanceOnce, timezone: string, now: Date): string | null {
  const start = wallClockMs(once.start);
  const end = wallClockMs(once.end);
  if (start === null) return 'Choose a start date and time';
  if (end === null) return 'Choose an end date and time';
  if (end <= start) return 'The end must be after the start';
  if (end - start > MAX_ONCE_DAYS * DAY_MS) return `A one-time window can last at most ${MAX_ONCE_DAYS} days`;
  if (end <= (wallClockMs(nowInTimeZone(timezone, now)) as number)) return 'The end must be in the future';
  return null;
}

// validateSchedule mirrors the server's checks so the form can say what is wrong before
// saving. Returns the first problem, or null.
export function validateSchedule(schedule: MaintenanceSchedule, now: Date = new Date()): string | null {
  if (!schedule.timezone) return 'Choose a time zone for the maintenance window';
  if (schedule.once) return validateOnce(schedule.once, schedule.timezone, now);
  const windows = schedule.windows ?? [];
  if (!windows.length) return 'Add at least one maintenance window';
  if (windows.length > MAX_MAINTENANCE_WINDOWS) return `A rule can have at most ${MAX_MAINTENANCE_WINDOWS} windows`;
  for (let i = 0; i < windows.length; i++) {
    const w = windows[i];
    const which = windows.length > 1 ? `Window ${i + 1}: ` : '';
    if (!w.days.length) return `${which}pick at least one day`;
    if (!isValidTime(w.start)) return `${which}start time must be HH:MM (24-hour)`;
    if (!isValidTime(w.end)) return `${which}end time must be HH:MM (24-hour)`;
    if (w.start.trim() === w.end.trim()) return `${which}start and end time cannot be the same`;
  }
  return null;
}

const sortDays = (days: MaintenanceDay[]): MaintenanceDay[] => Array.from(new Set(days)).sort((a, b) => DAY_ORDER[a] - DAY_ORDER[b]);

// serializeSchedule is the payload sent to the server: exactly one of `once` or `windows`
// (the editor keeps the weekly rows while "One time" is chosen), days de-duplicated in week
// order, times trimmed.
export function serializeSchedule(schedule: MaintenanceSchedule): MaintenanceSchedule {
  if (schedule.once) {
    return { timezone: schedule.timezone, once: { start: schedule.once.start.trim(), end: schedule.once.end.trim() } };
  }
  return {
    timezone: schedule.timezone,
    windows: (schedule.windows ?? []).map((w) => ({ days: sortDays(w.days), start: w.start.trim(), end: w.end.trim() })),
  };
}

// An end at or before the start runs into the next day.
export const crossesMidnight = (w: MaintenanceWindow): boolean => w.end.trim() <= w.start.trim();

const formatWindow = (w: MaintenanceWindow): string => {
  const days = sortDays(w.days).map((d) => DAY_LABEL[d]);
  return `${days.join(', ')} ${w.start}–${w.end}${crossesMidnight(w) ? ' (next day)' : ''}`;
};

const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];

// "16 Nov 22:00", or "30 Dec 2026 22:00" with the year.
const formatOnceTime = (value: string, withYear: boolean): string => {
  const m = LOCAL_DATETIME.exec(value.trim());
  if (!m) return value;
  const [, y, mo, d, h, mi] = m;
  return `${Number(d)} ${MONTHS[Number(mo) - 1]}${withYear ? ` ${y}` : ''} ${h}:${mi}`;
};

// Same text as the server: the year is shown only when start and end fall in different years.
const formatOnce = (once: MaintenanceOnce): string => {
  const withYear = once.start.trim().slice(0, 4) !== once.end.trim().slice(0, 4);
  return `${formatOnceTime(once.start, withYear)} – ${formatOnceTime(once.end, withYear)}`;
};

// formatScheduleSummary: "Sun 02:00–06:00 Asia/Dubai" (several windows are joined with "; "),
// or for a one-time window "16 Nov 22:00 – 17 Nov 01:00 Asia/Dubai".
export function formatScheduleSummary(schedule: MaintenanceSchedule | null): string {
  if (!schedule) return '';
  if (schedule.once) return `${formatOnce(schedule.once)} ${schedule.timezone}`.trim();
  if (!schedule.windows?.length) return '';
  return `${schedule.windows.map(formatWindow).join('; ')} ${schedule.timezone}`.trim();
}
