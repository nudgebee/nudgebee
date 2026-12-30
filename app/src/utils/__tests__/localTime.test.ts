import { blockKeepsUtc, formatInstant, localDay, localizeUtcTimes } from '../localTime';

// The zone is passed in, not taken from the runner: CI runs in UTC, where every rewrite is the identity.
const india = (text: string, anchor?: { at: number | null }) => localizeUtcTimes(text, { timeZone: 'Asia/Kolkata', locale: 'en-US', anchor });
const newYork = (text: string) => localizeUtcTimes(text, { timeZone: 'America/New_York', locale: 'en-US' });

describe('localizeUtcTimes', () => {
  // Lines as they appear in a dev investigation's analysis (CloudWatch deadlock alarm, 18 Nov 2026).
  it('rewrites the investigation analysis times into the reader zone', () => {
    expect(india('Time: Nov 18, 2026 06:10:39 UTC')).toBe('Time: Nov 18, 2026 11:40:39 GMT+5:30 (06:10:39 UTC)');
    expect(india('likely again by Nov 18 06:41 UTC. (as of Nov 18 06:14 UTC)')).toBe(
      'likely again by Nov 18 12:11 GMT+5:30 (06:41 UTC). (as of Nov 18 11:44 GMT+5:30 (06:14 UTC))'
    );
    expect(india('inspect the deadlock graph around 2026-11-18 06:09–06:10 UTC to confirm')).toBe(
      'inspect the deadlock graph around 2026-11-18 11:39–11:40 GMT+5:30 (06:09–06:10 UTC) to confirm'
    );
    expect(india('First seen on 2026-11-06T04:20:13Z, most recently firing at 2026-11-18T06:00:38Z.')).toBe(
      'First seen on Nov 06, 2026 09:50:13 GMT+5:30 (04:20:13 UTC), most recently firing at Nov 18, 2026 11:30:38 GMT+5:30 (06:00:38 UTC).'
    );
  });

  it('rewrites the layouts the Go services write', () => {
    expect(india('Memory used: 13.4% at 19:06 UTC, peak 95.9% at 19:23 UTC', { at: Date.UTC(2026, 9, 22) })).toBe(
      'Memory used: 13.4% at 00:36 GMT+5:30 (19:06 UTC), peak 95.9% at 00:53 GMT+5:30 (19:23 UTC)'
    );
    expect(india('Closed on its own at 2026-10-22 19:20 UTC.')).toBe('Closed on its own at 2026-10-23 00:50 GMT+5:30 (2026-10-22 19:20 UTC).');
    expect(india('fired Jan 2 15:04 UTC', { at: Date.UTC(2026, 0, 3) })).toBe('fired Jan 2 20:34 GMT+5:30 (15:04 UTC)');
    expect(india('at 2026-03-09 09:56:14.723583 +0000 UTC')).toBe('at 2026-03-09 15:26:14 GMT+5:30 (09:56:14 UTC)');
    expect(india('Saturday 25 October, 2025 12:57:51 UTC')).toBe('Saturday 25 October 2025 18:27:51 GMT+5:30 (12:57:51 UTC)');
  });

  it('moves the date, and the weekday, when the zone crosses midnight', () => {
    expect(newYork('Nov 18, 2026 03:10:00 UTC')).toBe('Nov 17, 2026 22:10:00 EST (Nov 18, 2026 03:10:00 UTC)');
    expect(newYork('Wednesday, November 18, 2026, 03:10:38 UTC')).toBe(
      'Tuesday, November 17, 2026, 22:10:38 EST (Wednesday, November 18, 2026, 03:10:38 UTC)'
    );
    expect(newYork('Jul 01, 2026 02:00 UTC')).toBe('Jun 30, 2026 22:00 EDT (Jul 01, 2026 02:00 UTC)');
  });

  it('gives a time with no date the day of the dated time before it', () => {
    expect(india('fired at Nov 17, 2026 23:50:00 UTC; the 23:50 UTC cycle')).toBe(
      'fired at Nov 18, 2026 05:20:00 GMT+5:30 (Nov 17, 2026 23:50:00 UTC); the 05:20 GMT+5:30 (23:50 UTC) cycle'
    );
    // Carried from one run of text to the next, as the markdown renderer does.
    const anchor = { at: null };
    india('Alert fired at Jul 01, 2026 02:00 UTC.', anchor);
    expect(localizeUtcTimes('the 02:00 UTC cycle', { timeZone: 'America/New_York', locale: 'en-US', anchor })).toBe(
      'the 22:00 EDT (02:00 UTC) cycle'
    );
  });

  it('reads a range under one label as two times, across midnight too', () => {
    expect(india('between 06:09 and 06:10 UTC', { at: Date.UTC(2026, 10, 18) })).toBe('between 11:39 and 11:40 GMT+5:30 (06:09 and 06:10 UTC)');
    expect(india('from 23:50 to 00:10 UTC', { at: Date.UTC(2026, 10, 17) })).toBe('from 05:20 to 05:40 GMT+5:30 (23:50 to 00:10 UTC)');
    expect(india('Nov 17, 2026 23:50 – Nov 18, 2026 00:10 UTC')).toBe(
      'Nov 18, 2026 05:20 – Nov 18, 2026 05:40 GMT+5:30 (Nov 17, 2026 23:50 – Nov 18, 2026 00:10 UTC)'
    );
  });

  it('leaves a range as written when only one end says AM or PM', () => {
    ['Nov 18, 2026 6:00–7:00 PM UTC', 'between 11:00 and 1:00 PM UTC'].forEach((text) =>
      expect(india(text, { at: Date.UTC(2026, 10, 18) })).toBe(text)
    );
    expect(india('11:30 PM–12:30 AM UTC', { at: Date.UTC(2026, 10, 18) })).toBe('5:00 AM–6:00 AM GMT+5:30 (11:30 PM–12:30 AM UTC)');
  });

  it('names the end day of a dated range that ends on the next local day', () => {
    expect(india('2026-11-18 18:00–18:40 UTC')).toBe('2026-11-18 23:30–2026-11-19 00:10 GMT+5:30 (2026-11-18 18:00–18:40 UTC)');
  });

  it('leaves the text in UTC when a date written apart from a time would contradict the moved time', () => {
    // 23:50 UTC on Nov 18 is 05:20 on Nov 19 in India; rewriting the time alone would leave "Nov 18" beside it.
    const apart = ['On Nov 18, the spike began at 23:50 UTC.', 'Alert fired 2026-11-18 (23:50 UTC)', 'The 23:50 UTC spike on 2026-11-18'];
    apart.forEach((text) => expect(india(text, { at: Date.UTC(2026, 10, 18) })).toBe(text));
    // A time that stays on its day still converts beside such a date.
    expect(india('On Nov 18, the spike began at 06:10 UTC.', { at: Date.UTC(2026, 10, 18) })).toBe(
      'On Nov 18, the spike began at 11:40 GMT+5:30 (06:10 UTC).'
    );
  });

  it('picks the year of a year-less date nearest its reference', () => {
    expect(india('last fired Dec 31 23:50 UTC', { at: Date.UTC(2027, 0, 1, 0, 30) })).toBe('last fired Jan 1 05:20 GMT+5:30 (Dec 31 23:50 UTC)');
  });

  it('keeps 12-hour times in their shape', () => {
    expect(india('sent daily at 6:00 AM UTC', { at: Date.UTC(2026, 10, 18) })).toBe('sent daily at 11:30 AM GMT+5:30 (6:00 AM UTC)');
    expect(india('06:10 (UTC)', { at: Date.UTC(2026, 10, 18) })).toBe('11:40 GMT+5:30 (06:10 UTC)');
  });

  it('leaves the whole text in UTC when it holds a clock time that is not marked UTC', () => {
    const mixed = [
      'from 23:50 on Nov 17 to 00:10 UTC',
      '06:10 UTC is 01:10 EST',
      'lasted 1:30, ended 06:10 UTC',
      'the 06:10 cycle; it closed at 06:12 UTC',
    ];
    mixed.forEach((text) => expect(india(text)).toBe(text));
  });

  it('does not touch another zone, an impossible time, or text with no UTC time', () => {
    ['06:10 UTC+5', 'at 06:10 UTC-08:00', '25:10 UTC', 'Feb 30, 2026 06:10 UTC', 'CPU at 13.4%', 'build 2026-11-18', ''].forEach((text) =>
      expect(india(text)).toBe(text)
    );
  });

  it('does not move the anchor for text it left unchanged', () => {
    const anchor = { at: Date.UTC(2026, 6, 1) };
    india('from 23:50 on Nov 17 to Nov 18, 2026 00:10 UTC', anchor);
    expect(anchor.at).toBe(Date.UTC(2026, 6, 1));
  });

  it('shows one time, in the written label, when the reader’s clock is UTC’s', () => {
    const utc = (text: string) => localizeUtcTimes(text, { timeZone: 'UTC', locale: 'en-US', anchor: { at: Date.UTC(2026, 10, 18) } });
    expect(utc('Time: Nov 18, 2026 06:10:39 UTC')).toBe('Time: Nov 18, 2026 06:10:39 UTC');
    expect(utc('06:10 (UTC)')).toBe('06:10 (UTC)');
  });

  it('leaves a time with no date, and no dated time before it, as written', () => {
    // Today's date would put an old "06:10 UTC" across a daylight-saving change from the day it was written.
    expect(newYork('asked at 06:10 UTC')).toBe('asked at 06:10 UTC');
    expect(india('the 06:10 UTC cycle; fired at Nov 18, 2026 06:10:39 UTC')).toBe(
      'the 06:10 UTC cycle; fired at Nov 18, 2026 11:40:39 GMT+5:30 (06:10:39 UTC)'
    );
  });
});

