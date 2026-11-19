import { act, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import KBDocumentsModal from '@components/llm/KBDocumentsModal';
import apiKnowledgeBase from '@api1/knowledge-base';
import { AUTOMATION_BRIEF_STORAGE_KEY, openAutomationBuilder, sopAutomationBrief } from '@components/llm/sopAutomationBrief';

jest.mock('@components/llm/sopAutomationBrief', () => {
  const actual = jest.requireActual('@components/llm/sopAutomationBrief');
  return { ...actual, openAutomationBuilder: jest.fn(() => true) };
});

jest.mock('@api1/knowledge-base', () => ({
  __esModule: true,
  default: {
    getKBDocuments: jest.fn(),
    getKBDocument: jest.fn(),
    retriggerKB: jest.fn(),
    setKBDocumentCategory: jest.fn(),
    generateKBDocumentPlan: jest.fn(),
    getKBDocumentPlan: jest.fn(),
  },
}));

const KEY = (n) => `integration-a_knowledge_base|${n}`;

const KB = {
  kinds: ['knowledge', 'sop'],
  shapes: ['decision_tree', 'deterministic_procedure'],
  capabilities: ['kubectl_execute', 'promql_query'],
  capability_details: [
    { name: 'kubectl_execute', surface: 'agent_tool', scope: 'pass_through', description: 'Runs any kubectl command' },
    { name: 'promql_query', surface: 'agent_tool', scope: 'narrow', description: 'Writes PromQL, never runs it' },
  ],
};

const RUNBOOK = {
  id: 'p1',
  title: 'Pod CrashLoopBackOff runbook',
  url: 'https://wiki.example.com/p1',
  document_key: KEY(1),
  note_category: '',
  kind: 'sop',
  shape: 'deterministic_procedure',
  capabilities: ['kubectl_execute', 'promql_query', 'mystery_tool'],
};
const SECOND = {
  id: 'p2',
  title: 'Latency runbook',
  url: 'https://wiki.example.com/p2',
  document_key: KEY(2),
  note_category: '',
  kind: 'knowledge',
  shape: 'narrative_reference',
  capabilities: [],
};
const NOTE = { id: 'kb-1', title: 'Payment runbook', url: null, document_key: '', note_category: '' };

const listing = (items) => apiKnowledgeBase.getKBDocuments.mockResolvedValue({ data: { items, nextOffset: null }, errors: [] });

const renderModal = (props = {}) =>
  render(<KBDocumentsModal open onClose={jest.fn()} accountId='acct-1' kbId='kb-1' kbName='Confluence' knowledgeBase={KB} {...props} />);

const toggle = (title, open = false) => screen.findByRole('button', { name: `${open ? 'Hide' : 'Show'} details for ${title}` });

beforeEach(() => {
  jest.clearAllMocks();
  listing([RUNBOOK, SECOND, NOTE]);
  // Opening the plan tab reads the document's latest review: none unless a test says otherwise.
  apiKnowledgeBase.getKBDocumentPlan.mockResolvedValue({ data: { status: 'none' }, errors: [] });
});

describe('KBDocumentsModal accordion rows', () => {
  it('puts the arrow at the right end of the row, after the view-content button, pointing down while closed', async () => {
    renderModal();
    const row = (await screen.findAllByTestId('kb-document-row'))[0];
    const buttons = within(row).getAllByRole('button');
    const arrow = buttons[buttons.length - 1];
    expect(arrow).toHaveAccessibleName(`Show details for ${RUNBOOK.title}`);
    expect(arrow).toHaveAttribute('aria-expanded', 'false');
    expect(buttons[buttons.length - 2]).toHaveAccessibleName(`View content of ${RUNBOOK.title}`);
    expect(within(arrow).getByTestId('KeyboardArrowDownIcon')).toBeInTheDocument();
  });

  it('has no arrow on a hand-made note, which the classifier does not label per page', async () => {
    renderModal();
    await screen.findByText(NOTE.title);
    expect(screen.queryByRole('button', { name: `Show details for ${NOTE.title}` })).not.toBeInTheDocument();
  });

  it('opens the detail view under the row, flips to an up arrow, and closes on a second click', async () => {
    const user = userEvent.setup();
    renderModal();
    expect(screen.queryByTestId('kb-document-detail-body')).not.toBeInTheDocument();
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    expect(within(body).getByTestId('kb-detail-kind')).toHaveTextContent('SOP');
    const open = await toggle(RUNBOOK.title, true);
    expect(open).toHaveAttribute('aria-expanded', 'true');
    expect(within(open).getByTestId('KeyboardArrowUpIcon')).toBeInTheDocument();
    await user.click(open);
    expect(screen.queryByTestId('kb-document-detail-body')).not.toBeInTheDocument();
  });

  it('lets several rows stay open at once, each on its own tab', async () => {
    const user = userEvent.setup();
    renderModal();
    await user.click(await toggle(RUNBOOK.title));
    await user.click(await toggle(SECOND.title));
    const bodies = await screen.findAllByTestId('kb-document-detail-body');
    expect(bodies).toHaveLength(2);
    await user.click(within(bodies[0]).getByRole('tab', { name: /Capabilities/ }));
    expect(bodies[0]).toHaveTextContent('kubectl_execute');
    expect(within(bodies[1]).getByTestId('kb-detail-kind')).toBeInTheDocument();
  });
});

describe('KBDocumentsModal accordion state is per target', () => {
  it('closes every open detail panel when the modal moves to another knowledge base', async () => {
    const user = userEvent.setup();
    const { rerender } = renderModal();
    await user.click(await toggle(RUNBOOK.title));
    expect(await screen.findByTestId('kb-document-detail-body')).toBeInTheDocument();

    rerender(<KBDocumentsModal open onClose={jest.fn()} accountId='acct-1' kbId='kb-2' kbName='ServiceNow' knowledgeBase={KB} />);

    await toggle(RUNBOOK.title);
    expect(screen.queryByTestId('kb-document-detail-body')).not.toBeInTheDocument();
  });

  it('opens with every panel closed after the modal was closed and opened again', async () => {
    const user = userEvent.setup();
    const { rerender } = renderModal();
    await user.click(await toggle(RUNBOOK.title));
    expect(await screen.findByTestId('kb-document-detail-body')).toBeInTheDocument();

    rerender(<KBDocumentsModal open={false} onClose={jest.fn()} accountId='acct-1' kbId='kb-1' kbName='Confluence' knowledgeBase={KB} />);
    rerender(<KBDocumentsModal open onClose={jest.fn()} accountId='acct-1' kbId='kb-1' kbName='Confluence' knowledgeBase={KB} />);

    await toggle(RUNBOOK.title);
    expect(screen.queryByTestId('kb-document-detail-body')).not.toBeInTheDocument();
  });
});

describe('KBDocumentsModal detail view', () => {
  it('shows the capabilities with what the catalog says about each, and marks one it does not know', async () => {
    const user = userEvent.setup();
    renderModal();
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    await user.click(within(body).getByRole('tab', { name: /Capabilities/ }));
    expect(body).toHaveTextContent('Pass-through');
    expect(body).toHaveTextContent('Runs any kubectl command');
    expect(body).toHaveTextContent('Narrow');
    expect(body).toHaveTextContent('mystery_tool');
    expect(body).toHaveTextContent('Not in catalog');
  });

  it('shows the knowledge base roll-up and how the loaded pages split', async () => {
    const user = userEvent.setup();
    renderModal();
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    await user.click(within(body).getByRole('tab', { name: /Knowledge base/ }));
    expect(within(body).getByTestId('kb-detail-kb-shapes')).toHaveTextContent('Decision Tree');
    expect(within(body).getByTestId('kb-detail-kb-loaded')).toHaveTextContent('1 SOP · 1 knowledge · 0 not classified');
  });

  it('follows a mark set from the row and explains that the mark wins', async () => {
    const user = userEvent.setup();
    apiKnowledgeBase.setKBDocumentCategory.mockResolvedValue({ data: { status: 'ok' }, errors: [] });
    renderModal({ canEdit: true });
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    const group = screen.getByRole('group', { name: `Mark ${RUNBOOK.title} as a fact, an SOP, or excluded` });
    await user.click(within(group).getByRole('radio', { name: 'Fact' }));
    await waitFor(() => expect(within(body).getByTestId('kb-detail-mark')).toHaveTextContent('Fact'));
    expect(body).toHaveTextContent('The classifier says SOP; your mark (Fact) wins.');
  });

  it('shows an excluded page as Exclude, not Fact, and raises no classifier conflict', async () => {
    const user = userEvent.setup();
    listing([{ ...RUNBOOK, note_category: 'excluded' }, SECOND, NOTE]);
    renderModal();
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    expect(within(body).getByTestId('kb-detail-mark')).toHaveTextContent('Exclude');
    expect(body).not.toHaveTextContent('wins.');
  });

  it('degrades to a hint when the knowledge base has no roll-up', async () => {
    const user = userEvent.setup();
    renderModal({ knowledgeBase: null });
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    await user.click(within(body).getByRole('tab', { name: /Knowledge base/ }));
    expect(body).toHaveTextContent('No roll-up is stored for this knowledge base yet.');
  });
});

describe('KBDocumentsModal chip colours tell the elements apart', () => {
  it('makes SOP the standout (green), knowledge neutral, and the shape a quiet outline', async () => {
    renderModal();
    const rows = await screen.findAllByTestId('kb-document-row');
    const kindOf = (row, text) => within(row).getByText(text).closest('[data-tone]');
    expect(kindOf(rows[0], 'Classifier: SOP')).toHaveAttribute('data-tone', 'success');
    expect(kindOf(rows[1], 'Classifier: Knowledge')).toHaveAttribute('data-tone', 'neutral');
    expect(kindOf(rows[0], 'Deterministic Procedure')).toHaveAttribute('data-tone', 'subtle');
    expect(kindOf(rows[1], 'Narrative Reference')).toHaveAttribute('data-tone', 'subtle');
  });

  it('gives capabilities their own chip, only on a page that has some', async () => {
    renderModal();
    const rows = await screen.findAllByTestId('kb-document-row');
    expect(within(rows[0]).getByText('3 capabilities')).toBeInTheDocument();
    expect(within(rows[1]).queryByText(/capabilit/)).not.toBeInTheDocument();
  });
});

const PLAN = {
  document_id: 'p1',
  title: RUNBOOK.title,
  summary: 'Debug a crash-looping pod.',
  truncated: false,
  steps: [
    {
      number: 1,
      title: 'Read the pod logs',
      excerpt: 'kubectl logs checkout',
      excerpt_found: true,
      step_type: 'command',
      capability: 'kubectl_execute',
      surface: 'agent_tool',
      scope: 'pass_through',
      input: 'kubectl logs checkout',
      bucket: 'needs_approval',
    },
    {
      number: 2,
      title: 'Call the on-call lead',
      excerpt: 'call the on-call lead',
      excerpt_found: true,
      step_type: 'human_action',
      human_reason: 'Config changes need sign-off.',
      bucket: 'human',
    },
    {
      number: 3,
      title: 'Port-forward and test',
      excerpt: 'Port-forward to the pod',
      excerpt_found: false,
      step_type: 'command',
      rejected_capability: 'kubectl_port_forward',
      bucket: 'no_capability',
    },
  ],
  coverage: { total: 3, automatic: 0, needs_approval: 1, human: 1, no_capability: 1, informational: 0, automatable_percent: 33 },
};

// The review runs in the background: starting it returns its state, done here unless a test polls.
const reviewed = (plan) => ({ data: { status: 'done', plan }, errors: [] });
// A review kept from earlier, with who ran it and the version of the document it was made from.
const STORED = { reviewed_by: 'Asha Rao', reviewed_at: '2026-11-18T09:00:00Z', version: '3f9a1c' };
const stored = (status, extra = {}) => ({ data: { status, plan: PLAN, ...STORED, ...extra }, errors: [] });

const openPlanTab = async (user) => {
  renderModal({ canEdit: true });
  await user.click(await toggle(RUNBOOK.title));
  const body = await screen.findByTestId('kb-document-detail-body');
  await user.click(within(body).getByRole('tab', { name: /Automation plan/ }));
  return body;
};

describe('KBDocumentsModal automation plan', () => {
  it('reviews the page on request and shows coverage, who acts on each step and what is not in the catalog', async () => {
    apiKnowledgeBase.generateKBDocumentPlan.mockResolvedValue(reviewed(PLAN));
    const user = userEvent.setup();
    renderModal({ canEdit: true });
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    await user.click(within(body).getByRole('tab', { name: /Automation plan/ }));
    await user.click(within(body).getByTestId('kb-document-plan-generate'));

    expect(apiKnowledgeBase.generateKBDocumentPlan).toHaveBeenCalledWith('acct-1', 'kb-1', 'p1');
    const coverage = await within(body).findByTestId('kb-document-plan-coverage');
    expect(coverage).toHaveTextContent('33% automatable');
    expect(coverage).toHaveTextContent('1 needs approval');
    expect(body).toHaveTextContent('Debug a crash-looping pod.');
    expect(body).toHaveTextContent('Config changes need sign-off.');
    expect(body).toHaveTextContent('Proposed "kubectl_port_forward", which is not in the catalog');
    expect(body).toHaveTextContent('Quote not found in the document');
  });

  it('shows read-only general-purpose steps as automatic and counts the assistant reasoning', async () => {
    apiKnowledgeBase.generateKBDocumentPlan.mockResolvedValue(
      reviewed({
        ...PLAN,
        steps: [
          {
            number: 1,
            title: 'List pods',
            excerpt: 'kubectl get pods',
            excerpt_found: true,
            step_type: 'command',
            capability: 'kubectl_execute',
            surface: 'agent_tool',
            scope: 'pass_through',
            effect: 'read',
            bucket: 'automatic',
          },
          { number: 2, title: 'Correlate the evidence', excerpt: 'Correlate the logs', excerpt_found: true, step_type: 'analysis', bucket: 'agent' },
        ],
        coverage: { total: 2, automatic: 1, agent: 1, needs_approval: 0, human: 0, no_capability: 0, informational: 0, automatable_percent: 100 },
      })
    );
    const user = userEvent.setup();
    renderModal({ canEdit: true });
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    await user.click(within(body).getByRole('tab', { name: /Automation plan/ }));
    await user.click(within(body).getByTestId('kb-document-plan-generate'));
    const coverage = await within(body).findByTestId('kb-document-plan-coverage');
    expect(coverage).toHaveTextContent('100% automatable');
    expect(coverage).toHaveTextContent('1 assistant reasoning');
    expect(body).toHaveTextContent('Agent tool · pass_through · read-only');
  });

  it('says what to connect for a step the account cannot run, and what each tool does', async () => {
    apiKnowledgeBase.generateKBDocumentPlan.mockResolvedValue(
      reviewed({
        ...PLAN,
        steps: [
          {
            number: 1,
            title: 'Check the checkout error rate',
            excerpt: 'check the error rate in Datadog',
            excerpt_found: true,
            step_type: 'check',
            capability: 'datadog_metrics_execute',
            surface: 'agent_tool',
            scope: 'pass_through',
            effect: 'read',
            operation: 'read',
            missing_integration: 'Datadog',
            bucket: 'no_integration',
          },
          {
            number: 2,
            title: 'Delete the stuck pod',
            excerpt: 'kubectl delete pod checkout-7d9',
            excerpt_found: true,
            step_type: 'command',
            capability: 'kubectl_execute',
            surface: 'agent_tool',
            scope: 'pass_through',
            effect: 'write',
            operation: 'delete',
            bucket: 'needs_approval',
          },
        ],
        coverage: { total: 2, needs_approval: 1, no_integration: 1, informational: 0, automatable_percent: 50 },
      })
    );
    const user = userEvent.setup();
    renderModal({ canEdit: true });
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    await user.click(within(body).getByRole('tab', { name: /Automation plan/ }));
    await user.click(within(body).getByTestId('kb-document-plan-generate'));

    const coverage = await within(body).findByTestId('kb-document-plan-coverage');
    expect(coverage).toHaveTextContent('50% automatable');
    expect(coverage).toHaveTextContent('1 no integration');
    const datadog = within(body).getByText('Check the checkout error rate').closest('tr');
    expect(datadog).toHaveTextContent('No integration: connect Datadog');
    expect(within(datadog).getByTestId('kb-document-plan-operation')).toHaveTextContent('Read');
    const pod = within(body).getByText('Delete the stuck pod').closest('tr');
    expect(within(pod).getByTestId('kb-document-plan-operation')).toHaveTextContent('Delete');
    // The operation replaces the model's own read/write caption.
    expect(pod).not.toHaveTextContent('changes the system');
  });

  it('labels a rule the SOP sets as a rule, not as information only', async () => {
    apiKnowledgeBase.generateKBDocumentPlan.mockResolvedValue({
      data: {
        ...PLAN,
        steps: [
          {
            number: 1,
            title: 'Never restart checkout',
            excerpt: 'Do not restart checkout',
            excerpt_found: true,
            step_type: 'prose',
            constraint: true,
            bucket: 'informational',
          },
          { number: 2, title: 'Background', excerpt: 'Checkout serves carts', excerpt_found: true, step_type: 'prose', bucket: 'informational' },
        ],
        coverage: { total: 2, informational: 2, automatable_percent: 0 },
      },
      errors: [],
    });
    const user = userEvent.setup();
    renderModal({ canEdit: true });
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    await user.click(within(body).getByRole('tab', { name: /Automation plan/ }));
    await user.click(within(body).getByTestId('kb-document-plan-generate'));
    const rule = (await within(body).findByText('Never restart checkout')).closest('tr');
    expect(within(rule).getByText('Rule')).toBeInTheDocument();
    const background = within(body).getByText('Background').closest('tr');
    expect(within(background).getByText('Info only')).toBeInTheDocument();
  });

  it('shows what each step should find, a step too vague to check with its rewrite, and the pages it points at', async () => {
    apiKnowledgeBase.generateKBDocumentPlan.mockResolvedValue({
      data: {
        ...PLAN,
        steps: [
          {
            number: 1,
            title: 'Check the rollout',
            excerpt: 'all pods Running',
            excerpt_found: true,
            step_type: 'check',
            bucket: 'automatic',
            expected: 'all pods Running',
            expected_source: 'document',
          },
          {
            number: 2,
            title: 'Check the logs',
            excerpt: 'check the logs',
            excerpt_found: true,
            step_type: 'check',
            bucket: 'no_capability',
            expected: 'no ERROR lines',
            expected_source: 'suggested',
            vague: true,
            suggested_rewrite: 'Read the last 15 minutes of checkout logs and go on only if there are no ERROR lines.',
          },
          {
            number: 3,
            title: 'Roll back',
            excerpt: 'see the Deployment runbook',
            excerpt_found: true,
            step_type: 'prose',
            bucket: 'informational',
            references: [
              { text: 'Deployment runbook', status: 'missing' },
              { text: 'Escalation policy', status: 'found', document_title: 'Escalation Policy' },
              { text: 'Release notes', status: 'unchecked' },
            ],
          },
        ],
      },
      errors: [],
    });
    const user = userEvent.setup();
    renderModal({ canEdit: true });
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    await user.click(within(body).getByRole('tab', { name: /Automation plan/ }));
    await user.click(within(body).getByTestId('kb-document-plan-generate'));

    const rollout = (await within(body).findByText('Check the rollout')).closest('tr');
    expect(rollout).toHaveTextContent('Should find: all pods Running');
    expect(rollout).not.toHaveTextContent('(suggested)');
    const logs = within(body).getByText('Check the logs').closest('tr');
    expect(logs).toHaveTextContent('Should find: no ERROR lines (suggested)');
    expect(within(logs).getByTestId('kb-document-plan-vague')).toHaveTextContent(
      'Too vagueSuggested: Read the last 15 minutes of checkout logs and go on only if there are no ERROR lines.'
    );
    const rollBack = within(body).getByText('Roll back').closest('tr');
    expect(within(rollBack).getByTestId('kb-document-plan-reference-missing')).toHaveTextContent(
      'Reference missing“Deployment runbook” is not in any knowledge base'
    );
    expect(rollBack).toHaveTextContent('Refers to “Escalation Policy”, in the knowledge base');
    expect(rollBack).toHaveTextContent('Refers to “Release notes”; the knowledge bases could not be checked');
  });

  it('shows 0% rather than undefined% when the coverage has no percentage', async () => {
    const { automatable_percent: _dropped, ...coverage } = PLAN.coverage;
    apiKnowledgeBase.generateKBDocumentPlan.mockResolvedValue(reviewed({ ...PLAN, coverage }));
    const user = userEvent.setup();
    renderModal({ canEdit: true });
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    await user.click(within(body).getByRole('tab', { name: /Automation plan/ }));
    await user.click(within(body).getByTestId('kb-document-plan-generate'));
    expect(await within(body).findByTestId('kb-document-plan-coverage')).toHaveTextContent('0% automatable');
  });

  it('shows the error instead of a plan when the review fails', async () => {
    apiKnowledgeBase.generateKBDocumentPlan.mockResolvedValue({ data: null, errors: [{ message: 'the platform capability catalog is empty' }] });
    const user = userEvent.setup();
    renderModal({ canEdit: true });
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    await user.click(within(body).getByRole('tab', { name: /Automation plan/ }));
    await user.click(within(body).getByTestId('kb-document-plan-generate'));
    expect(await within(body).findByText('the platform capability catalog is empty')).toBeInTheDocument();
    expect(within(body).queryByTestId('kb-document-plan-coverage')).not.toBeInTheDocument();
  });

  // The review outlives the request that starts it (#44600): the tab polls until it ends.
  describe('while the review runs in the background', () => {
    beforeEach(() => jest.useFakeTimers());
    afterEach(() => jest.useRealTimers());

    const startReview = async () => {
      const user = userEvent.setup({ advanceTimers: jest.advanceTimersByTime });
      renderModal({ canEdit: true });
      await user.click(await toggle(RUNBOOK.title));
      const body = await screen.findByTestId('kb-document-detail-body');
      await user.click(within(body).getByRole('tab', { name: /Automation plan/ }));
      await user.click(within(body).getByTestId('kb-document-plan-generate'));
      return body;
    };
    const nextPoll = () => act(async () => jest.advanceTimersByTime(4000));

    it('says it is reviewing, then shows the plan once the review is done', async () => {
      apiKnowledgeBase.generateKBDocumentPlan.mockResolvedValue({ data: { status: 'running' }, errors: [] });
      apiKnowledgeBase.getKBDocumentPlan.mockResolvedValueOnce({ data: { status: 'running' }, errors: [] }).mockResolvedValueOnce(reviewed(PLAN));
      const body = await startReview();
      expect(await within(body).findByTestId('kb-document-plan-running')).toBeInTheDocument();
      await nextPoll();
      await nextPoll();
      expect(await within(body).findByTestId('kb-document-plan-coverage')).toHaveTextContent('33% automatable');
      expect(within(body).queryByTestId('kb-document-plan-running')).not.toBeInTheDocument();
      expect(apiKnowledgeBase.getKBDocumentPlan).toHaveBeenCalledTimes(2);
      expect(apiKnowledgeBase.getKBDocumentPlan).toHaveBeenCalledWith('acct-1', 'kb-1', 'p1');
    });

    it('picks up a review still running when the plan tab is opened again', async () => {
      apiKnowledgeBase.getKBDocumentPlan
        .mockResolvedValueOnce({ data: { status: 'running' }, errors: [] })
        .mockResolvedValueOnce({ data: null, errors: [{ message: 'network error' }] })
        .mockResolvedValueOnce(reviewed(PLAN));
      const user = userEvent.setup({ advanceTimers: jest.advanceTimersByTime });
      renderModal({ canEdit: true });
      await user.click(await toggle(RUNBOOK.title));
      const body = await screen.findByTestId('kb-document-detail-body');
      await user.click(within(body).getByRole('tab', { name: /Automation plan/ }));
      expect(await within(body).findByTestId('kb-document-plan-running')).toBeInTheDocument();
      // One failed poll does not end the wait.
      await nextPoll();
      await nextPoll();
      expect(await within(body).findByTestId('kb-document-plan-coverage')).toHaveTextContent('33% automatable');
      expect(apiKnowledgeBase.generateKBDocumentPlan).not.toHaveBeenCalled();
    });

    it('keeps the stored plan in view while reviewing again, and shows a failure above it', async () => {
      apiKnowledgeBase.getKBDocumentPlan.mockResolvedValueOnce(stored('done'));
      apiKnowledgeBase.generateKBDocumentPlan.mockResolvedValue({ data: { status: 'running' }, errors: [] });
      apiKnowledgeBase.getKBDocumentPlan.mockResolvedValueOnce(stored('failed', { error: 'kb: the model could not produce a plan' }));
      const body = await openPlanTab(userEvent.setup({ advanceTimers: jest.advanceTimersByTime }));
      await within(body).findByTestId('kb-document-plan-coverage');
      await act(async () => within(body).getByTestId('kb-document-plan-generate').click());
      expect(await within(body).findByTestId('kb-document-plan-running')).toBeInTheDocument();
      expect(within(body).getByTestId('kb-document-plan-reviewed')).toHaveTextContent('version 3f9a1c');
      await nextPoll();
      expect(await within(body).findByText('kb: the model could not produce a plan')).toBeInTheDocument();
      expect(within(body).getByTestId('kb-document-plan-coverage')).toHaveTextContent('33% automatable');
      expect(within(body).getByTestId('kb-document-plan-reviewed')).toHaveTextContent('Reviewed by Asha Rao');
    });

    it('shows why a review failed, and says so when a review is lost', async () => {
      apiKnowledgeBase.generateKBDocumentPlan.mockResolvedValue({ data: { status: 'running' }, errors: [] });
      // The first read is the plan tab opening, before any review.
      apiKnowledgeBase.getKBDocumentPlan.mockResolvedValueOnce({ data: { status: 'none' }, errors: [] });
      apiKnowledgeBase.getKBDocumentPlan.mockResolvedValueOnce({
        data: { status: 'failed', error: 'kb: the model could not produce a plan for this document; try again' },
        errors: [],
      });
      const body = await startReview();
      await nextPoll();
      expect(await within(body).findByText('kb: the model could not produce a plan for this document; try again')).toBeInTheDocument();
      expect(within(body).queryByTestId('kb-document-plan-coverage')).not.toBeInTheDocument();

      // A review whose state expired (the server restarted mid-review) reads as none.
      apiKnowledgeBase.getKBDocumentPlan.mockResolvedValueOnce({ data: { status: 'none' }, errors: [] });
      await act(async () => within(body).getByTestId('kb-document-plan-generate').click());
      await nextPoll();
      expect(await within(body).findByText('The review stopped before it finished. Try again.')).toBeInTheDocument();
    });
  });

  it('keeps the plan when the user switches tabs, without another review', async () => {
    apiKnowledgeBase.generateKBDocumentPlan.mockResolvedValue(reviewed(PLAN));
    const user = userEvent.setup();
    renderModal({ canEdit: true });
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    await user.click(within(body).getByRole('tab', { name: /Automation plan/ }));
    await user.click(within(body).getByTestId('kb-document-plan-generate'));
    await within(body).findByTestId('kb-document-plan-coverage');
    await user.click(within(body).getByRole('tab', { name: /This page/ }));
    await user.click(within(body).getByRole('tab', { name: /Automation plan/ }));
    expect(within(body).getByTestId('kb-document-plan-coverage')).toHaveTextContent('33% automatable');
    expect(apiKnowledgeBase.generateKBDocumentPlan).toHaveBeenCalledTimes(1);
  });

  it('shows the stored plan with who reviewed it and which version when the plan tab opens, without a review', async () => {
    apiKnowledgeBase.getKBDocumentPlan.mockResolvedValue(stored('done'));
    const body = await openPlanTab(userEvent.setup());
    expect(await within(body).findByTestId('kb-document-plan-coverage')).toHaveTextContent('33% automatable');
    const line = within(body).getByTestId('kb-document-plan-reviewed');
    expect(line).toHaveTextContent('Reviewed by Asha Rao');
    expect(line).toHaveTextContent('18 Nov 2026');
    expect(line).toHaveTextContent('version 3f9a1c');
    expect(within(body).getByTestId('kb-document-plan-generate')).toHaveTextContent('Review again');
    expect(apiKnowledgeBase.generateKBDocumentPlan).not.toHaveBeenCalled();
  });

  it('shows the stored plan when the last review of the document failed', async () => {
    apiKnowledgeBase.getKBDocumentPlan.mockResolvedValue(stored('failed', { error: 'kb: the model could not produce a plan' }));
    const body = await openPlanTab(userEvent.setup());
    expect(await within(body).findByTestId('kb-document-plan-coverage')).toHaveTextContent('33% automatable');
    expect(within(body).getByTestId('kb-document-plan-reviewed')).toHaveTextContent('version 3f9a1c');
    expect(within(body).queryByText('kb: the model could not produce a plan')).not.toBeInTheDocument();
  });

  it('does not let a read-only user start a review', async () => {
    const user = userEvent.setup();
    renderModal({ canEdit: false });
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    await user.click(within(body).getByRole('tab', { name: /Automation plan/ }));
    expect(within(body).getByTestId('kb-document-plan-generate')).toBeDisabled();
  });
});

describe('KBDocumentsModal opened on one document (the SOP list)', () => {
  it("loads the listing as usual, then opens that document's plan", async () => {
    apiKnowledgeBase.getKBDocumentPlan.mockResolvedValue(reviewed(PLAN));
    renderModal({ focusDocument: { id: SECOND.id, title: SECOND.title, document_key: SECOND.document_key } });

    const body = await screen.findByTestId('kb-document-detail-body');
    expect(await within(body).findByTestId('kb-document-plan-coverage')).toBeInTheDocument();
    expect(apiKnowledgeBase.getKBDocuments).toHaveBeenCalledWith('acct-1', 'kb-1');
    expect(apiKnowledgeBase.getKBDocumentPlan).toHaveBeenCalledWith('acct-1', 'kb-1', SECOND.id);
    expect(screen.getAllByTestId('kb-document-row')).toHaveLength(3);
  });

  it('puts a document past the first page at the top, with the mark the list read for it', async () => {
    const later = { id: 'p9', title: 'Disk full runbook', url: 'https://wiki.example.com/p9', document_key: KEY(9), note_category: 'sop' };
    renderModal({ focusDocument: later, canEdit: false });

    await screen.findByTestId('kb-document-detail-body');
    const rows = screen.getAllByTestId('kb-document-row');
    expect(rows).toHaveLength(4);
    expect(within(rows[0]).getByText(later.title)).toBeInTheDocument();
    expect(within(rows[0]).getByText('SOP')).toBeInTheDocument();
    expect(apiKnowledgeBase.getKBDocumentPlan).toHaveBeenCalledWith('acct-1', 'kb-1', 'p9');
  });
});

describe('KBDocumentsModal build automation hand-off', () => {
  it('opens the automation builder on this account with the plan as its brief', async () => {
    apiKnowledgeBase.generateKBDocumentPlan.mockResolvedValue(reviewed(PLAN));
    const user = userEvent.setup();
    renderModal({ canEdit: true });
    await user.click(await toggle(RUNBOOK.title));
    const body = await screen.findByTestId('kb-document-detail-body');
    await user.click(within(body).getByRole('tab', { name: /Automation plan/ }));
    expect(within(body).queryByTestId('kb-document-plan-build-automation')).not.toBeInTheDocument();
    await user.click(within(body).getByTestId('kb-document-plan-generate'));
    await user.click(await within(body).findByTestId('kb-document-plan-build-automation'));

    expect(openAutomationBuilder).toHaveBeenCalledWith('acct-1', PLAN);
  });
});

describe('openAutomationBuilder', () => {
  const { openAutomationBuilder: realOpen } = jest.requireActual('@components/llm/sopAutomationBrief');

  it('stores the brief and loads the Automations page for the account', () => {
    const navigate = jest.fn();
    expect(realOpen('acct 1', PLAN, navigate)).toBe(true);
    expect(sessionStorage.getItem(AUTOMATION_BRIEF_STORAGE_KEY)).toBe(sopAutomationBrief(PLAN));
    expect(navigate).toHaveBeenCalledWith('/automation?accountId=acct%201&ai_brief=sop');
  });

  it('does not navigate when the brief cannot be stored', () => {
    const navigate = jest.fn();
    const setItem = jest.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new Error('quota');
    });
    expect(realOpen('acct-1', PLAN, navigate)).toBe(false);
    expect(navigate).not.toHaveBeenCalled();
    setItem.mockRestore();
  });
});

