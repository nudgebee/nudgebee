package tools

import (
	"testing"
	"time"
)

func TestFoundAgainAtSaysUTC(t *testing.T) {
	india := time.FixedZone("IST", 5*3600+1800)
	got := foundAgainAt(time.Date(2026, 11, 18, 11, 40, 39, 0, india))
	if got != "Nov 18, 2026 06:10:39 UTC" {
		t.Fatalf("foundAgainAt = %q, want %q", got, "Nov 18, 2026 06:10:39 UTC")
	}
}
