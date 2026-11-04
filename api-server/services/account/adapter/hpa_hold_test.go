package adapter

import (
	"encoding/json"
	"errors"
	"testing"

	"nudgebee/services/hpa"
	"nudgebee/services/internal/database/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() {
	loadHold = func(AccountAdapterContext, ApplyRecommendationRequest) (hpa.Hold, error) { return hpa.Hold{}, nil }
}

// stubHold makes every apply in the test see hold.
func stubHold(t *testing.T, hold hpa.Hold) {
	t.Helper()
	previous := loadHold
	loadHold = func(AccountAdapterContext, ApplyRecommendationRequest) (hpa.Hold, error) { return hold, nil }
	t.Cleanup(func() { loadHold = previous })
}

func newHold(t *testing.T, spec, containers string) hpa.Hold {
	t.Helper()
	hold, err := hpa.NewHold([]byte(spec), []byte(containers))
	require.NoError(t, err)
	return hold
}

// cpuHold is an HPA on CPU utilization, on a workload running app at 500m.
func cpuHold(t *testing.T) hpa.Hold {
	t.Helper()
	return newHold(t,
		`{"name": "web", "min": 2, "max": 10, "metrics": [{"type": "Resource", "resource": "cpu", "target_type": "Utilization", "target": 70}]}`,
		`[{"name": "app", "resources": {"requests": {"cpu": "500m", "memory": "1Gi"}, "limits": {"cpu": "1"}}}]`)
}

func holdRequest(t *testing.T, data map[string]any) ApplyRecommendationRequest {
	t.Helper()
	workload := "web"
	return ApplyRecommendationRequest{
		Data: data,
		Recommendation: models.Recommendation{
			Id:       "rec-1",
			RuleName: "pod_right_sizing",
			Category: "RightSizing",
			Recommendation: jsonFixture(t, map[string]any{"app": []any{
				map[string]any{"resource": "cpu", "allocated": map[string]any{"request": 0.5}},
				map[string]any{"resource": "memory", "allocated": map[string]any{"request": 1073741824}},
			}}),
		},
		Resource: models.Resource{
			Id:   "res-1",
			Name: &workload,
			Meta: jsonFixture(t, map[string]any{"namespace": "shop", "controllerKind": "Deployment"}),
		},
		ProviderConfig: map[string]any{},
	}
}

func cpuAndMemory() map[string]any {
	return map[string]any{"app": map[string]any{
		"cpu":    map[string]any{"request": 0.2},
		"memory": map[string]any{"request": "512Mi", "limit": "512Mi"},
	}}
}

func TestWithoutHeldLeavesTheSubmittedRequestAlone(t *testing.T) {
	request := holdRequest(t, cpuAndMemory())
	before, err := json.Marshal(request.Recommendation.Recommendation)
	require.NoError(t, err)

	applied, withheld := withoutHeld(request, cpuHold(t))

	assert.Equal(t, []WithheldResource{{Container: "app", Resource: "cpu", HPA: "web"}}, withheld)
	assert.NotContains(t, applied.Data["app"], "cpu")
	assert.Contains(t, applied.Data["app"], "memory")

	assert.Equal(t, cpuAndMemory(), request.Data, "the caller records this map as submitted")
	after, err := json.Marshal(request.Recommendation.Recommendation)
	require.NoError(t, err)
	assert.JSONEq(t, string(before), string(after))

	entries := applied.Recommendation.Recommendation.Object().(map[string]any)["app"].([]any)
	require.Len(t, entries, 1)
	assert.Equal(t, "memory", entries[0].(map[string]any)["resource"])
}

// A raised PR builds its recommendation from caller input, with no marker on it and
// a cpu and memory key per container rather than a list of entries.
func TestWithoutHeldCoversARaisedPullRequestPayload(t *testing.T) {
	request := holdRequest(t, cpuAndMemory())
	request.Recommendation.Recommendation = jsonFixture(t, map[string]any{"app": map[string]any{"cpu": "200m", "memory": "512Mi"}})

	applied, withheld := withoutHeld(request, cpuHold(t))

	require.Len(t, withheld, 1)
	assert.Equal(t, map[string]any{"memory": "512Mi"}, applied.Recommendation.Recommendation.Object().(map[string]any)["app"])
}

