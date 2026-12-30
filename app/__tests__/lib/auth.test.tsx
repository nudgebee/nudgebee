import React from 'react';
import { render } from '@testing-library/react';

// auth.tsx pulls in HttpService (network) and Loader (UI) — stub both so the
// module loads in isolation. `useSession` is the only input that matters here:
// withAuth() copies its `data` into the module-private `userData` that the
// permission helpers read.
jest.mock('@lib/HttpService', () => ({ queryGraphQL: jest.fn() }));
jest.mock('@shared/Loader', () => () => null);

let mockSession: { data: any; status: string } = { data: {}, status: 'authenticated' };
jest.mock('next-auth/react', () => ({
  SessionContext: jest.requireActual('react').createContext(undefined),
  useSession: () => mockSession,
  // withAuth's unauthenticated-recovery path calls this; never reached here
  // because every case below renders with an authenticated session.
  getSession: jest.fn(),
}));

import {
  withAuth,
  hasReadAccess,
  hasPermission,
  hasGrantOnAccount,
  hasIntegrationScopedPermission,
  canManageIntegration,
  canOnAccount,
  canManage,
  hasAdminSurfaceAccess,
  hasAnyCustomGrant,
  isCustomRolesEnabled,
  isGrantsOnlyUser,
  canOpenGatewayConfig,
  hasDefaultOnFeatureAccess,
} from '@lib/auth';
import { queryGraphQL } from '@lib/HttpService';
import { hasCloudActionAccess } from '@components/cloudaccount/resourceActions';

// Render withAuth(...) once to push `session` into the module-global userData.
function applySession(data: any) {
  mockSession = { data, status: 'authenticated' };
  const Probe = withAuth(() => null);
  render(<Probe />);
}

const ACCOUNT = 'acc-1';
const OTHER_ACCOUNT = 'acc-2';

describe('hasReadAccess — account-level read for scoped roles (#32887)', () => {
  it('grants account-level read to a k8s_namespace_admin of that account (no namespace requested)', () => {
    applySession({
      roles: ['k8s_namespace_admin'],
      accountIds: [],
      readOnlyAccountIds: [],
      namespacedAccountIds: [ACCOUNT],
      namespacedReadOnlyAccountIds: [],
      k8sNamespaces: { [ACCOUNT]: ['default'] },
    });
    expect(hasReadAccess(ACCOUNT)).toBe(true);
  });

  it('grants account-level read to a k8s_namespace_admin_readonly of that account', () => {
    applySession({
      roles: ['k8s_namespace_admin_readonly'],
      accountIds: [],
      readOnlyAccountIds: [],
      namespacedAccountIds: [],
      namespacedReadOnlyAccountIds: [ACCOUNT],
      k8sNamespaces: { [ACCOUNT]: ['default'] },
    });
    expect(hasReadAccess(ACCOUNT)).toBe(true);
  });

  it('still grants account-level read to an account_admin (unchanged behaviour)', () => {
    applySession({
      roles: ['account_admin'],
      accountIds: [ACCOUNT],
      readOnlyAccountIds: [],
      namespacedAccountIds: [],
      namespacedReadOnlyAccountIds: [],
      k8sNamespaces: {},
    });
    expect(hasReadAccess(ACCOUNT)).toBe(true);
  });

  it('does not grant read to an account the user has no scope over', () => {
    applySession({
      roles: ['k8s_namespace_admin'],
      accountIds: [],
      readOnlyAccountIds: [],
      namespacedAccountIds: [ACCOUNT],
      namespacedReadOnlyAccountIds: [],
      k8sNamespaces: { [ACCOUNT]: ['default'] },
    });
    expect(hasReadAccess(OTHER_ACCOUNT)).toBe(false);
  });

  it('still enforces the per-namespace check when a specific namespace IS requested', () => {
    applySession({
      roles: ['k8s_namespace_admin'],
      accountIds: [],
      readOnlyAccountIds: [],
      namespacedAccountIds: [ACCOUNT],
      namespacedReadOnlyAccountIds: [],
      k8sNamespaces: { [ACCOUNT]: ['default'] },
    });
    // Allowed namespace passes, a namespace outside the grant is denied.
    expect(hasReadAccess(ACCOUNT, 'default')).toBe(true);
    expect(hasReadAccess(ACCOUNT, 'kube-system')).toBe(false);
  });
});

