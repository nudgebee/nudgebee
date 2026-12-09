package user

import (
	"database/sql"
	"errors"
	"strings"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// User administration is reachable two ways: the built-in tenant_admin role, and
// a dynamic-RBAC `users:Write` custom grant (the union both gates below express
// via CanManage). What a grant must NEVER buy is privilege administration — a
// `users:Write` holder may edit a person's profile and create people, but may not
// hand out or change a tenant role, since that is how a non-admin would mint
// itself an admin. tenant_admin keeps doing both.
const (
	moduleUsers = "users"
	classWrite  = "Write"
)

// canAdministerUsers reports whether the caller may run a user-administration
// operation at all: tenant_admin (built-in) OR a users:Write custom grant.
func canAdministerUsers(sc *security.SecurityContext) bool {
	return sc != nil && sc.CanManage(moduleUsers, classWrite)
}

// mayAssignTenantRole reports whether the caller may set or change a user's
// tenant role. Deliberately IsTenantAdmin-only: a custom grant admitted through
// canAdministerUsers must not be able to escalate itself or anyone else.
func mayAssignTenantRole(sc *security.SecurityContext) bool {
	return sc != nil && (sc.IsTenantAdmin() || sc.IsSuperAdmin())
}

// maySuspend reports whether the caller may set userId's status to `status` in
// tenantId. Suspending a tenant admin ends their access as surely as taking
// their role away, so a caller admitted only by a users:Write grant may not do
// it — the same line mayAssignTenantRole draws. Any other status, or any other
// target, is left to canAdministerUsers. Group-held tenant_admin counts, like it
// does in the security context.
func maySuspend(sc *security.SecurityContext, manager *database.DatabaseManager, tenantId, userId, status string) (bool, error) {
	if !strings.EqualFold(status, userStatusSuspended) || mayAssignTenantRole(sc) {
		return true, nil
	}
	var isAdmin bool
	err := manager.Db.Get(&isAdmin, `SELECT EXISTS (
			SELECT 1 FROM user_roles
			WHERE tenant_id = $1 AND user_id = $2 AND role = $3
			UNION ALL
			SELECT 1 FROM group_roles gr
			JOIN user_groups ug ON ug.id = gr.group_id
			JOIN usergroup_users ugu ON ugu."group" = ug.id
			WHERE ug.tenant = $1 AND ugu."user" = $2 AND gr.role = $3)`,
		tenantId, userId, security.AUTH_TENANT_ADMIN_ROLE)
	if err != nil {
		return false, err
	}
	return !isAdmin, nil
}

// errSharedAccountStatus refuses an organisation admin's status change on a
// person who also belongs to another organisation.
var errSharedAccountStatus = common.ErrorUnauthorized(
	"This person also belongs to another organisation, and their status applies there too, so it can't be changed from here. Contact support to change it.")

// statusChangeReachesOtherTenants reports whether setting userId's status to
// `status` would change it for a person who also belongs to an organisation
// other than tenantId. users.status is one value for the whole account: sign-in
// refuses a suspended account in every organisation, and suspending ends all of
// its sessions. Because adding an existing account needs no acceptance, an admin
// could otherwise add anyone and then lock them out of every organisation, or
// reinstate someone another organisation suspended (#43888). This is a stopgap
// until suspension is per organisation. A status equal to the current one is not
// a change, so the profile editor, which always sends `status`, still saves a
// name. A target outside tenantId reports false, and the caller's own
// tenant-scoped lookup answers "not found" for it as before.
func statusChangeReachesOtherTenants(manager *database.DatabaseManager, tenantId, userId, status string) (bool, error) {
	var row struct {
		Status string `db:"status"`
		Shared bool   `db:"shared"`
	}
	err := manager.Db.Get(&row, `SELECT u.status::text AS status,
			EXISTS (SELECT 1 FROM tenant_users o WHERE o."user" = u.id AND o.tenant <> tu.tenant) AS shared
		FROM users u
		JOIN tenant_users tu ON tu."user" = u.id AND tu.tenant = $1
		WHERE u.id = $2`, tenantId, userId)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return row.Shared && !strings.EqualFold(row.Status, status), nil
}

// syncableRole reports whether role sync (SyncUserRoles) may write role as a
// tenant-wide user_roles row: the tenant roles, plus the account roles SAML group
// mappings assign. Anything else in the roles table is refused, super admin above
// all: super admin is platform-wide and never a tenant-scoped row. Case-insensitive, like the citext role column, so a
// mapping that worked before in another case keeps syncing.
func syncableRole(role string) bool {
	switch strings.ToLower(role) {
	case security.AUTH_TENANT_ADMIN_ROLE, security.AUTH_TENANT_READ_ADMIN_ROLE,
		security.AUTH_ACCOUNT_ADMIN_ROLE, security.AUTH_ACCOUNT_READ_ADMIN_ROLE:
		return true
	}
	return false
}

// tenantUser is a user resolved WITHIN a tenant, with the direct tenant roles
// they currently hold.
type tenantUser struct {
	id    string
	roles []string
}

// lookupTenantUser resolves a username to its id and current direct tenant roles,
// scoped to tenantId. found=false means "no such user in this tenant".
//
// The tenant join is load-bearing beyond the role comparison it feeds: the
// profile/status writes below key off `username` / `id` alone (`UPDATE users …
// WHERE username = $1` is global), so without resolving through tenant_users
// first, a caller in tenant A could rename — or with status='inactive', lock out
// — a user in tenant B. Harmless while these handlers were tenant-admin-only;
// not harmless once a grant can reach them.
func lookupTenantUser(manager *database.DatabaseManager, tenantId, username string) (tenantUser, bool, error) {
	var id string
	err := manager.Db.Get(&id, `SELECT u.id::varchar
		FROM users u
		JOIN tenant_users tu ON tu."user" = u.id AND tu.tenant = $1
		WHERE u.username = $2`, tenantId, username)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// No row — either no such username, or not a member of this tenant. Both
			// are "not found" to the caller; the distinction would leak membership of
			// other tenants.
			return tenantUser{}, false, nil
		}
		// Anything else (connection loss, query error) is NOT "not found".
		// Collapsing it into found=false would surface a database outage as a
		// 400 "User not found", and — worse for a gate — the caller treats
		// not-found as a clean negative, so a transient failure would look like a
		// definitive answer about who exists.
		return tenantUser{}, false, err
	}
	var roles []string
	err = manager.Db.Select(&roles,
		`SELECT role FROM user_roles WHERE tenant_id = $1 AND user_id = $2 AND entity_type = 'tenant' ORDER BY role`,
		tenantId, id)
	if err != nil {
		return tenantUser{}, false, err
	}
	return tenantUser{id: id, roles: roles}, true, nil
}

// changesTenantRole reports whether applying `requested` to this user would
// change their privilege. Compares against the CURRENT role rather than testing
// whether the field was sent: the user modal posts `role` on every save, so a
// presence check would refuse every legitimate profile edit. An empty string is
// a real change when the user holds a role — UpsertTenantUserRole DELETEs on
// empty.
func (tu tenantUser) changesTenantRole(requested string) bool {
	if requested == "" {
		return len(tu.roles) > 0
	}
	return len(tu.roles) != 1 || tu.roles[0] != requested
}
