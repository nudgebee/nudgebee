// The server caps a first load to the newest runs (older_runs_omitted). The fetcher must not let a
// full reconcile shrink what a tab already shows, must drop stale active rows the snapshot left out,
// and must say on every envelope that older runs were omitted.
import { queryGraphQL } from '@lib/HttpService';
import { createConversationFetcher, getConversationRunsByToolCalls } from '../index';

jest.mock('@lib/HttpService', () => ({ queryGraphQL: jest.fn(), gqlStringify: jest.fn() }));
const query = queryGraphQL as jest.Mock;
const response = (status: string, messages: any[], cursor: string, extra: Record<string, unknown> = {}, convId = 'conv') => ({
  data: {
    data: {
      ai_get_conversation_v3: { conversation: { id: convId, status }, messages, agents: [], tool_calls: [], cursor, ...extra },
    },
  },
});
const msg = (id: string, status: string, created_at: string) => ({ id, status, created_at, message_type: 'generation' });
const opts = { accountId: 'account', sessionId: 'event-fp' };
let replies: any[];
beforeEach(() => {
  replies = [];
  query
    .mockReset()
    .mockImplementation((_q, op) => (op === 'AiGetConversationV3' ? Promise.resolve(replies.shift()) : Promise.resolve({ data: { data: {} } })));
});
const ids = (result: any) => result.data.data.llm_conversations[0].llm_conversation_messages.map((m: any) => m.id);

it('keeps older loaded turns through a full reconcile, and drops a stale active row the snapshot left out', async () => {
  const old = msg('old', 'COMPLETED', '2026-01-01T00:00:00Z');
  const stale = msg('stale', 'IN_PROGRESS', '2026-01-02T00:00:00Z');
  const latest = msg('latest', 'IN_PROGRESS', '2026-01-03T00:00:00Z');
  replies.push(
    response('IN_PROGRESS', [old, stale, latest], 'one'),
    response('COMPLETED', [], 'two'),
    // The capped snapshot holds only the newest run.
    response('COMPLETED', [{ ...latest, status: 'COMPLETED' }], 'three', { older_runs_omitted: true })
  );
  const fetcher = createConversationFetcher();
  await fetcher.fetch(opts);
  const result = await fetcher.fetch(opts);
  expect(ids(result)).toEqual(['old', 'latest']);
});

it('replaces the loaded turns when the session now names a different conversation', async () => {
  replies.push(
    response('IN_PROGRESS', [msg('a', 'IN_PROGRESS', '2026-01-01T00:00:00Z')], 'one'),
    response('COMPLETED', [], 'two'),
    response('COMPLETED', [msg('b', 'COMPLETED', '2026-01-05T00:00:00Z')], 'three', {}, 'conv-new')
  );
  const fetcher = createConversationFetcher();
  await fetcher.fetch(opts);
  expect(ids(await fetcher.fetch(opts))).toEqual(['b']);
});

it('marks every envelope after a capped first load as having older runs omitted', async () => {
  replies.push(
    response('IN_PROGRESS', [msg('m', 'IN_PROGRESS', '2026-01-01T00:00:00Z')], 'one', { older_runs_omitted: true }),
    response('IN_PROGRESS', [], 'two')
  );
  const fetcher = createConversationFetcher();
  expect((await fetcher.fetch(opts)).data.data.older_runs_omitted).toBe(true);
  expect((await fetcher.fetch(opts)).data.data.older_runs_omitted).toBe(true);
  fetcher.reset();
  replies.push(response('IN_PROGRESS', [], 'three'));
  expect((await fetcher.fetch(opts)).data.data.older_runs_omitted).toBe(false);
});

it('reads a run by tool-call id without a session', async () => {
  replies.push(response('COMPLETED', [msg('run', 'COMPLETED', '2026-01-01T00:00:00Z')], 'c', {}, 'archived'));
  const result = await getConversationRunsByToolCalls({ accountId: 'account', toolCallIds: ['tc-1'] });
  const request = query.mock.calls.find((c) => c[1] === 'AiGetConversationV3')[2].request;
  expect(request).toEqual({ account_id: 'account', tool_call_ids: ['tc-1'] });
  expect(result.data.data.llm_conversations[0].id).toBe('archived');
  expect(ids(result)).toEqual(['run']);
});

// Older pages (#44652): read by conversation id with the server's cursor, merged into the same state.
const requests = () => query.mock.calls.filter((c) => c[1] === 'AiGetConversationV3').map((c) => c[2].request);

