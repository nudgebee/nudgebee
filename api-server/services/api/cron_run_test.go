package api

import (
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
)

// /rpc-cron answers 200 before the job runs, so the run's own outcome is the only
// record of a failure: a panic must be recovered (not crash the pod) and reported,
// and a run that logged at Error must not count as ok.
func TestRunCronJob_Outcome(t *testing.T) {
	newCtx := func() (outcome func(body func()) string) {
		ctx, errorsLogged := buildContextFromCronPayload(nil, &CronRequest{Name: "test-job"}, nil, nil, slog.Default())
		return func(body func()) string { return runCronJob(ctx, "test-job", errorsLogged, body) }
	}

	t.Run("clean run is ok", func(t *testing.T) {
		run := newCtx()
		assert.Equal(t, cronOutcomeOK, run(func() {}))
	})

	t.Run("warnings alone stay ok", func(t *testing.T) {
		ctx, errorsLogged := buildContextFromCronPayload(nil, &CronRequest{Name: "test-job"}, nil, nil, slog.Default())
		assert.Equal(t, cronOutcomeOK, runCronJob(ctx, "test-job", errorsLogged, func() {
			ctx.GetLogger().Warn("transient", "error", errors.New("retrying"))
		}))
	})

	t.Run("an Error log, including from a derived logger, makes it error", func(t *testing.T) {
		ctx, errorsLogged := buildContextFromCronPayload(nil, &CronRequest{Name: "test-job"}, nil, nil, slog.Default())
		assert.Equal(t, cronOutcomeError, runCronJob(ctx, "test-job", errorsLogged, func() {
			ctx.GetLogger().With("tenant", "t1").WithGroup("g").Error("cron: report failed", "error", errors.New("boom"))
		}))
	})

	t.Run("panic is recovered and reported", func(t *testing.T) {
		run := newCtx()
		assert.NotPanics(t, func() {
			assert.Equal(t, cronOutcomePanic, run(func() { panic("nil map") }))
		})
	})

	t.Run("runs do not share a counter", func(t *testing.T) {
		ctxA, errsA := buildContextFromCronPayload(nil, &CronRequest{Name: "a"}, nil, nil, slog.Default())
		ctxB, errsB := buildContextFromCronPayload(nil, &CronRequest{Name: "b"}, nil, nil, slog.Default())
		runCronJob(ctxA, "a", errsA, func() { ctxA.GetLogger().Error("a failed") })
		assert.Equal(t, cronOutcomeOK, runCronJob(ctxB, "b", errsB, func() {}))
	})
}
