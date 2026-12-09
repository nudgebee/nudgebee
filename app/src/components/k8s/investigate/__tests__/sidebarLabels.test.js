import { isRecordOnlyEvent } from '../sidebarLabels';

describe('isRecordOnlyEvent', () => {
  const labels = { nb_record_only: 'true' };

  it.each(['AWS_CloudWatch_Alarm', 'AWS_EventBridge', 'Azure_Monitor_Alert', 'GCP_Metric_Alert'])('marks a %s event', (source) => {
    expect(isRecordOnlyEvent({ source, labels })).toBe(true);
  });

  it('reads labels that arrive as a JSON string', () => {
    expect(isRecordOnlyEvent({ source: 'Azure_Monitor_Alert', labels: JSON.stringify(labels) })).toBe(true);
  });

  it('does not mark a source whose labels the customer controls, because that alert was notified', () => {
    expect(isRecordOnlyEvent({ source: 'alertmanager', labels })).toBe(false);
  });

  it('does not mark an alert without the label', () => {
    expect(isRecordOnlyEvent({ source: 'GCP_Metric_Alert', labels: { gcp_state: 'CLOSED' } })).toBe(false);
    expect(isRecordOnlyEvent({ source: 'GCP_Metric_Alert' })).toBe(false);
    expect(isRecordOnlyEvent(undefined)).toBe(false);
  });
});
