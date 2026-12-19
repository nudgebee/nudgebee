import { summarizeIntegrationHealth } from '../integrationHealth';

describe('summarizeIntegrationHealth', () => {
  it('is unknown when health is missing', () => {
    expect(summarizeIntegrationHealth({})).toMatchObject({ status: 'unknown', label: 'Unknown', tone: 'neutral', scopes: [] });
  });

  it('reads the overall verdict as a string or an object', () => {
    const health = {
      overall: { status: 'healthy' },
      scopes: { '*': { status: 'healthy', last_checked_at: '2026-10-30T09:00:00Z' } },
    };
    for (const h of [health, JSON.stringify(health)]) {
      expect(summarizeIntegrationHealth({ integration_health: h })).toMatchObject({
        status: 'healthy',
        label: 'Healthy',
        tone: 'success',
        checkedAt: '2026-10-30T09:00:00Z',
        scopes: [{ key: '*', name: 'All accounts', status: 'healthy' }],
      });
    }
  });

  it('names each account and keeps per-account reasons', () => {
    const summary = summarizeIntegrationHealth({
      integrations_cloud_accounts: [
        { cloud_account_id: 'a1', cloud_account_name: 'prod' },
        { cloud_account_id: 'a2', cloud_account_name: 'dev' },
      ],
      integration_health: {
        overall: { status: 'unhealthy', reason: '1 of 2 accounts: The agent reports it cannot reach this provider.' },
        scopes: {
          a1: { status: 'unhealthy', reason: 'The agent reports it cannot reach this provider.', last_checked_at: 't2' },
          a2: { status: 'healthy', last_checked_at: 't1' },
        },
      },
    });
    expect(summary).toMatchObject({ status: 'unhealthy', tone: 'critical', checkedAt: 't2' });
    expect(summary.reason).toContain('1 of 2 accounts');
    expect(summary.scopes.map((s) => [s.name, s.label])).toEqual([
      ['dev', 'Healthy'],
      ['prod', 'Unhealthy'],
    ]);
  });

  it('treats an unrecognised status as unknown', () => {
    expect(summarizeIntegrationHealth({ integration_health: { overall: { status: 'degraded' } } }).status).toBe('unknown');
  });
});