func TestWithoutHeldReturnsTheRequestWhenNothingIsHeld(t *testing.T) {
	request := holdRequest(t, cpuAndMemory())
	applied, withheld := withoutHeld(request, hpa.Hold{})
	assert.Empty(t, withheld)
	assert.Equal(t, request.Data, applied.Data)
}

func containerOf(t *testing.T, plan podRightSizingPlan) map[string]any {
	t.Helper()
	require.Len(t, plan.containers, 1)
	return plan.containers[0].(map[string]any)
}

// The agent deletes any value it is sent empty, and an HPA on CPU utilization stops
// scaling without a CPU request. A held resource has to go out at its current value.
func TestAgentPlanKeepsTheHeldResourceAtItsCurrentValue(t *testing.T) {
	stubHold(t, cpuHold(t))

	plan, err := buildPodRightSizingPlan(&testAccountAdapterContext{}, holdRequest(t, cpuAndMemory()))

	require.NoError(t, err)
	container := containerOf(t, plan)
	assert.Equal(t, "500m", container["cpu_request"])
	assert.Equal(t, "1", container["cpu_limit"])
	assert.NotEmpty(t, container["memory_request"])
	assert.Equal(t, []WithheldResource{{Container: "app", Resource: "cpu", HPA: "web"}}, plan.withheld)
	assert.NotContains(t, plan.applied["app"], "cpu")
}

func TestAgentPlanKeepsTheHeldResourceWhenThePayloadOmitsIt(t *testing.T) {
	stubHold(t, cpuHold(t))

	plan, err := buildPodRightSizingPlan(&testAccountAdapterContext{}, holdRequest(t, map[string]any{
		"app": map[string]any{"memory": map[string]any{"request": "512Mi"}},
	}))

	require.NoError(t, err)
	assert.Equal(t, "500m", containerOf(t, plan)["cpu_request"])
	assert.Empty(t, plan.withheld)
}

// The form leaves out what the recommendation marked as held. By the time it is
// submitted the sync may have gone stale, so nothing reads as held, and the resource
// still must not reach the agent empty.
func TestAgentPlanKeepsAnOmittedResourceWhenNothingReadsAsHeld(t *testing.T) {
	stubHold(t, newHold(t, "", `[{"name": "app", "resources": {"requests": {"cpu": "500m"}, "limits": {"cpu": "1"}}}]`))

	plan, err := buildPodRightSizingPlan(&testAccountAdapterContext{}, holdRequest(t, map[string]any{
		"app": map[string]any{"memory": map[string]any{"request": "512Mi"}},
	}))

	require.NoError(t, err)
	container := containerOf(t, plan)
	assert.Equal(t, "500m", container["cpu_request"])
	assert.Equal(t, "1", container["cpu_limit"])
}

func TestAgentPlanTreatsAnEmptyResourceAsOmitted(t *testing.T) {
	stubHold(t, newHold(t, "", `[{"name": "app", "resources": {"requests": {"cpu": "500m"}}}]`))

	plan, err := buildPodRightSizingPlan(&testAccountAdapterContext{}, holdRequest(t, map[string]any{
		"app": map[string]any{"cpu": map[string]any{}, "memory": map[string]any{"request": "512Mi"}},
	}))

	require.NoError(t, err)
	assert.Equal(t, "500m", containerOf(t, plan)["cpu_request"])
}

func TestAgentPlanKeepsTheRequestBesideASubmittedLimit(t *testing.T) {
	stubHold(t, newHold(t, "", `[{"name": "app", "resources": {"requests": {"cpu": "500m", "memory": "1Gi"}}}]`))

	plan, err := buildPodRightSizingPlan(&testAccountAdapterContext{}, holdRequest(t, map[string]any{
		"app": map[string]any{
			"cpu":    map[string]any{"limit": "2"},
			"memory": map[string]any{"limit": "2Gi"},
		},
	}))

	require.NoError(t, err)
	container := containerOf(t, plan)
	assert.Equal(t, "500m", container["cpu_request"])
	assert.Equal(t, "2", container["cpu_limit"])
	assert.Equal(t, "1Gi", container["memory_request"])
}