it('reads older pages with the server cursor, by conversation id, and leaves the delta cursor alone', async () => {
  replies.push(
    response('COMPLETED', [msg('new', 'COMPLETED', '2026-01-03T00:00:00Z')], 'poll-1', { older_runs_omitted: true, older_runs_before: 'c1' }),
    response('COMPLETED', [msg('mid', 'COMPLETED', '2026-01-02T00:00:00Z')], 'page-1', { older_runs_omitted: true, older_runs_before: 'c2' }),
    response('COMPLETED', [msg('old', 'COMPLETED', '2026-01-01T00:00:00Z')], 'page-2', { older_runs_omitted: false }),
    response('COMPLETED', [], 'poll-2')
  );
  const fetcher = createConversationFetcher();
  const first = await fetcher.fetch(opts);
  expect(first.data.data.older_runs_before).toBe('c1');

  const page1 = await fetcher.loadOlder();
  expect(ids(page1)).toEqual(['mid', 'new']);
  expect(page1.data.data).toMatchObject({ older_runs_omitted: true, older_runs_before: 'c2' });

  const page2 = await fetcher.loadOlder();
  expect(ids(page2)).toEqual(['old', 'mid', 'new']);
  expect(page2.data.data).toMatchObject({ older_runs_omitted: false, older_runs_before: null });
  // Nothing older is left to read.
  expect(await fetcher.loadOlder()).toBeNull();

  await fetcher.fetch(opts);
  expect(requests()).toEqual([
    { account_id: 'account', session_id: 'event-fp' },
    { account_id: 'account', conversation_id: 'conv', before: 'c1' },
    { account_id: 'account', conversation_id: 'conv', before: 'c2' },
    // The poll after the pages still sends the first load's cursor.
    { account_id: 'account', session_id: 'event-fp', since: 'poll-1' },
  ]);
});

it('keeps older-page rows through a full reconcile, and the snapshot does not bring the omitted runs back', async () => {
  const live = msg('live', 'IN_PROGRESS', '2026-01-03T00:00:00Z');
  replies.push(
    response('IN_PROGRESS', [live], 'one', { older_runs_omitted: true, older_runs_before: 'c1' }),
    // The only older page, holding a run still marked in progress.
    response('IN_PROGRESS', [msg('old', 'IN_PROGRESS', '2026-01-01T00:00:00Z')], 'page', { older_runs_omitted: false }),
    response('COMPLETED', [], 'two'),
    response('COMPLETED', [{ ...live, status: 'COMPLETED' }], 'three', { older_runs_omitted: true, older_runs_before: 'c1' }),
    response('COMPLETED', [], 'four')
  );
  const fetcher = createConversationFetcher();
  await fetcher.fetch(opts);
  await fetcher.loadOlder();
  // The live row triggers the reconcile; the older-page row survives it.
  const reconciled = await fetcher.fetch(opts);
  expect(ids(reconciled)).toEqual(['old', 'live']);
  expect(reconciled.data.data).toMatchObject({ older_runs_omitted: false, older_runs_before: null });
  // The older-page row alone does not trigger another full read.
  await fetcher.fetch(opts);
  expect(requests().filter((r) => !r.since && !r.before)).toHaveLength(2);
});

it('applies a page that lands while a poll runs, and drops one that lands after a reset', async () => {
  replies.push(
    response('IN_PROGRESS', [msg('new', 'IN_PROGRESS', '2026-01-03T00:00:00Z')], 'one', { older_runs_omitted: true, older_runs_before: 'c1' })
  );
  const fetcher = createConversationFetcher();
  await fetcher.fetch(opts);

  let releasePage: (v: any) => void = () => undefined;
  query.mockImplementationOnce(() => new Promise((resolve) => (releasePage = resolve)));
  const page = fetcher.loadOlder();
  replies.push(response('IN_PROGRESS', [], 'two'));
  await fetcher.fetch(opts);
  releasePage(response('IN_PROGRESS', [msg('old', 'COMPLETED', '2026-01-01T00:00:00Z')], 'page', { older_runs_omitted: false }));
  expect(ids(await page)).toEqual(['old', 'new']);

  replies.push(
    response('IN_PROGRESS', [msg('new', 'IN_PROGRESS', '2026-01-03T00:00:00Z')], 'one', { older_runs_omitted: true, older_runs_before: 'c1' })
  );
  fetcher.reset();
  await fetcher.fetch(opts);
  query.mockImplementationOnce(() => new Promise((resolve) => (releasePage = resolve)));
  const stale = fetcher.loadOlder();
  fetcher.reset();
  releasePage(response('IN_PROGRESS', [msg('old', 'COMPLETED', '2026-01-01T00:00:00Z')], 'page', { older_runs_omitted: false }));
  expect(await stale).toBeNull();
});

it('reads a page once when asked twice, and throws when the read fails', async () => {
  replies.push(
    response('COMPLETED', [msg('new', 'COMPLETED', '2026-01-03T00:00:00Z')], 'one', { older_runs_omitted: true, older_runs_before: 'c1' }),
    response('COMPLETED', [msg('mid', 'COMPLETED', '2026-01-02T00:00:00Z')], 'page', { older_runs_omitted: true, older_runs_before: 'c2' }),
    response('COMPLETED', [msg('mid', 'COMPLETED', '2026-01-02T00:00:00Z')], 'page', { older_runs_omitted: true, older_runs_before: 'c2' }),
    { data: { data: { ai_get_conversation_v3: null }, errors: [{ message: 'boom' }] } }
  );
  const fetcher = createConversationFetcher();
  await fetcher.fetch(opts);
  const [a, b] = await Promise.all([fetcher.loadOlder(), fetcher.loadOlder()]);
  expect(ids(a)).toEqual(['mid', 'new']);
  expect(b).toBeNull();
  await expect(fetcher.loadOlder()).rejects.toThrow('boom');
  // The failed page can be asked for again.
  expect(requests().slice(-1)[0]).toEqual({ account_id: 'account', conversation_id: 'conv', before: 'c2' });
});
