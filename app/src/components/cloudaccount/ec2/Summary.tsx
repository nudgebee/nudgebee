import React, { useEffect, useMemo, useState } from 'react';
import { Box, Stack, Typography } from '@mui/material';
import { useRouter } from 'next/router';
import SummarySkeletonLoader from '@shared/SummarySkeletonLoader';
import { formatMemory, formatNumber } from '@lib/formatter';
import CustomTable from '@shared/tables/CustomTable';
import apiCloudAccount from '@api1/cloud-account';
import { useCurrencySymbol } from '@hooks/useCurrencySymbol';
import type { ICustomTableRow } from './types';
import { CustomText } from '@components/cloudaccount/common';
import Text from '@shared/format/Text';
import Chart from '@ui/Chart';
import { getLast7Days } from '@lib/datetime';
import TotalCostChart from '@components/cloudaccount/CostChart';
import { ListingLayout } from '@ui/ListingLayout';
import CustomDateTimeRangePicker from '@shared/widgets/CustomDateTimeRangePicker';
import DSCard from '@ui/Card';
import { Stat } from '@ui/Stat';
import Chip from '@ui/Chip';
import { ds, resolveColors } from '@utils/colors';
import { CloudCostSummary } from '@components/cloudaccount/CloudCostSummary';
import { CloudRecentEvents } from '@components/cloudaccount/CloudRecentEvents';
import { useLiveResourceMetrics } from '@components/cloudaccount/cloud-metrics/useLiveResourceMetrics';
import { useServiceResources } from '@components/cloudaccount/cloud-metrics/useServiceResources';
import { LiveMetricCharts } from '@components/cloudaccount/cloud-metrics/LiveMetricCharts';
import { getNativeStateForCategory, getStateDropdownOptions, getInstanceState as getNativeInstanceState } from '@components/cloudaccount/stateFilter';

const _INSTANCE_TABLE_ID = 'INSTANCE_TABLE_ID';

const _INSTANCE_TYPE_CHIP_LIMIT = 4;

// Column widths sized to typical values: Count is a single number (10%), Name
// is the longest free-form string (~50%), the rest are short labels (~20%).
const _INSTANCE_HEADERS = [
  { name: 'Instances', width: '20%' },
  { name: 'Count', width: '10%' },
  { name: 'Name', width: '40%' },
  { name: 'Total Memory', width: '30%' },
];

// Section heading style — matches CloudAccountSummary's `SectionHeading` helper.
// Rendered inside DSCard's `header` slot; DSCard owns the spacing below the heading
// (paddingBottom + borderBottom + marginBottom on the header wrapper).
const SectionTitle = ({ children }: { children: React.ReactNode }) => (
  <Typography sx={{ fontSize: ds.text.bodyLg, fontWeight: ds.weight.medium, color: ds.gray[700] }}>{children}</Typography>
);

// Multi-cloud label helpers — kept as-is from the legacy file; service name
// from the cloud collector drives which provider's terminology is used.
const CLOUD_LABEL_MAP: Record<string, Record<string, string>> = {
  AmazonEC2: {
    totalInstances: 'Total Instances',
    instanceType: 'Instance Types',
    storageVolume: 'EBS Volumes',
    networkInterface: 'ENIs',
    spotLabel: 'Spot',
    reservedLabel: 'On-Demand',
  },
  'microsoft.compute/virtualmachines': {
    totalInstances: 'Total VMs',
    instanceType: 'VM Types',
    storageVolume: 'Managed Disks',
    networkInterface: 'NICs',
    spotLabel: 'Spot',
    reservedLabel: 'On-Demand',
  },
  'Compute Engine': {
    totalInstances: 'Total Instances',
    instanceType: 'Machine Types',
    storageVolume: 'Persistent Disks',
    networkInterface: 'NICs',
    spotLabel: 'Preemptible',
    reservedLabel: 'On-Demand',
  },
};

const DEFAULT_CLOUD_LABELS: Record<string, string> = {
  totalInstances: 'Total Instances',
  instanceType: 'Instance Types',
  storageVolume: 'Storage Volumes',
  networkInterface: 'Network Interfaces',
  spotLabel: 'Spot',
  reservedLabel: 'On-Demand',
};

