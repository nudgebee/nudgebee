import React, { useState, useEffect, useMemo } from 'react';
import AnchorComponent from '@components/common/navigation/AnchorComponent';
import PermissionDeniedContent from '@components/common/navigation/PermissionDeniedContent';
import { withAccountGuard } from '@shared/AccountGuard';
import ErrorBoundary from '@shared/ErrorBoundary';
import { Box } from '@mui/material';
import { Banner } from '@ui/Banner';
import { setTenantSwitchRedirectTarget } from '@lib/tenantSwitch';
import { ToggleGroup } from '@ui/ToggleGroup';
import CloudOptimizeRecommendationsTable from '@components/cloudaccount/CloudOptimizeRecommendationsTable';
import CloudAccountSummary from '@components/cloudaccount/CloudAccountSummary';
import CloudAccountServices from '@components/cloudaccount/CloudAccountServices';
import CloudAccountEvents from '@components/cloudaccount/CloudAccountEvents';
import CloudAccountMetrices from '@components/cloudaccount/CloudAccountMetrices';
import { CloudLogsViewer } from '@components/cloudaccount/cloud-logs';
import { CloudMetricsViewer } from '@components/cloudaccount/cloud-metrics';
import KubernetesTracesListing from '@components/k8s/details/KubernetesTracesListing';
import CloudAccountSecurity from '@components/cloudaccount/CloudAccountSecurity';
import CloudAccountTools from '@components/cloudaccount/CloudAccountTools';
import FeatureDisabledEmptyState from '@shared/FeatureDisabledEmptyState';
import CloudAccountAlertManager from '@components/cloudaccount/CloudAccountAlertManager';
import TriageRulesManager from '@components/triage/TriageRulesManager';
import ThresholdSuggestionsManager from '@components/triage/ThresholdSuggestionsManager';
import { Ec2Instances, Ec2Summary } from '@components/cloudaccount/ec2';
import { CFSummaryDetails, CFInstances, CFResources } from '@components/cloudaccount/cloudfoundry';
import { RdsInstances, RdsSummary } from '@components/cloudaccount/rds';
import { S3Instances, S3Summary } from '@components/cloudaccount/s3';
import Loader from '@shared/Loader';
import ListingRecommendationResolution from '@components/recommendations/ListingRecommendationResolution';

import {
  OptimizeIconBlue,
  SummaryIconBlue,
  PvcSightSizing,
  AllEventsIcon,
  QueryLogIcon,
  SecuritytoolsBlue,
  ToolIconBlue,
  RightSizingIcon,
  ClusterUpgradeIcon,
  RecommendationResolutionIcon,
  ApplicationsIconblue,
  MonitoringIconBlue,
  OptimizeSummaryIcon,
  AlertManagerIcon,
  TroubleshootIconBlue,
  AWSS3Icon,
  AWSECSIcon,
  AWSEC2Icon,
  AWSRDSIcon,
  AzureVMIcon,
  AzureSqlIcon,
  AzureBlobIcon,
  GCPCloudSQLIcon,
  GCPComputeEngineIcon,
  GCPCloudStorageIcon,
  CloudFoundryIcon,
  NodesIcon,
  LogsTracesIcon,
} from '@assets';
import apiCloudAccount from '@api1/cloud-account';
import { useRouter } from 'next/router';
import { ECSInstances, ECSSummary } from '@components/cloudaccount/ecs';
import { useData } from '@context/DataContext';
import { ds } from '@utils/colors';
import { isSelfHostedProvider } from '@components/overview/providers';
import { hasGrantOnAccount, hasPermission, isGrantsOnlyUser, missingPermissionMessage } from '@lib/auth';

const optimizeRadioTab = [
  { value: 'right-sizing', label: 'Right Sizing' },
  { value: 'configuration', label: 'Configuration' },
  { value: 'security', label: 'Security' },
  { value: 'infra-upgrade', label: 'Infra Upgrade' },
];

const OPTIMIZE_TAB_BOX_SX = {
  display: 'flex',
  bgcolor: ds.background[100],
  p: `${ds.space[1]} ${ds.space[3]} ${ds.space[3]} 0`,
  borderRadius: `0 0 ${ds.radius.md} ${ds.radius.md}`,
};

const SECURITY_UNAVAILABLE_MESSAGE = 'Security is not available yet';
const TOOLS_UNAVAILABLE_MESSAGE = 'Tools is not available yet';

const SERVICE_NAME = {
  EC2: 'AmazonEC2',
  RDS: 'AmazonRDS',
  S3: 'AmazonS3',
  ECS: 'AmazonECS',
  VM: 'microsoft.compute/virtualmachines',
  BLOB: 'microsoft.storage/storageaccounts',
  SQL: 'microsoft.sql/servers',
  SQL_MI: 'microsoft.sql/managedinstances',
  COMPUTE_ENGINE: 'Compute Engine',
  CLOUD_SQL: 'Cloud SQL',
  CLOUD_STORAGE: 'Cloud Storage',
  GKE: 'Kubernetes Engine',
  BIGQUERY: 'BigQuery',
  CLOUD_FUNCTIONS: 'cloudfunctions.googleapis.com/Function',
  CF_APPS: 'apps',
  CF_ORGS: 'organizations',
  CF_SPACES: 'spaces',
  CF_ROUTES: 'routes',
};

