package azure

import (
	"testing"

	"nudgebee/collector/cloud/providers"
)

func TestPrivateEndpointMetricsAreMapped(t *testing.T) {
	resp, err := listAzureMonitorMetrics(providers.ListMetricsRequest{ServiceName: "microsoft.network/privateendpoints"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, m := range resp.Metrics {
		got[m.Name] = true
		if len(m.Statistics) == 0 {
			t.Errorf("%s has no default statistic", m.Name)
		}
	}
	for _, want := range []string{"PEBytesIn", "PEBytesOut"} {
		if !got[want] {
			t.Errorf("metric %s not mapped for private endpoints (got %v)", want, resp.Metrics)
		}
	}
}
