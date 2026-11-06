package observability

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"nudgebee/services/integrations"

	"github.com/stretchr/testify/require"
)

// TestLiveSL1_DeviceMetrics reads real metrics from an SL1 system and prints the
// evidence card the auto-action would store. Skipped unless LIVE_SL1_URL,
// LIVE_SL1_USER, LIVE_SL1_PASSWORD and LIVE_SL1_DEVICE_IDS (comma-separated) are
// set. Read-only.
func TestLiveSL1_DeviceMetrics(t *testing.T) {
	url, user, pass, ids := os.Getenv("LIVE_SL1_URL"), os.Getenv("LIVE_SL1_USER"), os.Getenv("LIVE_SL1_PASSWORD"), os.Getenv("LIVE_SL1_DEVICE_IDS")
	if url == "" || user == "" || pass == "" || ids == "" {
		t.Skip("set LIVE_SL1_URL, LIVE_SL1_USER, LIVE_SL1_PASSWORD and LIVE_SL1_DEVICE_IDS to run against a real SL1")
	}
	cfg := integrations.NewSL1Config("live", map[string]string{
		integrations.SL1URLKey: url, integrations.SL1UsernameKey: user, integrations.SL1PasswordKey: pass,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	require.NoError(t, cfg.Probe(ctx))

	end := time.Now()
	begin := end.Add(-time.Hour)
	for _, id := range strings.Split(ids, ",") {
		id = strings.TrimSpace(id)
		out, stats, err := fetchSL1DeviceMetrics(ctx, cfg, id, "device "+id, begin, end)
		require.NoError(t, err, id)
		card := newSL1MetricsCard(out, stats, "device "+id, id, begin, end)
		b, _ := json.Marshal(card.GetInsights())
		t.Logf("device %s: %d results, insights %s", id, len(out.Results), b)
		for _, r := range out.Results {
			points := 0
			if len(r.Payload) > 0 {
				points = len(r.Payload[0].Values)
			}
			errText := ""
			if r.Error != nil {
				errText = *r.Error
			}
			t.Logf("  %-32s series=%d points=%d %s %s", r.QueryKey, len(r.Payload), points, r.Note, errText)
		}
		require.NotNil(t, firstSeriesWithData(out), "device %s: expected at least one catalog metric with data", id)
	}
}
