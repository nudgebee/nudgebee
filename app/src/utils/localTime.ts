// Times in server-written text, shown in the reader's time zone.
//
// The investigation analysis, evidence highlights and remediation notes are written once, by the server, and state
// their times in UTC: "Nov 18, 2026 06:10:39 UTC" (the LLM prompts' format), "2026-11-18 06:09–06:10 UTC", "Jan 2
// 15:04 UTC", "06:10 UTC" (Go layouts), "2026-11-18T06:00:38Z". The page around them shows the reader's own zone, so
// the same moment read two ways and a client could not match an investigation to the alert in their own tool.
// localizeUtcTimes rewrites each explicitly-UTC time into the reader's zone, keeping its shape and precision, and
// follows it with the UTC time it was ("11:40 IST (06:10 UTC)"), so text copied from the page into a UTC field (a
// cron, a query, a console) still carries the time as written.
//
// Only a time that says it is UTC is touched. A run of text that also holds a clock time without that label
// ("from 23:50 to 00:10 UTC", "06:10 UTC is 01:10 EST", "1:30 hours") is left exactly as written: converting only
// part of it would make the unlabelled time read as local.

import { parseDateValue } from '@shared/format/Datetime';

const MONTH_NAMES = String.raw`Jan(?:uary)?|Feb(?:ruary)?|Mar(?:ch)?|Apr(?:il)?|May|June?|July?|Aug(?:ust)?|Sep(?:t(?:ember)?)?|Oct(?:ober)?|Nov(?:ember)?|Dec(?:ember)?`;
const WEEKDAY_NAMES = String.raw`Mon(?:day)?|Tue(?:s(?:day)?)?|Wed(?:nesday)?|Thu(?:rs(?:day)?)?|Fri(?:day)?|Sat(?:urday)?|Sun(?:day)?`;

// "Tuesday, Nov 18, 2026", "Nov 18", "18 November 2026", "2026-11-18".
const DATE = String.raw`(?:(?:${WEEKDAY_NAMES}),?\s+)?(?:(?:${MONTH_NAMES})\.?\s+\d{1,2}(?:,?\s+\d{4})?|\d{1,2}\s+(?:${MONTH_NAMES})\.?(?:,?\s+\d{4})?|\d{4}-\d{2}-\d{2})`;
const DATE_TIME_SEP = String.raw`(?:,?\s+(?:at\s+)?|T)`;
const TIME = String.raw`\d{1,2}:\d{2}(?::\d{2})?(?:\.\d+)?(?:\s?[AaPp]\.?[Mm]\.?(?![\w]))?`;
const RANGE = String.raw`(?:\s*[–—-]\s*|\s+(?:to|and|until|till|through)\s+)`;
// "+0000 UTC" is Go's default time stringer. "UTC+5" or "UTC-08:00" is another zone, never this one.
const LABEL = String.raw`\s*(?:\+0000\s+)?(?:UTC|\(UTC\))(?![\w+\-−])`;
const ISO = String.raw`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:Z|[+-]00:?00)(?![\w:])`;
const NOT_AFTER = String.raw`(?<![\w:.\-])`;

const UTC_TIME = new RegExp(
  `${NOT_AFTER}(?:(?<d1>${DATE})(?<s1>${DATE_TIME_SEP}))?(?<t1>${TIME})(?:(?<r>${RANGE})(?:(?<d2>${DATE})(?<s2>${DATE_TIME_SEP}))?(?<t2>${TIME}))?(?<l>${LABEL})` +
    `|${NOT_AFTER}(?<iso>${ISO})`,
  'g'
);
// Any clock time at all, labelled or not.
const CLOCK = /(?<![\w:.\-])\d{1,2}:\d{2}(?::\d{2})?(?![\w:])/g;

const DATE_PARTS = new RegExp(
  `^(?:(?<wd>${WEEKDAY_NAMES})(?<wdSep>,?\\s+))?(?:(?<mA>${MONTH_NAMES})\\.?\\s+(?<dA>\\d{1,2})(?:,?\\s+(?<yA>\\d{4}))?|(?<dB>\\d{1,2})\\s+(?<mB>${MONTH_NAMES})\\.?(?:,?\\s+(?<yB>\\d{4}))?|(?<yC>\\d{4})-(?<mC>\\d{2})-(?<dC>\\d{2}))$`
);
const TIME_PARTS = /^(\d{1,2}):(\d{2})(?::(\d{2}))?(?:\.\d+)?(?:\s?([AaPp])\.?[Mm]\.?)?$/;

