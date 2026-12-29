package workqueue

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
)

// retryDelay is how long a row waits after its handler asked for a retry, in place
// of RabbitMQ's immediate requeue: 30 s, doubling per attempt, so the attempts
// cover about 7 minutes of a database or broker outage before the row gives up.
func retryDelay(attempts int) time.Duration {
	return 30 * time.Second << min(max(attempts, 0), 5)
}

// drainPoll is the poll interval of a lane with no enabled source type: it only
// finishes rows left from before the type was turned off.
const drainPoll = time.Minute

var (
	wakeMu sync.Mutex
	wakes  = map[string]chan struct{}{}
)

func wakeChan(lane string) chan struct{} {
	wakeMu.Lock()
	defer wakeMu.Unlock()
	ch, ok := wakes[lane]
	if !ok {
		ch = make(chan struct{}, 1)
		wakes[lane] = ch
	}
	return ch
}

// wake tells this pod's lane loop to try a claim now.
func wake(lane string) {
	select {
	case wakeChan(lane) <- struct{}{}:
	default:
	}
}

func laneEnabled(s settings, lane string) bool {
	for _, name := range sourcesInLane(lane) {
		if s.enabled[name] {
			return true
		}
	}
	return false
}

func startLane(st *store, lane string, s settings) {
	slots := s.laneSlots[lane]
	if slots <= 0 {
		slots = 1
	}
	poll := s.poll
	if !laneEnabled(s, lane) {
		// Draining rows left from before the type was turned off: one slow slot, so
		// it adds little to the investigations the consumer now runs inline.
		poll, slots = drainPoll, 1
	}
	runningSlots.Store(lane, slots)
	go runLane(st, lane, config.Config.ServerName, poll, slots)
	slog.Info("workqueue: lane started", "lane", lane, "slots", slots, "poll", poll)
}

// startSlotReports writes this pod's lane slots into nb_workers now and with every
// heartbeat, so the fleet's capacity per lane follows the live pods.
var slotReportsOnce sync.Once

func startSlotReports(st *store, slots map[string]int) {
	slotReportsOnce.Do(func() { startSlotReportsNow(st, slots) })
}

func startSlotReportsNow(st *store, slots map[string]int) {
	worker := config.Config.ServerName
	reportSlots(st, worker, slots)
	if err := common.NewLocalIntervalJob("work_queue_report_slots", func() error {
		reportSlots(st, worker, slots)
		return nil
	}, time.Duration(max(config.Config.ServerHeartBeatFrequncySecond, 1))*time.Second); err != nil {
		slog.Error("workqueue: unable to schedule slot reports", "error", err)
	}
}

// runningSlots is the number of slots each started lane really runs on this pod, so
// a pod that only drains reports one slot, not its configured count.
var runningSlots sync.Map

func startedSlots() map[string]int {
	out := map[string]int{}
	runningSlots.Range(func(k, v any) bool {
		out[k.(string)] = v.(int)
		return true
	})
	return out
}

func reportSlots(st *store, worker string, _ map[string]int) {
	slots := startedSlots()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := st.reportSlots(ctx, worker, slots); err != nil {
		slog.Warn("workqueue: unable to report slots", "error", err)
	}
}

var stopping atomic.Bool

// Stop makes every slot stop claiming. Rows already running finish if the process
// lives long enough; otherwise maintenance hands them on after staleAfter.
func Stop() {
	stopping.Store(true)
}

var errPanicked = errors.New("workqueue: handler panicked")

// itemLogger is the logger for one row, with the tenant and account so a starved
// tenant can be found in the logs.
func itemLogger(item Item) *slog.Logger {
	return slog.With("work_id", item.ID, "source", item.Source, "lane", item.Lane, "ref_id", item.RefID,
		"tenant_id", item.TenantID, "account_id", item.AccountID, "attempts", item.Attempts)
}

// runLane is the one claimer of a lane on this pod. While a slot is free it claims
// a row and runs it on that slot; with nothing to claim it waits for a wake, a
// finished run, or the poll. One claimer per pod, not one per slot, so an idle pod
// costs one claim per poll whatever its slot count.
func runLane(st *store, lane, worker string, poll time.Duration, slots int) {
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	ch := wakeChan(lane)
	free := make(chan struct{}, slots)
	for range slots {
		free <- struct{}{}
	}
	for {
		if stopping.Load() {
			return
		}
		<-free
		if stopping.Load() {
			return
		}
		item, owner := claimNextFn(st, lane, worker)
		if item != nil {
			go func() {
				runFn(st, *item, owner)
				free <- struct{}{}
				// One finished run may unblock a row the claim skipped.
				wake(lane)
			}()
			continue
		}
		free <- struct{}{}
		select {
		case <-ch:
		case <-ticker.C:
		}
	}
}

