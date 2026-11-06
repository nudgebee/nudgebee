package observability

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"nudgebee/services/eventrule/playbooks"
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

type kernelOOMKill struct {
	Process string
	// RSS is the killed process's resident memory in bytes: anon + file + shmem,
	// which is what the memory cgroup charges.
	RSS float64
	At  time.Time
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
		// that cannot be read (a system-wide OOM, a "combined from similar events"
		// rewrite): otherwise the one readable line could be another pod's, and this
		// pod's own kill the one that was skipped.
		count++
		message, _ := ev["message"].(string)
		if kill, ok := parseKernelOOMMessage(message); ok {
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
// the process against its own limit would be the wrong question.
func parseKernelOOMMessage(message string) (*kernelOOMKill, bool) {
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
	kill := &kernelOOMKill{RSS: rssKB * 1024}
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

// kernelKillAgainstLimit is the kernel's reading of the killed process as a
// percentage of the subject's memory limit. ok is false unless the subject has
// exactly one container with a limit recorded: the kernel names a process, not a
// container, so on a pod with a sidecar it cannot say whose limit to compare with.
func kernelKillAgainstLimit(d *noisyNeighbourData) (row map[string]any, pct float64, ok bool) {
	if d.KernelKill == nil || d.KernelKill.RSS <= 0 {
		return nil, 0, false
	}
	seen := map[string]bool{}
	for _, r := range d.Neighbours {
		if r["is_subject"] != true {
			continue
		}
		limit, _ := r["memory_limit"].(float64)
		if limit <= 0 {
			continue
		}
		// A row with no container name cannot be told apart from another: give up
		// rather than count two containers as one.
		name, _ := r["name"].(string)
		if name == "" {
			return nil, 0, false
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		row, pct = r, d.KernelKill.RSS/limit*100
	}
	if len(seen) != 1 {
		return nil, 0, false
	}
	return row, pct, true
}
