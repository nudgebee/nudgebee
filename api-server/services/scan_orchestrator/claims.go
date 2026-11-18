package scan_orchestrator

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/jmoiron/sqlx"
)

// Four routes start the same scanners for an account — the agent heartbeat, the
// daily cron, first connect and the UI refresh — each from whichever pod took the
// request. Every Job-based start schedules a Kubernetes Job on the customer's
// cluster, so two routes overlapping meant two Jobs: on 2026-10-27 dev showed
// first connect (worker pod) and the first heartbeat (API pod) each starting every
// Job-based scanner, 93 ms apart. In-process guards (the heartbeat's former
// per-pod map, recommendation.tryStartAccountJob) can't see across pods, so the
// claim lives in Postgres: one scan_claims row per (account, scanner), taken before a run starts
// and released after its result is written.

// ErrScanInProgress is returned when another run already holds the scanner's
// claim for the account. It is not a scan failure: callers log it and must not
// stamp a FAILED schedule-job state for it.
var ErrScanInProgress = errors.New("scan_orchestrator: scanner already running for this account")

// errScanNotStarted wraps every other reason withScanClaim didn't run the scan:
// the claim query failed, or the scanner was given up on (already stamped
// FAILED). Like ErrScanInProgress, it must not be stamped FAILED again.
var errScanNotStarted = errors.New("scan_orchestrator: scan not started")

const (
	// claimLease bounds a claim whose holder died without releasing it. It must
	// outlast a live run: OverallTimeout (15m) for schedule + poll, then the log
	// fetch (60s), the Job delete (30s), the parse and Persist.
	claimLease = 30 * time.Minute

	// fenceExtension is how far a run that is about to write pushes its lease
	// out, so a slow Persist isn't taken over halfway through.
	fenceExtension = 10 * time.Minute

	// maxClaimAttempts caps the runs that take over a claim nobody finished. A run
	// lost to a pod crash never stamps FAILED, so without the cap a scanner that
	// OOM-kills its pod would rerun once per lease, indefinitely.
	maxClaimAttempts = 3
)

// scanClaim is a held claim. claimedAt is the fencing token: release and
// stillHeld only touch the row while it still carries this run's claimed_at, so a
// run whose lease expired can't release or extend the claim of the run that took
// over from it.
type scanClaim struct {
	db        *sqlx.DB
	accountID string
	scanner   string
	claimedAt time.Time
	attempts  int
}

// heldClaim is what a run sees of its claim; scanClaim is the only real one.
type heldClaim interface {
	stillHeld() bool
	release()
	attemptCount() int
}

// imageClaimPrefix keys an image scan's claim: image_scanner runs per image, so
// its claim is per (account, image) rather than per (account, scanner) — one
// account-wide claim would let one image's scan block every other image.
const imageClaimPrefix = "image_scanner:"

func imageClaimKey(image string) string { return imageClaimPrefix + image }

// Indirection seams so the run paths are unit-testable without a database.
var (
	claimScanFn         = claimScan
	stampScanFailureFn  = UpsertScheduleJobFailure
	stampImageFailureFn = func(ctx *security.RequestContext, account ScanAccount, cause error) {
		if err := upsertImageScanSummary(ctx, account, imageScanStatusFailed, nil, cause, summaryDetail{}); err != nil {
			ctx.GetLogger().Error("scan_orchestrator: image scan summary persist error", "image", account.TargetImage, "error", err)
		}
	}
)

// claimScan takes the scanner's claim for the account. It returns (nil, nil) when
// a live claim is held by another run.
func claimScan(account ScanAccount, scanner string) (heldClaim, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("scan claim: db: %w", err)
	}
	c, err := claimScanWith(dbms.Db, account, scanner)
	if c == nil || err != nil {
		// Never a typed nil inside the interface: callers test claim == nil.
		return nil, err
	}
	return c, nil
}

func claimScanWith(db *sqlx.DB, account ScanAccount, scanner string) (*scanClaim, error) {
	c := &scanClaim{db: db, accountID: account.AccountID, scanner: scanner}
	// One statement, so the check and the take can't interleave with another
	// pod's, and no connection or lock is held while the scan runs. The WHERE on
	// the conflict branch is what refuses a live claim: no row comes back.
	err := db.QueryRowx(`
		INSERT INTO scan_claims AS c (account_id, scanner, tenant_id, claimed_at, lease_until, attempts)
		VALUES ($1, $2, $3, now(), now() + $4::interval, 1)
		ON CONFLICT (account_id, scanner) DO UPDATE
		   SET tenant_id   = EXCLUDED.tenant_id,
		       claimed_at  = EXCLUDED.claimed_at,
		       lease_until = EXCLUDED.lease_until,
		       finished_at = NULL,
		       attempts    = CASE WHEN c.finished_at IS NULL THEN c.attempts + 1 ELSE 1 END
		 WHERE c.finished_at IS NOT NULL OR c.lease_until < now()
		RETURNING claimed_at, attempts
	`, account.AccountID, scanner, account.TenantID, intervalOf(claimLease)).Scan(&c.claimedAt, &c.attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("scan claim: take %s: %w", scanner, err)
	}
	return c, nil
}