// Seams so the lane loop is testable without a database.
var (
	claimNextFn = claimNext
	runFn       = run
)

// claimAndRun runs at most one row and reports whether it claimed one.
func claimAndRun(st *store, lane, worker string) bool {
	item, owner := claimNext(st, lane, worker)
	if item == nil {
		return false
	}
	run(st, *item, owner)
	wake(lane)
	return true
}

// claimNext claims the lane's next row, or returns nil when there is none or the
// claim failed.
func claimNext(st *store, lane, worker string) (*Item, string) {
	s := getSettings()
	// Each claim gets its own owner token, so a slot that lost its row (missed
	// heartbeats, maintenance handed it on) can never finish or retry the row another
	// slot of the same pod holds now. The pod name stays readable in front.
	owner := worker + "#" + uuid.NewString()[:8]
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	item, err := st.claim(ctx, lane, owner, sourcesInLane(lane), s.reserve, maxRunningOverrides(lane))
	cancel()
	if err != nil {
		slog.Warn("workqueue: claim failed", "lane", lane, "error", err)
		common.MetricsWorkQueueRequeued("any", "claim_error")
		return nil, ""
	}
	return item, owner
}

func run(st *store, item Item, worker string) {
	logger := itemLogger(item)
	waited := time.Since(item.EnqueuedAt)
	// Only a row's first start counts as its wait; a redelivery's age is not queueing.
	// (claimed_at is already set by the claim, so the first start is attempts == 0.)
	if item.Attempts == 0 {
		common.MetricsWorkQueueWait(item.Lane, item.Source, waited.Seconds())
	}
	logger.Info("workqueue: claimed", "waited_s", int(waited.Seconds()))

	src, ok := sourceType(item.Source)
	if !ok {
		logger.Error("workqueue: claimed a row of an unregistered source type, dropping it")
		finishRow(st, item, worker, logger)
		return
	}

	// No RunTimeout means no deadline, as the RabbitMQ consumer has today.
	runCtx, cancel := context.WithCancel(context.Background())
	if src.RunTimeout > 0 {
		runCtx, cancel = context.WithTimeout(context.Background(), src.RunTimeout)
	}
	defer cancel()

	stopBeat := make(chan struct{})
	beatDone := make(chan struct{})
	go func() {
		defer close(beatDone)
		t := time.NewTicker(heartbeatEvery)
		defer t.Stop()
		for {
			select {
			case <-stopBeat:
				return
			case <-t.C:
				bctx, bcancel := context.WithTimeout(context.Background(), 5*time.Second)
				if err := st.touch(bctx, item.ID, worker); err != nil {
					logger.Warn("workqueue: heartbeat failed", "error", err)
				}
				bcancel()
			}
		}
	}()

	outcome := runHandler(runCtx, src, item, logger)
	close(stopBeat)
	<-beatDone

	if outcome != Retry {
		finishRow(st, item, worker, logger)
		return
	}
	ctx, c := context.WithTimeout(context.Background(), 5*time.Second)
	defer c()
	result, err := st.retry(ctx, item.ID, worker, retryDelay(item.Attempts))
	if err != nil {
		logger.Error("workqueue: unable to put the row back", "error", err)
		return
	}
	switch result {
	case retryKept:
		common.MetricsWorkQueueRequeued(item.Source, "retry")
	case retryGaveUp:
		logger.Error("workqueue: giving up after the last attempt")
		gctx, gc := context.WithTimeout(context.Background(), 30*time.Second)
		defer gc()
		if err := callGiveUp(gctx, src, item); err != nil {
			// Left running with no heartbeat: the maintenance give-up pass tries again.
			logger.Warn("workqueue: could not publish the give-up, maintenance will retry", "error", err)
			return
		}
		common.MetricsWorkQueueRequeued(item.Source, "gave_up")
		finishRow(st, item, worker, logger)
	case retryNotOwned:
		logger.Warn("workqueue: the row was handed to another slot while this one ran")
	}
}

// runHandler calls Run and turns a panic into a retry, as the MQ consumer does.
func runHandler(ctx context.Context, src SourceType, item Item, logger *slog.Logger) (out Outcome) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("workqueue: handler panicked", "panic", r, "stack", string(debug.Stack()))
			out = Retry
		}
	}()
	return src.Run(ctx, item)
}

func finishRow(st *store, item Item, worker string, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := st.finish(ctx, item.ID, worker); err != nil {
		logger.Error("workqueue: unable to delete the finished row", "error", err)
	}
}

// callGiveUp runs a source's GiveUp. A source without one has nothing to tell.
func callGiveUp(ctx context.Context, src SourceType, item Item) (err error) {
	if src.GiveUp == nil {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			itemLogger(item).Error("workqueue: give-up handler panicked", "panic", r)
			err = errPanicked
		}
	}()
	return src.GiveUp(ctx, item)
}
