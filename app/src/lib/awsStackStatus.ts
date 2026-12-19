import { getBrandTitle } from '@hooks/useTenantBranding';

// What the Status column says about an AWS account that the collector disabled
// because its CloudFormation stack was deleted or rolled back. The collector
// records the stack's Delete in connection_status.cf_stack of the AWS agent.

export interface CfStack {
  stack_name?: string;
  stack_status?: string;
  updated_at?: string;
}

/**
 * Why the account is disabled when `cfStack` records its stack's Delete (sent on
 * a stack delete and on a failed create's rollback), else null. The collector
 * writes that marker only after it has disabled the account.
 */
export function removedStackMessage(cfStack: CfStack | undefined | null): string | null {
  if (cfStack?.stack_status !== 'Delete_IN_PROGRESS') {
    return null;
  }
  // stack_name is stored as "<name>/<stack guid>"; only the name means anything to a reader.
  const name = cfStack.stack_name?.split('/')[0];
  const stack = name ? `"${name}"` : 'that connected this account';
  const brand = getBrandTitle();
  const role = brand ? `${brand}'s access role` : 'the access role';
  return `Disabled because the CloudFormation stack ${stack} was deleted or rolled back in AWS, which removed ${role}. Add the account again to reconnect it.`;
}

/**
 * Tooltip explaining why a disabled account is disabled, or null when it was not
 * disabled by its stack being removed (for example, a user clicked Disable). An
 * account enabled again keeps the old marker, so the status decides.
 */
export function stackRemovedReason(status: string | undefined, cfStack: CfStack | undefined | null): string | null {
  return status === 'disabled' ? removedStackMessage(cfStack) : null;
}
