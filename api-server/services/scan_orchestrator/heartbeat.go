package scan_orchestrator

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/robfig/cron/v3"
)

// HeartbeatResult is the response shape returned by EvaluateHeartbeat. JSON
// keys match what the Python telemetry handler logs — keep them stable.
type HeartbeatResult struct {
	Evaluated bool     `json:"evaluated"`
	Queued    []string `json:"queued,omitempty"`
	Reason    string   `json:"reason,omitempty"`
}

// heartbeatEvaluationTimeout caps one evaluation's run, on the worker or in the
// API-pod fallback, so a hung scanner can't hold a consumer slot or a goroutine
// indefinitely. Sized for the worst case: 8 scanners, MaxConcurrentScans=4
// workers, OverallTimeout=15min per scanner = ceil(8/4) * 15min = 30min.
const heartbeatEvaluationTimeout = 30 * time.Minute

// heartbeatEvaluationClaim is the scan_claims key one account's evaluation runs
// under, beside its per-scanner claims. Those are taken one by one as
// runMissedScanners' workers reach each scanner, so without it a heartbeat a
// minute into a run would queue the scanners not reached yet, and one account
// could hold several consumer slots and run more than MaxConcurrentScans scans.
// It is not a scanner, so a give-up's FAILED stamp on it records nothing.
const heartbeatEvaluationClaim = "heartbeat_evaluation"

// Indirection seams so EvaluateHeartbeat is unit-testable without a broker.
var (
	runningScannersFn    = runningScanners
	publishHeartbeatFn   = publishHeartbeat
	runMissedInProcessFn = runMissedInProcess
)

// EvaluateHeartbeat is invoked by the Python telemetry handler after the agent
// connection_status has been updated. It inspects schedule_jobs on the
// just-updated connection_status to determine which scanners are "missed" —
// either never-run for this account, or whose last_exec_time_sec is older
// than one cron interval. The missed scanners are queued for the worker
// deployment (see heartbeat_queue.go), which re-derives the list itself.
//
// Returns immediately after queuing — the caller (telemetry POST) is treated
// as a notification, not a blocking RPC. Errors during the async runs land in
// the api-server log under "scan_orchestrator: RunOne failed", same as the
// existing "K8s Recommendation refresh" cron path.
func EvaluateHeartbeat(ctx *security.RequestContext, accountID, tenantID string) HeartbeatResult {
	logger := ctx.GetLogger().With("account_id", accountID, "tenant_id", tenantID)

	// Fail fast on empty identifiers — `SELECT ... WHERE cloud_account_id=''`
	// or a tenant flag check with `tenant_id=''` would otherwise touch every
	// row and is never a valid runtime state for this endpoint.
	if accountID == "" || tenantID == "" {
		logger.Warn("scan_orchestrator: heartbeat evaluation rejected, empty account_id or tenant_id")
		return HeartbeatResult{Evaluated: false, Reason: "missing account_id or tenant_id"}
	}

	// The agent keeps sending telemetry after its account is disabled, and every
	// scan this queues writes recommendations that re-open archived rows.
	active, err := accountIsActive(accountID, tenantID)
	if err != nil {
		logger.Error("scan_orchestrator: heartbeat evaluation: read account status", "error", err)
		return HeartbeatResult{Evaluated: false, Reason: "account status read failed"}
	}
	if !active {
		logger.Debug("scan_orchestrator: heartbeat evaluation skipped, account not active")
		return HeartbeatResult{Evaluated: false, Reason: "account not active"}
	}

	jobs, err := fetchScheduleJobs(ScanAccount{AccountID: accountID, TenantID: tenantID})
	if err != nil {
		logger.Error("scan_orchestrator: heartbeat evaluation: read schedule_jobs", "error", err)
		return HeartbeatResult{Evaluated: false, Reason: "schedule_jobs read failed"}
	}

	now := time.Now()
	missed := missedScanners(jobs, now)
	if len(missed) == 0 {
		return HeartbeatResult{Evaluated: true}
	}

	// Leave out scanners another run is already on, so a scan in progress isn't
	// re-queued on every heartbeat until it finishes. The claim each run takes is
	// what actually prevents a duplicate; this only saves the round trip, so a
	// failed read queues the full list.
	account := ScanAccount{AccountID: accountID, TenantID: tenantID}
	running, err := runningScannersFn(accountID)
	if err != nil {
		logger.Warn("scan_orchestrator: heartbeat evaluation: read running scanners", "error", err)
	}
	missed = withoutScanners(missed, running)
	if len(missed) == 0 || slices.Contains(running, heartbeatEvaluationClaim) {
		return HeartbeatResult{Evaluated: true, Reason: "in-flight"}
	}

	dispatchMissedScanners(ctx, account, missed, logger)
	logger.Info("scan_orchestrator: heartbeat evaluation queued", "missed", missed)
	return HeartbeatResult{Evaluated: true, Queued: missed}
}

