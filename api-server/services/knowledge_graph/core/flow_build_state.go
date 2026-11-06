package core

import "sync"

// FlowBuildState is created once per buildFlowRelationships call and handed to
// every flow source of that build, so sources that share a resource (the Azure
// data-plane sources share one time budget, #43473) can coordinate without
// package-level state. Sources that don't need it ignore it.
type FlowBuildState struct {
	// Participating names the flow sources that run in this build: requested,
	// registered and enabled — the loop's own predicate, computed before it.
	// A source that later returns an error still counts.
	Participating map[string]bool

	mu     sync.Mutex
	shared map[string]any
}

// NewFlowBuildState returns a state for one build.
func NewFlowBuildState(participating []string) *FlowBuildState {
	p := make(map[string]bool, len(participating))
	for _, name := range participating {
		p[name] = true
	}
	return &FlowBuildState{Participating: p, shared: make(map[string]any)}
}

// Shared returns the value stored under key, creating it with create on first
// use. The value lives for this build only.
func (b *FlowBuildState) Shared(key string, create func() any) any {
	b.mu.Lock()
	defer b.mu.Unlock()
	if v, ok := b.shared[key]; ok {
		return v
	}
	v := create()
	b.shared[key] = v
	return v
}
