package hpa

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testTenant  = "11111111-1111-1111-1111-111111111111"
	otherTenant = "22222222-2222-2222-2222-222222222222"
	testAccount = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	otherAcct   = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
)

// Which rows a sync changes, and the status readers derive from them, are decided in
// SQL over jsonb, so these run against a real Postgres. The table shapes mirror the
// columns the statements touch; the migration under test is the shipped file.
//
// Named _DB so the "PR lifecycle sweeps (real Postgres)" job's -run '_DB$' filter
// picks them up. Skipped locally unless a database is configured.
func syncTestDB(t *testing.T) *sqlx.DB {
	t.Helper()

	dsn := os.Getenv("APP_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_POSTGRES_DSN")
	}
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but neither APP_DATABASE_URL nor TEST_POSTGRES_DSN is: " +
				"this suite must not be skipped in the job that exists to run it")
		}
		t.Skip("no database configured; export APP_DATABASE_URL to run this suite")
	}

	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	schema := fmt.Sprintf("hpa_sync_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	_, err = admin.Exec(fmt.Sprintf(`CREATE SCHEMA %s`, schema))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema))
		_ = admin.Close()
	})

	// The search_path goes in the DSN so that it holds on every pooled connection:
	// the lock test needs more than one.
	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	db, err := sqlx.Connect("postgres", parsed.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.Exec(`
		CREATE TABLE k8s_workloads (
			tenant_id uuid NOT NULL,
			cloud_account_id uuid NOT NULL,
			cloud_resource_id uuid NOT NULL DEFAULT gen_random_uuid(),
			namespace text NOT NULL,
			name text NOT NULL,
			kind text NOT NULL,
			meta jsonb,
			PRIMARY KEY (tenant_id, cloud_account_id, cloud_resource_id)
		);
		CREATE TABLE cloud_accounts (id uuid PRIMARY KEY, tenant uuid, cloud_provider text, status text);
		CREATE TABLE agent (
			cloud_account_id uuid,
			type text,
			status text,
			last_connected_at timestamp,
			connection_status jsonb
		);`)
	require.NoError(t, err)

	files, err := filepath.Glob("../../migrations/migrations/app/*_k8s_workload_hpa.up.sql")
	require.NoError(t, err)
	require.Len(t, files, 1)
	migration, err := os.ReadFile(files[0])
	require.NoError(t, err)
	_, err = db.Exec(strings.ReplaceAll(string(migration), "public.k8s_workloads", "k8s_workloads"))
	require.NoError(t, err)
	return db
}

func addWorkload(t *testing.T, db *sqlx.DB, tenant, accountId, namespace, kind, name string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO k8s_workloads (tenant_id, cloud_account_id, namespace, kind, name) VALUES ($1, $2, $3, $4, $5)`,
		tenant, accountId, namespace, kind, name)
	require.NoError(t, err)
}

func addAgent(t *testing.T, db *sqlx.DB, accountId, agentType, connectionStatus string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO agent (cloud_account_id, type, status, last_connected_at, connection_status) VALUES ($1, $2, 'CONNECTED', now(), $3::jsonb)`,
		accountId, agentType, connectionStatus)
	require.NoError(t, err)
}

func storedName(t *testing.T, db *sqlx.DB, tenant, accountId, name string) *string {
	t.Helper()
	var got *string
	require.NoError(t, db.Get(&got, `SELECT hpa->>'name' FROM k8s_workloads WHERE tenant_id = $1 AND cloud_account_id = $2 AND name = $3`,
		tenant, accountId, name))
	return got
}

func connectionStatus(t *testing.T, db *sqlx.DB, accountId, agentType string) map[string]any {
	t.Helper()
	var raw []byte
	require.NoError(t, db.Get(&raw, `SELECT connection_status FROM agent WHERE cloud_account_id = $1 AND type = $2`, accountId, agentType))
	status := map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &status))
	return status
}

func replying(reply map[string]any, err error) fetchFunc {
	return func(context.Context, string) (map[string]any, error) { return reply, err }
}