const getCloudLabels = (serviceName: string) => {
  const labels = CLOUD_LABEL_MAP[serviceName] || DEFAULT_CLOUD_LABELS;
  return labels;
};

// Instance State legend color, by the titleCased native-state label (shared across every
// provider that renders its own native-state legend, e.g. GCP, Azure), not by position —
// so "Running" is always green and "Terminated" is always red regardless of where each
// falls in a given provider's state list (see NATIVE_STATE_OPTIONS in stateFilter.ts).
const NATIVE_STATE_LABEL_COLOR_TOKENS: Record<string, string> = {
  Running: ds.green[400],
  Provisioning: ds.amber[300],
  Staging: ds.amber[400],
  Starting: ds.amber[400],
  Stopping: ds.amber[600],
  Deallocating: ds.amber[600],
  Suspending: ds.amber[600],
  Stopped: ds.gray[400],
  Deallocated: ds.gray[500],
  Unknown: ds.gray[300],
  Suspended: ds.purple[400],
  Repairing: ds.red[300],
  Terminated: ds.red[500],
};

const StateLabel = ({ color, label, value, onClick }: { color: string; label: string; value: number; onClick?: () => void }) => (
  <Box
    display='flex'
    alignItems='center'
    onClick={onClick}
    role={onClick ? 'button' : undefined}
    tabIndex={onClick ? 0 : undefined}
    onKeyDown={
      onClick
        ? (e) => {
            if (e.key === 'Enter' || e.key === ' ') {
              e.preventDefault();
              onClick();
            }
          }
        : undefined
    }
    sx={onClick ? { cursor: 'pointer', '&:hover .state-value': { color: ds.blue[600] } } : undefined}
  >
    {/* Dot + label cluster on the left. `flex: 1` lets it take the row's
        remaining width so the value pin to the right edge. */}
    <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], flex: 1 }}>
      <Box component='span' sx={{ width: ds.space[2], height: ds.space[2], borderRadius: ds.radius.sm, backgroundColor: color, flexShrink: 0 }} />
      <Typography sx={{ fontSize: ds.text.caption, color: ds.gray[500], lineHeight: 1.3 }}>{label}</Typography>
    </Box>
    {/* Value is right-aligned in a min-24px column. Without `minWidth`, single-
        digit values (0, 1) sit flush against the label text — the visual gap
        the legacy file relied on disappears. `textAlign: 'right'` keeps the
        digit anchored to the right edge of the reserved column. */}
    <Typography
      className='state-value'
      sx={{ fontSize: ds.text.small, fontWeight: ds.weight.medium, color: ds.gray[700], lineHeight: 1.3, textAlign: 'right', minWidth: ds.space[5] }}
    >
      {value}
    </Typography>
  </Box>
);

const getInstanceType = (resource: any) => {
  if (resource.meta?.InstanceType) return resource.meta.InstanceType;
  const gcpMachineType = resource.meta?.machine_type || resource.meta?.machineType;
  if (gcpMachineType) return gcpMachineType.includes('/') ? gcpMachineType.split('/').pop() : gcpMachineType;
  if (resource.machineType || resource.machine_type) {
    const machineType = resource.machineType || resource.machine_type;
    return machineType.includes('/') ? machineType.split('/').pop() : machineType;
  }
  if (resource.meta?.hardwareProfile?.vmSize) return resource.meta.hardwareProfile.vmSize;
  return resource.resourceType || resource.service_name || resource.serviceName || 'N/A';
};

const isSpotInstance = (resource: any) =>
  resource.meta?.InstanceLifecycle === 'spot' || resource.meta?.scheduling?.preemptible === true || resource.meta?.priority === 'Spot';

const getInstanceState = (resource: any) => {
  if (resource.meta?.State?.Name) return resource.meta.State.Name;
  if (resource.meta?.powerState) return resource.meta.powerState;
  const instanceViewStatuses = resource.meta?.properties?.instanceView?.statuses || resource.meta?.instanceView?.statuses;
  if (instanceViewStatuses) {
    const powerState = instanceViewStatuses.find((s: any) => s.code?.startsWith('PowerState/'));
    if (powerState?.displayStatus) return powerState.displayStatus.toLowerCase();
  }
  // GCP's native state; must be checked before the resource.status fallback below,
  // which is the generic Active/Inactive DB column and was masking it.
  if (typeof resource.meta?.status === 'string') return resource.meta.status.toLowerCase();
  if (resource.status) return resource.status.toLowerCase();
  return '';
};

