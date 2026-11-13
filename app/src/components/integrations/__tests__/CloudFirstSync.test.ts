jest.mock('@api1/kubernetes1', () => ({ __esModule: true, default: { listCloudAccountFirstSync: jest.fn() } }));
jest.mock('@lib/auth', () => ({ getCurrentTenant: (): { id: string } => ({ id: 't1' }) }));

import { createElement } from 'react';
import { act, render, renderHook, screen } from '@testing-library/react';
import apiKubernetes1 from '@api1/kubernetes1';
import {
  CloudFirstSyncRow,
  CloudFirstSyncStatus,
  evaluateCloudFirstSync,
  findRemovedStacks,
  useCloudFirstSync,
} from '@components/integrations/CloudFirstSync';

const listMock = apiKubernetes1.listCloudAccountFirstSync as jest.Mock;

// A fixed instant well in the past — every `spendsStatus()` default below
// (computed at call time, so it reads "now" under both real and faked
// clocks) is always after it, which is the "fresh" case every non-staleness
// test exercises. #41117's own staleness tests set `updated_at` explicitly.
const STARTED_AT = Date.parse('2026-09-16T11:00:00Z');
const spendsStatus = (err = '', updatedAt = new Date().toISOString()): string => JSON.stringify({ spends: { err, updated_at: updatedAt } });
// A finished cost sync plus the collector's cf_stack marker, as the agent row
// holds them once a rolled-back stack's Delete has disabled the account.
const stackStatus = (status: string, updatedAt?: string): string =>
  JSON.stringify({
    spends: { err: '', updated_at: new Date().toISOString() },
    cf_stack: { stack_name: 'connectToNudgebee-1/guid', stack_status: status, ...(updatedAt ? { updated_at: updatedAt } : {}) },
  });

// #41117: the stack registered the account, a later resource failed, and the
// rollback disabled it — while the cost sync, run before that, said CONNECTED.
describe('findRemovedStacks', () => {
  it('reports a stack removed since the wait began', () => {
    const rows = [{ cloud_account_id: 'a1', status: 'CONNECTED', connection_status: stackStatus('Delete_IN_PROGRESS', '2026-09-16T11:00:20Z') }];
    expect(findRemovedStacks(['a1'], rows, STARTED_AT)).toEqual([
      { accountId: 'a1', failed: true, message: expect.stringContaining('"connectToNudgebee-1" was deleted or rolled back') },
    ]);
  });

  // The wait starts when the dialog's CloudFormation poll notices the
  // registration — in a background tab that poll can run once a minute.
  it('counts a Delete up to five minutes before the wait started', () => {
    const at = (iso: string): CloudFirstSyncRow[] => [{ cloud_account_id: 'a1', connection_status: stackStatus('Delete_IN_PROGRESS', iso) }];
    expect(findRemovedStacks(['a1'], at('2026-09-16T10:59:50Z'), STARTED_AT)).toHaveLength(1);
    expect(findRemovedStacks(['a1'], at('2026-09-16T10:58:30Z'), STARTED_AT)).toHaveLength(1);
    expect(findRemovedStacks(['a1'], at('2026-09-16T10:55:00Z'), STARTED_AT)).toHaveLength(1);
    expect(findRemovedStacks(['a1'], at('2026-09-16T10:54:59Z'), STARTED_AT)).toEqual([]);
  });

  it('ignores a marker left from an earlier stack, or one with no timestamp', () => {
    const old = [{ cloud_account_id: 'a1', connection_status: stackStatus('Delete_IN_PROGRESS', '2026-09-10T08:00:00Z') }];
    const undated = [{ cloud_account_id: 'a1', connection_status: stackStatus('Delete_IN_PROGRESS') }];
    expect(findRemovedStacks(['a1'], old, STARTED_AT)).toEqual([]);
    expect(findRemovedStacks(['a1'], undated, STARTED_AT)).toEqual([]);
  });

  it('ignores a stack that is being created, and a row without one', () => {
    const creating = [{ cloud_account_id: 'a1', connection_status: stackStatus('Create_IN_PROGRESS', '2026-09-16T11:00:20Z') }];
    expect(findRemovedStacks(['a1'], creating, STARTED_AT)).toEqual([]);
    expect(findRemovedStacks(['a1'], [{ cloud_account_id: 'a1', connection_status: spendsStatus() }], STARTED_AT)).toEqual([]);
    expect(findRemovedStacks(['a1'], [], STARTED_AT)).toEqual([]);
  });
});

