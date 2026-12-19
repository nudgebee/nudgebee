import apiCloudAccount from '@api1/cloud-account';
import apiOverview from '@api1/overview';
import { ALL_CLOUD_ALERT_SOURCES, CLOUD_ALERT_SOURCES_BY_PROVIDER } from '@lib/cloudAlertSources';
import { queryGraphQL } from '@lib/HttpService';

jest.mock('@lib/HttpService', () => ({
  queryGraphQL: jest.fn(),
  gqlStringify: jest.requireActual('@lib/HttpService').gqlStringify,
  escapeLikePattern: jest.requireActual('@lib/HttpService').escapeLikePattern,
}));

const mockQuery = queryGraphQL as jest.Mock;
const callFor = (op: string) => mockQuery.mock.calls.find((c) => c[1] === op);

beforeEach(() => {
  mockQuery.mockReset();
  mockQuery.mockResolvedValue({ data: { data: {} } });
});

// Every provider writes one source name when the collector polls its alert API
// and another when the provider pushes to our webhook. The lists these tiles
// filter on carried only one name for Azure and a name that is not a source at
// all for GCP, so GCP alarm counts read 0 for weeks (#40154).
describe('CLOUD_ALERT_SOURCES_BY_PROVIDER', () => {
  it('lists both the push and the poll source for every provider', () => {
    expect(CLOUD_ALERT_SOURCES_BY_PROVIDER).toEqual({
      aws: ['AWS_CloudWatch_Alarm', 'AWS_EventBridge'],
      azure: ['azure_monitor_webhook', 'Azure_Monitor_Alert'],
      gcp: ['gcp_monitoring_webhook', 'GCP_Metric_Alert'],
    });
  });

  // `gcp_monitoring_alert` is an event type the GCP webhook handler sets, never
  // a value of events.source — filtering on it matches nothing.
  it('never filters on gcp_monitoring_alert', () => {
    expect(ALL_CLOUD_ALERT_SOURCES).not.toContain('gcp_monitoring_alert');
    expect(ALL_CLOUD_ALERT_SOURCES).toHaveLength(6);
  });
});

describe('alert counts use the real provider source names', () => {
  it('counts Compute Engine alarms with the GCP sources', async () => {
    await apiCloudAccount.cloudAccountEC2Summary('acc-1', { serviceName: 'Compute Engine' });

    expect(callFor('CloudAccEC2Summary')[2].eventsWhere.source).toEqual({ _in: ['gcp_monitoring_webhook', 'GCP_Metric_Alert'] });
  });

  it('counts account-wide alarms with every provider source', async () => {
    await apiCloudAccount.cloudAccountSummary('acc-1');

    const { source } = callFor('CloudAccountSummary')[2].eventsWhere;
    expect(source._in).toEqual(expect.arrayContaining(['GCP_Metric_Alert', 'gcp_monitoring_webhook', 'Azure_Monitor_Alert']));
  });

  it('counts Azure SQL alarms from the poll path as well as the webhook', async () => {
    await apiCloudAccount.cloudAccountRDSSummary('acc-1', { serviceName: 'microsoft.sql/servers' });

    expect(callFor('CloudAccRDSSummary')[2].eventsWhere.source).toEqual({ _in: ['azure_monitor_webhook', 'Azure_Monitor_Alert'] });
  });

  it('counts the overview cards alerts with the GCP sources', async () => {
    await apiOverview.listCloudAccountSummaries(['acc-1']).catch(() => undefined);

    expect(callFor('CloudAccountsOverview')[0]).toContain('GCP_Metric_Alert');
  });
});
