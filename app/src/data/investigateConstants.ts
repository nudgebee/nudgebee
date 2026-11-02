// Domain constants for the investigate page and related components.
// Other files using the same magic strings can import from here incrementally.

export const SUBJECT_STATUS = {
  UNRESOLVED: 'Unresolved',
} as const;

export const SUBJECT_TYPE = {
  POD: 'pod',
  CLOUD_ACCOUNT: 'cloud_account',
} as const;

export const AGGREGATION_KEY = {
  ANOMALY: 'Anomaly',
  KUBE_PERSISTENT_VOLUME_FILLING_UP: 'KubePersistentVolumeFillingUp',
  CPU_THROTTLING_HIGH: 'CPUThrottlingHigh',
  POD_MEMORY_REACHING_LIMIT: 'PodMemoryReachingLimit',
  IMAGE_PULL_BACKOFF_REPORTER: 'image_pull_backoff_reporter',
  KUBE_NODE_NOT_READY: 'KubeNodeNotReady',
  CPU_THROTTLING_PREDICTED: 'CPUThrottlingPredicted',
  CPU_SATURATION_PREDICTED: 'CPUSaturationPredicted',
  CPU_THROTTLING_SLO_BREACHED: 'CPUThrottlingSLOBreached',
  CPU_SATURATION_SLO_BREACHED: 'CPUSaturationSLOBreached',
  MEMORY_SATURATION_PREDICTED: 'MemorySaturationPredicted',
  MEMORY_SATURATION_SLO_BREACHED: 'MemorySaturationSLOBreached',
  KUBERNETES_VOLUME_OUT_OF_DISK_SPACE: 'KubernetesVolumeOutOfDiskSpace',
  DISK_SATURATION_PREDICTED: 'DiskSaturationPredicted',
  DISK_SATURATION_SLO_BREACHED: 'DiskSaturationSLOBreached',
} as const;

// Alert keys that take the CPU fixes: raise the CPU limit, add replicas, or restart.
// The CPU SLO forecasts and breach alerts take the same fixes as CPUThrottlingHigh.
export const CPU_LIMIT_ALERT_KEYS: readonly string[] = [
  AGGREGATION_KEY.CPU_THROTTLING_HIGH,
  AGGREGATION_KEY.CPU_THROTTLING_PREDICTED,
  AGGREGATION_KEY.CPU_SATURATION_PREDICTED,
  AGGREGATION_KEY.CPU_THROTTLING_SLO_BREACHED,
  AGGREGATION_KEY.CPU_SATURATION_SLO_BREACHED,
];

// Alert keys that take the memory fixes: raise the memory limit, add replicas, or restart.
// The memory SLO forecasts and breach alerts take the same fixes as PodMemoryReachingLimit.
export const MEMORY_LIMIT_ALERT_KEYS: readonly string[] = [
  AGGREGATION_KEY.POD_MEMORY_REACHING_LIMIT,
  AGGREGATION_KEY.MEMORY_SATURATION_PREDICTED,
  AGGREGATION_KEY.MEMORY_SATURATION_SLO_BREACHED,
];

// Alert keys that take the PVC resize fix. The disk SLO forecasts and breach alerts take
// it too; the server refuses it when the claim's StorageClass does not allow expansion.
export const PVC_RESIZE_ALERT_KEYS: readonly string[] = [
  AGGREGATION_KEY.KUBE_PERSISTENT_VOLUME_FILLING_UP,
  AGGREGATION_KEY.KUBERNETES_VOLUME_OUT_OF_DISK_SPACE,
  AGGREGATION_KEY.DISK_SATURATION_PREDICTED,
  AGGREGATION_KEY.DISK_SATURATION_SLO_BREACHED,
];

// Alert keys that support the "Resolve Event" action
export const RESOLVABLE_ALERT_KEYS = [
  AGGREGATION_KEY.KUBE_PERSISTENT_VOLUME_FILLING_UP,
  AGGREGATION_KEY.DISK_SATURATION_PREDICTED,
  AGGREGATION_KEY.DISK_SATURATION_SLO_BREACHED,
  ...CPU_LIMIT_ALERT_KEYS,
  ...MEMORY_LIMIT_ALERT_KEYS,
  AGGREGATION_KEY.IMAGE_PULL_BACKOFF_REPORTER,
  AGGREGATION_KEY.KUBE_NODE_NOT_READY,
] as const;

export const RCA_STATUS = {
  COMPLETED: 'COMPLETED',
  FAILED: 'FAILED',
  IN_PROGRESS: 'IN_PROGRESS',
} as const;
