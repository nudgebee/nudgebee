package observability

import (
	"fmt"
	"sort"
	"strings"

	"nudgebee/services/integrations/site24x7client"
)

// s247Identity is what Nudgebee knows about a machine: its IP, hostname and name.
type s247Identity struct {
	IP       string
	Hostname string
	Name     string
}

// s247Match is the outcome of matching a machine to a Site24x7 server monitor.
type s247Match struct {
	Monitor site24x7client.Monitor
	Found   bool
	// Reason says why nothing matched, for a note.
	Reason string
}

// s247MatchMonitor finds the one server monitor a machine is. Identifiers are tried
// strongest first: the IP against ipaddress, the hostname against hostname, then
// the hostname or name against display_name (case-insensitive, short names
// equal). An identifier that matches several monitors moves on to the next; only
// when none leaves exactly one is there no match. Another machine's numbers are
// worse than none (as resolveOrionNode).
//
// The VM keys, the VM status check and the metric source's ip/host matchers all
// go through here, so the VM page and Nubi cannot disagree about a machine.
func s247MatchMonitor(monitors []site24x7client.Monitor, id s247Identity) s247Match {
	servers := make([]site24x7client.Monitor, 0, len(monitors))
	for _, m := range monitors {
		if m.Type == site24x7client.MonitorTypeServer {
			servers = append(servers, m)
		}
	}
	type probe struct {
		value string
		match func(site24x7client.Monitor, string) bool
	}
	ip := strings.TrimSpace(id.IP)
	host := strings.TrimSpace(id.Hostname)
	name := strings.TrimSpace(id.Name)
	probes := []probe{
		{ip, func(m site24x7client.Monitor, v string) bool { return m.IP != "" && m.IP == v }},
		{host, func(m site24x7client.Monitor, v string) bool { return s247SameHost(m.Hostname, v) }},
		{host, s247SameDisplayName},
		{name, func(m site24x7client.Monitor, v string) bool { return s247SameHost(m.Hostname, v) }},
		{name, s247SameDisplayName},
	}
	var ambiguous []string
	for _, p := range probes {
		if p.value == "" {
			continue
		}
		var hits []site24x7client.Monitor
		for _, m := range servers {
			if p.match(m, p.value) {
				hits = append(hits, m)
			}
		}
		switch len(hits) {
		case 1:
			return s247Match{Monitor: hits[0], Found: true}
		case 0:
		default:
			for _, h := range hits {
				ambiguous = append(ambiguous, h.ID)
			}
		}
	}
	if len(ambiguous) > 0 {
		return s247Match{Reason: fmt.Sprintf("more than one Site24x7 server monitor matches this VM (monitor ids %s); its identifiers are not unique in Site24x7", strings.Join(s247Unique(ambiguous), ", "))}
	}
	tried := s247Tried(id)
	if tried == "" {
		return s247Match{Reason: "this VM carries no IP address or hostname to look up in Site24x7"}
	}
	return s247Match{Reason: "no Site24x7 server monitor matches " + tried}
}

// s247SameHost compares hostnames case-insensitively; a short name equals the
// fully qualified one it starts.
func s247SameHost(a, b string) bool {
	a, b = strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b))
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	short := func(s string) string {
		if i := strings.IndexByte(s, '.'); i > 0 {
			return s[:i]
		}
		return s
	}
	// Only one side may carry a domain: web01.a.example is not web01.b.example.
	if strings.Contains(a, ".") && strings.Contains(b, ".") {
		return false
	}
	return short(a) == short(b)
}

// s247SameDisplayName compares against a monitor's display name, which carries no
// domain: a fully qualified value whose domain differs from the monitor's own
// hostname is another machine.
func s247SameDisplayName(m site24x7client.Monitor, v string) bool {
	if !s247SameHost(m.Name, v) {
		return false
	}
	h, val := strings.ToLower(strings.TrimSpace(m.Hostname)), strings.ToLower(strings.TrimSpace(v))
	if strings.Contains(h, ".") && strings.Contains(val, ".") && h != val {
		return false
	}
	return true
}

func s247Unique(ids []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func s247Tried(id s247Identity) string {
	var parts []string
	if v := strings.TrimSpace(id.IP); v != "" {
		parts = append(parts, "IP "+v)
	}
	if v := strings.TrimSpace(id.Hostname); v != "" {
		parts = append(parts, "hostname "+v)
	}
	if v := strings.TrimSpace(id.Name); v != "" && !strings.EqualFold(v, strings.TrimSpace(id.Hostname)) {
		parts = append(parts, "name "+v)
	}
	return strings.Join(parts, " / ")
}
