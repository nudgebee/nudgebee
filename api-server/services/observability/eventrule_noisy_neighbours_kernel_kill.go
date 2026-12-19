package observability

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"nudgebee/services/eventrule/playbooks"

	"k8s.io/apimachinery/pkg/api/resource"
)

// The kernel reports how much memory the killed process held at the moment it was
// killed. The card's own reading is the last metrics scrape before the kill, which
// misses whatever was allocated after it: on the case this was written for, the
// scrape read the pod at 449 MiB of its 500Mi limit (89.8%) while the kernel killed
// it holding 498 MiB, so the verdict stayed "undetermined" for a pod that had
// plainly hit its own limit.
//
// The kernel line is used only as a reading of how much the process held, never for
// its wording: "Memory cgroup out of memory" is also what the kernel prints when the
// whole node's pod cgroup runs out, so the words alone cannot say whose limit it was.

// kernelKillWindow is how far from the pod's kill a node OOM event may be and still
// be taken as that kill.
const kernelKillWindow = 3 * time.Minute

// kernelKillMaxPct is the most a memory-cgroup kill can hold of the cgroup's own
// limit, with room for file pages charged elsewhere. A reading far above the
// subject's limit is not the subject's kill: on a node with a 10 GiB pod and a
// 64 MiB pod, the 10 GiB pod's kill read against the 64 MiB limit is 16000%.
const kernelKillMaxPct = 110

// combinedEventPrefix is how Kubernetes rewrites an event's message once the same
// source has reported the same reason about the same object many times in a short
// window: the node's OOMKilling events fold into one object, and the message is the
// latest kill's line behind this prefix. A node with a crash-looping pod is in that
// state for as long as the pod keeps dying.
const combinedEventPrefix = "(combined from similar events): "

// kernelFoldedKillWindow is how close a folded event's latest kill must be to this
// pod's kill to be read as it. The fold's message moves to every newer kill on the
// node, so the full kernelKillWindow would let a kill a minute or two later, whose
// pod the events table has not caught up with, stand in for this one.
const kernelFoldedKillWindow = time.Minute

type kernelOOMKill struct {
	Process string
	// RSS is the killed process's resident memory in bytes: anon + file + shmem,
	// which is what the memory cgroup charges.
	RSS float64
	At  time.Time
	// Combined is set when the line came from a folded event (combinedEventPrefix).
	// It is then the node's latest kill, which is this pod's only when no other pod
	// was killed on the node in the window — see usableKernelKill.
	Combined bool
}

// Indirected so a test can drive the card without a relay behind it.
var lookupKernelOOMKill = fetchKernelOOMKill

// fetchKernelOOMKill reads the node's OOMKilling events and returns the one kill
// that matches this event's moment. Node events are recorded in the "default"
// namespace.
func fetchKernelOOMKill(ctx playbooks.PlaybookActionContext, nodeName string, at time.Time) (*kernelOOMKill, error) {
	data, err := playbooks.GetResourceViaRelay(ctx, map[string]any{
		"resource_type":  "events",
		"group":          "",
		"version":        "v1",
		"namespace":      []string{"default"},
		"all_namespaces": false,
		"name":           []string{},
	})
	if err != nil {
		return nil, err
	}
	return matchKernelOOMKill(data, nodeName, at), nil
}

// matchKernelOOMKill returns the memory-cgroup kill on nodeName within
// kernelKillWindow of at, and nil unless there is exactly one. With two kills on
// the node in that window there is no telling which process was this pod's, and
// borrowing another pod's reading would be worse than having none.
func matchKernelOOMKill(data any, nodeName string, at time.Time) *kernelOOMKill {
	items, ok := data.([]any)
	if !ok || nodeName == "" || at.IsZero() {
		return nil
	}
	var found *kernelOOMKill
	count := 0
	for _, item := range items {
		ev, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if reason, _ := ev["reason"].(string); reason != "OOMKilling" {
			continue
		}
		io, _ := ev["involved_object"].(map[string]any)
		if io == nil {
			io, _ = ev["involvedObject"].(map[string]any)
		}
		if io == nil {
			continue
		}
		if kind, _ := io["kind"].(string); !strings.EqualFold(kind, "Node") {
			continue
		}
		if name, _ := io["name"].(string); name != nodeName {
			continue
		}
		when := kubeEventTime(ev)
		if when.IsZero() || when.Sub(at) > kernelKillWindow || at.Sub(when) > kernelKillWindow {
			continue
		}
		// Every kill in the window counts towards "exactly one", including the ones
		// that cannot be read (a system-wide OOM): otherwise the one readable line
		// could be another pod's, and this pod's own kill the one that was skipped.
		count++
		message, _ := ev["message"].(string)
		if kill, ok := parseKernelOOMMessage(message); ok {
			if kill.Combined && (when.Sub(at) > kernelFoldedKillWindow || at.Sub(when) > kernelFoldedKillWindow) {
				continue
			}
			kill.At = when
			found = kill
		}
	}
	if count != 1 {
		return nil
	}
	return found
}

var (
	kernelOOMProcess = regexp.MustCompile(`Killed process \d+ \(([^)]*)\)`)
	kernelOOMRSS     = regexp.MustCompile(`(anon|file|shmem)-rss:(\d+)kB`)
)