func hpaItem(hpaName, target string, maxReplicas int) string {
	return fmt.Sprintf(`{"metadata": {"name": %q, "namespace": "shop"}, "spec": {"scale_target_ref": {"kind": "Deployment", "name": %q}, "min_replicas": 1, "max_replicas": %d, "metrics": [{"type": "Resource", "resource": {"name": "cpu", "target": {"type": "Utilization", "average_utilization": 70}}}]}}`,
		hpaName, target, maxReplicas)
}

var testAcc = account{AccountId: testAccount, TenantId: testTenant}

func TestSyncAccount_WritesOnlyWhatChanged_DB(t *testing.T) {
	db := syncTestDB(t)
	ctx := context.Background()
	addWorkload(t, db, testTenant, testAccount, "shop", "Deployment", "web")
	addWorkload(t, db, testTenant, testAccount, "shop", "Deployment", "api")
	addWorkload(t, db, testTenant, testAccount, "shop", "StatefulSet", "db")
	addWorkload(t, db, testTenant, otherAcct, "shop", "Deployment", "web")
	addWorkload(t, db, otherTenant, testAccount, "shop", "Deployment", "web")
	addAgent(t, db, testAccount, "k8s", `{"relayConnection": true, "healthCheckedAt": "keep-me"}`)
	addAgent(t, db, testAccount, "proxy", `{"untouched": true}`)

	reply := agentReply(t, "["+hpaItem("web-hpa", "web", 5)+","+hpaItem("api-hpa", "api", 5)+","+hpaItem("gone-hpa", "not-in-inventory", 5)+"]")
	require.NoError(t, syncAccount(ctx, slog.Default(), db, testAcc, replying(reply, nil)))

	assert.Equal(t, "web-hpa", *storedName(t, db, testTenant, testAccount, "web"))
	assert.Equal(t, "api-hpa", *storedName(t, db, testTenant, testAccount, "api"))
	assert.Nil(t, storedName(t, db, testTenant, testAccount, "db"), "untargeted workload")
	assert.Nil(t, storedName(t, db, testTenant, otherAcct, "web"), "same name on another account")
	assert.Nil(t, storedName(t, db, otherTenant, testAccount, "web"), "same name on another tenant")

	status := connectionStatus(t, db, testAccount, "k8s")
	assert.NotEmpty(t, status["hpa_synced_at"])
	assert.Equal(t, true, status["hpa_supported"])
	assert.Equal(t, true, status["relayConnection"], "keys other services own survive the merge")
	assert.Equal(t, "keep-me", status["healthCheckedAt"])
	assert.Equal(t, map[string]any{"untouched": true}, connectionStatus(t, db, testAccount, "proxy"))

	// An unchanged HPA must not write the row: the updated_at trigger would bump it.
	versions := func() string {
		var got string
		require.NoError(t, db.Get(&got, `SELECT string_agg(xmin::text, ',' ORDER BY name) FROM k8s_workloads WHERE cloud_account_id = $1 AND tenant_id = $2`, testAccount, testTenant))
		return got
	}
	before := versions()
	require.NoError(t, syncAccount(ctx, slog.Default(), db, testAcc, replying(reply, nil)))
	assert.Equal(t, before, versions())

	// A changed HPA is rewritten; a removed one is nulled.
	reply = agentReply(t, "["+hpaItem("web-hpa", "web", 9)+"]")
	require.NoError(t, syncAccount(ctx, slog.Default(), db, testAcc, replying(reply, nil)))
	var maxReplicas int
	require.NoError(t, db.Get(&maxReplicas, `SELECT (hpa->>'max')::int FROM k8s_workloads WHERE cloud_account_id = $1 AND tenant_id = $2 AND name = 'web'`, testAccount, testTenant))
	assert.Equal(t, 9, maxReplicas)
	assert.Nil(t, storedName(t, db, testTenant, testAccount, "api"), "HPA removed from the cluster")

	// A cluster that has no HPAs left clears its own rows and nobody else's.
	_, err := db.Exec(`UPDATE k8s_workloads SET hpa = '{"name": "keep"}' WHERE (tenant_id, cloud_account_id) IN (($1, $2), ($3, $4))`,
		testTenant, otherAcct, otherTenant, testAccount)
	require.NoError(t, err)
	require.NoError(t, syncAccount(ctx, slog.Default(), db, testAcc, replying(agentReply(t, `[]`), nil)))
	assert.Nil(t, storedName(t, db, testTenant, testAccount, "web"))
	assert.Equal(t, "keep", *storedName(t, db, testTenant, otherAcct, "web"))
	assert.Equal(t, "keep", *storedName(t, db, otherTenant, testAccount, "web"))
}