// stillHeld reports whether this run still owns the claim, and if so extends the
// lease to cover the write that follows. A run that lost its claim must not
// write: its Persist would archive the newer run's findings and put its own older
// ones back.
func (c *scanClaim) stillHeld() bool {
	res, err := c.db.Exec(`
		UPDATE scan_claims SET lease_until = now() + $4::interval
		 WHERE account_id = $1 AND scanner = $2 AND claimed_at = $3 AND finished_at IS NULL
	`, c.accountID, c.scanner, c.claimedAt, intervalOf(fenceExtension))
	if err != nil {
		// Can't tell. Writing is the lesser harm: the alternative throws away a
		// finished scan, and a DB that rejects this UPDATE will likely reject the
		// Persist that follows too.
		slog.Warn("scan_orchestrator: claim fence check failed, writing anyway",
			"account_id", c.accountID, "scanner", c.scanner, "error", err)
		return true
	}
	n, err := res.RowsAffected()
	return err != nil || n > 0
}

func (c *scanClaim) attemptCount() int { return c.attempts }

// release marks the claim finished. Best-effort: a release that fails leaves the
// claim to expire with its lease, which delays the scanner's next run but never
// duplicates it.
func (c *scanClaim) release() {
	if _, err := c.db.Exec(`
		UPDATE scan_claims SET finished_at = now()
		 WHERE account_id = $1 AND scanner = $2 AND claimed_at = $3
	`, c.accountID, c.scanner, c.claimedAt); err != nil {
		slog.Error("scan_orchestrator: claim release failed; it expires with its lease",
			"account_id", c.accountID, "scanner", c.scanner, "error", err)
	}
}

// runningScanners returns the scanners with a live claim for the account.
func runningScanners(accountID string) ([]string, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("running scanners: db: %w", err)
	}
	return runningScannersWith(dbms.Db, accountID)
}

func runningScannersWith(db *sqlx.DB, accountID string) ([]string, error) {
	var out []string
	if err := db.Select(&out, `
		SELECT scanner FROM scan_claims
		 WHERE account_id = $1 AND finished_at IS NULL AND lease_until > now()
		   AND scanner NOT LIKE $2
	`, accountID, imageClaimPrefix+"%"); err != nil {
		return nil, fmt.Errorf("running scanners: %w", err)
	}
	return out, nil
}

// withScanClaim runs fn while holding the scanner's claim for the account, and
// releases the claim when fn returns. fn receives the claim so it can check
// stillHeld before writing.
//
// A claim that can't be taken — held elsewhere, or the database unreachable — is
// returned as an error without running fn; ErrScanInProgress when it is held. Running unclaimed on a DB error could
// put a second Job on the cluster, and the scan's own writes would fail anyway.
func withScanClaim(ctx *security.RequestContext, account ScanAccount, scanner string, fn func(c heldClaim) error) error {
	claim, err := claimScanFn(account, scanner)
	if err != nil {
		return fmt.Errorf("%w: %w", errScanNotStarted, err)
	}
	if claim == nil {
		ctx.GetLogger().Info("scan_orchestrator: scanner already running for account, skipping",
			"scanner", scanner, "account_id", account.AccountID)
		return ErrScanInProgress
	}
	defer claim.release()
	if attempts := claim.attemptCount(); attempts > maxClaimAttempts {
		ctx.GetLogger().Error("scan_orchestrator: scanner keeps dying mid-run, giving up until its next cron tick",
			"scanner", scanner, "account_id", account.AccountID, "attempts", attempts)
		abandoned := withReason(reasonAbandoned, fmt.Errorf("%w: %s abandoned after %d unfinished runs", errScanNotStarted, scanner, attempts-1))
		// Record the failure where the scanner's next run is decided, so it waits
		// instead of being picked straight back up. The release below then resets
		// the count, and that run starts fresh. An image backs off through its
		// image-scan summary; a scheduled scanner through its schedule-job state.
		if strings.HasPrefix(scanner, imageClaimPrefix) {
			stampImageFailureFn(ctx, account, abandoned)
		} else {
			stampScanFailureFn(ctx, account, scanner, abandoned)
		}
		return abandoned
	}
	return fn(claim)
}

// intervalOf renders d as a Postgres interval literal.
func intervalOf(d time.Duration) string {
	return fmt.Sprintf("%d seconds", int64(d/time.Second))
}