// parseKernelOOMMessage reads a memory-cgroup kill line, e.g.
//
//	Memory cgroup out of memory: Killed process 4137562 (server) total-vm:1896212kB,
//	anon-rss:509856kB, file-rss:6400kB, shmem-rss:0kB, UID:1000 ...
//
// A system-wide "Out of memory" kill is refused: the node ran out, and a reading of
// the process against its own limit would be the wrong question. A folded event's
// line (combinedEventPrefix) is read and marked Combined.
func parseKernelOOMMessage(message string) (*kernelOOMKill, bool) {
	combined := strings.HasPrefix(message, combinedEventPrefix)
	message = strings.TrimPrefix(message, combinedEventPrefix)
	if !strings.HasPrefix(message, "Memory cgroup out of memory") {
		return nil, false
	}
	matches := kernelOOMRSS.FindAllStringSubmatch(message, -1)
	if len(matches) == 0 {
		return nil, false
	}
	var rssKB float64
	for _, m := range matches {
		v, err := strconv.ParseFloat(m[2], 64)
		if err != nil {
			return nil, false
		}
		rssKB += v
	}
	kill := &kernelOOMKill{RSS: rssKB * 1024, Combined: combined}
	if p := kernelOOMProcess.FindStringSubmatch(message); p != nil {
		kill.Process = p[1]
	}
	return kill, true
}

func kubeEventTime(ev map[string]any) time.Time {
	for _, key := range []string{"last_timestamp", "lastTimestamp", "event_time", "eventTime"} {
		if s, _ := ev[key].(string); s != "" {
			if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
				return t
			}
		}
	}
	return time.Time{}
}

// usableKernelKill drops a folded event's reading when another pod was OOM-killed
// on the node in the window: the folded line is the node's latest kill, and with
// a second victim it may be theirs. A plain line was already matched to this kill
// by matchKernelOOMKill.
func usableKernelKill(kill *kernelOOMKill, coKilled []coKilledPod) *kernelOOMKill {
	if kill != nil && kill.Combined && len(coKilled) > 0 {
		return nil
	}
	return kill
}

// kernelKillAgainstLimit is the kernel's reading of the killed process as a
// percentage of the subject's memory limit. ok is false unless the subject has
// exactly one container with a limit recorded: the kernel names a process, not a
// container, so on a pod with a sidecar it cannot say whose limit to compare with.
// The limit comes from the metrics and, when they recorded none for the subject (a
// pod that died between two scrapes), from its pod spec. A reading above
// kernelKillMaxPct is another pod's kill and is not ok.
func kernelKillAgainstLimit(d *noisyNeighbourData) (row map[string]any, pct float64, ok bool) {
	if d.KernelKill == nil || d.KernelKill.RSS <= 0 {
		return nil, 0, false
	}
	rows, named := subjectLimitRows(d)
	if !named {
		return nil, 0, false
	}
	if len(rows) == 0 {
		for name, limit := range d.SpecMemoryLimits {
			if limit > 0 {
				rows = append(rows, map[string]any{"name": name, "memory_limit": limit})
			}
		}
	}
	if len(rows) != 1 {
		return nil, 0, false
	}
	limit, _ := rows[0]["memory_limit"].(float64)
	pct = d.KernelKill.RSS / limit * 100
	if pct > kernelKillMaxPct {
		return nil, 0, false
	}
	return rows[0], pct, true
}

// subjectLimitRows is one metrics row per subject container with a memory limit.
// named is false when a row has no container name: it cannot be told apart from
// another, so the caller gives up rather than count two containers as one.
func subjectLimitRows(d *noisyNeighbourData) (rows []map[string]any, named bool) {
	seen := map[string]bool{}
	for _, r := range d.Neighbours {
		if r["is_subject"] != true {
			continue
		}
		limit, _ := r["memory_limit"].(float64)
		if limit <= 0 {
			continue
		}
		name, _ := r["name"].(string)
		if name == "" {
			return nil, false
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		rows = append(rows, r)
	}
	return rows, true
}

// Indirected so a test can drive the card without a relay behind it.
var lookupPodMemoryLimits = fetchPodMemoryLimits

// fetchPodMemoryLimits reads the subject pod's spec for its containers' memory
// limits, in bytes by container name. Only asked for when the metrics recorded no
// limit for the subject, so a pod that lives seconds is still compared with it.
func fetchPodMemoryLimits(ctx playbooks.PlaybookActionContext, namespace, pod string) (map[string]float64, error) {
	if namespace == "" || pod == "" {
		return nil, nil
	}
	data, err := playbooks.GetResourceViaRelay(ctx, map[string]any{
		"resource_type":  "pods",
		"group":          "",
		"version":        "v1",
		"namespace":      []string{namespace},
		"all_namespaces": false,
		"name":           []string{pod},
	})
	if err != nil {
		return nil, err
	}
	return parsePodMemoryLimits(data, pod), nil
}

// parsePodMemoryLimits takes the named pod's containers' resources.limits.memory
// from a get_resource pod list. Init containers are left out: they are done before
// the pod's containers run, and are not what the kernel killed.
func parsePodMemoryLimits(data any, pod string) map[string]float64 {
	list, _ := data.([]any)
	var obj map[string]any
	for _, item := range list {
		o, _ := item.(map[string]any)
		meta, _ := o["metadata"].(map[string]any)
		if name, _ := meta["name"].(string); name == pod {
			obj = o
			break
		}
	}
	if obj == nil {
		return nil
	}
	spec, _ := obj["spec"].(map[string]any)
	containers, _ := spec["containers"].([]any)
	out := map[string]float64{}
	for _, c := range containers {
		cm, _ := c.(map[string]any)
		name, _ := cm["name"].(string)
		res, _ := cm["resources"].(map[string]any)
		limits, _ := res["limits"].(map[string]any)
		raw, present := limits["memory"]
		if name == "" || !present || raw == nil {
			continue
		}
		q, err := resource.ParseQuantity(fmt.Sprint(raw))
		if err != nil {
			continue
		}
		out[name] = q.AsApproximateFloat64()
	}
	return out
}
