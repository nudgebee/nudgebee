package k8s

import (
	"fmt"
	"maps"
	"math"
	"nudgebee/runbook/common"
	"nudgebee/runbook/internal/model"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
)

var cpuAlgoMapping = map[string]string{
	"P99": "cpu_percentile_99",
	"P97": "cpu_percentile_97",
	"P95": "cpu_percentile_95",
	"P92": "cpu_percentile_92",
}

const (
	DefaultMinCPU    = "10m"
	DefaultMinMemory = "100Mi"
)

type RightsizeRules struct {
	CPU       map[string]any
	Memory    map[string]any
	Direction string
}

// heldByHPA reports whether a recommendation entry is for a resource an HPA scales
// on. Its request and limit stay as they are, whatever the rules would make of them.
func heldByHPA(recommendation map[string]any) bool {
	addInfo, _ := recommendation["add_info"].(map[string]any)
	held, _ := addInfo["held_by_hpa"].(bool)
	return held
}

// rightsizeDirection is the direction a task's params ask for, empty when they
// name none.
func rightsizeDirection(params map[string]any) string {
	direction, _ := params["direction"].(string)
	if direction == "" {
		if scaleUp, ok := params["scale_up"].(bool); ok {
			if scaleUp {
				return "up"
			}
			return "down"
		}
	}
	return strings.ToLower(direction)
}

// skipReason is the reason a task records when the rules left nothing to change.
func skipReason(ruleErrors []string) string {
	if len(ruleErrors) == 0 {
		return "no changes calculated"
	}
	return strings.Join(ruleErrors, "\n\n")
}

// resourcePlan is one resource of one container, judged from stored allocations.
type resourcePlan struct {
	change  model.PlannedChange
	errs    []string
	changed bool
	settled bool
}

// PlannedSkipReason predicts from a recommendation's stored allocations whether
// a vertical rightsize task with these params would be skipped. It says so, with
// the reason execution would give, only when the stored values settle every
// resource. Anything they can't settle keeps the task for execution to decide.
func PlannedSkipReason(params map[string]any) (string, bool) {
	plans := planResources(params)
	if len(plans) == 0 {
		return "", false
	}
	var ruleErrors []string
	for _, plan := range plans {
		if plan.changed || !plan.settled {
			return "", false
		}
		ruleErrors = append(ruleErrors, plan.errs...)
	}
	return skipReason(ruleErrors), true
}

// PlannedChanges predicts what a vertical rightsize task with these params would
// do to each resource.
func PlannedChanges(params map[string]any) []model.PlannedChange {
	plans := planResources(params)
	changes := make([]model.PlannedChange, 0, len(plans))
	for _, plan := range plans {
		changes = append(changes, plan.change)
	}
	return changes
}

// planResources runs the execution rules on the stored allocations. Params go
// through JSON first, as a task's meta does before execution reads it: at planning
// the generator's gitops and ticket configs are still Go structs.
func planResources(params map[string]any) []resourcePlan {
	var stored map[string]any
	raw, err := common.MarshalJson(params)
	if err == nil {
		err = common.UnmarshalJson(raw, &stored)
	}
	if err != nil {
		return nil
	}

	blob, _ := stored["recommendation"].(map[string]any)
	cpuConfig, _ := stored["cpu"].(map[string]any)
	memConfig, _ := stored["memory"].(map[string]any)
	rules := &RightsizeRules{CPU: cpuConfig, Memory: memConfig, Direction: rightsizeDirection(stored)}

	var containers []string
	for name, val := range blob {
		if _, ok := val.([]any); ok {
			containers = append(containers, name)
		}
	}
	sort.Strings(containers)

	task := &VerticalRightsizeTask{}
	var plans []resourcePlan
	for _, name := range containers {
		cpuRec, memRec := task.getContainerRecommendations(blob, name)
		if cpuConfig != nil {
			plans = append(plans, rules.planCPU(name, cpuRec, stored))
		}
		if memConfig != nil {
			plans = append(plans, rules.planMemory(name, memRec))
		}
	}
	return plans
}

