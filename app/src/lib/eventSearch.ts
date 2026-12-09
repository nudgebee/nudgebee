import { escapeLikePattern } from '@lib/HttpService';

// Columns the events search box matches. The title alone misses most cloud
// alerts: a CloudWatch title is "AmazonEC2::<instance id>::Threshold Crossed…",
// while the alarm name that carries the host or app ("<instance id>-web-01-CPUUtilization") is the
// aggregation_key. aggregation_key holds the alert name for every source
// (CloudWatch alarm, Prometheus alertname, Azure and GCP rule), and
// subject_name is the resource. All three are plain text columns on events, so
// matching them costs the same as matching the title (#41158).
const EVENT_SEARCH_COLUMNS = ['title', 'subject_name', 'aggregation_key'];

// Where-clause fragment for the events search box, or null for blank input.
// Push it into an `_and` list so it composes with an exact `title` filter set by
// a drill-down instead of replacing it.
export function eventSearchClause(text?: string | null): Record<string, any> | null {
  const trimmed = text?.trim();
  if (!trimmed) {
    return null;
  }
  const pattern = '%' + escapeLikePattern(trimmed) + '%';
  return { _or: EVENT_SEARCH_COLUMNS.map((column) => ({ [column]: { _ilike: pattern } })) };
}

// Cloud alerts carry their resource's tags as labels "tag.<key>" (copied when the
// alert is stored). The alert page shows them without the prefix, so a key typed
// without it matches the alert's own label or the tag of that name.
export const RESOURCE_TAG_LABEL_PREFIX = 'tag.';

/**
 * Parses "key=value, key2:value2" into pairs. Splits each pair on its first '='
 * or, when there is none, its first ':' — tag keys can contain ':'
 * (aws:cloudformation:stack-name) and values can contain both. Values stay
 * strings: labels are stored as strings, and a number never matches one.
 * A value with a comma is written in double quotes, a quote inside doubled:
 * team="Finance, Ops" (formatLabelFilter does this).
 */
export function parseLabelFilter(text?: string | null): { pairs: [string, string][]; invalid: string[] } {
  const pairs: [string, string][] = [];
  const invalid: string[] = [];
  const s = text ?? '';
  let i = 0;
  while (i < s.length) {
    const comma = s.indexOf(',', i);
    let end = comma === -1 ? s.length : comma;
    const piece = s.slice(i, end);
    const at = piece.includes('=') ? piece.indexOf('=') : piece.indexOf(':');
    const key = at > 0 ? piece.slice(0, at).trim() : '';
    let value = '';
    if (key) {
      let start = i + at + 1;
      while (s[start] === ' ') start++;
      if (s[start] === '"') {
        let j = start + 1;
        let closed = false;
        while (j < s.length) {
          if (s[j] === '"' && s[j + 1] === '"') {
            value += '"';
            j += 2;
          } else if (s[j] === '"') {
            closed = true;
            j++;
            break;
          } else {
            value += s[j++];
          }
        }
        const next = s.indexOf(',', j);
        end = next === -1 ? s.length : next;
        if (!closed || s.slice(j, end).trim()) {
          value = '';
        }
      } else {
        value = s.slice(start, end).trim();
      }
    }
    if (key && value) {
      pairs.push([key, value]);
    } else if (s.slice(i, end).trim()) {
      invalid.push(s.slice(i, end).trim());
    }
    i = end + 1;
  }
  return { pairs, invalid };
}

// The filter text for pairs, read back by parseLabelFilter.
export function formatLabelFilter(pairs: [string, string][]): string {
  const quote = (value: string) => (/[,"]/.test(value) || value !== value.trim() ? `"${value.replace(/"/g, '""')}"` : value);
  return pairs.map(([key, value]) => `${key}=${quote(value)}`).join(', ');
}

// Where-clause fragment for the labels filter, or null when nothing parses.
// Values of one key are alternatives (application-name=Citrix, application-name=Billing
// is either); different keys must all match. Push it into an `_and` list like
// eventSearchClause.
export function eventLabelsClause(text?: string | null): Record<string, any> | null {
  const { pairs } = parseLabelFilter(text);
  if (pairs.length === 0) {
    return null;
  }
  const valuesByKey = new Map<string, string[]>();
  for (const [key, value] of pairs) {
    valuesByKey.set(key, [...(valuesByKey.get(key) ?? []), value]);
  }
  const contains = (key: string, value: string) => ({ labels: { _contains: JSON.stringify({ [key]: value }) } });
  return {
    _and: [...valuesByKey].map(([key, values]) => {
      const keys = key.startsWith(RESOURCE_TAG_LABEL_PREFIX) ? [key] : [key, RESOURCE_TAG_LABEL_PREFIX + key];
      const matches = values.flatMap((value) => keys.map((k) => contains(k, value)));
      return matches.length === 1 ? matches[0] : { _or: matches };
    }),
  };
}
