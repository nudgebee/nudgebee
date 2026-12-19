package events

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"nudgebee/runbook/common"
	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/storage"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.temporal.io/api/serviceerror"
)

var quietLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

// countingOutcomes swaps in a counter backed by an in-memory reader and
// returns a function that reads the totals by result.
func countingOutcomes(t *testing.T) (*triggerCounter, func() map[string]int64) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	read := func() map[string]int64 {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		totals := map[string]int64{}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				sum, ok := m.Data.(metricdata.Sum[int64])
				if !ok {
					continue
				}
				for _, dp := range sum.DataPoints {
					result, _ := dp.Attributes.Value("result")
					totals[result.AsString()] += dp.Value
				}
			}
		}
		return totals
	}
	return newTriggerCounter(meter, "trigger_total", "test"), read
}

func readyRegistry(t *testing.T, rules []model.WorkflowEventTriggerRule) *EventRegistry {
	t.Helper()
	store := new(MockTriggerStore)
	store.On("FindEventTriggers", mock.Anything).Return(rules, nil)
	r := NewEventRegistry(store, quietLogger)
	require.NoError(t, r.Refresh(context.Background()))
	return r
}

func eventRule(workflowID string) model.WorkflowEventTriggerRule {
	return model.WorkflowEventTriggerRule{WorkflowID: workflowID, EventType: "test.event", AccountID: "acc-1", TenantID: "tenant-1"}
}

func eventMessage(t *testing.T, deliveryID string) []byte {
	t.Helper()
	payload := map[string]any{"id": "event-1", "event_type": "test.event", "account_id": "acc-1"}
	if deliveryID != "" {
		payload[DeliveryIDKey] = deliveryID
	}
	data, err := json.Marshal(payload)
	require.NoError(t, err)
	return data
}

// fakeClock advances only when the consumer sleeps.
type fakeClock struct {
	t      time.Time
	sleeps []time.Duration
}

func (c *fakeClock) now() time.Time { return c.t }
func (c *fakeClock) sleep(d time.Duration) {
	c.sleeps = append(c.sleeps, d)
	c.t = c.t.Add(d)
}

func consumerWithClock(registry *EventRegistry, executor WorkflowExecutor, window time.Duration) (*Consumer, *fakeClock) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	c := NewConsumer(registry, executor, quietLogger, window)
	c.now = clock.now
	c.sleep = clock.sleep
	return c, clock
}

func startCalls(m *MockWorkflowExecutor, workflowID string) int {
	n := 0
	for _, call := range m.Calls {
		if call.Method == "StartTriggeredWorkflow" && call.Arguments.String(2) == workflowID {
			n++
		}
	}
	return n
}

func TestIsTransient(t *testing.T) {
	transient := map[string]error{
		"too many connections": fmt.Errorf("find: %w", &pq.Error{Code: "53300"}),
		"deadlock":             fmt.Errorf("find: %w", &pq.Error{Code: "40P01"}),
		"connection failure":   &pq.Error{Code: "08006"},
		"bad conn":             driver.ErrBadConn,
		"attempt timeout":      fmt.Errorf("find: %w", context.DeadlineExceeded),
		"temporal unavailable": serviceerror.NewUnavailable("down"),
		"temporal deadline":    serviceerror.NewDeadlineExceeded("slow"),
		"temporal overloaded":  serviceerror.NewResourceExhausted(0, "busy"),
	}
	for name, err := range transient {
		assert.True(t, isTransient(err), name)
	}
	permanent := map[string]error{
		"no live version":     fmt.Errorf("workflow wf-1 %w", model.ErrNoLiveVersion),
		"paused":              common.ErrorBadRequest("workflow wf-1 is paused and can only be run manually"),
		"unauthorized":        common.ErrorUnauthorized("account not accessible"),
		"search attribute":    serviceerror.NewInvalidArgument("search attribute not registered"),
		"unclassified string": errors.New("something odd"),
	}
	for name, err := range permanent {
		assert.False(t, isTransient(err), name)
	}
	assert.True(t, isAlreadyStarted(fmt.Errorf("start: %w", serviceerror.NewWorkflowExecutionAlreadyStarted("exists", "", "run-0"))))
}

