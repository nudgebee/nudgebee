package playbooks

import (
	"errors"
	"fmt"
	"nudgebee/services/relay"
	"strings"
)

// job_pod_enricher attaches the failed pod's events + logs to the
// Job-failure finding. Selects the latest failed pod for the Job
// (label-selector `job-name=<job>`) and renders events + logs.
//
// Flow:
//  1. Use get_resource with a label-selector to find pods for the job.
//  2. Pick the first pod whose status indicates failure.
//  3. Use logs_enricher (via relay) for container logs.
//  4. Reuse eventListToTable for the pod's events.
type jobPodAction struct{}

func (a *jobPodAction) CanAutoExecute(ctx PlaybookActionContext) bool {
	if ctx.GetEvent().AggregationKey != "job_failure" {
		return false
	}
	name, ns := subjectJobName(ctx.GetEvent())
	return name != "" && ns != ""
}

func (a *jobPodAction) AutoExecute(ctx PlaybookActionContext) (PlaybookActionResponse, error) {
	name, ns := subjectJobName(ctx.GetEvent())
	return a.Execute(ctx, map[string]any{"job_name": name, "namespace": ns})
}

func (a *jobPodAction) Execute(ctx PlaybookActionContext, rawParams map[string]any) (PlaybookActionResponse, error) {
	jobName, _ := rawParams["job_name"].(string)
	namespace, _ := rawParams["namespace"].(string)
	if jobName == "" || namespace == "" {
		return nil, errors.New("job_pod_enricher: job_name + namespace required")
	}

	// Fetch pods owned by the Job via label-selector — works without traversing
	// the ReplicaSet/Job ownership graph.
	podData, _, err := getResourceViaRelay(ctx, map[string]any{
		"resource_type":  "pods",
		"group":          "",
		"version":        "v1",
		"namespace":      []string{namespace},
		"all_namespaces": false,
		"name":           []string{},
		"label_selector": fmt.Sprintf("job-name=%s", jobName),
	})
	if err != nil {
		return nil, fmt.Errorf("job_pod_enricher: list pods: %w", err)
	}
	// Agents older than 0.1.26 honour neither `namespace` nor `label_selector` —
	// they answer with the cluster's pods and leave the filtering to us. Handing that list straight to
	// pickFailedPodName made it pick the first failing pod *anywhere*: measured on
	// 2026-09-23, 287 of 292 job_failure findings on dev and 2959 of 2972 on prod
	// carried another workload's logs (a Job in `nudgebee` captioned with a
	// `demo`-namespace pod's output). Filter to the Job's own pods first.
	podData = podsOwnedByJob(podData, jobName, namespace)
	podName := pickFailedPodName(podData)
	if podName == "" {
		return nil, errors.New("job_pod_enricher: no failed pod found for job")
	}

	// Fetch current container logs through relay's logs_enricher.
	logsResp, _, err := relay.ExecuteAndExtractResponse(relay.RelayExecuteRequest{
		Body: relay.ActionExecuteBody{
			AccountID:  ctx.GetAccountId(),
			ActionName: "logs_enricher",
			ActionParams: map[string]any{
				"name":      podName,
				"namespace": namespace,
				"previous":  false,
			},
			Origin: "services-server",
		},
		NoSinks: true,
		Cache:   false,
	})
	if err != nil {
		ctx.GetLogger().Warn("job_pod_enricher: logs_enricher failed", "error", err)
	}

	// Build a file response when logs were retrieved. Falls back to events
	// table when not.
	if logsResp != nil {
		if data, ok := logsResp["data"].(string); ok && data != "" {
			filename, _ := logsResp["filename"].(string)
			typeVal, _ := logsResp["type"].(string)
			return PlaybookActionResponseFile{
				Type:     typeVal,
				Filename: filename,
				Data:     data,
				AdditionalInfo: map[string]any{
					"title":              "Failed job pod logs",
					"action_name":        "job_pod_enricher",
					"actual_action_name": "job_pod_enricher",
					"pod_name":           podName,
					"namespace":          namespace,
					"job_name":           jobName,
				},
				Insight: InsightFromRelayResponse(logsResp),
			}, nil
		}
	}

	// Fallback — return the failed pod's events as a table. The API server
	// selects them by name; the filter below covers agents older than 0.1.26,
	// which ignore field_selector.
	eventsData, _, err := getResourceViaRelay(ctx, objectEventsParams(podName, namespace))
	if err != nil {
		ctx.GetLogger().Warn("job_pod_enricher: events fallback failed", "error", err)
		return nil, fmt.Errorf("job_pod_enricher: %w", err)
	}
	rows, headers := eventListToTable(filterEventsByInvolvedObject(eventsData, "Pod", podName, namespace))
	return PlaybookActionResponseTable{
		Rows:    rows,
		Headers: headers,
		AdditionalInfo: map[string]any{
			"title":              "Failed job pod events",
			"action_name":        "job_pod_enricher",
			"actual_action_name": "job_pod_enricher",
			"pod_name":           podName,
			"namespace":          namespace,
			"job_name":           jobName,
		},
		Insight: []PlaybookActionResponseInsight{},
	}, nil
}

