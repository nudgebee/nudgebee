import { approvalTaskIds, approvedChangesText, type ApprovalOutcomeTask } from '../approvalLabels';

const byId = (...tasks: ApprovalOutcomeTask[]) => new Map(tasks.map((task) => [task.id, task]));

describe('approvalTaskIds', () => {
  it('covers the plan and what planning skipped', () => {
    expect(approvalTaskIds({ task_ids: ['a'], skipped_task_ids: ['b'] })).toEqual(['a', 'b']);
  });

  it('reads approvals filed before planning recorded skips', () => {
    expect(approvalTaskIds({ task_ids: ['a'] })).toEqual(['a']);
    expect(approvalTaskIds(null)).toEqual([]);
  });
});

describe('approvedChangesText', () => {
  it('counts a change that passed planning and was skipped at execution', () => {
    const tasks = byId({ id: 'email', status: 'Complete' }, { id: 'currency', status: 'Skipped' });
    expect(approvedChangesText({ task_ids: ['email', 'currency'] }, tasks)).toBe('1 applied, 1 skipped');
  });

  it('counts planning skips with the skips of the run, once each', () => {
    const tasks = byId({ id: 'a', status: 'Complete' }, { id: 'b', status: 'Skipped' }, { id: 'c', status: 'Skipped' });
    expect(approvedChangesText({ task_ids: ['a', 'b'], skipped_task_ids: ['c'] }, tasks)).toBe('1 applied, 2 skipped');
  });

  it('does not call a pull request left unchanged applied', () => {
    const tasks = byId(
      { id: 'a', status: 'Complete', attributes: { pr_action: 'unchanged' } },
      { id: 'b', status: 'Complete', attributes: { pr_action: 'created' } }
    );
    expect(approvedChangesText({ task_ids: ['a', 'b'] }, tasks)).toBe('1 applied, 1 skipped');
  });

  it('names failures only when there are some', () => {
    const tasks = byId({ id: 'a', status: 'Complete' }, { id: 'b', status: 'Failed' });
    expect(approvedChangesText({ task_ids: ['a', 'b'] }, tasks)).toBe('1 applied, 0 skipped, 1 failed');
    expect(approvedChangesText({ task_ids: ['a'] }, tasks)).toBe('1 applied, 0 skipped');
  });

  it('claims only the plan while a task is still running', () => {
    const tasks = byId({ id: 'a', status: 'Complete' }, { id: 'b', status: 'Scheduled' });
    expect(approvedChangesText({ task_ids: ['a', 'b'] }, tasks)).toBe('2 planned');
  });

  it('claims only the plan when a task could not be read', () => {
    expect(approvedChangesText({ task_ids: ['a', 'b'], skipped_task_ids: ['c'] }, byId({ id: 'a', status: 'Complete' }))).toBe('2 planned');
  });
});