func (r *RightsizeRules) planCPU(container string, recommendation, params map[string]any) resourcePlan {
	allocated, _ := recommendation["allocated"].(map[string]any)
	targetRequest, targetLimit := r.applyCPUAlgo(recommendation, allocated)
	apply := func(rules *RightsizeRules) (*string, *string, []string) {
		return rules.ApplyCPURules(container, recommendation, allocated)
	}
	plan := r.planResource(container, "cpu", recommendation, targetRequest, targetLimit, r.cpuSettled(recommendation, allocated), apply)

	request, limit := plan.change.Request, plan.change.Limit
	if limit.Value == nil && limit.Current != nil && removesCPULimit(r.CPU, request.Value) {
		plan.change.Limit = plannedLimitRemoval(limit.Current, params, request.Undecided)
	}
	return plan
}

func (r *RightsizeRules) planMemory(container string, recommendation map[string]any) resourcePlan {
	allocated, _ := recommendation["allocated"].(map[string]any)
	targetRequest, targetLimit := r.applyMemoryBase(recommendation, allocated)
	apply := func(rules *RightsizeRules) (*string, *string, []string) {
		return rules.ApplyMemoryRules(container, recommendation, allocated)
	}
	return r.planResource(container, "memory", recommendation, targetRequest, targetLimit, r.memorySettled(recommendation, allocated), apply)
}

// planResource turns the rules' result into the two sides of a planned change. A
// target is the value the rules start from, so losing one means they refused it.
func (r *RightsizeRules) planResource(container, resource string, recommendation map[string]any, targetRequest, targetLimit *float64, settled bool, apply func(*RightsizeRules) (*string, *string, []string)) resourcePlan {
	allocated, _ := recommendation["allocated"].(map[string]any)
	currentRequest, currentLimit := allocated["request"], allocated["limit"]
	noTarget := targetRequest == nil && targetLimit == nil

	request, limit, errs := apply(r)
	plan := resourcePlan{errs: errs, changed: request != nil || limit != nil, settled: settled}
	change := model.PlannedChange{Container: container, Resource: resource}
	switch {
	case plan.changed:
		change.Request = plannedSide(currentRequest, request, targetRequest != nil)
		change.Limit = plannedSide(currentLimit, limit, targetLimit != nil)
		change.Reason = plannedReason(errs)
	case settled:
		change.Request = plannedSide(currentRequest, nil, targetRequest != nil || (noTarget && currentRequest != nil))
		change.Limit = plannedSide(currentLimit, nil, targetLimit != nil || (noTarget && currentLimit != nil))
		change.Reason = plannedReason(errs)
		if noTarget && !heldByHPA(recommendation) {
			change.Reason = "No recommended value"
		}
	default:
		wouldRequest, wouldLimit, _ := apply(r.withoutTriggers())
		change.Request = undecidedSide(currentRequest, wouldRequest, targetRequest != nil || noTarget)
		change.Limit = undecidedSide(currentLimit, wouldLimit, targetLimit != nil || noTarget)
	}
	plan.change = change
	return plan
}

// withoutTriggers is these rules with the change limits off, which gives a value
// the stored data can't measure the result it gets if the live data lets it through.
func (r *RightsizeRules) withoutTriggers() *RightsizeRules {
	strip := func(config map[string]any) map[string]any {
		copied := maps.Clone(config)
		delete(copied, "trigger")
		return copied
	}
	return &RightsizeRules{CPU: strip(r.CPU), Memory: strip(r.Memory), Direction: r.Direction}
}

func plannedSide(current any, value *string, refused bool) model.PlannedSide {
	switch {
	case value != nil:
		return model.PlannedSide{Current: current, Outcome: model.PlannedOutcomeApply, Value: value}
	case refused:
		return model.PlannedSide{Current: current, Outcome: model.PlannedOutcomeSkip}
	}
	return model.PlannedSide{Current: current, Outcome: model.PlannedOutcomeUnchanged}
}

func undecidedSide(current any, value *string, hasTarget bool) model.PlannedSide {
	if !hasTarget {
		return model.PlannedSide{Current: current, Outcome: model.PlannedOutcomeUnchanged}
	}
	return model.PlannedSide{Current: current, Outcome: model.PlannedOutcomeApply, Value: value, Undecided: true}
}

// plannedLimitRemoval is a CPU limit a new request takes away. A pull request or
// ticket leaves it, and a rollout removes it where an in-place resize keeps it.
func plannedLimitRemoval(current any, params map[string]any, requestUndecided bool) model.PlannedSide {
	switch {
	case configEnabled(params, "gitops_config"), configEnabled(params, "ticket_config"):
		return model.PlannedSide{Current: current, Outcome: model.PlannedOutcomeUnchanged}
	case inPlaceRequested(params):
		return model.PlannedSide{Current: current, Outcome: model.PlannedOutcomeRemove, Undecided: true}
	}
	return model.PlannedSide{Current: current, Outcome: model.PlannedOutcomeRemove, Undecided: requestUndecided}
}

