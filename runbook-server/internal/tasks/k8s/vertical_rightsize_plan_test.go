package k8s

import (
	"encoding/json"
	"nudgebee/runbook/internal/model"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	mi64  = 67108864.0
	mi128 = 134217728.0
	mi320 = 335544320.0
)

func limitsConfig() map[string]any {
	return map[string]any{"trigger": map[string]any{"change_pct": 10.0, "max_change_pct": 100.0}}
}

func storedEntry(resource string, allocated, recommended any) map[string]any {
	return map[string]any{
		"resource":    resource,
		"allocated":   map[string]any{"request": allocated, "limit": nil},
		"recommended": map[string]any{"request": recommended, "limit": nil},
	}
}

func plannedParams(recommendation map[string]any) map[string]any {
	return map[string]any{"cpu": limitsConfig(), "memory": limitsConfig(), "recommendation": recommendation}
}

// Planning gives the reason execution gives, from stored numbers where execution
// reads the live workload's quantities.
func TestPlannedSkipReason_MatchesExecution(t *testing.T) {
	cpu, memory := storedEntry("cpu", 0.1, 0.1), storedEntry("memory", mi64, mi320)
	reason, skip := PlannedSkipReason(plannedParams(map[string]any{"server": []any{cpu, memory}}))
	require.True(t, skip)

	rules := &RightsizeRules{CPU: limitsConfig(), Memory: limitsConfig()}
	_, _, cpuErrs := rules.ApplyCPURules("server", cpu, map[string]any{"request": "100m"})
	_, _, memErrs := rules.ApplyMemoryRules("server", memory, map[string]any{"request": "64Mi"})
	assert.Equal(t, skipReason(append(cpuErrs, memErrs...)), reason)
	assert.Contains(t, reason, "[CPU Min Change]")
	assert.Contains(t, reason, "[Memory Max Change]")
}

func TestPlannedSkipReason(t *testing.T) {
	held := storedEntry("cpu", nil, 0.25)
	held["add_info"] = map[string]any{"held_by_hpa": true}
	noAllocated := storedEntry("memory", nil, mi128)
	delete(noAllocated, "allocated")

	tests := []struct {
		name     string
		params   map[string]any
		skip     bool
		contains string
	}{
		{
			name:   "one resource passes",
			params: plannedParams(map[string]any{"app": []any{storedEntry("cpu", 0.1, 0.1), storedEntry("memory", mi128, mi64)}}),
		},
		{
			name: "one container passes",
			params: plannedParams(map[string]any{
				"app":     []any{storedEntry("cpu", 0.1, 0.1), storedEntry("memory", mi64, mi64)},
				"sidecar": []any{storedEntry("cpu", 0.5, 0.25), storedEntry("memory", mi64, mi64)},
			}),
		},
		{
			name:     "every container refused",
			params:   plannedParams(map[string]any{"app": []any{storedEntry("cpu", 0.1, 0.1), storedEntry("memory", mi64, mi64)}, "sidecar": []any{storedEntry("cpu", 0.1, 0.5), storedEntry("memory", mi64, mi64)}}),
			skip:     true,
			contains: "[Container: sidecar] CPU change rejected",
		},
		{
			name:   "unset stored request can't be measured",
			params: plannedParams(map[string]any{"app": []any{storedEntry("cpu", nil, 0.25), storedEntry("memory", mi64, mi64)}}),
		},
		{
			name:   "zero stored request can't be measured",
			params: plannedParams(map[string]any{"app": []any{storedEntry("cpu", 0.0, 0.25), storedEntry("memory", mi64, mi64)}}),
		},
		{
			name:   "an unknown keeps the task even when the rest is refused",
			params: plannedParams(map[string]any{"app": []any{storedEntry("cpu", 0.1, 0.1), noAllocated}}),
		},
		{
			name:   "a resource with no entry is unknown",
			params: plannedParams(map[string]any{"app": []any{storedEntry("cpu", 0.1, 0.1)}}),
		},
		{
			name:     "a scan with no data has no target to apply",
			params:   plannedParams(map[string]any{"app": []any{storedEntry("cpu", 0.1, "?"), storedEntry("memory", mi64, mi320)}}),
			skip:     true,
			contains: "[CPU Min Change]",
		},
		{
			name:     "held by its HPA",
			params:   plannedParams(map[string]any{"app": []any{held, storedEntry("memory", mi64, mi64)}}),
			skip:     true,
			contains: "held by its HPA",
		},
		{
			name: "only the configured resource counts",
			params: map[string]any{
				"cpu":            limitsConfig(),
				"recommendation": map[string]any{"app": []any{storedEntry("cpu", 0.1, 0.1), storedEntry("memory", mi128, mi64)}},
			},
			skip:     true,
			contains: "[CPU Min Change]",
		},
		{
			name: "direction refuses the change",
			params: map[string]any{
				"cpu":            map[string]any{},
				"scale_up":       false,
				"recommendation": map[string]any{"app": []any{storedEntry("cpu", 0.1, 0.25)}},
			},
			skip:     true,
			contains: "does not match direction 'down'",
		},
		{
			name:   "no rule config to judge by",
			params: map[string]any{"cpu": true, "memory": true, "recommendation": map[string]any{"app": []any{storedEntry("cpu", 0.1, 0.1)}}},
		},
		{
			name:   "top-level recommendation names no container",
			params: plannedParams(map[string]any{"cpu": storedEntry("cpu", 0.1, 0.1)}),
		},
		{
			name:   "no recommendation",
			params: map[string]any{"cpu": limitsConfig()},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reason, skip := PlannedSkipReason(tt.params)
			assert.Equal(t, tt.skip, skip)
			if tt.skip {
				assert.Contains(t, reason, tt.contains)
			} else {
				assert.Empty(t, reason)
			}
		})
	}
}

