package scan_orchestrator

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/security"
)

// The agent heartbeat that finds missed scans is answered on an API pod. Running
// the scans there in a goroutine kept them off the worker pods they were meant
// for, so EvaluateHeartbeat queues them here and the worker runs them.
//
// The queue is internal to this package — published and consumed only here — so
// its names are constants rather than config.
const (
	heartbeatExchangeName = "scanner_heartbeat_exchange"
	heartbeatQueueName    = "scanner_heartbeat"

	// heartbeatMessageTTL drops a message nobody picked up within two heartbeats.
	// The next heartbeat re-derives the same work from schedule_jobs, so a
	// message that waited longer only adds to a backlog after a worker outage.
	// That makes the heartbeat itself the retry for a lost or expired message.
	heartbeatMessageTTL = 2 * time.Minute

	// heartbeatPublishTimeout bounds the publish, which runs off the request
	// path; past it the scans run on the API pod instead.
	heartbeatPublishTimeout = 15 * time.Second
)

// heartbeatMessage is what EvaluateHeartbeat publishes for one account. It
// carries no scanner list: the worker re-reads schedule_jobs, so a message that
// waited in the queue can't run a scan that has since finished.
type heartbeatMessage struct {
	AccountId string `json:"account_id"`
	TenantId  string `json:"tenant_id"`
}

// Indirection seams so processScannerHeartbeat is unit-testable without a live DB.
var (
	newHeartbeatTenantContext = security.NewSecurityContextForTenantAdmin
	accountIsActiveFn         = accountIsActive
	fetchScheduleJobsFn       = fetchScheduleJobs
	runMissedEvaluationFn     = runMissedEvaluation
)

func init() {
	// Do not dial RabbitMQ during tests.
	if testing.Testing() {
		return
	}
	err := common.MqConsume(
		heartbeatExchangeName,
		heartbeatQueueName,
		heartbeatQueueName,
		config.Config.RabbitMqScannerHeartbeatConcurrency,
		processScannerHeartbeat,
		common.MqConsumeWithDurableQueue(),
	)
	if err != nil {
		slog.Error("scanner_heartbeat_queue: failed to start consumer", "error", err)
	}
}

// publishHeartbeat queues one account's missed-scan evaluation.
//
// Persistent so a broker restart doesn't drop it, and mandatory so a publish
// nobody can receive — the worker has not declared the queue yet, as on a fresh
// install — returns an error instead of a successful confirm. Callers must run
// the work themselves when this fails.
func publishHeartbeat(ctx context.Context, account ScanAccount) error {
	return common.MqPublish(
		heartbeatExchangeName,
		heartbeatQueueName,
		heartbeatMessage{AccountId: account.AccountID, TenantId: account.TenantID},
		common.MqPublishWithPersistentDelivery(),
		common.MqPublishWithMandatory(),
		common.MqPublishWithExpiration(heartbeatMessageTTL),
		common.MqPublishWithContext(ctx),
	)
}

// processScannerHeartbeat runs one account's missed scans on the worker.
//
// It returns nil on every path. MqConsume NackRequeues on an error, with no
// dead-letter queue and no delivery limit, so a returned error would redeliver
// forever. A failed evaluation is retried by the next heartbeat, a minute later.
func processScannerHeartbeat(msgCtx context.Context, data []byte) error {
	var msg heartbeatMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		slog.Error("scanner_heartbeat_queue: failed to unmarshal message, dropping", "error", err, "data", string(data))
		return nil
	}
	account := ScanAccount{AccountID: strings.TrimSpace(msg.AccountId), TenantID: strings.TrimSpace(msg.TenantId)}
	if account.AccountID == "" || account.TenantID == "" {
		slog.Error("scanner_heartbeat_queue: message missing account_id or tenant_id, dropping",
			"account_id", account.AccountID, "tenant_id", account.TenantID)
		return nil
	}
	logger := slog.Default().With("account_id", account.AccountID, "tenant_id", account.TenantID)

	// Re-check what the handler checked: the message may have waited, and in that
	// time the account may have been disabled or the scans may have run.
	active, err := accountIsActiveFn(account.AccountID, account.TenantID)
	if err != nil {
		logger.Error("scanner_heartbeat_queue: read account status", "error", err)
		return nil
	}
	if !active {
		return nil
	}
	jobs, err := fetchScheduleJobsFn(account)
	if err != nil {
		logger.Error("scanner_heartbeat_queue: read schedule_jobs", "error", err)
		return nil
	}
	missed := missedScanners(jobs, time.Now())
	if len(missed) == 0 {
		return nil
	}

	secCtx := newHeartbeatTenantContext(account.TenantID)
	if secCtx == nil {
		logger.Error("scanner_heartbeat_queue: nil tenant-admin context, dropping")
		return nil
	}
	runCtx, cancel := context.WithTimeout(msgCtx, heartbeatEvaluationTimeout)
	defer cancel()
	func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("scanner_heartbeat_queue: panic running missed scanners", "panic", r)
			}
		}()
		// Runs under the account's evaluation claim, and each scanner under its
		// own, so work already running elsewhere is skipped.
		runMissedEvaluationFn(security.NewRequestContext(runCtx, secCtx, logger, nil, nil), account, missed, logger)
	}()
	return nil
}
