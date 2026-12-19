import { getConversationAgent, getConversationTree, getConversationUsageMetrics } from '@api1/ai-cost';
import { queryGraphQL } from '@lib/HttpService';

jest.mock('@lib/HttpService', () => ({ queryGraphQL: jest.fn() }));

const sent = () => (queryGraphQL as jest.Mock).mock.calls.at(-1)[2];

describe('LLM Analyser detail calls identify the conversation by its conversation id', () => {
  beforeEach(() => (queryGraphQL as jest.Mock).mockResolvedValue({ data: { data: {} } }));

  const calls: [string, (r: { conversationId?: string; sessionId?: string; accountId?: string }) => Promise<unknown>][] = [
    ['tree', (r) => getConversationTree(r)],
    ['usage metrics', (r) => getConversationUsageMetrics(r)],
    ['agent detail', (r) => getConversationAgent({ ...r, agentId: 'agent-1' })],
  ];

  it.each(calls)('%s: sends only the conversation id, no session and no account', async (_name, call) => {
    await call({ conversationId: 'conv-1', sessionId: 'session-1', accountId: 'acct-1' });
    expect(sent()).toMatchObject({ conversationId: 'conv-1', sessionId: null, accountId: null });
  });

  it.each(calls)('%s: without a conversation id keeps the legacy session + account', async (_name, call) => {
    await call({ sessionId: 'session-1', accountId: 'acct-1' });
    expect(sent()).toMatchObject({ conversationId: null, sessionId: 'session-1', accountId: 'acct-1' });
  });
});
