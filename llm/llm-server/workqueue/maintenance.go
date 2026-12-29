package workqueue

import (
	"context"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"nudgebee/llm/common"
)

// maintenanceEvery is the tick, on every pod that runs a lane, that reaps rows of dead pods, ends rows past
// their deadline and counts the table for the gauge.
const maintenanceEvery = 30 * time.Second

// endBatch bounds how many rows one tick ends per kind. It is held in one
// transaction while their completions are published, so it stays small.
const endBatch = 50

var (
	statsMu sync.Mutex
	stats   []common.WorkQueueStat
	statsAt time.Time

	maintenanceOnce sync.Once
)

func startMaintenance(st *store) {
	maintenanceOnce.Do(func() {
		// Every pod that runs a lane runs the tick, so it does not depend on which pod
		// holds the service-wide leader flag (an old image during a rollout, or a pod
		// with the queue off, would never run it). Reaping and ending use SKIP LOCKED,
		// so pods never act on the same row. Each pod reports the same table counts:
		// query the gauge with max by (lane, source, status), not sum.
		common.SetWorkQueueStatsProvider(func() []common.WorkQueueStat {
			statsMu.Lock()
			defer statsMu.Unlock()
			if time.Since(statsAt) > 3*maintenanceEvery {
				return nil
			}
			return append([]common.WorkQueueStat(nil), stats...)
		})
		if err := common.NewLocalIntervalJob("work_queue_maintenance", func() error {
			maintain(st)
			return nil
		}, maintenanceEvery); err != nil {
			slog.Error("workqueue: unable to schedule maintenance", "error", err)
		}
	})
}

func maintain(st *store) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("workqueue: maintenance panicked", "panic", r, "stack", string(debug.Stack()))
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	sources, err := st.reapStale(ctx)
	if err != nil {
		slog.Warn("workqueue: unable to reap rows of dead pods", "error", err)
	}
	for _, source := range sources {
		common.MetricsWorkQueueRequeued(source, "pod_lost")
	}
	if len(sources) > 0 {
		slog.Info("workqueue: put rows of dead pods back", "count", len(sources))
	}

	gaveUp, failed, err := st.endGaveUp(ctx, endBatch, func(item Item) error {
		itemLogger(item).Error("workqueue: giving up on a row whose pod kept dying")
		src, ok := sourceType(item.Source)
		if !ok {
			return nil
		}
		return callGiveUp(ctx, src, item)
	})
	if err != nil || failed > 0 {
		slog.Warn("workqueue: some rows that gave up are kept for the next tick", "failed", failed, "error", err)
	}
	for _, item := range gaveUp {
		common.MetricsWorkQueueRequeued(item.Source, "gave_up")
	}

	expired, failed, err := st.endExpired(ctx, endBatch, func(item Item) error {
		return callExpire(ctx, item)
	})
	if err != nil || failed > 0 {
		slog.Warn("workqueue: some expired rows are kept for the next tick", "failed", failed, "error", err)
	}
	// Counted after the commit, so a rolled-back batch is not counted twice.
	for _, item := range expired {
		common.MetricsWorkQueueExpired(item.Source)
		itemLogger(item).Info("workqueue: too late", "waited_s", int(time.Since(item.EnqueuedAt).Seconds()))
	}

	if s, err := st.stats(ctx); err == nil {
		statsMu.Lock()
		stats, statsAt = s, time.Now()
		statsMu.Unlock()
	}
}

// callExpire runs a source's Expire. A source without one has nothing to tell.
func callExpire(ctx context.Context, item Item) (err error) {
	waited := time.Since(item.EnqueuedAt)
	logger := itemLogger(item)
	src, ok := sourceType(item.Source)
	if !ok || src.Expire == nil {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			logger.Error("workqueue: expire handler panicked", "panic", r)
			err = errPanicked
		}
	}()
	if err := src.Expire(ctx, item, waited); err != nil {
		logger.Warn("workqueue: could not end a row past its deadline, trying again next tick", "error", err)
		return err
	}
	return nil
}
