package common

import (
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testFeature = "EVENT_AUTO_AI_SUMMARY"
	testTenant  = "00000000-0000-0000-0000-000000000001"
	testAccount = "00000000-0000-0000-0000-000000000002"
)

// Package-level sqlmock so the DatabaseManager cache (global state) keeps
// pointing at a valid handle for every test. Each test sets its own
// expectations on pkgMock and calls ExpectationsWereMet() at the end.
var (
	pkgMockDB sqlmock.Sqlmock
	pkgRawDB  interface{ Close() error }
)

func TestMain(m *testing.M) {
	// QueryMatcherEqual — sqlmock's default is regex-based, which mangles
	// Postgres $N positional parameters (`$` is a regex anchor).
	rawDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	if err != nil {
		slog.Error("feature_flag_test: sqlmock.New failed", "error", err)
		os.Exit(1)
	}
	RegisterDatabaseManagerHook(Metastore, func() (*DatabaseManager, error) {
		return &DatabaseManager{Db: sqlx.NewDb(rawDB, "postgresql")}, nil
	})
	pkgMockDB = mock
	pkgRawDB = rawDB

	code := m.Run()
	_ = pkgRawDB.Close()
	os.Exit(code)
}

const (
	accountQuery = "SELECT status FROM feature_flag WHERE feature_id = $1 AND tenant_id = $2 AND account_id = $3"
	tenantQuery  = "SELECT status FROM feature_flag WHERE feature_id = $1 AND tenant_id = $2 AND account_id IS NULL"
)

func TestIsFeatureEnabledByDefaultForAccount_EmptyTenantId(t *testing.T) {
	// Guard short-circuits — no DB call expected.
	enabled, err := IsFeatureEnabledByDefaultForAccount(testFeature, "", testAccount)
	require.NoError(t, err)
	assert.True(t, enabled, "empty tenantId must default to enabled")
}

