package k8s

import (
	"reflect"
	"slices"
	"testing"

	"nudgebee/services/internal/testenv"
)

// fullPodSpec references ConfigMaps and Secrets in every form refsFromPodSpec
// reads, next to the fields it doesn't (image, resources, probes, other volumes).
func fullPodSpec(t *testing.T) map[string]interface{} {
	return unmarshalPodSpec(t, `{
		"nodeName": "node-a",
		"serviceAccountName": "web",
		"volumes": [
			{"name": "cfg", "configMap": {"name": "cm-volume"}},
			{"name": "sec", "secret": {"secretName": "secret-volume"}},
			{"name": "proj", "projected": {"sources": [
				{"configMap": {"name": "cm-projected"}},
				{"secret": {"name": "secret-projected"}},
				{"serviceAccountToken": {"path": "token"}}
			]}},
			{"name": "data", "persistentVolumeClaim": {"claimName": "data"}}
		],
		"containers": [{
			"name": "web", "image": "nginx:1.27", "args": ["--port", "8080"],
			"resources": {"limits": {"memory": "1Gi"}},
			"livenessProbe": {"httpGet": {"path": "/healthz", "port": 8080}},
			"env": [
				{"name": "PLAIN", "value": "x"},
				{"name": "FROM_CM", "valueFrom": {"configMapKeyRef": {"name": "cm-env", "key": "k"}}},
				{"name": "FROM_SECRET", "valueFrom": {"secretKeyRef": {"name": "secret-env", "key": "k"}}}
			],
			"envFrom": [{"configMapRef": {"name": "cm-envfrom"}}, {"secretRef": {"name": "secret-envfrom"}}]
		}],
		"initContainers": [{
			"name": "init", "image": "busybox",
			"env": [{"name": "S", "valueFrom": {"secretKeyRef": {"name": "secret-init-env", "key": "k"}}}],
			"envFrom": [{"configMapRef": {"name": "cm-init-envfrom"}}]
		}]
	}`)
}

// The field list sent to the agent must cover everything the parser reads: the
// refs found in a projected object equal those in the whole one. A field the
// parser starts reading without adding it to workloadRefFields fails here
// instead of going silently missing on agents that honour `fields`.
func TestWorkloadRefFieldsCoverWhatIsRead(t *testing.T) {
	src := newTestSource(t)
	template := func() map[string]interface{} {
		return map[string]interface{}{"spec": fullPodSpec(t)}
	}
	objects := map[string]map[string]interface{}{
		"Pod":         {"kind": "Pod", "metadata": map[string]interface{}{"name": "p", "namespace": "app"}, "spec": fullPodSpec(t), "status": map[string]interface{}{"phase": "Running"}},
		"Deployment":  {"kind": "Deployment", "metadata": map[string]interface{}{"name": "d", "namespace": "app"}, "spec": map[string]interface{}{"replicas": 2.0, "template": template()}},
		"StatefulSet": {"kind": "StatefulSet", "metadata": map[string]interface{}{"name": "s", "namespace": "app"}, "spec": map[string]interface{}{"template": template()}},
		"DaemonSet":   {"kind": "DaemonSet", "metadata": map[string]interface{}{"name": "ds", "namespace": "app"}, "spec": map[string]interface{}{"template": template()}},
		"ReplicaSet":  {"kind": "ReplicaSet", "metadata": map[string]interface{}{"name": "rs", "namespace": "app"}, "spec": map[string]interface{}{"template": template()}},
		"Job":         {"kind": "Job", "metadata": map[string]interface{}{"name": "j", "namespace": "app"}, "spec": map[string]interface{}{"template": template()}},
		"CronJob": {"kind": "CronJob", "metadata": map[string]interface{}{"name": "cj", "namespace": "app"}, "spec": map[string]interface{}{
			"schedule": "* * * * *", "jobTemplate": map[string]interface{}{"spec": map[string]interface{}{"template": template()}},
		}},
	}
	for kind, whole := range objects {
		t.Run(kind, func(t *testing.T) {
			// As the agent sends them: snake_cased, projected or not.
			projected := testenv.AgentK8sObject(whole, workloadRefFields(kind))
			whole := testenv.AgentK8sObject(whole, nil)

			wantSpec := src.extractPodTemplateSpec(whole, kind)
			gotSpec := src.extractPodTemplateSpec(projected, kind)
			if gotSpec == nil {
				t.Fatalf("pod spec not reachable in the projection: %v", projected)
			}
			wantCM, wantSecrets, wantKinds := src.refsFromPodSpec(wantSpec)
			gotCM, gotSecrets, gotKinds := src.refsFromPodSpec(gotSpec)
			slices.Sort(wantCM)
			slices.Sort(gotCM)
			slices.Sort(wantSecrets)
			slices.Sort(gotSecrets)
			if len(wantCM) != 5 || len(wantSecrets) != 5 {
				t.Fatalf("fixture lost a reference form: configs %v, secrets %v", wantCM, wantSecrets)
			}
			if !reflect.DeepEqual(gotCM, wantCM) || !reflect.DeepEqual(gotSecrets, wantSecrets) || !reflect.DeepEqual(gotKinds, wantKinds) {
				t.Errorf("projection changed the refs:\n configs %v, want %v\n secrets %v, want %v\n kinds %v, want %v",
					gotCM, wantCM, gotSecrets, wantSecrets, gotKinds, wantKinds)
			}
			if md, _ := projected["metadata"].(map[string]interface{}); md["name"] == nil || md["namespace"] == nil {
				t.Errorf("name/namespace missing: %v", md)
			}
		})
	}
}

// Controller-managed pods are skipped by their owner references, so a Pod's
// projection must keep them.
func TestWorkloadRefFieldsKeepAPodsOwners(t *testing.T) {
	pod := map[string]interface{}{
		"kind": "Pod",
		"metadata": map[string]interface{}{"name": "web-abc-1", "namespace": "app",
			"ownerReferences": []interface{}{map[string]interface{}{"kind": "ReplicaSet", "name": "web-abc"}}},
		"spec": fullPodSpec(t),
	}
	projected := testenv.AgentK8sObject(pod, workloadRefFields("Pod"))
	if !hasOwnerReferences(projected["metadata"].(map[string]interface{})) {
		t.Error("owner references dropped: the pod would be read as bare and duplicate its ReplicaSet's edges")
	}
}