// plannedReason is the rule messages without the tag and container a row already
// shows. Each message ends in a sentence after its last ": ".
func plannedReason(errs []string) string {
	sentences := make([]string, 0, len(errs))
	for _, message := range errs {
		sentence := strings.TrimSpace(message[strings.LastIndex(message, ": ")+1:])
		sentences = append(sentences, strings.ToUpper(sentence[:1])+sentence[1:])
	}
	return strings.Join(sentences, "\n")
}

func (r *RightsizeRules) cpuSettled(recommendation, allocated map[string]any) bool {
	request, limit := r.applyCPUAlgo(recommendation, allocated)
	return noChangeSettled(recommendation, request, limit, r.parseToFloat(allocated["request"]), r.parseToFloat(allocated["limit"]))
}

func (r *RightsizeRules) memorySettled(recommendation, allocated map[string]any) bool {
	request, limit := r.applyMemoryBase(recommendation, allocated)
	return noChangeSettled(recommendation, request, limit, r.parseToFloatBytes(allocated["request"]), r.parseToFloatBytes(allocated["limit"]))
}

// noChangeSettled reports whether a resource the rules left unchanged stays that
// way whatever the live values are. A recommendation with no target can never
// apply, as with the "?" a scan writes when it lacks data. A target needs a stored
// value to measure against: the change checks read an unset one as a 0% change.
func noChangeSettled(recommendation map[string]any, request, limit, allocRequest, allocLimit *float64) bool {
	if heldByHPA(recommendation) {
		return true
	}
	if request == nil && limit == nil {
		_, ok := recommendation["recommended"].(map[string]any)
		return ok
	}
	return measurable(request, allocRequest) || measurable(limit, allocLimit)
}

func measurable(target, allocated *float64) bool {
	return target != nil && allocated != nil && *allocated != 0
}

func (r *RightsizeRules) ApplyCPURules(containerName string, recommendation map[string]any, allocated map[string]any) (newRequest, newLimit *string, errors []string) {
	if heldByHPA(recommendation) {
		return nil, nil, []string{fmt.Sprintf("[CPU] %s: held by its HPA", containerName)}
	}
	requestVal, limitVal := r.applyCPUAlgo(recommendation, allocated)

	// apply_buffer
	requestVal, limitVal = r.applyCPUBuffer(requestVal, limitVal)

	// check_cpu_min_change
	requestVal, limitVal, err := r.checkCPUMinChange(requestVal, limitVal, allocated, containerName)
	if err != nil {
		errors = append(errors, fmt.Sprintf("[CPU Min Change] %v", err))
	}

	// check_direction
	if requestVal != nil || limitVal != nil {
		var errDir error
		requestVal, limitVal, errDir = r.checkCPUDirection(requestVal, limitVal, allocated, containerName)
		if errDir != nil {
			// If direction check fails (e.g. trying to scale down when direction is up), we just skip the change silently or log?
			// Typically we just filter it out. The user asked for "up", so we only provide "up".
			// Python implementation typically filters silently or adds a reason.
			// Let's add it to errors for visibility in the result description if all changes are skipped.
			errors = append(errors, fmt.Sprintf("[CPU Direction] %v", errDir))
		}
	}

	if requestVal != nil || limitVal != nil {
		// check_cpu_max_change
		requestVal, limitVal, err = r.checkCPUMaxChange(requestVal, limitVal, allocated, containerName)
		if err != nil {
			errors = append(errors, fmt.Sprintf("[CPU Max Change] %v", err))
		}
	}

	if requestVal != nil || limitVal != nil {
		// check_max_cpu
		var errs []string
		requestVal, limitVal, errs = r.checkCPUMaxThreshold(requestVal, limitVal, containerName)
		if len(errs) > 0 {
			errors = append(errors, errs...)
		}

		// check_cpu_threshold (Min)
		requestVal, limitVal, errs = r.checkCPUMinThreshold(requestVal, limitVal, containerName)
		if len(errs) > 0 {
			errors = append(errors, errs...)
		}

		// check_with_allocated
		requestVal, limitVal, errs = r.checkCPUWithAllocated(requestVal, limitVal, allocated, containerName)
		if len(errs) > 0 {
			errors = append(errors, errs...)
		}
	}

	return r.toString(requestVal), r.toString(limitVal), errors
}

