import React, { useEffect, useMemo, useState } from 'react';
import { ListingLayout } from '@ui/ListingLayout';
import FilterDropdown from '@ui/FilterDropdown';
import CustomDateTimeRangePicker from '@shared/widgets/CustomDateTimeRangePicker';
import DownloadButton from '@shared/buttons/DownloadButton';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import CustomTable2, { ExpandedRowComponent } from '@shared/tables/CustomTable2';
import apiAudits from '@api1/audits';
import Datetime from '@shared/format/Datetime';
import Text from '@shared/format/Text';
import { Label } from '@ui/Label';
import { getSpecificTime } from '@lib/datetime';
import CopyButton from '@shared/buttons/CopyButton';
import capitalize from 'lodash/capitalize';
import { Box } from '@mui/material';
import CommandExecutionDetail from '@components/cloudaccount/CommandExecutionDetail';

import {
  convertToReadableFormat,
  formatUserRoleName,
  formatSLOAuditMessage,
  formatActionNameForAuditMessage,
  formatAuditActor,
  snakeToTitleCase,
} from 'src/utils/common';
import apiUser from '@api1/user';
import { Link } from '@ui/Link';
import { beeLabel, isBeeAccount } from '@lib/userKind';
import Tooltip from '@ui/Tooltip';
import CodeMirrorDiffViewer from '@shared/viewers/DiffViewer';
import {
  CategoryListing,
  DEFAULT_PROVIDER_EVENT_TYPE,
  EventListing,
  defaultProviderAuditSummary,
  defaultProviderAuditTarget,
  parseAuditLogParams,
  isCloudAccessRecord,
  cloudAccessContext,
  cloudCredentialsSummary,
  cloudAccessUserLabel,
} from './common';
import { toast as snackbar } from '@ui/Toast';
import { Card } from '@ui/Card';
import RefreshButton from '@shared/buttons/RefreshButton';
import useRefresh from '@hooks/useRefresh';

const headers = [
  'User',
  'Summary',
  'Category/Type',
  { name: 'Action', width: '10%' },
  { name: 'Status', width: '10%' },
  { name: 'Created At', width: '10%' },
  { name: 'Target', width: '10%' },
];

// formatStateForDiff renders a stored state value for the diff viewer.
// Most event types store JSON; some (e.g. RESOURCE_ACTION) store a plain
// string like "STOPPED" — render those as-is rather than producing an empty
// pane via a failed JSON.parse.
const formatStateForDiff = (state) => {
  if (!state) {
    return '';
  }
  const trimmed = state.trim();
  if (trimmed.startsWith('{') || trimmed.startsWith('[')) {
    try {
      return JSON.stringify(JSON.parse(state), null, 2);
    } catch (e) {
      console.error(e);
      return state;
    }
  }
  return state;
};

// Account-level audit rows are still stored under the legacy 'TENANTS' category
// (backend audit.EventCategoryTenant). The product terminology is now
// "Account", so normalize the category for display only — the stored value is
// left untouched so historical rows stay filterable.
const normalizeAuditCategory = (category) => ((category || '').toUpperCase() === 'TENANTS' ? 'ACCOUNTS' : category);

const CommandTab = (option, query, _row) => {
  let attr = {};
  try {
    attr = JSON.parse(query.data?.event_attr || '{}') || {};
  } catch (e) {
    console.error(e);
  }

  return (
    <Card sx={{ padding: 'var(--ds-space-4) var(--ds-space-5)' }}>
      <CommandExecutionDetail commands={Array.isArray(attr.commands) ? attr.commands : []} status={query.data?.event_status} />
    </Card>
  );
};

const AuditExpandedComponent = ({ row, tabOptions, isExpanded, tabPadding }) => {
  let isCliExecute = false;
  for (const cell of row || []) {
    const eventType = cell?.drilldownQuery?.data?.event_type;
    if (eventType === 'CLI_EXECUTE') {
      isCliExecute = true;
    }
  }
  const visibleTabs = (tabOptions || []).filter((tab) => tab.key !== 'audit-command' || isCliExecute);
  return <ExpandedRowComponent row={row} tabOptions={visibleTabs} isExpanded={isExpanded} tabPadding={tabPadding} />;
};

const DiffTab = (option, query, _row) => {
  const currentStateString = formatStateForDiff(query.data.event_state);
  const prevStateString = formatStateForDiff(query.data.event_prev_state);

  return (
    <Card sx={{ padding: 'var(--ds-space-4) var(--ds-space-5)' }}>
      <CodeMirrorDiffViewer
        originalCode={prevStateString}
        newCode={currentStateString}
        leftLabel={
          <>
            <span style={{ margin: 10, fontWeight: 'var(--ds-font-weight-medium)' }}>Previous State</span>
            <CopyButton text={prevStateString} />
          </>
        }
        rightLabel={
          <>
            <span style={{ margin: 10, fontWeight: 'var(--ds-font-weight-medium)' }}>Current State</span>
            <CopyButton text={currentStateString} />
          </>
        }
      />
    </Card>
  );
};

