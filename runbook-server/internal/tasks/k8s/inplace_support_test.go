package k8s

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func TestParseKubeVersion(t *testing.T) {
	cases := []struct {
		in           string
		major, minor int
		wantErr      bool
	}{
		{"v1.33.2", 1, 33, false},
		{"v1.33.11-eks-40737a8", 1, 33, false},
		{"v1.35.3-gke.1389002", 1, 35, false},
		{"1.34.0+", 1, 34, false},
		{"  v1.32.0 ", 1, 32, false},
		{"not-a-version", 0, 0, true},
		{"", 0, 0, true},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			v, err := parseKubeVersion(c.in)
			if c.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, c.major, v.major)
			assert.Equal(t, c.minor, v.minor)
		})
	}
}

func TestKubeVersionAtLeast(t *testing.T) {
	v := kubeVersion{major: 1, minor: 33}
	assert.True(t, v.atLeast(1, 33))
	assert.True(t, v.atLeast(1, 32))
	assert.False(t, v.atLeast(1, 34))
	assert.False(t, v.atLeast(1, 35))
	assert.True(t, v.atLeast(0, 99))
	assert.False(t, kubeVersion{major: 1, minor: 35}.atLeast(2, 0))
	assert.True(t, kubeVersion{major: 2, minor: 0}.atLeast(1, 99))
}

func TestIsInPlaceResizableKind(t *testing.T) {
	for _, k := range []string{"Deployment", "deployment", "StatefulSet", "ReplicaSet", "DaemonSet", "Pod"} {
		assert.True(t, isInPlaceResizableKind(k), k)
	}
	for _, k := range []string{"Job", "CronJob", "Rollout", "", "Service"} {
		assert.False(t, isInPlaceResizableKind(k), k)
	}
}

func TestResizeStatus(t *testing.T) {
	// No conditions → done.
	state, _ := resizeStatus(map[string]any{"status": map[string]any{}})
	assert.Equal(t, resizeDone, state)

	mkCond := func(ctype, status, reason string) map[string]any {
		return map[string]any{
			"status": map[string]any{
				"conditions": []any{
					map[string]any{"type": ctype, "status": status, "reason": reason, "message": "msg"},
				},
			},
		}
	}

	state, _ = resizeStatus(mkCond("PodResizePending", "True", "Infeasible"))
	assert.Equal(t, resizeInfeasible, state)

	state, _ = resizeStatus(mkCond("PodResizePending", "True", "Deferred"))
	assert.Equal(t, resizeDeferred, state)

	state, _ = resizeStatus(mkCond("PodResizeInProgress", "True", ""))
	assert.Equal(t, resizeInProgress, state)

	state, _ = resizeStatus(mkCond("PodResizeInProgress", "True", "Error"))
	assert.Equal(t, resizeInfeasible, state)

	// Condition present but status False → ignored → done.
	state, _ = resizeStatus(mkCond("PodResizePending", "False", "Deferred"))
	assert.Equal(t, resizeDone, state)
}

func TestPodResourcesMatch(t *testing.T) {
	pod := map[string]any{
		"status": map[string]any{
			"containerStatuses": []any{
				map[string]any{
					"name": "app",
					"resources": map[string]any{
						"requests": map[string]any{"cpu": "500m", "memory": "512Mi"},
						"limits":   map[string]any{"memory": "512Mi"},
					},
				},
			},
		},
	}

	match := []map[string]any{
		{"name": "app", "resources": map[string]any{
			"requests": map[string]any{"cpu": "500m", "memory": "512Mi"},
			"limits":   map[string]any{"memory": "512Mi"},
		}},
	}
	assert.True(t, podResourcesMatch(pod, match))

	// 0.5 == 500m equivalently.
	equiv := []map[string]any{
		{"name": "app", "resources": map[string]any{"requests": map[string]any{"cpu": "0.5"}}},
	}
	assert.True(t, podResourcesMatch(pod, equiv))

	diff := []map[string]any{
		{"name": "app", "resources": map[string]any{"requests": map[string]any{"cpu": "750m"}}},
	}
	assert.False(t, podResourcesMatch(pod, diff))

	// Unknown container → no match.
	unknown := []map[string]any{
		{"name": "sidecar", "resources": map[string]any{"requests": map[string]any{"cpu": "500m"}}},
	}
	assert.False(t, podResourcesMatch(pod, unknown))
}

