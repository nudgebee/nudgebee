import { describeFixInProgress, pullRequestNumber } from '../fixInProgress';

jest.mock('@api1/recommendation', () => ({ __esModule: true, default: {} }));

const rec = (overrides: Record<string, unknown> = {}) => ({ id: 'rec-1', status: 'InProgress', ...overrides });

describe('describeFixInProgress', () => {
  it('marks only recommendations that are in progress', () => {
    expect(describeFixInProgress(rec({ status: 'Open' }), { type: 'PullRequest', status: 'InProgress' })).toBeNull();
  });

  it('names an open pull request and links to it', () => {
    expect(
      describeFixInProgress(rec(), { type: 'PullRequest', status: 'InProgress', type_reference_id: 'https://github.com/acme/app/pull/812' })
    ).toEqual({ kind: 'pullRequest', label: 'PR #812 open', short: '#812', href: 'https://github.com/acme/app/pull/812', external: true });
  });

  it('names a ticket, linking to it when its URL is known', () => {
    expect(
      describeFixInProgress(rec({ ticket: { url: 'https://jira.example/browse/NB-4410' } }), {
        type: 'Ticket',
        status: 'InProgress',
        type_reference_id: 'NB-4410',
      })
    ).toEqual({
      kind: 'ticket',
      label: 'Ticket NB-4410',
      short: 'NB-4410',
      href: 'https://jira.example/browse/NB-4410',
      external: true,
    });
  });

  it('falls back to the row ticket when no resolution was recorded', () => {
    expect(describeFixInProgress(rec({ ticket: { ticket_id: 77 } }), null)?.label).toBe('Ticket 77');
  });

  it('names other fixes and links them to the Resolutions tab', () => {
    expect(describeFixInProgress(rec(), { type: 'DeploymentChange', status: 'InProgress' })).toEqual({
      kind: 'other',
      label: 'Applying change',
      short: 'Applying',
      href: '/optimise?id=rec-1#resolutions',
      external: false,
    });
    expect(describeFixInProgress(rec(), { type: 'WorkflowExecution', status: 'InProgress' })?.label).toBe('Automation running');
  });

  it('ignores a resolution that is no longer running', () => {
    expect(
      describeFixInProgress(rec(), { type: 'PullRequest', status: 'Failed', type_reference_id: 'https://github.com/acme/app/pull/9' })?.label
    ).toBe('Fix in progress');
  });
});

describe('pullRequestNumber', () => {
  it.each([
    ['https://github.com/acme/app/pull/812', '812'],
    ['https://gitlab.com/acme/app/-/merge_requests/31', '31'],
    ['https://bitbucket.org/acme/app/pull-requests/5', '5'],
    [null, null],
  ])('%s → %s', (url, expected) => {
    expect(pullRequestNumber(url)).toBe(expected);
  });
});
