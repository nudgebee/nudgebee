import React, { useState, useEffect, useMemo } from 'react';
import { Select } from '@ui/Select';
import { Input } from '@ui/Input';
import apiAskNudgebee from '@api1/ask-nudgebee';
import { PROVIDER_LABELS } from './providerRows';

export const GROUP_TESTED = 'Eval-tested';
export const GROUP_UNTESTED = 'Evaluated via another provider';
export const GROUP_DEPRECATED = 'Deprecated';
export const GROUP_CUSTOM = 'Entered by you';

/**
 * Flatten the eval-tested catalog (ai_list_eval_tested_models) into Select
 * options — one per callable name, since the name is what gets saved. Tested,
 * current names first in catalog order, then names evaluated through another
 * provider, then deprecated ones. The group header says which is which and
 * the label repeats it, so the marker survives the flat list the Select shows
 * when only one group is present. Retired models never reach the client.
 */
export const catalogOptions = (models, exclude = []) => {
  const skip = new Set(
    exclude.map((m) =>
      String(m || '')
        .trim()
        .toLowerCase()
    )
  );
  const tested = [];
  const untested = [];
  const deprecated = [];
  for (const m of Array.isArray(models) ? models : []) {
    for (const n of Array.isArray(m?.names) ? m.names : []) {
      const value = String(n?.name || '').trim();
      if (!value || skip.has(value.toLowerCase())) {
        continue;
      }
      const option = { value, searchText: m.display_name || '' };
      if (m.deprecated) {
        deprecated.push({ ...option, label: `${value} · deprecated`, group: GROUP_DEPRECATED });
      } else if (n.tested === false) {
        untested.push({ ...option, label: `${value} · evaluated via another provider`, group: GROUP_UNTESTED });
      } else {
        tested.push({ ...option, label: value, group: GROUP_TESTED });
      }
    }
  }
  return [...tested, ...untested, ...deprecated];
};

const providerLabel = (provider) => PROVIDER_LABELS[provider] || provider || 'this provider';

// What the provider calls the thing being named — Azure saves a deployment
// name and SageMaker an endpoint name, not a model id.
const nameNoun = (provider) => (provider === 'azure' ? 'deployment name' : provider === 'sagemaker' ? 'endpoint name' : 'model name');

/**
 * Model name picker for the v2 LLM configuration forms. Offers the provider's
 * eval-tested models (a reviewed catalog built into llm-server — not what the
 * provider currently serves) and always lets the user type a name that isn't
 * listed: a new release, an Azure deployment, a Bedrock profile. Providers
 * with no catalog entries (OpenAI, Azure, SageMaker today) get a plain text
 * field with a hint rather than an empty dropdown.
 *
 * `region` only matters for Bedrock, whose callable names carry the
 * cross-region inference prefix (us., eu., global., …) for the config's
 * region. `exclude` hides names already on the credential (fallback picking).
 */
const ModelPicker = ({ id = 'llm-model-picker', provider, region = '', value, onChange, label = 'Model name', required = true, error, exclude }) => {
  // null = loading; [] = no catalog for this provider.
  const [catalog, setCatalog] = useState(null);
  const [custom, setCustom] = useState([]);

  useEffect(() => {
    if (!provider) {
      setCatalog([]);
      return undefined;
    }
    let cancelled = false;
    setCatalog(null);
    apiAskNudgebee
      .listEvalTestedModels({ provider, region })
      .then((res) => {
        if (!cancelled) {
          setCatalog(Array.isArray(res?.data?.models) ? res.data.models : []);
        }
      })
      .catch(() => {
        if (!cancelled) {
          setCatalog([]);
        }
      });
    return () => {
      cancelled = true;
    };
  }, [provider, region]);

  const options = useMemo(() => {
    const fromCatalog = catalogOptions(catalog, exclude || []);
    const known = new Set(fromCatalog.map((o) => o.value));
    const extra = [...new Set([...custom, value].filter((v) => v && !known.has(v)))];
    return [...fromCatalog, ...extra.map((v) => ({ value: v, label: v, group: GROUP_CUSTOM }))];
  }, [catalog, exclude, custom, value]);

  if (catalog !== null && catalog.length === 0) {
    return (
      <Input
        id={id}
        label={label}
        size='sm'
        required={required}
        value={value || ''}
        onChange={(next) => onChange(next)}
        onBlur={() => {
          if (typeof value === 'string' && value !== value.trim()) {
            onChange(value.trim());
          }
        }}
        help={`No eval-tested list for ${providerLabel(provider)} yet — enter the ${nameNoun(provider)} as the provider expects it.`}
        error={error}
      />
    );
  }

  return (
    <Select
      id={id}
      label={label}
      size='sm'
      required={required}
      options={options}
      value={value || null}
      onChange={(next) => onChange(next)}
      loading={catalog === null}
      grouped
      // The rows are what the user came for; the headers only sort them.
      defaultGroupsOpen
      searchPlaceholder='Search, or type a name to add it…'
      help={`Models our evals have run on with ${providerLabel(provider)}. Type a name to use one that isn't listed.`}
      error={error}
      onCreateOption={(typed) => {
        const name = String(typed || '').trim();
        if (!name) {
          return false;
        }
        setCustom((prev) => (prev.includes(name) ? prev : [...prev, name]));
        onChange(name);
        return true;
      }}
    />
  );
};

export default ModelPicker;
