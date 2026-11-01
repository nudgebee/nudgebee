package observability

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/eventrule/playbooks"
)

// Moved here with the action itself, from the playbooks stage-2.2 CanAutoExecute table.
// The node name is required: without it the enricher cannot pick the pod's peers, and
// answering for the wrong node is worse than not answering.
func TestNoisyNeighboursCanAutoExecute(t *testing.T) {
	ctxFor := func(aggKey, subjectType, name, namespace, node string) playbooks.PlaybookActionContext {
		return playbooks.NewPlaybookActionContext("t", "a", slog.Default(), playbooks.PlaybookEvent{
			AggregationKey:   aggKey,
			SubjectType:      subjectType,
			SubjectName:      name,
			SubjectNamespace: namespace,
			SubjectNode:      node,
		})
	}
	a := &noisyNeighboursAction{}

	assert.True(t, a.CanAutoExecute(ctxFor("pod_oom_killer_enricher", "pod", "p1", "ns", "node-1")))
	assert.True(t, a.CanAutoExecute(ctxFor("report_crash_loop", "pod", "p1", "ns", "node-1")))
	assert.False(t, a.CanAutoExecute(ctxFor("job_failure", "job", "j1", "ns", "node-1")))
	assert.False(t, a.CanAutoExecute(ctxFor("pod_oom_killer_enricher", "pod", "p1", "ns", "")))
}

// A container's request and limit must be found by the same identity the usage row
// carries — namespace, pod and container. Keyed by pod and container alone, two
// namespaces running the same workload would read each other's limits.
func TestNoisyNeighboursSpecsAreKeyedByNamespacePodContainer(t *testing.T) {
	specs := indexByPodContainer([]latestSample{
		{Metric: map[string]string{"namespace": "team-a", "pod": "worker-0", "container": "app"}, Value: 73400320},
		{Metric: map[string]string{"namespace": "team-b", "pod": "worker-0", "container": "app"}, Value: 20971520},
	})

	assert.Equal(t, float64(73400320), specs["team-a/worker-0/app"])
	assert.Equal(t, float64(20971520), specs["team-b/worker-0/app"], "the other namespace's pod of the same name is a different container")
	// A container absent from the spec response reads as zero rather than missing,
	// which is what the card renders as "does not have a memory request".
	assert.Zero(t, specs["team-a/worker-0/absent"])
}

// The card ranks by usage and cuts to the top N, and it does that in Go rather than
// asking the provider for a topk — so the ranking is identical whichever backend
// answered.
func TestNoisyNeighboursRanksAndCutsToTopN(t *testing.T) {
	usage := make([]latestSample, 0, noisyNeighboursTopN+5)
	for i := 0; i < noisyNeighboursTopN+5; i++ {
		usage = append(usage, latestSample{
			Metric: map[string]string{"namespace": "team-a", "pod": fmt.Sprintf("pod-%02d", i), "container": "app"},
			Value:  float64(i), // ascending, so the cut must reorder before trimming
		})
	}

	data, err := buildNoisyNeighbourData("node-1", "subject-pod", "subject-ns", map[string][]latestSample{
		"top_pods":   usage,
		"node_alloc": {{Metric: map[string]string{}, Value: 1000}},
	}, false)
	require.NoError(t, err)

	require.Len(t, data.Neighbours, noisyNeighboursTopN)
	first, _ := data.Neighbours[0]["memory_used"].(float64)
	last, _ := data.Neighbours[noisyNeighboursTopN-1]["memory_used"].(float64)
	assert.Greater(t, first, last, "ranked by usage, descending")
	assert.Equal(t, float64(len(usage)-1), first, "the busiest container leads")
	// TotalRequested sums every container on the node, not just the ones shown.
	assert.False(t, data.CPUMeasured, "CPU is omitted when nothing measured it")
}

