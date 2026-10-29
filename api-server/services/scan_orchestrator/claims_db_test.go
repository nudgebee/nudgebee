package scan_orchestrator

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// TestScanClaims_DB runs the claim statements against a real Postgres. Whether
// a second claim is refused, an expired one taken over, and a stale holder
// fenced out all live in the SQL's WHERE clauses; sqlmock shows none of them.
//
// Runs in a throwaway schema, never the real table. DB-gated: skips with no
// database, fails in the job that provisions one.
func TestScanClaims_DB(t *testing.T) {
	url := os.Getenv("APP_DATABASE_URL")
	if url == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}
	admin, err := sqlx.Connect("postgres", url)
	if err != nil {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatalf("REQUIRE_DB_TESTS is set but the database is not accessible: %v", err)
		}
		t.Skipf("skipping: database not accessible: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	const schema = "zz_scan_claims_test"
	drop := func() { _, _ = admin.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`) }
	drop()
	t.Cleanup(drop)
	_, err = admin.Exec(`CREATE SCHEMA ` + schema)
	require.NoError(t, err)

	// The claim SQL names the table unqualified, so point this pool's
	// search_path at the throwaway schema.
	db, err := sqlx.Connect("postgres", withSearchPath(url, schema))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`CREATE TABLE scan_claims (
		account_id uuid NOT NULL, scanner text NOT NULL, tenant_id uuid NOT NULL,
		claimed_at timestamptz NOT NULL, lease_until timestamptz NOT NULL,
		finished_at timestamptz, attempts int NOT NULL DEFAULT 0,
		PRIMARY KEY (account_id, scanner))`)
	require.NoError(t, err)

	account := ScanAccount{AccountID: "00000000-0000-0000-0000-0000000000ac", TenantID: "00000000-0000-0000-0000-00000000000a"}
	expire := func(scanner string) {
		_, err := db.Exec(`UPDATE scan_claims SET lease_until = now() - interval '1 second' WHERE scanner = $1`, scanner)
		require.NoError(t, err)
	}

	t.Run("a live claim refuses a second one", func(t *testing.T) {
		first, err := claimScanWith(db, account, "popeye_scan")
		require.NoError(t, err)
		require.NotNil(t, first)
		require.Equal(t, 1, first.attempts)

		second, err := claimScanWith(db, account, "popeye_scan")
		require.NoError(t, err)
		require.Nil(t, second, "a second run took a claim that is still live")

		other, err := claimScanWith(db, account, "kube_bench_scan")
		require.NoError(t, err)
		require.NotNil(t, other, "a claim on one scanner blocked a different scanner")
		other.release()

		first.release()
		again, err := claimScanWith(db, account, "popeye_scan")
		require.NoError(t, err)
		require.NotNil(t, again, "a released claim could not be taken again")
		require.Equal(t, 1, again.attempts, "a claim taken after a clean finish must start a fresh count")
		again.release()
	})

	t.Run("an expired unfinished claim is taken over and counted", func(t *testing.T) {
		dead, err := claimScanWith(db, account, "trivy_cis_scan")
		require.NoError(t, err)
		require.NotNil(t, dead)
		expire("trivy_cis_scan") // its holder died mid-run

		next, err := claimScanWith(db, account, "trivy_cis_scan")
		require.NoError(t, err)
		require.NotNil(t, next, "an expired claim was never taken over")
		require.Equal(t, 2, next.attempts)

		// The dead run waking up can neither write nor release the new claim.
		require.False(t, dead.stillHeld(), "a run whose claim was taken over passed the fence")
		dead.release()
		blocked, err := claimScanWith(db, account, "trivy_cis_scan")
		require.NoError(t, err)
		require.Nil(t, blocked, "a stale holder's release freed the new holder's claim")

		require.True(t, next.stillHeld())
		next.release()
	})

	t.Run("running scanners lists live claims only", func(t *testing.T) {
		live, err := claimScanWith(db, account, "certificate_scanner")
		require.NoError(t, err)
		require.NotNil(t, live)
		stale, err := claimScanWith(db, account, "unused_pv")
		require.NoError(t, err)
		require.NotNil(t, stale)
		expire("unused_pv")

		image, err := claimScanWith(db, account, imageClaimKey("nginx:1.27"))
		require.NoError(t, err)
		require.NotNil(t, image)

		running, err := runningScannersWith(db, account.AccountID)
		require.NoError(t, err)
		require.Equal(t, []string{"certificate_scanner"}, running,
			"an expired or finished claim, or an image's claim, was reported as a running scanner")
		image.release()

		live.release()
		stale.release()
		running, err = runningScannersWith(db, account.AccountID)
		require.NoError(t, err)
		require.Empty(t, running)
	})

	t.Run("the fence extends the lease of the run about to write", func(t *testing.T) {
		c, err := claimScanWith(db, account, "helm_chart_upgrade")
		require.NoError(t, err)
		require.NotNil(t, c)
		expire("helm_chart_upgrade")
		require.True(t, c.stillHeld(), "an expired lease nobody took over still belongs to its run")

		var leaseUntil time.Time
		require.NoError(t, db.Get(&leaseUntil, `SELECT lease_until FROM scan_claims WHERE scanner = 'helm_chart_upgrade'`))
		require.True(t, leaseUntil.After(time.Now().Add(fenceExtension-time.Minute)), "lease_until = %v, want extended", leaseUntil)
		c.release()
	})
}

func withSearchPath(url, schema string) string {
	if strings.Contains(url, "?") {
		return url + "&search_path=" + schema
	}
	return url + "?search_path=" + schema
}
