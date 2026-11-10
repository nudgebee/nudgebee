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

// scanImageCandidateTimeout bounds the call that starts a scan or reads one. The
// scan itself runs in the background on services-server, so a deploy there does
// not lose it.
const scanImageCandidateTimeout = 2 * time.Minute

// ScanImageCandidateTask starts a background scan of a newer tag of an image a
// workload runs, with the platform scanner. It returns a scan id at once; the
// result is read with GetImageCandidateScanTask.
type ScanImageCandidateTask struct{}

func (t *ScanImageCandidateTask) GetName() string {
	return "security.scan_image_candidate"
}

func (t *ScanImageCandidateTask) GetDescription() string {
	return "Start a background scan of an image tag of a repository a workload already runs, to compare it with the running image. The image is pulled onto a node of the cluster and its entrypoint never runs. Returns scan_id and status at once; the scan can take over 30 minutes, so read its result later with security.get_image_candidate_scan. Nothing else is stored."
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
	return callImageCandidateScanAction(taskCtx, "security_execute_image_candidate_scan", map[string]any{
		"account_id":     accountId,
		"namespace":      namespace,
		"workload":       workload,
		"image":          image,
		"baseline_image": baseline,
	})
}

// callImageCandidateScanAction posts one RPC action to services-server and
// returns its JSON object.
func callImageCandidateScanAction(taskCtx types.TaskContext, action string, object map[string]any) (map[string]any, error) {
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
			"action": map[string]any{"name": action},
			"input":  map[string]any{"object": object},
		}),
	)
	if err != nil {
		return nil, common.PeerTransportError(taskCtx.GetContext(), "Nudgebee API", err)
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
		return nil, common.PeerResponseError(taskCtx.GetContext(), "Nudgebee API", resp.StatusCode, body)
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
			"scan_id": {Type: types.PropertyTypeString},
			"status":  {Type: types.PropertyTypeString},
		},
	}
}

// GetImageCandidateScanTask reads a scan started by ScanImageCandidateTask.
type GetImageCandidateScanTask struct{}

func (t *GetImageCandidateScanTask) GetName() string {
	return "security.get_image_candidate_scan"
}

func (t *GetImageCandidateScanTask) GetDescription() string {
	return "Read a scan started by security.scan_image_candidate, by its scan_id. status is running until the scan ends, then done, and result holds outcome, verdict, fixed, left, new, counts, scanned_at, analysers and notes. Makes no change."
}

func (t *GetImageCandidateScanTask) GetDisplayName() string {
	return "Get Image Candidate Scan"
}

func (t *GetImageCandidateScanTask) Execute(taskCtx types.TaskContext, params map[string]any) (any, error) {
	scanID, _ := params["scan_id"].(string)
	if scanID == "" {
		return nil, errors.New("scan_id is required")
	}
	return callImageCandidateScanAction(taskCtx, "security_get_image_candidate_scan", map[string]any{"scan_id": scanID})
}

func (t *GetImageCandidateScanTask) InputSchema() *types.Schema {
	return &types.Schema{
		Properties: map[string]types.Property{
			"scan_id": {
				Type:        types.PropertyTypeString,
				Required:    true,
				Description: "The scan_id security.scan_image_candidate returned.",
				Title:       "Scan ID",
				Order:       1,
			},
		},
	}
}

func (t *GetImageCandidateScanTask) OutputSchema() *types.Schema {
	return &types.Schema{
		Properties: map[string]types.Property{
			"scan_id": {Type: types.PropertyTypeString},
			"status":  {Type: types.PropertyTypeString},
			"result":  {Type: types.PropertyTypeObject},
		},
	}
}
