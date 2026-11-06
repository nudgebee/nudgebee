import { displayStatus, goLiveNotice, isDryRun, isRunning, needsApproval } from '@components/autopilot/dryRunStatus';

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

describe('needsApproval', () => {
  it.each([
    ['vertical_rightsize', true, true],
    ['vertical_rightsize', false, false],
    ['continuous_rightsize', true, false],
  ])('%s with approval %s is %s', (category, require_approval, expected) => {
    expect(needsApproval({ category, attributes: { require_approval } })).toBe(expected);
  });

  it.each([
    ['Active', {}, true],
    ['Disabled', {}, true],
    ['Dryrun', {}, false],
    ['Disabled', { dry_run: true }, false],
  ])('%s with %j and a stored value is %s', (status, attributes, expected) => {
    expect(needsApproval({ status, attributes: { ...attributes, require_approval: true } })).toBe(expected);
  });
});

describe('goLiveNotice', () => {
  it('warns when changes apply on the next run', () => {
    expect(goLiveNotice({ attributes: {} })).toEqual({
      tone: 'warning',
      message: 'This rule will start changing real workloads on its next run.',
    });
  });

  it('says changes wait for approval when they do', () => {
    expect(goLiveNotice({ attributes: { require_approval: true } }).message).toContain('Nothing is applied until an account editor approves');
  });

  it('warns on a Dry Run rule whatever value it stores, since going live drops it', () => {
    expect(goLiveNotice({ status: 'Dryrun', attributes: { require_approval: true } }).tone).toBe('warning');
  });
});
