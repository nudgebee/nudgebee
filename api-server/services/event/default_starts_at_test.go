package event

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An event from the investigate path (trigger_investigation) arrives with no
// starts_at and no start-time label. It must be stored with starts_at set, or
// the starts_at-filtered reads (LLM events tools, triage dedupe/correlation/
// chronic) never see it (#44687).
func TestDefaultEventTimes_NoStartsAtUsesCreatedAt(t *testing.T) {
	created := time.Date(2026, 11, 18, 18, 8, 54, 0, time.UTC)
	ev := Event{Source: "automation", CreatedAt: &created}

	given := defaultEventTimes(&ev)

	assert.False(t, given)
	require.NotNil(t, ev.StartsAt, "triage's missing-fields guard reads StartsAt")
	assert.True(t, ev.StartsAt.Equal(*ev.CreatedAt))
	assert.NotSame(t, ev.CreatedAt, ev.StartsAt, "the two fields must not share a pointer")
}

func TestDefaultEventTimes_NoStartsAtNoCreatedAtUsesNow(t *testing.T) {
	ev := Event{Source: "automation"}
	before := time.Now().UTC()

	assert.False(t, defaultEventTimes(&ev))

	require.NotNil(t, ev.CreatedAt)
	require.NotNil(t, ev.StartsAt)
	assert.True(t, ev.StartsAt.Equal(*ev.CreatedAt))
	assert.False(t, ev.CreatedAt.Before(before))
}

func TestDefaultEventTimes_KeepsGivenStartsAt(t *testing.T) {
	start := time.Date(2026, 11, 18, 17, 0, 0, 0, time.UTC)
	ev := Event{StartsAt: &start}

	assert.True(t, defaultEventTimes(&ev))
	assert.True(t, ev.StartsAt.Equal(start))
}
