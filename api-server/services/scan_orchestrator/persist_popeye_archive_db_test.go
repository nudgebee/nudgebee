package scan_orchestrator

import (
	"log/slog"
	"os"
	"testing"

	"nudgebee/services/security"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// TestPersistArchivePopeye_DB runs the popeye archive against a real Postgres,
// because what it must prove is LIKE semantics: "%_misconfigurations" needs a
// character before the underscore, so the bare "misconfigurations" rule name
// only matches through its own clause. sqlmock checks text, not matching.
//
// Runs in a throwaway schema, never the real tables. DB-gated: skips with no
// database, fails in the job that provisions one.
func TestPersistArchivePopeye_DB(t *testing.T) {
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

	const (
		schema  = "zz_popeye_archive_test"
		tenant  = "00000000-0000-0000-0000-00000000000a"
		account = "00000000-0000-0000-0000-0000000000ac"
		other   = "00000000-0000-0000-0000-0000000000ad"
	)

	mustExec := func(q string, args ...any) {
		_, e := db.Exec(q, args...)
		require.NoError(t, e, q)
	}
	drop := func() { _, _ = db.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`) }
	drop()
	t.Cleanup(drop)

	mustExec(`CREATE SCHEMA ` + schema)
	mustExec(`CREATE TABLE ` + schema + `.recommendation (
		id serial PRIMARY KEY, tenant_id uuid, cloud_account_id uuid, category text,
		rule_name text, account_object_id text, status text, updated_at timestamp DEFAULT now())`)

	insertRec := func(acct, category, rule, objectID, status string) {
		mustExec(`INSERT INTO `+schema+`.recommendation
			(tenant_id, cloud_account_id, category, rule_name, account_object_id, status)
			VALUES ($1, $2, $3, $4, $5, $6)`, tenant, acct, category, rule, objectID, status)
	}
	insertRec(account, "Configuration", "deployments_misconfigurations", "shop/Deployment/web", "Open")
	insertRec(account, "Configuration", "pods_misconfigurations", "pods", "Open")
	insertRec(account, "Configuration", "misconfigurations", "shop/Pod/web-abc", "Open")
	insertRec(account, "Configuration", "misconfigurations", "shop/Pod/web-def", "Dismissed")
	insertRec(account, "Configuration", "certificate_expiry", "shop/Certificate/tls", "Open")
	insertRec(account, "Configuration", "xmisconfigurations", "shop/Pod/web-abc", "Open")
	insertRec(account, "Security", "misconfigurations", "shop/Pod/web-abc", "Open")
	insertRec(other, "Configuration", "misconfigurations", "shop/Pod/web-abc", "Open")

	tx, err := db.Beginx()
	require.NoError(t, err)
	_, err = tx.Exec(`SET LOCAL search_path TO ` + schema)
	require.NoError(t, err)
	ctx := security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
	require.NoError(t, persistArchive(tx, ctx, ScanAccount{AccountID: account, TenantID: tenant}, "popeye_scan", Scanner{}, nil))
	require.NoError(t, tx.Commit())

	type row struct {
		Account  string `db:"cloud_account_id"`
		Category string `db:"category"`
		Rule     string `db:"rule_name"`
		ObjectID string `db:"account_object_id"`
		Status   string `db:"status"`
	}
	var rows []row
	require.NoError(t, db.Select(&rows, `SELECT cloud_account_id::text AS cloud_account_id, category, rule_name,
		account_object_id, status FROM `+schema+`.recommendation ORDER BY id`))
	got := map[string]string{}
	for _, r := range rows {
		key := r.Category + " " + r.Rule + " " + r.ObjectID
		if r.Account == other {
			key = "other account " + key
		}
		got[key] = r.Status
	}
	require.Equal(t, map[string]string{
		"Configuration deployments_misconfigurations shop/Deployment/web": "Archive",
		"Configuration pods_misconfigurations pods":                       "Archive",
		"Configuration misconfigurations shop/Pod/web-abc":                "Archive",
		"Configuration misconfigurations shop/Pod/web-def":                "Dismissed", // user-owned state
		"Configuration certificate_expiry shop/Certificate/tls":           "Open",      // another rule
		"Configuration xmisconfigurations shop/Pod/web-abc":               "Open",      // "_" is literal, not a wildcard
		"Security misconfigurations shop/Pod/web-abc":                     "Open",      // another category
		"other account Configuration misconfigurations shop/Pod/web-abc":  "Open",      // another account
	}, got)
}
