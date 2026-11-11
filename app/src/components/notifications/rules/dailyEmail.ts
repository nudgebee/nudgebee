import { Rule, isEnded, isPaused } from './model';

// The daily email's send time is stored as a whole UTC hour; people see and pick
// it in their own time.

export const DEFAULT_DAILY_EMAIL_HOUR_UTC = 5;
export const MAX_SUBJECT_PREFIX = 20;

const timeOf = (utcHour: number, day: Date = new Date()): Date => {
  const d = new Date(day);
  d.setUTCHours(utcHour, 0, 0, 0);
  return d;
};

// "10:30 AM" for 05 UTC in India, using today's date for daylight saving.
export const formatUtcHour = (utcHour: number): string => timeOf(utcHour).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' });

// All 24 hours, labelled in local time and listed in local order.
export const hourOptions = (): { value: string; label: string }[] =>
  Array.from({ length: 24 }, (_, utcHour) => {
    const local = timeOf(utcHour);
    return { value: String(utcHour), label: formatUtcHour(utcHour), order: local.getHours() * 60 + local.getMinutes() };
  })
    .sort((a, b) => a.order - b.order)
    .map(({ value, label }) => ({ value, label }));

// "today, 10:30 AM" or "tomorrow, 10:30 AM": the next time the hour comes round.
export const nextSendLabel = (utcHour: number, now: Date = new Date()): string => {
  const next = timeOf(utcHour, now);
  if (next.getTime() <= now.getTime()) next.setUTCDate(next.getUTCDate() + 1);
  const sameDay = next.toDateString() === now.toDateString();
  return `${sameDay ? 'today' : 'tomorrow'}, ${next.toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' })}`;
};

// The viewer's time zone name, e.g. "India Standard Time".
export const localZoneName = (): string => {
  const part = new Intl.DateTimeFormat([], { timeZoneName: 'long' }).formatToParts(new Date()).find((p) => p.type === 'timeZoneName');
  return part?.value || 'your time zone';
};

// Line breaks and other control characters are dropped and the length capped,
// as the server does, so what is typed is what is saved.
export const cleanSubjectPrefix = (value: string): string =>
  Array.from(value.replace(/\p{Cc}/gu, ''))
    .slice(0, MAX_SUBJECT_PREFIX)
    .join('');

// Whether the tenant's Daily email rule stops the scheduled emails right now:
// Don't send (for good or until a date), or a Send rule that is paused.
export const dailyEmailOff = (rule: Rule | undefined, now = Date.now()): boolean =>
  !!rule && rule.active !== false && ((rule.action === 'drop' && !isEnded(rule, now)) || isPaused(rule, now));

// The extra address and the left-out users a Daily email rule names.
export const dailyEmailRecipients = (rule: Rule | undefined): { also: string[]; excluded: string[] } => {
  const channels = rule?.mappings.find((m) => m.platform === 'email')?.channels;
  if (!channels) return { also: [], excluded: [] };
  if (Array.isArray(channels)) return { also: channels.filter(Boolean), excluded: [] };
  return { also: (channels.emails || []).filter(Boolean), excluded: (channels.exclusion_emails || []).filter(Boolean) };
};