describe('formatInstant', () => {
  it('spells an instant the page holds as a rewritten time, to the minute', () => {
    expect(formatInstant(new Date(Date.UTC(2026, 10, 18, 6, 10)), { timeZone: 'Asia/Kolkata', locale: 'en-US' })).toBe(
      'Nov 18, 2026 11:40 GMT+5:30 (06:10 UTC)'
    );
    expect(formatInstant(new Date(Date.UTC(2026, 10, 18, 3, 10)), { timeZone: 'America/New_York', locale: 'en-US' })).toBe(
      'Nov 17, 2026 22:10 EST (Nov 18, 2026 03:10 UTC)'
    );
  });
});

describe('blockKeepsUtc', () => {
  it('is false for a block whose UTC times each render in one run', () => {
    expect(blockKeepsUtc('**Time:** Nov 18, 2026 06:10:39 UTC')).toBe(false);
    expect(blockKeepsUtc('ran `date -u` at 06:10 UTC')).toBe(false);
    expect(blockKeepsUtc('no times here')).toBe(false);
  });

  it('is true when formatting splits a dated time, or an unmarked clock time sits in another run', () => {
    expect(blockKeepsUtc('Nov 17, 2026 **23:50 UTC**')).toBe(true);
    expect(blockKeepsUtc('between **23:50** and 00:10 UTC')).toBe(true);
    expect(blockKeepsUtc('it was *01:10* in New York, 06:10 UTC')).toBe(true);
  });

  it('ignores clock times inside code spans', () => {
    expect(blockKeepsUtc('`cron 06:10` fired at 06:10 UTC')).toBe(false);
  });
});