// Both providers render through noisyNeighboursResponse, so the payload the UI consumes
// cannot drift between them. The card reads these fields verbatim.
func TestNoisyNeighboursPayloadShapeIsProviderIndependent(t *testing.T) {
	resp, err := noisyNeighboursResponse("p1", "ns", map[string]any{"node_name": "n1"},
		&noisyNeighbourData{
			NodeName: "n1", NodeUsed: 100, MemoryMeasured: true, NodeAllocatable: 200, TotalRequested: 150,
			Neighbours: []map[string]any{{"name": "c1", "pod_name": "p1", "memory_used": 100.0}},
		})
	require.NoError(t, err)

	out, err := json.Marshal(resp)
	require.NoError(t, err)
	for _, want := range []string{"node_name", "memory_used", "memory_allocatable", "memory_requested", "memory_limits", "neighbours_shown", "neighbours"} {
		assert.Containsf(t, string(out), want, "payload missing %q", want)
	}
	// `total_pods` claimed to be the node's pod count while holding the length of a
	// list truncated at 15. It read 15 on 720 of 730 cards measured over 14 days,
	// and the evidence-analysis agent repeated it to the model as "Number of pods
	// in node" — on a node that kubectl reports as running 46. The name is gone so
	// nothing can go on reading it that way.
	assert.NotContains(t, string(out), "total_pods")
}

