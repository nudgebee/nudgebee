package query

import (
	"os"
	"sort"
	"testing"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEventGroupingsActiveInRange_DB runs the "active in the range" filter the
// app sends to event_groupings_v2 (#44760) against a real Postgres. An alert keeps
// one row per firing with created_at = its start, so a list filtered on created_at
// alone drops an alert that started before the range and is still firing. The
// filter keeps those whose source re-sent them during the range (last_seen_at),
// and still leaves out a FIRING row nothing has re-sent: a stale one.
//
// Builds its own table in a throwaway schema. DB-gated: skips when no database
// is reachable.
func TestEventGroupingsActiveInRange_DB(t *testing.T) {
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

	const schema = "zz_event_groupings_active_in_range_test"
	mustExec := func(q string, args ...any) {
		_, e := db.Exec(q, args...)
		require.NoError(t, e, q)
	}
	drop := func() { _, _ = db.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`) }
	drop()
	t.Cleanup(drop)
	mustExec(`CREATE SCHEMA ` + schema)
	mustExec(`SET search_path TO ` + schema)
	mustExec(`CREATE TABLE events (
		id serial PRIMARY KEY, tenant uuid NOT NULL, cloud_account_id uuid NOT NULL,
		created_at timestamp NOT NULL, status text NOT NULL, last_seen_at timestamp, fingerprint text)`)

	const (
		tenant  = "00000000-0000-0000-0000-0000000000aa"
		account = "00000000-0000-0000-0000-0000000000a1"
		start   = "2026-11-18T00:00:00Z"
		end     = "2026-11-19T00:00:00Z"
	)
	event := func(fingerprint, createdAt, status string, lastSeen any) {
		mustExec(`INSERT INTO events (tenant, cloud_account_id, created_at, status, last_seen_at, fingerprint)
			VALUES ($1, $2, $3, $4, $5, $6)`, tenant, account, createdAt, status, lastSeen, fingerprint)
	}
	event("still-firing", "2026-10-23 10:34:47", "FIRING", "2026-11-18 12:00:00")
	event("stale", "2026-10-23 10:34:47", "FIRING", "2026-10-24 00:00:00")
	event("not-sent-since-the-column", "2026-10-23 10:34:47", "FIRING", nil)
	event("closed-then-repeated", "2026-10-23 10:34:47", "RESOLVED", "2026-11-18 12:00:00")
	event("started-in-range", "2026-11-18 10:00:00", "RESOLVED", "2026-11-18 10:00:00")
	event("started-after-range", "2026-11-20 08:00:00", "FIRING", "2026-11-20 08:00:00")

	td, ok := GetTableMetadata("event_groupings_v2")
	require.True(t, ok)
	fingerprints := func(where QueryWhereClause) []string {
		if where.Binary == nil {
			where.Binary = BinaryWhereClause{}
		}
		where.Binary["tenant_id"] = map[BinaryWhereClauseType]any{Eq: tenant}
		req := QueryRequest{
			Table:   "event_groupings_v2",
			Columns: []QueryColumn{{Name: "fingerprint"}},
			GroupBy: []string{"fingerprint"},
			Where:   where,
		}
		generated, genErr := GenerateSqlQuery(superAdminCtx(), "", req, td)
		require.NoError(t, genErr)
		var rows []struct {
			Fingerprint string `db:"fingerprint"`
		}
		require.NoError(t, db.Select(&rows, generated), generated)
		got := make([]string, 0, len(rows))
		for _, row := range rows {
			got = append(got, row.Fingerprint)
		}
		sort.Strings(got)
		return got
	}
	createdInRange := QueryWhereClause{Binary: BinaryWhereClause{
		"created_at": {Between: map[string]any{"_gte": start, "_lte": end}},
	}}

	t.Run("created in the range only: the still-firing alert is missing", func(t *testing.T) {
		assert.Equal(t, []string{"started-in-range"}, fingerprints(createdInRange))
	})

	t.Run("active in the range: it is listed, the stale and closed ones are not", func(t *testing.T) {
		// The shape the app's activeInRangeClause sends (app/src/lib/eventRange.ts).
		activeInRange := QueryWhereClause{And: []QueryWhereClause{{Or: []QueryWhereClause{
			{And: []QueryWhereClause{
				{Binary: BinaryWhereClause{"created_at": {Gte: start}}},
				{Binary: BinaryWhereClause{"created_at": {Lte: end}}},
			}},
			{Binary: BinaryWhereClause{
				"status":       {Eq: "FIRING"},
				"created_at":   {Lt: start},
				"last_seen_at": {Gte: start},
			}},
		}}}}
		assert.Equal(t, []string{"started-in-range", "still-firing"}, fingerprints(activeInRange))
	})
}
