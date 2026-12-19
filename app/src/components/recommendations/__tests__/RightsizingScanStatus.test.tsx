jest.mock('next-auth/jwt', () => ({ getToken: jest.fn() }));
jest.mock('@lib/internal', () => ({ decodeSessionJWT: jest.fn(), decrypt: jest.fn() }));
jest.mock('@lib/sessionRevocation', () => ({ isSessionRevoked: jest.fn() }));
jest.mock('@lib/clientErrorReporter', () => ({ reportClientError: jest.fn() }));

import { createRef } from 'react';
import { act, render, screen } from '@testing-library/react';
import type { InternalAxiosRequestConfig } from 'axios';
import type { JWT } from 'next-auth/jwt';
import recommendationApi from '@api1/recommendation';
import { getClient } from '@lib/HttpService';
import { tryBypassGraphQL } from '@lib/rpcGateway';
import RightsizingScanStatus, { scanDetails, scanLine, type RightsizingScan, type RightsizingScanStatusHandle } from '../RightsizingScanStatus';

const NOW = new Date('2026-11-13T12:00:00').getTime();
const ago = (minutes: number) => new Date(NOW - minutes * 60_000).toISOString();

function scan(overrides: Partial<RightsizingScan> = {}): RightsizingScan {
  return {
    attempt_id: 'a-1',
    kind: 'vertical',
    outcome: 'finished',
    reason_kind: null,
    reason: null,
    started_at: ago(190),
    progress_at: ago(180),
    ended_at: ago(180),
    workloads_total: 300,
    workloads_read: 288,
    source_failures: 10,
    internal_errors: 2,
    recommendations_saved: 41,
    last_finished_at: ago(180),
    ...overrides,
  };
}

describe('scanLine', () => {
  const line = (s: RightsizingScan | null, kind: 'vertical' | 'volume' = 'vertical', extra = {}) =>
    scanLine(s, kind, { now: NOW, queued: null, ...extra });

  it.each([
    ['finished, pods', scan(), 'vertical', 'Last scan 3h ago · read 288 of 300 workloads'],
    ['finished, PVCs', scan({ kind: 'volume', workloads_total: 59, workloads_read: 1 }), 'volume', 'Last scan 3h ago · usage found for 1 of 59 PVCs'],
    [
      'finished, nothing to scan',
      scan({ workloads_total: 0, workloads_read: 0, reason: 'no workloads to scan' }),
      'vertical',
      'Last scan 3h ago · no workloads to scan',
    ],
    [
      'finished, PVCs not listed',
      scan({ kind: 'volume', workloads_total: null, workloads_read: null, reason_kind: 'source' }),
      'volume',
      "Last scan 3h ago · couldn't list the PVCs",
    ],
    [
      'stopped, source',
      scan({ outcome: 'stopped', reason_kind: 'source' }),
      'vertical',
      "Last scan stopped 3h ago · the metrics source didn't answer",
    ],
    ['stopped, deadline', scan({ outcome: 'stopped', reason_kind: 'deadline' }), 'vertical', 'Last scan stopped 3h ago · ran past its time limit'],
    [
      'stopped, no data',
      scan({ outcome: 'stopped', reason_kind: 'no_data' }),
      'vertical',
      'Last scan stopped 3h ago · no metrics found for any workload',
    ],
    ['stopped, storage', scan({ outcome: 'stopped', reason_kind: 'storage' }), 'vertical', "Last scan stopped 3h ago · results couldn't be saved"],
    ['stopped, internal', scan({ outcome: 'stopped', reason_kind: 'internal' }), 'vertical', 'Last scan stopped 3h ago · internal error'],
    ['stopped, unknown kind', scan({ outcome: 'stopped', reason_kind: 'something_new' }), 'vertical', 'Last scan stopped 3h ago · internal error'],
    [
      'stopped with no counts',
      scan({ outcome: 'stopped', reason_kind: 'source', workloads_total: null, workloads_read: null }),
      'vertical',
      "Last scan stopped 3h ago · the metrics source didn't answer",
    ],
    ['running', scan({ outcome: 'running', started_at: ago(5), ended_at: null }), 'vertical', 'Scanning since 11:55'],
    ['running since yesterday', scan({ outcome: 'running', started_at: ago(26 * 60), ended_at: null }), 'vertical', 'Scanning since 12 Nov 10:00'],
    [
      'lost',
      scan({ outcome: 'lost', reason_kind: 'lost', started_at: ago(60), ended_at: null }),
      'vertical',
      'Last scan (started 11:00) stopped reporting progress',
    ],
  ])('%s', (_name, s, kind, expected) => {
    expect(line(s, kind as 'vertical' | 'volume')).toBe(expected);
  });

  it('falls back to the age of the recommendations when there is no row', () => {
    expect(line(null, 'vertical', { fallbackLastScan: ago(120) })).toBe('Last scan 2h ago');
    expect(line(null, 'vertical')).toBe('');
  });

  it('says a scan is queued, and keeps a running one in front', () => {
    expect(line(scan(), 'vertical', { queued: { baselineRunning: false } })).toBe('Scan queued · last scan 3h ago');
    expect(line(null, 'vertical', { queued: { baselineRunning: false } })).toBe('Scan queued');
    expect(line(scan({ outcome: 'running', started_at: ago(5), ended_at: null }), 'vertical', { queued: { baselineRunning: true } })).toBe(
      'Scanning since 11:55 · another scan queued'
    );
  });
});