// A transient failure is retried for that rule only; a rule that started is
// never started again, and every retry reuses the same start ID.
func TestConsumer_RetriesOnlyFailedRules(t *testing.T) {
	registry := readyRegistry(t, []model.WorkflowEventTriggerRule{eventRule("wf-ok"), eventRule("wf-flaky")})
	executor := new(MockWorkflowExecutor)
	executor.On("StartTriggeredWorkflow", mock.Anything, "acc-1", "wf-ok", model.WorkflowTriggerEvent, mock.Anything).Return("run-ok", nil).Once()
	executor.On("StartTriggeredWorkflow", mock.Anything, "acc-1", "wf-flaky", model.WorkflowTriggerEvent, mock.Anything).Return("", serviceerror.NewUnavailable("temporal down")).Twice()
	executor.On("StartTriggeredWorkflow", mock.Anything, "acc-1", "wf-flaky", model.WorkflowTriggerEvent, mock.Anything).Return("run-flaky", nil).Once()

	c, clock := consumerWithClock(registry, executor, time.Minute)
	var outcomes func() map[string]int64
	c.outcomes, outcomes = countingOutcomes(t)
	require.NoError(t, c.ProcessMessage(context.Background(), eventMessage(t, "delivery-1")))

	assert.Equal(t, map[string]int64{outcomeStarted: 2, outcomeRetried: 2}, outcomes())
	assert.Equal(t, 1, startCalls(executor, "wf-ok"))
	assert.Equal(t, 3, startCalls(executor, "wf-flaky"))
	assert.Equal(t, []time.Duration{time.Second, 2 * time.Second}, clock.sleeps)
	ids := executor.startIDs["wf-flaky"]
	assert.Equal(t, ids[0], ids[1])
	assert.Equal(t, ids[0], ids[2])
	executor.AssertExpectations(t)
}

// The start reached Temporal but its reply was lost: the retry is refused as a
// duplicate, which counts as done — one run, no error.
func TestConsumer_LostStartAckIsOneRun(t *testing.T) {
	registry := readyRegistry(t, []model.WorkflowEventTriggerRule{eventRule("wf-1")})
	executor := new(MockWorkflowExecutor)
	executor.On("StartTriggeredWorkflow", mock.Anything, "acc-1", "wf-1", model.WorkflowTriggerEvent, mock.Anything).Return("", serviceerror.NewDeadlineExceeded("reply lost")).Once()
	executor.On("StartTriggeredWorkflow", mock.Anything, "acc-1", "wf-1", model.WorkflowTriggerEvent, mock.Anything).Return("", serviceerror.NewWorkflowExecutionAlreadyStarted("exists", "", "run-1")).Once()

	c, clock := consumerWithClock(registry, executor, time.Minute)
	var outcomes func() map[string]int64
	c.outcomes, outcomes = countingOutcomes(t)
	require.NoError(t, c.ProcessMessage(context.Background(), eventMessage(t, "delivery-1")))

	assert.Equal(t, map[string]int64{outcomeRetried: 1, outcomeAlreadyStarted: 1}, outcomes())
	assert.Equal(t, 2, startCalls(executor, "wf-1"))
	assert.Len(t, clock.sleeps, 1)
	executor.AssertExpectations(t)
}

// A failure that will not heal is acked at once, without retrying.
func TestConsumer_PermanentFailureIsNotRetried(t *testing.T) {
	for name, err := range map[string]error{
		"no live version":  fmt.Errorf("workflow wf-1 %w", model.ErrNoLiveVersion),
		"paused":           common.ErrorBadRequest("paused"),
		"search attribute": serviceerror.NewInvalidArgument("search attribute not registered"),
	} {
		t.Run(name, func(t *testing.T) {
			registry := readyRegistry(t, []model.WorkflowEventTriggerRule{eventRule("wf-1")})
			executor := new(MockWorkflowExecutor)
			executor.On("StartTriggeredWorkflow", mock.Anything, "acc-1", "wf-1", model.WorkflowTriggerEvent, mock.Anything).Return("", err).Once()

			c, clock := consumerWithClock(registry, executor, time.Minute)
			var outcomes func() map[string]int64
			c.outcomes, outcomes = countingOutcomes(t)
			require.NoError(t, c.ProcessMessage(context.Background(), eventMessage(t, "delivery-1")))

			assert.Equal(t, map[string]int64{outcomePermanentFailure: 1}, outcomes())
			assert.Equal(t, 1, startCalls(executor, "wf-1"))
			assert.Empty(t, clock.sleeps)
		})
	}
}

