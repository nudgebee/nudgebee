package tenant

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Inactive and disabled accounts are not served, so a tenant-wide cache clear
// lists only the active ones.
func TestGetActiveAccountIdsForTenant_FiltersOnStatus(t *testing.T) {
	ffMockDB.ExpectQuery("SELECT id FROM cloud_accounts WHERE tenant = $1 AND status = 'active'").
		WithArgs("tenant-active").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("acc-1").AddRow("acc-2"))

	ids, err := GetActiveAccountIdsForTenant(nil, "tenant-active")
	require.NoError(t, err)
	assert.Equal(t, []string{"acc-1", "acc-2"}, ids)
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}

// An empty tenant lists nothing and never reaches the database.
func TestGetActiveAccountIdsForTenant_EmptyTenant(t *testing.T) {
	ids, err := GetActiveAccountIdsForTenant(nil, "")
	require.NoError(t, err)
	assert.Nil(t, ids)
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}