const AUTH_PROVIDER_LABELS = {
  saml: 'SAML',
  ldap: 'LDAP',
  email: 'Magic Link',
  credentials: 'Password',
  'azure-ad': 'Azure AD',
  'azure-ad-b2c': 'Azure AD B2C',
  onelogin: 'OneLogin',
};

const renderAccountGroupIcon = (provider) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />;

export const AuditsTable = () => {
  const auditsTableId = 'audits-table';

  // Filters handed over by a deep link (see buildAuditLogUrl). Read once on mount to
  // seed the filter bar, which stays editable; without params this is the default view.
  const [linked] = useState(() => parseAuditLogParams(typeof window === 'undefined' ? '' : window.location.search));

  const [offset, setOffset] = useState(0);
  const [limit, setLimit] = useState(apiUser.getUserPreferencesTablePageSize());
  const [data, setData] = useState([]);
  const [totalRows, setTotalRows] = useState(0);
  const [selectedStatus, setSelectedStatus] = useState('');
  const [selectedCategory, setSelectedCategory] = useState(linked.category);
  const [selectedCategoryType, setSelectedCategoryType] = useState('');
  const [selectedAction, setSelectedAction] = useState('');
  const [selectedTarget, setSelectedTarget] = useState(linked.target);
  const [userFilter, setUserFilter] = useState([]);
  const [usersLoaded, setUsersLoaded] = useState(false);
  const [usersMap, setUsersMap] = useState({});
  const [displayNameMap, setDisplayNameMap] = useState({});
  const [selectedUser, setSelectedUser] = useState('');
  const [accountFilter, setAccountFilter] = useState([]);
  const [selectedAccount, setSelectedAccount] = useState(linked.accountId);
  const [loading, setLoading] = useState(false);
  const { refreshKey, refresh, beginRequest } = useRefresh();
  const [dateRange, setDateRange] = useState({
    startDate: linked.startDate ?? getSpecificTime(1440),
    endDate: linked.endDate ?? new Date().getTime(),
  });

  useEffect(() => {
    apiAudits
      .lisUsersAndAccounts()
      .then((res) => {
        let accounts =
          res?.data?.cloud_accounts?.rows?.map((item) => {
            return { value: item.id, label: item.account_name, group: item.cloud_provider || 'Other' };
          }) || [];
        setAccountFilter(accounts);

        let usersMapData = {};
        let displayNameMapData = {};
        let users =
          res?.data?.users?.rows?.map((item) => {
            if (isBeeAccount(item)) {
              // A bee shows as `<name>[bee]`, its display name in the tooltip.
              usersMapData[item.id] = item.display_name || item.username;
              displayNameMapData[item.id] = beeLabel(item);
              return { value: item.username, label: beeLabel(item) };
            }
            usersMapData[item.id] = item.username;
            displayNameMapData[item.id] = item.display_name || item.username;
            return { value: item.username, label: item.username };
          }) || [];
        usersMapData['00000000-0000-0000-0000-000000000000'] = 'SYSTEM';
        displayNameMapData['00000000-0000-0000-0000-000000000000'] = 'SYSTEM';
        users.push({ value: 'SYSTEM', label: 'SYSTEM' });
        setUsersMap(usersMapData);
        setDisplayNameMap(displayNameMapData);
        setUserFilter(users);
        setUsersLoaded(true);
      })
      .catch((error) => {
        console.error('Error loading users and accounts:', error);
      });
  }, []);

  function getTargetComponent(item, targetName) {
    if (item.event_type == DEFAULT_PROVIDER_EVENT_TYPE) {
      return <Text placement='top' marginBottom='0px' value={defaultProviderAuditTarget(item.event_state, item.event_target)} showAutoEllipsis />;
    }
    if (item.event_category == 'AUTO_PILOT') {
      let displayName = item.event_target;
      try {
        const data = JSON.parse(item.event_state) || {};
        displayName = data.name || item.event_target;
      } catch (e) {
        console.error(e);
      }
      return (
        <Link href={`/auto-pilot/task/${item.event_target}?accountId=${item.account_id}`}>
          <Text sx={{ color: 'inherit' }} value={displayName} showAutoEllipsis />
        </Link>
      );
    } else if (item.event_category == 'AUTOMATION') {
      return (
        <Link href={`/automation/${item.event_target}?accountId=${item.account_id}`}>
          <Text sx={{ color: 'inherit' }} value={item.event_target} showAutoEllipsis />
        </Link>
      );
    } else if (item.event_category == 'AUTO_RUNBOOK') {
      // Legacy category — historical rows from the auto-pilot Python service.
      // New automation audits use the 'AUTOMATION' branch above.
      return (
        <Link href={`/auto-pilot/auto-playbook/task/${item.event_target}?accountId=${item.account_id}`}>
          <Text sx={{ color: 'inherit' }} value={item.event_target} showAutoEllipsis />
        </Link>
      );
    } else if (item.event_category == 'ACCOUNTS') {
      // RESOURCE_ACTION targets are cloud resource ids (e.g. EC2 instance ids)
      // which the kubernetes details page can't resolve — render as plain text.
      if (item.event_type == 'RESOURCE_ACTION') {
        return <Text placement='top' marginBottom='0px' value={targetName} showAutoEllipsis />;
      }
      return (
        <Link href={`/kubernetes/details/${item.event_target}`}>
          <Text sx={{ color: 'inherit' }} value={targetName} showAutoEllipsis />
        </Link>
      );
    } else if (item.event_category == 'GROUPS') {
      return (
        <Link href={`/user-management?groupId=${item.event_target}#access-users/groups`}>
          <Text sx={{ color: 'inherit' }} value={item.event_target} showAutoEllipsis />
        </Link>
      );
    } else if (item.event_category == 'TICKET') {
      return (
        <Link href={`/tickets`}>
          <Text sx={{ color: 'inherit' }} value={item.event_target} showAutoEllipsis />
        </Link>
      );
    } else if (item.event_category == 'NOTIFICATIONS') {
      let platform = targetName;
      try {
        const data = JSON.parse(item.event_state) || {};
        platform = data.platform || targetName;
      } catch (e) {
        console.error(e);
      }
      return <Text placement='top' marginBottom='0px' value={platform} showAutoEllipsis />;
    } else if (item.event_category == 'NOTIFICATIONS_CHAT_ACTIONS') {
      // Target is a cloud account ID, show the account name
      return <Text placement='top' marginBottom='0px' value={targetName} showAutoEllipsis />;
    } else if (item.event_category == 'CHAT_ACTIONS') {
      // Target is a chat conversation. Show its session id with an "open in Ask
      // Nudgebee" deep link (relative URL, so it resolves to the right host per
      // env). Fall back to the conversation id as plain text for older rows that
      // don't carry a session id.
      let sessionId = '';
      try {
        // event_attr is usually a JSON string, but tolerate a pre-parsed object too.
        const attr = typeof item.event_attr === 'string' ? JSON.parse(item.event_attr) : item.event_attr;
        sessionId = attr?.session_id || '';
      } catch (e) {
        console.error(e);
      }
      if (!sessionId) {
        return <Text placement='top' marginBottom='0px' value={item.event_target} showAutoEllipsis />;
      }
      return (
        <Link href={`/ask-nudgebee?accountId=${item.account_id}&session_id=${sessionId}`} openInNew maxWidth='120px'>
          {sessionId}
        </Link>
      );
    }

    return <Text placement='top' marginBottom='0px' value={targetName} showAutoEllipsis />;
  }

  function getSummaryMessageForCreate(item) {
    let data = {};
    try {
      data = JSON.parse(item.event_state) || {};
    } catch (e) {
      console.error(e);
    }
    if (item.event_type == 'TENANT_USER_CREATE') {
      let userName = usersMap[data.user] || data.user;
      return <Text value={`User ${userName} Assigned To Account`} showAutoEllipsis />;
    } else if (item.event_type == 'RECOMMENDATION_APPLY') {
      return <Text value={`Recommendation Resolution Applied`} showAutoEllipsis />;
    } else if (item.event_type == 'K8SRELAY_TASK_CREATE') {
      // event_state shape varies by writer: relay RPC tasks carry body.action_name,
      // while the workspace shim writes { command } with the tool name in event_target.
      const taskName = formatActionNameForAuditMessage(data?.body?.action_name || item.event_target || data?.command || '');
      return <Text value={taskName ? `New K8s Task ${taskName} Created` : 'New K8s Task Created'} showAutoEllipsis />;
    } else if (item.event_type == 'TICKET_CONFIGURATION_CREATE') {
      return <Text value={`New Ticket Configuration With Name ${data.name || data.account_name} Created`} showAutoEllipsis />;
    } else if (item.event_type == 'NOTIFICATION_SLACK_CONFIGURATION_CREATE') {
      return <Text value={`New Slack Configuration Created`} showAutoEllipsis />;
    } else if (item.event_type == 'NOTIFICATION_MS_TEAMS_CONFIGURATION_CREATE') {
      return <Text value={`New Microsoft Teams Configuration Created`} showAutoEllipsis />;
    } else if (item.event_type == 'NOTIFICATION_GOOGLE_CHAT_CONFIGURATION_CREATE') {
      return <Text value={`Google Chat Configuration Created`} showAutoEllipsis />;
    } else if (item.event_type == 'ROLE_USER_CREATE') {
      return <Text value={`New Role With Name ${formatUserRoleName(data.role)} Created`} showAutoEllipsis />;
    } else if (item.event_type == 'ROLE_ACCOUNT_CREATE') {
      return <Text value={`New Account Role Created`} showAutoEllipsis />;
    } else if (item.event_type == 'ROLE_GROUP_CREATE') {
      return <Text value={`New ${capitalize(item.event_category)} With Name ${formatUserRoleName(data.role)} Created`} showAutoEllipsis />;
    } else if (item.event_type == 'SLO_CREATE') {
      return <Text value={`New ${capitalize(item.event_category)} With Name ${formatSLOAuditMessage(data)} Created`} showAutoEllipsis />;
    } else if (item.event_type == 'AUTORUNBOOK_ACTION_CREATE') {
      return <Text value={`New ${capitalize(item.event_category)} Action With Name ${data.action_name} Created`} showAutoEllipsis />;
    } else if (item.event_type == 'INTEGRATION_CREATE') {
      // INTEGRATION_CREATE stores the config name in event_state — usually a
      // JSON-encoded string, but fall back to the raw value if it isn't JSON.
      let integrationName = '';
      try {
        const parsed = JSON.parse(item.event_state);
        integrationName = typeof parsed === 'string' ? parsed : parsed?.name || '';
      } catch (e) {
        console.error(e);
        integrationName = item.event_state || '';
      }
      return <Text value={`New Integration ${integrationName ? `With Name ${integrationName} ` : ''}Created`} showAutoEllipsis />;
    }
    const name = data.name || data.account_name || data.job_name || data.title || data.action_name || '';
    const value = `New ${capitalize(normalizeAuditCategory(item.event_category))} ${name ? `With Name ${name} ` : ''} Created`;
    return <Text value={value} showAutoEllipsis />;
  }

  function getSummaryMessageForUpdate(item, accountName) {
    let data = {};
    // event_state is JSON for most event types, but some (e.g. RESOURCE_ACTION)
    // store a plain string like "STOPPED". Skip parsing in that case so the
    // per-event-type branches below can read event_attr instead.
    const stateRaw = (item.event_state || '').trim();
    if (stateRaw.startsWith('{') || stateRaw.startsWith('[')) {
      try {
        data = JSON.parse(stateRaw) || {};
      } catch (e) {
        console.error(e);
      }
    }

    if (item.event_type == 'RESOURCE_ACTION') {
      let attr = {};
      try {
        attr = JSON.parse(item.event_attr) || {};
      } catch (e) {
        console.error(e);
      }
      const verb = snakeToTitleCase(attr.command || item.event_action || 'update');
      const kind = attr.resource_type || 'resource';
      const id = attr.resource_id || item.event_target;
      const result = item.event_state || '';
      return <Text value={`${verb} ${kind} ${id}${result ? ` → ${result}` : ''}`} showAutoEllipsis />;
    }

    if (item.event_type == 'TENANT_FEATURE') {
      // event_state: { features: [{ feature_id, status, account_id }] }
      const features = Array.isArray(data.features) ? data.features.filter((f) => f && typeof f === 'object' && f.feature_id) : [];
      const summary = features.map((f) => `${f.feature_id}${f.status ? ` ${capitalize(f.status)}` : ''}`).join(', ');
      return <Text value={`Feature Flag${features.length > 1 ? 's' : ''}${summary ? ` ${summary}` : ''} Updated`} showAutoEllipsis />;
    }

    if (item.event_type == 'TICKET_CONFIGURATION_UPDATE') {
      return <Text value={`Ticket Configuration With Name ${data.name || data.account_name} Updated`} showAutoEllipsis />;
    } else if (item.event_type == 'NOTIFICATION_SLACK_CONFIGURATION_CREATE') {
      return <Text value={`Slack Configuration Updated`} showAutoEllipsis />;
    } else if (item.event_type == 'NOTIFICATION_MS_TEAMS_CONFIGURATION_CREATE') {
      return <Text value={`Microsoft Teams Configuration Updated`} showAutoEllipsis />;
    } else if (item.event_type == 'NOTIFICATION_GOOGLE_CHAT_CONFIGURATION_CREATE') {
      return <Text value={`Google Chat Configuration Updated`} showAutoEllipsis />;
    } else if (item.event_type == 'ROLE_USER_UPDATE') {
      return <Text value={`New ${capitalize(item.event_category)} With Name ${formatUserRoleName(data?.role)} Created`} showAutoEllipsis />;
    } else if (item.event_type == 'ROLE_ACCOUNT_CREATE') {
      return <Text value={`New Account Role Created`} showAutoEllipsis />;
    } else if (item.event_type == 'ROLE_GROUP_CREATE') {
      return <Text value={`New ${capitalize(item.event_category)} With Name ${formatUserRoleName(data?.role)} Created`} showAutoEllipsis />;
    } else if (item.event_type == 'SLO_UPDATE') {
      return <Text value={`New ${capitalize(item.event_category)} With Name ${formatSLOAuditMessage(data)} Created`} showAutoEllipsis />;
    } else if (item.event_type == 'UPDATE_AGENT_TOKEN') {
      return <Text value={`Agent Token of Account ${accountName} is Updated`} showAutoEllipsis />;
    } else if (item.event_type == 'K8SRELAY_AGENT_CONNECTED') {
      return <Text value={`Agent${accountName ? ` of Account ${accountName}` : ''} Connected`} showAutoEllipsis />;
    } else if (item.event_type == 'K8SRELAY_AGENT_DISCONNECTED') {
      return <Text value={`Agent${accountName ? ` of Account ${accountName}` : ''} Disconnected`} showAutoEllipsis />;
    } else if (item.event_type == 'CUSTOM_AGENT_UPDATE') {
      return <Text value={`New ${capitalize(item.event_category)} Updated`} showAutoEllipsis />;
    } else if (item.event_type == 'MESSAGING_PLATFORM_UPDATE') {
      return <Text value={`Messaging Platform For ${formatActionNameForAuditMessage(data?.platform)} Updated`} showAutoEllipsis />;
    } else if (item.event_type == 'INTEGRATION_UPDATE') {
      return <Text value={`Integration ${data.name ? `With Name ${data.name} ` : ''}Updated`} showAutoEllipsis />;
    } else if (item.event_type == DEFAULT_PROVIDER_EVENT_TYPE) {
      return <Text value={defaultProviderAuditSummary(data)} showAutoEllipsis />;
    } else if (item.event_type == 'CHAT_CLARIFICATION_RESPOND') {
      // event_state: { query: originating question, response: user's answer, followup_type }.
      const answer = data.response || '';
      const isConfig = data.followup_type === 'tool_config' || data.followup_type === 'account_select';
      const label = isConfig ? 'Selected config' : 'Answered a follow-up';
      return <Text value={`${label}${answer ? `: ${answer}` : ''}`} showAutoEllipsis />;
    } else if (item.event_type == 'CHAT_TOOL_CONFIRMATION_RESPOND') {
      const verbByDecision = { approved: 'Approved', rejected: 'Rejected' };
      const verb = verbByDecision[data.decision] || 'Responded to';
      return <Text value={`${verb} a tool action${data.tool_name ? ` (${data.tool_name})` : ''}`} showAutoEllipsis />;
    }
    const updateName = data.name || data.account_name || data.job_name || data.action_name || '';
    return (
      <Text
        value={`${snakeToTitleCase(normalizeAuditCategory(item.event_category))} ${updateName ? `With Name ${updateName} ` : ''}Updated`}
        showAutoEllipsis
      />
    );
  }

  function getSummaryMessageForDelete(item) {
    let data = {};
    let prevStateData = {};
    try {
      prevStateData = JSON.parse(item.event_prev_state) || {};
      data = JSON.parse(item.event_attr) || {};
    } catch (e) {
      console.error(e);
    }
    const name =
      data.name ||
      data.account_name ||
      data.job_name ||
      data.title ||
      data.action_name ||
      data.agent_name ||
      prevStateData.action_name ||
      prevStateData.name ||
      '';
    if (item.event_type == 'AUTORUNBOOK_ACTION_DELETE') {
      return <Text value={` ${capitalize(item.event_category)} Action With Name ${name} Deleted`} />;
    }
    if (item.event_type == 'MESSAGING_PLATFORM_DELETE') {
      return <Text value={`Messaging Platform For ${formatActionNameForAuditMessage(prevStateData?.platform)} Deleted`} />;
    }
    if (item.event_type == 'INTEGRATION_DELETE') {
      // INTEGRATION_DELETE stores the config name in event_prev_state — usually a
      // JSON-encoded string, but fall back to the raw value if it isn't JSON.
      let integrationName = '';
      try {
        const parsed = JSON.parse(item.event_prev_state);
        integrationName = typeof parsed === 'string' ? parsed : parsed?.name || name || '';
      } catch (e) {
        console.error(e);
        integrationName = item.event_prev_state || name || '';
      }
      return <Text value={`Integration ${integrationName ? `With Name ${integrationName} ` : ''}Deleted`} showAutoEllipsis />;
    }
    if (item.event_type == 'CHAT_CONVERSATION_DELETE') {
      return <Text value={`Deleted a conversation`} showAutoEllipsis />;
    }
    const value = `${capitalize(normalizeAuditCategory(item.event_category))} ${name ? `With Name ${name} ` : ''} Deleted`;
    return <Text value={value} showAutoEllipsis />;
  }

  function getSummaryMessageForExecute(item) {
    // Workflow-automation runs (runbook-server) also use the EXECUTE action —
    // don't label them as cloud commands.
    if (item.event_category === 'AUTOMATION') {
      if (item.event_type === 'AUTOMATION_TASK_MANUAL_RUN') {
        return <Text value={'Automation Approval Task Completed'} showAutoEllipsis />;
      }
      if (item.event_type === 'AUTOMATION_APPROVAL_SKIPPED') {
        return <Text value={'Automation Approval Step Ran Without Approval'} showAutoEllipsis />;
      }
      let state = {};
      try {
        state = JSON.parse(item.event_state) || {};
      } catch (e) {
        console.error(e);
      }
      return <Text value={`Automation ${state.workflow_name ? `${state.workflow_name} ` : ''}Run Triggered`} showAutoEllipsis />;
    }
    let data = {};
    try {
      data = JSON.parse(item?.event_attr) || {};
    } catch (e) {
      console.error(e);
    }
    const hasRecommendationId = data?.recommendation_id;
    if (hasRecommendationId) {
      return <Text value={'Recommendation Applied via Command Execution'} showAutoEllipsis />;
    }
    const context = isCloudAccessRecord(data) ? cloudAccessContext(data) : '';
    return <Text value={`Cloud Command Executed${context}`} showAutoEllipsis />;
  }

  // Sign-in and tenant-switch rows (#43412). event_attr carries provider, reason
  // and the client address; the detail panel only diffs event_state, so the
  // address is shown here.
  function getSummaryMessageForAccess(item) {
    const parse = (value) => {
      if (value && typeof value === 'object') return value;
      try {
        return JSON.parse(value || '{}') || {};
      } catch (e) {
        console.error(e);
        return {};
      }
    };
    const attr = parse(item.event_attr);
    const failed = (item.event_status || '').toUpperCase() === 'FAILURE';
    const reason = failed && attr.reason ? ` (${snakeToTitleCase(attr.reason)})` : '';
    const from = attr.ip ? ` from ${attr.ip}` : '';
    if (item.event_type === 'USER_AUTH_LOGIN') {
      const via = attr.provider ? ` via ${AUTH_PROVIDER_LABELS[attr.provider] || snakeToTitleCase(attr.provider)}` : '';
      // A refusal may have no user id (unknown account), so name the account
      // tried. The audit query returns sign-in state as null; the target holds it.
      const account = failed && item.event_target && item.event_target !== 'unknown' ? ` for ${item.event_target}` : '';
      return <Text value={`${failed ? 'Sign-in Refused' : 'Signed In'}${account}${via}${from}${reason}`} showAutoEllipsis />;
    }
    // Tenants are not named: the audit query returns a switch's state as null.
    return <Text value={`${failed ? 'Tenant Switch Refused' : 'Switched Tenant'}${from}${reason}`} showAutoEllipsis />;
  }

  function getSummaryMessage(item, accountName) {
    if (item.event_action == 'READ' && (item.event_type == 'USER_AUTH_LOGIN' || item.event_type == 'TENANT_SWITCH')) {
      return getSummaryMessageForAccess(item);
    }
    if (item.event_type == 'CLI_CREDENTIALS') {
      return <Text value={cloudCredentialsSummary(item.event_attr, item.event_status)} showAutoEllipsis />;
    }
    if (item.event_action == 'CREATE') {
      return getSummaryMessageForCreate(item);
    } else if (item.event_action == 'UPDATE') {
      return getSummaryMessageForUpdate(item, accountName);
    } else if (item.event_action == 'DELETE') {
      return getSummaryMessageForDelete(item);
    } else if (item.event_action == 'EXECUTE') {
      return getSummaryMessageForExecute(item);
    }
    return <Text value={''} showAutoEllipsis />;
  }

  useEffect(
    () => {
      let query = {
        status: selectedStatus,
        category: selectedCategory,
        action: selectedAction,
        target: selectedTarget,
        username: selectedUser,
        accountId: selectedAccount,
        eventStart: dateRange.startDate ? new Date(dateRange.startDate) : undefined,
        eventEnd: dateRange.endDate ? new Date(dateRange.endDate) : undefined,
        eventType: selectedCategoryType,
      };
      setData([]);
      setTotalRows(0);
      if (usersLoaded) {
        // Every filter here is user-driven, so a slow response must not land on
        // top of a newer one.
        const req = beginRequest('audits');
        setLoading(true);
        apiAudits
          .listAudits(limit, offset, query)
          .then((res) => {
            if (req.superseded) return;
            setLoading(false);
            let data = res.data?.audits?.map((item) => {
              // Machine/service-initiated audits (e.g. agent-run K8s tasks) carry no
              // user_id — fall back to the humanized actor so the column isn't blank.
              // A cloud access row with no user named no real user: show that, not the collector.
              let userEmail =
                usersMap[item.user_id] ||
                item.user_id ||
                (isCloudAccessRecord(item.event_attr) ? cloudAccessUserLabel(item.event_attr) : formatAuditActor(item.event_actor));
              let userName = displayNameMap[item.user_id] || userEmail;
              let accountName = item.account_id;
              let targetName = item.event_target;
              for (let account of accountFilter) {
                if (account.value === item.account_id) {
                  accountName = account.label;
                }
                // Check if target matches an account
                if (account.value === item.event_target) {
                  targetName = account.label;
                }
              }

              return [
                {
                  component: (
                    <>
                      {userName !== userEmail ? (
                        <Tooltip title={userEmail} placement='top' arrow>
                          <span style={{ display: 'inline-block', width: 'fit-content', maxWidth: '100%' }}>
                            <Text value={userName} showAutoEllipsis />
                          </span>
                        </Tooltip>
                      ) : (
                        <Text value={userName} showAutoEllipsis />
                      )}
                      {item.account_id && (
                        <Box
                          display={'flex'}
                          alignItems={'center'}
                          gap={'2px'}
                          color={'var(--ds-gray-500)'}
                          sx={{
                            fontSize: 'var(--ds-text-small)',
                            '& a': {
                              textDecoration: 'none',
                              '&:hover': {
                                color: 'var(--ds-blue-500)',
                                textDecoration: 'underline',
                              },
                            },
                          }}
                        >
                          {'cl: '}
                          <Link href={'/kubernetes/details/' + item.account_id}>
                            <Text showAutoEllipsis value={accountName} secondaryText />
                          </Link>
                        </Box>
                      )}
                    </>
                  ),
                  drilldownQuery: {
                    userName: userName,
                    userId: item.user_id,
                    accountName: accountName,
                    accountId: item.account_id,
                    data: item,
                  },
                },
                {
                  component: getSummaryMessage(item, accountName),
                },
                {
                  component: (
                    <Text
                      showAutoEllipsis
                      value={
                        capitalize((normalizeAuditCategory(item.event_category) || '').replaceAll('_', ' ')) +
                        '/' +
                        snakeToTitleCase(item.event_type || '')
                      }
                    />
                  ),
                },
                { component: <Text showAutoEllipsis value={capitalize(item.event_action)} /> },
                {
                  component: (
                    <Label
                      margin='auto'
                      text={capitalize(item.event_status)}
                      variant={(item.event_status || '').toLowerCase() === 'success' ? 'green' : 'red'}
                    />
                  ),
                },
                { component: <Datetime value={item.event_time} baseDate={new Date()} /> },
                { component: getTargetComponent(item, targetName) },
              ];
            });
            setData(data);
            setTotalRows(res.data?.count);
          })
          .catch((_error) => {
            if (req.superseded) return;
            setLoading(false);
            snackbar.error('Failed to fetch audits');
          });
      }
    },
    [
      offset,
      limit,
      selectedStatus,
      selectedCategory,
      selectedCategoryType,
      selectedAction,
      selectedTarget,
      selectedUser,
      selectedAccount,
      dateRange.startDate,
      dateRange.endDate,
      usersLoaded,
      refreshKey,
    ],
    []
  );

  function handleDateRangeChange(passedSelectedDateTime) {
    const dt = passedSelectedDateTime?.selection || passedSelectedDateTime;
    setDateRange({
      startDate: dt.startTime,
      endDate: dt.endTime,
    });
  }

  const statusOptions = useMemo(() => ['SUCCESS', 'FAILURE'].map((v) => ({ value: v, label: capitalize(v) })), []);
  const categoryOptions = useMemo(
    () => [...CategoryListing].sort((a, b) => a.localeCompare(b)).map((v) => ({ value: v, label: capitalize(v.replaceAll('_', ' ')) })),
    []
  );
  const eventTypeOptions = useMemo(
    () => [...EventListing].sort((a, b) => a.localeCompare(b)).map((v) => ({ value: v, label: convertToReadableFormat(v.replaceAll('_', ' ')) })),
    []
  );
  const actionOptions = useMemo(() => ['CREATE', 'UPDATE', 'DELETE', 'READ', 'EXECUTE'].map((v) => ({ value: v, label: capitalize(v) })), []);
  // Target has no fixed option list, so its filter only exists when a deep link supplied one.
  const targetOptions = useMemo(() => (linked.target ? [{ value: linked.target, label: linked.target }] : []), [linked.target]);

  const findOption = (options, value) => (value ? options.find((o) => o.value === value) ?? null : null);

  return (
    <ListingLayout id='audit'>
      <ListingLayout.Toolbar
        actions={
          <>
            <CustomDateTimeRangePicker
              passedSelectedDateTime={{ startTime: dateRange.startDate, endTime: dateRange.endDate }}
              onChange={handleDateRangeChange}
              sx={{ height: '32px' }}
            />
            <DownloadButton onClick={() => ({ tableId: auditsTableId })} />
            <RefreshButton id='audit-log-refresh' onRefresh={refresh} loading={loading} />
          </>
        }
      >
        <FilterDropdown
          id='audit-filter-status'
          label='Status'
          options={statusOptions}
          value={findOption(statusOptions, selectedStatus)}
          onSelect={(_e, item) => {
            setSelectedStatus(item?.value || '');
            setOffset(0);
          }}
        />
        <FilterDropdown
          id='audit-filter-category'
          label='Category'
          options={categoryOptions}
          value={findOption(categoryOptions, selectedCategory)}
          onSelect={(_e, item) => {
            setSelectedCategory(item?.value || '');
            setOffset(0);
          }}
        />
        <FilterDropdown
          id='audit-filter-event-type'
          label='Event Type'
          options={eventTypeOptions}
          value={findOption(eventTypeOptions, selectedCategoryType)}
          onSelect={(_e, item) => {
            setSelectedCategoryType(item?.value || '');
            setOffset(0);
          }}
        />
        <FilterDropdown
          id='audit-filter-action'
          label='Action'
          options={actionOptions}
          value={findOption(actionOptions, selectedAction)}
          onSelect={(_e, item) => {
            setSelectedAction(item?.value || '');
            setOffset(0);
          }}
        />
        <FilterDropdown
          id='audit-filter-user'
          label='User'
          options={userFilter}
          value={findOption(userFilter, selectedUser)}
          onSelect={(_e, item) => {
            setSelectedUser(item?.value || '');
            setOffset(0);
          }}
        />
        <FilterDropdown
          id='audit-filter-cluster'
          label='Cluster'
          grouped
          groupIcon={renderAccountGroupIcon}
          options={accountFilter}
          value={findOption(accountFilter, selectedAccount)}
          onSelect={(_e, item) => {
            setSelectedAccount(item?.value || '');
            setOffset(0);
          }}
        />
        {targetOptions.length > 0 && (
          <FilterDropdown
            id='audit-filter-target'
            label='Target'
            options={targetOptions}
            value={findOption(targetOptions, selectedTarget)}
            onSelect={(_e, item) => {
              setSelectedTarget(item?.value || '');
              setOffset(0);
            }}
          />
        )}
      </ListingLayout.Toolbar>

      <ListingLayout.Body>
        <CustomTable2
          id={auditsTableId}
          headers={headers}
          tableData={data}
          rowsPerPage={limit}
          onPageChange={(e, limit1) => {
            setOffset((e - 1) * limit1);
            setLimit(limit1);
          }}
          totalRows={totalRows}
          showExpandable={true}
          expandable={{
            component: AuditExpandedComponent,
            tabs: [
              {
                text: 'Diff State',
                value: 0,
                key: 'audit-diff-state',
                componentFn: DiffTab,
              },
              {
                text: 'Command',
                value: 1,
                key: 'audit-command',
                componentFn: CommandTab,
              },
            ],
          }}
          loading={loading}
          textAlign='left'
          tableHeadingCenter={['Status']}
          pageNumber={offset / limit + 1}
        />
      </ListingLayout.Body>
    </ListingLayout>
  );
};

AuditsTable.propTypes = {};