func (r *RightsizeRules) applyCPUAlgo(recommendation map[string]any, allocated map[string]any) (request, limit *float64) {
	algo, _ := r.CPU["algo"].(string)
	if algoKey, ok := cpuAlgoMapping[algo]; ok {
		if addInfo, ok := recommendation["add_info"].(map[string]any); ok {
			if val := r.parseToFloat(addInfo[algoKey]); val != nil {
				return val, nil // CPU limit is typically nil for P99/P95
			}
		}
	}

	// Fallback to recommended
	if recommended, ok := recommendation["recommended"].(map[string]any); ok {
		req := r.parseToFloat(recommended["request"])
		lim := r.parseToFloat(recommended["limit"])
		return req, lim
	}

	// Manual scale fallback: use allocated as base, then scale by change_pct
	// in the requested direction (e.g. up + 20% on a 100m request → 120m).
	// When the container has neither request nor limit set, bootstrap both
	// from cpu.min so scale-up still produces a patch. We require BOTH to be
	// missing — bootstrapping just one side from min could produce
	// request > limit (e.g. existing 500m request + bootstrapped 100m limit).
	req := r.parseToFloat(allocated["request"])
	lim := r.parseToFloat(allocated["limit"])
	if req == nil && lim == nil {
		if minBase := r.parseToFloat(r.CPU["min"]); minBase != nil {
			v := *minBase
			req = &v
			lim = &v
		}
	}
	return r.scaleByChangePct(req, lim, r.CPU)
}

func (r *RightsizeRules) applyCPUBuffer(request, limit *float64) (*float64, *float64) {
	bufferPct, _ := r.CPU["buffer_pct"].(float64)
	if bufferPct <= 0 {
		return request, limit
	}

	if request != nil {
		newReq := *request * (1 + bufferPct/100.0)
		request = &newReq
	}
	if limit != nil {
		newLim := *limit * (1 + bufferPct/100.0)
		limit = &newLim
	}
	return request, limit
}

func (r *RightsizeRules) checkCPUMinChange(request, limit *float64, allocated map[string]any, containerName string) (*float64, *float64, error) {
	trigger, _ := r.CPU["trigger"].(map[string]any)
	if trigger == nil {
		return request, limit, nil
	}
	minPct, _ := trigger["change_pct"].(float64)
	if minPct <= 0 {
		return request, limit, nil
	}

	allocReq := r.parseToFloat(allocated["request"])
	allocLim := r.parseToFloat(allocated["limit"])

	maxChange := 0.0
	if request != nil && allocReq != nil && *allocReq != 0 {
		maxChange = math.Max(maxChange, math.Abs(*request-*allocReq) / *allocReq)
	}
	if limit != nil && allocLim != nil && *allocLim != 0 {
		maxChange = math.Max(maxChange, math.Abs(*limit-*allocLim) / *allocLim)
	}

	if maxChange < (minPct / 100.0) {
		return nil, nil, fmt.Errorf("[Container: %s] CPU change skipped: The recommended change (%.2f%%) is below the minimum threshold of %.2f%%", containerName, maxChange*100, minPct)
	}
	return request, limit, nil
}

func (r *RightsizeRules) checkCPUDirection(request, limit *float64, allocated map[string]any, containerName string) (*float64, *float64, error) {
	if r.Direction == "" {
		return request, limit, nil
	}

	hadRequest, hadLimit := request != nil, limit != nil
	allocReq := r.parseToFloat(allocated["request"])
	allocLim := r.parseToFloat(allocated["limit"])

	switch r.Direction {
	case "up":
		if request != nil && allocReq != nil && *request < *allocReq {
			request = nil // Block downsize
		}
		if limit != nil && allocLim != nil && *limit < *allocLim {
			limit = nil // Block downsize
		}
	case "down":
		if request != nil && allocReq != nil && *request > *allocReq {
			request = nil // Block upsize
		}
		if limit != nil && allocLim != nil && *limit > *allocLim {
			limit = nil // Block upsize
		}
	}

	if request == nil && limit == nil {
		return nil, nil, fmt.Errorf("[Container: %s] CPU change skipped: Change does not match direction '%s'", containerName, r.Direction)
	}
	if request == nil && hadRequest {
		return request, limit, fmt.Errorf("[Container: %s] CPU request skipped: Change does not match direction '%s'", containerName, r.Direction)
	}
	if limit == nil && hadLimit {
		return request, limit, fmt.Errorf("[Container: %s] CPU limit skipped: Change does not match direction '%s'", containerName, r.Direction)
	}

	return request, limit, nil
}