// ---------------------------------------------------------------------------
// Dynamic RBAC on/off switch. `customRolesEnabled` on the session is the single
// input that decides whether any custom-role gating happens at all; with it
// false every helper must answer exactly as it did before the feature existed,
// even for a session that still carries grant keys (a JWT minted while the
// feature was on, before the bounded refresh clears it).
// ---------------------------------------------------------------------------
describe('dynamic-RBAC switch (customRolesEnabled)', () => {
  const GRANTS = { permissions: ['audits:Read', 'notifications:Write'], accountIds: [], readOnlyAccountIds: [] };

  it('honors grants when the feature is enabled', () => {
    applySession({ roles: [], customRolesEnabled: true, ...GRANTS });
    expect(isCustomRolesEnabled()).toBe(true);
    expect(hasPermission('audits', 'Read')).toBe(true);
    expect(canManage('notifications', 'Write')).toBe(true);
    expect(hasAdminSurfaceAccess()).toBe(true);
    expect(hasAnyCustomGrant()).toBe(true);
    expect(isGrantsOnlyUser()).toBe(true);
  });

  it('ignores the same grants when the feature is disabled', () => {
    applySession({ roles: [], customRolesEnabled: false, ...GRANTS });
    expect(isCustomRolesEnabled()).toBe(false);
    expect(hasPermission('audits', 'Read')).toBe(false);
    expect(canManage('notifications', 'Write')).toBe(false);
    expect(hasAdminSurfaceAccess()).toBe(false);
    expect(hasAnyCustomGrant()).toBe(false);
    // The gating layer collapses: no user is "grants-only" with the feature off,
    // so nav icons / tabs / quick links are never disabled.
    expect(isGrantsOnlyUser()).toBe(false);
  });

  it('treats a session without the field as disabled', () => {
    applySession({ roles: [], ...GRANTS });
    expect(isCustomRolesEnabled()).toBe(false);
    expect(isGrantsOnlyUser()).toBe(false);
  });

  it('leaves built-in roles authoritative in both states', () => {
    for (const customRolesEnabled of [true, false]) {
      applySession({ roles: ['tenant_admin'], customRolesEnabled, permissions: [] });
      expect(canManage('notifications', 'Write')).toBe(true);
      expect(hasAdminSurfaceAccess()).toBe(true);
      // A tenant-wide role is never grants-only, feature on or off.
      expect(isGrantsOnlyUser()).toBe(false);
    }
  });

  it('never gates the demo account', () => {
    applySession({ roles: [], customRolesEnabled: true, ...GRANTS });
    expect(isGrantsOnlyUser('demo')).toBe(false);
  });
});

