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
  'Compute Engine': ['PROVISIONING', 'STAGING', 'RUNNING', 'STOPPING', 'STOPPED', 'SUSPENDING', 'SUSPENDED', 'REPAIRING', 'TERMINATED'],
  'Cloud SQL': ['RUNNABLE', 'STOPPED'],
  'microsoft.compute/virtualmachines': ['running', 'starting', 'stopping', 'stopped', 'deallocating', 'deallocated', 'unknown'],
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
 * Maps a Summary donut/legend category (ClusterSummary in ec2/Summary.tsx) back to the
 * native state value a service's resources actually store, so clicking a category can
 * deep-link into the Instances tab with that state pre-filtered. Every category maps to
 * exactly one native value (AWS keeps its own Pending/Running/.../Terminated bucket names;
 * GCP and Azure render their own native-state categories directly — see NATIVE_STATE_OPTIONS
 * above for the full list per service). A category with no native equivalent at all (e.g.
 * AWS's "Shutting Down" on a provider that doesn't have one) is simply absent, and
 * navigation falls back to unfiltered.
 */
const NORMALIZED_CATEGORY_TO_NATIVE_STATE: Record<string, Record<string, string>> = {
  AmazonEC2: {
    Pending: 'pending',
    Running: 'running',
    Stopping: 'stopping',
    Stopped: 'stopped',
    'Shutting Down': 'shutting-down',
    Terminated: 'terminated',
  },
  'Compute Engine': {
    Provisioning: 'PROVISIONING',
    Staging: 'STAGING',
    Running: 'RUNNING',
    Stopping: 'STOPPING',
    Stopped: 'STOPPED',
    Suspending: 'SUSPENDING',
    Suspended: 'SUSPENDED',
    Repairing: 'REPAIRING',
    Terminated: 'TERMINATED',
  },
  'microsoft.compute/virtualmachines': {
    Running: 'running',
    Starting: 'starting',
    Stopping: 'stopping',
    Stopped: 'stopped',
    Deallocating: 'deallocating',
    Deallocated: 'deallocated',
    Unknown: 'unknown',
  },
};

export function getNativeStateForCategory(serviceName: string | undefined, category: string): string | undefined {
  if (!serviceName) return undefined;
  return NORMALIZED_CATEGORY_TO_NATIVE_STATE[serviceName]?.[category];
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
 */
export function buildStateApiParams(serviceName: string | undefined, selected: string): { metaStateFilter?: string; status?: string | string[] } {
  if (!selected || selected === 'all') {
    // Show all — no status/state filter. Explicitly pass both Active and Inactive
    // so we override the API's default "Active only" behavior.
    return { status: ['Active', 'Inactive'] };
  }
  if (hasNativeStates(serviceName)) {
    const metaFilter = buildStateFilter(serviceName, selected);
    if (!metaFilter) {
      return { status: ['Active', 'Inactive'] };
    }
    // Native state match — also include Inactive records so terminated/stopped appear.
    return { metaStateFilter: metaFilter, status: ['Active', 'Inactive'] };
  }
  return { status: selected };
}
