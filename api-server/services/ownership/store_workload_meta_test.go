package ownership

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Pins the sargable query shape: cloud_resource_id = ANY($2::uuid[]) with
// exactly two args, no per-id IN expansion.
func TestLoadWorkloadMetasIsSargableAndSingleArrayParam(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	const tenant = "11111111-1111-1111-1111-111111111111"
	ids := []string{
		"22222222-2222-2222-2222-222222222222",
		"33333333-3333-3333-3333-333333333333",
		"44444444-4444-4444-4444-444444444444",
	}

	mock.ExpectQuery(`cloud_resource_id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(tenant, sqlmock.AnyArg()). // two args only: tenant + the uuid[] — no IN expansion
		WillReturnRows(sqlmock.NewRows([]string{"id", "account", "namespace", "name", "labels"}).
			AddRow("22222222-2222-2222-2222-222222222222", "acct-a", "payments", "api", []byte(`{"team":"payments"}`)).
			AddRow("33333333-3333-3333-3333-333333333333", "acct-b", "billing", "worker", []byte(`{}`)))

	out, err := loadWorkloadMetas(sqlx.NewDb(db, "postgres"), tenant, ids)

	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
	assert.Equal(t, map[string]workloadMeta{
		"22222222-2222-2222-2222-222222222222": {CloudAccountId: "acct-a", Namespace: "payments", Name: "api", Labels: map[string]string{"team": "payments"}},
		"33333333-3333-3333-3333-333333333333": {CloudAccountId: "acct-b", Namespace: "billing", Name: "worker", Labels: map[string]string{}},
	}, out)
}

// No ids -> no query at all (unchanged fast-out).
func TestLoadWorkloadMetasEmptyIdsRunsNoQuery(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	out, err := loadWorkloadMetas(sqlx.NewDb(db, "postgres"), "11111111-1111-1111-1111-111111111111", nil)

	require.NoError(t, err)
	assert.Empty(t, out)
	require.NoError(t, mock.ExpectationsWereMet()) // no ExpectQuery registered => a query would fail
}
