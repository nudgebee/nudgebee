import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import AlertPlaybookDrawer, { eventChangeIds, findingBadge, mdText, summarizeEventChanges } from '@components/k8s/investigate/AlertPlaybookDrawer';
import AlertPlaybooksTab from '@components/llm/AlertPlaybooksTab';
import k8sApi from '@api1/kubernetes';

jest.mock('@api1/kubernetes', () => ({
  __esModule: true,
  default: { getAlertPlaybook: jest.fn(), updateAlertPlaybookItem: jest.fn(), listAlertPlaybooks: jest.fn() },
}));
jest.mock('@shared/viewers/MarkDowns', () => ({ __esModule: true, default: ({ data }) => <div data-testid='md'>{data}</div> }));

const playbook = (overrides = {}) => ({
  found: true,
  key: 'kubepodcrashlooping',
  version: 4,
  can_edit: true,
  workload: 'shop/checkout',
  firings_30d: 6,
  definition: 'Fires when a container is in CrashLoopBackOff.',
  data_guide: [{ id: 'g1', text: 'Pod events: kubectl -n <ns> describe pod <pod>' }],
  checks: [{ id: 'c1', text: 'Compare the liveness probe port with the container port' }],
  findings: [
    {
      id: 'f1',
      scope: 'workload',
      workload: 'other/api',
      kind: 'trigger',
      cause: 'a deploy',
      confirmed_inject: 0,
      confirmed_control: 1,
      reconfirmed: 0,
    },
    {
      id: 'f2',
      scope: 'workload',
      workload: 'shop/checkout',
      kind: 'standing',
      cause: 'WIDGET_PORT is not set in the deployment',
      verify: 'kubectl get deploy checkout -o json | jq .spec.template.spec.containers[0].env',
      chain: ['pod restarts', 'exit 1 at start'],
      confirmed_inject: 2,
      confirmed_control: 1,
      reconfirmed: 2,
      can_undo: false,
    },
  ],
  event_changes: [
    {
      source: 'run',
      state: 'done',
      applied_ops: [{ part: 'data_guide', id: 'g1', op: 'add', result: 'applied' }],
      counted: ['f2:confirm'],
    },
  ],
  ...overrides,
});

describe('AlertPlaybookDrawer helpers', () => {
  it('shows a person review before run counts', () => {
    expect(findingBadge({ person: { state: 'wrong' }, reconfirmed: 3 }).text).toBe('Marked wrong');
    expect(findingBadge({ person: { state: 'edited' } }).text).toBe('Edited by a person');
    expect(findingBadge({ reconfirmed: 2, confirmed_inject: 3 }).text).toBe('Re-found by 2 later firings');
    expect(findingBadge({ reconfirmed: 1 }).text).toBe('Re-found by 1 later firing');
    expect(findingBadge({ confirmed_control: 1 }).text).toBe('Found once, not re-found yet');
    expect(findingBadge({}).text).toBe('Not confirmed by a run');
  });

  it('keeps placeholders visible outside code spans', () => {
    expect(mdText('kubectl -n <ns> get deploy <deploy> and `jq <x>`')).toBe('kubectl -n \\<ns\\> get deploy \\<deploy\\> and `jq <x>`');
    expect(mdText('already \\<ns>, `C:\\x`')).toBe('already \\\\\\<ns\\>, `C:\\x`');
  });

  it('names what this firing changed', () => {
    const p = playbook();
    expect(summarizeEventChanges(p.event_changes, p)).toEqual([
      'Added note: Pod events: kubectl -n <ns> describe pod <pod>',
      'Confirmed: WIDGET_PORT is not set in the deployment',
    ]);
    expect(summarizeEventChanges([{ state: 'skipped', reason: 'no_evidence: the report cites no data call of its own' }], p)).toEqual([
      'Did not change the playbook (no_evidence: the report cites no data call of its own).',
    ]);
    expect(summarizeEventChanges([], p)).toEqual([]);
    expect([...eventChangeIds(p.event_changes)].sort()).toEqual(['f2', 'g1']);
  });
});

