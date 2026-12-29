package api

import (
	"testing"

	"nudgebee/services/query"

	"github.com/stretchr/testify/assert"
)

// event_get_triage_rule_events passed the caller's limit to the query as given (#44642). The
// UI asks for 50 and Nubi's tool for 20 by default, but the model chooses the tool's limit.
func TestTriageRuleEventsPage(t *testing.T) {
	cases := []struct {
		name       string
		input      map[string]any
		wantLimit  int
		wantOffset int
	}{
		{"defaults", map[string]any{}, 20, 0},
		{"UI page", map[string]any{"limit": float64(50), "offset": float64(100)}, 50, 100},
		{"limit above the cap is clamped", map[string]any{"limit": float64(1_000_000)}, 100, 0},
		{"zero limit takes the default", map[string]any{"limit": float64(0)}, 20, 0},
		{"negative limit takes the default", map[string]any{"limit": float64(-5)}, 20, 0},
		{"fractional limit below one takes the default", map[string]any{"limit": 0.5}, 20, 0},
		{"negative offset is zero", map[string]any{"offset": float64(-10)}, 20, 0},
		{"offset above the engine cap is clamped", map[string]any{"offset": float64(10_000_000)}, 20, query.MaxRequestOffset},
		{"non-numeric values are ignored", map[string]any{"limit": "500", "offset": "7"}, 20, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			limit, offset := triageRuleEventsPage(tc.input)
			assert.Equal(t, tc.wantLimit, limit)
			assert.Equal(t, tc.wantOffset, offset)
		})
	}
}
