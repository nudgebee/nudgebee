import { queryGraphQL } from '@lib/HttpService';

/**
 * The one saved signal that a tenant has finished Setup: "Go to dashboard"
 * writes the tenant attribute `setup_completed = true`. Shared by the setup
 * gate (SetupGateContext), which locks the app until it is set, and by pages
 * that sit outside the gate but still need to know where to send the user
 * next — the Microsoft Teams connect page.
 *
 * Called through `queryGraphQL` directly, not `getTenantAttributes`
 * (`@lib/UserService`): that helper's process-wide cache key carries no
 * tenant id, so it is unsafe for a signal that changes what a tenant sees.
 */

type SetupCompletedResult =
  | {
      data?: {
        data?: {
          tenant_attributes_v2?: {
            rows?: Array<{ name?: string; value?: string }>;
          };
        };
      };
    }
  | Error
  | undefined;

const GET_SETUP_COMPLETED_QUERY = `
query GetSetupCompleted {
  tenant_attributes_v2 {
    rows { name value }
  }
}
`;

/** True once "Go to dashboard" has been pressed, false before, null when it can't be read. */
export const fetchSetupCompleted = async (): Promise<boolean | null> => {
  const raw = (await queryGraphQL(GET_SETUP_COMPLETED_QUERY, 'GetSetupCompleted', {}).catch((err: unknown) => err)) as SetupCompletedResult;
  if (raw instanceof Error || !raw?.data?.data) return null;
  // A refused read comes back as `{ data: { tenant_attributes_v2: null }, errors }`
  // (the gateway's GraphQL shape). The query engine refuses this table to an
  // account-only user: no tenant role or tenants:Read grant, and the table has no
  // account column to scope by (#44157). That is unknown, not "not completed".
  const attrs = raw.data.data.tenant_attributes_v2;
  if (!attrs) return null;
  const rows = attrs.rows || [];
  return rows.some((r) => r?.name === 'setup_completed' && r?.value === 'true');
};
