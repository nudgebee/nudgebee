type Rule = { status?: string; category?: string; attributes?: { dry_run?: boolean; require_approval?: boolean } | null } | null | undefined;

export const isRunning = (rule: Rule) => rule?.status === 'Active' || rule?.status === 'Dryrun';

// runbook-server and the dry_run query columns repeat this definition.
export const isDryRun = (rule: Rule) => rule?.status === 'Dryrun' || (rule?.status === 'Disabled' && rule?.attributes?.dry_run === true);

export const displayStatus = (rule: Rule) => (rule?.status === 'Dryrun' ? 'Active' : rule?.status);

// Continuous rightsizing is decided by the agent at apply time, so it has no plan to approve.
// A rule in Dry Run has no gate either: runbook-server drops any stored value when it goes live.
export const needsApproval = (rule: Rule) =>
  rule?.attributes?.require_approval === true && rule?.category !== 'continuous_rightsize' && !isDryRun(rule);

export const goLiveNotice = (rule: Rule) =>
  needsApproval(rule)
    ? { tone: 'info', message: 'Its next run lists planned changes under Approvals. Nothing is applied until an account editor approves.' }
    : { tone: 'warning', message: 'This rule will start changing real workloads on its next run.' };
