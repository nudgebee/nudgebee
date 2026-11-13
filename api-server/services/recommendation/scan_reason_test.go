package recommendation

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRedactScanReasonKeepsTheProvidersWordsAndDropsWhereThingsAre(t *testing.T) {
	cases := []struct {
		reason  string
		want    string
		omitted []string
	}{
		{
			reason: "failed to call SigNoz: signoz login: failed to connect to SigNoz at http://signoz.monitoring:8080/api/v1",
			want:   "failed to call SigNoz: signoz login: failed to connect to SigNoz at <url>",
		},
		{
			reason: "metrics_query request failed for query '<query>': HTTPConnectionPool(host='services-server', port=8000): " +
				"Max retries exceeded with url: /rpc/metrics (Caused by NewConnectionError('Failed to establish a new connection: [Errno 111] Connection refused'))",
			omitted: []string{"services-server", "/rpc/metrics"},
		},
		{reason: "dial tcp 10.2.3.4:9090: i/o timeout", want: "dial tcp <host>: i/o timeout"},
		{
			reason:  "dial tcp: lookup prometheus-server.monitoring.svc on 10.0.0.10:53: no such host",
			omitted: []string{"prometheus-server", "10.0.0.10"},
		},
		{reason: "dial tcp prometheus-server.monitoring.svc.cluster.local:9090: connect: connection refused", want: "dial tcp <host>: connect: connection refused"},
		{reason: "Post \"signoz:8080/api\": failed to connect to signoz:8080", omitted: []string{"signoz:8080"}},
		{reason: `cannot reach host="vm-select.internal" on [fd00::12]:8481`, omitted: []string{"vm-select.internal", "fd00::12"}},
		{reason: "Scan aborted: the metrics source has no samples for any workload", want: "Scan aborted: the metrics source has no samples for any workload"},
		{reason: "query took 10:42 minutes, status: 500", want: "query took 10:42 minutes, status: 500"},
	}
	for _, tc := range cases {
		got := RedactScanReason(tc.reason)
		if tc.want != "" {
			assert.Equal(t, tc.want, got)
		}
		for _, s := range tc.omitted {
			assert.NotContains(t, got, s)
		}
	}
}
