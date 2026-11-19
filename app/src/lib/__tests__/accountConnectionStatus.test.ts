import { AGENT_NOT_CONNECTED, accountConnectionStatus } from '@lib/accountConnectionStatus';

// The Accounts pages showed every enabled account as Active, so an account whose
// service-account key had been deleted read exactly like a healthy one (#44702).
// The Connection column carries the verdict the Status column cannot.
describe('accountConnectionStatus', () => {
  const connected = { status: 'CONNECTED', status_message: '', connection_status: {} };

  it('says nothing for an account whose agent has never reported', () => {
    expect(accountConnectionStatus(undefined)).toBeNull();
    expect(accountConnectionStatus([])).toBeNull();
    expect(accountConnectionStatus('[]')).toBeNull();
  });

  it('is connected when a sync reported and no credential was rejected', () => {
    const s = accountConnectionStatus([connected]);
    expect(s?.text).toBe('connected');
    expect(s?.tone).toBe('success');
  });

  it('reports rejected credentials, with the provider error in the tooltip', () => {
    const s = accountConnectionStatus([
      { status: 'CONNECTED', connection_status: { events: { auth_failures: 1, err: 'request had invalid authentication credentials' } } },
    ]);
    expect(s?.text).toBe('credentials rejected');
    expect(s?.tone).toBe('critical');
    expect(s?.tooltip).toContain('request had invalid authentication credentials');
  });

  it('reports a failed sync as not connected, with the reason', () => {
    const s = accountConnectionStatus([{ status: AGENT_NOT_CONNECTED, status_message: 'Cost Management API: forbidden' }]);
    expect(s?.text).toBe('not connected');
    expect(s?.tone).toBe('warning');
    expect(s?.tooltip).toContain('Cost Management API: forbidden');
  });

  // The events and resources jobs report CONNECTED even when they fail, so a
  // rejected credential sits next to a CONNECTED status and must still win.
  it('prefers rejected credentials over a CONNECTED status', () => {
    const s = accountConnectionStatus([{ status: 'CONNECTED', connection_status: { events: { auth_failures: 3 } } }]);
    expect(s?.text).toBe('credentials rejected');
  });

  it('takes the worst verdict across an account with several agents', () => {
    expect(accountConnectionStatus([connected, { status: AGENT_NOT_CONNECTED }])?.text).toBe('not connected');
    expect(accountConnectionStatus([{ status: AGENT_NOT_CONNECTED }, { connection_status: { events: { auth_failures: 1 } } }])?.text).toBe(
      'credentials rejected'
    );
  });

  it('reads agents and connection_status that arrive JSON-encoded', () => {
    const s = accountConnectionStatus(JSON.stringify([{ status: 'CONNECTED', connection_status: JSON.stringify({ events: { auth_failures: 2 } }) }]));
    expect(s?.text).toBe('credentials rejected');
  });

  it('falls back to the spends error when the failed sync left no status message', () => {
    const s = accountConnectionStatus([
      { status: AGENT_NOT_CONNECTED, status_message: '', connection_status: { spends: { err: 'bucket missing' } } },
    ]);
    expect(s?.tooltip).toContain('bucket missing');
  });

  it('does not treat a zero failure count as a rejection', () => {
    expect(accountConnectionStatus([{ status: 'CONNECTED', connection_status: { events: { auth_failures: 0, err: 'throttled' } } }])?.text).toBe(
      'connected'
    );
  });

  // A row that exists but has never reported carries no status. Painting that
  // green on no evidence is the bug this column exists to end.
  it('says nothing for an agent row that has not reported a status yet', () => {
    expect(accountConnectionStatus([{ status: null, connection_status: {} }])).toBeNull();
    expect(accountConnectionStatus([{}])).toBeNull();
  });
});
