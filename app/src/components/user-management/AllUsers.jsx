import React, { useCallback, useEffect, useMemo, useState } from 'react';
import PropTypes from 'prop-types';
import { Box } from '@mui/material';
import { EditIcon } from '@assets';
import { TourLauncher } from '@components/common/tour';
import apiUserManagement from '@api1/user';
import apiIntegrations from '@api1/integrations';
import { useSession } from 'next-auth/react';
import { canManage, isTenantWideRole, hasPermission, canReadCustomRoles } from '@lib/auth';
import useAdminAction from './useAdminAction';
import { listCustomRoles, getPermissionCatalog } from '@api1/roles';
import UserModal from './modal/UserModal';
import { Label } from '@ui/Label';
import Chip from '@ui/Chip';
import Tooltip from '@ui/Tooltip';
import VisibilityOutlinedIcon from '@mui/icons-material/VisibilityOutlined';
import Datetime from '@shared/format/Datetime';
import Text from '@shared/format/Text';
import { ListingLayout } from '@ui/ListingLayout';
import FilterDropdown from '@ui/FilterDropdown';
import CustomSearch from '@shared/CustomSearch';
import { Button as DsButton } from '@ui/Button';
import SafeIcon from '@shared/icons/SafeIcon';
import CustomTable2 from '@shared/tables/CustomTable2';
import { getUsersByTenant } from '@lib/UserService';
import UserGroup from './UserGroup';
import EffectivePermissionsModal, { createRoleGrantTracker } from './EffectivePermissionsModal';
import RoleChip from './RoleChip';
import IntegrationProfiles from './IntegrationProfiles';
import { toast as snackbar } from '@ui/Toast';
import { safeJSONParse } from 'src/utils/common';
import { builtInRoleLabel } from '@lib/systemRoleGrants';
import { PROVIDER_GRANT_MODULE_PREFIX } from '@lib/integrationProviderGrants';
import { ds } from 'src/utils/colors';
import RefreshButton from '@shared/buttons/RefreshButton';

const MAX_VISIBLE_CUSTOM_ROLES = 2;

// The Role cell: every role the user holds, each as a chip: the tenant-wide
// built-in role and any built-in/custom account-scoped roles (blue for
// built-in, gray for custom), an account-scoped role carrying a "+N"
// accounts badge instead of repeating the role name per account. Custom
// roles are capped at MAX_VISIBLE_CUSTOM_ROLES with a "+N more" chip that
// lists the rest on hover. Same layout as the Groups tab's Roles cell
// (UserGroup.jsx). The user's effective permissions are a separate column —
// see UserPermissionsCell.
function UserRoleCell({ user, builtinAccountRoles, customRoleEntries }) {
  const builtInRole = user?.user_roles?.[0]?.role;
  const builtIn = builtInRole ? builtInRoleLabel(builtInRole, user?.user_roles?.[0]?.role_display_name) : '';
  const visibleCustomRoles = customRoleEntries.slice(0, MAX_VISIBLE_CUSTOM_ROLES);
  const hiddenCustomRoles = customRoleEntries.slice(MAX_VISIBLE_CUSTOM_ROLES);
  const hasAnyRole = !!builtIn || builtinAccountRoles.length > 0 || customRoleEntries.length > 0;

  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-start', gap: ds.space[1] }}>
      {/* Every role gets its own line — a shared row read the built-in and
          custom roles as one mixed list rather than separate grants. */}
      {builtIn && <RoleChip label={builtIn} tone='info' testId={`user-builtin-role-${user.id}`} />}
      {builtinAccountRoles.map((r, index) => (
        <RoleChip
          key={`builtin-account-${index}`}
          label={r.label}
          tone='info'
          accountNames={r.accountNames}
          testId={`user-builtin-account-role-${user.id}-${index}`}
        />
      ))}
      {visibleCustomRoles.map((entry, index) => (
        <RoleChip
          key={`custom-${index}`}
          label={entry.name}
          tone='neutral'
          accountNames={entry.accountNames}
          testId={`user-custom-role-${user.id}-${index}`}
        />
      ))}
      {hiddenCustomRoles.length > 0 && (
        <Tooltip
          title={
            <Box
              sx={{
                display: 'flex',
                flexDirection: 'column',
                gap: ds.space[1],
                p: ds.space[1],
                maxHeight: 240,
                overflowY: 'auto',
              }}
            >
              {hiddenCustomRoles.map((entry, index) => (
                <Box component='span' key={`hidden-${index}`} sx={{ wordBreak: 'break-all' }}>
                  {entry.accountNames?.length ? `${entry.name} (${entry.accountNames.join(', ')})` : entry.name}
                </Box>
              ))}
            </Box>
          }
          arrow
        >
          <span data-testid='user-custom-roles-overflow'>
            <Chip variant='count' size='xs' tone='neutral'>
              +{hiddenCustomRoles.length} more
            </Chip>
          </span>
        </Tooltip>
      )}
      {!hasAnyRole && <Text value='-' />}
    </Box>
  );
}

