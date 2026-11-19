import apiAccount from '@api1/account';
import apiKubernetes1 from '@api1/kubernetes1';
import ThreeDotsMenu from '@ui/ThreeDotsMenu';
import { useUpdateAllClusterOption } from '@shared/layout/UpdateDataContext';
import Datetime from '@shared/format/Datetime';
import { toast as snackbar } from '@ui/Toast';
import CustomTable from '@shared/tables/CustomTable';
import { Label } from '@ui/Label';
import { hasWriteAccess, fetchFeatureFlagsForAccount, canManage } from '@lib/auth';
import { Box, Grid, IconButton, Typography } from '@mui/material';
import InfoOutlinedIcon from '@mui/icons-material/InfoOutlined';
import Tooltip from '@ui/Tooltip';
import { Input } from '@ui/Input';
import { Link } from '@ui/Link';
import { useEffect, useRef, useState } from 'react';
import { Modal } from '@ui/Modal';
import Heading from '@components/common/Heading';
import TenantAccountCommonSettings from '@shared/settings/TenantAccountCommonSettings';
import {
  EMPTY_TRACE_LABEL_SETTINGS,
  TRACE_LABEL_ADVANCED_FIELDS,
  TRACE_LABEL_FIELDS,
  traceLabelsToSettings,
  traceSettingsToLabelsValue,
} from '@shared/settings/labelMapperFields';
import { Divider } from '@ui/Divider';
import K8sAccountModal from '@components/integrations/modal/K8sAccountModal';
import { buildK8sTokenRenewCommand } from '@components/integrations/k8sInstallCommand';
import { resolveInstallSources } from '@lib/agentInstallSources';
import { ListingLayout } from '@ui/ListingLayout';
import FilterDropdown from '@ui/FilterDropdown';
import SearchInput from '@ui/SearchInput';
import { Button as DsButton } from '@ui/Button';
import { TourLauncher } from '@components/common/tour';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import { action } from 'src/utils/actionStyles';
import { ds } from 'src/utils/colors';
import { getFeatures, updateFeatureFlagForAccount } from '@lib/UserService';
import { Checkbox } from '@ui/Checkbox';
import EventAnalysisSettingsFields from '@components/accounts/EventAnalysisSettingsFields';
import NudgebeeWorkloadsSettingsFields from '@components/accounts/NudgebeeWorkloadsSettingsFields';
import {
  DEFAULT_NUDGEBEE_WORKLOADS_FORM,
  NUDGEBEE_WORKLOADS_ATTR,
  buildNudgebeeWorkloadsValue,
  getAgentInstallNamespace,
  parseNudgebeeWorkloadsForm,
} from '@api1/account/nudgebeeWorkloadsSettings';
import {
  DEFAULT_EVENT_ANALYSIS_FORM,
  EVENT_ANALYSIS_ATTR,
  buildEventAnalysisValue,
  parseEventAnalysisForm,
} from '@api1/account/eventAnalysisSettings';
import {
  ABANDONED_RESOURCE_ATTR,
  CERTIFICATE_EXPIRY_ATTR,
  DEFAULT_CERTIFICATE_EXPIRY_DAYS,
  DEFAULT_NETWORK_THRESHOLD,
  DEFAULT_OBSERVATION_DAYS,
  buildAbandonedResourceValue,
  buildCertificateExpiryValue,
  parseAbandonedResource,
  parseCertificateExpiry,
} from '@api1/account/recommendationSettings';
import { parseHttpResponseBodyMessage, safeJSONParse } from 'src/utils/common';
import apiUser from '@api1/user';
import CopyButton from '@shared/buttons/CopyButton';
import AccountEnvToggle, { accountEnvTooltip, DEFAULT_ACCOUNT_ENV } from '@shared/forms/AccountEnvToggle';
import AccountEnvText from '@shared/format/AccountEnvText';
import { getIntegrationDescription } from '@lib/integrationDescriptions';
import { accountConnectionStatus } from '@lib/accountConnectionStatus';
import RefreshButton from '@shared/buttons/RefreshButton';
import { EmptyState } from '@ui/EmptyState';
import AddIcon from '@mui/icons-material/Add';
import LinkOutlinedIcon from '@mui/icons-material/LinkOutlined';
import { toAssistantLabel, useBrandingConfig, whenBrandingReady } from '@hooks/useTenantBranding';

// Agents connect asynchronously minutes after an account is created, so the
// health columns are still empty on the fetch that follows install. Poll to
// pick them up instead of making the user reload the page (#34174).
const AGENT_POLL_MS = 30000;

// The account's replica limit (cloud_account_attrs). llm-server refuses a scale above it asked for in
// chat, before approval is asked; api-server lets only an account admin set it. Blank: no limit.
const MAX_REPLICAS_ATTR = 'max_replicas';

// The status each page opens on; relaxed to "all" once if it returns nothing.
const DEFAULT_STATUS_FILTER = 'active';

// The Connection cell: whether the cluster's agent is still reporting. The
// Status cell is the user's enable switch, so it reads "active" for a cluster
// whose agent stopped connecting (#44702). '-' until the agent health arrives,
// which it does on a later fetch than the account list.
const connectionCell = (health) => {
  const status = accountConnectionStatus(health ? [health] : []);
  if (!status) {
    return { text: '-' };
  }
  return {
    component: (
      <Tooltip title={status.tooltip}>
        <span>
          <Label text={status.text} tone={status.tone} />
        </span>
      </Tooltip>
    ),
  };
};

