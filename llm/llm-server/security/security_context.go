package security

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"sync"
	"time"

	"slices"

	"github.com/google/uuid"
)

const (
	// AUTH_SUPER_ADMIN_FULL_ROLE is the only role string that grants super-admin
	// via the user_role table. The synthetic server-internal admin uses the
	// `isServerInternal` field on SecurityContext instead (see
	// NewSecurityContextForSuperAdmin) — there is no role-string equivalent.
	AUTH_SUPER_ADMIN_FULL_ROLE         = "super_admin"
	AUTH_SUPER_ADMIN_READONLY_ROLE     = "super_admin_readonly"
	AUTH_TENANT_ADMIN_ROLE             = "tenant_admin"
	AUTH_TENANT_READ_ADMIN_ROLE        = "tenant_admin_readonly"
	AUTH_TENANT_USAGE_ROLE             = "tenant_usage"
	AUTH_ACCOUNT_ADMIN_ROLE            = "account_admin"
	AUTH_ACCOUNT_READ_ADMIN_ROLE       = "account_admin_readonly"
	AUTH_ACCOUNT_USAGE_ROLE            = "account_usage"
	AUTH_K8S_NAMESPACE_ADMIN_ROLE      = "k8s_namespace_admin"
	AUTH_K8S_NAMESPACE_READ_ADMIN_ROLE = "k8s_namespace_admin_readonly"
)

type SecurityAccessType string

const (
	SecurityAccessTypeRead   SecurityAccessType = "read"
	SecurityAccessTypeCreate SecurityAccessType = "create"
	SecurityAccessTypeUpdate SecurityAccessType = "update"
	SecurityAccessTypeDelete SecurityAccessType = "delete"
)

type SecurityContext struct {
	tenantId    string
	accountIds  []string
	userId      string
	displayName string
	roles       []string
	// scopedEntityIds maps a role -> the account ids it is scoped to (for k8s
	// namespace roles the value is the account-id half of "<accountId>:<ns>").
	// Mirrors the api-server's security_context_v2 wire shape
	// (api-server/services/security/security_context.go scPub); the two structs
	// are hand-kept in sync — a drift here silently denies all account-scoped
	// users (see security_context_wire_test.go).
	scopedEntityIds map[string][]string
	k8sUser         map[string]string
	k8sGroup        map[string][]string
	k8sNamespaces   map[string][]string
	// customPermissions is the set of dynamic-RBAC custom-role grants the user
	// holds, keyed "<module>:<class>" (e.g. "notifications:Write"). Mirrors the
	// api-server's security_context_v2 wire shape (scPub.CustomPermissions); the
	// two structs are hand-kept in sync — dropping this field silently discards
	// every custom grant on the wire (see security_context_wire_test.go).
	// Additive: operation-surface only, never widens data scope.
	customPermissions map[string]bool
	// scopedCustomPermissions holds account-scoped custom-role grants
	// (accountId -> "<module>:<class>" -> true). Mirrors api-server's
	// scPub.ScopedCustomPermissions wire field — kept in sync (see wire test).
	// See HasScopedPermission. Additive; never widens data scope.
	scopedCustomPermissions map[string]map[string]bool
	// scopedIntegrationPermissions holds integration-entry-scoped custom-role
	// grants (integrations.id -> "<module>:<class>" -> true). Mirrors
	// api-server's scPub.ScopedIntegrationPermissions wire field — kept in
	// sync (see wire test). See HasIntegrationScopedPermission. Additive;
	// never widens data scope. Carried by WorkspaceGrants: the SCM proxy checks
	// a bee's command against the entry it is bound to (MayUseIntegration on a
	// context rebuilt from the execution token). Like the custom grants beside
	// them they are grants the user holds, and cannot express super-admin or
	// server-internal authority.
	scopedIntegrationPermissions map[string]map[string]bool
	// isServerInternal marks contexts constructed by NewSecurityContextForSuperAdmin
	// for synthetic server-side calls. Set only inside this package — never
	// derived from a user's role string — so a user assigned a stray role
	// name can't impersonate the synthetic admin.
	isServerInternal bool
}

type scPub struct {
	TenantId                     string
	AccountIds                   []string
	UserId                       string
	DisplayName                  string
	Roles                        []string
	ScopedEntityIds              map[string][]string
	K8sUser                      map[string]string
	K8sGroup                     map[string][]string
	K8sNamespaces                map[string][]string
	CustomPermissions            map[string]bool
	ScopedCustomPermissions      map[string]map[string]bool
	ScopedIntegrationPermissions map[string]map[string]bool
	IsServerInternal             bool
}

