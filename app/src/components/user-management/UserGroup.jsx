import React, { useCallback, useEffect, useMemo, useState } from 'react';
import apiUserManagement from '@api1/user';
import apiIntegrations from '@api1/integrations';
import CustomTable from '@shared/tables/CustomTable2';
import { Box } from '@mui/material';
import { EditIcon } from '@assets';
import GroupModal from './modal/GroupModal';
import { canManage, canReadCustomRoles } from '@lib/auth';
import useAdminAction from './useAdminAction';
import { listCustomRoles, getPermissionCatalog } from '@api1/roles';
import Tooltip from '@ui/Tooltip';
import Chip from '@ui/Chip';
import VisibilityOutlinedIcon from '@mui/icons-material/VisibilityOutlined';
import EffectivePermissionsModal, { createRoleGrantTracker } from './EffectivePermissionsModal';
import RoleChip from './RoleChip';
import UserGroupUsers from './UserGroupUsers';
import Datetime from '@shared/format/Datetime';
import Text from '@shared/format/Text';
import { ListingLayout } from '@ui/ListingLayout';
import CustomSearch from '@shared/CustomSearch';
import { Button as DsButton } from '@ui/Button';
import SafeIcon from '@shared/icons/SafeIcon';
import { safeJSONParse, snakeToTitleCase } from 'src/utils/common';
import { builtInRoleLabel } from '@lib/systemRoleGrants';
import { PROVIDER_GRANT_MODULE_PREFIX } from '@lib/integrationProviderGrants';
import PropTypes from 'prop-types';
import { toast as snackbar } from '@ui/Toast';
import { ds } from 'src/utils/colors';
import RefreshButton from '@shared/buttons/RefreshButton';

const MAX_VISIBLE_CUSTOM_ROLES = 2;

// The Permissions cell: a "Permissions · N" chip that opens
// EffectivePermissionsModal over every grant the group holds, role-tabbed and
// scope-tabbed. Same idiom as AllUsers.jsx's Permissions cell.
function GroupPermissionsCell({ groupId, groupName, roleEntries, unionSize, catalog, systemRoles }) {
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
        data-testid={`group-permissions-${groupId}`}
      >
        Permissions · {unionSize}
      </Chip>
      {open && (
        <EffectivePermissionsModal
          onClose={() => setOpen(false)}
          title={`${groupName} — effective permissions`}
          roleEntries={roleEntries}
          catalog={catalog}
          systemRoles={systemRoles}
        />
      )}
    </>
  );
}

GroupPermissionsCell.propTypes = {
  groupId: PropTypes.string.isRequired,
  groupName: PropTypes.string,
  roleEntries: PropTypes.array.isRequired,
  unionSize: PropTypes.number.isRequired,
  catalog: PropTypes.array.isRequired,
  systemRoles: PropTypes.array.isRequired,
};

