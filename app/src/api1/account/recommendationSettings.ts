import { safeJSONParse } from 'src/utils/common';

// Per-account recommendation settings from the cluster settings panel, stored
// in cloud_account_attrs. A blank field means the default applies: api-server
// reads an empty certificate value, or an abandoned_resource field missing
// from the JSON, as "use the default", so a blank is saved rather than skipped.
export const CERTIFICATE_EXPIRY_ATTR = 'certificate_expiry_recommendation';
export const ABANDONED_RESOURCE_ATTR = 'abandoned_resource';

export const DEFAULT_CERTIFICATE_EXPIRY_DAYS = 30;
export const DEFAULT_NETWORK_THRESHOLD = 5000;
export const DEFAULT_OBSERVATION_DAYS = 7;

// toFieldText returns a positive whole number as form text, anything else as ''.
function toFieldText(v: unknown): string {
  const n = typeof v === 'number' ? v : typeof v === 'string' && v.trim() !== '' ? Number(v) : NaN;
  return Number.isInteger(n) && n > 0 ? String(n) : '';
}

export function parseCertificateExpiry(raw: unknown): string {
  return toFieldText(raw);
}

export function buildCertificateExpiryValue(text: string): string {
  return toFieldText(text);
}

export interface AbandonedResourceForm {
  networkThreshold: string;
  observationDays: string;
}

export function parseAbandonedResource(raw: unknown): AbandonedResourceForm {
  const stored = (typeof raw === 'string' ? safeJSONParse(raw) : null) || {};
  return {
    networkThreshold: toFieldText(stored.network_threshold),
    observationDays: toFieldText(stored.observation_days),
  };
}

// buildAbandonedResourceValue keeps only the filled-in fields, so clearing one
// resets just that one to its default.
export function buildAbandonedResourceValue(form: AbandonedResourceForm): string {
  const value: Record<string, number> = {};
  const networkThreshold = toFieldText(form.networkThreshold);
  const observationDays = toFieldText(form.observationDays);
  if (networkThreshold) {
    value.network_threshold = Number(networkThreshold);
  }
  if (observationDays) {
    value.observation_days = Number(observationDays);
  }
  return JSON.stringify(value);
}