describe('per-account grants (session.boundGrants)', () => {
  const BOUND = { permissions: ['scoped:slo:Write', 'scoped:logs:Read'], boundGrants: { 'acct-a': ['logs:Read', 'slo:Write'] } };

  it('holds a bound grant on its account only, Write implying Read', () => {
    applySession({ roles: [], customRolesEnabled: true, ...BOUND });
    expect(hasGrantOnAccount('slo', 'Write', 'acct-a')).toBe(true);
    expect(hasGrantOnAccount('slo', 'Read', 'acct-a')).toBe(true);
    expect(hasGrantOnAccount('slo', 'Write', 'acct-b')).toBe(false);
    expect(hasGrantOnAccount('slo', 'Write')).toBe(false);
    expect(canOnAccount('slo', 'Write', 'acct-a')).toBe(true);
    expect(canOnAccount('slo', 'Write', 'acct-b')).toBe(false);
    // The bound key is not a tenant-wide grant.
    expect(hasPermission('slo', 'Write')).toBe(false);
  });

  it('ignores a bound grant on a module whose custom handlers are not verified', () => {
    applySession({ roles: [], customRolesEnabled: true, permissions: ['scoped:kg:Read'], boundGrants: { 'acct-a': ['kg:Read'] } });
    expect(hasGrantOnAccount('kg', 'Read', 'acct-a')).toBe(false);
  });

  it('honours a bound grant on a module whose custom handlers are verified', () => {
    applySession({ roles: [], customRolesEnabled: true, ...BOUND });
    expect(hasGrantOnAccount('logs', 'Read', 'acct-a')).toBe(true);
    expect(hasGrantOnAccount('logs', 'Read', 'acct-b')).toBe(false);
  });

  it('counts a tenant-wide grant on every account, and nothing with the feature off', () => {
    applySession({ roles: [], customRolesEnabled: true, permissions: ['metrics:Read'] });
    expect(hasGrantOnAccount('metrics', 'Read', 'acct-b')).toBe(true);
    applySession({ roles: [], customRolesEnabled: false, ...BOUND });
    expect(hasGrantOnAccount('slo', 'Write', 'acct-a')).toBe(false);
  });

  it('opens the cloud resource action menus on a cloud:Execute grant bound to the account', () => {
    applySession({ roles: [], customRolesEnabled: true, permissions: ['scoped:cloud:Execute'], boundGrants: { 'acct-a': ['cloud:Execute'] } });
    expect(hasCloudActionAccess('acct-a')).toBe(true);
    expect(hasCloudActionAccess('acct-b')).toBe(false);
    applySession({ roles: [], customRolesEnabled: true, permissions: ['cloud:Execute'] });
    expect(hasCloudActionAccess('acct-b')).toBe(true);
  });

  it('keeps the built-in role path of canOnAccount', () => {
    applySession({ roles: ['account_admin'], accountIds: ['acct-b'], customRolesEnabled: true, permissions: [] });
    expect(canOnAccount('slo', 'Write', 'acct-b')).toBe(true);
    expect(canOnAccount('slo', 'Write', 'acct-a')).toBe(false);
  });
});

// Entry-scoped integration grants: a role assigned scoped to one specific
// integration entry (via the Integrations tab in the user/group modal), the
// per-row counterpart of the per-account grants above.
describe('per-integration grants (session.integrationBoundGrants)', () => {
  // datadog, not postgres: Postgres is a USE_ONLY_INTEGRATION_TYPES entry (no
  // Manage grant exists for it at all — providerGrantModule('postgresql') is
  // null), so Datadog is the type that actually exercises canManageIntegration.
  const BOUND = {
    permissions: ['scoped:integrations.datadog:Write'],
    integrationBoundGrants: { 'dd-1': ['integrations.datadog:Write'] },
  };

  it('holds a bound grant on its integration entry only, Write implying Read', () => {
    applySession({ roles: [], customRolesEnabled: true, ...BOUND });
    expect(hasIntegrationScopedPermission('integrations.datadog', 'Write', 'dd-1')).toBe(true);
    expect(hasIntegrationScopedPermission('integrations.datadog', 'Read', 'dd-1')).toBe(true);
    expect(hasIntegrationScopedPermission('integrations.datadog', 'Write', 'dd-2')).toBe(false);
    expect(hasIntegrationScopedPermission('integrations.datadog', 'Write')).toBe(false);
    // The bound key is not a tenant-wide grant.
    expect(hasPermission('integrations.datadog', 'Write')).toBe(false);
  });

  it('counts a tenant-wide grant on every entry, and nothing with the feature off', () => {
    applySession({ roles: [], customRolesEnabled: true, permissions: ['integrations.datadog:Write'] });
    expect(hasIntegrationScopedPermission('integrations.datadog', 'Write', 'dd-other')).toBe(true);
    applySession({ roles: [], customRolesEnabled: false, ...BOUND });
    expect(hasIntegrationScopedPermission('integrations.datadog', 'Write', 'dd-1')).toBe(false);
  });

  it('shows the Edit/Delete menu (canManageIntegration) on exactly the row an entry-scoped grant covers', () => {
    applySession({ roles: [], customRolesEnabled: true, ...BOUND });
    expect(canManageIntegration('datadog', 'dd-1')).toBe(true);
    expect(canManageIntegration('datadog', 'dd-2')).toBe(false);
    // No entity to scope to (e.g. the Add-account button) — the entry-scoped
    // grant alone must not authorize it.
    expect(canManageIntegration('datadog')).toBe(false);
  });

  it('canManageIntegration still honours a tenant-wide or type-wide grant with no integration id', () => {
    applySession({ roles: [], customRolesEnabled: true, permissions: ['integrations:Write'] });
    expect(canManageIntegration('postgres')).toBe(true);
    applySession({ roles: [], customRolesEnabled: true, permissions: ['integrations.datadog:Write'] });
    expect(canManageIntegration('datadog')).toBe(true);
    expect(canManageIntegration('datadog', 'dd-anything')).toBe(true);
  });

  it('canManageIntegration stays false for a type with no provider grant module, however it is scoped', () => {
    // mysql has no observability-provider Manage grant (integrationProviderGrants.ts
    // USE_ONLY_INTEGRATION_TYPES) — only Read/Execute "use" grants exist for it.
    applySession({
      roles: [],
      customRolesEnabled: true,
      permissions: ['scoped:integrations.mysql:Write'],
      integrationBoundGrants: { 'mysql-1': ['integrations.mysql:Write'] },
    });
    expect(canManageIntegration('mysql', 'mysql-1')).toBe(false);
  });
});

