package api

import (
	"context"
	"log/slog"
	"runtime/debug"
	"sync/atomic"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/security"
)

// Cron run outcomes recorded by runCronJob.
const (
	cronOutcomeOK    = "ok"
	cronOutcomeError = "error"
	cronOutcomePanic = "panic"
)

// errorCountingHandler counts the Error-level records logged through it. Each
// /rpc-cron call gets one, so the run's outcome can be judged without changing
// every job to return an error: the jobs already log their failures at Error.
type errorCountingHandler struct {
	slog.Handler
	errors *atomic.Int64
}

func (h errorCountingHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		h.errors.Add(1)
	}
	return h.Handler.Handle(ctx, r)
}

func (h errorCountingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return errorCountingHandler{Handler: h.Handler.WithAttrs(attrs), errors: h.errors}
}

func (h errorCountingHandler) WithGroup(name string) slog.Handler {
	return errorCountingHandler{Handler: h.Handler.WithGroup(name), errors: h.errors}
}

// runCronJob runs one scheduled job body, which /rpc-cron starts in the
// background after already answering 200. It recovers a panic (which would
// otherwise take down the pod) and records how the run ended in the
// nb_services_cron_runs metric and a log line, since the scheduler cannot see it.
// errorsLogged is the counter of the run's errorCountingHandler. Returns the
// outcome (for tests; the go statement discards it).
func runCronJob(ctx *security.RequestContext, job string, errorsLogged *atomic.Int64, body func()) (outcome string) {
	start := time.Now()
	outcome = cronOutcomeOK
	defer func() {
		if r := recover(); r != nil {
			outcome = cronOutcomePanic
			ctx.GetLogger().Error("cron: job panicked", "panic", r, "stack", string(debug.Stack()))
		} else if errorsLogged != nil && errorsLogged.Load() > 0 {
			outcome = cronOutcomeError
		}
		common.MetricsCronRun(context.WithoutCancel(ctx.GetContext()), job, outcome)
		level := slog.LevelInfo
		if outcome != cronOutcomeOK {
			level = slog.LevelWarn
		}
		ctx.GetLogger().Log(ctx.GetContext(), level, "cron: job finished", "outcome", outcome, "duration", time.Since(start))
	}()
	body()
	return outcome
}