const ClusterSummary = ({ accountId, ec2Summary = {}, serviceName = '' }: any) => {
  const labels = getCloudLabels(serviceName);
  const router = useRouter();

  // DoughnutChart renders to <canvas> and cannot resolve CSS var() at paint time.
  // Resolve at render time (browser context) — not at module load, which would run
  // during SSR before `document` exists and bake in the unresolved `var(--ds-…)` strings.
  const RESERVATION_CHART_COLORS = useMemo(() => resolveColors([ds.blue[400], ds.blue[200]]), []);
  const INSTANCE_STATE_CHART_COLORS = useMemo(
    () => resolveColors([ds.amber[400], ds.green[400], ds.amber[600], ds.red[500], ds.gray[200], ds.blue[500]]),
    []
  );
  const isNativeStateLegend = serviceName === 'Compute Engine' || serviceName === 'microsoft.compute/virtualmachines';
  // GCP and Azure each have native states the AWS 6-bucket scheme above can't represent
  // (GCP: Provisioning/Suspending/Suspended/Repairing; Azure: Starting/Deallocating/
  // Unknown), so both render a legend driven by the same option list Instances.tsx's
  // State filter uses, instead of forcing every provider through AWS's bucket names.
  const nativeStateOptions = useMemo(
    () => (isNativeStateLegend ? getStateDropdownOptions(serviceName).filter((o) => o.value !== 'all') : []),
    [isNativeStateLegend, serviceName]
  );
  const NATIVE_STATE_CHART_COLORS = useMemo(
    () => resolveColors(nativeStateOptions.map((o) => NATIVE_STATE_LABEL_COLOR_TOKENS[o.label] || ds.gray[300])),
    [nativeStateOptions]
  );

  // Single-pass derivation over cloud_resourses: instance types, spot count, and
  // per-state counts. Replaces 8 separate .filter()/.map() full-array scans that
  // each invoked getInstanceState() (O(8n) → O(n) per render).
  const {
    uniqueInstanceTypes,
    spotInstances,
    runningInstanceCount,
    stoppedInstanceCount,
    pendingInstanceCount,
    stoppingInstanceCount,
    shuttingdownInstanceCount,
    terminatedInstanceCount,
  } = useMemo(() => {
    const resources: any[] | undefined = ec2Summary?.cloud_resourses;
    if (!resources || resources.length === 0) {
      return {
        uniqueInstanceTypes: new Set<string>(),
        spotInstances: 0,
        runningInstanceCount: 0,
        stoppedInstanceCount: 0,
        pendingInstanceCount: 0,
        stoppingInstanceCount: 0,
        shuttingdownInstanceCount: 0,
        terminatedInstanceCount: 0,
      };
    }
    const uniqueTypes = new Set<string>();
    let spot = 0,
      running = 0,
      stopped = 0,
      pending = 0,
      stopping = 0,
      shuttingdown = 0,
      terminated = 0;
    for (const resource of resources) {
      const type = getInstanceType(resource);
      if (type !== 'N/A' && type !== 'Unknown' && type !== 'Compute Engine') uniqueTypes.add(type);
      if (isSpotInstance(resource)) spot++;
      const state = getInstanceState(resource);
      if (state === 'running' || state === 'active') running++;
      else if (state === 'stopped' || state === 'deallocated' || state === 'inactive') stopped++;
      else if (state === 'pending' || state === 'provisioning' || state === 'staging') pending++;
      else if (state === 'stopping' || state === 'suspending') stopping++;
      else if (state === 'shutting-down' || state === 'deleting') shuttingdown++;
      else if (state === 'terminated' || state === 'deleted') terminated++;
    }
    return {
      uniqueInstanceTypes: uniqueTypes,
      spotInstances: spot,
      runningInstanceCount: running,
      stoppedInstanceCount: stopped,
      pendingInstanceCount: pending,
      stoppingInstanceCount: stopping,
      shuttingdownInstanceCount: shuttingdown,
      terminatedInstanceCount: terminated,
    };
  }, [ec2Summary?.cloud_resourses]);
  // Tallies raw native state values (GCP `meta.status`, Azure `meta.powerState`) directly
  // against `nativeStateOptions`, rather than forcing them through the AWS 6-bucket
  // classifier above (which only recognizes AWS/Azure's own running/stopped/etc. spellings
  // and silently drops anything else — the bug this whole native-legend path exists for).
  const nativeStateCounts = useMemo(() => {
    if (!isNativeStateLegend) return {};
    const counts: Record<string, number> = {};
    for (const resource of (ec2Summary?.cloud_resourses as any[]) || []) {
      const raw = getNativeInstanceState(serviceName, resource.meta);
      if (!raw) continue;
      const state = serviceName === 'Compute Engine' ? raw.toUpperCase() : raw.toLowerCase();
      counts[state] = (counts[state] || 0) + 1;
    }
    return counts;
  }, [ec2Summary?.cloud_resourses, isNativeStateLegend, serviceName]);
  const stateLabels = isNativeStateLegend
    ? nativeStateOptions.map((o) => o.label)
    : ['Pending', 'Running', 'Stopping', 'Stopped', 'Shutting Down', 'Terminated'];
  const stateValues = isNativeStateLegend
    ? nativeStateOptions.map((o) => nativeStateCounts[o.value] || 0)
    : [pendingInstanceCount, runningInstanceCount, stoppingInstanceCount, stoppedInstanceCount, shuttingdownInstanceCount, terminatedInstanceCount];
  const stateColors = isNativeStateLegend ? NATIVE_STATE_CHART_COLORS : INSTANCE_STATE_CHART_COLORS;
  const ebsVolumeCount = ec2Summary?.ebs_count?.aggregate?.count || 0;
  const nicsCount = ec2Summary?.nics_count?.aggregate?.count || ec2Summary?.cluster_data?.daemonSet || 0;
  const instancesCount = ec2Summary?.cloud_resourses_count || ec2Summary?.cloud_resourses?.length || 0;
  const [loading, _setLoading] = useState(false);
  const [instanceData, setInstanceData] = useState([]);
  const [showAllInstanceTypes, setShowAllInstanceTypes] = useState(false);
  const onDemandInstances = instancesCount - spotInstances;

  // "View all instances" deeplink — `#…/instances` hash convention shared
  // across cloud-account Summary tabs. Populated post-mount via useEffect to
  // avoid an SSR hydration mismatch: a render-time `window` access would emit
  // `''` on the server but a real URL on the client, breaking React hydration.
  // Click handlers route through it; CustomTable's `linkToShowAll` consumes it
  // via `window.open(linkToShowAll, '_blank')` (not an <a href>).
  const [instancesUrl, setInstancesUrl] = useState('');

  useEffect(() => {
    const url = new URL(window.location.href);
    const currentHash = url.hash.split('/')[0] || '';
    url.hash = currentHash.replace('#', '') + '/instances';
    setInstancesUrl(url.toString());
  }, []);

  const handleNavigateToInstances = (category?: string) => {
    if (!instancesUrl) return;
    const nativeState = category ? getNativeStateForCategory(serviceName, category) : undefined;
    if (!nativeState) {
      router.push(instancesUrl);
      return;
    }
    const url = new URL(instancesUrl);
    url.searchParams.set('state', nativeState);
    router.push(url.toString());
  };

  useEffect(() => {
    if (!accountId) return;
    const instanceGroupedData =
      ec2Summary?.cloud_resourses?.reduce((acc: any, current: any) => {
        const instanceType = getInstanceType(current);
        if (!acc[instanceType]) acc[instanceType] = [];
        acc[instanceType].push(current);
        return acc;
      }, {}) || {};

    const ec2ResourceData = Object.entries(instanceGroupedData)?.map((item: any) => {
      const data: ICustomTableRow[] = [];
      const instanceTypeName = item[0];
      const instancesInGroup = item[1];

      // For GCP/Azure where meta is empty and all instances are grouped under service name,
      // use the aggregate count instead of the limited array length.
      const isServiceNameFallback =
        instanceTypeName === 'Compute Engine' || instanceTypeName === 'microsoft.compute/virtualmachines' || instanceTypeName === 'N/A';
      const groupCount =
        isServiceNameFallback && Object.keys(instanceGroupedData).length === 1
          ? ec2Summary?.cloud_resourses_count || instancesInGroup.length
          : instancesInGroup.length;

      data.push({ component: <Text value={instanceTypeName} showAutoEllipsis /> });
      data.push({ component: <CustomText text1={groupCount} /> });
      const namesList = item[1].map((g: any) => g.name).join(', ');
      data.push({ component: <Text value={namesList} showAutoEllipsis lineClamp={1} /> });
      data.push({
        component: (
          <CustomText
            text1={formatMemory(
              item[1].reduce(
                (acc: any, item: any) =>
                  acc + (item?.meta?.InstanceTypeDetails?.MemoryInfo?.SizeInMiB || item?.meta?.machineTypeDetails?.memoryMb || 0),
                0
              ),
              'mb'
            )}
          />
        ),
      });
      return data;
    });
    setInstanceData(ec2ResourceData as any);
  }, [accountId, ec2Summary]);

  return (
    <Stack direction='column' gap={ds.space[2]}>
      {/* Card 1 — counts + instance type chips */}
      <DSCard size='md' elevation='flat' header={<SectionTitle>Summary</SectionTitle>}>
        <Box sx={{ display: 'flex', alignItems: 'flex-start', gap: ds.space[6], flexWrap: 'wrap' }}>
          <Stat
            id='ec2-summary-total-instances'
            size='md'
            label={labels.totalInstances}
            value={
              <Box component='span' className='stat-value-affordance' sx={{ transition: `color ${ds.motion.micro} ${ds.motion.ease}` }}>
                {formatNumber(instancesCount)}
              </Box>
            }
            onClick={handleNavigateToInstances}
            sx={{
              '&:hover': {
                backgroundColor: 'transparent',
                '& .stat-value-affordance': { color: ds.blue[600] },
              },
            }}
          />
          {/* Pre-stringified: Stat's number path renders a numeric 0 as '-' (formatNumber),
              and the ticket's standard for empty counts is 0. */}
          <Stat size='md' label={labels.storageVolume} value={String(ebsVolumeCount)} />
          <Stat size='md' label={labels.networkInterface} value={String(nicsCount)} />
        </Box>
        {uniqueInstanceTypes?.size > 0 && (
          <>
            <Box sx={{ borderTop: `1px dashed ${ds.gray[200]}`, my: ds.space[3] }} />
            <Box>
              <Typography sx={{ fontSize: ds.text.caption, color: ds.gray[500], mb: ds.space[2] }}>
                {uniqueInstanceTypes.size} {uniqueInstanceTypes.size === 1 ? 'Instance Type' : labels.instanceType}
              </Typography>
              <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: ds.space[1] }}>
                {(Array.from(uniqueInstanceTypes) as string[])
                  .slice(0, showAllInstanceTypes || uniqueInstanceTypes.size <= _INSTANCE_TYPE_CHIP_LIMIT + 1 ? undefined : _INSTANCE_TYPE_CHIP_LIMIT)
                  .map((type) => (
                    <Chip key={type} variant='tag' tone='neutral' size='sm'>
                      {type}
                    </Chip>
                  ))}
                {uniqueInstanceTypes.size > _INSTANCE_TYPE_CHIP_LIMIT + 1 && (
                  <Chip
                    variant='action'
                    tone='info'
                    size='sm'
                    onClick={() => setShowAllInstanceTypes((prev) => !prev)}
                    data-testid='ec2-summary-instance-types-toggle'
                  >
                    {showAllInstanceTypes ? 'Show less' : `+${uniqueInstanceTypes.size - _INSTANCE_TYPE_CHIP_LIMIT} more`}
                  </Chip>
                )}
              </Box>
            </Box>
          </>
        )}
      </DSCard>

      {/* Card 2 — Reserved/Spot doughnut + Instance State doughnut */}
      <DSCard size='md' elevation='flat'>
        <Box display='flex' alignItems='center' gap={ds.space[3]} flexWrap='wrap'>
          <Chart.Doughnut
            borderWidth={0}
            borderRadius={0}
            values={[onDemandInstances, spotInstances]}
            labels={[labels.reservedLabel, labels.spotLabel]}
            displayValue={instancesCount}
            valueUnit=''
            colors={RESERVATION_CHART_COLORS}
            enableTooltip
            displayOnlyValueOnTooltip
            onItemClick={undefined}
          />
          <Box
            sx={{
              display: 'flex',
              flexDirection: 'column',
              gap: ds.space[1],
              marginBottom: ds.space[2],
              paddingRight: ds.space[2],
              borderRight: `1px solid ${ds.gray[200]}`,
            }}
          >
            <StateLabel
              color={RESERVATION_CHART_COLORS[0]}
              label={labels.reservedLabel}
              value={onDemandInstances}
              onClick={handleNavigateToInstances}
            />
            <StateLabel color={RESERVATION_CHART_COLORS[1]} label={labels.spotLabel} value={spotInstances} onClick={handleNavigateToInstances} />
          </Box>
          <Chart.Doughnut
            borderWidth={0}
            borderRadius={0}
            values={stateValues}
            labels={stateLabels}
            displayValue={instancesCount}
            valueUnit=''
            colors={stateColors}
            enableTooltip
            displayOnlyValueOnTooltip
            onItemClick={undefined}
          />
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1], marginBottom: ds.space[2] }}>
            {stateLabels.map((label, i) => (
              <StateLabel key={label} color={stateColors[i]} label={label} value={stateValues[i]} onClick={() => handleNavigateToInstances(label)} />
            ))}
          </Box>
        </Box>
      </DSCard>

      {/* Card 3 — instance type detail table. Mirrors Recent Events: shows first
          3 grouped rows; "View all" appears only when there's more to show.
          Card is hidden entirely when there are no instances at all. */}
      {instanceData.length > 0 && (
        <DSCard size='md' elevation='flat' sx={{ py: 0, px: ds.space[3], overflow: 'hidden' }}>
          <CustomTable
            tableHeadingCenter={['Priority']}
            id={_INSTANCE_TABLE_ID}
            headers={_INSTANCE_HEADERS}
            tableData={instanceData.slice(0, 3)}
            rowsPerPage={3}
            onPageChange={undefined}
            loading={loading}
            totalRows={instanceData.length}
            showAllLink={instanceData.length > 3}
            linkToShowAll={instancesUrl}
          />
        </DSCard>
      )}
    </Stack>
  );
};

