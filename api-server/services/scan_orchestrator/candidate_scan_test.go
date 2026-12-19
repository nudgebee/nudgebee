package scan_orchestrator

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"nudgebee/services/internal/database/models"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func rec(pkg, cve, severity, fixed string) Recommendation {
	v := &models.Vulnerability{PackageName: pkg, VulnId: cve}
	if fixed != "" {
		v.FixedVersion = &fixed
	}
	return Recommendation{Severity: severity, Vulnerability: v}
}

func scanOf(analysers []string, recs ...Recommendation) imageScan {
	set := map[string]struct{}{}
	for _, a := range analysers {
		set[a] = struct{}{}
	}
	return imageScan{findings: severeFindings(recs), analysers: set}
}

// stubImageScans returns the scan for each image, and records the accounts asked.
func stubImageScans(t *testing.T, scans map[string]imageScan, errs map[string]error) *[]ScanAccount {
	t.Helper()
	orig := runImageScanFn
	t.Cleanup(func() { runImageScanFn = orig })
	asked := &[]ScanAccount{}
	runImageScanFn = func(_ *security.RequestContext, a ScanAccount) (imageScan, error) {
		*asked = append(*asked, a)
		if err := errs[a.TargetImage]; err != nil {
			return imageScan{}, err
		}
		return scans[a.TargetImage], nil
	}
	return asked
}

func candidate() CandidateTarget {
	return CandidateTarget{
		AccountID: "a", TenantID: "t", Namespace: "ns", Pod: "web-1", Node: "node-1", Arch: "arm64",
		Image: "example.com/app:v2", BaselineImage: "example.com/app:v1",
	}
}

var osAnalyser = []string{"os-pkgs/alpine"}

func TestRunCandidateScan_FixedWithNothingNewIsAnUpgrade(t *testing.T) {
	asked := stubImageScans(t, map[string]imageScan{
		"example.com/app:v1": scanOf(osAnalyser, rec("openssl", "CVE-1", "High", "3.1"), rec("zlib", "CVE-2", "Critical", "1.3")),
		"example.com/app:v2": scanOf(osAnalyser, rec("zlib", "CVE-2", "Critical", "1.3")),
	}, nil)

	got := RunCandidateScan(persistTestCtx(), candidate())

	assert.Equal(t, CandidateScanned, got.Outcome)
	assert.Equal(t, CandidateVerdictUpgrade, got.Verdict)
	assert.Equal(t, CandidateCounts{Fixed: 1, Left: 1, New: 0}, got.Counts)
	assert.Equal(t, "openssl", got.Fixed[0].Package)
	assert.Equal(t, []string{"os-pkgs/alpine"}, got.Analysers)
	assert.Contains(t, got.Notes[0], "JAR")
	assert.NotEmpty(t, got.ScannedAt)

	// The baseline is pinned to the node holding it, the candidate goes to the scheduler.
	require.Len(t, *asked, 2)
	assert.Equal(t, "node-1", (*asked)[0].TargetNode)
	assert.Empty(t, (*asked)[0].CandidateArch)
	assert.Empty(t, (*asked)[1].TargetNode)
	assert.Equal(t, "arm64", (*asked)[1].CandidateArch)
	assert.Equal(t, "web-1", (*asked)[1].TargetPodName)
}

func TestRunCandidateScan_NewFindingHolds(t *testing.T) {
	stubImageScans(t, map[string]imageScan{
		"example.com/app:v1": scanOf(osAnalyser, rec("openssl", "CVE-1", "High", "3.1")),
		"example.com/app:v2": scanOf(osAnalyser, rec("curl", "CVE-3", "High", "8.1")),
	}, nil)

	got := RunCandidateScan(persistTestCtx(), candidate())

	assert.Equal(t, CandidateVerdictHold, got.Verdict)
	assert.Equal(t, CandidateCounts{Fixed: 1, New: 1}, got.Counts)
}

// A CVE that stays through a version bump is the same package and CVE, however
// the row's own id changes with the version.
func TestRunCandidateScan_VersionBumpWithTheCVEStillThereIsLeft(t *testing.T) {
	bumped := rec("openssl", "CVE-1", "High", "3.2")
	bumped.AccountObjectID = "example.com/app:v2-openssl@3.1.5-CVE-1"
	before := rec("openssl", "CVE-1", "High", "3.2")
	before.AccountObjectID = "example.com/app:v1-openssl@3.1.4-CVE-1"
	stubImageScans(t, map[string]imageScan{
		"example.com/app:v1": scanOf(osAnalyser, before),
		"example.com/app:v2": scanOf(osAnalyser, bumped),
	}, nil)

	got := RunCandidateScan(persistTestCtx(), candidate())

	assert.Equal(t, CandidateCounts{Left: 1}, got.Counts)
	assert.Equal(t, CandidateVerdictHold, got.Verdict)
}

