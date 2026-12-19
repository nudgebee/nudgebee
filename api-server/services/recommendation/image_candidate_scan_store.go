package recommendation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/scan_orchestrator"
	"nudgebee/services/security"

	"github.com/google/uuid"
)

// A candidate scan takes minutes, so it runs in the background: ScanImageCandidate
// records a row and queues a message, the worker runs the scan and stores the
// result in the row, and GetImageCandidateScan reads it. The message is durable and
// acked only when the scan ends, so a worker replaced mid-scan leaves it for the
// next worker, which runs the scan again.
const (
	candidateScanExchangeName = "image_candidate_scan_exchange"
	candidateScanQueueName    = "image_candidate_scan"

	candidateScanRunning = "running"
	candidateScanDone    = "done"

	// candidateScanMaxAttempts bounds how often a scan is started, so a scan that
	// kills its worker cannot crash-loop the pool through redeliveries.
	candidateScanMaxAttempts = 3

	// candidateScanPublishTimeout bounds queueing a scan.
	candidateScanPublishTimeout = 15 * time.Second
)

// candidateScanRunTimeout bounds one attempt: a baseline and a candidate scan, each
// with its OverallTimeout, plus the log fetches and Job deletes.
var candidateScanRunTimeout = 2*scan_orchestrator.OverallTimeout + 5*time.Minute

// ImageCandidateScanState is the answer to starting a scan and to reading one.
// Result is set once Status is "done".
type ImageCandidateScanState struct {
	ScanId string                                 `json:"scan_id"`
	Status string                                 `json:"status"`
	Result *scan_orchestrator.CandidateScanResult `json:"result,omitempty"`
}

// candidateScanMessage names the row to run. The target lives in the row.
type candidateScanMessage struct {
	ScanId   string `json:"scan_id"`
	TenantId string `json:"tenant_id"`
}

// Seams for tests.
var (
	insertCandidateScanFn  = insertCandidateScan
	deleteCandidateScanFn  = deleteCandidateScan
	publishCandidateScanFn = publishCandidateScan
	claimCandidateScanFn   = claimCandidateScan
	saveCandidateScanFn    = saveCandidateScan
	runCandidateScanFn     = scan_orchestrator.RunCandidateScan
	newCandidateScanTenant = security.NewSecurityContextForTenantAdmin
)

func init() {
	// Do not dial RabbitMQ during tests.
	if testing.Testing() {
		return
	}
	err := common.MqConsume(
		candidateScanExchangeName,
		candidateScanQueueName,
		candidateScanQueueName,
		config.Config.RabbitMqImageScanConcurrency,
		processCandidateScan,
		common.MqConsumeWithDurableQueue(),
	)
	if err != nil {
		slog.Error("image_candidate_scan: failed to start consumer", "error", err)
	}
}

// queueCandidateScan records the scan and queues it for the worker.
func queueCandidateScan(ctx *security.RequestContext, target scan_orchestrator.CandidateTarget) (string, error) {
	id, err := insertCandidateScanFn(target)
	if err != nil {
		return "", err
	}
	publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), candidateScanPublishTimeout)
	defer cancel()
	if err := publishCandidateScanFn(publishCtx, candidateScanMessage{ScanId: id, TenantId: target.TenantID}); err != nil {
		// Nothing will run it, so do not leave a scan that reads as running forever.
		if delErr := deleteCandidateScanFn(id); delErr != nil {
			ctx.GetLogger().Warn("image_candidate_scan: could not remove an unqueued scan", "scan_id", id, "error", delErr)
		}
		return "", fmt.Errorf("recommendation: queue image candidate scan: %w", err)
	}
	return id, nil
}

// publishCandidateScan is durable and mandatory: a publish nobody can receive
// returns an error instead of a successful confirm.
func publishCandidateScan(ctx context.Context, msg candidateScanMessage) error {
	return common.MqPublish(
		candidateScanExchangeName,
		candidateScanQueueName,
		msg,
		common.MqPublishWithPersistentDelivery(),
		common.MqPublishWithMandatory(),
		common.MqPublishWithContext(ctx),
	)
}

// GetImageCandidateScan returns a scan started by ScanImageCandidate: its result
// once it ends, "running" until then. A scan of another tenant reads as not found.
func GetImageCandidateScan(ctx *security.RequestContext, scanId string) (ImageCandidateScanState, error) {
	var none ImageCandidateScanState
	if _, err := uuid.Parse(scanId); err != nil {
		return none, common.ErrorBadRequest("invalid scan_id format")
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return none, err
	}
	var row struct {
		AccountId string         `db:"cloud_account_id"`
		Status    string         `db:"status"`
		Result    sql.NullString `db:"result"`
	}
	err = dbms.Db.Get(&row, `
		SELECT cloud_account_id::text AS cloud_account_id, status, result::text AS result
		  FROM image_candidate_scans
		 WHERE id = $1::uuid AND tenant_id = $2::uuid`, scanId, ctx.GetSecurityContext().GetTenantId())
	if errors.Is(err, sql.ErrNoRows) {
		return none, common.ErrorNotFound("image candidate scan not found")
	}
	if err != nil {
		return none, fmt.Errorf("recommendation: read image candidate scan: %w", err)
	}
	if !ctx.GetSecurityContext().CanAccessAccount(row.AccountId, security.SecurityAccessTypeRead) {
		return none, common.ErrorNotFound("image candidate scan not found")
	}
	state := ImageCandidateScanState{ScanId: scanId, Status: row.Status}
	if row.Result.Valid {
		var result scan_orchestrator.CandidateScanResult
		if err := json.Unmarshal([]byte(row.Result.String), &result); err != nil {
			return none, fmt.Errorf("recommendation: decode image candidate scan result: %w", err)
		}
		state.Result = &result
	}
	return state, nil
}

