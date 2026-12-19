import React from 'react';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';

jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn(), info: jest.fn(), warning: jest.fn() } }));

const mockAiFollowupResponse = jest.fn();
jest.mock('@api1/ask-nudgebee', () => ({
  __esModule: true,
  default: {
    aiFollowupResponse: (...a) => mockAiFollowupResponse(...a),
  },
}));

// Matches the repo-wide DropdownMenu test double (see TriageRulesManager.test.tsx) — renders
// the trigger plus each item as a plain clickable button, sidestepping the real Popper overlay.
jest.mock('@ui/DropdownMenu', () => ({
  DropdownMenu: ({ items, trigger }) => (
    <div data-testid='followup-cancel-menu'>
      {trigger}
      {(items || []).map((it) => (
        <button key={it.label} data-testid={`menu-${it.label}`} onClick={() => it.onSelect?.()} disabled={it.disabled}>
          {it.label}
        </button>
      ))}
    </div>
  ),
}));

import FollowupSheet from '@components/llm/common/FollowupSheet';

const baseFollowup = {
  response: {
    message_id: 'msg-1',
    agent_id: 'agent-1',
    parent_agent_id: null,
    account_id: 'acct-1',
    message_config: JSON.stringify({ question: 'Continue?', followupType: 'text' }),
    status: 'WAITING',
  },
};

beforeEach(() => {
  jest.clearAllMocks();
  mockAiFollowupResponse.mockResolvedValue({});
});

describe('FollowupSheet cancel menu', () => {
  it('always offers "Skip this question", regardless of onStop', () => {
    render(<FollowupSheet followup={baseFollowup} accountId='acct-1' conversationId='conv-1' />);
    expect(screen.getByTestId('followup-skip-button')).toBeInTheDocument();
    expect(screen.queryByTestId('menu-End conversation')).not.toBeInTheDocument();
  });

  it('offers "End conversation" only when onStop is provided, and calls it directly (no API call)', () => {
    const onStop = jest.fn();
    render(<FollowupSheet followup={baseFollowup} accountId='acct-1' conversationId='conv-1' onStop={onStop} />);

    fireEvent.click(screen.getByTestId('menu-End conversation'));

    expect(onStop).toHaveBeenCalledTimes(1);
    expect(mockAiFollowupResponse).not.toHaveBeenCalled();
  });

  it('dismisses via aiFollowupResponse with resolution "dismiss" and no query text', async () => {
    render(<FollowupSheet followup={baseFollowup} accountId='acct-1' conversationId='conv-1' />);

    fireEvent.click(screen.getByTestId('followup-skip-button'));

    expect(mockAiFollowupResponse).toHaveBeenCalledTimes(1);
    expect(mockAiFollowupResponse).toHaveBeenCalledWith(
      expect.objectContaining({
        account_id: 'acct-1',
        conversation_id: 'conv-1',
        message_id: 'msg-1',
        agent_id: 'agent-1',
        resolution: 'dismiss',
      })
    );
  });
});

describe('FollowupSheet submit failure', () => {
  it('rolls back and reports the budget message when the gateway answers with a 429 error', async () => {
    mockAiFollowupResponse.mockResolvedValue({
      data: {
        errors: [{ message: 'budget: daily budget limit exceeded', extensions: { upstream: { status: 429 } } }],
      },
    });
    const onSubmitError = jest.fn();
    const onSubmitted = jest.fn();
    render(
      <FollowupSheet followup={baseFollowup} accountId='acct-1' conversationId='conv-1' onSubmitError={onSubmitError} onSubmitted={onSubmitted} />
    );

    fireEvent.change(screen.getByPlaceholderText('Type your response…'), { target: { value: 'yes' } });
    fireEvent.click(screen.getByLabelText('Send'));

    await waitFor(() => expect(onSubmitError).toHaveBeenCalledWith(expect.stringContaining('Daily budget limit exceeded')));
    expect(onSubmitted).not.toHaveBeenCalled();
  });
});

describe('FollowupSheet long question with options', () => {
  it('keeps every option outside the scrolling question so all stay in view (#36269)', () => {
    const followup = {
      response: {
        ...baseFollowup.response,
        message_config: JSON.stringify({
          question: `Here's my plan for building your automation:\n\n${'step\n'.repeat(80)}\nWould you like to approve this plan or request changes?`,
          followupType: 'single_select',
          followupOptions: ['Approve and Build', 'Request Changes'],
        }),
      },
    };
    render(<FollowupSheet followup={followup} accountId='acct-1' conversationId='conv-1' />);

    const optionsBox = screen.getByTestId('followup-options');
    expect(screen.getByTestId('followup-question-scroll')).not.toContainElement(optionsBox);
    expect(optionsBox).toHaveTextContent('Approve and Build');
    expect(optionsBox).toHaveTextContent('Request Changes');
  });
});

describe('FollowupSheet long question preview', () => {
  it('shows the account name without markdown asterisks in the one-line head (#39838)', () => {
    const followup = {
      response: {
        ...baseFollowup.response,
        message_config: JSON.stringify({
          question: 'On Kubernetes cluster **iteration-test**:\nRun the automation "QA-186 base manual"?',
          followupType: 'yn',
          followupOptions: ['yes', 'no'],
        }),
      },
    };
    render(<FollowupSheet followup={followup} accountId='acct-1' conversationId='conv-1' />);

    expect(screen.getByText('On Kubernetes cluster iteration-test:')).toBeInTheDocument();
    expect(screen.queryByText(/\*\*iteration-test\*\*/)).not.toBeInTheDocument();
  });
});
