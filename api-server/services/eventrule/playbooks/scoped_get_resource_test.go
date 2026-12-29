package playbooks

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The enrichers ask the API server for what they show instead of listing the
// whole cluster or namespace and filtering it here.

func TestNodeRunningPodsParams_SelectsTheNode(t *testing.T) {
	p := nodeRunningPodsParams("node-a")
	assert.Equal(t, "spec.nodeName=node-a", p["field_selector"])
	assert.Equal(t, "pods", p["resource_type"])
}

func TestObjectEventsParams_SelectsTheObjectByName(t *testing.T) {
	p := objectEventsParams("web-0", "app")
	assert.Equal(t, "involvedObject.name=web-0", p["field_selector"])
	assert.Equal(t, []string{"app"}, p["namespace"])
	assert.Equal(t, false, p["all_namespaces"])

	clusterScoped := objectEventsParams("node-a", "")
	assert.Equal(t, true, clusterScoped["all_namespaces"])
	assert.Equal(t, "involvedObject.name=node-a", clusterScoped["field_selector"])
}

func TestSubjectEventsParams(t *testing.T) {
	for _, kind := range []string{"Pod", "Node", "Service"} {
		p := subjectEventsParams(kind, "x", "app")
		assert.Equal(t, "involvedObject.name=x", p["field_selector"], kind)
	}
	// A workload's Events are mostly on the ReplicaSets / Pods / Jobs its
	// controllers created, which have other names, so the namespace is listed.
	for _, kind := range []string{"Deployment", "Rollout", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"} {
		p := subjectEventsParams(kind, "api", "app")
		_, selected := p["field_selector"]
		assert.False(t, selected, kind)
	}
}

func TestNodeEventsParams_SelectsTheNodeInDefault(t *testing.T) {
	p := nodeEventsParams("node-a")
	assert.Equal(t, "involvedObject.kind=Node,involvedObject.name=node-a", p["field_selector"])
	assert.Equal(t, []string{"default"}, p["namespace"])
}

func TestNodeEventsSource(t *testing.T) {
	cases := []struct {
		name                        string
		kind, subj, namespace, node string
		want                        int
	}{
		{"no node", "Pod", "web-0", "app", "", nodeEventsNone},
		{"subject is the node", "Node", "node-a", "", "node-a", nodeEventsNone},
		{"pod elsewhere", "Pod", "web-0", "app", "node-a", nodeEventsFetchSeparately},
		{"pod in default: its fetch is narrowed to its name", "Pod", "web-0", "default", "node-a", nodeEventsFetchSeparately},
		{"workload in default: the fetch was the whole namespace", "Deployment", "api", "default", "node-a", nodeEventsInFetch},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, nodeEventsSource(c.kind, c.subj, c.namespace, c.node), c.name)
	}
}

// An agent that predates field_selector support ignores it and returns the
// whole namespace. The client-side filters still produce the subject's rows.
func TestEventFilters_StillNarrowAnUnselectedList(t *testing.T) {
	all := []any{
		k8sEvent("app", "Pod", "web-0", "Warning", "BackOff", "2026-11-18T10:00:00Z", "back-off"),
		k8sEvent("app", "Pod", "web-1", "Warning", "BackOff", "2026-11-18T10:00:00Z", "back-off"),
		k8sEvent("app", "Service", "web-0", "Normal", "Synced", "2026-11-18T10:00:00Z", "synced"),
	}
	assert.Len(t, filterEventsForSubject(all, "Pod", "web-0", "app"), 1)
	assert.Len(t, filterEventsByInvolvedObject(all, "Pod", "web-0", "app"), 1)
	assert.Len(t, filterEventsByInvolvedObject(all, "Any", "web-0", "app"), 2)
}
