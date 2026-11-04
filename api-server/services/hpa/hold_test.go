package hpa

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The same cases as test_rightsizing_hpa_hold.py in ml-k8s-server, which implements
// this rule for the recommendation side.
func TestHeld(t *testing.T) {
	cases := []struct {
		name, metrics, container string
		cpu, memory              bool
	}{
		{"resource cpu utilization", `[{"type": "Resource", "resource": "cpu", "target_type": "Utilization", "target": 70}]`, "app", true, false},
		{"resource memory utilization", `[{"type": "Resource", "resource": "memory", "target_type": "Utilization", "target": 80}]`, "app", false, true},
		{"resource holds every container", `[{"type": "Resource", "resource": "cpu", "target_type": "Utilization", "target": 70}]`, "sidecar", true, false},
		{"container resource named", `[{"type": "ContainerResource", "resource": "cpu", "container": "app", "target_type": "Utilization", "target": 60}]`, "app", true, false},
		{"container resource other", `[{"type": "ContainerResource", "resource": "cpu", "container": "app", "target_type": "Utilization", "target": 60}]`, "sidecar", false, false},
		{"average value", `[{"type": "Resource", "resource": "cpu", "target_type": "AverageValue", "target": "500m"}]`, "app", false, false},
		{"value", `[{"type": "Resource", "resource": "memory", "target_type": "Value", "target": "1Gi"}]`, "app", false, false},
		{"pods metric", `[{"type": "Pods", "resource": "http_requests", "target_type": "AverageValue", "target": "100"}]`, "app", false, false},
		{"external metric", `[{"type": "External", "resource": "queue_depth", "target_type": "Value", "target": "30"}]`, "app", false, false},
		{"both resources", `[{"type": "Resource", "resource": "cpu", "target_type": "Utilization", "target": 70}, {"type": "Resource", "resource": "memory", "target_type": "Utilization", "target": 80}]`, "app", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hold, err := NewHold([]byte(`{"name": "web", "metrics": `+tc.metrics+`}`), nil)
			require.NoError(t, err)
			assert.Equal(t, tc.cpu, hold.Held(tc.container, "cpu"))
			assert.Equal(t, tc.memory, hold.Held(tc.container, "memory"))
		})
	}
}

func TestZeroHoldHoldsNothing(t *testing.T) {
	assert.False(t, Hold{}.Held("app", "cpu"))
	_, _, ok := Hold{}.Current("app", "cpu")
	assert.False(t, ok)
}
