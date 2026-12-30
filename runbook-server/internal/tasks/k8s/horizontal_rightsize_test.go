package k8s

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"nudgebee/runbook/config"
	"nudgebee/runbook/internal/tasks/testutils"
	"nudgebee/runbook/internal/tasks/types" // Added missing import
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
)

func TestApplyAbsoluteReplica(t *testing.T) {
	task := &HorizontalRightsizeTask{}

	tests := []struct {
		name             string
		currentReplicas  int64
		changeTo         int64
		scaleUp          bool
		expectedReplicas int64
		expectedChanged  bool
		expectErr        bool
	}{
		{
			name:             "Scale Up - Increase Replicas",
			currentReplicas:  3,
			changeTo:         5,
			scaleUp:          true,
			expectedReplicas: 5,
			expectedChanged:  true,
			expectErr:        false,
		},
		{
			name:             "Scale Up - Already at target (should not change)",
			currentReplicas:  5,
			changeTo:         5,
			scaleUp:          true,
			expectedReplicas: 5,
			expectedChanged:  false,
			expectErr:        true, // Should return error indicating skipped
		},
		{
			name:             "Scale Up - Target lower than current (should error/skip)",
			currentReplicas:  5,
			changeTo:         3,
			scaleUp:          true,
			expectedReplicas: 5, // Should not change
			expectedChanged:  false,
			expectErr:        true,
		},
		{
			name:             "Scale Down - Decrease Replicas",
			currentReplicas:  5,
			changeTo:         3,
			scaleUp:          false,
			expectedReplicas: 3,
			expectedChanged:  true,
			expectErr:        false,
		},
		{
			name:             "Scale Down - Already at target (should not change)",
			currentReplicas:  3,
			changeTo:         3,
			scaleUp:          false,
			expectedReplicas: 3,
			expectedChanged:  false,
			expectErr:        true, // Should return error indicating skipped
		},
		{
			name:             "Scale Down - Target higher than current (should error/skip)",
			currentReplicas:  3,
			changeTo:         5,
			scaleUp:          false,
			expectedReplicas: 3, // Should not change
			expectedChanged:  false,
			expectErr:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newReplicas, changed, err := task.applyAbsoluteReplica(tt.currentReplicas, tt.changeTo, tt.scaleUp)
			if tt.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.expectedReplicas, newReplicas)
			assert.Equal(t, tt.expectedChanged, changed)
		})
	}
}

func TestApplyRateReplica(t *testing.T) {
	task := &HorizontalRightsizeTask{}

	tests := []struct {
		name             string
		currentReplicas  int64
		changeBy         int64
		scaleUp          bool
		expectedReplicas int64
		expectedChanged  bool
		expectErr        bool
	}{
		{name: "Scale Up by 2", currentReplicas: 3, changeBy: 2, scaleUp: true, expectedReplicas: 5, expectedChanged: true},
		{name: "Scale Down by 1", currentReplicas: 3, changeBy: 1, expectedReplicas: 2, expectedChanged: true},
		{name: "Scale Down to Zero", currentReplicas: 1, changeBy: 2, expectedReplicas: 0, expectedChanged: true},
		{name: "No actual change", currentReplicas: 5, changeBy: 0, scaleUp: true, expectedReplicas: 5, expectErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newReplicas, changed, err := task.applyRateReplica(tt.currentReplicas, tt.changeBy, tt.scaleUp)
			if tt.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.expectedReplicas, newReplicas)
			assert.Equal(t, tt.expectedChanged, changed)
		})
	}
}

