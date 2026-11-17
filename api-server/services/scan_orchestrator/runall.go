package scan_orchestrator

import (
	"errors"
	"sync"

	"nudgebee/services/security"
)

// CronScanners is the set of Job-based scanners auto-triggered by the existing
// "K8s Recommendation refresh" + "Security recommendation refresh" crons.
// image_scanner is intentionally omitted here because it requires a target
// image parameter and runs per-image via processImageScanner — RunAllForAccount
// would have nothing to pass.
var CronScanners = []string{
	"popeye_scan",
	"trivy_cis_scan",
	"kube_bench_scan",
	"helm_chart_upgrade",
}

// DirectAPIScannerMeta is the schedule metadata for scanners that are NOT
// Job-based (no ScannerCatalog entry). Map keys are the legacy Robusta
// action_func_name values — kept as-is so the UI parser, which has read
// agent.connection_status -> 'schedule_jobs' since the Robusta era, matches
// these scanners against the labels it already knows.
type DirectAPIScannerMeta struct {
	RuleName       string
	CronExpression string
}

// DirectAPIScanners is the schedule-side companion to ScannerCatalog for the
// three direct-K8s-API scanners (no Job, no catalog entry). EvaluateHeartbeat
// uses this for missed-scan detection; the schedule-job state writer uses it
// to record state under the legacy action_func_name keys.
var DirectAPIScanners = map[string]DirectAPIScannerMeta{
	"certificate_scanner": {RuleName: CertificateExpiryRuleName, CronExpression: "0 12 * * *"},
	"k8s_version_upgrade": {RuleName: KubeProxyVersionRuleName, CronExpression: "0 0 1 * *"},
	"unused_pv":           {RuleName: UnusedPVCRuleName, CronExpression: "0 0 * * *"},
	// No legacy Robusta action_func_name — this scanner has no collector
	// ancestor, so the key is the rule name. Daily: pod specs change on every
	// rollout, so a weekly window would show week-old manifests.
	"secret_env_exposure": {RuleName: SecretEnvExposureRuleName, CronExpression: "0 0 * * *"},
}

// MaxConcurrentScans bounds how many scanners we run in parallel for one
// account. Per-agent concurrency is bounded by the agent's own
// concurrent_job_limit cap (default 5); this is the api-server-side cap.
const MaxConcurrentScans = 4

// RunAllForAccount runs every scanner in CronScanners for one account in
// parallel (bounded by MaxConcurrentScans), persisting each scanner's output
// independently. Failures on one scanner don't block the others.
//
// Caller is the existing recommendation-refresh cron path
// (recommendation.GenerateRecommendation per-account loop).
func RunAllForAccount(ctx *security.RequestContext, account ScanAccount) {
	logger := ctx.GetLogger().With("account_id", account.AccountID, "tenant_id", account.TenantID)

	// Fail fast on empty identifiers — bad upstream data would otherwise let
	// per-tenant queries (Persist, fetchScheduleJobs, …) run unscoped.
	if account.AccountID == "" || account.TenantID == "" {
		logger.Error("scan_orchestrator: RunAllForAccount rejected, empty account_id or tenant_id")
		return
	}

	work := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < MaxConcurrentScans; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("scan_orchestrator: worker panicked", "panic", r)
				}
			}()
			for scanner := range work {
				runOne(ctx, account, scanner)
			}
		}()
	}
	for _, s := range CronScanners {
		work <- s
	}
	close(work)
	wg.Wait()

	// Direct-K8s-API scanners aren't Job-based (Robusta ran them in-process
	// via the Python K8s client). Each fetches via the agent's get_resource
	// primitive, parses, persists. They go through runDirectAPIScanner so the
	// cron takes the same claim as the heartbeat and UI routes. Errors don't
	// block the others — just logged. Each call has its own recover so a panic
	// in one direct-API scanner doesn't stop the others from running.
	for scanner := range DirectAPIScanners {
		func() {
			defer func() {
				if r := recover(); r != nil {
					logger.Error("scan_orchestrator: direct-API scanner panicked", "scanner", scanner, "panic", r)
				}
			}()
			if err := runDirectAPIScanner(ctx, account, scanner); err != nil && !errors.Is(err, ErrScanInProgress) {
				logger.Error("scan_orchestrator: direct-API scanner failed", "scanner", scanner, "error", err)
			}
		}()
	}
	logger.Info("scan_orchestrator: RunAllForAccount complete")
}