describe('scanDetails', () => {
  it('breaks down what was not read and shows the provider text it was given', () => {
    const details = scanDetails(scan({ outcome: 'stopped', reason_kind: 'source', reason: 'failed to connect to SigNoz at <url>' }), 'vertical', {
      queued: null,
    });
    expect(details).toEqual(
      expect.arrayContaining([
        'Not read: 10 metrics source, 2 internal error',
        'Provider: failed to connect to SigNoz at <url>',
        expect.stringMatching(/^Recommendations shown are from the scan that finished /),
      ])
    );
  });

  it('counts the rest as not reached or too little data', () => {
    const details = scanDetails(
      scan({ outcome: 'stopped', reason_kind: 'source', workloads_read: 0, source_failures: 40, internal_errors: 0 }),
      'vertical',
      {
        queued: null,
      }
    );
    expect(details).toContain('Not read: 40 metrics source, 260 not reached or too little data');
  });

  it('dates the recommendations from the page when no finished scan is kept', () => {
    const details = scanDetails(scan({ outcome: 'stopped', reason_kind: 'deadline', last_finished_at: null }), 'vertical', {
      queued: null,
      fallbackLastScan: ago(60 * 24 * 40),
    });
    expect(details).toContainEqual(expect.stringMatching(/^Recommendations last updated /));
  });

  it('says what ends a queued state', () => {
    expect(scanDetails(scan(), 'vertical', { queued: { baselineRunning: false } })).toContainEqual(
      expect.stringContaining('Another scan of this account starting first also ends this')
    );
  });
});

