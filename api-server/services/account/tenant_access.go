package account

import (
	"fmt"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/google/uuid"
)

// CheckAccountTenantAccess resolves which tenant owns AccountId (a
// cloud_accounts or integrations row — same id space as
// api/account_tenant_floor.go's isTenantAccount, kept as a separate query
// here since that one is a hot, cached, tenant-scoped middleware check and
// this is a cold, user-scoped lookup) and reports whether the calling user is
// a member of that tenant.
//
// Backs the frontend's "this account belongs to tenant X" switch-tenant
// prompt. Returns HasAccess: false, with no other field set, both when
// AccountId doesn't exist and when it belongs to a tenant the caller isn't a
// member of — by construction (both cases are zero rows from the same
// query), not by special-casing, so the response can't be used to enumerate
// other tenants' accounts.
func CheckAccountTenantAccess(ctx *security.RequestContext, request AccountTenantAccessRequest) (AccountTenantAccessResponse, error) {
	if err := common.ValidateStruct(request); err != nil {
		return AccountTenantAccessResponse{}, err
	}
	if _, err := uuid.Parse(request.AccountId); err != nil {
		return AccountTenantAccessResponse{}, nil
	}
	userId := ctx.GetSecurityContext().GetUserId()
	if userId == "" {
		return AccountTenantAccessResponse{}, fmt.Errorf("account: unauthorized, missing user")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return AccountTenantAccessResponse{}, fmt.Errorf("account: failed to get database manager: %w", err)
	}

	// Add a table here whenever a new id space starts appearing under an
	// account_id key, same as account_tenant_floor.go's isTenantAccount.
	var owner []string
	if err := dbms.Db.Select(&owner, `
		SELECT tenant::text FROM cloud_accounts WHERE id = $1::uuid
		UNION ALL
		SELECT tenant_id::text FROM integrations WHERE id = $1::uuid
	`, request.AccountId); err != nil {
		return AccountTenantAccessResponse{}, fmt.Errorf("account: failed to resolve account tenant: %w", err)
	}
	if len(owner) != 1 {
		return AccountTenantAccessResponse{}, nil
	}

	var rows []struct {
		Name string `db:"name"`
	}
	if err := dbms.Db.Select(&rows, `
		SELECT t.name AS name FROM tenant t
		INNER JOIN tenant_users tu ON tu.tenant = t.id
		WHERE t.id = $1::uuid AND tu.user = $2::uuid
	`, owner[0], userId); err != nil {
		return AccountTenantAccessResponse{}, fmt.Errorf("account: failed to check tenant membership: %w", err)
	}
	if len(rows) != 1 {
		return AccountTenantAccessResponse{}, nil
	}

	return AccountTenantAccessResponse{HasAccess: true, TenantId: owner[0], TenantName: rows[0].Name}, nil
}
