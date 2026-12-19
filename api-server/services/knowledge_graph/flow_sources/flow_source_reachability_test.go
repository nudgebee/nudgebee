package flow_sources

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"testing"

	"nudgebee/services/knowledge_graph/core"
)

// A tenant that saved a Coverage selection runs only the sources it ticked plus
// the always-on ones, so a registered source in neither list never runs for it
// (#43285: azure-cosmos-dataplane was in neither). Every registered source must
// be exactly one of: a Coverage checkbox, or always-on.
func TestEveryFlowSourceIsReachableFromASavedSelection(t *testing.T) {
	toggleable := nameSet(core.ToggleableFlowSources())
	alwaysOn := nameSet(core.AlwaysOnFlowSources())
	switchable := nameSet(core.SwitchableFlowSourceNames())
	registered := ListRegisteredFlowSources()
	if len(registered) == 0 {
		t.Fatal("no flow sources registered")
	}
	for _, name := range registered {
		n := 0
		for _, in := range []bool{toggleable[name], alwaysOn[name], switchable[name]} {
			if in {
				n++
			}
		}
		switch {
		case n > 1:
			t.Errorf("%q is in more than one of: Coverage checkbox, always-on, per-tenant flow-log switch", name)
		case n == 0:
			t.Errorf("%q is neither a Coverage checkbox (core toggleableFlowSources), always-on "+
				"(core alwaysOnFlowSources) nor a flow-log switch (core switchableFlowSources): "+
				"a saved Coverage selection would never run it", name)
		}
	}
	for name := range switchable {
		if !listHas(registered, name) {
			t.Errorf("flow-log switch %q is not a registered flow source", name)
		}
	}
	for name := range toggleable {
		if !listHas(registered, name) {
			t.Errorf("Coverage checkbox %q is not a registered flow source", name)
		}
	}
	for name := range alwaysOn {
		if !listHas(registered, name) {
			t.Errorf("always-on %q is not a registered flow source", name)
		}
	}
}

// The checkbox list exists three times: the backend universe a save is diffed
// against, the Coverage tab, and the e2e helper. They must name the same sources.
func TestCoverageCheckboxListsMatchBackend(t *testing.T) {
	want := sortedNames(core.ToggleableFlowSources())
	repoRoot := filepath.Join("..", "..", "..", "..")
	for _, tc := range []struct {
		file string
		list *regexp.Regexp // the array literal
		id   *regexp.Regexp // one id inside it
	}{
		{
			file: filepath.Join(repoRoot, "app", "src", "components", "knowledge-graph", "KGCoverageTab.jsx"),
			list: regexp.MustCompile(`(?s)const FLOW_SOURCES = \[(.*?)\];`),
			id:   regexp.MustCompile(`id:\s*["']([^"']+)["']`),
		},
		{
			file: filepath.Join(repoRoot, "app-e2e-tests", "tests", "nubi", "kg-coverage", "kgCoverageHelper.ts"),
			list: regexp.MustCompile(`(?s)TOGGLEABLE_FLOW_SOURCE_IDS = \[(.*?)\];`),
			id:   regexp.MustCompile(`["']([^"']+)["']`),
		},
	} {
		src, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatalf("read %s: %v", tc.file, err)
		}
		block := tc.list.FindSubmatch(src)
		if block == nil {
			t.Fatalf("%s: checkbox list not found", tc.file)
		}
		var got []string
		for _, m := range tc.id.FindAllSubmatch(block[1], -1) {
			got = append(got, string(m[1]))
		}
		got = sortedNames(got)
		if !sameNames(got, want) {
			t.Errorf("%s lists %v, backend toggleableFlowSources is %v", tc.file, got, want)
		}
	}
}

// The Coverage tab's "Network flow logs" checkboxes must name exactly the
// backend's per-tenant flow-log switches.
func TestFlowLogCheckboxListMatchesBackend(t *testing.T) {
	file := filepath.Join("..", "..", "..", "..", "app", "src", "components", "knowledge-graph", "KGCoverageTab.jsx")
	src, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	block := regexp.MustCompile(`(?s)const FLOW_LOG_SOURCES = \[(.*?)\];`).FindSubmatch(src)
	if block == nil {
		t.Fatalf("%s: FLOW_LOG_SOURCES not found", file)
	}
	var got []string
	for _, m := range regexp.MustCompile(`id:\s*["']([^"']+)["']`).FindAllSubmatch(block[1], -1) {
		got = append(got, string(m[1]))
	}
	if want := sortedNames(core.SwitchableFlowSourceNames()); !sameNames(sortedNames(got), want) {
		t.Errorf("%s FLOW_LOG_SOURCES lists %v, backend switchableFlowSources is %v", file, got, want)
	}
}

func nameSet(list []string) map[string]bool {
	out := make(map[string]bool, len(list))
	for _, v := range list {
		out[v] = true
	}
	return out
}

func listHas(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func sortedNames(list []string) []string {
	out := append([]string(nil), list...)
	sort.Strings(out)
	return out
}

func sameNames(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
