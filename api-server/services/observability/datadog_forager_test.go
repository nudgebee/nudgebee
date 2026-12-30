package observability

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations"
	"nudgebee/services/security"
)

func datadogViaForager(rt *recordingRT) integrations.DatadogConfig {
	cfg := integrations.DatadogConfig{APIKey: "api-secret", AppKey: "app-secret", Site: "app.datadoghq.com", ViaForager: true}
	if rt != nil {
		cfg.Transport = rt
	}
	return cfg
}

func assertNoDDHeaders(t *testing.T, rt *recordingRT) {
	t.Helper()
	require.NotNil(t, rt.got, "the request went through the transport")
	assert.Equal(t, "app.datadoghq.com", rt.got.URL.Host)
	assert.Empty(t, rt.got.Header.Get("DD-API-KEY"))
	assert.Empty(t, rt.got.Header.Get("DD-APPLICATION-KEY"))
}

// The metrics path (FetchMetricsQuery's per-key fetch, with its retry) goes
// through the proxy agent's transport with no credential of ours.
func TestDatadogFetchOneKey_ViaForager(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin(nil, nil, nil)
	rt := &recordingRT{}
	dd := datadogViaForager(rt)
	clientOpts, err := dd.HTTPOptions()
	require.NoError(t, err)
	failKey := func(key, what string, cause error) []QueryResult {
		msg := what + ": " + cause.Error()
		return []QueryResult{{QueryKey: key, Error: &msg}}
	}
	datadogFetchOneKey(ctx, "cpu", "avg:system.cpu.user{*}", FetchMetricsRequest{}, dd, clientOpts, 1, 2, time.Now(), failKey)
	assertNoDDHeaders(t, rt)
	assert.Equal(t, "/api/v1/query", rt.got.URL.Path)
}

func TestDatadogEventActions_ViaForager(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin(nil, nil, nil)
	rt := &recordingRT{}
	_, _, _ = getDatadogTracesForAction(ctx, datadogViaForager(rt), integrations.DatadogQueryParams{TraceQuery: "service:a"})
	assertNoDDHeaders(t, rt)

	rt = &recordingRT{}
	_, _, _ = getDatadogMetricsForAction(ctx, datadogViaForager(rt), datadogMetricsActionParams{MetricQuery: "avg:x{*}"})
	assertNoDDHeaders(t, rt)

	// No transport: refuse, never dial.
	_, _, err := getDatadogTracesForAction(ctx, datadogViaForager(nil), integrations.DatadogQueryParams{})
	assert.True(t, errors.Is(err, integrations.ErrForagerTransportMissing))
	_, err = datadogViaForager(nil).HTTPOptions()
	assert.True(t, errors.Is(err, integrations.ErrForagerTransportMissing))
}
