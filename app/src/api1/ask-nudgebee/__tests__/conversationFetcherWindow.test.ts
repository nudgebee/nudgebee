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