// A node with nothing on it must render as an empty list. A nil slice marshals to
// `null`, which the card iterates.
func TestNoisyNeighboursEmptyNodeRendersAsEmptyList(t *testing.T) {
	resp, err := noisyNeighboursResponse("p1", "ns", nil, &noisyNeighbourData{
		NodeName: "n1", Neighbours: []map[string]any{},
	})
	require.NoError(t, err)
	raw, err := json.Marshal(resp)
	require.NoError(t, err)

	// The response nests the payload as a JSON *string*, so decode twice rather than
	// substring-matching the escaped form.
	var envelope struct {
		Data string `json:"data"`
	}
	require.NoError(t, json.Unmarshal(raw, &envelope))
	var payload struct {
		Data struct {
			Neighbours []map[string]any `json:"neighbours"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(envelope.Data), &payload))
	assert.NotNil(t, payload.Data.Neighbours, "must serialise as [] so the card can iterate it")
	assert.Empty(t, payload.Data.Neighbours)
	assert.Contains(t, envelope.Data, `"neighbours":[]`)
}

// The alert-sourced events are the ones that actually suggest contention, and
// they were all excluded — so the question "is a neighbour to blame?" was never
// asked for a throttled container or a pod that never became ready.
func TestNoisyNeighboursRunsForContentionAlerts(t *testing.T) {
	ctxFor := func(aggKey string) playbooks.PlaybookActionContext {
		return playbooks.NewPlaybookActionContext("t", "a", slog.Default(), playbooks.PlaybookEvent{
			AggregationKey:   aggKey,
			SubjectType:      "pod",
			SubjectName:      "p1",
			SubjectNamespace: "ns",
			SubjectNode:      "node-1",
		})
	}
	a := &noisyNeighboursAction{}

	for _, key := range []string{
		"CPUThrottlingHigh",
		"KubePodNotReady",
		"KubeContainerWaiting",
		"KubePodCrashLooping",
		"Kubernetes Warning Event",
	} {
		assert.True(t, a.CanAutoExecute(ctxFor(key)), "expected %s to enrich with neighbours", key)
	}

	// Still scoped: unrelated events do not drag the node's whole neighbourhood in.
	assert.False(t, a.CanAutoExecute(ctxFor("job_failure")))
	assert.False(t, a.CanAutoExecute(ctxFor("image_pull_backoff_reporter")))
}

// A node pinned on CPU starves everything on it while memory looks fine, so the
// payload has to carry CPU for a reader to reach the right answer.
func TestNoisyNeighboursPayloadCarriesCPUWhenMeasured(t *testing.T) {
	resp, err := noisyNeighboursResponse("p1", "ns", nil, &noisyNeighbourData{
		NodeName:        "node-1",
		CPUMeasured:     true,
		NodeCPUUsed:     5.994,
		NodeCPUCapacity: 6,
		CPUNeighbours: []map[string]any{
			{"pod_name": "batch-job", "namespace": "other-team", "cpu_used": 5.2},
		},
	})
	require.NoError(t, err)

	data := payloadData(t, resp)
	assert.Equal(t, 5.994, data["cpu_used"])
	assert.Equal(t, float64(6), data["cpu_allocatable"])
	neighbours, ok := data["cpu_neighbours"].([]any)
	require.True(t, ok, "cpu_neighbours missing from payload")
	require.Len(t, neighbours, 1)
	first, ok := neighbours[0].(map[string]any)
	require.True(t, ok)
	// The whole point: the culprit's namespace is named, not just the pod.
	assert.Equal(t, "other-team", first["namespace"])
}

// Elasticsearch clusters cannot report CPU here. Reporting zero would read as
// "nothing is using CPU", which is a stronger and wronger claim than silence.
func TestNoisyNeighboursOmitsCPUWhenNotMeasured(t *testing.T) {
	resp, err := noisyNeighboursResponse("p1", "ns", nil, &noisyNeighbourData{
		NodeName:       "node-1",
		Neighbours:     []map[string]any{},
		MemoryMeasured: true,
	})
	require.NoError(t, err)

	data := payloadData(t, resp)
	assert.NotContains(t, data, "cpu_used")
	assert.NotContains(t, data, "cpu_allocatable")
	assert.NotContains(t, data, "cpu_neighbours")
	// The memory half is unchanged for the existing card.
	assert.Contains(t, data, "memory_used")
}

// payloadData unwraps the response envelope, whose `data` is itself a JSON
// string, and returns the card's data object.
func payloadData(t *testing.T, resp playbooks.PlaybookActionResponse) map[string]any {
	t.Helper()
	raw, err := json.Marshal(resp)
	require.NoError(t, err)
	var envelope struct {
		Data string `json:"data"`
	}
	require.NoError(t, json.Unmarshal(raw, &envelope))
	var payload struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(envelope.Data), &payload))
	return payload.Data
}

// Node resolution goes to the pod's inventory row, not to the event's fields.
// KubePodCrashLooping carries the KSM scrape address in subject_node
// ("10.64.21.224:8080") and produced 0 cards from 124 events on test because
// every query filtered on a node by that name and matched nothing.
//
// There is no metastore in a unit test, so the lookup returns "" and execution
// reaches the fallback — which is what makes the ordering observable here.
func TestNoisyNeighboursNodeNameComesFromThePodRow(t *testing.T) {
	podEvent := func(subjectNode string, labels map[string]string) playbooks.PlaybookActionContext {
		return playbooks.NewPlaybookActionContext("t", "a", slog.Default(), playbooks.PlaybookEvent{
			AggregationKey:   "KubePodCrashLooping",
			SubjectType:      "pod",
			SubjectName:      "payments-79b78b4c7b-2rr7d",
			SubjectNamespace: "shop",
			SubjectNode:      subjectNode,
			Labels:           labels,
		})
	}

	// An address in any event field is never used as a node name: not from
	// subject_node, and not from the `instance` label that put it there.
	assert.Empty(t, noisyNeighboursNodeName(podEvent("", map[string]string{"instance": "10.64.21.224:8080"})),
		"the instance label is a scrape address, not a node")
	assert.Empty(t, noisyNeighboursNodeName(podEvent("", map[string]string{"instance": "10.64.21.224"})),
		"a port-less address is still an address — no node is named by IP")

	// obj.spec.nodeName from an agent-sourced event is a real node name, and
	// remains usable when the inventory has never seen the pod.
	assert.Equal(t, "gke-example-cluster-spot-pool-02132c6e-z2nc",
		noisyNeighboursNodeName(podEvent("gke-example-cluster-spot-pool-02132c6e-z2nc", nil)),
		"a real node name on the event is the fallback when the pod row is missing")

	// A node-subject event has no pod to look up and names the node itself.
	nodeEvent := playbooks.NewPlaybookActionContext("t", "a", slog.Default(), playbooks.PlaybookEvent{
		AggregationKey: "node_not_ready",
		SubjectType:    "node",
		SubjectName:    "gke-example-cluster-default-pool-597d4e75-23sr",
	})
	assert.Equal(t, "gke-example-cluster-default-pool-597d4e75-23sr", noisyNeighboursNodeName(nodeEvent))
}