describe('AlertPlaybookDrawer', () => {
  beforeEach(() => jest.clearAllMocks());

  it('opens this firing first, with what it changed and how often the alert fires', async () => {
    k8sApi.getAlertPlaybook.mockResolvedValue(playbook());
    render(<AlertPlaybookDrawer open onClose={() => {}} accountId='acct-1' eventId='ev-1' />);
    expect(await screen.findByText('WIDGET_PORT is not set in the deployment')).toBeInTheDocument();
    expect(k8sApi.getAlertPlaybook).toHaveBeenCalledWith('acct-1', { eventId: 'ev-1' });
    expect(screen.getByTestId('playbook-this-firing')).toHaveTextContent('Confirmed: WIDGET_PORT is not set in the deployment');
    expect(screen.getByText(/fired 6 times in the last 30 days/)).toBeInTheDocument();
    const cards = screen.getAllByTestId(/playbook-finding-/);
    expect(cards[0]).toHaveAttribute('data-testid', 'playbook-finding-f2');
    expect(screen.getByText('Re-found by 2 later firings')).toBeInTheDocument();
    expect(screen.getByText('exit 1 at start')).toBeInTheDocument(); // the path, as steps
    expect(screen.getByText('a deploy')).toBeInTheDocument(); // another workload: collapsed to one line
    expect(screen.getByTestId('playbook-toggle-f1')).toHaveTextContent('More');
  });

  it('sends an edit with the version the person read and shows the result', async () => {
    k8sApi.getAlertPlaybook.mockResolvedValue(playbook());
    k8sApi.updateAlertPlaybookItem.mockResolvedValue(
      playbook({
        version: 5,
        findings: [{ ...playbook().findings[1], cause: 'The chart drops WIDGET_PORT', person: { state: 'edited', by: 'Ana' }, can_undo: true }],
      })
    );
    render(<AlertPlaybookDrawer open onClose={() => {}} accountId='acct-1' eventId='ev-1' />);
    await screen.findByText('WIDGET_PORT is not set in the deployment');
    fireEvent.click(screen.getByTestId('playbook-finding-f2').querySelector('[data-testid="playbook-edit"]'));
    const cause = screen.getByTestId('playbook-edit-cause').querySelector('textarea') || screen.getByTestId('playbook-edit-cause');
    fireEvent.change(cause, { target: { value: 'The chart drops WIDGET_PORT' } });
    fireEvent.click(screen.getByTestId('playbook-edit-save'));
    await waitFor(() =>
      expect(k8sApi.updateAlertPlaybookItem).toHaveBeenCalledWith(
        expect.objectContaining({
          accountId: 'acct-1',
          eventId: 'ev-1',
          part: 'findings',
          itemId: 'f2',
          op: 'edit',
          text: 'The chart drops WIDGET_PORT',
          version: 4,
        })
      )
    );
    expect(await screen.findByText('The chart drops WIDGET_PORT')).toBeInTheDocument();
    expect(screen.getByTestId('playbook-undo')).toBeInTheDocument();
  });

  it('drops an abandoned draft when editing again', async () => {
    k8sApi.getAlertPlaybook.mockResolvedValue(playbook());
    render(<AlertPlaybookDrawer open onClose={() => {}} accountId='acct-1' eventId='ev-1' />);
    await screen.findByText('WIDGET_PORT is not set in the deployment');
    const editButton = () => screen.getByTestId('playbook-finding-f2').querySelector('[data-testid="playbook-edit"]');
    const field = () => screen.getByTestId('playbook-edit-cause').querySelector('textarea') || screen.getByTestId('playbook-edit-cause');
    fireEvent.click(editButton());
    fireEvent.change(field(), { target: { value: 'a draft' } });
    fireEvent.click(screen.getByTestId('playbook-edit-cancel'));
    fireEvent.click(editButton());
    expect(field()).toHaveValue('WIDGET_PORT is not set in the deployment');
  });

  it('marks a data-guide note wrong with a reason', async () => {
    k8sApi.getAlertPlaybook.mockResolvedValue(playbook());
    k8sApi.updateAlertPlaybookItem.mockResolvedValue(
      playbook({
        version: 5,
        data_guide: [
          {
            id: 'g1',
            text: 'Pod events: kubectl -n <ns> describe pod <pod>',
            person: { state: 'wrong', by: 'Ana', reason: 'generic' },
            can_undo: true,
          },
        ],
      })
    );
    render(<AlertPlaybookDrawer open onClose={() => {}} accountId='acct-1' eventId='ev-1' />);
    await screen.findByTestId('playbook-data_guide-g1');
    fireEvent.click(screen.getByTestId('playbook-mark-wrong-data_guide'));
    const reason = screen.getByTestId('playbook-wrong-reason').querySelector('textarea') || screen.getByTestId('playbook-wrong-reason');
    fireEvent.change(reason, { target: { value: 'generic' } });
    fireEvent.click(screen.getByRole('button', { name: 'Mark wrong' }));
    await waitFor(() =>
      expect(k8sApi.updateAlertPlaybookItem).toHaveBeenCalledWith(
        expect.objectContaining({ part: 'data_guide', itemId: 'g1', op: 'mark_wrong', reason: 'generic', version: 4 })
      )
    );
    expect(await screen.findByTestId('playbook-undo-data_guide')).toBeInTheDocument();
  });

  it('reads by key from b-Cortex, with every finding open', async () => {
    k8sApi.getAlertPlaybook.mockResolvedValue(playbook({ event_changes: [], workload: '' }));
    render(<AlertPlaybookDrawer open onClose={() => {}} accountId='acct-1' playbookKey='kubepodcrashlooping' />);
    await screen.findByText('WIDGET_PORT is not set in the deployment');
    expect(k8sApi.getAlertPlaybook).toHaveBeenCalledWith('acct-1', { key: 'kubepodcrashlooping' });
    expect(screen.queryByTestId('playbook-this-firing')).not.toBeInTheDocument();
    expect(screen.getByTestId('playbook-toggle-f1')).toHaveTextContent('Less');
  });

  it('hides edit controls from people who cannot edit', async () => {
    k8sApi.getAlertPlaybook.mockResolvedValue(playbook({ can_edit: false }));
    render(<AlertPlaybookDrawer open onClose={() => {}} accountId='acct-1' eventId='ev-1' />);
    await screen.findByText('WIDGET_PORT is not set in the deployment');
    expect(screen.queryByTestId('playbook-edit')).not.toBeInTheDocument();
    expect(screen.getByText('Account admins can edit an entry or mark it wrong.')).toBeInTheDocument();
  });

  it('says so when the alert has no playbook', async () => {
    k8sApi.getAlertPlaybook.mockResolvedValue({ found: false, findings: [] });
    render(<AlertPlaybookDrawer open onClose={() => {}} accountId='acct-1' eventId='ev-1' />);
    expect(await screen.findByText('No playbook yet')).toBeInTheDocument();
  });
});

