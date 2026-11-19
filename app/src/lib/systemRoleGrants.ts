// System-role grant derivation — maps each built-in role to the (module × class)
// grant set that matches its operation surface.
//
// The derivation is FAITHFUL: a system role's operation surface is exactly the
// set of actions actions.yaml currently grants that role (its `permissions:`
// entries), classified through permissionCatalog.classifyAction.
//
// Consumed by pages/api/permissions/catalog.ts, which shows the built-in roles'
// grants read-only in the Roles editor, derived on each request so it cannot
// drift. V833 once seeded a copy into custom_role_permissions for a unified
// resolver that was never built; V1067 removed that unread copy.
//
// NOTE: super_admin / super_admin_readonly are intentionally NOT derived here —
// they bypass the gateway gate entirely (rpcGateway: isSuperAdmin short-circuit)
// and are never assigned via actions.yaml permissions; their privileges come
// from the bypass, not from grants. tenant_usage / account_usage appear in
// actions.yaml but are absent from the `roles` table (no user can hold them), so
// they are dead and not derived.

import { classifyAction, permissionKey, type CatalogAction, type PermissionClass } from '@lib/permissionCatalog';

// The assignable built-in roles whose grants we derive from actions.yaml. Order
// is the display order in the Roles editor.
export const DERIVED_SYSTEM_ROLE_KEYS = [
  'tenant_admin',
  'tenant_admin_readonly',
  'account_admin',
  'account_admin_readonly',
  'k8s_namespace_admin',
  'k8s_namespace_admin_readonly',
] as const;

export type DerivedSystemRoleKey = (typeof DERIVED_SYSTEM_ROLE_KEYS)[number];

// Display labels for the built-in/system roles (match the system role names in custom_roles).
// Used by the Roles & Permissions UI to render the built-in roles read-only.
export const SYSTEM_ROLE_LABELS: Record<string, string> = {
  tenant_admin: 'Tenant Admin',
  tenant_admin_readonly: 'Tenant Admin (Read-only)',
  account_admin: 'Account Admin',
  account_admin_readonly: 'Account Admin (Read-only)',
  k8s_namespace_admin: 'K8s Namespace Admin',
  k8s_namespace_admin_readonly: 'K8s Namespace Admin (Read-only)',
};

// The single place every admin surface (Roles, Users, Groups) should get a
// built-in role's display name from (#43867: Users/Groups/Roles each grew
// their own label — "ReadOnly Admin", "Account Admin ReadOnly", a raw
// snakeToTitleCase of the role key — so the same role read differently
// depending which page you were on). `fallback` covers roles this module
// doesn't derive (e.g. super_admin's DB-seeded display_name).
export function builtInRoleLabel(role: string, fallback?: string): string {
  return SYSTEM_ROLE_LABELS[role] ?? (fallback || role);
}

// (module:class) pairs whose Go handlers gate EVERY action in that class on
// CanManage(module,class) = IsTenantAdmin() || HasPermission(module,class).
// Today only tenant_admin passes these, via the IsTenantAdmin() branch —
// built-in roles carry no custom grants. Seeding any of these onto another
// system role would flip CanManage false→true and WIDEN that role's access vs
// today. So they are stripped from every system role EXCEPT tenant_admin
// (which keeps them purely for faithful UI display; its CanManage already
// passes via IsTenantAdmin, independent of the grant). Keep this set in
// lockstep with the CanManage call sites in api-server/services/tenant/service.go.
// `featureflags:Write` used to be listed here; the featureflags module is gone
// (its actions fold into `tenants`) and UpsertFeatureFlags now gates on
// CanManage("tenants","Write"), which is already covered by the first entry.
//
// Whole-class shape only: every action actions.yaml classifies to these pairs
// shares the same gate. `users` doesn't fit that shape — CANMANAGE_GATED_ACTIONS
// below handles the mixed case — so this is not the complete list of
// CanManage(...) call sites; api-server/services/user/authz.go is another.
const CANMANAGE_GATED = new Set<string>([
  'tenants:Write',
  'integrations:Write',
  'notifications:Write',
  'messagingplatforms:Write',
  'applications:Write',
]);

