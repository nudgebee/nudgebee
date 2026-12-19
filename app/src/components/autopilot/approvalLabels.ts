// A cancelled approval stores its editor and system reason in the reviewer fields.

// Cancels recorded before the reason was stored have no comment.
const LEGACY_CANCEL_REASON = 'The automation was changed or disabled';

export const cancelledByText = (name?: string | null) => (name ? `Cancelled by ${name}` : '-');

export const cancelReasonText = (comment?: string | null) => `Reason: ${comment || LEGACY_CANCEL_REASON}`;

interface ApprovalTaskLists {
  task_ids?: string[];
  skipped_task_ids?: string[];
}

export interface ApprovalOutcomeTask {
  id: string;
  status?: string;
  attributes?: { pr_action?: string } | null;
}

export const approvalTaskIds = (attributes?: ApprovalTaskLists | null) => [...(attributes?.task_ids ?? []), ...(attributes?.skipped_task_ids ?? [])];

// Counts what an approved run did once all its tasks have finished. Until then,
// or if a task can't be read, it claims only what was planned.
export const approvedChangesText = (attributes: ApprovalTaskLists | null | undefined, tasksById: Map<string, ApprovalOutcomeTask>) => {
  let applied = 0;
  let skipped = 0;
  let failed = 0;
  for (const id of approvalTaskIds(attributes)) {
    const task = tasksById.get(id);
    // A pull request the run left as it was ends Complete but changed nothing.
    if (task?.status === 'Complete' && task.attributes?.pr_action !== 'unchanged') applied += 1;
    else if (task?.status === 'Complete' || task?.status === 'Skipped') skipped += 1;
    else if (task?.status === 'Failed') failed += 1;
    else return `${attributes?.task_ids?.length ?? 0} planned`;
  }
  const counts = `${applied} applied, ${skipped} skipped`;
  return failed ? `${counts}, ${failed} failed` : counts;
};
