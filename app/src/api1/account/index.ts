import { gqlStringify, queryGraphQL } from '@lib/HttpService';
import { isAccessDenied, isOnlyAccessDenied } from '@lib/accessDenied';
import { snackbar } from '@shared/snackbarService';
import apiIntegrations from '@api1/integrations';

interface CreateAccount {
  account_name: string;
}
export const LIST_ACCOUNT_TYPE = `
query list_account_type {
    all_accounts: accounts_list {
      rows {
        account_type
        account_name
        cloud_provider
        id
      }
    }
  }`;

export const LIST_ACCOUNT = `
query list_account {
  all_accounts: accounts_list(where: __WHERE_ACCOUNTS__) {
    rows {
      status
      cloud_provider
      id
      account_name
      created_at
    }
  }
  integrations: integrations_list(where: __WHERE_INTEGRATIONS__) {
    rows {
      id
      type
      status
      name
      source
      integrations_cloud_accounts
    }
  }
}
`;

export const LIST_ACCOUNT_STATUS = `
query AccountStatuses {
  accounts: accounts_list(where: __WHERE__) {
    rows {
      id
      status
    }
  }
}
`;

export const LIST_MESSAGING_PLATFORMS_ACTION = `
query ListMessagingPlatforms($object: messaging_platform_list_input) {
  messagingplatforms_list(object: $object) {
    data {
      id
      username
      team_name
      created_at
      team_id
      channels
      platform
    }
  }
}
`;

export const CREATE_ACCOUNT = `
mutation CreateAccount($object: cloud_accounts_insert_one_input!) {
    accounts_create(object: $object) {
      id
      access_key
      access_secret
      warning
    }
  }
`;

export const VALIDATE_CLOUD_CREDENTIALS = `
mutation ValidateCloudCredentials($object: ValidateCloudCredentialsInput!) {
  cloud_check_credentials(object: $object) {
    success
    provider
    missingPermissions
    permissionDetails {
      permission
      hasAccess
      errorDetail
    }
    errorMessage
  }
}
`;

export const GCP_LIST_PROJECTS = `
mutation GcpListProjects($object: GcpListProjectsInput!) {
  gcp_list_projects(object: $object) {
    projects {
      project_id
      name
      state
    }
  }
}
`;

export const GCP_BULK_ONBOARD = `
mutation GcpBulkOnboard($object: GcpBulkOnboardInput!) {
  accounts_create_gcp_projects_bulk(object: $object) {
    accounts {
      project_id
      account_id
      status
      error
    }
    parent_id
  }
}
`;

export const CHECK_GCP_MONITORING_PERMISSION = `
mutation CloudCheckMonitoringPermission($object: CheckGcpMonitoringPermissionInput!) {
  cloud_check_monitoring_permission(object: $object) {
    has_permission
    error_detail
  }
}
`;

export const SETUP_GCP_MONITORING_WEBHOOK = `
mutation CloudSetupMonitoringWebhook($object: SetupGcpMonitoringWebhookInput!) {
  cloud_setup_monitoring_webhook(object: $object) {
    channel_name
  }
}
`;

export const AWS_ORG_ONBOARD = `
mutation AwsOrgOnboard($object: AwsOrgOnboardInput!) {
  accounts_create_aws_org(object: $object) {
    verification_token
    stackset_template_url
    stackset_launch_url
    sns_topic_arn
    stackset_parameters
  }
}
`;

export const AWS_ORG_STATUS = `
mutation AwsOrgStatus {
  aws_org_status {
    org_name
    org_status
    member_accounts {
      account_id
      account_number
      account_name
      status
      created_at
    }
  }
}
`;

export const AWS_ORG_REFRESH_TOKEN = `
mutation AwsOrgRefreshToken {
  aws_org_refresh_token {
    verification_token
  }
}
`;

export const AWS_ONBOARD_STATUS = `
mutation AwsOnboardStatus($object: AwsOnboardStatusInput!) {
  accounts_check_aws_onboarding(object: $object) {
    status
    account_id
    account_name
    account_number
    is_reconnected
  }
}
`;

export const ACCOUNT_TENANT_ACCESS = `
mutation AccountTenantAccess($object: AccountTenantAccessInput!) {
  accounts_check_tenant_access(object: $object) {
    has_access
    tenant_id
    tenant_name
  }
}
`;

export const ADD_TICKET_CONFIGURATION_ACCOUNT = `
mutation AddJiraAccount($bodyData: ticket_integration_create_config_input!) {
  ticket_integration_create_config(object: $bodyData) {
    id
  }
}
`;