// Planning sees the scan's values and execution the live ones, so a change can
// pass the first and be refused by the second.
func TestPlannedSkipReason_ExecutionHasTheFinalWord(t *testing.T) {
	cpu := storedEntry("cpu", 0.1, 0.2)
	_, skip := PlannedSkipReason(map[string]any{"cpu": limitsConfig(), "recommendation": map[string]any{"app": []any{cpu}}})
	require.False(t, skip)

	rules := &RightsizeRules{CPU: limitsConfig()}
	request, limit, errs := rules.ApplyCPURules("app", cpu, map[string]any{"request": "200m"})
	assert.Nil(t, request)
	assert.Nil(t, limit)
	assert.Contains(t, skipReason(errs), "[CPU Min Change]")
}

func TestRightsizeDirection(t *testing.T) {
	assert.Equal(t, "up", rightsizeDirection(map[string]any{"direction": "UP", "scale_up": false}))
	assert.Equal(t, "up", rightsizeDirection(map[string]any{"scale_up": true}))
	assert.Equal(t, "down", rightsizeDirection(map[string]any{"scale_up": false}))
	assert.Empty(t, rightsizeDirection(map[string]any{"scale_up": nil}))
}

func TestSkipReason(t *testing.T) {
	assert.Equal(t, "no changes calculated", skipReason(nil))
	assert.Equal(t, "a\n\nb", skipReason([]string{"a", "b"}))
}

func plannedFor(t *testing.T, params map[string]any, container, resource string) model.PlannedChange {
	t.Helper()
	for _, change := range PlannedChanges(params) {
		if change.Container == container && change.Resource == resource {
			return change
		}
	}
	require.Fail(t, "no planned change", "%s %s", container, resource)
	return model.PlannedChange{}
}

func entryWithLimit(resource string, allocatedRequest, allocatedLimit, recommendedRequest, recommendedLimit any) map[string]any {
	return map[string]any{
		"resource":    resource,
		"allocated":   map[string]any{"request": allocatedRequest, "limit": allocatedLimit},
		"recommended": map[string]any{"request": recommendedRequest, "limit": recommendedLimit},
	}
}

func side(outcome string, current any, value string) model.PlannedSide {
	s := model.PlannedSide{Outcome: outcome, Current: current}
	if value != "" {
		s.Value = &value
	}
	return s
}

func undecided(s model.PlannedSide) model.PlannedSide {
	s.Undecided = true
	return s
}