func TestSyncAccount_FailureLeavesRowsAlone_DB(t *testing.T) {
	tests := []struct {
		name      string
		fetch     fetchFunc
		wantError string
	}{
		{"relay error", replying(nil, errors.New("agent not connected")), "agent not connected"},
		{"agent error", replying(agentError(504, "task timeout"), nil), "agent error (status 504): task timeout"},
		{"reply without findings", replying(map[string]any{"data": map[string]any{"success": true}}, nil), "reply has no evidence"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := syncTestDB(t)
			ctx := context.Background()
			addWorkload(t, db, testTenant, testAccount, "shop", "Deployment", "web")
			addAgent(t, db, testAccount, "k8s", `{}`)
			require.NoError(t, syncAccount(ctx, slog.Default(), db, testAcc, replying(agentReply(t, "["+hpaItem("web-hpa", "web", 5)+"]"), nil)))
			syncedAt := connectionStatus(t, db, testAccount, "k8s")["hpa_synced_at"]

			require.Error(t, syncAccount(ctx, slog.Default(), db, testAcc, tt.fetch))

			assert.Equal(t, "web-hpa", *storedName(t, db, testTenant, testAccount, "web"))
			status := connectionStatus(t, db, testAccount, "k8s")
			assert.Equal(t, tt.wantError, status["hpa_sync_error"])
			assert.Equal(t, syncedAt, status["hpa_synced_at"], "only the error is stamped")
			assert.Equal(t, true, status["hpa_supported"])

			require.NoError(t, syncAccount(ctx, slog.Default(), db, testAcc, replying(agentReply(t, "["+hpaItem("web-hpa", "web", 5)+"]"), nil)))
			assert.Nil(t, connectionStatus(t, db, testAccount, "k8s")["hpa_sync_error"], "a later success clears it")
		})
	}
}

func TestSyncAccount_UnsupportedAndRecovery_DB(t *testing.T) {
	tests := []struct {
		name       string
		reply      map[string]any
		wantReason string
	}{
		{"old agent", agentError(404, "action not registered: get_resource"), reasonAgent},
		{"no RBAC", agentError(500, `list horizontalpodautoscalers: horizontalpodautoscalers.autoscaling is forbidden: User "x" cannot list resource`), reasonRBAC},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := syncTestDB(t)
			ctx := context.Background()
			addWorkload(t, db, testTenant, testAccount, "shop", "Deployment", "web")
			addAgent(t, db, testAccount, "k8s", `{"hpa_sync_error": "earlier failure"}`)

			require.Error(t, syncAccount(ctx, slog.Default(), db, testAcc, replying(tt.reply, nil)))

			status := connectionStatus(t, db, testAccount, "k8s")
			assert.Equal(t, false, status["hpa_supported"])
			assert.Equal(t, tt.wantReason, status["hpa_unsupported_reason"])
			assert.Nil(t, status["hpa_sync_error"], "the reason explains the state now")
			assert.Nil(t, status["hpa_synced_at"])

			require.NoError(t, syncAccount(ctx, slog.Default(), db, testAcc, replying(agentReply(t, `[]`), nil)))
			status = connectionStatus(t, db, testAccount, "k8s")
			assert.Equal(t, true, status["hpa_supported"], "an upgraded agent recovers on its own")
			assert.Nil(t, status["hpa_unsupported_reason"])
		})
	}
}

// A run stopped by its deadline learned nothing about the account.
func TestSyncAccount_DeadlineStampsNothing_DB(t *testing.T) {
	db := syncTestDB(t)
	addAgent(t, db, testAccount, "k8s", `{}`)
	ctx, cancel := context.WithCancel(context.Background())
	fetch := func(context.Context, string) (map[string]any, error) {
		cancel()
		return nil, context.Canceled
	}

	require.Error(t, syncAccount(ctx, slog.Default(), db, testAcc, fetch))
	assert.Empty(t, connectionStatus(t, db, testAccount, "k8s"))
}

