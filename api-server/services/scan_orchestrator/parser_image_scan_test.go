package scan_orchestrator

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// Minimal Trivy `image --format json` fixture covering the keys ParseImageScan
// reads: ArtifactName at top, Results[].Vulnerabilities[] with PkgID,
// VulnerabilityID, Severity. The shape is reduced to what the parser needs;
// real Trivy stdout adds many more fields per-vulnerability, all of which we
// preserve verbatim in the recommendation body via the round-trip marshal.
const imageScanFixture = `{
  "SchemaVersion": 2,
  "ArtifactName": "registry.dev.example.com/foo:v1",
  "ArtifactType": "container_image",
  "Results": [
    {
      "Target": "registry.dev.example.com/foo:v1 (alpine 3.18.4)",
      "Class": "os-pkgs",
      "Type": "alpine",
      "Vulnerabilities": [
        {
          "VulnerabilityID": "CVE-2024-9999",
          "PkgID": "openssl@3.1.4-r0",
          "PkgName": "openssl",
          "InstalledVersion": "3.1.4-r0",
          "FixedVersion": "3.1.4-r1",
          "Severity": "HIGH",
          "Title": "openssl: privilege escalation"
        },
        {
          "VulnerabilityID": "CVE-2024-7777",
          "PkgID": "musl@1.2.4-r2",
          "PkgName": "musl",
          "Severity": "MEDIUM"
        }
      ]
    },
    {
      "Target": "Java",
      "Class": "lang-pkgs",
      "Type": "jar",
      "Vulnerabilities": [
        {
          "VulnerabilityID": "CVE-2024-0001",
          "PkgID": "log4j-core-2.17.0.jar",
          "Severity": "CRITICAL"
        }
      ]
    }
  ]
}`

func TestParseImageScan_ProducesRowPerVulnerability(t *testing.T) {
	account := ScanAccount{AccountID: "acc-1", TenantID: "tenant-1"}
	recs, err := ParseImageScan(imageScanFixture, account)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 {
		t.Fatalf("expected 3 vulnerability rows, got %d", len(recs))
	}

	wantByObjectID := map[string]struct {
		sev              string
		fixedVersion     string
		installedVersion string
		pkgID            string
		class, typ       string
	}{
		"registry.dev.example.com/foo:v1-openssl@3.1.4-r0-CVE-2024-9999":      {sev: "High", fixedVersion: "3.1.4-r1", installedVersion: "3.1.4-r0", pkgID: "openssl@3.1.4-r0", class: "os-pkgs", typ: "alpine"},
		"registry.dev.example.com/foo:v1-musl@1.2.4-r2-CVE-2024-7777":         {sev: "Medium", pkgID: "musl@1.2.4-r2", class: "os-pkgs", typ: "alpine"},
		"registry.dev.example.com/foo:v1-log4j-core-2.17.0.jar-CVE-2024-0001": {sev: "Critical", pkgID: "log4j-core-2.17.0.jar", class: "lang-pkgs", typ: "jar"},
	}

	for _, r := range recs {
		want, ok := wantByObjectID[r.AccountObjectID]
		if !ok {
			t.Errorf("unexpected row keyed on %s", r.AccountObjectID)
			continue
		}
		if r.RuleName != ImageScanRuleName {
			t.Errorf("rule_name = %q; want %q", r.RuleName, ImageScanRuleName)
		}
		if r.Category != "Security" {
			t.Errorf("category = %q; want Security", r.Category)
		}
		if r.Severity != want.sev {
			t.Errorf("[%s] severity = %q; want %q", r.AccountObjectID, r.Severity, want.sev)
		}
		// recommendation.recommendation carries the per-image fields
		// (image_name, FixedVersion, InstalledVersion, PkgID) — every other
		// field (VulnerabilityID, Severity, ...) moved to the linked
		// vulnerabilities row, asserted by
		// TestParseImageScan_BuildsVulnerabilityRow below.
		var body map[string]any
		if err := json.Unmarshal([]byte(r.Recommendation), &body); err != nil {
			t.Errorf("[%s] body not JSON: %v", r.AccountObjectID, err)
			continue
		}
		wantBody := map[string]any{
			"image_name":       "registry.dev.example.com/foo:v1",
			"FixedVersion":     want.fixedVersion,
			"InstalledVersion": want.installedVersion,
			"PkgID":            want.pkgID,
			"Class":            want.class,
			"Type":             want.typ,
		}
		if !reflect.DeepEqual(wantBody, body) {
			t.Errorf("[%s] body = %v; want %v", r.AccountObjectID, body, wantBody)
		}
	}
}

