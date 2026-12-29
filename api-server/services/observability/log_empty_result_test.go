package observability

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The diagnosis names the reason an empty result has: the value check failing means the
// stream was never stored; every check passing means nothing matched the filter.
func TestDiagnoseEmptyLogQuery_Reason(t *testing.T) {
	ctx := mockRequestContext()
	req := FetchLogRequest{AccountId: "acct", StartTime: 1000, EndTime: 2000}
	src := &fakeLabelSource{labelValues: map[string][]string{"pod": {"api-7f9c", "web-1a2b"}}}

	t.Run("a pod whose logs were never stored", func(t *testing.T) {
		suggestion, reason := diagnoseEmptyLogQuery(ctx, src, req, nil, map[string][]whereFieldValue{"pod": eqVals("worker-0")}, nil, nil, true)
		assert.NotEmpty(t, suggestion)
		assert.Equal(t, LogEmptyStreamUnknown, reason)
	})
	t.Run("a stored pod with nothing matching", func(t *testing.T) {
		suggestion, reason := diagnoseEmptyLogQuery(ctx, src, req, nil, map[string][]whereFieldValue{"pod": eqVals("api-7f9c")}, nil, nil, true)
		assert.Empty(t, suggestion)
		assert.Equal(t, LogEmptyNoMatch, reason)
	})
	// A check that fails open proves nothing about the target, so it is not "no match":
	// the agent must not skip kubectl on it.
	t.Run("a value lookup that fails is not confirmed", func(t *testing.T) {
		failing := &fakeLabelSource{valuesErr: errors.New("timeout")}
		suggestion, reason := diagnoseEmptyLogQuery(ctx, failing, req, nil, map[string][]whereFieldValue{"pod": eqVals("api-7f9c")}, nil, nil, true)
		assert.Empty(t, suggestion)
		assert.Empty(t, reason)
	})
	t.Run("an empty value listing is not confirmed", func(t *testing.T) {
		suggestion, reason := diagnoseEmptyLogQuery(ctx, &fakeLabelSource{}, req, nil, map[string][]whereFieldValue{"pod": eqVals("api-7f9c")}, nil, nil, true)
		assert.Empty(t, suggestion)
		assert.Empty(t, reason)
	})
	t.Run("a query with no values to check is not confirmed", func(t *testing.T) {
		suggestion, reason := diagnoseEmptyLogQuery(ctx, src, req, nil, nil, nil, nil, true)
		assert.Empty(t, suggestion)
		assert.Empty(t, reason)
	})
	t.Run("a failed query has no reason", func(t *testing.T) {
		suggestion, reason := diagnoseEmptyLogQuery(ctx, src, req, nil, nil, nil, errors.New("dial tcp: connection refused"), true)
		assert.Empty(t, suggestion)
		assert.Empty(t, reason)
	})
}

// ClickHouse logs set both fields on an empty result; a source that makes no claim
// leaves the result non-authoritative.
func TestSetEmptyResultFields(t *testing.T) {
	clickhouse := &OtelClickhouseLogSource{}
	empty := func() FetchLogsResult { return FetchLogsResult{Mode: LogResultModeLines, Logs: []OutputLog{}} }

	tests := []struct {
		name          string
		result        FetchLogsResult
		source        LogSource
		reason        string
		wantReason    string
		wantAuthority bool
	}{
		{"ClickHouse, nothing matched", empty(), clickhouse, LogEmptyNoMatch, LogEmptyNoMatch, true},
		{"ClickHouse, stream never stored", empty(), clickhouse, LogEmptyStreamUnknown, LogEmptyStreamUnknown, true},
		{"ClickHouse, no diagnosis ran", empty(), clickhouse, "", "", true},
		{"a source that makes no claim", empty(), &fakeLabelSource{}, LogEmptyNoMatch, LogEmptyNoMatch, false},
		{"lines came back", FetchLogsResult{Mode: LogResultModeLines, Logs: []OutputLog{{}}}, clickhouse, LogEmptyNoMatch, "", false},
		{"stopped short", FetchLogsResult{Mode: LogResultModeLines, Partial: true}, clickhouse, LogEmptyNoMatch, "", false},
		{"a count answer", FetchLogsResult{Mode: LogResultModeCount}, clickhouse, LogEmptyNoMatch, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.result
			setEmptyResultFields(&result, tt.source, tt.reason)
			assert.Equal(t, tt.wantReason, result.EmptyReason)
			assert.Equal(t, tt.wantAuthority, result.EmptyIsAuthoritative)
		})
	}
}