describe('sopAutomationBrief', () => {
  it("tells the builder which steps run, which need approval and which are a person's", () => {
    const brief = sopAutomationBrief({
      title: 'Orders backlog',
      summary: 'Drain the orders queue.',
      steps: [
        {
          number: 1,
          title: 'Check queue depth',
          step_type: 'check',
          bucket: 'automatic',
          capability: 'rabbit_execute',
          surface: 'agent_tool',
          input: 'list queues',
          effect: 'read',
        },
        {
          number: 2,
          title: 'Restart consumers',
          step_type: 'command',
          bucket: 'needs_approval',
          capability: 'k8s.workload_restart',
          surface: 'workflow_task',
          input: 'orders-worker',
        },
        { number: 3, title: 'Correlate', step_type: 'analysis', bucket: 'agent' },
        { number: 4, title: 'Escalate to the orders team', step_type: 'human_action', bucket: 'human', human_reason: 'Needs a ticket and Slack.' },
        { number: 5, title: 'Background', step_type: 'prose', bucket: 'informational' },
        {
          number: 6,
          title: 'Never purge the DLQ',
          excerpt: 'Do not purge orders-dlq',
          excerpt_found: true,
          step_type: 'prose',
          bucket: 'informational',
          constraint: true,
        },
        {
          number: 7,
          title: 'Never scale the consumers',
          excerpt: 'Never scale the orders consumers',
          excerpt_found: false,
          step_type: 'prose',
          bucket: 'informational',
          constraint: true,
        },
      ],
    });
    expect(brief).toContain('Build an automation from the reviewed SOP "Orders backlog". Drain the orders queue.');
    expect(brief).toContain(
      '1. Check queue depth: using rabbit_execute (agent tool) with: list queues. It only reads, so it can run without approval.'
    );
    expect(brief).toContain(
      '2. Restart consumers: using k8s.workload_restart (workflow task) with: orders-worker. It changes the system, so put an approval step before it'
    );
    expect(brief).toContain('3. Correlate: an AI step');
    expect(brief).toContain('4. Escalate to the orders team: a person must do this');
    expect(brief).not.toContain('Background');
    expect(brief).toContain('The SOP sets these rules. Keep them: never add a step that breaks one.\n- Do not purge orders-dlq');
    expect(brief).not.toContain('6.'); // a rule is not a step to build
    // A rule whose quote isn't in the document may be the model's paraphrase, so it isn't passed on.
    expect(brief).not.toContain('orders consumers');
    expect(brief).not.toContain('Never scale');
    expect(brief).toContain('stop the run when an approval is rejected');
  });
  it('tells the builder a step needs an integration the account has not connected', () => {
    const brief = sopAutomationBrief({
      title: 'Checkout errors',
      summary: '',
      steps: [
        {
          number: 1,
          title: 'Check the error rate',
          step_type: 'check',
          bucket: 'no_integration',
          capability: 'datadog_metrics_execute',
          surface: 'agent_tool',
          missing_integration: 'Datadog',
        },
      ],
    });
    expect(brief).toContain(
      '1. Check the error rate: using datadog_metrics_execute (agent tool). It needs Datadog, which this account has not connected, so notify a person to do it and continue when they confirm.'
    );
  });
  it('passes what each step should find as its success condition, and the pages no knowledge base holds', () => {
    const brief = sopAutomationBrief({
      title: 'Checkout deploy',
      summary: '',
      steps: [
        {
          number: 1,
          title: 'Check the rollout',
          step_type: 'check',
          bucket: 'automatic',
          capability: 'kubectl_execute',
          expected: 'all pods Running',
          expected_source: 'document',
        },
        { number: 2, title: 'Check the error rate', step_type: 'check', bucket: 'no_capability', expected: 'under 1%', expected_source: 'suggested' },
        { number: 3, title: 'Check the logs', step_type: 'check', bucket: 'no_capability', vague: true },
        {
          number: 4,
          title: 'Roll back',
          step_type: 'prose',
          bucket: 'informational',
          references: [
            { text: 'Deployment runbook', status: 'missing' },
            { text: 'Escalation policy', status: 'found', document_title: 'Escalation policy' },
            { text: 'Release notes', status: 'unchecked' },
          ],
        },
      ],
    });
    expect(brief).toContain('It only reads, so it can run without approval. Success condition: all pods Running.');
    expect(brief).toContain('Success condition (suggested by the review, not in the SOP): under 1%.');
    expect(brief).toContain('3. Check the logs: no platform capability does this yet');
    expect(brief).toContain('The SOP does not say what this step should find, so ask me what counts as success.');
    expect(brief).toContain('The SOP points to these pages, which are not in any knowledge base.');
    expect(brief).toContain('- Deployment runbook');
    // Only a page verified missing is passed on as missing.
    expect(brief).not.toContain('Escalation policy');
    expect(brief).not.toContain('Release notes');
  });
});