// dispatchMissedScanners hands the account's missed scans to the worker
// deployment through the scanner_heartbeat queue. If the publish fails, or the
// queue is switched off, they run on this pod as they did before the queue
// existed, rather than waiting for the next heartbeat.
//
// The publish runs off the request path, so a slow or unreachable broker never
// holds up the 202, and on a context detached from the request, so the caller
// hanging up can't fail a publish the broker has already taken.
func dispatchMissedScanners(ctx *security.RequestContext, account ScanAccount, missed []string, logger *slog.Logger) {
	if !config.Config.FeatureScannerHeartbeatQueueEnabled {
		runMissedInProcessFn(ctx, account, missed, logger)
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("scan_orchestrator: panic queueing heartbeat evaluation", "panic", r)
			}
		}()
		publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), heartbeatPublishTimeout)
		err := publishHeartbeatFn(publishCtx, account)
		cancel()
		if err == nil {
			return
		}
		logger.Warn("scan_orchestrator: could not queue heartbeat evaluation, running it on this pod", "error", err)
		runMissedInProcessFn(ctx, account, missed, logger)
	}()
}

// runMissedInProcess runs the missed scanners in a goroutine on this pod.
//
// The HTTP request that triggered the evaluation has already been answered, so
// the request-scoped context is detached to keep DB and relay calls from being
// cut off, and bounded by heartbeatEvaluationTimeout.
func runMissedInProcess(ctx *security.RequestContext, account ScanAccount, missed []string, logger *slog.Logger) {
	detached, cancel := context.WithTimeout(
		context.WithoutCancel(ctx.GetContext()),
		heartbeatEvaluationTimeout,
	)
	bgCtx := security.NewRequestContext(
		detached,
		ctx.GetSecurityContext(),
		ctx.GetLogger(),
		ctx.GetTracer(),
		ctx.GetMeter(),
	)
	go func() {
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				logger.Error("scan_orchestrator: heartbeat evaluation worker panicked", "panic", r)
			}
		}()
		runMissedEvaluation(bgCtx, account, missed, logger)
	}()
}

// runMissedEvaluation runs the account's missed scanners under the account's
// evaluation claim, so only one evaluation per account runs at a time across
// pods. A second one — a later heartbeat's message, or the fallback after a
// publish whose confirm timed out — skips at once. Each scanner still takes its
// own claim inside runMissedScanners.
func runMissedEvaluation(ctx *security.RequestContext, account ScanAccount, missed []string, logger *slog.Logger) {
	err := withScanClaim(ctx, account, heartbeatEvaluationClaim, func(heldClaim) error {
		runMissedScanners(ctx, account, missed, logger)
		return nil
	})
	if err != nil && !errors.Is(err, ErrScanInProgress) {
		logger.Error("scan_orchestrator: heartbeat evaluation not run", "error", err)
	}
}

// withoutScanners returns scanners minus those in drop, keeping order.
func withoutScanners(scanners, drop []string) []string {
	if len(drop) == 0 {
		return scanners
	}
	skip := make(map[string]struct{}, len(drop))
	for _, d := range drop {
		skip[d] = struct{}{}
	}
	out := make([]string, 0, len(scanners))
	for _, s := range scanners {
		if _, ok := skip[s]; !ok {
			out = append(out, s)
		}
	}
	return out
}

// accountIsActive reports whether the tenant's cloud account has status
// 'active'. An account with no row in the tenant is not active.
func accountIsActive(accountID, tenantID string) (bool, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return false, fmt.Errorf("account status: db: %w", err)
	}
	var status string
	err = dbms.Db.Get(&status, `SELECT status FROM cloud_accounts WHERE id = $1 AND tenant = $2`, accountID, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("account status: %w", err)
	}
	return status == "active", nil
}

// missedScanners returns the scanner names that need to run based on
// schedule_jobs state. Two trigger rules apply:
//
//  1. "Never run" — scanner is not present in schedule_jobs, or
//     last_exec_time_sec is 0.
//  2. "Missed cron" — last_exec_time_sec exists, but the next cron tick after
//     that timestamp has already passed (i.e. nextRun <= now).
//
// Both rules together restore the legacy Robusta "INITIAL_SCHEDULE_DELAY_SEC
// fires NEW jobs ~120s after agent start" behaviour for the first case, and
// recover from agent downtime through a scheduled tick for the second.
func missedScanners(jobs []any, now time.Time) []string {
	all := scheduledScanners()
	missed := make([]string, 0, len(all))
	for _, name := range all {
		cronExpr := cronExpressionForScanner(name)
		if cronExpr == "" {
			continue
		}
		lastExec := lastExecForScanner(jobs, name)
		if lastExec == 0 {
			missed = append(missed, name)
			continue
		}
		nextRun, err := cronNextAfter(cronExpr, time.Unix(lastExec, 0))
		if err != nil {
			// Defensive — every cron in the catalog is hard-coded and unit-tested,
			// but if a future entry has a bad expression, treat as missed so the
			// scan fires (and a parse failure shows up in scan logs).
			missed = append(missed, name)
			continue
		}
		if !nextRun.After(now) {
			missed = append(missed, name)
		}
	}
	return missed
}

