import { Box, Grid, Typography, Stack } from '@mui/material';
import { Banner } from '@ui/Banner';
import { Input } from '@ui/Input';
import { ToggleGroup } from '@ui/ToggleGroup';
import { getBrandTitle } from '@hooks/useTenantBranding';
import { ContentCopy, Visibility, VisibilityOff } from '@mui/icons-material';
import React, { useEffect, useState, useCallback, useMemo, useRef } from 'react';
import apiAccount from '@api1/account';
import apiIntegrations from '@api1/integrations';
import { Modal } from '@ui/Modal';
import { isK8sAccountNameValid, parseAwsRegions, safeJSONParse, toKebabCase } from 'src/utils/common';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import CustomTable from '@shared/tables/CustomTable';
import Datetime from '@shared/format/Datetime';
import Text from '@shared/format/Text';
import { Label } from '@ui/Label';
import Tooltip from '@ui/Tooltip';
import { eventBridgeStatus, newestTimestamp } from '@lib/eventBridgeStatus';
import { stackRemovedReason } from '@lib/awsStackStatus';
import { accountConnectionStatus } from '@lib/accountConnectionStatus';
import { hasWriteAccess, canManage } from '@lib/auth';
import { ListingLayout } from '@ui/ListingLayout';
import FilterDropdown from '@ui/FilterDropdown';
import SearchInput from '@ui/SearchInput';
import { Button as DsButton } from '@ui/Button';
import ThreeDotsMenu from '@ui/ThreeDotsMenu';
import { toast as snackbar } from '@ui/Toast';
import { action } from 'src/utils/actionStyles';
import { ds } from 'src/utils/colors';
import { useUpdateAllClusterOption } from '@shared/layout/UpdateDataContext';
import apiKubernetes1 from '@api1/kubernetes1';
import apiUser from '@api1/user';
import MarkDowns from '@shared/viewers/MarkDowns';
import CfUpdateModal from './CfUpdateModal';
import EnableGcpWebhookModal from './EnableGcpWebhookModal';
import EventAnalysisSettingsFields from '@components/accounts/EventAnalysisSettingsFields';
import {
  DEFAULT_EVENT_ANALYSIS_FORM,
  buildEventAnalysisValue,
  getEventAnalysisForm,
  saveEventAnalysisValue,
} from '@api1/account/eventAnalysisSettings';
import AccountEnvToggle, { DEFAULT_ACCOUNT_ENV } from '@shared/forms/AccountEnvToggle';
import AccountEnvText from '@shared/format/AccountEnvText';
import { getIntegrationDescription } from '@lib/integrationDescriptions';
import { EmptyState } from '@ui/EmptyState';
import AddIcon from '@mui/icons-material/Add';
import LinkOutlinedIcon from '@mui/icons-material/LinkOutlined';
import RefreshButton from '@shared/buttons/RefreshButton';

const EVENTGRID_INSTRUCTIONS = `### Enable Real-Time Resource Events
  ### Step 1. Copy the values below
  ### Step 2. Click "Deploy via Azure Portal"
   - It will open the ARM template deployment page in Azure Portal.
   - Paste the copied **Account Token** into the **NudgebeeExternalId** field.
   - Paste the copied **Webhook URL** into the **NudgebeeWebhookUrl** field.
   - **Already have an Event Grid System Topic?** If your subscription already has one with **Source** = your subscription ID (topic type \`Microsoft.Resources.Subscriptions\`), enter its name in the **existingSystemTopicName** field. Find it via **Azure Portal → Event Grid → System Topics** (look for the one whose Source matches \`/subscriptions/<your-subscription-id>\`), or run: \`az eventgrid system-topic list --subscription <your-subscription-id> --query "[?contains(source, '/subscriptions/')].{Name:name, Source:source, ResourceGroup:resourceGroup}" -o table\`. If the topic is in a different resource group, also fill in **existingSystemTopicResourceGroup**.
   - Click **Review + create** then **Create**.
  ### Step 3. Done!
   - Once deployed, resource changes (VM start/stop, SQL operations, etc.) will be synced in real-time.`;

const EVENTBRIDGE_INSTRUCTIONS = `### Enable Real-Time Resource Events
  ### Step 1. Copy the Account Token below
  ### Step 2. Click "Deploy via AWS Console"
   - It will open the CloudFormation quick-create page in AWS Console.
   - The **NudgebeeExternalId** parameter will be pre-filled.
   - Review the stack details and click **Create stack**.
  ### Step 3. Done!
   - Once deployed, resource changes (EC2 state changes, RDS events, ECS/Lambda updates, CloudWatch alarms) will be synced in real-time.
   - The stack automatically covers all enabled AWS regions.`;

const TABLE_HEADERS = [
  { name: 'Name', width: '18%' },
  { name: 'Created At', width: '10%' },
  { name: 'Created By', width: '10%' },
  { name: 'Account Number', width: '15%' },
  { name: 'Status', width: '9%' },
  { name: 'Connection', width: '12%' },
  { name: 'Environment', width: '11%' },
  { name: 'Real-Time Events', width: '10%' },
  { name: '', width: '5%' },
];

// The status each page opens on; relaxed to "all" once if it returns nothing.
const DEFAULT_STATUS_FILTER = 'active';

// The Status cell: a plain status label, unless the collector disabled the
// account because its CloudFormation stack was deleted or rolled back.
const renderStatus = (item) => {
  const agents = typeof item.agents === 'string' ? safeJSONParse(item.agents) : item.agents;
  for (const agent of Array.isArray(agents) ? agents : []) {
    const cs = typeof agent.connection_status === 'string' ? safeJSONParse(agent.connection_status) : agent.connection_status;
    const reason = stackRemovedReason(item.status, cs?.cf_stack);
    if (reason) {
      return (
        <Tooltip title={reason}>
          <span>
            <Label text='stack removed' tone='warning' />
          </span>
        </Tooltip>
      );
    }
  }
  return <Label text={item.status || '-'} />;
};

// The Connection cell: whether Nudgebee can still reach the account. The Status
// cell is the user's enable switch, so it reads "active" for an account whose
// credentials the provider has rejected (#44702). '-' until an agent reports.
const renderConnection = (item) => {
  const status = accountConnectionStatus(item.agents);
  if (!status) {
    return <Text value='-' />;
  }
  return (
    <Tooltip title={status.tooltip}>
      <span>
        <Label text={status.text} tone={status.tone} />
      </span>
    </Tooltip>
  );
};

// Per-provider wording for the Rotate credential modal. A credential belongs to
// an identity (Azure app registration, GCP service account, AWS role or access
// key) and is rotated on every account that uses it.
const ROTATE_COPY = {
  Azure: {
    title: 'Rotate Client Secret',
    label: 'Client secret',
    identity: 'this app registration',
    validated: () => 'Secret authenticated with Azure.',
    invalid: 'The new secret could not be validated with Azure.',
    info: 'The new secret replaces the old one on every Azure account connected with this app registration (same tenant and client ID), and syncing restarts straight away. Account history is kept.',
  },
  GCP: {
    title: 'Rotate Service Account Key',
    label: 'Service account key',
    identity: 'this service account',
    validated: (email) => `Key for ${email} authenticated with GCP.`,
    invalid: 'The new key could not be validated with GCP.',
    info: 'The new key replaces the old one on every GCP account that uses this service account, and syncing restarts straight away. Account history is kept. The key must be for the same service account the account was connected with.',
  },
  AWS: {
    title: 'Update AWS Credentials',
    label: 'AWS credentials',
    identity: 'these credentials',
    validated: (message) => message,
    invalid: 'The new credentials could not be validated with AWS.',
    info: 'Use the type the account was connected with: a new role ARN for an IAM role, or a new key pair for access keys. The credentials must belong to this AWS account. Every account using the same role or access key is updated, and syncing restarts straight away. Account history is kept.',
  },
};

const AWS_ROTATE_MODES = [
  { value: 'role', label: 'IAM role' },
  { value: 'keys', label: 'Access keys' },
];

// parseGcpKey returns the service-account key's client_email, or an error
// message for a paste that isn't a complete service-account key.
const parseGcpKey = (value) => {
  try {
    const parsed = JSON.parse(value);
    if (parsed.type !== 'service_account') {
      return { error: 'This is not a service-account key. Paste the whole JSON key file.' };
    }
    if (!parsed.project_id || !parsed.private_key || !parsed.client_email) {
      return { error: 'The key is missing project_id, private_key or client_email.' };
    }
    return { email: parsed.client_email };
  } catch {
    return { error: 'Invalid JSON. Paste the whole service-account key file.' };
  }
};

