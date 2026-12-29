import apiAccount from '@api1/account';
import { getBrandTitle } from '@hooks/useTenantBranding';
import apiIntegrations from '@api1/integrations';
import LLMDefaultsSummary from '@components/llm/LLMDefaultsSummary';
import { withAccountGuard } from '@shared/AccountGuard';
import k8sApi from '@api1/kubernetes';
import apiUser from '@api1/user';
import apiWorkflow from '@api1/workflow';
import { ListingLayout } from '@ui/ListingLayout';
import { EmptyState } from '@ui/EmptyState';
import FilterDropdown from '@ui/FilterDropdown';
import SearchInput from '@ui/SearchInput';
import { Button as DsButton } from '@ui/Button';
import ThreeDotsMenu from '@ui/ThreeDotsMenu';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import IntegrationDynamicFormModal from '@components/integrations/modal/IntegrationDynamicFormModal';
import { savedConfigFlags } from '@components/integrations/form/schemaForm';
import WebhookActivityLogModal from '@components/integrations/modal/WebhookActivityLogModal';
import AddLLMConfigModal from '@components/llm/AddLLMConfigModal';
import VmAgentCredentialsDialog from '@components/integrations/modal/VmAgentCredentialsDialog';
import { Label } from '@ui/Label';
import { Modal } from '@ui/Modal';
import { toast as snackbar } from '@ui/Toast';
import CustomTable from '@shared/tables/CustomTable';
import { canManageIntegration, hasReadAccess, hasWriteAccess, hasAccountsReadGrantOnAccount } from '@lib/auth';
import { getIntegrationDescription } from '@lib/integrationDescriptions';
import { buildWebhookUrl, getWebhookToken } from '@lib/webhookUrl';
import CopyButton from '@shared/buttons/CopyButton';
import { action } from 'src/utils/actionStyles';
import { ds } from 'src/utils/colors';
import InfoOutlinedIcon from '@mui/icons-material/InfoOutlined';
import AddIcon from '@mui/icons-material/Add';
import LinkOutlinedIcon from '@mui/icons-material/LinkOutlined';
import { Box, Stack, Typography } from '@mui/material';
import Tooltip from '@ui/Tooltip';
import { Chip } from '@ui/Chip';
import { useSession } from 'next-auth/react';
import { useRouter } from 'next/router';
import { useEffect, useMemo, useState, useRef } from 'react';
import dayjs from 'dayjs';
import relativeTime from 'dayjs/plugin/relativeTime';
import { summarizeIntegrationHealth } from '@components/integrations/integrationHealth';
import { parseHttpResponseBodyMessage, safeJSONParse, snakeToTitleCase, toKebabCase } from 'src/utils/common';
import RefreshButton from '@shared/buttons/RefreshButton';

dayjs.extend(relativeTime);

const getDisplayName = (name) => {
  if (name === 'ES') {
    return 'Elasticsearch';
  }
  if (name === 'vm_agent') {
    return 'Proxy Agent';
  }
  if (name === 'ssh') {
    return 'SSH';
  }
  if (name === 'llm_gateway') {
    return 'AI Gateway';
  }
  if (name === 'site24x7_webhook') {
    return 'Site24x7 Webhook';
  }
  if (name === 'sciencelogic_webhook') {
    return 'ScienceLogic SL1 Webhook';
  }
  if (name === 'sciencelogic') {
    return 'ScienceLogic SL1';
  }
  if (name === 'site24x7') {
    return 'Site24x7';
  }
  return snakeToTitleCase(name);
};

// The status each page opens on; relaxed to "all" once if it returns nothing.
const DEFAULT_STATUS_FILTER = 'enabled';
// LLM configs list at most this many linked accounts before collapsing the rest.
const VISIBLE_ACCOUNT_CHIPS = 2;

// Maps integration name to the config key that holds its primary connection info
const integrationConnectionKey = {
  postgresql: 'host',
  postgres: 'host',
  clickhouse: 'host',
  mysql: 'host',
  mssql: 'host',
  oracle: 'host',
  mongodb_proxy: 'host',
  redis: 'host',
  rabbitmq: 'k8s_secret',
  ssh: 'host',
  jira: 'url',
  servicenow: 'url',
  pagerduty: 'url',
  zenduty: 'url',
  freshdesk: 'url',
  github: 'url',
  gitlab: 'url',
  confluence: 'host',
  ES: 'url',
  pinot: 'pinot_url',
  hive: 'hive_url',
  jaeger: 'jaeger_query_url',
  datadog: 'site',
  newrelic: 'region',
  splunk_observability_platform: 'realm',
  splunk_enterprise: 'splunk_url',
  grafana_tempo: 'tempo_url',
  chronosphere: 'chronosphere_url',
  orion: 'orion_url',
  sciencelogic: 'sl1_url',
  site24x7: 'data_center',
  signoz: 'signoz_url',
  loki: 'loki_url',
  prometheus: 'prometheus_url',
  openobserve: 'openobserve_url',
  cubeapm: 'cubeapm_url',
  observe: 'domain',
  azure_app_insights: 'azure_app_insights_app_id',
  dynatrace: 'base_url',
  solarwinds: 'data_center',
  last9: 'endpoint',
  loggly: 'subdomain',
  http_proxy: 'base_url',
  mcp_proxy: 'url',
  mcp: 'url',
  kafka_proxy: 'brokers',
  llm: 'llm_provider_api_endpoint',
  argocd: 'server',
};

// LLM Gateway rows have no single fixed connection key — surface the provider (and the
// endpoint for a custom one, since a well-known provider has no base_url).
const LLM_GATEWAY_PROVIDER_LABELS = { openai: 'OpenAI', anthropic: 'Anthropic', gemini: 'Gemini', custom: 'Custom' };

const getConnectionInfo = (integrationName, configValues) => {
  if (integrationName === 'llm_gateway') {
    const val = (name) => configValues?.find((c) => c.name === name)?.value || '';
    const provider = val('provider');
    if (!provider) return '-';
    if (provider === 'custom') return val('base_url') || 'Custom';
    return LLM_GATEWAY_PROVIDER_LABELS[provider] || snakeToTitleCase(provider);
  }
  const key = integrationConnectionKey[integrationName];
  if (!key || !configValues) return '-';
  const entry = configValues.find((c) => c.name === key);
  // A logs-only Azure integration has no App Insights App ID; show its workspace instead.
  if (!entry?.value && integrationName === 'azure_app_insights') {
    return configValues.find((c) => c.name === 'log_workbook_id')?.value || '-';
  }
  return entry?.value || '-';
};