func (r *RightsizeRules) checkCPUMaxChange(request, limit *float64, allocated map[string]any, containerName string) (*float64, *float64, error) {
	trigger, _ := r.CPU["trigger"].(map[string]any)
	if trigger == nil {
		return request, limit, nil
	}
	maxPct, _ := trigger["max_change_pct"].(float64)
	if maxPct <= 0 {
		return request, limit, nil
	}

	allocReq := r.parseToFloat(allocated["request"])
	allocLim := r.parseToFloat(allocated["limit"])

	maxChange := 0.0
	if request != nil && allocReq != nil && *allocReq != 0 {
		maxChange = math.Max(maxChange, math.Abs(*request-*allocReq) / *allocReq)
	}
	if limit != nil && allocLim != nil && *allocLim != 0 {
		maxChange = math.Max(maxChange, math.Abs(*limit-*allocLim) / *allocLim)
	}

	if maxChange > (maxPct / 100.0) {
		return nil, nil, fmt.Errorf("[Container: %s] CPU change rejected: The recommended change (%.2f%%) exceeds the maximum allowed threshold of %.2f%%", containerName, maxChange*100, maxPct)
	}
	return request, limit, nil
}

func (r *RightsizeRules) checkCPUMaxThreshold(request, limit *float64, containerName string) (*float64, *float64, []string) {
	var errors []string
	maxVal := r.parseToFloat(r.CPU["max_cpu"])
	if maxVal == nil {
		return request, limit, nil
	}

	if request != nil && *request > *maxVal {
		errors = append(errors, fmt.Sprintf("[Container: %s] CPU request exceeds maximum threshold: Requested %.2f cores is above the maximum allowed %.2f cores. Request left unchanged.", containerName, *request, *maxVal))
		request = nil
	}
	if limit != nil && *limit > *maxVal {
		errors = append(errors, fmt.Sprintf("[Container: %s] CPU limit exceeds maximum threshold: Requested %.2f cores is above the maximum allowed %.2f cores. Limit left unchanged.", containerName, *limit, *maxVal))
		limit = nil
	}
	return request, limit, errors
}

func (r *RightsizeRules) checkCPUMinThreshold(request, limit *float64, containerName string) (*float64, *float64, []string) {
	var errors []string
	minVal := r.parseToFloat(r.CPU["min_cpu"])
	if minVal == nil {
		minVal = r.parseToFloat(DefaultMinCPU)
	}

	if minVal != nil {
		if request != nil && *request < *minVal {
			errors = append(errors, fmt.Sprintf("[Container: %s] CPU request below minimum threshold: Requested %.2f cores is below the minimum required %.2f cores. Request has been set to minimum.", containerName, *request, *minVal))
			request = minVal
		}
		if limit != nil && *limit < *minVal {
			errors = append(errors, fmt.Sprintf("[Container: %s] CPU limit below minimum threshold: Requested %.2f cores is below the minimum required %.2f cores. Limit has been set to minimum.", containerName, *limit, *minVal))
			limit = minVal
		}
	}
	return request, limit, errors
}

func (r *RightsizeRules) checkCPUWithAllocated(request, limit *float64, allocated map[string]any, containerName string) (*float64, *float64, []string) {
	var errors []string
	allocReq := r.parseToFloat(allocated["request"])
	allocLim := r.parseToFloat(allocated["limit"])

	if request != nil && allocReq != nil && *request == *allocReq {
		errors = append(errors, fmt.Sprintf("[Container: %s] CPU request unchanged: The recommended CPU request matches the current allocated value. No change needed.", containerName))
		request = nil
	}
	if limit != nil && allocLim != nil && *limit == *allocLim {
		errors = append(errors, fmt.Sprintf("[Container: %s] CPU limit unchanged: The recommended CPU limit matches the current allocated value. No change needed.", containerName))
		limit = nil
	}
	return request, limit, errors
}

// Memory Rules