const eventUrl = (accountId: string, serviceName: string) => {
  if (!accountId) return '';
  if (serviceName === 'Compute Engine') return `/cloud-account/details/${accountId}#compute-engine/events`;
  if (serviceName === 'AmazonEC2') return `/cloud-account/details/${accountId}#ec2/events`;
  if (serviceName === 'microsoft.compute/virtualmachines') return `/cloud-account/details/${accountId}#vm/events`;
  return '';
};

const EC2UtilizationAndHealth = ({ accountId, clusterSummary = {}, serviceName }: any) => {
  const router = useRouter();
  const redirectUrl = eventUrl(accountId, serviceName);

  const handleOptimizeClick = () => {
    const url = new URL(window.location.href);
    const currentHash = url.hash.split('/')[0] || '';
    url.hash = currentHash.replace('#', '') + '/optimize';
    router.push(url.toString());
  };

  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3], width: '100%', minWidth: 0, overflow: 'hidden' }}>
      <Box sx={{ display: 'grid', gridTemplateColumns: '1fr 1fr', columnGap: ds.space[4], rowGap: ds.space[5], mb: ds.space[3] }}>
        <DSCard size='md' elevation='flat' header={<SectionTitle>Errors</SectionTitle>}>
          <Stat
            id='ec2-summary-fired-alarm-count'
            size='md'
            label='Fired Alarm Count'
            value={
              <Box sx={{ display: 'inline-flex', alignItems: 'baseline', gap: ds.space[2] }}>
                <Box component='span'>{clusterSummary?.events_aggregate?.aggregate?.count ?? 0}</Box>
                <Typography component='span' sx={{ fontSize: ds.text.caption, color: ds.gray[400], whiteSpace: 'nowrap' }}>
                  last 7 days
                </Typography>
              </Box>
            }
          />
        </DSCard>
        <DSCard size='md' elevation='flat' header={<SectionTitle>Optimizations</SectionTitle>}>
          <Stat
            id='ec2-summary-optimize-count'
            size='md'
            label='Optimize Count'
            value={
              <Box component='span' className='stat-value-affordance' sx={{ transition: `color ${ds.motion.micro} ${ds.motion.ease}` }}>
                {clusterSummary?.recommendation_aggregate?.aggregate?.count ?? 0}
              </Box>
            }
            onClick={handleOptimizeClick}
            sx={{
              '&:hover': {
                backgroundColor: 'transparent',
                '& .stat-value-affordance': { color: ds.blue[600] },
              },
            }}
          />
        </DSCard>
      </Box>
      <CloudRecentEvents accountId={accountId} serviceName={serviceName} redirectUrl={redirectUrl} />
    </Box>
  );
};

