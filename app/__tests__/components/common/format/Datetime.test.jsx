import React from 'react';
import { render, screen } from '@testing-library/react';
import Datetime, { formatClock, formatClockCompact, formatTooltip, parseDateValue } from '@shared/format/Datetime';

jest.mock('@ui/Tooltip', () => ({
  __esModule: true,
  default: ({ children, title }) => (
    <div data-testid='tooltip' data-title={title}>
      {children}
    </div>
  ),
}));

const ONE_SEC = 1_000;
const ONE_MIN = 60_000;
const ONE_HOUR = 60 * ONE_MIN;
const ONE_DAY = 24 * ONE_HOUR;

// Fixed reference point — all relative tests pass this as baseDate so results
// are deterministic regardless of when the suite runs.
const BASE = new Date('2024-06-15T12:00:00Z');
const past = (ms) => new Date(BASE.getTime() - ms);
const future = (ms) => new Date(BASE.getTime() + ms);

// ─── empty / falsy value ──────────────────────────────────────────────────────

describe('Datetime', () => {
  describe('empty / falsy value', () => {
    it('renders "-" when value is null', () => {
      render(<Datetime value={null} />);
      expect(screen.getByText('-')).toBeInTheDocument();
    });

    it('renders "-" when value is undefined', () => {
      render(<Datetime value={undefined} />);
      expect(screen.getByText('-')).toBeInTheDocument();
    });

    it('renders custom emptyValue when value is falsy', () => {
      render(<Datetime value={null} emptyValue='N/A' />);
      expect(screen.getByText('N/A')).toBeInTheDocument();
    });

    it('renders the placeholder for an unparseable value rather than a formatted NaN', () => {
      render(<Datetime value='not-a-date' baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('-')).toBeInTheDocument();
    });
  });

  // ─── value parsing ──────────────────────────────────────────────────────────

  describe('value parsing', () => {
    it('accepts a Date object', () => {
      render(<Datetime value={past(30 * ONE_SEC)} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('30s')).toBeInTheDocument();
    });

    it('accepts an ISO string with explicit timezone', () => {
      render(<Datetime value={past(30 * ONE_SEC).toISOString()} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('30s')).toBeInTheDocument();
    });

    it('appends Z to a string without timezone marker', () => {
      // '2024-06-15T11:59:30' has no tz → parsed as UTC (Z appended internally)
      render(<Datetime value='2024-06-15T11:59:30' baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('30s')).toBeInTheDocument();
    });

    it('accepts a unix millisecond timestamp', () => {
      render(<Datetime value={past(30 * ONE_SEC).getTime()} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('30s')).toBeInTheDocument();
    });

    it('accepts a nanosecond timestamp (value > 1e15)', () => {
      // 1.5e18 ns ÷ 1e6 = 1.5e12 ms → July 2017
      const nsValue = 1.5e18;
      const parsedMs = Math.floor(nsValue / 1e6);
      const nanosBaseDate = new Date(parsedMs + 5 * ONE_DAY); // 5 days later → absolute display
      render(<Datetime value={nsValue} baseDate={nanosBaseDate} showTooltip={false} />);
      expect(screen.getByText(/Jul/)).toBeInTheDocument();
    });
  });

  // ─── relative time buckets (past) ──────────────────────────────────────────

  describe('relative time — past', () => {
    it('shows "now" for delta < 1 second, without "ago"', () => {
      render(<Datetime value={past(500)} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('now')).toBeInTheDocument();
      expect(screen.queryByText('ago')).not.toBeInTheDocument();
    });

    it('shows "Xs ago" for delta in seconds', () => {
      render(<Datetime value={past(30 * ONE_SEC)} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('30s')).toBeInTheDocument();
      expect(screen.getByText('ago')).toBeInTheDocument();
    });

    it('shows "Xm ago" for delta in minutes', () => {
      render(<Datetime value={past(5 * ONE_MIN)} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('5m')).toBeInTheDocument();
      expect(screen.getByText('ago')).toBeInTheDocument();
    });

    it('shows "Xh ago" when hours have no remainder minutes', () => {
      render(<Datetime value={past(3 * ONE_HOUR)} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('3h')).toBeInTheDocument();
      expect(screen.getByText('ago')).toBeInTheDocument();
    });

    it('shows "Xh Ym ago" when hours have a minute remainder', () => {
      render(<Datetime value={past(3 * ONE_HOUR + 30 * ONE_MIN)} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('3h 30m')).toBeInTheDocument();
      expect(screen.getByText('ago')).toBeInTheDocument();
    });

    it('shows "Xd ago" for 1-2 day delta', () => {
      render(<Datetime value={past(2 * ONE_DAY)} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('2d')).toBeInTheDocument();
      expect(screen.getByText('ago')).toBeInTheDocument();
    });

    it('shows absolute "dd-mmm" date for delta >= 3 days, without "ago"', () => {
      // 3 days before June 15 → still June, format dd-Jun
      render(<Datetime value={past(3 * ONE_DAY)} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText(/\d{2}-Jun/)).toBeInTheDocument();
      expect(screen.queryByText('ago')).not.toBeInTheDocument();
    });

    it('carries the year when the date falls in an earlier year', () => {
      // Without the year, a volume created in 2022 reads the same as one from
      // this year, which is the whole point of showing an age. The day is left
      // out of the assertion because the suite fixes no timezone.
      render(<Datetime value={new Date('2022-03-14T09:00:00Z')} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText(/-Mar-2022$/)).toBeInTheDocument();
    });

    it('leaves a date in the reference year without a year', () => {
      render(<Datetime value={new Date('2024-03-14T09:00:00Z')} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText(/^\d{2}-Mar$/)).toBeInTheDocument();
    });

    it('carries the year on a future date in a later year', () => {
      render(<Datetime value={new Date('2025-03-14T09:00:00Z')} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText(/-Mar-2025$/)).toBeInTheDocument();
    });

    it('carries the reference year when alwaysShowYear is set', () => {
      render(<Datetime value={new Date('2024-03-14T09:00:00Z')} baseDate={BASE} showTooltip={false} alwaysShowYear />);
      expect(screen.getByText(/-Mar-2024$/)).toBeInTheDocument();
    });

    it('keeps relative buckets under 3 days even with alwaysShowYear', () => {
      render(<Datetime value={past(2 * ONE_DAY)} baseDate={BASE} showTooltip={false} alwaysShowYear />);
      expect(screen.getByText('2d')).toBeInTheDocument();
    });
  });

  // ─── relative time buckets (future) ────────────────────────────────────────

  describe('relative time — future', () => {
    it('shows "now" for delta < 1 second, without "in"', () => {
      render(<Datetime value={future(500)} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('now')).toBeInTheDocument();
      expect(screen.queryByText('in')).not.toBeInTheDocument();
    });

    it('shows "in Xs" for future seconds', () => {
      render(<Datetime value={future(45 * ONE_SEC)} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('in')).toBeInTheDocument();
      expect(screen.getByText('45s')).toBeInTheDocument();
      expect(screen.queryByText('ago')).not.toBeInTheDocument();
    });

    it('shows "in Xm" for future minutes', () => {
      render(<Datetime value={future(10 * ONE_MIN)} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('in')).toBeInTheDocument();
      expect(screen.getByText('10m')).toBeInTheDocument();
    });

    it('shows "in Xh" for future hours', () => {
      render(<Datetime value={future(2 * ONE_HOUR)} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('in')).toBeInTheDocument();
      expect(screen.getByText('2h')).toBeInTheDocument();
    });

    it('shows "in Xd" for future days (< 3)', () => {
      render(<Datetime value={future(ONE_DAY)} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText('in')).toBeInTheDocument();
      expect(screen.getByText('1d')).toBeInTheDocument();
    });

    it('shows absolute "dd-mmm" date for future >= 3 days, without "in"', () => {
      // 3 days after June 15 → still June, format dd-Jun
      render(<Datetime value={future(3 * ONE_DAY)} baseDate={BASE} showTooltip={false} />);
      expect(screen.getByText(/\d{2}-Jun/)).toBeInTheDocument();
      expect(screen.queryByText('in')).not.toBeInTheDocument();
    });
  });

  // ─── tooltip ────────────────────────────────────────────────────────────────

  describe('tooltip', () => {
    it('wraps content in a Tooltip by default', () => {
      render(<Datetime value={past(30 * ONE_SEC)} baseDate={BASE} />);
      expect(screen.getByTestId('tooltip')).toBeInTheDocument();
    });

    it('does not render Tooltip when showTooltip=false', () => {
      render(<Datetime value={past(30 * ONE_SEC)} baseDate={BASE} showTooltip={false} />);
      expect(screen.queryByTestId('tooltip')).not.toBeInTheDocument();
    });

    it('tooltip title follows "HH:MM TZ, DD-MMM-YYYY" format', () => {
      render(<Datetime value={past(30 * ONE_SEC)} baseDate={BASE} />);
      const title = screen.getByTestId('tooltip').getAttribute('data-title');
      expect(title).toMatch(/^\d{2}:\d{2} .+, \d{2}-[A-Z][a-z]{2}-\d{4}$/);
    });

    it('tooltip carries the year even while the label is still relative', () => {
      // A "2d ago" label is the only other thing on screen; the hover is where
      // the exact date, year included, has to be available.
      render(<Datetime value={past(2 * ONE_DAY)} baseDate={BASE} />);
      expect(screen.getByTestId('tooltip').getAttribute('data-title')).toMatch(/-Jun-2024$/);
    });
  });

  // ─── prefix and suffix ───────────────────────────────────────────────────────

  describe('prefix and suffix', () => {
    it('renders prefix when provided', () => {
      render(<Datetime value={past(30 * ONE_SEC)} baseDate={BASE} prefix='Since:' showTooltip={false} />);
      expect(screen.getByText('Since:')).toBeInTheDocument();
    });

    it('renders suffix when provided', () => {
      render(<Datetime value={past(30 * ONE_SEC)} baseDate={BASE} suffix='elapsed' showTooltip={false} />);
      expect(screen.getByText('elapsed')).toBeInTheDocument();
    });
  });
});

