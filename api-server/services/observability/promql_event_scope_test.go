package observability

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestScopeRuleExprToEvent(t *testing.T) {
	workload := map[string]string{
		"destination_workload_namespace": "shop",
		"destination_workload_name":      "web",
		"alertname":                      "ApplicationClientErrors",
		"kind":                           "Deployment",
	}

	tests := []struct {
		name   string
		expr   string
		labels map[string]string
		want   string // "" means unchanged
	}{
		{
			// The shape of the error-rate rules that OOM-killed Prometheus (#43354):
			// both sides of the ratio and the traffic guard are aggregated by the
			// labels the event carries, so all three are narrowed.
			name: "ratio of by-aggregations is scoped on every side",
			expr: `sum by (destination_workload_namespace, destination_workload_name) (rate(http_requests_total{status=~"4.."}[5m]))` +
				` / sum by (destination_workload_namespace, destination_workload_name) (rate(http_requests_total[5m])) > 0.2` +
				` and sum by (destination_workload_namespace, destination_workload_name) (rate(http_requests_total[5m])) > 0.1`,
			labels: workload,
			want: `sum by (destination_workload_namespace, destination_workload_name) (rate(http_requests_total{destination_workload_name="web",destination_workload_namespace="shop",status=~"4.."}[5m]))` +
				` / sum by (destination_workload_namespace, destination_workload_name) (rate(http_requests_total{destination_workload_name="web",destination_workload_namespace="shop"}[5m])) > 0.2` +
				` and sum by (destination_workload_namespace, destination_workload_name) (rate(http_requests_total{destination_workload_name="web",destination_workload_namespace="shop"}[5m])) > 0.1`,
		},
		{
			name:   "only labels in every grouping are used",
			expr:   `max by (namespace) (sum by (namespace, pod) (container_memory_working_set_bytes))`,
			labels: map[string]string{"namespace": "shop", "pod": "web-1"},
			want:   `max by (namespace) (sum by (namespace, pod) (container_memory_working_set_bytes{namespace="shop"}))`,
		},
		{
			// A pod alert's "pod" label is rewritten to the workload name; the series
			// carry the pod the alert named, which nb_alert_pod keeps.
			name:   "pod comes from the pod the alert named",
			expr:   `sum by (namespace, pod) (rate(container_cpu_usage_seconds_total[5m])) > 1`,
			labels: map[string]string{"namespace": "shop", "pod": "web", "nb_alert_pod": "web-7d9f-x2"},
			want:   `sum by (namespace, pod) (rate(container_cpu_usage_seconds_total{namespace="shop",pod="web-7d9f-x2"}[5m])) > 1`,
		},
		{
			// The right-hand selector is outside any aggregation and does not carry
			// pod: adding pod= to it would empty the `and`.
			name:   "a selector outside the aggregation leaves it unscoped",
			expr:   `sum by (namespace, pod) (kube_pod_status_ready) > 0 and on (namespace) kube_namespace_labels{team="x"}`,
			labels: map[string]string{"namespace": "shop", "pod": "web-1"},
		},
		{
			// `and on()` keeps the left side when any group on the right exists;
			// narrowing the right side to one group changes that.
			name:   "matching on fewer labels than the scope is not scoped",
			expr:   `sum by (namespace) (rate(errs[5m])) > 1 and on () sum by (namespace) (rate(total[5m])) > 10`,
			labels: map[string]string{"namespace": "shop"},
		},
		{
			name:   "ignoring a scoped label is not scoped",
			expr:   `sum by (namespace, pod) (errs) / ignoring (pod) group_left sum by (namespace, pod) (total)`,
			labels: map[string]string{"namespace": "shop", "pod": "web-1"},
		},
		{
			name:   "matching on the scoped labels is scoped",
			expr:   `sum by (namespace) (errs) / on (namespace) sum by (namespace) (total)`,
			labels: map[string]string{"namespace": "shop"},
			want:   `sum by (namespace) (errs{namespace="shop"}) / on (namespace) sum by (namespace) (total{namespace="shop"})`,
		},
		{
			name:   "scalar is not scoped",
			expr:   `sum by (namespace) (x) > scalar(max by (namespace) (y))`,
			labels: map[string]string{"namespace": "shop"},
		},
		{
			name:   "without is not scoped",
			expr:   `sum without (instance) (up) == 0`,
			labels: map[string]string{"job": "api"},
		},
		{
			name:   "no aggregation is not scoped",
			expr:   `kube_pod_container_status_restarts_total > 3`,
			labels: map[string]string{"namespace": "shop", "pod": "web-1"},
		},
		{
			name:   "an aggregation without by is not scoped",
			expr:   `sum(rate(http_requests_total[5m])) > 10`,
			labels: workload,
		},
		{
			name:   "label_replace is not scoped",
			expr:   `sum by (workload) (label_replace(up, "workload", "$1", "job", "(.*)"))`,
			labels: map[string]string{"workload": "api"},
		},
		{
			name:   "absent is not scoped",
			expr:   `sum by (job) (up) or absent(up{job="api"})`,
			labels: map[string]string{"job": "api"},
		},
		{
			name:   "a grouping label the event lacks is not invented",
			expr:   `sum by (cluster, namespace) (up) == 0`,
			labels: map[string]string{"namespace": "shop"},
			want:   `sum by (cluster, namespace) (up{namespace="shop"}) == 0`,
		},
		{
			name:   "platform labels are never matched",
			expr:   `sum by (kind) (up) == 0`,
			labels: map[string]string{"kind": "Deployment"},
		},
		{
			name:   "no matching label leaves it unscoped",
			expr:   `sum by (namespace) (up) == 0`,
			labels: map[string]string{"alertname": "X"},
		},
		{
			name:   "unparsable expression is returned unchanged",
			expr:   `sum by (namespace (up`,
			labels: map[string]string{"namespace": "shop"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, scoped := scopeRuleExprToEvent(tt.expr, tt.labels)
			if tt.want == "" {
				assert.False(t, scoped)
				assert.Equal(t, tt.expr, got)
				return
			}
			assert.True(t, scoped)
			assert.Equal(t, tt.want, got)
		})
	}
}
