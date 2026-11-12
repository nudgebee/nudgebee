package account

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/security"
)

const postReportTestJob = `{"job_id":"j-1","account_id":"acct-1","tenant_id":"tenant-1"}`

// stubPostReport replaces the lock and the steps for one test. lock is what
// acquirePostReportLock returns; steps runs in place of postReportSteps.
func stubPostReport(t *testing.T, lock func() (func(context.Context), <-chan struct{}, error), steps func(*security.RequestContext)) (stepRuns, releases *atomic.Int32) {
	t.Helper()
	stepRuns, releases = &atomic.Int32{}, &atomic.Int32{}
	prevLock, prevSteps := acquirePostReportLock, runPostReportSteps
	t.Cleanup(func() { acquirePostReportLock, runPostReportSteps = prevLock, prevSteps })

	acquirePostReportLock = func(context.Context, string, time.Duration) (func(context.Context), <-chan struct{}, error) {
		release, lost, err := lock()
		if release == nil {
			return nil, lost, err
		}
		return func(ctx context.Context) { releases.Add(1); release(ctx) }, lost, err
	}
	runPostReportSteps = func(jobCtx *security.RequestContext, _ CloudAccountPostReportJob) {
		stepRuns.Add(1)
		if steps != nil {
			steps(jobCtx)
		}
	}
	return stepRuns, releases
}

func heldLock() (func(context.Context), <-chan struct{}, error) {
	return func(context.Context) {}, make(chan struct{}), nil
}

func postReportTestCtx() *security.RequestContext {
	return security.NewRequestContext(context.Background(), nil, slog.Default(), nil, nil)
}

func TestPostReportRunsUnderTheLock(t *testing.T) {
	stepRuns, releases := stubPostReport(t, heldLock, nil)
	if err := processPostReportJob(postReportTestCtx(), context.Background(), []byte(postReportTestJob)); err != nil {
		t.Fatalf("err = %v; want nil (ACK)", err)
	}
	if stepRuns.Load() != 1 || releases.Load() != 1 {
		t.Fatalf("steps = %d, releases = %d; want 1 and 1", stepRuns.Load(), releases.Load())
	}
}

func TestPostReportNeverRunsWhenRedisIsUnavailable(t *testing.T) {
	redisErr := errors.New("redis unavailable, cannot acquire sync lock for account acct-1")
	stepRuns, releases := stubPostReport(t, func() (func(context.Context), <-chan struct{}, error) {
		return nil, nil, redisErr
	}, nil)

	err := processPostReportJob(postReportTestCtx(), context.Background(), []byte(postReportTestJob))
	if !errors.Is(err, redisErr) {
		t.Fatalf("err = %v; want the Redis error returned so MQ retries", err)
	}
	if stepRuns.Load() != 0 || releases.Load() != 0 {
		t.Fatalf("steps = %d, releases = %d; ran without the lock", stepRuns.Load(), releases.Load())
	}
}

func TestPostReportLockTimeoutRetriesWithoutRunning(t *testing.T) {
	stepRuns, _ := stubPostReport(t, func() (func(context.Context), <-chan struct{}, error) {
		return nil, nil, common.ErrLockTimeout
	}, nil)

	err := processPostReportJob(postReportTestCtx(), context.Background(), []byte(postReportTestJob))
	if !errors.Is(err, common.ErrLockTimeout) {
		t.Fatalf("err = %v; want ErrLockTimeout", err)
	}
	if stepRuns.Load() != 0 {
		t.Fatal("steps ran after the lock wait timed out")
	}
}

func TestPostReportStopsWhenTheLockIsLost(t *testing.T) {
	lost := make(chan struct{})
	sawCancel := make(chan struct{})
	stepRuns, releases := stubPostReport(t,
		func() (func(context.Context), <-chan struct{}, error) {
			return func(context.Context) {}, lost, nil
		},
		func(jobCtx *security.RequestContext) {
			close(lost)
			select {
			case <-jobCtx.GetContext().Done():
				close(sawCancel)
			case <-time.After(2 * time.Second):
			}
		})

	err := processPostReportJob(postReportTestCtx(), context.Background(), []byte(postReportTestJob))
	if !errors.Is(err, common.ErrLockLost) {
		t.Fatalf("err = %v; want ErrLockLost so MQ retries", err)
	}
	select {
	case <-sawCancel:
	default:
		t.Fatal("the steps' context was not cancelled when the lock was lost")
	}
	if stepRuns.Load() != 1 || releases.Load() != 1 {
		t.Fatalf("steps = %d, releases = %d; want 1 and 1", stepRuns.Load(), releases.Load())
	}
}

func TestPostReportReleasesTheLockWhenAStepPanics(t *testing.T) {
	_, releases := stubPostReport(t, heldLock, func(*security.RequestContext) { panic("boom") })
	func() {
		defer func() { _ = recover() }()
		_ = processPostReportJob(postReportTestCtx(), context.Background(), []byte(postReportTestJob))
	}()
	if releases.Load() != 1 {
		t.Fatalf("releases = %d; want the lock released on the way out", releases.Load())
	}
}

func TestPostReportMalformedMessageIsAckedWithoutLocking(t *testing.T) {
	locked := false
	stubPostReport(t, func() (func(context.Context), <-chan struct{}, error) {
		locked = true
		return heldLock()
	}, nil)
	if err := processPostReportJob(postReportTestCtx(), context.Background(), []byte("{not json")); err != nil {
		t.Fatalf("err = %v; want nil (ACK a poison message)", err)
	}
	if locked {
		t.Fatal("took the lock for a message it could not parse")
	}
}
