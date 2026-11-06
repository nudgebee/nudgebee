package k8s

import (
	"context"
	"fmt"
	"nudgebee/runbook/common"
	"nudgebee/runbook/internal/tasks/types"
	"nudgebee/runbook/services/relay"
	"nudgebee/runbook/services/security"
	"regexp"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// In-place pod resize (KEP-1287) requirements:
//   - cluster (kube-apiserver/kubelet) >= 1.35, where the feature reached GA /
//     Stable. We deliberately do NOT enable it on the 1.33/1.34 beta: beta
//     support was uneven across managed providers (e.g. EKS), so we wait for
//     the stable release. Memory-limit decrease is also only permitted from GA,
//     so gating on 1.35 covers it without a separate check.
//   - agent kubectl client >= 1.32 (for `--subresource=resize`)
//
// The cluster version is read from the agent table's k8s_version column. The
// agent's kubectl client version is a Nudgebee-controlled deployment guarantee
// (the agent image ships kubectl >= 1.32); if an old agent ever lacks it, the
// resize patch fails and we fall back to the rollout path, so it is not gated
// here.
var (
	inPlaceMinServerMajor, inPlaceMinServerMinor = 1, 35
)

// kubeVersion is a parsed major.minor Kubernetes version.
type kubeVersion struct {
	major int
	minor int
}

func (v kubeVersion) atLeast(major, minor int) bool {
	if v.major != major {
		return v.major > major
	}
	return v.minor >= minor
}

func (v kubeVersion) String() string { return fmt.Sprintf("%d.%d", v.major, v.minor) }

// kubeVersionRegex extracts the leading major.minor from a version string such
// as "v1.33.2", "v1.33.11-eks-40737a8", "v1.35.3-gke.1389002", or "1.34.0+".
var kubeVersionRegex = regexp.MustCompile(`^v?(\d+)\.(\d+)`)

func parseKubeVersion(version string) (kubeVersion, error) {
	m := kubeVersionRegex.FindStringSubmatch(strings.TrimSpace(version))
	if m == nil {
		return kubeVersion{}, fmt.Errorf("unrecognized kubernetes version %q", version)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	return kubeVersion{major: major, minor: minor}, nil
}

// getClusterK8sVersion reads the cluster version for an account's k8s agent
// from the agent table (k8s_version column, e.g. "v1.33.11-eks-40737a8").
func getClusterK8sVersion(ctx context.Context, accountId string) (kubeVersion, error) {
	// Fail fast on an empty account: an empty cloud_account_id would scan the
	// whole agent table cross-tenant. Callers pass the task's account id.
	if accountId == "" {
		return kubeVersion{}, fmt.Errorf("accountId is empty")
	}
	dbm, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return kubeVersion{}, err
	}
	var raw string
	err = dbm.Db.GetContext(ctx, &raw, `
		SELECT k8s_version FROM agent
		WHERE cloud_account_id = $1 AND type = 'k8s'
		  AND k8s_version IS NOT NULL AND k8s_version <> ''
		ORDER BY (status = 'CONNECTED') DESC, updated_at DESC
		LIMIT 1`, accountId)
	if err != nil {
		return kubeVersion{}, fmt.Errorf("no k8s_version found for account %s: %w", accountId, err)
	}
	return parseKubeVersion(raw)
}

// isInPlaceResizableKind reports whether the workload kind owns pods whose
// resources can be resized in place. Jobs/CronJobs are excluded (short-lived,
// init-container heavy); bare Pods are handled directly.
func isInPlaceResizableKind(kind string) bool {
	switch strings.ToLower(kind) {
	case "deployment", "statefulset", "replicaset", "daemonset", "pod":
		return true
	default:
		return false
	}
}

// inPlaceDecision captures whether to attempt an in-place resize and, if not, why.
type inPlaceDecision struct {
	eligible bool
	reason   string
}

// evaluateInPlace decides whether the direct-apply path should attempt an
// in-place resize. It is only called after GitOps/ticket handling has been
// skipped. Gating on cluster >= 1.35 (GA) means memory-limit decrease is also
// permitted, so no separate check is needed. QoS-class violations (which the
// kubelet rejects) are intentionally NOT pre-checked here — they surface as a
// patch error and trigger the recreate fallback, keeping the gate simple.
func evaluateInPlace(taskCtx types.TaskContext, accountId, kind string) inPlaceDecision {
	if !isInPlaceResizableKind(kind) {
		return inPlaceDecision{eligible: false, reason: fmt.Sprintf("kind %q is not in-place resizable", kind)}
	}

	server, err := getClusterK8sVersion(taskCtx.GetContext(), accountId)
	if err != nil {
		return inPlaceDecision{eligible: false, reason: fmt.Sprintf("cluster version lookup failed: %v", err)}
	}
	if !server.atLeast(inPlaceMinServerMajor, inPlaceMinServerMinor) {
		return inPlaceDecision{eligible: false, reason: fmt.Sprintf("cluster %s < %d.%d (in-place resize GA)", server.String(), inPlaceMinServerMajor, inPlaceMinServerMinor)}
	}
	return inPlaceDecision{eligible: true}
}

// Result fields the optimizer reads back from a task output.
const (
	ResultStatusSkipped     = "skipped"
	ResultModeInPlace       = "in_place"
	NewestPodCreatedAtField = "newest_pod_created_at"
)

const (
	inPlaceResizedMessage = "Resized without a restart. Pods return to the workload's configured size when recreated."
	podsAtTargetMessage   = "Pods are already at the target size."
	limitKeptNote         = "The existing CPU limit stays, because a resize cannot remove it."
	noPodsReason          = "no running pods were found"
	missingResizeReason   = "the agent is not allowed to resize pods (missing the pods/resize permission). Upgrade the agent to fix this"
	agentWriteOffReason   = "the agent does not allow write commands (runner.enableWritePermissions is off)"
	maxReasonLength       = 300
)

// What a live run of this task would do, as a Dry Run reports it.
const (
	forecastInPlace     = "in_place"
	forecastNoChange    = "no_change"
	forecastRestart     = "restart"
	forecastPullRequest = "pull_request"
	forecastTicket      = "ticket"
	forecastWouldFail   = "would_fail"
	forecastUnknown     = "unknown"
)

// applyForecast is a Dry Run's prediction of the live outcome.
type applyForecast struct {
	outcome string
	message string
}

func restartForecast(reason string) applyForecast {
	return applyForecast{forecastRestart, fmt.Sprintf("In-place resize: not possible, the pods would be restarted. Reason: %s.", reason)}
}

// inPlaceFallbackDescription leads with the restart because task notifications
// show only the first line. Only a failed attempt gets it: below 1.35 nothing was
// tried, and the message would replace the first line of nearly every notification.
func inPlaceFallbackDescription(reason, description string) string {
	return withOutcome(fmt.Sprintf("In-place resize failed, so the change was applied with a rollout, which restarts pods: %s.", reason), description)
}

// inPlaceFailureReason turns a refused resize into text for the task message.
func inPlaceFailureReason(detail string) string {
	if isMissingResizePermission(detail) {
		return missingResizeReason
	}
	return "the cluster refused the resize: " + readableReason(detail)
}

// withOutcome puts the outcome first: the task list clamps a reason to three
// lines and notifications quote only the first.
func withOutcome(outcome, description string) string {
	return outcome + "\n\n" + description
}

// readableReason turns kubectl's failure text into the reason a user reads.
func readableReason(detail string) string {
	if isMissingResizePermission(detail) {
		return missingResizeReason
	}
	detail = strings.TrimSpace(kubectlExitPrefix.ReplaceAllString(detail, ""))
	detail = strings.TrimRight(detail, ".")
	if len(detail) > maxReasonLength {
		if runes := []rune(detail); len(runes) > maxReasonLength {
			detail = string(runes[:maxReasonLength]) + "..."
		}
	}
	return detail
}

var kubectlExitPrefix = regexp.MustCompile(`^kubectl exited \d+: `)

func isMissingResizePermission(detail string) bool {
	lower := strings.ToLower(detail)
	return strings.Contains(lower, "forbidden") && strings.Contains(lower, "pods/resize")
}

// isAgentWriteRefusal matches the agent's kubectl allowlist, which refuses every
// patch while write mode is off, so the rollout would be refused as well.
func isAgentWriteRefusal(detail string) bool {
	return strings.Contains(detail, "read-only allowlist")
}

// kubectlFailure returns why a relay kubectl call failed, or "" if it succeeded.
// It goes by the exit code: kubectl can print a warning on stderr and still apply.
func kubectlFailure(resp any, err error) string {
	if err != nil {
		return err.Error()
	}
	if respStr, ok := resp.(string); ok {
		if _, ierr := interpretKubectlResponse(respStr); ierr != nil {
			return ierr.Error()
		}
	}
	return ""
}

func inPlaceRequested(params map[string]any) bool {
	if v, ok := params["in_place"].(bool); ok {
		return v
	}
	return true
}

func configEnabled(params map[string]any, key string) bool {
	config, _ := params[key].(map[string]any)
	enabled, _ := config["enabled"].(bool)
	return enabled
}

// forecastWithoutCluster answers the rules that need no cluster call, in the
// order a live run applies them. The second result is false when it can't.
func forecastWithoutCluster(params map[string]any) (applyForecast, bool) {
	switch {
	case configEnabled(params, "gitops_config"):
		return applyForecast{forecastPullRequest, "In-place resize: not used, a live run would raise a pull request."}, true
	case configEnabled(params, "ticket_config"):
		return applyForecast{forecastTicket, "In-place resize: not used, a live run would raise a ticket."}, true
	case !inPlaceRequested(params):
		return applyForecast{forecastRestart, "In-place resize: off, the pods would be restarted."}, true
	}
	return applyForecast{}, false
}

// forecastApply predicts a live run using read-only calls and a server-side dry
// run. It can't foresee a node with no room: only the kubelet decides that.
func forecastApply(taskCtx types.TaskContext, requestContext *security.RequestContext, accountId, kind, name, namespace string, params map[string]any, patchContainers []map[string]any) applyForecast {
	if forecast, ok := forecastWithoutCluster(params); ok {
		return forecast
	}
	decision := evaluateInPlace(taskCtx, accountId, kind)
	if !decision.eligible {
		return restartForecast(decision.reason)
	}
	pods, err := listWorkloadPods(requestContext, accountId, kind, name, namespace)
	if err != nil {
		return applyForecast{forecastUnknown, fmt.Sprintf("In-place resize: could not be checked. Reason: %s.", readableReason(err.Error()))}
	}
	return probeResize(func(cmd string) (any, error) {
		return relay.ExecuteRelayJob(requestContext, accountId, relay.RelayJobKubectl, "", cmd, nil)
	}, pods, patchContainers, namespace)
}

// probeResize sends the live resize as a server-side dry run to one pod that
// still needs it, so the API server judges permissions, limits and QoS class
// without changing anything.
func probeResize(run func(cmd string) (any, error), pods []map[string]any, patchContainers []map[string]any, namespace string) applyForecast {
	if len(pods) == 0 {
		return restartForecast(noPodsReason)
	}
	containers, limitKept := resizableContainers(patchContainers)
	body, err := resizePatchBody(containers)
	if err != nil {
		return applyForecast{forecastUnknown, fmt.Sprintf("In-place resize: could not be checked. Reason: %s.", err)}
	}
	target := ""
	for _, pod := range pods {
		podName, _, _ := unstructured.NestedString(pod, "metadata", "name")
		if podName != "" && !podResourcesMatch(pod, containers) {
			target = podName
			break
		}
	}
	if target == "" {
		return applyForecast{forecastNoChange, "In-place resize: not needed. " + podsAtTargetMessage}
	}

	resp, err := run(fmt.Sprintf("kubectl patch pod %s -n %s --subresource=resize --dry-run=server --patch '%s'", target, namespace, body))
	failure := kubectlFailure(resp, err)
	switch {
	case failure == "":
		message := "In-place resize: possible. " + inPlaceResizedMessage
		if limitKept {
			message += " " + limitKeptNote
		}
		return applyForecast{forecastInPlace, message}
	case isAgentWriteRefusal(failure):
		return applyForecast{forecastWouldFail, fmt.Sprintf("A live run would fail: %s.", agentWriteOffReason)}
	case err != nil:
		return applyForecast{forecastUnknown, fmt.Sprintf("In-place resize: could not be checked. Reason: %s.", readableReason(failure))}
	}
	return restartForecast(readableReason(failure))
}

// resizableContainers copies the patch without null limits. The rollout patch
// removes a limit with null, but the API refuses that on a resize, so limitKept
// reports that the running pods keep it.
func resizableContainers(patchContainers []map[string]any) (containers []map[string]any, limitKept bool) {
	containers = make([]map[string]any, 0, len(patchContainers))
	for _, c := range patchContainers {
		resources, _ := c["resources"].(map[string]any)
		copied := make(map[string]any, len(resources))
		for key, value := range resources {
			copied[key] = value
		}
		if limits, ok := resources["limits"].(map[string]any); ok {
			kept := make(map[string]any, len(limits))
			for res, value := range limits {
				if value == nil {
					limitKept = true
					continue
				}
				kept[res] = value
			}
			delete(copied, "limits")
			if len(kept) > 0 {
				copied["limits"] = kept
			}
		}
		containers = append(containers, map[string]any{"name": c["name"], "resources": copied})
	}
	return containers, limitKept
}

// resizePatchBody builds the patch: the resize subresource accepts only
// spec.containers[].resources.
func resizePatchBody(containers []map[string]any) (string, error) {
	body, err := common.MarshalJson(map[string]any{"spec": map[string]any{"containers": containers}})
	if err != nil {
		return "", fmt.Errorf("failed to marshal resize patch: %w", err)
	}
	return string(body), nil
}

// newestPodCreation returns the latest creationTimestamp among pods, or "". It
// is the cluster's own clock, so comparing it to later pods has no skew, and it
// catches a recreated StatefulSet pod, which keeps its name.
func newestPodCreation(pods []map[string]any) string {
	var newest time.Time
	for _, pod := range pods {
		raw, _, _ := unstructured.NestedString(pod, "metadata", "creationTimestamp")
		if created, err := time.Parse(time.RFC3339, raw); err == nil && created.After(newest) {
			newest = created
		}
	}
	if newest.IsZero() {
		return ""
	}
	return newest.UTC().Format(time.RFC3339)
}

// listWorkloadPods returns the live pod objects selected by a workload's
// spec.selector.matchLabels. For kind=Pod it returns the single named pod.
func listWorkloadPods(requestContext *security.RequestContext, accountId, kind, name, namespace string) ([]map[string]any, error) {
	if strings.ToLower(kind) == "pod" {
		cmd := fmt.Sprintf("kubectl get pod %s -n %s -o json", name, namespace)
		resp, err := relay.ExecuteRelayJob(requestContext, accountId, relay.RelayJobKubectl, "", cmd, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch pod '%s/%s': %w", namespace, name, err)
		}
		podMap, err := parseKubectlResponse(resp)
		if err != nil {
			return nil, err
		}
		return []map[string]any{podMap}, nil
	}

	getWorkloadCmd := fmt.Sprintf("kubectl get %s %s -n %s -o json", kind, name, namespace)
	workloadResp, err := relay.ExecuteRelayJob(requestContext, accountId, relay.RelayJobKubectl, "", getWorkloadCmd, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch workload '%s/%s': %w", namespace, name, err)
	}
	workloadMap, err := parseKubectlResponse(workloadResp)
	if err != nil {
		return nil, err
	}
	labels, found, err := unstructured.NestedStringMap(workloadMap, "spec", "selector", "matchLabels")
	if !found || err != nil || len(labels) == 0 {
		return nil, fmt.Errorf("could not find selector labels for workload '%s/%s'", namespace, name)
	}
	selector := make([]string, 0, len(labels))
	for k, v := range labels {
		selector = append(selector, fmt.Sprintf("%s=%s", k, v))
	}
	getPodsCmd := fmt.Sprintf("kubectl get pods -l %s -n %s -o json", strings.Join(selector, ","), namespace)
	podsResp, err := relay.ExecuteRelayJob(requestContext, accountId, relay.RelayJobKubectl, "", getPodsCmd, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch pods for workload '%s/%s': %w", namespace, name, err)
	}
	podsMap, err := parseKubectlResponse(podsResp)
	if err != nil {
		return nil, err
	}
	items, found, err := unstructured.NestedSlice(podsMap, "items")
	if !found || err != nil {
		return nil, fmt.Errorf("no pods found for workload '%s/%s'", namespace, name)
	}
	pods := make([]map[string]any, 0, len(items))
	for _, it := range items {
		if pm, ok := it.(map[string]any); ok {
			pods = append(pods, pm)
		}
	}
	return pods, nil
}

// resizeState is the outcome of inspecting a pod's resize status conditions.
type resizeState int

const (
	resizeDone resizeState = iota
	resizeInProgress
	resizeDeferred
	resizeInfeasible
)

// resizeStatus inspects a pod's status.conditions for the KEP-1287 resize
// conditions. When neither PodResizePending nor PodResizeInProgress is present,
// the resize is considered complete.
func resizeStatus(podMap map[string]any) (resizeState, string) {
	conditions, found, _ := unstructured.NestedSlice(podMap, "status", "conditions")
	if !found {
		return resizeDone, ""
	}
	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok {
			continue
		}
		ctype, _ := cond["type"].(string)
		cstatus, _ := cond["status"].(string)
		if cstatus != "True" {
			continue
		}
		reason, _ := cond["reason"].(string)
		message, _ := cond["message"].(string)
		switch ctype {
		case "PodResizePending":
			if strings.EqualFold(reason, "Infeasible") {
				return resizeInfeasible, message
			}
			return resizeDeferred, message
		case "PodResizeInProgress":
			if strings.EqualFold(reason, "Error") {
				return resizeInfeasible, message
			}
			return resizeInProgress, message
		}
	}
	return resizeDone, ""
}
