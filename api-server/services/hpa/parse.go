package hpa

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Reasons an account cannot report HPAs, stored as hpa_unsupported_reason.
const (
	reasonAgent = "agent"
	reasonRBAC  = "rbac"
)

// unsupportedError means the agent answered and will keep answering the same way
// until someone upgrades it or changes its RBAC, as opposed to a failure that the
// next run may not see.
type unsupportedError struct {
	reason  string
	message string
}

func (e *unsupportedError) Error() string {
	return fmt.Sprintf("hpa unsupported (%s): %s", e.reason, e.message)
}

// storedHPA is what k8s_workloads.hpa holds. Spec fields only: a row update bumps
// updated_at, and status fields would make that happen on every sync.
type storedHPA struct {
	Name    string         `json:"name"`
	Min     int            `json:"min"`
	Max     int            `json:"max"`
	Metrics []storedMetric `json:"metrics"`
}

// storedMetric is one entry of spec.metrics. Resource is the cpu or memory resource
// for Resource and ContainerResource metrics, and the metric name otherwise. Target
// is a number for Utilization and a quantity string for AverageValue and Value.
type storedMetric struct {
	Type       string `json:"type"`
	Resource   string `json:"resource,omitempty"`
	Container  string `json:"container,omitempty"`
	TargetType string `json:"target_type,omitempty"`
	Target     any    `json:"target,omitempty"`
}

// workloadHPA is one row of the snapshot written to k8s_workloads.
type workloadHPA struct {
	Namespace string    `json:"namespace"`
	Kind      string    `json:"kind"`
	Name      string    `json:"name"`
	HPA       storedHPA `json:"hpa"`
}

// conflict records a workload targeted by more than one HPA.
type conflict struct {
	Namespace, Kind, Name, Kept, Ignored string
}

// agentHPA is the part of an HPA object this sync reads. get_resource returns keys
// in snake_case, whichever agent generation answers.
type agentHPA struct {
	Metadata struct {
		Name            string            `json:"name"`
		Namespace       string            `json:"namespace"`
		Labels          map[string]string `json:"labels"`
		OwnerReferences []struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"owner_references"`
	} `json:"metadata"`
	Spec struct {
		ScaleTargetRef struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"scale_target_ref"`
		MinReplicas *int          `json:"min_replicas"`
		MaxReplicas int           `json:"max_replicas"`
		Metrics     []agentMetric `json:"metrics"`
	} `json:"spec"`
	Status struct {
		CurrentReplicas int `json:"current_replicas"`
		Conditions      []struct {
			Type   string `json:"type"`
			Reason string `json:"reason"`
		} `json:"conditions"`
	} `json:"status"`
}

type agentMetric struct {
	Type              string             `json:"type"`
	Resource          *agentMetricSource `json:"resource"`
	ContainerResource *agentMetricSource `json:"container_resource"`
	Pods              *agentMetricSource `json:"pods"`
	Object            *agentMetricSource `json:"object"`
	External          *agentMetricSource `json:"external"`
}

type agentMetricSource struct {
	Name      string `json:"name"`
	Container string `json:"container"`
	Metric    struct {
		Name string `json:"name"`
	} `json:"metric"`
	Target struct {
		Type               string `json:"type"`
		AverageUtilization *int   `json:"average_utilization"`
		AverageValue       any    `json:"average_value"`
		Value              any    `json:"value"`
	} `json:"target"`
}

