package tenant

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"os"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	ffTenant  = "00000000-0000-0000-0000-000000000001"
	ffAccount = "00000000-0000-0000-0000-000000000002"
)

// Package-level sqlmock — the DatabaseManager cache (global) keeps pointing
// at one handle for the whole run. The existing TestDeleteTenant in this
// package gates on TEST_DELETE_TENANT_ID via testenv.RequireEnv and skips
// when unset, so it doesn't try to issue real SQL against the mock.
var (
	ffMockDB sqlmock.Sqlmock
	ffRawDB  interface{ Close() error }
)

func TestMain(m *testing.M) {
	rawDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	if err != nil {
		slog.Error("feature_flag_test: sqlmock.New failed", "error", err)
		os.Exit(1)
	}
	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: sqlx.NewDb(rawDB, "postgresql")}, nil
	})
	ffMockDB = mock
	ffRawDB = rawDB

	code := m.Run()
	_ = ffRawDB.Close()
	os.Exit(code)
}

const (
	accountQueryAPI = "SELECT status FROM feature_flag WHERE feature_id = $1 AND tenant_id = $2::uuid AND account_id = $3::uuid"
	tenantQueryAPI  = "SELECT status FROM feature_flag WHERE feature_id = $1 AND tenant_id = $2::uuid AND account_id IS NULL"
)

// Each test uses a unique feature id so the package-level featureFlagCache
// can't bleed values between tests.

func TestIsFeatureEnabledByDefaultForAccount_EmptyTenantId(t *testing.T) {
	enabled := IsFeatureEnabledByDefaultForAccount(nil, "", ffAccount, "TEST_FF_EMPTY_TENANT")
	assert.True(t, enabled, "empty tenantId must default to enabled with no DB call")
}

func TestIsFeatureEnabledByDefaultForAccount_AccountDisabledWins(t *testing.T) {
	feature := "TEST_FF_ACCOUNT_DISABLED"
	ffMockDB.ExpectQuery(accountQueryAPI).
		WithArgs(feature, ffTenant, ffAccount).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("disabled"))

	enabled := IsFeatureEnabledByDefaultForAccount(nil, ffTenant, ffAccount, feature)
	assert.False(t, enabled, "account-scoped 'disabled' row must turn the feature off")
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledByDefaultForAccount_AccountEnabledWins(t *testing.T) {
	feature := "TEST_FF_ACCOUNT_ENABLED"
	ffMockDB.ExpectQuery(accountQueryAPI).
		WithArgs(feature, ffTenant, ffAccount).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("enabled"))

	enabled := IsFeatureEnabledByDefaultForAccount(nil, ffTenant, ffAccount, feature)
	assert.True(t, enabled, "account-scoped 'enabled' row keeps feature on")
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledByDefaultForAccount_FallsBackToTenant(t *testing.T) {
	feature := "TEST_FF_TENANT_FALLBACK"
	ffMockDB.ExpectQuery(accountQueryAPI).
		WithArgs(feature, ffTenant, ffAccount).
		WillReturnError(errors.New("sql: no rows in result set"))
	ffMockDB.ExpectQuery(tenantQueryAPI).
		WithArgs(feature, ffTenant).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("disabled"))

	enabled := IsFeatureEnabledByDefaultForAccount(nil, ffTenant, ffAccount, feature)
	assert.False(t, enabled, "tenant 'disabled' honored when no account row exists")
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledByDefaultForAccount_NoRowsDefaultsEnabled(t *testing.T) {
	feature := "TEST_FF_NO_ROWS"
	ffMockDB.ExpectQuery(accountQueryAPI).
		WithArgs(feature, ffTenant, ffAccount).
		WillReturnError(errors.New("sql: no rows in result set"))
	ffMockDB.ExpectQuery(tenantQueryAPI).
		WithArgs(feature, ffTenant).
		WillReturnError(errors.New("sql: no rows in result set"))

	enabled := IsFeatureEnabledByDefaultForAccount(nil, ffTenant, ffAccount, feature)
	assert.True(t, enabled, "no row anywhere must default to enabled")
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledByDefaultForAccount_EmptyAccountDelegatesTenantOnly(t *testing.T) {
	feature := "TEST_FF_EMPTY_ACCOUNT"
	// Empty accountId → call delegates to IsFeatureEnabledByDefault, which
	// hits only the tenant query.
	ffMockDB.ExpectQuery(tenantQueryAPI).
		WithArgs(feature, ffTenant).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("enabled"))

	enabled := IsFeatureEnabledByDefaultForAccount(nil, ffTenant, "", feature)
	assert.True(t, enabled)
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledByDefaultForAccount_NoRowCachesSentinel(t *testing.T) {
	feature := "TEST_FF_SENTINEL_CACHE"
	// First call: no account row (real sql.ErrNoRows so errors.Is matches the
	// sentinel-cache branch) → tenant query consulted, sentinel cached for
	// the account key.
	ffMockDB.ExpectQuery(accountQueryAPI).
		WithArgs(feature, ffTenant, ffAccount).
		WillReturnError(sql.ErrNoRows)
	ffMockDB.ExpectQuery(tenantQueryAPI).
		WithArgs(feature, ffTenant).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("enabled"))
	_ = IsFeatureEnabledByDefaultForAccount(nil, ffTenant, ffAccount, feature)
	require.NoError(t, ffMockDB.ExpectationsWereMet())

	// Second call: account-level cache returns sentinel → tenant cache also
	// already warm, so neither DB query should fire. No new expectations are
	// queued; any DB roundtrip would surface as an unexpected-query error and
	// fail ExpectationsWereMet on the strict sqlmock matcher.
	enabled := IsFeatureEnabledByDefaultForAccount(nil, ffTenant, ffAccount, feature)
	assert.True(t, enabled, "sentinel cache must short-circuit to tenant scope")
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}

