/**
 * Provider alert sources, exactly as the collectors and webhook handlers write
 * them to `events.source`.
 *
 * Every provider delivers the same alert two ways — the collector polls the
 * provider's alert API, and the provider pushes to our webhook — and the two
 * paths write different source names. A filter listing only one path
 * under-counts; one listing neither reads 0 forever. That is how a GCP
 * account's "Fired Alarm Count" sat at 0 for weeks while 181 alarms fired:
 * three copies of this list all filtered on `gcp_monitoring_alert`, which is an
 * event *type* the webhook handler sets, never a source (#40154).
 *
 * Keep each pair in step with its backend owner:
 *   aws    poll `aws_cloudwatch_alarms_common.go`      push `event_eventbridge_processor.go`
 *   azure  poll `Azure_Monitor_Alert` rows             push `azure_monitor_webhook.go`
 *   gcp    poll `gcloud_monitoring_alerts_common.go`   push `gcp_monitoring_webhook.go`
 */
export const CLOUD_ALERT_SOURCES_BY_PROVIDER = {
  aws: ['AWS_CloudWatch_Alarm', 'AWS_EventBridge'],
  azure: ['azure_monitor_webhook', 'Azure_Monitor_Alert'],
  gcp: ['gcp_monitoring_webhook', 'GCP_Metric_Alert'],
} as const satisfies Record<'aws' | 'azure' | 'gcp', readonly string[]>;

/** Every provider alert source — for counts that span a whole account. */
export const ALL_CLOUD_ALERT_SOURCES: string[] = Object.values(CLOUD_ALERT_SOURCES_BY_PROVIDER).flat();