describe('formatClock', () => {
  it('reads an offset-less server timestamp as UTC', () => {
    // 02:02 UTC — the shape the events table emits (column type `timestamp`).
    expect(formatClock('2026-09-17 02:02:08')).toBe(formatTooltip(new Date('2026-09-17T02:02:08Z')));
  });

  it('leaves a value that already carries an offset alone', () => {
    expect(formatClock('2026-09-17T02:02:08Z')).toBe(formatTooltip(new Date('2026-09-17T02:02:08Z')));
  });

  it('returns the empty value instead of a NaN date', () => {
    expect(formatClock('garbage-not-a-date')).toBe('');
    expect(formatClock(undefined)).toBe('');
    expect(formatClock(null, '-')).toBe('-');
  });
});

describe('parseDateValue', () => {
  it('reads a space-separated zone-less time as UTC, in a shape every browser parses', () => {
    expect(parseDateValue('2026-11-18 06:00:00').toISOString()).toBe('2026-11-18T06:00:00.000Z');
    expect(parseDateValue('2026-11-18 06:00:00+05:30').toISOString()).toBe('2026-11-18T00:30:00.000Z');
  });

  it('reads a date alone as UTC midnight instead of an invalid date', () => {
    expect(parseDateValue('2026-11-18').toISOString()).toBe('2026-11-18T00:00:00.000Z');
  });

  it('keeps nanosecond store timestamps valid and leaves every zone-naming shape to the native parser', () => {
    expect(parseDateValue('2026-08-05 14:00:11.999703144').toISOString()).toBe('2026-08-05T14:00:11.999Z');
    const sixAmUtc = '2026-11-18T06:00:00.000Z';
    ['2026-11-18 06:00:00+00', '2026-11-18 06:00:00 UTC', 'Wed, 18 Nov 2026 06:00:00 GMT', '2026-11-18T06:00:00.000+0000'].forEach((v) =>
      expect(parseDateValue(v).toISOString()).toBe(sixAmUtc)
    );
    expect(parseDateValue('2026-11-18 06:00:00 +0530').toISOString()).toBe('2026-11-18T00:30:00.000Z');
  });

  it('hands Date only the ISO form the spec guarantees for server date-times, zoned or not', () => {
    // Chrome parses the looser shapes too, so the parsed instant can't show this; Safari rejects them.
    const RealDate = global.Date;
    const seen = [];
    global.Date = class extends RealDate {
      constructor(...args) {
        if (typeof args[0] === 'string') seen.push(args[0]);
        super(...args);
      }
    };
    try {
      expect(parseDateValue('2026-11-18 06:00:00+00').toISOString()).toBe('2026-11-18T06:00:00.000Z');
      expect(parseDateValue('2026-11-18 06:00:00 +0530').toISOString()).toBe('2026-11-18T00:30:00.000Z');
      expect(parseDateValue('2026-08-05 14:00:11.999703144+00').toISOString()).toBe('2026-08-05T14:00:11.999Z');
      expect(parseDateValue('2026-11-18 06:00:00 UTC').toISOString()).toBe('2026-11-18T06:00:00.000Z');
      expect(parseDateValue('2026-11-18T06:00').toISOString()).toBe('2026-11-18T06:00:00.000Z');
    } finally {
      global.Date = RealDate;
    }
    expect(seen).toEqual([
      '2026-11-18T06:00:00+00:00',
      '2026-11-18T06:00:00+05:30',
      '2026-08-05T14:00:11.999+00:00',
      '2026-11-18T06:00:00Z',
      '2026-11-18T06:00Z',
    ]);
  });

  it('does not read the year that ends a dashed date as a zone offset', () => {
    // Read as a −20:26 offset, "18-Nov-2026" went to the native parser and came back as the reader's local midnight.
    const zone = process.env.TZ;
    process.env.TZ = 'Asia/Kolkata';
    try {
      expect(parseDateValue('18-Nov-2026').toISOString()).toBe('2026-11-18T00:00:00.000Z');
    } finally {
      process.env.TZ = zone;
    }
  });
});

describe('formatClockCompact', () => {
  it('fits the sidebar: day, month and time, no year in the current year', () => {
    const thisYear = new Date().getFullYear();
    expect(formatClockCompact(`${thisYear}-09-17 02:02:08`)).toMatch(/^17 Sep \d{2}:\d{2}$/);
  });

  it('carries the year when it is not the current one', () => {
    expect(formatClockCompact('2019-01-05 12:00:00')).toMatch(/^05 Jan 2019 \d{2}:\d{2}$/);
  });

  it('is empty rather than NaN for a missing or broken value', () => {
    expect(formatClockCompact(null)).toBe('');
    expect(formatClockCompact('garbage-not-a-date')).toBe('');
  });
});
