package scan_orchestrator

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"testing"
	"time"

	"nudgebee/services/config"
	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dispatchRecorder replaces EvaluateHeartbeat's broker and in-process seams.
// publish and inProcess receive the account's scanners once dispatch happens.
type dispatchRecorder struct {
	publish   chan ScanAccount
	inProcess chan []string
}

func stubDispatch(t *testing.T, queueEnabled bool, running []string, runningErr, publishErr error) *dispatchRecorder {
	t.Helper()
	r := &dispatchRecorder{publish: make(chan ScanAccount, 1), inProcess: make(chan []string, 1)}
	prevRunning, prevPublish, prevInProcess := runningScannersFn, publishHeartbeatFn, runMissedInProcessFn
	prevFlag := config.Config.FeatureScannerHeartbeatQueueEnabled
	config.Config.FeatureScannerHeartbeatQueueEnabled = queueEnabled
	runningScannersFn = func(string) ([]string, error) { return running, runningErr }
	publishHeartbeatFn = func(_ context.Context, account ScanAccount) error {
		r.publish <- account
		return publishErr
	}
	runMissedInProcessFn = func(_ *security.RequestContext, _ ScanAccount, missed []string, _ *slog.Logger) {
		r.inProcess <- missed
	}
	t.Cleanup(func() {
		runningScannersFn, publishHeartbeatFn, runMissedInProcessFn = prevRunning, prevPublish, prevInProcess
		config.Config.FeatureScannerHeartbeatQueueEnabled = prevFlag
	})
	return r
}