const K8sIntegrationTile = () => {
  const headers = [
    'Name',
    { name: 'Status', width: '10%' },
    { name: 'Connection', width: '11%' },
    { name: 'Environment', width: '9%' },
    { name: 'Installed At', width: '9%' },
    { name: 'Last Connected At', width: '10%' },
    { name: 'Created By', width: '12%' },
    { name: 'K8s Version', width: '9%' },
    { name: 'Installed Agent Version', width: '15%' },
    '',
  ];

  const [tableData, setTableData] = useState([]);
  const [openModal, setOpenModal] = useState(false);
  const [loading, setLoading] = useState(false);
  const [accountSettings, setAccountSettings] = useState(false);
  const [selectedAccountName, setSelectedAccountName] = useState('');
  const [selectedAccountId, setSelectedAccountId] = useState('');
  const [logPodLabel, setLogPodLabel] = useState('');
  const [logNamespaceLabel, setLogNamespaceLabel] = useState('');
  const [logAppLabel, setLogAppLabel] = useState('');
  const [cloudAccountAttributes, setCloudAccountAttributes] = useState({});
  const [traceSettings, setTraceSettings] = useState({ ...EMPTY_TRACE_LABEL_SETTINGS });
  const [certificateExpiry, setCertificateExpiry] = useState('');
  const [maxReplicas, setMaxReplicas] = useState('');
  const [initialMaxReplicas, setInitialMaxReplicas] = useState('');
  const { assistantName } = useBrandingConfig();
  const [networkThreshold, setNetworkThreshold] = useState('');
  const [observationDays, setObservationDays] = useState('');
  // Image scanning is on for every account until someone turns it off here.
  const [imageScanEnabled, setImageScanEnabled] = useState(true);
  const [imageScanExcludedNamespaces, setImageScanExcludedNamespaces] = useState('');
  const [eventAnalysisForm, setEventAnalysisForm] = useState(DEFAULT_EVENT_ANALYSIS_FORM);
  const [nudgebeeWorkloadsForm, setNudgebeeWorkloadsForm] = useState(DEFAULT_NUDGEBEE_WORKLOADS_FORM);
  const [agentNamespace, setAgentNamespace] = useState('');
  const [updateAccountStatus, setUpdateAccountStatus] = useState({});
  const [isStatusUpdating, setIsStatusUpdating] = useState(false);
  const [k8sCurlCommand, setK8sCurlCommand] = useState('');
  const [selectedAnomalyConfigs, setSelectedAnomalyConfigs] = useState([]);
  const [accountName, setAccountName] = useState('');
  const [accountEnv, setAccountEnv] = useState(DEFAULT_ACCOUNT_ENV);
  const [initialAccountEnv, setInitialAccountEnv] = useState(DEFAULT_ACCOUNT_ENV);
  const [nameInput, setNameInput] = useState('');
  const [selectedNameFilter, setSelectedNameFilter] = useState('');
  const [selectedStatusFilter, setSelectedStatusFilter] = useState(DEFAULT_STATUS_FILTER);
  // The connect-empty-state must not flash before the first response lands.
  const [hasLoaded, setHasLoaded] = useState(false);
  const [updating, setUpdating] = useState(false);
  const [featureOptions, setFeatureOptions] = useState([]);
  const [selectedFeatures, setSelectedFeatures] = useState([]);
  const [initialFeatures, setInitialFeatures] = useState([]);
  const [currentPage, setCurrentPage] = useState(0);
  const [recordsPerPage, setRecordsPerPage] = useState(apiUser.getUserPreferencesTablePageSize());
  const [totalCount, setTotalCount] = useState(0);
  const [refreshKey, setRefreshKey] = useState(0);

  const onPageChange = (page, limit) => {
    setCurrentPage(page - 1);
    setRecordsPerPage(limit);
  };

  const updateAllClusters = useUpdateAllClusterOption();

  // Last-known agent health per cloud_account_id. A silent poll re-renders rows
  // from this cache so the health columns don't blink back to '-' on every tick
  // while the second (health) request is in flight.
  const agentHealthRef = useRef({});

  // Bumped per request so a slow response from a superseded fetch can't clobber
  // newer data — polls and filter changes overlap. Same guard as #34351.
  const listSeqRef = useRef(0);
  const healthSeqRef = useRef(0);

  useEffect(() => {
    listK8sCloudAccount();
  }, [selectedNameFilter, selectedStatusFilter, recordsPerPage, currentPage, refreshKey]);

  useEffect(() => {
    const intervalId = setInterval(() => {
      // Hidden tabs don't need the traffic; the next visible tick refreshes.
      if (document.visibilityState === 'visible') {
        listK8sCloudAccount(true);
      }
    }, AGENT_POLL_MS);
    return () => clearInterval(intervalId);
  }, [selectedNameFilter, selectedStatusFilter, recordsPerPage, currentPage]);

  const handleStatusFilterChange = (e) => {
    setSelectedStatusFilter(e.target.value);
    setCurrentPage(0);
  };

  const statusOptions = [
    { label: 'Active', value: 'active' },
    { label: 'Disabled', value: 'disabled' },
  ];

  // Swap the filter bar + table for a "connect your first cluster" prompt only when the
  // list is empty with the filters untouched. A zero-row result the user filtered their
  // way into keeps the toolbar, otherwise clearing that filter is unreachable. Known
  // edge: status defaults to Active, so a tenant whose only clusters are disabled sees
  // this prompt too.
  const showConnectPrompt = hasLoaded && !loading && totalCount === 0 && !selectedNameFilter && !selectedStatusFilter;

  // When the default status filter hides everything, fall back to "all statuses" once
  // before declaring the screen empty. Without this a tenant whose only configs are
  // disabled sees the connect prompt — with no filter left on screen to clear, its
  // disabled configs would be unreachable from the UI.
  const relaxedStatusRef = useRef(false);
  useEffect(() => {
    if (!hasLoaded || loading || relaxedStatusRef.current) {
      return;
    }
    if (totalCount === 0 && !selectedNameFilter && selectedStatusFilter) {
      relaxedStatusRef.current = true;
      setSelectedStatusFilter('');
      setCurrentPage(0);
    }
  }, [hasLoaded, loading, totalCount, selectedNameFilter, selectedStatusFilter]);

  const getMenuItems = (item) => {
    return hasWriteAccess()
      ? [
          {
            label: 'Settings',
            id: 'settings',
          },
          {
            label: 'Re-new Token',
            id: 'renew-token',
          },
          {
            label: item.status == 'disabled' ? 'Enable' : 'Disable',
            id: 'toggle-enabled',
          },
        ]
      : [];
  };

  const onMenuClick = (menuItem, data) => {
    if (menuItem.id === 'settings') {
      setAccountSettings(true);
      setSelectedAccountName(data.account_name);
      setAccountName(data.account_name);
      setSelectedAccountId(data.id);
      setAccountEnv(data.account_env || DEFAULT_ACCOUNT_ENV);
      setInitialAccountEnv(data.account_env || DEFAULT_ACCOUNT_ENV);
    } else if (menuItem.id === 'renew-token') {
      // The chart is read once the server config has loaded, so a click before it
      // arrives cannot hand out the public default on a self-hosted install.
      Promise.all([apiAccount.generateAgentToken(data.id), whenBrandingReady()]).then(([res, config]) => {
        if (res?.data?.data?.agents_create_token?.access_secret) {
          const { agentChart } = resolveInstallSources(config || {});
          setK8sCurlCommand(
            buildK8sTokenRenewCommand(res.data.data.agents_create_token.access_key, res.data.data.agents_create_token.access_secret, agentChart)
          );
        }
      });
    } else if (menuItem.id === 'toggle-enabled') {
      setUpdateAccountStatus({ name: data.account_name, id: data.id, status: data.status == 'disabled' ? 'active' : 'disabled' });
    }
  };

  const listK8sCloudAccount = (silent = false) => {
    const seq = ++listSeqRef.current;
    // A silent poll leaves the rendered table alone until its data lands —
    // clearing here would blank the table and flash the spinner every tick.
    if (!silent) {
      setLoading(true);
      setTableData([]);
      setCloudAccountAttributes({});
    }
    const accountAttr = {};
    apiKubernetes1
      .listAcc({
        nameSearch: selectedNameFilter || undefined,
        statusSearch: selectedStatusFilter || undefined,
        limit: recordsPerPage,
        offset: currentPage * recordsPerPage,
      })
      .then((res) => {
        if (seq !== listSeqRef.current) {
          return; // a newer fetch superseded this one
        }
        const cloudAccounts = res?.data?.data?.accounts_list?.rows || [];
        if (cloudAccounts && cloudAccounts.length > 0) {
          const data = cloudAccounts.map((item) => {
            accountAttr[item.id] = safeJSONParse(item.cloud_account_attrs) || [];
            const health = agentHealthRef.current[item.id];
            return [
              {
                drilldownQuery: { id: item.id },
                component: <Link href={`/kubernetes/details/${item.id}`}>{item.account_name}</Link>,
              },
              {
                component: <Label text={item.status} />,
              },
              connectionCell(health),
              {
                component: <AccountEnvText accountName={item.account_name} accountEnv={item.account_env} />,
              },
              {
                component: <Datetime value={item.created_at} />,
              },
              health?.last_connected_at ? { component: <Datetime value={health.last_connected_at} /> } : { text: '-' },
              {
                text: item?.created_by_name || '-',
              },
              {
                text: health?.k8s_version || '-',
              },
              {
                text: health?.version || '-',
              },
              {
                component: <ThreeDotsMenu sx={{ ...action.primary }} menuItems={getMenuItems(item)} data={item} onMenuClick={onMenuClick} />,
              },
            ];
          });
          setTableData(data);
        } else {
          setTableData([]);
        }
        setTotalCount(res?.data?.data?.accounts_aggregate?.rows?.[0]?.count || 0);
        setCloudAccountAttributes(accountAttr);
      })
      .finally(() => {
        // Only the newest request owns the spinner, otherwise a superseded
        // response could clear a spinner the live request still needs.
        if (seq === listSeqRef.current) {
          setLoading(false);
          setHasLoaded(true);
        }
      });
  };

  useEffect(() => {
    if (Object.keys(cloudAccountAttributes).length === 0) {
      return;
    }
    const cloudAccountIds = Object.keys(cloudAccountAttributes);
    const seq = ++healthSeqRef.current;
    apiKubernetes1.listK8sAccAgentHealth(cloudAccountIds).then((res) => {
      if (seq !== healthSeqRef.current) {
        return; // a newer health fetch superseded this one
      }
      const agents = res?.data?.data?.agent || [];
      const healthByAccountId = new Map(agents.map((item) => [item.cloud_account_id, item]));

      // Reconcile the cache against this response rather than merging into it:
      // an account whose agent is gone must drop back to '-', not keep serving
      // the last value we happened to see.
      cloudAccountIds.forEach((id) => {
        const health = healthByAccountId.get(id);
        if (health) {
          agentHealthRef.current[id] = health;
        } else {
          delete agentHealthRef.current[id];
        }
      });

      setTableData((prevData) =>
        prevData.map((itemData) => {
          const item = healthByAccountId.get(itemData[0].drilldownQuery.id);
          const updatedItemData = [...itemData];
          // Column indices below account for the Connection column at index 2
          // and the Environment column at index 3 (both after Status): Last
          // Connected At → 5, K8s Version → 7, Installed Agent Version → 8.
          updatedItemData[2] = connectionCell(item);
          updatedItemData[5] = item?.last_connected_at ? { component: <Datetime value={item.last_connected_at} /> } : { text: '-' };
          updatedItemData[7] = { text: item?.k8s_version || '-' };
          updatedItemData[8] = { text: item?.version || '-' };
          return updatedItemData;
        })
      );
    });
  }, [cloudAccountAttributes]);

  const fetchFeatureFlags = async (accountId) => {
    // Clear first, so neither a load in flight nor a failed load shows (or saves against) the previous account's flags.
    setSelectedFeatures([]);
    setInitialFeatures([]);
    try {
      const accountFeatureFlags = await fetchFeatureFlagsForAccount(accountId);
      const enabled = (accountFeatureFlags || []).filter((g) => g.status === 'enabled').map((g) => g.feature_id);
      setSelectedFeatures(enabled);
      setInitialFeatures(enabled); // <-- save original state
    } catch (error) {
      console.log('Failed to fetch Account Feature Flags', error);
      snackbar.error('Failed to fetch Account Feature Flags');
    }
  };

  useEffect(() => {
    if (accountSettings) {
      // Outside the attrs-present guard below, and assigned unconditionally: an account
      // with no attributes at all must show an empty mapper rather than the previously
      // selected account's values. safeJSONParse returns null for a missing attribute,
      // so that path yields the all-empty shape.
      const accountAttrs = cloudAccountAttributes[selectedAccountId] || [];
      setTraceSettings(traceLabelsToSettings(safeJSONParse(accountAttrs.find((l) => l.name === 'trace_labels')?.value)));
      // Assigned unconditionally, for the same reason as trace_labels above: an
      // account with no image_scan attribute must fall back to the defaults
      // rather than show the previously opened account's values.
      const imageScan = safeJSONParse(accountAttrs.find((l) => l.name === 'image_scan')?.value) || {};
      setImageScanEnabled(imageScan.enabled !== false);
      setImageScanExcludedNamespaces((imageScan.excluded_namespaces || []).join(', '));
      setEventAnalysisForm(parseEventAnalysisForm(accountAttrs.find((l) => l.name === EVENT_ANALYSIS_ATTR)?.value));
      setNudgebeeWorkloadsForm(parseNudgebeeWorkloadsForm(accountAttrs.find((l) => l.name === NUDGEBEE_WORKLOADS_ATTR)?.value));
      setCertificateExpiry(parseCertificateExpiry(accountAttrs.find((l) => l.name === CERTIFICATE_EXPIRY_ATTR)?.value));
      const storedMaxReplicas = accountAttrs.find((l) => l.name === MAX_REPLICAS_ATTR)?.value || '';
      setMaxReplicas(storedMaxReplicas);
      setInitialMaxReplicas(storedMaxReplicas);
      const abandonedResource = parseAbandonedResource(accountAttrs.find((l) => l.name === ABANDONED_RESOURCE_ATTR)?.value);
      setNetworkThreshold(abandonedResource.networkThreshold);
      setObservationDays(abandonedResource.observationDays);
      if (
        selectedAccountId in cloudAccountAttributes &&
        cloudAccountAttributes[selectedAccountId] &&
        cloudAccountAttributes[selectedAccountId].length > 0
      ) {
        const logLabels = cloudAccountAttributes[selectedAccountId].filter((l) => l.name == 'log_labels');
        if (logLabels && logLabels.length == 1) {
          const logLabelStr = logLabels[0].value;
          if (logLabelStr) {
            const logLabelValues = safeJSONParse(logLabelStr) || {};
            if (logLabelValues.pod) {
              setLogPodLabel(logLabelValues.pod);
            }
            if (logLabelValues.app) {
              setLogAppLabel(logLabelValues.app);
            }
            if (logLabelValues.namespace) {
              setLogNamespaceLabel(logLabelValues.namespace);
            }
          }
        }
      }
      apiKubernetes1.listAnomalyTemplate().then((res) => {
        const anomalyTemplates = res?.data?.data?.anomaly_template_list?.data || [];
        if (anomalyTemplates.length > 0) {
          setSelectedAnomalyConfigs(anomalyTemplates);
        }
      });
      fetchFeatureFlags(selectedAccountId);
    }
  }, [accountSettings, selectedAccountId]);

  // The agent's namespace is what the setting hides without being listed, so
  // the modal names it. Cleared first so another account's value never shows.
  useEffect(() => {
    setAgentNamespace('');
    if (!accountSettings || !selectedAccountId) {
      return;
    }
    let cancelled = false;
    getAgentInstallNamespace(selectedAccountId)
      .then((ns) => {
        if (!cancelled) {
          setAgentNamespace(ns);
        }
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [accountSettings, selectedAccountId]);

  useEffect(() => {
    const fetchFeatures = async () => {
      try {
        const features = await getFeatures();
        setFeatureOptions(features);
      } catch (error) {
        console.log('Failed to fetch available features', error);
        snackbar.error('Failed to fetch available features');
      }
    };
    fetchFeatures();
  }, []);

  const closeModal = () => {
    setOpenModal(false);
  };

  const handleCloseAccountSettings = () => {
    setAccountSettings(false);
    setLogAppLabel('');
    setLogNamespaceLabel('');
    setLogPodLabel('');
    setTraceSettings({ ...EMPTY_TRACE_LABEL_SETTINGS });
    setCertificateExpiry('');
    setMaxReplicas('');
    setInitialMaxReplicas('');
    setNetworkThreshold('');
    setObservationDays('');
    setAccountEnv(DEFAULT_ACCOUNT_ENV);
    setInitialAccountEnv(DEFAULT_ACCOUNT_ENV);
    setUpdating(false);
  };

  const styles = {
    label: {
      padding: `0px ${ds.space[1]}`,
      mb: ds.space[1],
      fontSize: ds.text.bodyLg,
      fontWeight: ds.weight.regular,
      color: ds.gray[700],
    },
    inputField: {
      fontSize: ds.text.bodyLg,
      '& .MuiOutlinedInput-root': {
        borderRadius: ds.radius.md,
        backgroundColor: ds.background[100],
        '&.Mui-focused fieldset': {
          borderColor: ds.blue[500],
        },
      },
      '& .MuiInputBase-input': {
        padding: `${ds.space[2]} ${ds.space[3]}`,
      },
    },
    errorText: {
      color: ds.red[500],
      fontSize: ds.text.small,
      fontWeight: ds.weight.medium,
      mt: ds.space[2],
    },
    requiredStar: {
      color: ds.red[500],
    },
  };

  const updateFeatureFlags = async () => {
    try {
      const added = selectedFeatures.filter((f) => !initialFeatures.includes(f));
      const removed = initialFeatures.filter((f) => !selectedFeatures.includes(f));

      const updatePayload = [
        ...added.map((f) => ({ feature_id: f, status: 'enabled', account_id: selectedAccountId })),
        ...removed.map((f) => ({ feature_id: f, status: 'disabled', account_id: selectedAccountId })),
      ];

      if (updatePayload.length > 0 && selectedAccountId) {
        const updateFeatureFlagResponse = await updateFeatureFlagForAccount(updatePayload);
        if (updateFeatureFlagResponse?.data?.errors) {
          snackbar.error(`Failed to save feature configuration - ${parseHttpResponseBodyMessage(updateFeatureFlagResponse.data)}`);
          return;
        }
        snackbar.success('Feature configuration saved.');
        fetchFeatureFlagsForAccount(selectedAccountId, true); // refresh cache
      }
    } catch (error) {
      console.log('error', error);
      snackbar.error('Failed to Update Account Feature Flags');
    }
  };

  const handleSubmitAccountSetting = async () => {
    const eventAnalysisValue = buildEventAnalysisValue(eventAnalysisForm);
    if (eventAnalysisValue.error) {
      snackbar.error(eventAnalysisValue.error);
      return;
    }
    const nudgebeeWorkloadsValue = buildNudgebeeWorkloadsValue(nudgebeeWorkloadsForm);
    if (nudgebeeWorkloadsValue.error) {
      snackbar.error(nudgebeeWorkloadsValue.error);
      return;
    }
    const maxReplicasValue = String(maxReplicas).trim();
    if (maxReplicasValue && !/^([1-9]\d{0,3}|10000)$/.test(maxReplicasValue)) {
      snackbar.error('Max replicas must be a whole number from 1 to 10000, or blank for no limit');
      return;
    }
    setUpdating(true);
    const data = [
      {
        name: 'log_labels',
        value: JSON.stringify({
          pod: logPodLabel,
          namespace: logNamespaceLabel,
          app: logAppLabel,
        }),
        cloud_account_id: selectedAccountId,
      },
      // Unconditional for the same reason as log_labels above: trace_labels has no
      // non-empty defaults, and gating the write would make clearing an override a no-op.
      {
        name: 'trace_labels',
        value: traceSettingsToLabelsValue(traceSettings),
        cloud_account_id: selectedAccountId,
      },
      // Also unconditional: re-enabling scanning or clearing the excluded list has
      // to overwrite the stored value, which a "only write when non-empty" guard
      // would skip.
      {
        name: 'image_scan',
        value: JSON.stringify({
          enabled: imageScanEnabled,
          excluded_namespaces: imageScanExcludedNamespaces
            .split(',')
            .map((ns) => ns.trim())
            .filter(Boolean),
        }),
        cloud_account_id: selectedAccountId,
      },
      // Unconditional, like image_scan: turning reuse back on or clearing a list
      // has to overwrite the stored value.
      {
        name: EVENT_ANALYSIS_ATTR,
        value: eventAnalysisValue.value,
        cloud_account_id: selectedAccountId,
      },
      // Unconditional, like image_scan: turning hiding back on or clearing the
      // list has to overwrite the stored value.
      {
        name: NUDGEBEE_WORKLOADS_ATTR,
        value: nudgebeeWorkloadsValue.value,
        cloud_account_id: selectedAccountId,
      },
      // Unconditional too: a blank field is saved as blank so the default applies again.
      {
        name: CERTIFICATE_EXPIRY_ATTR,
        value: buildCertificateExpiryValue(certificateExpiry),
        cloud_account_id: selectedAccountId,
      },
      {
        name: ABANDONED_RESOURCE_ATTR,
        value: buildAbandonedResourceValue({ networkThreshold, observationDays }),
        cloud_account_id: selectedAccountId,
      },
    ];
    try {
      const res = await apiAccount.insertAccAttr(data);

      if (res?.data?.errors?.length > 0) {
        snackbar.error('Failed to Update Account Attributes');
      } else {
        snackbar.success('Account Attributes Updated successfully');
      }
    } catch (error) {
      console.log(error);
      snackbar.error('Failed to Update Account Attributes');
    }

    // Written on its own and only when changed, unlike the unconditional batch above: it is a limit an
    // admin sets, and re-saving other settings must never rewrite it.
    if (maxReplicasValue !== initialMaxReplicas) {
      try {
        const res = await apiAccount.insertAccAttr([{ name: MAX_REPLICAS_ATTR, value: maxReplicasValue, cloud_account_id: selectedAccountId }]);
        if (res instanceof Error || res?.data?.errors?.length > 0) {
          snackbar.error('Failed to Update Max Replicas');
        } else {
          snackbar.success('Max Replicas Updated successfully');
        }
      } catch (error) {
        console.log(error);
        snackbar.error('Failed to Update Max Replicas');
      }
    }

    if (selectedAccountName !== accountName) {
      try {
        const res = await apiAccount.updateAccount({ id: selectedAccountId }, { account_name: accountName });

        if (res?.data?.errors?.length > 0) {
          snackbar.error('Failed to Update Account Name');
        } else {
          snackbar.success('Account Name Updated successfully');
        }
      } catch (error) {
        console.log('error', error);
        snackbar.error('Failed to Update Account Name');
      }
    }

    if (accountEnv !== initialAccountEnv) {
      try {
        const res = await apiAccount.updateAccount({ id: selectedAccountId }, { account_env: accountEnv });

        // updateAccount swallows failures and RETURNS the Error (resolves, not
        // rejects), so guard against an Error/absent-data shape here — otherwise
        // a failed update falls through to the success toast.
        if (res instanceof Error || !res?.data || res?.data?.errors?.length > 0) {
          const error = (res instanceof Error ? res.message : res?.data?.errors?.[0]?.message) || 'Failed to Update Environment';
          snackbar.error(error);
        } else {
          snackbar.success('Account Environment Updated successfully');
        }
      } catch (error) {
        console.log('error', error);
        snackbar.error('Failed to Update Environment');
      }
    }
    setUpdating(false);
    handleCloseAccountSettings();
    listK8sCloudAccount();
    updateFeatureFlags();
  };

  const handleUpdateAccountStatus = () => {
    setIsStatusUpdating(true);
    apiAccount
      .updateAccount(
        {
          id: updateAccountStatus.id,
        },
        {
          status: updateAccountStatus.status,
        }
      )
      .then((res) => {
        if (res?.data?.errors?.length > 0) {
          snackbar.error('Failed to Update Account');
        } else {
          snackbar.success('Account Updated successfully');
          listK8sCloudAccount();
          updateAllClusters(true);
        }
        setUpdateAccountStatus({});
      })
      .catch(() => {
        snackbar.error('Failed to Update Account');
      })
      .finally(() => {
        setIsStatusUpdating(false);
      });
  };

  const handleOnAccountCreate = () => {
    setSelectedNameFilter('');
    setSelectedStatusFilter('active');
    setCurrentPage(0);
    setRefreshKey((prev) => prev + 1);
  };

  const additionalShowcaseAgentUpdateCmd = () => {
    return (
      <Grid
        container
        borderRadius={ds.radius.lg}
        p={ds.space[4]}
        sx={{
          margin: `${ds.space[4]} 0 ${ds.space[6]} 0px`,
          display: 'flex',
          flexDirection: 'row',
          justifyContent: 'space-between',
          border: `1px solid ${ds.gray[300]}`,
        }}
      >
        <Grid
          item
          xs={11}
          sx={{
            overflowY: 'auto',
            maxHeight: ds.space.mul(1, 25),
          }}
        >
          <Typography sx={{ color: ds.gray[500], fontSize: ds.text.bodyLg }} variant='body1' id='k8sCurlCommand'>
            {k8sCurlCommand}
          </Typography>
        </Grid>
        <Grid item xs={1}>
          <CopyButton text={k8sCurlCommand} size='md' toastMessage='Command copied to clipboard' />
        </Grid>
      </Grid>
    );
  };

  const handleK8sAccountNameChange = (value) => {
    setAccountName(value);
  };

  const handleCheckBoxChange = (value) => {
    setSelectedFeatures((prev) => {
      if (prev.includes(value)) {
        return prev.filter((f) => f !== value);
      }
      return [...prev, value];
    });
  };

  return (
    <>
      <Modal
        width='md'
        open={accountSettings}
        handleClose={handleCloseAccountSettings}
        title={'Account Setting ' + '(' + selectedAccountName + ')'}
        loader={updating}
        actionButtons={
          <Box
            sx={{
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'flex-end',
              gap: ds.space[2],
              p: ds.space[1],
              button: {
                minWidth: ds.space.mul(1, 35),
              },
            }}
          >
            <DsButton tone='secondary' size='md' id='cancel' onClick={handleCloseAccountSettings} disabled={updating}>
              Cancel
            </DsButton>
            <DsButton id='add-selected-button' tone='primary' size='md' onClick={handleSubmitAccountSetting} loading={updating}>
              Submit
            </DsButton>
          </Box>
        }
      >
        <Box sx={{ padding: `${ds.space[3]} ${ds.space[5]} ${ds.space[3]} ${ds.space[5]}` }}>
          <Heading value='Account Name' borderWidth='md' />
          <Box display='grid' gridTemplateColumns='1fr 1fr' gap={ds.space[4]}>
            <Box display='flex' flexDirection='column'>
              <Input
                value={accountName}
                label='Account Name'
                placeholder='Account Name'
                onChange={(value) => handleK8sAccountNameChange(value)}
                disabled={!hasWriteAccess()}
              />
            </Box>
          </Box>

          <Box sx={{ mt: ds.space[4] }}>
            <Box sx={{ display: 'flex', alignItems: 'center' }}>
              <Heading value='Environment' borderWidth='md' />
              <Tooltip title={accountEnvTooltip()} placement='right'>
                <IconButton id='k8s-account-env-info-btn' size='small' sx={{ p: 0.5 }}>
                  <InfoOutlinedIcon fontSize='small' />
                </IconButton>
              </Tooltip>
            </Box>
            <AccountEnvToggle id='k8s-account-env' label='' value={accountEnv} onChange={setAccountEnv} disabled={updating || !hasWriteAccess()} />
          </Box>

          <Divider color={ds.background[200]} sx={{ marginTop: ds.space[5], marginBottom: ds.space[5] }} />

          <Heading value='Log Label Mapper' borderWidth='md' />
          <Box display='grid' gridTemplateColumns='1fr 1fr' gap={ds.space[4]}>
            <Box display='flex' flexDirection='column'>
              <Typography sx={styles.label}>Pod</Typography>
              <Input value={logPodLabel} placeholder='Log Pod label' onChange={(value) => setLogPodLabel(value)} />
            </Box>

            <Box display='flex' flexDirection='column'>
              <Typography sx={styles.label}>Namespace</Typography>
              <Input value={logNamespaceLabel} placeholder='Log Namespace label' onChange={(value) => setLogNamespaceLabel(value)} />
            </Box>

            <Box display='flex' flexDirection='column'>
              <Typography sx={styles.label}>App</Typography>
              <Input value={logAppLabel} placeholder='Log App label' onChange={(value) => setLogAppLabel(value)} />
            </Box>
          </Box>
          {/* The removed "Default query" box wrote a key nothing ever read (#37402). The working
              setting lives on the log integration, so point there instead of leaving a gap. */}
          <Typography sx={{ fontSize: ds.text.small, color: ds.gray[500], mt: ds.space[3] }}>
            Looking for filters applied to every log query? Those are configured on the log integration: Integrations &rarr; your log integration
            &rarr; Advanced Settings &rarr; Default Log Filters.
          </Typography>
          <Divider color={ds.background[200]} sx={{ marginTop: ds.space[5], marginBottom: ds.space[5] }} />

          {/* title={null} so this section carries the same accented <Heading> as the ones
              either side of it, instead of the shared component's plain heading. */}
          <Heading value='Trace Label Mapper' borderWidth='md' />
          <Box sx={{ mt: ds.space[4] }}>
            <TenantAccountCommonSettings
              title={null}
              idPrefix='trace-label'
              fields={TRACE_LABEL_FIELDS}
              advancedFields={TRACE_LABEL_ADVANCED_FIELDS}
              advancedLabel='advanced trace fields'
              settings={traceSettings}
              setSettings={setTraceSettings}
              disabled={!hasWriteAccess()}
            />
          </Box>
          <Divider color={ds.background[200]} sx={{ marginTop: ds.space[5], marginBottom: ds.space[5] }} />

          <Heading value='Certificate Expiry' borderWidth='md' />
          <Box display='grid' gridTemplateColumns='1fr 1fr' gap={ds.space[4]}>
            <Box display='flex' flexDirection='column'>
              <Typography sx={styles.label}>Certificate Expiry</Typography>
              <Input
                value={certificateExpiry}
                placeholder={`${DEFAULT_CERTIFICATE_EXPIRY_DAYS} (default)`}
                type='number'
                inputMode='numeric'
                onChange={(value) => setCertificateExpiry(value)}
                onKeyDown={(e) => {
                  if (e.key === '-') {
                    e.preventDefault();
                  }
                }}
              />
            </Box>
          </Box>

          <Divider color={ds.background[200]} sx={{ marginTop: ds.space[5], marginBottom: ds.space[5] }} />

          <Heading value='Replica Limit' borderWidth='md' />
          <Box display='grid' gridTemplateColumns='1fr 1fr' gap={ds.space[4]}>
            <Input
              id='max-replicas-input'
              value={maxReplicas}
              label='Max Replicas'
              help={`For now this applies to scaling asked for in chat${
                assistantName ? ` with ${toAssistantLabel(assistantName)}` : ''
              }: a scale above it is refused before approval is asked. Blank: no limit.`}
              placeholder='No limit'
              type='number'
              inputMode='numeric'
              onChange={(value) => setMaxReplicas(value)}
              onKeyDown={(e) => {
                if (e.key === '-' || e.key === '.') {
                  e.preventDefault();
                }
              }}
              disabled={!hasWriteAccess()}
            />
          </Box>

          <Divider color={ds.background[200]} sx={{ marginTop: ds.space[5], marginBottom: ds.space[5] }} />

          <Heading value='Abandoned App Configuration' borderWidth='md' />
          <Box display='grid' gridTemplateColumns='1fr 1fr' gap={ds.space[4]}>
            <Box display='flex' flexDirection='column'>
              <Typography sx={styles.label}>Network Threshold</Typography>
              <Input
                value={networkThreshold}
                placeholder={`${DEFAULT_NETWORK_THRESHOLD} (default)`}
                type='number'
                inputMode='numeric'
                onChange={(value) => setNetworkThreshold(value)}
                onKeyDown={(e) => {
                  if (e.key === '-') {
                    e.preventDefault();
                  }
                }}
              />
            </Box>
            <Box display='flex' flexDirection='column'>
              <Typography sx={styles.label}>Observation Days</Typography>
              <Input
                value={observationDays}
                placeholder={`${DEFAULT_OBSERVATION_DAYS} (default)`}
                type='number'
                inputMode='numeric'
                onChange={(value) => setObservationDays(value)}
                onKeyDown={(e) => {
                  if (e.key === '-') {
                    e.preventDefault();
                  }
                }}
              />
            </Box>
          </Box>

          <Divider color={ds.background[200]} sx={{ marginTop: ds.space[5], marginBottom: ds.space[5] }} />

          <Heading value='Image Vulnerability Scanning' borderWidth='md' />
          <Box display='flex' flexDirection='column' gap={ds.space[3]} sx={{ mt: ds.space[3] }}>
            <Checkbox
              size='sm'
              checked={imageScanEnabled}
              label='Scan running container images for vulnerabilities'
              onChange={(next) => setImageScanEnabled(next)}
              disabled={!hasWriteAccess()}
            />
            <Box display='flex' flexDirection='column'>
              <Input
                value={imageScanExcludedNamespaces}
                label='Excluded Namespaces'
                help='Comma-separated. Images running only in these namespaces are never scanned. kube-system and nudgebee-agent are always excluded.'
                placeholder='e.g. staging, sandbox'
                onChange={(value) => setImageScanExcludedNamespaces(value)}
                disabled={!imageScanEnabled || !hasWriteAccess()}
              />
            </Box>
          </Box>

          <Divider color={ds.background[200]} sx={{ marginTop: ds.space[5], marginBottom: ds.space[5] }} />

          <NudgebeeWorkloadsSettingsFields
            form={nudgebeeWorkloadsForm}
            onChange={setNudgebeeWorkloadsForm}
            agentNamespace={agentNamespace}
            disabled={!hasWriteAccess()}
          />

          <Divider color={ds.background[200]} sx={{ marginTop: ds.space[5], marginBottom: ds.space[5] }} />

          <Heading value='AI Event Analysis' borderWidth='md' />
          <Box sx={{ mt: ds.space[3] }}>
            <EventAnalysisSettingsFields form={eventAnalysisForm} onChange={setEventAnalysisForm} showNamespaces disabled={!hasWriteAccess()} />
          </Box>

          <Divider color={ds.background[200]} sx={{ marginTop: ds.space[5], marginBottom: ds.space[5] }} />

          {selectedAnomalyConfigs.length > 0 && <Heading value='Anomaly Configuration' borderWidth='md' />}
          {selectedAnomalyConfigs.length > 0
            ? selectedAnomalyConfigs.map((ac) => (
                <Box key={ac.title} display='flex' alignItems='center' gap={ds.space[4]} sx={{ mt: ds.space[4] }}>
                  <Box display='flex' flexDirection='column'>
                    <Typography sx={styles.label}>Type</Typography>
                    <Input value={String(ac.anomaly_type ?? '')} disabled onChange={() => {}} />
                  </Box>
                  <Box display='flex' flexDirection='column'>
                    <Typography sx={styles.label}>Operator</Typography>
                    <Input value={String(ac.change_operator ?? '')} disabled onChange={() => {}} />
                  </Box>
                  <Box display='flex' flexDirection='column'>
                    <Typography sx={styles.label}>Title</Typography>
                    <Input value={String(ac.title ?? '')} disabled onChange={() => {}} />
                  </Box>
                  <Box display='flex' flexDirection='column'>
                    <Typography sx={styles.label}>Buffer Percentage</Typography>
                    <Input value={String(ac.buffer_percentage * 100)} type='number' disabled onChange={() => {}} />
                  </Box>
                </Box>
              ))
            : null}
          <Divider color={ds.background[200]} sx={{ marginTop: ds.space[5], marginBottom: ds.space[5] }} />
          <Heading value='Feature Flag' borderWidth='md' />
          <Box
            display='grid'
            gridTemplateColumns='repeat(3, 1fr)'
            sx={{
              ml: ds.space[3],
              width: '100%',
              '& > *': {
                borderRight: `1px solid ${ds.gray[200]}`,
                borderBottom: `1px solid ${ds.gray[200]}`,
                padding: `${ds.space[3]} ${ds.space[4]}`,
                '&:nth-of-type(3n)': {
                  borderRight: 'none',
                },
                '&:nth-last-of-type(-n+3)': {
                  borderBottom: 'none',
                },
              },
            }}
          >
            {featureOptions?.map((f) => (
              <Checkbox
                key={f.value}
                size='sm'
                // selectedFeatures holds stored status='enabled'; a few flags store the opposite of their label (stored_value_inverted).
                checked={f.stored_value_inverted ? !selectedFeatures.includes(f.value) : selectedFeatures.includes(f.value)}
                label={f.description || f.value}
                onChange={() => handleCheckBoxChange(f.value)}
              />
            ))}
          </Box>
        </Box>
      </Modal>

      <Modal
        handleClose={isStatusUpdating ? () => {} : () => setUpdateAccountStatus({})}
        open={updateAccountStatus && Object.keys(updateAccountStatus).length > 0}
        title={
          <Typography component='h2' variant='h6' fontWeight={ds.weight.semibold}>
            {updateAccountStatus.status == 'active' ? 'Enable' : 'Disable'} Kubernetes Account
          </Typography>
        }
        width='md'
        loader={isStatusUpdating}
        actionButtons={
          <>
            <DsButton id='k8s-account-status-cancel-btn' tone='secondary' onClick={() => setUpdateAccountStatus({})} disabled={isStatusUpdating}>
              Cancel
            </DsButton>
            <DsButton
              tone={updateAccountStatus.status == 'active' ? 'primary' : 'danger'}
              loading={isStatusUpdating}
              onClick={handleUpdateAccountStatus}
            >
              Confirm
            </DsButton>
          </>
        }
      >
        {`Are you sure you want to ${updateAccountStatus.status == 'active' ? 'enable' : 'disable'} "${
          updateAccountStatus.name
        }" the configured Kubernetes Account?`}
      </Modal>
      <Modal
        handleClose={() => setK8sCurlCommand('')}
        title='Update the Agent'
        open={k8sCurlCommand && k8sCurlCommand.length > 0}
        width='md'
        isConfirmRequired={false}
      >
        {additionalShowcaseAgentUpdateCmd()}
      </Modal>
      <K8sAccountModal openModal={openModal} handleClose={closeModal} handleOnAccountCreate={handleOnAccountCreate} />
      <ListingLayout id='k8s-integrations'>
        <ListingLayout.Header
          icon={<CloudProviderIcon cloud_provider='K8S' width={ds.space[5]} height={ds.space[5]} />}
          title='Kubernetes'
          description={getIntegrationDescription('K8S')}
          actions={
            canManage('integrations', 'Write') ? (
              <Box sx={{ display: 'flex', alignItems: 'center', gap: 1 }}>
                <TourLauncher tourId='connect-cluster' label='How to connect a cluster' />
                {hasLoaded && totalCount > 0 && (
                  <DsButton
                    id='add-k8s-account'
                    tone='primary'
                    size='md'
                    icon={<AddIcon sx={{ fontSize: 18 }} />}
                    onClick={() => setOpenModal(true)}
                    aria-label='Add K8s Account'
                  >
                    Add K8s Account
                  </DsButton>
                )}
              </Box>
            ) : undefined
          }
        />
        {showConnectPrompt ? (
          <ListingLayout.Body padding={ds.space[5]}>
            <EmptyState
              id='k8s-no-accounts'
              icon={<LinkOutlinedIcon sx={{ fontSize: 20 }} />}
              title='No Kubernetes clusters connected'
              description={getIntegrationDescription('K8S')}
              action={
                canManage('integrations', 'Write')
                  ? { id: 'add-k8s-account', label: 'Add K8s Account', onClick: () => setOpenModal(true), icon: <AddIcon sx={{ fontSize: 16 }} /> }
                  : undefined
              }
            />
          </ListingLayout.Body>
        ) : (
          <>
            <ListingLayout.Toolbar actions={<RefreshButton id={'k8s-accounts-refresh'} onRefresh={() => listK8sCloudAccount()} loading={loading} />}>
              <FilterDropdown
                id='k8s-status-filter'
                label='Status'
                options={statusOptions}
                value={statusOptions.find((o) => o.value === selectedStatusFilter) ?? null}
                onSelect={(_e, item) => handleStatusFilterChange({ target: { value: item?.value || '' } })}
              />
              <SearchInput
                id='k8s-name-search'
                value={nameInput}
                onChange={(next) => {
                  setNameInput((prev) => {
                    if (prev.trim() !== '' && next.trim() === '') {
                      setSelectedNameFilter('');
                      setCurrentPage(0);
                    }
                    return next;
                  });
                }}
                onEnterPress={() => {
                  setSelectedNameFilter(nameInput);
                  setCurrentPage(0);
                }}
                onClear={() => {
                  setNameInput('');
                  setSelectedNameFilter('');
                  setCurrentPage(0);
                }}
                label='Enter Name'
              />
            </ListingLayout.Toolbar>
            <ListingLayout.Body>
              <CustomTable
                stickyColumnIndex={'9'}
                loading={loading}
                tableData={tableData}
                headers={headers}
                totalRows={totalCount || tableData.length}
                rowsPerPage={recordsPerPage}
                pageNumber={currentPage + 1}
                onPageChange={onPageChange}
              />
            </ListingLayout.Body>
          </>
        )}
      </ListingLayout>
    </>
  );
};

export default K8sIntegrationTile;
