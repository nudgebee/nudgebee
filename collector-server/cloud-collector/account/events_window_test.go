package account

import (
	"nudgebee/collector/cloud/security"
	"testing"
	"time"
)

func TestEventsWindowStart(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name   string
		status map[string]any
		want   time.Time
	}{
		{"no recorded end reads the last hour", map[string]any{}, now.Add(-time.Hour)},
		{"empty end reads the last hour", map[string]any{"end": ""}, now.Add(-time.Hour)},
		{"unparsable end reads the last hour", map[string]any{"end": "yesterday"}, now.Add(-time.Hour)},
		{"recent end resumes at it", map[string]any{"end": "2026-11-06T11:55:00Z"}, time.Date(2026, 11, 6, 11, 55, 0, 0, time.UTC)},
		{"an outage longer than an hour leaves no gap", map[string]any{"end": "2026-11-06T07:00:00Z"}, time.Date(2026, 11, 6, 7, 0, 0, 0, time.UTC)},
		{"an end older than the lookback is capped", map[string]any{"end": "2026-10-01T00:00:00Z"}, now.Add(-eventsMaxLookback)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := eventsWindowStart(ctx, c.status, now); !got.Equal(c.want) {
				t.Errorf("got %s, want %s", got, c.want)
			}
		})
	}
}

func TestKeepWindowEnd(t *testing.T) {
	start := time.Date(2026, 11, 6, 11, 0, 0, 0, time.UTC)
	t.Run("a failed poll keeps the last stored end", func(t *testing.T) {
		status := map[string]any{"err": "throttled"}
		keepWindowEnd(status, map[string]any{"end": "2026-11-06T07:00:00Z", "count": 3}, start)
		if status["end"] != "2026-11-06T07:00:00Z" || status["err"] != "throttled" || len(status) != 2 {
			t.Errorf("got %v", status)
		}
	})
	t.Run("an account never stored keeps the start it tried", func(t *testing.T) {
		status := map[string]any{"err": "throttled"}
		keepWindowEnd(status, map[string]any{}, start)
		if status["end"] != "2026-11-06T11:00:00Z" {
			t.Errorf("got %v", status)
		}
	})
}
