package recommendation

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"testing"
	"time"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCountActiveAgentsForAccount_DB(t *testing.T) {
	dsn := os.Getenv("APP_DATABASE_URL")
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}

	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	schema := fmt.Sprintf("agent_liveness_test_%d_%d", os.Getpid(), time.Now().UnixNano())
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

	_, err = db.Exec(`CREATE TABLE agent (
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(), cloud_account_id uuid, type text, status text,
		last_connected_at timestamp, connection_status jsonb)`)
	require.NoError(t, err)

	fresh := time.Now().UTC()
	stale := fresh.Add(-48 * time.Hour)
	seenNow := fmt.Sprintf(`{"relayLastSeenAt": %q}`, fresh.Format(time.RFC3339Nano))
	seenLongAgo := fmt.Sprintf(`{"relayLastSeenAt": %q}`, stale.Format(time.RFC3339Nano))

	add := func(id, agentType, status string, lastConnected *time.Time, connection *string) {
		_, err := db.Exec(`INSERT INTO agent (cloud_account_id, type, status, last_connected_at, connection_status) VALUES ($1, $2, $3, $4, $5::jsonb)`,
			id, agentType, status, lastConnected, connection)
		require.NoError(t, err)
	}
	const (
		freshSession = "00000000-0000-0000-0000-000000000001"
		longSession  = "00000000-0000-0000-0000-000000000002"
		silent       = "00000000-0000-0000-0000-000000000003"
		noConnection = "00000000-0000-0000-0000-000000000004"
		justDropped  = "00000000-0000-0000-0000-000000000005"
		twoAgents    = "00000000-0000-0000-0000-000000000006"
		noAgent      = "00000000-0000-0000-0000-000000000007"
	)
	add(freshSession, "k8s", "CONNECTED", &fresh, nil)
	add(longSession, "k8s", "CONNECTED", &stale, &seenNow)
	add(silent, "k8s", "CONNECTED", &stale, &seenLongAgo)
	add(noConnection, "k8s", "CONNECTED", &stale, nil)
	add(justDropped, "k8s", "NOT_CONNECTED", &fresh, &seenLongAgo)
	add(twoAgents, "k8s", "CONNECTED", &stale, &seenNow)
	add(twoAgents, "proxy", "CONNECTED", &fresh, &seenNow)

	ctx := security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
	dbms := &database.DatabaseManager{Db: db}
	for _, tc := range []struct {
		name    string
		account string
		want    int
	}{
		{"session started today", freshSession, 1},
		{"session older than a day, relay still sees it", longSession, 1},
		{"session and relay both stale", silent, 0},
		{"stale session with no connection status", noConnection, 0},
		{"disconnected today, still within the day", justDropped, 1},
		{"each live agent on the account counts", twoAgents, 2},
		{"no agent rows", noAgent, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := countActiveAgentsForAccount(ctx, dbms, tc.account)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