// processCandidateScan runs one queued scan on the worker.
//
// It returns nil on every path: MqConsume requeues on an error with no delivery
// limit. A worker killed mid-scan never returns, so the broker redelivers the
// message and the scan starts again, up to candidateScanMaxAttempts.
func processCandidateScan(msgCtx context.Context, data []byte) error {
	var msg candidateScanMessage
	if err := json.Unmarshal(data, &msg); err != nil || msg.ScanId == "" || msg.TenantId == "" {
		slog.Error("image_candidate_scan: bad message, dropping", "error", err, "data", string(data))
		return nil
	}
	logger := slog.Default().With("scan_id", msg.ScanId, "tenant_id", msg.TenantId)
	target, attempts, found, err := claimCandidateScanFn(msg.ScanId, msg.TenantId)
	if err != nil {
		logger.Error("image_candidate_scan: claim failed", "error", err)
		return nil
	}
	if !found {
		logger.Info("image_candidate_scan: already finished or gone, skipping")
		return nil
	}
	if attempts > candidateScanMaxAttempts {
		failed := scan_orchestrator.CandidateScanResult{
			Outcome: scan_orchestrator.CandidateFailed,
			Fixed:   []scan_orchestrator.CandidateFinding{}, Left: []scan_orchestrator.CandidateFinding{}, New: []scan_orchestrator.CandidateFinding{},
			Analysers: []string{},
			Notes:     []string{"The scan was interrupted too many times to finish."},
		}
		if err := saveCandidateScanFn(msg.ScanId, failed); err != nil {
			logger.Error("image_candidate_scan: could not record the failure", "error", err)
		}
		return nil
	}

	secCtx := newCandidateScanTenant(msg.TenantId)
	if secCtx == nil {
		logger.Error("image_candidate_scan: nil tenant-admin context, dropping")
		return nil
	}
	runCtx, cancel := context.WithTimeout(msgCtx, candidateScanRunTimeout)
	defer cancel()
	ctx := security.NewRequestContext(runCtx, secCtx, logger, nil, nil)

	func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("image_candidate_scan: panic scanning", "panic", r)
				// The message is acked on return, so without this the scan would read as running forever.
				failed := scan_orchestrator.CandidateScanResult{
					Outcome: scan_orchestrator.CandidateFailed,
					Fixed:   []scan_orchestrator.CandidateFinding{}, Left: []scan_orchestrator.CandidateFinding{}, New: []scan_orchestrator.CandidateFinding{},
					Analysers: []string{},
					Notes:     []string{"The scan panicked and could not complete."},
				}
				if err := saveCandidateScanFn(msg.ScanId, failed); err != nil {
					logger.Error("image_candidate_scan: could not record the panic", "error", err)
				}
			}
		}()
		result := runCandidateScanFn(ctx, target)
		if err := saveCandidateScanFn(msg.ScanId, result); err != nil {
			logger.Error("image_candidate_scan: could not store the result", "error", err)
		}
	}()
	return nil
}

func insertCandidateScan(target scan_orchestrator.CandidateTarget) (string, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(target)
	if err != nil {
		return "", err
	}
	var id string
	err = dbms.Db.Get(&id, `
		INSERT INTO image_candidate_scans (tenant_id, cloud_account_id, target)
		VALUES ($1, $2, $3::jsonb)
		RETURNING id::text`, target.TenantID, target.AccountID, string(raw))
	if err != nil {
		return "", fmt.Errorf("recommendation: record image candidate scan: %w", err)
	}
	return id, nil
}

func deleteCandidateScan(id string) error {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return err
	}
	_, err = dbms.Db.Exec(`DELETE FROM image_candidate_scans WHERE id = $1::uuid`, id)
	return err
}

// claimCandidateScan counts an attempt on a scan that is still running and
// returns its target. found is false for a scan that is done or gone.
func claimCandidateScan(id, tenantId string) (target scan_orchestrator.CandidateTarget, attempts int, found bool, err error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return target, 0, false, err
	}
	var row struct {
		Target   string `db:"target"`
		Attempts int    `db:"attempts"`
	}
	err = dbms.Db.Get(&row, `
		UPDATE image_candidate_scans
		   SET attempts = attempts + 1, updated_at = now()
		 WHERE id = $1::uuid AND tenant_id = $2::uuid AND status = $3
		RETURNING target::text AS target, attempts`, id, tenantId, candidateScanRunning)
	if errors.Is(err, sql.ErrNoRows) {
		return target, 0, false, nil
	}
	if err != nil {
		return target, 0, false, err
	}
	if err := json.Unmarshal([]byte(row.Target), &target); err != nil {
		return target, 0, false, fmt.Errorf("decode target: %w", err)
	}
	return target, row.Attempts, true, nil
}

func saveCandidateScan(id string, result scan_orchestrator.CandidateScanResult) error {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = dbms.Db.Exec(`
		UPDATE image_candidate_scans
		   SET status = $2, result = $3::jsonb, updated_at = now()
		 WHERE id = $1::uuid`, id, candidateScanDone, string(raw))
	return err
}
