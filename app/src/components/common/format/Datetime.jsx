import { Typography } from '@mui/material';
import PropTypes from 'prop-types';
import Tooltip from '@ui/Tooltip';

const ONE_SEC = 1_000;
const ONE_MIN = 60_000;
const ONE_HOUR = 60 * ONE_MIN;
const ONE_DAY = 24 * ONE_HOUR;

const MONTH_ABBR = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];
const pad2 = (n) => String(n).padStart(2, '0');

export function parseDateValue(value) {
  if (value instanceof Date) return value;
  if (typeof value === 'string') {
    // A date alone ("2026-11-18") already reads as UTC midnight; a Z after it would make it invalid.
    if (/^\d{4}-\d{2}-\d{2}$/.test(value)) return new Date(value);
    // A date-time with no zone is UTC. It, and one with a zone as Postgres and Go write it ("…06:00:00+00", "… +0530",
    // "… UTC"), is rewritten to the only form the spec guarantees: "T", at most milliseconds, then "Z" or "±hh:mm".
    // Chrome reads the looser shapes too; Safari rejects "2026-11-18 06:00:00Z", "…+00" and nanoseconds.
    const iso = /^(\d{4}-\d{2}-\d{2})[ T](\d{2}:\d{2}(?::\d{2})?)(\.\d+)?(?:\s*(?:[Zz]|UTC|GMT|([+-]\d{2}):?(\d{2})?))?$/.exec(value);
    if (iso) {
      const [, day, clock, fraction, offsetHours, offsetMinutes] = iso;
      const zone = offsetHours ? `${offsetHours}:${offsetMinutes ?? '00'}` : 'Z';
      return new Date(`${day}T${clock}${fraction ? fraction.slice(0, 4) : ''}${zone}`);
    }
    // Any other shape that names its zone after a clock time ("Wed, 18 Nov 2026 06:00:00 GMT") is left to the native
    // parser. The clock comes first: the "-2026" that ends "18-Nov-2026" is a year, not a −20:26 offset.
    const timezoneRegex = /\d:\d{2}(?::\d{2})?(?:\.\d+)?\s*(?:[Zz]|[+-]\d{2}(?::?\d{2})?|UTC|GMT)$/;
    return new Date(timezoneRegex.test(value) ? value : value + 'Z');
  }
  if (typeof value === 'number') {
    // Anything > ~1e15 is almost certainly nanoseconds (ms-since-epoch is ~1.7e12 in 2025).
    if (value > 1e12 * 1e3) return new Date(Math.floor(value / 1e6));
    return new Date(value);
  }
  return new Date(value);
}

// The year is carried only when it differs from the reference year, so this
// year's dates stay narrow in tight table columns while an older one can no
// longer be mistaken for a recent date. alwaysShowYear opts out of that for
// sparse lists (e.g. certificate expiries) where "07-Nov" alone is ambiguous.
function formatDateShort(date, refDate, alwaysShowYear = false) {
  const base = `${pad2(date.getDate())}-${MONTH_ABBR[date.getMonth()]}`;
  return !alwaysShowYear && date.getFullYear() === refDate.getFullYear() ? base : `${base}-${date.getFullYear()}`;
}

export function formatTooltip(date) {
  const hh = pad2(date.getHours());
  const mm = pad2(date.getMinutes());
  const dd = pad2(date.getDate());
  const mmm = MONTH_ABBR[date.getMonth()];
  const tzPart = new Intl.DateTimeFormat(undefined, { timeZoneName: 'short' }).formatToParts(date).find((p) => p.type === 'timeZoneName');
  const tz = tzPart ? tzPart.value : '';
  return `${hh}:${mm} ${tz}, ${dd}-${mmm}-${date.getFullYear()}`;
}

// formatTooltip for a raw server value, guarded. The component below falls back
// to its empty value on an unparseable date; callers using the formatter on its
// own had no such guard and would render "NaN:NaN , NaN-undefined-NaN".
export function formatClock(value, emptyValue = '') {
  // parseDateValue(null) is the epoch, not an invalid date — check first.
  if (value === null || value === undefined || value === '') return emptyValue;
  const parsed = parseDateValue(value);
  if (!parsed || Number.isNaN(parsed.getTime())) return emptyValue;
  return formatTooltip(parsed);
}

// The same moment, short enough to sit inline next to the relative time:
// "17 Sep 07:32", with the year only when it isn't the current one. Viewer's own
// timezone; the zone name and full date belong in the hover, not in a sidebar
// row that has to wrap to fit them.
export function formatClockCompact(value, emptyValue = '') {
  if (value === null || value === undefined || value === '') return emptyValue;
  const parsed = parseDateValue(value);
  if (!parsed || Number.isNaN(parsed.getTime())) return emptyValue;
  const day = `${pad2(parsed.getDate())} ${MONTH_ABBR[parsed.getMonth()]}`;
  const year = parsed.getFullYear() === new Date().getFullYear() ? '' : ` ${parsed.getFullYear()}`;
  return `${day}${year} ${pad2(parsed.getHours())}:${pad2(parsed.getMinutes())}`;
}

