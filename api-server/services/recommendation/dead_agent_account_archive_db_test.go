package recommendation

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// TestArchiveOpenRecommendationsOnDeadAgentAccounts_DB runs the dead-agent sweep
// against a real Postgres. It is a destructive UPDATE whose reach is decided by
// an agent-liveness predicate over two timestamps, an account filter and a row
// cap; getting any of them wrong retires recommendations on live accounts.
//
// Runs against throwaway tables, never the real ones, so it is safe against any
// database it is pointed at. DB-gated: skips with no database, fails in the job
// that provisions one.
func TestArchiveOpenRecommendationsOnDeadAgentAccounts_DB(t *testing.T) {
	url := os.Getenv("APP_DATABASE_URL")
	if url == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}
	dbms, err := sqlx.Connect("postgres", url)
	if err != nil {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatalf("REQUIRE_DB_TESTS is set but the database is not accessible: %v", err)
		}
		t.Skipf("skipping: database not accessible: %v", err)
	}
	t.Cleanup(func() { _ = dbms.Close() })

	const (
		recTable     = "zz_dead_agent_rec_test"
		accountTable = "zz_dead_agent_account_test"
		agentTable   = "zz_dead_agent_agent_test"
	)

	mustExec := func(q string, args ...any) {
		_, e := dbms.Exec(q, args...)
		require.NoError(t, e)
	}
	drop := func() {
		for _, tbl := range []string{recTable, accountTable, agentTable} {
			_, _ = dbms.Exec(fmt.Sprintf(`DROP TABLE IF EXISTS %s`, tbl))
		}
	}
	drop()
	t.Cleanup(drop)

	mustExec(fmt.Sprintf(`CREATE TABLE %s (id uuid PRIMARY KEY, status text NOT NULL, account_type text, created_at timestamp)`, accountTable))
	mustExec(fmt.Sprintf(`CREATE TABLE %s (id serial PRIMARY KEY, cloud_account_id uuid, last_connected_at timestamp, connection_status jsonb)`, agentTable))
	mustExec(fmt.Sprintf(`CREATE TABLE %s (id text PRIMARY KEY, cloud_account_id uuid, status text)`, recTable))

	const (
		dead         = "00000000-0000-0000-0000-0000000000d1" // agent gone 60 days
		deadToo      = "00000000-0000-0000-0000-0000000000d2" // agent gone 45 days
		noAgent      = "00000000-0000-0000-0000-0000000000d3" // no agent row, account 90 days old
		live         = "00000000-0000-0000-0000-0000000000a1" // connected 2 hours ago
		liveSession  = "00000000-0000-0000-0000-0000000000a2" // session started 90 days ago, relay saw it 5 min ago
		recent       = "00000000-0000-0000-0000-0000000000a3" // agent gone 10 days: inside the window
		newAccount   = "00000000-0000-0000-0000-0000000000a4" // no agent row yet, account 2 days old
		disabledAcct = "00000000-0000-0000-0000-0000000000a5" // left to the disabled-account sweep
		cloudAcct    = "00000000-0000-0000-0000-0000000000a6" // not a Kubernetes account
	)
	account := func(id, status, kind, age string) {
		mustExec(fmt.Sprintf(`INSERT INTO %s VALUES ($1, $2, $3, now() - $4::interval)`, accountTable), id, status, kind, age)
	}
	account(dead, "active", "kubernetes", "200 days")
	account(deadToo, "active", "kubernetes", "200 days")
	account(noAgent, "active", "kubernetes", "90 days")
	account(live, "active", "kubernetes", "200 days")
	account(liveSession, "active", "kubernetes", "200 days")
	account(recent, "active", "kubernetes", "200 days")
	account(newAccount, "active", "kubernetes", "2 days")
	account(disabledAcct, "disabled", "kubernetes", "200 days")
	account(cloudAcct, "active", "aws", "200 days")

	agent := func(acct, connected, relaySeen string) {
		mustExec(fmt.Sprintf(`INSERT INTO %s (cloud_account_id, last_connected_at, connection_status)
			VALUES ($1, now() - $2::interval,
				CASE WHEN $3 = '' THEN NULL ELSE jsonb_build_object('relayLastSeenAt', to_char((now() - $3::interval) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')) END)`,
			agentTable), acct, connected, relaySeen)
	}
	agent(dead, "60 days", "60 days")
	agent(deadToo, "45 days", "")
	agent(live, "2 hours", "")
	agent(liveSession, "90 days", "5 minutes")
	agent(recent, "10 days", "10 days")
	agent(disabledAcct, "200 days", "")
	agent(cloudAcct, "200 days", "")

	// Three Open rows on each dead account, so a run limit of 5 stops inside the second.
	for _, acct := range []string{dead, deadToo, noAgent, live, liveSession, recent, newAccount, disabledAcct, cloudAcct} {
		for i := 1; i <= 3; i++ {
			mustExec(fmt.Sprintf(`INSERT INTO %s VALUES ($1, $2, 'Open')`, recTable), fmt.Sprintf("%s-open-%d", acct[len(acct)-2:], i), acct)
		}
	}
	for _, s := range []string{"InProgress", "Assigned", "Closed", "Dismissed"} {
		mustExec(fmt.Sprintf(`INSERT INTO %s VALUES ($1, $2, $3)`, recTable), "d1-"+s, dead, s)
	}

	openOn := func(acct string) int {
		var n int
		require.NoError(t, dbms.Get(&n, fmt.Sprintf(`SELECT count(*) FROM %s WHERE cloud_account_id = $1 AND status = 'Open'`, recTable), acct))
		return n
	}

	// Batch 2 makes every account take more than one UPDATE; limit 5 stops the run early.
	archived, exhausted, err := archiveOpenRecommendationsOnDeadAgentAccounts(context.Background(), dbms, recTable, accountTable, agentTable, 30, 5, 2)
	require.NoError(t, err)
	require.Equal(t, int64(5), archived)
	require.True(t, exhausted, "the run limit stopped the sweep, so it must say so")

	// The next run picks up what is left.
	archived, exhausted, err = archiveOpenRecommendationsOnDeadAgentAccounts(context.Background(), dbms, recTable, accountTable, agentTable, 30, 100, 2)
	require.NoError(t, err)
	require.Equal(t, int64(4), archived)
	require.False(t, exhausted)

	for _, acct := range []string{dead, deadToo, noAgent} {
		require.Equal(t, 0, openOn(acct), "dead-agent account %s keeps Open rows", acct)
	}
	for _, acct := range []string{live, liveSession, recent, newAccount, disabledAcct, cloudAcct} {
		require.Equal(t, 3, openOn(acct), "account %s must be untouched", acct)
	}
	for _, s := range []string{"InProgress", "Assigned", "Closed", "Dismissed"} {
		var got string
		require.NoError(t, dbms.Get(&got, fmt.Sprintf(`SELECT status FROM %s WHERE id = $1`, recTable), "d1-"+s))
		require.Equal(t, s, got, "a %s row is set by a person and must survive", s)
	}

	again, exhausted, err := archiveOpenRecommendationsOnDeadAgentAccounts(context.Background(), dbms, recTable, accountTable, agentTable, 30, 100, 2)
	require.NoError(t, err)
	require.Equal(t, int64(0), again, "a second pass must find nothing left to archive")
	require.False(t, exhausted)
}
