import { RESOURCE_TAG_LABEL_PREFIX } from '@lib/eventSearch';
import { safeJSONParse } from '@utils/common';

// Alert labels are the alerting source's own key/values. Nudgebee writes its
// bookkeeping into the same map (nb_*), and the sidebar used to print all of it
// on the first screen: a triage rule id of all zeros, which reads as a broken
// value, and — on PagerDuty events — the integration's routing key, which is a
// secret.
const INTERNAL_PREFIX = 'nb_';

export const isInternalLabel = (key) => String(key ?? '').startsWith(INTERNAL_PREFIX);

// The event service honours nb_record_only for these sources only: elsewhere the
// label is whatever the customer's tooling sent, and the alert was still notified.
const RECORD_ONLY_SOURCES = ['AWS_CloudWatch_Alarm', 'AWS_EventBridge', 'Azure_Monitor_Alert', 'GCP_Metric_Alert'];

export const RECORD_ONLY_TEXT = 'Cleared before it was seen — not notified';

/** An alert that had already ended when first read: stored and counted, and nobody was told. */
export const isRecordOnlyEvent = (event) => {
  if (!RECORD_ONLY_SOURCES.includes(event?.source)) return false;
  const labels = typeof event.labels === 'string' ? safeJSONParse(event.labels) : event.labels;
  return labels?.nb_record_only === 'true';
};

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
