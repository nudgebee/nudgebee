package recommendation

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/scan_orchestrator"
	"nudgebee/services/security"
)

// imageCandidateProtocolVersion is the first agent protocol that honours a Job's
// limits and node selector. An older agent ignores both fields and would run the
// Job unbounded, on any node, so it is refused.
const imageCandidateProtocolVersion = 2

var imageRefPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:-]*(@sha256:[a-f0-9]{64})?$`)

// Seams for tests.
var (
	checkImageScanAccessFn = checkImageScanAccess
	workloadImagesFn       = workloadImages
	nodeArchFn             = nodeArch
	agentProtocolFn        = agentProtocol
	queueCandidateScanFn   = queueCandidateScan
)

// runningImage is a running pod of the workload and one image it runs.
type runningImage struct {
	Image string `db:"image"`
	Pod   string `db:"name"`
	Node  string `db:"node"`
}

// ScanImageCandidate scans an image of a repository the workload already runs,
// and compares it with the running image when given one. It checks the request,
// queues the scan for the worker and returns its id at once: the scans take
// minutes, and a request held that long is lost when the pod serving it is
// replaced. GetImageCandidateScan reads the result. No row reaches the Image Scan tab.
func ScanImageCandidate(ctx *security.RequestContext, query ImageCandidateScanRequest) (ImageCandidateScanState, error) {
	var none ImageCandidateScanState
	if !validImageRef(query.Image) {
		return none, common.ErrorBadRequest("image must be a repository with a tag or digest")
	}
	if query.BaselineImage != "" && !validImageRef(query.BaselineImage) {
		return none, common.ErrorBadRequest("baseline_image must be a repository with a tag or digest")
	}
	a, dbms, err := checkImageScanAccessFn(ctx, query.AccountId, query.Namespace)
	if err != nil {
		return none, err
	}
	running, err := workloadImagesFn(dbms, query.AccountId, query.Namespace, query.Workload)
	if err != nil {
		return none, err
	}
	target, err := candidateTarget(query, running)
	if err != nil {
		return none, err
	}
	target.AccountID, target.TenantID = query.AccountId, a.Tenant

	// A proof scan of the running image reuses its node, as a scheduled scan does.
	// Everything else may be on no node, so it needs the new Job fields.
	proof := query.BaselineImage == "" && isRunning(running, query.Image)
	if !proof {
		version, err := agentProtocolFn(dbms, query.AccountId)
		if err != nil {
			return none, err
		}
		if version < imageCandidateProtocolVersion {
			return none, common.ErrorBadRequest("the agent on this account is too old to scan an image that is not running: upgrade it")
		}
		arch, err := nodeArchFn(dbms, query.AccountId, target.Node)
		if err != nil {
			return none, err
		}
		if arch == "" {
			return none, common.ErrorBadRequest("the architecture of node " + target.Node + " is unknown")
		}
		target.Arch = arch
	}
	id, err := queueCandidateScanFn(ctx, target)
	if err != nil {
		return none, err
	}
	return ImageCandidateScanState{ScanId: id, Status: candidateScanRunning}, nil
}

// candidateTarget picks the running pod the scan leans on, and refuses an image
// that is not of a repository the workload runs. The baseline must itself be
// running, because its scan is pinned to a node that holds it.
func candidateTarget(query ImageCandidateScanRequest, running []runningImage) (scan_orchestrator.CandidateTarget, error) {
	target := scan_orchestrator.CandidateTarget{
		Namespace:     query.Namespace,
		Image:         query.Image,
		BaselineImage: query.BaselineImage,
	}
	var match *runningImage
	for i := range running {
		r := &running[i]
		if query.BaselineImage != "" {
			if sameImage(r.Image, query.BaselineImage) {
				match = r
				break
			}
			continue
		}
		if sameImage(r.Image, query.Image) {
			match = r
			break
		}
		if match == nil && sameRepository(r.Image, query.Image) {
			match = r
		}
	}
	if query.BaselineImage != "" {
		if match == nil {
			return target, common.ErrorBadRequest("baseline_image is not running in workload " + query.Workload)
		}
		if !sameRepository(query.BaselineImage, query.Image) {
			return target, common.ErrorBadRequest("image is not the same repository as baseline_image")
		}
	}
	if match == nil {
		return target, common.ErrorBadRequest("image is not a repository running in workload " + query.Workload)
	}
	target.Pod, target.Node = match.Pod, match.Node
	return target, nil
}

func isRunning(running []runningImage, image string) bool {
	for _, r := range running {
		if sameImage(r.Image, image) {
			return true
		}
	}
	return false
}

// validImageRef accepts a reference with an explicit tag or digest: a bare name
// means whatever latest is at pull time, which no result could be pinned to.
func validImageRef(ref string) bool {
	if !imageRefPattern.MatchString(ref) {
		return false
	}
	_, _, tag, digest := core.ParseImageRef(ref)
	return digest != "" || strings.HasSuffix(ref, ":"+tag)
}

// sameRepository compares two references without their tags, reading a Docker Hub
// short name the way the runtime does.
func sameRepository(a, b string) bool {
	return normalRepository(a) == normalRepository(b)
}

// sameImage compares two references the same way, so a runtime that reports
// docker.io/library/nginx:1.27 still matches a spec that says nginx:1.27.
func sameImage(a, b string) bool {
	_, _, tagA, digestA := core.ParseImageRef(a)
	_, _, tagB, digestB := core.ParseImageRef(b)
	return sameRepository(a, b) && tagA == tagB && digestA == digestB
}

func normalRepository(ref string) string {
	registry, repository, _, _ := core.ParseImageRef(ref)
	if registry == "index.docker.io" {
		registry = "docker.io"
	}
	if registry == "docker.io" && !strings.Contains(repository, "/") {
		repository = "library/" + repository
	}
	return registry + "/" + repository
}

func workloadImages(dbms *database.DatabaseManager, accountId, namespace, workload string) ([]runningImage, error) {
	rows := []runningImage{}
	err := dbms.Db.Select(&rows, `
		SELECT DISTINCT ON (container->>'image') container->>'image' AS image, cr.name, cr.meta->>'node' AS node
		  FROM k8s_pods cr,
		       LATERAL jsonb_array_elements(
		           CASE WHEN jsonb_typeof(cr.meta->'config'->'containers') = 'array'
		                THEN cr.meta->'config'->'containers' ELSE '[]'::jsonb END) AS container
		 WHERE cr.is_active IS NOT FALSE
		   AND cr.status = 'Running'
		   AND cr.cloud_account_id = $1
		   AND cr.namespace = $2
		   AND cr.workload_name = $3
		   AND COALESCE(container->>'image', '') != ''
		   AND COALESCE(cr.meta->>'node', '') != ''
		 ORDER BY container->>'image', cr.name
		 LIMIT 50`, accountId, namespace, workload)
	if err != nil {
		return nil, fmt.Errorf("recommendation: read workload images: %w", err)
	}
	return rows, nil
}

func nodeArch(dbms *database.DatabaseManager, accountId, node string) (string, error) {
	var arch sql.NullString
	err := dbms.Db.Get(&arch, `
		SELECT labels->>'kubernetes.io/arch'
		  FROM k8s_nodes
		 WHERE cloud_account_id = $1 AND name = $2 AND is_active IS NOT FALSE
		 ORDER BY updated_at DESC
		 LIMIT 1`, accountId, node)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("recommendation: read node architecture: %w", err)
	}
	return arch.String, nil
}

// agentProtocol reads what the agent sent in its greeting, not agent.version:
// that follows the chart, and an upgrade can bump it while the binary stays old.
// An agent that sent none reads as 0.
func agentProtocol(dbms *database.DatabaseManager, accountId string) (int, error) {
	var version sql.NullString
	err := dbms.Db.Get(&version, `
		SELECT connection_status->'agentBuild'->>'protocolVersion'
		  FROM agent
		 WHERE cloud_account_id = $1 AND type = 'k8s'
		 ORDER BY updated_at DESC, id DESC
		 LIMIT 1`, accountId)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("recommendation: read agent protocol: %w", err)
	}
	n, err := strconv.Atoi(version.String)
	if err != nil {
		return 0, nil
	}
	return n, nil
}