// A transient failure that outlasts the window is dropped (acked) and the
// retries never sleep past the window.
func TestConsumer_DropsAfterRetryWindow(t *testing.T) {
	registry := readyRegistry(t, []model.WorkflowEventTriggerRule{eventRule("wf-1")})
	executor := new(MockWorkflowExecutor)
	executor.On("StartTriggeredWorkflow", mock.Anything, "acc-1", "wf-1", model.WorkflowTriggerEvent, mock.Anything).Return("", serviceerror.NewUnavailable("down"))

	window := time.Minute
	c, clock := consumerWithClock(registry, executor, window)
	var outcomes func() map[string]int64
	c.outcomes, outcomes = countingOutcomes(t)
	var logs bytes.Buffer
	c.logger = slog.New(slog.NewTextHandler(&logs, nil))
	require.NoError(t, c.ProcessMessage(context.Background(), eventMessage(t, "delivery-1")))

	assert.Equal(t, int64(1), outcomes()[outcomeDropped])
	assert.Equal(t, int64(len(clock.sleeps)), outcomes()[outcomeRetried])
	assert.Contains(t, logs.String(), "level=ERROR msg=\"dropped event trigger after retries\"")

	var slept time.Duration
	for _, d := range clock.sleeps {
		slept += d
		assert.LessOrEqual(t, d, maxRetryDelay)
	}
	assert.LessOrEqual(t, slept, window)
	assert.Equal(t, len(clock.sleeps)+1, startCalls(executor, "wf-1"))
	assert.Greater(t, startCalls(executor, "wf-1"), 3)
}

// Before the first rule load nothing is matched or started; the message goes
// back on the queue.
func TestConsumer_RequeuesUntilRegistryLoaded(t *testing.T) {
	registry := NewEventRegistry(new(MockTriggerStore), quietLogger) // never refreshed
	executor := new(MockWorkflowExecutor)
	c := NewConsumer(registry, executor, quietLogger, time.Minute)
	c.readyWait = 10 * time.Millisecond

	err := c.ProcessMessage(context.Background(), eventMessage(t, "delivery-1"))
	assert.ErrorIs(t, err, errRegistryNotReady)
	executor.AssertNotCalled(t, "StartTriggeredWorkflow")
}

// A redelivered message keeps its delivery id and so its start ID; a re-fire of
// the same event carries a new delivery id and starts a new run.
func TestConsumer_StartIDFollowsDeliveryID(t *testing.T) {
	registry := readyRegistry(t, []model.WorkflowEventTriggerRule{eventRule("wf-1")})
	executor := new(MockWorkflowExecutor)
	executor.On("StartTriggeredWorkflow", mock.Anything, "acc-1", "wf-1", model.WorkflowTriggerEvent, mock.Anything).Return("run", nil)
	c := newTestConsumer(registry, executor, quietLogger)

	for _, delivery := range []string{"delivery-1", "delivery-1", "delivery-2", "", ""} {
		require.NoError(t, c.ProcessMessage(context.Background(), eventMessage(t, delivery)))
	}
	ids := executor.startIDs["wf-1"]
	require.Len(t, ids, 5)
	assert.Equal(t, ids[0], ids[1], "redelivery must reuse the start ID")
	assert.NotEqual(t, ids[0], ids[2], "a re-fire must get a new start ID")
	assert.NotEqual(t, ids[3], ids[4], "without a delivery id each message gets its own start ID")
	assert.Regexp(t, `^evt-[0-9a-f]{32}$`, ids[0])
}

