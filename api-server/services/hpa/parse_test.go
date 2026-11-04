package hpa

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// agentReply wraps items the way the Go agent does: a JSON string inside a block,
// inside a JSON string in the first evidence item.
func agentReply(t *testing.T, items string) map[string]any {
	t.Helper()
	blocks, err := json.Marshal([]map[string]any{{"type": "json", "data": items, "additional_info": nil}})
	require.NoError(t, err)
	return map[string]any{
		"status_code": float64(200),
		"data": map[string]any{
			"success":  true,
			"findings": []any{map[string]any{"evidence": []any{map[string]any{"data": string(blocks)}}}},
		},
	}
}

func agentError(status int, message string) map[string]any {
	return map[string]any{"status_code": float64(status), "data": map[string]any{"error": message}}
}

const allMetricShapes = `[{
	"metadata": {"name": "web", "namespace": "shop", "resource_version": "42"},
	"spec": {
		"scale_target_ref": {"api_version": "apps/v1", "kind": "Deployment", "name": "web"},
		"min_replicas": 2,
		"max_replicas": 10,
		"metrics": [
			{"type": "Resource", "resource": {"name": "cpu", "target": {"type": "Utilization", "average_utilization": 70}}},
			{"type": "Resource", "resource": {"name": "memory", "target": {"type": "AverageValue", "average_value": "512Mi"}}},
			{"type": "ContainerResource", "container_resource": {"name": "cpu", "container": "app", "target": {"type": "Utilization", "average_utilization": 60}}},
			{"type": "Pods", "pods": {"metric": {"name": "rps"}, "target": {"type": "AverageValue", "average_value": "1k"}}},
			{"type": "Object", "object": {"metric": {"name": "hits"}, "target": {"type": "Value", "value": "10"}}},
			{"type": "External", "external": {"metric": {"name": "queue"}, "target": {"type": "AverageValue", "average_value": "30"}}}
		]
	},
	"status": {"current_replicas": 3, "desired_replicas": 4, "conditions": [{"type": "AbleToScale"}]}
}]`