// A row discovery inserts while the read is in flight was not in the snapshot, so it
// must read unknown, not absent. The snapshot time is what makes it newer.
func TestSyncAccount_RowInsertedDuringReadIsUnknown_DB(t *testing.T) {
	db := syncTestDB(t)
	addAgent(t, db, testAccount, "k8s", `{}`)
	fetch := func(context.Context, string) (map[string]any, error) {
		addWorkload(t, db, testTenant, testAccount, "shop", "Deployment", "late")
		return agentReply(t, `[]`), nil
	}

	require.NoError(t, syncAccount(context.Background(), slog.Default(), db, testAcc, fetch))

	var got struct {
		Status         string `db:"status"`
		NewerThanStamp bool   `db:"newer_than_stamp"`
	}
	require.NoError(t, db.Get(&got, `
		SELECT fn_k8s_workload_hpa_status(w.hpa, w.created_at, a.connection_status) AS status,
		       w.created_at > (a.connection_status->>'hpa_synced_at')::timestamptz AS newer_than_stamp
		FROM k8s_workloads w JOIN agent a ON a.cloud_account_id = w.cloud_account_id AND a.type = 'k8s'
		WHERE w.name = 'late'`))
	assert.Equal(t, "unknown", got.Status)
	assert.True(t, got.NewerThanStamp, "the stamp is the time before the read, not the commit")
}

func TestWorkloadHPAStatus_DB(t *testing.T) {
	db := syncTestDB(t)
	now := time.Now().UTC()
	synced := func(ago time.Duration) string { return now.Add(-ago).Format(time.RFC3339Nano) }
	hour := time.Hour

	tests := []struct {
		name    string
		hpa     *string
		created time.Time
		agent   *string
		want    string
	}{
		{"no agent row", nil, now.Add(-24 * hour), nil, "unknown"},
		{"never synced", nil, now.Add(-24 * hour), ptr(`{}`), "unknown"},
		{"synced key cleared", nil, now.Add(-24 * hour), ptr(`{"hpa_synced_at": null}`), "unknown"},
		{"sync older than 3h", ptr(`{"name": "h"}`), now.Add(-24 * hour), ptr(fmt.Sprintf(`{"hpa_synced_at": %q}`, synced(4*hour))), "unknown"},
		{"agent unsupported", ptr(`{"name": "h"}`), now.Add(-24 * hour), ptr(fmt.Sprintf(`{"hpa_synced_at": %q, "hpa_supported": false}`, synced(hour))), "unknown"},
		{"row newer than the sync, no hpa", nil, now, ptr(fmt.Sprintf(`{"hpa_synced_at": %q, "hpa_supported": true}`, synced(hour))), "unknown"},
		{"row newer than the sync, with hpa", ptr(`{"name": "h"}`), now, ptr(fmt.Sprintf(`{"hpa_synced_at": %q}`, synced(hour))), "present"},
		{"no hpa, row just inside the margin before the sync", nil, now.Add(-hour - 14*time.Minute), ptr(fmt.Sprintf(`{"hpa_synced_at": %q}`, synced(hour))), "unknown"},
		{"no hpa, row just outside the margin before the sync", nil, now.Add(-hour - 16*time.Minute), ptr(fmt.Sprintf(`{"hpa_synced_at": %q}`, synced(hour))), "absent"},
		{"with hpa, row inside the margin", ptr(`{"name": "h"}`), now.Add(-hour - 14*time.Minute), ptr(fmt.Sprintf(`{"hpa_synced_at": %q}`, synced(hour))), "present"},
		{"present", ptr(`{"name": "h"}`), now.Add(-24 * hour), ptr(fmt.Sprintf(`{"hpa_synced_at": %q, "hpa_supported": true}`, synced(hour))), "present"},
		{"absent", nil, now.Add(-24 * hour), ptr(fmt.Sprintf(`{"hpa_synced_at": %q, "hpa_supported": true}`, synced(hour))), "absent"},
		{"just inside 3h", nil, now.Add(-24 * hour), ptr(fmt.Sprintf(`{"hpa_synced_at": %q}`, synced(3*hour-time.Minute))), "absent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			require.NoError(t, db.Get(&got, `SELECT fn_k8s_workload_hpa_status($1::jsonb, $2::timestamptz, $3::jsonb)`, tt.hpa, tt.created, tt.agent))
			assert.Equal(t, tt.want, got)
		})
	}
}

