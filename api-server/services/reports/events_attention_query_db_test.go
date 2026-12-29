package reports

import (
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	attnTenant  = "22222222-2222-4222-8222-222222222222"
	attnAccount = "33333333-3333-4333-8333-333333333333"
	attnOther   = "44444444-4444-4444-8444-444444444444"
)

// attentionDB gives a test its own schema with the events and
// event_duplicates columns the summary reads, typed as in production.
func attentionDB(t *testing.T) *sqlx.DB {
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
	schema := fmt.Sprintf("attention_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	_, err = admin.Exec(fmt.Sprintf(`CREATE SCHEMA %s`, schema))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema))
		_ = admin.Close()
	})
	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	q := parsed.Query()
	q.Set("search_path", schema)
	parsed.RawQuery = q.Encode()
	db, err := sqlx.Connect("postgres", parsed.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`
		CREATE TABLE events (
			id                uuid PRIMARY KEY,
			created_at        timestamp NOT NULL,
			title             text NOT NULL,
			aggregation_key   text NOT NULL,
			subject_namespace text NOT NULL,
			fingerprint       text NOT NULL,
			tenant            uuid NOT NULL,
			cloud_account_id  uuid,
			nb_status         text,
			computed_priority text
		);
		CREATE TABLE event_duplicates (
			event_id               uuid NOT NULL,
			cloud_account_id       uuid NOT NULL,
			absolute_first_seen_at timestamp
		);`)
	require.NoError(t, err)
	return db
}

type seedEvent struct {
	id, account, fp, status, rank, key, ns string
	at                                     time.Time
	firstSeen                              *time.Time
}