describe('RightsizingScanStatus polling', () => {
  let list: jest.SpyInstance;

  beforeEach(() => {
    jest.useFakeTimers({ now: NOW });
    list = jest.spyOn(recommendationApi, 'listRightsizingScans');
  });
  afterEach(() => {
    list.mockRestore();
    jest.useRealTimers();
  });

  const settle = async () => {
    await act(async () => {
      await Promise.resolve();
    });
  };
  const advance = async (ms: number) => {
    await act(async () => {
      jest.advanceTimersByTime(ms);
      await Promise.resolve();
    });
  };
  const text = () => screen.getByTestId('rs-scan-status').textContent;

  it('follows a running scan to its end, reloads the table once, then stops asking', async () => {
    const running = scan({ attempt_id: 'a-2', outcome: 'running', started_at: ago(1), ended_at: null });
    list
      .mockResolvedValueOnce([running])
      .mockResolvedValueOnce([running])
      .mockResolvedValue([{ ...running, outcome: 'finished', ended_at: ago(0) }]);
    const onFinished = jest.fn();

    render(<RightsizingScanStatus accountId='acc-1' kind='vertical' idPrefix='rs' onFinished={onFinished} />);
    await settle();
    expect(text()).toContain('Scanning since');

    await advance(30_000);
    await advance(30_000);
    expect(text()).toContain('· read 288 of 300 workloads');
    expect(onFinished).toHaveBeenCalledTimes(1);

    const calls = list.mock.calls.length;
    await advance(5 * 60_000);
    expect(list.mock.calls.length).toBe(calls);
    expect(onFinished).toHaveBeenCalledTimes(1);
  });

  it('does not reload the table for the scan it found on load', async () => {
    list.mockResolvedValue([scan()]);
    const onFinished = jest.fn();
    render(<RightsizingScanStatus accountId='acc-1' kind='vertical' idPrefix='rs' onFinished={onFinished} />);
    await settle();
    await advance(60_000);
    expect(onFinished).not.toHaveBeenCalled();
    expect(list).toHaveBeenCalledTimes(1);
  });

  const reScan = async (ref: React.RefObject<RightsizingScanStatusHandle>) => {
    await act(async () => {
      await ref.current?.beforeQueue();
    });
    await act(async () => {
      ref.current?.queued();
      await Promise.resolve();
    });
  };

  it('shows "Scan queued" after Re-scan until a new attempt appears', async () => {
    const before = scan();
    const next = scan({ attempt_id: 'a-2', outcome: 'running', started_at: ago(0), ended_at: null });
    list.mockResolvedValueOnce([before]).mockResolvedValueOnce([before]).mockResolvedValueOnce([before]).mockResolvedValue([next]);
    const ref = createRef<RightsizingScanStatusHandle>();

    render(<RightsizingScanStatus ref={ref} accountId='acc-1' kind='vertical' idPrefix='rs' />);
    await settle();
    await reScan(ref);
    expect(text()).toBe('Scan queued · last scan 3h ago');

    await advance(30_000);
    expect(text()).toBe('Scan queued · last scan 3h ago');
    await advance(30_000);
    expect(text()).toContain('Scanning since');
  });

  it('takes the baseline before the scan is queued, so a scan picked up at once is not "another"', async () => {
    const before = scan();
    const picked = scan({ attempt_id: 'a-2', outcome: 'running', started_at: ago(0), ended_at: null });
    // Load and the pre-queue snapshot see the old scan; a scanner then takes the new one at once.
    list.mockResolvedValueOnce([before]).mockResolvedValueOnce([before]).mockResolvedValue([picked]);
    const ref = createRef<RightsizingScanStatusHandle>();

    render(<RightsizingScanStatus ref={ref} accountId='acc-1' kind='vertical' idPrefix='rs' />);
    await settle();
    await reScan(ref);
    await advance(30_000);
    expect(text()).toBe('Scanning since 12:00');
  });

  it('says another scan is queued only when one was running before the click', async () => {
    const running = scan({ outcome: 'running', started_at: ago(5), ended_at: null });
    list.mockResolvedValue([running]);
    const ref = createRef<RightsizingScanStatusHandle>();

    render(<RightsizingScanStatus ref={ref} accountId='acc-1' kind='vertical' idPrefix='rs' />);
    await settle();
    await reScan(ref);
    expect(text()).toBe('Scanning since 11:55 · another scan queued');
  });

  it('does not enter the queued state when the baseline fetch fails, and stops asking', async () => {
    list.mockResolvedValueOnce([scan()]).mockRejectedValue(new Error('refused'));
    const ref = createRef<RightsizingScanStatusHandle>();
    render(<RightsizingScanStatus ref={ref} accountId='acc-1' kind='vertical' idPrefix='rs' />);
    await settle();
    await reScan(ref);
    expect(text()).toBe('Last scan 3h ago · read 288 of 300 workloads');
    const calls = list.mock.calls.length;
    await advance(5 * 60_000);
    expect(list.mock.calls.length).toBe(calls);
  });

  it('does not keep saying "Scanning" after the status stopped answering', async () => {
    list.mockResolvedValueOnce([scan({ outcome: 'running', started_at: ago(5), ended_at: null })]).mockRejectedValue(new Error('gone'));
    render(<RightsizingScanStatus accountId='acc-1' kind='vertical' idPrefix='rs' fallbackLastScan={ago(120)} />);
    await settle();
    expect(text()).toContain('Scanning since');
    await advance(30_000);
    expect(text()).toBe('Last scan 2h ago');
  });

  it('falls back to the page date when the action fails', async () => {
    list.mockRejectedValue(new Error('invalid action name'));
    render(<RightsizingScanStatus accountId='acc-1' kind='vertical' idPrefix='rs' fallbackLastScan={ago(120)} />);
    await settle();
    expect(text()).toBe('Last scan 2h ago');
    await advance(5 * 60_000);
    expect(list).toHaveBeenCalledTimes(1);
  });

  it('ignores an answer for the account the user just left', async () => {
    let answerA: (rows: RightsizingScan[]) => void = () => undefined;
    list
      .mockImplementationOnce(() => new Promise((resolve) => (answerA = resolve)))
      .mockResolvedValue([scan({ attempt_id: 'b-1', workloads_read: 7, workloads_total: 9 })]);

    const { rerender } = render(<RightsizingScanStatus accountId='acc-a' kind='vertical' idPrefix='rs' />);
    rerender(<RightsizingScanStatus accountId='acc-b' kind='vertical' idPrefix='rs' />);
    await settle();
    await act(async () => answerA([scan({ outcome: 'stopped', reason_kind: 'internal' })]));
    expect(text()).toBe('Last scan 3h ago · read 7 of 9 workloads');
  });

  it('keeps polling a recently lost scan, which can come back, but not an old one', async () => {
    list.mockResolvedValue([scan({ outcome: 'lost', reason_kind: 'lost', started_at: ago(30), progress_at: ago(20), ended_at: null })]);
    const first = render(<RightsizingScanStatus accountId='acc-1' kind='vertical' idPrefix='rs' />);
    await settle();
    await advance(30_000);
    expect(list).toHaveBeenCalledTimes(2);
    first.unmount();

    list.mockReset();
    list.mockResolvedValue([scan({ outcome: 'lost', reason_kind: 'lost', started_at: ago(300), progress_at: ago(240), ended_at: null })]);
    render(<RightsizingScanStatus accountId='acc-2' kind='vertical' idPrefix='rs' />);
    await settle();
    await advance(5 * 60_000);
    expect(list).toHaveBeenCalledTimes(1);
  });

  it('does not ask while the tab is hidden, and asks once when it comes back', async () => {
    const running = scan({ outcome: 'running', started_at: ago(1), ended_at: null });
    list.mockResolvedValue([running]);
    render(<RightsizingScanStatus accountId='acc-1' kind='vertical' idPrefix='rs' />);
    await settle();
    const hidden = jest.spyOn(document, 'hidden', 'get').mockReturnValue(true);
    await advance(5 * 60_000);
    expect(list).toHaveBeenCalledTimes(1);

    hidden.mockReturnValue(false);
    await act(async () => {
      document.dispatchEvent(new Event('visibilitychange'));
      await Promise.resolve();
    });
    expect(list).toHaveBeenCalledTimes(2);
    hidden.mockRestore();
  });
});