// The rows must be what execution patches: the same rule functions, reading the
// live workload's quantities, give the same values.
func TestPlannedChanges_MatchesExecution(t *testing.T) {
	config := map[string]any{"buffer_pct": 20.0, "trigger": map[string]any{"change_pct": 10.0, "max_change_pct": 100.0}}
	cpu, memory := storedEntry("cpu", 0.5, 0.25), storedEntry("memory", mi128, mi64)
	memory["add_info"] = map[string]any{"actual_recommended_request": mi64}
	params := map[string]any{"cpu": config, "memory": config, "recommendation": map[string]any{"server": []any{cpu, memory}}}

	rules := &RightsizeRules{CPU: config, Memory: config}
	cpuRequest, _, _ := rules.ApplyCPURules("server", cpu, map[string]any{"request": "500m"})
	memRequest, _, _ := rules.ApplyMemoryRules("server", memory, map[string]any{"request": "128Mi"})

	assert.Equal(t, side(model.PlannedOutcomeApply, 0.5, *cpuRequest), plannedFor(t, params, "server", "cpu").Request)
	assert.Equal(t, side(model.PlannedOutcomeApply, mi128, *memRequest), plannedFor(t, params, "server", "memory").Request)
}

func TestPlannedChanges_ShowsTheValueAfterTheRules(t *testing.T) {
	limits := limitsConfig()
	tests := []struct {
		name     string
		resource string
		config   map[string]any
		entry    map[string]any
		want     string
	}{
		{name: "buffer", resource: "cpu", config: map[string]any{"buffer_pct": 20.0, "trigger": limits["trigger"]}, entry: storedEntry("cpu", 0.5, 0.25), want: "300m"},
		{name: "no buffer", resource: "cpu", config: limits, entry: storedEntry("cpu", 0.5, 0.25), want: "250m"},
		{name: "cpu raised to the minimum", resource: "cpu", config: limits, entry: storedEntry("cpu", 0.5, 0.002), want: "10m"},
		{name: "memory raised to the minimum", resource: "memory", config: limits, entry: storedEntry("memory", mi128, mi64), want: "100Mi"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]any{tc.resource: tc.config, "recommendation": map[string]any{"app": []any{tc.entry}}}
			request := plannedFor(t, params, "app", tc.resource).Request
			require.NotNil(t, request.Value)
			assert.Equal(t, tc.want, *request.Value)
		})
	}
}

func TestPlannedChanges_RefusedResourceBesideOneThatApplies(t *testing.T) {
	params := plannedParams(map[string]any{"app": []any{storedEntry("cpu", 0.1, 0.1), storedEntry("memory", mi320, mi128)}})

	_, skip := PlannedSkipReason(params)
	assert.False(t, skip)

	cpu := plannedFor(t, params, "app", "cpu")
	assert.Equal(t, side(model.PlannedOutcomeSkip, 0.1, ""), cpu.Request)
	assert.Equal(t, "The recommended change (0.00%) is below the minimum threshold of 10.00%", cpu.Reason)

	memory := plannedFor(t, params, "app", "memory")
	assert.Equal(t, side(model.PlannedOutcomeApply, mi320, "128Mi"), memory.Request)
	assert.Empty(t, memory.Reason)
}

// A max threshold refuses the change, and a reason must say what really happened
// in values someone can read.
func TestPlannedChanges_MaxThresholdReasons(t *testing.T) {
	params := map[string]any{
		"cpu":    map[string]any{"max_cpu": "1"},
		"memory": map[string]any{"max_memory": "128Mi"},
		"recommendation": map[string]any{"app": []any{
			storedEntry("cpu", 0.5, 2.5),
			storedEntry("memory", mi64, mi320),
		}},
	}
	cpu, memory := plannedFor(t, params, "app", "cpu"), plannedFor(t, params, "app", "memory")
	assert.Equal(t, model.PlannedOutcomeSkip, cpu.Request.Outcome)
	assert.Equal(t, "Requested 2.50 cores is above the maximum allowed 1.00 cores. Request left unchanged.", cpu.Reason)
	assert.Equal(t, model.PlannedOutcomeSkip, memory.Request.Outcome)
	assert.Equal(t, "Requested 320Mi is above the maximum allowed 128Mi. Request left unchanged.", memory.Reason)
}

func TestPlannedChanges_DirectionRefusesOneSide(t *testing.T) {
	params := map[string]any{
		"direction": "up",
		"cpu":       map[string]any{},
		"memory":    map[string]any{},
		"recommendation": map[string]any{"app": []any{
			entryWithLimit("cpu", 0.1, 2.0, 0.2, 1.0),
			entryWithLimit("memory", mi128, mi64, mi64, mi128),
		}},
	}

	cpu := plannedFor(t, params, "app", "cpu")
	assert.Equal(t, side(model.PlannedOutcomeApply, 0.1, "200m"), cpu.Request)
	assert.Equal(t, side(model.PlannedOutcomeSkip, 2.0, ""), cpu.Limit)
	assert.Equal(t, "Change does not match direction 'up'", cpu.Reason)

	memory := plannedFor(t, params, "app", "memory")
	assert.Equal(t, side(model.PlannedOutcomeSkip, mi128, ""), memory.Request)
	assert.Equal(t, side(model.PlannedOutcomeApply, mi64, "128Mi"), memory.Limit)
	assert.Equal(t, "Change does not match direction 'up'", memory.Reason)
}

