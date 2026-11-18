import { useState, useEffect, useRef, useMemo } from 'react';
import { useRouter } from 'next/router';
import dynamic from 'next/dynamic';
import AnchorComponent from '@components/common/navigation/AnchorComponent';
import PermissionDeniedContent from '@components/common/navigation/PermissionDeniedContent';
import ErrorBoundary from '@shared/ErrorBoundary';
import k8sApi from '@api1/kubernetes';
import { useData } from '@context/DataContext';
import {
  hasReadAccess,
  isGrantsOnlyUser,
  hasPermission,
  hasGrantOnAccount,
  missingPermissionMessage,
  fetchFeatureFlagsForTenant,
  hasFeatureAccessCached,
} from '@lib/auth';
import LogsIcon from '@assets/kubernetes/logs-icon.svg';
import { Box, Typography } from '@mui/material';
import { ToggleGroup } from '@ui/ToggleGroup';
import { ds } from '@utils/colors';
import Loader from '@shared/Loader';
import { ListingLayout } from '@ui/ListingLayout';
import FeatureDisabledEmptyState from '@shared/FeatureDisabledEmptyState';
import { toast as snackbar } from '@ui/Toast';

// Only one tab is visible at a time; lazy-load the rest to cut initial JS by ~70%.
const KubernetesRightSizing = dynamic(() => import('@components/recommendations/KubernetesRightSizing'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesUnusedVolumes = dynamic(() => import('@components/recommendations/KubernetesUnusedVolumes'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesBestPractices = dynamic(() => import('@components/recommendations/KubernetesBestPractices'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesWorkloadsTable = dynamic(() => import('@components/k8s/details/KubernetesWorkloads'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesNodesTable = dynamic(() => import('@components/k8s/details/KubernetesNodes'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesPodsTable = dynamic(() => import('@components/k8s/details/KubernetesPods'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesNamespaceTable = dynamic(() => import('@components/k8s/details/KubernetesNamespace'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesAbandonedWorkloads = dynamic(() => import('@components/recommendations/KubernetesAbandonedWorkloads'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesPVCRightSizing = dynamic(() => import('@components/recommendations/KubernetesPVCRightSizing'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesReplicaRightSizing = dynamic(() => import('@components/recommendations/KubernetesReplicaRightSizing'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesSpotRecommendation = dynamic(() => import('@components/recommendations/KubernetesSpotRecommendation'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesSecurity = dynamic(() => import('@components/recommendations/KubernetesSecurity'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesLogsPattern = dynamic(() => import('@components/k8s/details/KubernetesLogsPattern'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesEventsTable = dynamic(() => import('@components/events/KubernetesEvents'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesApplicationApiFailure = dynamic(() => import('@components/events/KubernetesApplicationApiFailure'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesApplicationLogFailure = dynamic(() => import('@components/events/KubernetesApplicationLogFailure'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesGroupedEvents = dynamic(() => import('@components/events/KubernetesGroupedEvents'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
import {
  BetaIcon,
  FullScreenIcon,
  AutoScalerIcon,
  OptimizeSummaryIcon,
  RightSizingIcon,
  UnusedVolumeIcon,
  BestPracticesIcon,
  AbandonedAppsIcon,
  PvcSightSizing,
  ReplicaRightSizingIcon,
  SpotRecommendationIcon,
  RecommendationResolutionIcon,
  EventSummaryIcon,
  GroupedEventsIcon,
  PodErrorsIcon,
  NodeErrorsIcon,
  ApplicationErrorsIcon,
  AllEventsIcon,
  AppNodesPodsIcon,
  ApplicationsIconblue,
  NamespaceIcon,
  NodesIcon,
  ServicesIcon,
  PVCIcon,
  PVIcon,
  LogGroupsIcon,
  QueryLogIcon,
  ServiceMapIcon,
  TracesGroupIcon,
  CrossZoneCommunicationIcon,
  LogsTracesIcon,
  MarticsPromQLIcon,
  AlertManagerIcon,
  ClusterUpgradeIcon,
  CertificateIssuesIcon,
  HelmUpgradeIcon,
  SensitiveLogIcon,
  CISScanIcon,
  ImageScanIcon,
  ScalerNodePoolIcon,
  ScalerNodeClassIcon,
  EventIcon,
  OptimizeIconBlue,
  SummaryIconBlue,
  TroubleshootIconBlue,
  AppsInfraBlue,
  MonitoringIconBlue,
  SecuritytoolsBlue,
  DataBaseBlueIcon,
  QueueBlueIcon,
  AnomalyIcon,
  SLOInspectionIcon,
  GrafanaIconBlue,
} from '@assets';
import PropTypes from 'prop-types';
import apiKubernetes1 from '@api1/kubernetes1';
import { Chip } from '@ui/Chip';
import apiRecommendations from '@api1/recommendation';
import { EmptyState } from '@ui/EmptyState';
import SafeIcon from '@shared/icons/SafeIcon';
import { isCloudProvider, isSelfHostedProvider } from '@components/overview/providers';
import { setTenantSwitchRedirectTarget } from '@lib/tenantSwitch';
import { withAccountGuard } from '@shared/AccountGuard';

const KubernetesLogs = dynamic(() => import('@components/k8s/details/KubernetesLogs'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesSSLCertificateRecommendation = dynamic(() => import('@components/recommendations/KubernetesSSLCertificateRecommendation'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesCisSecurityV2 = dynamic(() => import('@components/recommendations/KubernetesCisSecurityV2'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesHelmUpgradeRecommendation = dynamic(() => import('@components/recommendations/KubernetesHelmUpgradeRecommendation'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesPVCTable = dynamic(() => import('@components/k8s/details/KubernetesPVC'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesCRDs = dynamic(() => import('@components/k8s/details/KubernetesCRDs'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesPVTable = dynamic(() => import('@components/k8s/details/KubernetesPV'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesServices = dynamic(() => import('@components/k8s/details/KubernetesServices'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesOptimizeSummary = dynamic(() => import('@components/recommendations/KubernetesOptimizeSummary'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesEventsSummary = dynamic(() => import('@components/events/KubernetesEventsSummary'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesNodesTrends = dynamic(() => import('@components/k8s/details/KubernetesNodesTrends').then((mod) => mod.KubernetesNodesTrends), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesNodeClass = dynamic(() => import('@components/k8s/details/KubernetesNodeClass'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesAutoScalerLogs = dynamic(() => import('@components/k8s/details/KubernetesAutoScalerLogs'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const ClusterUpgradeFeature = dynamic(() => import('@components/k8s/ClusterUpgradeFeature'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesLogSensitiveInfo = dynamic(() => import('@components/k8s/details/KubernetesLogSensitiveInfo'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const ListingRecommendationResolution = dynamic(() => import('@components/recommendations/ListingRecommendationResolution'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesAnomaly = dynamic(() => import('@components/k8s/details/KubernetesAnomaly'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const DefaultAutoScaler = dynamic(() => import('@components/k8s/details/DefaultAutoScaler'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesAutoScalerNodePool = dynamic(() => import('@components/k8s/details/KubernetesAutoScalerNodePool'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesDbmsTable = dynamic(() => import('@components/k8s/details/KubernetesDbms'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesQueueTable = dynamic(() => import('@components/k8s/details/KubernetesQueue'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesAlertManager = dynamic(() => import('@components/k8s/details/KubernetesAlertManager'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const TriageRulesManager = dynamic(() => import('@components/triage/TriageRulesManager'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const WorkloadCriticalityManager = dynamic(() => import('@components/criticality/WorkloadCriticalityManager'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesTracesListing = dynamic(() => import('@components/k8s/details/KubernetesTracesListing'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesServiceMapWrapper = dynamic(() => import('@components/k8s/details/KubernetesServiceMap'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesTracesGroupListing = dynamic(() => import('@components/k8s/details/KubernetesTracesGroupListing'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesTracesCrossZoneListing = dynamic(() => import('@components/k8s/details/KubernetesTracesCrossZone'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesSLOConfigs = dynamic(() => import('@components/k8s/KubernetesSLOConfigs'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesClusterUpgradePlanner = dynamic(() => import('@components/k8s/clusterUpgradePlanner/KubernetesClusterUpgradePlanner'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const QueryMetrics = dynamic(() => import('@components/k8s/details/QueryMetrics'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesGroupedEventsTable = dynamic(() => import('@components/k8s/details/groupedevents/KubernetesGroupedEventsTable'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});

// Summary-tab widgets: only rendered on the default tab, behind the `clusterSummary` loader
// gate (see render). 3 of the 4 pull chart.js — lazy-load them so chart.js is not in the
// route's entry chunk.
const KubernetesClusterSummary = dynamic(() => import('@components/k8s/KubernetesClusterSummary'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KubernetesClusterSummaryUtilization = dynamic(() => import('@components/k8s/KubernetesClusterSummaryUtilization'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KuberneteComputeSummary = dynamic(() => import('@components/k8s/KubernetesComputeSummary'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});
const KuberneteUtilizationSummary = dynamic(() => import('@components/k8s/KuberneteUtilizationSummary'), {
  ssr: false,
  loading: () => <Loader style={{ position: 'static', height: '60vh', width: '100%' }} />,
});

const GrafanaIframe = ({ accountId }) => {
  const iframeRef = useRef(null);

  const toggleFullscreen = () => {
    if (!document.fullscreenElement) {
      if (iframeRef.current.requestFullscreen) {
        iframeRef.current.requestFullscreen();
      } else if (iframeRef.current.mozRequestFullScreen) {
        iframeRef.current.mozRequestFullScreen();
      } else if (iframeRef.current.webkitRequestFullscreen) {
        iframeRef.current.webkitRequestFullscreen();
      } else if (iframeRef.current.msRequestFullscreen) {
        iframeRef.current.msRequestFullscreen();
      }
    } else {
      if (document.exitFullscreen) {
        document.exitFullscreen();
      } else if (document.mozCancelFullScreen) {
        document.mozCancelFullScreen();
      } else if (document.webkitExitFullscreen) {
        document.webkitExitFullscreen();
      } else if (document.msExitFullscreen) {
        document.msExitFullscreen();
      }
    }
  };

  return (
    <>
      <Box display='flex' justifyContent='space-between' alignItems='center' marginBottom={ds.space[1]}>
        <Typography style={{ margin: 'auto', fontWeight: 'var(--ds-font-weight-semibold)' }}>Grafana Dashboard</Typography>
        <SafeIcon alt='full screen' src={FullScreenIcon} onClick={toggleFullscreen} style={{ cursor: 'pointer' }} width={20} height={20} />
      </Box>
      <iframe
        id='grafanaIframe'
        ref={iframeRef}
        title='Grafana Dashboard'
        referrerPolicy='unsafe-url'
        src={`${window.location.origin}/api/proxy/grafana/gr-${accountId}?orgId=1`}
        width={(window?.innerWidth * 0.85).toFixed() + 'px'}
        height={(window?.innerHeight * 0.8).toFixed() + 'px'}
      />
    </>
  );
};
GrafanaIframe.propTypes = {
  accountId: PropTypes.any,
};

// Dynamic-RBAC: the default module whose `Read` grant backs each top-level tab,
// keyed by the tab's `value`. Every sub-tab inherits its parent's module unless
// SUBTAB_MODULE_OVERRIDES re-homes it. Grounded in each surface's primary api1
// action (the "gate a tab on its primary action" method): Summary/Apps & Infra
// read the k8s_* tables (k8s), Optimize reads recommendations, Troubleshoot
// reads events, Monitoring's log surfaces read logs. `security` below only
// gates the scan trigger actions, not any sub-tab's read — see the overrides.
const TAB_REQUIRED_MODULE = {
  0: 'k8s',
  1: 'recommendations',
  2: 'events',
  3: 'k8s',
  4: 'logs',
  5: 'security',
};

// Sub-tabs whose primary api1 action classifies to a different module than their
// parent tab's default, keyed by `${tabValue}:${subTabId}`. This is what lets a
// user with e.g. only `traces:Read` open Monitoring (its Traces sub-tabs stay
// enabled) while the log/metric/SLO sub-tabs they can't reach show disabled —
// and, on Troubleshoot, disables just the Anomaly / Service Criticality sub-tabs
// for users without those grants. Modules come from classifyAction on each
// action: anomalies_list_v2→anomalies, workload_list_criticality→workload,
// metrics_list→metrics, alertmanager_list_actions→alertmanager,
// traces_*→traces, slo_report_observation_v2→slo. (Grafana is gated separately
// on write access in the init effect below.)
//
// value 5 (Security & Tools): none of its sub-tabs read `security` — scan/cert
// views read recommendation_* (recommendations), Sensitive Logs reads metrics,
// Cluster Upgrade reads k8s, Upgrade Planner reads upgrade.
const SUBTAB_MODULE_OVERRIDES = {
  '2:anomaly': 'anomalies',
  '2:service-criticality': 'workload',
  '4:prom-query': 'metrics',
  '4:alert-manager': 'alertmanager',
  '4:service-map': 'traces',
  '4:Traces': 'traces',
  '4:trace-grouping': 'traces',
  '4:trace-cross-zon': 'traces',
  '4:slo': 'slo',
  '5:image-scan': 'recommendations',
  '5:cis-scan': 'recommendations',
  '5:sensitive-log': 'metrics',
  '5:cluster-upgrade': 'k8s',
  '5:Upgrade Planner': 'upgrade',
  '5:ssl-certificate-issues': 'recommendations',
  '5:helm-upgrade': 'recommendations',
};

const ANOMALY_FLAG_DISABLED_MESSAGE = 'The ANOMALY_DETECTION feature flag is not enabled for this tenant';

const KubernetesDetails = () => {
  const router = useRouter();
  const { selectedCluster } = useData();
  const { podTab } = router.query;

  useEffect(() => {
    if (podTab) {
      setPodRadioTabValue(podTab);
    }
  }, [podTab]);

  const kubeId = router.query.KubernetesDetails;

  // This route renders K8s accounts only -- redirect a VM/cloud account to its
  // own page instead. Gated on selectedCluster matching kubeId so we
  // don't redirect on the previous account's provider mid-resolve.
  useEffect(() => {
    if (!kubeId || selectedCluster?.value !== kubeId) return;
    if (isSelfHostedProvider(selectedCluster?.cloud_provider)) {
      router.replace(`/vm?accountId=${kubeId}#summary`);
    } else if (isCloudProvider(selectedCluster?.cloud_provider)) {
      router.replace(`/cloud-account/details/${kubeId}#summary`);
    }
  }, [kubeId, selectedCluster, router]);

  // This page's own canonical URL — set explicitly from the known path
  // segment rather than left to be read from window.location at
  // tenant-switch time. See @lib/tenantSwitch.
  useEffect(() => {
    if (!kubeId) return undefined;
    const hash = window.location.hash;
    setTenantSwitchRedirectTarget(`/kubernetes/details/${kubeId}${hash}`);
    return () => setTenantSwitchRedirectTarget(null);
  }, [kubeId]);

  const [clusterSummary, setClusterSummary] = useState({});
  const [selectedTab, setSelectedTab] = useState(null);
  const [selectedSubTab, setSelectedSubTab] = useState(0);
  const [podRadioTabValue, setPodRadioTabValue] = useState('__all__');
  const [scalerRadioTabValue, setScalerRadioTabValue] = useState(0);
  const [applicationRadioTabValue, setApplicationRadioTabValue] = useState('__all__');
  const [tabOptions, setTabOptions] = useState([
    {
      name: 'Summary',
      value: 0,
      icon: SummaryIconBlue,
      options: [
        { id: 'cluster-summary', name: 'Cluster Summary' },
        { id: 'cost-summary', name: 'Cost Summary' },
        { id: 'utilization', name: 'Utilization' },
      ],
      fragment: 'summary',
    },
    {
      name: 'Optimize',
      fragment: 'optimize',
      value: 1,
      icon: OptimizeIconBlue,
      tabOptions: [
        { id: 'summary', text: 'Summary', value: 0, fragment: 'summary', icon: OptimizeSummaryIcon },
        { id: 'right-sizing', text: 'Right Sizing', value: 7, fragment: 'right-sizing', icon: RightSizingIcon },
        { id: 'auto-scaler', text: 'Auto Scaler', value: 8, fragment: 'auto-scaler', icon: AutoScalerIcon },
        { id: 'unused-volume', text: 'Unused Volumes', value: 1, fragment: 'unused-volume', icon: UnusedVolumeIcon },
        { id: 'best-practices', text: 'Best Practices', value: 2, fragment: 'best-practices', icon: BestPracticesIcon },
        { id: 'abandoned-resources', text: 'Abandoned Apps', value: 3, fragment: 'abandoned-resources', icon: AbandonedAppsIcon },
        { id: 'pv-rightsizing', text: 'PVC Rightsizing', value: 4, fragment: 'pv-rightsizing', icon: PvcSightSizing },
        { id: 'replica-rightsizing', text: 'Replica Rightsizing', value: 5, fragment: 'replica-rightsizing', icon: ReplicaRightSizingIcon },
        { id: 'spot-recommendation', text: 'Spot Recommendations', value: 6, fragment: 'spot-recommendation', icon: SpotRecommendationIcon },
        {
          id: 'recommendation-resolution-status',
          text: 'Recommendation Resolution',
          value: 9,
          fragment: 'recommendation-resolution',
          icon: RecommendationResolutionIcon,
        },
      ],
    },
    {
      name: 'Troubleshoot',
      fragment: 'events',
      value: 2,
      icon: TroubleshootIconBlue,
      tabOptions: [
        { id: 'summary', text: 'Summary', value: 0, fragment: 'summary', icon: EventSummaryIcon },
        { id: 'fingerprint', text: 'Triage Inbox', value: 7, fragment: 'inbox', icon: AllEventsIcon },
        { id: 'grouped_events', text: 'Events - By Type', value: 1, fragment: 'grouped-events', icon: GroupedEventsIcon },
        { id: 'pod_error', text: 'Pod Errors', value: 2, fragment: 'pod-errors', icon: PodErrorsIcon },
        { id: 'node_errors', text: 'Node Errors', value: 3, fragment: 'node-errors', icon: NodeErrorsIcon },
        { id: 'app_errors', text: 'Application Errors', value: 4, fragment: 'app-errors', icon: ApplicationErrorsIcon },
        { id: 'all_events', text: 'All Events', value: 5, fragment: 'all-events', icon: AllEventsIcon },
        { id: 'anomaly', text: 'Anomaly', value: 6, fragment: 'anomaly', icon: AnomalyIcon, betaIcon: true },
        { id: 'triage-rules', text: 'Triage Rules', value: 8, fragment: 'triage-rules', icon: AlertManagerIcon },
        { id: 'service-criticality', text: 'Service Criticality', value: 10, fragment: 'service-criticality', icon: AlertManagerIcon },
      ],
    },
    {
      name: 'Apps & Infra',
      fragment: 'kubernetes',
      value: 3,
      icon: AppsInfraBlue,
      tabOptions: [
        { id: 'nodes', text: 'Nodes', value: 0, fragment: 'nodes', icon: NodesIcon },
        { id: 'applications', text: 'Applications', value: 1, fragment: 'applications', icon: ApplicationsIconblue },
        { id: 'pods', text: 'Pods', value: 3, fragment: 'pods', icon: AppNodesPodsIcon },
        { id: 'namespaces', text: 'Namespace', value: 2, fragment: 'namespaces', icon: NamespaceIcon },
        { id: 'services', text: 'Services', value: 4, fragment: 'services', icon: ServicesIcon },
        { id: 'pvc', text: 'PVC', value: 5, fragment: 'pvc', icon: PVCIcon },
        { id: 'pv', text: 'PV', value: 6, fragment: 'pv', icon: PVIcon },
        { id: 'dbms', text: 'Databases', value: 7, fragment: 'dbms', icon: DataBaseBlueIcon, betaIcon: true },
        { id: 'queue', text: 'Queues', value: 8, fragment: 'queue', icon: QueueBlueIcon, betaIcon: true },
        { id: 'crds', text: 'CRDs', value: 9, fragment: 'crds', icon: AppNodesPodsIcon },
      ],
    },
    {
      name: 'Monitoring',
      fragment: 'monitoring',
      value: 4,
      icon: MonitoringIconBlue,
      groupedTab: true,
      tabOptions: [
        { id: 'query-log', text: 'Query Log', value: 0, fragment: 'logs', icon: QueryLogIcon, tabName: 'logs' },
        { id: 'log-groups', text: 'Log Groups', value: 1, fragment: 'groups', icon: LogGroupsIcon, tabName: 'logs' },
        { id: 'prom-query', text: 'Query Metrics', value: 2, fragment: 'query', icon: MarticsPromQLIcon, tabName: 'Metrics' },
        { id: 'alert-manager', text: 'Alert Manager', value: 3, fragment: 'alert-manager', icon: AlertManagerIcon, tabName: 'Metrics' },
        { id: 'service-map', text: 'Service Map', value: 4, fragment: 'service-map', icon: ServiceMapIcon, tabName: 'traces' },
        { id: 'Traces', text: 'Traces', value: 5, fragment: 'traces', icon: LogsTracesIcon, tabName: 'traces' },
        { id: 'trace-grouping', text: 'Trace Group', value: 6, fragment: 'grouping', icon: TracesGroupIcon, tabName: 'traces' },
        {
          id: 'trace-cross-zon',
          text: 'Cross-Zone Communication',
          value: 7,
          fragment: 'cross-zone',
          icon: CrossZoneCommunicationIcon,
          tabName: 'traces',
        },
        { id: 'slo', text: 'SLO', value: 8, fragment: 'slo', icon: SLOInspectionIcon, tabName: 'Others' },
        { id: 'grafana', text: 'Grafana', value: 9, fragment: 'grafana', icon: GrafanaIconBlue, tabName: 'Others' },
      ],
    },
    {
      name: 'Security & Tools',
      fragment: 'security',
      value: 5,
      icon: SecuritytoolsBlue,
      tabOptions: [
        { id: 'image-scan', text: 'Image Scan', fragment: 'image-scan', value: 0, icon: ImageScanIcon, tabName: 'security' },
        { id: 'cis-scan', text: 'CIS Scan', value: 1, fragment: 'cis-scan', icon: CISScanIcon, tabName: 'security' },
        { id: 'sensitive-log', text: 'Sensitive Logs', value: 2, fragment: 'sensitive-log', icon: SensitiveLogIcon, tabName: 'security' },
        {
          id: 'cluster-upgrade',
          text: 'Cluster Upgrade',
          fragment: 'cluster-upgrade',
          value: 3,
          icon: ClusterUpgradeIcon,
          tabName: 'tools',
          betaIcon: <SafeIcon src={BetaIcon} alt='Beta Icon' width={25} height={20} style={{ marginLeft: 'var(--ds-space-1)' }} />,
        },
        {
          id: 'Upgrade Planner',
          text: 'Upgrade Planner',
          fragment: 'upgrade-planner',
          value: 4,
          icon: ClusterUpgradeIcon,
          tabName: 'tools',
          betaIcon: <SafeIcon src={BetaIcon} alt='Beta Icon' width={25} height={20} style={{ marginLeft: 'var(--ds-space-1)' }} />,
        },
        {
          id: 'ssl-certificate-issues',
          text: 'Certificate Issues',
          value: 5,
          fragment: 'ssl-certificate-issues',
          icon: CertificateIssuesIcon,
          tabName: 'tools',
        },
        { id: 'helm-upgrade', text: 'Helm Upgrade', value: 6, fragment: 'helm-upgrade', icon: HelmUpgradeIcon, tabName: 'tools' },
      ],
    },
  ]);
  const [aggregationKeyCount, setAggregationKeyCount] = useState({});
  // null = flag fetch still pending, so the anomaly surface renders nothing
  // instead of flashing the "not enabled" state at flag-ON tenants.
  const [anomalyEnabled, setAnomalyEnabled] = useState(null);

  // ANOMALY_DETECTION is an opt-in tenant feature and the backend is
  // fail-closed at every entry point (`tenant.IsFeatureEnabled` in
  // anomoly/service.go — batch cron, per-account trigger and the queue
  // consumer all bail), so for a tenant that never enabled it the Anomaly
  // sub-tab is a permanently empty table whose "Trigger" button only ever
  // errors. Show the tab disabled with an explanatory tooltip (rather than
  // hiding it) so the feature stays discoverable; a deep link onto it renders
  // the same explanation in the body (issue #34894 TC3).
  // `hasFeatureAccessCached` is fail-closed too, so warm the cache first
  // (same warm-then-gate pattern as WatchedChannels.tsx).
  useEffect(() => {
    let cancelled = false;
    fetchFeatureFlagsForTenant().finally(() => {
      if (cancelled) return;
      const enabled = hasFeatureAccessCached('ANOMALY_DETECTION');
      setAnomalyEnabled(enabled);
      setTabOptions((prevOptions) =>
        prevOptions.map((option) =>
          option.name === 'Troubleshoot'
            ? {
                ...option,
                tabOptions: option.tabOptions.map((tab) =>
                  tab.id === 'anomaly' ? { ...tab, disabled: !enabled, disabledTooltip: enabled ? undefined : ANOMALY_FLAG_DISABLED_MESSAGE } : tab
                ),
              }
            : option
        )
      );
    });
    return () => {
      cancelled = true;
    };
  }, []);

  // Dynamic-RBAC: gate tabs on the permission backing each surface. Only
  // grants-only custom-role users (no built-in tenant/account role, no account
  // grants) are gated — tenant-wide admins and account users keep every tab,
  // since their role authorizes the underlying APIs. Backend re-authorizes each
  // call, so this is advisory UI only.
  const grantsOnlyUser = isGrantsOnlyUser();
  // Module that a given sub-tab's content reads (override, else parent default).
  const subTabModule = (tabValue, subTab) => SUBTAB_MODULE_OVERRIDES[`${tabValue}:${subTab.id}`] ?? TAB_REQUIRED_MODULE[tabValue];
  const canAccessSubTab = (tabValue, subTab) => {
    const requiredModule = subTabModule(tabValue, subTab);
    return !requiredModule || !grantsOnlyUser || hasPermission(requiredModule, 'Read') || hasGrantOnAccount(requiredModule, 'Read', kubeId);
  };
  // A top-level tab is reachable if the user can open at least one of its
  // (visible) sub-tabs; a tab with no sub-tabs (Summary) falls back to its own
  // module. This keeps Monitoring open for a traces-only user even though its
  // log/metric sub-tabs are gated.
  const canAccessTab = (option) => {
    if (!grantsOnlyUser) return true;
    const visibleSubTabs = (option.tabOptions || []).filter((subTab) => !subTab.hidden);
    if (visibleSubTabs.length === 0) {
      const requiredModule = TAB_REQUIRED_MODULE[option.value];
      return !requiredModule || hasPermission(requiredModule, 'Read') || hasGrantOnAccount(requiredModule, 'Read', kubeId);
    }
    return visibleSubTabs.some((subTab) => canAccessSubTab(option.value, subTab));
  };
  // First sub-tab of a tab the user can open (undefined for a tab with no
  // sub-tabs, or when none are reachable). Used to redirect away from a gated
  // default/deep-linked sub-tab so, e.g., a traces-only user opening Monitoring
  // lands on Traces instead of the gated Query Log.
  const firstAllowedSubTab = (option) => (option.tabOptions || []).find((subTab) => !subTab.hidden && canAccessSubTab(option.value, subTab));

  // Stamp `disabled` on the sub-tabs the user can't reach (AnchorComponent greys
  // them in both the dropdown and the sub-tab bar) and `disabled` +
  // `disabledTooltip` on any top-level tab with no reachable sub-tab. Preserves
  // each tab's own metadata (counts, hidden flags).
  const anchorFilterOptions = useMemo(() => {
    if (!grantsOnlyUser) return tabOptions;
    return tabOptions.map((option) => {
      const next = { ...option };
      if (option.tabOptions) {
        next.tabOptions = option.tabOptions.map((subTab) =>
          canAccessSubTab(option.value, subTab)
            ? subTab
            : { ...subTab, disabled: true, disabledTooltip: missingPermissionMessage(`${subTabModule(option.value, subTab)}:Read`) }
        );
      }
      if (!canAccessTab(option)) {
        next.disabled = true;
        next.disabledTooltip = missingPermissionMessage(`${TAB_REQUIRED_MODULE[option.value]}:Read`);
      }
      return next;
    });
    // The helpers above are pure functions of the session (grantsOnlyUser) + tabOptions + the account.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [tabOptions, grantsOnlyUser, kubeId]);

  useEffect(() => {
    const init = async () => {
      const grafana = selectedCluster?.agent?.connection_status?.grafanaEnabled || false;
      const isJaeger = selectedCluster?.cloud_provider === 'jaeger';
      // Grafana is a read-only dashboard view, so grant it to any user with
      // read access on this cluster — read-only roles included.
      // Gate on the sub-tab inside Monitoring (same place trace-grouping is
      // hidden for jaeger): Grafana is not a top-level option, so an
      // `option.name === 'Grafana'` branch here would never match.
      const canAccessGrafana = grafana && kubeId && hasReadAccess(kubeId);
      setTabOptions((prevOptions) =>
        prevOptions.map((option) => {
          if (option.name === 'Monitoring') {
            return {
              ...option,
              tabOptions: option.tabOptions.map((tab) => {
                if (tab.id === 'trace-grouping') return { ...tab, hidden: isJaeger };
                if (tab.id === 'grafana') return { ...tab, hidden: !canAccessGrafana };
                return tab;
              }),
            };
          }
          return option;
        })
      );
    };

    init();
  }, [selectedCluster]);

  const filterRecommendationCategoryRuleNameFromResponse = (response, category, ruleName) => {
    if (ruleName && category) {
      const countForRule = response.find((r) => r.category === category && r.rule_name === ruleName);
      return countForRule ? countForRule.count : '';
    }
    const totalCategoryCount = response.filter((r) => r.category === category).reduce((acc, curr) => acc + curr.count, 0);
    return totalCategoryCount || '';
  };

  useEffect(() => {
    const hash = typeof window !== 'undefined' ? window.location.hash.slice(1) : '';
    if (selectedTab === 0 && hash && hash !== 'summary') return;
    setClusterSummary({});

    const handleClusterDataFetch = () => {
      k8sApi.getk8ClusterData(kubeId).then((res) => {
        if (res?.data) {
          // Render whatever loaded. A per-section failure (e.g. missing
          // recommendation:Read) no longer blanks the whole dashboard — the
          // sections that succeeded still show, and we name the ones that didn't.
          setClusterSummary(res.data);
        } else {
          snackbar.error('Failed to load cluster data');
          setClusterSummary({});
        }
      });
    };

    const handleRecommendationCountsFetch = () => {
      apiRecommendations.getIndividualRecommendationRuleTypeCount(kubeId).then((res) => {
        const response = res?.data?.data?.recommendation_groupings_v2?.rows ?? [];
        if (response.length > 0) {
          const counts = {
            'right-sizing': filterRecommendationCategoryRuleNameFromResponse(response, 'RightSizing', 'pod_right_sizing'),
            'unused-volume': filterRecommendationCategoryRuleNameFromResponse(response, 'RightSizing', 'unused_pvc'),
            'best-practices': filterRecommendationCategoryRuleNameFromResponse(response, 'Configuration', ''),
            'abandoned-resources': filterRecommendationCategoryRuleNameFromResponse(response, 'RightSizing', 'abandoned_resource'),
            'pv-rightsizing': filterRecommendationCategoryRuleNameFromResponse(response, 'RightSizing', 'pv_rightsize'),
            'replica-rightsizing': filterRecommendationCategoryRuleNameFromResponse(response, 'RightSizing', 'replica_right_sizing'),
            'spot-recommendation': filterRecommendationCategoryRuleNameFromResponse(response, 'K8sSpotRecommendation', ''),
          };
          updateFilterOptions(1, counts);
        }
      });
    };

    const handleEventCountsFetch = () => {
      apiKubernetes1
        .getIndividualEventTypeCount(kubeId, new Date(Date.now() - 24 * 60 * 60 * 1000).toISOString(), new Date().toISOString())
        .then((res) => {
          const counts = {
            pod_error: res?.data?.data?.pod_error_count?.rows[0]?.count,
            node_errors: res?.data?.data?.node_error_count?.rows[0]?.count,
            app_errors: res?.data?.data?.application_error_count?.rows[0]?.count,
            all_events: res?.data?.data?.event_count?.rows[0]?.count,
          };
          updateFilterOptions(2, counts);
        });
    };

    const handleAggregationKeyCountsFetch = () => {
      apiKubernetes1
        .getIndividualAggregationKeyCount({
          account_id: kubeId,
          subject_type: 'pod',
          finding_type: 'issue',
          status: 'FIRING',
          aggregation_key: [
            'pod_oom_killer_enricher',
            'image_pull_backoff_reporter',
            'report_crash_loop',
            'CPUThrottlingHigh',
            'KubeDeploymentReplicasMismatch',
          ],
        })
        .then((res) => {
          const eventGroupings = res?.data?.data?.event_groupings_v2?.rows || [];
          const counts = {
            pod_oom_killer_enricher: eventGroupings.find((row) => row.aggregation_key === 'pod_oom_killer_enricher')?.count || '',
            image_pull_backoff_reporter: eventGroupings.find((row) => row.aggregation_key === 'image_pull_backoff_reporter')?.count || '',
            report_crash_loop: eventGroupings.find((row) => row.aggregation_key === 'report_crash_loop')?.count || '',
            CPUThrottlingHigh: eventGroupings.find((row) => row.aggregation_key === 'CPUThrottlingHigh')?.count || '',
            KubeDeploymentReplicasMismatch: eventGroupings.find((row) => row.aggregation_key === 'KubeDeploymentReplicasMismatch')?.count || '',
          };
          setAggregationKeyCount(counts);
        });
    };

    const updateFilterOptions = (filterValue, counts) => {
      setTabOptions((prevOptions) =>
        prevOptions.map((option) => {
          if (option.value === filterValue) {
            return {
              ...option,
              tabOptions: option.tabOptions.map((tabOption) => ({
                ...tabOption,
                count: counts[tabOption.id] ?? tabOption.count,
              })),
            };
          }
          return option;
        })
      );
    };

    if (selectedTab === 2 && selectedSubTab === 2) {
      const counts = {
        pod_oom_killer_enricher: '',
        image_pull_backoff_reporter: '',
        report_crash_loop: '',
        CPUThrottlingHigh: '',
        KubeDeploymentReplicasMismatch: '',
      };
      setAggregationKeyCount(counts);
      handleAggregationKeyCountsFetch();
    } else if (selectedTab === 0) {
      handleClusterDataFetch();
    } else if (selectedTab === 1) {
      handleRecommendationCountsFetch();
    } else if (selectedTab === 2) {
      handleEventCountsFetch();
    }
  }, [selectedTab, selectedSubTab, kubeId]);

  const renderingNodePool = () => {
    if (selectedCluster?.agent?.connection_status?.autoScalerEnabled) {
      if (selectedCluster?.agent?.connection_status?.autoScalerType === 'cluster-autoscaler') {
        return <DefaultAutoScaler accountId={kubeId} namespace={selectedCluster?.agent?.connection_status?.autoScalerNamespace} />;
      } else if (selectedCluster?.agent?.connection_status?.autoScalerType === 'karpenter') {
        return <KubernetesAutoScalerNodePool accountId={kubeId} />;
      }
    } else if (selectedCluster?.agent?.connection_status?.karpenterEnabled) {
      return <KubernetesAutoScalerNodePool accountId={kubeId} />;
    } else {
      return <EmptyState illustration='first-time' title='Auto Scaler is NOT configured' />;
    }
  };

  const renderAutoscalerLogs = () => {
    if (selectedCluster?.agent?.connection_status?.autoScalerEnabled) {
      return (
        <KubernetesAutoScalerLogs
          accountId={kubeId}
          namespace={selectedCluster?.agent?.connection_status?.autoScalerNamespace}
          autoscalerType={selectedCluster?.agent?.connection_status?.autoScalerType}
        />
      );
    }
  };

  const renderingAutoscalerConfiguringSuggestion = () => {
    if (selectedCluster?.k8s_provider === 'EKS') {
      return (
        <>
          <a
            style={{ display: 'block', marginBottom: 'var(--ds-space-2)', marginLeft: '-7%' }}
            target='_blank'
            href='https://karpenter.sh/docs/getting-started/migrating-from-cas/'
            rel='noreferrer'
          >
            Karpenter: For a smooth setup, please follow the instructions in this documentation.
          </a>

          <p style={{ textAlign: 'center', fontWeight: 'bold', margin: 'var(--ds-space-2) 0' }}>Or</p>

          <a
            style={{ display: 'block', marginLeft: '-7%' }}
            target='_blank'
            href='https://github.com/kubernetes/autoscaler/blob/master/cluster-autoscaler/cloudprovider/aws/README.md'
            rel='noreferrer'
          >
            AWS Auto Scaling: Learn how to configure the Kubernetes Cluster Autoscaler.
          </a>
        </>
      );
    } else if (selectedCluster?.k8s_provider === 'Civo') {
      return (
        <a
          style={{ display: 'block', marginLeft: '-7%' }}
          target='_blank'
          href='https://github.com/kubernetes/autoscaler/blob/master/cluster-autoscaler/cloudprovider/civo/README.md'
          rel='noreferrer'
        >
          Civo Auto Scaling: Learn how to configure the Kubernetes Cluster Autoscaler.
        </a>
      );
    } else if (selectedCluster?.k8s_provider === 'AKS') {
      return (
        <a
          style={{ display: 'block', marginLeft: '-7%' }}
          target='_blank'
          href='https://github.com/kubernetes/autoscaler/blob/master/cluster-autoscaler/cloudprovider/azure/README.md'
          rel='noreferrer'
        >
          Azure Auto Scaling: Learn how to configure the Kubernetes Cluster Autoscaler.
        </a>
      );
    } else if (selectedCluster?.k8s_provider === 'GKE') {
      return (
        <a
          style={{ display: 'block', marginLeft: '-7%' }}
          target='_blank'
          href='https://cloud.google.com/kubernetes-engine/docs/how-to/cluster-autoscaler'
          rel='noreferrer'
        >
          GKE Auto Scaling: Learn how to configure the Kubernetes Cluster Autoscaler.
        </a>
      );
    }
  };

  const getAutoscalerTabBasedOnAutoscalerType = () => {
    const commonTabs = [
      { value: 0, label: 'Summary', icon: OptimizeSummaryIcon },
      {
        value: 4,
        label: 'Logs',
        icon: LogsIcon,
        height: 17,
        width: 17,
      },
    ];
    const eventTab = { value: 3, label: 'Events', icon: EventIcon, height: 17, width: 17 };
    if (!selectedCluster?.agent?.connection_status?.autoScalerEnabled) {
      return [];
    }
    const autoScalerType = selectedCluster?.agent?.connection_status?.autoScalerType;
    switch (autoScalerType) {
      case 'karpenter':
        return [
          ...commonTabs,
          {
            value: 1,
            label: 'Node Pool',
            icon: ScalerNodePoolIcon,
          },
          { value: 2, label: 'Node Class', icon: ScalerNodeClassIcon },
          eventTab,
        ];

      case 'gke':
        return commonTabs;

      case 'cluster-autoscaler':
        return [
          ...commonTabs,
          {
            value: 1,
            label: 'Deployment File',
            icon: ScalerNodePoolIcon,
          },
          eventTab,
        ];

      default:
        return [];
    }
  };

  // The autoscaler view list is cluster-specific (karpenter exposes Node Pool /
  // Node Class, cluster-autoscaler exposes Deployment File). Switching clusters
  // keeps this local state, so a value that was valid on the previous cluster
  // can survive onto one where it isn't an option — leaving the toggle with
  // nothing selected while the body still renders the previous cluster's view.
  useEffect(() => {
    const validValues = getAutoscalerTabBasedOnAutoscalerType().map((tab) => tab.value);
    if (validValues.length > 0 && !validValues.includes(scalerRadioTabValue)) {
      setScalerRadioTabValue(validValues[0]);
    }
    // Intentionally keyed on selectedCluster only: this clamps the view when the
    // cluster (and thus its valid view set) changes. scalerRadioTabValue is read
    // but must not re-trigger — the user's own selection would fight the clamp.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selectedCluster]);

  useEffect(() => {
    // First tab the current user can actually open. For grants-only custom-role
    // users a tab may be disabled (see anchorFilterOptions); everyone else lands
    // on Summary. Used for the default landing and as the deep-link fallback so
    // we never open a disabled tab (its APIs would 403).
    const fallback = tabOptions.find((option) => canAccessTab(option)) ?? tabOptions[0];
    const canonicalizeToFallback = () => {
      setSelectedTab(fallback.value);
      if (fallback.value !== 0) {
        router.replace({ pathname: router.pathname, query: router.query, hash: fallback.fragment }, undefined, { shallow: true });
      }
    };

    const hash = router.asPath.split('#')[1];
    if (!hash || !tabOptions.length) {
      canonicalizeToFallback();
      return;
    }
    const [fragment, subFragment] = hash.split('/');
    const filter = tabOptions.find((option) => option.fragment === fragment);
    // Unknown fragment falls back to the first accessible tab and canonicalizes
    // the URL. A fragment that matches a real tab settles on it below, even when
    // it's permission-gated.
    if (!filter) {
      canonicalizeToFallback();
      return;
    }
    // A tab named directly in the hash wins even when it's permission-gated —
    // it still highlights and settles here; the content area renders a
    // permission-denied placeholder instead (see the render below), so the
    // real section (and its APIs) never mounts, rather than this effect
    // silently bouncing the user to another tab.
    setSelectedTab(filter.value);
    const requested = subFragment ? (filter.tabOptions || []).find((tab) => tab.fragment === subFragment) : null;
    // Same reasoning one level down: a sub-tab named directly in the hash
    // (e.g. #events/anomaly) wins even when gated.
    if (requested) {
      setSelectedSubTab(requested.value);
      return;
    }
    // No sub-tab named in the URL (a bare top-level click/link) — land on the
    // default sub-tab when reachable, else steer to the first one the user can
    // open (e.g. a traces-only user opening Monitoring lands on Traces, not
    // the gated Query Log) and canonicalize the URL so the sub-tab bar follows.
    const defaultSubTab = (filter.tabOptions || []).find((tab) => tab.value === 0);
    if (!defaultSubTab || canAccessSubTab(filter.value, defaultSubTab)) {
      return;
    }
    const allowed = firstAllowedSubTab(filter);
    if (allowed) {
      setSelectedSubTab(allowed.value);
      router.replace({ pathname: router.pathname, query: router.query, hash: `${filter.fragment}/${allowed.fragment}` }, undefined, {
        shallow: true,
      });
    }
    // Re-runs on every navigation (Link click or hash edit), not just mount --
    // onChangeFilter below relies on this to steer a bare top-level click away
    // from a gated default sub-tab; an explicit sub-fragment in the new hash
    // still wins via `requested` above, so this never overrides a deliberate
    // click on a specific (even gated) sub-tab, only a defaulted landing.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [router.asPath]);

  // The active tab/sub-tab's disabled entry (if any), so the content area can
  // render a permission-denied placeholder instead of the real section. The
  // sub-tab wins when both are disabled (always true if the parent is, per
  // canAccessTab) -- its own module tooltip is specific, where the parent's is
  // the tab's single default module and may not be what this sub-tab needs.
  const blockedParent = anchorFilterOptions.find((option) => option.value === selectedTab);
  const blockedSub = blockedParent?.tabOptions?.find((subTab) => subTab.value === selectedSubTab);
  const blockedOption = blockedSub?.disabled ? blockedSub : blockedParent?.disabled ? blockedParent : null;

  return (
    <>
      <AnchorComponent
        manageRoute={true}
        p='var(--ds-space-1) var(--ds-space-5) 0px var(--ds-space-5)'
        tabPadding='var(--ds-space-1) var(--ds-space-3) 0px var(--ds-space-3)'
        options={tabOptions[selectedTab]?.options || []}
        filterOptions={anchorFilterOptions}
        showGroupedTabs={true}
        onChangeFilter={(val, subTabVal) => {
          // Honors whatever was clicked, gated or not -- same as the hash-sync
          // effect above. A plain top-level tab click still lands on sub-tab 0
          // and gets steered away from a gated default by that effect once the
          // Link navigation it fires updates the URL (no subfragment there), so
          // steering here too raced it and could land on the wrong sub-tab.
          setSelectedTab(val);
          setSelectedSubTab(subTabVal);
        }}
        showCustomRounded={(selectedSubTab === 8 && selectedTab === 1) || (selectedSubTab === 4 && selectedTab === 2)}
        showBorderBottom={(selectedSubTab === 8 && selectedTab === 1) || (selectedSubTab === 4 && selectedTab === 2)}
        tooltip={selectedTab === 2 ? 'Open events from the past 24 hours.' : ''}
      />
      <ErrorBoundary key={`${kubeId}-${selectedTab}-${selectedSubTab}`}>
        <Box>
          {blockedOption && <PermissionDeniedContent message={blockedOption.disabledTooltip} />}
          {[tabOptions[0].value].includes(selectedTab) &&
            !blockedOption &&
            (clusterSummary && Object.keys(clusterSummary).length > 0 ? (
              <>
                <KubernetesClusterSummary accountId={kubeId} clusterSummary={clusterSummary} />
                <KubernetesClusterSummaryUtilization accountId={kubeId} />
                <KuberneteComputeSummary
                  accountId={kubeId}
                  clusterSummary={clusterSummary}
                  id={tabOptions[0].options[1].id}
                  heading={tabOptions[0].options[1].name}
                />
                <KuberneteUtilizationSummary accountId={kubeId} id={tabOptions[0].options[2].id} heading={tabOptions[0].options[2].name} />
              </>
            ) : (
              <Loader style={{ width: '100%' }} />
            ))}
          {[tabOptions[1].value].includes(selectedTab) && !blockedOption && (
            <>
              {selectedSubTab === 7 && (
                <KubernetesRightSizing
                  showUpdatedEmptyData={true}
                  kubernetes={{ id: kubeId }}
                  heading={''}
                  resourceIds={router?.query?.resourceIds}
                  groupName={router?.query?.groupName}
                />
              )}
              {selectedSubTab === 1 && (
                <KubernetesUnusedVolumes
                  showUpdatedEmptyData={true}
                  kubernetes={{ id: kubeId }}
                  heading={''}
                  resourceIds={router?.query?.resourceIds}
                  groupName={router?.query?.groupName}
                />
              )}
              {selectedSubTab === 2 && <KubernetesBestPractices showUpdatedEmptyData={true} kubernetes={{ id: kubeId }} heading={''} />}
              {selectedSubTab === 3 && <KubernetesAbandonedWorkloads showUpdatedEmptyData={true} kubernetes={{ id: kubeId }} heading={''} />}
              {selectedSubTab === 4 && <KubernetesPVCRightSizing showUpdatedEmptyData={true} kubernetes={{ id: kubeId }} heading={''} />}
              {selectedSubTab === 5 && <KubernetesReplicaRightSizing showUpdatedEmptyData={true} kubernetes={{ id: kubeId }} heading={''} />}
              {selectedSubTab === 6 && (
                <KubernetesSpotRecommendation
                  showUpdatedEmptyData={true}
                  kubernetes={{ id: kubeId }}
                  heading={''}
                  resourceIds={router?.query?.resourceIds}
                  groupName={router?.query?.groupName}
                />
              )}
              {selectedSubTab === 0 && <KubernetesOptimizeSummary showUpdatedEmptyData={true} kubernetes={{ id: kubeId }} heading={''} />}
              {selectedSubTab === 8 && (
                <>
                  <Box
                    sx={{
                      display: 'flex',
                      alignItems: 'center',
                      bgcolor: ds.background[100],
                      p: ds.space[2],
                      borderRadius: ds.radius.md,
                      mb: ds.space[2],
                    }}
                  >
                    <ToggleGroup
                      selection='single'
                      ariaLabel='Autoscaler view'
                      value={String(scalerRadioTabValue)}
                      onChange={(v) => setScalerRadioTabValue(Number(v))}
                      options={getAutoscalerTabBasedOnAutoscalerType().map((item) => ({
                        value: String(item.value),
                        label: (
                          <Box display='flex' gap={ds.space.mul(0, 3)} alignItems={'center'}>
                            {item?.icon && <SafeIcon src={item?.icon} height={item?.height || 20} width={item?.width || 20} alt={item.label} />}
                            {item.label}
                          </Box>
                        ),
                      }))}
                    />
                  </Box>
                  {!selectedCluster?.agent?.connection_status?.autoScalerEnabled && !selectedCluster?.agent?.connection_status?.karpenterEnabled ? (
                    <ListingLayout>
                      <ListingLayout.Body>
                        <EmptyState illustration='first-time' title='Auto Scaler is NOT configured'>
                          {renderingAutoscalerConfiguringSuggestion()}
                        </EmptyState>
                      </ListingLayout.Body>
                    </ListingLayout>
                  ) : (
                    <>
                      {scalerRadioTabValue === 0 && (
                        <KubernetesNodesTrends
                          accountId={kubeId}
                          showZoneTrend={
                            (selectedCluster?.agent?.connection_status?.autoScalerEnabled &&
                              selectedCluster?.agent?.connection_status?.autoScalerType === 'karpenter') ||
                            selectedCluster?.agent?.connection_status?.karpenterEnabled
                          }
                        />
                      )}
                      {scalerRadioTabValue === 1 && renderingNodePool()}
                      {scalerRadioTabValue === 2 && <KubernetesNodeClass accountId={kubeId} />}
                      {scalerRadioTabValue === 3 && (
                        <KubernetesEventsTable
                          accountId={kubeId}
                          enableTrendChart={false}
                          heading={''}
                          defaultQuery={{ subject_type: ['nodeclaim'] }}
                          disabledFilters={['subjectType', 'namespace', 'workload', 'aggregationKey']}
                          stickyColumnIndex={'6'}
                        />
                      )}
                      {scalerRadioTabValue === 4 && renderAutoscalerLogs()}
                    </>
                  )}
                </>
              )}

              {selectedSubTab === 9 && <ListingRecommendationResolution accountId={kubeId} />}
            </>
          )}
          {[tabOptions[2].value].includes(selectedTab) && !blockedOption && (
            <>
              {selectedSubTab === 0 && <KubernetesEventsSummary accountId={kubeId} />}
              {selectedSubTab === 1 && (
                <Box sx={{ display: 'flex', flexDirection: 'column' }}>
                  <KubernetesGroupedEvents accountId={kubeId} />
                </Box>
              )}
              {selectedSubTab === 2 && (
                <>
                  <Box
                    sx={{
                      display: 'flex',
                      alignItems: 'center',
                      bgcolor: ds.background[100],
                      p: ds.space[2],
                      borderRadius: ds.radius.md,
                      mb: ds.space[2],
                    }}
                  >
                    <ToggleGroup
                      selection='single'
                      ariaLabel='Pod error type'
                      value={podRadioTabValue}
                      onChange={setPodRadioTabValue}
                      options={[
                        { value: 'pod_oom_killer_enricher', label: 'OOM Killed', count: aggregationKeyCount?.pod_oom_killer_enricher ?? '' },
                        {
                          value: 'image_pull_backoff_reporter',
                          label: 'Image Pull Backoff',
                          count: aggregationKeyCount?.image_pull_backoff_reporter ?? '',
                        },
                        { value: 'report_crash_loop', label: 'High Restarts', count: aggregationKeyCount?.report_crash_loop ?? '' },
                        { value: 'CPUThrottlingHigh', label: 'CPU Throttling', count: aggregationKeyCount?.CPUThrottlingHigh ?? '' },
                        {
                          value: 'KubeDeploymentReplicasMismatch',
                          label: 'Replica Mismatch',
                          count: aggregationKeyCount?.KubeDeploymentReplicasMismatch ?? '',
                        },
                        { value: '__all__', label: 'All' },
                      ].map((item) => ({
                        value: item.value,
                        label: (
                          <Box display='flex' gap={ds.space.mul(0, 3)} alignItems={'center'}>
                            {item.label}
                            {item.count && <Chip count={item.count} tone='info' size='xs' />}
                          </Box>
                        ),
                      }))}
                    />
                  </Box>
                  <KubernetesEventsTable
                    accountId={kubeId}
                    enableTrendChart={false}
                    heading={''}
                    defaultQuery={{
                      subject_type: podRadioTabValue == 'KubeDeploymentReplicasMismatch' ? 'deployment' : 'pod',
                      aggregation_key: podRadioTabValue === '__all__' ? undefined : podRadioTabValue,
                    }}
                    disabledFilters={['subjectType', 'source']}
                    showEventTypeColumn={podRadioTabValue === '__all__'}
                  />
                </>
              )}
              {selectedSubTab === 3 && (
                <KubernetesEventsTable
                  showEventTypeColumn
                  accountId={kubeId}
                  enableTrendChart={false}
                  heading={''}
                  defaultQuery={{ subject_type: 'node' }}
                  disabledFilters={['subjectType', 'namespace', 'workload', 'source']}
                  stickyColumnIndex='7'
                />
              )}
              {selectedSubTab === 4 && (
                <>
                  <Box
                    sx={{
                      display: 'flex',
                      alignItems: 'center',
                      bgcolor: ds.background[100],
                      p: ds.space[2],
                      borderRadius: ds.radius.md,
                      mb: ds.space[2],
                    }}
                  >
                    <ToggleGroup
                      selection='single'
                      ariaLabel='Application error type'
                      value={applicationRadioTabValue}
                      onChange={setApplicationRadioTabValue}
                      options={[
                        { value: 'application_api_error', label: 'Api Errors' },
                        { value: 'application_log_error', label: 'Log Errors' },
                        { value: '__all__', label: 'All' },
                      ]}
                    />
                  </Box>
                  {applicationRadioTabValue == '__all__' && (
                    <KubernetesEventsTable
                      accountId={kubeId}
                      enableTrendChart={false}
                      heading={''}
                      defaultQuery={{ aggregation_key: ['HighErrorCriticalLogs', 'ApplicationAPIFailures'] }}
                      disabledFilters={['aggregationKey', 'source']}
                      stickyColumnIndex={'6'}
                    />
                  )}
                  {applicationRadioTabValue == 'application_api_error' && (
                    <KubernetesApplicationApiFailure
                      stickyColumnIndex={'6'}
                      accountId={kubeId}
                      defaultQuery={{ aggregation_key: ['ApplicationAPIFailures'] }}
                    />
                  )}
                  {applicationRadioTabValue == 'application_log_error' && (
                    <KubernetesApplicationLogFailure
                      stickyColumnIndex={'5'}
                      accountId={kubeId}
                      defaultQuery={{ aggregation_key: ['HighErrorCriticalLogs'] }}
                    />
                  )}
                </>
              )}
              {selectedSubTab === 5 && (
                <KubernetesEventsTable
                  showEventTypeColumn
                  accountId={kubeId}
                  enableTrendChart={false}
                  heading={''}
                  defaultQuery={{}}
                  stickyColumnIndex={'7'}
                />
              )}
              {selectedSubTab === 6 && anomalyEnabled === null && <Loader style={{ width: '100%' }} />}
              {selectedSubTab === 6 && anomalyEnabled && <KubernetesAnomaly accountId={kubeId} />}
              {selectedSubTab === 6 && anomalyEnabled === false && (
                <FeatureDisabledEmptyState id='anomaly-flag-disabled' title={ANOMALY_FLAG_DISABLED_MESSAGE} />
              )}
              {selectedSubTab == 7 && <KubernetesGroupedEventsTable accountId={kubeId} groupEventType={'fingerprint'} isTroubleshootPage={false} />}
              {selectedSubTab == 8 && <TriageRulesManager accountId={kubeId} provider='K8s' />}
              {selectedSubTab === 10 && <WorkloadCriticalityManager accountId={kubeId} />}
            </>
          )}
          {[tabOptions[3].value].includes(selectedTab) && !blockedOption && (
            <>
              {selectedSubTab == 0 && <KubernetesNodesTable accountId={kubeId} heading={''} />}
              {selectedSubTab == 1 && <KubernetesWorkloadsTable accountId={kubeId} />}
              {selectedSubTab == 2 && <KubernetesNamespaceTable accountId={kubeId} />}
              {selectedSubTab == 3 && <KubernetesPodsTable accountId={kubeId} />}
              {selectedSubTab == 4 && <KubernetesServices accountId={kubeId} />}
              {selectedSubTab == 5 && <KubernetesPVCTable accountId={kubeId} />}
              {selectedSubTab == 6 && <KubernetesPVTable accountId={kubeId} />}
              {selectedSubTab == 7 && <KubernetesDbmsTable accountId={kubeId} />}
              {selectedSubTab == 8 && <KubernetesQueueTable accountId={kubeId} />}
              {selectedSubTab == 9 && <KubernetesCRDs accountId={kubeId} />}
            </>
          )}
          {[tabOptions[4].value].includes(selectedTab) && !blockedOption && (
            <>
              {selectedSubTab == 0 && (
                <KubernetesLogs
                  accountId={kubeId}
                  showTrend={false}
                  showQueryTextBox={true}
                  dateTime={{ startTime: new Date().getTime() - 3600 * 1000, endTime: new Date().getTime() }}
                  queryFromProps={''}
                />
              )}
              {selectedSubTab == 1 && <KubernetesLogsPattern accountId={kubeId} />}
              {selectedSubTab == 2 && <QueryMetrics accountId={kubeId} queriesToExecute={[]} />}
              {selectedSubTab == 3 && <KubernetesAlertManager accountId={kubeId} />}
              {selectedSubTab == 4 && <KubernetesServiceMapWrapper accountId={kubeId} showSourceType={true} />}
              {selectedSubTab == 5 && <KubernetesTracesListing accountId={kubeId} />}
              {selectedSubTab == 6 && <KubernetesTracesGroupListing accountId={kubeId} />}
              {selectedSubTab == 7 && <KubernetesTracesCrossZoneListing accountId={kubeId} />}
              {selectedSubTab == 8 && <KubernetesSLOConfigs accountId={kubeId} />}
              {selectedSubTab == 9 && kubeId && hasReadAccess(kubeId) && <GrafanaIframe accountId={kubeId} />}
            </>
          )}
          {[tabOptions[5].value].includes(selectedTab) && !blockedOption && (
            <>
              {selectedSubTab === 0 && <KubernetesSecurity kubernetes={{ id: kubeId }} heading={''} />}
              {selectedSubTab === 1 && <KubernetesCisSecurityV2 kubernetes={{ id: kubeId }} heading={''} />}
              {selectedSubTab === 2 && <KubernetesLogSensitiveInfo accountId={kubeId} />}
              {selectedSubTab === 3 && <ClusterUpgradeFeature kubernetes={{ id: kubeId }} heading={''} />}
              {selectedSubTab === 4 && <KubernetesClusterUpgradePlanner accountId={kubeId} />}
              {selectedSubTab === 5 && <KubernetesSSLCertificateRecommendation kubernetes={{ id: kubeId }} heading={''} />}
              {selectedSubTab === 6 && <KubernetesHelmUpgradeRecommendation accountId={kubeId} heading={''} />}
            </>
          )}
        </Box>
      </ErrorBoundary>
    </>
  );
};

export default withAccountGuard(KubernetesDetails, { hideContent: true, getAccountId: (query) => query.KubernetesDetails });