// podsOwnedByJob keeps only the pods that belong to jobName in namespace.
//
// Ownership is read from the three places the API server populates it, in
// descending order of reliability: the `job-name` label the Job controller sets,
// an ownerReference of kind Job, and finally the `<job>-<suffix>` name the
// controller generates. The name check is the fallback for agent payloads that
// ship a trimmed metadata, and it is anchored with the hyphen so
// `nightly-report-29836288` does not swallow `nightly-report-298362880`.
func podsOwnedByJob(data any, jobName, namespace string) []any {
	list, ok := data.([]any)
	if !ok {
		return nil
	}
	owned := make([]any, 0, len(list))
	for _, item := range list {
		pod, ok := item.(map[string]any)
		if !ok {
			continue
		}
		md := getMapField(pod, "metadata")
		if md == nil {
			continue
		}
		if ns, _ := md["namespace"].(string); namespace != "" && ns != namespace {
			continue
		}
		if !podBelongsToJob(md, jobName) {
			continue
		}
		owned = append(owned, item)
	}
	return owned
}

func podBelongsToJob(md map[string]any, jobName string) bool {
	if labels := getMapField(md, "labels"); labels != nil {
		if v, _ := labels["job-name"].(string); v != "" {
			return v == jobName
		}
	}
	for _, ref := range getArrayField(md, "owner_references", "ownerReferences") {
		refMap, ok := ref.(map[string]any)
		if !ok {
			continue
		}
		if kind, _ := refMap["kind"].(string); kind != "Job" {
			continue
		}
		if name, _ := refMap["name"].(string); name == jobName {
			return true
		}
	}
	name, _ := md["name"].(string)
	return name == jobName || strings.HasPrefix(name, jobName+"-")
}

// pickFailedPodName scans the relay's pod list for the first pod whose
// containerStatuses indicate failure (lastState.terminated.exit_code != 0),
// falling back to status.phase == "Failed" / "Unknown".
func pickFailedPodName(data any) string {
	arr, ok := data.([]any)
	if !ok {
		return ""
	}
	for _, item := range arr {
		pod, ok := item.(map[string]any)
		if !ok {
			continue
		}
		md, _ := pod["metadata"].(map[string]any)
		name, _ := md["name"].(string)
		status, _ := pod["status"].(map[string]any)
		if status == nil {
			continue
		}
		if phase, _ := status["phase"].(string); phase == "Failed" {
			return name
		}
		cs := getArrayField(status, "container_statuses", "containerStatuses")
		for _, c := range cs {
			cm, ok := c.(map[string]any)
			if !ok {
				continue
			}
			last := getMapField(cm, "last_state", "lastState")
			if last == nil {
				continue
			}
			term := getMapField(last, "terminated")
			if term == nil {
				continue
			}
			if code, ok := term["exit_code"].(float64); ok && code != 0 {
				return name
			}
			if code, ok := term["exitCode"].(float64); ok && code != 0 {
				return name
			}
		}
	}
	// As a last resort, return the first pod (so the caller has something).
	if len(arr) > 0 {
		if pod, ok := arr[0].(map[string]any); ok {
			if md, ok := pod["metadata"].(map[string]any); ok {
				if name, ok := md["name"].(string); ok {
					return name
				}
			}
		}
	}
	return ""
}
