import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import SOPListTab from '@components/llm/SOPListTab';
import apiKnowledgeBase from '@api1/knowledge-base';
import { hasWriteAccess, isTenantAdmin } from '@lib/auth';

jest.mock('@api1/knowledge-base', () => ({
  __esModule: true,
  default: {
    listSOPReviews: jest.fn(),
    getKBDocuments: jest.fn(),
    getKBDocument: jest.fn(),
    getKBDocumentPlan: jest.fn(),
    generateKBDocumentPlan: jest.fn(),
    setKBDocumentCategory: jest.fn(),
    retriggerKB: jest.fn(),
  },
}));

jest.mock('@lib/auth', () => ({
  ...jest.requireActual('@lib/auth'),
  hasWriteAccess: jest.fn(() => true),
  isTenantAdmin: jest.fn(() => false),
}));

const KEY = 'int-1_knowledge_base|p1';
const REVIEWED = {
  kb_id: 'kb-wiki',
  kb_name: 'Confluence',
  kb_type: 'integration',
  integration_id: 'int-1',
  org_kb: true,
  document_id: 'pt-1',
  document_ref: KEY,
  document_key: KEY,
  note_category: 'sop',
  title: 'Restart checkout',
  url: 'https://wiki.example.com/p1',
  reviewed: true,
  version: 'abcdef',
  reviewed_at: '2026-11-19T10:00:00Z',
  reviewed_by: 'Asha Rao',
  automatable_percent: 60,
  needs_approval: 1,
  no_capability: 2,
  no_integration: 3,
};
const UNREVIEWED = {
  ...REVIEWED,
  document_id: 'pt-2',
  document_ref: 'int-1_knowledge_base|p2',
  document_key: 'int-1_knowledge_base|p2',
  title: 'Drain a node',
  reviewed: false,
  version: '',
  reviewed_at: '',
  reviewed_by: '',
  automatable_percent: 0,
  needs_approval: 0,
  no_capability: 0,
  no_integration: 0,
};
const UNOPENABLE = {
  ...UNREVIEWED,
  document_id: '',
  document_ref: 'int-1_knowledge_base|p3',
  document_key: 'int-1_knowledge_base|p3',
  title: 'Fail over Redis',
};
const MANUAL = {
  ...REVIEWED,
  kb_id: 'kb-note',
  kb_name: 'Disk runbook',
  kb_type: 'manual',
  integration_id: null,
  org_kb: false,
  document_id: 'kb-note',
  document_ref: 'kb:kb-note',
  document_key: '',
  note_category: '',
  title: 'Disk runbook',
  url: null,
};
const SUMMARY = { sops: 4, reviewed: 2, average_coverage: 60, no_capability_steps: 4 };

const listed = (items, extra = {}) =>
  apiKnowledgeBase.listSOPReviews.mockResolvedValue({ data: { summary: SUMMARY, items, truncated: false, ...extra }, errors: [] });

beforeEach(() => {
  jest.clearAllMocks();
  listed([REVIEWED, MANUAL, UNREVIEWED, UNOPENABLE]);
  apiKnowledgeBase.getKBDocuments.mockResolvedValue({ data: { items: [], nextOffset: null }, errors: [] });
  apiKnowledgeBase.getKBDocumentPlan.mockResolvedValue({ data: { status: 'none' }, errors: [] });
});

