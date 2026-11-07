/**
 * Native cloud-provider state filter helpers.
 *
 * The DB `status` column only stores `Active` / `Inactive`. Detailed native states
 * (running / stopped / terminated / deallocated / Online / RUNNABLE etc.) live inside
 * the `meta` JSON field at a service-specific path, and are filtered via RPC's
 * `meta: { _contains: "..." }` operator.
 */

export const META_STATE_KEY: Record<string, string[]> = {
  AmazonEC2: ['State', 'Name'],
  AmazonRDS: ['DBInstanceStatus'],
  'Compute Engine': ['status'],
  'Cloud SQL': ['state'],
  'microsoft.compute/virtualmachines': ['powerState'],
  'microsoft.sql/servers': ['properties', 'status'],
  'microsoft.sql/managedinstances': ['properties', 'state'],
  'microsoft.dbforpostgresql/flexibleservers': ['properties', 'state'],
};

const NATIVE_STATE_OPTIONS: Record<string, string[]> = {
  AmazonEC2: ['running', 'stopped', 'terminated', 'shutting-down', 'pending', 'stopping'],
  AmazonRDS: ['available', 'deleting', 'backing-up', 'modifying', 'configuring-enhanced-monitoring', 'inaccessible-encryption-credentials'],
  'Compute Engine': ['RUNNING', 'TERMINATED', 'STOPPING', 'STAGING'],
  'Cloud SQL': ['RUNNABLE', 'STOPPED'],
  'microsoft.compute/virtualmachines': ['running', 'deallocated', 'stopped'],
  'microsoft.sql/servers': ['Online', 'Paused'],
  'microsoft.sql/managedinstances': ['Ready', 'Stopped', 'Stopping', 'Starting', 'Provisioning'],
  'microsoft.dbforpostgresql/flexibleservers': ['Ready'],
};

const ALL_OPTION = { label: 'All', value: 'all' };
const FALLBACK_OPTIONS = [
  { label: 'Active', value: 'Active' },
  { label: 'Inactive', value: 'Inactive' },
];

export type StateOption = { label: string; value: string };

export function hasNativeStates(serviceName: string | undefined): boolean {
  return !!(serviceName && META_STATE_KEY[serviceName]);
}

// Format raw provider state (e.g. "running", "RUNNING", "shutting-down", "backing-up")
// into a consistent Title Case label for display ("Running", "Shutting Down", "Backing Up").
// The underlying value is preserved unchanged for the API filter to match.
function toTitleCase(raw: string): string {
  return raw
    .toLowerCase()
    .split(/[-_\s]+/)
    .filter(Boolean)
    .map((w) => w.charAt(0).toUpperCase() + w.slice(1))
    .join(' ');
}

export function getStateDropdownOptions(serviceName: string | undefined): StateOption[] {
  if (!serviceName) return [ALL_OPTION, ...FALLBACK_OPTIONS];
  const native = NATIVE_STATE_OPTIONS[serviceName];
  if (native) {
    return [ALL_OPTION, ...native.map((s) => ({ label: toTitleCase(s), value: s }))];
  }
  return [ALL_OPTION, ...FALLBACK_OPTIONS];
}

// Native states that indicate the resource is up/healthy — rendered as a green chip.
const HEALTHY_STATES = new Set(['running', 'active', 'available', 'online', 'runnable', 'ready']);

export function getStateColor(state: string | null | undefined): '' | 'green' {
  if (!state) return '';
  return HEALTHY_STATES.has(state.toLowerCase()) ? 'green' : '';
}

export function getInstanceState(serviceName: string | undefined, meta: any): string | null {
  if (!serviceName) return null;
  const keys = META_STATE_KEY[serviceName];
  if (!keys || !meta) return null;
  let v: any = meta;
  for (const k of keys) {
    if (v == null || typeof v !== 'object') return null;
    v = v[k];
  }
  return typeof v === 'string' ? v : null;
}