// RunOne runs + persists a single scanner for one account. Used by the
// UI-triggered CreateRecommendationJob path (one button click = one scanner).
// Errors are returned so the caller can surface them in the API response;
// ErrScanInProgress means another run holds the scanner's claim.
// Direct-API scanners take no params.
func RunOne(ctx *security.RequestContext, account ScanAccount, scannerName string, params map[string]any) error {
	if _, ok := DirectAPIScanners[scannerName]; ok {
		return runDirectAPIScanner(ctx, account, scannerName)
	}
	// image_scanner runs per image, so its claim is per image: two routes asking
	// for the same image (a double-clicked "Scan image", a click during the cron
	// pass) start one trivy Job, while different images still run side by side.
	if scannerName == "image_scanner" {
		if account.TargetImage == "" {
			return errors.New("scan_orchestrator: image_scanner needs a TargetImage")
		}
		return withScanClaim(ctx, account, imageClaimKey(account.TargetImage), func(c heldClaim) error {
			return runOneAndPersist(ctx, account, scannerName, params, c)
		})
	}
	return withScanClaim(ctx, account, scannerName, func(c heldClaim) error {
		return runOneAndPersist(ctx, account, scannerName, params, c)
	})
}

// runOneAndPersist is RunOne's body. A non-nil claim is checked before writing.
func runOneAndPersist(ctx *security.RequestContext, account ScanAccount, scannerName string, params map[string]any, claim heldClaim) error {
	logger := ctx.GetLogger().With("scanner", scannerName, "account_id", account.AccountID, "tenant_id", account.TenantID)
	recs, err := RunScan(ctx, account, scannerName, params)
	if err != nil {
		logger.Error("scan_orchestrator: RunScan failed", "error", err)
		// Record the failure per-image so the discovery loop backs it off instead of
		// re-selecting it every cycle, and so the failure is visible rather than
		// silent. An image that couldn't be pulled (unscannable) backs off to the
		// longer window and is surfaced distinctly in the UI; a genuine scan failure
		// retries on the short window. Only image_scanner is per-image.
		if scannerName == "image_scanner" {
			status := imageScanStatusFailed
			var detail summaryDetail
			if isImagePullFailure(err) {
				status = imageScanStatusUnscannable
				detail.pullFailure = classifyPullFailure(err)
			}
			if sErr := upsertImageScanSummary(ctx, account, status, nil, err, detail); sErr != nil {
				logger.Error("scan_orchestrator: image scan summary persist error", "image", account.TargetImage, "status", status, "error", sErr)
			}
		}
		return err
	}
	if claim != nil && !claim.stillHeld() {
		logger.Warn("scan_orchestrator: claim taken over while scanning, discarding this run's results")
		return nil
	}
	if err := Persist(ctx, account, scannerName, recs); err != nil {
		return err
	}
	// Record the successful scan per-image (clean or vulnerable). This is what
	// lets a freshly-scanned image leave the candidate pool and what makes a
	// clean image durable/visible. Only image_scanner is per-image.
	if scannerName == "image_scanner" {
		status := imageScanStatusClean
		if len(recs) > 0 {
			status = imageScanStatusVulnerable
		}
		if sErr := upsertImageScanSummary(ctx, account, status, recs, nil, summaryDetail{}); sErr != nil {
			logger.Error("scan_orchestrator: image scan summary persist error", "image", account.TargetImage, "error", sErr)
		}
	}
	return nil
}

// runOne is the unexported worker-pool body used by RunAllForAccount and the
// heartbeat missed-scan path. It swallows errors (logs them) so one bad scanner
// doesn't kill the loop. On a scan failure it records a FAILED schedule-job
// state so the scanner backs off to its next cron tick instead of the heartbeat
// re-dispatching it every ~1min. A Persist failure is not stamped — the scan
// itself succeeded, so the next heartbeat should retry the (cheap) persist.
func runOne(ctx *security.RequestContext, account ScanAccount, scannerName string) {
	logger := ctx.GetLogger().With("scanner", scannerName, "account_id", account.AccountID, "tenant_id", account.TenantID)
	err := withScanClaim(ctx, account, scannerName, func(c heldClaim) error {
		recs, err := RunScan(ctx, account, scannerName, nil)
		if err != nil {
			logger.Error("scan_orchestrator: RunScan failed", "error", err)
			UpsertScheduleJobFailure(ctx, account, scannerName)
			return nil
		}
		if !c.stillHeld() {
			logger.Warn("scan_orchestrator: claim taken over while scanning, discarding this run's results")
			return nil
		}
		if err := Persist(ctx, account, scannerName, recs); err != nil {
			logger.Error("scan_orchestrator: Persist failed", "error", err)
		}
		return nil
	})
	if err != nil && !errors.Is(err, ErrScanInProgress) {
		logger.Error("scan_orchestrator: scan not run", "error", err)
	}
}