func (r *RightsizeRules) ApplyMemoryRules(containerName string, recommendation map[string]any, allocated map[string]any) (newRequest, newLimit *string, errors []string) {
	if heldByHPA(recommendation) {
		return nil, nil, []string{fmt.Sprintf("[Memory] %s: held by its HPA", containerName)}
	}
	requestVal, limitVal := r.applyMemoryBase(recommendation, allocated)

	// apply_mem_buffer
	requestVal, limitVal = r.applyMemoryBuffer(requestVal, limitVal, recommendation)

	// apply_mem_minimum_change
	requestVal, limitVal, err := r.checkMemoryMinChange(requestVal, limitVal, allocated, containerName)
	if err != nil {
		errors = append(errors, fmt.Sprintf("[Memory Min Change] %v", err))
	}

	// check_direction
	if requestVal != nil || limitVal != nil {
		var errDir error
		requestVal, limitVal, errDir = r.checkMemoryDirection(requestVal, limitVal, allocated, containerName)
		if errDir != nil {
			errors = append(errors, fmt.Sprintf("[Memory Direction] %v", errDir))
		}
	}

	if requestVal != nil || limitVal != nil {
		// apply_mem_maxmimum_change
		requestVal, limitVal, err = r.checkMemoryMaxChange(requestVal, limitVal, allocated, containerName)
		if err != nil {
			errors = append(errors, fmt.Sprintf("[Memory Max Change] %v", err))
		}
	}

	if requestVal != nil || limitVal != nil {
		// check_mem_threshold (Max and Min)
		var errs []string
		requestVal, limitVal, errs = r.checkMemoryThresholds(requestVal, limitVal, containerName)
		if len(errs) > 0 {
			errors = append(errors, errs...)
		}

		// check_with_allocated
		requestVal, limitVal, errs = r.checkMemoryWithAllocated(requestVal, limitVal, allocated, containerName)
		if len(errs) > 0 {
			errors = append(errors, errs...)
		}
	}

	return r.toStringBytes(requestVal), r.toStringBytes(limitVal), errors
}

func (r *RightsizeRules) checkMemoryDirection(request, limit *float64, allocated map[string]any, containerName string) (*float64, *float64, error) {
	if r.Direction == "" {
		return request, limit, nil
	}

	hadRequest, hadLimit := request != nil, limit != nil
	allocReq := r.parseToFloatBytes(allocated["request"])
	allocLim := r.parseToFloatBytes(allocated["limit"])

	switch r.Direction {
	case "up":
		if request != nil && allocReq != nil && *request < *allocReq {
			request = nil
		}
		if limit != nil && allocLim != nil && *limit < *allocLim {
			limit = nil
		}
	case "down":
		if request != nil && allocReq != nil && *request > *allocReq {
			request = nil
		}
		if limit != nil && allocLim != nil && *limit > *allocLim {
			limit = nil
		}
	}

	if request == nil && limit == nil {
		return nil, nil, fmt.Errorf("[Container: %s] Memory change skipped: Change does not match direction '%s'", containerName, r.Direction)
	}
	if request == nil && hadRequest {
		return request, limit, fmt.Errorf("[Container: %s] Memory request skipped: Change does not match direction '%s'", containerName, r.Direction)
	}
	if limit == nil && hadLimit {
		return request, limit, fmt.Errorf("[Container: %s] Memory limit skipped: Change does not match direction '%s'", containerName, r.Direction)
	}

	return request, limit, nil
}

func (r *RightsizeRules) applyMemoryBase(recommendation map[string]any, allocated map[string]any) (request, limit *float64) {
	if recommended, ok := recommendation["recommended"].(map[string]any); ok {
		req := r.parseToFloatBytes(recommended["request"])
		lim := r.parseToFloatBytes(recommended["limit"])
		return req, lim
	}

	// Manual scale fallback: use allocated as base, then scale by change_pct
	// in the requested direction (e.g. up + 20% on a 1Gi request → 1.2Gi).
	// When the container has neither request nor limit set, bootstrap both
	// from memory.min so scale-up still produces a patch. We require BOTH
	// to be missing — bootstrapping just one side from min could produce
	// request > limit when only one was set on the container.
	req := r.parseToFloatBytes(allocated["request"])
	lim := r.parseToFloatBytes(allocated["limit"])
	if req == nil && lim == nil {
		if minBase := r.parseToFloatBytes(r.Memory["min"]); minBase != nil {
			v := *minBase
			req = &v
			lim = &v
		}
	}
	return r.scaleByChangePct(req, lim, r.Memory)
}

