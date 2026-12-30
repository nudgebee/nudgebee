package recommendation

import (
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func verticalRightsizingTestDB(t *testing.T) *sqlx.DB {
	t.Helper()

	dsn := os.Getenv("APP_DATABASE_URL")
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}

	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	schema := fmt.Sprintf("vertical_rightsizing_test_%d_%d", os.Getpid(), time.Now().UnixNano())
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
	db, err := sqlx.Connect("postgres", parsed.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.Exec(`
		CREATE TABLE cloud_accounts (id uuid PRIMARY KEY, tenant uuid, cloud_provider text, status text);
		CREATE TABLE agent (cloud_account_id uuid, type text, status text, last_connected_at timestamp, connection_status jsonb)`)
	require.NoError(t, err)
	return db
}

func TestVerticalRightsizingAccountQueries_DB(t *testing.T) {
	db := verticalRightsizingTestDB(t)

	const tenant = "11111111-1111-1111-1111-111111111111"
	fresh := time.Now().UTC()
	stale := fresh.Add(-48 * time.Hour)
	seenNow := fmt.Sprintf(`{"relayLastSeenAt": %q}`, fresh.Format(time.RFC3339Nano))
	seenLongAgo := fmt.Sprintf(`{"relayLastSeenAt": %q}`, stale.Format(time.RFC3339Nano))

	add := func(id, provider, accountStatus, agentType, agentStatus string, lastConnected *time.Time, connection string) {
		_, err := db.Exec(`INSERT INTO cloud_accounts (id, tenant, cloud_provider, status) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
			id, tenant, provider, accountStatus)
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO agent (cloud_account_id, type, status, last_connected_at, connection_status) VALUES ($1, $2, $3, $4, $5::jsonb)`,
			id, agentType, agentStatus, lastConnected, connection)
		require.NoError(t, err)
	}
	const (
		freshSession = "00000000-0000-0000-0000-000000000001"
		longSession  = "00000000-0000-0000-0000-000000000002"
		silent       = "00000000-0000-0000-0000-000000000003"
		disconnected = "00000000-0000-0000-0000-000000000004"
		inactive     = "00000000-0000-0000-0000-000000000005"
		notK8s       = "00000000-0000-0000-0000-000000000006"
		neverStamped = "00000000-0000-0000-0000-000000000007"
		withProxy    = "00000000-0000-0000-0000-000000000008"
	)
	add(freshSession, "K8s", "active", "k8s", "CONNECTED", &fresh, `{}`)
	add(longSession, "K8s", "active", "k8s", "CONNECTED", &stale, seenNow)
	add(silent, "K8s", "active", "k8s", "CONNECTED", &stale, seenLongAgo)
	add(disconnected, "K8s", "active", "k8s", "NOT_CONNECTED", &fresh, seenNow)
	add(inactive, "K8s", "disabled", "k8s", "CONNECTED", &fresh, seenNow)
	add(notK8s, "AWS", "active", "k8s", "CONNECTED", &fresh, seenNow)
	add(neverStamped, "K8s", "active", "k8s", "CONNECTED", nil, `{}`)
	add(withProxy, "K8s", "active", "k8s", "CONNECTED", &stale, seenNow)
	add(withProxy, "K8s", "active", "proxy", "CONNECTED", &fresh, seenNow)

	var all []string
	require.NoError(t, db.Select(&all, `SELECT cloud_account_id FROM (`+verticalRightsizingAccountsQuery+`) q`))
	assert.ElementsMatch(t, []string{freshSession, longSession, withProxy}, all,
		"a session older than a day stays in while the relay still sees it, and an account is listed once")

	var byID []string
	require.NoError(t, db.Select(&byID, `SELECT cloud_account_id FROM (`+verticalRightsizingAccountsByIdQuery+`) q`,
		pq.Array([]string{longSession, silent, disconnected})))
	assert.Equal(t, []string{longSession}, byID, "naming an account narrows selection, it does not bypass it")

	// The account lookup ignores the agent, so a provider's refusal can be reported for an
	// account without one, and still requires an active Kubernetes account.
	const agentless = "00000000-0000-0000-0000-000000000009"
	_, err := db.Exec(`INSERT INTO cloud_accounts (id, tenant, cloud_provider, status) VALUES ($1, $2, 'K8s', 'active')`, agentless, tenant)
	require.NoError(t, err)
	for id, want := range map[string]bool{agentless: true, disconnected: true, inactive: false, notK8s: false} {
		var found []VerticalRightsizingAccount
		require.NoError(t, db.Select(&found, verticalRightsizingAccountQuery, id))
		assert.Equal(t, want, len(found) == 1, id)
	}
}

func TestVerticalRightsizingAccountsQueryTakesTenantsInTurn_DB(t *testing.T) {
	db := verticalRightsizingTestDB(t)

	const (
		tenantA = "aaaaaaaa-0000-0000-0000-000000000000"
		tenantB = "bbbbbbbb-0000-0000-0000-000000000000"
		a1      = "00000000-0000-0000-0000-0000000000a1"
		a2      = "00000000-0000-0000-0000-0000000000a2"
		a3      = "00000000-0000-0000-0000-0000000000a3"
		b1      = "00000000-0000-0000-0000-0000000000b1"
	)
	now := time.Now().UTC()
	// Inserted out of order, so the result's order comes from the query.
	for _, acc := range []struct{ id, tenant string }{{a3, tenantA}, {b1, tenantB}, {a2, tenantA}, {a1, tenantA}} {
		_, err := db.Exec(`INSERT INTO cloud_accounts (id, tenant, cloud_provider, status) VALUES ($1, $2, 'K8s', 'active')`, acc.id, acc.tenant)
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO agent (cloud_account_id, type, status, last_connected_at, connection_status) VALUES ($1, 'k8s', 'CONNECTED', $2, '{}')`, acc.id, now)
		require.NoError(t, err)
	}

	var accounts []VerticalRightsizingAccount
	require.NoError(t, db.Select(&accounts, verticalRightsizingAccountsQuery))
	var order []string
	for _, acc := range accounts {
		order = append(order, acc.AccountId)
	}
	assert.Equal(t, []string{a1, b1, a2, a3}, order,
		"each tenant's first account goes before any tenant's second, so one tenant's accounts cannot fill the queue")
}
