import { EventListing, DEFAULT_PROVIDER_EVENT_TYPE, defaultProviderAuditSummary, defaultProviderAuditTarget } from '../common';

const state = (fields: Record<string, unknown>) => JSON.stringify({ integration_id: 'int-1', integration_type: 'loki', ...fields });

describe('defaultProviderAuditSummary', () => {
  it('reports the integration that gained the default, per signal', () => {
    expect(defaultProviderAuditSummary(state({ is_default: true, signal: 'logs', integration_name: 'Loki' }))).toBe(
      'Loki set as default log provider'
    );
    expect(defaultProviderAuditSummary(state({ is_default: true, signal: 'metrics', integration_name: 'Prom' }))).toBe(
      'Prom set as default metrics provider'
    );
    expect(defaultProviderAuditSummary(state({ is_default: true, signal: 'traces', integration_name: 'Tempo' }))).toBe(
      'Tempo set as default traces provider'
    );
  });

  it('reports the integration that lost the default', () => {
    expect(defaultProviderAuditSummary(state({ is_default: false, signal: 'logs', integration_name: 'Loki' }))).toBe(
      'Loki is no longer the default log provider'
    );
  });

  it('falls back to "An integration" when the name is missing', () => {
    expect(defaultProviderAuditSummary(state({ is_default: true, signal: 'logs' }))).toBe('An integration set as default log provider');
    expect(defaultProviderAuditSummary(state({ is_default: false, signal: 'traces', integration_name: '' }))).toBe(
      'An integration is no longer the default traces provider'
    );
  });

  it('accepts an already-parsed event_state object', () => {
    expect(defaultProviderAuditSummary({ is_default: true, signal: 'metrics', integration_name: 'Prom' })).toBe(
      'Prom set as default metrics provider'
    );
  });

  it('tolerates an unknown signal and malformed state without throwing', () => {
    expect(defaultProviderAuditSummary(state({ is_default: true, signal: 'llm', integration_name: 'X' }))).toBe('X set as default provider');
    expect(defaultProviderAuditSummary('not json')).toBe('An integration is no longer the default provider');
    expect(defaultProviderAuditSummary(undefined)).toBe('An integration is no longer the default provider');
  });
});

describe('defaultProviderAuditTarget', () => {
  it('shows the integration name', () => {
    expect(defaultProviderAuditTarget(state({ integration_name: 'Loki' }), 'int-1')).toBe('Loki');
  });

  it('falls back to the raw event_target', () => {
    expect(defaultProviderAuditTarget(state({}), 'int-1')).toBe('int-1');
    expect(defaultProviderAuditTarget('', 'int-1')).toBe('int-1');
    expect(defaultProviderAuditTarget('{bad', 'int-1')).toBe('int-1');
  });
});

describe('EventListing', () => {
  it('offers the default-provider type in the Event Type filter', () => {
    expect(EventListing).toContain(DEFAULT_PROVIDER_EVENT_TYPE);
    expect(DEFAULT_PROVIDER_EVENT_TYPE).toBe('INTEGRATION_DEFAULT_PROVIDER_UPDATE');
  });
});
