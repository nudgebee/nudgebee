package event

import (
	"encoding/json"
	"errors"
	"fmt"

	"nudgebee/services/forecast/keys"
	"nudgebee/services/relay"
)

// isPVCResizeResolvable reports whether an event takes the PVC resize fix: the volume
// filling alerts, and the disk SLO forecasts and breach alerts.
func isPVCResizeResolvable(aggregationKey string) bool {
	switch aggregationKey {
	case "KubePersistentVolumeFillingUp", "KubernetesVolumeOutOfDiskSpace":
		return true
	}
	return keys.IsDisk(aggregationKey)
}

// errExpansionUnknown is a volume expansion check the cluster could not answer.
var errExpansionUnknown = errors.New("could not read the claim's StorageClass")

// volumeExpansion reads, from the cluster at the moment the fix is applied, the claim's
// StorageClass and whether it allows volume expansion. It is read then, not when the
// alert is raised: an event's labels are written once, so a stored value would still
// refuse the fix after the admin turned expansion on. A seam for tests.
var volumeExpansion = volumeExpansionFromCluster

// checkVolumeExpansion refuses a resize the claim's StorageClass does not allow. A
// cluster that cannot be asked does not block the fix, which has never been checked.
func checkVolumeExpansion(accountId, namespace, claim string) error {
	class, allowed, err := volumeExpansion(accountId, namespace, claim)
	if err != nil {
		return nil
	}
	if !allowed {
		return fmt.Errorf("recommendation: the StorageClass %q of %s/%s does not allow volume expansion (allowVolumeExpansion is not true)", class, namespace, claim)
	}
	return nil
}

func volumeExpansionFromCluster(accountId, namespace, claim string) (string, bool, error) {
	pvcs, err := getK8sResource(accountId, "persistentvolumeclaims", "", "v1", namespace, claim)
	if err != nil || len(pvcs) == 0 {
		return "", false, errExpansionUnknown
	}
	spec, _ := pvcs[0]["spec"].(map[string]any)
	class, _ := spec["storageClassName"].(string)
	if class == "" {
		// The cluster's default class applies, which this check does not resolve.
		return "", false, errExpansionUnknown
	}
	classes, err := getK8sResource(accountId, "storageclasses", "storage.k8s.io", "v1", "", class)
	if err != nil || len(classes) == 0 {
		return class, false, errExpansionUnknown
	}
	allowed, _ := classes[0]["allowVolumeExpansion"].(bool)
	return class, allowed, nil
}

// getK8sResource reads one named resource through the agent's get_resource; namespace
// is empty for a cluster-scoped kind.
func getK8sResource(accountId, resourceType, group, version, namespace, name string) ([]map[string]any, error) {
	params := map[string]any{
		"resource_type":  resourceType,
		"group":          group,
		"version":        version,
		"name":           []string{name},
		"all_namespaces": false,
	}
	if namespace != "" {
		params["namespace"] = []string{namespace}
	}
	block, _, err := relay.ExecuteAndExtractResponse(relay.RelayExecuteRequest{
		Body: relay.ActionExecuteBody{
			AccountID:    accountId,
			ActionName:   "get_resource",
			ActionParams: params,
			Origin:       "services-server",
		},
		NoSinks:        true,
		TimeoutSeconds: 30,
		AgentType:      "k8s",
	})
	if err != nil {
		return nil, err
	}
	items, _ := block["data"].(string)
	if items == "" {
		return nil, nil
	}
	var out []map[string]any
	if err := json.Unmarshal([]byte(items), &out); err != nil {
		return nil, fmt.Errorf("get_resource %s: %w", resourceType, err)
	}
	return out, nil
}