func (sc *SecurityContext) MarshalJSON() ([]byte, error) {
	data := scPub{
		TenantId:                     sc.tenantId,
		AccountIds:                   sc.accountIds,
		UserId:                       sc.userId,
		DisplayName:                  sc.displayName,
		Roles:                        sc.roles,
		ScopedEntityIds:              sc.scopedEntityIds,
		K8sUser:                      sc.k8sUser,
		K8sGroup:                     sc.k8sGroup,
		K8sNamespaces:                sc.k8sNamespaces,
		CustomPermissions:            sc.customPermissions,
		ScopedCustomPermissions:      sc.scopedCustomPermissions,
		ScopedIntegrationPermissions: sc.scopedIntegrationPermissions,
		IsServerInternal:             sc.isServerInternal,
	}

	j, err := common.MarshalJson(data)
	if err != nil {
		return nil, err
	}
	return j, nil
}

func (sc *SecurityContext) UnmarshalJSON(data []byte) error {
	scPub1 := scPub{}
	err := common.UnmarshalJson(data, &scPub1)
	if err != nil {
		return err
	}
	sc.tenantId = scPub1.TenantId
	sc.accountIds = scPub1.AccountIds
	sc.userId = scPub1.UserId
	sc.displayName = scPub1.DisplayName
	sc.roles = scPub1.Roles
	sc.scopedEntityIds = scPub1.ScopedEntityIds
	sc.k8sUser = scPub1.K8sUser
	sc.k8sGroup = scPub1.K8sGroup
	sc.k8sNamespaces = scPub1.K8sNamespaces
	sc.customPermissions = scPub1.CustomPermissions
	sc.scopedCustomPermissions = scPub1.ScopedCustomPermissions
	sc.scopedIntegrationPermissions = scPub1.ScopedIntegrationPermissions
	sc.isServerInternal = scPub1.IsServerInternal

	return nil
}

func (sc *SecurityContext) GetTenantId() string {
	return sc.tenantId
}

func (sc *SecurityContext) GetAccountIds() []string {
	return sc.accountIds
}

// User display name from the context (best-effort; "" for synthetic/stale contexts).
func (sc *SecurityContext) GetDisplayName() string {
	return sc.displayName
}

func (sc *SecurityContext) GetUserId() string {
	return sc.userId
}

// EffectiveUserIdForRPC returns the user id to forward as the x-user-id
// header on outbound RPC calls to api-server. It collapses the synthetic
// system-user sentinel (GetSystemUserId(), stamped on automated/background
// flows only to satisfy NOT NULL uuid columns) to "" so api-server's
// buildContextFromPayload takes its tenant-admin bypass branch instead of a
// real per-user user_roles lookup — the sentinel has no grants row in
// api-server's DB and would otherwise be denied access to every account.
func (sc *SecurityContext) EffectiveUserIdForRPC() string {
	if sc.userId == GetSystemUserId() {
		return ""
	}
	return sc.userId
}

func (sc *SecurityContext) GetRoles() []string {
	return sc.roles
}

func (sc *SecurityContext) AddRole(role string) {
	if !slices.Contains(sc.roles, role) {
		sc.roles = append(sc.roles, role)
	}
}

func (sc *SecurityContext) IsSuperAdmin() bool {
	return sc.isServerInternal ||
		slices.Contains(sc.roles, AUTH_SUPER_ADMIN_FULL_ROLE)
}

// IsSuperAdminReadonly reports whether the session is a cross-tenant
// read-only super admin. Distinct from IsSuperAdmin — destructive paths
// must NOT accept readonly. Read-only paths accept both flavors via
// HasTenantAccess(Read) / HasAccountAccess(Read).
func (sc *SecurityContext) IsSuperAdminReadonly() bool {
	return slices.Contains(sc.roles, AUTH_SUPER_ADMIN_READONLY_ROLE)
}

// HasExplicitTenantRole reports whether the user holds a grant of their own in
// this context's tenant. The super-admin roles are excluded because they are
// global — their user_roles rows carry tenant_id IS NULL, so the per-tenant
// lookup behind NewSecurityContext never returns them; anything else here came
// from a row scoped to this tenant. Authorizes nothing on its own.
func (sc *SecurityContext) HasExplicitTenantRole() bool {
	if sc == nil {
		return false
	}
	for _, role := range sc.roles {
		if role != AUTH_SUPER_ADMIN_FULL_ROLE && role != AUTH_SUPER_ADMIN_READONLY_ROLE {
			return true
		}
	}
	return len(sc.customPermissions) > 0 || len(sc.scopedCustomPermissions) > 0
}

