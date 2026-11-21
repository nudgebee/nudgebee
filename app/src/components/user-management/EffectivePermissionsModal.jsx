import React, { useMemo, useState } from 'react';
import PropTypes from 'prop-types';
import { Box } from '@mui/material';
import { Modal } from '@ui/Modal';
import Tooltip from '@ui/Tooltip';
import Chip from '@ui/Chip';
import Tabs from '@shared/navigation/Tabs';
import Text from '@shared/format/Text';
import CustomTable from '@shared/tables/CustomTable';
import { ds } from 'src/utils/colors';
import { ScopeTabs, GrantActionList, formatModuleName, PERMISSION_GROUPS } from '@shared/settings/PermissionMatrix';
import { DERIVED_SYSTEM_ROLE_KEYS } from '@lib/systemRoleGrants';

// Tracks each grant's scope, since the same `<module>:<class>` key can be
// tenant-wide from one binding and account-restricted from another. If ANY
// binding grants it tenant-wide, it stays tenant-wide — scoped bindings for
// the same key stop being listed once that's true.
export function createGrantTracker() {
  const map = new Map(); // "<module>:<class>" -> { tenantWide: boolean, scopes: Map<id, label> }
  function addGrant(module, cls, scope) {
    const key = `${module}:${cls}`;
    if (!map.has(key)) map.set(key, { tenantWide: false, scopes: new Map() });
    const entry = map.get(key);
    if (scope === 'tenant') {
      entry.tenantWide = true;
    } else if (scope?.id != null && !entry.tenantWide) {
      entry.scopes.set(scope.id, scope.label ?? scope.id);
    }
  }
  return { map, addGrant };
}

const ROLE_TAB_ORDER = [...DERIVED_SYSTEM_ROLE_KEYS, 'custom'];

// Buckets grants by which role granted them: one bucket per built-in role
// type held, plus one merged "Custom Roles" bucket. Multiple bindings of the
// same role type (different accounts, or direct + group-inherited) merge
// into one bucket — the split is by role TYPE, not by individual binding.
export function createRoleGrantTracker() {
  const buckets = new Map(); // key -> { label, tracker: ReturnType<createGrantTracker> }
  function bucket(key, label) {
    if (!buckets.has(key)) buckets.set(key, { label, tracker: createGrantTracker() });
    return buckets.get(key).tracker;
  }
  function addBuiltInGrant(roleKey, roleLabel, module, cls, scope) {
    bucket(roleKey, roleLabel).addGrant(module, cls, scope);
  }
  function addCustomGrant(module, cls, scope) {
    bucket('custom', 'Custom Roles').addGrant(module, cls, scope);
  }
  function getRoleEntries() {
    const keys = [...buckets.keys()].sort((a, b) => {
      const ia = ROLE_TAB_ORDER.indexOf(a);
      const ib = ROLE_TAB_ORDER.indexOf(b);
      return (ia === -1 ? ROLE_TAB_ORDER.length : ia) - (ib === -1 ? ROLE_TAB_ORDER.length : ib);
    });
    return keys.map((key) => ({ key, label: buckets.get(key).label, grantsMap: buckets.get(key).tracker.map }));
  }
  function getUnionSize() {
    const union = new Set();
    for (const { tracker } of buckets.values()) for (const k of tracker.map.keys()) union.add(k);
    return union.size;
  }
  return { addBuiltInGrant, addCustomGrant, getRoleEntries, getUnionSize };
}