describe('localDay', () => {
  it('names the reader’s day of an instant, reading a value with no zone as UTC', () => {
    const noon = new Date(Date.UTC(2026, 10, 18, 12));
    const expected = `${noon.getFullYear()}-${String(noon.getMonth() + 1).padStart(2, '0')}-${String(noon.getDate()).padStart(2, '0')}`;
    expect(localDay('2026-11-18T12:00:00Z')).toBe(expected);
    expect(localDay('2026-11-18 12:00:00')).toBe(expected);
    expect(localDay(noon.getTime())).toBe(expected);
  });

  it('keeps a date alone as that day, in any zone', () => {
    expect(localDay('2026-11-18')).toBe('2026-11-18');
  });

  it('is empty for a missing or unparseable value', () => {
    expect(localDay(null)).toBe('');
    expect(localDay('')).toBe('');
    expect(localDay('not a date')).toBe('');
  });
});

// The shared presentation-time contract: every Go formatter and notifications-server are tested against the same file.
// eslint-disable-next-line @typescript-eslint/no-require-imports
const vectors = require('../../../../testdata/presentation-time/vectors.json') as {
  times: { instant: string; text: string }[];
  ranges: { from: string; to: string; text: string }[];
  not_times: string[];
};

describe('the presentation-time contract', () => {
  const opts = { timeZone: 'Asia/Kolkata', locale: 'en-US' };
  const local = (iso: string) => localizeUtcTimes(new Date(iso).toISOString().replace('.000Z', 'Z'), opts);

  it('reads every contract time as its instant', () => {
    vectors.times.forEach(({ instant, text }) => expect(localizeUtcTimes(text, opts)).toBe(local(instant)));
  });

  it('reads every contract range as its two instants', () => {
    vectors.ranges.forEach(({ from, to, text }) => expect(localizeUtcTimes(text, opts)).toBe(`${local(from)} – ${local(to)}`));
  });

  it('leaves the look-alikes alone', () => {
    vectors.not_times.forEach((text) => expect(localizeUtcTimes(text, opts)).toBe(text));
  });
});
