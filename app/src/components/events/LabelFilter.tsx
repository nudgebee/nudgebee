import React, { useMemo, useRef, useState } from 'react';
import FilterDropdown from '@ui/FilterDropdown';
import { toast as snackbar } from '@ui/Toast';
import k8sApi from '@api1/kubernetes';
import { RESOURCE_TAG_LABEL_PREFIX, formatLabelFilter, parseLabelFilter } from '@lib/eventSearch';

interface LabelFilterProps {
  idPrefix: string;
  accountIds: string[];
  startDate: number | Date;
  endDate: number | Date;
  // The label filter the list is filtered by ("application-name=Citrix, tag.owner=team-a").
  labelFilter: string;
  // Called with the new filter text on every change; the caller applies it.
  onChange: (labelFilter: string) => void;
  disabled?: boolean;
}

type Option = { label: string; value: string; badge?: string; type?: string; searchText?: string };

// Keys are looked up over at most the last 7 days of the window. Every alert in
// the window is read to list them (no index serves label keys), and the backend
// refuses windows over 31 days. A key seen only earlier can still be typed.
const KEY_LOOKUP_WINDOW_MS = 7 * 24 * 60 * 60 * 1000;

const isTag = (key: string) => key.startsWith(RESOURCE_TAG_LABEL_PREFIX);
const keyName = (key: string) => (isTag(key) ? key.slice(RESOURCE_TAG_LABEL_PREFIX.length) : key);
const domId = (key: string) => key.replace(/[^a-zA-Z0-9]+/g, '-').toLowerCase();
const uniquePairs = (pairs: [string, string][]) => {
  const seen = new Set<string>();
  return pairs.filter(([key, value]) => {
    const id = JSON.stringify([key, value]);
    if (seen.has(id)) {
      return false;
    }
    seen.add(id);
    return true;
  });
};

interface LabelValuesProps {
  id: string;
  labelKey: string;
  values: string[];
  accountIds: string[];
  start: Date;
  end: Date;
  onChange: (values: string[]) => void;
  disabled?: boolean;
}

// One "<key> is …" dropdown: the key's values on the alerts in view, with how
// many alerts carry each. Values not in the list can be typed.
const LabelValues: React.FC<LabelValuesProps> = ({ id, labelKey, values, accountIds, start, end, onChange, disabled }) => {
  const [options, setOptions] = useState<Option[]>([]);
  const [loading, setLoading] = useState(false);
  const loadedFor = useRef<string | null>(null);

  const load = async () => {
    const scope = [labelKey, accountIds.join(','), start.getTime(), end.getTime()].join('|');
    if (loadedFor.current === scope) {
      return;
    }
    loadedFor.current = scope;
    setOptions([]);
    setLoading(true);
    try {
      const counts = await k8sApi.getEventLabelValueCounts({ account_id: accountIds, start_date: start, end_date: end, labelKey });
      if (loadedFor.current === scope) {
        setOptions(counts.map(({ value, count }) => ({ label: value, value, type: count.toLocaleString() })));
      }
    } catch {
      // Only this request's own failure: a newer one owns the dropdown now.
      if (loadedFor.current === scope) {
        loadedFor.current = null;
        snackbar.error(`Could not load the values of ${keyName(labelKey)}`);
      }
    } finally {
      if (loadedFor.current === scope || loadedFor.current === null) {
        setLoading(false);
      }
    }
  };

  return (
    <FilterDropdown
      id={id}
      label={isTag(labelKey) ? `${keyName(labelKey)} (tag) is` : `${labelKey} is`}
      searchPlaceholder='Search values, or type one'
      multiple
      freeSolo
      options={options}
      value={values}
      onOpen={load}
      onSelect={(_e: any, picked: any) => onChange((Array.isArray(picked) ? picked : []).map((v: any) => String(v?.value ?? v)))}
      isOptionsLoading={loading}
      disabled={disabled}
    />
  );
};

