package event

import (
	"os"
	"testing"
	"time"

	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A repeat delivery reaches the incident only if it builds the key triage stored.
// INCIDENT_RECORD_TEST_DSN selects a Postgres with the events and incident tables.
func TestInsertEvent_RefireWakesTheIncidentHoldingTheAlert(t *testing.T) {
	dsn := os.Getenv("INCIDENT_RECORD_TEST_DSN")
	if dsn == "" {
		t.Skip("INCIDENT_RECORD_TEST_DSN not set")
	}
	orig := config.Config.ServiceDBUrl
	config.Config.ServiceDBUrl = dsn
	t.Cleanup(func() { config.Config.ServiceDBUrl = orig })
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: db}, nil
	})

	tenant, account, incident := uuid.NewString(), uuid.NewString(), uuid.NewString()
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM incidents WHERE cloud_account_id = $1`, account)
		_, _ = db.Exec(`DELETE FROM events WHERE cloud_account_id = $1`, account)
		_, _ = db.Exec(`DELETE FROM feature_flag WHERE tenant_id = $1`, tenant)
	})
	_, err = db.Exec(`INSERT INTO feature_flag (feature_id, tenant_id, status) VALUES ('INCIDENT_RECORD', $1, 'enabled')`, tenant)
	require.NoError(t, err)

	start := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	ev := Event{AccountId: account, Tenant: tenant, FindingId: uuid.NewString(), Title: "Pod crashed", Source: "prometheus",
		AggregationKey: "PodCrash", SubjectName: "api-7d9c5b6f4d-xk2p7", SubjectNamespace: "prod", SubjectOwner: "api",
		SubjectType: "pod", StartsAt: &start, Fingerprint: uuid.NewString(), Status: EventStatusFiring}
	_, err = InsertEvent(ev, uuid.NewString())
	require.NoError(t, err)

	_, err = db.Exec(`INSERT INTO incidents (id, tenant, cloud_account_id, status, title, started_at) VALUES ($1, $2, $3, 'quiet', 't', $4)`, incident, tenant, account, start)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO incident_members (incident_id, cloud_account_id, member_key, alert_name, subject, is_open, firing_count, first_seen_at, last_seen_at, last_started_at)
		VALUES ($1, $2, 'podcrash|prod|api', 'PodCrash', 'api', true, 1, $3, $3, $3)`, incident, account, start)
	require.NoError(t, err)

	touched := func() (string, time.Time) {
		var status string
		var lastSeen time.Time
		require.NoError(t, db.Get(&status, `SELECT status FROM incidents WHERE id = $1`, incident))
		require.NoError(t, db.Get(&lastSeen, `SELECT last_seen_at FROM incident_members WHERE incident_id = $1`, incident))
		return status, lastSeen
	}
	// A scheduled job's repeat: no context, and the full row.
	_, err = InsertEvent(ev, uuid.NewString())
	require.NoError(t, err)
	status, seen := touched()
	assert.Equal(t, "active", status)
	assert.True(t, seen.After(start), "the repeat moved last seen")

	// A webhook's repeat names only the finding; the stored row supplies the rest.
	_, err = db.Exec(`UPDATE incidents SET status = 'quiet' WHERE id = $1`, incident)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE incident_members SET last_seen_at = $2 WHERE incident_id = $1`, incident, start)
	require.NoError(t, err)
	sc := security.NewRequestContextForTenantAdmin(tenant, nil, nil, nil)
	repeat := Event{AccountId: account, Tenant: tenant, FindingId: ev.FindingId, Title: ev.Title, Source: ev.Source, AggregationKey: ev.AggregationKey, Status: EventStatusFiring}
	_, err = InvestigateEvent(sc, repeat, uuid.NewString())
	require.NoError(t, err)
	status, seen = touched()
	assert.Equal(t, "active", status)
	assert.True(t, seen.After(start), "the webhook repeat moved last seen")
}
