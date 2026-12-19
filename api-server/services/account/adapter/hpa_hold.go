package adapter

import (
	"fmt"
	"strings"

	"nudgebee/services/common"
	"nudgebee/services/hpa"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
)

// heldResources are the resources a rightsizing apply can carry.
var heldResources = []string{"cpu", "memory"}

// WithheldResource is one resource an apply left alone because an HPA scales on it.
type WithheldResource struct {
	Container string `json:"container"`
	Resource  string `json:"resource"`
	HPA       string `json:"hpa"`
}

// Tables RecordWithheld can write to.
const (
	RecommendationResolutionTable = "recommendation_resolution"
	EventResolutionTable          = "event_resolution"
)

var loadHold = func(ctx AccountAdapterContext, request ApplyRecommendationRequest) (hpa.Hold, error) {
	if request.Resource.Id == "" {
		return hpa.Hold{}, nil
	}
	return hpa.LoadHold(ctx.GetContext(), request.Recommendation.TenantId, request.Recommendation.CloudAccountId, request.Resource.Id)
}

// withoutHeld returns request with every held resource taken out of Data and of the
// recommendation, and the list of what was taken. The workload row decides, not a
// marker on the payload: the event and PR paths build their payloads from caller
// input, so only the row covers them all.
//
// request is left as it was. Callers record and audit its maps after this runs, and
// those records are meant to show what was submitted.
func withoutHeld(request ApplyRecommendationRequest, hold hpa.Hold) (ApplyRecommendationRequest, []WithheldResource) {
	var withheld []WithheldResource
	data := make(map[string]any, len(request.Data))
	for key, value := range request.Data {
		data[key] = value
		container, ok := value.(map[string]any)
		if !ok {
			continue
		}
		var kept map[string]any
		for _, resource := range heldResources {
			if container[resource] == nil || !hold.Held(key, resource) {
				continue
			}
			if kept == nil {
				kept = make(map[string]any, len(container))
				for k, v := range container {
					kept[k] = v
				}
				data[key] = kept
			}
			delete(kept, resource)
			withheld = append(withheld, WithheldResource{Container: key, Resource: resource, HPA: hold.HPAName()})
		}
	}
	if len(withheld) == 0 {
		return request, nil
	}
	request.Data = data
	if recommendation, ok := request.Recommendation.Recommendation.Object().(map[string]any); ok {
		request.Recommendation.Recommendation = models.NewJsonObject(recommendationWithoutHeld(recommendation, hold))
	}
	return request, withheld
}

// recommendationWithoutHeld handles both payload shapes: a stored recommendation
// lists resource entries per container, a raised PR keeps a cpu and memory key.
func recommendationWithoutHeld(recommendation map[string]any, hold hpa.Hold) map[string]any {
	out := make(map[string]any, len(recommendation))
	for key, value := range recommendation {
		switch container := value.(type) {
		case []any:
			kept := make([]any, 0, len(container))
			for _, item := range container {
				entry, _ := item.(map[string]any)
				resource, _ := entry["resource"].(string)
				if resource == "" || !hold.Held(key, resource) {
					kept = append(kept, item)
				}
			}
			out[key] = kept
		case map[string]any:
			kept := make(map[string]any, len(container))
			for k, v := range container {
				if !hold.Held(key, k) {
					kept[k] = v
				}
			}
			out[key] = kept
		default:
			out[key] = value
		}
	}
	return out
}

// hasResourceChange reports whether a payload still names a container resource.
func hasResourceChange(data map[string]any) bool {
	for _, value := range data {
		if container, ok := value.(map[string]any); ok && (container["cpu"] != nil || container["memory"] != nil) {
			return true
		}
	}
	return false
}

func errAllHeld(hold hpa.Hold) error {
	return fmt.Errorf("recommendation apply rejected: every resource here is held by HPA %s", hold.HPAName())
}

// requestForPullRequest is the request a git adapter acts on. A pull request edits
// only the values it is given, so dropping a held resource leaves it as it is.
func requestForPullRequest(ctx AccountAdapterContext, request ApplyRecommendationRequest) (ApplyRecommendationRequest, []WithheldResource, error) {
	hold, err := loadHold(ctx, request)
	if err != nil {
		return request, nil, err
	}
	applied, withheld := withoutHeld(request, hold)
	if len(withheld) > 0 && !hasResourceChange(applied.Data) {
		return request, nil, errAllHeld(hold)
	}
	return applied, withheld, nil
}

func precheckPullRequest(ctx AccountAdapterContext, request ApplyRecommendationRequest) error {
	if err := refusePullRequestReplicaWrite(ctx, request); err != nil {
		return err
	}
	if request.Recommendation.RuleName != "pod_right_sizing" {
		return nil
	}
	_, _, err := requestForPullRequest(ctx, request)
	return err
}

// withheldMessage is the status message for an apply that left resources alone.
// It returns fallback when there are none.
func withheldMessage(withheld []WithheldResource, fallback string) string {
	if len(withheld) == 0 {
		return fallback
	}
	parts := make([]string, 0, len(withheld))
	for _, w := range withheld {
		parts = append(parts, fmt.Sprintf("%s on %s held by HPA %s", resourceLabel(w.Resource), w.Container, w.HPA))
	}
	return strings.Join(parts, "; ") + "; the rest applied"
}

func resourceLabel(resource string) string {
	if resource == "cpu" {
		return "CPU"
	}
	return resource
}

