import { RESOURCE_TAG_LABEL_PREFIX } from '@lib/eventSearch';

// Alert labels are the alerting source's own key/values. Nudgebee writes its
// bookkeeping into the same map (nb_*), and the sidebar used to print all of it
// on the first screen: a triage rule id of all zeros, which reads as a broken
// value, and — on PagerDuty events — the integration's routing key, which is a
// secret.
const INTERNAL_PREFIX = 'nb_';

export const isInternalLabel = (key) => String(key ?? '').startsWith(INTERNAL_PREFIX);

/** {alert labels}, {our own} — the second goes behind "Show internal fields". */
export const splitInternalLabels = (labels) => {
  const entries = Object.entries(labels || {});
  return [Object.fromEntries(entries.filter(([key]) => !isInternalLabel(key))), Object.fromEntries(entries.filter(([key]) => isInternalLabel(key)))];
};

/**
 * {alert labels}, {resource tags} — cloud alerts carry their resource's tags as
 * "tag.<key>" labels. They are the resource's, not the alert's, so they get a
 * group of their own, shown without the prefix.
 */
export const splitResourceTags = (labels) => {
  const entries = Object.entries(labels || {});
  const isTag = ([key]) => String(key).startsWith(RESOURCE_TAG_LABEL_PREFIX);
  return [
    Object.fromEntries(entries.filter((entry) => !isTag(entry))),
    Object.fromEntries(entries.filter(isTag).map(([key, value]) => [key.slice(RESOURCE_TAG_LABEL_PREFIX.length), value])),
  ];
};
