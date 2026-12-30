package account

import (
	"testing"
	"time"

	"nudgebee/collector/cloud/providers"

	"github.com/stretchr/testify/assert"
)

func TestMarkLateFirstSightingsRecordOnly(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	shared := map[string]string{"alarm_name": "cpu-high"}

	firing := func(startedAgo time.Duration, scope string, labels map[string]string) providers.Event {
		return providers.Event{
			EventStatus:  providers.EventStatusFiring,
			Date:         now.Add(-startedAgo),
			OngoingScope: scope,
			Labels:       labels,
		}
	}

	events := []providers.Event{
		// 0: in ALARM since 2019, first read now: old news.
		firing(now.Sub(time.Date(2019, 3, 27, 23, 58, 0, 0, time.UTC)), testAlarmScope, shared),
		// 1: just past the limit.
		firing(lateFirstSightingAge+time.Minute, testAlarmScope, nil),
		// 2: began within the limit (a collector outage the history backfill covers): a new alert.
		firing(lateFirstSightingAge-time.Minute, testAlarmScope, shared),
		// 3: an old moment, not a condition a poll lists as on: left alone.
		firing(48*time.Hour, "", shared),
		// 4: an old record of a firing that already ended: left alone.
		{EventStatus: providers.EventStatusClosed, Date: now.Add(-48 * time.Hour), OngoingScope: testAlarmScope},
		// 5: no start time read: left alone.
		{EventStatus: providers.EventStatusFiring, OngoingScope: testAlarmScope},
	}

	assert.Equal(t, 2, markLateFirstSightingsRecordOnly(events, now))

	recordOnly := func(e providers.Event) bool { return e.Labels[providers.RecordOnlyLabel] == "true" }
	assert.True(t, recordOnly(events[0]))
	assert.Equal(t, "cpu-high", events[0].Labels["alarm_name"], "existing labels are kept")
	assert.True(t, recordOnly(events[1]))
	assert.False(t, recordOnly(events[2]))
	assert.False(t, recordOnly(events[3]))
	assert.False(t, recordOnly(events[4]))
	assert.False(t, recordOnly(events[5]))

	// Events 2 and 3 share the map event 0 started with; marking event 0 must not touch it.
	assert.NotContains(t, shared, providers.RecordOnlyLabel)
}