describe('listRightsizingScans', () => {
  const jwt = { roles: ['tenant_admin'], tenant: { id: 't1' }, id: 'u1' } as unknown as JWT;
  const originalFetch = global.fetch;
  const originalAdapter = getClient().defaults.adapter;

  beforeEach(() => {
    process.env.SERVICE_API_SERVER_URL = 'http://api-server';
    getClient().defaults.adapter = async (config: InternalAxiosRequestConfig) => {
      const { query, variables } = JSON.parse(config.data);
      const result = await tryBypassGraphQL({
        query,
        variables,
        jwt,
        traceparent: '00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01',
        requestId: 'r1',
      });
      if (!result.handled) throw new Error(`gateway did not handle the request: ${result.reason}`);
      return { data: result.body, status: result.status, statusText: 'OK', headers: {}, config };
    };
  });
  afterEach(() => {
    global.fetch = originalFetch;
    getClient().defaults.adapter = originalAdapter;
  });

  it('reads the rows api-server returns through the gateway', async () => {
    global.fetch = jest.fn(async () => ({
      ok: true,
      status: 200,
      headers: new Headers({ 'content-type': 'application/json' }),
      text: async () => JSON.stringify({ data: [scan()] }),
    })) as unknown as typeof fetch;

    await expect(recommendationApi.listRightsizingScans('acc-1')).resolves.toEqual([scan()]);
    const [url, init] = (global.fetch as jest.Mock).mock.calls[0];
    expect(url).toBe('http://api-server/rpc/recommendation');
    expect(JSON.parse(init.body).action.name).toBe('recommendations_list_rightsizing_scans');
  });

  it('throws when api-server refuses, so the line falls back', async () => {
    global.fetch = jest.fn(async () => ({
      ok: false,
      status: 400,
      headers: new Headers({ 'content-type': 'application/json' }),
      text: async () => JSON.stringify({ message: 'invalid action name' }),
    })) as unknown as typeof fetch;

    await expect(recommendationApi.listRightsizingScans('acc-1')).rejects.toThrow();
  });

  it('asks nothing for the demo account', async () => {
    global.fetch = jest.fn();
    await expect(recommendationApi.listRightsizingScans('demo')).resolves.toEqual([]);
    expect(global.fetch).not.toHaveBeenCalled();
  });
});