describe('evaluateCloudFirstSync', () => {
  it('waits while an account has no agent row yet', () => {
    expect(evaluateCloudFirstSync(['a1'], [], STARTED_AT)).toEqual({ allReported: false, issues: [] });
  });

  it('waits on a CONNECTED row the events job wrote before the cost sync reported', () => {
    const rows = [{ cloud_account_id: 'a1', status: 'CONNECTED', status_message: '', connection_status: JSON.stringify({ events: { err: '' } }) }];
    expect(evaluateCloudFirstSync(['a1'], rows, STARTED_AT).allReported).toBe(false);
  });

  it('is done when every account has a clean cost sync', () => {
    const rows = [
      { cloud_account_id: 'a1', status: 'CONNECTED', status_message: '', connection_status: spendsStatus() },
      { cloud_account_id: 'a2', status: 'CONNECTED', status_message: null, connection_status: { spends: { updated_at: '2026-09-16T11:50:09Z' } } },
    ];
    expect(evaluateCloudFirstSync(['a1', 'a2'], rows, STARTED_AT)).toEqual({ allReported: true, issues: [] });
  });

  it('keeps waiting until every account has reported', () => {
    const rows = [{ cloud_account_id: 'a1', status: 'CONNECTED', connection_status: spendsStatus() }];
    expect(evaluateCloudFirstSync(['a1', 'a2'], rows, STARTED_AT).allReported).toBe(false);
  });

  it('reports a failed cost sync', () => {
    const rows = [
      { cloud_account_id: 'a1', status: 'NOT_CONNECTED', status_message: 'Cost Management API: forbidden', connection_status: spendsStatus() },
    ];
    expect(evaluateCloudFirstSync(['a1'], rows, STARTED_AT)).toEqual({
      allReported: true,
      issues: [{ accountId: 'a1', failed: true, message: 'Cost Management API: forbidden' }],
    });
  });

  it('reports a warning when the sync finished CONNECTED with a message', () => {
    const rows = [
      { cloud_account_id: 'a1', status: 'CONNECTED', status_message: 'cost reporting is not configured', connection_status: spendsStatus() },
    ];
    expect(evaluateCloudFirstSync(['a1'], rows, STARTED_AT).issues).toEqual([
      { accountId: 'a1', failed: false, message: 'cost reporting is not configured' },
    ]);
  });

  it('falls back to the spends error when status_message is empty', () => {
    const rows = [{ cloud_account_id: 'a1', status: 'NOT_CONNECTED', status_message: '', connection_status: spendsStatus('bucket missing') }];
    expect(evaluateCloudFirstSync(['a1'], rows, STARTED_AT).issues[0].message).toBe('bucket missing');
  });

  // #41117: `connection_status` is `agent.connection_status || excluded` on
  // the agent row, which already existed for a reconnected account — a
  // `spends` key alone can be the PREVIOUS sync's, not this wait's.
  describe('stale spends — #41117', () => {
    it('keeps waiting on a spends key written well before this wait started', () => {
      // A sync that finished hours before this wait began — a reconnect's
      // leftover result, not this run's.
      const rows = [{ cloud_account_id: 'a1', status: 'CONNECTED', status_message: '', connection_status: spendsStatus('', '2026-09-16T05:00:00Z') }];
      expect(evaluateCloudFirstSync(['a1'], rows, STARTED_AT).allReported).toBe(false);
    });

    it('accepts a spends key written just after this wait started', () => {
      const rows = [{ cloud_account_id: 'a1', status: 'CONNECTED', status_message: '', connection_status: spendsStatus('', '2026-09-16T11:00:05Z') }];
      expect(evaluateCloudFirstSync(['a1'], rows, STARTED_AT).allReported).toBe(true);
    });

    it('tolerates a few seconds of clock skew just before the start time', () => {
      const rows = [{ cloud_account_id: 'a1', status: 'CONNECTED', status_message: '', connection_status: spendsStatus('', '2026-09-16T10:59:55Z') }];
      expect(evaluateCloudFirstSync(['a1'], rows, STARTED_AT).allReported).toBe(true);
    });

    it('trusts a row with no timestamp at all, rather than waiting on it forever', () => {
      const rows = [{ cloud_account_id: 'a1', status: 'CONNECTED', status_message: '', connection_status: JSON.stringify({ spends: {} }) }];
      expect(evaluateCloudFirstSync(['a1'], rows, STARTED_AT).allReported).toBe(true);
    });
  });
});

