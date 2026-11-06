package events

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/mocks"
)

func completionMessage(t *testing.T, status string) []byte {
	t.Helper()
	data, err := json.Marshal(investigationCompletedEnvelope{
		TaskToken: base64.StdEncoding.EncodeToString([]byte("token")),
		EventID:   "event-1",
		Status:    status,
		Summary:   "done",
	})
	require.NoError(t, err)
	return data
}

func completionConsumer(t *testing.T, tc *mocks.Client) (*InvestigationCompletionConsumer, *fakeClock, func() map[string]int64) {
	t.Helper()
	c := NewInvestigationCompletionConsumer(tc, quietLogger, time.Minute)
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	c.now, c.sleep = clock.now, clock.sleep
	var outcomes func() map[string]int64
	c.outcomes, outcomes = countingOutcomes(t)
	return c, clock, outcomes
}

// A Temporal outage no longer loses the result: the completion is retried
// until it lands.
func TestInvestigationCompletion_RetriesTransientFailure(t *testing.T) {
	tc := new(mocks.Client)
	tc.On("CompleteActivity", mock.Anything, []byte("token"), mock.Anything, nil).Return(serviceerror.NewUnavailable("down")).Twice()
	tc.On("CompleteActivity", mock.Anything, []byte("token"), mock.Anything, nil).Return(nil).Once()

	c, clock, outcomes := completionConsumer(t, tc)
	require.NoError(t, c.processMessage(context.Background(), completionMessage(t, "COMPLETED")))

	assert.Equal(t, []time.Duration{time.Second, 2 * time.Second}, clock.sleeps)
	assert.Equal(t, map[string]int64{outcomeRetried: 2, outcomeCompleted: 1}, outcomes())
	tc.AssertExpectations(t)
}

// An activity that already ended is done, not failed, and is not retried.
func TestInvestigationCompletion_AlreadyTerminated(t *testing.T) {
	tc := new(mocks.Client)
	tc.On("CompleteActivity", mock.Anything, []byte("token"), nil, mock.Anything).Return(serviceerror.NewNotFound("gone")).Once()

	c, clock, outcomes := completionConsumer(t, tc)
	require.NoError(t, c.processMessage(context.Background(), completionMessage(t, investigationStatusFailed)))

	assert.Empty(t, clock.sleeps)
	assert.Equal(t, map[string]int64{outcomeAlreadyTerminated: 1}, outcomes())
	tc.AssertExpectations(t)
}

// A failure that outlasts the window is dropped and counted; the message is
// still acked so it can't hot-loop.
func TestInvestigationCompletion_DropsAfterWindow(t *testing.T) {
	tc := new(mocks.Client)
	tc.On("CompleteActivity", mock.Anything, []byte("token"), mock.Anything, nil).Return(serviceerror.NewUnavailable("down"))

	c, clock, outcomes := completionConsumer(t, tc)
	require.NoError(t, c.processMessage(context.Background(), completionMessage(t, "COMPLETED")))

	var slept time.Duration
	for _, d := range clock.sleeps {
		slept += d
	}
	assert.LessOrEqual(t, slept, time.Minute)
	assert.Equal(t, int64(1), outcomes()[outcomeDropped])
	assert.Equal(t, int64(len(clock.sleeps)), outcomes()[outcomeRetried])
}

// A permanent error is not retried.
func TestInvestigationCompletion_PermanentError(t *testing.T) {
	tc := new(mocks.Client)
	tc.On("CompleteActivity", mock.Anything, []byte("token"), mock.Anything, nil).Return(serviceerror.NewInvalidArgument("bad token")).Once()

	c, clock, outcomes := completionConsumer(t, tc)
	require.NoError(t, c.processMessage(context.Background(), completionMessage(t, "COMPLETED")))

	assert.Empty(t, clock.sleeps)
	assert.Equal(t, map[string]int64{outcomePermanentFailure: 1}, outcomes())
}
