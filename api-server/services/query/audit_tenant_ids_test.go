package query

import (
	"context"
	"errors"
	"testing"
	"time"

	"nudgebee/services/security"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testOwnTenant   = "11111111-1111-4111-8111-111111111111"
	testOtherTenant = "22222222-2222-4222-8222-222222222222"
	testUserId      = "33333333-3333-4333-8333-333333333333"
)

func tenantCtx(tenantId string) *security.RequestContext {
	return security.NewRequestContext(context.Background(), security.NewSecurityContextForAuditRelay(tenantId, testUserId), nil, nil, nil)
}

// withTenantIds swaps the tenant list loader and empties the cache for one test.
func withTenantIds(t *testing.T, load func() (map[string]struct{}, error)) {
	t.Helper()
	previous := loadAllTenantIds
	loadAllTenantIds = load
	auditTenantIds = tenantIdCache{}
	t.Cleanup(func() {
		loadAllTenantIds = previous
		auditTenantIds = tenantIdCache{}
	})
}

func knownTenants(ids ...string) func() (map[string]struct{}, error) {
	return func() (map[string]struct{}, error) {
		set := map[string]struct{}{}
		for _, id := range ids {
			set[id] = struct{}{}
		}
		return set, nil
	}
}

func TestHideTenantIdsInRows(t *testing.T) {
	withTenantIds(t, knownTenants(testOwnTenant, testOtherTenant))

	rows := []QueryRow{{
		"tenant_id":    testOwnTenant,
		"event_state":  []byte(`{"tenant":"` + testOwnTenant + `","user":"` + testUserId + `"}`),
		"event_attr":   `{"command":"SELECT * FROM tenant WHERE id = '` + "22222222-2222-4222-8222-222222222222" + `'"}`,
		"event_target": "22222222-2222-4222-8222-222222222222",
		"upper":        "KEY 11111111-1111-4111-8111-111111111111/obj",
		"user_id":      testUserId,
		"count":        int64(7),
	}}
	got := hideTenantIdsInRows(tenantCtx(testOwnTenant), rows)[0]

	assert.Equal(t, "hidden", got["tenant_id"])
	assert.Equal(t, []byte(`{"tenant":"hidden","user":"`+testUserId+`"}`), got["event_state"], "[]byte values stay []byte")
	assert.Equal(t, `{"command":"SELECT * FROM tenant WHERE id = 'hidden'"}`, got["event_attr"], "another tenant's id in free text")
	assert.Equal(t, "hidden", got["event_target"])
	assert.Equal(t, "KEY hidden/obj", got["upper"], "matched case-insensitively")
	assert.Equal(t, testUserId, got["user_id"], "ids that are not tenant ids are kept")
	assert.Equal(t, int64(7), got["count"])
}

func TestHideTenantIdsInRows_OwnTenantWithoutTenantList(t *testing.T) {
	withTenantIds(t, func() (map[string]struct{}, error) { return nil, errors.New("metastore down") })

	got := hideTenantIdsInRows(tenantCtx(testOwnTenant), []QueryRow{{"event_target": testOwnTenant, "other": testOtherTenant}})[0]
	assert.Equal(t, "hidden", got["event_target"], "the caller's tenant id is hidden even when the list cannot load")
	assert.Equal(t, testOtherTenant, got["other"])
}

func TestTenantIdCache_ReloadsWhenStaleAndKeepsLastSetOnError(t *testing.T) {
	calls := 0
	fail := false
	withTenantIds(t, func() (map[string]struct{}, error) {
		calls++
		if fail {
			return nil, errors.New("metastore down")
		}
		return map[string]struct{}{testOtherTenant: {}}, nil
	})
	ctx := tenantCtx(testOwnTenant)

	_, ok := auditTenantIds.get(ctx)[testOtherTenant]
	require.True(t, ok)
	auditTenantIds.get(ctx)
	assert.Equal(t, 1, calls, "served from the cache while fresh")

	auditTenantIds.loadedAt = time.Now().Add(-auditTenantIdsTTL - time.Second)
	fail = true
	_, ok = auditTenantIds.get(ctx)[testOtherTenant]
	assert.True(t, ok, "a failed reload keeps the last known set")
	assert.Equal(t, 2, calls)
}

func TestAuditTablesHideTenantIds(t *testing.T) {
	for _, name := range []string{"audits_v2", "audit_groupings_v2"} {
		td, ok := GetTableMetadata(name)
		require.True(t, ok, name)
		require.NotNil(t, td.TransformRows, name)
	}
}

// TestExecuteQueryHidesTenantIdsInAuditRows runs the real ExecuteQuery path
// (SQL generation, execution, paging) against a mocked metastore: rows that
// come back from audits_v2 leave the service without tenant ids.
func TestExecuteQueryHidesTenantIdsInAuditRows(t *testing.T) {
	withTenantIds(t, knownTenants(testOwnTenant, testOtherTenant))
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(string, string) error { return nil })))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	useMetastore(t, sqlx.NewDb(db, "postgresql"))
	mock.ExpectQuery("").WillReturnRows(sqlmock.NewRows([]string{"event_target", "event_state", "user_id"}).
		AddRow(testOwnTenant, `{"tenant":"`+testOtherTenant+`"}`, testUserId))

	resp, err := ExecuteQuery(security.NewRequestContext(context.Background(), security.NewSecurityContextForSuperAdmin(), nil, nil, nil), QueryRequest{
		Table:   "audits_v2",
		Columns: fromStringColsToQueryCols([]string{"event_target", "event_state", "user_id"}),
		Limit:   10,
	})
	require.NoError(t, err)
	require.Empty(t, resp.Errors)
	require.Len(t, resp.Rows, 1)
	assert.Equal(t, "hidden", resp.Rows[0]["event_target"])
	assert.Equal(t, `{"tenant":"hidden"}`, resp.Rows[0]["event_state"])
	assert.Equal(t, testUserId, resp.Rows[0]["user_id"])
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestTenantIdCache_StaleReloadDoesNotBlockOtherCallers(t *testing.T) {
	release := make(chan struct{})
	reloading := make(chan struct{})
	calls := 0
	withTenantIds(t, func() (map[string]struct{}, error) {
		calls++
		if calls == 1 {
			return map[string]struct{}{testOwnTenant: {}}, nil
		}
		close(reloading)
		<-release
		return map[string]struct{}{testOwnTenant: {}, testOtherTenant: {}}, nil
	})
	ctx := tenantCtx(testOwnTenant)
	require.Len(t, auditTenantIds.get(ctx), 1)
	auditTenantIds.loadedAt = time.Now().Add(-auditTenantIdsTTL - time.Second)

	done := make(chan map[string]struct{})
	go func() { done <- auditTenantIds.get(ctx) }()
	<-reloading

	stale := make(chan map[string]struct{})
	go func() { stale <- auditTenantIds.get(ctx) }()
	select {
	case ids := <-stale:
		assert.Len(t, ids, 1, "another caller gets the stale set during the reload")
	case <-time.After(2 * time.Second):
		t.Fatal("a caller waited on the reload")
	}

	close(release)
	assert.Len(t, <-done, 2)
	assert.Len(t, auditTenantIds.get(ctx), 2, "the reloaded set is cached")
	assert.Equal(t, 2, calls)
}
