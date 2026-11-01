package recommendation

import (
	"errors"
	"testing"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/scan_orchestrator"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	runningV1 = "registry.example.com:5000/team/app:v1"
	nextV2    = "registry.example.com:5000/team/app:v2"
)

// stubCandidateScan answers the seams; asked records what reached the scanner.
func stubCandidateScan(t *testing.T, protocol int, arch string) *[]scan_orchestrator.CandidateTarget {
	t.Helper()
	origAccess, origImages, origArch, origProtocol, origRun := checkImageScanAccessFn, workloadImagesFn, nodeArchFn, agentProtocolFn, runCandidateScanFn
	t.Cleanup(func() {
		checkImageScanAccessFn, workloadImagesFn, nodeArchFn, agentProtocolFn, runCandidateScanFn = origAccess, origImages, origArch, origProtocol, origRun
	})
	asked := &[]scan_orchestrator.CandidateTarget{}
	checkImageScanAccessFn = func(*security.RequestContext, string, string) (models.Account, *database.DatabaseManager, error) {
		return models.Account{Tenant: "tenant-1"}, nil, nil
	}
	workloadImagesFn = func(*database.DatabaseManager, string, string, string) ([]runningImage, error) {
		return []runningImage{{Image: runningV1, Pod: "web-1", Node: "node-1"}, {Image: "docker.io/library/nginx:1.27", Pod: "web-1", Node: "node-1"}}, nil
	}
	nodeArchFn = func(*database.DatabaseManager, string, string) (string, error) { return arch, nil }
	agentProtocolFn = func(*database.DatabaseManager, string) (int, error) { return protocol, nil }
	runCandidateScanFn = func(_ *security.RequestContext, target scan_orchestrator.CandidateTarget) scan_orchestrator.CandidateScanResult {
		*asked = append(*asked, target)
		return scan_orchestrator.CandidateScanResult{Outcome: scan_orchestrator.CandidateScanned}
	}
	return asked
}

func candidateRequest(image, baseline string) ImageCandidateScanRequest {
	return ImageCandidateScanRequest{AccountId: "acc", Namespace: "ns", Workload: "web", Image: image, BaselineImage: baseline}
}

func TestScanImageCandidate_NewTagGoesToTheScheduler(t *testing.T) {
	asked := stubCandidateScan(t, 2, "arm64")

	got, err := ScanImageCandidate(imageScanTestCtx(), candidateRequest(nextV2, runningV1))

	require.NoError(t, err)
	assert.Equal(t, scan_orchestrator.CandidateScanned, got.Outcome)
	require.Len(t, *asked, 1)
	target := (*asked)[0]
	assert.Equal(t, "arm64", target.Arch)
	assert.Equal(t, "node-1", target.Node)
	assert.Equal(t, "web-1", target.Pod)
	assert.Equal(t, "tenant-1", target.TenantID)
	assert.Equal(t, runningV1, target.BaselineImage)
}

func TestScanImageCandidate_ProofScanNeedsNoNewAgent(t *testing.T) {
	asked := stubCandidateScan(t, 0, "")

	_, err := ScanImageCandidate(imageScanTestCtx(), candidateRequest(runningV1, ""))

	require.NoError(t, err)
	require.Len(t, *asked, 1)
	assert.Empty(t, (*asked)[0].Arch)
	assert.Equal(t, "node-1", (*asked)[0].Node)
}

func TestScanImageCandidate_Refusals(t *testing.T) {
	cases := []struct {
		name     string
		protocol int
		arch     string
		image    string
		baseline string
		want     string
	}{
		{"another repository", 2, "amd64", "registry.example.com:5000/team/other:v2", "", "not a repository running"},
		{"another registry", 2, "amd64", "mirror.example.com/team/app:v2", "", "not a repository running"},
		{"baseline not running", 2, "amd64", nextV2, "registry.example.com:5000/team/app:v0", "baseline_image is not running"},
		{"baseline of another repository", 2, "amd64", "registry.example.com:5000/team/other:v2", runningV1, "not the same repository"},
		{"no tag", 2, "amd64", "registry.example.com:5000/team/app", "", "tag or digest"},
		{"shell", 2, "amd64", "app:v1;reboot", "", "tag or digest"},
		{"flag", 2, "amd64", "--config=x:v1", "", "tag or digest"},
		{"old agent", 1, "amd64", nextV2, runningV1, "too old"},
		{"agent without a protocol", 0, "amd64", nextV2, "", "too old"},
		{"unknown architecture", 2, "", nextV2, runningV1, "architecture"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			asked := stubCandidateScan(t, tc.protocol, tc.arch)

			_, err := ScanImageCandidate(imageScanTestCtx(), candidateRequest(tc.image, tc.baseline))

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Empty(t, *asked, "refused before any Job")
		})
	}
}

func TestScanImageCandidate_AccountSettingsRefuse(t *testing.T) {
	asked := stubCandidateScan(t, 2, "amd64")
	checkImageScanAccessFn = func(*security.RequestContext, string, string) (models.Account, *database.DatabaseManager, error) {
		return models.Account{}, nil, common.ErrorBadRequest("image scanning is disabled for namespace ns")
	}

	_, err := ScanImageCandidate(imageScanTestCtx(), candidateRequest(nextV2, runningV1))

	require.Error(t, err)
	assert.Empty(t, *asked)
}

func TestScanImageCandidate_ReadFailureIsAnError(t *testing.T) {
	asked := stubCandidateScan(t, 2, "amd64")
	workloadImagesFn = func(*database.DatabaseManager, string, string, string) ([]runningImage, error) {
		return nil, errors.New("db down")
	}

	_, err := ScanImageCandidate(imageScanTestCtx(), candidateRequest(nextV2, ""))

	require.Error(t, err)
	assert.Empty(t, *asked)
}

func TestSameRepository(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"nginx:1.27", "docker.io/library/nginx:1.29", true},
		{"nginx:1.27", "index.docker.io/library/nginx:1.29", true},
		{"grafana/grafana:11", "docker.io/grafana/grafana:12", true},
		{"example.com:5000/app:v1", "example.com:5000/app@sha256:" + sha, true},
		{"example.com/app:v1", "example.com:5000/app:v1", false},
		{"nginx:1.27", "bitnami/nginx:1.27", false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, sameRepository(tc.a, tc.b), "%s vs %s", tc.a, tc.b)
	}
}

const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestSameImage(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"nginx:1.27", "nginx:1.27", true},
		{"nginx:1.27", "docker.io/library/nginx:1.27", true},
		{"example.com/app:v1", "example.com/app:v1", true},
		{"nginx:1.27", "nginx:1.28", false},
		{"example.com/app:v1", "example.org/app:v1", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, sameImage(c.a, c.b), "%s vs %s", c.a, c.b)
	}
}

func TestValidImageRef(t *testing.T) {
	for _, ref := range []string{"nginx:1.27", "example.com:5000/a/b:v1-rc.1", "example.com/a@sha256:" + sha} {
		assert.True(t, validImageRef(ref), ref)
	}
	for _, ref := range []string{"", "nginx", "example.com:5000/app", "a b:1", "a:1\nb", "a@sha256:short", "$(x):1"} {
		assert.False(t, validImageRef(ref), ref)
	}
}
