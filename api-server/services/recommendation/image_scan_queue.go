package recommendation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/scan_orchestrator"
	"nudgebee/services/security"
)

// A manual "Scan image" is answered on an API pod. Its scans used to run there
// in a goroutine, off the worker pods meant for them and lost whenever that pod
// restarted, so ScanImage queues them here and the worker runs them.
//
// The queue is internal to this package — published and consumed only here — so
// its names are constants rather than config.
const (
	imageScanExchangeName = "image_scan_exchange"
	imageScanQueueName    = "image_scan"

	// imageScanPublishTimeout bounds publishing one click's messages, which runs
	// off the request path; images not queued by then run on the API pod.
	imageScanPublishTimeout = 15 * time.Second
)

// imageScanRunTimeout bounds one image: RunScan enforces OverallTimeout itself,
// and the margin covers the log fetch, the Job delete and Persist. One message
// per image keeps every delivery well inside the broker's consumer_timeout
// (3600s on our installs), past which it is redelivered.
var imageScanRunTimeout = scan_orchestrator.OverallTimeout + 5*time.Minute

// manualImageScan is one image a manual scan asked for, as ScanImage found it.
type manualImageScan struct {
	Image     string
	Pod       string
	Namespace string
	Node      string
}

// imageScanMessage is what ScanImage publishes, one per image. It carries the
// workload rather than the pod and node: the worker looks those up again, since
// a pod rescheduled while the message waited would pin the scan to a node that
// no longer has the image.
//
// The messages have no expiry. Unlike the agent heartbeat, nothing re-sends a
// click, so an expired message would be a scan the user asked for that never
// runs. RequestedAt lets a redelivered message skip an image scanned since.
type imageScanMessage struct {
	AccountId   string    `json:"account_id"`
	TenantId    string    `json:"tenant_id"`
	Namespace   string    `json:"namespace"`
	Workload    string    `json:"workload"`
	Image       string    `json:"image"`
	RequestedAt time.Time `json:"requested_at"`
}

// Indirection seams so the dispatch and the consumer are unit-testable without a
// broker or a database.
var (
	publishImageScanFn        = publishImageScan
	runImageScansInProcessFn  = runImageScansInProcess
	newImageScanTenantContext = security.NewSecurityContextForTenantAdmin
	runImageScanFn            = scan_orchestrator.RunOne
	imageScanAllowedFn        = imageScanAllowed
	lastImageScanAtFn         = lastImageScanAt
	locateImageFn             = locateImage
)

func init() {
	// Do not dial RabbitMQ during tests.
	if testing.Testing() {
		return
	}
	err := common.MqConsume(
		imageScanExchangeName,
		imageScanQueueName,
		imageScanQueueName,
		config.Config.RabbitMqImageScanConcurrency,
		processManualImageScan,
		common.MqConsumeWithDurableQueue(),
	)
	if err != nil {
		slog.Error("image_scan_queue: failed to start consumer", "error", err)
	}
}

// dispatchManualImageScans hands a manual scan's images to the worker
// deployment, one message per image. Images that can't be queued — or all of
// them, when the queue is switched off — run on this pod as they did before the
// queue existed, rather than being dropped.
//
// The publishes run off the request path, so a slow or unreachable broker never
// holds up the response, and on a context detached from the request, so the
// caller hanging up can't fail a publish the broker has already taken.
func dispatchManualImageScans(ctx *security.RequestContext, accountId, tenantId, namespace, workload string, images []manualImageScan) {
	if !config.Config.FeatureImageScanQueueEnabled {
		runImageScansInProcessFn(ctx, accountId, tenantId, images)
		return
	}
	requestedAt := time.Now().UTC()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				ctx.GetLogger().Error("image_scan_queue: panic queueing manual scan", "panic", r)
			}
		}()
		publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), imageScanPublishTimeout)
		defer cancel()
		var unqueued []manualImageScan
		for _, img := range images {
			err := publishImageScanFn(publishCtx, imageScanMessage{
				AccountId: accountId, TenantId: tenantId, Namespace: namespace, Workload: workload,
				Image: img.Image, RequestedAt: requestedAt,
			})
			if err != nil {
				ctx.GetLogger().Warn("image_scan_queue: could not queue image scan, running it on this pod",
					"image", img.Image, "account_id", accountId, "error", err)
				unqueued = append(unqueued, img)
			}
		}
		if len(unqueued) > 0 {
			runImageScansInProcessFn(ctx, accountId, tenantId, unqueued)
		}
	}()
}

