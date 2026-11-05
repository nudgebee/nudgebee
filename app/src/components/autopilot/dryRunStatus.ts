type Rule = { status?: string; attributes?: { dry_run?: boolean } | null } | null | undefined;

export const RESUMES_IN_DRY_RUN_TEXT = 'It resumes in Dry Run, so no changes are applied. To go live, turn Dry Run off in Edit.';

export const isRunning = (rule: Rule) => rule?.status === 'Active' || rule?.status === 'Dryrun';

// runbook-server and the dry_run query columns repeat this definition.
export const isDryRun = (rule: Rule) => rule?.status === 'Dryrun' || (rule?.status === 'Disabled' && rule?.attributes?.dry_run === true);

export const displayStatus = (rule: Rule) => (rule?.status === 'Dryrun' ? 'Active' : rule?.status);