/**
 * Maps the cross-cloud normalized instance-state categories shown on the Summary
 * donut/legend (ClusterSummary in ec2/Summary.tsx: Pending/Running/Stopping/Stopped/
 * Shutting Down/Terminated) back to the native state value(s) a service's resources
 * actually store, so clicking a category can deep-link into the Instances tab with
 * that state pre-filtered. Most categories map to exactly one native value; Azure's
 * "Stopped" bucket genuinely folds two distinct native powerStates together ('stopped'
 * — OS shut down, still billed/allocated — and 'deallocated' — resources released),
 * see getInstanceState's classification in ec2/Summary.tsx and the 'stop' action
 * handler in azure_vm.go (always deallocates, never leaves a VM in plain 'stopped'),
 * so both are listed and OR'd together by buildStateApiParams/getCloudResource rather
 * than guessing a single one and silently hiding whichever VMs are in the other state.
 * A service/category combo with no native equivalent at all (e.g. GCP never reports a
 * distinct "shutting-down" state) is omitted on purpose — navigation then falls back
 * to unfiltered, same as before this map existed.
 */
const NORMALIZED_CATEGORY_TO_NATIVE_STATES: Record<string, Record<string, string[]>> = {
  AmazonEC2: {
    Pending: ['pending'],
    Running: ['running'],
    Stopping: ['stopping'],
    Stopped: ['stopped'],
    'Shutting Down': ['shutting-down'],
    Terminated: ['terminated'],
  },
  'Compute Engine': {
    Pending: ['STAGING'],
    Running: ['RUNNING'],
    Stopping: ['STOPPING'],
    Terminated: ['TERMINATED'],
  },
  'microsoft.compute/virtualmachines': {
    Running: ['running'],
    Stopped: ['deallocated', 'stopped'],
  },
};

export function getNativeStatesForCategory(serviceName: string | undefined, category: string): string[] | undefined {
  if (!serviceName) return undefined;
  return NORMALIZED_CATEGORY_TO_NATIVE_STATES[serviceName]?.[category];
}

/**
 * Build the JSON blob for RPC `meta: { _contains: <json> }`, nested per service.
 * Example: AmazonEC2 + "running" → `{"State":{"Name":"running"}}`.
 */
export function buildStateFilter(serviceName: string | undefined, stateValue: string): string | null {
  if (!serviceName) return null;
  const keys = META_STATE_KEY[serviceName];
  if (!keys) return null;
  let obj: any = stateValue;
  for (let i = keys.length - 1; i >= 0; i--) {
    obj = { [keys[i]]: obj };
  }
  return JSON.stringify(obj);
}

/**
 * Build the API params for `getCloudResource` given the current dropdown selection
 * and the service. Returns either `metaStateFilter` (native states) or `status`
 * (fallback Active/Inactive), or neither (show all).
 *
 * `selected` is normally a single native value (what the dropdown itself ever sets),
 * but a Summary-page deep link can pre-select a comma-joined composite — e.g. Azure's
 * "Stopped" category carries 'deallocated,stopped' — in which case `metaStateFilter`
 * comes back as an array and getCloudResource OR's the two conditions together.
 */
export function buildStateApiParams(
  serviceName: string | undefined,
  selected: string
): { metaStateFilter?: string | string[]; status?: string | string[] } {
  if (!selected || selected === 'all') {
    // Show all — no status/state filter. Explicitly pass both Active and Inactive
    // so we override the API's default "Active only" behavior.
    return { status: ['Active', 'Inactive'] };
  }
  if (hasNativeStates(serviceName)) {
    const metaFilters = selected
      .split(',')
      .map((v) => v.trim())
      .filter(Boolean)
      .map((v) => buildStateFilter(serviceName, v))
      .filter((f): f is string => !!f);
    if (metaFilters.length === 0) {
      return { status: ['Active', 'Inactive'] };
    }
    // Native state match — also include Inactive records so terminated/stopped appear.
    return { metaStateFilter: metaFilters.length === 1 ? metaFilters[0] : metaFilters, status: ['Active', 'Inactive'] };
  }
  return { status: selected };
}
