package observability

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A throttling event is about CPU. Before this card read every event in memory
// terms, so a throttled pod was told "the node was not short of memory … before it
// was killed" — about a kill that never happened.
func TestCPUThrottlingCardSpeaksCPUNotMemory(t *testing.T) {
	resp, err := noisyNeighboursResponse("api-1", "shop", nil, &noisyNeighbourData{
		NodeName:        "node-a",
		NodeUsed:        6 * 1024 * 1024 * 1024,
		NodeAllocatable: 12 * 1024 * 1024 * 1024,
		Neighbours:      []map[string]any{},
		SubjectMeasured: true,
		CPUThrottling:   true,
		CPUMeasured:     true,
		NodeCPUUsed:     1.5,
		NodeCPUCapacity: 4,
		CPUNeighbours: []map[string]any{
			{"name": "app", "pod_name": "api-1", "namespace": "shop", "cpu_used": 0.2, "cpu_limit": 0.5, "is_subject": true},
		},
	})
	require.NoError(t, err)

	insights := resp.GetInsights()
	require.Len(t, insights, 2)
	for _, in := range insights {
		assert.NotContains(t, in.Message, "memory")
		assert.NotContains(t, in.Message, "killed")
	}
	assert.Contains(t, insights[0].Message, "own CPU limit, not by its neighbours")
	assert.Contains(t, insights[0].Message, "0.20 of its 0.50-core limit (40%)")
	assert.Contains(t, insights[0].Message, "bursts or part of the window", "a low average under throttling hides concentrated usage")
	assert.Contains(t, insights[0].Message, "over the last 10 minutes")
	assert.Equal(t, "HIGH", insights[0].Severity)
	assert.Contains(t, insights[1].Message, "no sign of neighbours contending for CPU")
}

// A container averaging at its limit is told so, not sent looking for bursts.
func TestCPUThrottlingAtTheLimit(t *testing.T) {
	insights := cpuThrottlingInsights(&noisyNeighbourData{
		CPUThrottling: true,
		CPUMeasured:   true,
		CPUNeighbours: []map[string]any{
			{"name": "app", "pod_name": "api-1", "namespace": "shop", "cpu_used": 0.98, "cpu_limit": 1.0, "is_subject": true},
		},
	})
	require.Len(t, insights, 1, "no node capacity known, so no node line")
	assert.Contains(t, insights[0].Message, "running at its limit")
}

// A saturated node is reported as contention with the culprit named — as context,
// never as the cause of the throttling.
func TestCPUThrottlingOnABusyNodeNamesTheNeighbourAsContention(t *testing.T) {
	insights := cpuThrottlingInsights(&noisyNeighbourData{
		CPUThrottling:   true,
		CPUMeasured:     true,
		NodeCPUUsed:     3.8,
		NodeCPUCapacity: 4,
		CPUNeighbours: []map[string]any{
			{"name": "job", "pod_name": "batch-1", "namespace": "data", "cpu_used": 2.9},
			{"name": "app", "pod_name": "api-1", "namespace": "shop", "cpu_used": 0.5, "cpu_limit": 0.5, "is_subject": true},
		},
	})
	require.Len(t, insights, 2)
	assert.Contains(t, insights[1].Message, "95% of capacity")
	assert.Contains(t, insights[1].Message, "data/batch-1 at 2.90 cores")
	assert.Contains(t, insights[1].Message, "separate problem from the throttling")
	assert.Equal(t, "MEDIUM", insights[1].Severity)
}

// No CPU from the provider: say so instead of claiming the node was idle.
func TestCPUThrottlingWithoutCPUMetricsSaysSo(t *testing.T) {
	insights := cpuThrottlingInsights(&noisyNeighbourData{CPUThrottling: true})
	require.Len(t, insights, 1)
	assert.Contains(t, insights[0].Message, "did not report CPU usage")
	assert.Equal(t, "INFO", insights[0].Severity)
}

// A subject with no CPU limit recorded gets no invented percentage.
func TestCPUThrottlingWithoutASubjectLimit(t *testing.T) {
	insights := cpuThrottlingInsights(&noisyNeighbourData{
		CPUThrottling: true,
		CPUMeasured:   true,
		CPUNeighbours: []map[string]any{
			{"name": "app", "pod_name": "api-1", "namespace": "shop", "cpu_used": 0.4, "is_subject": true},
		},
	})
	require.Len(t, insights, 1)
	assert.Contains(t, insights[0].Message, "cannot say how close it ran")
}

// On a multi-container pod the alert names the throttled container. A sidecar running
// closer to its own limit must not be reported in its place.
func TestCPUThrottlingReportsTheAlertedContainer(t *testing.T) {
	d := &noisyNeighbourData{
		CPUThrottling:    true,
		CPUMeasured:      true,
		SubjectContainer: "app",
		CPUNeighbours: []map[string]any{
			{"name": "proxy", "pod_name": "api-1", "namespace": "shop", "cpu_used": 0.19, "cpu_limit": 0.2, "is_subject": true},
			{"name": "app", "pod_name": "api-1", "namespace": "shop", "cpu_used": 0.05, "cpu_limit": 0.5, "is_subject": true},
		},
	}
	insights := cpuThrottlingInsights(d)
	require.Len(t, insights, 1)
	assert.Contains(t, insights[0].Message, "container app averaged 0.05 of its 0.50-core limit")

	// Without a container on the alert, the one nearest its limit is the best guess.
	d.SubjectContainer = ""
	insights = cpuThrottlingInsights(d)
	assert.Contains(t, insights[0].Message, "container proxy")
}

// The percentage is printed rounded, so the verdict is decided on the same rounded
// figure: "80% ... below the limit" or "85% ... no contention" must never appear.
func TestCPUThrottlingVerdictsAgreeWithTheRoundedFigures(t *testing.T) {
	insights := cpuThrottlingInsights(&noisyNeighbourData{
		CPUThrottling:   true,
		CPUMeasured:     true,
		NodeCPUUsed:     3.384, // 84.6% of 4 cores, printed as 85%
		NodeCPUCapacity: 4,
		CPUNeighbours: []map[string]any{
			{"name": "app", "pod_name": "api-1", "namespace": "shop", "cpu_used": 0.398, "cpu_limit": 0.5, "is_subject": true}, // 79.6%
		},
	})
	require.Len(t, insights, 2)
	assert.Contains(t, insights[0].Message, "(80%)")
	assert.Contains(t, insights[0].Message, "running at its limit")
	assert.Contains(t, insights[1].Message, "85% of capacity")
	assert.Contains(t, insights[1].Message, "contention")
}

// Node capacity without any container usage is not a reading: NodeCPUUsed is a sum
// over nothing, and reporting it as 0% would clear the neighbours on no evidence.
func TestCPUThrottlingNodeCapacityWithoutUsageDrawsNoNodeConclusion(t *testing.T) {
	insights := cpuThrottlingInsights(&noisyNeighbourData{
		CPUThrottling:   true,
		CPUMeasured:     true,
		NodeCPUCapacity: 4,
	})
	require.Len(t, insights, 1)
	assert.Contains(t, insights[0].Message, "cannot say how close it ran")
	assert.NotContains(t, insights[0].Message, "no sign of neighbours")
}
