package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"nudgebee/services/config"
	"nudgebee/services/event"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
)

// postProcessSpy records which path the post-process consumer took, by event id.
type postProcessSpy struct {
	postProcessed, workflowsReEmitted, resolvedNotified, returnedNotified []string
	// returnedErr is what the returned notification reports.
	returnedErr error
	// state is the post-process state-row side of the consumer.
	state postProcessStateSpy
}

// postProcessStateSpy drives and records the consumer's claim on an event's
// post-process state row.
type postProcessStateSpy struct {
	// claim is what claiming the state row returns; postProcessErr is what the
	// pipeline returns. released and done record the state-row writes.
	claim          event.PostProcessClaim
	postProcessErr error
	released, done []string
	// loadFailures records the deliveries whose event could not be loaded.
	loadFailures []string
	// lateKeys records the PostProcessLateKey the pipeline saw, per run.
	lateKeys []any
}

// swapPostProcessSeams replaces the consumer's seams for one test, so no path
// reaches a database or a broker, and restores them afterwards.
func swapPostProcessSeams(t *testing.T) *postProcessSpy {
	t.Helper()
	spy := &postProcessSpy{}

	spy.state.claim = event.PostProcessClaim{Tracked: true, Claimed: true}

	origLoad, origPostProcess, origReEmit := loadEventMapFn, postProcessEventFn, reEmitForWorkflowsFn
	origResolved, origReturned := processEventResolvedFn, processEventReturnedFn
	origClaim, origRelease, origDone := claimPostProcessFn, releasePostProcessFn, markPostProcessDoneFn
	origLoadFailure := recordPostProcessLoadFailureFn
	t.Cleanup(func() {
		loadEventMapFn, postProcessEventFn, reEmitForWorkflowsFn = origLoad, origPostProcess, origReEmit
		processEventResolvedFn, processEventReturnedFn = origResolved, origReturned
		claimPostProcessFn, releasePostProcessFn, markPostProcessDoneFn = origClaim, origRelease, origDone
		recordPostProcessLoadFailureFn = origLoadFailure
	})

	id := func(e map[string]any) string { return e["id"].(string) }
	loadEventMapFn = func(_ context.Context, eventID string, _ *slog.Logger) (*security.RequestContext, map[string]any, error) {
		ctx := security.NewRequestContext(context.Background(), security.NewSecurityContextForSuperAdmin(), slog.Default(), nil, nil)
		return ctx, map[string]any{"id": eventID, "source": "anomaly"}, nil
	}
	postProcessEventFn = func(_ *security.RequestContext, e map[string]any) error {
		spy.postProcessed = append(spy.postProcessed, id(e))
		spy.state.lateKeys = append(spy.state.lateKeys, e[event.PostProcessLateKey])
		return spy.state.postProcessErr
	}
	claimPostProcessFn = func(_ context.Context, _ string) (event.PostProcessClaim, error) {
		return spy.state.claim, nil
	}
	releasePostProcessFn = func(_ context.Context, eventID string) error {
		spy.state.released = append(spy.state.released, eventID)
		return nil
	}
	markPostProcessDoneFn = func(_ context.Context, eventID string) error {
		spy.state.done = append(spy.state.done, eventID)
		return nil
	}
	recordPostProcessLoadFailureFn = func(_ context.Context, eventID string) (bool, error) {
		spy.state.loadFailures = append(spy.state.loadFailures, eventID)
		return false, nil
	}
	reEmitForWorkflowsFn = func(_ *security.RequestContext, e map[string]any) {
		spy.workflowsReEmitted = append(spy.workflowsReEmitted, id(e))
	}
	processEventResolvedFn = func(_ *security.RequestContext, e map[string]any) error {
		spy.resolvedNotified = append(spy.resolvedNotified, id(e))
		return nil
	}
	processEventReturnedFn = func(_ *security.RequestContext, e map[string]any) error {
		spy.returnedNotified = append(spy.returnedNotified, id(e))
		return spy.returnedErr
	}
	return spy
}