// scaleByChangePct multiplies request and limit by the user-provided
// change_pct in the requested direction. No-op when direction is empty
// or change_pct is zero/missing — callers in those cases get back the
// allocated values unchanged, which is the prior behavior.
func (r *RightsizeRules) scaleByChangePct(request, limit *float64, config map[string]any) (*float64, *float64) {
	if r.Direction == "" || config == nil {
		return request, limit
	}
	// parseToFloat handles both float64 (JSON unmarshal) and int (other
	// callers), so callers passing change_pct: 20 vs 20.0 behave the same.
	pctPtr := r.parseToFloat(config["change_pct"])
	if pctPtr == nil || *pctPtr <= 0 {
		return request, limit
	}
	pct := *pctPtr
	factor := 1.0 + pct/100.0
	if r.Direction == "down" {
		factor = 1.0 - pct/100.0
	}
	if factor <= 0 {
		// A 100%+ down scale would produce zero/negative — leave values
		// alone and let downstream threshold checks surface the issue.
		return request, limit
	}
	if request != nil {
		v := *request * factor
		request = &v
	}
	if limit != nil {
		v := *limit * factor
		limit = &v
	}
	return request, limit
}

func (r *RightsizeRules) applyMemoryBuffer(request, limit *float64, recommendation map[string]any) (*float64, *float64) {
	bufferPct, _ := r.Memory["buffer_pct"].(float64)
	if bufferPct <= 0 {
		return request, limit
	}

	addInfo, _ := recommendation["add_info"].(map[string]any)
	if addInfo == nil {
		return request, limit
	}

	// Python: request = recommendation["add_info"]["actual_recommended_request"]
	if request != nil {
		if base := r.parseToFloatBytes(addInfo["actual_recommended_request"]); base != nil {
			newReq := *base * (1 + bufferPct/100.0)
			request = &newReq
		}
	}
	if limit != nil {
		if base := r.parseToFloatBytes(addInfo["actual_recommended_limit"]); base != nil {
			newLim := *base * (1 + bufferPct/100.0)
			// actual_recommended_limit is the sampled peak; the engine's own
			// limit is floored at the cgroup high-water mark, which catches
			// peaks between scrapes. Never buffer below that floor.
			recommended, _ := recommendation["recommended"].(map[string]any)
			if floor := r.parseToFloatBytes(recommended["limit"]); floor != nil && *floor > newLim {
				newLim = *floor
			}
			limit = &newLim
		}
	}
	return request, limit
}

func (r *RightsizeRules) checkMemoryMinChange(request, limit *float64, allocated map[string]any, containerName string) (*float64, *float64, error) {
	trigger, _ := r.Memory["trigger"].(map[string]any)
	if trigger == nil {
		return request, limit, nil
	}
	minPct, _ := trigger["change_pct"].(float64)
	if minPct <= 0 {
		return request, limit, nil
	}

	allocReq := r.parseToFloatBytes(allocated["request"])
	allocLim := r.parseToFloatBytes(allocated["limit"])

	maxChange := 0.0
	if request != nil && allocReq != nil && *allocReq != 0 {
		maxChange = math.Max(maxChange, math.Abs(*request-*allocReq) / *allocReq)
	}
	if limit != nil && allocLim != nil && *allocLim != 0 {
		maxChange = math.Max(maxChange, math.Abs(*limit-*allocLim) / *allocLim)
	}

	if maxChange < (minPct / 100.0) {
		return nil, nil, fmt.Errorf("[Container: %s] Memory change skipped: The recommended change (%.2f%%) is below the minimum threshold of %.2f%%", containerName, maxChange*100, minPct)
	}
	return request, limit, nil
}

func (r *RightsizeRules) checkMemoryMaxChange(request, limit *float64, allocated map[string]any, containerName string) (*float64, *float64, error) {
	trigger, _ := r.Memory["trigger"].(map[string]any)
	if trigger == nil {
		return request, limit, nil
	}
	maxPct, _ := trigger["max_change_pct"].(float64)
	if maxPct <= 0 {
		return request, limit, nil
	}

	allocReq := r.parseToFloatBytes(allocated["request"])
	allocLim := r.parseToFloatBytes(allocated["limit"])

	maxChange := 0.0
	if request != nil && allocReq != nil && *allocReq != 0 {
		maxChange = math.Max(maxChange, math.Abs(*request-*allocReq) / *allocReq)
	}
	if limit != nil && allocLim != nil && *allocLim != 0 {
		maxChange = math.Max(maxChange, math.Abs(*limit-*allocLim) / *allocLim)
	}

	if maxChange > (maxPct / 100.0) {
		return nil, nil, fmt.Errorf("[Container: %s] Memory change rejected: The recommended change (%.2f%%) exceeds the maximum allowed threshold of %.2f%%", containerName, maxChange*100, maxPct)
	}
	return request, limit, nil
}