func TestRunCandidateScan_OnlyFixableCriticalAndHighCount(t *testing.T) {
	stubImageScans(t, map[string]imageScan{
		"example.com/app:v1": scanOf(osAnalyser, rec("a", "CVE-1", "Medium", "1"), rec("b", "CVE-2", "High", "")),
		"example.com/app:v2": scanOf(osAnalyser),
	}, nil)

	got := RunCandidateScan(persistTestCtx(), candidate())

	assert.Equal(t, CandidateCounts{}, got.Counts)
	assert.Equal(t, CandidateVerdictHold, got.Verdict)
}

func TestRunCandidateScan_NewFindingWithNoFixHolds(t *testing.T) {
	stubImageScans(t, map[string]imageScan{
		"example.com/app:v1": scanOf(osAnalyser, rec("openssl", "CVE-1", "High", "3.1")),
		"example.com/app:v2": scanOf(osAnalyser, rec("glibc", "CVE-9", "Critical", "")),
	}, nil)

	got := RunCandidateScan(persistTestCtx(), candidate())

	assert.Equal(t, CandidateCounts{Fixed: 1, New: 1}, got.Counts)
	assert.Equal(t, CandidateVerdictHold, got.Verdict)
	assert.Equal(t, "CVE-9", got.New[0].CVE)
}

func TestRunCandidateScan_CVEThatLostItsFixIsNotFixed(t *testing.T) {
	stubImageScans(t, map[string]imageScan{
		"example.com/app:v1": scanOf(osAnalyser, rec("openssl", "CVE-1", "High", "3.1")),
		"example.com/app:v2": scanOf(osAnalyser, rec("openssl", "CVE-1", "High", "")),
	}, nil)

	got := RunCandidateScan(persistTestCtx(), candidate())

	assert.Equal(t, CandidateCounts{}, got.Counts)
	assert.Equal(t, CandidateVerdictHold, got.Verdict)
}

func TestRunCandidateScan_NoPackageClassIsNotClean(t *testing.T) {
	stubImageScans(t, map[string]imageScan{"example.com/app:v1": scanOf(nil)}, nil)

	got := RunCandidateScan(persistTestCtx(), CandidateTarget{
		AccountID: "a", TenantID: "t", Namespace: "ns", Pod: "web-1", Node: "node-1", Image: "example.com/app:v1",
	})

	assert.Equal(t, CandidateVerdictHold, got.Verdict)
	assert.Contains(t, strings.Join(got.Notes, " "), "does not show the image is clean")
}

// An image Trivy found no OS in reports no OS findings; that fixes nothing.
func TestRunCandidateScan_LosingTheOSHolds(t *testing.T) {
	stubImageScans(t, map[string]imageScan{
		"example.com/app:v1": scanOf(osAnalyser, rec("openssl", "CVE-1", "High", "3.1")),
		"example.com/app:v2": scanOf(nil),
	}, nil)

	got := RunCandidateScan(persistTestCtx(), candidate())

	assert.Equal(t, CandidateCounts{Fixed: 1}, got.Counts)
	assert.Equal(t, CandidateVerdictHold, got.Verdict)
	assert.Contains(t, got.Notes[len(got.Notes)-1], "No OS packages")
}

func TestRunCandidateScan_NoBaselineListsWhatIsLeft(t *testing.T) {
	asked := stubImageScans(t, map[string]imageScan{
		"example.com/app:v1": scanOf(osAnalyser, rec("openssl", "CVE-1", "High", "3.1")),
	}, nil)

	got := RunCandidateScan(persistTestCtx(), CandidateTarget{
		AccountID: "a", TenantID: "t", Namespace: "ns", Pod: "web-1", Node: "node-1", Image: "example.com/app:v1",
	})

	assert.Equal(t, CandidateCounts{Left: 1}, got.Counts)
	assert.Equal(t, CandidateVerdictHold, got.Verdict)
	require.Len(t, *asked, 1)
	assert.Equal(t, "node-1", (*asked)[0].TargetNode)
}