// What the stored data can't settle stays in the plan, with the value it would
// get if the live workload lets it through.
func TestPlannedChanges_UnknownStaysWithItsValue(t *testing.T) {
	config := map[string]any{"buffer_pct": 20.0, "trigger": limitsConfig()["trigger"]}
	params := map[string]any{"cpu": config, "memory": limitsConfig(), "recommendation": map[string]any{"app": []any{storedEntry("cpu", nil, 0.25), storedEntry("memory", mi64, mi64)}}}

	_, skip := PlannedSkipReason(params)
	assert.False(t, skip)

	cpu := plannedFor(t, params, "app", "cpu")
	assert.Equal(t, undecided(side(model.PlannedOutcomeApply, nil, "300m")), cpu.Request)
	assert.Equal(t, side(model.PlannedOutcomeUnchanged, nil, ""), cpu.Limit)
	assert.Empty(t, cpu.Reason)
}

func TestPlannedChanges_MissingEntryIsUnknownWithNoValue(t *testing.T) {
	params := plannedParams(map[string]any{"app": []any{storedEntry("cpu", 0.1, 0.1)}})

	memory := plannedFor(t, params, "app", "memory")
	assert.Equal(t, undecided(side(model.PlannedOutcomeApply, nil, "")), memory.Request)
	assert.Equal(t, undecided(side(model.PlannedOutcomeApply, nil, "")), memory.Limit)
}

func TestPlannedChanges_SettledWithNothingToApply(t *testing.T) {
	held := storedEntry("cpu", 0.5, 0.25)
	held["add_info"] = map[string]any{"held_by_hpa": true}

	tests := []struct {
		name   string
		entry  map[string]any
		reason string
	}{
		{name: "a scan with no data", entry: storedEntry("cpu", 0.5, "?"), reason: "No recommended value"},
		{name: "held by its HPA", entry: held, reason: "Held by its HPA"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := plannedParams(map[string]any{"app": []any{tc.entry, storedEntry("memory", mi128, mi64)}})
			cpu := plannedFor(t, params, "app", "cpu")
			assert.Equal(t, side(model.PlannedOutcomeSkip, 0.5, ""), cpu.Request)
			assert.Equal(t, side(model.PlannedOutcomeUnchanged, nil, ""), cpu.Limit)
			assert.Equal(t, tc.reason, cpu.Reason)
		})
	}
}

// A side the rules never targeted wasn't refused, so a reason about its sibling
// must not land on it.
func TestPlannedChanges_RefusedRequestLeavesAnUntargetedLimitAlone(t *testing.T) {
	params := map[string]any{
		"direction":      "up",
		"cpu":            map[string]any{},
		"recommendation": map[string]any{"app": []any{entryWithLimit("cpu", 0.5, 1.0, 0.2, nil)}},
	}
	cpu := plannedFor(t, params, "app", "cpu")
	assert.Equal(t, side(model.PlannedOutcomeSkip, 0.5, ""), cpu.Request)
	assert.Equal(t, side(model.PlannedOutcomeUnchanged, 1.0, ""), cpu.Limit)
	assert.Equal(t, "Change does not match direction 'up'", cpu.Reason)
}

func TestPlannedChanges_NoTargetSkipsEveryStoredSide(t *testing.T) {
	params := plannedParams(map[string]any{"app": []any{entryWithLimit("cpu", 0.5, 1.0, "?", "?"), storedEntry("memory", mi320, mi128)}})
	cpu := plannedFor(t, params, "app", "cpu")
	assert.Equal(t, side(model.PlannedOutcomeSkip, 0.5, ""), cpu.Request)
	assert.Equal(t, side(model.PlannedOutcomeSkip, 1.0, ""), cpu.Limit)
	assert.Equal(t, "No recommended value", cpu.Reason)
}

