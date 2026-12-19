// The per-row action menu must escape the chat-history panel's transformed stack.

import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import ConversationList from '@components/llm/ConversationListV2';
import apiAskNudgebee from '@api1/ask-nudgebee';

const mockRouter = { query: {}, isReady: true, pathname: '/ask-nudgebee', asPath: '/ask-nudgebee', push: jest.fn(), replace: jest.fn() };
jest.mock('next/router', () => ({ useRouter: () => mockRouter }));
jest.mock('@lib/auth', () => ({ getUserSession: () => ({ user: { email: 'me@example.com' } }) }));
jest.mock('@context/DataContext', () => ({
  useData: () => ({ allCluster: [{ value: 'acc-b', label: 'payments-gke', cloud_provider: 'GCP' }] }),
}));
jest.mock('@api1/ask-nudgebee', () => ({ __esModule: true, default: { llmConversationHistory: jest.fn(), deleteConversation: jest.fn() } }));

const row = { id: 'c1', session_id: 's1', title: 'OOMKilled pods', status: 'COMPLETED', account_id: 'acc-b', user: {}, for_status: [] };

const renderList = () =>
  render(
    <ConversationList
      onSelectConversation={jest.fn()}
      isConversationListVisible
      triggerHandleNewChat={jest.fn()}
      likedConversations={[]}
      setLikedConversations={jest.fn()}
      rawConversations={[row]}
      setRawConversations={jest.fn()}
      setSelectedConversation={jest.fn()}
    />
  );

describe('ConversationListV2 row action menu', () => {
  beforeEach(() => {
    mockRouter.query = {};
    apiAskNudgebee.llmConversationHistory.mockReset();
    apiAskNudgebee.llmConversationHistory.mockResolvedValue({ data: { data: { llm_conversations: [] } } });
  });

  // The panel root is transformed, so it is the containing block for any
  // `position: fixed` descendant: an inline menu lands outside the panel and
  // outside its own backdrop, and reaching for it drops the row's hover, which
  // unmounts the trigger and the open menu with it. jsdom has no layout, so the
  // geometry itself can't be asserted — the portal is the invariant that
  // prevents it.
  it('renders the menu outside the row so a hover-mounted trigger cannot take it down', async () => {
    renderList();
    await waitFor(() => expect(screen.getByText('OOMKilled pods')).toBeInTheDocument());

    const rowEl = screen.getByText('OOMKilled pods').closest('[role="button"]');
    expect(rowEl).not.toBeNull();
    fireEvent.mouseOver(rowEl);
    fireEvent.click(screen.getByLabelText('More actions'));

    const shareItem = await screen.findByText('Share');
    expect(rowEl.contains(shareItem)).toBe(false);
  });
});