describe('AlertPlaybooksTab', () => {
  beforeEach(() => jest.clearAllMocks());

  it('lists the account playbooks and opens one by key', async () => {
    k8sApi.listAlertPlaybooks.mockResolvedValue({
      playbooks: [
        {
          key: 'kubepodcrashlooping',
          updated_at: '2026-11-13T05:00:00Z',
          definition: 'Crash loops',
          findings: 3,
          refound: 1,
          reviewed: 1,
          marked_wrong: 1,
          notes: 4,
          checks: 2,
        },
        { key: 'node_pressure', updated_at: '2026-11-12T05:00:00Z', findings: 1, refound: 0, reviewed: 0, marked_wrong: 0, notes: 1, checks: 0 },
      ],
    });
    k8sApi.getAlertPlaybook.mockResolvedValue(playbook({ event_changes: [] }));
    render(<AlertPlaybooksTab accountId='acct-1' />);
    expect(await screen.findByText('kubepodcrashlooping')).toBeInTheDocument();
    expect(screen.getByText('1 marked wrong')).toBeInTheDocument();
    fireEvent.click(screen.getByTestId('alert-playbook-row-kubepodcrashlooping'));
    await waitFor(() => expect(k8sApi.getAlertPlaybook).toHaveBeenCalledWith('acct-1', { key: 'kubepodcrashlooping' }));
    expect(screen.queryByTestId('alert-playbook-row-node_pressure')).not.toBeInTheDocument();
    fireEvent.click(screen.getByTestId('alert-playbooks-back'));
    expect(screen.getByTestId('alert-playbook-row-node_pressure')).toBeInTheDocument();
  });

  it('explains an empty list', async () => {
    k8sApi.listAlertPlaybooks.mockResolvedValue({ playbooks: [] });
    render(<AlertPlaybooksTab accountId='acct-1' />);
    expect(await screen.findByText('No alert playbooks yet')).toBeInTheDocument();
  });
});
