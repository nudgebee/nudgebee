import { displayStatus, isDryRun, isRunning } from '@components/autopilot/dryRunStatus';

describe('isDryRun', () => {
  it.each([
    ['Dryrun', undefined, true],
    ['Disabled', { dry_run: true }, true],
    ['Disabled', {}, false],
    ['Disabled', null, false],
    ['Active', {}, false],
    ['Active', { dry_run: true }, false],
    ['Draft', { dry_run: true }, false],
  ])('%s with %j is %s', (status, attributes, expected) => {
    expect(isDryRun({ status, attributes })).toBe(expected);
  });
});

describe('isRunning', () => {
  it.each([
    ['Active', true],
    ['Dryrun', true],
    ['Disabled', false],
    ['DRAFT', false],
  ])('%s is %s', (status, expected) => {
    expect(isRunning({ status })).toBe(expected);
  });
});

describe('displayStatus', () => {
  it('shows a running dry run as Active and leaves the rest alone', () => {
    expect(displayStatus({ status: 'Dryrun' })).toBe('Active');
    expect(displayStatus({ status: 'Disabled' })).toBe('Disabled');
  });
});