func TestCheckReplicaLimits(t *testing.T) {
	tests := []struct {
		name                         string
		current, requested, min, max int64
		refusal                      string
	}{
		{name: "above max", current: 3, requested: 50, max: 10, refusal: "refused: scaling Deployment shop/checkout from 3 to 50 replicas is above this step's max of 10"},
		{name: "at max", current: 3, requested: 10, max: 10},
		{name: "no limit", current: 3, requested: 50},
		{name: "down toward max from above it", current: 50, requested: 20, max: 10},
		{name: "up while already above max", current: 20, requested: 30, max: 10, refusal: "refused: scaling Deployment shop/checkout from 20 to 30 replicas is above this step's max of 10"},
		{name: "below min", current: 3, requested: 0, min: 2, refusal: "refused: scaling Deployment shop/checkout from 3 to 0 replicas is below this step's min of 2"},
		{name: "up toward min from below it", current: 0, requested: 1, min: 2},
		{name: "inside both", current: 3, requested: 5, min: 2, max: 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkReplicaLimits("Deployment", "shop", "checkout", tt.current, tt.requested, tt.min, tt.max)
			if tt.refusal == "" {
				assert.NoError(t, err)
				return
			}
			var appErr *temporal.ApplicationError
			require.True(t, errors.As(err, &appErr))
			assert.Equal(t, tt.refusal, appErr.Message())
			assert.Equal(t, ErrTypeReplicaLimitExceeded, appErr.Type())
			assert.True(t, appErr.NonRetryable(), "a limit holding must not be retried")
		})
	}
}

func TestReplicaLimitParam(t *testing.T) {
	tests := []struct {
		name    string
		params  map[string]any
		want    int64
		wantErr bool
	}{
		{name: "absent", params: map[string]any{}, want: 0},
		{name: "null, as auto-optimize sends it", params: map[string]any{"max": nil}, want: 0},
		{name: "zero is no limit", params: map[string]any{"max": float64(0)}, want: 0},
		{name: "number", params: map[string]any{"max": float64(10)}, want: 10},
		{name: "int", params: map[string]any{"max": 10}, want: 10},
		{name: "fraction", params: map[string]any{"max": 2.5}, wantErr: true},
		{name: "negative", params: map[string]any{"max": float64(-1)}, wantErr: true},
		{name: "text", params: map[string]any{"max": "ten"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := replicaLimitParam(tt.params, "max")
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "max must be a whole number of replicas")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// fakeKubectl answers every relay request with stdout and counts the requests.
func fakeKubectl(t *testing.T, stdout string) *int32 {
	t.Helper()
	block, _ := json.Marshal(map[string]any{"stdout": stdout, "stderr": ""})
	evidence, _ := json.Marshal([]map[string]any{{"data": string(block)}})
	body, _ := json.Marshal(map[string]any{"data": map[string]any{
		"success":  true,
		"findings": []any{map[string]any{"evidence": []any{map[string]any{"data": string(evidence)}}}},
	}})
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	orig := config.Config.RelayServerEndpoint
	config.Config.RelayServerEndpoint = srv.URL
	t.Cleanup(func() { config.Config.RelayServerEndpoint = orig })
	return &calls
}

// A request past the step's max is refused after reading the workload and
// before anything else reaches the cluster: no HPA lookup, no patch, no PR.
func TestHorizontalRightsize_RefusesPastMax(t *testing.T) {
	deployment := `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"checkout","namespace":"shop"},"spec":{"replicas":3}}`
	tests := []struct {
		name   string
		params map[string]any
		dryRun bool
	}{
		{name: "change_to", params: map[string]any{"change_to": float64(50), "direction": "up"}},
		{name: "change_to with the wrong direction still names the limit", params: map[string]any{"change_to": float64(50), "direction": "down"}},
		{name: "change_by", params: map[string]any{"change_by": float64(47), "direction": "up"}},
		{name: "dry run", params: map[string]any{"change_to": float64(50), "direction": "up"}, dryRun: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := fakeKubectl(t, deployment)
			taskCtx := testutils.NewTestTaskContext("tenant", "acct", "user", slog.Default())
			taskCtx.(*testutils.MockTaskContext).DryRun = tt.dryRun
			params := map[string]any{"namespace": "shop", "name": "checkout", "kind": "Deployment", "max": float64(10), "min": nil}
			for k, v := range tt.params {
				params[k] = v
			}

			out, err := (&HorizontalRightsizeTask{}).Execute(taskCtx, params)

			require.Error(t, err)
			assert.Nil(t, out)
			assert.Contains(t, err.Error(), "replicas is above this step's max of 10")
			var appErr *temporal.ApplicationError
			require.True(t, errors.As(err, &appErr))
			assert.Equal(t, ErrTypeReplicaLimitExceeded, appErr.Type())
			assert.Equal(t, int32(1), atomic.LoadInt32(calls), "only the read of the workload may reach the cluster")
		})
	}
}

func TestIsValidHorizontalRightsizeKind(t *testing.T) {
	tests := []struct {
		name     string
		kind     string
		expected bool
	}{
		{"Deployment", "Deployment", true},
		{"deployment", "deployment", true},
		{"StatefulSet", "StatefulSet", true},
		{"ReplicaSet", "ReplicaSet", true},
		{"Rollout", "Rollout", true},
		{"Pod", "Pod", false},
		{"DaemonSet", "DaemonSet", false},
		{"Service", "Service", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, isValidHorizontalRightsizeKind(tt.kind))
		})
	}
}