const ListIntegrations = ({ integrationName }) => {
  const integrationsWithCautionMessage = [
    'pagerduty_webhook',
    'zenduty_webhook',
    'prometheus_alertmanager_webhook',
    'datadog_webhook',
    'postgres',
    'postgresql',
    'clickhouse',
    'datadog',
    'argocd',
    'mysql',
    'mssql',
    'oracle',
    'rabbitmq',
    'redis',
    'azure_monitor_webhook',
    'servicenow_webhook',
    'newrelic_webhook',
    'splunk_webhook',
    'splunk_observability_webhook',
    'gcp_monitoring_webhook',
    'dynatrace_webhook',
    'solarwinds_webhook',
    'elasticsearch_webhook',
    'openobserve_webhook',
    'event_webhook',
    'orion_webhook',
    'sciencelogic_webhook',
    'site24x7_webhook',
  ];
  const integrationWebhooks = [
    'pagerduty_webhook',
    'zenduty_webhook',
    'prometheus_alertmanager_webhook',
    'datadog_webhook',
    'azure_monitor_webhook',
    'servicenow_webhook',
    'newrelic_webhook',
    'splunk_webhook',
    'splunk_observability_webhook',
    'gcp_monitoring_webhook',
    'dynatrace_webhook',
    'solarwinds',
    'solarwinds_webhook',
    'elasticsearch_webhook',
    'openobserve_webhook',
    'event_webhook',
    'orion_webhook',
    'sciencelogic_webhook',
    'site24x7_webhook',
  ];
  const agentManagedIntegrations = ['ES', 'loki', 'prometheus', 'otel_clickhouse', 'jaeger'];
  const hideConnectionInfo =
    integrationName === 'LLM' ||
    integrationName === 'vm_agent' ||
    integrationName?.endsWith('_webhook') ||
    integrationWebhooks.includes(integrationName);
  // This page passes the LLM type as 'LLM' while other types are lowercase.
  const isLLMIntegration = String(integrationName || '').toLowerCase() === 'llm';
  // LLM Gateway is tenant-scoped (no account concept) — it drops the Account column.
  const isLLMGateway = integrationName === 'llm_gateway';
  const accountCols = isLLMGateway ? [] : ['Account'];
  // Webhook integrations surface their inbound receiver URL where the connection
  // info would otherwise sit — that URL is the whole point of the integration.
  const showWebhookUrl = !!integrationName?.endsWith('_webhook');
  // Inbound webhooks have no stored health signal and no connection test, so
  // their table has no Health column.
  const showHealth = !showWebhookUrl;
  const headers = showWebhookUrl
    ? ['Name', 'URL', ...accountCols, 'Created By', 'Updated By', 'Status', '']
    : hideConnectionInfo
    ? ['Name', ...accountCols, 'Created By', 'Updated By', 'Status', 'Health', '']
    : ['Name', 'Connection Info', ...accountCols, 'Created By', 'Updated By', 'Status', 'Health', ''];

  const { data: session } = useSession();
  const router = useRouter();
  // accountId for the LLM modal's agent-overrides fetch (ai_list_agents
  // requires an account_id). Admin Integrations is tenant-wide so it has
  // no accountId in the URL by default. Fallback chain:
  //   1. ?accountId= query param (set when navigating from Nubi via the
  //      "Manage in Admin" banner so context follows the user)
  //   2. session.accountIds[0] — first account the user has access to
  //   3. apiUser.listAccounts() → first row — fetched once on mount for
  //      pages reached directly from side-nav where neither (1) nor (2)
  //      are populated yet
  const [fetchedAccountId, setFetchedAccountId] = useState('');
  const urlAccountId = typeof router?.query?.accountId === 'string' ? router.query.accountId : '';
  const sessionAccountId = session?.accountIds?.[0] || '';
  const llmModalAccountId = urlAccountId || sessionAccountId || fetchedAccountId;
  useEffect(() => {
    if (integrationName !== 'LLM') {
      return;
    }
    if (urlAccountId || sessionAccountId || fetchedAccountId) {
      return;
    }
    let cancelled = false;
    apiUser
      .listAccounts()
      .then((rows) => {
        if (cancelled) {
          return;
        }
        const first = Array.isArray(rows) ? rows.find((r) => r?.id)?.id : undefined;
        if (first) {
          setFetchedAccountId(first);
        }
      })
      .catch(() => {
        // No-op: leaves agent dropdown empty rather than blocking the
        // modal. The user can still set provider/model globally.
      });
    return () => {
      cancelled = true;
    };
  }, [integrationName, urlAccountId, sessionAccountId, fetchedAccountId]);
  const [openModal, setOpenModal] = useState(false);
  const [loading, setLoading] = useState(false);
  const [modalAction, setModalAction] = useState(null);
  const [isActionLoading, setIsActionLoading] = useState(false);
  const [selectedIntegration, setSelectedIntegration] = useState({});
  const [recordsPerPage, setRecordsPerPage] = useState(apiUser.getUserPreferencesTablePageSize());
  const [currentPage, setCurrentPage] = useState(0);
  const [totalCount, setTotalCount] = useState(0);
  const [integrationData, setIntegrationData] = useState([]);
  const [openSetupGuide, setOpenSetupGuide] = useState(false);
  const [regeneratedCredentials, setRegeneratedCredentials] = useState(null);
  const [testingConnectionId, setTestingConnectionId] = useState(null);
  const [testableConfig, setTestableConfig] = useState({ testable: false, testable_when: null });
  const [agentHealthMap, setAgentHealthMap] = useState({});
  const [activityLogIntegration, setActivityLogIntegration] = useState(null);
  const [nameInput, setNameInput] = useState('');
  const [selectedNameFilter, setSelectedNameFilter] = useState('');
  const [selectedStatusFilter, setSelectedStatusFilter] = useState(DEFAULT_STATUS_FILTER);
  // Which integration the rows in state belong to. Tagged rather than a plain "have I
  // loaded" boolean because this component is reused across integrations without
  // remounting — the account-form switch returns the same element type — so an
  // untagged flag stays true through the swap and paints the previous integration's
  // emptiness under the new integration's name.
  const [loadedFor, setLoadedFor] = useState(null);
  const hasLoaded = loadedFor === integrationName;

  const handleTestConnection = async (item) => {
    setTestingConnectionId(item.id);
    try {
      const result = await apiIntegrations.testIntegrationConnection(item.id);
      if (result?.success) {
        snackbar.success(`${getDisplayName(integrationName)} connection successful`);
      } else {
        snackbar.error(result?.error || `${getDisplayName(integrationName)} connection test failed`);
      }
    } catch {
      snackbar.error(`Failed to test ${getDisplayName(integrationName)} connection`);
    } finally {
      setTestingConnectionId(null);
    }
  };

  // The tenant's default LLM provider is recorded as the integration's own
  // default_llm_provider config value.
  const isTenantDefault = (item) =>
    (Array.isArray(item?.integration_config_values) ? item.integration_config_values : []).some(
      (v) => v?.name === 'default_llm_provider' && v?.value === 'true'
    );

  const linkedAccounts = (item) => (Array.isArray(item?.integrations_cloud_accounts) ? item.integrations_cloud_accounts : []);

  // Restricted: the caller DOES hold Manage (Write) on this integration —
  // tenant-wide, per-provider, or entry-scoped — but is linked to an account
  // they have no access to at all (neither built-in read/write nor a bound
  // `accounts:Read` custom-role grant — hasAccountsReadGrantOnAccount; a grant
  // on some other module bound to the account, e.g. events, doesn't count).
  // Account access is only the reason to show when it's the actual thing
  // standing between the caller and managing the row; a caller with no
  // Manage grant at all (only the Read/Execute USE grants, or nothing) was
  // never going to manage this row regardless of accounts, so for them it's
  // Read Only, not Restricted — see isReadOnlyIntegration below, which is
  // what actually decides the chip. Mirrors the k8s dashboards' Restricted
  // chip (DashboardView.tsx/CustomDashboards.tsx, restricted_accounts),
  // applied here regardless of integration-level grant shape (including a
  // bare tenant-wide integrations:Write) — intentionally stricter than
  // canRunIntegrationAction on the backend, which currently lets
  // integrations:Write skip the account check entirely. See
  // api-server/services/api/actions_integration_authz.go
  // canRunIntegrationAction / canManageIntegrationProvider before loosening this.
  const isIntegrationRestricted = (item) =>
    canManageIntegration(integrationName, item?.id) &&
    linkedAccounts(item).some(
      (a) =>
        a?.cloud_account_id &&
        !hasReadAccess(a.cloud_account_id) &&
        !hasWriteAccess(a.cloud_account_id) &&
        !hasAccountsReadGrantOnAccount(a.cloud_account_id)
    );

  // A holder of ONLY an entry-scoped grant on a row may Edit/Enable/Disable
  // it but not Delete it. Omitting item.id answers the type/tenant-wide
  // question alone, same for every row of this integrationName.
  const canDeleteIntegration = canManageIntegration(integrationName);

  const getMenuItems = (item) => {
    // Same gate as the Add-integration button below (canManageIntegration). It
    // used to be a bare hasWriteAccess(), which only consults the built-in
    // roles: a pure custom-role holder with integrations:Write could add an
    // integration but got an empty row menu — no Edit, Enable/Disable or Delete
    // on the thing they had just created. A per-provider grant (e.g. Datadog
    // only) counts for its own provider's list. item.id lets an entry-scoped
    // grant (bound to just this one row, via the Integrations tab in the
    // user/group modal) show the menu on that row even without a type-wide grant.
    if (!canManageIntegration(integrationName, item?.id) || isIntegrationRestricted(item)) return [];
    const status = item.status || 'enabled';
    const items = [];
    // Webhook integrations get an Activity Log entry point — the incoming events
    // received on this webhook, plus total/processed counts.
    if (integrationName?.endsWith('_webhook')) {
      items.push({ label: 'Activity Log', id: 'activity_log' });
    }
    if (item?.source === 'agent' && agentManagedIntegrations.includes(integrationName)) {
      if (status === 'disabled') {
        items.push({ label: 'Enable', id: 'enable' });
        // Editing a disabled integration is safe: the config-save path carries
        // no status, so saving keeps it disabled. (The "no Edit when disabled"
        // gap was inherited when enable/disable was added in #26662, not an
        // intentional restriction.) Lets users fix a config before re-enabling.
        items.push({ label: 'Edit', id: 'edit' });
      } else {
        items.push({ label: 'Disable', id: 'disable' });
        items.push({ label: 'Edit', id: 'edit' });
      }
    } else if (item?.source !== 'agent') {
      if (status === 'disabled') {
        items.push({ label: 'Enable', id: 'enable' });
        // Editing a disabled integration is safe: the config-save path carries
        // no status, so saving keeps it disabled. (The "no Edit when disabled"
        // gap was inherited when enable/disable was added in #26662, not an
        // intentional restriction.) Lets users fix a config before re-enabling.
        items.push({ label: 'Edit', id: 'edit' });
      } else {
        items.push({ label: 'Disable', id: 'disable' });
        items.push({ label: 'Edit', id: 'edit' });
      }
      if (!integrationWebhooks.includes(integrationName) && canDeleteIntegration) {
        items.push({ label: 'Delete', id: 'delete' });
      }
      if (integrationName === 'vm_agent' && status !== 'disabled') {
        items.push({ label: 'Regenerate Token', id: 'regenerate' });
      }
      // Setting the default through Edit is not a real option: Save is gated on
      // a passing Test Connection, so it costs a live provider call, and a
      // config whose key has been rotated could never be made default at all.
      // Offered only where it can take effect — a disabled config is skipped by
      // resolution — and hidden once this config already serves every account
      // it is linked to.
      if (isLLMIntegration && status !== 'disabled' && !isTenantDefault(item)) {
        items.push({ label: 'Set as default', id: 'set-default' });
      }
    }
    const isItemTestable = (() => {
      if (!testableConfig.testable) return false;
      if (!testableConfig.testable_when) return true;
      const configValues = item?.integration_config_values || [];
      return Object.entries(testableConfig.testable_when).every(([key, value]) => {
        const cv = configValues.find((c) => c.name === key);
        return cv?.value === value;
      });
    })();
    if (status !== 'disabled' && isItemTestable) {
      items.push({
        label: testingConnectionId === item.id ? 'Testing...' : 'Test Connection',
        id: 'test_connection',
        disabled: testingConnectionId === item.id,
      });
    }
    return items;
  };

  const findAssociatedWorkflowForWebhook = async (item) => {
    if (integrationName !== 'workflow_webhook') return null;
    const configValues = Array.isArray(item?.integration_config_values) ? item.integration_config_values : [];
    const workflowId = configValues.find((c) => c.name === 'workflow_id')?.value;
    if (!workflowId) return null;
    const accountId = item?.integrations_cloud_accounts?.[0]?.cloud_account_id;
    if (!accountId) return null;
    try {
      const response = await apiWorkflow.getWorkflowById(accountId, workflowId);
      return response?.data?.workflow_get || null;
    } catch {
      return null;
    }
  };

  // Sends ONLY the default flag. The save loop upserts the values it is given
  // and never deletes ones it isn't, so omitting provider/model/credentials
  // leaves them untouched — and avoids the trap that the list response redacts
  // secrets to '', which the LLM save path reads as "delete this row".
  // skip_validation is set for the same reason: there are no field values here
  // to validate. The backend clears the previous default itself.
  const setAsDefaultLLM = async (item) => {
    const accountIds = linkedAccounts(item)
      .map((a) => a?.cloud_account_id)
      .filter(Boolean);
    setIsActionLoading(true);
    try {
      const response = await apiIntegrations.addIntegrations({
        integration_id: item.id,
        integration_name: 'llm',
        integration_config_name: item.name,
        account_ids: accountIds,
        source: item?.source || 'user',
        skip_validation: true,
        integration_config_values: [],
        // Makes it the tenant default only; each account keeps its own default.
        llm_tenant_default: true,
      });
      const gqlErrors = response?.data?.errors;
      if (Array.isArray(gqlErrors) && gqlErrors.length > 0) {
        snackbar.error(gqlErrors[0]?.message || 'Failed to set default LLM provider');
        return;
      }
      snackbar.success(`"${item.name}" is now the organisation default LLM`);
      setModalAction(null);
      listIntegrationConfiguration();
    } catch (err) {
      // eslint-disable-next-line no-console
      console.error('ListIntegrations: set default threw', err);
      snackbar.error('Failed to set default LLM provider');
    } finally {
      setIsActionLoading(false);
    }
  };

  const onMenuClick = async (menuItem, item) => {
    if (menuItem.id === 'edit') {
      // AddLLMConfigModal consumes the raw integration row directly; the
      // flatten-into-integration_config_values transform below is what
      // IntegrationDynamicFormModal expects, not the LLM modal.
      if (integrationName === 'LLM') {
        setSelectedIntegration(item);
      } else {
        setSelectedIntegration({
          ...item,
          integration_config_values: {
            ...(item?.integration_config_values || []).reduce((acc, { name, value }) => {
              acc[name] = value;
              return acc;
            }, {}),
            account_id: item?.integrations_cloud_accounts?.map((d) => d.cloud_account_id),
            integration_config_name: item?.name,
          },
          // Secret values arrive blank; the form masks and keeps them by these flags.
          integration_config_has_value: savedConfigFlags(item?.integration_config_values),
        });
      }
      setOpenModal(true);
    } else if (menuItem.id === 'set-default') {
      // Confirmed in the action dialog, which shows which accounts move to it.
      setSelectedIntegration(item);
      setModalAction('set_default');
    } else if (menuItem.id === 'delete' || menuItem.id === 'disable') {
      if (integrationName === 'workflow_webhook') {
        const workflow = await findAssociatedWorkflowForWebhook(item);
        if (workflow) {
          snackbar.error(
            `Cannot ${menuItem.id} this webhook - automation "${workflow.name || workflow.id}" is using it. Remove or update the automation first.`
          );
          return;
        }
      }
      setSelectedIntegration({ ...item });
      setModalAction(menuItem.id);
    } else if (menuItem.id === 'enable') {
      setSelectedIntegration({ ...item });
      setModalAction('enable');
    } else if (menuItem.id === 'regenerate') {
      setSelectedIntegration({ ...item });
      setModalAction('regenerate');
    } else if (menuItem.id === 'test_connection') {
      handleTestConnection(item);
    } else if (menuItem.id === 'activity_log') {
      setActivityLogIntegration(item);
    }
  };

  const handleStatusFilterChange = (e) => {
    setSelectedStatusFilter(e.target.value);
    setCurrentPage(0);
  };

  useEffect(() => {
    apiIntegrations
      .listIntegrationSchema({
        integration_name: integrationName === 'postgres' ? 'postgresql' : integrationName,
        source: 'user',
      })
      .then((res) => {
        const schema = safeJSONParse(res?.data?.data?.integrations_get_schema?.data);
        setTestableConfig({ testable: !!schema?.testable, testable_when: schema?.testable_when || null });
      });
  }, [integrationName]);

  useEffect(() => {
    listIntegrationConfiguration();
  }, [recordsPerPage, currentPage, selectedNameFilter, selectedStatusFilter, integrationName]);

  const parseIntegrationItem = (item) => {
    return {
      ...item,
      integrations_cloud_accounts: safeJSONParse(item?.integrations_cloud_accounts) || [],
      integration_config_values: safeJSONParse(item?.integration_config_values) || [],
    };
  };

  const accountNamesText = (item) => {
    const names = linkedAccounts(item)
      .map((d) => d?.cloud_account_name)
      .filter(Boolean);
    return names.join(', ') || '-';
  };

  // The marker sits on the config's own name rather than in a column, because
  // it is a property of this config, not of any one account it serves: the
  // tenant default, used by every account without its own default.
  const nameCell = (item) => {
    const showDefaultChip = isLLMIntegration && isTenantDefault(item);
    const restricted = isIntegrationRestricted(item);
    // Read Only: listed, but the caller can't manage it, and that isn't
    // already explained by Restricted (an inaccessible linked account) —
    // either a Read-only custom-role grant, or no custom grant at all beyond
    // list visibility.
    const readOnly = !restricted && !canManageIntegration(integrationName, item?.id);
    if (!showDefaultChip && !restricted && !readOnly) {
      return { text: item?.name };
    }
    return {
      component: (
        <Stack direction='row' spacing={0.5} alignItems='center' useFlexGap flexWrap='wrap'>
          <span>{item?.name}</span>
          {showDefaultChip && (
            <>
              <Chip size='sm' variant='tag' tone='success'>
                Default
              </Chip>
              <Tooltip title="Accounts that don't have their own default use this config.">
                <InfoOutlinedIcon sx={{ fontSize: ds.text.body, color: ds.gray[500], cursor: 'help' }} />
              </Tooltip>
            </>
          )}
          {restricted && (
            <Tooltip title="Linked to an account you don't have access to. You can still see it; managing it is blocked until you have access to every account it uses.">
              <Box component='span' sx={{ display: 'inline-flex' }}>
                <Label tone='warning' size='sm' text='Restricted' data-testid={`integration-restricted-${item?.id}`} />
              </Box>
            </Tooltip>
          )}
          {readOnly && <Label tone='neutral' size='sm' text='Read Only' data-testid={`integration-readonly-${item?.id}`} />}
        </Stack>
      ),
    };
  };

  // LLM only: other integration types are one-per-account, so they keep the
  // plain text list and gain nothing from chips. One config can serve many
  // accounts, so only the first few are shown and the rest collapse into a
  // "+N more" chip whose tooltip lists every account.
  const accountChips = (item) => {
    const linked = linkedAccounts(item).filter((a) => a?.cloud_account_name);
    if (linked.length === 0) {
      // No accounts: every account in the organisation can use it.
      return (
        <Chip size='sm' variant='tag' tone='info'>
          Organisation
        </Chip>
      );
    }
    const visible = linked.slice(0, VISIBLE_ACCOUNT_CHIPS);
    const hiddenCount = linked.length - visible.length;
    return (
      <Stack direction='row' spacing={0.5} useFlexGap flexWrap='wrap'>
        {visible.map((acc, i) => (
          <Chip key={`${acc.cloud_account_name}-${i}`} size='sm' variant='tag' tone='neutral'>
            {acc.cloud_account_name}
          </Chip>
        ))}
        {hiddenCount > 0 && (
          <Tooltip
            title={
              <Stack spacing={0.5}>
                {linked.map((acc, i) => (
                  <span key={`${acc.cloud_account_name}-${i}`}>{acc.cloud_account_name}</span>
                ))}
              </Stack>
            }
          >
            <span tabIndex={0} aria-label={`Linked accounts: ${linked.map((acc) => acc.cloud_account_name).join(', ')}`}>
              <Chip size='sm' variant='tag' tone='subtle'>
                {`+${hiddenCount} more`}
              </Chip>
            </span>
          </Tooltip>
        )}
      </Stack>
    );
  };

  // Webhook receiver URL cell: truncated to one line with the full URL on hover,
  // plus a copy button — the same URL the Add/Edit modal hands out on creation.
  const webhookUrlCell = (item) => {
    const url = buildWebhookUrl(integrationName, getWebhookToken(item.integration_config_values));
    if (!url) {
      return { text: '-' };
    }
    return {
      component: (
        <Stack direction='row' spacing={0.5} alignItems='center'>
          <Tooltip title={url}>
            <Typography
              sx={{
                fontSize: ds.text.small,
                color: ds.gray[600],
                overflow: 'hidden',
                textOverflow: 'ellipsis',
                whiteSpace: 'nowrap',
                maxWidth: ds.space.mul(1, 70),
              }}
            >
              {url}
            </Typography>
          </Tooltip>
          <CopyButton text={url} size='sm' toastMessage='Webhook URL copied' />
        </Stack>
      ),
    };
  };

  // Whether the integration last worked, from signals the server already stores
  // (#42309). Status above is only the on/off state.
  const healthCell = (item) => {
    const summary = summarizeIntegrationHealth(item);
    const lines = [summary.reason, summary.checkedAt ? `Last checked ${dayjs(summary.checkedAt).fromNow()}` : ''].filter(Boolean);
    const perAccount = summary.scopes.length > 1 ? summary.scopes : [];
    const title =
      lines.length > 0 || perAccount.length > 0 ? (
        <Stack spacing={0.5}>
          {lines.map((line, i) => (
            <span key={`line-${i}`}>{line}</span>
          ))}
          {perAccount.map((scope, i) => (
            <span key={`scope-${i}`}>{`${scope.name}: ${scope.label}${scope.reason ? ` (${scope.reason})` : ''}`}</span>
          ))}
        </Stack>
      ) : (
        ''
      );
    const pill = <Label tone={summary.tone}>{summary.label}</Label>;
    return title ? (
      <Tooltip title={title}>
        <span tabIndex={0} data-testid={`integration-health-${item.id}`}>
          {pill}
        </span>
      </Tooltip>
    ) : (
      <span data-testid={`integration-health-${item.id}`}>{pill}</span>
    );
  };

  const buildIntegrationRow = (item) => {
    const connectionInfoCell = {
      text: getConnectionInfo(integrationName === 'postgres' ? 'postgresql' : integrationName, item.integration_config_values),
    };
    const baseRow = [
      nameCell(item),
      ...(isLLMGateway ? [] : [isLLMIntegration ? { component: accountChips(item) } : { text: accountNamesText(item) }]),
      { text: item?.source == 'agent' ? 'agent' : item?.created_by_display_name || '-' },
      { text: item?.source == 'agent' ? 'agent' : item?.updated_by_display_name || '-' },
      { component: <Label text={item.status || '-'} /> },
      ...(showHealth ? [{ component: healthCell(item) }] : []),
      {
        component: <ThreeDotsMenu sx={{ ...action.primary }} menuItems={getMenuItems(item)} data={item} onMenuClick={onMenuClick} />,
      },
    ];
    if (showWebhookUrl) {
      return [baseRow[0], webhookUrlCell(item), ...baseRow.slice(1)];
    }
    if (hideConnectionInfo) {
      return baseRow;
    }
    return [baseRow[0], connectionInfoCell, ...baseRow.slice(1)];
  };

  // Derive tableData from source state to avoid stale async updates
  const tableData = useMemo(
    () => integrationData.map(buildIntegrationRow),
    [integrationData, agentHealthMap, testingConnectionId, testableConfig, integrationName]
  );

  const listIntegrationConfigurationById = (id) => {
    apiIntegrations.listIntegrations({ id, limit: 1, offset: 0, withIntegrationHealth: showHealth }).then((res) => {
      const integrations = res?.data?.data?.integrations_list?.rows || [];
      if (integrations?.length > 0) {
        const updated = parseIntegrationItem(integrations[0]);
        setIntegrationData((prev) => prev.map((item) => (item.id === id ? updated : item)));
      }
    });
  };

  const fetchAgentHealth = () => {
    k8sApi.getAgentHealth({ type: 'proxy' }).then((res) => {
      const healthData = res?.data || [];
      const healthMap = {};
      for (const agent of healthData) {
        if (agent.cloud_account_id) {
          healthMap[agent.cloud_account_id] = agent;
        }
      }
      setAgentHealthMap(healthMap);
    });
  };

  const listIntegrationConfiguration = () => {
    setLoading(true);
    apiIntegrations
      .listIntegrations({
        type: integrationName === 'postgres' ? 'postgresql' : integrationName === 'ES' ? 'ES' : integrationName.toLowerCase(),
        limit: recordsPerPage,
        offset: currentPage * recordsPerPage,
        name: selectedNameFilter || undefined,
        status: selectedStatusFilter || undefined,
        withIntegrationHealth: showHealth,
      })
      .then((res) => {
        setLoading(false);
        const rawIntegrations = res?.data?.data?.integrations_list?.rows || [];
        setTotalCount(res?.data?.data?.integrations_aggregate?.rows?.[0]?.count || 0);
        const integrations = rawIntegrations.map(parseIntegrationItem);
        setIntegrationData(integrations);
        if (integrationName === 'vm_agent' && integrations.length > 0) {
          fetchAgentHealth();
        }
      })
      .finally(() => {
        setLoading(false);
        setLoadedFor(integrationName);
      });
  };

  const closeModal = (trigger) => {
    setOpenModal(false);
    setSelectedIntegration({});
    if (trigger) {
      if (selectedIntegration.name) {
        snackbar.success(`${getDisplayName(integrationName)} account updated successfully`);
      } else {
        snackbar.success(`${getDisplayName(integrationName)} account created successfully`);
      }
      listIntegrationConfiguration();
    }
  };

  const handleDelete = () => {
    if (!selectedIntegration.name) {
      snackbar.error(`Name is missing`);
      return;
    }
    const requestBody = {
      integration_config_name: selectedIntegration.name,
      integration_name: integrationName == 'postgres' ? 'postgresql' : integrationName,
      source: 'user',
    };
    setIsActionLoading(true);
    apiIntegrations
      .deleteIntegrations(requestBody)
      .then((res) => {
        const response = res?.data?.data?.integrations_delete_config?.status || '';
        if (response == 'success') {
          snackbar.success(`Deleted the ${integrationName} subscription`);
          setModalAction(null);
          listIntegrationConfiguration();
        } else {
          snackbar.error(`Failed to delete the ${getDisplayName(integrationName)} subscription - ${parseHttpResponseBodyMessage(res?.data)}`);
        }
      })
      .finally(() => {
        setIsActionLoading(false);
      });
  };

  const handleStatusChange = () => {
    if (!selectedIntegration.name) {
      snackbar.error(`Name is missing`);
      return;
    }
    const requestBody = {
      integration_config_name: selectedIntegration.name,
      integration_name: integrationName == 'postgres' ? 'postgresql' : integrationName.toLowerCase(),
      integration_config_status: (selectedIntegration.status || 'enabled') == 'enabled' ? 'disabled' : 'enabled',
      // The agent's own row and a hand-added one can share type and name.
      source: selectedIntegration?.source || 'user',
    };
    setIsActionLoading(true);
    apiIntegrations
      .updateIntegrationStatus(requestBody)
      .then((res) => {
        const response = res?.data?.data?.integrations_update_status?.status || '';
        if (response == 'success') {
          snackbar.success(`${(selectedIntegration.status || 'enabled') == 'enabled' ? 'Disabled' : 'Enabled'} the ${integrationName} subscription`);
          setModalAction(null);
          listIntegrationConfiguration();
        } else {
          snackbar.error(`Failed to disable the ${getDisplayName(integrationName)} subscription - ${parseHttpResponseBodyMessage(res?.data)}`);
        }
      })
      .finally(() => {
        setIsActionLoading(false);
      });
  };

  const handleRegenerate = () => {
    const accountId = selectedIntegration?.integrations_cloud_accounts?.[0]?.cloud_account_id;
    if (!accountId) {
      snackbar.error('No account associated with this agent');
      return;
    }
    setIsActionLoading(true);
    apiAccount
      .generateAgentToken(accountId, 'proxy')
      .then((res) => {
        const data = res?.data?.data?.agents_create_token;
        if (data?.access_secret) {
          setRegeneratedCredentials({
            accessKey: data.access_key,
            accessSecret: data.access_secret,
          });
          setModalAction(null);
        } else {
          snackbar.error('Failed to regenerate token');
        }
      })
      .catch(() => {
        snackbar.error('Failed to regenerate token');
      })
      .finally(() => {
        setIsActionLoading(false);
      });
  };

  const handleConfirmationClose = () => {
    setModalAction(null);
    setSelectedIntegration({});
  };

  // An LLM config's delete, disable or enable can move accounts to another LLM
  // or leave them with none; the backend reports which before the user confirms,
  // and refuses the change when accounts would be left with no LLM.
  const [llmImpact, setLlmImpact] = useState(null);
  const llmImpactOp = modalAction === 'set_default' ? 'save' : ['delete', 'disable', 'enable'].includes(modalAction) ? modalAction : null;
  const llmImpactApplies = isLLMIntegration && !!llmImpactOp && !!selectedIntegration?.id;
  const llmImpactAccountKey = linkedAccounts(selectedIntegration)
    .map((a) => a?.cloud_account_id)
    .filter(Boolean)
    .join(',');
  useEffect(() => {
    const op = llmImpactOp;
    if (!llmImpactApplies) {
      setLlmImpact(null);
      return;
    }
    let cancelled = false;
    setLlmImpact({ loading: true });
    const accountIds = llmImpactAccountKey ? llmImpactAccountKey.split(',') : [];
    apiIntegrations
      .checkLLMDefaults({
        op,
        integration_id: selectedIntegration.id,
        ...(op === 'save' && { account_ids: accountIds, llm_tenant_default: true }),
      })
      .then((report) => !cancelled && setLlmImpact(report ? { report } : { error: 'Could not check which accounts this affects' }))
      .catch((err) => !cancelled && setLlmImpact({ error: err?.message || 'Could not check which accounts this affects' }));
    return () => {
      cancelled = true;
    };
  }, [llmImpactApplies, llmImpactOp, selectedIntegration?.id, llmImpactAccountKey]);
  const llmChangeRefused = (llmImpact?.report?.blocked || []).length > 0;
  // Before the check starts, llmImpact is still null: treat that as loading.
  const llmChangeBlocked = llmImpactApplies && (!llmImpact || llmImpact.loading || !!llmImpact.error || llmChangeRefused);

  // otel_clickhouse is still agent-only: it has no user-configurable form, so there is
  // nothing for an Add button to open. Loki and Prometheus have both left that list —
  // each can now be connected directly.
  const canAddAccount = integrationName != 'otel_clickhouse' && canManageIntegration(integrationName);

  const addAccountButton = canAddAccount ? (
    <DsButton
      id={`add-${toKebabCase(integrationName)}-account-btn`}
      tone='primary'
      size='md'
      icon={<AddIcon sx={{ fontSize: 18 }} />}
      onClick={() => {
        setSelectedIntegration({});
        setOpenModal(true);
      }}
      aria-label={`Add ${integrationName} Account`}
    >
      {`Add ${getDisplayName(integrationName)} Account`}
    </DsButton>
  ) : undefined;

  // Providers whose header carries a "how do I get these values" guide.
  const setupGuideIntegration =
    integrationName === 'splunk_observability_platform'
      ? 'Splunk Observability Cloud'
      : integrationName === 'splunk_enterprise'
      ? 'Splunk Enterprise'
      : integrationName === 'solarwinds'
      ? 'SolarWinds Observability'
      : '';

  // Swap the filter bar + table for a "connect your first account" prompt only when the
  // list is empty with the filters untouched. A zero-row result the user filtered their
  // way into keeps the toolbar, otherwise clearing that filter is unreachable. Known
  // edge: status defaults to Enabled, so a tenant whose only configs are disabled sees
  // this prompt too.
  const showConnectPrompt = hasLoaded && !loading && totalCount === 0 && !selectedNameFilter && !selectedStatusFilter;

  // When the default status filter hides everything, fall back to "all statuses" once
  // before declaring the screen empty. Without this a tenant whose only configs are
  // disabled sees the connect prompt — with no filter left on screen to clear, its
  // disabled configs would be unreachable from the UI.
  // Tagged for the same reason as `loadedFor`: a plain boolean would stay true
  // after a swap and skip this fallback for every later integration in the session.
  const relaxedFor = useRef(null);
  useEffect(() => {
    if (!hasLoaded || loading || relaxedFor.current === integrationName) {
      return;
    }
    if (totalCount === 0 && !selectedNameFilter && selectedStatusFilter) {
      relaxedFor.current = integrationName;
      setSelectedStatusFilter('');
      setCurrentPage(0);
    }
  }, [hasLoaded, loading, totalCount, selectedNameFilter, selectedStatusFilter, integrationName]);

  const handleConfirmationSubmit = () => {
    if (modalAction === 'delete') {
      handleDelete();
    } else if (modalAction === 'disable' || modalAction == 'enable') {
      handleStatusChange();
    } else if (modalAction === 'regenerate') {
      handleRegenerate();
    } else if (modalAction === 'set_default') {
      setAsDefaultLLM(selectedIntegration);
    }
  };

  return (
    <>
      <VmAgentCredentialsDialog
        open={!!regeneratedCredentials}
        onClose={() => setRegeneratedCredentials(null)}
        accessKey={regeneratedCredentials?.accessKey}
        accessSecret={regeneratedCredentials?.accessSecret}
      />
      <WebhookActivityLogModal open={!!activityLogIntegration} onClose={() => setActivityLogIntegration(null)} integration={activityLogIntegration} />
      {integrationName === 'solarwinds' && (
        <Modal
          handleClose={() => setOpenSetupGuide(false)}
          title={
            <Typography component='h2' variant='h6' fontWeight={ds.weight.semibold}>
              SolarWinds Observability Setup Guide
            </Typography>
          }
          open={openSetupGuide}
          width='md'
          confirmText='Close'
          onConfirm={() => setOpenSetupGuide(false)}
          isCancelRequired={false}
        >
          <Stack spacing={ds.space[4]} sx={{ fontSize: ds.text.bodyLg }}>
            <Typography variant='subtitle2' fontWeight={ds.weight.semibold}>
              Step 1: Choose your Data Center Region
            </Typography>
            <Typography variant='body2' component='div'>
              Your region is visible in the URL when you log in to SolarWinds Observability (e.g. <code>my.ap-01.cloud.solarwinds.com</code>).
              Available regions:
              <ul style={{ paddingLeft: ds.space[4], marginTop: ds.space[1] }}>
                <li>
                  <code>na-01</code> — North America 1
                </li>
                <li>
                  <code>na-02</code> — North America 2
                </li>
                <li>
                  <code>eu-01</code> — Europe 1
                </li>
                <li>
                  <code>ap-01</code> — Asia Pacific 1
                </li>
              </ul>
            </Typography>
            <Typography variant='subtitle2' fontWeight={ds.weight.semibold}>
              Step 2: Create an API Access Token
            </Typography>
            <Typography variant='body2' component='div'>
              <ol style={{ paddingLeft: ds.space[4], marginTop: ds.space[1] }}>
                <li>Log in to SolarWinds Observability</li>
                <li>
                  Go to <strong>Settings → API Tokens</strong>
                </li>
                <li>
                  Click <strong>Add Token</strong>, select the <strong>API Access</strong> scope (not Ingestion)
                </li>
                <li>Copy the generated token value</li>
              </ol>
            </Typography>
            <Typography variant='body2' sx={{ color: 'text.secondary' }}>
              Enter the <strong>Data Center Region</strong> and <strong>API Access Token</strong> in the form above to connect{' '}
              {`${getBrandTitle()} to your SolarWinds account.`}
            </Typography>
          </Stack>
        </Modal>
      )}
      {integrationName === 'splunk_observability_platform' && (
        <Modal
          handleClose={() => setOpenSetupGuide(false)}
          title={
            <Typography component='h2' variant='h6' fontWeight={ds.weight.semibold}>
              Splunk Observability Cloud Setup Guide
            </Typography>
          }
          open={openSetupGuide}
          width='md'
          confirmText='Close'
          onConfirm={() => setOpenSetupGuide(false)}
          isCancelRequired={false}
        >
          <Stack spacing={ds.space[4]} sx={{ fontSize: ds.text.bodyLg }}>
            <Typography variant='subtitle2' fontWeight={ds.weight.semibold}>
              Step 1: Find your Realm
            </Typography>
            <Typography variant='body2' component='div'>
              The realm identifies your Splunk Observability Cloud region (e.g. <code>us1</code>, <code>us0</code>, <code>eu0</code>).
              <ol style={{ paddingLeft: ds.space[4], marginTop: ds.space[1] }}>
                <li>Log in to Splunk Observability Cloud</li>
                <li>
                  Go to <strong>Settings → Organizations</strong> and note the <strong>Realm</strong> value
                </li>
              </ol>
            </Typography>
            <Typography variant='subtitle2' fontWeight={ds.weight.semibold}>
              Step 2: Create an Organization Access Token
            </Typography>
            <Typography variant='body2' component='div'>
              <ol style={{ paddingLeft: ds.space[4], marginTop: ds.space[1] }}>
                <li>
                  Go to <strong>Settings → Access Tokens</strong>
                </li>
                <li>
                  Click <strong>New Token</strong>, give it a name, and select the <strong>API</strong> authorization scope
                </li>
                <li>Copy the generated token value</li>
              </ol>
            </Typography>
            <Typography variant='body2' sx={{ color: 'text.secondary' }}>
              Enter the <strong>Realm</strong> and <strong>Access Token</strong> in the form above to connect{' '}
              {`${getBrandTitle()} to your Splunk Observability Cloud account.`}
            </Typography>
          </Stack>
        </Modal>
      )}
      {integrationName === 'splunk_enterprise' && (
        <Modal
          handleClose={() => setOpenSetupGuide(false)}
          title={
            <Typography component='h2' variant='h6' fontWeight={ds.weight.semibold}>
              Splunk Enterprise Setup Guide
            </Typography>
          }
          open={openSetupGuide}
          width='md'
          confirmText='Close'
          onConfirm={() => setOpenSetupGuide(false)}
          isCancelRequired={false}
        >
          <Stack spacing={ds.space[4]} sx={{ fontSize: ds.text.bodyLg }}>
            <Typography variant='body2' sx={{ color: 'text.secondary' }}>
              This is for Splunk Enterprise and Splunk Cloud Platform, which are queried with SPL. For Splunk Observability Cloud (SignalFx), use the
              separate <strong>Splunk Observability Cloud</strong> integration instead.
            </Typography>
            <Typography variant='subtitle2' fontWeight={ds.weight.semibold}>
              Step 1: Find your management endpoint
            </Typography>
            <Typography variant='body2' component='div'>
              {getBrandTitle()} talks to the management port, not the web UI.
              <ul style={{ paddingLeft: ds.space[4], marginTop: ds.space[1] }}>
                <li>
                  Use <code>https://&lt;host&gt;:8089</code> — port <code>8089</code>, not <code>8000</code>
                </li>
                <li>
                  On Kubernetes this is the <code>splunk-&lt;name&gt;-standalone-service</code> service in your Splunk namespace
                </li>
              </ul>
            </Typography>
            <Typography variant='subtitle2' fontWeight={ds.weight.semibold}>
              Step 2: Create a least-privilege role and user
            </Typography>
            <Typography variant='body2' component='div'>
              {getBrandTitle()} only ever reads, so give it a role that can only read.
              <ol style={{ paddingLeft: ds.space[4], marginTop: ds.space[1] }}>
                <li>
                  Go to <strong>Settings → Roles</strong> and create a role with the <code>search</code> capability only
                </li>
                <li>
                  Set <strong>Indexes searched by default</strong> to empty and restrict <strong>Indexes</strong> to the indexes below
                </li>
                <li>
                  Create a user in that role under <strong>Settings → Users</strong>
                </li>
              </ol>
            </Typography>
            <Typography variant='subtitle2' fontWeight={ds.weight.semibold}>
              Step 3: Create an authentication token
            </Typography>
            <Typography variant='body2' component='div'>
              <ol style={{ paddingLeft: ds.space[4], marginTop: ds.space[1] }}>
                <li>
                  Go to <strong>Settings → Tokens</strong> and enable token authentication if it is off
                </li>
                <li>
                  Click <strong>New Token</strong>, select the user from Step 2, and copy the token value
                </li>
                <li>Basic auth with a username and password also works if token auth is unavailable</li>
              </ol>
            </Typography>
            <Typography variant='subtitle2' fontWeight={ds.weight.semibold}>
              Step 4: Name the indexes
            </Typography>
            <Typography variant='body2' component='div'>
              Every search {getBrandTitle()} runs is pinned to one of these indexes. If you ingest with the Splunk Distribution of the OpenTelemetry
              Collector, they are the indexes set as <code>splunkPlatform.index</code>, <code>splunkPlatform.metricsIndex</code> and{' '}
              <code>splunkPlatform.tracesIndex</code> in that chart.
              <ul style={{ paddingLeft: ds.space[4], marginTop: ds.space[1] }}>
                <li>
                  <strong>Log index</strong> (commonly <code>otel_logs</code>) — required. Backs Query Log and Log Groups.
                </li>
                <li>
                  <strong>Metric index</strong> (commonly <code>otel_metrics</code>) — must be created with <code>datatype=metric</code>, which is not
                  the default. Backs Query Metrics.
                </li>
                <li>
                  <strong>Trace index</strong> (commonly <code>otel_traces</code>) — an ordinary event index holding spans. Backs Traces and Trace
                  Group.
                </li>
              </ul>
              Leave the metric or trace index empty if this Splunk holds no metrics or spans: those tabs then stay disabled rather than searching an
              index with nothing in it. Whichever indexes you name must also be in the role&apos;s allowed list from Step 2.
            </Typography>
            <Typography variant='body2' sx={{ color: 'text.secondary' }}>
              The Splunk Operator for Kubernetes issues a self-signed certificate by default. If {getBrandTitle()} cannot verify it, enable{' '}
              <strong>Skip TLS certificate verification</strong> in the form above.
            </Typography>
          </Stack>
        </Modal>
      )}
      <Modal
        handleClose={isActionLoading ? () => {} : handleConfirmationClose}
        title={
          <Typography component='h2' variant='h6' fontWeight={ds.weight.semibold}>
            {`${snakeToTitleCase(modalAction || '')} ${getDisplayName(integrationName)} Integration: ${selectedIntegration.name}`}
          </Typography>
        }
        open={!!modalAction}
        width='md'
        loader={isActionLoading}
        actionButtons={
          <>
            <DsButton id='integration-action-cancel-btn' tone='secondary' onClick={handleConfirmationClose} disabled={isActionLoading}>
              {llmChangeRefused ? 'Close' : 'Cancel'}
            </DsButton>
            {!llmChangeRefused && (
              <DsButton
                id='integration-action-confirm-btn'
                tone={modalAction === 'delete' || modalAction === 'disable' ? 'danger' : 'primary'}
                loading={isActionLoading}
                disabled={llmChangeBlocked}
                onClick={handleConfirmationSubmit}
              >
                {modalAction ? snakeToTitleCase(modalAction) : 'Submit'}
              </DsButton>
            )}
          </>
        }
      >
        <>
          {llmChangeRefused
            ? null
            : modalAction === 'regenerate'
            ? 'Are you sure you want to regenerate the token? Existing agent connections will stop working until updated with new credentials.'
            : modalAction === 'set_default'
            ? `Make "${selectedIntegration.name}" the organisation default LLM? Accounts without their own default will use it.`
            : isLLMIntegration
            ? `${snakeToTitleCase(modalAction || '')} ${selectedIntegration.name}?`
            : `Are you sure you want to ${modalAction} this "${selectedIntegration.name}" - "${getDisplayName(integrationName)}" integration?`}
          {llmImpact && (
            <Box data-testid='integration-action-llm-impact' sx={{ mt: llmChangeRefused ? 0 : ds.space[4] }}>
              {llmImpact.loading && (
                <Typography sx={{ fontSize: ds.text.body, color: ds.gray[600] }}>Checking which accounts this affects…</Typography>
              )}
              {llmImpact.error && <Typography sx={{ fontSize: ds.text.body, color: ds.gray[700] }}>{llmImpact.error}</Typography>}
              <LLMDefaultsSummary report={llmImpact.report} action={modalAction === 'set_default' ? undefined : modalAction} />
            </Box>
          )}
          {(modalAction === 'delete' || modalAction === 'disable') && integrationsWithCautionMessage.includes(integrationName) ? (
            <Box sx={{ mt: ds.space[4], mb: ds.space[2], display: 'flex', flexDirection: 'column' }}>
              <Typography variant='subtitle1' sx={{ fontSize: ds.text.bodyLg }}>
                Caution:
              </Typography>
              <Box
                sx={{
                  mt: ds.space[4],
                  mb: ds.space[6],
                  p: ds.space[4],
                  borderRadius: ds.radius.lg,
                  border: `1px solid ${ds.gray[300]}`,
                  overflowY: 'auto',
                  maxHeight: ds.space.mul(1, 25),
                }}
              >
                <Typography sx={{ textAlign: 'justify' }}>
                  {`Deleting the ${snakeToTitleCase(
                    integrationName
                  )} subscription token may disrupt active integrations and prevent critical alerts from being delivered. If this token is configured in any application, it will no longer receive event notifications from ${snakeToTitleCase(
                    integrationName
                  )}. Ensure that the token is not in use before proceeding with deletion. 🚨`}
                </Typography>
              </Box>
            </Box>
          ) : // --- CHANGED ---
          modalAction === 'delete' && integrationName === 'confluence' ? (
            <span>{` Deleting the confluence integration will lead to loss of documentation access. 🚨`}</span>
          ) : null}
          {/* --- END CHANGE --- */}
        </>
      </Modal>

      {integrationName === 'LLM' ? (
        // LLM uses the custom modal (tier overrides + per-agent overrides +
        // dynamic agent list + secret reveal). The generic dynamic form
        // can't express these capabilities.
        //
        // onClose passes trigger=false so ListIntegrations.closeModal does
        // not emit its generic "<integration> account updated/created"
        // snackbar on plain dismiss. AddLLMConfigModal emits its own
        // success snackbar from within its save handler, then calls
        // onSaved — that's the only signal we need to refetch.
        <AddLLMConfigModal
          open={openModal}
          onClose={() => closeModal(false)}
          editData={selectedIntegration && selectedIntegration.id ? selectedIntegration : null}
          // Full-list refetch on save (not the by-id PATCH that
          // IntegrationDynamicFormModal uses): AddLLMConfigModal calls
          // onSaved() with no arguments, and we want both CREATE (new row
          // appears) and UPDATE (existing row's fields refresh) to surface
          // immediately without staleness. The by-id callback was a no-op
          // here because it expects an id arg the modal doesn't pass.
          onSaved={listIntegrationConfiguration}
          accountId={llmModalAccountId}
        />
      ) : (
        <IntegrationDynamicFormModal
          openModal={openModal}
          handleClose={closeModal}
          integrationName={integrationName == 'postgres' ? 'postgresql' : integrationName}
          title={selectedIntegration.name ? `Edit ${getDisplayName(integrationName)} Account` : `Add ${getDisplayName(integrationName)} Account`}
          subtitle={getIntegrationDescription(integrationName)}
          integrationData={integrationData}
          editData={selectedIntegration || {}}
          listIntegrationConfigurationById={listIntegrationConfigurationById}
        />
      )}
      <ListingLayout id={`${integrationName}-integrations`}>
        <ListingLayout.Header
          icon={<CloudProviderIcon cloud_provider={integrationName} width={ds.space[5]} height={ds.space[5]} />}
          title={
            <Stack direction='row' alignItems='center' spacing={1}>
              <span>{getDisplayName(integrationName)}</span>
              {setupGuideIntegration && (
                <Tooltip title={`View ${setupGuideIntegration} setup guide`}>
                  <span>
                    <DsButton
                      tone='ghost'
                      composition='icon-only'
                      size='xs'
                      icon={<InfoOutlinedIcon sx={{ fontSize: ds.text.title }} />}
                      aria-label={`View ${setupGuideIntegration} setup guide`}
                      onClick={() => setOpenSetupGuide(true)}
                    />
                  </span>
                </Tooltip>
              )}
            </Stack>
          }
          description={getIntegrationDescription(integrationName)}
          actions={hasLoaded && totalCount > 0 ? addAccountButton : undefined}
        />
        {showConnectPrompt ? (
          <ListingLayout.Body padding={ds.space[5]}>
            <EmptyState
              id={`${integrationName}-no-accounts`}
              icon={<LinkOutlinedIcon sx={{ fontSize: 20 }} />}
              title={`No ${getDisplayName(integrationName)} accounts connected`}
              description={getIntegrationDescription(integrationName)}
              action={
                canAddAccount
                  ? {
                      id: `add-${toKebabCase(integrationName)}-account-btn`,
                      label: `Add ${getDisplayName(integrationName)} Account`,
                      onClick: () => {
                        setSelectedIntegration({});
                        setOpenModal(true);
                      },
                      icon: <AddIcon sx={{ fontSize: 16 }} />,
                    }
                  : undefined
              }
            />
          </ListingLayout.Body>
        ) : (
          <>
            <ListingLayout.Toolbar actions={<RefreshButton id={'integrations-refresh'} onRefresh={listIntegrationConfiguration} loading={loading} />}>
              {(() => {
                const statusOptions = [
                  { label: 'Enabled', value: 'enabled' },
                  { label: 'Disabled', value: 'disabled' },
                ];
                const selectedStatusOption = statusOptions.find((o) => o.value === selectedStatusFilter) ?? null;
                return (
                  <FilterDropdown
                    id={`${integrationName}-status-filter`}
                    label='Status'
                    options={statusOptions}
                    value={selectedStatusOption}
                    onSelect={(_e, item) => handleStatusFilterChange({ target: { value: item?.value || '' } })}
                  />
                );
              })()}
              <SearchInput
                id={`${integrationName}-name-search`}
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
                id={`${integrationName}`}
                loading={loading}
                tableData={tableData}
                headers={headers}
                totalRows={totalCount}
                rowsPerPage={recordsPerPage}
                pageNumber={currentPage + 1}
                onPageChange={(page, limit) => {
                  setCurrentPage(page - 1);
                  setRecordsPerPage(limit);
                }}
              />
            </ListingLayout.Body>
          </>
        )}
      </ListingLayout>
    </>
  );
};

export default withAccountGuard(ListIntegrations, { hideContent: true });