func ptr(s string) *string { return &s }

func TestListAccounts_DB(t *testing.T) {
	db := syncTestDB(t)
	ctx := context.Background()
	stale := time.Now().Add(-48 * time.Hour).UTC()
	seenNow := fmt.Sprintf(`{"relayLastSeenAt": %q}`, time.Now().UTC().Format(time.RFC3339Nano))
	seenLongAgo := fmt.Sprintf(`{"relayLastSeenAt": %q}`, stale.Format(time.RFC3339Nano))

	add := func(id, provider, accountStatus, agentType, agentStatus string, lastConnected *time.Time, connection string) {
		_, err := db.Exec(`INSERT INTO cloud_accounts (id, tenant, cloud_provider, status) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
			id, testTenant, provider, accountStatus)
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO agent (cloud_account_id, type, status, last_connected_at, connection_status) VALUES ($1, $2, $3, $4, $5::jsonb)`,
			id, agentType, agentStatus, lastConnected, connection)
		require.NoError(t, err)
	}
	fresh := time.Now().UTC()
	const (
		freshSession = "00000000-0000-0000-0000-000000000001"
		longSession  = "00000000-0000-0000-0000-000000000002"
		silent       = "00000000-0000-0000-0000-000000000003"
		disconnected = "00000000-0000-0000-0000-000000000004"
		inactive     = "00000000-0000-0000-0000-000000000005"
		notK8s       = "00000000-0000-0000-0000-000000000006"
		proxyOnly    = "00000000-0000-0000-0000-000000000007"
		neverStamped = "00000000-0000-0000-0000-000000000008"
	)
	add(freshSession, "K8s", "active", "k8s", "CONNECTED", &fresh, `{}`)
	add(longSession, "K8s", "active", "k8s", "CONNECTED", &stale, seenNow)
	add(silent, "K8s", "active", "k8s", "CONNECTED", &stale, seenLongAgo)
	add(disconnected, "K8s", "active", "k8s", "NOT_CONNECTED", &fresh, seenNow)
	add(inactive, "K8s", "disabled", "k8s", "CONNECTED", &fresh, seenNow)
	add(notK8s, "AWS", "active", "k8s", "CONNECTED", &fresh, seenNow)
	add(proxyOnly, "K8s", "active", "proxy", "CONNECTED", &fresh, seenNow)
	add(neverStamped, "K8s", "active", "k8s", "CONNECTED", nil, `{}`)

	ids := func(accounts []account) []string {
		out := make([]string, 0, len(accounts))
		for _, acc := range accounts {
			out = append(out, acc.AccountId)
		}
		return out
	}

	all, err := listAccounts(ctx, db, nil)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{freshSession, longSession}, ids(all), "a session older than a day stays in while the relay still sees it")

	filtered, err := listAccounts(ctx, db, []string{longSession, silent})
	require.NoError(t, err)
	assert.Equal(t, []string{longSession}, ids(filtered), "a filter narrows selection, it does not bypass it")

	_, err = db.Exec(`UPDATE agent SET connection_status = connection_status || '{"hpa_supported": false, "hpa_unsupported_reason": "rbac", "hpa_sync_error": "boom"}' WHERE cloud_account_id = $1`, freshSession)
	require.NoError(t, err)
	state, err := listAccounts(ctx, db, []string{freshSession})
	require.NoError(t, err)
	require.Len(t, state, 1)
	assert.Equal(t, account{AccountId: freshSession, TenantId: testTenant, Supported: "false", UnsupportedReason: "rbac", SyncError: "boom"}, state[0])
}

func TestTrySyncLock_SecondRunExits_DB(t *testing.T) {
	db := syncTestDB(t)
	ctx := context.Background()

	unlock, ok, err := trySyncLock(ctx, db)
	require.NoError(t, err)
	require.True(t, ok)

	_, ok, err = trySyncLock(ctx, db)
	require.NoError(t, err)
	assert.False(t, ok, "a second run must not start while one holds the lock")

	unlock()
	unlock2, ok, err := trySyncLock(ctx, db)
	require.NoError(t, err)
	assert.True(t, ok, "the lock is free again after a run")
	unlock2()
}