func (sc *SecurityContext) IsTenantAdmin() bool {
	return slices.Contains(sc.roles, AUTH_TENANT_ADMIN_ROLE)
}

func (sc *SecurityContext) IsTenantReadAdmin() bool {
	return slices.Contains(sc.roles, AUTH_TENANT_READ_ADMIN_ROLE)
}

func (sc *SecurityContext) IsAccountAdmin() bool {
	return slices.Contains(sc.roles, AUTH_ACCOUNT_ADMIN_ROLE)
}

func (sc *SecurityContext) IsAccountReadAdmin() bool {
	return slices.Contains(sc.roles, AUTH_ACCOUNT_READ_ADMIN_ROLE)
}

// HasPermission reports whether the user holds a dynamic-RBAC custom-role grant
// for the given (module, class), e.g. HasPermission("notifications", "Write").
// module/class MUST be the normalized values produced by
// app/src/lib/permissionCatalog.ts. Purely additive: never widens data scope
// (HasAccountAccess / ListAccountIds are unchanged) — only "may this op run".
func (sc *SecurityContext) HasPermission(module string, class string) bool {
	if sc.customPermissions == nil {
		return false
	}
	return sc.customPermissions[module+":"+class]
}

// HasScopedPermission reports whether the holder has a custom-role grant for
// (module, class) applying to accountId — tenant-global (HasPermission) OR an
// account-scoped grant for accountId. Additive; grants the operation only.
func (sc *SecurityContext) HasScopedPermission(accountId string, module string, class string) bool {
	// A tenant-global grant covers every account IN THE CALLER'S TENANT. The
	// membership check is load-bearing: unlike HasAccountAccess (whose first act
	// is this same check), a grant carries no account of its own, so without it any
	// account id the request supplies — including one belonging to another tenant —
	// would authorize. accountIds is every cloud_account of the context's tenant,
	// populated for every user regardless of role, so this never narrows an
	// in-tenant grant.
	if sc.HasPermission(module, class) && slices.Contains(sc.accountIds, accountId) {
		return true
	}
	if sc.scopedCustomPermissions == nil {
		return false
	}
	// Account-scoped grants are in-tenant by construction — the resolver reads them
	// from custom_role_assignments rows filtered by the context's tenant.
	perAccount, ok := sc.scopedCustomPermissions[accountId]
	if !ok {
		return false
	}
	return perAccount[module+":"+class]
}

// HasIntegrationScopedPermission reports whether the holder has a custom-role
// grant for (module, class) applying to this integration entry — tenant-global
// (HasPermission) OR an integration-scoped grant for integrationId. Mirrors
// HasScopedPermission, but keyed by integrations.id rather than account id:
// unlike accounts, the context carries no "every integration in the tenant"
// list, so this does not re-check tenant membership for the tenant-global
// branch — callers must resolve integrationId through a tenant-scoped lookup
// first (as every integration lookup in this codebase already is).
func (sc *SecurityContext) HasIntegrationScopedPermission(integrationId string, module string, class string) bool {
	if sc.HasPermission(module, class) {
		return true
	}
	if sc.scopedIntegrationPermissions == nil {
		return false
	}
	perIntegration, ok := sc.scopedIntegrationPermissions[integrationId]
	if !ok {
		return false
	}
	return perIntegration[module+":"+class]
}

// HasAnyIntegrationScopedPermission reports whether the holder has an
// integration-scoped grant for (module, class) on ANY entry, without naming
// one. Lets a caller that doesn't yet know (or hasn't paid to resolve) which
// entry a request targets skip that resolution when the holder has no such
// grant at all — the common case for a request whose provider+source already
// answers everything a tenant-wide or account-scoped grant needs. Ignores
// tenant-global and account-scoped grants: callers check those separately.
// Mirrors the api-server accessor of the same name.
func (sc *SecurityContext) HasAnyIntegrationScopedPermission(module string, class string) bool {
	key := module + ":" + class
	for _, perms := range sc.scopedIntegrationPermissions {
		if perms[key] {
			return true
		}
	}
	return false
}