// A returned event gets its notification and nothing else: the event went
// through triage, the investigation and event.created when it was first
// inserted. The second message is the one the anomaly producer sends; its
// workflow_only is there for a consumer that predates phase and must not win
// here.
func TestProcessEventPostProcessMessage_ReturnedPhaseSendsOnlyTheReturnedNotification(t *testing.T) {
	for _, data := range []string{
		`{"event_id":"e-returned","phase":"returned"}`,
		`{"event_id":"e-returned","workflow_only":true,"phase":"returned"}`,
	} {
		t.Run(data, func(t *testing.T) {
			spy := swapPostProcessSeams(t)

			err := processEventPostProcessMessage(context.Background(), []byte(data))

			assert.NoError(t, err)
			assert.Equal(t, []string{"e-returned"}, spy.returnedNotified)
			assert.Empty(t, spy.postProcessed, "the full pipeline must not run again for a returned event")
			assert.Empty(t, spy.workflowsReEmitted, "event.created must not be emitted again")
			assert.Empty(t, spy.resolvedNotified)
		})
	}
}

// The queue has no dead-letter exchange, so an error returned here would
// redeliver the message forever.
func TestProcessEventPostProcessMessage_ReturnedPublishFailureIsAcked(t *testing.T) {
	spy := swapPostProcessSeams(t)
	spy.returnedErr = errors.New("broker is down")

	err := processEventPostProcessMessage(context.Background(), []byte(`{"event_id":"e-returned","phase":"returned"}`))

	assert.NoError(t, err)
	assert.Equal(t, []string{"e-returned"}, spy.returnedNotified)
	assert.Empty(t, spy.postProcessed)
}

// Every message published before phase existed carries no phase and must take
// the path it always took.
func TestProcessEventPostProcessMessage_MessagesWithoutPhaseAreHandledAsBefore(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		want       postProcessSpy
	}{
		{
			name: "new event runs the full pipeline",
			data: `{"event_id":"e-1"}`,
			want: postProcessSpy{postProcessed: []string{"e-1"}},
		},
		{
			name: "re-fire goes to workflows only",
			data: `{"event_id":"e-1","workflow_only":true}`,
			want: postProcessSpy{workflowsReEmitted: []string{"e-1"}},
		},
		{
			name: "resolve sends the resolved notification only",
			data: `{"event_id":"e-1","notify_resolved":true}`,
			want: postProcessSpy{resolvedNotified: []string{"e-1"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := swapPostProcessSeams(t)

			err := processEventPostProcessMessage(context.Background(), []byte(tc.data))

			assert.NoError(t, err)
			got := *spy
			got.state = postProcessStateSpy{}
			assert.Equal(t, tc.want, got)
		})
	}
}

// The full pipeline runs once per new event (#43441): a claimed event is run and
// marked done; a duplicate message for an event already done, or being run by
// another worker, is acked without running anything.
func TestProcessEventPostProcessMessage_RunsAClaimedEventOnceAndMarksItDone(t *testing.T) {
	spy := swapPostProcessSeams(t)

	assert.NoError(t, processEventPostProcessMessage(context.Background(), []byte(`{"event_id":"e-new"}`)))
	assert.Equal(t, []string{"e-new"}, spy.postProcessed)
	assert.Equal(t, []string{"e-new"}, spy.state.done)

	spy.state.claim = event.PostProcessClaim{Tracked: true}
	assert.NoError(t, processEventPostProcessMessage(context.Background(), []byte(`{"event_id":"e-new"}`)))
	assert.Equal(t, []string{"e-new"}, spy.postProcessed, "a duplicate message must not run triage or notify again")
}

// An event stored before the state table existed has no row: it is run as it
// was before, and nothing is marked.
func TestProcessEventPostProcessMessage_UntrackedEventRunsUnguarded(t *testing.T) {
	spy := swapPostProcessSeams(t)
	spy.state.claim = event.PostProcessClaim{}

	assert.NoError(t, processEventPostProcessMessage(context.Background(), []byte(`{"event_id":"e-old"}`)))
	assert.Equal(t, []string{"e-old"}, spy.postProcessed)
	assert.Empty(t, spy.state.done)
}

// An event that has failed too often is not run again.
func TestProcessEventPostProcessMessage_GivenUpEventDoesNotRun(t *testing.T) {
	spy := swapPostProcessSeams(t)
	spy.state.claim = event.PostProcessClaim{Tracked: true, GaveUp: true}

	assert.NoError(t, processEventPostProcessMessage(context.Background(), []byte(`{"event_id":"e-poison"}`)))
	assert.Empty(t, spy.postProcessed)
}

