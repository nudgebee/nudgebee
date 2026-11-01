package scan_orchestrator

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"nudgebee/services/security"
)

// Candidate scan outcomes. Only CandidateScanned carries a verdict; none of the
// others reads as clean.
const (
	CandidateScanned     = "scanned"
	CandidateDeferred    = "deferred"    // the cluster had no room now; try again later
	CandidateUnscannable = "unscannable" // the image could not be pulled
	CandidateFailed      = "failed"

	CandidateVerdictUpgrade = "upgrade"
	CandidateVerdictHold    = "hold"
)

const (
	// Measured with the Job's flags on a cold cache: 135-176 MiB on images of
	// 152-538 MB. A sampled peak, so the limit keeps a wide margin.
	candidateScanMemoryRequest = "256Mi"
	candidateScanMemoryLimit   = "2Gi"

	// candidateFindingCap bounds each list in a result, which is stored on the
	// automation's execution. The counts and the verdict see every finding.
	candidateFindingCap = 100

	// unschedulableMarker is the reason prefix the agent reports for a Job no node
	// can take. Keep in sync with k8s-agent's scanners.unschedulable.
	unschedulableMarker = "unschedulable: "

	candidateJarNote = "JAR, WAR and EAR contents were not scanned, so Java dependencies inside them are outside fixed, left and new."
)

// CandidateTarget is one candidate scan: Image, and optionally the running
// BaselineImage it would replace. Pod and Namespace source the pull secrets. Node
// pins a scan of an image already on it; Arch marks Image as a candidate that may
// be on no node. A proof scan of a running image sets Node for Image and no Arch.
type CandidateTarget struct {
	AccountID     string
	TenantID      string
	Namespace     string
	Pod           string
	Node          string
	Arch          string
	Image         string
	BaselineImage string
}

// CandidateFinding is one CVE on one package.
type CandidateFinding struct {
	Package      string `json:"package"`
	CVE          string `json:"cve"`
	Severity     string `json:"severity"`
	FixedVersion string `json:"fixed_version"`
}

// CandidateCounts are the full sizes of the lists, which may be cut.
type CandidateCounts struct {
	Fixed int `json:"fixed"`
	Left  int `json:"left"`
	New   int `json:"new"`
}

// CandidateScanResult is what a candidate scan returns. Nothing is persisted.
type CandidateScanResult struct {
	Outcome   string             `json:"outcome"`
	Verdict   string             `json:"verdict,omitempty"`
	Fixed     []CandidateFinding `json:"fixed"`
	Left      []CandidateFinding `json:"left"`
	New       []CandidateFinding `json:"new"`
	Counts    CandidateCounts    `json:"counts"`
	ScannedAt string             `json:"scanned_at,omitempty"`
	Analysers []string           `json:"analysers"`
	Notes     []string           `json:"notes"`
}

// imageScan is one image's Critical and High findings and what Trivy analysed to get them.
type imageScan struct {
	findings  map[string]CandidateFinding
	analysers map[string]struct{}
}

// runImageScanFn is a seam for tests.
var runImageScanFn = runImageScan

// RunCandidateScan scans the baseline, then the image, one at a time. A baseline
// that cannot be scanned ends the call: without it nothing can be compared.
func RunCandidateScan(ctx *security.RequestContext, t CandidateTarget) CandidateScanResult {
	account := ScanAccount{
		AccountID:       t.AccountID,
		TenantID:        t.TenantID,
		TargetNamespace: t.Namespace,
		TargetPodName:   t.Pod,
	}
	result := CandidateScanResult{
		Fixed: []CandidateFinding{}, Left: []CandidateFinding{}, New: []CandidateFinding{},
		Analysers: []string{},
		Notes:     []string{candidateJarNote},
	}

	baseline := imageScan{findings: map[string]CandidateFinding{}, analysers: map[string]struct{}{}}
	if t.BaselineImage != "" {
		a := account
		a.TargetImage, a.TargetNode = t.BaselineImage, t.Node
		scan, err := runImageScanFn(ctx, a)
		if err != nil {
			return candidateFailure(ctx, result, "baseline", err)
		}
		baseline = scan
	}

	a := account
	a.TargetImage = t.Image
	if t.Arch != "" {
		a.CandidateArch = t.Arch
	} else {
		a.TargetNode = t.Node
	}
	candidate, err := runImageScanFn(ctx, a)
	if err != nil {
		return candidateFailure(ctx, result, "image", err)
	}

	// With no baseline nothing was fixed or added: what the scan found is what is left.
	if t.BaselineImage == "" {
		baseline.findings = candidate.findings
	}
	fixed, left, added := diffFindings(baseline.findings, candidate.findings)
	result.Outcome = CandidateScanned
	result.ScannedAt = time.Now().UTC().Format(time.RFC3339)
	result.Analysers = sortedKeys(candidate.analysers)
	result.Counts = CandidateCounts{Fixed: len(fixed), Left: len(left), New: len(added)}
	result.Verdict = CandidateVerdictHold
	if len(fixed) > 0 && len(added) == 0 {
		result.Verdict = CandidateVerdictUpgrade
	}
	// A scan that found no OS packages at all reports no OS findings, which is not
	// the same as fixing them.
	if t.BaselineImage != "" && hasOSPackages(baseline.analysers) && !hasOSPackages(candidate.analysers) {
		result.Verdict = CandidateVerdictHold
		result.Notes = append(result.Notes, "No OS packages were found in the image, though the baseline has them, so its OS findings cannot be compared.")
	} else if len(candidate.analysers) == 0 {
		result.Notes = append(result.Notes, "The scan reported no package class, so an empty result does not show the image is clean.")
	}
	result.Fixed = capFindings(&result, "fixed", fixed)
	result.Left = capFindings(&result, "left", left)
	result.New = capFindings(&result, "new", added)
	return result
}