func TestHorizontalRightsizeTaskInputSchema(t *testing.T) {
	task := &HorizontalRightsizeTask{}
	schema := task.InputSchema()
	assert.NotNil(t, schema)
	assert.Contains(t, schema.Properties, "namespace")
	assert.Contains(t, schema.Properties, "name")
	assert.Contains(t, schema.Properties, "kind")
	assert.Contains(t, schema.Properties, "direction")
	assert.Contains(t, schema.Properties, "scaling_mode")
	assert.Contains(t, schema.Properties, "change_by")
	assert.Contains(t, schema.Properties, "change_to")

	// Verify scaling_mode controls change_by/change_to visibility
	scalingModeProp := schema.Properties["scaling_mode"]
	assert.Equal(t, types.PropertyTypeString, scalingModeProp.Type)
	assert.Equal(t, []string{"change_by", "change_to"}, scalingModeProp.Options)

	changeByProp := schema.Properties["change_by"]
	assert.NotNil(t, changeByProp.VisibleWhen)
	assert.Equal(t, "scaling_mode", changeByProp.VisibleWhen.Field)

	changeToProp := schema.Properties["change_to"]
	assert.NotNil(t, changeToProp.VisibleWhen)
	assert.Equal(t, "scaling_mode", changeToProp.VisibleWhen.Field)
	assert.Contains(t, schema.Properties, "min")
	assert.Contains(t, schema.Properties, "max")
	assert.Contains(t, schema.Properties, "gitops_config") // New: Assert gitops_config is present

	gitopsConfigProp := schema.Properties["gitops_config"]
	assert.Equal(t, types.PropertyTypeObject, gitopsConfigProp.Type)
	assert.NotNil(t, gitopsConfigProp.Schema)
	assert.Contains(t, gitopsConfigProp.Schema.Properties, "enabled")

	enabledProp := gitopsConfigProp.Schema.Properties["enabled"]
	assert.Equal(t, types.PropertyTypeBoolean, enabledProp.Type)
	assert.Equal(t, false, enabledProp.Default)
}

func TestHorizontalRightsizeTaskOutputSchema(t *testing.T) {
	task := &HorizontalRightsizeTask{}
	schema := task.OutputSchema()
	assert.NotNil(t, schema)
	assert.Contains(t, schema.Properties, "status")
	assert.Contains(t, schema.Properties, "old_replicas")
	assert.Contains(t, schema.Properties, "new_replicas")
	assert.Contains(t, schema.Properties, "patch")
	assert.Contains(t, schema.Properties, "resolution_id")
}

// A request inside the limit goes past the check as before.
func TestHorizontalRightsize_InsideMaxRuns(t *testing.T) {
	calls := fakeKubectl(t, `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"checkout","namespace":"shop"},"spec":{"replicas":3}}`)
	taskCtx := testutils.NewTestTaskContext("tenant", "acct", "user", slog.Default())
	taskCtx.(*testutils.MockTaskContext).DryRun = true

	out, err := (&HorizontalRightsizeTask{}).Execute(taskCtx, map[string]any{
		"namespace": "shop", "name": "checkout", "kind": "Deployment",
		"change_to": float64(5), "direction": "up", "max": float64(10),
	})

	require.NoError(t, err)
	result := out.(map[string]any)
	assert.Equal(t, "dry_run", result["status"])
	assert.Equal(t, int64(5), result["new_replicas"])
	assert.Greater(t, atomic.LoadInt32(calls), int32(1), "the HPA lookup runs after the limit check")
}