// GetCustomPermissions returns the holder's custom-role grant keys
// ("<module>:<class>").
func (sc *SecurityContext) GetCustomPermissions() []string {
	keys := make([]string, 0, len(sc.customPermissions))
	for k := range sc.customPermissions {
		keys = append(keys, k)
	}
	return keys
}

// CanManage gates a non-privilege tenant-config operation: tenant admin OR a
// matching custom-role grant. NOTE: do NOT use this for privilege-administration
// handlers (role / group / user-role assignment) — those must stay
// IsTenantAdmin()-only so a custom role can never escalate its own privileges.
func (sc *SecurityContext) CanManage(module string, class string) bool {
	return sc.IsTenantAdmin() || sc.HasPermission(module, class)
}

// CanReadAccountData reports whether the caller may READ data for accountId in
// `module` — via a built-in account role (HasAccountAccess read) OR a
// dynamic-RBAC custom grant for the module (Read, or Write which implies Read).
// Account-scoped via HasScopedPermission; never widens which accounts exist.
// Use in account-scoped read handlers so a pure custom-role user (empty built-in
// account scope) can read the data their custom grant authorizes. Mirrors the
// api-server SecurityContext helper of the same name — keep the two in sync.
func (sc *SecurityContext) CanReadAccountData(accountId string, module string) bool {
	return sc.HasAccountAccess(accountId, SecurityAccessTypeRead) ||
		sc.HasScopedPermission(accountId, module, "Read") ||
		sc.HasScopedPermission(accountId, module, "Write")
}

func (sc *SecurityContext) HasAccountAccess(accountId string, access SecurityAccessType) bool {
	// Synthetic server-side contexts carry no tenant, so there is nothing to
	// check the account against.
	if sc.isServerInternal {
		return true
	}
	// Everyone else — super admins included — may only touch accounts of the
	// tenant they are signed into. A super admin reaches another tenant's
	// account by switching tenant; letting them write it from here stored the
	// session's tenant next to a foreign account. Super admins confirm
	// a miss against the database so an account onboarded minutes ago is not
	// refused by the cached list (they used to bypass it entirely).
	if sc.IsSuperAdmin() || sc.IsSuperAdminReadonly() {
		if !slices.Contains(sc.accountIds, accountId) && (sc.tenantId == "" || !IsAccountInTenant(accountId, sc.tenantId)) {
			return false
		}
		return sc.IsSuperAdmin() || access == SecurityAccessTypeRead
	}
	if !slices.Contains(sc.accountIds, accountId) {
		return false
	}

	if sc.IsTenantAdmin() {
		return true
	}
	// A read-only tenant admin reads every account; writes fall through to the
	// account-scoped roles, so one who is also Account Admin here can write.
	if sc.IsTenantReadAdmin() && access == SecurityAccessTypeRead {
		return true
	}
	if sc.HasScopedRole(AUTH_ACCOUNT_ADMIN_ROLE, accountId) {
		return true
	}

	if sc.HasScopedRole(AUTH_ACCOUNT_READ_ADMIN_ROLE, accountId) {
		return access == SecurityAccessTypeRead
	}

	if sc.HasScopedRole(AUTH_K8S_NAMESPACE_ADMIN_ROLE, accountId) {
		return true
	}

	if sc.HasScopedRole(AUTH_K8S_NAMESPACE_READ_ADMIN_ROLE, accountId) {
		return access == SecurityAccessTypeRead
	}

	return false
}

// CanRunAI reports whether the person may run Nubi on the account: read access
// to it, or a custom-role grant to run AI there (ai_misc Execute; Write does
// not imply Execute).
func (sc *SecurityContext) CanRunAI(accountId string) bool {
	return sc.HasAccountAccess(accountId, SecurityAccessTypeRead) ||
		sc.HasScopedPermission(accountId, "ai_misc", "Execute")
}

// HasScopedRole reports whether the user holds `role` scoped to `entityId`
// (an account id, or the account-id half of a "<accountId>:<namespace>" k8s
// grant). Mirrors the api-server helper of the same name.
func (sc *SecurityContext) HasScopedRole(role string, entityId string) bool {
	return slices.Contains(sc.roles, role) && slices.Contains(sc.scopedEntityIds[role], entityId)
}

