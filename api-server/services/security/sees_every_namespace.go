package security

// SeesEveryNamespace reports whether the caller reads every namespace of the account:
// a super admin, a tenant admin, or an account admin on that account, read-only
// flavors included, signed in as a user. Namespace admins, custom grants, the
// server-internal identity and tenant contexts built for a service call (no user)
// do not.
//
// It decides whether text that can name any workload of the account, such as a
// provider's error, may be shown. It is deliberately stricter than the query
// engine's namespace filter: when in doubt, the caller gets our own wording.
func (sc *SecurityContext) SeesEveryNamespace(accountId string) bool {
	if sc == nil || sc.isServerInternal || sc.userId == "" || !sc.HasAccountAccess(accountId, SecurityAccessTypeRead) {
		return false
	}
	return sc.IsSuperAdmin() || sc.IsSuperAdminReadonly() || sc.IsTenantAdmin() || sc.IsTenantReadAdmin() ||
		sc.HasScopedRole(AUTH_ACCOUNT_ADMIN_ROLE, accountId) || sc.HasScopedRole(AUTH_ACCOUNT_READ_ADMIN_ROLE, accountId)
}
