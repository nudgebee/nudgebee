package forecast

import (
	"testing"

	"nudgebee/services/observability"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The backtest is only as good as this: Replay on the series Evaluate fetched, at the
// same end, is Evaluate's answer, field for field, apart from when and where it ran.
func TestReplay_IsEvaluateOnTheSameSeries(t *testing.T) {
	cases := []struct {
		name  string
		req   Request
		fetch func(observability.GetUtilisationTrendRequest) (observability.OutputMetricQuery, error)
	}{
		{"throttling", Request{Namespace: "shop", Name: "order", Kind: "Deployment", Condition: ConditionThrottling}, climbing},
		{"saturation", Request{Namespace: "shop", Name: "order", Kind: "StatefulSet", Condition: ConditionSaturation, ThresholdPct: 70}, climbing},
		{"memory", Request{Namespace: "shop", Name: "orders", Kind: "Deployment", Container: "api", Condition: ConditionMemorySaturation, ThresholdPct: 80}, memorySeries(512, 3)},
		{"cpu ignores a container", Request{Namespace: "shop", Name: "order", Container: "api", Condition: ConditionThrottling}, climbing},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakes(t, "prometheus", []string{"p"}, c.fetch)
			req := c.req
			req.AccountId, req.EndTime = "acc", testEnd
			live, series := EvaluateWithSeries(nil, req)
			require.NotEqual(t, StatusError, live.Status, live.Reason)

			replayed, values := Replay(req, series, testEnd, ConfiguredParams(req.Condition))
			live.Provider, live.EvaluatedAt = "", testEnd
			assert.Equal(t, live, replayed)
			assert.Len(t, values, 72, "the hourly value series the fit read")
		})
	}
}
