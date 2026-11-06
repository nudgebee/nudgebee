import React, { useCallback, useEffect, useMemo, useState } from 'react';
import PropTypes from 'prop-types';
import { Box } from '@mui/material';
import { EditIcon } from '@assets';
import { TourLauncher } from '@components/common/tour';
import apiUserManagement from '@api1/user';
import { useSession } from 'next-auth/react';
import { canManage, isTenantWideRole, hasPermission, canReadCustomRoles } from '@lib/auth';
import useAdminAction from './useAdminAction';
import { listCustomRoles, getPermissionCatalog } from '@api1/roles';
import UserModal from './modal/UserModal';
import { Label } from '@ui/Label';
import Chip from '@ui/Chip';
import Tooltip from '@ui/Tooltip';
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
import EffectivePermissionsList, { groupEffectivePermissions } from './EffectivePermissionsList';
import IntegrationProfiles from './IntegrationProfiles';
import { toast as snackbar } from '@ui/Toast';
import { safeJSONParse } from 'src/utils/common';
import { ds } from 'src/utils/colors';
import { formatModuleName } from '@shared/settings/PermissionMatrix';

// The Role cell: the built-in role on the first line, any directly-assigned
// custom roles under it. Custom roles were previously only visible by opening
// the Edit User modal, so the list read as "this user has one role" when they
// could hold several.
//
// Hovering shows the union of every grant the user holds (built-in role +
// custom roles), as "<module>:<class>" keys — the same vocabulary the gateway
// enforces — so a support/debugging session can read a user's effective access
// without reconstructing it from the role list by hand.
function UserRoleCell({ user, customRoleNames, effectivePermissions }) {
  const builtIn = user?.user_roles?.[0]?.role_display_name || user?.user_roles?.[0]?.role || '-';
  const content = !customRoleNames.length ? (
    <Text value={builtIn} />
  ) : (
    <Box sx={{ display: 'flex', flexDirection: 'column' }}>
      <Text value={builtIn} />
      <Text value={`Custom: ${customRoleNames.join(', ')}`} sx={{ color: ds.gray[600] }} />
    </Box>
  );
  if (!effectivePermissions.length) {
    return content;
  }
  const totalGrants = effectivePermissions.reduce((sum, p) => sum + p.classes.length, 0);
  return (
    <Tooltip
      variant='explainer'
      title={`Effective permissions — ${totalGrants} ${totalGrants === 1 ? 'grant' : 'grants'}`}
      // The list's module names + up to 3 chips + a copy icon need more room
      // than the default auto-width, which can't measure text inside Text/Chip
      // (it only walks JSX children, not the `value` prop) and falls back to
      // 300px. minWidth keeps a short grant list from rendering narrower than
      // the chip row needs; maxWidth caps a long module name.
      tooltipStyle={{ minWidth: '380px', maxWidth: '440px' }}
      desc={
        // stopPropagation: MUI portals the tooltip content to document.body, but
        // React still bubbles the click through the component tree rather than
        // the DOM tree — without this, clicking inside the list (or typing in
        // its search box) also toggled the table row's expand/collapse
        // underneath it. Scrolling is EffectivePermissionsList's own concern.
        <Box onClick={(e) => e.stopPropagation()}>
          <EffectivePermissionsList permissions={effectivePermissions} formatLabel={formatModuleName} />
        </Box>
      }
    >
      {/* Anchor on a span: Tooltip clones its child with a ref, which the cell content doesn't forward. */}
      <Box component='span' sx={{ display: 'inline-flex' }} data-testid={`user-permissions-${user.id}`}>
        {content}
      </Box>
    </Tooltip>
  );
}

UserRoleCell.propTypes = {
  user: PropTypes.object.isRequired,
  customRoleNames: PropTypes.arrayOf(PropTypes.string).isRequired,
  effectivePermissions: PropTypes.arrayOf(
    PropTypes.shape({ module: PropTypes.string.isRequired, classes: PropTypes.arrayOf(PropTypes.string).isRequired })
  ).isRequired,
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
  // Built-in roles' derived grant sets, for the Role cell's effective-permissions
  // tooltip. Loaded alongside customRoles, same gate (canReadCustomRoles) — the
  // catalog endpoint requires the same permission.
  const [systemRoles, setSystemRoles] = useState([]);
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
    // Built-in roles' grant sets, for the Role cell's effective-permissions
    // tooltip (see UserRoleCell). getPermissionCatalog is gated the same way as
    // listCustomRoles (customroles:Read/tenant admin), so it's fetched here too.
    getPermissionCatalog()
      .then((res) => setSystemRoles(res?.systemRoles ?? []))
      .catch((err) => {
        console.error('Failed to load the permission catalog for the users list:', err);
      });
  }, []);

  useEffect(() => {
    fetchCustomRoles();
  }, [fetchCustomRoles]);

  // user id → names of the custom roles assigned directly to them. Group-derived
  // custom roles are deliberately NOT folded in: they belong to the group and
  // are shown on the Groups tab, and merging them here would read as a direct
  // assignment that the Edit User modal doesn't show.
  const customRoleNamesByUser = useMemo(() => {
    const map = new Map();
    for (const role of customRoles) {
      for (const userId of role.user_ids ?? []) {
        if (!map.has(userId)) map.set(userId, []);
        map.get(userId).push(role.name);
      }
    }
    return map;
  }, [customRoles]);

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

  // user id → the union of every grant they hold: their built-in role's derived
  // grants plus every directly-assigned custom role's grants. Shown on hover in
  // the Role cell so an admin can read a user's effective access without
  // reconstructing it from the role list by hand.
  const effectivePermissionsByUser = useMemo(() => {
    // Pre-build user id → their custom-role grants first, rather than scanning
    // every role for every user (O(users × roles) got noticeably slow once
    // both lists grew).
    const customGrantsByUserId = new Map();
    for (const role of customRoles) {
      const perms = (role.permissions ?? []).map((p) => `${p.module}:${p.class}`);
      for (const userId of role.user_ids ?? []) {
        if (!customGrantsByUserId.has(userId)) customGrantsByUserId.set(userId, []);
        customGrantsByUserId.get(userId).push(...perms);
      }
    }
    const map = new Map();
    for (const user of users) {
      const grants = new Set(systemRolePermsByKey.get(user.user_roles?.[0]?.role) ?? []);
      for (const g of customGrantsByUserId.get(user.id) ?? []) grants.add(g);
      map.set(user.id, groupEffectivePermissions(grants));
    }
    return map;
  }, [users, customRoles, systemRolePermsByKey]);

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
              customRoleNames={customRoleNamesByUser.get(user.id) ?? []}
              effectivePermissions={effectivePermissionsByUser.get(user.id) ?? []}
            />
          ),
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
                  true and flash an Edit button on the user's own row. */}
              {canManage('users', 'Write') && currentUser?.user?.email && currentUser.user.email !== user.username ? (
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
    [users, customRoleNamesByUser, effectivePermissionsByUser, currentUser]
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
            canManage('users', 'Write') ? (
              <Box sx={{ display: 'flex', alignItems: 'center', gap: 1 }}>
                <TourLauncher tourId='create-user' label='How to add a user' />
                <DsButton id='new-user' tone='primary' size='md' onClick={() => setAddUserModalVisible(true)}>
                  Add New User
                </DsButton>
              </Box>
            ) : undefined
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
            stickyColumnIndex='7'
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
