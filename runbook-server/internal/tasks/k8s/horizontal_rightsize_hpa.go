package k8s

import (
	"errors"
	"fmt"
	"nudgebee/runbook/internal/tasks/types"
	"nudgebee/runbook/services/relay"
	"strings"
)

const hpaLookupFailedMessage = "couldn't confirm whether an HPA manages this workload, so the scale wasn't sent; try again in a moment"

// refuseHPAManagedScale returns the refusal for setting a workload to replicas, or nil
// when the write can go ahead. A failed lookup refuses, except for a target of 0,
// which a plain HPA leaves alone, and a lookup that can never succeed.
func refuseHPAManagedScale(taskCtx types.TaskContext, accountId, namespace, kind, name string, current, replicas int64) error {
	cmd := fmt.Sprintf("kubectl get hpa -n %s -o json", namespace)
	resp, err := relay.ExecuteRelayJob(taskCtx.GetNewRequestContext(), accountId, relay.RelayJobKubectl, "", cmd, nil)
	if err == nil {
		var list map[string]any
		if list, err = parseKubectlResponse(resp); err == nil {
			return hpaScaleRefusal(list, kind, name, current, replicas)
		}
	}
	taskCtx.GetLogger().Warn("HPA lookup for a replica write failed", "namespace", namespace, "kind", kind, "name", name, "error", err)
	if replicas == 0 || hpaLookupCanNeverSucceed(err) {
		return nil
	}
	return errors.New(hpaLookupFailedMessage)
}

// hpaLookupCanNeverSucceed is a cluster that will keep answering the same way, which
// is not a failed lookup: refusing would block every scale there for good.
func hpaLookupCanNeverSucceed(err error) bool {
	message := err.Error()
	return strings.Contains(message, "is forbidden") || strings.Contains(message, "doesn't have a resource type")
}

// hpaScaleRefusal decides a write against a `kubectl get hpa -o json` list. The HPA
// controller leaves a target at 0 replicas alone and resumes once it is above 0, so
// writes to and from 0 stick, unless the autoscaler scales to 0 itself: an HPA with
// minReplicas 0, or one KEDA owns. Every other write is reverted within one sync. Keep
// in sync with replicaRefusal in api-server/services/hpa, which has the same cases.
func hpaScaleRefusal(list map[string]any, kind, name string, current, replicas int64) error {
	hpa := targetingHPA(list, kind, name)
	if hpa == nil {
		return nil
	}
	metadata, _ := hpa["metadata"].(map[string]any)
	spec, _ := hpa["spec"].(map[string]any)
	hpaName, _ := metadata["name"].(string)
	minReplicas := int64(1)
	if value, ok := spec["minReplicas"].(float64); ok {
		minReplicas = int64(value)
	}
	if replicas == 0 {
		if scaler := zeroScaler(metadata, hpaName, minReplicas); scaler != "" {
			return fmt.Errorf("scaled to zero by %s itself; a manual scale to 0 would be undone", scaler)
		}
		return nil
	}
	if current == 0 {
		return nil
	}
	maxReplicas, _ := spec["maxReplicas"].(float64)
	return fmt.Errorf("managed by HPA %s (min %d, max %d): scaling here would be reverted by the HPA; change its min/max instead",
		hpaName, minReplicas, int64(maxReplicas))
}

// targetingHPA finds the HPA on the workload, the first by name when there are several.
func targetingHPA(list map[string]any, kind, name string) map[string]any {
	items, _ := list["items"].([]any)
	var found map[string]any
	foundName := ""
	for _, item := range items {
		hpa, _ := item.(map[string]any)
		spec, _ := hpa["spec"].(map[string]any)
		ref, _ := spec["scaleTargetRef"].(map[string]any)
		refKind, _ := ref["kind"].(string)
		refName, _ := ref["name"].(string)
		if refName != name || !strings.EqualFold(refKind, kind) {
			continue
		}
		metadata, _ := hpa["metadata"].(map[string]any)
		hpaName, _ := metadata["name"].(string)
		if found == nil || hpaName < foundName {
			found, foundName = hpa, hpaName
		}
	}
	return found
}

func zeroScaler(metadata map[string]any, hpaName string, minReplicas int64) string {
	owners, _ := metadata["ownerReferences"].([]any)
	for _, item := range owners {
		owner, _ := item.(map[string]any)
		if ownerKind, _ := owner["kind"].(string); ownerKind == "ScaledObject" {
			ownerName, _ := owner["name"].(string)
			return "KEDA ScaledObject " + ownerName
		}
	}
	labels, _ := metadata["labels"].(map[string]any)
	if managedBy, _ := labels["app.kubernetes.io/managed-by"].(string); managedBy == "keda-operator" {
		return "KEDA ScaledObject " + hpaName
	}
	if minReplicas == 0 {
		return "HPA " + hpaName
	}
	return ""
}