// expectNeverRunCluster makes EvaluateHeartbeat see an active account whose
// agent has no schedule_jobs yet, so every scheduled scanner is missed.
func expectNeverRunCluster(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	mock := mockMetastore(t)
	mock.ExpectQuery(heartbeatAccountStatusQuery).
		WithArgs("account-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("active"))
	mock.ExpectQuery("FROM agent").
		WillReturnRows(sqlmock.NewRows([]string{"connection_status"}).AddRow("{}"))
	return mock
}

func sorted(in []string) []string {
	out := append([]string{}, in...)
	sort.Strings(out)
	return out
}

func receive[T any](t *testing.T, ch chan T, what string) T {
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

func requireNothing[T any](t *testing.T, ch chan T, what string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("unexpected %s: %v", what, v)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestEvaluateHeartbeat_QueuesMissedScannersForTheWorker(t *testing.T) {
	mock := expectNeverRunCluster(t)
	rec := stubDispatch(t, true, nil, nil, nil)

	result := EvaluateHeartbeat(persistTestCtx(), "account-1", "tenant-1")

	assert.True(t, result.Evaluated)
	assert.Equal(t, sorted(scheduledScanners()), sorted(result.Queued))
	assert.Equal(t, ScanAccount{AccountID: "account-1", TenantID: "tenant-1"}, receive(t, rec.publish, "publish"))
	requireNothing(t, rec.inProcess, "in-process run after a successful publish")
	require.NoError(t, mock.ExpectationsWereMet())
}

// A scan in progress must not be re-queued by every heartbeat until it ends.
func TestEvaluateHeartbeat_LeavesOutScannersAlreadyRunning(t *testing.T) {
	expectNeverRunCluster(t)
	rec := stubDispatch(t, true, []string{"popeye_scan", "unused_pv"}, nil, nil)

	result := EvaluateHeartbeat(persistTestCtx(), "account-1", "tenant-1")

	assert.NotContains(t, result.Queued, "popeye_scan")
	assert.NotContains(t, result.Queued, "unused_pv")
	assert.Len(t, result.Queued, len(scheduledScanners())-2)
	receive(t, rec.publish, "publish")
}

// While an evaluation for the account runs, its scanners not reached yet have no
// claim; a heartbeat must not queue them as a second evaluation.
func TestEvaluateHeartbeat_EvaluationInProgressQueuesNothing(t *testing.T) {
	expectNeverRunCluster(t)
	rec := stubDispatch(t, true, []string{heartbeatEvaluationClaim, "popeye_scan"}, nil, nil)

	result := EvaluateHeartbeat(persistTestCtx(), "account-1", "tenant-1")

	assert.Equal(t, HeartbeatResult{Evaluated: true, Reason: "in-flight"}, result)
	requireNothing(t, rec.publish, "publish")
	requireNothing(t, rec.inProcess, "in-process run")
}

func TestEvaluateHeartbeat_AllRunningQueuesNothing(t *testing.T) {
	expectNeverRunCluster(t)
	rec := stubDispatch(t, true, scheduledScanners(), nil, nil)

	result := EvaluateHeartbeat(persistTestCtx(), "account-1", "tenant-1")

	assert.Equal(t, HeartbeatResult{Evaluated: true, Reason: "in-flight"}, result)
	requireNothing(t, rec.publish, "publish")
	requireNothing(t, rec.inProcess, "in-process run")
}

// The running-scanners read only saves a round trip; the per-scanner claim is
// what prevents a duplicate. A failed read must still queue the scans.
func TestEvaluateHeartbeat_RunningReadErrorStillQueues(t *testing.T) {
	expectNeverRunCluster(t)
	rec := stubDispatch(t, true, nil, errors.New("db blip"), nil)

	result := EvaluateHeartbeat(persistTestCtx(), "account-1", "tenant-1")

	assert.Len(t, result.Queued, len(scheduledScanners()))
	receive(t, rec.publish, "publish")
}

// On a fresh install the worker may not have declared the queue yet; the
// mandatory publish then fails and the scans must run here instead of vanishing.
func TestEvaluateHeartbeat_PublishFailureRunsOnThisPod(t *testing.T) {
	expectNeverRunCluster(t)
	rec := stubDispatch(t, true, nil, nil, errors.New("message unroutable"))

	result := EvaluateHeartbeat(persistTestCtx(), "account-1", "tenant-1")

	receive(t, rec.publish, "publish")
	assert.Equal(t, sorted(result.Queued), sorted(receive(t, rec.inProcess, "in-process fallback")))
}

func TestEvaluateHeartbeat_QueueDisabledRunsOnThisPod(t *testing.T) {
	expectNeverRunCluster(t)
	rec := stubDispatch(t, false, nil, nil, nil)

	result := EvaluateHeartbeat(persistTestCtx(), "account-1", "tenant-1")

	assert.Equal(t, sorted(result.Queued), sorted(receive(t, rec.inProcess, "in-process run")))
	requireNothing(t, rec.publish, "publish with the queue disabled")
}

// stubConsumer replaces processScannerHeartbeat's DB and run seams; ran receives
// the scanners it ran.
func stubConsumer(t *testing.T, active bool, jobs []any) chan []string {
	t.Helper()
	ran := make(chan []string, 1)
	prevCtx, prevActive, prevJobs, prevRun := newHeartbeatTenantContext, accountIsActiveFn, fetchScheduleJobsFn, runMissedEvaluationFn
	newHeartbeatTenantContext = func(string) *security.SecurityContext { return &security.SecurityContext{} }
	accountIsActiveFn = func(string, string) (bool, error) { return active, nil }
	fetchScheduleJobsFn = func(ScanAccount) ([]any, error) { return jobs, nil }
	runMissedEvaluationFn = func(_ *security.RequestContext, _ ScanAccount, scanners []string, _ *slog.Logger) {
		ran <- scanners
	}
	t.Cleanup(func() {
		newHeartbeatTenantContext, accountIsActiveFn, fetchScheduleJobsFn, runMissedEvaluationFn = prevCtx, prevActive, prevJobs, prevRun
	})
	return ran
}

func TestProcessScannerHeartbeat_RunsTheScannersMissedNow(t *testing.T) {
	ran := stubConsumer(t, true, nil)

	require.NoError(t, processScannerHeartbeat(context.Background(), []byte(`{"account_id":"account-1","tenant_id":"tenant-1"}`)))

	assert.Equal(t, sorted(scheduledScanners()), sorted(receive(t, ran, "run")))
}

// The message carries no scanner list: one that waited while the scans ran must
// not run them again.
func TestProcessScannerHeartbeat_NothingMissedAnyMoreRunsNothing(t *testing.T) {
	now := float64(time.Now().Unix())
	jobs := []any{}
	for _, name := range scheduledScanners() {
		jobs = append(jobs, map[string]any{
			"runnable_params": map[string]any{"action_func_name": name},
			"state":           map[string]any{"last_exec_time_sec": now},
		})
	}
	ran := stubConsumer(t, true, jobs)

	require.NoError(t, processScannerHeartbeat(context.Background(), []byte(`{"account_id":"account-1","tenant_id":"tenant-1"}`)))

	requireNothing(t, ran, "run of scanners that have already run")
}

func TestProcessScannerHeartbeat_DisabledAccountRunsNothing(t *testing.T) {
	ran := stubConsumer(t, false, nil)

	require.NoError(t, processScannerHeartbeat(context.Background(), []byte(`{"account_id":"account-1","tenant_id":"tenant-1"}`)))

	requireNothing(t, ran, "run for a disabled account")
}

// Any error would NackRequeue the message forever, so bad input is dropped.
func TestProcessScannerHeartbeat_BadMessagesAreDropped(t *testing.T) {
	ran := stubConsumer(t, true, nil)
	for _, data := range []string{`not json`, `{"account_id":"account-1"}`, `{"tenant_id":"tenant-1"}`} {
		require.NoError(t, processScannerHeartbeat(context.Background(), []byte(data)), data)
	}
	requireNothing(t, ran, "run for a bad message")
}
