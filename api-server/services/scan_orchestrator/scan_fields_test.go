package scan_orchestrator

import (
	"encoding/json"
	"reflect"
	"testing"

	"nudgebee/services/internal/testenv"
)

// Pods and ReplicaSets as the API server returns them (camelCase), carrying
// everything the scans read next to plenty they don't.
const apiServerPods = `[
	{"apiVersion": "v1", "kind": "Pod",
	 "metadata": {"name": "api-7d9f-aaa", "namespace": "prod", "uid": "u1",
		"labels": {"app": "api"}, "managedFields": [{"manager": "kubelet"}],
		"ownerReferences": [{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": "api-7d9f", "controller": true}]},
	 "spec": {"nodeName": "node-a",
		"volumes": [
			{"name": "data", "persistentVolumeClaim": {"claimName": "api-data"}},
			{"name": "cfg", "configMap": {"name": "api-config"}}],
		"containers": [{"name": "api", "image": "api:1.2",
			"env": [{"name": "DB_PASSWORD", "valueFrom": {"secretKeyRef": {"name": "db", "key": "password"}}},
				{"name": "MODE", "value": "prod"}],
			"envFrom": [{"secretRef": {"name": "api-env"}}]}],
		"initContainers": [{"name": "migrate", "image": "api:1.2",
			"env": [{"name": "DB_URL", "valueFrom": {"secretKeyRef": {"name": "db", "key": "url"}}}],
			"envFrom": [{"secretRef": {"name": "migrate-env"}}]}]},
	 "status": {"phase": "Running", "podIP": "192.0.2.10", "containerStatuses": [{"name": "api", "ready": true}]}},
	{"apiVersion": "v1", "kind": "Pod",
	 "metadata": {"name": "report-1", "namespace": "prod", "uid": "u2"},
	 "spec": {"volumes": [{"name": "out", "persistentVolumeClaim": {"claimName": "reports"}}],
		"containers": [{"name": "report", "env": [{"name": "TOKEN", "valueFrom": {"secretKeyRef": {"name": "tok", "key": "t"}}}]}]},
	 "status": {"phase": "Succeeded"}},
	{"apiVersion": "v1", "kind": "Pod",
	 "metadata": {"name": "bare", "namespace": "dev", "uid": "u3"},
	 "spec": {"containers": [{"name": "c", "envFrom": [{"secretRef": {"name": "bare-env"}}]}]},
	 "status": {"phase": "Pending"}}
]`

const apiServerReplicaSets = `[
	{"apiVersion": "apps/v1", "kind": "ReplicaSet",
	 "metadata": {"name": "api-7d9f", "namespace": "prod", "uid": "r1",
		"ownerReferences": [{"apiVersion": "apps/v1", "kind": "Deployment", "name": "api", "controller": true}]},
	 "spec": {"replicas": 2, "template": {"spec": {"containers": [{"name": "api", "image": "api:1.2"}]}}},
	 "status": {"replicas": 2}}
]`

// asAgentSends decodes objs and shapes each as get_resource sends it with fields
// (nil: the whole object).
func asAgentSends(t *testing.T, objs string, fields []string) []map[string]any {
	t.Helper()
	var raw []map[string]any
	if err := json.Unmarshal([]byte(objs), &raw); err != nil {
		t.Fatal(err)
	}
	out := make([]map[string]any, len(raw))
	for i, o := range raw {
		out[i] = testenv.AgentK8sObject(o, fields)
	}
	return out
}

// The field lists sent to the agent must cover everything the scans read: the
// result from projected objects equals the result from whole ones. A field a
// parser starts reading without being added to its list fails here instead of
// going silently missing on agents that honour `fields`.
func TestSecretEnvFieldsCoverWhatIsRead(t *testing.T) {
	want := IdentifySecretEnvExposures(asAgentSends(t, apiServerPods, nil), asAgentSends(t, apiServerReplicaSets, nil))
	got := IdentifySecretEnvExposures(
		asAgentSends(t, apiServerPods, secretEnvPodFields),
		asAgentSends(t, apiServerReplicaSets, secretEnvReplicaSetFields),
	)
	if len(want) != 2 {
		t.Fatalf("fixture should give 2 exposures (Deployment api, bare pod; the finished pod is skipped), got %d: %+v", len(want), want)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("projection changed the result:\n got  %+v\n want %+v", got, want)
	}
}

func TestUnusedPVCPodFieldsCoverWhatIsRead(t *testing.T) {
	pvcs := []map[string]any{makePVC("prod", "api-data", "Bound"), makePVC("prod", "reports", "Bound"), makePVC("prod", "old", "Bound")}
	pvs := []map[string]any{
		makePV("pv-api", "Bound", "10Gi", "prod", "api-data"),
		makePV("pv-reports", "Bound", "10Gi", "prod", "reports"),
		makePV("pv-old", "Bound", "10Gi", "prod", "old"),
	}
	want := IdentifyUnusedPVs(asAgentSends(t, apiServerPods, nil), pvcs, pvs)
	got := IdentifyUnusedPVs(asAgentSends(t, apiServerPods, unusedPVCPodFields), pvcs, pvs)
	if len(want) != 1 {
		t.Fatalf("fixture should leave only pv-old unused, got %d", len(want))
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("projection changed the result:\n got  %+v\n want %+v", got, want)
	}
}
