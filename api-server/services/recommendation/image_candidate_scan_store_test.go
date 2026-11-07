package recommendation

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"nudgebee/services/scan_orchestrator"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type candidateScanFakes struct {
	published []candidateScanMessage
	deleted   []string
	saved     map[string]scan_orchestrator.CandidateScanResult
	ran       []scan_orchestrator.CandidateTarget
	attempts  int
	found     bool
}

func stubCandidateScanStore(t *testing.T) *candidateScanFakes {
	t.Helper()
	f := &candidateScanFakes{saved: map[string]scan_orchestrator.CandidateScanResult{}, attempts: 1, found: true}
	o1, o2, o3, o4, o5, o6, o7 := insertCandidateScanFn, deleteCandidateScanFn, publishCandidateScanFn, claimCandidateScanFn, saveCandidateScanFn, runCandidateScanFn, newCandidateScanTenant
	t.Cleanup(func() {
		insertCandidateScanFn, deleteCandidateScanFn, publishCandidateScanFn, claimCandidateScanFn, saveCandidateScanFn, runCandidateScanFn, newCandidateScanTenant = o1, o2, o3, o4, o5, o6, o7
	})
	insertCandidateScanFn = func(scan_orchestrator.CandidateTarget) (string, error) { return "scan-1", nil }
	deleteCandidateScanFn = func(id string) error { f.deleted = append(f.deleted, id); return nil }
	publishCandidateScanFn = func(_ context.Context, m candidateScanMessage) error {
		f.published = append(f.published, m)
		return nil
	}
	claimCandidateScanFn = func(string, string) (scan_orchestrator.CandidateTarget, int, bool, error) {
		return scan_orchestrator.CandidateTarget{Image: "app:v2"}, f.attempts, f.found, nil
	}
	saveCandidateScanFn = func(id string, r scan_orchestrator.CandidateScanResult) error { f.saved[id] = r; return nil }
	runCandidateScanFn = func(_ *security.RequestContext, target scan_orchestrator.CandidateTarget) scan_orchestrator.CandidateScanResult {
		f.ran = append(f.ran, target)
		return scan_orchestrator.CandidateScanResult{Outcome: scan_orchestrator.CandidateScanned, Verdict: scan_orchestrator.CandidateVerdictUpgrade}
	}
	newCandidateScanTenant = func(string) *security.SecurityContext { return &security.SecurityContext{} }
	return f
}

func candidateScanMsg(t *testing.T) []byte {
	t.Helper()
	b, err := json.Marshal(candidateScanMessage{ScanId: "scan-1", TenantId: "tenant-1"})
	require.NoError(t, err)
	return b
}

func TestQueueCandidateScan_RecordsThenQueues(t *testing.T) {
	f := stubCandidateScanStore(t)

	id, err := queueCandidateScan(imageScanTestCtx(), scan_orchestrator.CandidateTarget{TenantID: "tenant-1"})

	require.NoError(t, err)
	assert.Equal(t, "scan-1", id)
	assert.Equal(t, []candidateScanMessage{{ScanId: "scan-1", TenantId: "tenant-1"}}, f.published)
	assert.Empty(t, f.deleted)
}

func TestQueueCandidateScan_UnqueuedScanIsRemoved(t *testing.T) {
	f := stubCandidateScanStore(t)
	publishCandidateScanFn = func(context.Context, candidateScanMessage) error { return errors.New("broker down") }

	_, err := queueCandidateScan(imageScanTestCtx(), scan_orchestrator.CandidateTarget{TenantID: "tenant-1"})

	require.Error(t, err)
	assert.Equal(t, []string{"scan-1"}, f.deleted, "a scan nothing will run must not read as running")
}

func TestProcessCandidateScan_StoresTheResult(t *testing.T) {
	f := stubCandidateScanStore(t)

	require.NoError(t, processCandidateScan(context.Background(), candidateScanMsg(t)))

	require.Len(t, f.ran, 1)
	assert.Equal(t, "app:v2", f.ran[0].Image)
	assert.Equal(t, scan_orchestrator.CandidateVerdictUpgrade, f.saved["scan-1"].Verdict)
}

func TestProcessCandidateScan_FinishedScanIsSkipped(t *testing.T) {
	f := stubCandidateScanStore(t)
	f.found = false

	require.NoError(t, processCandidateScan(context.Background(), candidateScanMsg(t)))

	assert.Empty(t, f.ran)
	assert.Empty(t, f.saved)
}

func TestProcessCandidateScan_TooManyAttemptsEndsAsFailed(t *testing.T) {
	f := stubCandidateScanStore(t)
	f.attempts = candidateScanMaxAttempts + 1

	require.NoError(t, processCandidateScan(context.Background(), candidateScanMsg(t)))

	assert.Empty(t, f.ran, "a scan that keeps killing its worker is not run again")
	assert.Equal(t, scan_orchestrator.CandidateFailed, f.saved["scan-1"].Outcome)
}

func TestProcessCandidateScan_BadMessageIsDropped(t *testing.T) {
	f := stubCandidateScanStore(t)

	require.NoError(t, processCandidateScan(context.Background(), []byte(`{"scan_id":""}`)))

	assert.Empty(t, f.ran)
}

func TestProcessCandidateScan_PanicEndsAsFailed(t *testing.T) {
	f := stubCandidateScanStore(t)
	runCandidateScanFn = func(*security.RequestContext, scan_orchestrator.CandidateTarget) scan_orchestrator.CandidateScanResult {
		panic("boom")
	}

	require.NoError(t, processCandidateScan(context.Background(), candidateScanMsg(t)))

	assert.Equal(t, scan_orchestrator.CandidateFailed, f.saved["scan-1"].Outcome, "a panicked scan must not read as running")
}

func TestGetImageCandidateScan_RejectsMalformedID(t *testing.T) {
	_, err := GetImageCandidateScan(imageScanTestCtx(), "not-a-uuid")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid scan_id")
}