func TestIsFeatureEnabledByDefaultForAccount_AccountDisabledWins(t *testing.T) {
	pkgMockDB.ExpectQuery(accountQuery).
		WithArgs(testFeature, testTenant, testAccount).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("disabled"))

	enabled, err := IsFeatureEnabledByDefaultForAccount(testFeature, testTenant, testAccount)
	require.NoError(t, err)
	assert.False(t, enabled, "account-scoped 'disabled' row must turn the feature off")
	assert.NoError(t, pkgMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledByDefaultForAccount_AccountEnabledWins(t *testing.T) {
	pkgMockDB.ExpectQuery(accountQuery).
		WithArgs(testFeature, testTenant, testAccount).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("enabled"))

	enabled, err := IsFeatureEnabledByDefaultForAccount(testFeature, testTenant, testAccount)
	require.NoError(t, err)
	assert.True(t, enabled, "account-scoped 'enabled' row must keep the feature on")
	assert.NoError(t, pkgMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledByDefaultForAccount_FallsBackToTenant(t *testing.T) {
	pkgMockDB.ExpectQuery(accountQuery).
		WithArgs(testFeature, testTenant, testAccount).
		WillReturnError(errors.New("sql: no rows in result set"))
	pkgMockDB.ExpectQuery(tenantQuery).
		WithArgs(testFeature, testTenant).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("disabled"))

	enabled, err := IsFeatureEnabledByDefaultForAccount(testFeature, testTenant, testAccount)
	require.NoError(t, err)
	assert.False(t, enabled, "tenant-scoped 'disabled' must be honored when no account row exists")
	assert.NoError(t, pkgMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledByDefaultForAccount_NoRowsDefaultsEnabled(t *testing.T) {
	pkgMockDB.ExpectQuery(accountQuery).
		WithArgs(testFeature, testTenant, testAccount).
		WillReturnError(errors.New("sql: no rows in result set"))
	pkgMockDB.ExpectQuery(tenantQuery).
		WithArgs(testFeature, testTenant).
		WillReturnError(errors.New("sql: no rows in result set"))

	enabled, err := IsFeatureEnabledByDefaultForAccount(testFeature, testTenant, testAccount)
	require.NoError(t, err)
	assert.True(t, enabled, "no row anywhere must default to enabled")
	assert.NoError(t, pkgMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledByDefaultForAccount_EmptyAccountSkipsAccountQuery(t *testing.T) {
	// Empty accountId must skip the account query.
	pkgMockDB.ExpectQuery(tenantQuery).
		WithArgs(testFeature, testTenant).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("enabled"))

	enabled, err := IsFeatureEnabledByDefaultForAccount(testFeature, testTenant, "")
	require.NoError(t, err)
	assert.True(t, enabled)
	assert.NoError(t, pkgMockDB.ExpectationsWereMet())
}

// IsFeatureEnabledForAccount is the opt-in, default-DISABLED sibling of
// IsFeatureEnabledByDefaultForAccount above: no row anywhere means false.
// Both lookups are tenant-scoped and the tenant lookup reads only the
// tenant-wide row, so one account's row cannot leak to other accounts.

func TestIsFeatureEnabledForAccount_AccountLevelRowWins(t *testing.T) {
	pkgMockDB.ExpectQuery(accountQuery).
		WithArgs(testFeature, testTenant, testAccount).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("enabled"))

	enabled, err := IsFeatureEnabledForAccount(testFeature, testTenant, testAccount)
	require.NoError(t, err)
	assert.True(t, enabled, "an enabled account-level row must short-circuit true without reaching the tenant fallback")
	assert.NoError(t, pkgMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledForAccount_AccountDisabledOverridesTenantEnabled(t *testing.T) {
	pkgMockDB.ExpectQuery(accountQuery).
		WithArgs(testFeature, testTenant, testAccount).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("disabled"))

	enabled, err := IsFeatureEnabledForAccount(testFeature, testTenant, testAccount)
	require.NoError(t, err)
	assert.False(t, enabled, "an explicit disabled account row must win without consulting the tenant row")
	assert.NoError(t, pkgMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledForAccount_FallsBackToTenantWhenNoAccountRow(t *testing.T) {
	pkgMockDB.ExpectQuery(accountQuery).
		WithArgs(testFeature, testTenant, testAccount).
		WillReturnRows(sqlmock.NewRows([]string{"status"}))
	// Tenant fallback reads only the tenant-wide row (account_id IS NULL), so
	// another account's enabled row in the same tenant is never matched.
	pkgMockDB.ExpectQuery(tenantQuery).
		WithArgs(testFeature, testTenant).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("enabled"))

	enabled, err := IsFeatureEnabledForAccount(testFeature, testTenant, testAccount)
	require.NoError(t, err)
	assert.True(t, enabled, "an enabled tenant-level row must be honored when no account row exists")
	assert.NoError(t, pkgMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledForAccount_NoRowsAnywhereDefaultsDisabled(t *testing.T) {
	pkgMockDB.ExpectQuery(accountQuery).
		WithArgs(testFeature, testTenant, testAccount).
		WillReturnRows(sqlmock.NewRows([]string{"status"}))
	pkgMockDB.ExpectQuery(tenantQuery).
		WithArgs(testFeature, testTenant).
		WillReturnRows(sqlmock.NewRows([]string{"status"}))

	enabled, err := IsFeatureEnabledForAccount(testFeature, testTenant, testAccount)
	require.NoError(t, err)
	assert.False(t, enabled, "opt-in: no row anywhere must default to disabled, unlike the ByDefault variant")
	assert.NoError(t, pkgMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledForAccount_DBErrorFailsClosed(t *testing.T) {
	pkgMockDB.ExpectQuery(accountQuery).
		WithArgs(testFeature, testTenant, testAccount).
		WillReturnError(errors.New("connection reset by peer"))

	enabled, err := IsFeatureEnabledForAccount(testFeature, testTenant, testAccount)
	assert.False(t, enabled, "a real DB error must fail closed (false), not silently default to enabled")
	assert.Error(t, err, "the error must propagate so the caller can distinguish a DB failure from a genuine not-enabled")
	assert.NoError(t, pkgMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabled_ReadsOnlyTenantWideRow(t *testing.T) {
	// The account_id IS NULL filter is the assertion: an account-level enabled
	// row in the same tenant must not turn on a tenant-wide feature.
	pkgMockDB.ExpectQuery("SELECT tenant_id FROM feature_flag WHERE feature_id = $1 and status = 'enabled' and tenant_id = $2 and account_id IS NULL").
		WithArgs(testFeature, testTenant).
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}))

	enabled, err := IsFeatureEnabled(testFeature, testTenant)
	require.NoError(t, err)
	assert.False(t, enabled)
	assert.NoError(t, pkgMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledByDefault(t *testing.T) {
	cases := []struct {
		name string
		rows *sqlmock.Rows
		want bool
	}{
		{"no row is on", sqlmock.NewRows([]string{"status"}), true},
		{"enabled row is on", sqlmock.NewRows([]string{"status"}).AddRow("enabled"), true},
		{"disabled row is off", sqlmock.NewRows([]string{"status"}).AddRow("disabled"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkgMockDB.ExpectQuery(tenantQuery).WithArgs(testFeature, testTenant).WillReturnRows(tc.rows)
			enabled, err := IsFeatureEnabledByDefault(testFeature, testTenant)
			require.NoError(t, err)
			assert.Equal(t, tc.want, enabled)
			assert.NoError(t, pkgMockDB.ExpectationsWereMet())
		})
	}
}

func TestIsFeatureEnabledByDefault_DBErrorReturnsError(t *testing.T) {
	pkgMockDB.ExpectQuery(tenantQuery).WithArgs(testFeature, testTenant).
		WillReturnError(errors.New("connection reset by peer"))

	enabled, err := IsFeatureEnabledByDefault(testFeature, testTenant)
	assert.False(t, enabled)
	assert.Error(t, err)
	assert.NoError(t, pkgMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledByDefault_EmptyTenantFailsClosed(t *testing.T) {
	enabled, err := IsFeatureEnabledByDefault(testFeature, "")
	assert.False(t, enabled)
	assert.Error(t, err)
	assert.NoError(t, pkgMockDB.ExpectationsWereMet())
}

func TestCrossAccountAllowed_CachesAndKeepsLastValueOnError(t *testing.T) {
	calls := 0
	var answer error
	restore := StubCrossAccountReader(func(string) (bool, error) {
		calls++
		return false, answer
	})
	defer restore()
	now := time.Now()
	crossAccountNow = func() time.Time { return now }
	defer func() { crossAccountNow = time.Now }()

	allowed, err := CrossAccountAllowed(testTenant)
	require.NoError(t, err)
	assert.False(t, allowed)
	_, _ = CrossAccountAllowed(testTenant)
	assert.Equal(t, 1, calls, "a second read within the TTL is served from cache")

	now = now.Add(2 * crossAccountCacheTTL)
	answer = errors.New("db down")
	allowed, err = CrossAccountAllowed(testTenant)
	require.NoError(t, err, "a failed lookup falls back to the last value read")
	assert.False(t, allowed)
}

func TestCrossAccountAllowed_RefusesWhenNothingKnown(t *testing.T) {
	restore := StubCrossAccountReader(func(string) (bool, error) { return true, errors.New("db down") })
	defer restore()
	allowed, err := CrossAccountAllowed(testTenant)
	require.Error(t, err)
	assert.False(t, allowed)
	_, err = CrossAccountAllowed("")
	require.Error(t, err)
}

func TestCheckCrossAccount(t *testing.T) {
	restore := StubCrossAccountReader(func(string) (bool, error) { return false, nil })
	assert.NoError(t, CheckCrossAccount(testTenant, testAccount, testAccount), "the origin account is always allowed")
	assert.ErrorIs(t, CheckCrossAccount(testTenant, testAccount, "other"), ErrCrossAccountDisabled)
	restore()
	restore = StubCrossAccountReader(func(string) (bool, error) { return true, nil })
	defer restore()
	assert.NoError(t, CheckCrossAccount(testTenant, testAccount, "other"))
}

func TestCrossAccountAllowed_DefaultOnReader(t *testing.T) {
	crossAccountCache.Clear()
	defer crossAccountCache.Clear()
	pkgMockDB.ExpectQuery(tenantQuery).WithArgs(FeatureCrossAccountAccess, testTenant).
		WillReturnRows(sqlmock.NewRows([]string{"status"}))
	allowed, err := CrossAccountAllowed(testTenant)
	require.NoError(t, err)
	assert.True(t, allowed, "no row means cross-account access stays on")

	crossAccountCache.Clear()
	pkgMockDB.ExpectQuery(tenantQuery).WithArgs(FeatureCrossAccountAccess, testTenant).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("disabled"))
	allowed, err = CrossAccountAllowed(testTenant)
	require.NoError(t, err)
	assert.False(t, allowed)
	require.NoError(t, pkgMockDB.ExpectationsWereMet())
}

func TestCrossAccountAllowedFor_ResolvesTenantFromAccount(t *testing.T) {
	restore := StubCrossAccountReader(func(tenant string) (bool, error) { return tenant != testTenant, nil })
	defer restore()
	prev := accountTenantReader
	reads := 0
	accountTenantReader = func(string) (string, error) { reads++; return testTenant, nil }
	defer func() { accountTenantReader = prev; accountTenantCache.Clear() }()

	allowed, err := CrossAccountAllowedFor("", testAccount)
	require.NoError(t, err)
	assert.False(t, allowed, "the account's own tenant decides")
	_, _ = CrossAccountAllowedFor("", testAccount)
	assert.Equal(t, 1, reads, "the account's tenant is cached")

	accountTenantReader = func(string) (string, error) { return "", errors.New("no row") }
	_, err = CrossAccountAllowedFor("", "unknown-account")
	require.ErrorContains(t, err, "no row", "refuses when the tenant cannot be found, keeping the lookup error")
}