func TestRunCandidateScan_WhatDidNotFinishIsNeverClean(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"at the cap", fmt.Errorf("schedule: %w", ErrAgentAtCap), CandidateDeferred},
		{"no node", errors.New("scan_orchestrator: job j ended in Failed: unschedulable: 0/3 nodes are available"), CandidateDeferred},
		{"pull", errors.New("scan_orchestrator: job j ended in Failed: image pull failed: ImagePullBackOff"), CandidateUnscannable},
		{"oom", errors.New("scan_orchestrator: job j ended in Failed: Job has reached the specified backoff limit"), CandidateFailed},
		{"truncated", errors.New("parse: image_scan: parse json: unexpected end of JSON input"), CandidateFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubImageScans(t, map[string]imageScan{"example.com/app:v1": scanOf(osAnalyser)},
				map[string]error{"example.com/app:v2": tc.err})

			got := RunCandidateScan(persistTestCtx(), candidate())

			assert.Equal(t, tc.want, got.Outcome)
			assert.Empty(t, got.Verdict)
			assert.Contains(t, got.Notes[len(got.Notes)-1], "image: ")
		})
	}
}

func TestRunCandidateScan_NoBaselineScanNoCandidateScan(t *testing.T) {
	asked := stubImageScans(t, nil, map[string]error{"example.com/app:v1": errors.New("boom")})

	got := RunCandidateScan(persistTestCtx(), candidate())

	assert.Equal(t, CandidateFailed, got.Outcome)
	assert.Len(t, *asked, 1)
}

func TestRunCandidateScan_CutListsKeepTheWorstAndTheCounts(t *testing.T) {
	var recs []Recommendation
	for i := 0; i < candidateFindingCap+5; i++ {
		recs = append(recs, rec(fmt.Sprintf("p%d", i), fmt.Sprintf("CVE-%03d", i), "High", "1"))
	}
	recs = append(recs, rec("worst", "CVE-999", "Critical", "1"))
	stubImageScans(t, map[string]imageScan{
		"example.com/app:v1": scanOf(osAnalyser, recs...),
		"example.com/app:v2": scanOf(osAnalyser),
	}, nil)

	got := RunCandidateScan(persistTestCtx(), candidate())

	assert.Len(t, got.Fixed, candidateFindingCap)
	assert.Equal(t, "worst", got.Fixed[0].Package)
	assert.Equal(t, candidateFindingCap+6, got.Counts.Fixed)
	assert.Equal(t, CandidateVerdictUpgrade, got.Verdict)
}

func TestRunCandidateScan_EmptyListsAreArrays(t *testing.T) {
	stubImageScans(t, nil, map[string]error{"example.com/app:v1": errors.New("boom")})

	body, err := json.Marshal(RunCandidateScan(persistTestCtx(), candidate()))

	require.NoError(t, err)
	assert.Contains(t, string(body), `"fixed":[]`)
	assert.Contains(t, string(body), `"analysers":[]`)
}

func TestReportAnalysers(t *testing.T) {
	var report imageScanReport
	require.NoError(t, json.Unmarshal([]byte(imageScanFixture), &report))

	got := reportAnalysers(report)

	assert.True(t, hasOSPackages(got))
	assert.Contains(t, got, "os-pkgs/alpine")
}

func TestBuildImageScanSpec_Candidate(t *testing.T) {
	spec := buildImageScanSpec(ScanAccount{
		AccountID: "acc", TenantID: "ten", TargetImage: "example.com/app:v2",
		TargetNamespace: "app", TargetPodName: "web-1", CandidateArch: "arm64",
	}, nil)

	assert.Empty(t, spec.NodeName)
	assert.Equal(t, "Always", spec.ImagePullPolicy)
	assert.Equal(t, map[string]string{"kubernetes.io/arch": "arm64"}, spec.NodeSelector)
	require.NotNil(t, spec.ImagePullSecretsFrom)

	// The wire shape the agent decodes into corev1.ResourceRequirements.
	body, err := json.Marshal(spec)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"resources":{"requests":{"memory":"256Mi"},"limits":{"memory":"2Gi"}}`)
	assert.Contains(t, string(body), `"node_selector":{"kubernetes.io/arch":"arm64"}`)
}

func TestBuildImageScanSpec_ScheduledScanCarriesNoCandidateFields(t *testing.T) {
	spec := buildImageScanSpec(ScanAccount{TargetImage: "example.com/app:v1", TargetNode: "n"}, nil)

	body, err := json.Marshal(spec)

	require.NoError(t, err)
	assert.NotContains(t, string(body), "resources")
	assert.NotContains(t, string(body), "node_selector")
	assert.Equal(t, "IfNotPresent", spec.ImagePullPolicy)
}