// scheduledScanners returns every scanner name that participates in scheduled
// runs: Job-based catalog scanners with a non-empty CronExpression, plus the
// direct-API scanners.
func scheduledScanners() []string {
	out := make([]string, 0, len(ScannerCatalog)+len(DirectAPIScanners))
	for name, s := range ScannerCatalog {
		if s.CronExpression == "" {
			continue
		}
		out = append(out, name)
	}
	for name := range DirectAPIScanners {
		out = append(out, name)
	}
	return out
}

// cronNextAfter parses a 5-field cron expression and returns the next tick
// strictly after the given baseline. Wraps robfig/cron/v3's ParseStandard so
// callers don't have to deal with the parser object.
func cronNextAfter(expr string, baseline time.Time) (time.Time, error) {
	sched, err := cron.ParseStandard(expr)
	if err != nil {
		return time.Time{}, err
	}
	return sched.Next(baseline), nil
}

// runMissedScanners invokes RunOne / direct-API runners for each missed
// scanner, bounded to MaxConcurrentScans. Mirrors RunAllForAccount's worker-
// pool shape but filters to a specified subset.
func runMissedScanners(ctx *security.RequestContext, account ScanAccount, scanners []string, logger *slog.Logger) {
	work := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < MaxConcurrentScans; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("scan_orchestrator: heartbeat worker panicked", "panic", r)
				}
			}()
			for scanner := range work {
				runMissedOne(ctx, account, scanner, logger)
			}
		}()
	}
	for _, s := range scanners {
		work <- s
	}
	close(work)
	wg.Wait()
	logger.Info("scan_orchestrator: heartbeat evaluation complete")
}

// runMissedOne dispatches a single missed scanner to the right run path:
// Job-based scanners go through runOne; direct-API scanners call their
// dedicated runners directly. Errors are logged, not returned. A failed scan
// records a FAILED schedule-job state so it backs off to its next cron tick
// instead of being re-dispatched on every heartbeat.
func runMissedOne(ctx *security.RequestContext, account ScanAccount, scanner string, logger *slog.Logger) {
	scopedLogger := logger.With("scanner", scanner)
	if _, ok := ScannerCatalog[scanner]; ok {
		// runOne runs + persists and, on a scan failure, records a FAILED
		// schedule-job state so this scanner backs off to its next cron tick
		// instead of being re-dispatched on every heartbeat.
		runOne(ctx, account, scanner)
		return
	}
	if _, ok := DirectAPIScanners[scanner]; !ok {
		scopedLogger.Error("scan_orchestrator: heartbeat unknown scanner")
		return
	}
	recordDirectAPIScanResult(ctx, account, scanner, runDirectAPIScanner(ctx, account, scanner), scopedLogger)
}

// recordDirectAPIScanResult handles a direct-API scanner run's error. A failed
// scan is stamped FAILED, with its reason, so the next attempt is the next cron
// tick rather than the next heartbeat — the same back-off runOne gives the
// Job-based scanners.
func recordDirectAPIScanResult(ctx *security.RequestContext, account ScanAccount, scanner string, err error, logger *slog.Logger) {
	switch {
	case err == nil, errors.Is(err, ErrScanInProgress):
	case errors.Is(err, errScanNotStarted):
		// The scan never ran, so it didn't fail: a DB blip while claiming must
		// not push a monthly scanner back a whole cron tick. A scanner given up
		// on after repeated unfinished runs was already stamped by withScanClaim.
		logger.Error("scan_orchestrator: direct-API scan not started", "error", err)
	default:
		logger.Error("scan_orchestrator: direct-API scan failed", "error", err)
		stampScanFailureFn(ctx, account, scanner, err)
	}
}

// runDirectAPIScanner runs one DirectAPIScanners entry under its claim. Each
// runner persists its own results and schedule-job state.
//
// The runners are not fenced before they write the way Job-based scans are:
// they make a few get_resource calls through the relay and finish in seconds,
// well inside the lease, and schedule nothing on the cluster.
func runDirectAPIScanner(ctx *security.RequestContext, account ScanAccount, scanner string) error {
	return withScanClaim(ctx, account, scanner, func(heldClaim) error {
		return runDirectAPIScannerUnclaimed(ctx, account, scanner)
	})
}

func runDirectAPIScannerUnclaimed(ctx *security.RequestContext, account ScanAccount, scanner string) error {
	switch scanner {
	case "certificate_scanner":
		return RunCertificateScan(ctx, account)
	case "k8s_version_upgrade":
		return RunK8sVersionUpgrade(ctx, account)
	case "unused_pv":
		return RunUnusedPVCScan(ctx, account)
	case "secret_env_exposure":
		return RunSecretEnvExposureScan(ctx, account)
	default:
		return errors.New("scan_orchestrator: direct-API scanner has no run path")
	}
}