// publishImageScan queues one image of a manual scan.
//
// Durable and persistent so a broker restart doesn't drop it, and mandatory so a
// publish nobody can receive — the worker has not declared the queue yet, as on
// a fresh install — returns an error instead of a successful confirm.
func publishImageScan(ctx context.Context, msg imageScanMessage) error {
	return common.MqPublish(
		imageScanExchangeName,
		imageScanQueueName,
		msg,
		common.MqPublishWithPersistentDelivery(),
		common.MqPublishWithMandatory(),
		common.MqPublishWithContext(ctx),
	)
}

// runImageScansInProcess scans the images one after another in a goroutine on
// this pod: the path every manual scan took before the queue existed. Detached
// from the request context (cancelled when the handler returns) but bounded.
func runImageScansInProcess(ctx *security.RequestContext, accountId, tenantId string, images []manualImageScan) {
	detachedCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), 30*time.Minute)
	scanCtx := security.NewRequestContext(detachedCtx, ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
	go func() {
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				ctx.GetLogger().Error("image_scanner: manual scan panicked", "panic", r)
			}
		}()
		for _, img := range images {
			err := runImageScanFn(scanCtx, scan_orchestrator.ScanAccount{
				AccountID: accountId,
				// The account's tenant, validated against the caller's by ScanImage.
				// The per-pod k8s_pods row can't supply it: tenant_id is a uuid
				// column, so MapScan hands back a non-string and every scan no-ops.
				TenantID:        tenantId,
				TargetImage:     img.Image,
				TargetNode:      img.Node,
				TargetNamespace: img.Namespace,
				TargetPodName:   img.Pod,
			}, "image_scanner", nil)
			if err != nil && !errors.Is(err, scan_orchestrator.ErrScanInProgress) {
				ctx.GetLogger().Error("image_scanner: manual per-image scan failed", "image", img.Image, "error", err)
			}
		}
	}()
}

// processManualImageScan scans one image of a manual scan on the worker.
//
// It returns nil on every path. MqConsume NackRequeues on an error, with no
// dead-letter queue and no delivery limit, so a returned error would redeliver
// forever. A worker killed mid-scan leaves the message unacked; the redelivery
// finds the image's claim still live and skips it, so one image can't crash-loop
// the worker. The next scheduled pass picks it up.
func processManualImageScan(msgCtx context.Context, data []byte) error {
	var msg imageScanMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		slog.Error("image_scan_queue: failed to unmarshal message, dropping", "error", err, "data", string(data))
		return nil
	}
	msg.AccountId, msg.TenantId = strings.TrimSpace(msg.AccountId), strings.TrimSpace(msg.TenantId)
	if msg.AccountId == "" || msg.TenantId == "" || msg.Image == "" || msg.Namespace == "" || msg.Workload == "" {
		slog.Error("image_scan_queue: incomplete message, dropping", "data", string(data))
		return nil
	}
	logger := slog.Default().With("account_id", msg.AccountId, "tenant_id", msg.TenantId, "image", msg.Image)
	secCtx := newImageScanTenantContext(msg.TenantId)
	if secCtx == nil {
		logger.Error("image_scan_queue: nil tenant-admin context, dropping")
		return nil
	}
	runCtx, cancel := context.WithTimeout(msgCtx, imageScanRunTimeout)
	defer cancel()
	ctx := security.NewRequestContext(runCtx, secCtx, logger, nil, nil)

	// Re-check what may have changed while the message waited.
	allowed, err := imageScanAllowedFn(ctx, msg.AccountId, msg.Namespace)
	if err != nil {
		logger.Error("image_scan_queue: read image-scan settings", "error", err)
		return nil
	}
	if !allowed {
		logger.Info("image_scan_queue: image scanning now disabled for this account or namespace, skipping")
		return nil
	}
	scannedAt, err := lastImageScanAtFn(msg.AccountId, msg.TenantId, msg.Image)
	if err != nil {
		logger.Error("image_scan_queue: read last scan time", "error", err)
		return nil
	}
	if !scannedAt.IsZero() && !scannedAt.Before(msg.RequestedAt) {
		logger.Info("image_scan_queue: image already scanned since the request, skipping")
		return nil
	}
	target, found, err := locateImageFn(msg.AccountId, msg.Namespace, msg.Workload, msg.Image)
	if err != nil {
		logger.Error("image_scan_queue: locate image", "error", err)
		return nil
	}
	if !found {
		// The fs-scan pins the Job to the node holding the image; with no running
		// pod there is nothing to scan.
		logger.Info("image_scan_queue: image no longer running in the workload, skipping")
		return nil
	}

	func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("image_scan_queue: panic scanning image", "panic", r)
			}
		}()
		err := runImageScanFn(ctx, scan_orchestrator.ScanAccount{
			AccountID:       msg.AccountId,
			TenantID:        msg.TenantId,
			TargetImage:     msg.Image,
			TargetNode:      target.Node,
			TargetNamespace: target.Namespace,
			TargetPodName:   target.Pod,
		}, "image_scanner", nil)
		if err != nil && !errors.Is(err, scan_orchestrator.ErrScanInProgress) {
			logger.Error("image_scanner: manual per-image scan failed", "error", err)
		}
	}()
	return nil
}