func TestParseResponse_StoresSpecFieldsOnly(t *testing.T) {
	hpas, err := parseResponse(agentReply(t, allMetricShapes))
	require.NoError(t, err)

	targets, conflicts := byTarget(hpas)
	require.Empty(t, conflicts)
	require.Len(t, targets, 1)
	assert.Equal(t, "shop", targets[0].Namespace)
	assert.Equal(t, "Deployment", targets[0].Kind)
	assert.Equal(t, "web", targets[0].Name)

	got, err := json.Marshal(targets[0].HPA)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"name": "web", "min": 2, "max": 10,
		"metrics": [
			{"type": "Resource", "resource": "cpu", "target_type": "Utilization", "target": 70},
			{"type": "Resource", "resource": "memory", "target_type": "AverageValue", "target": "512Mi"},
			{"type": "ContainerResource", "resource": "cpu", "container": "app", "target_type": "Utilization", "target": 60},
			{"type": "Pods", "resource": "rps", "target_type": "AverageValue", "target": "1k"},
			{"type": "Object", "resource": "hits", "target_type": "Value", "target": "10"},
			{"type": "External", "resource": "queue", "target_type": "AverageValue", "target": "30"}
		]
	}`, string(got))
}

func TestParseResponse_MinReplicas(t *testing.T) {
	item := func(minReplicas string) string {
		return `[{"metadata": {"name": "h", "namespace": "n"}, "spec": {"scale_target_ref": {"kind": "Deployment", "name": "w"}, ` +
			minReplicas + `"max_replicas": 3}}]`
	}
	tests := []struct {
		name string
		json string
		want int
	}{
		{"zero is kept, the guards tell it from the default", item(`"min_replicas": 0, `), 0},
		{"absent is the API default", item(``), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hpas, err := parseResponse(agentReply(t, tt.json))
			require.NoError(t, err)
			targets, _ := byTarget(hpas)
			assert.Equal(t, tt.want, targets[0].HPA.Min)
		})
	}
}

func TestParseResponse_EmptyListIsSuccess(t *testing.T) {
	hpas, err := parseResponse(agentReply(t, `[]`))
	require.NoError(t, err)
	assert.Empty(t, hpas)
}

// A success here nulls rows, so every reply that is not a list read in full must be
// an error. A shape change on the agent must not read as "this cluster has no HPAs".
func TestParseResponse_UnreadableReplyIsAnError(t *testing.T) {
	tests := []struct {
		name  string
		reply map[string]any
	}{
		{"nil reply", nil},
		{"no data", map[string]any{"status_code": float64(200)}},
		{"findings absent", map[string]any{"data": map[string]any{"success": true}}},
		{"findings null", map[string]any{"data": map[string]any{"findings": nil}}},
		{"findings empty", map[string]any{"data": map[string]any{"findings": []any{}}}},
		{"evidence empty", map[string]any{"data": map[string]any{"findings": []any{map[string]any{"evidence": []any{}}}}}},
		{"evidence data not a block list", map[string]any{"data": map[string]any{"findings": []any{
			map[string]any{"evidence": []any{map[string]any{"data": "not json"}}},
		}}}},
		{"no blocks", map[string]any{"data": map[string]any{"findings": []any{
			map[string]any{"evidence": []any{map[string]any{"data": "[]"}}},
		}}}},
		{"list is null", agentReply(t, `null`)},
		{"list is an object", agentReply(t, `{"items": []}`)},
		{"camelCase item has no scale target", agentReply(t, `[{"metadata": {"name": "h", "namespace": "n"}, "spec": {"scaleTargetRef": {"kind": "Deployment", "name": "w"}}}]`)},
		{"item without a name", agentReply(t, `[{"metadata": {"namespace": "n"}, "spec": {"scale_target_ref": {"kind": "Deployment", "name": "w"}}}]`)},
		{"item without a namespace", agentReply(t, `[{"metadata": {"name": "h"}, "spec": {"scale_target_ref": {"kind": "Deployment", "name": "w"}}}]`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseResponse(tt.reply)
			require.Error(t, err)
			assert.False(t, errors.As(err, new(*unsupportedError)), "a reply we cannot read says nothing lasting about the agent")
		})
	}
}

func TestParseResponse_AgentFailures(t *testing.T) {
	// The message a Kubernetes 403 reaches us with: the agent wraps it as
	// "list <resource>: <API server message>" and replies with its own status 500.
	const forbidden = `list horizontalpodautoscalers: horizontalpodautoscalers.autoscaling is forbidden: ` +
		`User "system:serviceaccount:nudgebee:nudgebee-agent" cannot list resource "horizontalpodautoscalers" ` +
		`in API group "autoscaling" at the cluster scope`
	legacy := func(message string) map[string]any {
		return map[string]any{"data": map[string]any{"success": false, "msg": message, "error_code": float64(1)}}
	}

	tests := []struct {
		name       string
		reply      map[string]any
		wantReason string
	}{
		{"agent without the action", agentError(404, "action not registered: get_resource"), reasonAgent},
		{"legacy agent without the action", legacy("External action not found get_resource"), reasonAgent},
		{"forbidden, wrapped by the agent", agentError(500, forbidden), reasonRBAC},
		{"forbidden with its real status", agentError(403, "denied"), reasonRBAC},
		{"forbidden on the legacy agent", legacy(forbidden), reasonRBAC},
		{"handler error", agentError(500, "list horizontalpodautoscalers: the server could not find the requested resource"), ""},
		{"agent overloaded", agentError(503, "agent overloaded"), ""},
		{"task timeout", agentError(504, "task timeout"), ""},
		{"auth rejected", agentError(401, "signature expired"), ""},
		{"legacy failure", legacy("unexpected error"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseResponse(tt.reply)
			require.Error(t, err)
			var unsupported *unsupportedError
			if tt.wantReason == "" {
				assert.False(t, errors.As(err, &unsupported))
				return
			}
			require.True(t, errors.As(err, &unsupported))
			assert.Equal(t, tt.wantReason, unsupported.reason)
		})
	}
}

func TestByTarget_KeepsFirstByName(t *testing.T) {
	hpas, err := parseResponse(agentReply(t, `[
		{"metadata": {"name": "zeta", "namespace": "n"}, "spec": {"scale_target_ref": {"kind": "Deployment", "name": "w"}, "max_replicas": 9}},
		{"metadata": {"name": "alpha", "namespace": "n"}, "spec": {"scale_target_ref": {"kind": "Deployment", "name": "w"}, "max_replicas": 5}},
		{"metadata": {"name": "other-ns", "namespace": "m"}, "spec": {"scale_target_ref": {"kind": "Deployment", "name": "w"}, "max_replicas": 7}},
		{"metadata": {"name": "other-kind", "namespace": "n"}, "spec": {"scale_target_ref": {"kind": "StatefulSet", "name": "w"}, "max_replicas": 3}}
	]`))
	require.NoError(t, err)

	targets, conflicts := byTarget(hpas)
	require.Len(t, targets, 3)
	require.Len(t, conflicts, 1)
	assert.Equal(t, "alpha", conflicts[0].Kept)
	assert.Equal(t, "zeta", conflicts[0].Ignored)
	for _, target := range targets {
		if target.Namespace == "n" && target.Kind == "Deployment" {
			assert.Equal(t, "alpha", target.HPA.Name)
		}
	}
}