func TestPlannedChanges_CPULimit(t *testing.T) {
	algo := map[string]any{"algo": "NBALGO"}
	withTrigger := map[string]any{"algo": "NBALGO", "trigger": limitsConfig()["trigger"]}
	withMax := map[string]any{"algo": "NBALGO", "max_cpu": "2"}

	tests := []struct {
		name  string
		cpu   map[string]any
		entry map[string]any
		extra map[string]any
		want  model.PlannedSide
	}{
		{
			name:  "a rollout removes it and an in-place resize keeps it",
			cpu:   algo,
			entry: entryWithLimit("cpu", 0.5, 1.0, 0.25, nil),
			want:  undecided(side(model.PlannedOutcomeRemove, 1.0, "")),
		},
		{
			name:  "in-place off always rolls out",
			cpu:   algo,
			entry: entryWithLimit("cpu", 0.5, 1.0, 0.25, nil),
			extra: map[string]any{"in_place": false},
			want:  side(model.PlannedOutcomeRemove, 1.0, ""),
		},
		{
			name:  "a pull request keeps it, read from the generator's struct",
			cpu:   algo,
			entry: entryWithLimit("cpu", 0.5, 1.0, 0.25, nil),
			extra: map[string]any{"gitops_config": model.GitOpsConfig{Enabled: true}},
			want:  side(model.PlannedOutcomeUnchanged, 1.0, ""),
		},
		{
			name:  "a ticket keeps it, read from the generator's struct",
			cpu:   algo,
			entry: entryWithLimit("cpu", 0.5, 1.0, 0.25, nil),
			extra: map[string]any{"ticket_config": model.TicketConfig{Enabled: true}},
			want:  side(model.PlannedOutcomeUnchanged, 1.0, ""),
		},
		{
			name:  "no algo keeps it",
			cpu:   map[string]any{},
			entry: entryWithLimit("cpu", 0.5, 1.0, 0.25, nil),
			want:  side(model.PlannedOutcomeUnchanged, 1.0, ""),
		},
		{
			name:  "no limit to remove",
			cpu:   algo,
			entry: entryWithLimit("cpu", 0.5, nil, 0.25, nil),
			want:  side(model.PlannedOutcomeUnchanged, nil, ""),
		},
		{
			name:  "a refused request leaves it",
			cpu:   withTrigger,
			entry: entryWithLimit("cpu", 0.5, 1.0, 0.5, nil),
			extra: map[string]any{"in_place": false},
			want:  side(model.PlannedOutcomeUnchanged, 1.0, ""),
		},
		{
			name:  "a refused limit target is still removed",
			cpu:   withMax,
			entry: entryWithLimit("cpu", 0.5, 1.0, 0.25, 5.0),
			extra: map[string]any{"in_place": false},
			want:  side(model.PlannedOutcomeRemove, 1.0, ""),
		},
		{
			name:  "an unknown request leaves its removal undecided",
			cpu:   withTrigger,
			entry: entryWithLimit("cpu", nil, 1.0, 0.25, nil),
			extra: map[string]any{"in_place": false},
			want:  undecided(side(model.PlannedOutcomeRemove, 1.0, "")),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params := map[string]any{"cpu": tc.cpu, "recommendation": map[string]any{"app": []any{tc.entry}}}
			for key, value := range tc.extra {
				params[key] = value
			}
			assert.Equal(t, tc.want, plannedFor(t, params, "app", "cpu").Limit)
		})
	}
}

func TestPlannedChanges_OnlyConfiguredResources(t *testing.T) {
	changes := PlannedChanges(map[string]any{
		"memory":         limitsConfig(),
		"recommendation": map[string]any{"app": []any{storedEntry("cpu", 0.5, 0.25), storedEntry("memory", mi128, mi64)}},
	})
	require.Len(t, changes, 1)
	assert.Equal(t, "memory", changes[0].Resource)
}

// The Review screen reads these exact keys.
func TestPlannedChanges_WireShape(t *testing.T) {
	params := plannedParams(map[string]any{"app": []any{storedEntry("cpu", 0.5, 0.25)}})
	raw, err := json.Marshal(plannedFor(t, params, "app", "cpu"))
	require.NoError(t, err)
	assert.JSONEq(t, `{"container":"app","resource":"cpu","request":{"current":0.5,"outcome":"apply","value":"250m"},"limit":{"outcome":"unchanged"}}`, string(raw))
}