func (sc *SecurityContext) HasTenantAccess(access SecurityAccessType) bool {
	if sc.IsSuperAdmin() {
		return true
	}
	if sc.IsSuperAdminReadonly() {
		return access == SecurityAccessTypeRead
	}
	if sc.IsTenantAdmin() {
		return true
	}
	if sc.IsTenantReadAdmin() {
		return access == SecurityAccessTypeRead
	}
	return false
}

func (sc *SecurityContext) ListAccountIds() []string {
	if sc.IsSuperAdmin() || sc.IsSuperAdminReadonly() {
		return sc.accountIds
	}
	if sc.IsTenantAdmin() {
		return sc.accountIds
	}
	if sc.IsTenantReadAdmin() {
		return sc.accountIds
	}

	// A user can hold several scoped roles at once (e.g. account_admin on
	// one account and account_admin_readonly on another). Return the union
	// of every scoped role's accounts, not just the first one that matches —
	// otherwise the lower-priority roles' accounts become invisible.
	// Write-vs-read enforcement stays in HasAccountAccess, which checks the
	// specific scoped role per account.
	accountIds := []string{}
	seen := map[string]bool{}
	for _, role := range []string{
		AUTH_ACCOUNT_ADMIN_ROLE,
		AUTH_ACCOUNT_READ_ADMIN_ROLE,
		AUTH_K8S_NAMESPACE_ADMIN_ROLE,
		AUTH_K8S_NAMESPACE_READ_ADMIN_ROLE,
	} {
		if !slices.Contains(sc.roles, role) {
			continue
		}
		for _, accountId := range sc.scopedEntityIds[role] {
			if !seen[accountId] {
				seen[accountId] = true
				accountIds = append(accountIds, accountId)
			}
		}
	}

	return accountIds
}

func (sc *SecurityContext) GetK8sUserAndGroup(accountId string) (string, []string) {
	return sc.k8sUser[accountId], sc.k8sGroup[accountId]
}

func IsValidTenantRole(role string) bool {
	if role == AUTH_TENANT_ADMIN_ROLE || role == AUTH_TENANT_READ_ADMIN_ROLE {
		return true
	}

	return false
}

var (
	tenantIdAccountIdCache = make(map[string]string)
	tenantCacheMutex       sync.RWMutex
)

func GetTenantIdFromAccountId(accountId string) (string, error) {
	tenantCacheMutex.RLock()
	if cachedTenantId, ok := tenantIdAccountIdCache[accountId]; ok {
		tenantCacheMutex.RUnlock()
		return cachedTenantId, nil
	}
	tenantCacheMutex.RUnlock()

	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return "", fmt.Errorf("GetTenantIdFromAccountId: failed to get database manager: %w", err)
	}

	query := "SELECT tenant FROM cloud_accounts WHERE id = $1"
	var tenantId string
	err = dbManager.Db.Get(&tenantId, query, accountId)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			slog.Warn("GetTenantIdFromAccountId: no tenant found for accountId", "accountId", accountId)
			return "", nil // Or return an error like common.ErrorNotFound("account not found")
		}
		slog.Error("GetTenantIdFromAccountId: failed to query tenant ID", "accountId", accountId, "error", err)
		return "", fmt.Errorf("GetTenantIdFromAccountId: db query failed: %w", err)
	}

	tenantCacheMutex.Lock()
	tenantIdAccountIdCache[accountId] = tenantId
	tenantCacheMutex.Unlock()
	return tenantId, nil
}

func IsAccountInTenant(accountId string, tenantId string) bool {
	actualTenantId, err := GetTenantIdFromAccountId(accountId)
	if err != nil {
		slog.Error("IsAccountInTenant: failed to get tenant id for account", "error", err)
		return false
	}
	return actualTenantId == tenantId
}

func GetAccountIdsForTenant(tenantId string) ([]string, error) {
	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return nil, fmt.Errorf("GetAccountIdsForTenant: failed to get database manager: %w", err)
	}

	query := "SELECT id::text FROM cloud_accounts WHERE tenant = $1"
	rows, err := dbManager.Query(query, tenantId)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			slog.Warn("GetAccountIdsForTenant: no tenant found for tenantId", "tenantId", tenantId)
			return nil, nil
		}
		slog.Error("GetAccountIdsForTenant: failed to query tenant ID", "tenantId", tenantId, "error", err)
		return nil, fmt.Errorf("GetAccountIdsForTenant: db query failed: %w", err)
	}
	var accountIds []string
	var accountId string
	defer func() {
		if err := rows.Close(); err != nil {
			slog.Error("security: failed to close rows", "error", err)
		}
	}()
	for rows.Next() {
		if err := rows.Scan(&accountId); err != nil {
			slog.Error("GetAccountIdsForTenant: failed to scan account ID", "tenantId", tenantId, "error", err)
			return nil, fmt.Errorf("GetAccountIdsForTenant: db scan failed: %w", err)
		}
		accountIds = append(accountIds, accountId)
		tenantCacheMutex.Lock()
		tenantIdAccountIdCache[accountId] = tenantId
		tenantCacheMutex.Unlock()
	}
	return accountIds, nil
}