// TestParseImageScan_BuildsVulnerabilityRow pins two things: the openssl and
// musl entries (both have PkgName) get a populated Vulnerability without a
// PackageVersion field — installed version isn't part of the vulnerabilities
// row (see buildImageScanVulnerabilityRow), so musl gets one even without an
// InstalledVersion — while log4j (missing PkgName entirely) gets
// Vulnerability == nil rather than a row with an empty natural-key column.
func TestParseImageScan_BuildsVulnerabilityRow(t *testing.T) {
	account := ScanAccount{AccountID: "acc-1", TenantID: "tenant-1"}
	recs, err := ParseImageScan(imageScanFixture, account)
	if err != nil {
		t.Fatal(err)
	}

	byObjectID := make(map[string]Recommendation, len(recs))
	for _, r := range recs {
		byObjectID[r.AccountObjectID] = r
	}

	openssl := byObjectID["registry.dev.example.com/foo:v1-openssl@3.1.4-r0-CVE-2024-9999"]
	if openssl.Vulnerability == nil {
		t.Fatal("expected a Vulnerability row for openssl")
	}
	v := openssl.Vulnerability
	if v.Source != "image_scan" {
		t.Errorf("source = %q; want image_scan", v.Source)
	}
	if v.VulnId != "CVE-2024-9999" || v.PackageName != "openssl" {
		t.Errorf("unexpected identity: %+v", v)
	}
	if v.PackageType == nil || *v.PackageType != "alpine" {
		t.Errorf("package_type = %v; want alpine", v.PackageType)
	}
	if v.FixedVersion == nil || *v.FixedVersion != "3.1.4-r1" {
		t.Errorf("fixed_version = %v; want 3.1.4-r1", v.FixedVersion)
	}
	if v.Severity == nil || *v.Severity != "High" {
		t.Errorf("severity = %v; want High", v.Severity)
	}
	if v.Description == nil || *v.Description != "openssl: privilege escalation" {
		t.Errorf("description = %v; want the Title fallback", v.Description)
	}

	musl := byObjectID["registry.dev.example.com/foo:v1-musl@1.2.4-r2-CVE-2024-7777"]
	if musl.Vulnerability == nil {
		t.Fatal("expected a Vulnerability row for musl even without InstalledVersion")
	}
	if musl.Vulnerability.PackageName != "musl" {
		t.Errorf("musl package_name = %q; want musl", musl.Vulnerability.PackageName)
	}

	log4j := byObjectID["registry.dev.example.com/foo:v1-log4j-core-2.17.0.jar-CVE-2024-0001"]
	if log4j.Vulnerability != nil {
		t.Errorf("expected nil Vulnerability for log4j (no PkgName), got %+v", log4j.Vulnerability)
	}
}

// TestImageScanBestCVSS_PrefersNVDThenLexicographicFallback pins the fully
// general fallback (unlike the migration backfill's 3-tier nvd/redhat/ghsa):
// "nvd" wins when present, otherwise the lexicographically-first remaining
// source key — so a source Trivy adds later still gets picked up.
func TestImageScanBestCVSS_PrefersNVDThenLexicographicFallback(t *testing.T) {
	v := map[string]any{
		"CVSS": map[string]any{
			"redhat": map[string]any{"V3Score": 5.5, "V3Vector": "redhat-vector"},
			"nvd":    map[string]any{"V3Score": 7.5, "V3Vector": "nvd-vector"},
		},
	}
	score, vector, ok := imageScanBestCVSS(v)
	if !ok || score != 7.5 || vector != "nvd-vector" {
		t.Errorf("got (%v, %q, %v); want (7.5, \"nvd-vector\", true)", score, vector, ok)
	}

	v = map[string]any{
		"CVSS": map[string]any{
			"redhat": map[string]any{"V3Score": 5.5, "V3Vector": "redhat-vector"},
			"ghsa":   map[string]any{"V3Score": 6.5, "V3Vector": "ghsa-vector"},
		},
	}
	score, vector, ok = imageScanBestCVSS(v)
	if !ok || score != 6.5 || vector != "ghsa-vector" {
		t.Errorf("got (%v, %q, %v); want (6.5, \"ghsa-vector\", true) — ghsa < redhat lexicographically", score, vector, ok)
	}

	if _, _, ok := imageScanBestCVSS(map[string]any{}); ok {
		t.Error("expected ok=false when CVSS is absent")
	}

	// nvd present but without a V3Score (e.g. only a V2Score) must not short
	// -circuit the fallback — a source existing isn't the same as it having
	// what we need.
	v = map[string]any{
		"CVSS": map[string]any{
			"nvd":    map[string]any{"V2Score": 4.0},
			"redhat": map[string]any{"V3Score": 5.5, "V3Vector": "redhat-vector"},
		},
	}
	score, vector, ok = imageScanBestCVSS(v)
	if !ok || score != 5.5 || vector != "redhat-vector" {
		t.Errorf("got (%v, %q, %v); want (5.5, \"redhat-vector\", true) — nvd lacks V3Score, must fall through", score, vector, ok)
	}
}

