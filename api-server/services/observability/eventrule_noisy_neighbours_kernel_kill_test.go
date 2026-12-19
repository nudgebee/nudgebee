package observability

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The line the kernel wrote for workflow-server-664bcb5b86-x6lcg on dev.
const workflowServerKill = "Memory cgroup out of memory: Killed process 4137562 (server) total-vm:1896212kB, anon-rss:509856kB, file-rss:6400kB, shmem-rss:0kB, UID:1000 pgtables:1328kB oom_score_adj:984"

func nodeOOMEvent(node, at, message string) map[string]any {
	return map[string]any{
		"involved_object": map[string]any{"kind": "Node", "name": node},
		"reason":          "OOMKilling",
		"message":         message,
		"last_timestamp":  at,
	}
}

func TestParseKernelOOMMessageSumsWhatTheCgroupCharges(t *testing.T) {
	kill, ok := parseKernelOOMMessage(workflowServerKill)
	require.True(t, ok)
	assert.Equal(t, "server", kill.Process)
	assert.Equal(t, float64(509856+6400)*1024, kill.RSS, "anon + file + shmem")
}

// A system-wide OOM means the node ran out; reading the process against its own
// limit would answer the wrong question.
func TestParseKernelOOMMessageRefusesASystemOOM(t *testing.T) {
	_, ok := parseKernelOOMMessage("Out of memory: Killed process 4242 (java) total-vm:1kB, anon-rss:900kB, file-rss:0kB, shmem-rss:0kB")
	assert.False(t, ok)
}

func TestMatchKernelOOMKill(t *testing.T) {
	at := time.Date(2026, 11, 1, 20, 0, 21, 0, time.UTC)
	other := "Memory cgroup out of memory: Killed process 77 (java) total-vm:1kB, anon-rss:100kB, file-rss:0kB, shmem-rss:0kB"

	t.Run("the one kill near the pod's kill", func(t *testing.T) {
		kill := matchKernelOOMKill([]any{
			nodeOOMEvent("node-a", "2026-11-01T20:00:23Z", workflowServerKill),
			nodeOOMEvent("node-b", "2026-11-01T20:00:23Z", other),                   // another node
			nodeOOMEvent("node-a", "2026-11-01T17:55:59Z", other),                   // hours earlier
			map[string]any{"reason": "NodeNotReady", "message": workflowServerKill}, // not a kill
		}, "node-a", at)
		require.NotNil(t, kill)
		assert.Equal(t, "server", kill.Process)
	})

	t.Run("two kills in the window: no telling which was this pod's", func(t *testing.T) {
		assert.Nil(t, matchKernelOOMKill([]any{
			nodeOOMEvent("node-a", "2026-11-01T20:00:23Z", workflowServerKill),
			nodeOOMEvent("node-a", "2026-11-01T20:01:00Z", other),
		}, "node-a", at))
	})

	t.Run("a system-wide kill in the window makes it ambiguous", func(t *testing.T) {
		// This pod died in a system OOM; another pod hit its own limit nearby. The
		// readable line is not this pod's.
		assert.Nil(t, matchKernelOOMKill([]any{
			nodeOOMEvent("node-a", "2026-11-01T20:00:22Z", "Out of memory: Killed process 4137562 (server) total-vm:1kB, anon-rss:509856kB, file-rss:0kB, shmem-rss:0kB"),
			nodeOOMEvent("node-a", "2026-11-01T20:01:00Z", other),
		}, "node-a", at))
	})

	t.Run("no kill in the window", func(t *testing.T) {
		assert.Nil(t, matchKernelOOMKill([]any{nodeOOMEvent("node-a", "2026-11-01T20:10:00Z", workflowServerKill)}, "node-a", at))
	})
}

// The case this was written for: the last scrape read the pod at 449 MiB of its
// 500Mi limit (89.8%) and the verdict stayed undetermined, while the kernel killed
// it holding 504 MiB.
func TestKernelReadingDecidesTheVerdictTheScrapeMissed(t *testing.T) {
	d := &noisyNeighbourData{
		NodeUsed:        9.18 * 1024 * mib,
		NodeAllocatable: 12.06 * 1024 * mib,
		SubjectMeasured: true,
		MemoryMeasured:  true,
		Neighbours: []map[string]any{
			{"name": "workflow-server", "pod_name": "x6lcg", "namespace": "nudgebee", "memory_used": 449.0 * mib, "memory_limit": 500.0 * mib, "is_subject": true},
		},
	}
	assert.Equal(t, oomCauseUndetermined, oomCause(d), "without the kernel reading")

	kill, _ := parseKernelOOMMessage(workflowServerKill)
	d.KernelKill = kill
	d.OOMCause = oomCause(d)
	assert.Equal(t, oomCauseOwnLimit, d.OOMCause)

	insights := noisyNeighboursInsights(d)
	require.NotEmpty(t, insights)
	assert.Contains(t, insights[0].Message, `the kernel killed process "server" holding`)
	assert.Contains(t, insights[0].Message, "of container workflow-server's 500.0 MiB limit (101%)")
	assert.Equal(t, "HIGH", insights[0].Severity)
}

