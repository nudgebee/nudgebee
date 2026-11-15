import React, { useEffect, useState, useMemo, useRef } from 'react';
import { Box, Typography } from '@mui/material';
import { useForm } from 'react-hook-form';
import { useRouter } from 'next/router';
import PropTypes from 'prop-types';
import apiUserManagement from '@api1/user';
import { listCustomRoles, updateRoleUserAssignments, updateRoleUserAccountAssignments } from '@api1/roles';
import { isCustomRolesEnabled, isTenantAdmin } from '@lib/auth';
import { textValidation, emailValidation } from '@lib/validation';
import { Modal } from '@ui/Modal';
import { Button } from '@ui/Button';
import { Input } from '@ui/Input';
import { Select } from '@ui/Select';
import { ds } from 'src/utils/colors';
import { toast as snackbar } from '@ui/Toast';
import { Card } from '@ui/Card';
import { ToggleGroup } from '@ui/ToggleGroup';
import Tabs from '@shared/navigation/Tabs';
import CustomTable from '@shared/tables/CustomTable';
import Text from '@shared/format/Text';
import SafeIcon from '@shared/icons/SafeIcon';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import { DeleteIconRed as DeleteIcon } from '@assets';
import IntegrationProfiles from '../IntegrationProfiles';
import { builtInRoleLabel } from '@lib/systemRoleGrants';

const renderAccountGroupIcon = (provider) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />;

// Built-in account-scoped roles — mirrors GroupModal's ACCOUNT_ROLE_OPTIONS.
// Backed by the same user_roles table (entity_type='account') the group path
// already uses, via the userroles_upsert_account_user action. Labels come from
// SYSTEM_ROLE_LABELS (#43867) so this dropdown reads the same name the Roles
// page and Users/Groups listings show for the same role.
const ACCOUNT_ROLE_OPTIONS = [
  { label: builtInRoleLabel('account_admin', 'Admin'), value: 'account_admin' },
  { label: builtInRoleLabel('account_admin_readonly', 'ReadOnly Admin'), value: 'account_admin_readonly' },
];
const ACCOUNT_BUILTIN_ROLES = new Set(ACCOUNT_ROLE_OPTIONS.map((o) => o.value));
const isBuiltinAccountRole = (role) => ACCOUNT_BUILTIN_ROLES.has(role);

const ACCESS_TABS = {
  tabOptions: [
    { value: 'tenant', text: 'Tenant' },
    { value: 'account', text: 'Account' },
  ],
};