describe('SOPListTab', () => {
  it('sums the SOPs up in the header, with the average coverage against how many are reviewed', async () => {
    render(<SOPListTab accountId='acct-1' />);
    await screen.findByTestId('sop-list-summary');
    expect(document.getElementById('sop-list-total-sops')).toHaveTextContent(/SOPs\s*4/);
    expect(document.getElementById('sop-list-average-coverage')).toHaveTextContent(/Average coverage\s*60%\s*2 of 4 reviewed/);
    expect(document.getElementById('sop-list-no-capability')).toHaveTextContent(/Steps with no capability\s*4/);
    expect(apiKnowledgeBase.listSOPReviews).toHaveBeenCalledWith('acct-1');
    expect(screen.getByText(/Pages appear here once marked SOP, classified, or reviewed/)).toBeInTheDocument();
  });

  it("lists each SOP's coverage, approval and capability gaps and when it was reviewed; an unreviewed one says so", async () => {
    render(<SOPListTab accountId='acct-1' />);
    const table = await screen.findByRole('table');
    expect(within(table).getByText('No integration')).toBeInTheDocument();
    const reviewedRow = within(table).getByText(REVIEWED.title).closest('tr');
    expect(reviewedRow).toHaveTextContent('60%');
    expect(reviewedRow).toHaveTextContent('Asha Rao');
    const cells = within(reviewedRow).getAllByRole('cell');
    expect(cells.slice(3, 6).map((cell) => cell.textContent)).toEqual(['1', '2', '3']);
    expect(within(table).getByText(UNREVIEWED.title).closest('tr')).toHaveTextContent('Not reviewed');
  });

  it("opens a row's document on its plan, with edit rights as the Knowledge Base tab gives them", async () => {
    isTenantAdmin.mockReturnValue(false);
    const user = userEvent.setup();
    render(<SOPListTab accountId='acct-1' />);
    await user.click(await screen.findByTestId(`sop-list-open-${KEY}`));

    await waitFor(() => expect(apiKnowledgeBase.getKBDocumentPlan).toHaveBeenCalledWith('acct-1', 'kb-wiki', 'pt-1'));
    expect(apiKnowledgeBase.getKBDocuments).toHaveBeenCalledWith('acct-1', 'kb-wiki');
    const body = await screen.findByTestId('kb-document-detail-body');
    // An organisation knowledge base is the tenant's: an account admin cannot start a review from here.
    expect(within(body).getByTestId('kb-document-plan-generate')).toBeDisabled();
    expect(hasWriteAccess).not.toHaveBeenCalled();
  });

  it('opens a manual knowledge base as it is, not on one document', async () => {
    const user = userEvent.setup();
    render(<SOPListTab accountId='acct-1' />);
    await user.click(await screen.findByTestId('sop-list-open-kb:kb-note'));

    await waitFor(() => expect(apiKnowledgeBase.getKBDocuments).toHaveBeenCalledWith('acct-1', 'kb-note'));
    expect(screen.getByTestId('kb-documents-modal')).toBeInTheDocument();
    expect(apiKnowledgeBase.getKBDocumentPlan).not.toHaveBeenCalled();
  });

  it('does not open a row whose current id the index did not return', async () => {
    const user = userEvent.setup();
    render(<SOPListTab accountId='acct-1' />);
    const title = await screen.findByTestId(`sop-list-unopenable-${UNOPENABLE.document_ref}`);
    expect(screen.queryByTestId(`sop-list-open-${UNOPENABLE.document_ref}`)).not.toBeInTheDocument();
    await user.click(title);
    expect(screen.queryByTestId('kb-documents-modal')).not.toBeInTheDocument();
    expect(apiKnowledgeBase.getKBDocuments).not.toHaveBeenCalled();
  });

  it('says when only part of the list is shown', async () => {
    listed([REVIEWED], { truncated: true });
    render(<SOPListTab accountId='acct-1' />);
    expect(await screen.findByText('Showing the first 1 SOPs. The totals above count all of them.')).toBeInTheDocument();
  });

  it('says how SOPs get here when there are none', async () => {
    apiKnowledgeBase.listSOPReviews.mockResolvedValue({
      data: { summary: { sops: 0, reviewed: 0, average_coverage: 0, no_capability_steps: 0 }, items: [], truncated: false },
      errors: [],
    });
    render(<SOPListTab accountId='acct-1' />);
    expect(await screen.findByText('No SOPs yet')).toBeInTheDocument();
  });

  it("never shows a previous account's SOPs when its answer arrives after a switch", async () => {
    let answerFirst;
    apiKnowledgeBase.listSOPReviews
      .mockImplementationOnce(() => new Promise((resolve) => (answerFirst = resolve)))
      .mockResolvedValueOnce({ data: { summary: SUMMARY, items: [UNREVIEWED], truncated: false }, errors: [] });
    const { rerender } = render(<SOPListTab accountId='acct-1' />);
    rerender(<SOPListTab accountId='acct-2' />);
    expect(await screen.findByText('Drain a node')).toBeInTheDocument();
    answerFirst({ data: { summary: SUMMARY, items: [REVIEWED], truncated: false }, errors: [] });
    await waitFor(() => expect(apiKnowledgeBase.listSOPReviews).toHaveBeenCalledTimes(2));
    expect(screen.queryByText('Restart checkout')).not.toBeInTheDocument();
    expect(screen.getByText('Drain a node')).toBeInTheDocument();
  });

  it('shows only the error when the first load fails, never a zeroed summary', async () => {
    apiKnowledgeBase.listSOPReviews.mockResolvedValue({ data: null, errors: [{ message: 'A database error occurred on the server.' }] });
    render(<SOPListTab accountId='acct-1' />);
    expect(await screen.findByText('A database error occurred on the server.')).toBeInTheDocument();
    expect(screen.queryByTestId('sop-list-summary')).not.toBeInTheDocument();
    expect(screen.queryByText('No SOPs yet')).not.toBeInTheDocument();
  });

  it('keeps the list it already shows when a refresh after closing a plan fails', async () => {
    const user = userEvent.setup();
    listed([REVIEWED, UNREVIEWED]);
    render(<SOPListTab accountId='acct-1' />);
    await user.click(await screen.findByTestId(`sop-list-open-${KEY}`));
    await screen.findByTestId('kb-document-detail-body');
    apiKnowledgeBase.listSOPReviews.mockResolvedValue({ data: null, errors: [{ message: 'Could not refresh.' }] });
    await user.keyboard('{Escape}');
    expect(await screen.findByText('Could not refresh.')).toBeInTheDocument();
    expect(screen.getByText('Restart checkout')).toBeInTheDocument();
    expect(screen.getByText('Drain a node')).toBeInTheDocument();
    expect(within(screen.getByTestId('sop-list-summary')).getByText('60%')).toBeInTheDocument();
  });
});