export const GET_NOTIFICATION_CHANNEL_LIST = `query GetChannelList($platform:String!) {
  notifications_list_channels(platform: $platform) {
    data
    hint
    invite_url
    error
  }
}
`;

export const GET_NOTIFICATION_USER_LIST = `query GetUserList($platform:String!) {
  notification_get_user_list(platform: $platform) {
    data
  }
}
`;

export const SEND_TEST_NOTIFICATION = `mutation SendTestNotification($platform: String!, $channel_id: String!, $team_id: String) {
  notifications_check_connection(platform: $platform, channel_id: $channel_id, team_id: $team_id) {
    success
    platform
    error
  }
}`;

export const UPDATE_MESSAGING_PLATFORM = `
mutation UpdateMessagingPlatform($object: messaging_platform_update_input!) {
  messagingplatforms_update(object: $object) {
    affected_rows
  }
}
`;

export const DELETE_MESSAGING_PLATFORM = `
mutation DeleteMessagingPlatform($object: messaging_platform_delete_input!) {
  messagingplatforms_delete(object: $object) {
    id
  }
}
`;

// MS Teams is connected only through its integration (a bound team): a legacy
// messaging_platforms row of it is never a connection.
const withoutLegacyTeams = (rows: any[]) => (Array.isArray(rows) ? rows.filter((r) => r?.platform !== 'ms_teams') : []);

export const DELETE_MS_TEAMS_TEAM = `
mutation DeleteMsTeamsTeam($team_id: String!) {
  notifications_delete_ms_teams_team(team_id: $team_id) {
    success
    error
  }
}
`;

export const DELETE_MS_TEAMS_CONNECTION = `
mutation DeleteMsTeamsConnection {
  notifications_delete_ms_teams_connection {
    success
    released_teams
    error
  }
}
`;

export const INSERT_ACC_ATTRIBUTE = `
mutation InsertAccountAttribute($object: cloud_account_attrs_upsert_input!) {
  cloud_account_attrs_upsert(object: $object) {
    affected_rows
  }
}
`;

export const UPDATE_ACCOUNT = `
mutation UpdateCloudAccount($object: cloud_account_update_input!) {
  cloud_account_update(object: $object) {
    affected_rows
  }
}
`;

export const UPDATE_CREDENTIALS = `
mutation UpdateCloudCredentials($object: cloud_update_credentials_input!) {
  cloud_update_credentials(object: $object) {
    affected_rows
  }
}
`;

export const AZURE_LIST_SUBSCRIPTIONS = `
mutation AzureListSubscriptions($object: AzureListSubscriptionsInput!) {
  azure_list_subscriptions(object: $object) {
    subscriptions {
      subscription_id
      display_name
      state
    }
  }
}
`;

export const AZURE_BULK_ONBOARD = `
mutation AzureBulkOnboard($object: AzureBulkOnboardInput!) {
  accounts_create_azure_subscriptions_bulk(object: $object) {
    accounts {
      subscription_id
      account_id
      status
      error
      warning
    }
    parent_id
  }
}
`;

const CHANNEL_LIST_FAILED = 'Unable to list channels. Try again in a minute.';
const CHANNEL_LIST_PARTIAL = 'Slack is limiting requests, so some channels may be missing. Try again in a minute.';
const CHANNEL_LIST_TOAST_SUPPRESS_MS = 8000;
const channelListToastAt = new Map<string, number>();

// One page can list several platforms at once, so the same message is shown once.
function toastChannelList(severity: 'error' | 'warning', message: string) {
  const last = channelListToastAt.get(message);
  if (last !== undefined && Date.now() - last < CHANNEL_LIST_TOAST_SUPPRESS_MS) return;
  channelListToastAt.set(message, Date.now());
  snackbar[severity](message);
}