UserRoleCell.propTypes = {
  user: PropTypes.object.isRequired,
  builtinAccountRoles: PropTypes.arrayOf(
    PropTypes.shape({ label: PropTypes.string.isRequired, accountNames: PropTypes.arrayOf(PropTypes.string).isRequired })
  ).isRequired,
  customRoleEntries: PropTypes.arrayOf(PropTypes.shape({ name: PropTypes.string.isRequired, accountNames: PropTypes.arrayOf(PropTypes.string) }))
    .isRequired,
};

// The Permissions cell: a "Permissions · N" chip that opens
// EffectivePermissionsModal over every grant the user holds (own role, custom
// roles, and every group they belong to), role-tabbed and scope-tabbed. Its
// own column so it doesn't require opening the Roles tab to find.
function UserPermissionsCell({ user, roleEntries, unionSize, catalog, systemRoles }) {
  const [open, setOpen] = useState(false);
  if (unionSize === 0) {
    return <Text value='-' />;
  }
  return (
    <>
      <Chip
        variant='action'
        size='xs'
        tone='agent'
        icon={<VisibilityOutlinedIcon style={{ fontSize: '16px' }} />}
        onClick={() => setOpen(true)}
        data-testid={`user-permissions-${user.id}`}
      >
        Permissions · {unionSize}
      </Chip>
      {open && (
        <EffectivePermissionsModal
          onClose={() => setOpen(false)}
          title={`${user.display_name} — effective permissions`}
          roleEntries={roleEntries}
          catalog={catalog}
          systemRoles={systemRoles}
        />
      )}
    </>
  );
}

UserPermissionsCell.propTypes = {
  user: PropTypes.object.isRequired,
  roleEntries: PropTypes.array.isRequired,
  unionSize: PropTypes.number.isRequired,
  catalog: PropTypes.array.isRequired,
  systemRoles: PropTypes.array.isRequired,
};

const MAX_VISIBLE_GROUPS = 2;

// The Group cell: one tag per group, capped at MAX_VISIBLE_GROUPS with a
// "+N more" chip that lists the rest on hover. Every group name used to render
// as one comma-separated string, so a user in many groups blew up the row
// height and could not be scanned. Same shape as cloudaccount/TagsCell.
function UserGroupsCell({ userGroups }) {
  // Array.isArray, not just a nullish guard: `user_groups` is a Json field and
  // safeJSONParse returns an object for a `{...}` payload, which would throw on
  // .map. Note this hardens the cell only — drilldownQuery below maps the same
  // field unguarded, so a malformed payload still fails there (pre-existing).
  const names = (Array.isArray(userGroups) ? userGroups : []).map((group) => group?.name).filter(Boolean);
  if (names.length === 0) {
    return <Text value='-' />;
  }

  const visibleNames = names.slice(0, MAX_VISIBLE_GROUPS);
  const hiddenNames = names.slice(MAX_VISIBLE_GROUPS);

  return (
    <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: ds.space[1], alignItems: 'center' }}>
      {visibleNames.map((name, index) => (
        <Tooltip key={`${name}-${index}`} title={name} arrow>
          <span>
            <Chip variant='tag' size='xs' tone='neutral'>
              <Box
                component='span'
                sx={{
                  maxWidth: ds.space.mul(0, 70),
                  overflow: 'hidden',
                  textOverflow: 'ellipsis',
                  whiteSpace: 'nowrap',
                  display: 'inline-block',
                }}
              >
                {name}
              </Box>
            </Chip>
          </span>
        </Tooltip>
      ))}
      {hiddenNames.length > 0 && (
        <Tooltip
          title={
            <Box
              sx={{
                display: 'flex',
                flexDirection: 'column',
                gap: ds.space[1],
                p: ds.space[1],
                maxHeight: 240,
                overflowY: 'auto',
              }}
            >
              {hiddenNames.map((name, index) => (
                <Box component='span' key={`${name}-${index}`} sx={{ wordBreak: 'break-all' }}>
                  {name}
                </Box>
              ))}
            </Box>
          }
          arrow
        >
          <span data-testid='user-groups-overflow'>
            <Chip variant='count' size='xs' tone='neutral'>
              +{hiddenNames.length} more
            </Chip>
          </span>
        </Tooltip>
      )}
    </Box>
  );
}