// The form sends a request with no limit to remove the limit.
func TestAgentPlanLeavesAnEmptyLimitBesideASubmittedRequest(t *testing.T) {
	stubHold(t, newHold(t, "", `[{"name": "app", "resources": {"requests": {"cpu": "500m"}, "limits": {"cpu": "1"}}}]`))

	plan, err := buildPodRightSizingPlan(&testAccountAdapterContext{}, holdRequest(t, cpuAndMemory()))

	require.NoError(t, err)
	assert.Nil(t, containerOf(t, plan)["cpu_limit"])
}

func TestAgentPlanLeavesASubmittedResourceToThePayload(t *testing.T) {
	stubHold(t, newHold(t, "", `[{"name": "app", "resources": {"requests": {"cpu": "500m"}}}]`))

	plan, err := buildPodRightSizingPlan(&testAccountAdapterContext{}, holdRequest(t, cpuAndMemory()))

	require.NoError(t, err)
	assert.Equal(t, 0.2, containerOf(t, plan)["cpu_request"])
}

func TestAgentPlanRefusesWhenTheCurrentValueIsNotKnown(t *testing.T) {
	stubHold(t, newHold(t,
		`{"name": "web", "metrics": [{"type": "Resource", "resource": "cpu", "target_type": "Utilization", "target": 70}]}`,
		`[{"name": "other"}]`))

	_, err := buildPodRightSizingPlan(&testAccountAdapterContext{}, holdRequest(t, cpuAndMemory()))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "current value is not known")
}

func TestApplyRefusesWhenEveryResourceIsHeld(t *testing.T) {
	stubHold(t, cpuHold(t))
	request := holdRequest(t, map[string]any{"app": map[string]any{"cpu": map[string]any{"request": 0.2}}})

	for name, check := range map[string]func() error{
		"kubernetes": func() error { return (&kuberntesAdapter{}).PrecheckApply(&testAccountAdapterContext{}, request) },
		"github":     func() error { return (&githubAdapter{}).PrecheckApply(&testAccountAdapterContext{}, request) },
		"gitlab":     func() error { return (&gitlabAdapter{}).PrecheckApply(&testAccountAdapterContext{}, request) },
	} {
		t.Run(name, func(t *testing.T) {
			err := check()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "held by HPA web")
		})
	}
}

func TestPullRequestKeepsOnlyWhatIsNotHeld(t *testing.T) {
	stubHold(t, cpuHold(t))

	applied, withheld, err := requestForPullRequest(&testAccountAdapterContext{}, holdRequest(t, cpuAndMemory()))

	require.NoError(t, err)
	assert.Len(t, withheld, 1)
	assert.NotContains(t, applied.Data["app"], "cpu")
	assert.Contains(t, applied.Data["app"], "memory")
}

func TestApplyIsRefusedWhenTheWorkloadCannotBeRead(t *testing.T) {
	previous := loadHold
	loadHold = func(AccountAdapterContext, ApplyRecommendationRequest) (hpa.Hold, error) {
		return hpa.Hold{}, errors.New("database down")
	}
	t.Cleanup(func() { loadHold = previous })

	_, err := buildPodRightSizingPlan(&testAccountAdapterContext{}, holdRequest(t, cpuAndMemory()))
	assert.Error(t, err)
}

func TestWithheldMessage(t *testing.T) {
	assert.Equal(t, "InProgress", withheldMessage(nil, "InProgress"))
	assert.Equal(t, "CPU on app held by HPA web; the rest applied",
		withheldMessage([]WithheldResource{{Container: "app", Resource: "cpu", HPA: "web"}}, "InProgress"))
}