const apiAccount = {
  getNotificationChannelList: async function (platform: string) {
    try {
      const response = await queryGraphQL(GET_NOTIFICATION_CHANNEL_LIST, 'GetChannelList', {
        platform: platform,
      });
      const result = response?.data?.data?.notifications_list_channels;
      // Every picker reads a failed list as an empty one, so the failure is reported here.
      if (result?.error) {
        toastChannelList('error', result.error.message || CHANNEL_LIST_FAILED);
      } else if (response?.data?.errors?.length && !isAccessDenied(response)) {
        toastChannelList('error', CHANNEL_LIST_FAILED);
      } else if (result?.hint === 'partial') {
        toastChannelList('warning', CHANNEL_LIST_PARTIAL);
      }
      return {
        data: result || [],
      };
    } catch (err) {
      console.log('Your Error is', err);
      if (!isAccessDenied(err)) {
        toastChannelList('error', CHANNEL_LIST_FAILED);
      }
      return err;
    }
  },
  getNotificationUserList: async function (platform: string) {
    const response = await queryGraphQL(GET_NOTIFICATION_USER_LIST, 'GetUserList', { platform });
    // The gateway answers an upstream failure with HTTP 200 and an errors array;
    // throw so the picker shows an error, not "No users available" (#41063).
    if (response?.data?.errors?.length) {
      throw new Error(response.data.errors[0]?.message || 'Failed to list users');
    }
    const result = response?.data?.data?.notification_get_user_list;
    if (!Array.isArray(result?.data)) {
      throw new Error('User list response had no users array');
    }
    return { data: result };
  },
  getMessagingPlatform: async function (platform_type: string) {
    try {
      const object: any = {};
      if (platform_type) {
        object.platform = platform_type;
      }
      const response = await queryGraphQL(LIST_MESSAGING_PLATFORMS_ACTION, 'ListMessagingPlatforms', { object });
      return {
        data: withoutLegacyTeams(response?.data?.data?.messagingplatforms_list?.data || []),
      };
    } catch (err) {
      console.log('Failed to fetch platform', { platform_type, err });
      return err;
    }
  },
  // Unified Slack installs across the legacy messaging_platforms table and the new
  // integrations storage (token encrypted at rest). Integration installs win over
  // legacy (one per tenant). MS Teams comes only from its integration. Normalized to
  // the legacy install shape so the messaging modal renders both identically;
  // `_origin` routes channel edits/deletes.
  getMessagingInstallations: async function (platform_type: string) {
    let legacy: any[] = [];
    try {
      if (platform_type !== 'ms_teams') {
        const lr: any = await queryGraphQL(LIST_MESSAGING_PLATFORMS_ACTION, 'ListMessagingPlatforms', {
          object: { platform: platform_type },
        });
        legacy = lr?.data?.data?.messagingplatforms_list?.data || [];
      }
    } catch {
      legacy = [];
    }
    let rows: any[] = [];
    try {
      const res: any = await apiIntegrations.listIntegrations({ type: platform_type, limit: 50 });
      rows = res?.data?.data?.integrations_list?.rows || [];
    } catch (err) {
      console.log('Failed to fetch platform integrations', { platform_type, err });
    }
    if (rows.length === 0) {
      return { data: legacy };
    }
    const parseConfig = (raw: any): Record<string, string> => {
      try {
        const arr = typeof raw === 'string' ? JSON.parse(raw) : raw;
        return Array.isArray(arr) ? Object.fromEntries(arr.map((c: any) => [c.name, c.value])) : {};
      } catch {
        return {};
      }
    };
    const normalized = rows.map((row: any) => {
      const cfg = parseConfig(row.integration_config_values);
      const base = {
        id: row.id,
        _origin: 'integration',
        _integration_name: row.name,
        username: cfg.installed_by || '',
        team_id: row.name,
        team_name: cfg.team_name || '',
        created_at: row.created_at,
      };
      if (platform_type === 'ms_teams') {
        const channels =
          cfg.default_team_id && cfg.default_channel_id
            ? {
                team_id: cfg.default_team_id,
                team_name: cfg.default_team_name || cfg.team_name || '',
                channels: [{ id: cfg.default_channel_id, name: cfg.default_channel_name || '' }],
              }
            : null;
        return { ...base, channels };
      }
      const channels = cfg.default_channel_id ? JSON.stringify({ id: cfg.default_channel_id, name: cfg.default_channel_name || '' }) : null;
      // Unset means repeats thread, matching notifications-server.
      const thread_repeats = String(cfg.thread_repeats ?? '').toLowerCase() !== 'false';
      return { ...base, channels, thread_repeats };
    });
    return { data: normalized };
  },
  updateMessagingPlatform: async function (id: string, updateObj: any) {
    try {
      const response = await queryGraphQL(UPDATE_MESSAGING_PLATFORM, 'UpdateMessagingPlatform', {
        object: { id, channels: updateObj },
      });
      return {
        data: response?.data?.data?.messagingplatforms_update,
      };
    } catch (err) {
      console.log('Failed to update messaging platform', { id, err });
      return err;
    }
  },
  listMessagingPlatform: async function () {
    try {
      const response = await queryGraphQL(LIST_MESSAGING_PLATFORMS_ACTION, 'ListMessagingPlatforms', { object: {} });
      return {
        data: withoutLegacyTeams(response?.data?.data?.messagingplatforms_list?.data || []),
      };
    } catch (err) {
      console.log(`Failed to list messaging platform- `, err);
      return err;
    }
  },
  // Which messaging platforms are connected for this tenant, unioned across the legacy
  // messaging_platforms table and the new integrations storage (the same sources the
  // Integrations page uses). Google Chat installs are stored under the
  // 'google_chat_space' integration type, normalized to 'google_chat' so callers gate
  // on one key. Independent of the channels upstream, so the notify toggles reflect
  // connection state even when channel listing is unavailable.
  listConnectedMessagingPlatforms: async function (): Promise<{ data: string[] }> {
    const connected = new Set<string>();
    try {
      // queryGraphQL surfaces GraphQL failures as an errors array (or an Error
      // return), not a throw — detect both so a failed source logs instead of
      // silently contributing nothing (which would look like "not connected").
      const lr: any = await queryGraphQL(LIST_MESSAGING_PLATFORMS_ACTION, 'ListMessagingPlatforms', { object: {} });
      if (lr instanceof Error) throw lr;
      if (lr?.data?.errors?.length) throw new Error(lr.data.errors[0]?.message || 'ListMessagingPlatforms failed');
      withoutLegacyTeams(lr?.data?.data?.messagingplatforms_list?.data || []).forEach((m: { platform?: string }) => {
        if (m?.platform) connected.add(m.platform);
      });
    } catch (err) {
      console.error(`Failed to list messaging platforms- `, err);
    }
    try {
      const res: any = await apiIntegrations.listIntegrations({
        type: ['slack', 'ms_teams', 'google_chat', 'google_chat_space', 'discord'],
        limit: 50,
      });
      if (res instanceof Error) throw res;
      if (res?.data?.errors?.length) throw new Error(res.data.errors[0]?.message || 'listIntegrations failed');
      (res?.data?.data?.integrations_list?.rows || []).forEach((row: { type?: string }) => {
        if (row?.type) connected.add(row.type === 'google_chat_space' ? 'google_chat' : row.type);
      });
    } catch (err) {
      console.error(`Failed to list messaging integrations- `, err);
    }
    return { data: Array.from(connected) };
  },
  async getAccountTypes() {
    try {
      const response = await queryGraphQL(LIST_ACCOUNT_TYPE, 'list_account_type', {});
      const allAccounts = response?.data?.data?.all_accounts?.rows || [];
      // Derive distinct-on-cloud_provider from all_accounts (client-side dedup)
      const seen = new Set();
      const accountType = allAccounts.filter((item: any) => {
        if (seen.has(item.cloud_provider)) return false;
        seen.add(item.cloud_provider);
        return true;
      });
      return {
        data: { account_type: accountType, all_accounts: allAccounts },
      };
    } catch (err) {
      console.log('Your Error is', err);
      return err;
    }
  },
  async getAllAccount() {
    try {
      const cloudProviders = ['K8s', 'AWS', 'Azure', 'GCP', 'CloudFoundry', 'SelfHosted'];
      // MS Teams is read from its integration rows only.
      const messagingPlatforms = ['slack', 'google_chat', 'discord'];
      const integrationTypes = [
        'github',
        'gitlab',
        'jira',
        'servicenow',
        'pagerduty',
        'zenduty',
        'freshdesk',
        'pagerduty_webhook',
        'zenduty_webhook',
        'prometheus_alertmanager_webhook',
        'datadog_webhook',
        'azure_monitor_webhook',
        'servicenow_webhook',
        'grafana_webhook',
        'postgresql',
        'rabbitmq',
        'mysql',
        'redis',
        'confluence',
        'clickhouse',
        'datadog',
        'argocd',
        'llm',
        'llm_gateway',
        'mcp',
        'loggly',
        'loki',
        'signoz',
        'azure_app_insights',
        'prometheus',
        'otel_clickhouse',
        'chronosphere',
        'orion',
        'sciencelogic',
        'site24x7',
        'ssh',
        'observe',
        'jaeger',
        'ES',
        'pinot',
        'hive',
        'newrelic',
        'newrelic_webhook',
        'last9',
        'vm_agent',
        'mssql',
        'oracle',
        'splunk_observability_platform',
        'splunk_enterprise',
        'grafana_tempo',
        'splunk_webhook',
        'splunk_observability_webhook',
        'cubeapm',
        'cubeapm_webhook',
        'signoz_webhook',
        'dynatrace',
        'dynatrace_webhook',
        'gcp_monitoring_webhook',
        'solarwinds',
        'solarwinds_webhook',
        'elasticsearch_webhook',
        'openobserve',
        'openobserve_webhook',
        'workflow_webhook',
        'event_webhook',
        'orion_webhook',
        'sciencelogic_webhook',
        'site24x7_webhook',
        'google_chat_space',
        'slack',
        'ms_teams',
        'discord',
      ];

      const accountsWhere = gqlStringify({ cloud_provider: { _in: cloudProviders } });
      const integrationsWhere = gqlStringify({ type: { _in: integrationTypes } });
      const queryStr = LIST_ACCOUNT.replace('__WHERE_ACCOUNTS__', accountsWhere).replace('__WHERE_INTEGRATIONS__', integrationsWhere);

      // Fetch accounts+integrations and messaging platforms in parallel
      const [accountsResponse, messagingResponse] = await Promise.all([
        queryGraphQL(queryStr, 'list_account', {}),
        queryGraphQL(LIST_MESSAGING_PLATFORMS_ACTION, 'ListMessagingPlatforms', {
          object: { platform: null },
        }),
      ]);

      const data = accountsResponse?.data?.data;

      // Fail closed only when NEITHER field came back — the envelope below is
      // built unconditionally, so without this a totally errored query returns
      // `all_accounts: []` indistinguishable from a tenant that genuinely has
      // none. The setup gate reads exactly that count, and locking an
      // established tenant out of its own product because one query blipped is
      // the worst outcome available. Same shape `getCloudAccounts` already uses
      // in `api1/home`. The catch below *returns* the error rather than
      // rethrowing, so callers see an Error value and must treat it as
      // "unknown", never as "empty".
      //
      // A caller permitted to read one field but not the other (e.g. an
      // integration-scoped-only grant, no account access at all) gets a real,
      // partial result instead: `accounts_list` and `integrations_list` are two
      // independent GraphQL aliases in one request, and one being
      // Access-Denied must not discard the other's data that fetched fine.
      // But an error that ISN'T access-denied (a timeout, say) must still fail
      // closed even if the sibling alias came back fine — isOnlyAccessDenied
      // (unlike isAccessDenied) requires every error present to be a denial.
      const hasErrors = (accountsResponse?.data?.errors?.length ?? 0) > 0;
      if (!data || (!data.all_accounts && !data.integrations) || (hasErrors && !isOnlyAccessDenied(accountsResponse))) {
        throw new Error(accountsResponse?.data?.errors?.[0]?.message || 'Failed to fetch cloud accounts');
      }

      const messagingData = messagingResponse?.data?.data?.messagingplatforms_list?.data || [];

      // Filter messaging platforms to only include the requested types
      const filteredMessaging = messagingData.filter((mp: any) => messagingPlatforms.includes(mp.platform));

      return {
        data: {
          all_accounts: data?.all_accounts?.rows || [],
          messaging_platforms: filteredMessaging,
          integrations: (data?.integrations?.rows || []).map((i: any) => ({
            ...i,
            status: i.status === 'enabled' ? 'enabled' : i.status,
          })),
        },
      };
    } catch (err) {
      console.log('Your Error is', err);
      return err;
    }
  },
  createAccount: async function (bodyData: CreateAccount) {
    try {
      const response = await queryGraphQL(CREATE_ACCOUNT, 'CreateAccount', { object: bodyData });
      const responseJson = response.data;
      const hasErrors = Array.isArray(responseJson?.errors) && responseJson.errors.length > 0;
      const inserted = responseJson?.data?.accounts_create;
      if (!hasErrors && inserted) {
        return {
          data: {
            data: responseJson.data,
            status: 'SUCCESS',
            message: 'Account added successfully.',
          },
        };
      }
      let message = 'Unable to create account';
      if (hasErrors) {
        message = responseJson.errors[0]?.extensions?.internal?.response?.body?.[0]?.message ?? responseJson.errors[0].message;
      }
      console.error('createAccount failed:', message, { errors: responseJson?.errors, data: responseJson?.data });
      return {
        data: {
          message: message,
          status: 'ERROR',
        },
      };
    } catch (err) {
      console.error('createAccount exception:', err);
      return err;
    }
  },
  addJiraAccount: async function (bodyData: any) {
    try {
      return await queryGraphQL(ADD_TICKET_CONFIGURATION_ACCOUNT, 'AddJiraAccount', {
        bodyData: bodyData,
      });
    } catch (err) {
      console.log('Failed to add jira account', err);
    }
  },
  installDiscord: async function (botToken: string) {
    try {
      const response = await fetch('/api/integrations/discord/install', {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'tenant-id': localStorage.getItem('tenant_id') || '',
          'x-user-email': localStorage.getItem('email') || '',
          Authorization: `Bearer ${localStorage.getItem('token') || ''}`,
        },
        body: JSON.stringify({ bot_token: botToken }),
      });
      const data = await response.json();
      if (!response.ok) {
        throw new Error(data?.detail || data?.error || 'Failed to install Discord integration');
      }
      // data carries bot_username, guild_count and invite_url so the caller can
      // prompt the user to invite the bot to a server when guild_count is 0.
      return { success: true, ...data };
    } catch (err: any) {
      console.log('Failed to install Discord integration', err);
      return { success: false, error: err.message };
    }
  },
  sendTestNotification: async function (platform: string, channel_id: string, team_id?: string) {
    const response = await queryGraphQL(SEND_TEST_NOTIFICATION, 'SendTestNotification', {
      platform,
      channel_id,
      team_id,
    });
    return response?.data?.data?.notifications_check_connection;
  },
  deleteMessagingPlatform: async function (id: string) {
    try {
      return await queryGraphQL(DELETE_MESSAGING_PLATFORM, 'DeleteMessagingPlatform', {
        object: { id },
      });
    } catch (err) {
      console.log('Failed to delete message-', err);
      return err;
    }
  },
  deleteMsTeamsTeam: async function (teamId: string) {
    const response = await queryGraphQL(DELETE_MS_TEAMS_TEAM, 'DeleteMsTeamsTeam', { team_id: teamId });
    return response?.data?.data?.notifications_delete_ms_teams_team;
  },
  deleteMsTeamsConnection: async function () {
    const response = await queryGraphQL(DELETE_MS_TEAMS_CONNECTION, 'DeleteMsTeamsConnection', {});
    return response?.data?.data?.notifications_delete_ms_teams_connection;
  },
  insertAccAttr: async function (data: any) {
    try {
      const response = await queryGraphQL(INSERT_ACC_ATTRIBUTE, 'InsertAccountAttribute', {
        object: { objects: data },
      });
      return response;
    } catch (err) {
      console.log('Failed to add acc attributes-', err);
      return err;
    }
  },
  updateAccount: async function (data: any, update: any) {
    try {
      const object: any = { id: data.id };
      if (update.status) {
        object.status = update.status;
      }
      if (update.account_name) {
        object.account_name = update.account_name;
      }
      if (update.account_env) {
        object.account_env = update.account_env;
      }
      if (update.data) {
        object.data = update.data;
      }
      // Compared against undefined, not truthiness: an empty array clears the
      // AWS region allowlist (back to auto-discovery) and must reach the server.
      if (update.regions !== undefined) {
        object.regions = update.regions;
      }
      const response = await queryGraphQL(UPDATE_ACCOUNT, 'UpdateCloudAccount', { object });
      return response;
    } catch (err) {
      console.log('failed to updated account-', err);
      return err;
    }
  },
  generateAgentToken: async function (accountId: string, agentType?: string) {
    if (accountId === 'demo') return null;
    try {
      const CREATE_AGENT_TOKEN = `
      mutation CreateAgentToken($accountId: String!, $agentType: String) {
        agents_create_token(object: {account_id: $accountId, agent_type: $agentType}) {
          access_secret
          account_id
          access_key
        }
      }
      `;
      const variables: Record<string, string> = { accountId };
      if (agentType) {
        variables.agentType = agentType;
      }
      const response = await queryGraphQL(CREATE_AGENT_TOKEN, 'CreateAgentToken', variables);
      return response;
    } catch (err) {
      console.log('failed to generate agent token- ', err);
      return err;
    }
  },
  /** The current status ('active', 'pending', 'disabled', …) of the given accounts. Rejects on any failure. */
  listAccountStatuses: async function (accountIds: string[]): Promise<{ id: string; status?: string }[]> {
    const queryStr = LIST_ACCOUNT_STATUS.replace('__WHERE__', gqlStringify({ id: { _in: accountIds } }));
    const response = await queryGraphQL(queryStr, 'AccountStatuses');
    const rows = response?.data?.data?.accounts?.rows;
    if (response?.data?.errors?.length || !Array.isArray(rows)) {
      throw new Error('accounts_list returned no rows');
    }
    return rows;
  },
  getDefaultProvider: async function (data: any) {
    try {
      const GET_DEFAULT_PROVIDER = `
      query GetDefaultProvider {
        observability_get_default_provider(request: __WHERE__) {
          provider
          integration_source
          default_index
          available_providers {
            provider
            supported_operators
            supported_operator_descriptors {
              token
              chip_label
              line_label
              kinds
              applicable_data_types
            }
          }
          capabilities {
            supports_cross_zone_communication
            supports_trace_grouping
            supports_log_groups
            supports_service_map
            supports_alert_rules
            alert_rules_reason
            canonical_fields
            by_trace_natural_order_only
            supported_operator_descriptors {
              token
              chip_label
              line_label
              kinds
              applicable_data_types
            }
          }
        }
      }
      `;
      const response = await queryGraphQL(GET_DEFAULT_PROVIDER.replace('__WHERE__', gqlStringify(data)), 'GetDefaultProvider', {});
      return response;
    } catch (error) {
      return error;
    }
  },
  listProviderCapabilities: async function (data: { account_id: string }) {
    if (data.account_id === 'demo') {
      return { data: { data: { observability_list_provider_capabilities: [] } } };
    }
    try {
      const LIST_PROVIDER_CAPABILITIES = `
      query ListProviderCapabilities {
        observability_list_provider_capabilities(request: __WHERE__) {
          provider
          provider_type
          capabilities {
            default_index
            supports_log_groups
            supports_auto_query
            supports_raw_query
            supports_heatmap
            supports_trace_grouping
            supports_service_map
            supports_cross_zone_communication
            supported_operator_descriptors {
              token
              chip_label
              line_label
              kinds
              applicable_data_types
            }
          }
        }
      }
      `;
      const response = await queryGraphQL(LIST_PROVIDER_CAPABILITIES.replace('__WHERE__', gqlStringify(data)), 'ListProviderCapabilities', {});
      return response;
    } catch (error) {
      return error;
    }
  },
  awsOrgOnboard: async function (bodyData: { account_name: string; account_env?: string }) {
    try {
      const response = await queryGraphQL(AWS_ORG_ONBOARD, 'AwsOrgOnboard', { object: bodyData });
      return response?.data;
    } catch (err) {
      console.log('awsOrgOnboard error:', err);
      throw err;
    }
  },
  awsOrgStatus: async function () {
    try {
      const response = await queryGraphQL(AWS_ORG_STATUS, 'AwsOrgStatus', {});
      return response?.data;
    } catch (err) {
      console.log('awsOrgStatus error:', err);
      throw err;
    }
  },
  awsOrgRefreshToken: async function () {
    try {
      const response = await queryGraphQL(AWS_ORG_REFRESH_TOKEN, 'AwsOrgRefreshToken', {});
      return response?.data;
    } catch (err) {
      console.log('awsOrgRefreshToken error:', err);
      throw err;
    }
  },
  awsOnboardStatus: async function (externalId: string) {
    try {
      const response = await queryGraphQL(AWS_ONBOARD_STATUS, 'AwsOnboardStatus', {
        object: { external_id: externalId },
      });
      return response?.data;
    } catch (err) {
      console.log('awsOnboardStatus error:', err);
      throw err;
    }
  },
  // Resolves which tenant owns accountId and whether the calling user is a
  // member of it. Backs the "this account belongs to tenant X" switch prompt.
  checkAccountTenantAccess: async function (accountId: string) {
    const response = await queryGraphQL(ACCOUNT_TENANT_ACCESS, 'AccountTenantAccess', {
      object: { account_id: accountId },
    });
    return response?.data?.data?.accounts_check_tenant_access;
  },
  listAzureSubscriptions: async function (tenantId: string, clientId: string, clientSecret: string) {
    try {
      const response = await queryGraphQL(AZURE_LIST_SUBSCRIPTIONS, 'AzureListSubscriptions', {
        object: { tenant_id: tenantId, client_id: clientId, client_secret: clientSecret },
      });
      // The gateway answers most backend failures with HTTP 200 and an errors
      // array; surface it instead of reporting "no subscriptions".
      if (response?.data?.errors?.length) {
        throw new Error(response.data.errors[0]?.message || 'Failed to list Azure subscriptions');
      }
      return response?.data?.data?.azure_list_subscriptions?.subscriptions || [];
    } catch (err) {
      console.error('listAzureSubscriptions error:', err);
      throw err;
    }
  },
  azureBulkOnboard: async function (data: {
    account_name: string;
    account_env?: string;
    tenant_id: string;
    client_id: string;
    client_secret: string;
    subscriptions: { subscription_id: string; display_name?: string }[];
  }) {
    try {
      const response = await queryGraphQL(AZURE_BULK_ONBOARD, 'AzureBulkOnboard', {
        object: data,
      });
      if (!response?.data) {
        return {
          data: null,
          error: 'Failed to onboard Azure account due to a network or server error.',
        };
      }
      return {
        data: response?.data?.data?.accounts_create_azure_subscriptions_bulk,
        errors: response?.data?.errors,
      };
    } catch (err) {
      console.error('azureBulkOnboard error:', err);
      throw err;
    }
  },
  validateCloudCredentials: async function (bodyData: Record<string, string>) {
    try {
      const response = await queryGraphQL(VALIDATE_CLOUD_CREDENTIALS, 'ValidateCloudCredentials', {
        object: bodyData,
      });
      return response?.data?.data?.cloud_check_credentials;
    } catch (err) {
      console.log('validateCloudCredentials error:', err);
      throw err;
    }
  },
  // Rotate a connected account's stored credential in place (Azure client
  // secret, GCP service-account key, AWS role or access keys), on every account
  // sharing it. validate_only runs the same checks without saving. Returns the full response so the caller can read both
  // affected_rows and any GraphQL errors.
  updateCredentials: async function (data: {
    id: string;
    cloud_provider: string;
    client_secret?: string;
    credentials_json?: string;
    assume_role?: string;
    access_key?: string;
    access_secret?: string;
    validate_only?: boolean;
  }) {
    try {
      const response = await queryGraphQL(UPDATE_CREDENTIALS, 'UpdateCloudCredentials', {
        object: {
          id: data.id,
          cloud_provider: data.cloud_provider,
          client_secret: data.client_secret,
          credentials_json: data.credentials_json,
          assume_role: data.assume_role,
          access_key: data.access_key,
          access_secret: data.access_secret,
          validate_only: data.validate_only,
        },
      });
      return response;
    } catch (err) {
      console.log('updateCredentials error:', err);
      throw err;
    }
  },
  listGcpProjects: async function (credentialsJson: string) {
    try {
      const response = await queryGraphQL(GCP_LIST_PROJECTS, 'GcpListProjects', {
        object: { credentials_json: credentialsJson },
      });
      return response?.data?.data?.gcp_list_projects?.projects || [];
    } catch (err) {
      console.log('listGcpProjects error:', err);
      throw err;
    }
  },
  gcpBulkOnboard: async function (data: Record<string, unknown>) {
    try {
      const response = await queryGraphQL(GCP_BULK_ONBOARD, 'GcpBulkOnboard', {
        object: data,
      });
      if (response?.data === null || response?.data === undefined) {
        return {
          data: null,
          errors: [{ message: 'Failed to onboard GCP account due to a network or server error.' }],
        };
      }
      return {
        data: response?.data?.data?.accounts_create_gcp_projects_bulk,
        errors: response?.data?.errors,
      };
    } catch (err) {
      console.log('gcpBulkOnboard error:', err);
      throw err;
    }
  },
  checkGcpMonitoringPermission: async function (accountId: string) {
    if (accountId === 'demo') {
      return null;
    }
    try {
      const response = await queryGraphQL(CHECK_GCP_MONITORING_PERMISSION, 'CloudCheckMonitoringPermission', {
        object: { account_id: accountId },
      });
      if (response?.data?.errors?.length) {
        throw new Error(response.data.errors[0].message || 'Failed to check monitoring permissions');
      }
      return response?.data?.data?.cloud_check_monitoring_permission;
    } catch (err) {
      console.log('checkGcpMonitoringPermission error:', err);
      throw err;
    }
  },
  setupGcpMonitoringWebhook: async function (accountId: string, webhookUrl: string) {
    if (accountId === 'demo') {
      return null;
    }
    try {
      const response = await queryGraphQL(SETUP_GCP_MONITORING_WEBHOOK, 'CloudSetupMonitoringWebhook', {
        object: { account_id: accountId, webhook_url: webhookUrl },
      });
      if (response?.data?.errors?.length) {
        throw new Error(response.data.errors[0].message || 'Failed to setup GCP monitoring webhook');
      }
      return response?.data?.data?.cloud_setup_monitoring_webhook;
    } catch (err) {
      console.log('setupGcpMonitoringWebhook error:', err);
      throw err;
    }
  },
};
export default apiAccount;
