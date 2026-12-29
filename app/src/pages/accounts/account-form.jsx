import { Typography } from '@mui/material';
import { useRouter } from 'next/router';
import PermissionDeniedContent from '@components/common/navigation/PermissionDeniedContent';
import { hasAnyIntegrationGrant, hasPermission, isGrantsOnlyUser, missingPermissionMessage } from '@lib/auth';
import ServiceNowAccountModal from '@components/integrations/modal/ServiceNowAccountModal';
import ZenDutyAccountModal from '@components/integrations/modal/ZenDutyAccountModal';
import FreshdeskAccountModal from '@components/integrations/modal/FreshdeskAccountModal';
import ListIntegrations from './ListIntegrations';
import MessagingIntegrationTile from './MessagingIntegrationTile';
import GoogleChatSpacesPanel from './GoogleChatSpacesPanel';
import TicketingIntegrationTile from './TicketingIntegrationTile';
import JiraAccountModal from '@components/integrations/modal/JiraAccountModal';
import K8sIntegrationTile from './K8sIntegrationTile';
import GithubAccountModal from '@components/integrations/modal/GithubAccountModal';
import GitlabAccountModal from '@components/integrations/modal/GitlabAccountModal';
import PagerDutyAccountModal from '@components/integrations/modal/PagerDutyAccountModal';
import CloudAccountTile from './CloudAccountTile';
import AddAwsAccountModal from './AddAwsAccountModal';
import AddAwsOrgModal from './AddAwsOrgModal';
import AwsOrgDashboard from './AwsOrgDashboard';
import AddAzureAccountModal from './AddAzureAccountModal';
import AddGcpAccountModal from './AddGcpAccountModal';
import AddCloudFoundryAccountModal from './AddCloudFoundryAccountModal';
import AddSelfHostedAccountModal from './AddSelfHostedAccountModal';

