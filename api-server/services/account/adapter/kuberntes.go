package adapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/samber/lo"
)

const (
	MEMORY_BASE_MAGNITUDE = 1024
	KiB                   = MEMORY_BASE_MAGNITUDE
	MiB                   = KiB * 1024
	GiB                   = MiB * 1024
	TiB                   = GiB * 1024
)

type kuberntesAdapter struct {
}

// memoryQuantitySuffixes maps Kubernetes memory quantity suffixes to their byte
// multiplier. Binary (Ki/Mi/...) always end in "i", so they never collide with
// the SI single-letter forms; the milli suffix "m" is intentionally absent so a
// CPU quantity like "91m" is not mistaken for a memory value.
var memoryQuantitySuffixes = []struct {
	suffix string
	mult   float64
}{
	{"Ei", float64(TiB) * 1024 * 1024}, {"Pi", float64(TiB) * 1024}, {"Ti", TiB}, {"Gi", GiB}, {"Mi", MiB}, {"Ki", KiB},
	{"E", 1e18}, {"P", 1e15}, {"T", 1e12}, {"G", 1e9}, {"M", 1e6}, {"k", 1e3},
}

// parseMemoryQuantityToBytes parses a Kubernetes memory quantity string
// (e.g. "338077Ki", "500Mi", "1.5Gi", "346190848") into a byte count. It
// returns ok=false for CPU-style quantities (e.g. "91m") and any input that is
// not a recognizable memory quantity, so callers can leave those untouched.
func parseMemoryQuantityToBytes(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	for _, u := range memoryQuantitySuffixes {
		if strings.HasSuffix(s, u.suffix) {
			n, err := strconv.ParseFloat(strings.TrimSpace(s[:len(s)-len(u.suffix)]), 64)
			if err != nil {
				return 0, false
			}
			return n * u.mult, true
		}
	}
	// No suffix: a plain byte count.
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// FormatMemoryQuantity renders one memory value the way a rightsizing pull
// request writes it (see applyMemoryUnit), so text shown to the code agent uses
// the same units as the values file it edits.
func FormatMemoryQuantity(v any) any { return applyMemoryUnit(v) }

// applyMemoryUnit renders a memory value as a compact Kubernetes quantity string
// (e.g. "331Mi", "1.5Gi"). It accepts a raw byte count (float64/int, as carried
// by the recommendation pipeline and the UI "Create PR" path) or an already
// unit-suffixed quantity string (e.g. "338077Ki", as produced by the
// AutoOptimize path). Unrecognized inputs are returned unchanged so non-memory
// quantities (e.g. CPU "91m") pass through.
func applyMemoryUnit(unit any) any {
	if unit == nil {
		return nil
	}

	var bytes float64
	switch v := unit.(type) {
	case float64:
		bytes = v
	case int:
		bytes = float64(v)
	case int64:
		bytes = float64(v)
	case string:
		b, ok := parseMemoryQuantityToBytes(v)
		if !ok {
			return unit
		}
		bytes = b
	default:
		return unit
	}

	unitInt := int(bytes)
	switch {
	case unitInt >= TiB:
		// Round to 1 decimal place for values equal to or greater than Ti
		return fmt.Sprintf("%.1fTi", float64(unitInt)/TiB)
	case unitInt >= GiB:
		// Round to 1 decimal place for values equal to or greater than Gi
		return fmt.Sprintf("%.1fGi", float64(unitInt)/GiB)
	case unitInt >= MiB:
		return fmt.Sprintf("%dMi", int(math.Ceil(float64(unitInt)/MiB)))
	default:
		return fmt.Sprintf("%dKi", unitInt/KiB)
	}
}

// Resource sanity bounds. They catch unit-scale mistakes (a MiB value applied as
// bytes, or millicores applied as whole cores) before they reach the cluster and
// brick the workload — e.g. the "160.79 MiB sent unitless -> 160790m (~160
// bytes)" apply that OOM-killed a pod. They are deliberately wide: nothing
// legitimate in this product runs below 1Mi of memory or above 128 CPU cores per
// container, so a violation is a bug, not a real resource decision.
const (
	minMemoryBytes = float64(MiB)     // 1Mi floor
	maxMemoryBytes = float64(TiB) * 2 // 2Ti ceiling
	maxCPUCores    = 128.0
)

// cpuQuantityToCores parses a Kubernetes CPU quantity ("500m", "0.5", "2") into a
// core count. ok=false for empty or unparseable input.
func cpuQuantityToCores(v any) (float64, bool) {
	s := strings.TrimSpace(asString(v))
	if s == "" {
		return 0, false
	}
	if strings.HasSuffix(s, "m") {
		n, err := strconv.ParseFloat(strings.TrimSuffix(s, "m"), 64)
		if err != nil {
			return 0, false
		}
		return n / 1000.0, true
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// validateContainerResources rejects physically implausible cpu/memory
// quantities in the agent_task payload. Empty (unset) fields are skipped; a
// non-empty field that is unparseable or outside its bounds is an error. This is
// the last line of defense against a unit bug in any upstream caller — it runs on
// the exact normalized values the agent will patch, so it holds even if a future
// path bypasses the UI/applyMemoryUnit normalization.
func validateContainerResources(containers []any) error {
	for _, c := range containers {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		name := asString(cm["container_name"])
		for _, field := range []string{"memory_request", "memory_limit"} {
			raw := asString(cm[field])
			if raw == "" {
				continue
			}
			bytes, ok := parseMemoryQuantityToBytes(raw)
			if !ok {
				return fmt.Errorf("container %q: %s %q is not a valid memory quantity", name, field, raw)
			}
			if bytes < minMemoryBytes {
				return fmt.Errorf("container %q: %s %q is below the 1Mi floor — likely a unit error", name, field, raw)
			}
			if bytes > maxMemoryBytes {
				return fmt.Errorf("container %q: %s %q exceeds the 2Ti ceiling — likely a unit error", name, field, raw)
			}
		}
		for _, field := range []string{"cpu_request", "cpu_limit"} {
			raw := asString(cm[field])
			if raw == "" {
				continue
			}
			cores, ok := cpuQuantityToCores(raw)
			if !ok {
				return fmt.Errorf("container %q: %s %q is not a valid cpu quantity", name, field, raw)
			}
			if cores <= 0 {
				return fmt.Errorf("container %q: %s %q must be greater than 0", name, field, raw)
			}
			if cores > maxCPUCores {
				return fmt.Errorf("container %q: %s %q exceeds %.0f cores — likely a unit error", name, field, raw, maxCPUCores)
			}
		}
		// Kubernetes refuses a request above its limit, so the agent's patch would
		// fail after the recommendation is already marked in progress. Checked only
		// when both are in the payload: the bounds above have already parsed them.
		memRequest, _ := parseMemoryQuantityToBytes(asString(cm["memory_request"]))
		memLimit, _ := parseMemoryQuantityToBytes(asString(cm["memory_limit"]))
		if memRequest > 0 && memLimit > 0 && memRequest > memLimit {
			return fmt.Errorf("container %q: memory_request %q is above memory_limit %q", name, asString(cm["memory_request"]), asString(cm["memory_limit"]))
		}
		cpuRequest, _ := cpuQuantityToCores(asString(cm["cpu_request"]))
		cpuLimit, _ := cpuQuantityToCores(asString(cm["cpu_limit"]))
		if cpuRequest > 0 && cpuLimit > 0 && cpuRequest > cpuLimit {
			return fmt.Errorf("container %q: cpu_request %q is above cpu_limit %q", name, asString(cm["cpu_request"]), asString(cm["cpu_limit"]))
		}
	}
	return nil
}

func generateAgentTask(ctx AccountAdapterContext, recommendation models.Recommendation, action string, actionParams map[string]any, source string) (string, error) {
	return generateAgentTaskWithStatus(ctx, recommendation, action, actionParams, source, "TODO")
}

// generateAgentTaskWithStatus inserts an agent_task with an explicit status.
// Status "TODO" lets the in-cluster legacy agent pick it up; "PROCESSING" (in
// the agent's IGNORE_STATUS) makes the agent skip it so api-server can process
// it itself — used by the in-place rightsizing path, which later finalizes the
// task to COMPLETED or resets it to TODO for the legacy rollout fallback.
func generateAgentTaskWithStatus(ctx AccountAdapterContext, recommendation models.Recommendation, action string, actionParams map[string]any, source string, status string) (string, error) {
	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return "", err
	}

	jsonActionParams, err := common.MarshalJson(actionParams)
	if err != nil {
		return "", err
	}

	taskId := uuid.New().String()

	recommendationSource := "recommendation"
	if source != "" {
		recommendationSource = source
	}

	_, err = manager.Db.Exec("INSERT INTO agent_task (cloud_account_id, tenant, status, action, payload, source, source_id, resoruce_id, id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)", recommendation.CloudAccountId, recommendation.TenantId, status, action, string(jsonActionParams), recommendationSource, recommendation.Id, recommendation.ResourceId, taskId)
	if err != nil {
		ctx.GetLogger().Error("failed to insert agent task", "error", err)
		return "", err
	}
	return taskId, nil
}

// WorkloadScaleParams names the workload a replica write targets, with a count of
// 0 for callers to change. The resource row is the workload itself, so its own name and type
// are the target; the pod-shaped meta keys are read first for rows that carry
// them. A task without a name or namespace is refused here rather than queued,
// because the agent rejects it and the resolution then sits In Progress.
func WorkloadScaleParams(resource models.Resource) (map[string]any, error) {
	meta, _ := resource.Meta.Object().(map[string]any)
	str := func(v any) string {
		s, _ := v.(string)
		return s
	}
	name := str(meta["controller"])
	if name == "" && resource.Name != nil {
		name = *resource.Name
	}
	kind := str(meta["controllerKind"])
	if kind == "" && resource.Type != nil {
		kind = *resource.Type
	}
	namespace := str(meta["namespace"])
	if name == "" || namespace == "" {
		return nil, fmt.Errorf("replica write: workload name and namespace are required, got name=%q namespace=%q", name, namespace)
	}
	return map[string]any{
		"name":          name,
		"namespace":     namespace,
		"kind":          kind,
		"replica_count": 0,
	}, nil
}

// podRightSizingPlan is a pod_right_sizing apply reduced to what the agent will
// be asked to patch, once every refusal that can be decided up front has passed.
type podRightSizingPlan struct {
	resourceMeta         map[string]any
	containers           []any
	containerAnnotations []map[string]string
	// submitted holds one line per container with the values as they arrived,
	// logged when the apply goes ahead.
	submitted []string
	// applied is the payload without the resources an HPA holds, and withheld says
	// which those were.
	applied  map[string]any
	withheld []WithheldResource
}

// buildPodRightSizingPlan turns the request into that plan, or returns the
// reason it is refused. It writes nothing and queues nothing, so it serves both
// the apply itself and PrecheckApply, which callers run before they record an
// attempt.
func buildPodRightSizingPlan(ctx AccountAdapterContext, request ApplyRecommendationRequest) (podRightSizingPlan, error) {
	if request.Resource.Id == "" {
		return podRightSizingPlan{}, fmt.Errorf("rule is not supported for empty respurce id")
	}
	containers := []any{}
	resourceMeta := request.Resource.Meta.Object().(map[string]any)
	resourceMeta["controller"] = lo.FromPtr(request.Resource.Name)
	containerAnnotations := []map[string]string{}
	submitted := []string{}
	hold, err := loadHold(ctx, request)
	if err != nil {
		return podRightSizingPlan{}, fmt.Errorf("recommendation apply rejected: %w", err)
	}
	applied, withheld := withoutHeld(request, hold)
	for key, value := range applied.Data {
		resourceData, ok := value.(map[string]any)
		if !ok {
			continue
		}
		// Skip non-container keys (e.g. cloud_resourse, card_id, id, accountId, container_name)
		if resourceData["cpu"] == nil && resourceData["memory"] == nil {
			continue
		}
		// Resolve the cpu/memory sub-maps once with comma-ok. Reads from a nil
		// map are safe in Go, so the per-field accesses below can't panic even
		// when a sub-map is absent or the wrong shape (previously each access
		// was an unchecked resourceData["cpu"].(map[string]any) assertion).
		cpuData, _ := resourceData["cpu"].(map[string]any)
		memData, _ := resourceData["memory"].(map[string]any)
		submitted = append(submitted, fmt.Sprintf("applying recommendation: %s, %s, %s, %s, %v, %v, %v, %v",
			resourceMeta["namespace"], resourceMeta["controller"], resourceMeta["controllerKind"],
			key,
			cpuData["request"],
			cpuData["limit"],
			memData["request"],
			memData["limit"]))
		recObj, isRecMap := request.Recommendation.Recommendation.Object().(map[string]any)
		if !isRecMap {
			continue
		}
		recommendationList, _ := recObj[key].([]any)
		var cpuAllocated map[string]any
		var memAllocated map[string]any
		for i := range recommendationList {
			item, ok := recommendationList[i].(map[string]any)
			if !ok {
				continue
			}
			resource, ok := item["resource"].(string)
			if !ok {
				continue
			}
			switch resource {
			case "cpu":
				if allocated, ok := item["allocated"].(map[string]any); ok {
					cpuAllocated = allocated
				}
			case "memory":
				if allocated, ok := item["allocated"].(map[string]any); ok {
					memAllocated = allocated
				}
			}
		}
		// Normalize the requested memory to a compact Kubernetes quantity
		// (e.g. "161Mi") before it reaches the agent. The UI sends memory as a
		// unit-suffixed string ("160.79Mi") and the server-side pipeline sends a
		// raw byte count; applyMemoryUnit renders both to a valid quantity. Sent
		// verbatim, a bare number is read by Kubernetes as *bytes* — 160.79 lands
		// as "160790m" (~160 bytes) and OOM-kills the pod. CPU is a valid quantity
		// as bare cores, so it passes through untouched.
		memRequest := applyMemoryUnit(memData["request"])
		memLimit := applyMemoryUnit(memData["limit"])
		allocatedMemRequest := applyMemoryUnit(memAllocated["request"])
		allocatedMemLimit := applyMemoryUnit(memAllocated["limit"])
		allocatedCpuRequest := applyMemoryUnit(cpuAllocated["request"])
		allocatedCpuLimit := applyMemoryUnit(cpuAllocated["limit"])
		cpuRequest, cpuLimit, err := keepOmitted(hold, key, "cpu", cpuData, cpuData["request"], cpuData["limit"])
		if err != nil {
			return podRightSizingPlan{}, err
		}
		memRequest, memLimit, err = keepOmitted(hold, key, "memory", memData, memRequest, memLimit)
		if err != nil {
			return podRightSizingPlan{}, err
		}
		annotation := map[string]any{
			"cpu_request":         cpuRequest,
			"cpu_limit":           cpuLimit,
			"prev_cpu_request":    allocatedCpuRequest,
			"prev_cpu_limit":      allocatedCpuLimit,
			"memory_request":      memRequest,
			"memory_limit":        memLimit,
			"prev_memory_request": allocatedMemRequest,
			"prev_memory_limit":   allocatedMemLimit,
		}
		contianerAnnotation := getAnnotationDict(key, annotation)
		containerAnnotations = append(containerAnnotations, contianerAnnotation)
		containers = append(containers, map[string]any{
			"cpu_limit":      cpuLimit,
			"cpu_request":    cpuRequest,
			"memory_limit":   memLimit,
			"container_name": key,
			"memory_request": memRequest,
		})
	}
	// An empty or junk-only payload (e.g. the {} the @finops apply tool
	// substitutes when the model omits data) yields zero containers; letting
	// it continue would create a no-op agent task while the recommendation
	// goes InProgress and looks resolved. Reject it instead.
	if len(containers) == 0 {
		if len(withheld) > 0 {
			return podRightSizingPlan{}, errAllHeld(hold)
		}
		return podRightSizingPlan{}, fmt.Errorf("recommendation apply rejected: payload contains no container resource changes")
	}
	// Reject a physically implausible apply (e.g. a value mangled by a unit
	// bug) before it reaches the agent, instead of silently bricking the
	// workload. Runs on the normalized quantities the agent will actually patch,
	// so it guards both the in-place and legacy rollout paths below.
	if err := validateContainerResources(containers); err != nil {
		return podRightSizingPlan{}, fmt.Errorf("recommendation apply rejected: %w", err)
	}
	// Then the same question against this cluster: is there a node that could
	// take the new pod at all? A request nothing can schedule leaves the
	// workload Pending with the old pod already gone, so it is refused here —
	// the one place every pod_right_sizing apply passes through, whoever
	// produced the number (the stored krr recommendation, the event card's own
	// calculation, or a value typed into the form).
	//
	// The workload name comes from the typed field rather than back out of
	// resourceMeta: asString would render a *string there as its address, a
	// name that matches no pod and so switches this check off without a trace.
	if err := validateSchedulableMemory(ctx, request.Recommendation.CloudAccountId,
		strings.TrimSpace(asString(resourceMeta["namespace"])),
		strings.TrimSpace(lo.FromPtr(request.Resource.Name)),
		containers); err != nil {
		return podRightSizingPlan{}, fmt.Errorf("recommendation apply rejected: %w", err)
	}
	return podRightSizingPlan{
		resourceMeta:         resourceMeta,
		containers:           containers,
		containerAnnotations: containerAnnotations,
		submitted:            submitted,
		applied:              applied.Data,
		withheld:             withheld,
	}, nil
}

// PrecheckApply reports a refusal the adapter can see before anything is
// recorded or queued. A pod_right_sizing apply and a replica write have such
// refusals; every other rule passes straight through.
func (k *kuberntesAdapter) PrecheckApply(ctx AccountAdapterContext, request ApplyRecommendationRequest) error {
	if err := refuseAgentReplicaWrite(ctx, request); err != nil {
		return err
	}
	if request.Recommendation.RuleName != "pod_right_sizing" {
		return nil
	}
	_, err := buildPodRightSizingPlan(ctx, request)
	return err
}

func (k *kuberntesAdapter) ApplyRecommendation(ctx AccountAdapterContext, request ApplyRecommendationRequest, existingRecommendations []models.RecommendationResolution, recommendResolutionId string) (ApplyRecommendationResponse, error) {
	if err := refuseAgentReplicaWrite(ctx, request); err != nil {
		return ApplyRecommendationResponse{}, err
	}
	recommendationSource := "recommendation"
	if request.ProviderConfig["recommendation_source"] != nil {
		recommendationSource = request.ProviderConfig["recommendation_source"].(string)
	}
	switch {
	case request.Recommendation.Category == "RightSizing" && request.Recommendation.RuleName == "abandoned_resource":
		params, err := WorkloadScaleParams(request.Resource)
		if err != nil {
			return ApplyRecommendationResponse{}, err
		}
		ctx.GetLogger().Info(fmt.Sprintf("applying abandoned_resource recommendation: %s, %s, %s",
			params["namespace"], params["name"], params["kind"]))

		taskId, err := generateAgentTask(ctx, request.Recommendation, "rightsizing_pvc", map[string]any{
			"action_name":   "replica_rightsizing",
			"action_params": params,
		}, recommendationSource)
		if err != nil {
			return ApplyRecommendationResponse{}, fmt.Errorf("failed to generate agent task: %w", err)
		}
		return ApplyRecommendationResponse{
			Data:                     request.Data,
			Status:                   RecommendationResolutionStatusInProgress,
			ResolutionType:           RecommendationResolutionTypeDeploymentChange,
			ResolutionTypeRefrenceId: taskId,
		}, nil
	case request.Recommendation.RuleName == "pod_right_sizing":
		plan, err := buildPodRightSizingPlan(ctx, request)
		if err != nil {
			return ApplyRecommendationResponse{}, err
		}
		for _, line := range plan.submitted {
			ctx.GetLogger().Info(line)
		}
		resourceMeta, containers, containerAnnotations := plan.resourceMeta, plan.containers, plan.containerAnnotations
		containerChanges := map[string]any{
			"container_changes": containerAnnotations,
		}
		var finalAnnotation map[string]any
		finalAnnotation = getDefaultAnnotations(request.Recommendation.Id, ctx.GetSecurityContext().GetUserId())
		finalAnnotation = lo.Assign(finalAnnotation, containerChanges)
		annotationJson, err := json.Marshal(finalAnnotation)
		if err != nil {
			return ApplyRecommendationResponse{}, fmt.Errorf("failed to marshal annotation: %w", err)
		}

		agentTaskPayload := map[string]any{
			"action_name": "rightsizing_resource",
			"action_params": map[string]any{
				"kind":        resourceMeta["controllerKind"],
				"name":        resourceMeta["controller"],
				"namespace":   resourceMeta["namespace"],
				"containers":  containers,
				"annotations": map[string]string{"recommendation_apply.vertical-scaler": string(annotationJson)},
			},
		}

		// Zero-downtime path: when in_place is requested and the cluster supports
		// it (>= 1.35), create the agent_task as PROCESSING (the legacy agent
		// skips it) and resize the running pods in place from api-server. On
		// success the task is finalized COMPLETED; if in-place is infeasible the
		// task is reset to TODO so the legacy rollout path applies it normally.
		inPlace, _ := request.ProviderConfig["in_place"].(bool)
		if inPlace && clusterSupportsInPlaceResize(ctx, request.Recommendation.CloudAccountId) {
			taskId, err := generateAgentTaskWithStatus(ctx, request.Recommendation, "rightsizing_resource", agentTaskPayload, recommendationSource, "PROCESSING")
			if err != nil {
				return ApplyRecommendationResponse{}, fmt.Errorf("failed to generate agent task: %w", err)
			}
			accountId := request.Recommendation.CloudAccountId
			kind, _ := resourceMeta["controllerKind"].(string)
			name, _ := resourceMeta["controller"].(string)
			ns, _ := resourceMeta["namespace"].(string)
			logger := ctx.GetLogger()
			go runInPlaceRightsizing(logger, accountId, taskId, kind, name, ns, containers)
			return ApplyRecommendationResponse{
				Data:                     plan.applied,
				Status:                   RecommendationResolutionStatusInProgress,
				ResolutionType:           RecommendationResolutionTypeDeploymentChange,
				ResolutionTypeRefrenceId: taskId,
				StatusMessage:            withheldMessage(plan.withheld, "Applying in-place (no restart)"),
				Withheld:                 plan.withheld,
			}, nil
		}

		taskId, err := generateAgentTask(ctx, request.Recommendation, "rightsizing_resource", agentTaskPayload, recommendationSource)
		if err != nil {
			return ApplyRecommendationResponse{}, fmt.Errorf("failed to generate agent task: %w", err)
		}
		return ApplyRecommendationResponse{
			Data:                     plan.applied,
			Status:                   RecommendationResolutionStatusInProgress,
			ResolutionType:           RecommendationResolutionTypeDeploymentChange,
			ResolutionTypeRefrenceId: taskId,
			StatusMessage:            withheldMessage(plan.withheld, ""),
			Withheld:                 plan.withheld,
		}, nil

	case request.Recommendation.Category == "RightSizing" && request.Recommendation.RuleName == "unused_pvc":
		existingRecommendation := request.Recommendation.Recommendation.Object().(map[string]any)
		ctx.GetLogger().Info("Applying recommendation: %s", existingRecommendation["metadata"].(map[string]any)["name"])

		taskId, err := generateAgentTask(ctx, request.Recommendation, "volume_delete", map[string]any{
			"action_name": "volume_delete",
			"action_params": map[string]any{
				"name": existingRecommendation["metadata"].(map[string]any)["name"],
			},
		}, recommendationSource)
		if err != nil {
			return ApplyRecommendationResponse{}, fmt.Errorf("failed to generate agent task: %w", err)
		}
		return ApplyRecommendationResponse{
			Data:                     request.Data,
			Status:                   RecommendationResolutionStatusInProgress,
			ResolutionType:           RecommendationResolutionTypeDeploymentChange,
			ResolutionTypeRefrenceId: taskId,
		}, nil

	case request.Recommendation.Category == "RightSizing" && request.Recommendation.RuleName == "pv_rightsize":
		existingRecommendation := request.Recommendation.Recommendation.Object().(map[string]any)
		recommendedSizeAny := request.Data["recommendedSize"]
		recommendedSize := 0.0
		if recommendedSizeAny != nil {
			switch recommendedSize1 := recommendedSizeAny.(type) {
			case float64:
				recommendedSize = recommendedSize1
			case int:
				recommendedSize = float64(recommendedSize1)
			case string:
				recommendedSize2, err := strconv.ParseFloat(recommendedSize1, 64)
				if err != nil {
					return ApplyRecommendationResponse{}, fmt.Errorf("failed to parse recommendedSize: %w", err)
				}
				recommendedSize = recommendedSize2
			}
		}

		if recommendedSize == 0 {
			return ApplyRecommendationResponse{}, errors.New("recommendedSize is 0")
		}

		currentSize := 0.0
		if existingRecommendation["spec"].(map[string]any)["capacity"].(map[string]any)["storage"] != nil {
			currentSizeStr := existingRecommendation["spec"].(map[string]any)["capacity"].(map[string]any)["storage"].(string)
			currentSizeStr = strings.ToLower(currentSizeStr)

			if strings.HasSuffix(currentSizeStr, "gi") {
				currentSizeStr = strings.TrimSuffix(currentSizeStr, "gi")
			} else if strings.HasSuffix(currentSizeStr, "gb") {
				currentSizeStr = strings.TrimSuffix(currentSizeStr, "gb")
			} else {
				return ApplyRecommendationResponse{}, fmt.Errorf("unsupported unit: %s", currentSizeStr)
			}
			currentSize1, err := strconv.ParseFloat(currentSizeStr, 64)
			if err != nil {
				return ApplyRecommendationResponse{}, fmt.Errorf("failed to parse currentSize: %w", err)
			}
			currentSize = currentSize1
		}

		if currentSize == recommendedSize {
			return ApplyRecommendationResponse{
				Data:                     request.Data,
				Status:                   RecommendationResolutionStatusSuccess,
				ResolutionType:           RecommendationResolutionTypeDeploymentChange,
				ResolutionTypeRefrenceId: "",
			}, nil
		}

		ctx.GetLogger().Info(fmt.Sprintf("Applying recommendation: %s, %s, %f, existing size: %f",
			existingRecommendation["spec"].(map[string]any)["claimRef"].(map[string]any)["name"],
			existingRecommendation["spec"].(map[string]any)["claimRef"].(map[string]any)["namespace"],
			recommendedSize, currentSize))

		taskId, err := generateAgentTask(ctx, request.Recommendation, "rightsize_pvc", map[string]any{
			"action_name": "rightsize_pvc",
			"action_params": map[string]any{
				"name":      existingRecommendation["spec"].(map[string]any)["claimRef"].(map[string]any)["name"],
				"namespace": existingRecommendation["spec"].(map[string]any)["claimRef"].(map[string]any)["namespace"],
				"size":      fmt.Sprintf("%fGi", recommendedSize),
			},
		}, recommendationSource)

		if err != nil {
			return ApplyRecommendationResponse{}, fmt.Errorf("failed to generate agent task: %w", err)
		}

		return ApplyRecommendationResponse{
			Data:                     request.Data,
			Status:                   RecommendationResolutionStatusInProgress,
			ResolutionType:           RecommendationResolutionTypeDeploymentChange,
			ResolutionTypeRefrenceId: taskId,
		}, nil

	case request.Recommendation.Category == "EventResolution":
		data, ok := request.Recommendation.Recommendation.Object().(map[string]any)
		if !ok {
			return ApplyRecommendationResponse{}, fmt.Errorf("invalid recommendation data format: not a map[string]any")
		}
		taskId, err := generateAgentTask(ctx, request.Recommendation, data["action_name"].(string), map[string]any{
			"action_name":   data["action_name"].(string),
			"action_params": data["action_params"].(map[string]any),
		}, "event_resolution")
		if err != nil {
			return ApplyRecommendationResponse{}, fmt.Errorf("failed to generate agent task: %w", err)
		}
		return ApplyRecommendationResponse{
			Data:                     request.Data,
			Status:                   RecommendationResolutionStatusInProgress,
			ResolutionType:           RecommendationResolutionTypeDeploymentChange,
			ResolutionTypeRefrenceId: taskId,
		}, nil
	default:
		return ApplyRecommendationResponse{}, fmt.Errorf("unsupported recommendation category: %s, rule: %s", request.Recommendation.Category, request.Recommendation.RuleName)
	}
}

func (k *kuberntesAdapter) GetRecommendationResolutionStatus(ctx AccountAdapterContext, recommendation models.Recommendation, resolutionReferenceId string, applyRequestPayload models.Json, resolutionStatusMessage string) (GetRecommendationResolutionStatusResponse, error) {
	manager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return GetRecommendationResolutionStatusResponse{}, err
	}
	// get status and message for agent_task
	row := manager.Db.QueryRow("SELECT status, response::text FROM agent_task WHERE id = $1", resolutionReferenceId)
	if row.Err() != nil {
		return GetRecommendationResolutionStatusResponse{}, errors.New("task not found")
	}
	var status string
	var messagePtr *string
	err = row.Scan(&status, &messagePtr)
	if err != nil {
		ctx.GetLogger().Error("failed to get agent task status", "error", err)
		return GetRecommendationResolutionStatusResponse{}, err
	}
	message := resolutionStatusMessage
	if messagePtr != nil {
		message = *messagePtr
	}
	resolutionStatus, message := agentTaskResolution(status, message)
	return GetRecommendationResolutionStatusResponse{
		Status:        resolutionStatus,
		StatusMessage: message,
	}, nil
}

// agentTaskResolution maps an agent_task status (and its stored response) to the
// recommendation resolution status and the message shown for it. Any status not
// listed (TODO, PROCESSING) is still in progress.
func agentTaskResolution(status, message string) (RecommendationResolutionStatus, string) {
	switch status {
	case "COMPLETED":
		return RecommendationResolutionStatusSuccess, "Recommendation applied successfully"
	case "FAILED":
		return RecommendationResolutionStatusFailed, agentFailureMessage(message)
	case "TIMEOUT":
		// Written by the cleanup job when the agent never picked the task up or never
		// reported back. Without this case the task read as in progress forever.
		if agentTaskTimedOutAfterPickup(message) {
			return RecommendationResolutionStatusFailed, agentTaskNoReportMessage
		}
		return RecommendationResolutionStatusFailed, agentTaskNotPickedUpMessage
	}
	return RecommendationResolutionStatusInProgress, message
}

// Messages for an agent task that timed out (status TIMEOUT). The cleanup job marks
// a task the agent had already picked up with timed_out_after_pickup: that change
// may have been applied, and a late report from the agent still settles it
// (SettleLateAgentReports). One never picked up was not applied.
const (
	agentTaskNotPickedUpMessage = "The cluster agent did not pick up this change in time, so it was not applied. Check that the agent is connected, then try again."
	agentTaskNoReportMessage    = "The cluster agent started applying this change but did not report back in time. Check whether it was applied before retrying; if the agent reports later, this status updates on its own."
)

// agentTaskTimedOutAfterPickup reports whether a TIMEOUT task's response carries
// the cleanup job's timed_out_after_pickup marker.
func agentTaskTimedOutAfterPickup(response string) bool {
	var parsed struct {
		TimedOutAfterPickup bool `json:"timed_out_after_pickup"`
	}
	return json.Unmarshal([]byte(response), &parsed) == nil && parsed.TimedOutAfterPickup
}

// agentFailureMessage returns the reason out of a failed agent task's response. The agent answers
// {"msg": "...", "success": false, ...}; stored whole, every screen that says why an attempt failed
// printed the JSON. Anything that is not that shape is returned unchanged.
func agentFailureMessage(response string) string {
	var parsed struct {
		Msg string `json:"msg"`
	}
	if err := json.Unmarshal([]byte(response), &parsed); err == nil && strings.TrimSpace(parsed.Msg) != "" {
		return parsed.Msg
	}
	return response
}