// imageScanAllowed applies the same per-account settings ScanImage checked.
func imageScanAllowed(ctx *security.RequestContext, accountId, namespace string) (bool, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return false, err
	}
	settings := getImageScanSettings(ctx, dbms, accountId)
	return settings.IsEnabled() && !settings.isNamespaceExcluded(namespace), nil
}

// lastImageScanAt returns when the image was last scanned, from its image-scan
// summary, or the zero time if it never was. scanned_at is written by the
// scanner on every outcome — clean, vulnerable, failed or unscannable.
func lastImageScanAt(accountId, tenantId, image string) (time.Time, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return time.Time{}, err
	}
	var raw sql.NullString
	err = dbms.Db.Get(&raw, `
		SELECT recommendation->>'scanned_at' FROM recommendation
		 WHERE cloud_account_id = $1 AND tenant_id = $2
		   AND category = 'Security' AND rule_name = 'image_scan_summary'
		   AND account_object_id = $3 AND status != 'Archive'
		 LIMIT 1`, accountId, tenantId, image)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !raw.Valid) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	t, perr := time.Parse(time.RFC3339, raw.String)
	if perr != nil {
		// Unparseable reads as never scanned, which scans rather than skips.
		return time.Time{}, nil
	}
	return t, nil
}

// locateImage finds a running pod of the workload with the image, and its node.
func locateImage(accountId, namespace, workload, image string) (manualImageScan, bool, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return manualImageScan{}, false, err
	}
	var row struct {
		Pod       string         `db:"name"`
		Namespace string         `db:"namespace"`
		Node      sql.NullString `db:"node"`
	}
	err = dbms.Db.Get(&row, `
		SELECT cr.name, cr.namespace, cr.meta->>'node' AS node
		  FROM k8s_pods cr,
		       LATERAL jsonb_array_elements(cr.meta->'config'->'containers') AS container
		 WHERE cr.is_active IS NOT FALSE
		   AND cr.status = 'Running'
		   AND cr.cloud_account_id = $1
		   AND cr.namespace = $2
		   AND cr.workload_name = $3
		   AND container->>'image' = $4
		   AND COALESCE(cr.meta->>'node', '') != ''
		 LIMIT 1`, accountId, namespace, workload, image)
	if errors.Is(err, sql.ErrNoRows) {
		return manualImageScan{}, false, nil
	}
	if err != nil {
		return manualImageScan{}, false, err
	}
	return manualImageScan{Image: image, Pod: row.Pod, Namespace: row.Namespace, Node: row.Node.String}, true, nil
}