func TestIsFeatureEnabledByDefaultForAccount_CacheHitSkipsDB(t *testing.T) {
	feature := "TEST_FF_CACHE_HIT"
	// First call populates cache.
	ffMockDB.ExpectQuery(accountQueryAPI).
		WithArgs(feature, ffTenant, ffAccount).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("disabled"))
	_ = IsFeatureEnabledByDefaultForAccount(nil, ffTenant, ffAccount, feature)
	require.NoError(t, ffMockDB.ExpectationsWereMet())

	// Second call must hit cache only — no new expectation set, so any DB
	// call would surface as an unexpected query and fail.
	enabled := IsFeatureEnabledByDefaultForAccount(nil, ffTenant, ffAccount, feature)
	assert.False(t, enabled, "cache must replay the first call's result")
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}

func TestFeatureFlagChange_DropsCachedValue(t *testing.T) {
	feature := "TEST_FF_NOTIFY_DROPS_CACHE"
	ffMockDB.ExpectQuery(accountQueryAPI).
		WithArgs(feature, ffTenant, ffAccount).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("disabled"))
	assert.False(t, IsFeatureEnabledByDefaultForAccount(nil, ffTenant, ffAccount, feature))
	require.NoError(t, ffMockDB.ExpectationsWereMet())

	// What another replica's save, or this one's, triggers.
	common.ReplicaBroadcast(context.Background(), common.ChangeFeatureFlag, ffTenant)

	// The cached "disabled" must be gone: the next read goes to the DB and
	// sees the new value.
	ffMockDB.ExpectQuery(accountQueryAPI).
		WithArgs(feature, ffTenant, ffAccount).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("enabled"))
	assert.True(t, IsFeatureEnabledByDefaultForAccount(nil, ffTenant, ffAccount, feature))
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}

func stubCrossAccountLookup(t *testing.T, fn func(string) (string, error)) {
	t.Helper()
	orig := crossAccountStatusLookup
	crossAccountStatusLookup = fn
	t.Cleanup(func() { crossAccountStatusLookup = orig })
}

func TestCrossAccountAllowed(t *testing.T) {
	cases := []struct {
		name    string
		tenant  string
		status  string
		err     error
		allowed bool
	}{
		{"no row is on", "00000000-0000-0000-0000-0000000000c1", "", sql.ErrNoRows, true},
		{"enabled row is on", "00000000-0000-0000-0000-0000000000c2", "enabled", nil, true},
		{"disabled row is off", "00000000-0000-0000-0000-0000000000c3", "disabled", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubCrossAccountLookup(t, func(string) (string, error) { return tc.status, tc.err })
			allowed, err := CrossAccountAllowed(tc.tenant)
			require.NoError(t, err)
			assert.Equal(t, tc.allowed, allowed)
		})
	}
}