describe("canOpenGatewayConfig — the AI Gateway page's Configure link", () => {
  const GATEWAY_ON = { uiFeatures: { llmGateway: true } };

  it('opens for the roles the adminOnly Admin › Gateway tab admits', () => {
    applySession({ roles: ['tenant_admin'], ...GATEWAY_ON });
    expect(canOpenGatewayConfig()).toBe(true);
    applySession({ roles: ['tenant_admin_readonly'], ...GATEWAY_ON });
    expect(canOpenGatewayConfig()).toBe(true);
  });

  it('stays closed for an llm:Read grant, which opens the page but not that tab', () => {
    applySession({ roles: [], customRolesEnabled: true, permissions: ['llm:Read'], ...GATEWAY_ON });
    expect(canOpenGatewayConfig()).toBe(false);
  });

  it('stays closed when the gateway is not deployed', () => {
    applySession({ roles: ['tenant_admin'], uiFeatures: {} });
    expect(canOpenGatewayConfig()).toBe(false);
  });
});

describe('hasDefaultOnFeatureAccess — default_on tenant flags', () => {
  // Flags are cached per tenant name, so each case uses its own tenant.
  const withTenantFlags = (tenant: string, rows: any[]) => {
    applySession({ roles: ['tenant_admin'], tenant: { name: tenant } });
    (queryGraphQL as jest.Mock).mockResolvedValueOnce({ data: { data: { featureflags_list: { rows } } } });
  };

  it('is on when the tenant has no row', async () => {
    withTenantFlags('t-none', []);
    expect(await hasDefaultOnFeatureAccess('MEMORY_MODULE')).toBe(true);
  });

  it('is on when the tenant row is enabled', async () => {
    withTenantFlags('t-enabled', [{ feature_id: 'MEMORY_MODULE', status: 'enabled' }]);
    expect(await hasDefaultOnFeatureAccess('MEMORY_MODULE')).toBe(true);
  });

  it('is off only when the tenant row is disabled', async () => {
    withTenantFlags('t-disabled', [
      { feature_id: 'MEMORY_MODULE', status: 'disabled' },
      { feature_id: 'OTHER', status: 'enabled' },
    ]);
    expect(await hasDefaultOnFeatureAccess('MEMORY_MODULE')).toBe(false);
  });

  it('rejects instead of reading "on" when the flags fail to load', async () => {
    applySession({ roles: ['tenant_admin'], tenant: { name: 't-fetch-fails' } });
    (queryGraphQL as jest.Mock).mockResolvedValueOnce({ data: { errors: [{ message: 'boom' }] } });
    await expect(hasDefaultOnFeatureAccess('MEMORY_MODULE')).rejects.toThrow('boom');
  });

  it('rejects before the session has a tenant', async () => {
    applySession({ roles: ['tenant_admin'] });
    await expect(hasDefaultOnFeatureAccess('MEMORY_MODULE')).rejects.toThrow('Tenant not resolved');
  });
});