// When the pipeline could not read the event the claim is released, not marked
// done, so the recovery sweep runs it again; the message is still acked.
func TestProcessEventPostProcessMessage_UnreadableEventIsReleasedForTheSweep(t *testing.T) {
	spy := swapPostProcessSeams(t)
	spy.state.postProcessErr = event.ErrEventUnavailable

	assert.NoError(t, processEventPostProcessMessage(context.Background(), []byte(`{"event_id":"e-blip"}`)))
	assert.Equal(t, []string{"e-blip"}, spy.state.released)
	assert.Empty(t, spy.state.done)
}

// A permanent load failure claims nothing and counts towards giving the event
// up; a transient one is requeued and leaves the row pending for the sweep.
func TestProcessEventPostProcessMessage_LoadFailureClaimsNothing(t *testing.T) {
	for _, tc := range []struct {
		name             string
		loadErr          error
		wantLoadFailures []string
	}{
		{name: "permanent", loadErr: fmt.Errorf("%w: bad field", errEventNotConvertible), wantLoadFailures: []string{"e-blip"}},
		{name: "transient", loadErr: errors.New("connection refused")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := swapPostProcessSeams(t)
			claimed := false
			claimPostProcessFn = func(context.Context, string) (event.PostProcessClaim, error) {
				claimed = true
				return spy.state.claim, nil
			}
			loadEventMapFn = func(context.Context, string, *slog.Logger) (*security.RequestContext, map[string]any, error) {
				return nil, nil, tc.loadErr
			}

			_ = processEventPostProcessMessage(context.Background(), []byte(`{"event_id":"e-blip"}`))
			assert.False(t, claimed)
			assert.Empty(t, spy.postProcessed)
			assert.Equal(t, tc.wantLoadFailures, spy.state.loadFailures)
		})
	}
}

// Lateness is measured from when the event became ready and decided by the same
// rule as webhook recovery: late is triaged and notified but not investigated,
// over a day is record-only.
func TestProcessEventPostProcessMessage_LateEventCarriesTheLateKey(t *testing.T) {
	orig := config.Config.StuckWebhookRecoveryMaxAgeMinutes
	config.Config.StuckWebhookRecoveryMaxAgeMinutes = 60
	t.Cleanup(func() { config.Config.StuckWebhookRecoveryMaxAgeMinutes = orig })

	for late, want := range map[time.Duration]any{
		5 * time.Minute: nil,
		2 * time.Hour:   "too_late",
		30 * time.Hour:  "too_old",
	} {
		spy := swapPostProcessSeams(t)
		spy.state.claim = event.PostProcessClaim{Tracked: true, Claimed: true, Late: late}

		assert.NoError(t, processEventPostProcessMessage(context.Background(), []byte(`{"event_id":"e-late"}`)))
		assert.Equal(t, []any{want}, spy.state.lateKeys, "late %s", late)
	}
}

func TestProcessEventPostProcessMessage_LoadFailureRetriesExceptPermanentErrors(t *testing.T) {
	transientErr := errors.New("database unavailable")
	for _, tc := range []struct {
		name      string
		loadErr   error
		wantErr   bool
		wantDelay bool
	}{
		{name: "transient lookup failure", loadErr: transientErr, wantErr: true, wantDelay: true},
		{name: "event no longer exists", loadErr: sql.ErrNoRows},
		{name: "event cannot be converted", loadErr: fmt.Errorf("%w: bad field", errEventNotConvertible)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := swapPostProcessSeams(t)
			loadEventMapFn = func(context.Context, string, *slog.Logger) (*security.RequestContext, map[string]any, error) {
				return nil, nil, tc.loadErr
			}

			started := time.Now()
			err := processEventPostProcessMessage(context.Background(), []byte(`{"event_id":"e-1"}`))

			if tc.wantErr {
				assert.ErrorIs(t, err, tc.loadErr)
			} else {
				assert.NoError(t, err)
			}
			if tc.wantDelay {
				assert.GreaterOrEqual(t, time.Since(started), time.Second)
			}
			assert.Empty(t, spy.postProcessed, "a failed lookup must not run event processors")
			assert.Empty(t, spy.workflowsReEmitted)
		})
	}
}

func TestProcessEventPostProcessMessage_WhitespaceEventIDIsAcked(t *testing.T) {
	spy := swapPostProcessSeams(t)

	err := processEventPostProcessMessage(context.Background(), []byte(`{"event_id":"   "}`))

	assert.NoError(t, err)
	assert.Empty(t, spy.postProcessed, "an empty ID must not load or process an event")
	assert.Empty(t, spy.state.loadFailures)
}
