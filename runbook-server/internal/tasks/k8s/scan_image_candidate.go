package k8s

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"nudgebee/runbook/common"
	"nudgebee/runbook/config"
	"nudgebee/runbook/internal/tasks/types"
)

// scanImageCandidateTimeout covers a baseline scan and a candidate scan, each with
// its 15-minute budget and the waits at the agent's Job cap.
const scanImageCandidateTimeout = 35 * time.Minute

// ScanImageCandidateTask scans a newer tag of an image a workload runs, with the
// platform scanner, and returns what it fixes compared with the running image.
type ScanImageCandidateTask struct{}

func (t *ScanImageCandidateTask) GetName() string {
	return "security.scan_image_candidate"
}

func (t *ScanImageCandidateTask) GetDescription() string {
	return "Scan an image tag of a repository a workload already runs, and compare it with the running image. The image is pulled onto a node of the cluster and its entrypoint never runs. Nothing is stored; the result is this step's output. Can take over 30 minutes, so set the step's timeout to 35m."
}

func (t *ScanImageCandidateTask) GetDisplayName() string {
	return "Scan Image Candidate"
}

func (t *ScanImageCandidateTask) Execute(taskCtx types.TaskContext, params map[string]any) (any, error) {
	accountId := taskCtx.GetAccountID()
	if id, ok := params["account_id"].(string); ok && id != "" {
		accountId = id
	}
	namespace, _ := params["namespace"].(string)
	workload, _ := params["workload"].(string)
	image, _ := params["image"].(string)
	baseline, _ := params["baseline_image"].(string)
	if namespace == "" || workload == "" || image == "" {
		return nil, errors.New("namespace, workload, and image are required")
	}
	if !k8sNameRegex.MatchString(namespace) {
		return nil, fmt.Errorf("invalid namespace format: %s", namespace)
	}

	requestContext := taskCtx.GetNewRequestContext()
	resp, err := common.HttpPost(
		scanEndpoint()+"/rpc/recommendation",
		common.HttpWithContext(taskCtx.GetContext()),
		common.HttpWithTimeout(scanImageCandidateTimeout),
		common.HttpWithHeaders(map[string]string{
			"Content-Type":   "application/json",
			"Accept":         "application/json",
			"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
			"x-tenant-id":    requestContext.GetSecurityContext().GetTenantId(),
			"x-user-id":      requestContext.GetSecurityContext().GetUserId(),
		}),
		common.HttpWithJsonBody(map[string]any{
			"action": map[string]any{"name": "security_execute_image_candidate_scan"},
			"input": map[string]any{"object": map[string]any{
				"account_id":     accountId,
				"namespace":      namespace,
				"workload":       workload,
				"image":          image,
				"baseline_image": baseline,
			}},
		}),
	)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			taskCtx.GetLogger().Debug("failed to close response body", "error", closeErr)
		}
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("image candidate scan returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var result map[string]any
	if err := common.UnmarshalJson(body, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// scanEndpoint is the worker Service when one is set, the same split the cron
// triggers use, so a scan held for half an hour does not sit on an API pod.
func scanEndpoint() string {
	if u := strings.TrimSpace(config.Config.ServiceCronEndpoint); u != "" {
		return strings.TrimRight(u, "/")
	}
	return strings.TrimRight(config.Config.ServiceEndpoint, "/")
}

func (t *ScanImageCandidateTask) InputSchema() *types.Schema {
	return &types.Schema{
		Properties: map[string]types.Property{
			"account_id": {
				Type:  types.PropertyTypeAccount,
				Title: "Account",
				Order: 1,
			},
			"namespace": {
				Type:      types.PropertyTypeString,
				Required:  true,
				Title:     "Namespace",
				Order:     2,
				DependsOn: []string{"account_id"},
			},
			"workload": {
				Type:        types.PropertyTypeString,
				Required:    true,
				Description: "Workload running the repository of the image.",
				Title:       "Workload",
				Order:       3,
				DependsOn:   []string{"account_id", "namespace"},
			},
			"image": {
				Type:        types.PropertyTypeString,
				Required:    true,
				Description: "Image to scan, with a tag or digest. Must be a repository the workload runs.",
				Title:       "Image",
				Order:       4,
			},
			"baseline_image": {
				Type:        types.PropertyTypeString,
				Description: "Running image to compare with. Without it, the result lists what the image still has.",
				Title:       "Baseline Image",
				Order:       5,
			},
		},
	}
}

func (t *ScanImageCandidateTask) OutputSchema() *types.Schema {
	return &types.Schema{
		Properties: map[string]types.Property{
			"outcome":    {Type: types.PropertyTypeString},
			"verdict":    {Type: types.PropertyTypeString},
			"fixed":      {Type: types.PropertyTypeArray},
			"left":       {Type: types.PropertyTypeArray},
			"new":        {Type: types.PropertyTypeArray},
			"counts":     {Type: types.PropertyTypeObject},
			"scanned_at": {Type: types.PropertyTypeString},
			"analysers":  {Type: types.PropertyTypeArray},
			"notes":      {Type: types.PropertyTypeArray},
		},
	}
}
