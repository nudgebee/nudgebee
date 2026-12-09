package anomoly

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"nudgebee/services/query"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSpendAnomalyMarkers_DB runs the Spend tab's marker query against a real
// Postgres. Its events carry the fingerprint the detector writes
// (spendAnomalyFingerprint), so the query's own SQL for that fingerprint has to
// find them.
func TestSpendAnomalyMarkers_DB(t *testing.T) {
	dsn := os.Getenv("APP_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_POSTGRES_DSN")
	}
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but neither APP_DATABASE_URL nor TEST_POSTGRES_DSN is")
		}
		t.Skip("no database configured; export APP_DATABASE_URL to run this suite")
	}
	db, err := sqlx.Open("postgres", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	schema := fmt.Sprintf("spend_markers_%d_%d", os.Getpid(), time.Now().UnixNano())
	_, err = db.Exec(fmt.Sprintf(`CREATE SCHEMA %s; SET search_path TO %s;
		CREATE TABLE anomaly (
			id uuid PRIMARY KEY, account_id uuid NOT NULL, tenant uuid NOT NULL, name text NOT NULL,
			reference_value jsonb NOT NULL, anomaly_type text NOT NULL, anomaly_status text);
		CREATE TABLE events (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(), tenant uuid, cloud_account_id uuid,
			fingerprint text, updated_at timestamptz NOT NULL DEFAULT now())`, schema, schema))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema))
		_ = db.Close()
	})

	tenant, account, other := uuid.NewString(), uuid.NewString(), uuid.NewString()
	add := func(acct string, anomalyType AnomalyType, name, status string, ref map[string]any) string {
		id := uuid.NewString()
		raw, err := json.Marshal(ref)
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO anomaly (id, account_id, tenant, name, reference_value, anomaly_type, anomaly_status)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, acct, tenant, name, raw, string(anomalyType), status)
		require.NoError(t, err)
		return id
	}
	event := func(acct string, anomalyType AnomalyType, name string, updated time.Time) string {
		var id string
		require.NoError(t, db.Get(&id, `INSERT INTO events (tenant, cloud_account_id, fingerprint, updated_at) VALUES ($1, $2, $3, $4) RETURNING id`,
			tenant, acct, spendAnomalyFingerprint(acct, string(anomalyType), name), updated))
		return id
	}
	now := time.Now().UTC()
	accepted := func(daysAgo int) map[string]any {
		return map[string]any{"start_date": "2026-10-01", "resolution": "accepted", "accept_reason": "migration",
			"accepted_at": now.AddDate(0, 0, -daysAgo).Format(time.RFC3339)}
	}

	networking := add(account, MetricAnomolyTypeCloudSpendService, "Networking", "OPEN", map[string]any{"start_date": "2026-09-14"})
	event(account, MetricAnomolyTypeCloudSpendService, "Networking", now.AddDate(0, 0, -30))
	networkingEvent := event(account, MetricAnomolyTypeCloudSpendService, "Networking", now)
	gemini := add(account, MetricAnomolyTypeCloudSpendService, "Gemini API", "OPEN", map[string]any{"start_date": "2026-10-07"})
	vertex := add(account, MetricAnomolyTypeCloudSpendService, "Vertex AI", "RESOLVED", accepted(3))
	add(account, MetricAnomolyTypeCloudSpendService, "Cloud SQL", "RESOLVED", accepted(20))
	add(account, MetricAnomolyTypeCloudSpendService, "BigQuery", "RESOLVED", map[string]any{"resolution": "no_data"})
	add(account, MetricAnomolyTypeCloudSpendService, "Pub/Sub", "RESOLVED", map[string]any{"resolution": "accepted", "accepted_at": "last week"})
	add(account, MetricAnomolyTypeCloudSpendService, "Cloud Run", "RESOLVED", nil)
	add(account, MetricAnomolyTypeCloudSpendAccount, "acct", "OPEN", map[string]any{"start_date": "2026-10-07", "event_suppressed": true})
	add(account, MetricAnomolyTypeCloudSpendService, "Compute Engine", "STALE", map[string]any{"start_date": "2026-04-01"})
	add(account, MetricAnomolyTypeCPU, "web", "OPEN", map[string]any{})
	otherAccount := add(other, MetricAnomolyTypeCloudSpendAccount, "other", "OPEN", map[string]any{"start_date": "2026-10-20"})
	otherEvent := event(other, MetricAnomolyTypeCloudSpendAccount, "other", now)

	type marker struct {
		ID           string         `db:"id"`
		Name         string         `db:"name"`
		Marker       string         `db:"marker"`
		StartDate    sql.NullString `db:"start_date"`
		AcceptReason sql.NullString `db:"accept_reason"`
		EventID      sql.NullString `db:"event_id"`
	}
	var rows []marker
	require.NoError(t, db.Select(&rows, `SELECT id, name, marker, start_date, accept_reason, event_id FROM `+query.SpendAnomalyMarkersDef+`
		WHERE tenant = $1 AND account_id IN ($2, $3) ORDER BY name`, tenant, account, other))

	got := map[string]marker{}
	for _, r := range rows {
		got[r.ID] = r
	}
	assert.Len(t, got, 4, "open, recently expected, and nothing stale, suppressed, long expected, malformed, otherwise resolved or not spend")

	assert.Equal(t, "anomaly", got[networking].Marker)
	assert.Equal(t, "2026-09-14", got[networking].StartDate.String)
	assert.Equal(t, networkingEvent, got[networking].EventID.String, "the newest event with the detector's fingerprint")
	assert.Equal(t, otherEvent, got[otherAccount].EventID.String)

	assert.Equal(t, "anomaly", got[gemini].Marker)
	assert.False(t, got[gemini].EventID.Valid, "no event: no link, still marked")

	assert.Equal(t, "expected", got[vertex].Marker)
	assert.Equal(t, "migration", got[vertex].AcceptReason.String)
}