// A kill well under the pod's own limit is not turned into an own-limit verdict:
// that is what a node-wide shortage looks like.
func TestKernelReadingUnderTheLimitLeavesTheNodeReading(t *testing.T) {
	kill, _ := parseKernelOOMMessage("Memory cgroup out of memory: Killed process 9 (app) total-vm:1kB, anon-rss:204800kB, file-rss:0kB, shmem-rss:0kB")
	d := &noisyNeighbourData{
		NodeUsed:        11 * 1024 * mib,
		NodeAllocatable: 12 * 1024 * mib,
		SubjectMeasured: true,
		MemoryMeasured:  true,
		KernelKill:      kill,
		Neighbours: []map[string]any{
			{"name": "app", "pod_name": "p", "namespace": "ns", "memory_used": 190.0 * mib, "memory_limit": 1024.0 * mib, "is_subject": true},
		},
	}
	assert.Equal(t, oomCauseNodeMemory, oomCause(d))
}

// The kernel names a process, not a container. On a pod with two limited
// containers it cannot say whose limit to compare with, so it is not used.
func TestKernelReadingIsIgnoredOnAMultiContainerPod(t *testing.T) {
	kill, _ := parseKernelOOMMessage(workflowServerKill)
	_, _, ok := kernelKillAgainstLimit(&noisyNeighbourData{
		KernelKill: kill,
		Neighbours: []map[string]any{
			{"name": "app", "memory_limit": 2048.0 * mib, "is_subject": true},
			{"name": "proxy", "memory_limit": 500.0 * mib, "is_subject": true},
		},
	})
	assert.False(t, ok)
}

// Two containers with no name recorded must not be counted as one.
func TestKernelReadingIsIgnoredWhenAContainerHasNoName(t *testing.T) {
	kill, _ := parseKernelOOMMessage(workflowServerKill)
	_, _, ok := kernelKillAgainstLimit(&noisyNeighbourData{
		KernelKill: kill,
		Neighbours: []map[string]any{
			{"memory_limit": 2048.0 * mib, "is_subject": true},
			{"memory_limit": 500.0 * mib, "is_subject": true},
		},
	})
	assert.False(t, ok)
}

// The line dev's kernel kept for testing-ticket/oom-demo (stress --vm-bytes 200M
// under a 64Mi limit) after 1,069 kills on one node folded into a single event.
const oomDemoFoldedKill = "(combined from similar events): Memory cgroup out of memory: Killed process 1589934 (stress) total-vm:205584kB, anon-rss:64768kB, file-rss:0kB, shmem-rss:0kB, UID:0 pgtables:164kB oom_score_adj:998"

// The kill of victoria-metrics on another node: 10 GiB held, nothing like a 64Mi pod.
const victoriaKill = "Memory cgroup out of memory: Killed process 2155204 (victoria-metric) total-vm:69884072kB, anon-rss:10436884kB, file-rss:6940kB, shmem-rss:0kB, UID:0 pgtables:30584kB oom_score_adj:454"

func TestParseKernelOOMMessageReadsAFoldedEvent(t *testing.T) {
	kill, ok := parseKernelOOMMessage(oomDemoFoldedKill)
	require.True(t, ok)
	assert.True(t, kill.Combined)
	assert.Equal(t, "stress", kill.Process)
	assert.Equal(t, float64(64768)*1024, kill.RSS)

	plain, ok := parseKernelOOMMessage(workflowServerKill)
	require.True(t, ok)
	assert.False(t, plain.Combined)

	_, ok = parseKernelOOMMessage(combinedEventPrefix + "Out of memory: Killed process 4242 (java) total-vm:1kB, anon-rss:900kB, file-rss:0kB, shmem-rss:0kB")
	assert.False(t, ok, "a folded system-wide OOM is still a system-wide OOM")
}

func TestMatchKernelOOMKillTakesTheFoldedEvent(t *testing.T) {
	at := time.Date(2026, 11, 13, 3, 16, 25, 0, time.UTC)
	kill := matchKernelOOMKill([]any{nodeOOMEvent("node-a", "2026-11-13T03:16:23Z", oomDemoFoldedKill)}, "node-a", at)
	require.NotNil(t, kill)
	assert.True(t, kill.Combined)

	// The fold's message is the node's latest kill. Two minutes off, it is a later
	// kill, not this one, though a plain line that far off would still be read.
	assert.Nil(t, matchKernelOOMKill([]any{nodeOOMEvent("node-a", "2026-11-13T03:18:30Z", oomDemoFoldedKill)}, "node-a", at))
	assert.NotNil(t, matchKernelOOMKill([]any{nodeOOMEvent("node-a", "2026-11-13T03:18:30Z", workflowServerKill)}, "node-a", at))
}

