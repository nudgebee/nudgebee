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