// runImageScan runs one image_scanner Job and reduces its output. It reads the
// report as well as the rows, because a class with no findings leaves no row.
func runImageScan(ctx *security.RequestContext, account ScanAccount) (imageScan, error) {
	stdout, err := runScanJob(ctx, account, "image_scanner", nil)
	if err != nil {
		return imageScan{}, err
	}
	recs, err := ParseImageScan(stdout, account)
	if err != nil {
		return imageScan{}, fmt.Errorf("parse: %w", err)
	}
	var report imageScanReport
	if err := json.Unmarshal([]byte(stripPreamble(stdout)), &report); err != nil {
		return imageScan{}, fmt.Errorf("parse: %w", err)
	}
	return imageScan{findings: severeFindings(recs), analysers: reportAnalysers(report)}, nil
}

// severeFindings keeps Critical and High findings, with or without a fix, keyed on
// package and CVE. Never on the row's object id: that holds the package version,
// so a CVE still present after a version bump would count as both fixed and new.
func severeFindings(recs []Recommendation) map[string]CandidateFinding {
	out := make(map[string]CandidateFinding, len(recs))
	for _, r := range recs {
		v := r.Vulnerability
		if v == nil || (r.Severity != "Critical" && r.Severity != "High") {
			continue
		}
		f := CandidateFinding{Package: v.PackageName, CVE: v.VulnId, Severity: r.Severity}
		if v.FixedVersion != nil {
			f.FixedVersion = *v.FixedVersion
		}
		out[v.PackageName+"\x00"+v.VulnId] = f
	}
	return out
}

// diffFindings counts a CVE as fixed only when it is gone, and as left only when
// it can still be fixed. A new CVE counts with or without a fix: it is still a
// reason not to upgrade.
func diffFindings(baseline, candidate map[string]CandidateFinding) (fixed, left, added []CandidateFinding) {
	for key, f := range baseline {
		if _, still := candidate[key]; !still && f.FixedVersion != "" {
			fixed = append(fixed, f)
		}
	}
	for key, f := range candidate {
		if _, had := baseline[key]; !had {
			added = append(added, f)
		} else if f.FixedVersion != "" {
			left = append(left, f)
		}
	}
	return sortFindings(fixed), sortFindings(left), sortFindings(added)
}

// sortFindings puts Critical first, so a cut list keeps the worst.
func sortFindings(findings []CandidateFinding) []CandidateFinding {
	sort.Slice(findings, func(i, j int) bool {
		a, b := findings[i], findings[j]
		if a.Severity != b.Severity {
			return a.Severity == "Critical"
		}
		if a.CVE != b.CVE {
			return a.CVE < b.CVE
		}
		return a.Package < b.Package
	})
	return findings
}

func capFindings(result *CandidateScanResult, name string, findings []CandidateFinding) []CandidateFinding {
	if len(findings) == 0 {
		return []CandidateFinding{}
	}
	if len(findings) <= candidateFindingCap {
		return findings
	}
	result.Notes = append(result.Notes, fmt.Sprintf("%s lists the worst %d of %d.", name, candidateFindingCap, len(findings)))
	return findings[:candidateFindingCap]
}

func reportAnalysers(report imageScanReport) map[string]struct{} {
	out := make(map[string]struct{}, len(report.Results))
	for _, r := range report.Results {
		if r.Class != "" {
			out[r.Class+"/"+r.Type] = struct{}{}
		}
	}
	return out
}

func hasOSPackages(analysers map[string]struct{}) bool {
	for a := range analysers {
		if strings.HasPrefix(a, "os-pkgs/") {
			return true
		}
	}
	return false
}

func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func candidateFailure(ctx *security.RequestContext, result CandidateScanResult, which string, err error) CandidateScanResult {
	result.Outcome = classifyCandidateError(err)
	result.Notes = append(result.Notes, which+": "+err.Error())
	ctx.GetLogger().Warn("scan_orchestrator: candidate scan did not finish", "which", which, "outcome", result.Outcome, "error", err)
	return result
}

func classifyCandidateError(err error) string {
	switch {
	case errors.Is(err, ErrAgentAtCap), strings.Contains(err.Error(), unschedulableMarker):
		return CandidateDeferred
	case isImagePullFailure(err):
		return CandidateUnscannable
	}
	return CandidateFailed
}
