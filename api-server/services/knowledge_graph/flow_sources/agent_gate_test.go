package flow_sources

import (
	"os"
	"strings"
	"testing"
)

// Which account lookup each flow source is allowed to use.
//
// The two lookups differ only in whether they require agent.status = 'CONNECTED'.
// That distinction is not a detail: gating a source on the agent when its data
// does not come from the agent blanks every edge it owns for as long as the
// agent is down, and the source returns before querying its backend, so nothing
// says why. The graph keeps serving the edges it built before the disconnect.
//
// A source belongs on the agent-gated lookup only when the agent IS its data
// path. Adding one here is a decision about where the data comes from, so it
// should be made deliberately rather than by copying the line above it.
var flowSourceAccountLookup = map[string]struct {
	file        string
	wantLookup  string
	otherLookup string
	why         string
}{
	"ebpf": {
		file:        "ebpf_flow_source.go",
		wantLookup:  "core.GetK8sAccountsForTenant(",
		otherLookup: "core.GetActiveK8sAccountsForTenant(",
		why:         "eBPF flows arrive through the relay/agent; with no agent there is nothing to read",
	},
	"traces": {
		file:        "traces_flow_source.go",
		wantLookup:  "core.GetActiveK8sAccountsForTenant(",
		otherLookup: "core.GetK8sAccountsForTenant(",
		why:         "traces come from the customer's trace provider, and services match by name, so declared nodes resolve too",
	},
	"elastic-apm": {
		file:        "elastic_apm_flow_source.go",
		wantLookup:  "core.GetActiveK8sAccountsForTenant",
		otherLookup: "core.GetK8sAccountsForTenant(",
		why:         "Elastic APM dependencies come from the customer's Elasticsearch, not the agent",
	},
}

func TestFlowSourcesUseTheRightAccountLookup(t *testing.T) {
	for name, want := range flowSourceAccountLookup {
		src, err := os.ReadFile(want.file)
		if err != nil {
			t.Fatalf("%s: read %s: %v", name, want.file, err)
		}
		// Comments name both lookups when they explain the choice, so judge the
		// code: strip // lines before matching.
		var code strings.Builder
		for _, line := range strings.Split(string(src), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			code.WriteString(line)
			code.WriteString("\n")
		}
		body := code.String()

		if !strings.Contains(body, want.wantLookup) {
			t.Errorf("%s (%s) no longer calls %s.\nIt must, because: %s",
				name, want.file, want.wantLookup, want.why)
		}
		if strings.Contains(body, want.otherLookup) {
			t.Errorf("%s (%s) calls %s.\nIt must not, because: %s",
				name, want.file, want.otherLookup, want.why)
		}
	}
}