// AccountInfo holds minimal account identification data for account resolution.
type AccountInfo struct {
	ID          string
	AccountName string
}

// GetAccountsForTenant returns account IDs and names for all active accounts in a tenant.
func GetAccountsForTenant(tenantId string) ([]AccountInfo, error) {
	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return nil, fmt.Errorf("GetAccountsForTenant: failed to get database manager: %w", err)
	}

	query := "SELECT id::text, account_name FROM cloud_accounts WHERE tenant = $1 AND status = 'active'"
	rows, err := dbManager.Query(query, tenantId)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		slog.Error("GetAccountsForTenant: failed to query accounts", "tenantId", tenantId, "error", err)
		return nil, fmt.Errorf("GetAccountsForTenant: db query failed: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.Error("security: failed to close rows", "error", err)
		}
	}()

	var accounts []AccountInfo
	for rows.Next() {
		var id string
		var name *string
		if err := rows.Scan(&id, &name); err != nil {
			slog.Error("GetAccountsForTenant: failed to scan account", "tenantId", tenantId, "error", err)
			return nil, fmt.Errorf("GetAccountsForTenant: db scan failed: %w", err)
		}
		accountName := id
		if name != nil && *name != "" {
			accountName = *name
		}
		accounts = append(accounts, AccountInfo{ID: id, AccountName: accountName})
	}
	return accounts, nil
}

// NewSecurityContextForSuperAdmin returns the synthetic admin context used by
// server-side callers (synthetic action invocations, internal handlers). The
// `isServerInternal` typed flag is the only way to obtain super-admin
// privileges from a non-licensed-role path, so a user assigned a stray
// role name in user_role can't impersonate this context.
func NewSecurityContextForSuperAdmin() *SecurityContext {
	return &SecurityContext{
		tenantId:         "",
		userId:           "",
		roles:            []string{},
		accountIds:       []string{},
		scopedEntityIds:  map[string][]string{},
		isServerInternal: true,
	}
}

func NewSecurityContextForTenantAdmin(tenantId string) *SecurityContext {
	accountIds, err := GetAccountIdsForTenant(tenantId)
	if err != nil {
		slog.Error("security: failed to get account IDs for tenant", "tenantId", tenantId, "error", err)
		return nil
	}
	return &SecurityContext{tenantId: tenantId, roles: []string{"tenant_admin"}, accountIds: accountIds, scopedEntityIds: map[string][]string{}}
}

func NewSecurityContextForTenantAccountAdmin(tenantId, userId string, accountIds []string) *SecurityContext {
	if len(accountIds) == 0 {
		accountIds1, err := GetAccountIdsForTenant(tenantId)
		if err != nil {
			slog.Error("security: failed to get account IDs for tenant", "tenantId", tenantId, "error", err)
			return nil
		}
		accountIds = accountIds1
	}
	return &SecurityContext{tenantId: tenantId, userId: userId, roles: []string{"tenant_admin"}, accountIds: accountIds, scopedEntityIds: map[string][]string{}}
}

type securityContextResponse struct {
	statusCode int
	body       []byte
	err        error
}

func buildSecurityContextURL() string {
	url := config.Config.ServiceEndpoint
	if url[len(url)-1] != '/' {
		url += "/"
	}
	return url + "v1/authz/get_security_context"
}

func createSecurityContextRequest(ctx context.Context, url string, payloadBytes []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(payloadBytes))
	if err != nil {
		return nil, err
	}

	req.Header.Set("X-ACTION-TOKEN", config.Config.ServiceApiServerToken)
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

func executeSecurityContextRequest(req *http.Request) securityContextResponse {
	client := common.HttpClient()
	resp, err := client.Do(req)
	if err != nil {
		return securityContextResponse{err: err}
	}

	statusCode := resp.StatusCode
	body, err := io.ReadAll(resp.Body)
	if closeErr := resp.Body.Close(); closeErr != nil {
		slog.Error("security: failed to close response body", "error", closeErr)
	}

	return securityContextResponse{
		statusCode: statusCode,
		body:       body,
		err:        err,
	}
}

