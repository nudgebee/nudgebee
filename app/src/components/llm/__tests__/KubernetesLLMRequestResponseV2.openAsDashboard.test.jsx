// "Open as dashboard" belongs to a turn whose answer is a dashboard, not to every
// turn of a conversation that began as a dashboard generation.

import { render, screen } from '@testing-library/react';
import KubernetesLLMRequestResponse from '@components/llm/KubernetesLLMRequestResponseV2';

jest.mock('next/router', () => ({ useRouter: () => ({ push: jest.fn(), query: {}, asPath: '/' }) }));
jest.mock('@context/NubiGlobalChatContext', () => ({ useOptionalNubiGlobalChat: () => null }));
jest.mock('@api1/ask-nudgebee', () => ({ __esModule: true, default: { getFeedback: jest.fn(), sendFeedback: jest.fn() } }));
jest.mock('@ui/Chart', () => ({ __esModule: true, default: { Line: () => null, Bar: () => null } }));
jest.mock('./../common/LLMAnswerRenderer', () => ({ __esModule: true, default: () => null }));
jest.mock('./../common/SavedMemoryLine', () => ({ __esModule: true, default: () => null }));

const DASHBOARD = JSON.stringify({
  title: 'Cluster health',
  definition: { panels: [{ id: 1, title: 'Ready nodes', type: 'stat', datasource: 'metrics', targets: [{ ref_id: 'A', expr: 'sum(up)' }] }] },
});

const conversationJson = {
  data: {
    llm_conversations: [
      {
        account_id: 'k8s-1',
        source: 'DashboardBuilder',
        status: 'COMPLETED',
        llm_conversation_messages: [
          { id: 'turn-1', status: 'COMPLETED', message: 'Cluster health', response: DASHBOARD, llm_conversation_agents: [] },
          {
            id: 'turn-2',
            status: 'COMPLETED',
            message: 'What does the CPU panel show?',
            response: 'It shows CPU use per node.',
            llm_conversation_agents: [],
          },
        ],
      },
    ],
  },
};

const renderTurn = (id, text) =>
  render(
    <KubernetesLLMRequestResponse
      toolCall={{ id, type: 'response', text }}
      conversationJson={conversationJson}
      messages={[]}
      feedbackManagedExternally
      feedback={{}}
      handleShare={() => undefined}
    />
  );

describe('Open as dashboard', () => {
  it('is offered on the turn that answered with a dashboard', () => {
    renderTurn('turn-1', DASHBOARD);
    expect(screen.getByTestId('nubi-open-as-dashboard-btn')).toBeInTheDocument();
  });

  it('is not offered on a follow-up answered in plain text', () => {
    renderTurn('turn-2', 'It shows CPU use per node.');
    expect(screen.queryByTestId('nubi-open-as-dashboard-btn')).not.toBeInTheDocument();
  });
});
