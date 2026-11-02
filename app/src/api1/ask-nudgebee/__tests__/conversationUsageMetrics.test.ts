import { queryGraphQL } from '@lib/HttpService';
import apiAskNudgebee from '../index';

jest.mock('@lib/HttpService', () => ({ queryGraphQL: jest.fn(), gqlStringify: jest.fn() }));
const sent = () => (queryGraphQL as jest.Mock).mock.calls.at(-1)[2];

describe('Ask-Nubi usage metrics request', () => {
  beforeEach(() => (queryGraphQL as jest.Mock).mockResolvedValue({ data: { data: { ai_get_conversation_usage_metrics: { data: { ok: true } } } } }));

  it('sends the session id with the account when the conversation id is unknown', async () => {
    await apiAskNudgebee.getConversationUsageMetrics('acct-1', 'sess-1');
    expect(sent()).toEqual({ conversationId: null, sessionId: 'sess-1', accountId: 'acct-1' });
  });

  it('sends the conversation id alone as conversation_id, never as a session id', async () => {
    await apiAskNudgebee.getConversationUsageMetrics('acct-1', null, 'conv-1');
    expect(sent()).toEqual({ conversationId: 'conv-1', sessionId: null, accountId: null });
    expect((queryGraphQL as jest.Mock).mock.calls.at(-1)[0]).toContain('conversation_id: $conversationId, session_id: $sessionId');
  });
});