func parseSecurityContextResponse(body []byte) (*SecurityContext, error) {
	type SecurityContextWrapper struct {
		Context SecurityContext `json:"context"`
	}

	var res SecurityContextWrapper
	if err := common.UnmarshalJson(body, &res); err != nil {
		return nil, err
	}

	if res.Context.tenantId == "" {
		return nil, errors.New("security: unable to get security details")
	}

	return &res.Context, nil
}

// ErrSecurityContextRejected is wrapped in the error NewSecurityContext returns
// when services-server answers with a 4xx (for example an unknown or removed
// user), as opposed to being unreachable or failing with a 5xx.
var ErrSecurityContextRejected = errors.New("security: security context rejected")

func shouldRetrySecurityContext(statusCode int) (bool, error) {
	// Don't retry on 4xx client errors
	if statusCode >= 400 && statusCode < 500 {
		return false, fmt.Errorf("%w: client error %d", ErrSecurityContextRejected, statusCode)
	}

	// Retry on 5xx server errors
	if statusCode >= 500 {
		return true, fmt.Errorf("security: server error %d", statusCode)
	}

	// Non-OK status that's not 4xx or 5xx
	if statusCode != http.StatusOK {
		return false, errors.New("security: unable to get security details")
	}

	return false, nil
}

func performSecurityContextAttempt(url string, payloadBytes []byte, attempt int) (*SecurityContext, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(config.Config.ServiceApiServerTimeoutSeconds)*time.Second)
	defer cancel()

	req, err := createSecurityContextRequest(ctx, url, payloadBytes)
	if err != nil {
		slog.Info("security: failed to create request", "error", err, "attempt", attempt)
		return nil, err
	}

	response := executeSecurityContextRequest(req)
	if response.err != nil {
		slog.Info("security: failed to read response body", "error", response.err, "attempt", attempt)
		return nil, response.err
	}

	shouldRetry, statusErr := shouldRetrySecurityContext(response.statusCode)
	if statusErr != nil && !shouldRetry {
		slog.Info("security: received non-retryable error", "status_code", response.statusCode)
		return nil, statusErr
	}

	if shouldRetry {
		slog.Info("security: received server error", "status_code", response.statusCode, "attempt", attempt)
		return nil, statusErr
	}

	return parseSecurityContextResponse(response.body)
}

func loadSecurityContextFromServicesServer(tenantId string, userId string) (*SecurityContext, error) {
	maxRetries := config.Config.SecurityContextRetryAttempts
	initialBackoff := time.Duration(config.Config.SecurityContextInitialBackoffSeconds) * time.Second

	url := buildSecurityContextURL()
	payload := map[string]string{
		"tenant_id": tenantId,
		"user_id":   userId,
	}

	payloadBytes, err := common.MarshalJson(payload)
	if err != nil {
		slog.Info("security: failed to marshal payload", "error", err)
		return nil, err
	}

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			backoffDuration := initialBackoff * time.Duration(1<<uint(attempt-1))
			slog.Info("security: retrying request", "attempt", attempt, "backoff", backoffDuration)
			time.Sleep(backoffDuration)
		}

		sc, err := performSecurityContextAttempt(url, payloadBytes, attempt)
		if err != nil {
			lastErr = err
			continue
		}

		return sc, nil
	}

	slog.Error("security: all retry attempts failed", "attempts", maxRetries+1, "last_error", lastErr)
	return nil, fmt.Errorf("security: failed after %d attempts: %w", maxRetries+1, lastErr)
}

func NewSecurityContext(tenantId string, userId string) (*SecurityContext, error) {
	if config.Config.LlmServerSecurityMode == "local" {
		return NewSecurityContextForTenantAccountAdmin(tenantId, userId, []string{}), nil
	}
	sc, err := loadSecurityContextFromServicesServer(tenantId, userId)
	return sc, err
}

func GetSystemUserId() string {
	return uuid.Nil.String()
}

// SetTenantIdCacheForTest sets the cache for testing purposes
func SetTenantIdCacheForTest(accountId, tenantId string) {
	tenantCacheMutex.Lock()
	defer tenantCacheMutex.Unlock()
	tenantIdAccountIdCache[accountId] = tenantId
}