func TestRegistry_StartSyncRetriesInitialLoad(t *testing.T) {
	store := new(MockTriggerStore)
	store.On("FindEventTriggers", mock.Anything).Return([]model.WorkflowEventTriggerRule(nil), errors.New("postgres down")).Once()
	store.On("FindEventTriggers", mock.Anything).Return([]model.WorkflowEventTriggerRule{eventRule("wf-1")}, nil)
	r := NewEventRegistry(store, quietLogger)
	assert.False(t, r.IsReady())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.StartSync(ctx, time.Hour)

	select {
	case <-r.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("registry never became ready after the first load failed")
	}
	assert.Len(t, r.Match("test.event", "acc-1", map[string]any{}, string(model.DefaultLifecyclePhase)), 1)
}

func optimizationRule() model.WorkflowEventTriggerRule {
	return model.WorkflowEventTriggerRule{
		WorkflowID: "wf-opt", EventType: "optimization.recommendation", TriggerType: model.WorkflowTriggerOptimization,
		AccountID: "acc-1", TenantID: "tenant-1",
	}
}

func openRec(id string) storage.RecommendationEvent {
	return storage.RecommendationEvent{ID: id, TenantID: "tenant-1", CloudAccountID: "acc-1", Status: recommendationOpen}
}

func TestPoller_StartupLooksBack(t *testing.T) {
	_, _, poller := setupPollerTest(t, nil)
	assert.WithinDuration(t, time.Now().UTC().Add(-time.Hour), poller.lastPoll, 5*time.Second)
}

func TestPoller_WaitsForRegistry(t *testing.T) {
	store := new(MockRecommendationStore)
	executor := new(MockWorkflowExecutor)
	registry := NewEventRegistry(new(MockTriggerStore), quietLogger) // never refreshed
	poller := NewRecommendationPoller(store, registry, executor, quietLogger, time.Minute, time.Hour)
	before := poller.lastPoll

	poller.poll(context.Background())

	assert.Equal(t, before, poller.lastPoll)
	store.AssertNotCalled(t, "FindNewRecommendations", mock.Anything, mock.Anything)
}

// A transient failure is retried on the next poll with the same start ID,
// while the cursor still moves on.
func TestPoller_RetriesTransientFailureNextPoll(t *testing.T) {
	store, executor, poller := setupPollerTest(t, []model.WorkflowEventTriggerRule{optimizationRule()})
	store.On("FindNewRecommendations", mock.Anything, mock.Anything).Return([]storage.RecommendationEvent{openRec("rec-1")}, nil).Once()
	store.On("FindNewRecommendations", mock.Anything, mock.Anything).Return([]storage.RecommendationEvent{}, nil).Once()
	store.On("FindRecommendationStatuses", mock.Anything, []string{"rec-1"}).Return(map[string]string{"rec-1": recommendationOpen}, nil).Once()
	executor.On("StartTriggeredWorkflow", mock.Anything, "acc-1", "wf-opt", model.WorkflowTriggerOptimization, mock.Anything).Return("", &pq.Error{Code: "53300"}).Once()
	executor.On("StartTriggeredWorkflow", mock.Anything, "acc-1", "wf-opt", model.WorkflowTriggerOptimization, mock.Anything).Return("run-1", nil).Once()

	before := poller.lastPoll
	poller.poll(context.Background())
	assert.True(t, poller.lastPoll.After(before), "cursor advances even when a start failed")
	assert.Len(t, poller.pending, 1)

	poller.poll(context.Background())
	assert.Empty(t, poller.pending)
	ids := executor.startIDs["wf-opt"]
	require.Len(t, ids, 2)
	assert.Equal(t, ids[0], ids[1])
	assert.Equal(t, triggerStartID("opt-", "rec-1", "wf-opt"), ids[0])
	executor.AssertExpectations(t)
}

// A recommendation someone acted on between polls is not started late; it is
// counted as superseded instead of silently vanishing.
func TestPoller_DoesNotRetryRecommendationThatLeftOpen(t *testing.T) {
	store, executor, poller := setupPollerTest(t, []model.WorkflowEventTriggerRule{optimizationRule()})
	store.On("FindNewRecommendations", mock.Anything, mock.Anything).Return([]storage.RecommendationEvent{openRec("rec-1")}, nil).Once()
	store.On("FindNewRecommendations", mock.Anything, mock.Anything).Return([]storage.RecommendationEvent{}, nil).Once()
	store.On("FindRecommendationStatuses", mock.Anything, []string{"rec-1"}).Return(map[string]string{"rec-1": "Assigned"}, nil).Once()
	executor.On("StartTriggeredWorkflow", mock.Anything, "acc-1", "wf-opt", model.WorkflowTriggerOptimization, mock.Anything).Return("", serviceerror.NewUnavailable("down")).Once()
	var outcomes func() map[string]int64
	poller.outcomes, outcomes = countingOutcomes(t)

	poller.poll(context.Background())
	poller.poll(context.Background())

	assert.Equal(t, map[string]int64{outcomeRetried: 1, outcomeSuperseded: 1}, outcomes())
	assert.Empty(t, poller.pending)
	assert.Equal(t, 1, startCalls(executor, "wf-opt"))
}