// Individual actions that are CanManage-gated while their siblings in the
// same (module,class) are not, so the pair can't be stripped wholesale.
// `users_update_status` gates on canAdministerUsers() = CanManage("users",
// "Write") (api-server/services/user/service.go) — added after a version
// with no gate let every non-admin role holding it deactivate any user in
// the tenant, including the tenant admin. Its users:Write siblings scope to
// the caller's own row and carry no such gate, so only this action excludes.
// `ai_memory_generate_export` gates on requireTenantAdmin (llm-server) — same shape.
const CANMANAGE_GATED_ACTIONS = new Set<string>(['users_update_status', 'ai_memory_generate_export']);

// Gated on HasAccountAccess(Update/Create), which admits every full-admin tier
// but only Read for any `_readonly` role — the mirror image of CANMANAGE_GATED_ACTIONS.
const ACCOUNT_WRITE_GATED_ACTIONS = new Set<string>(['ai_upsert_rcaformat', 'applications_execute_profile', 'workflow_replay_execution']);

export type ActionDef = { name?: string; comment?: string; permissions?: Array<{ role?: string }> };

// A single derived grant row: (system_key, module, class), plus the specific
// actions.yaml actions that back it — e.g. account_admin_readonly's
// `users:Write` is a handful of self-service actions, not every Write action
// the `users` module classifies — not just whether the class is granted.
export type SystemRoleGrant = { systemKey: string; module: string; class: PermissionClass; actions: CatalogAction[] };

// Derive the full set of system-role grant rows from the action inventory.
// Returns rows sorted deterministically (role order, then module, then class)
// so the emitted SQL and the test comparison are stable.
export function deriveSystemRoleGrants(actions: ActionDef[]): SystemRoleGrant[] {
  const CLASS_ORDER: PermissionClass[] = ['Read', 'Write', 'Execute'];
  // role -> "module:class" -> action name -> description
  const byRole = new Map<string, Map<string, Map<string, string>>>();
  for (const key of DERIVED_SYSTEM_ROLE_KEYS) byRole.set(key, new Map());

  for (const action of actions) {
    if (!action.name) continue;
    const c = classifyAction(action.name);
    if (!c) continue; // unclassifiable actions are not grantable (fail closed)
    const key = permissionKey(c.module, c.class);
    for (const p of action.permissions || []) {
      if (!p.role || !byRole.has(p.role)) continue;
      // Same R2 reasoning as CANMANAGE_GATED, at action granularity: a role
      // other than tenant_admin is shown holding this action only where its
      // own CanManage(...) gate would actually let it through.
      if (p.role !== 'tenant_admin' && CANMANAGE_GATED_ACTIONS.has(action.name)) continue;
      if (p.role.endsWith('_readonly') && ACCOUNT_WRITE_GATED_ACTIONS.has(action.name)) continue;
      const byKey = byRole.get(p.role)!;
      if (!byKey.has(key)) byKey.set(key, new Map());
      byKey.get(key)!.set(action.name, action.comment?.trim() || action.name);
    }
  }

  const rows: SystemRoleGrant[] = [];
  for (const systemKey of DERIVED_SYSTEM_ROLE_KEYS) {
    const entries = [...byRole.get(systemKey)!.entries()]
      // Strip CanManage-gated pairs from every role except tenant_admin (R2:
      // preserves identical handler behavior — only tenant_admin passes today).
      .filter(([k]) => systemKey === 'tenant_admin' || !CANMANAGE_GATED.has(k))
      .map(([k, actionsByName]) => {
        const [module, cls] = k.split(':');
        const sortedActions = [...actionsByName.entries()]
          .map(([name, description]) => ({ name, description }))
          .sort((a, b) => a.name.localeCompare(b.name));
        return { module, class: cls as PermissionClass, actions: sortedActions };
      });
    entries.sort((a, b) => (a.module === b.module ? CLASS_ORDER.indexOf(a.class) - CLASS_ORDER.indexOf(b.class) : a.module.localeCompare(b.module)));
    for (const e of entries) rows.push({ systemKey, module: e.module, class: e.class, actions: e.actions });
  }
  return rows;
}
