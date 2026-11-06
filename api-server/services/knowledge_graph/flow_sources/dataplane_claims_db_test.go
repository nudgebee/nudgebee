package flow_sources

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
)

// The claims SQL runs against a real Postgres, on the table the shipped
// migration creates. Named _DB so the "PR lifecycle sweeps (real Postgres)" job
// runs them; skipped locally unless a database is configured.
func claimsTestStore(t *testing.T) (*pgClaimStore, *sqlx.DB) {
	t.Helper()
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
	admin, err := sqlx.Connect("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("kg_claims_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`)
		_ = admin.Close()
	})
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := parsed.Query()
	q.Set("search_path", schema)
	parsed.RawQuery = q.Encode()
	db, err := sqlx.Connect("postgres", parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	files, err := filepath.Glob("../../../migrations/migrations/app/*_kg_flow_source_claims.up.sql")
	if err != nil || len(files) != 1 {
		t.Fatalf("migration file: %v %v", files, err)
	}
	ddl, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	// A public.-qualified CREATE ignores search_path, so strip it.
	if _, err := db.Exec(strings.ReplaceAll(string(ddl), "public.", "")); err != nil {
		t.Fatalf("apply migration: %v", err)
	}
	return newPgClaimStore(db, schema+".knowledge_graph_flow_source_claims"), db
}

const claimsTestTenant = "00000000-0000-0000-0000-0000000000aa"

func TestFlowSourceClaims_ClaimUntilDue_DB(t *testing.T) {
	store, _ := claimsTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	id := "/subscriptions/s/resourcegroups/rg/providers/microsoft.documentdb/databaseaccounts/c1"

	ok, err := store.Claim(ctx, claimsTestTenant, "src", id, now, now.Add(45*time.Minute))
	if err != nil || !ok {
		t.Fatalf("first claim = %v, %v; want true", ok, err)
	}
	if ok, _ := store.Claim(ctx, claimsTestTenant, "src", id, now.Add(time.Minute), now.Add(46*time.Minute)); ok {
		t.Error("claimed again before next_run_at")
	}
	if ok, _ := store.Claim(ctx, claimsTestTenant, "src", id, now.Add(45*time.Minute), now.Add(90*time.Minute)); !ok {
		t.Error("not claimable once due")
	}
	rows, err := store.Load(ctx, claimsTestTenant, "src")
	if err != nil || len(rows) != 1 || !rows[id].NextRunAt.Equal(now.Add(90*time.Minute)) {
		t.Errorf("load = %+v, %v", rows, err)
	}
}

// Several callers racing for one due row: exactly one wins.
func TestFlowSourceClaims_OneWinner_DB(t *testing.T) {
	store, _ := claimsTestStore(t)
	now := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	wins := make(chan bool, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := store.Claim(context.Background(), claimsTestTenant, "src", "r1", now, now.Add(time.Hour))
			if err != nil {
				t.Error(err)
			}
			wins <- ok
		}()
	}
	wg.Wait()
	close(wins)
	n := 0
	for ok := range wins {
		if ok {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d callers won the claim, want 1", n)
	}
}

// Backoff doubles per failure up to 24 h; a success resets it.
func TestFlowSourceClaims_BackoffLadder_DB(t *testing.T) {
	store, db := claimsTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	for i, want := range []time.Duration{1, 2, 4, 8, 16, 24, 24} {
		got, err := store.Fail(ctx, claimsTestTenant, "src", "account:a1", now)
		if err != nil {
			t.Fatal(err)
		}
		if got != want*time.Hour {
			t.Errorf("failure %d: backoff %s, want %dh", i+1, got, want)
		}
	}
	// Past 31 failures 2^f hours overflows an interval: the cap must apply first.
	for i := 0; i < 40; i++ {
		got, err := store.Fail(ctx, claimsTestTenant, "src", "long-failing", now)
		if err != nil {
			t.Fatalf("failure %d: %v", i+1, err)
		}
		if i >= 5 && got != 24*time.Hour {
			t.Errorf("failure %d: backoff %s, want 24h", i+1, got)
		}
	}
	if err := store.Succeed(ctx, claimsTestTenant, "src", "account:a1", now, now, "ok"); err != nil {
		t.Fatal(err)
	}
	rows, _ := store.Load(ctx, claimsTestTenant, "src")
	if rows["account:a1"].Failures != 0 {
		t.Errorf("failures = %d after success, want 0", rows["account:a1"].Failures)
	}
	// A no-rows success is recorded as such.
	if err := store.Succeed(ctx, claimsTestTenant, "src", "logs-off", now, now.Add(23*time.Hour), "no_rows"); err != nil {
		t.Fatal(err)
	}
	var outcome string
	if err := db.QueryRowx(`SELECT last_outcome FROM knowledge_graph_flow_source_claims WHERE resource_id = 'logs-off'`).Scan(&outcome); err != nil || outcome != "no_rows" {
		t.Errorf("last_outcome = %q, %v; want no_rows", outcome, err)
	}
	// Rows are scoped by tenant and source.
	if other, _ := store.Load(ctx, claimsTestTenant, "other-src"); len(other) != 0 {
		t.Errorf("other source sees %d rows", len(other))
	}
}