// RecordWithheld stores what an apply left alone on its resolution, next to the
// payload as submitted, so the record shows both.
func RecordWithheld(ctx AccountAdapterContext, table, resolutionId string, response ApplyRecommendationResponse) {
	if len(response.Withheld) == 0 {
		return
	}
	withheld, err := common.MarshalJson(response.Withheld)
	if err != nil {
		ctx.GetLogger().Error("error recording withheld resources", "error", err, "resolution_id", resolutionId)
		return
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("error recording withheld resources", "error", err, "resolution_id", resolutionId)
		return
	}
	query := fmt.Sprintf(`UPDATE %s SET data = COALESCE(data, '{}'::jsonb) || jsonb_build_object('held_by_hpa', $1::jsonb), status_message = $2 WHERE id = $3`, table)
	if _, err := dbms.Db.Exec(query, string(withheld), withheldMessage(response.Withheld, ""), resolutionId); err != nil {
		ctx.GetLogger().Error("error recording withheld resources", "error", err, "resolution_id", resolutionId)
	}
}

// keepOmitted fills in what the payload left out of one resource. A resource it left
// out entirely stays as it is, and so does a request missing beside a submitted limit.
// A limit missing beside a submitted request is kept empty: that is how the form asks
// to remove the limit.
func keepOmitted(hold hpa.Hold, container, resource string, submitted map[string]any, request, limit any) (any, any, error) {
	if len(submitted) > 0 && asString(request) != "" {
		return request, limit, nil
	}
	currentRequest, currentLimit, err := currentValues(hold, container, resource)
	if err != nil {
		return nil, nil, err
	}
	if len(submitted) == 0 {
		return currentRequest, currentLimit, nil
	}
	return currentRequest, limit, nil
}

// currentValues is what a resource left out of the payload goes to the agent as.
// The agent clears any value it is sent empty, so the only way to leave a resource
// alone is to send what the workload runs with now, and nothing reaches the agent
// without it.
func currentValues(hold hpa.Hold, container, resource string) (request, limit any, err error) {
	request, limit, known := hold.Current(container, resource)
	if known {
		return request, limit, nil
	}
	if hold.Held(container, resource) {
		return nil, nil, fmt.Errorf("recommendation apply rejected: %s on %s is held by HPA %s, and its current value is not known yet, so it can't be kept as it is",
			resourceLabel(resource), container, hold.HPAName())
	}
	return nil, nil, fmt.Errorf("recommendation apply rejected: the current %s values on %s are not known yet, so they can't be kept as they are; trigger a sync for the account and retry",
		resourceLabel(resource), container)
}

// LimitChange is the agent's entry for a container that changes one limit. The agent
// reads an entry as the whole desired state, so every other value goes at what the
// workload runs with now. Keeping the request also means a limit below it would fail
// at the agent, so that is refused here, before an attempt is recorded.
func LimitChange(hold hpa.Hold, container, resource, limit string) (map[string]any, error) {
	entry := map[string]any{"container_name": container}
	for _, r := range heldResources {
		currentRequest, currentLimit, err := currentValues(hold, container, r)
		if err != nil {
			return nil, err
		}
		entry[r+"_request"], entry[r+"_limit"] = currentRequest, currentLimit
	}
	entry[resource+"_limit"] = limit
	if err := validateContainerResources([]any{entry}); err != nil {
		return nil, fmt.Errorf("recommendation apply rejected: %w", err)
	}
	return entry, nil
}

var checkReplicaWrite = func(ctx AccountAdapterContext, accountId string, target hpa.Target, replicas int) error {
	return hpa.CheckReplicaWrite(ctx.GetContext(), ctx.GetLogger(), accountId, target, replicas)
}

// refuseAgentReplicaWrite covers the replica writes that reach the agent through this
// adapter. Abandoned scale-to-zero queues its task as rightsizing_pvc, so a request is
// recognised by what it writes, never by the task's action.
func refuseAgentReplicaWrite(ctx AccountAdapterContext, request ApplyRecommendationRequest) error {
	recommendation := request.Recommendation
	switch {
	case recommendation.Category == "RightSizing" && recommendation.RuleName == "abandoned_resource":
		params, err := WorkloadScaleParams(request.Resource)
		if err != nil {
			return nil // the apply reports this itself
		}
		target, replicas := hpa.ReplicaWriteFromParams(params)
		return checkReplicaWrite(ctx, recommendation.CloudAccountId, target, replicas)
	case recommendation.Category == "EventResolution":
		data, _ := recommendation.Recommendation.Object().(map[string]any)
		if action, _ := data["action_name"].(string); action != hpa.ReplicaWriteAction {
			return nil
		}
		params, _ := data["action_params"].(map[string]any)
		target, replicas := hpa.ReplicaWriteFromParams(params)
		return checkReplicaWrite(ctx, recommendation.CloudAccountId, target, replicas)
	}
	return nil
}

// refusePullRequestReplicaWrite covers a pull request that edits a replica count. The
// HPA overrides that value in the cluster the same as a direct write.
func refusePullRequestReplicaWrite(ctx AccountAdapterContext, request ApplyRecommendationRequest) error {
	recommendation := request.Recommendation
	if recommendation.Category != "RightSizing" || recommendation.RuleName != "replica_right_sizing" {
		return nil
	}
	params, err := WorkloadScaleParams(request.Resource)
	if err != nil {
		return err
	}
	target, _ := hpa.ReplicaWriteFromParams(params)
	return checkReplicaWrite(ctx, recommendation.CloudAccountId, target, hpa.ReplicaCount(request.Data["replica_count"]))
}