func (r *RightsizeRules) checkMemoryThresholds(request, limit *float64, containerName string) (*float64, *float64, []string) {
	var errors []string
	maxVal := r.parseToFloatBytes(r.Memory["max_memory"])
	minVal := r.parseToFloatBytes(r.Memory["min_memory"])
	if minVal == nil {
		minVal = r.parseToFloatBytes(DefaultMinMemory)
	}

	if maxVal != nil {
		if request != nil && *request > *maxVal {
			errors = append(errors, fmt.Sprintf("[Container: %s] Memory request exceeds maximum threshold: Requested %v is above the maximum allowed %v. Request left unchanged.", containerName, *r.toStringBytes(request), *r.toStringBytes(maxVal)))
			request = nil
		}
		if limit != nil && *limit > *maxVal {
			errors = append(errors, fmt.Sprintf("[Container: %s] Memory limit exceeds maximum threshold: Requested %v is above the maximum allowed %v. Limit left unchanged.", containerName, *r.toStringBytes(limit), *r.toStringBytes(maxVal)))
			limit = nil
		}
	}

	if minVal != nil {
		if request != nil && *request < *minVal {
			errors = append(errors, fmt.Sprintf("[Container: %s] Memory request below minimum threshold: Requested %v is below the minimum required %v. Request has been set to minimum.", containerName, *r.toStringBytes(request), *r.toStringBytes(minVal)))
			request = minVal
		}
		if limit != nil && *limit < *minVal {
			errors = append(errors, fmt.Sprintf("[Container: %s] Memory limit below minimum threshold: Requested %v is below the minimum required %v. Limit has been set to minimum.", containerName, *r.toStringBytes(limit), *r.toStringBytes(minVal)))
			limit = minVal
		}
	}

	return request, limit, errors
}

func (r *RightsizeRules) checkMemoryWithAllocated(request, limit *float64, allocated map[string]any, containerName string) (*float64, *float64, []string) {
	var errors []string
	allocReq := r.parseToFloatBytes(allocated["request"])
	allocLim := r.parseToFloatBytes(allocated["limit"])

	if request != nil && allocReq != nil && *request == *allocReq {
		errors = append(errors, fmt.Sprintf("[Container: %s] Memory request unchanged: The recommended memory request matches the current allocated value. No change needed.", containerName))
		request = nil
	}
	if limit != nil && allocLim != nil && *limit == *allocLim {
		errors = append(errors, fmt.Sprintf("[Container: %s] Memory limit unchanged: The recommended memory limit matches the current allocated value. No change needed.", containerName))
		limit = nil
	}
	return request, limit, errors
}

// Helpers

func (r *RightsizeRules) parseToFloat(val any) *float64 {
	if val == nil {
		return nil
	}
	switch v := val.(type) {
	case float64:
		return &v
	case int64:
		f := float64(v)
		return &f
	case int:
		f := float64(v)
		return &f
	case string:
		q, err := resource.ParseQuantity(v)
		if err == nil {
			f := float64(q.MilliValue()) / 1000.0
			return &f
		}
	}
	return nil
}

func (r *RightsizeRules) parseToFloatBytes(val any) *float64 {
	if val == nil {
		return nil
	}
	switch v := val.(type) {
	case float64:
		return &v
	case int64:
		f := float64(v)
		return &f
	case int:
		f := float64(v)
		return &f
	case string:
		q, err := resource.ParseQuantity(v)
		if err == nil {
			f := float64(q.Value())
			return &f
		}
	}
	return nil
}

func (r *RightsizeRules) toString(val *float64) *string {
	if val == nil {
		return nil
	}
	// Convert cores back to string (e.g., 0.1 -> 100m)
	milli := int64(math.Round(*val * 1000.0))
	q := resource.NewMilliQuantity(milli, resource.DecimalSI)
	s := q.String()
	return &s
}

func (r *RightsizeRules) toStringBytes(val *float64) *string {
	if val == nil {
		return nil
	}
	q := resource.NewQuantity(int64(*val), resource.BinarySI)
	s := q.String()
	return &s
}
