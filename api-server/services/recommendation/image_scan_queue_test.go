package recommendation

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"nudgebee/services/config"
	"nudgebee/services/scan_orchestrator"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func imageScanTestCtx() *security.RequestContext {
	return security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
}

// stubImageDispatch replaces the broker and in-process seams. failImages lists
// the images whose publish fails. inProcess receives each in-process batch.
func stubImageDispatch(t *testing.T, queueEnabled bool, failImages ...string) (published chan imageScanMessage, inProcess chan []manualImageScan) {
	t.Helper()
	published = make(chan imageScanMessage, 10)
	inProcess = make(chan []manualImageScan, 1)
	fail := map[string]bool{}
	for _, img := range failImages {
		fail[img] = true
	}
	prevPublish, prevInProcess, prevFlag := publishImageScanFn, runImageScansInProcessFn, config.Config.FeatureImageScanQueueEnabled
	config.Config.FeatureImageScanQueueEnabled = queueEnabled
	publishImageScanFn = func(_ context.Context, msg imageScanMessage) error {
		published <- msg
		if fail[msg.Image] {
			return errors.New("message unroutable")
		}
		return nil
	}
	runImageScansInProcessFn = func(_ *security.RequestContext, _, _ string, images []manualImageScan) {
		inProcess <- images
	}
	t.Cleanup(func() {
		publishImageScanFn, runImageScansInProcessFn = prevPublish, prevInProcess
		config.Config.FeatureImageScanQueueEnabled = prevFlag
	})
	return published, inProcess
}

var twoImages = []manualImageScan{
	{Image: "nginx:1.27", Pod: "web-1", Namespace: "shop", Node: "node-a"},
	{Image: "redis:7", Pod: "web-1", Namespace: "shop", Node: "node-a"},
}

func waitFor[T any](t *testing.T, ch chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func noneOf[T any](t *testing.T, ch chan T, what string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("unexpected %s: %v", what, v)
	case <-time.After(150 * time.Millisecond):
	}
}

// One message per image keeps each delivery to one trivy Job, well inside the
// broker's consumer_timeout.
func TestDispatchManualImageScans_QueuesOneMessagePerImage(t *testing.T) {
	published, inProcess := stubImageDispatch(t, true)

	dispatchManualImageScans(imageScanTestCtx(), "acc", "ten", "shop", "web", twoImages)

	msgs := []imageScanMessage{waitFor(t, published, "first publish"), waitFor(t, published, "second publish")}
	noneOf(t, inProcess, "in-process run after successful publishes")
	for i, msg := range msgs {
		assert.Equal(t, twoImages[i].Image, msg.Image)
		assert.Equal(t, "acc", msg.AccountId)
		assert.Equal(t, "ten", msg.TenantId)
		assert.Equal(t, "shop", msg.Namespace)
		assert.Equal(t, "web", msg.Workload)
		assert.False(t, msg.RequestedAt.IsZero())
	}
	assert.Equal(t, msgs[0].RequestedAt, msgs[1].RequestedAt, "one click, one request time")
}

// An image that can't be queued runs on this pod; the ones queued don't run twice.
func TestDispatchManualImageScans_UnqueuedImagesRunOnThisPod(t *testing.T) {
	_, inProcess := stubImageDispatch(t, true, "redis:7")

	dispatchManualImageScans(imageScanTestCtx(), "acc", "ten", "shop", "web", twoImages)

	assert.Equal(t, []manualImageScan{twoImages[1]}, waitFor(t, inProcess, "in-process fallback"))
}

func TestDispatchManualImageScans_QueueDisabledRunsOnThisPod(t *testing.T) {
	published, inProcess := stubImageDispatch(t, false)

	dispatchManualImageScans(imageScanTestCtx(), "acc", "ten", "shop", "web", twoImages)

	assert.Equal(t, twoImages, waitFor(t, inProcess, "in-process run"))
	noneOf(t, published, "publish with the queue disabled")
}

// consumerStub configures processManualImageScan's DB and run seams.
type consumerStub struct {
	allowed   bool
	scannedAt time.Time
	found     bool
	ran       chan scan_orchestrator.ScanAccount
}