UserGroupsCell.propTypes = {
  userGroups: PropTypes.arrayOf(PropTypes.object),
};

const AllUsers = () => {
  const [loading, setLoading] = useState(false);
  // Raw rows, not built cells: the Role column also renders dynamic-RBAC custom
  // roles, which load on their own clock. Deriving the table from both keeps a
  // late custom-roles response from needing a second users fetch to show up.
  const [users, setUsers] = useState([]);
  const [customRoles, setCustomRoles] = useState([]);
  // Built-in roles' derived grant sets, for the Permissions cell's
  // effective-permissions modal. Loaded alongside customRoles, same gate
  // (canReadCustomRoles) — the catalog endpoint requires the same permission.
  const [systemRoles, setSystemRoles] = useState([]);
  // Module → {scope, actions} catalog, for the Permissions modal's scope tabs
  // (which tab a module belongs to) and its ✓ action-list hover. Same source
  // as systemRoles — one getPermissionCatalog() call returns both.
  const [catalog, setCatalog] = useState([]);
  const [totalCount, setTotalCount] = useState(0);
  const [currentPage, setCurrentPage] = useState(0);
  const [editUserModalVisible, setEditUserModalVisible] = useState(false);
  const [activeUserData, setActiveUserData] = useState({});
  const [addUserModalVisible, setAddUserModalVisible] = React.useState(false);
  const [statusOptions, setStatusOptions] = useState([]);
  const [selectedStatus, setSelectedStatus] = useState('active');
  const [sortObject, setSortObject] = useState({
    name: 'Name',
    order: 'asc',
  });
  const [selectedName, setSelectedName] = useState('');
  const [userNameInput, setUserNameInput] = useState('');
  const [perPage, setPerPage] = useState(apiUserManagement.getUserPreferencesTablePageSize());

  const { data: currentUser } = useSession({
    required: true,
  });
  const allUsersTableHeaders = [
    { name: 'Name', sortEnabled: true },
    'Status',
    {
      name: 'Role',
      info: 'Built-in role plus any custom roles assigned to the user. Your effective role is determined by your assigned roles but may change if you belong to a group with a role for a specific namespace or account.',
    },
    {
      name: 'Permissions',
      info: 'The union of every permission grant the user holds — from their own built-in and custom roles, plus any role held by a group they belong to.',
    },
    { name: 'Email', sortEnabled: true },
    'Group',
    'Last Accessed',
    '',
  ];

  const handleAddUserModalClose = (updated) => {
    setAddUserModalVisible(false);
    if (updated) {
      fetchUsers();
      fetchCustomRoles();
    }
  };

  // Admin Overview "Invite new users" quick-link lands here with
  // ?action=invite-user and opens the Add User modal (permission-gated, same as
  // the toolbar button).
  useAdminAction('invite-user', () => {
    if (canManage('users', 'Write')) setAddUserModalVisible(true);
  });

  const onPageChange = (page, limit) => {
    setCurrentPage(page - 1);
    setPerPage(limit);
  };

  const handleEditUserModal = (event, userData) => {
    setActiveUserData(userData);
    setEditUserModalVisible(true);
  };

  const sortEventChange = (e) => {
    setSortObject(e);
  };

  const handleStatusChange = (e) => {
    setCurrentPage(0);
    setSelectedStatus(e.target.value);
  };

  const capitalizeFirstLetter = (text) => {
    return text.charAt(0).toUpperCase() + text.slice(1, text.length);
  };

  // Account names for the Role cell's account-scoped custom-role labels
  // ("my-testing-role (k8s-dev)"). Same list the Edit User modal's Account
  // tab fetches; harmless to fetch again here since listAccounts caches.
  const [accounts, setAccounts] = useState([]);
  useEffect(() => {
    apiUserManagement.listAccounts().then((res) => {
      if (Array.isArray(res)) setAccounts(res);
    });
  }, []);
  const accountNameById = useMemo(() => new Map(accounts.map((a) => [a.id, a.account_name || a.id])), [accounts]);

  // Integration labels for the Role cell's integration-scoped custom-role
  // badges, same purpose as accountNameById above. Suffixed with the type
  // ("nudgebee (github)") since two different providers can share a name —
  // same "name (type)" convention the Integrations tab's own picker already
  // uses (UserModal.jsx/GroupModal.jsx integrationOptions). No built-in role
  // is integration-scoped, so unlike the accounts fetch this is only useful
  // once canReadCustomRoles() is true — gated the same as fetchCustomRoles
  // below, to skip the call otherwise.
  const [integrations, setIntegrations] = useState([]);
  useEffect(() => {
    if (!canReadCustomRoles()) return;
    apiIntegrations.listIntegrations({ limit: 1000 }).then((res) => {
      const rows = res?.data?.data?.integrations_list?.rows;
      if (Array.isArray(rows)) setIntegrations(rows);
    });
  }, []);
  const integrationNameById = useMemo(
    () => new Map(integrations.map((i) => [i.id, i.type ? `${i.name || i.id} (${i.type})` : i.name || i.id])),
    [integrations]
  );
  // An integration-scoped custom-role binding ties the role to one entry of
  // one TYPE (e.g. one Datadog instance) — the role's OTHER integrations.*
  // grants (for a different type, from the same role) don't apply to that
  // entry, so they must not be tagged with its scope. Needed to filter
  // integrationTuples down to the one module this specific entry's type grants.
  const integrationTypeById = useMemo(() => new Map(integrations.map((i) => [i.id, (i.type ?? '').toLowerCase()])), [integrations]);

  useEffect(() => {
    apiUserManagement.getAllStatuses().then((res) => {
      let responseStatusList = res?.data?.user_status_type || [];
      let statusArray = [];
      for (let item of responseStatusList) {
        statusArray.push({ label: capitalizeFirstLetter(item.value), value: item.value });
      }
      setStatusOptions(statusArray);
    });
  }, []);

  const fetchUsers = () => {
    let sortColValue = '';
    if (sortObject.name == 'Email') {
      sortColValue = 'username';
    } else if (sortObject.name == 'Name') {
      sortColValue = 'display_name';
    }
    const data = {
      offset: currentPage * perPage,
      limit: perPage,
      sortOrder: sortObject.order,
      sortCol: sortColValue,
      nameSearch: selectedName,
      statusSearch: selectedStatus,
    };
    setLoading(true);
    setUsers([]);
    setTotalCount(0);
    getUsersByTenant(data)
      .then((res) => {
        const result = res?.users_list_by_tenant?.rows ?? [];
        for (let user of result) {
          user.user_groups = safeJSONParse(user.user_groups) || [];
          user.user_roles = safeJSONParse(user.user_roles) || [];
          user.user_account_roles = safeJSONParse(user.user_account_roles) || [];
        }
        setUsers(result);
        setTotalCount(res?.users_aggregate_by_tenant?.rows?.[0]?.count ?? 0);
      })
      .finally(() => {
        setLoading(false);
      });
  };
  useEffect(() => {
    fetchUsers();
  }, [currentPage, selectedStatus, sortObject, perPage, selectedName]);

  // Gated on canReadCustomRoles: customroles_list 403s for a plain users:Read
  // holder and 400s tenant-wide when CUSTOM_ROLES is off. The Role column is an
  // enrichment, so a failure here must leave the built-in role rendering rather
  // than break the page.
  // Re-run after any user write, not just on mount: the Role column is derived
  // from each role's `user_ids`, which the Edit User modal changes via the
  // role-side replace-all assignment API. Refetching only the users left a
  // custom role the admin had just unassigned rendering in the column until a
  // full page reload.
  const fetchCustomRoles = useCallback(() => {
    if (!canReadCustomRoles()) {
      return;
    }
    listCustomRoles()
      .then((roles) => setCustomRoles(roles ?? []))
      .catch((err) => {
        console.error('Failed to load custom roles for the users list:', err);
      });
    // Built-in roles' grant sets and the module catalog, for the Permissions
    // cell's modal. getPermissionCatalog is gated the same way as
    // listCustomRoles (customroles:Read/tenant admin), so it's fetched here too.
    getPermissionCatalog()
      .then((res) => {
        setSystemRoles(res?.systemRoles ?? []);
        setCatalog(res?.catalog ?? []);
      })
      .catch((err) => {
        console.error('Failed to load the permission catalog for the users list:', err);
      });
  }, []);

  useEffect(() => {
    fetchCustomRoles();
  }, [fetchCustomRoles]);

  // user id → the custom roles assigned directly to them, one entry per role
  // — tenant-global (role.user_ids, accountNames: null) or account-scoped
  // (role.user_account_assignments grouped by account, accountNames: the
  // bound accounts) or integration-scoped (role.user_integration_assignments,
  // same shape, reusing the accountNames field for the bound integrations'
  // names — RoleChip's badge is generic, nothing in it says "account") so a
  // role bound to several accounts/integrations renders as one chip with a
  // "+N" badge instead of being repeated per entry. A role bound to both an
  // account and an integration for the same user renders as two chips, same
  // as tenant-global + account-scoped already does below.
  // Group-derived custom roles are deliberately NOT folded in: they belong to
  // the group and are shown on the Groups tab, and merging them here would
  // read as a direct assignment that the Edit User modal doesn't show.
  const customRoleEntriesByUser = useMemo(() => {
    const map = new Map();
    const add = (userId, entry) => {
      if (!map.has(userId)) map.set(userId, []);
      map.get(userId).push(entry);
    };
    for (const role of customRoles) {
      for (const userId of role.user_ids ?? []) {
        add(userId, { name: role.name, accountNames: null });
      }
      const accountsByUser = new Map();
      for (const assignment of role.user_account_assignments ?? []) {
        if (!accountsByUser.has(assignment.principal_id)) accountsByUser.set(assignment.principal_id, []);
        accountsByUser.get(assignment.principal_id).push(accountNameById.get(assignment.entity_id) ?? assignment.entity_id);
      }
      for (const [userId, accountNames] of accountsByUser) {
        add(userId, { name: role.name, accountNames });
      }
      const integrationsByUser = new Map();
      for (const assignment of role.user_integration_assignments ?? []) {
        if (!integrationsByUser.has(assignment.principal_id)) integrationsByUser.set(assignment.principal_id, []);
        integrationsByUser.get(assignment.principal_id).push(integrationNameById.get(assignment.entity_id) ?? assignment.entity_id);
      }
      for (const [userId, accountNames] of integrationsByUser) {
        add(userId, { name: role.name, accountNames });
      }
    }
    return map;
  }, [customRoles, accountNameById, integrationNameById]);

  // user id → built-in account-scoped role bindings, grouped by role so e.g.
  // three "Account Admin" bindings across different accounts render as one
  // chip with a "+3" accounts badge instead of three repeated chips.
  const builtinAccountRolesByUser = useMemo(() => {
    const map = new Map();
    for (const user of users) {
      const byRole = new Map();
      for (const r of user.user_account_roles ?? []) {
        if (!byRole.has(r.role)) byRole.set(r.role, { label: builtInRoleLabel(r.role, r.role_display_name), accountNames: [] });
        byRole.get(r.role).accountNames.push(accountNameById.get(r.entity_id) ?? r.entity_id);
      }
      map.set(user.id, [...byRole.values()]);
    }
    return map;
  }, [users, accountNameById]);

  // Built-in system role key → its "<module>:<class>" grant set, for the
  // consolidated-permissions lookup below.
  const systemRolePermsByKey = useMemo(() => {
    const map = new Map();
    for (const role of systemRoles) {
      map.set(
        role.systemKey,
        (role.permissions ?? []).map((p) => `${p.module}:${p.class}`)
      );
    }
    return map;
  }, [systemRoles]);

  // group id → every custom-role grant bound to it, each tagged with its
  // binding scope — 'tenant' (group_ids), or {id, label} of the account/
  // integration it's restricted to (group_account_assignments /
  // group_integration_assignments, the latter filtered to its
  // integrations.<type> grants only — that's the only module shape anything
  // ever checks against an integration id, so counting the rest would show
  // capability the binding doesn't actually confer). Same shape as
  // customGrantsByUserId below, just keyed by the group_* counterparts.
  // Needed because a user's effective permissions include every group they
  // belong to's custom roles too, not just their own directly-assigned ones
  // (unlike the Role cell, which — per customRoleEntriesByUser above —
  // deliberately shows only direct assignments).
  const customGrantsByGroupId = useMemo(() => {
    const map = new Map();
    const addGrants = (groupId, tuples) => {
      if (!groupId) return;
      if (!map.has(groupId)) map.set(groupId, []);
      map.get(groupId).push(...tuples);
    };
    for (const role of customRoles) {
      const tuples = (role.permissions ?? []).map((p) => ({ module: p.module, class: p.class }));
      const integrationTuples = tuples.filter((t) => t.module.startsWith('integrations.'));
      // An account-bound assignment can't confer an `integrations.<type>`
      // grant — canManageIntegrationProvider only honors it tenant-wide or
      // via an integration-scoped grant (api-server/services/api/
      // actions_integration_authz.go).
      const nonIntegrationTuples = tuples.filter((t) => !t.module.startsWith('integrations.'));
      for (const groupId of role.group_ids ?? []) {
        addGrants(
          groupId,
          tuples.map((t) => ({ ...t, scope: 'tenant' }))
        );
      }
      for (const assignment of role.group_account_assignments ?? []) {
        const label = accountNameById.get(assignment.entity_id) ?? assignment.entity_id;
        addGrants(
          assignment.principal_id,
          nonIntegrationTuples.map((t) => ({ ...t, scope: { id: assignment.entity_id, label } }))
        );
      }
      for (const assignment of role.group_integration_assignments ?? []) {
        const label = integrationNameById.get(assignment.entity_id) ?? assignment.entity_id;
        // Scoped to this one entry's own type — a role carrying grants for
        // several integration types (e.g. Datadog AND PostgreSQL) must not
        // tag its PostgreSQL grant with a Datadog entry's scope just because
        // the binding happens to be to that Datadog entry.
        const entryModule = `${PROVIDER_GRANT_MODULE_PREFIX}${integrationTypeById.get(assignment.entity_id) ?? ''}`;
        addGrants(
          assignment.principal_id,
          integrationTuples.filter((t) => t.module === entryModule).map((t) => ({ ...t, scope: { id: assignment.entity_id, label } }))
        );
      }
    }
    return map;
  }, [customRoles, accountNameById, integrationNameById, integrationTypeById]);

  // user id → { roleEntries, unionSize }: every grant the user holds, bucketed
  // by which role granted it (tenant/account-scoped built-in roles, custom
  // roles merged into one bucket), including — unlike the Role cell — grants
  // inherited through their groups. unionSize is the distinct-grant count
  // across every bucket, for the Permissions cell's chip.
  const effectivePermissionsByUser = useMemo(() => {
    // Pre-build user id → their custom-role grants first, rather than scanning
    // every role for every user (O(users × roles) got noticeably slow once
    // both lists grew). A role reaches a user tenant-globally (user_ids),
    // account-scoped (user_account_assignments) or integration-scoped
    // (user_integration_assignments) — same shape, and the same
    // integration-scoped-grants-only caveat, as customGrantsByGroupId above.
    const customGrantsByUserId = new Map();
    const addGrants = (userId, tuples) => {
      if (!customGrantsByUserId.has(userId)) customGrantsByUserId.set(userId, []);
      customGrantsByUserId.get(userId).push(...tuples);
    };
    for (const role of customRoles) {
      const tuples = (role.permissions ?? []).map((p) => ({ module: p.module, class: p.class }));
      const integrationTuples = tuples.filter((t) => t.module.startsWith('integrations.'));
      // Same account-scope caveat as customGrantsByGroupId above: an
      // `integrations.<type>` grant is inert on an account-bound assignment.
      const nonIntegrationTuples = tuples.filter((t) => !t.module.startsWith('integrations.'));
      for (const userId of role.user_ids ?? []) {
        addGrants(
          userId,
          tuples.map((t) => ({ ...t, scope: 'tenant' }))
        );
      }
      for (const assignment of role.user_account_assignments ?? []) {
        const label = accountNameById.get(assignment.entity_id) ?? assignment.entity_id;
        addGrants(
          assignment.principal_id,
          nonIntegrationTuples.map((t) => ({ ...t, scope: { id: assignment.entity_id, label } }))
        );
      }
      for (const assignment of role.user_integration_assignments ?? []) {
        const label = integrationNameById.get(assignment.entity_id) ?? assignment.entity_id;
        // Same per-entry-type scoping as customGrantsByGroupId above.
        const entryModule = `${PROVIDER_GRANT_MODULE_PREFIX}${integrationTypeById.get(assignment.entity_id) ?? ''}`;
        addGrants(
          assignment.principal_id,
          integrationTuples.filter((t) => t.module === entryModule).map((t) => ({ ...t, scope: { id: assignment.entity_id, label } }))
        );
      }
    }
    const map = new Map();
    for (const user of users) {
      const tracker = createRoleGrantTracker();
      const tenantRole = user.user_roles?.[0]?.role;
      if (tenantRole) {
        const roleLabel = builtInRoleLabel(tenantRole, user.user_roles[0].role_display_name);
        for (const key of systemRolePermsByKey.get(tenantRole) ?? []) {
          const [module, cls] = key.split(':');
          tracker.addBuiltInGrant(tenantRole, roleLabel, module, cls, 'tenant');
        }
      }
      for (const r of user.user_account_roles ?? []) {
        const label = accountNameById.get(r.entity_id) ?? r.entity_id;
        const roleLabel = builtInRoleLabel(r.role, r.role_display_name);
        for (const key of systemRolePermsByKey.get(r.role) ?? []) {
          const [module, cls] = key.split(':');
          tracker.addBuiltInGrant(r.role, roleLabel, module, cls, { id: r.entity_id, label });
        }
      }
      for (const g of customGrantsByUserId.get(user.id) ?? []) tracker.addCustomGrant(g.module, g.class, g.scope);
      for (const group of user.user_groups ?? []) {
        for (const groupRole of group?.group_roles ?? []) {
          // entity_type distinguishes tenant-wide from account- or
          // namespace-bound (namespace entity_id is "<accountId>:<namespace>").
          // Falls back to tenant-wide for a legacy row with no entity_type.
          let scope = 'tenant';
          if (groupRole.entity_type === 'account') {
            scope = { id: groupRole.entity_id, label: accountNameById.get(groupRole.entity_id) ?? groupRole.entity_id };
          } else if (groupRole.entity_type === 'k8s_namespace') {
            const [accountId, namespace] = (groupRole.entity_id ?? '').split(':');
            const accountLabel = accountNameById.get(accountId) ?? accountId;
            scope = { id: groupRole.entity_id, label: namespace ? `${accountLabel} / ${namespace}` : accountLabel };
          }
          const roleLabel = builtInRoleLabel(groupRole.role);
          for (const key of systemRolePermsByKey.get(groupRole.role) ?? []) {
            const [module, cls] = key.split(':');
            tracker.addBuiltInGrant(groupRole.role, roleLabel, module, cls, scope);
          }
        }
        for (const g of customGrantsByGroupId.get(group?.id) ?? []) tracker.addCustomGrant(g.module, g.class, g.scope);
      }
      map.set(user.id, { roleEntries: tracker.getRoleEntries(), unionSize: tracker.getUnionSize() });
    }
    return map;
  }, [users, customRoles, systemRolePermsByKey, customGrantsByGroupId, accountNameById, integrationNameById, integrationTypeById]);

  const allUserTableData = useMemo(
    () =>
      users.map((user) => [
        {
          component:
            user.kind === 'bee' ? (
              // A bee account is an AI worker: it holds roles and shows in audit, but never signs in.
              <Box component='span' sx={{ display: 'inline-flex', alignItems: 'center', gap: ds.space[1], minWidth: 0 }}>
                <Text value={user.display_name} showAutoEllipsis />
                <Chip variant='tag' size='xs' tone='agent'>
                  Bee
                </Chip>
              </Box>
            ) : (
              <Text value={user.display_name} showAutoEllipsis />
            ),
          drilldownQuery: { groupNames: user.user_groups.map((group) => group.name), userId: user.id },
        },
        {
          component: <Label margin='auto' text={user.status} />,
        },
        {
          component: (
            <UserRoleCell
              user={user}
              builtinAccountRoles={builtinAccountRolesByUser.get(user.id) ?? []}
              customRoleEntries={customRoleEntriesByUser.get(user.id) ?? []}
            />
          ),
        },
        {
          component: (() => {
            const perms = effectivePermissionsByUser.get(user.id) ?? { roleEntries: [], unionSize: 0 };
            return (
              <UserPermissionsCell
                user={user}
                roleEntries={perms.roleEntries}
                unionSize={perms.unionSize}
                catalog={catalog}
                systemRoles={systemRoles}
              />
            );
          })(),
        },
        {
          component: <Text value={user.username} />,
        },
        {
          component: <UserGroupsCell userGroups={user?.user_groups} />,
        },
        {
          component: <Datetime value={user?.last_accessed_at} baseDate={new Date()} maxLevel={1} />,
        },
        {
          component: (
            <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'flex-end' }}>
              {/* The email must be present before it is compared: this cell is
                  now built during render (it used to be built inside the fetch
                  callback, by which time the session had resolved), so an
                  unresolved `currentUser` would make `undefined !== username`
                  true and flash an Edit button on the user's own row. A bee
                  account's profile edit is refused server-side (user.refuseBee)
                  — the Edit User modal has nothing to save for it. */}
              {canManage('users', 'Write') && currentUser?.user?.email && currentUser.user.email !== user.username && user.kind !== 'bee' ? (
                <DsButton
                  tone='ghost'
                  composition='icon-only'
                  size='sm'
                  icon={<SafeIcon src={EditIcon} alt='edit' width={16} height={16} />}
                  aria-label='Edit user'
                  id='edit-user-button'
                  onClick={(e) => {
                    e.stopPropagation();
                    handleEditUserModal(e, user);
                  }}
                />
              ) : (
                <></>
              )}
            </Box>
          ),
        },
      ]),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [users, builtinAccountRolesByUser, customRoleEntriesByUser, effectivePermissionsByUser, catalog, systemRoles, currentUser]
  );

  const handleEditUserModalClose = (updated) => {
    setEditUserModalVisible(false);
    if (updated) {
      fetchUsers();
      fetchCustomRoles();
    }
  };

  const selectedStatusOption = statusOptions.find((o) => o.value === selectedStatus) ?? null;

  // The user-drilldown "Groups" tab renders group data, so it's gated by the
  // same usergroups:Read permission as the top-level Groups tab (tenant-wide
  // admins always qualify). Without it the tab is hidden rather than showing an
  // empty "No Data Available" for a section the user can't read.
  const canReadGroups = isTenantWideRole() || hasPermission('usergroups', 'Read');

  return (
    <>
      <UserModal
        open={addUserModalVisible}
        handleClose={handleAddUserModalClose}
        handleSnackBarData={(data) => {
          if (data.severity === 'success') {
            snackbar.success(data.message);
          } else {
            snackbar.error(data.message);
          }
        }}
        mode='add'
      />
      <UserModal
        open={editUserModalVisible}
        handleClose={handleEditUserModalClose}
        userData={activeUserData}
        handleSnackBarData={(data) => {
          if (data.severity === 'success') {
            snackbar.success(data.message);
          } else {
            snackbar.error(data.message);
          }
        }}
        mode='edit'
      />
      <ListingLayout id='box-all-users'>
        <ListingLayout.Toolbar
          actions={
            <>
              {canManage('users', 'Write') ? <TourLauncher tourId='create-user' label='How to add a user' /> : undefined}
              <RefreshButton id='all-users-refresh' size='md' onRefresh={fetchUsers} loading={loading} />
              {canManage('users', 'Write') ? (
                <DsButton id='new-user' tone='primary' size='md' onClick={() => setAddUserModalVisible(true)}>
                  Add New User
                </DsButton>
              ) : undefined}
            </>
          }
        >
          <FilterDropdown
            id='all-users-status-filter'
            label='Status'
            options={statusOptions}
            value={selectedStatusOption}
            onSelect={(_e, item) => handleStatusChange({ target: { value: item?.value || '' } })}
          />
          <CustomSearch
            id='all-users-name-search'
            value={userNameInput}
            onChange={(next) => {
              setUserNameInput((prev) => {
                if (prev.trim() !== '' && next.trim() === '') {
                  setSelectedName('');
                  setCurrentPage(0);
                }
                return next;
              });
            }}
            onEnterPress={() => {
              setSelectedName(userNameInput);
              setCurrentPage(0);
            }}
            onClear={() => {
              setUserNameInput('');
              setSelectedName('');
              setCurrentPage(0);
            }}
            label='Enter Name'
          />
        </ListingLayout.Toolbar>
        <ListingLayout.Body>
          <CustomTable2
            tableData={allUserTableData}
            headers={allUsersTableHeaders}
            rowsPerPage={perPage}
            totalRows={totalCount}
            onPageChange={onPageChange}
            loading={loading}
            onSortChange={(e) => {
              sortEventChange(e);
            }}
            sort={sortObject}
            tableHeadingCenter={['Status']}
            stickyColumnIndex='8'
            id='all-users'
            pageNumber={currentPage + 1}
            expandable={{
              // `value` must equal the tab's array index (TabPanel matches by
              // index) — so Integration profiles shifts to 0 when the
              // usergroups-gated Groups tab is hidden.
              tabs: [
                ...(canReadGroups
                  ? [
                      {
                        text: 'Groups',
                        value: 0,
                        key: 'groups',
                        componentFn: (option, query) => {
                          return <UserGroup groupNames={query.groupNames.length ? query.groupNames : null} onUserUpdate={fetchUsers} />;
                        },
                      },
                    ]
                  : []),
                {
                  text: 'Integration profiles',
                  value: canReadGroups ? 1 : 0,
                  key: 'integration-profiles',
                  componentFn: (option, query) => (
                    <ListingLayout id='box-user-integration-profiles'>
                      <ListingLayout.Body>
                        <Box sx={{ py: 2 }}>
                          <IntegrationProfiles userId={query.userId} readOnly hideHeading />
                        </Box>
                      </ListingLayout.Body>
                    </ListingLayout>
                  ),
                },
              ],
            }}
          />
        </ListingLayout.Body>
      </ListingLayout>
    </>
  );
};

export default AllUsers;