func TestParseImageScan_SkipsVulnsWithoutID(t *testing.T) {
	// PkgID-only entries (Trivy emits these for some package types) must be
	// dropped — otherwise the account_object_id collapses on ("", pkgID) and
	// the UPSERT silently overwrites neighbours.
	stdout := `{
		"ArtifactName": "img",
		"Results": [{
			"Vulnerabilities": [
				{"VulnerabilityID": "", "PkgID": "p@1", "Severity": "LOW"},
				{"VulnerabilityID": "CVE-x", "PkgID": "p@1", "Severity": "LOW"}
			]
		}]
	}`
	recs, err := ParseImageScan(stdout, ScanAccount{})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 {
		t.Fatalf("expected 1 row (empty-ID dropped), got %d", len(recs))
	}
	if !strings.HasSuffix(recs[0].AccountObjectID, "-CVE-x") {
		t.Errorf("kept the wrong row: %s", recs[0].AccountObjectID)
	}
}

func TestParseImageScan_RejectsGarbage(t *testing.T) {
	_, err := ParseImageScan("trivy: not authenticated\nplain text\n", ScanAccount{})
	if err == nil {
		t.Fatal("expected error on non-JSON stdout")
	}
}

func TestParseImageScan_StripsPreamble(t *testing.T) {
	// Trivy occasionally prints warnings/errors to stdout before the JSON
	// (e.g. "WARN unable to find image-locking lockfile"). stripPreamble
	// handles that — same as the trivy-cis parser.
	stdout := "WARN trivy: registry token missing\n" + imageScanFixture
	recs, err := ParseImageScan(stdout, ScanAccount{AccountID: "a", TenantID: "t"})
	if err != nil {
		t.Fatalf("ParseImageScan with preamble: %v", err)
	}
	if len(recs) != 3 {
		t.Errorf("expected 3, got %d", len(recs))
	}
}

// Trivy `rootfs` output for Java archives (trimmed from a real scan): no PkgID
// (absent, or an empty string),
// the same CVE in two different libraries, and the same library at two paths.
const imageScanJarFixture = `{
  "ArtifactName": "/",
  "Results": [
    {"Target": "Java", "Class": "lang-pkgs", "Type": "jar", "Vulnerabilities": [
      {"VulnerabilityID": "CVE-2021-44228", "PkgName": "org.apache.logging.log4j:log4j-core", "PkgPath": "opt/app/log4j-core-2.14.1.jar", "InstalledVersion": "2.14.1", "FixedVersion": "2.15.0", "Severity": "CRITICAL"},
      {"VulnerabilityID": "CVE-2021-44228", "PkgName": "org.apache.logging.log4j:log4j-core", "PkgPath": "opt/other/log4j-core-2.14.1.jar", "InstalledVersion": "2.14.1", "FixedVersion": "2.15.0", "Severity": "CRITICAL"},
      {"VulnerabilityID": "CVE-2024-0002", "PkgName": "io.netty:netty-codec", "PkgPath": "opt/app/netty-codec-4.1.0.jar", "InstalledVersion": "4.1.0", "FixedVersion": "4.1.1", "Severity": "HIGH"},
      {"VulnerabilityID": "CVE-2024-0002", "PkgID": "", "PkgName": "io.netty:netty-handler", "PkgPath": "opt/app/netty-handler-4.1.0.jar", "InstalledVersion": "4.1.0", "FixedVersion": "4.1.1", "Severity": "HIGH"}
    ]}
  ]
}`

