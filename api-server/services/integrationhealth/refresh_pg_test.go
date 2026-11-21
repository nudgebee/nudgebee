package integrationhealth

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// refreshTestDB is a throwaway schema on one pinned connection, holding only the
// columns refreshAccount reads and writes, plus write_log: a trigger appends the
// id of every integrations row an UPDATE touches, in the order it happens.
//
// Named _DB so the services-server DB job's `-run '_DB$'` filter matches. The
// unqualified table names in the production SQL resolve to the throwaway schema
// only, even if the DSN points somewhere it should not.
func refreshTestDB(t *testing.T) *sqlx.DB {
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

	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	// One connection, so SET search_path below holds for every later statement.
	db.SetMaxOpenConns(1)

	schema := fmt.Sprintf("integration_health_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	_, err = db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE; CREATE SCHEMA %s; SET search_path TO %s`,
		schema, schema, schema))
	require.NoError(t, err)

	_, err = db.Exec(`
		CREATE TABLE agent (
			cloud_account_id uuid, type text, status text,
			last_connected_at timestamptz, connection_status jsonb);
		CREATE TABLE integrations (
			id uuid PRIMARY KEY, type text, name text, source text, status text, health jsonb);
		CREATE TABLE integration_config_values (integration_id uuid, name text, value text);
		CREATE TABLE integrations_cloud_accounts (integration_id uuid, cloud_account_id uuid);
		CREATE TABLE integration_health_refresh_queue (cloud_account_id uuid, queued_at timestamptz);
		CREATE TABLE write_log (seq bigserial, id uuid);
		CREATE FUNCTION log_write() RETURNS trigger LANGUAGE plpgsql AS
			$$ BEGIN INSERT INTO write_log (id) VALUES (NEW.id); RETURN NEW; END $$;
		CREATE TRIGGER integrations_write_log AFTER UPDATE ON integrations
			FOR EACH ROW EXECUTE FUNCTION log_write();`)
	require.NoError(t, err)

	var current string
	require.NoError(t, db.QueryRow(`SHOW search_path`).Scan(&current))
	require.Contains(t, current, schema, "search_path must point at the throwaway schema")

	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema))
		_ = db.Close()
	})
	return db
}

// Two accounts that share integrations are refreshed at the same time on
// different pods (the advisory lock is per account). Each refresh updates its
// integrations in one transaction, so both must take the row locks in the same
// order, or one locks X then waits for Y while the other holds Y and waits for
// X: the deadlock #44880 saw on dev. The rows are inserted in descending id
// order, the order a scan returns them, and the refresh must still write them
// in ascending id order.
func TestRefreshAccountWritesIntegrationsInIdOrder_DB(t *testing.T) {
	db := refreshTestDB(t)
	ctx := context.Background()
	const account = "00000000-0000-0000-0000-0000000000aa"

	// The account's own agent reports its Prometheus as reachable, so every
	// agent-registered prometheus integration gets a "connected" entry written.
	_, err := db.Exec(`INSERT INTO agent VALUES ($1::uuid, 'k8s', 'CONNECTED', now(),
		'{"prometheusUrl": "http://prometheus", "prometheusConnection": true, "healthCheckedAt": "2026-11-21T00:00:00Z"}')`, account)
	require.NoError(t, err)

	ids := []string{
		"00000000-0000-0000-0000-000000000005",
		"00000000-0000-0000-0000-000000000004",
		"00000000-0000-0000-0000-000000000003",
		"00000000-0000-0000-0000-000000000002",
		"00000000-0000-0000-0000-000000000001",
	}
	for _, id := range ids {
		_, err = db.Exec(`INSERT INTO integrations VALUES ($1::uuid, 'prometheus', 'prometheus', 'agent', 'enabled', NULL)`, id)
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO integrations_cloud_accounts VALUES ($1::uuid, $2::uuid)`, id, account)
		require.NoError(t, err)
	}
	queuedAt := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	_, err = db.Exec(`INSERT INTO integration_health_refresh_queue VALUES ($1::uuid, $2)`, account, queuedAt)
	require.NoError(t, err)

	require.NoError(t, refreshAccount(ctx, db, queued{AccountId: account, QueuedAt: queuedAt}, queuedAt))

	var written []string
	require.NoError(t, db.Select(&written, `SELECT id::text FROM write_log ORDER BY seq`))
	require.Equal(t, []string{ids[4], ids[3], ids[2], ids[1], ids[0]}, written,
		"every refresh must lock integrations rows in ascending id order")

	var left int
	require.NoError(t, db.Get(&left, `SELECT count(*) FROM integration_health_refresh_queue`))
	require.Zero(t, left, "the refreshed account leaves the queue")
}