func resizePatchFixture() []map[string]any {
	return []map[string]any{{
		"name": "app",
		"resources": map[string]any{
			"requests": map[string]any{"cpu": "214m", "memory": "100Mi"},
			"limits":   map[string]any{"cpu": nil, "memory": "100Mi"},
		},
	}}
}

func podFixture(name, cpuRequest string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": name},
		"status": map[string]any{"containerStatuses": []any{map[string]any{
			"name": "app",
			"resources": map[string]any{
				"requests": map[string]any{"cpu": cpuRequest, "memory": "100Mi"},
				"limits":   map[string]any{"memory": "100Mi"},
			},
		}}},
	}
}

func kubectlResult(exitCode int, stderr string) string {
	return `{"stdout":"","stderr":"` + strings.ReplaceAll(stderr, `"`, `\"`) + `","exit_code":` + string(rune('0'+exitCode)) + `}`
}

func TestResizableContainers_DropsNullLimitsAndLeavesTheRolloutPatchAlone(t *testing.T) {
	original := resizePatchFixture()
	containers, limitKept := resizableContainers(original)

	assert.True(t, limitKept)
	assert.Equal(t, map[string]any{"memory": "100Mi"}, containers[0]["resources"].(map[string]any)["limits"])

	limits := original[0]["resources"].(map[string]any)["limits"].(map[string]any)
	assert.Contains(t, limits, "cpu", "the rollout patch still removes the limit")
}

func TestResizableContainers_NothingToKeep(t *testing.T) {
	containers, limitKept := resizableContainers([]map[string]any{{
		"name":      "app",
		"resources": map[string]any{"limits": map[string]any{"cpu": nil}},
	}})
	assert.True(t, limitKept)
	assert.NotContains(t, containers[0]["resources"], "limits")

	_, limitKept = resizableContainers([]map[string]any{{"name": "app", "resources": map[string]any{"requests": map[string]any{"cpu": "1"}}}})
	assert.False(t, limitKept)
}

func TestProbeResize_RunsOnlyAServerSideDryRun(t *testing.T) {
	var commands []string
	run := func(cmd string) (any, error) {
		commands = append(commands, cmd)
		return kubectlResult(0, ""), nil
	}

	forecast := probeResize(run, []map[string]any{podFixture("at-target", "214m"), podFixture("needs-resize", "10m")}, resizePatchFixture(), "shop")

	assert.Equal(t, forecastInPlace, forecast.outcome)
	assert.Contains(t, forecast.message, "In-place resize: possible")
	assert.Contains(t, forecast.message, limitKeptNote)
	if assert.Len(t, commands, 1) {
		assert.Contains(t, commands[0], "--dry-run=server")
		assert.Contains(t, commands[0], "--subresource=resize")
		assert.Contains(t, commands[0], "pod needs-resize ")
		assert.NotContains(t, commands[0], "null", "the API refuses a null limit on a resize")
	}
}

func TestProbeResize_Outcomes(t *testing.T) {
	const forbidden = `Error from server (Forbidden): pods "p" is forbidden: User "sa" cannot get resource "pods/resize" in API group "" in the namespace "shop"`
	const overLimit = `The Pod "p" is invalid: spec.containers[0].resources.requests: Invalid value: "600m": must be less than or equal to cpu limit of 500m`

	cases := []struct {
		name    string
		resp    any
		err     error
		outcome string
		message string
	}{
		{"missing permission", kubectlResult(1, forbidden), nil, forecastRestart, missingResizeReason},
		{"rejected by the API", kubectlResult(1, overLimit), nil, forecastRestart, "must be less than or equal to cpu limit"},
		{"warning with a clean exit", kubectlResult(0, "Warning: deprecated"), nil, forecastInPlace, "possible"},
		{"agent write mode off", nil, errors.New(`kubectl: verb "patch" not in read-only allowlist`), forecastWouldFail, agentWriteOffReason},
		{"relay failure is not a no", nil, errors.New("relay: unable to execute relay query"), forecastUnknown, "could not be checked"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run := func(string) (any, error) { return c.resp, c.err }
			forecast := probeResize(run, []map[string]any{podFixture("p", "10m")}, resizePatchFixture(), "shop")
			assert.Equal(t, c.outcome, forecast.outcome)
			assert.Contains(t, forecast.message, c.message)
		})
	}
}

