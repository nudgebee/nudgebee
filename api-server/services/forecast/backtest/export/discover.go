package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// discoveryNote is recorded in every fixture's metadata.
const discoveryNote = "kube-state-metrics owner chain: kube_pod_owner, then kube_replicaset_owner for Deployments"

// workload is one Deployment, StatefulSet or DaemonSet seen during the span, with every
// pod it owned in that span and what its containers were limited on.
type workload struct {
	Namespace, Kind, Name string
	Pods                  []string
	// CPULimited says some container of some pod had a CPU limit.
	CPULimited bool
	// MemoryContainers are the containers that had a memory limit.
	MemoryContainers []string
}

// discover finds the workloads from kube-state-metrics alone, the way the knowledge
// graph resolves pod owners, because the exporter has no Nudgebee database: production
// lists a workload's pods from the collector's k8s_pods inventory instead. A pod owned
// by a ReplicaSet belongs to the ReplicaSet's Deployment; a ReplicaSet with no
// Deployment, a Job and a bare pod are left out (Evaluate treats an unknown kind as a
// Deployment, so they would have no pods there either).
func discover(ctx context.Context, c promClient, cluster, namespace string, start, end time.Time) ([]workload, error) {
	span := fmt.Sprintf("[%ds]", int(end.Sub(start).Seconds()))
	sel := func(extra ...string) string {
		parts := []string{}
		if cluster != "" {
			parts = append(parts, cluster)
		}
		if namespace != "" {
			parts = append(parts, fmt.Sprintf(`namespace=%q`, namespace))
		}
		return "{" + strings.Join(append(parts, extra...), ", ") + "}"
	}

	owners, err := c.query(ctx, `max by (namespace, pod, owner_kind, owner_name) (max_over_time(kube_pod_owner`+
		sel(`owner_kind=~"ReplicaSet|StatefulSet|DaemonSet"`)+span+`))`, end)
	if err != nil {
		return nil, fmt.Errorf("pod owners: %w", err)
	}
	replicaSets, err := c.query(ctx, `max by (namespace, replicaset, owner_name) (max_over_time(kube_replicaset_owner`+
		sel(`owner_kind="Deployment"`)+span+`))`, end)
	if err != nil {
		return nil, fmt.Errorf("replicaset owners: %w", err)
	}
	limits, err := c.query(ctx, `max by (namespace, pod, container, resource) (max_over_time(kube_pod_container_resource_limits`+
		sel(`resource=~"cpu|memory"`)+span+`))`, end)
	if err != nil {
		return nil, fmt.Errorf("limits: %w", err)
	}

	deploymentOf := map[[2]string]string{}
	for _, s := range replicaSets {
		deploymentOf[[2]string{s.Metric["namespace"], s.Metric["replicaset"]}] = s.Metric["owner_name"]
	}
	type key struct{ ns, kind, name string }
	byKey := map[key]*workload{}
	podOwner := map[[2]string]*workload{}
	for _, s := range owners {
		ns, pod, kind, name := s.Metric["namespace"], s.Metric["pod"], s.Metric["owner_kind"], s.Metric["owner_name"]
		if kind == "ReplicaSet" {
			if name = deploymentOf[[2]string{ns, name}]; name == "" {
				continue
			}
			kind = "Deployment"
		}
		k := key{ns, strings.ToLower(kind), name}
		w := byKey[k]
		if w == nil {
			w = &workload{Namespace: ns, Kind: k.kind, Name: name}
			byKey[k] = w
		}
		if podOwner[[2]string{ns, pod}] == nil {
			w.Pods = append(w.Pods, pod)
			podOwner[[2]string{ns, pod}] = w
		}
	}
	memory := map[*workload]map[string]bool{}
	for _, s := range limits {
		w := podOwner[[2]string{s.Metric["namespace"], s.Metric["pod"]}]
		if w == nil || len(s.Values) == 0 || s.Values[0] <= 0 {
			continue
		}
		switch s.Metric["resource"] {
		case "cpu":
			w.CPULimited = true
		case "memory":
			if s.Metric["container"] == "" {
				continue
			}
			if memory[w] == nil {
				memory[w] = map[string]bool{}
			}
			memory[w][s.Metric["container"]] = true
		}
	}

	out := make([]workload, 0, len(byKey))
	for _, w := range byKey {
		for c := range memory[w] {
			w.MemoryContainers = append(w.MemoryContainers, c)
		}
		sort.Strings(w.MemoryContainers)
		sort.Strings(w.Pods)
		out = append(out, *w)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Kind < b.Kind
	})
	return out, nil
}
