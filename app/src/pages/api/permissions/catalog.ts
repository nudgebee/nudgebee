import type { NextApiRequest, NextApiResponse } from 'next';
import { authenticateRequest } from '@lib/rpcGateway';
import { loadRpcRoutes } from '@lib/rpcRoutes';
import { buildCatalog, withRunTimeGrants, type CatalogAction, type CatalogEntry, type PermissionClass } from '@lib/permissionCatalog';
import { deriveSystemRoleGrants, DERIVED_SYSTEM_ROLE_KEYS, SYSTEM_ROLE_LABELS } from '@lib/systemRoleGrants';
import { providerGrantCatalogEntries } from '@lib/integrationProviderGrants';

// Returns the permission catalog the Roles & Permissions UI renders:
//   - `catalog`     — the module × {Read,Write,Execute} matrix derived from
//                     actions.yaml (the grant surface a custom role can grant).
//   - `systemRoles` — the built-in roles' grant sets, derived from each role's
//                     actions.yaml `permissions:` entries (same source as the
//                     systemRoleGrants.ts derivation). Rendered READ-ONLY so
//                     admins see what each built-in role grants in the same
//                     vocabulary as custom roles.
// Both are computed from actions.yaml (same classifyAction the gateway uses), so
// there is no generated artifact to drift. Tenant-admin gated.

// Built-in roles hidden from the Roles & Permissions "Built-in roles" table.
// Presentation only: these roles still exist, are still seeded, and are still
// enforced by every backend service — they are simply no longer surfaced as
// something an admin picks or inspects in the UI.
const HIDDEN_SYSTEM_ROLE_KEYS = new Set<string>(['k8s_namespace_admin', 'k8s_namespace_admin_readonly']);

type SystemRoleView = {
  systemKey: string;
  label: string;
  permissions: Array<{ module: string; class: PermissionClass; actions: CatalogAction[] }>;
};
type CatalogResponse = { catalog: CatalogEntry[]; systemRoles: SystemRoleView[] };

let cache: CatalogResponse | null = null;

function getCatalog(): CatalogResponse {
  if (cache) return cache;
  const routes = loadRpcRoutes();
  const actionNames = Object.keys(routes);
  // Adapt routes → ActionDef[] (each route's allowedRoles are the action's
  // permitted built-in roles), then derive each system role's grant set.
  // Feed the yaml `comment:` through so each grant can be explained in the
  // editor and the built-in-role viewer; buildCatalog/deriveSystemRoleGrants
  // fall back to the action name where none exists. Integration grants and
  // run-time classes are not derived from action names, so they are added
  // here — and only here: the token catalog must not offer them.
  const comments = Object.fromEntries(actionNames.map((name) => [name, routes[name].comment]));
  const actions = actionNames.map((name) => ({
    name,
    comment: comments[name],
    permissions: [...routes[name].allowedRoles].map((role) => ({ role })),
  }));
  const rows = deriveSystemRoleGrants(actions);
  const byKey = new Map<string, Array<{ module: string; class: PermissionClass; actions: CatalogAction[] }>>();
  for (const k of DERIVED_SYSTEM_ROLE_KEYS) byKey.set(k, []);
  for (const r of rows) byKey.get(r.systemKey)?.push({ module: r.module, class: r.class, actions: r.actions });
  const systemRoles: SystemRoleView[] = DERIVED_SYSTEM_ROLE_KEYS.filter((k) => !HIDDEN_SYSTEM_ROLE_KEYS.has(k)).map((k) => ({
    systemKey: k,
    label: SYSTEM_ROLE_LABELS[k] ?? k,
    permissions: byKey.get(k) ?? [],
  }));
  cache = {
    catalog: [
      ...withRunTimeGrants(buildCatalog(actionNames.map((name) => ({ name, comment: comments[name] })))),
      ...providerGrantCatalogEntries(comments),
    ],
    systemRoles,
  };
  return cache;
}

export default async function handler(req: NextApiRequest, res: NextApiResponse) {
  if (req.method !== 'GET') {
    res.setHeader('Allow', 'GET');
    return res.status(405).json({ error: 'method_not_allowed' });
  }
  let auth;
  try {
    auth = await authenticateRequest(req);
  } catch (e: any) {
    if (e?.name !== 'AuthUnavailableError') throw e;
    res.setHeader('Retry-After', '5');
    res.status(503).json({ error: 'service_unavailable' });
    return;
  }
  if (!auth) {
    return res.status(401).json({ error: 'unauthenticated' });
  }
  const roles = (auth.jwt.roles as string[]) || [];
  const isTenantAdmin = roles.includes('tenant_admin') || roles.includes('tenant_admin_readonly');
  // `customroles:Read` holders reach the Roles tab read-only (see
  // ee/customrole/service.go canReadCustomRoles), and the tab is unreadable
  // without this catalog — it supplies module → scope and the module labels the
  // grants are rendered with. Read-only either way: the response is derived from
  // actions.yaml and carries no tenant data.
  const permissions = (auth.jwt.permissions as string[]) || [];
  const canReadRoles = isTenantAdmin || permissions.includes('customroles:Read');
  if (!auth.jwt.isSuperAdmin && !auth.jwt.isSuperAdminReadonly && !canReadRoles) {
    return res.status(403).json({ error: 'forbidden' });
  }
  return res.status(200).json(getCatalog());
}
