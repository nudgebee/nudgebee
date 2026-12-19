package spend

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// database/sql, not sqlx: importing sqlx here turns sqlclosecheck on for this package.
func openCostAccountsTestDB(t *testing.T) *sql.DB {
	t.Helper()

	dsn := os.Getenv("APP_DATABASE_URL")
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}

	admin, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	schema := fmt.Sprintf("opencost_accounts_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	_, err = admin.Exec(fmt.Sprintf(`CREATE SCHEMA %s`, schema))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema))
		_ = admin.Close()
	})

	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	db, err := sql.Open("postgres", parsed.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.Exec(`
		CREATE TABLE cloud_accounts (id uuid PRIMARY KEY, tenant uuid, cloud_provider text, status text);
		CREATE TABLE agent (cloud_account_id uuid, type text, status text, last_connected_at timestamp, connection_status jsonb)`)
	require.NoError(t, err)
	return db
}

func TestOpenCostAccountQueries_DB(t *testing.T) {
	db := openCostAccountsTestDB(t)

	const tenant = "11111111-1111-1111-1111-111111111111"
	fresh := time.Now().UTC()
	stale := fresh.Add(-48 * time.Hour)
	seenNow := fmt.Sprintf(`"relayLastSeenAt": %q`, fresh.Format(time.RFC3339Nano))
	seenLongAgo := fmt.Sprintf(`"relayLastSeenAt": %q`, stale.Format(time.RFC3339Nano))

	add := func(id, agentType, agentStatus string, lastConnected *time.Time, connection string) {
		_, err := db.Exec(`INSERT INTO cloud_accounts (id, tenant, cloud_provider, status) VALUES ($1, $2, 'K8s', 'active') ON CONFLICT DO NOTHING`, id, tenant)
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO agent (cloud_account_id, type, status, last_connected_at, connection_status) VALUES ($1, $2, $3, $4, $5::jsonb)`,
			id, agentType, agentStatus, lastConnected, connection)
		require.NoError(t, err)
	}
	const (
		freshSession  = "00000000-0000-0000-0000-000000000001"
		longSession   = "00000000-0000-0000-0000-000000000002"
		silent        = "00000000-0000-0000-0000-000000000003"
		disconnected  = "00000000-0000-0000-0000-000000000004"
		ownOpenCost   = "00000000-0000-0000-0000-000000000005"
		liveProxyOnly = "00000000-0000-0000-0000-000000000006"
	)
	add(freshSession, "k8s", "CONNECTED", &fresh, `{}`)
	add(longSession, "k8s", "CONNECTED", &stale, `{`+seenNow+`}`)
	add(silent, "k8s", "CONNECTED", &stale, `{`+seenLongAgo+`}`)
	add(disconnected, "k8s", "NOT_CONNECTED", &fresh, `{`+seenNow+`}`)
	add(ownOpenCost, "k8s", "CONNECTED", &stale, `{`+seenNow+`, "opencostConnection": "true"}`)
	add(liveProxyOnly, "k8s", "CONNECTED", &stale, `{`+seenLongAgo+`}`)
	add(liveProxyOnly, "proxy", "CONNECTED", &fresh, `{`+seenNow+`}`)

	selected := func(query string, args ...any) []string {
		var ids []string
		require.NoError(t, db.QueryRow(`SELECT array_agg(cloud_account_id) FROM (`+query+`) q`, args...).Scan(pq.Array(&ids)))
		return ids
	}

	assert.ElementsMatch(t, []string{freshSession, longSession}, selected(activeK8sAccountsQuery),
		"a long session stays in; in-cluster OpenCost and a live proxy row beside a silent agent do not qualify")

	assert.Equal(t, []string{longSession}, selected(activeK8sAccountsByIdQuery, pq.Array([]string{longSession, silent, ownOpenCost})),
		"naming an account narrows selection, it does not bypass it")
}