export const OptimizeSummary = ({
  accountId = '',
  serviceName = '',
  resourceId = '',
  region = '',
  resourceType = '',
  resourceName = '',
  showSummary = false,
}) => {
  const [loadingSummary, setLoadingSummary] = useState(false);
  const [summary, setSummary] = useState<any>({});
  const currencySymbol = useCurrencySymbol(accountId);
  const [selectedDateRange, setSelectedDateRange] = useState({
    startDate: getLast7Days().getTime(),
    endDate: new Date().getTime(),
  });

  // Both the drilldown (single resource) and the account summary (all Active
  // resources of the service) read metrics live from the provider — fresh for the
  // exact selected range, so no collector lag / stale window.
  const { resources: summaryResources, loading: resourcesLoading } = useServiceResources(accountId, resourceId ? '' : serviceName);
  const resources = resourceId ? [{ resourse_id: resourceId, region, type: resourceType, name: resourceName }] : summaryResources;
  const { dataByMetric: liveMetrics, loading: liveLoading } = useLiveResourceMetrics({
    accountId,
    serviceName,
    resources,
    startDate: selectedDateRange.startDate,
    endDate: selectedDateRange.endDate,
  });

  useEffect(() => {
    if (!accountId || !showSummary) return; // summary cards only render in showSummary mode
    let cancelled = false;
    setLoadingSummary(true);
    apiCloudAccount
      .cloudAccountEC2Summary(accountId, { serviceName })
      .then((res) => {
        if (cancelled) return;
        setSummary(res);
        setLoadingSummary(false);
      })
      .catch((error) => {
        console.error(error);
        if (!cancelled) setLoadingSummary(false);
      });
    return () => {
      cancelled = true;
    };
  }, [accountId, serviceName, showSummary]);

  const handleDateRangeChange = (passedSelectedDateTime: any) => {
    setSelectedDateRange({
      startDate: passedSelectedDateTime.startTime,
      endDate: passedSelectedDateTime.endTime,
    });
  };

  const renderMetricsSummary = () => <LiveMetricCharts dataByMetric={liveMetrics} loading={liveLoading || resourcesLoading} />;

  return (
    <>
      {showSummary && (loadingSummary || currencySymbol === undefined) && <SummarySkeletonLoader />}
      {showSummary && !(loadingSummary || currencySymbol === undefined) && summary && Object.keys(summary).length > 0 && (
        <Box
          sx={{
            display: 'grid',
            gridTemplateColumns: '1.5fr 2fr 0.7fr',
            alignItems: 'start',
            columnGap: ds.space[3],
            rowGap: ds.space[4],
            mb: ds.space[5],
          }}
        >
          <ClusterSummary accountId={accountId} ec2Summary={summary} serviceName={serviceName} />
          <EC2UtilizationAndHealth accountId={accountId} clusterSummary={summary} serviceName={serviceName} />
          <CloudCostSummary clusterSummary={summary} currencySymbol={currencySymbol} />
        </Box>
      )}

      <TotalCostChart accountId={accountId} resourceServiceName={serviceName} resourceId={resourceId} />

      <ListingLayout id='ec2-metrics'>
        <ListingLayout.Toolbar
          title='Metrics'
          actions={
            <CustomDateTimeRangePicker
              passedSelectedDateTime={{
                startTime: selectedDateRange.startDate,
                endTime: selectedDateRange.endDate,
                shortcutClickTime: 0,
              }}
              onChange={(result: any) => {
                const val = result?.selection ?? result;
                if (val) handleDateRangeChange(val);
              }}
            />
          }
        />
        <ListingLayout.Body padding={`${ds.space[4]} ${ds.space[5]}`}>{renderMetricsSummary()}</ListingLayout.Body>
      </ListingLayout>
    </>
  );
};

export default OptimizeSummary;