// A start that keeps failing past the lookback window is dropped.
func TestPoller_DropsPendingAfterLookback(t *testing.T) {
	store, executor, poller := setupPollerTest(t, []model.WorkflowEventTriggerRule{optimizationRule()})
	startID := triggerStartID("opt-", "rec-1", "wf-opt")
	poller.pending[startID] = pendingStart{rec: openRec("rec-1"), rule: optimizationRule(), firstFailed: time.Now().UTC().Add(-2 * time.Hour)}
	store.On("FindRecommendationStatuses", mock.Anything, []string{"rec-1"}).Return(map[string]string{"rec-1": recommendationOpen}, nil).Once()
	store.On("FindNewRecommendations", mock.Anything, mock.Anything).Return([]storage.RecommendationEvent{}, nil).Once()
	var outcomes func() map[string]int64
	poller.outcomes, outcomes = countingOutcomes(t)

	poller.poll(context.Background())

	assert.Equal(t, map[string]int64{outcomeDropped: 1}, outcomes())
	assert.Empty(t, poller.pending)
	executor.AssertNotCalled(t, "StartTriggeredWorkflow")
}

// A permanent failure is not retried.
func TestPoller_PermanentFailureIsNotRetried(t *testing.T) {
	store, executor, poller := setupPollerTest(t, []model.WorkflowEventTriggerRule{optimizationRule()})
	store.On("FindNewRecommendations", mock.Anything, mock.Anything).Return([]storage.RecommendationEvent{openRec("rec-1")}, nil).Once()
	executor.On("StartTriggeredWorkflow", mock.Anything, "acc-1", "wf-opt", model.WorkflowTriggerOptimization, mock.Anything).Return("", fmt.Errorf("workflow wf-opt %w", model.ErrNoLiveVersion)).Once()
	var outcomes func() map[string]int64
	poller.outcomes, outcomes = countingOutcomes(t)

	poller.poll(context.Background())

	assert.Equal(t, map[string]int64{outcomePermanentFailure: 1}, outcomes())
	assert.Empty(t, poller.pending)
}

// During an outage one failed start stops the poll from attempting the rest;
// they wait in the retry set instead of costing an attempt timeout each.
func TestPoller_StopsAttemptingAfterTransientFailure(t *testing.T) {
	store, executor, poller := setupPollerTest(t, []model.WorkflowEventTriggerRule{optimizationRule()})
	store.On("FindNewRecommendations", mock.Anything, mock.Anything).
		Return([]storage.RecommendationEvent{openRec("rec-1"), openRec("rec-2"), openRec("rec-3")}, nil).Once()
	executor.On("StartTriggeredWorkflow", mock.Anything, "acc-1", "wf-opt", model.WorkflowTriggerOptimization, mock.Anything).
		Return("", serviceerror.NewUnavailable("down")).Once()

	poller.poll(context.Background())

	assert.Equal(t, 1, startCalls(executor, "wf-opt"))
	assert.Len(t, poller.pending, 3)
}

// A cancelled message context requeues the message without starting anything.
func TestConsumer_CancelledContextRequeues(t *testing.T) {
	registry := readyRegistry(t, []model.WorkflowEventTriggerRule{eventRule("wf-1")})
	executor := new(MockWorkflowExecutor)
	c := newTestConsumer(registry, executor, quietLogger)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := c.ProcessMessage(ctx, eventMessage(t, "delivery-1"))

	assert.ErrorIs(t, err, context.Canceled)
	executor.AssertNotCalled(t, "StartTriggeredWorkflow")
}