const CloudAccounts = () => {
  const router = useRouter();
  const [accountId, setAccountId] = useState(router.query.CloudAccountDetails);
  const [loading, setLoading] = useState(false);
  const [clusterSummary, setClusterSummary] = useState({});
  const [optimizeRadioTabValue, setOptimizeRadioTabValue] = useState('right-sizing');
  const [selectedFilter, setSelectedFilter] = useState(null);
  const [selectedSubTab, setSelectedSubTab] = useState(0);
  // The disabled tab option AnchorComponent resolved the hash onto (if any) --
  // set when a URL hash explicitly names a disabled tab, so its content area
  // shows a permission-denied placeholder in place of the real content instead
  // of silently swapping to another tab.
  const [blockedTab, setBlockedTab] = useState(null);

  const { selectedCluster } = useData();

  // Matches each tab's backing RPC module (classifyAction, permissionCatalog.ts):
  // Summary reads account metadata (accounts), Optimize reads recommendations,
  // Troubleshoot reads events, and every resource tab (Services/EC2/RDS/S3/ECS/
  // the Azure and GCP equivalents/CloudFoundry) reads the generic cloud module.
  // Monitoring and Security/Tools are intentionally left ungated here -- see PR
  // discussion; Monitoring needs a per-sub-tab module split (alertmanager/logs/
  // metrics/traces) not yet verified, and Security/Tools are feature-disabled
  // for everyone today, not RBAC-gated.
  const canAccessModule = (module) =>
    !isGrantsOnlyUser(selectedCluster?.value) || hasPermission(module, 'Read') || hasGrantOnAccount(module, 'Read', selectedCluster?.value);
  const gateModule = (module) => (opt) =>
    canAccessModule(module) ? opt : { ...opt, disabled: true, disabledTooltip: missingPermissionMessage(`${module}:Read`) };

  useEffect(() => {
    const newAccountId = router.query.accountId || router.query.CloudAccountDetails;
    if (accountId != newAccountId) {
      setAccountId(newAccountId);
    }
  }, [router.query.CloudAccountDetails, router.query.accountId]);

  // This page's own canonical URL — set explicitly rather than left to be
  // read from window.location at tenant-switch time, since accountId here
  // may have arrived via the `?accountId=` alias rather than the path
  // segment. See @lib/tenantSwitch.
  useEffect(() => {
    if (!accountId) return undefined;
    const hash = window.location.hash;
    setTenantSwitchRedirectTarget(`/cloud-account/details/${accountId}${hash}`);
    return () => setTenantSwitchRedirectTarget(null);
  }, [accountId]);

  // This route renders cloud-provider accounts only -- redirect a VM/K8s account
  // to its own page instead of mislabeling its resources as cloud services (#40325).
  // Checked against the URL's path segment, not `accountId` above (which also
  // honours `?accountId=`): that query is briefly stale during a ClusterDropdown
  // switch and would misfire this mid-navigation.
  useEffect(() => {
    const pathAccountId = router.query.CloudAccountDetails;
    if (!pathAccountId || selectedCluster?.value !== pathAccountId) return;
    if (isSelfHostedProvider(selectedCluster?.cloud_provider)) {
      router.replace(`/vm?accountId=${pathAccountId}#summary`);
    } else if (selectedCluster?.cloud_provider === 'K8s') {
      router.replace(`/kubernetes/details/${pathAccountId}#summary`);
    }
  }, [router.query.CloudAccountDetails, selectedCluster, router]);

  const filterOptions = useMemo(() => {
    const baseOptions = [
      {
        name: 'Summary',
        value: 0,
        icon: SummaryIconBlue,
        fragment: 'summary',
        disabled: !canAccessModule('accounts'),
        disabledTooltip: missingPermissionMessage('accounts:Read'),
      },
      {
        name: 'Optimize',
        fragment: 'optimize',
        value: 1,
        icon: OptimizeIconBlue,
        disabled: !canAccessModule('recommendations'),
        disabledTooltip: missingPermissionMessage('recommendations:Read'),
        tabOptions: [
          { id: 'optimize-right-sizing', text: 'Right Sizing', value: 0, fragment: 'right-sizing', icon: RightSizingIcon },
          { id: 'optimize-configuration', text: 'Configuration', value: 1, fragment: 'configuration', icon: OptimizeSummaryIcon },
          { id: 'optimize-security', text: 'Security', value: 2, fragment: 'security', icon: SecuritytoolsBlue },
          { id: 'optimize-infra-upgrade', text: 'Infra Upgrade', value: 3, fragment: 'infra-upgrade', icon: ClusterUpgradeIcon },
          {
            id: 'recommendation-resolution-status',
            text: 'Recommendation Resolution',
            value: 4,
            fragment: 'recommendation-resolution',
            icon: RecommendationResolutionIcon,
          },
        ],
      },
      {
        name: 'Services',
        fragment: 'services',
        value: 2,
        icon: PvcSightSizing,
        disabled: !canAccessModule('cloud'),
        disabledTooltip: missingPermissionMessage('cloud:Read'),
      },
      {
        name: 'Troubleshoot',
        fragment: 'events',
        value: 3,
        icon: TroubleshootIconBlue,
        disabled: !canAccessModule('events'),
        disabledTooltip: missingPermissionMessage('events:Read'),
        tabOptions: [
          { id: 'events', text: 'Events', value: 0, fragment: 'events', icon: AllEventsIcon },
          { id: 'triage-rules', text: 'Triage Rules', value: 1, fragment: 'triage-rules', icon: AlertManagerIcon },
          { id: 'threshold-suggestions', text: 'Alert Tuning', value: 2, fragment: 'threshold-suggestions', icon: AlertManagerIcon },
        ],
      },
      {
        name: 'Monitoring',
        fragment: 'monitoring',
        value: 4,
        icon: MonitoringIconBlue,
        tabOptions: [
          { id: 'alert-manager', text: 'Alert Manager', value: 0, fragment: 'alert-manager', icon: AlertManagerIcon },
          { id: 'logs', text: 'Cloud Logs', value: 1, fragment: 'cloud-logs', icon: QueryLogIcon },
          { id: 'metrics', text: 'Cloud Metrics', value: 2, fragment: 'metrics', icon: NodesIcon },
          // GCP-only for now: distributed traces come from Cloud Trace (other
          // providers will be wired in later).
          ...(selectedCluster?.cloud_provider === 'GCP'
            ? [{ id: 'traces', text: 'Traces', value: 3, fragment: 'traces', icon: LogsTracesIcon }]
            : []),
        ],
      },
      {
        name: 'Security',
        fragment: 'security',
        value: 9,
        icon: SecuritytoolsBlue,
        disabled: true,
        unavailable: true,
        disabledTooltip: SECURITY_UNAVAILABLE_MESSAGE,
      },
      {
        name: 'Tools',
        fragment: 'tools',
        value: 10,
        icon: ToolIconBlue,
        disabled: true,
        unavailable: true,
        disabledTooltip: TOOLS_UNAVAILABLE_MESSAGE,
      },
    ];
    const awsOptions = [
      {
        name: 'EC2',
        fragment: 'ec2',
        value: 5,
        icon: AWSEC2Icon,
        doNotInvertIcon: true,
        tabOptions: [
          { id: 'summary', text: 'Summary', value: 0, fragment: 'summary', icon: SummaryIconBlue },
          {
            id: 'optimize',
            text: 'Optimize',
            value: 1,
            showCustomRounded: true,
            showBottomMargin: true,
            fragment: 'optimize',
            icon: OptimizeIconBlue,
          },
          { id: 'events', text: 'Events', value: 3, fragment: 'events', icon: AllEventsIcon },
          { id: 'instances', text: 'Instances', value: 2, fragment: 'instances', icon: ApplicationsIconblue },
        ],
      },
      {
        name: 'RDS',
        fragment: 'rds',
        value: 6,
        icon: AWSRDSIcon,
        doNotInvertIcon: true,
        tabOptions: [
          { id: 'summary', text: 'Summary', value: 0, fragment: 'summary', icon: SummaryIconBlue },
          {
            id: 'optimize',
            text: 'Optimize',
            value: 1,
            showCustomRounded: true,
            showBottomMargin: true,
            fragment: 'optimize',
            icon: OptimizeIconBlue,
          },
          { id: 'events', text: 'Events', value: 3, fragment: 'events', icon: AllEventsIcon },
          { id: 'instances', text: 'Instances', value: 2, fragment: 'instances', icon: ApplicationsIconblue },
        ],
      },
      {
        name: 'S3',
        fragment: 's3',
        value: 7,
        icon: AWSS3Icon,
        doNotInvertIcon: true,
        tabOptions: [
          { id: 'summary', text: 'Summary', value: 0, fragment: 'summary', icon: SummaryIconBlue },
          {
            id: 'optimize',
            text: 'Optimize',
            value: 1,
            showCustomRounded: true,
            showBottomMargin: true,
            fragment: 'optimize',
            icon: OptimizeIconBlue,
          },
          { id: 'events', text: 'Events', value: 3, fragment: 'events', icon: AllEventsIcon },
          { id: 'instances', text: 'Instances', value: 2, fragment: 'instances', icon: ApplicationsIconblue },
        ],
      },
      {
        name: 'ECS',
        fragment: 'ecs',
        value: 8,
        icon: AWSECSIcon,
        doNotInvertIcon: true,
        tabOptions: [
          { id: 'summary', text: 'Summary', value: 0, fragment: 'summary', icon: SummaryIconBlue },
          {
            id: 'optimize',
            text: 'Optimize',
            value: 1,
            showCustomRounded: true,
            showBottomMargin: true,
            fragment: 'optimize',
            icon: OptimizeIconBlue,
          },
          { id: 'events', text: 'Events', value: 3, fragment: 'events', icon: AllEventsIcon },
          { id: 'instances', text: 'Instances', value: 2, fragment: 'instances', icon: ApplicationsIconblue },
        ],
      },
    ];

    const azureOptions = [
      {
        name: 'VM',
        fragment: 'vm',
        value: 5,
        icon: AzureVMIcon,
        tabOptions: [
          { id: 'summary', text: 'Summary', value: 0, fragment: 'summary', icon: SummaryIconBlue },
          {
            id: 'optimize',
            text: 'Optimize',
            value: 1,
            showCustomRounded: true,
            showBottomMargin: true,
            fragment: 'optimize',
            icon: OptimizeIconBlue,
          },
          { id: 'events', text: 'Events', value: 3, fragment: 'events', icon: AllEventsIcon },
          { id: 'instances', text: 'Instances', value: 2, fragment: 'instances', icon: ApplicationsIconblue },
        ],
      },
      {
        name: 'SQL Databases',
        fragment: 'sql',
        value: 6,
        icon: AzureSqlIcon,
        tabOptions: [
          { id: 'summary', text: 'Summary', value: 0, fragment: 'summary', icon: SummaryIconBlue },
          {
            id: 'optimize',
            text: 'Optimize',
            value: 1,
            showCustomRounded: true,
            showBottomMargin: true,
            fragment: 'optimize',
            icon: OptimizeIconBlue,
          },
          { id: 'events', text: 'Events', value: 3, fragment: 'events', icon: AllEventsIcon },
          { id: 'instances', text: 'Instances', value: 2, fragment: 'instances', icon: ApplicationsIconblue },
        ],
      },
      {
        name: 'SQL Managed Instances',
        fragment: 'sql-mi',
        value: 8,
        icon: AzureSqlIcon,
        tabOptions: [
          { id: 'summary', text: 'Summary', value: 0, fragment: 'summary', icon: SummaryIconBlue },
          {
            id: 'optimize',
            text: 'Optimize',
            value: 1,
            showCustomRounded: true,
            showBottomMargin: true,
            fragment: 'optimize',
            icon: OptimizeIconBlue,
          },
          { id: 'events', text: 'Events', value: 3, fragment: 'events', icon: AllEventsIcon },
          { id: 'instances', text: 'Instances', value: 2, fragment: 'instances', icon: ApplicationsIconblue },
        ],
      },
      {
        name: 'Blob Container',
        fragment: 'blob',
        value: 7,
        icon: AzureBlobIcon,
        tabOptions: [
          { id: 'summary', text: 'Summary', value: 0, fragment: 'summary', icon: SummaryIconBlue },
          {
            id: 'optimize',
            text: 'Optimize',
            value: 1,
            showCustomRounded: true,
            showBottomMargin: true,
            fragment: 'optimize',
            icon: OptimizeIconBlue,
          },
          { id: 'events', text: 'Events', value: 3, fragment: 'events', icon: AllEventsIcon },
          { id: 'instances', text: 'Instances', value: 2, fragment: 'instances', icon: ApplicationsIconblue },
        ],
      },
    ];

    const gcpOptions = [
      {
        name: 'Compute Engine',
        fragment: 'compute-engine',
        value: 5,
        icon: GCPComputeEngineIcon,
        tabOptions: [
          { id: 'summary', text: 'Summary', value: 0, fragment: 'summary', icon: SummaryIconBlue },
          {
            id: 'optimize',
            text: 'Optimize',
            value: 1,
            showCustomRounded: true,
            showBottomMargin: true,
            fragment: 'optimize',
            icon: OptimizeIconBlue,
          },
          { id: 'events', text: 'Events', value: 3, fragment: 'events', icon: AllEventsIcon },
          { id: 'instances', text: 'Instances', value: 2, fragment: 'instances', icon: ApplicationsIconblue },
        ],
      },
      {
        name: 'Cloud SQL',
        fragment: 'cloud-sql',
        value: 6,
        icon: GCPCloudSQLIcon,
        tabOptions: [
          { id: 'summary', text: 'Summary', value: 0, fragment: 'summary', icon: SummaryIconBlue },
          {
            id: 'optimize',
            text: 'Optimize',
            value: 1,
            showCustomRounded: true,
            showBottomMargin: true,
            fragment: 'optimize',
            icon: OptimizeIconBlue,
          },
          { id: 'events', text: 'Events', value: 3, fragment: 'events', icon: AllEventsIcon },
          { id: 'instances', text: 'Instances', value: 2, fragment: 'instances', icon: ApplicationsIconblue },
        ],
      },
      {
        name: 'Cloud Storage',
        fragment: 'cloud-storage',
        value: 7,
        icon: GCPCloudStorageIcon,
        tabOptions: [
          { id: 'summary', text: 'Summary', value: 0, fragment: 'summary', icon: SummaryIconBlue },
          {
            id: 'optimize',
            text: 'Optimize',
            value: 1,
            showCustomRounded: true,
            showBottomMargin: true,
            fragment: 'optimize',
            icon: OptimizeIconBlue,
          },
          { id: 'events', text: 'Events', value: 3, fragment: 'events', icon: AllEventsIcon },
          { id: 'instances', text: 'Instances', value: 2, fragment: 'instances', icon: ApplicationsIconblue },
        ],
      },
    ];

    const cfOptions = [
      {
        name: 'Apps',
        fragment: 'cf-apps',
        value: 5,
        icon: CloudFoundryIcon,
        tabOptions: [
          { id: 'instances', text: 'Applications', value: 0, fragment: 'instances', icon: ApplicationsIconblue },
          { id: 'events', text: 'Events', value: 2, fragment: 'events', icon: AllEventsIcon },
        ],
      },
      {
        name: 'Organizations',
        fragment: 'cf-organizations',
        value: 6,
        icon: CloudFoundryIcon,
        tabOptions: [
          { id: 'instances', text: 'Organizations', value: 0, fragment: 'instances', icon: ApplicationsIconblue },
          { id: 'events', text: 'Events', value: 1, fragment: 'events', icon: AllEventsIcon },
        ],
      },
      {
        name: 'Spaces',
        fragment: 'cf-spaces',
        value: 7,
        icon: CloudFoundryIcon,
        tabOptions: [
          { id: 'instances', text: 'Spaces', value: 0, fragment: 'instances', icon: ApplicationsIconblue },
          { id: 'events', text: 'Events', value: 1, fragment: 'events', icon: AllEventsIcon },
        ],
      },
      {
        name: 'Routes',
        fragment: 'cf-routes',
        value: 8,
        icon: CloudFoundryIcon,
        tabOptions: [{ id: 'instances', text: 'Routes', value: 0, fragment: 'instances', icon: ApplicationsIconblue }],
      },
    ];

    const merged =
      selectedCluster?.cloud_provider === 'AWS'
        ? [...baseOptions, ...awsOptions.map(gateModule('cloud'))]
        : selectedCluster?.cloud_provider === 'Azure'
        ? [...baseOptions, ...azureOptions.map(gateModule('cloud'))]
        : selectedCluster?.cloud_provider === 'GCP'
        ? [...baseOptions, ...gcpOptions.map(gateModule('cloud'))]
        : selectedCluster?.cloud_provider === 'CloudFoundry'
        ? [
            ...baseOptions.map((o) => {
              if (o.name === 'Services') return { ...o, hidden: true };
              if (o.name === 'Monitoring' || o.name === 'Optimize') return { ...o, disabled: true };
              return o;
            }),
            ...cfOptions.map(gateModule('cloud')),
          ]
        : baseOptions;
    return merged.sort((a, b) => a.value - b.value);
  }, [selectedCluster]);

  const [hashChangeCount, setHashChangeCount] = useState(0);
  useEffect(() => {
    const onHashChange = () => setHashChangeCount((n) => n + 1);
    window.addEventListener('hashchange', onHashChange);
    return () => window.removeEventListener('hashchange', onHashChange);
  }, []);

  useEffect(() => {
    const hashRaw = typeof window !== 'undefined' && window.location.hash ? window.location.hash.replace('#', '') : router.asPath.split('#')[1];
    let hash = hashRaw || '';
    try {
      hash = decodeURIComponent(hash);
    } catch {
      // Malformed percent-encoding (e.g. a hand-edited URL) — match on the raw hash.
    }
    if (!hash) {
      setSelectedFilter(0);
      setBlockedTab(null);
      return;
    }
    const [fragment, subFragment] = hash.split('/');
    const filter = filterOptions.find((option) => option.fragment === fragment);
    if (filter) {
      // A disabled tab (e.g. Security/Tools) named directly in the hash still
      // highlights and settles here -- its content area renders a
      // permission-denied placeholder instead (see the render below) rather
      // than this effect silently bouncing the user to Summary. Only a
      // fragment that matches nothing at all falls through to the Summary
      // fallback below.
      setSelectedFilter(filter.value);
      setBlockedTab(filter.disabled ? filter : null);
      const subTab = (filter?.tabOptions || []).find((tab) => tab.fragment === subFragment);
      if (subTab) {
        setSelectedSubTab(subTab.value);
      }
    } else if (selectedCluster?.cloud_provider) {
      // cloud_provider is known so filterOptions is final — a fragment that
      // matches no tab at all means an invalid/stale deep link. Fall back to
      // Summary and rewrite the hash so the tab strip (AnchorComponent derives
      // its highlight from the URL) and the deep link both settle there.
      setSelectedFilter(0);
      setBlockedTab(null);
      router.replace(`${router.asPath.split('#')[0]}#summary`, undefined, { shallow: true });
    }
    // If cloud_provider is not yet set, cloud-specific tabs (ec2, rds, etc.)
    // may not be in filterOptions yet. The effect re-runs when filterOptions updates.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [filterOptions, hashChangeCount]);

  useEffect(() => {
    if (!accountId) {
      return;
    }
    setLoading(true);
    apiCloudAccount
      .cloudAccountSummary(accountId)
      .then((res) => {
        setClusterSummary(res);
        setLoading(false);
      })
      .catch((error) => {
        console.error(error);
        setLoading(false);
      });
  }, [accountId]);

  const getFilterValue = (fragment) => filterOptions.find((opt) => opt.fragment === fragment)?.value;

  const FRAGMENT_TO_SERVICE = {
    vm: SERVICE_NAME.VM,
    ec2: SERVICE_NAME.EC2,
    rds: SERVICE_NAME.RDS,
    s3: SERVICE_NAME.S3,
    ecs: SERVICE_NAME.ECS,
    blob: SERVICE_NAME.BLOB,
    sql: SERVICE_NAME.SQL,
    'sql-mi': SERVICE_NAME.SQL_MI,
    'compute-engine': SERVICE_NAME.COMPUTE_ENGINE,
    'cloud-sql': SERVICE_NAME.CLOUD_SQL,
    'cloud-storage': SERVICE_NAME.CLOUD_STORAGE,
    'cf-apps': SERVICE_NAME.CF_APPS,
    'cf-organizations': SERVICE_NAME.CF_ORGS,
    'cf-spaces': SERVICE_NAME.CF_SPACES,
    'cf-routes': SERVICE_NAME.CF_ROUTES,
  };

  const getServiceName = () => {
    const match = Object.entries(FRAGMENT_TO_SERVICE).find(([frag]) => selectedFilter === getFilterValue(frag));
    return match ? match[1] : '';
  };

  // Named so each tab's `!blockedTab && isXTab && (` guard fits on one line,
  // rather than adding a term to these already near-the-line-limit multi-
  // fragment conditions and reflowing their whole JSX block.
  const isEc2Tab =
    selectedFilter === getFilterValue('ec2') || selectedFilter === getFilterValue('vm') || selectedFilter === getFilterValue('compute-engine');
  const isCfOrgTab =
    selectedFilter === getFilterValue('cf-organizations') ||
    selectedFilter === getFilterValue('cf-spaces') ||
    selectedFilter === getFilterValue('cf-routes');
  const isRdsTab =
    selectedFilter === getFilterValue('rds') ||
    selectedFilter === getFilterValue('sql') ||
    selectedFilter === getFilterValue('sql-mi') ||
    selectedFilter === getFilterValue('cloud-sql');
  const isS3Tab =
    selectedFilter === getFilterValue('s3') || selectedFilter === getFilterValue('blob') || selectedFilter === getFilterValue('cloud-storage');

  return (
    <>
      <AnchorComponent
        manageRoute={true}
        options={filterOptions[selectedFilter]?.options || []}
        filterOptions={filterOptions}
        tabScopedQueryParams={['state']}
        onChangeFilter={(val, subtab, meta) => {
          setSelectedFilter(val);
          setSelectedSubTab(subtab);
          setOptimizeRadioTabValue('right-sizing');
          setBlockedTab(meta?.blocked || null);
        }}
      />
      {selectedCluster?.account_access === 'readonly' && (
        <Box sx={{ mt: ds.space[2], mb: ds.space[2] }}>
          <Banner
            tone='info'
            message='This account is connected in read-only mode. CloudWatch alarm creation, EventBridge event tracking, and automated recommendation actions are unavailable.'
          />
        </Box>
      )}
      <ErrorBoundary key={`${accountId}-${selectedFilter}-${selectedSubTab}`}>
        <Box>
          {blockedTab &&
            (blockedTab.unavailable ? (
              <FeatureDisabledEmptyState
                id={`${blockedTab.fragment}-unavailable`}
                title={blockedTab.disabledTooltip}
                subtitle='This feature is coming soon.'
              />
            ) : (
              <PermissionDeniedContent message={blockedTab.disabledTooltip || `You don't have permission to view ${blockedTab.name}.`} />
            ))}
          {[filterOptions[0].value].includes(selectedFilter) && !blockedTab && (
            <>
              <CloudAccountSummary
                accountId={accountId}
                clusterSummary={clusterSummary}
                loading={loading}
                cloudProvider={selectedCluster?.cloud_provider || ''}
              />
              {selectedCluster?.cloud_provider === 'CloudFoundry' && <CFSummaryDetails accountId={accountId} />}
            </>
          )}
          {selectedFilter === getFilterValue('optimize') &&
            !blockedTab &&
            (!loading ? (
              <>
                {selectedSubTab == 0 && (
                  <CloudOptimizeRecommendationsTable
                    category='RightSizing'
                    accountId={accountId}
                    stickyColumnIndex='8'
                    tableHeadingCenter={['Severity']}
                  />
                )}
                {selectedSubTab == 1 && (
                  <CloudOptimizeRecommendationsTable
                    category='Configuration'
                    accountId={accountId}
                    accountAccess={selectedCluster?.account_access}
                    stickyColumnIndex='7'
                    tableHeadingCenter={['Severity']}
                  />
                )}
                {selectedSubTab == 2 && (
                  <CloudOptimizeRecommendationsTable
                    category='Security'
                    accountId={accountId}
                    stickyColumnIndex='7'
                    tableHeadingCenter={['Severity']}
                  />
                )}
                {selectedSubTab == 3 && (
                  <CloudOptimizeRecommendationsTable
                    category='InfraUpgrade'
                    accountId={accountId}
                    stickyColumnIndex='8'
                    tableHeadingCenter={['Severity']}
                  />
                )}
                {selectedSubTab == 4 && <ListingRecommendationResolution accountId={accountId} />}
              </>
            ) : (
              <Loader />
            ))}
          {selectedFilter === getFilterValue('services') &&
            !blockedTab &&
            (!loading ? (
              <CloudAccountServices
                accountId={accountId}
                tableHeadingCenter={['Action']}
                stickyColumnIndex='5'
                provider={selectedCluster?.cloud_provider}
              />
            ) : (
              <Loader />
            ))}
          {selectedFilter === getFilterValue('events') && !blockedTab && (
            <>
              {selectedSubTab === 0 && <CloudAccountEvents title accountId={accountId} stickyColumnIndex='8' heading={''} />}
              {selectedSubTab === 1 && <TriageRulesManager accountId={accountId} provider={selectedCluster?.cloud_provider} />}
              {selectedSubTab === 2 && <ThresholdSuggestionsManager accountId={accountId} provider={selectedCluster?.cloud_provider} />}
            </>
          )}
          {selectedFilter === getFilterValue('monitoring') &&
            !blockedTab &&
            (!loading ? (
              <>
                {selectedSubTab === 0 && <CloudAccountAlertManager accountId={accountId} />}
                {selectedSubTab === 1 && <CloudLogsViewer accountId={accountId} provider={selectedCluster?.cloud_provider || 'AWS'} />}
                {selectedSubTab === 2 && <CloudMetricsViewer accountId={accountId} provider={selectedCluster?.cloud_provider || 'AWS'} />}
                {selectedSubTab === 3 && selectedCluster?.cloud_provider === 'GCP' && (
                  <Box sx={{ width: '100%', overflowX: 'auto' }}>
                    <KubernetesTracesListing accountId={accountId} />
                  </Box>
                )}
              </>
            ) : (
              <Loader />
            ))}
          {isEc2Tab && !blockedTab && (
            <>
              {selectedSubTab === 0 && <Ec2Summary accountId={accountId} serviceName={getServiceName()} showSummary={true} />}
              {selectedSubTab === 1 && (
                <>
                  <Box sx={OPTIMIZE_TAB_BOX_SX}>
                    <ToggleGroup
                      selection='single'
                      ariaLabel='Recommendation category'
                      value={optimizeRadioTabValue}
                      onChange={setOptimizeRadioTabValue}
                      options={optimizeRadioTab}
                    />
                  </Box>
                  {optimizeRadioTabValue === 'right-sizing' && (
                    <CloudOptimizeRecommendationsTable category='RightSizing' accountId={accountId} serviceName={getServiceName()} />
                  )}
                  {optimizeRadioTabValue === 'configuration' && (
                    <CloudOptimizeRecommendationsTable
                      category='Configuration'
                      accountId={accountId}
                      serviceName={getServiceName()}
                      tableHeadingCenter={['Severity']}
                      stickyColumnIndex={'7'}
                    />
                  )}
                  {optimizeRadioTabValue === 'security' && (
                    <CloudOptimizeRecommendationsTable
                      category='Security'
                      accountId={accountId}
                      serviceName={getServiceName()}
                      tableHeadingCenter={['Severity']}
                      stickyColumnIndex={'7'}
                    />
                  )}
                  {optimizeRadioTabValue === 'infra-upgrade' && (
                    <CloudOptimizeRecommendationsTable
                      category='InfraUpgrade'
                      accountId={accountId}
                      serviceName={getServiceName()}
                      tableHeadingCenter={['Severity']}
                      stickyColumnIndex={'8'}
                    />
                  )}
                </>
              )}
              {selectedSubTab === 2 && (
                <Ec2Instances accountId={accountId} serviceName={getServiceName()} tableHeadingCenter={['Severity']} stickyColumnIndex={'8'} />
              )}
              {selectedSubTab === 3 && <CloudAccountEvents accountId={accountId} serviceName={getServiceName()} />}
            </>
          )}
          {selectedFilter === getFilterValue('cf-apps') && !blockedTab && (
            <>
              {selectedSubTab === 0 && (
                <CFInstances accountId={accountId} serviceName={getServiceName()} tableHeadingCenter={['Action']} stickyColumnIndex={'5'} />
              )}
              {selectedSubTab === 1 && (
                <CloudOptimizeRecommendationsTable category='RightSizing' accountId={accountId} serviceName={getServiceName()} />
              )}
              {selectedSubTab === 2 && <CloudAccountEvents accountId={accountId} serviceName={getServiceName()} />}
            </>
          )}
          {isCfOrgTab && !blockedTab && (
            <>
              {selectedSubTab === 0 && <CFResources accountId={accountId} serviceName={getServiceName()} />}
              {selectedSubTab === 1 && <CloudAccountEvents accountId={accountId} serviceName={getServiceName()} />}
            </>
          )}
          {isRdsTab && !blockedTab && (
            <>
              {selectedSubTab === 0 && <RdsSummary accountId={accountId} serviceName={getServiceName()} />}
              {selectedSubTab === 1 && (
                <>
                  <Box sx={OPTIMIZE_TAB_BOX_SX}>
                    <ToggleGroup
                      selection='single'
                      ariaLabel='Recommendation category'
                      value={optimizeRadioTabValue}
                      onChange={setOptimizeRadioTabValue}
                      options={optimizeRadioTab}
                    />
                  </Box>
                  {optimizeRadioTabValue === 'right-sizing' && (
                    <CloudOptimizeRecommendationsTable
                      category='RightSizing'
                      accountId={accountId}
                      serviceName={getServiceName()}
                      tableHeadingCenter={['Severity']}
                      stickyColumnIndex={'8'}
                    />
                  )}
                  {optimizeRadioTabValue === 'configuration' && (
                    <CloudOptimizeRecommendationsTable
                      category='Configuration'
                      accountId={accountId}
                      serviceName={getServiceName()}
                      tableHeadingCenter={['Severity']}
                      stickyColumnIndex={'7'}
                    />
                  )}
                  {optimizeRadioTabValue === 'security' && (
                    <CloudOptimizeRecommendationsTable
                      category='Security'
                      accountId={accountId}
                      serviceName={getServiceName()}
                      tableHeadingCenter={['Severity']}
                      stickyColumnIndex={'7'}
                    />
                  )}
                  {optimizeRadioTabValue === 'infra-upgrade' && (
                    <CloudOptimizeRecommendationsTable category='InfraUpgrade' accountId={accountId} serviceName={getServiceName()} />
                  )}
                </>
              )}
              {selectedSubTab === 2 && <RdsInstances accountId={accountId} serviceName={getServiceName()} stickyColumnIndex={'8'} />}
              {selectedSubTab === 3 && <CloudAccountEvents accountId={accountId} serviceName={getServiceName()} stickyColumnIndex={'8'} />}
            </>
          )}
          {isS3Tab && !blockedTab && (
            <>
              {selectedSubTab === 0 && <S3Summary accountId={accountId} serviceName={getServiceName()} />}
              {selectedSubTab === 1 && (
                <>
                  <Box sx={OPTIMIZE_TAB_BOX_SX}>
                    <ToggleGroup
                      selection='single'
                      ariaLabel='Recommendation category'
                      value={optimizeRadioTabValue}
                      onChange={setOptimizeRadioTabValue}
                      options={optimizeRadioTab}
                    />
                  </Box>
                  {optimizeRadioTabValue === 'right-sizing' && (
                    <CloudOptimizeRecommendationsTable category='RightSizing' accountId={accountId} serviceName={getServiceName()} />
                  )}
                  {optimizeRadioTabValue === 'configuration' && (
                    <CloudOptimizeRecommendationsTable
                      category='Configuration'
                      accountId={accountId}
                      accountAccess={selectedCluster?.account_access}
                      serviceName={getServiceName()}
                      stickyColumnIndex={'7'}
                    />
                  )}
                  {optimizeRadioTabValue === 'security' && (
                    <CloudOptimizeRecommendationsTable category='Security' accountId={accountId} serviceName={getServiceName()} />
                  )}
                  {optimizeRadioTabValue === 'infra-upgrade' && (
                    <CloudOptimizeRecommendationsTable category='InfraUpgrade' accountId={accountId} serviceName={getServiceName()} />
                  )}
                </>
              )}
              {selectedSubTab === 2 && <S3Instances accountId={accountId} serviceName={getServiceName()} stickyColumnIndex={'5'} />}
              {selectedSubTab === 3 && <CloudAccountEvents accountId={accountId} serviceName={getServiceName()} />}
              {selectedSubTab === 4 && <CloudAccountMetrices accountId={accountId} serviceName={getServiceName()} />}
            </>
          )}
          {selectedFilter === getFilterValue('ecs') && !blockedTab && (
            <>
              {selectedSubTab === 0 && <ECSSummary accountId={accountId} serviceName={getServiceName()} showSummary={true} />}
              {selectedSubTab === 1 && (
                <>
                  <Box sx={OPTIMIZE_TAB_BOX_SX}>
                    <ToggleGroup
                      selection='single'
                      ariaLabel='Recommendation category'
                      value={optimizeRadioTabValue}
                      onChange={setOptimizeRadioTabValue}
                      options={optimizeRadioTab}
                    />
                  </Box>
                  {optimizeRadioTabValue === 'right-sizing' && (
                    <CloudOptimizeRecommendationsTable category='RightSizing' accountId={accountId} serviceName={getServiceName()} />
                  )}
                  {optimizeRadioTabValue === 'configuration' && (
                    <CloudOptimizeRecommendationsTable
                      category='Configuration'
                      accountId={accountId}
                      serviceName={getServiceName()}
                      tableHeadingCenter={['Severity']}
                      stickyColumnIndex={'7'}
                    />
                  )}
                  {optimizeRadioTabValue === 'security' && (
                    <CloudOptimizeRecommendationsTable
                      category='Security'
                      accountId={accountId}
                      serviceName={getServiceName()}
                      tableHeadingCenter={['Severity']}
                      stickyColumnIndex={'7'}
                    />
                  )}
                  {optimizeRadioTabValue === 'infra-upgrade' && (
                    <CloudOptimizeRecommendationsTable
                      category='InfraUpgrade'
                      accountId={accountId}
                      serviceName={getServiceName()}
                      tableHeadingCenter={['Severity']}
                      stickyColumnIndex={'8'}
                    />
                  )}
                </>
              )}
              {selectedSubTab === 2 && (
                <ECSInstances accountId={accountId} serviceName={getServiceName()} tableHeadingCenter={['Severity']} stickyColumnIndex={'8'} />
              )}
              {selectedSubTab === 3 && <CloudAccountEvents accountId={accountId} serviceName={getServiceName()} />}
            </>
          )}
          {selectedFilter === getFilterValue('security') && !blockedTab && (!loading ? <CloudAccountSecurity accountId={accountId} /> : <Loader />)}
          {selectedFilter === getFilterValue('tools') && !blockedTab && (!loading ? <CloudAccountTools accountId={accountId} /> : <Loader />)}
        </Box>
      </ErrorBoundary>
    </>
  );
};

export default withAccountGuard(CloudAccounts, {
  hideContent: true,
  getAccountId: (query) => query.accountId || query.CloudAccountDetails,
});
