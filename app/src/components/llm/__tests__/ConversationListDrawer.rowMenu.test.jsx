// The drawer's row menu portals to <body>; its ClickAwayListener must not read that as "away".

import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import ConversationListDrawer from '@components/llm/ConversationListDrawer';
import apiAskNudgebee from '@api1/ask-nudgebee';

jest.mock('next/router', () => ({ useRouter: () => ({ query: {}, isReady: true, push: jest.fn(), replace: jest.fn() }) }));
jest.mock('@lib/auth', () => ({ getUserSession: () => ({ user: { email: 'me@example.com' } }) }));
jest.mock('@api1/ask-nudgebee', () => ({ __esModule: true, default: { llmConversationHistory: jest.fn(), deleteConversation: jest.fn() } }));

const conversation = { id: 'c1', session_id: 's1', title: 'OOMKilled pods', status: 'COMPLETED', account_id: 'acc-b', user: {}, for_status: [] };

const renderDrawer = (props = {}) => {
  const anchor = document.createElement('button');
  document.body.appendChild(anchor);
  return render(
    <ConversationListDrawer
      accountId='acc-b'
      onSelectConversation={jest.fn()}
      selectedId=''
      isVisible
      likedConversations={[]}
      setLikedConversations={jest.fn()}
      triggerButtonRef={{ current: anchor }}
      {...props}
    />
  );
};

describe('ConversationListDrawer row action menu', () => {
  beforeEach(() => {
    apiAskNudgebee.llmConversationHistory.mockReset();
    apiAskNudgebee.llmConversationHistory.mockResolvedValue({ data: { data: { llm_conversations: [conversation] } } });
  });

  // The menu is portaled out of the drawer, so it is not a DOM descendant of the
  // ClickAwayListener's child. MUI still treats it as inside, because the click
  // reaches the child through the React tree — this asserts that, since losing it
  // would close the drawer out from under the action the user just picked.
  it('keeps the drawer open and runs the action when a menu item is clicked', async () => {
    const onClose = jest.fn();
    const handleLike = jest.fn();
    renderDrawer({ onClose, handleLike });

    await waitFor(() => expect(screen.getByText('OOMKilled pods')).toBeInTheDocument());

    const rowEl = screen.getByText('OOMKilled pods').closest('[role="button"]');
    expect(rowEl).not.toBeNull();
    fireEvent.mouseOver(rowEl);
    fireEvent.click(screen.getByLabelText('More actions'));

    const saveItem = await screen.findByText('Save');
    expect(rowEl.contains(saveItem)).toBe(false);

    fireEvent.click(saveItem);

    expect(handleLike).toHaveBeenCalledWith('c1', false);
    expect(onClose).not.toHaveBeenCalled();
  });

  // Control for the test above: proves the click-away listener is live in this
  // harness, so "onClose was not called" there means something.
  it('still closes on a genuine click outside the drawer', async () => {
    const onClose = jest.fn();
    renderDrawer({ onClose, handleLike: jest.fn() });

    await waitFor(() => expect(screen.getByText('OOMKilled pods')).toBeInTheDocument());
    fireEvent.click(document.body);

    expect(onClose).toHaveBeenCalled();
  });
});
