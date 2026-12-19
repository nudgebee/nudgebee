import { renderHook, act } from '@testing-library/react';
import apiAskNudgebee from '@api1/ask-nudgebee';
import { useTokenUsage } from '@hooks/useTokenUsage';

jest.mock('@api1/ask-nudgebee', () => ({
  __esModule: true,
  default: { getConversationUsageMetrics: jest.fn() },
}));

describe('useTokenUsage', () => {
  it('keeps thinking token totals for the conversation and each message', async () => {
    apiAskNudgebee.getConversationUsageMetrics.mockResolvedValue({
      conversation: {
        total_input_tokens: 2000,
        total_output_tokens: 200,
        total_thinking_tokens: 1500,
        messages: [
          {
            message_id: 'm1',
            message_input_tokens: 2000,
            message_output_tokens: 200,
            message_thinking_tokens: 1500,
            agents: [{ agent_name: 'k8s_orchestrator', thinking_tokens: 1500 }],
          },
        ],
      },
    });

    const { result } = renderHook(() => useTokenUsage('account-1'));
    await act(async () => {
      await result.current.fetchTokenUsage('session-1');
    });

    expect(result.current.tokenUsageData.total_thinking_tokens).toBe(1500);
    expect(result.current.messageTokenData.m1.message_thinking_tokens).toBe(1500);
  });
  it('looks the conversation up by session id + account when the conversation id is unknown', async () => {
    apiAskNudgebee.getConversationUsageMetrics.mockClear();
    apiAskNudgebee.getConversationUsageMetrics.mockResolvedValue({ conversation: {} });
    const { result } = renderHook(() => useTokenUsage('account-1'));
    await act(async () => {
      await result.current.fetchTokenUsage('session-1');
    });
    expect(apiAskNudgebee.getConversationUsageMetrics).toHaveBeenCalledWith('account-1', 'session-1');
  });

  it('falls back to the conversation id alone when the chat has no session, and prefers the session when it has one', async () => {
    apiAskNudgebee.getConversationUsageMetrics.mockClear();
    apiAskNudgebee.getConversationUsageMetrics.mockResolvedValue({ conversation: {} });
    const { result } = renderHook(() => useTokenUsage('account-1'));
    await act(async () => {
      await result.current.fetchTokenUsage('', 'conv-1');
    });
    expect(apiAskNudgebee.getConversationUsageMetrics).toHaveBeenCalledWith('account-1', null, 'conv-1');
    await act(async () => {
      await result.current.fetchTokenUsage('session-1', 'conv-1');
    });
    expect(apiAskNudgebee.getConversationUsageMetrics).toHaveBeenLastCalledWith('account-1', 'session-1');
  });
});