const MONTHS_SHORT = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];
const MONTHS_LONG = ['January', 'February', 'March', 'April', 'May', 'June', 'July', 'August', 'September', 'October', 'November', 'December'];
const WEEKDAYS_SHORT = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];
const WEEKDAYS_LONG = ['Sunday', 'Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday'];
const DAY_MS = 86_400_000;
const pad2 = (n: number) => String(n).padStart(2, '0');

/** The date the last dated time in the text fell on, for a later time-only "06:10 UTC" to take its day from. */
export type UtcAnchor = { at: number | null };

export type LocalizeOptions = {
  /** Carried across calls so a time-only value in one run takes its date from a dated one in an earlier run. */
  anchor?: UtcAnchor;
  /** IANA zone to show; the browser's own when unset. */
  timeZone?: string;
  /** Locale for the zone's name ("IST", "GMT+5:30", "EST"); the browser's own when unset. */
  locale?: string;
};

type DateShape = {
  style: 'mdy' | 'dmy' | 'iso';
  year: number | null;
  month: number;
  day: number;
  longMonth: boolean;
  padDay: boolean;
  weekday: { long: boolean; sep: string } | null;
};
type TimeShape = { hour: number; minute: number; second: number | null; meridiem: boolean };

function parseDate(text: string): DateShape | null {
  const g = DATE_PARTS.exec(text)?.groups;
  if (!g) return null;
  const weekday = g.wd ? { long: g.wd.length > 3, sep: g.wdSep } : null;
  if (g.yC) return { style: 'iso', year: +g.yC, month: +g.mC - 1, day: +g.dC, longMonth: false, padDay: true, weekday };
  const monthName = g.mA ?? g.mB;
  const dayText = g.dA ?? g.dB;
  const yearText = g.yA ?? g.yB;
  return {
    style: g.mA ? 'mdy' : 'dmy',
    year: yearText ? +yearText : null,
    month: MONTHS_SHORT.findIndex((m) => m.toLowerCase() === monthName.slice(0, 3).toLowerCase()),
    day: +dayText,
    longMonth: monthName.length > 4,
    // "Mar 09, 2026" (the prompts' format) is zero-padded; "Jan 2 15:04" (a Go layout) is not.
    padDay: dayText.length === 2 && (dayText.startsWith('0') || Boolean(yearText)),
    weekday,
  };
}

function parseTime(text: string): TimeShape | null {
  const m = TIME_PARTS.exec(text);
  if (!m) return null;
  let hour = +m[1];
  const minute = +m[2];
  const second = m[3] === undefined ? null : +m[3];
  if (m[4]) {
    if (hour < 1 || hour > 12) return null;
    hour = (hour % 12) + (m[4].toLowerCase() === 'p' ? 12 : 0);
  }
  if (hour > 23 || minute > 59 || (second ?? 0) > 59) return null;
  return { hour, minute, second, meridiem: Boolean(m[4]) };
}

// An instant from a UTC date and time; null for one that does not exist (Feb 30). A date with no year takes the one
// that puts it nearest the reference, so "Dec 31 23:50 UTC" read on Jan 1 is last year's.
function toInstant(date: { year: number | null; month: number; day: number }, time: TimeShape, reference: number): number | null {
  const at = (year: number) => Date.UTC(year, date.month, date.day, time.hour, time.minute, time.second ?? 0);
  const refYear = new Date(reference).getUTCFullYear();
  const year =
    date.year ??
    [refYear - 1, refYear, refYear + 1].reduce((best, y) => (Math.abs(at(y) - reference) < Math.abs(at(best) - reference) ? y : best), refYear);
  const ms = at(year);
  const check = new Date(ms);
  if (check.getUTCMonth() !== date.month || check.getUTCDate() !== date.day) return null;
  return ms;
}

const fieldFormats = new Map<string, Intl.DateTimeFormat>();
const zoneFormats = new Map<string, Intl.DateTimeFormat>();

