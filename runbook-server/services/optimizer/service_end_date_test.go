package optimizer

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"nudgebee/runbook/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateEndDate(t *testing.T) {
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	start := now.Add(-30 * time.Minute)
	at := func(d time.Duration) *time.Time {
		v := now.Add(d)
		return &v
	}

	tests := []struct {
		name    string
		end     *time.Time
		saved   *time.Time
		start   time.Time
		wantErr string
	}{
		{name: "no end date", start: start},
		{name: "before start", end: at(-48 * time.Hour), start: start, wantErr: "End Date must be in the future"},
		{name: "after start but past", end: at(-15 * time.Minute), start: start, wantErr: "End Date must be in the future"},
		{name: "exactly now", end: at(0), start: start, wantErr: "End Date must be in the future"},
		{name: "future but not after a later start", end: at(time.Hour), start: now.Add(2 * time.Hour), wantErr: "End Date must be after the Start Date"},
		{name: "changed to another past date", end: at(-24 * time.Hour), saved: at(-48 * time.Hour), start: start, wantErr: "End Date must be in the future"},
		{name: "expired and untouched", end: at(-48 * time.Hour), saved: at(-48 * time.Hour), start: start},
		{name: "expired and resent with lost precision", end: at(-48 * time.Hour), saved: at(-48*time.Hour + 456*time.Microsecond), start: start},
		{name: "valid future", end: at(time.Hour), start: start},
		{name: "valid change", end: at(time.Hour), saved: at(-48 * time.Hour), start: start},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateEndDate(tt.end, tt.saved, tt.start, now)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			var commonErr common.Error
			require.True(t, errors.As(err, &commonErr))
			assert.Equal(t, http.StatusBadRequest, commonErr.Code)
			assert.Equal(t, tt.wantErr, commonErr.Message)
		})
	}
}