export default function AddAccountForm() {
  const { cloudProvider } = useRouter().query;

  // Matches user-management's own gate on the "Integrations" tab (module:
  // 'integrations', pages/user-management/index.jsx) -- without this, a
  // grants-only user the tab hides Integrations from could still reach this
  // form (and connect/configure any integration) by typing the URL. A
  // type-level or entry-level integrations.<type> grant counts too, same as
  // on that tab (see hasAnyIntegrationGrant) — the backend's own
  // canManageIntegrationProvider check still decides which provider/entry
  // this form may actually write.
  const canReadIntegrations = !isGrantsOnlyUser() || hasPermission('integrations', 'Read') || hasAnyIntegrationGrant();
  if (!canReadIntegrations) {
    return <PermissionDeniedContent message={missingPermissionMessage('integrations:Read')} />;
  }

  return (
    <div style={{ paddingTop: 'var(--ds-space-5)' }}>
      {(() => {
        switch (cloudProvider?.toLocaleLowerCase()) {
          case 'jira':
            return <TicketingIntegrationTile tool='jira' displayName='Jira' cloudProvider='JIRA' AccountModalComponent={JiraAccountModal} />;
          case 'slack':
            return (
              <MessagingIntegrationTile
                key='slack'
                provider='slack'
                displayName='Slack'
                installUrl='/api/integrations/slack/install'
                headers={['Team Name', 'Installed At', { name: 'Channels', width: '40%' }, { name: '', width: '10%' }, { name: '', width: '1%' }]}
                hasTeamName={true}
              />
            );
          case 'google_chat':
            return <GoogleChatSpacesPanel />;
          case 'discord':
            return (
              <MessagingIntegrationTile
                key='discord'
                provider='discord'
                displayName='Discord'
                installUrl={null}
                headers={['Installed At', 'Channels', { name: ' ', width: '20%' }, { name: '  ', width: '1%' }]}
                hasTeamName={false}
              />
            );
          case 'pagerduty_webhook':
            return <ListIntegrations integrationName={'pagerduty_webhook'} />;
          case 'zenduty_webhook':
            return <ListIntegrations integrationName={'zenduty_webhook'} />;
          case 'argocd':
            return <ListIntegrations integrationName={'argocd'} />;
          case 'prometheus_alertmanager_webhook':
            return <ListIntegrations integrationName={'prometheus_alertmanager_webhook'} />;
          case 'datadog_webhook':
            return <ListIntegrations integrationName={'datadog_webhook'} />;
          case 'clickhouse':
            return <ListIntegrations integrationName={'clickhouse'} />;
          case 'datadog':
            return <ListIntegrations integrationName={'datadog'} />;
          case 'dynatrace':
            return <ListIntegrations integrationName={'dynatrace'} />;
          case 'mysql':
            return <ListIntegrations integrationName={'mysql'} />;
          case 'rabbitmq':
            return <ListIntegrations integrationName={'rabbitmq'} />;
          case 'confluence':
            return <ListIntegrations integrationName={'confluence'} />;
          case 'k8s':
            return <K8sIntegrationTile />;
          case 'aws':
            return (
              <>
                <CloudAccountTile
                  cloudProvider='AWS'
                  title='Amazon Web Services'
                  AddAccountModalComponent={AddAwsAccountModal}
                  addAccountButtonText='Add AWS Account'
                  AddOrgModalComponent={AddAwsOrgModal}
                  addOrgButtonText='AWS Organization'
                />
                <AwsOrgDashboard />
              </>
            );
          case 'gcp':
            return (
              <CloudAccountTile
                cloudProvider='GCP'
                title='Google Cloud Platform'
                AddAccountModalComponent={AddGcpAccountModal}
                addAccountButtonText='Add GCP Account'
              />
            );
          case 'azure':
            return (
              <CloudAccountTile
                cloudProvider='Azure'
                title='Azure'
                AddAccountModalComponent={AddAzureAccountModal}
                addAccountButtonText='Add Azure Account'
              />
            );
          case 'cloudfoundry':
            return (
              <CloudAccountTile
                cloudProvider='CloudFoundry'
                title='Cloud Foundry'
                AddAccountModalComponent={AddCloudFoundryAccountModal}
                addAccountButtonText='Add Cloud Foundry Account'
              />
            );
          case 'selfhosted':
            return (
              <CloudAccountTile
                cloudProvider='SelfHosted'
                title='Self-Hosted VMs'
                AddAccountModalComponent={AddSelfHostedAccountModal}
                addAccountButtonText='Add Self-Hosted Account'
              />
            );
          case 'msteams':
            return (
              <MessagingIntegrationTile
                key='ms_teams'
                provider='ms_teams'
                displayName='Microsoft Teams'
                headers={['Team', 'Connected by', 'Connected', { name: '', width: '1%' }]}
                mappingMode='team-multi'
              />
            );
          case 'github':
            return <TicketingIntegrationTile tool='github' displayName='Github' cloudProvider='GITHUB' AccountModalComponent={GithubAccountModal} />;
          case 'gitlab':
            return <TicketingIntegrationTile tool='gitlab' displayName='GitLab' cloudProvider='GITLAB' AccountModalComponent={GitlabAccountModal} />;
          case 'servicenow':
            return (
              <TicketingIntegrationTile
                tool='servicenow'
                displayName='ServiceNow'
                cloudProvider='SERVICENOW'
                AccountModalComponent={ServiceNowAccountModal}
              />
            );
          case 'pagerduty':
            return (
              <TicketingIntegrationTile
                tool='pagerduty'
                displayName='PagerDuty'
                cloudProvider='PAGERDUTY'
                AccountModalComponent={PagerDutyAccountModal}
              />
            );
          case 'zenduty':
            return (
              <TicketingIntegrationTile tool='zenduty' displayName='ZenDuty' cloudProvider='ZENDUTY' AccountModalComponent={ZenDutyAccountModal} />
            );
          case 'freshdesk':
            return (
              <TicketingIntegrationTile
                tool='freshdesk'
                displayName='Freshdesk'
                cloudProvider='FRESHDESK'
                AccountModalComponent={FreshdeskAccountModal}
              />
            );
          case 'redis':
            return <ListIntegrations integrationName={'redis'} />;
          case 'llm':
            return <ListIntegrations integrationName={'LLM'} />;
          case 'llm_gateway':
            return <ListIntegrations integrationName={'llm_gateway'} />;
          case 'loggly':
            return <ListIntegrations integrationName={'loggly'} />;
          case 'loki':
            return <ListIntegrations integrationName={'loki'} />;
          case 'es':
            return <ListIntegrations integrationName={'ES'} />;
          case 'pinot':
            return <ListIntegrations integrationName={'pinot'} />;
          case 'hive':
            return <ListIntegrations integrationName={'hive'} />;
          case 'postgres':
            return <ListIntegrations integrationName={'postgres'} />;
          case 'azure_app_insights':
            return <ListIntegrations integrationName={'azure_app_insights'} />;
          case 'prometheus':
            return <ListIntegrations integrationName={'prometheus'} />;
          case 'chronosphere':
            return <ListIntegrations integrationName={'chronosphere'} />;
          case 'orion':
            return <ListIntegrations integrationName={'orion'} />;
          case 'sciencelogic':
            return <ListIntegrations integrationName={'sciencelogic'} />;
          case 'site24x7':
            return <ListIntegrations integrationName={'site24x7'} />;
          case 'otel':
            return <ListIntegrations integrationName={'otel_clickhouse'} />;
          case 'signoz':
            return <ListIntegrations integrationName={'signoz'} />;
          case 'openobserve':
            return <ListIntegrations integrationName={'openobserve'} />;
          case 'openobserve_webhook':
            return <ListIntegrations integrationName={'openobserve_webhook'} />;
          case 'cubeapm':
            return <ListIntegrations integrationName={'cubeapm'} />;
          case 'cubeapm_webhook':
            return <ListIntegrations integrationName={'cubeapm_webhook'} />;
          case 'signoz_webhook':
            return <ListIntegrations integrationName={'signoz_webhook'} />;
          case 'azure_monitor_webhook':
            return <ListIntegrations integrationName={'azure_monitor_webhook'} />;
          case 'ssh':
            return <ListIntegrations integrationName={'ssh'} />;
          case 'observe':
            return <ListIntegrations integrationName={'observe'} />;
          case 'last9':
            return <ListIntegrations integrationName={'last9'} />;
          case 'servicenow_webhook':
            return <ListIntegrations integrationName={'servicenow_webhook'} />;
          case 'jaeger':
            return <ListIntegrations integrationName={'jaeger'} />;
          case 'newrelic_webhook':
            return <ListIntegrations integrationName={'newrelic_webhook'} />;
          case 'grafana_webhook':
            return <ListIntegrations integrationName={'grafana_webhook'} />;
          case 'newrelic':
            return <ListIntegrations integrationName={'newrelic'} />;
          case 'splunk_observability_platform':
            return <ListIntegrations integrationName={'splunk_observability_platform'} />;
          case 'splunk_enterprise':
            return <ListIntegrations integrationName={'splunk_enterprise'} />;
          case 'grafana_tempo':
            return <ListIntegrations integrationName={'grafana_tempo'} />;
          case 'splunk_webhook':
            return <ListIntegrations integrationName={'splunk_webhook'} />;
          case 'splunk_observability_webhook':
            return <ListIntegrations integrationName={'splunk_observability_webhook'} />;
          case 'solarwinds':
            return <ListIntegrations integrationName={'solarwinds'} />;
          case 'solarwinds_webhook':
            return <ListIntegrations integrationName={'solarwinds_webhook'} />;
          case 'elasticsearch_webhook':
            return <ListIntegrations integrationName={'elasticsearch_webhook'} />;
          case 'dynatrace_webhook':
            return <ListIntegrations integrationName={'dynatrace_webhook'} />;
          case 'gcp_monitoring_webhook':
            return <ListIntegrations integrationName={'gcp_monitoring_webhook'} />;
          case 'workflow_webhook':
            return <ListIntegrations integrationName={'workflow_webhook'} />;
          case 'event_webhook':
            return <ListIntegrations integrationName={'event_webhook'} />;
          case 'orion_webhook':
            return <ListIntegrations integrationName={'orion_webhook'} />;
          case 'sciencelogic_webhook':
            return <ListIntegrations integrationName={'sciencelogic_webhook'} />;
          case 'site24x7_webhook':
            return <ListIntegrations integrationName={'site24x7_webhook'} />;
          case 'vm_agent':
            return <ListIntegrations integrationName={'vm_agent'} />;
          case 'mssql':
            return <ListIntegrations integrationName={'mssql'} />;
          case 'oracle':
            return <ListIntegrations integrationName={'oracle'} />;
          case 'mcp':
            return <ListIntegrations integrationName={'mcp'} />;
          default:
            return <Typography>No integration selected</Typography>;
        }
      })()}
    </div>
  );
}