// A folded line is the node's latest kill. With another pod killed on the node in
// the window it may be theirs, so it is dropped; a plain line was matched to this
// kill already and is kept.
func TestUsableKernelKill(t *testing.T) {
	folded, _ := parseKernelOOMMessage(oomDemoFoldedKill)
	plain, _ := parseKernelOOMMessage(workflowServerKill)
	other := []coKilledPod{{Namespace: "ns", PodName: "other"}}

	assert.Same(t, folded, usableKernelKill(folded, nil))
	assert.Nil(t, usableKernelKill(folded, other))
	assert.Same(t, plain, usableKernelKill(plain, other))
	assert.Nil(t, usableKernelKill(nil, nil))
}

// oom-demo lives six seconds, so the metrics never record it: no subject row, no
// limit. The pod spec has the limit, and the kernel's reading against it settles
// the verdict that was "undetermined" 42 times in three days on dev.
func TestKernelReadingAgainstThePodSpecLimit(t *testing.T) {
	folded, _ := parseKernelOOMMessage(oomDemoFoldedKill)
	d := &noisyNeighbourData{
		NodeUsed:         4 * 1024 * mib,
		NodeAllocatable:  12 * 1024 * mib,
		MemoryMeasured:   true,
		KernelKill:       folded,
		SpecMemoryLimits: map[string]float64{"oom-demo": 64 * mib},
	}
	row, pct, ok := kernelKillAgainstLimit(d)
	require.True(t, ok)
	assert.Equal(t, "oom-demo", row["name"])
	assert.InDelta(t, 98.8, pct, 0.1)
	assert.Equal(t, oomCauseOwnLimit, oomCause(d))

	d.OOMCause = oomCause(d)
	insights := noisyNeighboursInsights(d)
	require.NotEmpty(t, insights)
	assert.Contains(t, insights[0].Message, `the kernel killed process "stress" holding 63.2 MiB of container oom-demo's 64.0 MiB limit (99%)`)

	d.SpecMemoryLimits = map[string]float64{"app": 64 * mib, "sidecar": 32 * mib}
	_, _, ok = kernelKillAgainstLimit(d)
	assert.False(t, ok, "two limited containers: the kernel names a process, not a container")
}

// A metrics row with a limit wins over the spec: it is what the card shows.
func TestKernelReadingPrefersTheMetricsLimit(t *testing.T) {
	plain, _ := parseKernelOOMMessage(workflowServerKill)
	_, pct, ok := kernelKillAgainstLimit(&noisyNeighbourData{
		KernelKill:       plain,
		SpecMemoryLimits: map[string]float64{"workflow-server": 2048 * mib},
		Neighbours: []map[string]any{
			{"name": "workflow-server", "memory_limit": 500.0 * mib, "is_subject": true},
		},
	})
	require.True(t, ok)
	assert.InDelta(t, 100.9, pct, 0.1)
}

// A memory-cgroup kill cannot hold far more than its own cgroup's limit. Read
// against a 64Mi pod, victoria-metrics' 10 GiB kill is another pod's kill, not
// proof that this one hit its limit.
func TestKernelReadingFarAboveTheLimitIsAnotherPodsKill(t *testing.T) {
	victoria, _ := parseKernelOOMMessage(victoriaKill)
	d := &noisyNeighbourData{
		KernelKill:       victoria,
		SpecMemoryLimits: map[string]float64{"oom-demo": 64 * mib},
	}
	_, _, ok := kernelKillAgainstLimit(d)
	assert.False(t, ok)
	assert.Equal(t, oomCauseUndetermined, oomCause(d))
}

func TestParsePodMemoryLimits(t *testing.T) {
	other := map[string]any{
		"metadata": map[string]any{"name": "oom-demo-56c99d9d4f-zzzzz"},
		"spec":     map[string]any{"containers": []any{map[string]any{"name": "oom-demo", "resources": map[string]any{"limits": map[string]any{"memory": "1Gi"}}}}},
	}
	pod := []any{other, map[string]any{
		"metadata": map[string]any{"name": "oom-demo-56c99d9d4f-4tlrj"},
		"spec": map[string]any{
			"init_containers": []any{map[string]any{"name": "init", "resources": map[string]any{"limits": map[string]any{"memory": "1Gi"}}}},
			"containers": []any{
				map[string]any{"name": "oom-demo", "resources": map[string]any{"limits": map[string]any{"cpu": "100m", "memory": "64Mi"}}},
				map[string]any{"name": "no-limit", "resources": map[string]any{"requests": map[string]any{"memory": "32Mi"}}},
				map[string]any{"name": "bytes", "resources": map[string]any{"limits": map[string]any{"memory": "500M"}}},
			},
		},
	}}
	assert.Equal(t, map[string]float64{"oom-demo": 64 * mib, "bytes": 500e6}, parsePodMemoryLimits(pod, "oom-demo-56c99d9d4f-4tlrj"),
		"the named pod, not its sibling replica")
	assert.Nil(t, parsePodMemoryLimits(pod, "gone-pod"), "a pod already replaced: nothing to read")
	assert.Nil(t, parsePodMemoryLimits([]any{}, "p"))
	assert.Nil(t, parsePodMemoryLimits("not a list", "p"))
}
