package hpa

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"testing"

	"nudgebee/services/relay"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func hpaFixture(t *testing.T, current int, min *int, extraMetadata string) agentHPA {
	t.Helper()
	minField := ""
	if min != nil {
		minField = `"min_replicas": ` + strconv.Itoa(*min) + `,`
	}
	var h agentHPA
	require.NoError(t, json.Unmarshal([]byte(`{
		"metadata": {"name": "web", "namespace": "shop"`+extraMetadata+`},
		"spec": {"scale_target_ref": {"kind": "Deployment", "name": "api"}, `+minField+` "max_replicas": 10},
		"status": `+status(current)+`
	}`), &h))
	return h
}

// status is what an HPA reports: at 0 replicas Kubernetes omits currentReplicas and
// sets the ScalingDisabled condition.
func status(current int) string {
	if current == 0 {
		return `{"conditions": [{"type": "ScalingActive", "status": "False", "reason": "ScalingDisabled"}]}`
	}
	return `{"current_replicas": ` + strconv.Itoa(current) + `}`
}

func intPtr(v int) *int { return &v }

// The same cases as the table test in runbook-server, which applies this rule to its
// own writes. Both follow the replica-write table in the spec.
func TestReplicaRefusal(t *testing.T) {
	target := Target{Namespace: "shop", Kind: "Deployment", Name: "api"}
	keda := `, "owner_references": [{"kind": "ScaledObject", "name": "api-so"}]`
	kedaLabel := `, "labels": {"app.kubernetes.io/managed-by": "keda-operator"}`
	cases := []struct {
		name     string
		hpas     func(t *testing.T) []agentHPA
		replicas int
		refusal  string
	}{
		{"no hpa, to a number", func(*testing.T) []agentHPA { return nil }, 5, ""},
		{"no hpa, to zero", func(*testing.T) []agentHPA { return nil }, 0, ""},
		{"plain hpa, to zero", func(t *testing.T) []agentHPA { return []agentHPA{hpaFixture(t, 3, intPtr(2), "")} }, 0, ""},
		{"plain hpa, from zero", func(t *testing.T) []agentHPA { return []agentHPA{hpaFixture(t, 0, intPtr(2), "")} }, 3, ""},
		{"plain hpa, number to number", func(t *testing.T) []agentHPA { return []agentHPA{hpaFixture(t, 3, intPtr(2), "")} }, 5,
			"Managed by HPA web (min 2, max 10). Scaling here would be reverted by the HPA; change its min/max instead."},
		{"min defaults to 1", func(t *testing.T) []agentHPA { return []agentHPA{hpaFixture(t, 3, nil, "")} }, 5,
			"Managed by HPA web (min 1, max 10). Scaling here would be reverted by the HPA; change its min/max instead."},
		{"min zero, to zero", func(t *testing.T) []agentHPA { return []agentHPA{hpaFixture(t, 3, intPtr(0), "")} }, 0,
			"Scaled to zero by HPA web itself; a manual scale to 0 would be undone."},
		{"min zero, from zero", func(t *testing.T) []agentHPA { return []agentHPA{hpaFixture(t, 0, intPtr(0), "")} }, 3, ""},
		{"keda owner, to zero", func(t *testing.T) []agentHPA { return []agentHPA{hpaFixture(t, 3, intPtr(1), keda)} }, 0,
			"Scaled to zero by KEDA ScaledObject api-so itself; a manual scale to 0 would be undone."},
		{"keda label, to zero", func(t *testing.T) []agentHPA { return []agentHPA{hpaFixture(t, 3, intPtr(1), kedaLabel)} }, 0,
			"Scaled to zero by KEDA ScaledObject web itself; a manual scale to 0 would be undone."},
		{"keda, number to number", func(t *testing.T) []agentHPA { return []agentHPA{hpaFixture(t, 3, intPtr(1), keda)} }, 5,
			"Managed by HPA web (min 1, max 10). Scaling here would be reverted by the HPA; change its min/max instead."},
		{"unreadable count is not zero", func(t *testing.T) []agentHPA { return []agentHPA{hpaFixture(t, 3, intPtr(2), "")} }, unknownReplicas,
			"Managed by HPA web (min 2, max 10). Scaling here would be reverted by the HPA; change its min/max instead."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := replicaRefusal(tc.hpas(t), target, tc.replicas)
			if tc.refusal == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tc.refusal)
		})
	}
}

// A new HPA has no status yet, and its workload is running: reading that as "at 0"
// would let through the write the HPA is about to revert.
func TestAnHPAWithNoStatusIsNotAtZero(t *testing.T) {
	h := hpaFixture(t, 3, intPtr(2), "")
	h.Status.CurrentReplicas = 0

	assert.Error(t, replicaRefusal([]agentHPA{h}, Target{Namespace: "shop", Kind: "Deployment", Name: "api"}, 5))
}