func stubImageConsumer(t *testing.T, s *consumerStub) {
	t.Helper()
	s.ran = make(chan scan_orchestrator.ScanAccount, 1)
	prevCtx, prevRun, prevAllowed, prevLast, prevLocate := newImageScanTenantContext, runImageScanFn, imageScanAllowedFn, lastImageScanAtFn, locateImageFn
	newImageScanTenantContext = func(string) *security.SecurityContext { return &security.SecurityContext{} }
	runImageScanFn = func(_ *security.RequestContext, account scan_orchestrator.ScanAccount, scanner string, _ map[string]any) error {
		assert.Equal(t, "image_scanner", scanner)
		s.ran <- account
		return nil
	}
	imageScanAllowedFn = func(*security.RequestContext, string, string) (bool, error) { return s.allowed, nil }
	lastImageScanAtFn = func(string, string, string) (time.Time, error) { return s.scannedAt, nil }
	locateImageFn = func(_, namespace, _, image string) (manualImageScan, bool, error) {
		return manualImageScan{Image: image, Pod: "web-2", Namespace: namespace, Node: "node-b"}, s.found, nil
	}
	t.Cleanup(func() {
		newImageScanTenantContext, runImageScanFn, imageScanAllowedFn, lastImageScanAtFn, locateImageFn = prevCtx, prevRun, prevAllowed, prevLast, prevLocate
	})
}

var requestedAt = time.Date(2026, 10, 29, 9, 0, 0, 0, time.UTC)

func imageScanPayload(t *testing.T) []byte {
	t.Helper()
	data, err := json.Marshal(imageScanMessage{
		AccountId: "acc", TenantId: "ten", Namespace: "shop", Workload: "web",
		Image: "nginx:1.27", RequestedAt: requestedAt,
	})
	require.NoError(t, err)
	return data
}

// The worker scans where the image runs now, not where it ran at the click.
func TestProcessManualImageScan_ScansWhereTheImageRunsNow(t *testing.T) {
	s := &consumerStub{allowed: true, found: true, scannedAt: requestedAt.Add(-time.Hour)}
	stubImageConsumer(t, s)

	require.NoError(t, processManualImageScan(context.Background(), imageScanPayload(t)))

	got := waitFor(t, s.ran, "scan")
	assert.Equal(t, scan_orchestrator.ScanAccount{
		AccountID: "acc", TenantID: "ten", TargetImage: "nginx:1.27",
		TargetNode: "node-b", TargetNamespace: "shop", TargetPodName: "web-2",
	}, got)
}

func TestProcessManualImageScan_NeverScannedImageRuns(t *testing.T) {
	s := &consumerStub{allowed: true, found: true}
	stubImageConsumer(t, s)

	require.NoError(t, processManualImageScan(context.Background(), imageScanPayload(t)))

	waitFor(t, s.ran, "scan")
}

// A redelivered message, or a second click's, must not rescan an image scanned
// after it was requested.
func TestProcessManualImageScan_AlreadyScannedSinceRequestSkips(t *testing.T) {
	s := &consumerStub{allowed: true, found: true, scannedAt: requestedAt.Add(time.Minute)}
	stubImageConsumer(t, s)

	require.NoError(t, processManualImageScan(context.Background(), imageScanPayload(t)))

	noneOf(t, s.ran, "scan of an image scanned since the request")
}

func TestProcessManualImageScan_ScanningNowDisabledSkips(t *testing.T) {
	s := &consumerStub{allowed: false, found: true}
	stubImageConsumer(t, s)

	require.NoError(t, processManualImageScan(context.Background(), imageScanPayload(t)))

	noneOf(t, s.ran, "scan after image scanning was disabled")
}

func TestProcessManualImageScan_ImageNoLongerRunningSkips(t *testing.T) {
	s := &consumerStub{allowed: true, found: false}
	stubImageConsumer(t, s)

	require.NoError(t, processManualImageScan(context.Background(), imageScanPayload(t)))

	noneOf(t, s.ran, "scan of an image no longer running")
}

// Any error would NackRequeue the message forever, so bad input is dropped.
func TestProcessManualImageScan_BadMessagesAreDropped(t *testing.T) {
	s := &consumerStub{allowed: true, found: true}
	stubImageConsumer(t, s)
	for _, data := range []string{
		`not json`,
		`{"tenant_id":"ten","namespace":"shop","workload":"web","image":"nginx:1.27"}`,
		`{"account_id":"acc","tenant_id":"ten","namespace":"shop","workload":"web"}`,
	} {
		require.NoError(t, processManualImageScan(context.Background(), []byte(data)), data)
	}
	noneOf(t, s.ran, "scan for a bad message")
}