function UserGroup({ groupNames = [], onUserUpdate }) {
  const [groupModalVisible, setGroupModalVisible] = React.useState(false);
  const [userGroupList, setUserGroupList] = React.useState([]);
  const [loading, setLoading] = useState(false);
  const [activeGroupData, setActiveGroupData] = React.useState(null);
  const [searchName, setSearchName] = useState('');
  const [groupNameInput, setGroupNameInput] = useState('');
  const [totalCount, setTotalCount] = useState(0);
  const [currentPage, setCurrentPage] = useState(0);
  const [perPage, setPerPage] = useState(apiUserManagement.getUserPreferencesTablePageSize());
  const [accounts, setAccounts] = useState({});
  const [integrationLabels, setIntegrationLabels] = useState({});
  // entity_id -> lowercased integration type ("datadog", "postgresql", ...),
  // so an integration-scoped custom-role binding's grants can be filtered to
  // just that entry's own type — see permissionsRoleEntries below.
  const [integrationTypes, setIntegrationTypes] = useState({});
  const [groupFdqn, setGroupFdqn] = useState([]);
  // Dynamic-RBAC custom roles held by each group. These live in
  // custom_role_assignments, NOT in the group_roles blob usergroups_list
  // returns — so a group whose only role is a custom one rendered an empty
  // Roles cell until this was joined in client-side.
  const [customRoles, setCustomRoles] = useState([]);
  // Built-in roles' derived grant sets, for the Permissions cell's consolidated
  // effective-permissions modal (same idea as AllUsers.jsx's Permissions cell).
  const [systemRoles, setSystemRoles] = useState([]);
  // Module → {scope, actions} catalog, for the Permissions modal's scope tabs
  // and its ✓ action-list hover. Same source as systemRoles.
  const [catalog, setCatalog] = useState([]);

  const handleEditGroupModal = (event, groupData) => {
    event.stopPropagation();
    setActiveGroupData(groupData);
    setGroupModalVisible(true);
  };

  const handleAddGroupModal = () => {
    setActiveGroupData(null);
    setGroupModalVisible(true);
  };

  // Admin Overview "Create a group" quick-link lands here with
  // ?action=create-group and opens the Add Group modal (permission-gated, same
  // as the toolbar button).
  useAdminAction('create-group', () => {
    if (canManage('usergroups', 'Write')) handleAddGroupModal();
  });

  const handleGroupModalClose = (shouldUpdate) => {
    setGroupModalVisible(false);
    setActiveGroupData(null);
    if (shouldUpdate) {
      fetchUserGroups();
      fetchCustomRoles();
    }
  };

  const onPageChange = (page, limit) => {
    setCurrentPage(page - 1);
    setPerPage(limit);
  };

  useEffect(() => {
    apiUserManagement.listAccounts().then((res) => {
      if (res.length > 0) {
        const result = res.reduce((acc, item) => {
          acc[item.id] = item.account_name;
          return acc;
        }, {});
        setAccounts(result || {});
      }
    });
  }, []);

  // Integration labels for the Roles cell's integration-scoped custom-role
  // badges, "name (type)" — same convention AllUsers.jsx uses and the
  // Integrations tab's own picker already shows. No built-in role is
  // integration-scoped, so unlike the accounts fetch this is only useful once
  // canReadCustomRoles() is true — gated the same as fetchCustomRoles below.
  useEffect(() => {
    if (!canReadCustomRoles()) return;
    apiIntegrations.listIntegrations({ limit: 1000 }).then((res) => {
      const rows = res?.data?.data?.integrations_list?.rows;
      if (!Array.isArray(rows)) return;
      setIntegrationLabels(
        rows.reduce((acc, i) => {
          acc[i.id] = i.type ? `${i.name || i.id} (${i.type})` : i.name || i.id;
          return acc;
        }, {})
      );
      setIntegrationTypes(
        rows.reduce((acc, i) => {
          acc[i.id] = (i.type ?? '').toLowerCase();
          return acc;
        }, {})
      );
    });
  }, []);

  // Gated on canReadCustomRoles: customroles_list 403s for a plain
  // usergroups:Read holder and 400s tenant-wide when CUSTOM_ROLES is off, and
  // this column is an enrichment — it must not turn either into an error for a
  // page that otherwise works. Failure leaves the built-in roles rendering.
  // Re-run after any group write, not just on mount: the custom-role column is
  // derived from each role's `group_ids`, which the group modal changes via the
  // role-side replace-all assignment API. See the same fix in AllUsers.
  const fetchCustomRoles = useCallback(() => {
    if (!canReadCustomRoles()) {
      return;
    }
    listCustomRoles()
      .then((roles) => setCustomRoles(roles ?? []))
      .catch((err) => {
        console.error('Failed to load custom roles for the groups list:', err);
      });
    getPermissionCatalog()
      .then((res) => {
        setSystemRoles(res?.systemRoles ?? []);
        setCatalog(res?.catalog ?? []);
      })
      .catch((err) => {
        console.error('Failed to load the permission catalog for the groups list:', err);
      });
  }, []);

  // Built-in system role key → its "<module>:<class>" grant set.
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

  useEffect(() => {
    fetchCustomRoles();
  }, [fetchCustomRoles]);

  useEffect(() => {
    fetchUserGroups();
  }, [currentPage, perPage, searchName]);

  const fetchUserGroups = () => {
    if (groupNames == null) {
      return;
    }
    const data = {
      offset: currentPage * perPage,
      limit: perPage,
      nameSearch: groupNames.length ? groupNames : searchName,
    };
    setLoading(true);
    setUserGroupList([]);
    setTotalCount(0);
    apiUserManagement
      .listUserGroups(data)
      .then((response) => {
        let userGroupRows = [];
        let groupFdqn = [];
        for (let item of response.data?.usergroups_list?.rows ?? []) {
          item.group_roles = safeJSONParse(item?.group_roles) || [];
          groupFdqn.push(item.id + '|' + item.name);
          userGroupRows.push([
            {
              component: <Text value={item.name} />,
              drilldownQuery: {
                group_name: item?.name,
                group_id: item?.id,
                group_roles: item.group_roles,
              },
            },
            {
              component: <Text value={item.member_count} />,
            },
            {
              component: <Text value={item.description} />,
            },
            {
              component: <Text value={item?.owner_display_name} />,
            },
            {
              component: (
                <Text value={item.group_roles.map((r) => r.role).join(', ')} sx={{ maxWidth: ds.space.mul(0, 100), overflowWrap: 'normal' }} />
              ),
            },
            // Permissions placeholder — filled in by the enrichment effect below
            // (ug[5]) once systemRolePermsByKey/customRolesByGroup resolve.
            { component: <Text value='-' /> },
            { component: <Datetime value={item?.created_at} baseDate={new Date()} /> },
            {
              component: (
                <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'flex-end' }}>
                  {canManage('usergroups', 'Write') ? (
                    <DsButton
                      tone='ghost'
                      composition='icon-only'
                      size='sm'
                      icon={<SafeIcon src={EditIcon} alt='edit' width={16} height={16} />}
                      aria-label='Edit group'
                      onClick={(e) => {
                        handleEditGroupModal(e, item);
                      }}
                    />
                  ) : (
                    <></>
                  )}
                </Box>
              ),
            },
          ]);
        }
        setGroupFdqn(groupFdqn);
        setUserGroupList(userGroupRows);
        setTotalCount(response.data?.usergroups_aggregate?.rows?.[0]?.count ?? 0);
      })
      .finally(() => {
        setLoading(false);
      });
  };

  // group id → the custom roles bound to it. A role reaches a group either
  // tenant-globally (`group_ids`), bound to specific accounts
  // (`group_account_assignments`), or bound to specific integration entries
  // (`group_integration_assignments`); all three are shown, the latter two
  // named with their account/integration so they aren't confused with a
  // tenant-wide grant of the same role.
  const customRolesByGroup = useMemo(() => {
    const map = new Map();
    const add = (groupId, entry) => {
      if (!groupId) return;
      if (!map.has(groupId)) map.set(groupId, []);
      map.get(groupId).push(entry);
    };
    for (const role of customRoles) {
      for (const groupId of role.group_ids ?? []) {
        add(groupId, { roleId: role.id, name: role.name, accountId: null, integrationId: null });
      }
      for (const binding of role.group_account_assignments ?? []) {
        add(binding.principal_id, { roleId: role.id, name: role.name, accountId: binding.entity_id, integrationId: null });
      }
      for (const binding of role.group_integration_assignments ?? []) {
        add(binding.principal_id, { roleId: role.id, name: role.name, accountId: null, integrationId: binding.entity_id });
      }
    }
    return map;
  }, [customRoles]);

  useEffect(() => {
    // Only the group rows are required. `accounts` is a name lookup with an id
    // fallback below, so waiting on it would hide every role from a tenant with
    // no cloud account — including the custom ones, which need no account.
    if (!groupFdqn.length) {
      return;
    }
    const updatedUserGroupList = userGroupList.map((ug) => {
      if (!ug[0].drilldownQuery?.group_roles) {
        return ug;
      }
      const groupId = ug[0]?.drilldownQuery?.group_id;
      const groupRoles = ug[0].drilldownQuery.group_roles;
      const namespacePermission = groupRoles.filter((np) => np.entity_type === 'k8s_namespace');
      const accountPermission = groupRoles.filter((np) => np.entity_type === 'account');
      const tenantPermission = groupRoles.filter((np) => np.entity_type === 'tenant');
      const namespaceAccountMap = namespacePermission.map((item) => {
        const [id, value] = item.entity_id.split(':');
        return {
          ...item,
          entity_name: accounts[id] || id,
          entity_namespace: value,
        };
      });
      // Built-in roles, one chip per distinct role — account/namespace-scoped
      // roles grouped so a role bound to several accounts (or account/
      // namespace pairs) renders once with a "+N" badge instead of being
      // repeated per scope. Same shape as AllUsers.jsx's Role cell.
      const builtinTenantRole = tenantPermission[0] ? builtInRoleLabel(tenantPermission[0].role, snakeToTitleCase(tenantPermission[0].role)) : '';
      const groupByRole = (items, accountNameFor) => {
        const byRole = new Map();
        for (const item of items) {
          if (!byRole.has(item.role)) byRole.set(item.role, { label: builtInRoleLabel(item.role, snakeToTitleCase(item.role)), accountNames: [] });
          byRole.get(item.role).accountNames.push(accountNameFor(item));
        }
        return [...byRole.values()];
      };
      const builtinAccountRoles = groupByRole(accountPermission, (p) => accounts[p.entity_id] || p.entity_id);
      const builtinNamespaceRoles = groupByRole(namespaceAccountMap, (item) => `${item.entity_name} / ${item.entity_namespace}`);
      // Custom roles, one chip per role — tenant-global (accountNames: null)
      // or account-scoped (accountNames: the bound accounts), same grouping
      // idea as the built-in roles above. Integration-scoped bindings are
      // handled in their own pass below: merging them in here would let a
      // tenant-global binding for the role wrongly null out an unrelated
      // integration-scoped one's badge (or vice versa), since this pass keys
      // purely on accountId being falsy to mean "tenant-global".
      const customRoleEntries = (() => {
        const byRole = new Map();
        for (const h of customRolesByGroup.get(groupId) ?? []) {
          if (h.integrationId) continue;
          if (!byRole.has(h.roleId)) {
            byRole.set(h.roleId, { name: h.name, accountNames: h.accountId ? [accounts[h.accountId] || h.accountId] : null });
          } else {
            const entry = byRole.get(h.roleId);
            if (!h.accountId) {
              entry.accountNames = null;
            } else if (entry.accountNames) {
              entry.accountNames.push(accounts[h.accountId] || h.accountId);
            }
          }
        }
        const byIntegrationRole = new Map();
        for (const h of customRolesByGroup.get(groupId) ?? []) {
          if (!h.integrationId) continue;
          if (!byIntegrationRole.has(h.roleId)) byIntegrationRole.set(h.roleId, { name: h.name, accountNames: [] });
          byIntegrationRole.get(h.roleId).accountNames.push(integrationLabels[h.integrationId] || h.integrationId);
        }
        return [...byRole.values(), ...byIntegrationRole.values()];
      })();
      const visibleCustomRoleEntries = customRoleEntries.slice(0, MAX_VISIBLE_CUSTOM_ROLES);
      const hiddenCustomRoleEntries = customRoleEntries.slice(MAX_VISIBLE_CUSTOM_ROLES);
      const hasAnyRole = !!builtinTenantRole || builtinAccountRoles.length > 0 || builtinNamespaceRoles.length > 0 || customRoleEntries.length > 0;
      // Every grant the group holds, bucketed by which role granted it —
      // built-in roles keyed by role type, custom roles merged into one
      // "Custom Roles" bucket. An integration-scoped binding only counts its
      // integrations.<type> grants (canManageIntegrationProvider only honors
      // those tenant-wide or integration-scoped) — any other module does
      // nothing once bound to one entry.
      const { roleEntries: permissionsRoleEntries, unionSize: permissionsUnionSize } = (() => {
        const tracker = createRoleGrantTracker();
        for (const p of tenantPermission) {
          const roleLabel = builtInRoleLabel(p.role, snakeToTitleCase(p.role));
          for (const key of systemRolePermsByKey.get(p.role) ?? []) {
            const [module, cls] = key.split(':');
            tracker.addBuiltInGrant(p.role, roleLabel, module, cls, 'tenant');
          }
        }
        for (const p of accountPermission) {
          const scope = { id: p.entity_id, label: accounts[p.entity_id] || p.entity_id };
          const roleLabel = builtInRoleLabel(p.role, snakeToTitleCase(p.role));
          for (const key of systemRolePermsByKey.get(p.role) ?? []) {
            const [module, cls] = key.split(':');
            tracker.addBuiltInGrant(p.role, roleLabel, module, cls, scope);
          }
        }
        for (const p of namespaceAccountMap) {
          const scope = { id: p.entity_id, label: `${p.entity_name} / ${p.entity_namespace}` };
          const roleLabel = builtInRoleLabel(p.role, snakeToTitleCase(p.role));
          for (const key of systemRolePermsByKey.get(p.role) ?? []) {
            const [module, cls] = key.split(':');
            tracker.addBuiltInGrant(p.role, roleLabel, module, cls, scope);
          }
        }
        for (const entry of customRolesByGroup.get(groupId) ?? []) {
          const role = customRoles.find((r) => r.id === entry.roleId);
          const scope = entry.integrationId
            ? { id: entry.integrationId, label: integrationLabels[entry.integrationId] || entry.integrationId }
            : entry.accountId
            ? { id: entry.accountId, label: accounts[entry.accountId] || entry.accountId }
            : 'tenant';
          // An integration-scoped binding ties the role to one entry of one
          // TYPE — the role's grants for a DIFFERENT integration type (e.g.
          // PostgreSQL, from the same role that also grants Datadog) don't
          // apply to this entry, so they're excluded too, not just non-
          // integration modules.
          const entryModule = entry.integrationId ? `${PROVIDER_GRANT_MODULE_PREFIX}${integrationTypes[entry.integrationId] ?? ''}` : null;
          for (const p of role?.permissions ?? []) {
            if (entry.integrationId && p.module !== entryModule) continue;
            // An account-bound assignment can't confer an integrations.<type> grant either.
            if (entry.accountId && p.module.startsWith('integrations.')) continue;
            tracker.addCustomGrant(p.module, p.class, scope);
          }
        }
        return { roleEntries: tracker.getRoleEntries(), unionSize: tracker.getUnionSize() };
      })();
      ug[4] = {
        component: (
          // Every role gets its own line — a shared row read the built-in
          // and custom roles as one mixed list rather than separate grants.
          // Same layout as AllUsers.jsx's Role cell. Effective permissions are
          // a separate column (ug[5], below) rather than nested here.
          <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-start', gap: ds.space[1] }}>
            {builtinTenantRole && <RoleChip label={builtinTenantRole} tone='info' testId={`group-builtin-role-${groupId}`} />}
            {builtinAccountRoles.map((r, index) => (
              <RoleChip
                key={`builtin-account-${index}`}
                label={r.label}
                tone='info'
                accountNames={r.accountNames}
                testId={`group-builtin-account-role-${groupId}-${index}`}
              />
            ))}
            {builtinNamespaceRoles.map((r, index) => (
              <RoleChip
                key={`builtin-namespace-${index}`}
                label={r.label}
                tone='info'
                accountNames={r.accountNames}
                testId={`group-builtin-namespace-role-${groupId}-${index}`}
              />
            ))}
            {visibleCustomRoleEntries.map((entry, index) => (
              <RoleChip
                key={`custom-${index}`}
                label={entry.name}
                tone='neutral'
                accountNames={entry.accountNames}
                testId={`group-custom-role-${groupId}-${index}`}
              />
            ))}
            {hiddenCustomRoleEntries.length > 0 && (
              <Tooltip
                title={
                  <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1], p: ds.space[1], maxHeight: 240, overflowY: 'auto' }}>
                    {hiddenCustomRoleEntries.map((entry, index) => (
                      <Box component='span' key={`hidden-${index}`} sx={{ wordBreak: 'break-all' }}>
                        {entry.accountNames?.length ? `${entry.name} (${entry.accountNames.join(', ')})` : entry.name}
                      </Box>
                    ))}
                  </Box>
                }
                arrow
              >
                <span data-testid={`group-custom-roles-overflow-${groupId}`}>
                  <Chip variant='count' size='xs' tone='neutral'>
                    +{hiddenCustomRoleEntries.length} more
                  </Chip>
                </span>
              </Tooltip>
            )}
            {!hasAnyRole && <Text value='-' />}
          </Box>
        ),
      };
      ug[5] = {
        component: (
          <GroupPermissionsCell
            groupId={groupId}
            groupName={ug[0]?.drilldownQuery?.group_name}
            roleEntries={permissionsRoleEntries}
            unionSize={permissionsUnionSize}
            catalog={catalog}
            systemRoles={systemRoles}
          />
        ),
      };
      return ug;
    });

    setUserGroupList(updatedUserGroupList);
  }, [accounts, integrationLabels, integrationTypes, groupFdqn, customRolesByGroup, customRoles, systemRolePermsByKey, catalog, systemRoles]);

  const userGroupTableHeaders = [
    { name: 'Group Name', width: '15%' },
    { name: 'Total Members', width: '10%' },
    { name: 'Description', width: '15%' },
    { name: 'Owner', width: '15%' },
    { name: 'Roles', width: '20%' },
    {
      name: 'Permissions',
      width: '15%',
      info: 'The union of every permission grant the group holds across all of its assigned roles — built-in and custom.',
    },
    { name: 'Created At', width: '8%' },
    { name: '', width: '2%' },
  ];
  const isDrilldown = !!groupNames?.length;

  return (
    <>
      <GroupModal
        open={groupModalVisible}
        handleClose={handleGroupModalClose}
        groupData={activeGroupData}
        handleSnackBarData={(data) => {
          if (data.severity === 'success') {
            snackbar.success(data.message);
          } else {
            snackbar.error(data.message);
          }
        }}
      />
      <ListingLayout id='box-user-groups'>
        {!isDrilldown && (
          <ListingLayout.Toolbar
            actions={
              <>
                <RefreshButton id='user-groups-refresh' size='md' onRefresh={fetchUserGroups} loading={loading} />
                {canManage('usergroups', 'Write') ? (
                  <DsButton id='new-user-group' tone='primary' size='md' onClick={handleAddGroupModal}>
                    Add User Group
                  </DsButton>
                ) : undefined}
              </>
            }
          >
            <CustomSearch
              id='user-groups-search'
              value={groupNameInput}
              onChange={(next) => {
                setGroupNameInput((prev) => {
                  if (prev.trim() !== '' && next.trim() === '') {
                    setSearchName('');
                    setCurrentPage(0);
                  }
                  return next;
                });
              }}
              onEnterPress={() => {
                setSearchName(groupNameInput);
                setCurrentPage(0);
              }}
              onClear={() => {
                setGroupNameInput('');
                setSearchName('');
                setCurrentPage(0);
              }}
              label='Enter Name'
            />
          </ListingLayout.Toolbar>
        )}
        <ListingLayout.Body>
          <CustomTable
            checkForTabsWithData={function () {
              return;
            }}
            headers={userGroupTableHeaders}
            tableData={userGroupList}
            rowsPerPage={perPage}
            totalRows={totalCount}
            onPageChange={onPageChange}
            stickyColumnIndex='8'
            expandable={{
              tabs: [
                {
                  text: 'Users',
                  value: 0,
                  key: 'users',
                  componentFn: (option, query, _row) => {
                    return (
                      <UserGroupUsers
                        groupId={query?.group_id}
                        onUserUpdate={() => {
                          fetchUserGroups();
                          if (onUserUpdate) {
                            onUserUpdate();
                          }
                        }}
                      />
                    );
                  },
                },
              ],
            }}
            loading={loading}
            pageNumber={currentPage + 1}
          />
        </ListingLayout.Body>
      </ListingLayout>
    </>
  );
}
export default UserGroup;

UserGroup.propTypes = {
  groupNames: PropTypes.array,
  onUserUpdate: PropTypes.func,
};
