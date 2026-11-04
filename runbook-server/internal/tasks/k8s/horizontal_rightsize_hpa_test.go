package k8s

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func hpaList(metadata map[string]any, min any) map[string]any {
	spec := map[string]any{"maxReplicas": float64(10), "scaleTargetRef": map[string]any{"kind": "Deployment", "name": "api"}}
	if min != nil {
		spec["minReplicas"] = min
	}
	if metadata["name"] == nil {
		metadata["name"] = "web"
	}
	return map[string]any{"items": []any{map[string]any{"metadata": metadata, "spec": spec}}}
}

// The same cases as TestReplicaRefusal in api-server/services/hpa.
func TestHPAScaleRefusal(t *testing.T) {
	keda := map[string]any{"ownerReferences": []any{map[string]any{"kind": "ScaledObject", "name": "api-so"}}}
	kedaLabel := map[string]any{"labels": map[string]any{"app.kubernetes.io/managed-by": "keda-operator"}}
	managed := "managed by HPA web (min 2, max 10): scaling here would be reverted by the HPA; change its min/max instead"
	cases := []struct {
		name              string
		list              map[string]any
		current, replicas int64
		refusal           string
	}{
		{"no hpa, to a number", map[string]any{}, 3, 5, ""},
		{"no hpa, to zero", map[string]any{}, 3, 0, ""},
		{"plain hpa, to zero", hpaList(map[string]any{}, float64(2)), 3, 0, ""},
		{"plain hpa, from zero", hpaList(map[string]any{}, float64(2)), 0, 3, ""},
		{"plain hpa, number to number", hpaList(map[string]any{}, float64(2)), 3, 5, managed},
		{"min defaults to 1", hpaList(map[string]any{}, nil), 3, 5, "managed by HPA web (min 1, max 10): scaling here would be reverted by the HPA; change its min/max instead"},
		{"min zero, to zero", hpaList(map[string]any{}, float64(0)), 3, 0, "scaled to zero by HPA web itself; a manual scale to 0 would be undone"},
		{"min zero, from zero", hpaList(map[string]any{}, float64(0)), 0, 3, ""},
		{"keda owner, to zero", hpaList(keda, float64(1)), 3, 0, "scaled to zero by KEDA ScaledObject api-so itself; a manual scale to 0 would be undone"},
		{"keda label, to zero", hpaList(kedaLabel, float64(1)), 3, 0, "scaled to zero by KEDA ScaledObject web itself; a manual scale to 0 would be undone"},
		{"keda, number to number", hpaList(map[string]any{"ownerReferences": keda["ownerReferences"]}, float64(2)), 3, 5, managed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := hpaScaleRefusal(tc.list, "Deployment", "api", tc.current, tc.replicas)
			if tc.refusal == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tc.refusal)
		})
	}
}

func TestHPAScaleRefusalMatchesTheWorkload(t *testing.T) {
	list := hpaList(map[string]any{}, float64(2))
	assert.Error(t, hpaScaleRefusal(list, "deployment", "api", 3, 5), "kind case does not matter")
	assert.NoError(t, hpaScaleRefusal(list, "StatefulSet", "api", 3, 5))
	assert.NoError(t, hpaScaleRefusal(list, "Deployment", "other", 3, 5))
}

func TestHPALookupCanNeverSucceed(t *testing.T) {
	assert.True(t, hpaLookupCanNeverSucceed(errors.New(`kubectl error: horizontalpodautoscalers.autoscaling is forbidden: User "x" cannot list`)))
	assert.True(t, hpaLookupCanNeverSucceed(errors.New(`kubectl error: the server doesn't have a resource type "hpa"`)))
	assert.False(t, hpaLookupCanNeverSucceed(errors.New("relay unavailable")))
}