describe('useCloudFirstSync', () => {
  beforeEach(() => {
    jest.useFakeTimers();
    listMock.mockReset();
  });
  afterEach(() => {
    jest.useRealTimers();
  });

  const flush = async (ms = 0): Promise<void> => {
    await act(async () => {
      jest.advanceTimersByTime(ms);
      await Promise.resolve();
    });
  };

  it('stays idle and never polls without account ids', async () => {
    const { result } = renderHook(() => useCloudFirstSync([], 'AWS'));
    await flush(60000);
    expect(result.current.phase).toBe('idle');
    expect(listMock).not.toHaveBeenCalled();
  });

  it('polls until the cost sync reports, then is done', async () => {
    listMock
      .mockResolvedValueOnce([])
      .mockResolvedValueOnce([{ cloud_account_id: 'a1', status: 'CONNECTED', status_message: '', connection_status: spendsStatus() }]);
    const { result } = renderHook(() => useCloudFirstSync(['a1'], 'AWS'));
    await flush();
    expect(result.current.phase).toBe('waiting');
    expect(listMock).toHaveBeenCalledWith(['a1'], 'AWS');
    await flush(10000);
    expect(result.current.phase).toBe('done');
    await flush(30000);
    expect(listMock).toHaveBeenCalledTimes(2);
  });

  it('stops on a failed sync with the issue', async () => {
    listMock.mockResolvedValue([{ cloud_account_id: 'a1', status: 'NOT_CONNECTED', status_message: 'forbidden', connection_status: spendsStatus() }]);
    const { result } = renderHook(() => useCloudFirstSync(['a1'], 'Azure'));
    await flush();
    expect(result.current).toEqual({ phase: 'attention', issues: [{ accountId: 'a1', failed: true, message: 'forbidden' }] });
  });

  // #41117: QA saw "First data sync ... finished" for an account its own
  // rolled-back stack had just disabled.
  it('reports a rolled-back stack instead of a finished sync, and stops polling', async () => {
    listMock.mockResolvedValue([
      {
        cloud_account_id: 'a1',
        status: 'CONNECTED',
        status_message: '',
        connection_status: stackStatus('Delete_IN_PROGRESS', new Date().toISOString()),
      },
    ]);
    const { result } = renderHook(() => useCloudFirstSync(['a1'], 'AWS'));
    await flush();
    expect(result.current.phase).toBe('removed');
    expect(result.current.issues).toEqual([{ accountId: 'a1', failed: true, message: expect.stringContaining('Add the account again') }]);
    await flush(30000);
    expect(listMock).toHaveBeenCalledTimes(1);
  });

  it('reports a stack rolled back while the cost sync is still running', async () => {
    listMock.mockResolvedValueOnce([{ cloud_account_id: 'a1', status: 'CONNECTED', connection_status: '{}' }]).mockResolvedValueOnce([
      {
        cloud_account_id: 'a1',
        status: 'CONNECTED',
        connection_status: JSON.stringify({ cf_stack: { stack_status: 'Delete_IN_PROGRESS', updated_at: new Date().toISOString() } }),
      },
    ]);
    const { result } = renderHook(() => useCloudFirstSync(['a1'], 'AWS'));
    await flush();
    expect(result.current.phase).toBe('waiting');
    await flush(10000);
    expect(result.current.phase).toBe('removed');
  });

  it('gives up waiting after three minutes', async () => {
    listMock.mockResolvedValue([]);
    const { result } = renderHook(() => useCloudFirstSync(['a1'], 'GCP'));
    await flush();
    for (let i = 0; i < 18; i += 1) {
      await flush(10000);
    }
    expect(result.current.phase).toBe('timeout');
    const calls = listMock.mock.calls.length;
    await flush(60000);
    expect(listMock).toHaveBeenCalledTimes(calls);
  });
});

describe('CloudFirstSyncStatus', () => {
  it('shows a removed stack as a failure with the reason and where to look', () => {
    const issues = [{ accountId: 'a1', failed: true, message: 'Disabled because the CloudFormation stack "s1" was deleted or rolled back in AWS.' }];
    render(createElement(CloudFirstSyncStatus, { phase: 'removed', issues, providerLabel: 'AWS', accountNames: { a1: 'prod-189' } }));
    expect(screen.getByTestId('cloud-first-sync-removed')).toBeInTheDocument();
    expect(screen.getByText('The CloudFormation stack did not complete')).toBeInTheDocument();
    expect(screen.getByText(/prod-189: Disabled because the CloudFormation stack "s1"/)).toBeInTheDocument();
    expect(screen.getByText(/Events tab in the AWS CloudFormation console/)).toBeInTheDocument();
  });
});