// Mirrors GroupModal's tableWrapperSx: forces the account-roles table to
// respect the modal width rather than triggering MUI TableContainer's own
// horizontal scroll on a long account/role name.
const tableWrapperSx = {
  width: '100%',
  '& table': { tableLayout: 'fixed', width: '100% !important' },
  '& td, & th': { overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' },
  '& .MuiTableContainer-root': { overflowX: 'hidden' },
};

function CardHeader({ title, description }) {
  return (
    <Box>
      <Typography sx={{ fontSize: ds.text.title, fontWeight: ds.weight.semibold, color: ds.gray[700] }}>{title}</Typography>
      {description && <Typography sx={{ fontSize: ds.text.small, color: ds.gray[500], mt: ds.space[0] }}>{description}</Typography>}
    </Box>
  );
}

const STATUS_OPTIONS = [
  { value: 'active', label: 'Active', dotColor: ds.green[600], helper: 'User can sign in and access the tenant.' },
  {
    value: 'inactive',
    label: 'Inactive',
    dotColor: ds.gray[400],
    helper: 'Invited or created, but has not signed in yet. Signing in makes the user Active; use Suspended to block sign-in.',
  },
  { value: 'suspended', label: 'Suspended', dotColor: ds.red[600], helper: 'Sign-in blocked. Active sessions revoked immediately.' },
];

const STATUS_TOGGLE_OPTIONS = STATUS_OPTIONS.map((opt) => ({
  value: opt.value,
  label: opt.label,
  icon: (
    <Box
      component='span'
      sx={{ width: ds.space.mul(0, 3), height: ds.space.mul(0, 3), borderRadius: 'var(--ds-radius-pill)', background: opt.dotColor, flexShrink: 0 }}
    />
  ),
}));

function UserModal({ open, handleClose, handleSnackBarData, mode, userData = null }) {
  const { reset, handleSubmit } = useForm();
  const router = useRouter();
  const currentFragment = useMemo(() => {
    const hash = router.asPath.split('#')[1];
    return hash || 'access-users';
  }, [router.asPath]);

  const [validationError, setValidationError] = useState({});
  const [emailValidationError, setEmailValidationError] = useState('');
  const [loading, setLoading] = useState(false);
  const [emailValue, setEmailValue] = useState('');
  const [lastNameValue, setLastNameValue] = useState('');
  const [firstNameValue, setFirstNameValue] = useState('');
  const [userList, setUserList] = useState([]);
  const [rolesList, setRolesList] = useState([]);
  const [userRole, setUserRole] = useState('');
  // Dynamic-RBAC custom roles: full role objects (with user_ids) for the diff,
  // and the ids currently picked in the multi-select.
  const [customRolesList, setCustomRolesList] = useState([]);
  const [selectedCustomRoles, setSelectedCustomRoles] = useState([]);
  // Account-scoped role assignment ("Role R on Account A for this user") —
  // the Access card's Account tab. A row's roleId is either a built-in
  // account role string (ACCOUNT_ROLE_OPTIONS) or a custom role id.
  const [accessTab, setAccessTab] = useState('tenant');
  const [accounts, setAccounts] = useState([]);
  const [accountOptions, setAccountOptions] = useState([]);
  const [selectedAccounts, setSelectedAccounts] = useState([]);
  const [selectedAccountRole, setSelectedAccountRole] = useState('');
  const [showSelectedAccounts, setShowSelectedAccounts] = useState([]);
  const [groupList, setGroupList] = useState([]);
  const [userGroups, setUserGroups] = useState([]);
  const [userStatus, setUserStatus] = useState('active');
  // Lets submitForm flush the Integration Profiles section's staged map/unmap edits
  // as part of Save changes (the child stages them until then).
  const integrationProfilesRef = useRef(null);

  const isAddMode = mode === 'add';
  const isEditMode = mode === 'edit';

  const resetForm = () => {
    setFirstNameValue('');
    setLastNameValue('');
    setEmailValue('');
    setUserRole('');
    setSelectedCustomRoles([]);
    setAccessTab('tenant');
    setSelectedAccounts([]);
    setSelectedAccountRole('');
    setShowSelectedAccounts([]);
    setUserGroups([]);
    setUserStatus('active');
    setValidationError({});
    setEmailValidationError('');
  };

  useEffect(() => {
    if (open) {
      apiUserManagement.getAllRoles().then((res) => {
        setRolesList(res || []);
      });
      // Custom roles are tenant_admin-only; a non-admin caller gets an empty
      // list and the picker stays hidden. Skipped outright while the tenant's
      // CUSTOM_ROLES feature is off — the service refuses the call then, and the
      // modal must look exactly as it did before dynamic RBAC.
      if (isCustomRolesEnabled()) {
        listCustomRoles()
          .then((roles) => {
            setCustomRolesList(roles ?? []);
            if (isEditMode && userData?.id) {
              setSelectedCustomRoles((roles ?? []).filter((r) => (r.user_ids ?? []).includes(userData.id)).map((r) => r.id));
            }
          })
          .catch(() => setCustomRolesList([]));
      }
      apiUserManagement.listUserGroups().then((res) => {
        if (res?.data?.usergroups_list?.rows?.length > 0) {
          setGroupList([...res.data.usergroups_list.rows]);
        }
        if (isEditMode && userData?.user_groups?.length > 0) {
          // Match the user's groups against the full group list and store just
          // the IDs — Select expects value as string[].
          const rows = res?.data?.usergroups_list?.rows ?? [];
          const selectedIds = userData.user_groups.map((ug) => rows.find((r) => r?.name === ug?.name)?.id).filter((id) => Boolean(id));
          setUserGroups(selectedIds);
        }
      });
    }
  }, [open, isEditMode, isAddMode, userData]);

  // Accounts for the Access card's Account tab, fetched once per open
  // (accounts/showSelectedAccounts are reset on close — see handleModalClose).
  // Not gated on isCustomRolesEnabled: built-in account roles use this tab too.
  useEffect(() => {
    if (open && accounts.length === 0) {
      apiUserManagement.listAccounts().then((res) => {
        // listAccounts catches internally and resolves with the Error object
        // on failure rather than rejecting, so a .catch() here would never
        // fire — this is the actual failure branch.
        if (!Array.isArray(res)) {
          console.error('Failed to load accounts for the Account tab:', res);
          handleSnackBarData({ message: 'Failed to load accounts', severity: 'error' });
          return;
        }
        setAccounts(res);
        setAccountOptions(
          res.map((a) => ({ label: a.account_name, value: a.id, cloud_provider: a.cloud_provider, group: a.cloud_provider || 'Other' }))
        );
      });
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open]);

  // Hydrates the Account tab's table from this user's existing account-scoped
  // bindings — built-in (userData.user_account_roles, from the users-list
  // query) and custom (customRolesList's user_account_assignments) — once
  // both the role list and the account list have resolved. Re-runs whenever
  // customRolesList/accounts get a fresh reference (i.e. once per open — both
  // are reset on close), so it never clobbers an edit made later in the same
  // session. Skips a custom role already picked tenant-wide
  // (selectedCustomRoles) — the backend drops that scoped row on save anyway
  // (see applyCustomRoleAssignments), so showing it here would be a stale,
  // about-to-vanish row.
  useEffect(() => {
    if (!open || !isEditMode || !userData?.id || accounts.length === 0) return;
    const builtinRows = (userData.user_account_roles ?? []).map((r) => ({
      roleId: r.role,
      roleName: ACCOUNT_ROLE_OPTIONS.find((o) => o.value === r.role)?.label || r.role_display_name || r.role,
      accountId: r.entity_id,
      accountName: accounts.find((acc) => acc.id === r.entity_id)?.account_name || r.entity_id,
    }));
    const customRows = customRolesList
      .filter((r) => !selectedCustomRoles.includes(r.id))
      .flatMap((r) =>
        (r.user_account_assignments ?? [])
          .filter((a) => a.principal_id === userData.id)
          .map((a) => ({
            roleId: r.id,
            roleName: r.name,
            accountId: a.entity_id,
            accountName: accounts.find((acc) => acc.id === a.entity_id)?.account_name || a.entity_id,
          }))
      );
    setShowSelectedAccounts([...builtinRows, ...customRows]);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [customRolesList, accounts, isEditMode, userData?.id, open]);

  // If a custom role becomes tenant-wide (picked on the Tenant tab) while the
  // Account tab already has a pending scoped row for it — whether from
  // hydration above or an edit made earlier in this session — drop that row
  // rather than let it sit there and get silently dropped on save with no
  // visible explanation.
  useEffect(() => {
    setShowSelectedAccounts((prev) => prev.filter((row) => !selectedCustomRoles.includes(row.roleId)));
  }, [selectedCustomRoles]);

  useEffect(() => {
    if (open && isAddMode) {
      setLoading(true);
      const data = {
        query: {},
        options: { select: ['username', 'id'], page: 1, paginate: 100 },
        isCountOnly: false,
      };
      apiUserManagement.listUsers(data).then((res) => {
        setUserList(res.data);
        setLoading(false);
      });
    }
  }, [open, isAddMode]);

  useEffect(() => {
    if (open && isEditMode && userData) {
      setEmailValue(userData?.username || '');
      const role = userData?.user_roles?.[0]?.role;
      const status = userData?.status;
      setUserStatus(status || 'active');
      setUserRole(role || '');
      const nameParts = userData?.display_name?.split(' ') || [];
      if (nameParts.length > 0) {
        setFirstNameValue(nameParts[0] || '');
        setLastNameValue(nameParts.slice(1).join(' ') || '');
      }
    } else if (open && isAddMode) {
      resetForm();
    }
  }, [open, isEditMode, isAddMode, userData]);

  const handleGroupChange = (next) => {
    setUserGroups(next);
  };

  // Adds the selected accounts × role to the Account tab's table. One
  // BUILT-IN role per account — adding one REPLACES an existing built-in row
  // for that account rather than stacking a second one, mirroring the group
  // modal. Custom roles match on the exact role, so several can coexist
  // alongside each other and alongside the built-in row.
  function handleAccountRoleAdd() {
    if (!selectedAccounts.length || !selectedAccountRole) return;
    const builtin = isBuiltinAccountRole(selectedAccountRole);
    const option = builtin
      ? ACCOUNT_ROLE_OPTIONS.find((r) => r.value === selectedAccountRole)
      : customRolesList.find((r) => r.id === selectedAccountRole);
    if (!option) return;
    const roleName = builtin ? option.label : option.name;

    const alreadyExactCount = selectedAccounts.filter((accountId) =>
      showSelectedAccounts.some((row) => row.accountId === accountId && row.roleId === selectedAccountRole)
    ).length;
    if (alreadyExactCount === selectedAccounts.length) {
      handleSnackBarData({ message: 'Selected account(s) already have this role assigned.', severity: 'warning' });
      return;
    }
    const replacedCount = builtin
      ? selectedAccounts.filter((accountId) =>
          showSelectedAccounts.some((row) => row.accountId === accountId && isBuiltinAccountRole(row.roleId) && row.roleId !== selectedAccountRole)
        ).length
      : 0;

    setShowSelectedAccounts((prev) => {
      let next = prev;
      for (const accountId of selectedAccounts) {
        const accountName = accounts.find((a) => a.id === accountId)?.account_name || accountId;
        const existingIdx = builtin
          ? next.findIndex((row) => row.accountId === accountId && isBuiltinAccountRole(row.roleId))
          : next.findIndex((row) => row.accountId === accountId && row.roleId === selectedAccountRole);
        if (existingIdx !== -1 && next[existingIdx].roleId === selectedAccountRole) continue; // same role already set
        const newRow = { roleId: selectedAccountRole, roleName, accountId, accountName };
        next = existingIdx !== -1 ? next.map((row, i) => (i === existingIdx ? newRow : row)) : [...next, newRow];
      }
      return next;
    });

    if (replacedCount > 0) {
      handleSnackBarData({ message: `Replaced the existing role for ${replacedCount} account${replacedCount > 1 ? 's' : ''}.`, severity: 'info' });
    } else if (alreadyExactCount > 0) {
      handleSnackBarData({ message: 'Some accounts already had this role and were skipped.', severity: 'warning' });
    }
    setSelectedAccounts([]);
    setSelectedAccountRole('');
  }

  function handleAccountRoleDelete(accountId, roleId) {
    setShowSelectedAccounts((prev) => prev.filter((row) => !(row.accountId === accountId && row.roleId === roleId)));
  }

  const handleKeyDown = (event) => {
    if (event.key === 'Enter') {
      event.preventDefault();
      if (isFormValid()) {
        document.getElementById('user-modal-submit-button')?.click();
      }
    }
  };

  const isFormValid = () => {
    const baseValid = !!(firstNameValue && lastNameValue && !validationError.firstname && !validationError.lastname);
    if (isAddMode) {
      return !!(baseValid && emailValue && !emailValidationError);
    }
    return !!(baseValid && userStatus);
  };

  const validateForm = () => {
    // Accumulate all field errors into one local object, then commit a single state update at
    // the end. This avoids the "each setValidationError(computed) overwrites the previous one
    // from the same stale snapshot" bug where earlier-validated field errors would silently
    // disappear in the rendered UI.
    let errors = { ...validationError };
    const collectText = (value, field, options) => {
      textValidation(
        value,
        errors,
        (next) => {
          errors = typeof next === 'function' ? next(errors) : next;
        },
        field,
        options
      );
      return errors[field];
    };

    const firstNameError = collectText(firstNameValue.trim(), 'firstname', ['required', 'firstLetterAlpha', 'alphaNumWithSpace']);
    const lastNameError = collectText(lastNameValue.trim(), 'lastname', ['required', 'firstLetterAlpha', 'alphaNumWithSpace']);

    let emailError;
    let statusError;
    if (isAddMode) {
      emailValidation(
        emailValue.toString(),
        (msg) => {
          emailError = msg;
          setEmailValidationError(msg);
        },
        ['required', 'validate']
      );
    } else {
      statusError = collectText(userStatus ?? '', 'status', ['required']);
    }

    setValidationError(errors);

    if (isAddMode) {
      return !!(firstNameValue && lastNameValue && emailValue && !emailError && !firstNameError && !lastNameError);
    }
    return !!(firstNameValue && lastNameValue && userStatus && !firstNameError && !lastNameError && !statusError);
  };

  async function handleGroupChanges() {
    try {
      const addedGroups = getAddedGroups();
      const removedGroups = getRemovedGroups();
      const promises = [];
      for (const groupId of removedGroups) {
        promises.push(
          apiUserManagement.manageGroupUsers({
            group_id: groupId,
            add_usernames: [],
            remove_usernames: [userData?.username],
          })
        );
      }
      for (const groupId of addedGroups) {
        promises.push(
          apiUserManagement.manageGroupUsers({
            group_id: groupId,
            add_usernames: [userData?.username],
            remove_usernames: [],
          })
        );
      }
      if (promises.length > 0) {
        await Promise.all(promises);
      }
      return true;
    } catch {
      handleSnackBarData({ message: 'Failed to edit user', severity: 'error' });
      return false;
    }
  }

  function getAddedGroups() {
    const currentIds = userGroups?.map((g) => g?.value ?? g) || [];
    const initialGroupIds = new Set(userData?.user_groups?.map((u) => u.id) ?? []);
    return currentIds.filter((id) => !initialGroupIds.has(id));
  }

  function getRemovedGroups() {
    const currentIds = userGroups?.map((g) => g?.value ?? g) || [];
    return userData?.user_groups?.map((u) => u.id)?.filter((id) => !currentIds.includes(id)) ?? [];
  }

  // Apply custom-role (dynamic RBAC) assignments for this user. The backend
  // assignment API is role-side replace-all (customroles_update_user_assignments
  // replaces a role's entire user list), so from a per-user modal we
  // read-modify-write only the roles whose membership for THIS user changed,
  // starting from the freshly-loaded snapshot. Returns false (and toasts) on
  // failure so the caller can skip the success path.
  async function applyCustomRoleAssignments(userId) {
    if (!userId) return true;
    try {
      const desired = new Set(selectedCustomRoles);
      const initial = new Set(customRolesList.filter((r) => (r.user_ids ?? []).includes(userId)).map((r) => r.id));
      const changed = customRolesList.filter((r) => desired.has(r.id) !== initial.has(r.id));
      const promises = changed.map((r) => {
        const current = r.user_ids ?? [];
        const nextIds = desired.has(r.id) ? Array.from(new Set([...current, userId])) : current.filter((id) => id !== userId);
        return updateRoleUserAssignments(r.id, nextIds);
      });
      if (promises.length > 0) await Promise.all(promises);
      return true;
    } catch {
      handleSnackBarData({ message: 'Failed to update custom roles', severity: 'error' });
      return false;
    }
  }

  // Apply account-scoped custom-role assignments ("Role R on Account A for
  // this user"). Same read-modify-write shape as applyCustomRoleAssignments:
  // the backend write (customroles_update_user_account_assignments) is
  // role-side replace-all for this user's account set, so only the roles whose
  // account set changed — including ones cleared to empty — get rewritten.
  async function applyAccountRoleAssignments(userId) {
    if (!userId) return true;
    try {
      // A role this save is also granting tenant-wide (see
      // applyCustomRoleAssignments, which runs first) makes any of its
      // account-scoped rows for this user redundant — the backend clears
      // them, and excluding it here keeps this call from immediately
      // re-writing the stale row from showSelectedAccounts over that.
      const tenantWideRoleIds = new Set(selectedCustomRoles);
      const desiredByRole = new Map();
      for (const row of showSelectedAccounts) {
        if (isBuiltinAccountRole(row.roleId) || tenantWideRoleIds.has(row.roleId)) continue;
        const list = desiredByRole.get(row.roleId) ?? [];
        list.push(row.accountId);
        desiredByRole.set(row.roleId, list);
      }
      const initiallyScoped = new Set(
        customRolesList.filter((r) => (r.user_account_assignments ?? []).some((a) => a.principal_id === userId)).map((r) => r.id)
      );
      const roleIds = [...new Set([...desiredByRole.keys(), ...initiallyScoped])];
      if (roleIds.length > 0) {
        await Promise.all(roleIds.map((roleId) => updateRoleUserAccountAssignments(roleId, userId, desiredByRole.get(roleId) ?? [])));
      }
      return true;
    } catch {
      handleSnackBarData({ message: 'Failed to update account-scoped roles', severity: 'error' });
      return false;
    }
  }

  // Apply built-in account-scoped role assignments ("Admin/ReadOnly Admin on
  // Account A for this user"), via userroles_upsert_account_user. Unlike
  // applyAccountRoleAssignments this is a single replace-all for the user's
  // whole account-role set (mirrors the backend: UpsertAccountUserRole
  // deletes every entity_type='account' row for the user, then reinserts from
  // account_roles), so it's always called with the table's current built-in
  // rows — including empty, to persist a removal.
  async function applyAccountBuiltinRoleAssignments(userId) {
    if (!userId) return true;
    try {
      const accountRoles = showSelectedAccounts
        .filter((row) => isBuiltinAccountRole(row.roleId))
        .map((row) => ({ account_id: row.accountId, role: row.roleId }));
      await apiUserManagement.upsertUserAccountRoles({ user_id: userId, account_roles: accountRoles });
      return true;
    } catch {
      handleSnackBarData({ message: 'Failed to update account roles', severity: 'error' });
      return false;
    }
  }

  // Assigning roles — built-in or custom — is privilege administration, and both
  // write paths (users_create / users_update_profile's role sync, and
  // customroles_update_user_assignments) are tenant-admin-only on purpose. A
  // users:Write grant admits everything else in this modal, so show the picker
  // read-only for those callers rather than letting them submit a guaranteed 403.
  const canAssignRoles = isTenantAdmin();
  // A role already picked tenant-wide on the Tenant tab already covers every
  // account, so offering it again here would just create a redundant binding
  // the backend immediately clears on save (see applyCustomRoleAssignments).
  const accountScopableRoles = useMemo(
    () => customRolesList.filter((r) => !selectedCustomRoles.includes(r.id)),
    [customRolesList, selectedCustomRoles]
  );

  const submitForm = async (data) => {
    setLoading(true);
    if (!validateForm()) {
      setLoading(false);
      return;
    }
    // The group/role mutations reject on an upstream error (they no longer
    // swallow it). Without this guard a rejection here — after the user has
    // already been created — left the modal spinning with no message. Surface
    // the reason and stop the spinner; the success paths still return early.
    try {
      if (isAddMode) {
        for (const element of userList) {
          if (element.username === emailValue.toString()) {
            snackbar.error('This email is already in use');
            setLoading(false);
            reset({ username: '' });
            return;
          }
        }

        const addData = {
          ...data,
          firstname: firstNameValue,
          lastname: lastNameValue,
          email: emailValue,
          role: userRole,
        };

        const res = await apiUserManagement.addUser(addData);
        if (res?.data?.users_create?.status === 'Ok') {
          if (userGroups.length > 0) {
            const newUsername = emailValue;
            const groupPromises = userGroups.map((group) =>
              apiUserManagement.manageGroupUsers({
                group_id: group?.value ?? group,
                add_usernames: [newUsername],
                remove_usernames: [],
              })
            );
            await Promise.all(groupPromises);
          }
          const newUserId = res?.data?.users_create?.id;
          const rolesOk = await applyCustomRoleAssignments(newUserId);
          if (!rolesOk) {
            setLoading(false);
            return;
          }
          if (!(await applyAccountRoleAssignments(newUserId))) {
            setLoading(false);
            return;
          }
          if (!(await applyAccountBuiltinRoleAssignments(newUserId))) {
            setLoading(false);
            return;
          }
          handleSnackBarData({ message: 'User Added Successfully', icon: '', severity: 'success' });
          handleClose(true);
          resetForm();
          setLoading(false);
          return;
        }
        handleSnackBarData({ message: res.message, severity: 'error' });
        setLoading(false);
      } else {
        const formData = {
          username: userData?.username,
          display_name: `${firstNameValue} ${lastNameValue}`,
          status: userStatus,
          role: userRole ?? '',
        };
        const response = await apiUserManagement.updateUser(formData);
        const updateResult = response?.data?.users_update_profile;
        if (updateResult?.status === 'success') {
          if (await handleGroupChanges()) {
            if (!(await applyCustomRoleAssignments(userData?.id))) {
              setLoading(false);
              return;
            }
            if (!(await applyAccountRoleAssignments(userData?.id))) {
              setLoading(false);
              return;
            }
            if (!(await applyAccountBuiltinRoleAssignments(userData?.id))) {
              setLoading(false);
              return;
            }
            // Apply the Integration Profiles section's staged map/unmap edits. These
            // are written only here — never on button click — so Cancel/close discards
            // them (#39872). On any failure the child toasts and we hold the success path.
            const profilesOk = (await integrationProfilesRef.current?.applyPendingChanges?.()) ?? true;
            if (!profilesOk) {
              setLoading(false);
              return;
            }
            handleSnackBarData({ message: 'User updated', severity: 'success' });
            setUserGroups([]);
            setTimeout(() => {
              handleClose(true);
              router.push(`/user-management#${currentFragment}`);
            }, 2000);
          }
        } else {
          handleSnackBarData({ message: 'Failed to edit user', severity: 'error' });
          setTimeout(() => {
            handleClose();
            router.push(`/user-management#${currentFragment}`);
          }, 2000);
        }
        setLoading(false);
      }
    } catch (error) {
      console.error('Error submitting user form:', error);
      handleSnackBarData({ message: error?.message || 'An error occurred', severity: 'error' });
      setLoading(false);
    }
  };

  const handleModalClose = () => {
    if (isEditMode) {
      router.push(`/user-management#${currentFragment}`);
      setUserGroups([]);
    } else {
      resetForm();
    }
    // Reset regardless of mode so the next open refetches accounts and
    // re-hydrates the Account tab from scratch rather than showing a stale
    // previous user's rows (resetForm only covers the add-mode branch above).
    setAccessTab('tenant');
    setAccounts([]);
    setAccountOptions([]);
    setSelectedAccounts([]);
    setSelectedAccountRole('');
    setShowSelectedAccounts([]);
    handleClose();
  };

  const fieldLabel = (text, required) => (
    <Box component='label' sx={{ display: 'block', font: "500 12px/1.2 'Roboto'", color: ds.gray[700], mb: 'var(--ds-space-1)' }}>
      {text}
      {required && (
        <Box component='span' sx={{ color: ds.red[600], ml: 'var(--ds-space-1)' }}>
          *
        </Box>
      )}
    </Box>
  );

  return (
    <Modal
      open={open}
      handleClose={() => (loading ? undefined : handleModalClose())}
      title={isAddMode ? 'Add User' : 'Edit User'}
      subtitle={
        isAddMode
          ? 'Work is more fun with friends! Invite people by email and pick the role and groups they start with.'
          : 'Keep your teammate set up right — update their details, role, groups and integration profiles.'
      }
      width='sm'
      loader={loading}
      sx={{ '& .MuiDialog-paper': { maxWidth: ds.space.mul(0, 280), maxHeight: '90vh' } }}
      contentStyles={{ padding: 'var(--ds-space-4) var(--ds-space-5)', overflowX: 'hidden' }}
      actionButtons={
        <Box
          sx={{
            display: 'flex',
            justifyContent: 'flex-end',
            gap: 'var(--ds-space-2)',
          }}
        >
          <Button id='user-modal-cancel-button' tone='secondary' size='md' onClick={handleModalClose} disabled={loading}>
            Cancel
          </Button>
          <Button
            id='user-modal-submit-button'
            type='submit'
            size='md'
            disabled={!isFormValid()}
            loading={loading}
            onClick={handleSubmit(submitForm)}
          >
            {isAddMode ? 'Add user' : 'Save changes'}
          </Button>
        </Box>
      }
    >
      <Box
        component='form'
        // Stable id required by e2e tests (app-e2e-tests/.../usersLocators.ts uses #edit-user-modal).
        id={isAddMode ? 'add-user-modal' : 'edit-user-modal'}
        data-testid={isAddMode ? 'add-user-modal' : 'edit-user-modal'}
        onSubmit={(e) => e.preventDefault()}
        onKeyDown={handleKeyDown}
        sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-4)' }}
      >
        {/* User Info */}
        <Card variant='outlined' elevation='flat' header={<CardHeader title='User Info' />}>
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-3)' }}>
            <Box sx={{ display: 'grid', gridTemplateColumns: '1fr 1fr', gap: 'var(--ds-space-3)', '& > *': { minWidth: 0 } }}>
              <Box data-testid='user-modal-firstname'>
                <Input
                  id='user-modal-firstname'
                  name='firstname'
                  label='First name'
                  required
                  placeholder='Alex'
                  value={firstNameValue || ''}
                  onChange={(next) => {
                    const v = next.trimStart();
                    setFirstNameValue(v);
                    textValidation(v.trim(), validationError, setValidationError, 'firstname', ['required', 'firstLetterAlpha', 'alphaNumWithSpace']);
                  }}
                  onBlur={(e) => setFirstNameValue(e.currentTarget.value.trim())}
                  error={validationError.firstname}
                />
              </Box>
              <Box data-testid='user-modal-lastname'>
                <Input
                  id='user-modal-lastname'
                  name='lastname'
                  label='Last name'
                  required
                  placeholder='Morgan'
                  value={lastNameValue || ''}
                  onChange={(next) => {
                    const v = next.trimStart();
                    setLastNameValue(v);
                    textValidation(v.trim(), validationError, setValidationError, 'lastname', ['required', 'firstLetterAlpha', 'alphaNumWithSpace']);
                  }}
                  onBlur={(e) => setLastNameValue(e.currentTarget.value.trim())}
                  error={validationError.lastname}
                />
              </Box>
            </Box>
            <Box data-testid='user-modal-email'>
              <Input
                id='user-modal-email'
                name='email'
                label='Work email'
                required={isAddMode}
                type='email'
                placeholder='name@yourcompany.com'
                value={emailValue || ''}
                disabled={isEditMode}
                onChange={(next) => {
                  if (!isAddMode) return;
                  setEmailValue(next);
                  emailValidation(next, setEmailValidationError, ['required', 'validate']);
                }}
                error={isAddMode ? emailValidationError : undefined}
              />
            </Box>
          </Box>
        </Card>

        {/* Access */}
        {(rolesList.length > 0 || isEditMode || customRolesList.length > 0) && (
          <Card variant='outlined' elevation='flat' header={<CardHeader title='Access' />}>
            <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-3)' }}>
              <Tabs options={ACCESS_TABS} value={accessTab} onChange={setAccessTab} behavior='filter' ariaLabel='Role scope' smallSize />

              {accessTab === 'tenant' && (rolesList.length > 0 || customRolesList.length > 0) && (
                <Box data-testid='user-modal-role'>
                  <Select
                    multiple
                    id='user-modal-tenant-role'
                    label='Role'
                    placeholder='Select role(s)'
                    value={[...(userRole ? [userRole] : []), ...selectedCustomRoles]}
                    onChange={(next) => {
                      // One merged picker over built-in roles + custom roles. Built-in
                      // roles still write to user_roles (single — that's what carries
                      // data scope); custom roles write to custom_role_assignments
                      // (additive permissions). Enforce a single built-in by keeping the
                      // most recently selected one.
                      const builtinSet = new Set(rolesList.map((r) => r.value));
                      const builtins = next.filter((v) => builtinSet.has(v));
                      const customs = next.filter((v) => !builtinSet.has(v));
                      setUserRole(builtins.length ? builtins[builtins.length - 1] : '');
                      setSelectedCustomRoles(customs);
                    }}
                    options={[
                      ...rolesList.map((r) => ({ value: r.value, label: builtInRoleLabel(r.value, r.display_name) })),
                      ...customRolesList.map((r) => ({ value: r.id, label: r.name })),
                    ]}
                    maxChips={4}
                    disabled={!canAssignRoles}
                    help={
                      canAssignRoles
                        ? 'Built-in roles grant access to accounts; a tenant-wide custom role can read some modules’ data across every account too. Pick one built-in role plus any custom roles.'
                        : 'Only a tenant admin can change a user’s roles. You can still edit the profile and status.'
                    }
                    minWidth='100%'
                  />
                </Box>
              )}

              {accessTab === 'account' && (
                <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)' }} data-testid='user-modal-account-roles'>
                  <Box sx={{ display: 'flex', alignItems: 'flex-end', gap: 'var(--ds-space-2)' }}>
                    <Box sx={{ flex: 1, minWidth: 0 }}>
                      {fieldLabel('Accounts')}
                      <Select
                        id='user-modal-account'
                        multiple
                        value={selectedAccounts}
                        options={accountOptions}
                        grouped
                        groupIcon={renderAccountGroupIcon}
                        onChange={setSelectedAccounts}
                        placeholder='Select accounts'
                        minWidth='100%'
                        maxChips={2}
                        disabled={!canAssignRoles}
                      />
                    </Box>
                    <Box sx={{ flex: 1, minWidth: 0 }}>
                      {fieldLabel('Role')}
                      <Select
                        id='user-modal-account-role'
                        value={selectedAccountRole || ''}
                        options={[...ACCOUNT_ROLE_OPTIONS, ...accountScopableRoles.map((r) => ({ value: r.id, label: r.name }))]}
                        onChange={setSelectedAccountRole}
                        placeholder='Select role'
                        minWidth='100%'
                        disabled={!canAssignRoles}
                      />
                    </Box>
                    <Box sx={{ flexShrink: 0 }}>
                      <Button
                        type='button'
                        size='md'
                        onClick={handleAccountRoleAdd}
                        disabled={!canAssignRoles || selectedAccounts.length === 0 || !selectedAccountRole}
                      >
                        Add
                      </Button>
                    </Box>
                  </Box>
                  {showSelectedAccounts.length > 0 && (
                    <Box sx={tableWrapperSx}>
                      <CustomTable
                        id='user-account-roles'
                        headers={[
                          { name: 'Account', width: '45%' },
                          { name: 'Role', width: '40%' },
                          { name: '', width: '15%' },
                        ]}
                        tableData={showSelectedAccounts.map((row) => [
                          { component: <Text value={row.accountName} /> },
                          { component: <Text value={row.roleName} /> },
                          {
                            component: (
                              <Box sx={{ display: 'flex', justifyContent: 'flex-end' }}>
                                <Button
                                  tone='ghost'
                                  size='md'
                                  composition='icon-only'
                                  aria-label='Remove account role'
                                  icon={<SafeIcon alt='delete icon' src={DeleteIcon} height='20' width='20' />}
                                  onClick={() => handleAccountRoleDelete(row.accountId, row.roleId)}
                                  disabled={!canAssignRoles}
                                />
                              </Box>
                            ),
                          },
                        ])}
                        showExpandable={false}
                        showEmptyStateText={true}
                      />
                    </Box>
                  )}
                  <Box sx={{ font: "400 11.5px/1.4 'Roboto'", color: ds.gray[400] }}>
                    Built-in roles grant access to the selected accounts; custom roles add extra action permissions, scoped to the selected accounts
                    only.
                  </Box>
                </Box>
              )}

              {isEditMode && (
                <Box data-testid='user-modal-status'>
                  {fieldLabel('Status', true)}
                  <ToggleGroup
                    selection='single'
                    options={STATUS_TOGGLE_OPTIONS}
                    value={userStatus}
                    onChange={setUserStatus}
                    size='md'
                    ariaLabel='User status'
                  />
                  <Box sx={{ font: "400 11.5px/1.4 'Roboto'", color: ds.gray[400], mt: 'var(--ds-space-1)' }}>
                    {STATUS_OPTIONS.find((s) => s.value === userStatus)?.helper || ''}
                  </Box>
                  {validationError.status && (
                    <Box sx={{ font: "400 11.5px/1.4 'Roboto'", color: ds.red[600], mt: 'var(--ds-space-1)' }}>Status selection is mandatory</Box>
                  )}
                </Box>
              )}
            </Box>
          </Card>
        )}

        {/* Groups */}
        <Card variant='outlined' elevation='flat' header={<CardHeader title='Groups' />}>
          <Box data-testid='user-modal-group'>
            <Select
              multiple
              id='user-modal-group'
              label={null}
              placeholder='Select groups'
              value={userGroups || []}
              onChange={handleGroupChange}
              options={(groupList || []).map((v) => ({ value: v.id, label: v.name }))}
              maxChips={4}
              help={isAddMode ? 'Groups control which clusters and dashboards this user can access.' : undefined}
            />
          </Box>
        </Card>

        {/* Integration profiles (edit only — requires a persisted user id) */}
        {isEditMode && userData?.id && (
          <Card variant='outlined' elevation='flat' header={<CardHeader title='Integration Profiles' />}>
            <IntegrationProfiles ref={integrationProfilesRef} userId={userData.id} onNotify={handleSnackBarData} hideHeading />
          </Card>
        )}
      </Box>
    </Modal>
  );
}

UserModal.propTypes = {
  open: PropTypes.bool.isRequired,
  handleClose: PropTypes.func.isRequired,
  handleSnackBarData: PropTypes.func.isRequired,
  mode: PropTypes.oneOf(['add', 'edit']).isRequired,
  userData: PropTypes.object,
};

export default UserModal;
