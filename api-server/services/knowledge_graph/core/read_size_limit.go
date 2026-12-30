package core

import (
	"errors"

	"nudgebee/services/config"
)

// ErrNodeLimitExceeded marks a graph read that matched more nodes than the
// caller's limit. The read stops as soon as it has seen one node past the
// limit, so neither the rest of the nodes nor any edge is loaded (#44642).
//
// A read is never cut to fit: half a graph drawn or downloaded as if it were
// the whole selection is worse than a refusal that says to narrow it.
var ErrNodeLimitExceeded = errors.New("knowledge graph read exceeds node limit")

// defaultReadMaxNodes is used when kg_read_max_nodes is unset or non-positive.
// Keep in step with the viper default in config/config.go.
//
// Calibration: test/KG_SCALING_BASELINE.md measured an unfiltered read at
// about 15.6 KB of heap per node (390 MB at 25k nodes, 1.57 GB at 100k), and
// build_size_guard.go measured a real build at 15.7 KB per node. 10k nodes is
// therefore roughly 160 MB of heap and a ~17 MB response — under the app
// gateway's 50 MiB upstream cap. The UI draws at most 1,500 nodes; the room
// above that is for its CSV download of a filtered selection.
const defaultReadMaxNodes = 10000

// ReadMaxNodes is the most nodes one kg_get_complete_graph answer may hold.
func ReadMaxNodes() int {
	if n := config.Config.KGReadMaxNodes; n > 0 {
		return n
	}
	return defaultReadMaxNodes
}

// hasInMemoryFilters reports whether any filter is matched in Go after the row is
// read (matchesFilters) rather than in SQL. Type filters are matched in both, and
// the two agree (matchesTypeFilter is nodeTypeFilterSQL's twin).
func (f *GraphFilters) hasInMemoryFilters() bool {
	return len(f.Labels) > 0 || len(f.LabelKeys) > 0 ||
		len(f.Attributes) > 0 || len(f.AttributeKeys) > 0 ||
		len(f.OntologyAttributes) > 0 || len(f.OntologyAttributeKeys) > 0
}