// Scope-tabbed Module × Read/Write/Execute viewer, same idiom as the built-in
// role viewer (ee/RolePermissions.jsx's SystemRoleViewerModal). A ✓ can carry
// a "+N" badge when restricted to specific accounts/integrations — hover
// lists which. A role-tab row above (shown only when there's more than one)
// splits grants by which role granted them, instead of only their union.
export default function EffectivePermissionsModal({ onClose, title, roleEntries, catalog, systemRoles = [] }) {
  const catalogByModule = useMemo(() => new Map(catalog.map((e) => [e.module, e])), [catalog]);

  // A built-in role's grant can be a partial action list within a class (e.g.
  // account_admin_readonly's users:Write is a few self-service actions, not
  // every Write action) — the generic `catalog` doesn't know that, so a
  // built-in role tab's hover reads the role's own action list instead. A
  // custom role grants a whole class, so 'custom' keeps the generic catalog.
  const systemRoleActionsByKey = useMemo(() => {
    const map = new Map();
    for (const role of systemRoles) {
      const byKey = new Map();
      for (const p of role.permissions ?? []) byKey.set(`${p.module}:${p.class}`, p.actions ?? []);
      map.set(role.systemKey, byKey);
    }
    return map;
  }, [systemRoles]);

  const [activeRoleKey, setActiveRoleKey] = useState(roleEntries[0]?.key);
  const activeRoleEntry = roleEntries.find((e) => e.key === activeRoleKey) ?? roleEntries[0];
  const grantsMap = activeRoleEntry?.grantsMap ?? new Map();
  const roleTabOptions = roleEntries.map((e) => ({ value: e.key, text: e.label, count: e.grantsMap.size, id: `effective-perms-role-tab-${e.key}` }));
  // A "_readonly" role's Write/Execute is genuinely partial, so it's greyed —
  // everything else (full built-ins, custom roles) grants it in full.
  const isReadOnlyRole = !!activeRoleEntry?.key?.endsWith('_readonly');

  // Granted modules per scope tab (dropped if empty), plus the grant count
  // (module:class pairs, not module count) per scope for the tab badge — so
  // it matches the unit the role tabs above count.
  const { modulesByScope, grantCountsByScope } = useMemo(() => {
    const modules = {};
    const grantCounts = {};
    for (const group of PERMISSION_GROUPS) {
      modules[group.scope] = [];
      grantCounts[group.scope] = 0;
    }
    const seenModules = new Set();
    for (const key of grantsMap.keys()) {
      const module = key.split(':')[0];
      const scope = catalogByModule.get(module)?.scope ?? 'tenant';
      grantCounts[scope] = (grantCounts[scope] ?? 0) + 1;
      if (seenModules.has(module)) continue;
      seenModules.add(module);
      (modules[scope] ?? (modules[scope] = [])).push(module);
    }
    for (const list of Object.values(modules)) list.sort();
    return { modulesByScope: modules, grantCountsByScope: grantCounts };
  }, [grantsMap, catalogByModule]);

  const visibleGroups = PERMISSION_GROUPS.filter((g) => (modulesByScope[g.scope] ?? []).length > 0);
  const [scopeTab, setScopeTab] = useState(null);
  // Derived rather than stored so the default survives grants whose first
  // non-empty scope isn't 'tenant', with no effect to sync it.
  const activeScope = visibleGroups.some((g) => g.scope === scopeTab) ? scopeTab : visibleGroups[0]?.scope;

  const headers = [
    { name: 'Module', width: '40%' },
    { name: 'Read', width: '20%' },
    { name: 'Write', width: '20%' },
    { name: 'Execute', width: '20%' },
  ];

  const mark = (module, cls, color) => {
    const entry = grantsMap.get(`${module}:${cls}`);
    if (!entry) {
      return { component: <Text value='—' /> };
    }
    const roleActions = systemRoleActionsByKey.get(activeRoleEntry?.key);
    const actions = roleActions ? roleActions.get(`${module}:${cls}`) ?? [] : catalogByModule.get(module)?.actions?.[cls] ?? [];
    const scopeNames = entry.tenantWide ? [] : [...entry.scopes.values()];
    const check = actions.length ? (
      <Tooltip
        variant='explainer'
        title={`${cls} — ${actions.length} ${actions.length === 1 ? 'action' : 'actions'}`}
        desc={<GrantActionList actions={actions} />}
      >
        {/* Anchor on a span: Tooltip clones its child with a ref, which Text doesn't forward. */}
        <Box component='span' sx={{ display: 'inline-flex' }} data-testid={`effective-perm-${module}-${cls}`}>
          <Text value='✓' color={color} />
        </Box>
      </Tooltip>
    ) : (
      <Text value='✓' color={color} />
    );
    return {
      component: (
        <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'flex-start', gap: ds.space[1] }}>
          {check}
          {scopeNames.length > 0 && (
            <Tooltip
              title={
                <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1], p: ds.space[1], maxHeight: 240, overflowY: 'auto' }}>
                  {scopeNames.map((name, index) => (
                    <Box component='span' key={`${name}-${index}`} sx={{ wordBreak: 'break-all' }}>
                      {name}
                    </Box>
                  ))}
                </Box>
              }
              arrow
            >
              <span data-testid={`effective-perm-scope-${module}-${cls}`}>
                <Chip variant='count' size='xs' tone='neutral'>
                  +{scopeNames.length}
                </Chip>
              </span>
            </Tooltip>
          )}
        </Box>
      ),
    };
  };

  const writeExecuteColor = isReadOnlyRole ? ds.gray[500] : ds.green[600];
  const tableData = (modulesByScope[activeScope] ?? []).map((module) => [
    { component: <Text value={formatModuleName(module)} /> },
    mark(module, 'Read', ds.green[600]),
    mark(module, 'Write', writeExecuteColor),
    mark(module, 'Execute', writeExecuteColor),
  ]);

  return (
    <Modal open handleClose={onClose} title={title} width='lg'>
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4], padding: `${ds.space[4]} ${ds.space[5]}` }}>
        <Text value='A ✓ with a "+N" badge is restricted to N specific accounts or integrations — hover it to see which. A bare ✓ applies everywhere.' />
        {roleEntries.length > 1 && (
          <Tabs
            options={{ tabOptions: roleTabOptions }}
            value={activeRoleEntry?.key}
            onChange={setActiveRoleKey}
            smallSize
            behavior='filter'
            variant='primary'
            ariaLabel='Permission source role'
          />
        )}
        {activeScope ? (
          <Box>
            <ScopeTabs
              groups={visibleGroups}
              value={activeScope}
              onChange={setScopeTab}
              counts={Object.fromEntries(visibleGroups.map((g) => [g.scope, grantCountsByScope[g.scope] ?? 0]))}
              idPrefix='effective-perms-scope-tab'
              ariaLabel='Permission scope'
            />
            <CustomTable id={`effective-perms-${activeScope}`} headers={headers} tableData={tableData} loading={false} />
          </Box>
        ) : (
          <Text value='No permissions granted.' />
        )}
      </Box>
    </Modal>
  );
}

EffectivePermissionsModal.propTypes = {
  onClose: PropTypes.func.isRequired,
  title: PropTypes.string.isRequired,
  roleEntries: PropTypes.arrayOf(
    PropTypes.shape({ key: PropTypes.string.isRequired, label: PropTypes.string.isRequired, grantsMap: PropTypes.instanceOf(Map).isRequired })
  ).isRequired,
  catalog: PropTypes.array.isRequired,
  systemRoles: PropTypes.array,
};