func TestSyncAccounts_ContinuesPastAFailedAccount_DB(t *testing.T) {
	db := syncTestDB(t)
	addAgent(t, db, testAccount, "k8s", `{}`)
	addAgent(t, db, otherAcct, "k8s", `{}`)
	empty := agentReply(t, `[]`)
	fetch := func(_ context.Context, accountId string) (map[string]any, error) {
		if accountId == testAccount {
			return nil, errors.New("relay: request timeout")
		}
		return empty, nil
	}

	syncAccounts(context.Background(), slog.Default(), db, []account{testAcc, {AccountId: otherAcct, TenantId: testTenant}}, fetch)

	assert.Equal(t, "relay: request timeout", connectionStatus(t, db, testAccount, "k8s")["hpa_sync_error"])
	assert.NotEmpty(t, connectionStatus(t, db, otherAcct, "k8s")["hpa_synced_at"])
}

func addWorkloadWithHPA(t *testing.T, db *sqlx.DB, id, hpaJSON string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO k8s_workloads (tenant_id, cloud_account_id, cloud_resource_id, namespace, kind, name, hpa, meta, created_at)
		VALUES ($1, $2, $3, 'shop', 'Deployment', 'web', $4::jsonb, $5::jsonb, now() - interval '1 day')`,
		testTenant, testAccount, id, hpaJSON,
		`{"controller": "owner", "controllerKind": "Rollout", "config": {"containers": [{"name": "app", "resources": {"requests": {"cpu": "500m"}}}]}}`)
	require.NoError(t, err)
}

func TestLoadHold_DB(t *testing.T) {
	const (
		held    = "cccccccc-cccc-cccc-cccc-cccccccccccc"
		noHPA   = "dddddddd-dddd-dddd-dddd-dddddddddddd"
		missing = "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"
	)
	spec := `{"name": "web", "min": 2, "max": 10, "metrics": [{"type": "Resource", "resource": "cpu", "target_type": "Utilization", "target": 70}]}`
	fresh := fmt.Sprintf(`{"hpa_synced_at": %q}`, time.Now().UTC().Format(time.RFC3339))
	stale := fmt.Sprintf(`{"hpa_synced_at": %q}`, time.Now().Add(-4*time.Hour).UTC().Format(time.RFC3339))
	ctx := context.Background()

	t.Run("present holds by the row's id, whatever its owner", func(t *testing.T) {
		db := syncTestDB(t)
		addAgent(t, db, testAccount, "k8s", fresh)
		addWorkloadWithHPA(t, db, held, spec)

		hold, err := loadHold(ctx, db, testTenant, testAccount, held)

		require.NoError(t, err)
		assert.True(t, hold.Held("app", "cpu"))
		assert.False(t, hold.Held("app", "memory"))
		assert.Equal(t, "web", hold.HPAName())
		request, _, ok := hold.Current("app", "cpu")
		assert.True(t, ok)
		assert.Equal(t, "500m", request)
	})

	t.Run("a stale sync holds nothing", func(t *testing.T) {
		db := syncTestDB(t)
		addAgent(t, db, testAccount, "k8s", stale)
		addWorkloadWithHPA(t, db, held, spec)

		hold, err := loadHold(ctx, db, testTenant, testAccount, held)

		require.NoError(t, err)
		assert.False(t, hold.Held("app", "cpu"))
		request, _, ok := hold.Current("app", "cpu")
		assert.True(t, ok, "an apply still needs what the workload runs with")
		assert.Equal(t, "500m", request)
	})

	t.Run("no HPA and no row hold nothing", func(t *testing.T) {
		db := syncTestDB(t)
		addAgent(t, db, testAccount, "k8s", fresh)
		_, err := db.Exec(`INSERT INTO k8s_workloads (tenant_id, cloud_account_id, cloud_resource_id, namespace, kind, name, meta, created_at)
			VALUES ($1, $2, $3, 'shop', 'Deployment', 'api', '{}', now() - interval '1 day')`, testTenant, testAccount, noHPA)
		require.NoError(t, err)

		for _, id := range []string{noHPA, missing} {
			hold, err := loadHold(ctx, db, testTenant, testAccount, id)
			require.NoError(t, err)
			assert.False(t, hold.Held("app", "cpu"))
		}
	})
}