// The wall-clock fields of an instant in the zone, and the zone's short name at that instant (it differs in summer).
function localFields(ms: number, timeZone: string | undefined, locale: string | undefined) {
  const key = timeZone ?? '';
  let fields = fieldFormats.get(key);
  if (!fields) {
    fields = new Intl.DateTimeFormat('en-US', {
      timeZone,
      hourCycle: 'h23',
      year: 'numeric',
      month: 'numeric',
      day: 'numeric',
      hour: 'numeric',
      minute: 'numeric',
      second: 'numeric',
      weekday: 'short',
    });
    fieldFormats.set(key, fields);
  }
  const zoneKey = `${key}|${locale ?? ''}`;
  let zone = zoneFormats.get(zoneKey);
  if (!zone) {
    zone = new Intl.DateTimeFormat(locale, { timeZone, timeZoneName: 'short' });
    zoneFormats.set(zoneKey, zone);
  }
  const date = new Date(ms);
  const parts: Record<string, string> = {};
  for (const p of fields.formatToParts(date)) parts[p.type] = p.value;
  return {
    year: +parts.year,
    month: +parts.month - 1,
    day: +parts.day,
    hour: +parts.hour % 24,
    minute: +parts.minute,
    second: +parts.second,
    weekday: WEEKDAYS_SHORT.indexOf(parts.weekday),
    zone: zone.formatToParts(date).find((p) => p.type === 'timeZoneName')?.value ?? '',
  };
}

type Local = ReturnType<typeof localFields>;

function formatDate(local: Local, shape: DateShape): string {
  const weekday = shape.weekday ? (shape.weekday.long ? WEEKDAYS_LONG : WEEKDAYS_SHORT)[local.weekday] + shape.weekday.sep : '';
  if (shape.style === 'iso') return `${weekday}${local.year}-${pad2(local.month + 1)}-${pad2(local.day)}`;
  const month = (shape.longMonth ? MONTHS_LONG : MONTHS_SHORT)[local.month];
  const day = shape.padDay ? pad2(local.day) : String(local.day);
  if (shape.style === 'mdy') return `${weekday}${month} ${day}${shape.year !== null ? `, ${local.year}` : ''}`;
  return `${weekday}${day} ${month}${shape.year !== null ? ` ${local.year}` : ''}`;
}

function formatTime(local: Local, shape: TimeShape): string {
  const seconds = shape.second !== null ? `:${pad2(local.second)}` : '';
  if (shape.meridiem) return `${local.hour % 12 || 12}:${pad2(local.minute)}${seconds} ${local.hour < 12 ? 'AM' : 'PM'}`;
  return `${pad2(local.hour)}:${pad2(local.minute)}${seconds}`;
}

// movesDay: a time with no date of its own whose local day is not its UTC day ("23:50 UTC" is 05:20 the next day in
// India), which a date written elsewhere in the sentence would then contradict.
type Match = { start: number; end: number; text: string; local: string | null; movesDay: boolean };

// Each explicitly-UTC time in the text, with its rewrite (null when it does not parse as a real time). Advances the
// anchor past every dated one.
function findUtcTimes(text: string, anchor: UtcAnchor, options: LocalizeOptions): Match[] {
  const out: Match[] = [];
  for (const m of text.matchAll(UTC_TIME)) {
    const start = m.index ?? 0;
    const rewritten = rewrite(m.groups ?? {}, anchor, options);
    out.push({ start, end: start + m[0].length, text: m[0], local: rewritten?.text ?? null, movesDay: rewritten?.movesDay ?? false });
  }
  return out;
}

const utcFields = (ms: number) => localFields(ms, 'UTC', 'en-US');
// The reader's clock reads as UTC's at that instant (their zone is UTC, or GMT in a London winter): one time is enough.
const sameClock = (a: Local, b: Local) => sameDay(a, b) && a.hour === b.hour && a.minute === b.minute;

// The presentation-time date, "Nov 18, 2026", for times that have no written date shape to keep (formatDate reads only
// the style fields; a non-null year means the year is written).
const PRESENTATION_DATE: DateShape = { style: 'mdy', year: 0, month: 0, day: 0, longMonth: false, padDay: true, weekday: null };

// "Nov 18, 2026 11:40:39 IST (06:10:39 UTC)": an instant in the reader's zone, then in UTC with its date only when that
// is another day.
function instantText(ms: number, shape: DateShape, seconds: boolean, { timeZone, locale }: LocalizeOptions): string {
  const l = localFields(ms, timeZone, locale);
  const u = utcFields(ms);
  const clock: TimeShape = { hour: 0, minute: 0, second: seconds ? 0 : null, meridiem: false };
  const text = `${formatDate(l, shape)} ${formatTime(l, clock)} ${l.zone}`;
  if (sameClock(l, u)) return text;
  return `${text} (${sameDay(l, u) ? '' : `${formatDate(u, shape)} `}${formatTime(u, clock)} UTC)`;
}