func TestProbeResize_NoCallWhenThereIsNothingToJudge(t *testing.T) {
	run := func(string) (any, error) {
		t.Fatal("no kubectl call expected")
		return nil, nil
	}

	assert.Equal(t, forecastRestart, probeResize(run, nil, resizePatchFixture(), "shop").outcome)
	assert.Equal(t, forecastNoChange, probeResize(run, []map[string]any{podFixture("p", "214m")}, resizePatchFixture(), "shop").outcome)
}

func TestForecastWithoutCluster(t *testing.T) {
	on := map[string]any{"enabled": true}
	cases := []struct {
		name    string
		params  map[string]any
		outcome string
		decided bool
	}{
		{"default needs the cluster", map[string]any{}, "", false},
		{"in place on needs the cluster", map[string]any{"in_place": true}, "", false},
		{"in place off", map[string]any{"in_place": false}, forecastRestart, true},
		{"gitops", map[string]any{"gitops_config": on}, forecastPullRequest, true},
		{"ticket", map[string]any{"ticket_config": on}, forecastTicket, true},
		{"gitops wins over ticket, as on a live run", map[string]any{"gitops_config": on, "ticket_config": on}, forecastPullRequest, true},
		{"gitops wins over in place off", map[string]any{"gitops_config": on, "in_place": false}, forecastPullRequest, true},
		{"disabled gitops", map[string]any{"gitops_config": map[string]any{"enabled": false}}, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			forecast, decided := forecastWithoutCluster(c.params)
			assert.Equal(t, c.decided, decided)
			assert.Equal(t, c.outcome, forecast.outcome)
		})
	}
}

func TestNewestPodCreation(t *testing.T) {
	pod := func(created string) map[string]any {
		return map[string]any{"metadata": map[string]any{"creationTimestamp": created}}
	}
	assert.Equal(t, "2026-11-06T10:00:00Z", newestPodCreation([]map[string]any{pod("2026-11-05T10:00:00Z"), pod("2026-11-06T10:00:00Z"), pod("not-a-time")}))
	assert.Empty(t, newestPodCreation([]map[string]any{pod("")}))
	assert.Empty(t, newestPodCreation(nil))
}

func TestInPlaceFailureReason(t *testing.T) {
	forbidden := `kubectl exited 1: Error from server (Forbidden): pods "api-1" is forbidden: cannot get resource "pods/resize"`
	assert.Contains(t, inPlaceFailureReason(forbidden), "not allowed to resize pods")
	assert.Contains(t, inPlaceFailureReason(forbidden), "pods/resize")

	policy := inPlaceFailureReason("admission webhook denied the request: forbidden by policy")
	assert.NotContains(t, policy, "not allowed to resize pods", "other refusals are not the agent's permission")
	assert.Equal(t, "the cluster refused the resize: The Pod is invalid", inPlaceFailureReason("kubectl exited 1: The Pod is invalid."))
}

func TestInPlaceFallbackDescriptionLeadsWithTheRestart(t *testing.T) {
	got := inPlaceFallbackDescription("no running pods were found", "## Vertical Rightsizing Recommendation\n")
	assert.True(t, strings.HasPrefix(got, "In-place resize failed, so the change was applied with a rollout, which restarts pods: no running pods were found.\n"))
	assert.Contains(t, got, "## Vertical Rightsizing Recommendation")
}

func TestReadableReason_Truncates(t *testing.T) {
	assert.LessOrEqual(t, len(readableReason(strings.Repeat("x", 1000))), maxReasonLength+3)
	assert.True(t, utf8.ValidString(readableReason(strings.Repeat("é", 1000))), "must not cut a character in half")
}