// Buckets per redesign:
//   < 1 sec   → "now"            (no ago/in affix — "now ago" reads wrong)
//   < 1 min   → "X s"            + ago/in
//   < 1 hour  → "X m"            + ago/in
//   < 1 day   → "X hr[s] [Y m]"  + ago/in   (drops "0 m" when minutes are zero)
//   < 3 days  → "X d"            + ago/in
//   ≥ 3 days  → "dd-mmm"          (absolute, no ago/in; "dd-mmm-yyyy" off-year or with alwaysShowYear)
function formatRelative(deltaMs) {
  if (deltaMs < ONE_SEC) {
    return { mainText: 'now', useRelativeAffix: false };
  }
  if (deltaMs < ONE_MIN) {
    const secs = Math.floor(deltaMs / ONE_SEC);
    return { mainText: `${secs}s`, useRelativeAffix: true };
  }
  if (deltaMs < ONE_HOUR) {
    const mins = Math.floor(deltaMs / ONE_MIN);
    return { mainText: `${mins}m`, useRelativeAffix: true };
  }
  if (deltaMs < ONE_DAY) {
    const hrs = Math.floor(deltaMs / ONE_HOUR);
    const mins = Math.floor((deltaMs % ONE_HOUR) / ONE_MIN);
    if (mins === 0) {
      return { mainText: `${hrs}h`, useRelativeAffix: true };
    }
    return { mainText: `${hrs}h ${mins}m`, useRelativeAffix: true };
  }
  if (deltaMs < 3 * ONE_DAY) {
    const days = Math.floor(deltaMs / ONE_DAY);
    return { mainText: `${days}d`, useRelativeAffix: true };
  }
  // ≥ 3 days: caller renders the absolute date instead of mainText.
  return { mainText: null, useRelativeAffix: false };
}

export default function Datetime({
  value,
  baseDate = new Date(),
  suffix = '',
  sx = {},
  sxSuffix = {},
  sxPrefix = {},
  emptyValue = '-',
  // eslint-disable-next-line no-unused-vars
  maxLevel = 1, // accepted for API stability; new bucket logic auto-selects unit count
  showTooltip = true,
  prefix = '',
  sxSuffixSecondary = true,
  sxSecondary = false,
  sxPrefixSecondary = true,
  alwaysShowYear = false,
}) {
  const parsed = value ? parseDateValue(value) : null;
  // An unparseable value falls back to the same placeholder as a missing one;
  // it used to reach the formatters and render as "NaN-undefined".
  if (!parsed || Number.isNaN(parsed.getTime())) {
    return (
      <Typography
        key='empty'
        display={'inline'}
        sx={{
          color: sxSuffixSecondary ? 'var(--ds-gray-500)' : 'var(--ds-gray-700)',
          fontSize: sxSuffixSecondary ? 'var(--ds-text-small)' : 'var(--ds-text-body)',
          fontWeight: 'var(--ds-font-weight-regular)',
          marginLeft: 'var(--ds-space-1)',
          ...sxSuffix,
        }}
      >
        {emptyValue}
      </Typography>
    );
  }

  const dateValue = parsed;
  const ref = baseDate || new Date();
  const deltaMs = Math.abs(ref.getTime() - dateValue.getTime());
  const isFuture = dateValue > ref;

  const { mainText: relativeText, useRelativeAffix } = formatRelative(deltaMs);
  const isAbsolute = relativeText === null;
  const mainText = isAbsolute ? formatDateShort(dateValue, ref, alwaysShowYear) : relativeText;

  const valueStyle = {
    color: sxSecondary ? 'var(--ds-gray-500)' : 'var(--ds-gray-700)',
    fontSize: sxSecondary ? 'var(--ds-text-small)' : 'var(--ds-text-body)',
    fontWeight: 'var(--ds-font-weight-regular)',
    marginBottom: '0px',
    ...sx,
  };
  const prefixStyle = {
    color: sxPrefixSecondary ? 'var(--ds-gray-500)' : 'var(--ds-gray-700)',
    fontSize: sxPrefixSecondary ? 'var(--ds-text-small)' : 'var(--ds-text-body)',
    fontWeight: 'var(--ds-font-weight-regular)',
    marginRight: 'var(--ds-space-1)',
    ...sxPrefix,
  };
  const affixStyle = {
    color: sxSuffixSecondary ? 'var(--ds-gray-500)' : 'var(--ds-gray-700)',
    fontSize: sxSuffixSecondary ? 'var(--ds-text-small)' : 'var(--ds-text-body)',
    fontWeight: 'var(--ds-font-weight-regular)',
    marginBottom: '0px',
    ...sxSuffix,
  };

  const body = (
    <Typography component='span' display={'inline-flex'} alignItems={'center'}>
      {prefix && (
        <Typography component='span' sx={prefixStyle}>
          {prefix}
        </Typography>
      )}
      {isFuture && useRelativeAffix && (
        <Typography component='span' sx={{ ...affixStyle, marginRight: 'var(--ds-space-1)' }}>
          in
        </Typography>
      )}
      <Typography component='span' sx={valueStyle}>
        {mainText}
      </Typography>
      {suffix && (
        <Typography component='span' sx={{ ...affixStyle, marginLeft: 'var(--ds-space-1)' }}>
          {suffix}
        </Typography>
      )}
      {!isFuture && useRelativeAffix && (
        <Typography component='span' sx={{ ...affixStyle, marginLeft: 'var(--ds-space-1)' }}>
          ago
        </Typography>
      )}
    </Typography>
  );

  if (!showTooltip) return body;

  return <Tooltip title={formatTooltip(dateValue)}>{body}</Tooltip>;
}

Datetime.propTypes = {
  value: PropTypes.oneOfType([PropTypes.string, PropTypes.instanceOf(Date), PropTypes.number]),
  baseDate: PropTypes.instanceOf(Date),
  suffix: PropTypes.string,
  sx: PropTypes.object,
  sxSuffix: PropTypes.object,
  emptyValue: PropTypes.string,
  maxLevel: PropTypes.number,
  showTooltip: PropTypes.bool,
  prefix: PropTypes.string,
  sxSuffixSecondary: PropTypes.bool,
  sxSecondary: PropTypes.bool,
  sxPrefixSecondary: PropTypes.bool,
  sxPrefix: PropTypes.object,
  alwaysShowYear: PropTypes.bool,
};