function rewrite(g: Record<string, string | undefined>, anchor: UtcAnchor, options: LocalizeOptions): { text: string; movesDay: boolean } | null {
  if (g.iso) {
    const ms = Date.parse(g.iso.replace(' ', 'T').replace(/[+-]00:?00$/, 'Z'));
    if (Number.isNaN(ms)) return null;
    anchor.at = ms;
    return { text: instantText(ms, PRESENTATION_DATE, /T?\d{2}:\d{2}:\d{2}/.test(g.iso), options), movesDay: false };
  }

  const t1 = parseTime(g.t1 ?? '');
  const t2 = g.t2 === undefined ? null : parseTime(g.t2);
  if (!t1 || (g.t2 !== undefined && !t2)) return null;
  // "6:00–7:00 PM UTC" gives AM/PM for one end only; "11:00–1:00 PM" shows the other end's half can't be inferred.
  if (t2 && t1.meridiem !== t2.meridiem) return null;
  const d1 = g.d1 ? parseDate(g.d1) : null;
  const d2 = g.d2 ? parseDate(g.d2) : null;
  if ((g.d1 && !d1) || (g.d2 && !d2)) return null;

  // A time with no date of its own takes the day of the last dated time before it. With none it is left as written:
  // today's date could put it across a daylight-saving change from the day it was written.
  if (!d1 && anchor.at === null) return null;
  const reference = anchor.at ?? Date.now();
  const refDay = new Date(reference);
  const anchorDate = { year: refDay.getUTCFullYear(), month: refDay.getUTCMonth(), day: refDay.getUTCDate() };
  const at1 = toInstant(d1 ?? anchorDate, t1, reference);
  if (at1 === null) return null;
  let at2: number | null = null;
  if (t2) {
    if (d2) {
      at2 = toInstant(d2, t2, at1);
    } else {
      // "06:09–06:10 UTC" shares the first time's day; "23:50–00:10 UTC" runs into the next one.
      const sameDay = new Date(at1);
      at2 = toInstant({ year: sameDay.getUTCFullYear(), month: sameDay.getUTCMonth(), day: sameDay.getUTCDate() }, t2, at1);
      if (at2 !== null && at2 < at1) at2 += DAY_MS;
    }
    if (at2 === null) return null;
  }
  if (d1 || d2) anchor.at = at2 ?? at1;

  // The written shape, with the fields of one zone; dates are left out when `dated` is false.
  const spell = (fields: (ms: number) => Local, dated: boolean) => {
    const a = fields(at1);
    const b = at2 !== null ? fields(at2) : null;
    let s = d1 && dated ? `${formatDate(a, d1)}${g.s1 === 'T' ? ' ' : g.s1}` : '';
    s += formatTime(a, t1);
    if (t2 && b) {
      s += g.r;
      if (d2 && dated) s += `${formatDate(b, d2)}${g.s2 === 'T' ? ' ' : g.s2}`;
      // "2026-11-18 18:00–18:40 UTC" ends on the next day in India: the end then names its day.
      else if (d1 && dated && !sameDay(a, b)) s += `${formatDate(b, d1)} `;
      s += formatTime(b, t2);
    }
    return s;
  };
  const local = (ms: number) => localFields(ms, options.timeZone, options.locale);
  const l1 = local(at1);
  const l2 = at2 !== null ? local(at2) : null;
  const u1 = utcFields(at1);
  const u2 = at2 !== null ? utcFields(at2) : null;
  const zone = (l2 ?? l1).zone;
  const movesDay = !d1 && (!sameDay(l1, u1) || (l2 !== null && u2 !== null && !d2 && !sameDay(l2, u2)));
  if (sameClock(l1, u1) && (l2 === null || u2 === null || sameClock(l2, u2))) {
    return { text: `${spell(local, true)}${g.l?.includes('(UTC)') ? ` (${zone})` : ` ${zone}`}`, movesDay };
  }
  // The UTC time follows, as written, with its dates only when one is another day than the local one beside it.
  const daysDiffer = !sameDay(l1, u1) || (l2 !== null && u2 !== null && !sameDay(l2, u2));
  return { text: `${spell(local, true)} ${zone} (${spell(utcFields, daysDiffer)} UTC)`, movesDay };
}