// Filters alerts by their labels, resource tags included. "Label or tag" picks a
// key from the alerts in view (resource tags first, then alert labels, each by
// how many alerts carry it); each picked key then gets its own "<key> is …"
// dropdown. All of them read and write one filter text: values of one key are
// alternatives, different keys must all match, and a bare key also matches the
// resource tag of that name (lib/eventSearch).
const LabelFilter: React.FC<LabelFilterProps> = ({ idPrefix, accountIds, startDate, endDate, labelFilter, onChange, disabled }) => {
  const pairs = useMemo(() => uniquePairs(parseLabelFilter(labelFilter).pairs), [labelFilter]);
  // A key just picked has no values yet, so it lives here until it gets some.
  const [pendingKey, setPendingKey] = useState<string | null>(null);
  const keys = useMemo(() => {
    const inFilter = [...new Set(pairs.map(([key]) => key))];
    return pendingKey && !inFilter.includes(pendingKey) ? [...inFilter, pendingKey] : inFilter;
  }, [pairs, pendingKey]);

  const start = useMemo(() => new Date(startDate), [startDate]);
  const end = useMemo(() => new Date(endDate), [endDate]);

  const [keyOptions, setKeyOptions] = useState<Option[]>([]);
  const [keysLoading, setKeysLoading] = useState(false);
  const keysLoadedFor = useRef<string | null>(null);

  const loadKeys = async () => {
    const scope = [accountIds.join(','), start.getTime(), end.getTime()].join('|');
    if (keysLoadedFor.current === scope) {
      return;
    }
    keysLoadedFor.current = scope;
    setKeyOptions([]);
    setKeysLoading(true);
    try {
      const lookupStart = new Date(Math.max(start.getTime(), end.getTime() - KEY_LOOKUP_WINDOW_MS));
      const counts = await k8sApi.getEventLabelKeys({ account_id: accountIds, start_date: lookupStart, end_date: end });
      if (keysLoadedFor.current === scope) {
        // Resource tags first: a handful among hundreds of alert labels, and the
        // ones people filter by (application, owner, cost centre). Then by how
        // many alerts carry the key.
        const ordered = [...counts].sort((a, b) => Number(isTag(b.key)) - Number(isTag(a.key)) || b.count - a.count || a.key.localeCompare(b.key));
        setKeyOptions(
          ordered.map(({ key, count }) => ({
            label: keyName(key),
            value: key,
            badge: isTag(key) ? 'Tag' : undefined,
            type: count.toLocaleString(),
            searchText: key,
          }))
        );
      }
    } catch {
      if (keysLoadedFor.current === scope) {
        keysLoadedFor.current = null;
        snackbar.error('Could not load labels and tags');
      }
    } finally {
      if (keysLoadedFor.current === scope || keysLoadedFor.current === null) {
        setKeysLoading(false);
      }
    }
  };

  const addTyped = (text: string) => {
    const { pairs: typed, invalid } = parseLabelFilter(text);
    if (invalid.length) {
      snackbar.error(`Use key=value, e.g. application-name=Citrix. Could not read: ${invalid.join(', ')}`);
    }
    if (typed.length) {
      onChange(formatLabelFilter(uniquePairs([...pairs, ...typed])));
    }
  };

  const setValues = (labelKey: string, values: string[]) => {
    // Rebuilt in key order, so a key's dropdown keeps its place as its values change.
    const next = keys.flatMap((key): [string, string][] =>
      key === labelKey ? values.map((value): [string, string] => [key, value]) : pairs.filter(([k]) => k === key)
    );
    if (pendingKey === labelKey) {
      setPendingKey(null);
    }
    onChange(formatLabelFilter(next));
  };

  return (
    <>
      <FilterDropdown
        id={`${idPrefix}-label-key`}
        label='Label or tag'
        searchPlaceholder='Search, or type a key or key=value'
        freeSolo
        options={keyOptions.filter((option) => !keys.includes(option.value))}
        value={null}
        onOpen={loadKeys}
        onSelect={(e: any, picked: any) => {
          const text = String(e?.target?.value ?? '').trim();
          if (!text) {
            return;
          }
          // Typed text with "=" or "," is a filter ("application-name=Citrix, team=a"),
          // not a key: a key holding either would not survive the filter text.
          if (typeof picked === 'string' && /[=,]/.test(text)) {
            addTyped(text);
            return;
          }
          setPendingKey(text);
        }}
        isOptionsLoading={keysLoading}
        disabled={disabled}
      />
      {keys.map((key) => (
        <LabelValues
          key={key}
          id={`${idPrefix}-label-${domId(key)}`}
          labelKey={key}
          values={pairs.filter(([k]) => k === key).map(([, value]) => value)}
          accountIds={accountIds}
          start={start}
          end={end}
          onChange={(values) => setValues(key, values)}
          disabled={disabled}
        />
      ))}
    </>
  );
};

export default LabelFilter;
