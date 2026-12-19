package query

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	hpaTestTenant      = "00000000-0000-0000-0000-0000000000aa"
	hpaTestAccount     = "00000000-0000-0000-0000-0000000000a1"
	hpaTestStaleAcct   = "00000000-0000-0000-0000-0000000000a2"
	hpaTestUnsupported = "00000000-0000-0000-0000-0000000000a3"
	hpaTestNoAgent     = "00000000-0000-0000-0000-0000000000a4"
)

func workloadSQL(t *testing.T, request QueryRequest) string {
	t.Helper()
	td, ok := GetTableMetadata("k8s_workloads_v2")
	require.True(t, ok)
	request.Table = "k8s_workloads_v2"
	generated, err := GenerateSqlQuery(superAdminCtx(), "", request, td)
	require.NoError(t, err)
	return generated
}

// The status joins the agent row, so a request that does not read it, such as the
// workload list, must not pay for it.
func TestK8sWorkloadsHpaStatusIsReadOnlyWhenAsked(t *testing.T) {
	where := QueryWhereClause{Binary: BinaryWhereClause{"account_id": {Eq: hpaTestAccount}}}

	list := workloadSQL(t, QueryRequest{Columns: cols("name", "namespace", "kind", "meta"), Where: where})
	assert.NotContains(t, list, "fn_k8s_workload_hpa_status")

	badge := workloadSQL(t, QueryRequest{Columns: cols("hpa", "hpa_status"), Where: where, Limit: 1})
	assert.Contains(t, badge, "fn_k8s_workload_hpa_status")
}

// Runs the generated SQL against the shipped function: whether the agent lookup
// binds to the outer row is only visible on a real Postgres. Accounts differ in
// sync state on purpose, so a lookup that lost its account filter reads another
// account's state.
func TestK8sWorkloadsHpaStatus_DB(t *testing.T) {
	url := os.Getenv("APP_DATABASE_URL")
	if url == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}
	db, err := sqlx.Connect("postgres", url)
	if err != nil {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatalf("REQUIRE_DB_TESTS is set but the database is not accessible: %v", err)
		}
		t.Skipf("skipping: database not accessible: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)

	const schema = "zz_k8s_workloads_hpa_test"
	mustExec := func(q string, args ...any) {
		_, e := db.Exec(q, args...)
		require.NoError(t, e, q)
	}
	drop := func() { _, _ = db.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`) }
	drop()
	t.Cleanup(drop)
	mustExec(`CREATE SCHEMA ` + schema)
	mustExec(`SET search_path TO ` + schema)
	mustExec(`CREATE TABLE k8s_workloads (
		tenant_id uuid NOT NULL, cloud_account_id uuid NOT NULL, cloud_resource_id uuid NOT NULL,
		external_id text, namespace text NOT NULL, name text NOT NULL, kind text NOT NULL, is_active boolean,
		total_pods int, ready_pods int, creation_time timestamp, last_seen timestamp, labels jsonb, meta jsonb,
		updated_at timestamp, PRIMARY KEY (tenant_id, cloud_account_id, cloud_resource_id))`)
	mustExec(`CREATE TABLE agent (cloud_account_id uuid, type text, created_at timestamptz, connection_status jsonb)`)

	files, err := filepath.Glob("../../migrations/migrations/app/*_k8s_workload_hpa.up.sql")
	require.NoError(t, err)
	require.Len(t, files, 1)
	migration, err := os.ReadFile(files[0])
	require.NoError(t, err)
	mustExec(strings.ReplaceAll(string(migration), "public.k8s_workloads", "k8s_workloads"))

	addAgent := func(account, syncedAgo, extra string) {
		mustExec(`INSERT INTO agent (cloud_account_id, type, connection_status) VALUES ($1, 'k8s',
			jsonb_build_object('hpa_synced_at', now() - $2::interval) || $3::jsonb)`, account, syncedAgo, extra)
	}
	addAgent(hpaTestAccount, "5 minutes", `{}`)
	addAgent(hpaTestStaleAcct, "4 hours", `{}`)
	addAgent(hpaTestUnsupported, "5 minutes", `{"hpa_supported": false}`)
	mustExec(`INSERT INTO agent (cloud_account_id, type, connection_status) VALUES ($1, 'relay', '{"hpa_synced_at": "2099-01-01T00:00:00Z"}')`, hpaTestNoAgent)

	const spec = `{"name": "web", "min": 2, "max": 10, "metrics": []}`
	addWorkload := func(id, account, created string, hpa any) {
		mustExec(`INSERT INTO k8s_workloads (tenant_id, cloud_account_id, cloud_resource_id, namespace, name, kind, created_at, hpa)
			VALUES ($1, $2, $3, 'default', 'web', 'Deployment', now() - $4::interval, $5::jsonb)`,
			hpaTestTenant, account, id, created, hpa)
	}

	cases := []struct {
		name, id, account, created string
		hpa                        any
		want                       string
	}{
		{"synced with an HPA", "00000000-0000-0000-0000-000000000001", hpaTestAccount, "1 day", spec, "present"},
		{"synced without one", "00000000-0000-0000-0000-000000000002", hpaTestAccount, "1 day", nil, "absent"},
		{"inserted after the sync", "00000000-0000-0000-0000-000000000003", hpaTestAccount, "1 minute", nil, "unknown"},
		{"stale sync keeps an HPA unknown", "00000000-0000-0000-0000-000000000004", hpaTestStaleAcct, "1 day", spec, "unknown"},
		{"stale sync never reads absent", "00000000-0000-0000-0000-000000000005", hpaTestStaleAcct, "1 day", nil, "unknown"},
		{"agent cannot report HPAs", "00000000-0000-0000-0000-000000000006", hpaTestUnsupported, "1 day", nil, "unknown"},
		{"no k8s agent row", "00000000-0000-0000-0000-000000000007", hpaTestNoAgent, "1 day", nil, "unknown"},
	}
	for _, c := range cases {
		addWorkload(c.id, c.account, c.created, c.hpa)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var row struct {
				HPA    *string `db:"hpa"`
				Status string  `db:"hpa_status"`
			}
			require.NoError(t, db.Get(&row, workloadSQL(t, QueryRequest{
				Columns: cols("hpa", "hpa_status"),
				Where: QueryWhereClause{Binary: BinaryWhereClause{
					"account_id":  {Eq: c.account},
					"resource_id": {Eq: c.id},
				}},
				Limit: 1,
			})))
			assert.Equal(t, c.want, row.Status)
			assert.Equal(t, c.hpa != nil, row.HPA != nil)
		})
	}

	// runbook-server's workload lookup names no columns, so it reads every one.
	t.Run("a request naming no columns still returns the row", func(t *testing.T) {
		rows, err := db.Queryx(workloadSQL(t, QueryRequest{
			Where: QueryWhereClause{Binary: BinaryWhereClause{"account_id": {Eq: hpaTestAccount}, "name": {Eq: "web"}}},
		}))
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		require.True(t, rows.Next())
		got := map[string]any{}
		require.NoError(t, rows.MapScan(got))
		assert.Contains(t, got, "cloud_resource_id")
	})
}