// JAR findings carry no PkgID, so they are keyed by name@version: two libraries
// with the same CVE stay two rows, and the same library at two paths is one.
func TestParseImageScan_JarFindingsKeyedByNameAndVersion(t *testing.T) {
	recs, err := ParseImageScan(imageScanJarFixture, ScanAccount{AccountID: "acc-1", TenantID: "tenant-1", TargetImage: "example.com/app:1"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range recs {
		var body map[string]any
		if err := json.Unmarshal([]byte(r.Recommendation), &body); err != nil {
			t.Fatal(err)
		}
		got[r.AccountObjectID], _ = body["PkgID"].(string)
	}
	want := map[string]string{
		"example.com/app:1-org.apache.logging.log4j:log4j-core@2.14.1-CVE-2021-44228": "org.apache.logging.log4j:log4j-core@2.14.1",
		"example.com/app:1-io.netty:netty-codec@4.1.0-CVE-2024-0002":                  "io.netty:netty-codec@4.1.0",
		"example.com/app:1-io.netty:netty-handler@4.1.0-CVE-2024-0002":                "io.netty:netty-handler@4.1.0",
	}
	for id, pkg := range want {
		if got[id] != pkg {
			t.Errorf("row %s: PkgID = %q; want %q (rows: %v)", id, got[id], pkg, got)
		}
	}
	if len(dedupeByConflictKey(recs)) != len(want) {
		t.Errorf("distinct rows = %d; want %d (rows: %v)", len(dedupeByConflictKey(recs)), len(want), got)
	}
}

// Trivy `rootfs /` output trimmed from the llm-server image: the same Go module
// and CVE in the service binary and in the bundled gh CLI, a Python package
// found by its site-packages entry, and an OS package.
const imageScanPathsFixture = `{
  "ArtifactName": "/",
  "Results": [
    {"Target": "/ (debian 12.5)", "Class": "os-pkgs", "Type": "debian", "Vulnerabilities": [
      {"VulnerabilityID": "CVE-2024-0100", "PkgID": "openssl@3.0.11-1", "PkgName": "openssl", "Severity": "HIGH"}
    ]},
    {"Target": "app/server", "Class": "lang-pkgs", "Type": "gobinary", "Vulnerabilities": [
      {"VulnerabilityID": "CVE-2025-0200", "PkgID": "golang.org/x/net@v0.60.0", "PkgName": "golang.org/x/net", "Severity": "HIGH"}
    ]},
    {"Target": "usr/bin/gh", "Class": "lang-pkgs", "Type": "gobinary", "Vulnerabilities": [
      {"VulnerabilityID": "CVE-2025-0200", "PkgID": "golang.org/x/net@v0.60.0", "PkgName": "golang.org/x/net", "Severity": "HIGH"}
    ]},
    {"Target": "Python", "Class": "lang-pkgs", "Type": "python-pkg", "Vulnerabilities": [
      {"VulnerabilityID": "CVE-2025-0300", "PkgID": "requests@2.31.0", "PkgName": "requests", "PkgPath": "app/.venv/lib/python3.12/site-packages/requests-2.31.0.dist-info/METADATA", "Severity": "MEDIUM"}
    ]}
  ]
}`

// Every language-package finding says which file it came from, and the same
// package and CVE in two binaries stays one row that lists both.
func TestParseImageScan_RecordsWherePackageWasFound(t *testing.T) {
	recs, err := ParseImageScan(imageScanPathsFixture, ScanAccount{AccountID: "acc-1", TenantID: "tenant-1", TargetImage: "example.com/llm:1"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, r := range recs {
		var body map[string]any
		if err := json.Unmarshal([]byte(r.Recommendation), &body); err != nil {
			t.Fatal(err)
		}
		got[r.AccountObjectID] = body["Paths"]
	}
	want := map[string]any{
		"example.com/llm:1-openssl@3.0.11-1-CVE-2024-0100":         nil,
		"example.com/llm:1-golang.org/x/net@v0.60.0-CVE-2025-0200": []any{"/app/server", "/usr/bin/gh"},
		"example.com/llm:1-requests@2.31.0-CVE-2025-0300":          []any{"/app/.venv/lib/python3.12/site-packages/requests-2.31.0.dist-info/METADATA"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Paths by row = %v; want %v", got, want)
	}
}
