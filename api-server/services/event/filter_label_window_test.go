package event

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// Label keys and values have no index to use, so the time window is what keeps
// them bounded (#43351). A request without one, or with a window wider than
// maxLabelFilterWindow, must be rejected; other filter types are unaffected.
func TestValidateLabelFilterWindow(t *testing.T) {
	now := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	day := 24 * time.Hour

	cases := []struct {
		name    string
		types   []EventFilterType
		start   *time.Time
		end     *time.Time
		wantErr bool
	}{
		{"label_key without window", []EventFilterType{EventFilterTypeLabelKey}, nil, nil, true},
		{"label_value without window", []EventFilterType{EventFilterTypeLabelValue}, nil, nil, true},
		{"label_key mixed with namespace, no window", []EventFilterType{EventFilterTypeNamespace, EventFilterTypeLabelKey}, nil, nil, true},
		{"end time alone is not a window", []EventFilterType{EventFilterTypeLabelKey}, nil, at(0), true},
		{"label_key, 7 days", []EventFilterType{EventFilterTypeLabelKey}, at(-7 * day), nil, false},
		{"label_key, exactly the cap", []EventFilterType{EventFilterTypeLabelKey}, at(-31 * day), at(0), false},
		{"label_key, over the cap", []EventFilterType{EventFilterTypeLabelKey}, at(-32 * day), at(0), true},
		{"open-ended window measured to now", []EventFilterType{EventFilterTypeLabelKey}, at(-40 * day), nil, true},
		{"old but narrow window", []EventFilterType{EventFilterTypeLabelValue}, at(-400 * day), at(-395 * day), false},
		{"non-label types need no window", []EventFilterType{EventFilterTypeNamespace, EventFilterTypeSource}, nil, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := GetEventFilterValuesRequest{FilterTypes: tc.types, StartTime: tc.start, EndTime: tc.end}
			err := validateLabelFilterWindow(req, now)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