type Day = { year: number; month: number; day: number };
const sameDay = (a: Day, b: Day) => a.year === b.year && a.month === b.month && a.day === b.day;

// A cheap test that skips the regexes for the many runs of text with no UTC time in them.
const mayHoldUtcTime = (text: string) => text.includes('UTC') || /\d(?:Z|[+-]00)/.test(text);

const DATE_ANYWHERE = new RegExp(`${NOT_AFTER}${DATE}`, 'g');
const outside = (at: number, matches: Match[]) => !matches.some((m) => at >= m.start && at < m.end);

// True when the text must keep its UTC times as written: it holds a clock time that is not part of an explicitly-UTC
// time, or a date written apart from a time that rewriting moves to another day ("On Nov 18, the spike began at 23:50
// UTC" would say Nov 18 beside a time that is Nov 19 in India).
function keepsUtc(text: string, matches: Match[]): boolean {
  for (const c of text.matchAll(CLOCK)) if (outside(c.index ?? 0, matches)) return true;
  if (!matches.some((m) => m.movesDay)) return false;
  for (const d of text.matchAll(DATE_ANYWHERE)) if (outside(d.index ?? 0, matches)) return true;
  return false;
}

/**
 * Rewrites every explicitly-UTC time in the text into the reader's time zone, followed by the UTC time:
 * "Nov 18, 2026 06:10:39 UTC" → "Nov 18, 2026 11:40:39 IST (06:10:39 UTC)", "06:09–06:10 UTC" → "11:39–11:40 IST
 * (06:09–06:10 UTC)", "2026-11-06T04:20:13Z" → "Nov 06, 2026 09:50:13 IST (04:20:13 UTC)". Text with any clock time that
 * is not explicitly UTC, or with a date apart from a time that the rewrite moves to another day, comes back unchanged; a
 * time with no date and no dated time before it stays as written.
 */
export function localizeUtcTimes(text: string, options: LocalizeOptions = {}): string {
  if (!text || !mayHoldUtcTime(text)) return text;
  const anchor = options.anchor ?? { at: null };
  // Work on a copy so a run that is left unchanged does not move the caller's anchor.
  const scratch = { at: anchor.at };
  const matches = findUtcTimes(text, scratch, options);
  if (!matches.length || keepsUtc(text, matches)) return text;
  anchor.at = scratch.at;
  let out = '';
  let last = 0;
  for (const m of matches) {
    out += text.slice(last, m.start);
    out += m.local ?? m.text;
    last = m.end;
  }
  return out + text.slice(last);
}

/**
 * For markdown whose inline formatting can split one time across several runs ("Nov 17, 2026 **23:50 UTC**", where the
 * date and the time render separately): true when a block must keep its UTC times as written, for the reasons above
 * taken across the whole block, or because its formatting splits a dated UTC time.
 */
export function blockKeepsUtc(markdown: string): boolean {
  if (!markdown || !mayHoldUtcTime(markdown)) return false;
  const withoutCode = markdown.replace(/`[^`\n]*`/g, '');
  const plain = withoutCode.replace(/\*\*|__|~~|[*_]/g, '');
  const matches = findUtcTimes(plain, { at: null }, {});
  if (keepsUtc(plain, matches)) return true;
  return matches.some((m) => !withoutCode.includes(m.text));
}

/** An instant the page holds, spelled as a rewritten time is, to the minute: "Nov 18, 2026 11:40 IST (06:10 UTC)". */
export function formatInstant(at: Date, options: Pick<LocalizeOptions, 'timeZone' | 'locale'> = {}): string {
  return instantText(at.getTime(), PRESENTATION_DATE, false, options);
}

/**
 * The reader's calendar day of an instant, "2026-11-18" ('' when it does not parse), for a "set on <day>" label that
 * shows no time. `.slice(0, 10)` of a UTC timestamp named the UTC day, a day off for part of every day.
 */
export function localDay(value: string | number | Date | null | undefined): string {
  if (value === null || value === undefined || value === '') return '';
  // A date alone is already the day.
  if (typeof value === 'string' && /^\d{4}-\d{2}-\d{2}$/.test(value)) return value;
  // A server timestamp with no zone is UTC, as Datetime reads it.
  const date = parseDateValue(value);
  if (Number.isNaN(date.getTime())) return '';
  return `${date.getFullYear()}-${pad2(date.getMonth() + 1)}-${pad2(date.getDate())}`;
}
