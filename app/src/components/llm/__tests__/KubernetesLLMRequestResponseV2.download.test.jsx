// Critiques are fetched when the conversation JSON is downloaded, not on every
// conversation load: nothing on screen shows them, and on a long alert
// conversation they run to megabytes (#44529).

import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import apiAskNudgebee from '@api1/ask-nudgebee';
import { toast } from '@ui/Toast';
import KubernetesLLMRequestResponse from '@components/llm/KubernetesLLMRequestResponseV2';

jest.mock('next/router', () => ({ useRouter: () => ({ push: jest.fn(), query: {}, asPath: '/' }) }));
jest.mock('@context/NubiGlobalChatContext', () => ({ useOptionalNubiGlobalChat: () => null }));
jest.mock('@api1/ask-nudgebee', () => ({
  __esModule: true,
  default: { getFeedback: jest.fn(), sendFeedback: jest.fn(), listConversationCritiques: jest.fn() },
}));
jest.mock('@ui/Toast', () => ({ toast: { error: jest.fn(), success: jest.fn() } }));
jest.mock('@ui/Chart', () => ({ __esModule: true, default: { Line: () => null, Bar: () => null } }));
jest.mock('./../common/LLMAnswerRenderer', () => ({ __esModule: true, default: () => null }));
jest.mock('./../common/SavedMemoryLine', () => ({ __esModule: true, default: () => null }));

const conversationJson = {
  data: {
    older_runs_omitted: true,
    llm_conversations: [{ id: 'conv-1', account_id: 'acct-1', status: 'COMPLETED', llm_conversation_messages: [] }],
  },
};

let written;
beforeEach(() => {
  written = null;
  global.Blob = class {
    constructor(parts) {
      written = JSON.parse(parts.join(''));
    }
  };
  global.URL.createObjectURL = jest.fn(() => 'blob:x');
  global.URL.revokeObjectURL = jest.fn();
});

const renderTurn = () =>
  render(
    <KubernetesLLMRequestResponse
      toolCall={{ id: 'turn-1', type: 'response', text: 'answer' }}
      conversationJson={conversationJson}
      messages={[]}
      feedbackManagedExternally
      feedback={{}}
      handleShare={() => undefined}
    />
  );

it('fetches the critiques on download and writes them into the file', async () => {
  apiAskNudgebee.listConversationCritiques.mockResolvedValue({ data: [{ id: 'crit-1' }], errors: [] });
  render(
    <KubernetesLLMRequestResponse
      toolCall={{ id: 'turn-1', type: 'response', text: 'answer' }}
      conversationJson={conversationJson}
      messages={[]}
      feedbackManagedExternally
      feedback={{}}
      handleShare={() => undefined}
    />
  );
  expect(apiAskNudgebee.listConversationCritiques).not.toHaveBeenCalled();

  fireEvent.click(screen.getByRole('button', { name: 'Download conversation JSON' }));

  await waitFor(() => expect(written).not.toBeNull());
  expect(apiAskNudgebee.listConversationCritiques).toHaveBeenCalledWith({ accountId: 'acct-1', conversationId: 'conv-1' });
  expect(written.data.critiques).toEqual([{ id: 'crit-1' }]);
  expect(written.note).toMatch(/older runs were not loaded/);
  expect(conversationJson.data.critiques).toBeUndefined();
});

it('still downloads the file, and says so, when the critiques cannot be loaded', async () => {
  apiAskNudgebee.listConversationCritiques.mockResolvedValue({ data: [], errors: [new Error('timeout')] });
  renderTurn();
  fireEvent.click(screen.getByRole('button', { name: 'Download conversation JSON' }));
  await waitFor(() => expect(written).not.toBeNull());
  expect(written.data.critiques).toEqual([]);
  expect(toast.error).toHaveBeenCalledWith(expect.stringMatching(/without them/));
});