const CloudAccountTile = ({ cloudProvider, title, AddAccountModalComponent, addAccountButtonText, AddOrgModalComponent, addOrgButtonText }) => {
  const [loading, setLoading] = useState(false);
  const [rawAccounts, setRawAccounts] = useState([]);
  const [openAddModal, setOpenAddModal] = useState(false);
  const [openOrgModal, setOpenOrgModal] = useState(false);
  const [updateAccountStatus, setUpdateAccountStatus] = useState({});
  const [isStatusUpdating, setIsStatusUpdating] = useState(false);
  const [renameModalOpen, setRenameModalOpen] = useState(false);
  const [selectedAccount, setSelectedAccount] = useState(null);
  const [newAccountName, setNewAccountName] = useState('');
  const [renameLoading, setRenameLoading] = useState(false);
  const [renameError, setRenameError] = useState('');
  const [envModalOpen, setEnvModalOpen] = useState(false);
  const [newAccountEnv, setNewAccountEnv] = useState(DEFAULT_ACCOUNT_ENV);
  const [envLoading, setEnvLoading] = useState(false);
  const updateAllClusters = useUpdateAllClusterOption();
  const [currentPage, setCurrentPage] = useState(0);
  const [recordsPerPage, setRecordsPerPage] = useState(apiUser.getUserPreferencesTablePageSize());
  const [totalCount, setTotalCount] = useState(0);
  const [nameInput, setNameInput] = useState('');
  const [selectedNameFilter, setSelectedNameFilter] = useState('');
  const [selectedStatusFilter, setSelectedStatusFilter] = useState(DEFAULT_STATUS_FILTER);
  // Which provider the rows in state belong to. Tagged rather than a plain "have I
  // loaded" boolean because this component is reused across providers without
  // remounting — the account-form switch returns the same element type — so an
  // untagged flag stays true through the swap and paints the previous provider's
  // emptiness under the new provider's name.
  const [loadedFor, setLoadedFor] = useState(null);
  const hasLoaded = loadedFor === cloudProvider;
  const [refreshKey, setRefreshKey] = useState(0);
  const [eventGridModalOpen, setEventGridModalOpen] = useState(false);
  const [eventGridLoading, setEventGridLoading] = useState(false);
  const [eventGridData, setEventGridData] = useState(null);
  const [eventBridgeModalOpen, setEventBridgeModalOpen] = useState(false);
  const [eventBridgeLoading, setEventBridgeLoading] = useState(false);
  const [eventBridgeData, setEventBridgeData] = useState(null);
  const [billingModalOpen, setBillingModalOpen] = useState(false);
  const [billingProjectId, setBillingProjectId] = useState('');
  const [curReportName, setCurReportName] = useState('');
  const [curS3Bucket, setCurS3Bucket] = useState('');
  const [billingDatasetName, setBillingDatasetName] = useState('');
  const [billingTableName, setBillingTableName] = useState('');
  const [billingLoading, setBillingLoading] = useState(false);
  const [billingValidationResult, setBillingValidationResult] = useState(null);
  const [isValidatingBilling, setIsValidatingBilling] = useState(false);
  const [regionsModalOpen, setRegionsModalOpen] = useState(false);
  const [regionsInput, setRegionsInput] = useState('');
  const [savedRegions, setSavedRegions] = useState('');
  const [regionsLoading, setRegionsLoading] = useState(false);
  const [cfUpdateModalOpen, setCfUpdateModalOpen] = useState(false);
  const [cfUpdateAccountId, setCfUpdateAccountId] = useState(null);
  const [webhookModalOpen, setWebhookModalOpen] = useState(false);
  const [webhookModalAccount, setWebhookModalAccount] = useState(null);
  // AI event analysis settings modal: the account it's open for, or null.
  const [eventAnalysisAccount, setEventAnalysisAccount] = useState(null);
  const [eventAnalysisForm, setEventAnalysisForm] = useState(DEFAULT_EVENT_ANALYSIS_FORM);
  const [eventAnalysisLoading, setEventAnalysisLoading] = useState(false);
  const [webhookAccountIds, setWebhookAccountIds] = useState(new Set());
  // Rotate credential (Azure client secret, GCP service-account key, AWS role or
  // access keys): replace it in place. rotateSecret holds the Azure secret, the
  // GCP key JSON, or the AWS secret access key.
  const [rotateModalOpen, setRotateModalOpen] = useState(false);
  const [rotateSecret, setRotateSecret] = useState('');
  const [rotateAwsMode, setRotateAwsMode] = useState('role');
  const [rotateRoleArn, setRotateRoleArn] = useState('');
  const [rotateAccessKey, setRotateAccessKey] = useState('');
  const [showRotateSecret, setShowRotateSecret] = useState(false);
  const [rotateLoading, setRotateLoading] = useState(false);
  const [rotateValidationResult, setRotateValidationResult] = useState(null);
  const [isValidatingRotate, setIsValidatingRotate] = useState(false);
  const [existedIntegrations, setExistedIntegrations] = useState({});
  const [enabledWebhookIntegrations, setEnabledWebhookIntegrations] = useState([]);

  const fetchWebhookStatus = useCallback(() => {
    if (cloudProvider !== 'GCP' && cloudProvider !== 'Azure') {
      return;
    }
    const integrationTypes = cloudProvider === 'GCP' ? 'gcp_monitoring_webhook' : cloudProvider === 'Azure' ? 'azure_monitor_webhook' : null;
    if (!integrationTypes) {
      return;
    }
    apiIntegrations
      .listIntegrations({ type: integrationTypes, limit: 1000, offset: 0 })
      .then((res) => {
        const integrations = res?.data?.data?.integrations_list?.rows || [];
        const accountIds = new Set();
        const integrationMap = {};
        const enabled = [];
        for (const integration of integrations) {
          if (integration.status === 'enabled') {
            const rawAccounts = integration.integrations_cloud_accounts;
            const cloudAccounts = Array.isArray(rawAccounts) ? rawAccounts : safeJSONParse(rawAccounts) || [];
            const mappedIds = cloudAccounts.map((ca) => ca.cloud_account_id).filter(Boolean);
            enabled.push({ id: integration.id, name: integration.name, accountIds: mappedIds });
            for (const ca of cloudAccounts) {
              if (ca.cloud_account_id && !integrationMap[String(ca.cloud_account_id)]) {
                accountIds.add(ca.cloud_account_id);
                integrationMap[String(ca.cloud_account_id)] = {
                  id: integration.id,
                  integration_config_name: integration.name,
                  accountIds: mappedIds,
                };
              }
            }
          }
        }
        setWebhookAccountIds(accountIds);
        setExistedIntegrations(integrationMap);
        setEnabledWebhookIntegrations(enabled);
      })
      .catch((err) => {
        console.error('Failed to fetch webhook status:', err);
      });
  }, [cloudProvider]);

  useEffect(() => {
    fetchWebhookStatus();
  }, [fetchWebhookStatus]);

  const onPageChange = (page, limit) => {
    setCurrentPage(page - 1);
    setRecordsPerPage(limit);
  };

  // Swap the filter bar + table for a "connect your first account" prompt only when the
  // list is empty with the filters untouched. A zero-row result the user filtered their
  // way into keeps the toolbar, otherwise clearing that filter is unreachable. Known
  // edge: status defaults to Active, so a tenant whose only accounts are disabled sees
  // this prompt too.
  const showConnectPrompt = hasLoaded && !loading && totalCount === 0 && !selectedNameFilter && !selectedStatusFilter;

  // When the default status filter hides everything, fall back to "all statuses" once
  // before declaring the screen empty. Without this a tenant whose only accounts are
  // disabled sees the connect prompt — with no filter left on screen to clear, those
  // accounts would be unreachable from the UI.
  // Tagged for the same reason as `loadedFor`: a plain boolean would stay true
  // after a swap and skip this fallback for every later provider in the session.
  const relaxedFor = useRef(null);
  useEffect(() => {
    if (!hasLoaded || loading || relaxedFor.current === cloudProvider) {
      return;
    }
    if (totalCount === 0 && !selectedNameFilter && selectedStatusFilter) {
      relaxedFor.current = cloudProvider;
      setSelectedStatusFilter('');
      setCurrentPage(0);
    }
  }, [hasLoaded, loading, totalCount, selectedNameFilter, selectedStatusFilter, cloudProvider]);

  const statusOptions = [
    { label: 'Active', value: 'active' },
    { label: 'Disabled', value: 'disabled' },
  ];

  const handleStatusFilterChange = (e) => {
    setSelectedStatusFilter(e.target.value);
    setCurrentPage(0);
  };

  // Orphaned-name recovery: GCP webhook integrations may exist with one of
  // two naming patterns — `GCP Monitoring - <account_id>` (current, immutable)
  // or `GCP Monitoring - <account_name>` (legacy, drifts on rename). If the
  // integrations_cloud_accounts mapping is dropped (account recreated, partial
  // onboarding, manual cleanup) but the integration row survives, the menu
  // would show "Enable" and a re-enable attempt would hit a duplicate-name
  // conflict. Match either pattern here so the menu shows "Manage", the
  // indicator shows active, and the modal opens straight to the success view.
  const orphanedNameIntegrations = useMemo(() => {
    if (cloudProvider !== 'GCP') {
      return {};
    }
    const result = {};
    for (const acc of rawAccounts) {
      if (!acc?.id) {
        continue;
      }
      if (existedIntegrations[String(acc.id)]) {
        continue;
      }
      const idKeyedName = `GCP Monitoring - ${acc.id}`;
      const legacyName = acc.account_name ? `GCP Monitoring - ${acc.account_name}` : null;
      const match = enabledWebhookIntegrations.find((i) => i.name === idKeyedName || (legacyName && i.name === legacyName));
      if (match) {
        result[String(acc.id)] = {
          id: match.id,
          integration_config_name: match.name,
          accountIds: Array.from(new Set([...match.accountIds, acc.id])),
        };
      }
    }
    return result;
  }, [rawAccounts, cloudProvider, enabledWebhookIntegrations, existedIntegrations]);

  const allExistedIntegrations = useMemo(
    () => ({ ...existedIntegrations, ...orphanedNameIntegrations }),
    [existedIntegrations, orphanedNameIntegrations]
  );

  const allWebhookAccountIds = useMemo(() => {
    const merged = new Set(webhookAccountIds);
    for (const accId of Object.keys(orphanedNameIntegrations)) {
      merged.add(accId);
    }
    return merged;
  }, [webhookAccountIds, orphanedNameIntegrations]);

  const realtimeEventAccountIds = useMemo(() => {
    const ids = new Set(allWebhookAccountIds);
    if (cloudProvider === 'AWS') {
      for (const account of rawAccounts) {
        const agents = typeof account.agents === 'string' ? safeJSONParse(account.agents) : account.agents;
        if (Array.isArray(agents)) {
          for (const agent of agents) {
            const cs = typeof agent.connection_status === 'string' ? safeJSONParse(agent.connection_status) : agent.connection_status;
            // connected_at is stamped when the user clicks "Connect EventBridge";
            // last_event_at is stamped on every received event. Either one makes
            // the menu offer "Manage EventBridge". What the Real-Time Events
            // column says is decided by eventBridgeStatus, which treats only a
            // received event as proof the feed works.
            if (cs?.eventbridge?.last_event_at || cs?.eventbridge?.connected_at) {
              ids.add(account.id);
            }
          }
        }
      }
    }
    return ids;
  }, [allWebhookAccountIds, rawAccounts, cloudProvider]);

  const eventBridgeStatusByAccount = useMemo(() => {
    const byAccount = new Map();
    if (cloudProvider !== 'AWS') {
      return byAccount;
    }
    const now = Date.now();
    for (const account of rawAccounts) {
      const agents = typeof account.agents === 'string' ? safeJSONParse(account.agents) : account.agents;
      if (!Array.isArray(agents)) continue;
      // An account can have more than one agent row; the feed is as alive as
      // its most recent event on any of them.
      const merged = {};
      for (const agent of agents) {
        const cs = typeof agent.connection_status === 'string' ? safeJSONParse(agent.connection_status) : agent.connection_status;
        merged.last_event_at = newestTimestamp(merged.last_event_at, cs?.eventbridge?.last_event_at);
        merged.connected_at = newestTimestamp(merged.connected_at, cs?.eventbridge?.connected_at);
      }
      const status = eventBridgeStatus(merged, now);
      if (status) {
        byAccount.set(account.id, status);
      }
    }
    return byAccount;
  }, [rawAccounts, cloudProvider]);

  const renderRealtimeEvents = useCallback(
    (item) => {
      if (cloudProvider === 'AWS') {
        const status = eventBridgeStatusByAccount.get(item.id);
        if (!status) {
          return <Text value='-' />;
        }
        return (
          <Tooltip title={status.tooltip}>
            <span>
              <Label text={status.text} tone={status.tone} />
            </span>
          </Tooltip>
        );
      }
      return realtimeEventAccountIds.has(item.id) ? <Label text='active' /> : <Text value='-' />;
    },
    [cloudProvider, eventBridgeStatusByAccount, realtimeEventAccountIds]
  );

  const getMenuItems = (item) => {
    if (!hasWriteAccess()) {
      return [];
    }
    const items = [
      {
        label: 'Rename Account Name',
        id: 'rename-account',
      },
      {
        label: item.status == 'disabled' ? 'Enable' : 'Disable',
        id: 'toggle-enabled',
      },
      {
        label: 'Change Environment',
        id: 7,
      },
      {
        label: 'AI Event Analysis Settings',
        id: 'event-analysis-settings',
      },
    ];
    if (cloudProvider === 'Azure') {
      items.push({
        label: realtimeEventAccountIds.has(item.id) ? 'Manage Event Grid' : 'Connect Event Grid',
        id: 'event-grid',
      });
      items.push({
        label: 'Rotate Client Secret',
        id: 'rotate-secret',
      });
    }
    if (cloudProvider === 'AWS') {
      items.push({
        label: realtimeEventAccountIds.has(item.id) ? 'Manage EventBridge' : 'Connect EventBridge',
        id: 'eventbridge',
      });
    }
    if (cloudProvider === 'GCP') {
      items.push({
        label: 'Edit Billing Config',
        id: 'billing-config',
      });
      items.push({
        label: realtimeEventAccountIds.has(item.id) ? 'Manage Real-Time Alerts' : 'Enable Real-Time Alerts',
        id: 'real-time-alerts',
      });
      items.push({
        label: 'Rotate Service Account Key',
        id: 'rotate-secret',
      });
    }
    if (cloudProvider === 'AWS') {
      items.push({
        label: 'Edit Billing Config',
        id: 'billing-config',
      });
      items.push({
        label: 'Edit AWS Regions',
        id: 'aws-regions',
      });
      items.push({
        label: 'Update Permissions',
        id: 'update-permissions',
      });
      items.push({
        label: 'Update Credentials',
        id: 'rotate-secret',
      });
    }
    return items;
  };

  const onMenuClick = (menuItem, data) => {
    if (menuItem.id === 'rename-account') {
      setSelectedAccount(data);
      setNewAccountName(data.account_name);
      setRenameModalOpen(true);
      setRenameError('');
    } else if (menuItem.id === 'toggle-enabled') {
      setUpdateAccountStatus({ name: data.account_name, id: data.id, status: data.status == 'disabled' ? 'active' : 'disabled' });
    } else if (menuItem.id === 'event-grid') {
      handleOpenEventGridModal(data);
    } else if (menuItem.id === 'eventbridge') {
      handleOpenEventBridgeModal(data);
    } else if (menuItem.id === 'billing-config') {
      setSelectedAccount(data);
      let accountData = data.data || {};
      if (typeof accountData === 'string') {
        try {
          accountData = JSON.parse(accountData);
        } catch {
          accountData = {};
        }
      }
      if (cloudProvider === 'AWS') {
        setCurReportName(accountData.cost_report_name || '');
        setCurS3Bucket(accountData.cost_report_s3_bucket || '');
      } else {
        const billing = accountData.billing_data || {};
        setBillingProjectId(billing.billing_project_id || '');
        setBillingDatasetName(billing.dataset_name || '');
        setBillingTableName(billing.table_name || '');
      }
      setBillingValidationResult(null);
      setBillingModalOpen(true);
    } else if (menuItem.id === 'aws-regions') {
      setSelectedAccount(data);
      const accountData = (typeof data.data === 'string' ? safeJSONParse(data.data) : data.data) || {};
      const current = Array.isArray(accountData.regions) ? accountData.regions.join(', ') : '';
      setSavedRegions(current);
      setRegionsInput(current);
      setRegionsModalOpen(true);
    } else if (menuItem.id === 'rotate-secret') {
      setSelectedAccount(data);
      setRotateSecret('');
      setRotateAwsMode('role');
      setRotateRoleArn('');
      setRotateAccessKey('');
      setShowRotateSecret(false);
      setRotateValidationResult(null);
      setRotateModalOpen(true);
    } else if (menuItem.id === 'real-time-alerts') {
      setWebhookModalAccount(data);
      setWebhookModalOpen(true);
    } else if (menuItem.id === 'event-analysis-settings') {
      openEventAnalysisModal(data);
    } else if (menuItem.id === 'update-permissions') {
      handleUpdatePermissions(data);
    } else if (menuItem.id === 7) {
      setSelectedAccount(data);
      setNewAccountEnv(data.account_env || DEFAULT_ACCOUNT_ENV);
      setEnvModalOpen(true);
    }
  };

  const tableData = useMemo(
    () =>
      rawAccounts.map((item) => [
        { component: <Text value={item.account_name} /> },
        { component: <Datetime value={item.created_at} /> },
        { component: <Text value={item?.created_by_name || '-'} /> },
        { component: <Text value={item.account_number || '-'} /> },
        { component: renderStatus(item) },
        { component: renderConnection(item) },
        { component: <AccountEnvText accountName={item.account_name} accountEnv={item.account_env} /> },
        { component: renderRealtimeEvents(item) },
        { component: <ThreeDotsMenu sx={{ ...action.primary }} menuItems={getMenuItems(item)} data={item} onMenuClick={onMenuClick} /> },
      ]),
    [rawAccounts, renderRealtimeEvents, getMenuItems, onMenuClick]
  );

  const handleUpdatePermissions = (account) => {
    setCfUpdateAccountId(account.id);
    setCfUpdateModalOpen(true);
  };

  const openEventAnalysisModal = async (account) => {
    setEventAnalysisAccount(account);
    setEventAnalysisForm(DEFAULT_EVENT_ANALYSIS_FORM);
    setEventAnalysisLoading(true);
    try {
      setEventAnalysisForm(await getEventAnalysisForm(account.id));
    } catch (error) {
      snackbar.error(error.message);
      setEventAnalysisAccount(null);
    } finally {
      setEventAnalysisLoading(false);
    }
  };

  const closeEventAnalysisModal = () => setEventAnalysisAccount(null);

  const handleEventAnalysisSave = async () => {
    const built = buildEventAnalysisValue(eventAnalysisForm);
    if (built.error) {
      snackbar.error(built.error);
      return;
    }
    setEventAnalysisLoading(true);
    try {
      await saveEventAnalysisValue(eventAnalysisAccount.id, built.value);
      snackbar.success('AI event analysis settings saved');
      closeEventAnalysisModal();
    } catch (error) {
      snackbar.error(error.message);
    } finally {
      setEventAnalysisLoading(false);
    }
  };

  const handleOpenEventGridModal = (account) => {
    setEventGridModalOpen(true);
    setEventGridLoading(true);
    apiKubernetes1
      .getAzureARMTemplateURL(account.id)
      .then((res) => {
        const data = res?.data?.data?.azure_get_onboard_eventgrid_url;
        if (data?.url) {
          setEventGridData(data);
        } else {
          snackbar.error('Event Grid configuration is not available.');
          setEventGridModalOpen(false);
        }
      })
      .catch((error) => {
        console.error('Failed to fetch ARM template URL:', error);
        snackbar.error('Failed to fetch Event Grid setup details.');
        setEventGridModalOpen(false);
      })
      .finally(() => {
        setEventGridLoading(false);
      });
  };

  const closeEventGridModal = () => {
    setEventGridModalOpen(false);
    setEventGridData(null);
    fetchWebhookStatus();
  };

  const handleOpenEventBridgeModal = (account) => {
    setEventBridgeModalOpen(true);
    setEventBridgeLoading(true);
    apiKubernetes1
      .getAwsEventBridgeOnboardURL(account.id)
      .then((res) => {
        const data = res?.data?.data?.aws_get_onboard_eventbridge_url;
        if (data?.url) {
          setEventBridgeData(data);
        } else {
          snackbar.error('EventBridge configuration is not available.');
          setEventBridgeModalOpen(false);
        }
      })
      .catch((error) => {
        console.error('Failed to fetch EventBridge onboard URL:', error);
        snackbar.error('Failed to fetch EventBridge setup details.');
        setEventBridgeModalOpen(false);
      })
      .finally(() => {
        setEventBridgeLoading(false);
      });
  };

  const closeEventBridgeModal = () => {
    setEventBridgeModalOpen(false);
    setEventBridgeData(null);
  };

  const copyToClipboard = (text) => {
    navigator.clipboard.writeText(text);
    snackbar.success('Copied to clipboard');
  };

  const listCloudAccounts = () => {
    setLoading(true);
    apiKubernetes1
      .listAcc({
        cloudProvider: cloudProvider,
        limit: recordsPerPage,
        offset: currentPage * recordsPerPage,
        nameSearch: selectedNameFilter || undefined,
        statusSearch: selectedStatusFilter || undefined,
      })
      .then((res) => {
        const accounts = res?.data?.data?.accounts_list?.rows || [];
        setTotalCount(res?.data?.data?.accounts_aggregate?.rows?.[0]?.count || 0);
        setRawAccounts(accounts);
      })
      .catch((error) => {
        snackbar.error(`Failed to fetch ${cloudProvider} accounts.`);
        console.error('Failed to fetch cloud accounts', { cloudProvider, error });
        setRawAccounts([]);
      })
      .finally(() => {
        setLoading(false);
        setLoadedFor(cloudProvider);
      });
  };

  useEffect(() => {
    listCloudAccounts();
  }, [selectedNameFilter, selectedStatusFilter, recordsPerPage, currentPage, refreshKey]);

  const closeRenameModal = () => {
    setRenameModalOpen(false);
    setSelectedAccount(null);
    setNewAccountName('');
    setRenameError('');
    setRenameLoading(false);
  };

  const handleRenameAccountNameChange = (value) => {
    if (!isK8sAccountNameValid(value)) {
      setRenameError(
        'Minimum 4 and Maximum 50 Characters. Name accepts alphanumeric, space, hyphen and underscore. Name should not start or end with space, hyphen or underscore'
      );
    } else {
      setRenameError('');
    }
    setNewAccountName(value);
  };

  const handleRenameSubmit = () => {
    if (renameError || !selectedAccount || !newAccountName) {
      return;
    }

    setRenameLoading(true);
    apiAccount
      .updateAccount({ id: selectedAccount.id }, { account_name: newAccountName })
      .then((res) => {
        if (res?.data?.errors?.length > 0) {
          const error = res?.data?.errors?.[0]?.message || 'Failed to Rename Account';
          snackbar.error(error);
        } else {
          snackbar.success('Account Renamed successfully');
          closeRenameModal();
          listCloudAccounts();
        }
      })
      .catch((error) => {
        console.error('Failed to rename account:', error);
        snackbar.error('Failed to Rename Account');
      })
      .finally(() => {
        setRenameLoading(false);
      });
  };

  const closeRegionsModal = () => {
    setRegionsModalOpen(false);
    setSelectedAccount(null);
    setRegionsInput('');
    setSavedRegions('');
    setRegionsLoading(false);
  };

  const handleRegionsSubmit = () => {
    if (!selectedAccount) {
      return;
    }

    setRegionsLoading(true);
    // An empty box is a deliberate value, not a missing one: it clears the
    // allowlist and puts the account back on auto-discovery, so it has to
    // reach the server as [] rather than being skipped.
    apiAccount
      .updateAccount({ id: selectedAccount.id }, { regions: parseAwsRegions(regionsInput) })
      .then((res) => {
        if (res?.data?.errors?.length > 0) {
          const error = res?.data?.errors?.[0]?.message || 'Failed to Update AWS Regions';
          snackbar.error(error);
        } else {
          snackbar.success('AWS Regions updated successfully');
          closeRegionsModal();
          listCloudAccounts();
        }
      })
      .catch((error) => {
        console.error('Failed to update AWS regions:', error);
        snackbar.error('Failed to Update AWS Regions');
      })
      .finally(() => {
        setRegionsLoading(false);
      });
  };

  const closeRotateModal = () => {
    setRotateModalOpen(false);
    setSelectedAccount(null);
    setRotateSecret('');
    setRotateAwsMode('role');
    setRotateRoleArn('');
    setRotateAccessKey('');
    setShowRotateSecret(false);
    setRotateLoading(false);
    setRotateValidationResult(null);
    setIsValidatingRotate(false);
  };

  const rotateCopy = ROTATE_COPY[cloudProvider] || ROTATE_COPY.Azure;
  const isGcpRotation = cloudProvider === 'GCP';
  const isAwsRotation = cloudProvider === 'AWS';
  // Save unlocks only after Validate passes for exactly what is in the fields:
  // every field's onChange clears rotateValidationResult, so any edit locks it
  // again. The server re-validates on Save regardless.
  const rotateValidated = rotateValidationResult?.success === true;
  const rotateReady = isAwsRotation
    ? rotateAwsMode === 'role'
      ? !!rotateRoleArn.trim()
      : !!rotateAccessKey.trim() && !!rotateSecret
    : !!rotateSecret;

  // AWS sends only the fields of the chosen type; the server refuses a type
  // different from the one the account was connected with.
  const awsRotationPayload = (validateOnly) => ({
    id: selectedAccount.id,
    cloud_provider: 'AWS',
    ...(rotateAwsMode === 'role' ? { assume_role: rotateRoleArn.trim() } : { access_key: rotateAccessKey.trim(), access_secret: rotateSecret }),
    ...(validateOnly ? { validate_only: true } : {}),
  });

  // AWS Validate is a dry run of the save itself: the stored external ID and the
  // account's CUR settings never reach the browser, so the server checks exactly
  // what Save will, and reports how many accounts a save would update.
  const validateAwsRotation = async () => {
    const res = await apiAccount.updateCredentials(awsRotationPayload(true));
    if (res?.data?.errors?.length > 0) {
      return { success: false, message: res.data.errors[0]?.message || rotateCopy.invalid };
    }
    const count = res?.data?.data?.cloud_update_credentials?.affected_rows || 1;
    return {
      success: true,
      message: `Credentials accepted for AWS account ${selectedAccount.account_number}. Save will update ${count} account${count > 1 ? 's' : ''}.`,
    };
  };

  // GCP validates the pasted key against the account's project and billing export
  // (the stored key never leaves the server). Azure resolves the stored tenant,
  // client ID and subscription server-side from account_id.
  const rotateValidationPayload = () => {
    if (!isGcpRotation) {
      return { cloud_provider: 'Azure', account_id: selectedAccount.id, client_secret: rotateSecret };
    }
    let accountData = selectedAccount.data || {};
    if (typeof accountData === 'string') {
      try {
        accountData = JSON.parse(accountData);
      } catch {
        accountData = {};
      }
    }
    const billing = accountData.billing_data || {};
    return {
      cloud_provider: 'GCP',
      credentials_json: rotateSecret,
      project_id: selectedAccount.account_number,
      billing_project_id: billing.billing_project_id || undefined,
      billing_dataset_id: billing.dataset_name || undefined,
      billing_table_id: billing.table_name || undefined,
    };
  };

  // Live check that the new credential authenticates, before it is saved.
  const handleValidateRotateSecret = async () => {
    if (!selectedAccount || !rotateReady) {
      return;
    }
    if (isAwsRotation) {
      setIsValidatingRotate(true);
      setRotateValidationResult(null);
      try {
        setRotateValidationResult(await validateAwsRotation());
      } catch {
        setRotateValidationResult({ success: false, message: 'Failed to validate the new credentials.' });
      } finally {
        setIsValidatingRotate(false);
      }
      return;
    }
    let gcpEmail = '';
    if (isGcpRotation) {
      const key = parseGcpKey(rotateSecret);
      if (key.error) {
        setRotateValidationResult({ success: false, message: key.error });
        return;
      }
      gcpEmail = key.email;
    }
    setIsValidatingRotate(true);
    setRotateValidationResult(null);
    try {
      const result = await apiAccount.validateCloudCredentials(rotateValidationPayload());
      if (result?.success) {
        setRotateValidationResult({ success: true, message: rotateCopy.validated(gcpEmail) });
      } else {
        setRotateValidationResult({ success: false, message: result?.errorMessage || rotateCopy.invalid });
      }
    } catch {
      setRotateValidationResult({ success: false, message: 'Failed to validate the new secret.' });
    } finally {
      setIsValidatingRotate(false);
    }
  };

  const rotateSavePayload = () => {
    if (isAwsRotation) {
      return awsRotationPayload(false);
    }
    return isGcpRotation
      ? { id: selectedAccount.id, cloud_provider: 'GCP', credentials_json: rotateSecret }
      : { id: selectedAccount.id, cloud_provider: 'Azure', client_secret: rotateSecret };
  };

  const handleRotateSubmit = () => {
    if (!selectedAccount || !rotateReady || !rotateValidated) {
      return;
    }
    setRotateLoading(true);
    apiAccount
      .updateCredentials(rotateSavePayload())
      .then((res) => {
        if (res?.data?.errors?.length > 0) {
          const error = res?.data?.errors?.[0]?.message || `Failed to rotate ${rotateCopy.label.toLowerCase()}`;
          snackbar.error(error);
        } else {
          const updated = res?.data?.data?.cloud_update_credentials?.affected_rows || 1;
          snackbar.success(
            updated > 1
              ? `${rotateCopy.label} updated on ${updated} accounts that use ${rotateCopy.identity}. Syncing has restarted.`
              : `${rotateCopy.label} updated. Syncing has restarted.`
          );
          closeRotateModal();
          listCloudAccounts();
        }
      })
      .catch((error) => {
        console.error('Failed to rotate credential:', error);
        snackbar.error(`Failed to rotate ${rotateCopy.label.toLowerCase()}`);
      })
      .finally(() => {
        setRotateLoading(false);
      });
  };

  const closeEnvModal = () => {
    setEnvModalOpen(false);
    setSelectedAccount(null);
    setNewAccountEnv(DEFAULT_ACCOUNT_ENV);
    setEnvLoading(false);
  };

  const handleEnvSubmit = () => {
    if (!selectedAccount) {
      return;
    }

    setEnvLoading(true);
    apiAccount
      .updateAccount({ id: selectedAccount.id }, { account_env: newAccountEnv })
      .then((res) => {
        if (res?.data?.errors?.length > 0) {
          const error = res?.data?.errors?.[0]?.message || 'Failed to Update Environment';
          snackbar.error(error);
        } else {
          snackbar.success('Account Environment updated successfully');
          closeEnvModal();
          listCloudAccounts();
        }
      })
      .catch((error) => {
        console.error('Failed to update account environment:', error);
        snackbar.error('Failed to Update Environment');
      })
      .finally(() => {
        setEnvLoading(false);
      });
  };

  const handleUpdateAccountStatus = () => {
    if (!updateAccountStatus.id) {
      return;
    }

    setIsStatusUpdating(true);
    apiAccount
      .updateAccount({ id: updateAccountStatus.id }, { status: updateAccountStatus.status })
      .then((res) => {
        if (res?.data?.errors?.length > 0) {
          snackbar.error('Failed to Update Account Status');
        } else {
          snackbar.success('Account Status Updated successfully');
          listCloudAccounts();
          updateAllClusters(true);
        }
      })
      .catch((error) => {
        console.error('Failed to update account status:', error);
        snackbar.error('Failed to Update Account Status');
      })
      .finally(() => {
        setIsStatusUpdating(false);
        setUpdateAccountStatus({});
      });
  };

  const closeBillingModal = () => {
    setBillingModalOpen(false);
    setSelectedAccount(null);
    setBillingProjectId('');
    setBillingDatasetName('');
    setBillingTableName('');
    setCurReportName('');
    setCurS3Bucket('');
    setBillingLoading(false);
    setBillingValidationResult(null);
    setIsValidatingBilling(false);
  };

  const isAwsBilling = cloudProvider === 'AWS';
  // Both providers need enough to identify the billing source before the
  // Validate/Save buttons mean anything.
  const billingFormComplete = isAwsBilling ? !!curReportName : !!billingDatasetName && !!billingTableName;

  // Live CUR check for an already-onboarded AWS account. Same shape as the GCP
  // check below: the stored credentials never came back to the client, so we
  // send account_id and let the backend resolve (and decrypt) them. The report
  // name/bucket narrow discovery to the report the user actually named rather
  // than whichever one AWS returns first.
  const handleValidateAwsCurConfig = async () => {
    if (!selectedAccount || !curReportName) {
      return;
    }
    setIsValidatingBilling(true);
    setBillingValidationResult(null);
    try {
      const result = await apiAccount.validateCloudCredentials({
        cloud_provider: 'AWS',
        account_id: selectedAccount.id,
        cur_report_name: curReportName,
        cur_s3_bucket: curS3Bucket || undefined,
      });
      const curDetail = result?.permissionDetails?.find((d) => d.permission === 'Cost & Usage Report (CUR) Discovery');
      const s3Detail = result?.permissionDetails?.find((d) => d.permission === 'CUR S3 Bucket Access');
      if (curDetail && !curDetail.hasAccess) {
        setBillingValidationResult({ success: false, message: curDetail.errorDetail || 'Cost & Usage Report not found.' });
      } else if (s3Detail && !s3Detail.hasAccess) {
        setBillingValidationResult({ success: false, message: s3Detail.errorDetail || 'Unable to read the CUR S3 bucket.' });
      } else if (!result?.success) {
        setBillingValidationResult({ success: false, message: result?.errorMessage || 'Failed to validate the Cost & Usage Report.' });
      } else {
        setBillingValidationResult({ success: true, message: 'Cost & Usage Report found and readable.' });
      }
    } catch {
      setBillingValidationResult({ success: false, message: 'Failed to validate the Cost & Usage Report.' });
    } finally {
      setIsValidatingBilling(false);
    }
  };

  // Store only the report name and bucket. resolveCostReportDefinition treats a
  // missing cur_source as "look it up", so the collector re-derives region,
  // prefix, compression, versioning and time unit from DescribeReportDefinitions
  // on each sync. Writing cur_source here would make it trust these values and
  // skip that lookup, which then needs every field and breaks on a stale prefix.
  const handleAwsCurSubmit = () => {
    if (!selectedAccount || !curReportName) {
      return;
    }
    setBillingLoading(true);
    let existingData = selectedAccount.data || {};
    if (typeof existingData === 'string') {
      try {
        existingData = JSON.parse(existingData);
      } catch {
        existingData = {};
      }
    }
    // updateAccount replaces `data` wholesale, so the spread is load-bearing:
    // without it this write would drop CF stack info and agent config.
    const updatedData = {
      ...existingData,
      cost_report_name: curReportName,
      cost_report_s3_bucket: curS3Bucket || '',
    };
    // Drop cur_source and everything derived from the previous report. A
    // CloudFormation-onboarded account carries cur_source=auto_callback, which
    // makes the collector trust the stored prefix/region and skip the lookup —
    // pairing the newly named report with the old report's S3 path. Removing
    // these forces DescribeReportDefinitions to re-derive them on the next sync.
    delete updatedData.cur_source;
    delete updatedData.cost_report_s3_prefix;
    delete updatedData.cost_report_s3_region;
    delete updatedData.cost_report_compression;
    delete updatedData.cost_report_versioning;
    delete updatedData.cost_report_time_unit;
    delete updatedData.cost_report_format;
    apiAccount
      .updateAccount({ id: selectedAccount.id }, { data: updatedData })
      .then((res) => {
        if (res?.data?.errors?.length > 0) {
          snackbar.error('Failed to update billing config.');
        } else {
          snackbar.success('Billing config updated successfully.');
          closeBillingModal();
          listCloudAccounts();
        }
      })
      .catch((error) => {
        console.error('Failed to update billing config:', error);
        snackbar.error('Failed to update billing config.');
      })
      .finally(() => {
        setBillingLoading(false);
      });
  };

  // Live BigQuery access check for an already-onboarded account. The service
  // account key isn't available client-side (it's encrypted server-side after
  // onboarding), so we pass account_id instead of credentials_json — the
  // backend resolves and decrypts the stored key itself before validating.
  const handleValidateBillingConfig = async () => {
    if (!selectedAccount || !billingDatasetName || !billingTableName) {
      return;
    }
    setIsValidatingBilling(true);
    setBillingValidationResult(null);
    try {
      const payload = {
        cloud_provider: 'GCP',
        account_id: selectedAccount.id,
        billing_project_id: billingProjectId || undefined,
        billing_dataset_id: billingDatasetName,
        billing_table_id: billingTableName,
      };
      const result = await apiAccount.validateCloudCredentials(payload);
      const bqDetail = result?.permissionDetails?.find((d) => d.permission === 'BigQuery Billing Data');
      if (bqDetail) {
        setBillingValidationResult({
          success: bqDetail.hasAccess,
          message: bqDetail.hasAccess ? 'BigQuery billing table accessible.' : bqDetail.errorDetail || 'Unable to access BigQuery billing data.',
        });
      } else if (!result?.success) {
        setBillingValidationResult({ success: false, message: result?.errorMessage || 'Failed to validate billing access.' });
      } else {
        setBillingValidationResult({ success: true, message: 'BigQuery billing table accessible.' });
      }
    } catch {
      setBillingValidationResult({ success: false, message: 'Failed to validate billing access.' });
    } finally {
      setIsValidatingBilling(false);
    }
  };

  const handleBillingSubmit = () => {
    if (!selectedAccount || !billingDatasetName || !billingTableName) {
      return;
    }

    setBillingLoading(true);
    let existingData = selectedAccount.data || {};
    if (typeof existingData === 'string') {
      try {
        existingData = JSON.parse(existingData);
      } catch {
        existingData = {};
      }
    }
    const updatedData = {
      ...existingData,
      billing_data: {
        billing_project_id: billingProjectId || '',
        dataset_name: billingDatasetName,
        table_name: billingTableName,
      },
    };
    apiAccount
      .updateAccount({ id: selectedAccount.id }, { data: updatedData })
      .then((res) => {
        if (res?.data?.errors?.length > 0) {
          snackbar.error('Failed to update billing config.');
        } else {
          snackbar.success('Billing config updated successfully.');
          closeBillingModal();
          listCloudAccounts();
        }
      })
      .catch((error) => {
        console.error('Failed to update billing config:', error);
        snackbar.error('Failed to update billing config.');
      })
      .finally(() => {
        setBillingLoading(false);
      });
  };

  const refreshAfterAccountAdded = () => {
    setSelectedNameFilter('');
    // All statuses, not Active: an AWS account whose CloudFormation stack rolled
    // back is already disabled by the time this runs, and an Active filter hid
    // the account the user had just added (#41117).
    setSelectedStatusFilter('');
    setCurrentPage(0);
    setRefreshKey((prev) => prev + 1);
    updateAllClusters(true);
  };

  const handleCloseAddModal = (wasSuccessful = false) => {
    setOpenAddModal(false);
    // Only refresh the list if an account was successfully added
    if (wasSuccessful) {
      refreshAfterAccountAdded();
    }
  };

  const handleCloseOrgModal = (wasSuccessful = false) => {
    setOpenOrgModal(false);
    if (wasSuccessful) {
      listCloudAccounts();
    }
  };

  return (
    <>
      {/* onAccountCreated: cloud modals stay open for the first data sync, so the
          list refreshes when the account is created rather than only on close. */}
      <AddAccountModalComponent open={openAddModal} onClose={handleCloseAddModal} onAccountCreated={refreshAfterAccountAdded} />
      <Modal
        width='sm'
        open={!!eventAnalysisAccount}
        handleClose={eventAnalysisLoading ? () => {} : closeEventAnalysisModal}
        title={`AI Event Analysis Settings (${eventAnalysisAccount?.account_name || ''})`}
        loader={eventAnalysisLoading}
      >
        <Box p={ds.space[4]}>
          <EventAnalysisSettingsFields form={eventAnalysisForm} onChange={setEventAnalysisForm} disabled={eventAnalysisLoading} />
        </Box>
        <Box
          sx={{
            display: 'flex',
            justifyContent: 'flex-end',
            gap: ds.space[4],
            mt: ds.space[2],
            mb: ds.space[4],
            pr: ds.space[4],
            '& button': { minWidth: ds.space.mul(1, 35) },
          }}
        >
          <DsButton tone='secondary' size='md' onClick={closeEventAnalysisModal} disabled={eventAnalysisLoading}>
            Cancel
          </DsButton>
          <DsButton tone='primary' size='md' onClick={handleEventAnalysisSave} disabled={eventAnalysisLoading} data-testid='event-analysis-save'>
            Save
          </DsButton>
        </Box>
      </Modal>
      {AddOrgModalComponent && <AddOrgModalComponent open={openOrgModal} onClose={handleCloseOrgModal} />}
      <Modal
        width='sm'
        open={renameModalOpen}
        handleClose={renameLoading ? () => {} : closeRenameModal}
        title={`Rename ${cloudProvider} Account`}
        loader={renameLoading}
      >
        <Grid container spacing={ds.space[4]} p={ds.space[4]}>
          <Grid item xs={12}>
            <Input
              value={newAccountName}
              size='sm'
              id='rename-account-name'
              label='Display Name'
              required
              onChange={(value) => handleRenameAccountNameChange(value)}
              error={renameError || undefined}
            />
          </Grid>
        </Grid>
        <Box
          sx={{
            display: 'flex',
            justifyContent: 'flex-end',
            gap: ds.space[4],
            mt: ds.space[2],
            mb: ds.space[4],
            pr: ds.space[4],
            '& button': { minWidth: ds.space.mul(1, 35) },
          }}
        >
          <DsButton tone='secondary' size='md' onClick={closeRenameModal} disabled={renameLoading}>
            Cancel
          </DsButton>
          <DsButton
            tone='primary'
            size='md'
            disabled={!!renameError || renameLoading || !newAccountName || newAccountName === selectedAccount?.account_name}
            onClick={handleRenameSubmit}
          >
            Save
          </DsButton>
        </Box>
      </Modal>
      <Modal
        width='sm'
        open={regionsModalOpen}
        handleClose={regionsLoading ? () => {} : closeRegionsModal}
        title='Edit AWS Regions'
        loader={regionsLoading}
        actionButtons={
          <>
            <DsButton id='aws-regions-cancel-btn' tone='secondary' size='md' onClick={closeRegionsModal} disabled={regionsLoading}>
              Cancel
            </DsButton>
            <DsButton
              id='aws-regions-save-btn'
              tone='primary'
              size='md'
              loading={regionsLoading}
              disabled={regionsLoading || parseAwsRegions(regionsInput).join(', ') === parseAwsRegions(savedRegions).join(', ')}
              onClick={handleRegionsSubmit}
            >
              Save
            </DsButton>
          </>
        }
      >
        <Box sx={{ px: ds.space[4], py: ds.space[2] }}>
          <Input
            value={regionsInput}
            size='sm'
            id='edit-aws-regions'
            label='AWS Regions'
            placeholder='ap-southeast-2, us-east-1'
            onChange={setRegionsInput}
            disabled={regionsLoading}
            help='Leave blank to discover regions automatically. Set this only if the IAM role is restricted to specific regions — an unlisted region is not monitored, and resources already found there are marked deleted.'
          />
          <Box sx={{ mt: ds.space[3] }}>
            <Banner tone='info' message='The new list applies on the next sync of this account. No reconnection is needed.' />
          </Box>
        </Box>
      </Modal>
      <Modal
        width='sm'
        open={rotateModalOpen}
        handleClose={rotateLoading ? () => {} : closeRotateModal}
        title={rotateCopy.title}
        loader={rotateLoading}
        actionButtons={
          <>
            <DsButton
              id='rotate-secret-cancel-btn'
              tone='secondary'
              size='md'
              onClick={closeRotateModal}
              disabled={rotateLoading || isValidatingRotate}
            >
              Cancel
            </DsButton>
            <DsButton
              id='rotate-secret-validate-btn'
              tone='secondary'
              size='md'
              disabled={rotateLoading || isValidatingRotate || !rotateReady}
              loading={isValidatingRotate}
              onClick={handleValidateRotateSecret}
            >
              Validate
            </DsButton>
            <DsButton
              id='rotate-secret-save-btn'
              tone='primary'
              size='md'
              disabled={rotateLoading || isValidatingRotate || !rotateReady || !rotateValidated}
              loading={rotateLoading}
              onClick={handleRotateSubmit}
            >
              Save
            </DsButton>
          </>
        }
      >
        <Box sx={{ px: ds.space[4], py: ds.space[2] }}>
          {isAwsRotation ? (
            <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3] }}>
              <ToggleGroup
                selection='single'
                size='sm'
                ariaLabel='Credential type'
                options={AWS_ROTATE_MODES}
                value={rotateAwsMode}
                onChange={(mode) => {
                  setRotateAwsMode(mode);
                  setRotateValidationResult(null);
                }}
              />
              {rotateAwsMode === 'role' ? (
                <Input
                  value={rotateRoleArn}
                  size='sm'
                  id='rotate-role-arn-input'
                  label='New Role ARN'
                  required
                  placeholder='arn:aws:iam::123456789012:role/your-role'
                  onChange={(value) => {
                    setRotateRoleArn(value);
                    setRotateValidationResult(null);
                  }}
                  help='IAM > Roles > your role > ARN. It must be in this AWS account. The external ID stays the same.'
                />
              ) : (
                <>
                  <Input
                    value={rotateAccessKey}
                    size='sm'
                    id='rotate-access-key-input'
                    label='New Access Key ID'
                    required
                    placeholder='AKIA...'
                    onChange={(value) => {
                      setRotateAccessKey(value);
                      setRotateValidationResult(null);
                    }}
                    help='IAM > Users > your user > Security credentials > Create access key.'
                  />
                  <Box sx={{ display: 'flex', alignItems: 'flex-start', gap: ds.space[2] }}>
                    <Box sx={{ flex: 1 }}>
                      <Input
                        value={rotateSecret}
                        size='sm'
                        id='rotate-access-secret-input'
                        label='New Secret Access Key'
                        required
                        type={showRotateSecret ? 'text' : 'password'}
                        onChange={(value) => {
                          setRotateSecret(value);
                          setRotateValidationResult(null);
                        }}
                      />
                    </Box>
                    <Box sx={{ mt: ds.space[5] }}>
                      <DsButton
                        tone='ghost'
                        composition='icon-only'
                        aria-label='toggle secret visibility'
                        onClick={() => setShowRotateSecret((v) => !v)}
                        icon={showRotateSecret ? <VisibilityOff /> : <Visibility />}
                      />
                    </Box>
                  </Box>
                </>
              )}
            </Box>
          ) : isGcpRotation ? (
            <Input
              value={rotateSecret}
              size='sm'
              id='rotate-key-input'
              label='New Service Account Key (JSON)'
              required
              type='textarea'
              rows={8}
              placeholder='Paste the entire new service account JSON key here'
              onChange={(value) => {
                setRotateSecret(value);
                setRotateValidationResult(null);
              }}
              help='Google Cloud console > IAM & Admin > Service Accounts > your service account > Keys > Add key (JSON).'
            />
          ) : (
            <Box sx={{ display: 'flex', alignItems: 'flex-start', gap: ds.space[2] }}>
              <Box sx={{ flex: 1 }}>
                <Input
                  value={rotateSecret}
                  size='sm'
                  id='rotate-secret-input'
                  label='New Client Secret'
                  required
                  type={showRotateSecret ? 'text' : 'password'}
                  placeholder='Paste the new Azure client secret'
                  onChange={(value) => {
                    setRotateSecret(value);
                    setRotateValidationResult(null);
                  }}
                  help='Azure Portal > App Registrations > your app > Certificates & secrets. Paste the secret Value, not its ID.'
                />
              </Box>
              <Box sx={{ mt: ds.space[5] }}>
                <DsButton
                  tone='ghost'
                  composition='icon-only'
                  aria-label='toggle secret visibility'
                  onClick={() => setShowRotateSecret((v) => !v)}
                  icon={showRotateSecret ? <VisibilityOff /> : <Visibility />}
                />
              </Box>
            </Box>
          )}
          {rotateValidationResult && (
            <Box sx={{ mt: ds.space[3] }}>
              <Banner tone={rotateValidationResult.success ? 'success' : 'critical'} message={rotateValidationResult.message} />
            </Box>
          )}
          <Box sx={{ mt: ds.space[3] }}>
            <Banner tone='info' message={rotateCopy.info} />
          </Box>
        </Box>
      </Modal>
      <Modal
        handleClose={envLoading ? () => {} : closeEnvModal}
        open={envModalOpen}
        title={
          <Typography component='h2' variant='h6' fontWeight={ds.weight.semibold}>
            Change Environment
          </Typography>
        }
        width='md'
        loader={envLoading}
        actionButtons={
          <>
            <DsButton id='cloud-account-env-cancel-btn' tone='secondary' onClick={closeEnvModal} disabled={envLoading}>
              Cancel
            </DsButton>
            <DsButton
              id='cloud-account-env-save-btn'
              tone='primary'
              loading={envLoading}
              disabled={envLoading || newAccountEnv === (selectedAccount?.account_env || DEFAULT_ACCOUNT_ENV)}
              onClick={handleEnvSubmit}
            >
              Save
            </DsButton>
          </>
        }
      >
        <Box sx={{ px: ds.space[4], py: ds.space[2] }}>
          <Typography variant='body2' sx={{ mb: ds.space[4], color: ds.gray[400] }}>
            {`Set the environment type for "${
              selectedAccount?.account_name
            }". This determines how ${getBrandTitle()} prioritises its alerts, recommendations and incidents.`}
          </Typography>
          <AccountEnvToggle id='cloud-account-env' value={newAccountEnv} onChange={setNewAccountEnv} disabled={envLoading} />
        </Box>
      </Modal>
      <Modal
        handleClose={isStatusUpdating ? () => {} : () => setUpdateAccountStatus({})}
        open={updateAccountStatus && Object.keys(updateAccountStatus).length > 0}
        title={
          <Typography component='h2' variant='h6' fontWeight={ds.weight.semibold}>
            {updateAccountStatus.status == 'active' ? 'Enable' : 'Disable'} {cloudProvider} Account
          </Typography>
        }
        width='md'
        loader={isStatusUpdating}
        actionButtons={
          <>
            <DsButton id='cloud-account-status-cancel-btn' tone='secondary' onClick={() => setUpdateAccountStatus({})} disabled={isStatusUpdating}>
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
        }" the configured ${cloudProvider} Account?`}
      </Modal>
      <Modal
        width='md'
        open={eventGridModalOpen}
        handleClose={eventGridLoading ? () => {} : closeEventGridModal}
        title='Connect Azure Event Grid'
        loader={eventGridLoading}
      >
        {eventGridData && (
          <>
            <MarkDowns data={EVENTGRID_INSTRUCTIONS} sx={{ width: 'auto' }} />

            <Grid container mt={ds.space[4]} mb={ds.space[4]} spacing={ds.space[4]}>
              <Grid item xs={12}>
                <Input
                  value={eventGridData.external_id || ''}
                  size='sm'
                  id='eventgrid-external-id-token'
                  label='Account Token (NudgebeeExternalId)'
                  readOnly
                  onChange={() => {}}
                  help='Copy this token and paste it into the NudgebeeExternalId field.'
                  trailingIcon={
                    <span
                      role='button'
                      aria-label='copy token'
                      onClick={() => copyToClipboard(eventGridData.external_id)}
                      style={{ cursor: 'pointer', display: 'inline-flex' }}
                    >
                      <ContentCopy fontSize='small' />
                    </span>
                  }
                />
              </Grid>
              {eventGridData.webhook_url && (
                <Grid item xs={12}>
                  <Input
                    value={eventGridData.webhook_url}
                    size='sm'
                    id='eventgrid-webhook-url'
                    label='Webhook URL (NudgebeeWebhookUrl)'
                    readOnly
                    onChange={() => {}}
                    help='Copy this value and paste it into the NudgebeeWebhookUrl field.'
                    trailingIcon={
                      <span
                        role='button'
                        aria-label='copy webhook url'
                        onClick={() => copyToClipboard(eventGridData.webhook_url)}
                        style={{ cursor: 'pointer', display: 'inline-flex' }}
                      >
                        <ContentCopy fontSize='small' />
                      </span>
                    }
                  />
                </Grid>
              )}
            </Grid>

            <Box
              sx={{
                display: 'flex',
                justifyContent: 'flex-end',
                gap: ds.space[4],
                mt: ds.space[2],
                mb: ds.space[6],
                '& button': { minWidth: ds.space.mul(1, 35) },
              }}
            >
              <DsButton id='close-eventgrid-btn' tone='secondary' size='md' onClick={closeEventGridModal}>
                Close
              </DsButton>
              <DsButton
                id='deploy-arm-template-btn'
                tone='primary'
                size='md'
                onClick={() => window.open(eventGridData.url, '_blank', 'noopener,noreferrer')}
              >
                Deploy via Azure Portal
              </DsButton>
            </Box>
          </>
        )}
      </Modal>
      <Modal
        width='sm'
        open={billingModalOpen}
        handleClose={billingLoading || isValidatingBilling ? () => {} : closeBillingModal}
        title='Edit Billing Config'
        loader={billingLoading || isValidatingBilling}
      >
        <Grid container spacing={ds.space[4]} p={ds.space[4]}>
          {isAwsBilling ? (
            <>
              <Grid item xs={12}>
                <Input
                  value={curReportName}
                  size='sm'
                  id='cur-report-name'
                  label='CUR Report Name'
                  required
                  onChange={(value) => {
                    setCurReportName(value);
                    setBillingValidationResult(null);
                  }}
                  placeholder='e.g., nudgebeeReport'
                  help='Name of a Cost & Usage Report with Daily granularity and text/csv format. Data Exports / CUR 2.0 (Parquet) is not supported.'
                />
              </Grid>
              <Grid item xs={12}>
                <Input
                  value={curS3Bucket}
                  size='sm'
                  id='cur-s3-bucket'
                  label='CUR S3 Bucket'
                  onChange={(value) => {
                    setCurS3Bucket(value);
                    setBillingValidationResult(null);
                  }}
                  placeholder='e.g., my-cur-bucket'
                  help='Optional. Only needed to disambiguate when several reports share a name.'
                />
              </Grid>
            </>
          ) : (
            <>
              <Grid item xs={12}>
                <Input
                  value={billingProjectId}
                  size='sm'
                  id='billing-project-id'
                  label='Billing Project ID'
                  onChange={(value) => {
                    setBillingProjectId(value);
                    setBillingValidationResult(null);
                  }}
                  help='The GCP project containing the BigQuery billing export. Leave empty if same as service account project.'
                />
              </Grid>
              <Grid item xs={12}>
                <Input
                  value={billingDatasetName}
                  size='sm'
                  id='billing-dataset-name'
                  label='BigQuery Dataset Name'
                  required
                  onChange={(value) => {
                    setBillingDatasetName(value);
                    setBillingValidationResult(null);
                  }}
                  placeholder='e.g., billing_export'
                />
              </Grid>
              <Grid item xs={12}>
                <Input
                  value={billingTableName}
                  size='sm'
                  id='billing-table-name'
                  label='BigQuery Table Name'
                  required
                  onChange={(value) => {
                    setBillingTableName(value);
                    setBillingValidationResult(null);
                  }}
                  placeholder='e.g., gcp_billing_export_v1_XXXXX'
                />
              </Grid>
            </>
          )}
          {billingValidationResult && (
            <Grid item xs={12}>
              <Banner tone={billingValidationResult.success ? 'success' : 'critical'} message={billingValidationResult.message} />
            </Grid>
          )}
        </Grid>
        <Box
          sx={{
            display: 'flex',
            justifyContent: 'flex-end',
            gap: ds.space[4],
            mt: ds.space[2],
            mb: ds.space[4],
            pr: ds.space[4],
            '& button': { minWidth: ds.space.mul(1, 35) },
          }}
        >
          <DsButton tone='secondary' size='md' onClick={closeBillingModal} disabled={billingLoading || isValidatingBilling}>
            Cancel
          </DsButton>
          <DsButton
            id='validate-billing-config-btn'
            tone='secondary'
            size='md'
            disabled={billingLoading || isValidatingBilling || !billingFormComplete}
            loading={isValidatingBilling}
            onClick={isAwsBilling ? handleValidateAwsCurConfig : handleValidateBillingConfig}
          >
            Validate
          </DsButton>
          <DsButton
            id='save-billing-config-btn'
            tone='primary'
            size='md'
            disabled={billingLoading || isValidatingBilling || !billingFormComplete || !billingValidationResult?.success}
            loading={billingLoading}
            onClick={isAwsBilling ? handleAwsCurSubmit : handleBillingSubmit}
          >
            Save
          </DsButton>
        </Box>
      </Modal>
      <Modal
        width='md'
        open={eventBridgeModalOpen}
        handleClose={eventBridgeLoading ? () => {} : closeEventBridgeModal}
        title='Connect AWS EventBridge'
        loader={eventBridgeLoading}
      >
        {eventBridgeData && (
          <>
            <MarkDowns data={EVENTBRIDGE_INSTRUCTIONS} sx={{ width: 'auto' }} />

            <Grid container mt={ds.space[4]} mb={ds.space[4]} spacing={ds.space[4]}>
              <Grid item xs={12}>
                <Input
                  value={eventBridgeData.external_id || ''}
                  size='sm'
                  id='eventbridge-external-id-token'
                  label='Account Token (NudgebeeExternalId)'
                  readOnly
                  onChange={() => {}}
                  help='This token is pre-filled in the CloudFormation template.'
                  trailingIcon={
                    <span
                      role='button'
                      aria-label='copy token'
                      onClick={() => copyToClipboard(eventBridgeData.external_id)}
                      style={{ cursor: 'pointer', display: 'inline-flex' }}
                    >
                      <ContentCopy fontSize='small' />
                    </span>
                  }
                />
              </Grid>
            </Grid>

            <Box
              sx={{
                display: 'flex',
                justifyContent: 'flex-end',
                gap: ds.space[4],
                mt: ds.space[2],
                mb: ds.space[6],
                '& button': { minWidth: ds.space.mul(1, 35) },
              }}
            >
              <DsButton id='close-eventbridge-btn' tone='secondary' size='md' onClick={closeEventBridgeModal}>
                Close
              </DsButton>
              <DsButton
                id='deploy-cfn-template-btn'
                tone='primary'
                size='md'
                onClick={() => window.open(eventBridgeData.url, '_blank', 'noopener,noreferrer')}
              >
                Deploy via AWS Console
              </DsButton>
            </Box>
          </>
        )}
      </Modal>
      <CfUpdateModal
        open={cfUpdateModalOpen}
        onClose={() => {
          setCfUpdateModalOpen(false);
          setCfUpdateAccountId(null);
        }}
        accountId={cfUpdateAccountId}
      />
      {webhookModalOpen && webhookModalAccount && (
        <EnableGcpWebhookModal
          key={webhookModalAccount.id}
          open
          onClose={() => {
            setWebhookModalOpen(false);
            setWebhookModalAccount(null);
            fetchWebhookStatus();
          }}
          account={webhookModalAccount}
          isAlreadyEnabled={allWebhookAccountIds.has(webhookModalAccount.id)}
          existedIntegration={allExistedIntegrations?.[String(webhookModalAccount.id)]}
        />
      )}
      <ListingLayout id={`${cloudProvider?.toLowerCase()}-integrations`}>
        <ListingLayout.Header
          icon={<CloudProviderIcon cloud_provider={cloudProvider} width={ds.space[5]} height={ds.space[5]} />}
          title={title}
          description={getIntegrationDescription(cloudProvider)}
          actions={
            canManage('integrations', 'Write') ? (
              <Stack direction='row' spacing={1}>
                {AddOrgModalComponent && addOrgButtonText && (
                  <DsButton
                    id={`${toKebabCase(addOrgButtonText)}-btn`}
                    tone='primary'
                    size='md'
                    icon={<AddIcon sx={{ fontSize: 18 }} />}
                    onClick={() => setOpenOrgModal(true)}
                    aria-label={addOrgButtonText}
                  >
                    {addOrgButtonText}
                  </DsButton>
                )}
                {hasLoaded && totalCount > 0 && (
                  <DsButton
                    id={`${toKebabCase(addAccountButtonText)}-btn`}
                    tone='primary'
                    size='md'
                    icon={<AddIcon sx={{ fontSize: 18 }} />}
                    onClick={() => setOpenAddModal(true)}
                    aria-label={addAccountButtonText}
                  >
                    {addAccountButtonText}
                  </DsButton>
                )}
              </Stack>
            ) : undefined
          }
        />
        {showConnectPrompt ? (
          <ListingLayout.Body padding={ds.space[5]}>
            <EmptyState
              id={`${cloudProvider?.toLowerCase()}-no-accounts`}
              icon={<LinkOutlinedIcon sx={{ fontSize: 20 }} />}
              title={`No ${title} accounts connected`}
              description={getIntegrationDescription(cloudProvider)}
              action={
                canManage('integrations', 'Write')
                  ? {
                      id: `${toKebabCase(addAccountButtonText)}-btn`,
                      label: addAccountButtonText,
                      onClick: () => setOpenAddModal(true),
                      icon: <AddIcon sx={{ fontSize: 16 }} />,
                    }
                  : undefined
              }
            />
          </ListingLayout.Body>
        ) : (
          <>
            <ListingLayout.Toolbar
              actions={
                <RefreshButton id={`${cloudProvider?.toLowerCase()}-accounts-refresh`} onRefresh={() => listCloudAccounts()} loading={loading} />
              }
            >
              <FilterDropdown
                id={`${cloudProvider?.toLowerCase()}-status-filter`}
                label='Status'
                options={statusOptions}
                value={statusOptions.find((o) => o.value === selectedStatusFilter) ?? null}
                onSelect={(_e, item) => handleStatusFilterChange({ target: { value: item?.value || '' } })}
              />
              <SearchInput
                id={`${cloudProvider?.toLowerCase()}-name-search`}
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
                loading={loading}
                tableData={tableData}
                headers={TABLE_HEADERS}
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

export default CloudAccountTile;
