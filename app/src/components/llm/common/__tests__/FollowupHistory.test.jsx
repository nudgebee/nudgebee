import { render, screen } from '@testing-library/react';

import FollowupHistory from '@components/llm/common/FollowupHistory';

const task = (followupType, question, text, status) => ({
  type: 'followup-question',
  tool: 'followup-question',
  asked_at: '2026-10-01T08:05:00Z',
  last_updated_at: '2026-10-01T08:12:00Z',
  response: { text, status, message_config: JSON.stringify({ followupType, toolName: 'kubectl_execute', question }) },
});

describe('FollowupHistory', () => {
  it('renders nothing when the turn asked nothing', () => {
    const { container } = render(<FollowupHistory followups={[]} />);
    expect(container).toBeEmptyDOMElement();
  });

  it('shows each question and approval with how it ended', () => {
    render(
      <FollowupHistory
        followups={[
          task('tool_config', 'Which k8s-prod Postgres integration?', 'prod', 'COMPLETED'),
          task(
            'tool_confirmation',
            'Tool(kubectl_execute) is trying to update cluster resources.\nCommand - {"command":"kubectl delete pod web-1"}',
            'yes',
            'COMPLETED'
          ),
          task('text', 'Which namespace?', '', 'WAITING'),
        ]}
      />
    );

    const items = screen.getAllByTestId('followup-history-item');
    expect(items.map((i) => i.dataset.outcome)).toEqual(['answered', 'approved', 'unanswered']);
    expect(screen.getByText('Which k8s-prod Postgres integration?')).toBeInTheDocument();
    expect(screen.getByText('prod')).toBeInTheDocument();
    expect(screen.getByText('Approval requested')).toBeInTheDocument();
    expect(screen.getByText('kubectl delete pod web-1')).toBeInTheDocument();
    expect(screen.getByText('Approved')).toBeInTheDocument();
    expect(screen.getByText('No answer')).toBeInTheDocument();
  });

  it('says which account and integration an approval wrote to', () => {
    const approval = (target, crossAccount) => ({
      type: 'followup-question',
      tool: 'followup-question',
      asked_at: '2026-10-03T09:16:00Z',
      last_updated_at: '2026-10-03T09:17:00Z',
      response: {
        text: 'yes',
        status: 'COMPLETED',
        message_config: JSON.stringify({
          followupType: 'tool_confirmation',
          toolName: 'postgres_query_execute',
          question: 'Tool(postgres_query_execute) is trying to delete resources on Kubernetes cluster **k8s-prod** · prod.\nCommand - delete from t',
          target,
          crossAccount,
        }),
      },
    });
    render(
      <FollowupHistory
        followups={[
          approval({ provider: 'kubernetes', kind: 'Kubernetes cluster', name: 'k8s-prod', integration: 'prod' }, true),
          approval({ provider: 'kubernetes', kind: 'Kubernetes cluster', name: 'k8s-dev' }, false),
        ]}
      />
    );
    const targets = screen.getAllByTestId('followup-target');
    expect(targets.map((t) => t.textContent)).toEqual(['k8s-prod · prod', 'k8s-dev']);
    expect(screen.getAllByText('delete from t')).toHaveLength(2);
  });
});

describe('FollowupHistory write review (#44555)', () => {
  const approval = (review) => ({
    type: 'followup-question',
    tool: 'followup-question',
    asked_at: '2026-10-03T09:16:00Z',
    last_updated_at: '2026-10-03T09:17:00Z',
    response: {
      text: 'yes',
      status: 'COMPLETED',
      message_config: JSON.stringify({
        followupType: 'tool_confirmation',
        toolName: 'kubectl_execute',
        question: 'Tool(kubectl_execute) is trying to update cluster resources.\nCommand - kubectl scale deploy web --replicas=3',
        ...(review ? { review } : {}),
      }),
    },
  });

  it('shows no assessment for an approval without a review, and keeps the command', () => {
    render(<FollowupHistory followups={[approval()]} />);
    expect(screen.queryByTestId('followup-review')).not.toBeInTheDocument();
    expect(screen.getByText('kubectl scale deploy web --replicas=3')).toBeInTheDocument();
  });

  it("shows the approval's assessment beside the command", () => {
    render(
      <FollowupHistory
        followups={[
          approval({
            impact: 'Scales web to 3 replicas.',
            undo: 'kubectl scale deploy web --replicas=2',
            reversible: 'yes',
            prior_state_seen: false,
          }),
        ]}
      />
    );
    const block = screen.getByTestId('followup-review');
    expect(block).toHaveTextContent("Assistant's assessment — may be wrong");
    expect(block).toHaveTextContent('Affects: Scales web to 3 replicas.');
    expect(block).toHaveTextContent('Undo: kubectl scale deploy web --replicas=2');
    expect(screen.getByTestId('followup-review-prior-state')).toBeInTheDocument();
    expect(screen.getByText('kubectl scale deploy web --replicas=3')).toBeInTheDocument();
  });
});