func seed(t *testing.T, db *sqlx.DB, events ...seedEvent) {
	t.Helper()
	for _, e := range events {
		account, key, ns := e.account, e.key, e.ns
		if account == "" {
			account = attnAccount
		}
		if key == "" {
			key = "report_crash_loop"
		}
		var status, rank interface{}
		if e.status != "" {
			status = e.status
		}
		if e.rank != "" {
			rank = e.rank
		}
		_, err := db.Exec(`INSERT INTO events (id, created_at, title, aggregation_key, subject_namespace, fingerprint, tenant, cloud_account_id, nb_status, computed_priority)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			e.id, e.at, "title "+e.fp, key, ns, e.fp, attnTenant, account, status, rank)
		require.NoError(t, err)
		if e.firstSeen != nil {
			_, err = db.Exec(`INSERT INTO event_duplicates (event_id, cloud_account_id, absolute_first_seen_at) VALUES ($1, $2, $3)`,
				e.id, account, *e.firstSeen)
			require.NoError(t, err)
		}
	}
}

func uid(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// countBy sums issues for one day and bucket, optionally one rank.
func countBy(rows []attentionCountRow, day, bucket, rank string) int {
	total := 0
	for _, r := range rows {
		if r.Day == day && r.Bucket == bucket && (rank == "" || r.Rank.String == rank) {
			total += r.Issues
		}
	}
	return total
}

func TestAttentionCounts_DB(t *testing.T) {
	db := attentionDB(t)
	now := time.Date(2026, 11, 16, 11, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	today := ago(2 * time.Hour)

	seed(t, db,
		// Open P0, three firings, first seen today.
		seedEvent{id: uid(1), fp: "p0-open", status: "OPEN", rank: "P0", at: ago(3 * time.Hour), firstSeen: &today},
		seedEvent{id: uid(2), fp: "p0-open", status: "DUPLICATE", rank: "P0", at: ago(2 * time.Hour), firstSeen: &today},
		seedEvent{id: uid(3), fp: "p0-open", status: "DUPLICATE", rank: "P0", at: ago(1 * time.Hour), firstSeen: &today},
		// Muted at 10:00: earlier firings open, later ones arrive suppressed.
		seedEvent{id: uid(10), fp: "muted", status: "OPEN", rank: "P1", at: ago(4 * time.Hour)},
		seedEvent{id: uid(11), fp: "muted", status: "SUPPRESSED", rank: "P1", at: ago(1 * time.Hour)},
		// Muted with no later firing: its newest event is still open, so it counts.
		seedEvent{id: uid(20), fp: "muted-no-later", status: "OPEN", rank: "P1", at: ago(5 * time.Hour)},
		// Someone resolved the newest event.
		seedEvent{id: uid(30), fp: "resolved-newest", status: "DUPLICATE", rank: "P1", at: ago(6 * time.Hour)},
		seedEvent{id: uid(31), fp: "resolved-newest", status: "RESOLVED", rank: "P1", at: ago(2 * time.Hour)},
		// Resolved, then fired again.
		seedEvent{id: uid(40), fp: "refired", status: "RESOLVED", rank: "P1", at: ago(6 * time.Hour)},
		seedEvent{id: uid(41), fp: "refired", status: "DUPLICATE", rank: "P1", at: ago(1 * time.Hour)},
		// Newest firing still being triaged: keeps the earlier P0.
		seedEvent{id: uid(50), fp: "inflight", status: "OPEN", rank: "P0", at: ago(2 * time.Hour)},
		seedEvent{id: uid(51), fp: "inflight", status: "OPEN", at: ago(5 * time.Minute)},
		// Triage never ranked it.
		seedEvent{id: uid(60), fp: "unranked", status: "OPEN", at: ago(1 * time.Hour)},
		// Only firing is still being triaged.
		seedEvent{id: uid(70), fp: "pending", status: "OPEN", at: ago(3 * time.Minute)},
		// No status at all counts as open.
		seedEvent{id: uid(80), fp: "null-status", rank: "P1", at: ago(1 * time.Hour)},
		// Ranked below P1.
		seedEvent{id: uid(90), fp: "low", status: "OPEN", rank: "P2", at: ago(1 * time.Hour)},
		// On the product's own agent namespace.
		seedEvent{id: uid(100), fp: "own", status: "OPEN", rank: "P0", ns: "nb-agent", at: ago(1 * time.Hour)},
		// A configuration-change record.
		seedEvent{id: uid(110), fp: "config", status: "OPEN", rank: "P0", key: "ConfigurationChange/KubernetesResource/Change", at: ago(1 * time.Hour)},
		// Another account, not in scope.
		seedEvent{id: uid(120), fp: "other-account", account: attnOther, status: "OPEN", rank: "P0", at: ago(1 * time.Hour)},
		// Yesterday's window.
		seedEvent{id: uid(130), fp: "yday", status: "OPEN", rank: "P1", at: ago(30 * time.Hour)},
		// Outside both windows.
		seedEvent{id: uid(140), fp: "old", status: "OPEN", rank: "P0", at: ago(50 * time.Hour)},
		// Two newest events at the same instant: every field comes from the
		// one with the larger id (open P1), never a mix of the two.
		seedEvent{id: uid(150), fp: "tie", status: "RESOLVED", rank: "P0", at: ago(1 * time.Hour)},
		seedEvent{id: uid(151), fp: "tie", status: "OPEN", rank: "P1", at: ago(1 * time.Hour)},
	)

	scope := attentionScope{
		TenantID:   attnTenant,
		AccountIDs: []string{attnAccount},
		Own:        map[string][]string{attnAccount: {"nb-agent"}},
		Now:        now,
	}
	rows, err := queryAttentionCounts(db, scope)
	require.NoError(t, err)

	assert.Equal(t, 2, countBy(rows, attentionDayToday, bucketNeed, "P0"), "p0-open and inflight")
	assert.Equal(t, 4, countBy(rows, attentionDayToday, bucketNeed, "P1"), "muted-no-later, refired, null-status, tie")
	assert.Equal(t, 2, countBy(rows, attentionDayToday, bucketClosed, ""), "muted and resolved-newest")
	assert.Equal(t, 1, countBy(rows, attentionDayToday, bucketUnranked, ""))
	assert.Equal(t, 1, countBy(rows, attentionDayToday, bucketPending, ""))
	assert.Equal(t, 1, countBy(rows, attentionDayToday, bucketLow, ""))
	assert.Equal(t, 1, countBy(rows, attentionDayToday, bucketOwn, ""))
	assert.Equal(t, 1, countBy(rows, attentionDayToday, bucketConfig, ""))
	assert.Equal(t, 1, countBy(rows, attentionDayYesterday, bucketNeed, "P1"))

	newToday := 0
	for _, r := range rows {
		if r.Day == attentionDayToday && r.Bucket == bucketNeed {
			newToday += r.NewIssues
		}
	}
	assert.Equal(t, 6, newToday, "p0-open was first seen today; five more have no first-seen record and count as new")

	detail, err := queryAttentionDetail(db, scope, []string{attnAccount}, 3)
	require.NoError(t, err)
	require.Len(t, detail, 3)
	assert.Equal(t, "P0", detail[0].Rank)
	assert.Equal(t, "p0-open", detail[0].Fingerprint.String, "P0 first, most active first")
	assert.Equal(t, "P0", detail[1].Rank)
	assert.Equal(t, uid(50), detail[1].EventID, "an issue still being triaged links to its last ranked event")
	assert.Equal(t, "P1", detail[2].Rank)
}
