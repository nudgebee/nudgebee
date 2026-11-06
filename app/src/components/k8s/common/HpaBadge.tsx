import { useEffect, useState } from 'react';
import { Label } from '@ui/Label';
import apiKubernetes1 from '@api1/kubernetes1';

export interface HpaMetric {
  type?: string;
  resource?: string;
  container?: string;
  target_type?: string;
  target?: number | string;
}

/** A workload's HPA as a recommendation's add_info.hpa has it. The workload row gives the same fields. */
export interface HpaSummary {
  status?: string;
  min?: number;
  max?: number;
  metrics?: HpaMetric[];
}

const RESOURCE_NAMES: Record<string, string> = { cpu: 'CPU', memory: 'memory' };

// Past two metrics with long names. Below this the label fits a wide container and
// ellipsizes in a narrow one.
const TOOLTIP_CHAR_LIMIT = 100;

const metricLabel = ({ type, resource = '', container, target_type: targetType, target }: HpaMetric): string => {
  const value = target == null ? '' : `${target}${targetType === 'Utilization' ? '%' : ''}`;
  if (type === 'Resource' || type === 'ContainerResource') {
    return [RESOURCE_NAMES[resource] ?? resource, value, container && `(${container})`].filter(Boolean).join(' ');
  }
  return [type === 'External' ? 'external metric' : 'custom metric', resource, value && `at ${value}`].filter(Boolean).join(' ');
};

/**
 * "Autoscaled by HPA: 2–10 replicas, CPU 70%", or "HPA status unknown". No badge
 * only when the workload has no HPA: an unknown status must not look like that.
 */
export const HpaBadge = ({ hpa }: { hpa?: HpaSummary | null }) => {
  if (!hpa || hpa.status === 'absent') return null;
  const known = hpa.status === 'present' && hpa.min != null && hpa.max != null;
  const text = known
    ? [`Autoscaled by HPA: ${hpa.min}–${hpa.max} replicas`, ...(hpa.metrics ?? []).map(metricLabel)].join(', ')
    : 'HPA status unknown';
  return (
    <Label text={text} tone={known ? 'info' : 'neutral'} textTransform='none' maxWidth='100%' displayTooltip tooltipCharLimit={TOOLTIP_CHAR_LIMIT} />
  );
};

export const WorkloadHpaBadge = ({ accountId, resourceId }: { accountId: string; resourceId: string }) => {
  const [hpa, setHpa] = useState<HpaSummary | null>(null);

  useEffect(() => {
    let current = true;
    setHpa(null);
    apiKubernetes1
      .getWorkloadHpa(accountId, resourceId)
      .catch(() => ({ status: 'unknown' }))
      .then((result: HpaSummary | null) => {
        if (current) setHpa(result);
      });
    return () => {
      current = false;
    };
  }, [accountId, resourceId]);

  return <HpaBadge hpa={hpa} />;
};
