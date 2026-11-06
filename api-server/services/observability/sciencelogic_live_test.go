package observability

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"nudgebee/services/integrations"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"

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

// TestLiveSL1_Provider runs the metrics provider against a real SL1: resolving a
// device for the service provider's account and for a customer account scoped to
// one organization, a 2-hour selector, device listing, and the refusal of the
// same device to an account allowed another organization. Skipped unless
// LIVE_SL1_URL, LIVE_SL1_USER, LIVE_SL1_PASSWORD, LIVE_SL1_DEVICE_NAME and
// LIVE_SL1_ORG (the device's organization) are set. Read-only.
func TestLiveSL1_Provider(t *testing.T) {
	url, user, pass := os.Getenv("LIVE_SL1_URL"), os.Getenv("LIVE_SL1_USER"), os.Getenv("LIVE_SL1_PASSWORD")
	device, org := os.Getenv("LIVE_SL1_DEVICE_NAME"), os.Getenv("LIVE_SL1_ORG")
	if url == "" || user == "" || pass == "" || device == "" || org == "" {
		t.Skip("set LIVE_SL1_URL, LIVE_SL1_USER, LIVE_SL1_PASSWORD, LIVE_SL1_DEVICE_NAME and LIVE_SL1_ORG to run against a real SL1")
	}
	cfg := integrations.NewSL1Config("live-provider", map[string]string{
		integrations.SL1URLKey: url, integrations.SL1UsernameKey: user, integrations.SL1PasswordKey: pass,
	})
	scopes := map[string]integrations.SL1Scope{
		"owner":     {All: true},
		"customer":  {OrgIDs: []string{org}},
		"other-org": {OrgIDs: []string{"999999"}},
	}
	origCfg, origSrc := sl1AccountConfig, sl1NewProviderSource
	sl1AccountConfig = func(_ *security.RequestContext, accountID string) (sl1client.Config, integrations.SL1Scope, error) {
		return cfg, scopes[accountID], nil
	}
	sl1NewProviderSource = func(c sl1client.Config) sl1ProviderSource { return c }
	t.Cleanup(func() { sl1AccountConfig, sl1NewProviderSource = origCfg, origSrc })

	src := &SL1MetricSource{}
	end := time.Now()
	query := func(account string) QueryResult {
		out, err := src.FetchMetricsQuery(sl1Ctx(), FetchMetricsRequest{AccountId: account,
			StartTime: end.Add(-2 * time.Hour).UnixMilli(), EndTime: end.UnixMilli(),
			Queries: map[string]string{"q": fmt.Sprintf(`sl1{device=%q, presentation="CPU Overall Usage %%"}`, device)}})
		require.NoError(t, err)
		return out.Results[0]
	}

	for _, account := range []string{"owner", "customer"} {
		r := query(account)
		require.Nil(t, r.Error, "%s: %v", account, r.Error)
		require.NotEmpty(t, r.Payload, account)
		vals := r.Payload[0].Values
		t.Logf("%s: %d points, last %.2f; %s", account, len(vals), vals[len(vals)-1], r.Note)
	}

	refused := query("other-org")
	require.NotNil(t, refused.Error)
	t.Logf("other-org: %s", *refused.Error)

	devices, err := src.FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "customer", Label: "device",
		Request: map[string]any{"filter": device[:len(device)/2]}})
	require.NoError(t, err)
	t.Logf("customer devices matching %q: %d", device[:len(device)/2], len(devices))
	pres, err := src.FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "customer", Label: "presentation",
		Request: map[string]any{"metric_name": device}})
	require.NoError(t, err)
	t.Logf("%s has %d presentations with data", device, len(pres))
}