// parseResponse turns a relay reply into the cluster's HPAs. Success here is what
// lets the sync null rows, so only a reply read in full counts: a missing finding or
// an item without its identity is an error, never an empty list. An empty list is
// the agent saying so explicitly.
func parseResponse(response map[string]any) ([]agentHPA, error) {
	if err := agentFailure(response); err != nil {
		return nil, err
	}

	raw, err := json.Marshal(response)
	if err != nil {
		return nil, fmt.Errorf("encode reply: %w", err)
	}
	var envelope struct {
		Data struct {
			Findings []struct {
				Evidence []struct {
					Data string `json:"data"`
				} `json:"evidence"`
			} `json:"findings"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("read reply: %w", err)
	}
	if len(envelope.Data.Findings) == 0 || len(envelope.Data.Findings[0].Evidence) == 0 {
		return nil, errors.New("reply has no evidence")
	}

	var blocks []struct {
		Type string `json:"type"`
		Data string `json:"data"`
	}
	if err := json.Unmarshal([]byte(envelope.Data.Findings[0].Evidence[0].Data), &blocks); err != nil {
		return nil, fmt.Errorf("read evidence: %w", err)
	}
	if len(blocks) == 0 || blocks[0].Type != "json" {
		return nil, errors.New("evidence has no json block")
	}

	var hpas []agentHPA
	if err := json.Unmarshal([]byte(blocks[0].Data), &hpas); err != nil {
		return nil, fmt.Errorf("read HPA list: %w", err)
	}
	if hpas == nil {
		return nil, errors.New("HPA list is null")
	}
	for i, h := range hpas {
		if h.Metadata.Name == "" || h.Metadata.Namespace == "" || h.Spec.ScaleTargetRef.Kind == "" || h.Spec.ScaleTargetRef.Name == "" {
			return nil, fmt.Errorf("HPA %d has no name, namespace or scale target", i)
		}
	}
	return hpas, nil
}

// agentFailure reads the two failure envelopes. The Go agent replies
// {"status_code": N, "data": {"error": "..."}} and the legacy agent
// {"data": {"success": false, "msg": "..."}}.
func agentFailure(response map[string]any) error {
	data, ok := response["data"].(map[string]any)
	if !ok {
		return errors.New("reply has no data")
	}
	if message, _ := data["error"].(string); message != "" {
		return classifyFailure(response["status_code"], message)
	}
	if success, present := data["success"].(bool); present && !success {
		message, _ := data["msg"].(string)
		return classifyFailure(response["status_code"], message)
	}
	return nil
}

// classifyFailure separates a lasting condition from a transient one. The agent
// reports a Kubernetes 403 as its own status 500, keeping only the API server's
// message ("... is forbidden: User ... cannot list resource ..."), so the text is
// the signal; the status is matched too for an agent that passes it through.
func classifyFailure(statusCode any, message string) error {
	switch {
	case strings.HasPrefix(message, "action not registered"), strings.Contains(message, "action not found"):
		return &unsupportedError{reason: reasonAgent, message: message}
	case statusCode == float64(403), strings.Contains(message, "is forbidden"):
		return &unsupportedError{reason: reasonRBAC, message: message}
	default:
		return fmt.Errorf("agent error (status %v): %s", statusCode, message)
	}
}

// byTarget keeps one HPA per workload, the first by name, and converts it to the
// stored shape.
func byTarget(hpas []agentHPA) ([]workloadHPA, []conflict) {
	sorted := append([]agentHPA(nil), hpas...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Metadata.Name < sorted[j].Metadata.Name })

	targets := make([]workloadHPA, 0, len(sorted))
	kept := make(map[[3]string]string, len(sorted))
	var conflicts []conflict
	for _, h := range sorted {
		ref := h.Spec.ScaleTargetRef
		key := [3]string{h.Metadata.Namespace, ref.Kind, ref.Name}
		if first, seen := kept[key]; seen {
			conflicts = append(conflicts, conflict{
				Namespace: key[0], Kind: key[1], Name: key[2], Kept: first, Ignored: h.Metadata.Name,
			})
			continue
		}
		kept[key] = h.Metadata.Name
		targets = append(targets, workloadHPA{Namespace: key[0], Kind: key[1], Name: key[2], HPA: stored(h)})
	}
	return targets, conflicts
}

func stored(h agentHPA) storedHPA {
	// The API server defaults minReplicas to 1, so this only covers a reply without it.
	minReplicas := 1
	if h.Spec.MinReplicas != nil {
		minReplicas = *h.Spec.MinReplicas
	}
	metrics := make([]storedMetric, 0, len(h.Spec.Metrics))
	for _, m := range h.Spec.Metrics {
		metrics = append(metrics, storedMetricFrom(m))
	}
	return storedHPA{Name: h.Metadata.Name, Min: minReplicas, Max: h.Spec.MaxReplicas, Metrics: metrics}
}

func storedMetricFrom(m agentMetric) storedMetric {
	out := storedMetric{Type: m.Type}
	var source *agentMetricSource
	switch {
	case m.Resource != nil:
		source = m.Resource
		out.Resource = source.Name
	case m.ContainerResource != nil:
		source = m.ContainerResource
		out.Resource = source.Name
		out.Container = source.Container
	case m.Pods != nil:
		source = m.Pods
	case m.Object != nil:
		source = m.Object
	case m.External != nil:
		source = m.External
	default:
		return out
	}
	if out.Resource == "" {
		out.Resource = source.Metric.Name
	}
	out.TargetType = source.Target.Type
	switch {
	case source.Target.AverageUtilization != nil:
		out.Target = *source.Target.AverageUtilization
	case source.Target.AverageValue != nil:
		out.Target = source.Target.AverageValue
	case source.Target.Value != nil:
		out.Target = source.Target.Value
	}
	return out
}
