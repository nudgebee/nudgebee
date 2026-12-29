package scan_orchestrator

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"nudgebee/services/security"
)

// Tunables — exported so tests can shrink the loop. Production stays at defaults.
var (
	OverallTimeout      = 15 * time.Minute
	InitialPollInterval = 5 * time.Second
	MaxPollInterval     = 60 * time.Second
	ScheduleRetryWait   = 30 * time.Second // for concurrent_job_limit responses
	MaxScheduleRetries  = 3
)

// ErrAgentAtCap means the agent kept refusing the Job at its concurrency cap, so
// nothing ran. A caller can try again later.
var ErrAgentAtCap = errors.New("agent stayed at concurrency cap; abandoning")

// RunScan drives one scanner end-to-end for one account: schedule the Job,
// poll until it's done (or the deadline is hit), fetch logs, parse, return
// recommendations.
//
// Persistence is the caller's responsibility — keeps RunScan testable in
// isolation without a database. The cron handler is what UPSERTs into the
// recommendation table (so the existing path stays the source of truth for
// schema + archive semantics).
func RunScan(ctx *security.RequestContext, account ScanAccount, scannerName string, params map[string]any) ([]Recommendation, error) {
	stdout, err := runScanJob(ctx, account, scannerName, params)
	if err != nil {
		return nil, err
	}
	recs, err := ScannerCatalog[scannerName].Parse(stdout, account)
	if err != nil {
		return nil, withReason(reasonOutputUnreadable, fmt.Errorf("parse: %w", err))
	}
	ctx.GetLogger().Info("scan_orchestrator: completed", "scanner", scannerName, "account_id", account.AccountID, "recommendations", len(recs))
	return recs, nil
}

// runScanJob runs the scanner's Job and returns its stdout.
func runScanJob(ctx *security.RequestContext, account ScanAccount, scannerName string, params map[string]any) (string, error) {
	scanner, ok := ScannerCatalog[scannerName]
	if !ok {
		return "", fmt.Errorf("scan_orchestrator: unknown scanner %q", scannerName)
	}
	if account.AccountID == "" {
		return "", errors.New("scan_orchestrator: AccountID is required")
	}
	if account.TenantID == "" {
		return "", errors.New("scan_orchestrator: TenantID is required")
	}

	logger := ctx.GetLogger().With("scanner", scannerName, "account_id", account.AccountID, "tenant_id", account.TenantID)

	spec := scanner.BuildSpec(account, params)
	resolveServiceAccountPlaceholder(&spec, account.ServiceAccount)

	deadline := time.Now().Add(OverallTimeout)

	// Schedule (with bounded retry on concurrent_job_limit).
	jobName, jobUUID, err := scheduleWithBackoff(account.AccountID, spec, deadline, logger)
	if err != nil {
		return "", withReason(reasonNotStarted, fmt.Errorf("schedule: %w", err))
	}
	logger = logger.With("job_name", jobName, "job_uuid", jobUUID)
	logger.Info("scan_orchestrator: scheduled")

	// Poll.
	final, err := pollUntilDone(account.AccountID, jobName, deadline, logger)
	if err != nil {
		return "", withReason(reasonAgentLost, fmt.Errorf("wait: %w", err))
	}
	if final.Status != "Complete" {
		// Terminal but not successful — typically Failed, which now includes a pod
		// wedged in ImagePullBackOff that the agent surfaces as Failed (it earns no
		// Job Failed condition, so neither the TTL controller nor the agent reaper —
		// both finished-only — would ever collect it). There are no logs to fetch on
		// this path, so delete the Job now rather than letting it linger and re-pile
		// each scan cycle. NotFound means it's already gone. Best-effort: the agent
		// reaper + Job TTL remain backstops, so a delete failure is non-fatal.
		if final.Status != "NotFound" {
			if delErr := deleteJob(account.AccountID, jobName); delErr != nil {
				logger.Warn("scan_orchestrator: failed-job delete failed; relying on agent reaper/TTL", "error", delErr)
			}
		}
		return "", withReason(jobFailureReason(final), fmt.Errorf("scan_orchestrator: job %s ended in %s: %s", jobName, final.Status, final.FailureReason))
	}

	// Fetch + parse.
	logs, err := getJobLogs(account.AccountID, jobName)
	if err != nil {
		return "", withReason(reasonOutputNotFetched, fmt.Errorf("logs: %w", err))
	}
	// Logs are in hand — the Job has served its purpose. Delete it now (cascades
	// to its pods) so cleanup doesn't depend on the cluster's TTLAfterFinished
	// controller, which may be disabled in customer environments. Best-effort:
	// the agent's background reaper + the Job's TTL are the backstops, so a
	// delete failure (incl. an older agent without delete_k8s_job) is non-fatal.
	if delErr := deleteJob(account.AccountID, jobName); delErr != nil {
		logger.Warn("scan_orchestrator: post-scan job delete failed; relying on agent reaper/TTL", "error", delErr)
	}
	if logs.Truncated {
		logger.Warn("scan_orchestrator: stdout truncated", "bytes_dropped", logs.StdoutBytesDropped)
	}
	stdout, err := unwrapReportEnvelope(logs.Stdout)
	if err != nil {
		return "", withReason(reasonOutputUnreadable, fmt.Errorf("scan_orchestrator: job %s: %w", jobName, err))
	}
	if strings.TrimSpace(stdout) == "" {
		return "", withReason(reasonNoOutput, fmt.Errorf("scan_orchestrator: job %s produced no output", jobName))
	}

	return stdout, nil
}

func scheduleWithBackoff(accountID string, spec JobSpec, deadline time.Time, logger *slog.Logger) (jobName, jobUUID string, err error) {
	for attempt := 0; attempt < MaxScheduleRetries; attempt++ {
		if time.Now().After(deadline) {
			return "", "", withReason(reasonAgentAtCap, errors.New("schedule deadline exceeded before agent accepted the Job"))
		}
		jobName, jobUUID, scheduled, err := scheduleJob(accountID, spec)
		if err != nil {
			return "", "", err
		}
		if scheduled {
			return jobName, jobUUID, nil
		}
		// concurrent_job_limit — wait and retry.
		logger.Info("scan_orchestrator: agent at concurrency cap, backing off", "attempt", attempt+1)
		time.Sleep(ScheduleRetryWait)
	}
	return "", "", withReason(reasonAgentAtCap, ErrAgentAtCap)
}

func pollUntilDone(accountID, jobName string, deadline time.Time, logger *slog.Logger) (jobStatus, error) {
	interval := InitialPollInterval
	for {
		if time.Now().After(deadline) {
			return jobStatus{}, withReason(reasonTimedOut, fmt.Errorf("scan_orchestrator: deadline %s exceeded for job %s", OverallTimeout, jobName))
		}
		s, err := waitForJob(accountID, jobName)
		if err != nil {
			return s, err
		}
		switch s.Status {
		case "Complete", "Failed", "NotFound":
			return s, nil
		}
		// Running. Sleep with exponential backoff up to MaxPollInterval.
		time.Sleep(interval)
		interval *= 2
		if interval > MaxPollInterval {
			interval = MaxPollInterval
		}
	}
}
