package user

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const listTenantsCaller = "bbbbbbbb-0000-0000-0000-0000000000a1"

// users_list_tenants is tenant-agnostic, so any signed-in user reaches it: a
// non-super-admin's lookup is bound to their own user id, so another user's
// username returns no tenants.
func TestListUserTenantsIsBoundToTheCaller(t *testing.T) {
	mock := mockMetastore(t)
	mock.ExpectQuery(`WHERE u.username = \$1 AND u.id = \$2 ORDER BY t.name`).
		WithArgs("someone-else@example.com", listTenantsCaller).
		WillReturnRows(sqlmock.NewRows([]string{"name"}))

	ctx := callerWith(t, `{"TenantId":"`+beeTenant+`","UserId":"`+listTenantsCaller+`","Roles":["tenant_admin"]}`)
	items, err := ListUserTenants(ctx, UserTenantsListRequest{Username: "someone-else@example.com"})

	require.NoError(t, err)
	assert.Empty(t, items)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestListUserTenantsSuperAdminMayLookUpAnyUser(t *testing.T) {
	mock := mockMetastore(t)
	mock.ExpectQuery(`WHERE u.username = \$1 ORDER BY t.name`).
		WithArgs("someone-else@example.com").
		WillReturnRows(sqlmock.NewRows([]string{"name"}).AddRow("acme"))

	ctx := callerWith(t, `{"UserId":"`+listTenantsCaller+`","Roles":["super_admin"]}`)
	items, err := ListUserTenants(ctx, UserTenantsListRequest{Username: "someone-else@example.com"})

	require.NoError(t, err)
	assert.Len(t, items, 1)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestListUserTenantsRefusesACallerWithoutAUser(t *testing.T) {
	mock := mockMetastore(t)
	ctx := callerWith(t, `{"TenantId":"`+beeTenant+`","Roles":["tenant_admin"]}`)

	_, err := ListUserTenants(ctx, UserTenantsListRequest{Username: "someone@example.com"})

	assert.EqualError(t, err, "unauthorized")
	assert.NoError(t, mock.ExpectationsWereMet())
}
