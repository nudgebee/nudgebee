import React, { useMemo, useRef, useState } from 'react';
import FilterDropdown from '@ui/FilterDropdown';
import { toast as snackbar } from '@ui/Toast';
import apiKG from '@api1/knowledge-graph';
import k8sApi from '@api1/kubernetes';
import { RESOURCE_TAG_LABEL_PREFIX, formatLabelFilter, parseLabelFilter } from '@lib/eventSearch';

interface ResourceTagFilterProps {
  idPrefix: string;
  accountIds: string[];
  // The accounts list of the page ({id | value, cloud_provider}); keys come from its cloud accounts.
  accounts: any[];
  startDate: number | Date;
  endDate: number | Date;
  // The label filter text the list is filtered by ("tag.application-name=Citrix, ...").
  labelFilter: string;
  // Called with the new filter text when values are picked; the caller applies it.
  onChange: (labelFilter: string) => void;
  disabled?: boolean;
}

type Option = { label: string; value: string };

const tagKeyOf = (labelKey: string) => (labelKey.startsWith(RESOURCE_TAG_LABEL_PREFIX) ? labelKey.slice(RESOURCE_TAG_LABEL_PREFIX.length) : null);

// Only alerts of these providers carry their resource's tags (event/resource_tags.go).
const TAGGED_PROVIDERS = ['AWS', 'Azure', 'GCP'];

// Pick a resource tag and its values instead of typing key=value. Keys are the tag
// keys of the cloud accounts' resources (knowledge graph); values are those of the
// alerts in view, with how many alerts carry each. Picking writes into the same
// label filter text as the input next to it, so both stay one filter: values of a
// tag are alternatives, different tags must all match.
const ResourceTagFilter: React.FC<ResourceTagFilterProps> = ({
  idPrefix,
  accountIds,
  accounts,
  startDate,
  endDate,
  labelFilter,
  onChange,
  disabled,
}) => {
  const pairs = useMemo(() => parseLabelFilter(labelFilter).pairs, [labelFilter]);
  const [pickedKey, setPickedKey] = useState<string | null>(null);
  // Until a key is picked, show the first tag already in the filter (e.g. from the URL).
  const tagKey = pickedKey ?? pairs.map(([key]) => tagKeyOf(key)).find(Boolean) ?? null;
  const labelKey = tagKey ? RESOURCE_TAG_LABEL_PREFIX + tagKey : '';
  const selectedValues = pairs.filter(([key]) => key === labelKey).map(([, value]) => value);

  const accountsKey = accountIds.join(',');
  // Keys from the picked cloud accounts, or every cloud account when none is
  // picked: the graph's other label keys (Kubernetes pod labels) never appear
  // on an alert as a tag.
  const keyAccountIds = useMemo(() => {
    const cloud = accounts.filter((acc) => TAGGED_PROVIDERS.includes(acc?.cloud_provider)).map((acc) => acc.id || acc.value);
    return accountIds.length ? cloud.filter((id) => accountIds.includes(id)) : cloud;
  }, [accounts, accountIds]);
  const keyAccountsKey = keyAccountIds.join(',');
  const [keyOptions, setKeyOptions] = useState<Option[]>([]);
  const [keysLoading, setKeysLoading] = useState(false);
  const keysLoadedFor = useRef<string | null>(null);
  const [valueOptions, setValueOptions] = useState<Option[]>([]);
  const [valuesLoading, setValuesLoading] = useState(false);
  const valuesLoadedFor = useRef<string | null>(null);

  const loadKeys = async () => {
    if (keysLoadedFor.current === keyAccountsKey) {
      return;
    }
    keysLoadedFor.current = keyAccountsKey;
    if (!keyAccountIds.length) {
      setKeyOptions([]);
      return;
    }
    setKeysLoading(true);
    try {
      const keys = await apiKG.getLabelKeys(keyAccountIds);
      setKeyOptions([...keys].sort((a, b) => a.localeCompare(b)).map((key) => ({ label: key, value: key })));
    } catch {
      keysLoadedFor.current = null;
      snackbar.error('Could not load resource tags');
    } finally {
      setKeysLoading(false);
    }
  };

  const loadValues = async () => {
    if (!labelKey) {
      return;
    }
    const start = new Date(startDate);
    const end = new Date(endDate);
    const scope = [labelKey, accountsKey, start.getTime(), end.getTime()].join('|');
    if (valuesLoadedFor.current === scope) {
      return;
    }
    valuesLoadedFor.current = scope;
    setValueOptions([]);
    setValuesLoading(true);
    try {
      const counts = await k8sApi.getEventLabelValueCounts({ account_id: accountIds, start_date: start, end_date: end, labelKey });
      if (valuesLoadedFor.current === scope) {
        setValueOptions(counts.map(({ value, count }) => ({ label: `${value} (${count.toLocaleString()})`, value })));
      }
    } catch {
      valuesLoadedFor.current = null;
      snackbar.error('Could not load tag values');
    } finally {
      setValuesLoading(false);
    }
  };

  const onKeySelect = (_e: any, picked: any) => {
    const key = picked?.value ?? picked ?? null;
    if (!key && labelKey) {
      // Clearing the tag drops its values from the filter.
      onChange(formatLabelFilter(pairs.filter(([k]) => k !== labelKey)));
    }
    // '' (not null) once cleared, so the key does not fall back to another tag in the filter.
    setPickedKey(key ?? '');
    valuesLoadedFor.current = null;
    setValueOptions([]);
  };

  const onValuesSelect = (_e: any, picked: any) => {
    const values: string[] = (Array.isArray(picked) ? picked : []).map((v: any) => v?.value ?? v);
    const others = pairs.filter(([key]) => key !== labelKey);
    onChange(formatLabelFilter([...others, ...values.map((value): [string, string] => [labelKey, value])]));
  };

  return (
    <>
      <FilterDropdown
        id={`${idPrefix}-tag-key`}
        label='Resource tag'
        searchPlaceholder='Search tags'
        options={keyOptions}
        value={tagKey}
        onOpen={loadKeys}
        onSelect={onKeySelect}
        isOptionsLoading={keysLoading}
        disabled={disabled}
      />
      <FilterDropdown
        id={`${idPrefix}-tag-value`}
        label={tagKey ? `${tagKey} is` : 'Tag value'}
        searchPlaceholder='Search values'
        multiple
        options={valueOptions}
        value={selectedValues}
        onOpen={loadValues}
        onSelect={onValuesSelect}
        isOptionsLoading={valuesLoading}
        disabled={disabled || !tagKey}
      />
    </>
  );
};

export default ResourceTagFilter;