func TestTargetMatchIsExact(t *testing.T) {
	h := []agentHPA{hpaFixture(t, 3, intPtr(2), "")}
	assert.Error(t, replicaRefusal(h, Target{Namespace: "shop", Kind: "deployment", Name: "api"}, 5), "kind case does not matter")
	assert.NoError(t, replicaRefusal(h, Target{Namespace: "shop", Kind: "StatefulSet", Name: "api"}, 5))
	assert.NoError(t, replicaRefusal(h, Target{Namespace: "shop", Kind: "Deployment", Name: "other"}, 5))
	assert.NoError(t, replicaRefusal(h, Target{Namespace: "other", Kind: "Deployment", Name: "api"}, 5))
}

func stubFetch(t *testing.T, fetch func() (map[string]any, error)) *int {
	t.Helper()
	calls := 0
	previous := fetchNamespaceHPAs
	fetchNamespaceHPAs = func(context.Context, string, string) (map[string]any, error) {
		calls++
		return fetch()
	}
	t.Cleanup(func() { fetchNamespaceHPAs = previous })
	return &calls
}

func TestCheckReplicaWriteWhenTheLookupFails(t *testing.T) {
	target := Target{Namespace: "shop", Kind: "Deployment", Name: "api"}
	stubFetch(t, func() (map[string]any, error) { return nil, errors.New("relay down") })

	assert.EqualError(t, CheckReplicaWrite(context.Background(), slog.Default(), "acc", target, 5), lookupFailedMessage)
	assert.NoError(t, CheckReplicaWrite(context.Background(), slog.Default(), "acc", target, 0), "a scale to 0 still queues")
}

func TestCheckReplicaWriteWithAnIncompleteTarget(t *testing.T) {
	calls := stubFetch(t, func() (map[string]any, error) { return nil, errors.New("not called") })

	err := CheckReplicaWrite(context.Background(), slog.Default(), "acc", Target{Namespace: "shop", Name: "api"}, 5)

	assert.EqualError(t, err, lookupFailedMessage, "matching nothing must not read as no HPA")
	assert.Zero(t, *calls)
}

func TestCheckReplicaWriteOnAnAgentThatCannotAnswer(t *testing.T) {
	target := Target{Namespace: "shop", Kind: "Deployment", Name: "api"}
	for name, message := range map[string]string{
		"old agent": "action not registered: get_resource",
		"no rbac":   `horizontalpodautoscalers.autoscaling is forbidden: User "x" cannot list resource`,
	} {
		t.Run(name, func(t *testing.T) {
			// The relay client returns the agent's envelope together with its error.
			stubFetch(t, func() (map[string]any, error) {
				return map[string]any{"status_code": float64(500), "data": map[string]any{"error": message}},
					&relay.AgentError{StatusCode: 500, Message: message}
			})
			assert.NoError(t, CheckReplicaWrite(context.Background(), slog.Default(), "acc", target, 5))
		})
	}
}

func TestCheckReplicaWriteWhenTheAgentFailsThisTime(t *testing.T) {
	target := Target{Namespace: "shop", Kind: "Deployment", Name: "api"}
	stubFetch(t, func() (map[string]any, error) {
		return map[string]any{"status_code": float64(504), "data": map[string]any{"error": "task timeout"}},
			&relay.AgentError{StatusCode: 504, Message: "task timeout"}
	})

	assert.EqualError(t, CheckReplicaWrite(context.Background(), slog.Default(), "acc", target, 5), lookupFailedMessage)
}

func TestOneRequestAsksTheClusterOnce(t *testing.T) {
	calls := stubFetch(t, func() (map[string]any, error) { return nil, errors.New("relay down") })
	target := Target{Namespace: "shop", Kind: "Deployment", Name: "api"}
	ctx := security.NewRequestContext(context.Background(), nil, slog.Default(), nil, nil).GetContext()

	_ = CheckReplicaWrite(ctx, slog.Default(), "acc", target, 5)
	_ = CheckReplicaWrite(ctx, slog.Default(), "acc", target, 5)
	assert.Equal(t, 1, *calls)

	other := security.NewRequestContext(context.Background(), nil, slog.Default(), nil, nil).GetContext()
	_ = CheckReplicaWrite(other, slog.Default(), "acc", target, 5)
	assert.Equal(t, 2, *calls, "the answer never outlives its request")
}

func TestNoMemoMeansNoCaching(t *testing.T) {
	calls := stubFetch(t, func() (map[string]any, error) { return nil, errors.New("relay down") })
	target := Target{Namespace: "shop", Kind: "Deployment", Name: "api"}

	_ = CheckReplicaWrite(context.Background(), slog.Default(), "acc", target, 5)
	_ = CheckReplicaWrite(context.Background(), slog.Default(), "acc", target, 5)

	assert.Equal(t, 2, *calls)
}

func TestReplicaWriteFromParams(t *testing.T) {
	name, namespace := "api", "shop"
	target, replicas := ReplicaWriteFromParams(map[string]any{"name": &name, "namespace": &namespace, "kind": "Deployment", "replica_count": "4"})
	assert.Equal(t, Target{Namespace: "shop", Kind: "Deployment", Name: "api"}, target)
	assert.Equal(t, 4, replicas)

	assert.Equal(t, 3, ReplicaCount(float64(3)))
	assert.Equal(t, 0, ReplicaCount(0))
	assert.Equal(t, unknownReplicas, ReplicaCount("many"))
	assert.Equal(t, unknownReplicas, ReplicaCount(nil))
}