func TestCrossAccountAllowed_LookupErrorRefusesWithoutKnownValue(t *testing.T) {
	stubCrossAccountLookup(t, func(string) (string, error) { return "", errors.New("connection refused") })
	allowed, err := CrossAccountAllowed("00000000-0000-0000-0000-0000000000c4")
	assert.Error(t, err)
	assert.False(t, allowed)
	assert.False(t, CrossAccountAllowedOrLog(nil, "00000000-0000-0000-0000-0000000000c4"))
}

func TestCrossAccountAllowed_LookupErrorUsesLastKnownValue(t *testing.T) {
	const tenantID = "00000000-0000-0000-0000-0000000000c5"
	stubCrossAccountLookup(t, func(string) (string, error) { return "disabled", nil })
	allowed, err := CrossAccountAllowed(tenantID)
	require.NoError(t, err)
	require.False(t, allowed)

	_ = featureFlagCache.Clear(context.Background())
	stubCrossAccountLookup(t, func(string) (string, error) { return "", errors.New("connection refused") })
	allowed, err = CrossAccountAllowed(tenantID)
	require.NoError(t, err, "a short outage falls back to the last value read")
	assert.False(t, allowed)
}

func TestCrossAccountAllowed_FlagChangeForgetsLastKnownValue(t *testing.T) {
	const tenantID = "00000000-0000-0000-0000-0000000000c6"
	stubCrossAccountLookup(t, func(string) (string, error) { return "enabled", nil })
	_, _ = CrossAccountAllowed(tenantID)

	clearFeatureFlagCache()
	stubCrossAccountLookup(t, func(string) (string, error) { return "", errors.New("connection refused") })
	allowed, err := CrossAccountAllowed(tenantID)
	assert.Error(t, err, "after a flag change the old value must not be reused")
	assert.False(t, allowed)
}

func TestCrossAccountAccessIsPrivileged(t *testing.T) {
	assert.True(t, isPrivilegedFeatureFlag(FEATURE_CROSS_ACCOUNT_ACCESS))
}

func TestCrossAccountAllowed_EmptyTenantRefuses(t *testing.T) {
	allowed, err := CrossAccountAllowed("")
	assert.Error(t, err)
	assert.False(t, allowed)
}

func TestMayCross_SameAccountDoesNotReadFlag(t *testing.T) {
	stubCrossAccountLookup(t, func(string) (string, error) {
		t.Fatal("flag read for a same-account check")
		return "", nil
	})
	allowed, err := MayCross("00000000-0000-0000-0000-0000000000c7", "acct-a", "acct-a")
	require.NoError(t, err)
	assert.True(t, allowed)
}

func TestMayCross_DifferentAccountsFollowFlag(t *testing.T) {
	cases := []struct {
		name    string
		tenant  string
		status  string
		allowed bool
	}{
		{"on", "00000000-0000-0000-0000-0000000000c8", "enabled", true},
		{"off", "00000000-0000-0000-0000-0000000000c9", "disabled", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubCrossAccountLookup(t, func(string) (string, error) { return tc.status, nil })
			allowed, err := MayCross(tc.tenant, "acct-a", "acct-b")
			require.NoError(t, err)
			assert.Equal(t, tc.allowed, allowed)
			assert.Equal(t, tc.allowed, MayCrossOrLog(nil, tc.tenant, "acct-a", "acct-b"))
		})
	}
}

func TestMayCross_LookupErrorRefuses(t *testing.T) {
	stubCrossAccountLookup(t, func(string) (string, error) { return "", errors.New("connection refused") })
	allowed, err := MayCross("00000000-0000-0000-0000-0000000000ca", "acct-a", "acct-b")
	assert.Error(t, err)
	assert.False(t, allowed)
	assert.False(t, MayCrossOrLog(nil, "00000000-0000-0000-0000-0000000000ca", "acct-a", "acct-b"))
}
