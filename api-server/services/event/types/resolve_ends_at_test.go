package types

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestResolveEndsAt(t *testing.T) {
	t.Run("uses the end time the integration reported", func(t *testing.T) {
		reported := time.Date(2026, 8, 31, 10, 30, 0, 0, time.UTC)
		got := ResolveEndsAt(reported)
		assert.Equal(t, reported, got)
	})

	t.Run("stores a reported end with an offset as UTC", func(t *testing.T) {
		// starts_at is stored in UTC, so an end kept at +05:30 would read as
		// 5h30m later than it was and close firings that started after it.
		ist := time.FixedZone("IST", 5*3600+1800)
		got := ResolveEndsAt(time.Date(2026, 8, 31, 16, 0, 0, 0, ist))
		assert.Equal(t, time.UTC, got.Location())
		assert.Equal(t, time.Date(2026, 8, 31, 10, 30, 0, 0, time.UTC), got)
	})

	t.Run("falls back to now when the integration reported none", func(t *testing.T) {
		// PagerDuty's incident.resolved, ServiceNow and the generic webhook all
		// leave EventEndsAt zero — the delivery time is the best end time available.
		before := time.Now().UTC()
		got := ResolveEndsAt(time.Time{})
		after := time.Now().UTC()

		assert.False(t, got.IsZero(), "must never write a zero end time")
		assert.False(t, got.Before(before))
		assert.False(t, got.After(after))
		assert.Equal(t, time.UTC, got.Location())
	})
}
