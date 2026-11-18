package scan_orchestrator

import (
	"sort"
	"strings"
	"testing"
	"unicode/utf8"
)

const helmFixture = `[
  {
    "release": "actions-runner-controller",
    "chartName": "actions-runner-controller",
    "namespace": "actions-runner-system-1",
    "Installed": {"version": "0.23.7", "appVersion": "0.27.6"},
    "Latest":    {"version": "0.23.7", "appVersion": "0.27.6"},
    "outdated": false
  },
  {
    "release": "prometheus-stack",
    "chartName": "kube-prometheus-stack",
    "namespace": "monitoring",
    "Installed": {"version": "65.0.0"},
    "Latest":    {"version": "70.0.0"},
    "outdated": true
  },
  {
    "release": "loki",
    "chartName": "loki",
    "namespace": "logging",
    "Installed": {"version": "5.0.0"},
    "Latest":    {"version": "6.20.0"},
    "outdated": true
  }
]`

func TestParseHelmChartUpgrade_OnlyOutdated(t *testing.T) {
	account := ScanAccount{AccountID: "acc-1", TenantID: "tenant-1"}
	recs, err := ParseHelmChartUpgrade(helmFixture, account)
	if err != nil {
		t.Fatalf("ParseHelmChartUpgrade: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("recs = %d; want 2 (current release skipped)", len(recs))
	}

	sort.Slice(recs, func(i, j int) bool { return recs[i].AccountObjectID < recs[j].AccountObjectID })

	want := []string{
		"loki-loki-logging-5.0.0",
		"prometheus-stack-kube-prometheus-stack-monitoring-65.0.0",
	}
	for i, w := range want {
		if recs[i].AccountObjectID != w {
			t.Errorf("rec[%d].AccountObjectID = %q; want %q", i, recs[i].AccountObjectID, w)
		}
		if recs[i].RuleName != HelmChartUpgradeRuleName {
			t.Errorf("rec[%d].RuleName = %q", i, recs[i].RuleName)
		}
		if recs[i].Category != "InfraUpgrade" {
			t.Errorf("rec[%d].Category = %q; want InfraUpgrade", i, recs[i].Category)
		}
		if recs[i].Severity != "Info" {
			t.Errorf("rec[%d].Severity = %q", i, recs[i].Severity)
		}
	}
}

func TestParseHelmChartUpgrade_RejectsNonJSON(t *testing.T) {
	if _, err := ParseHelmChartUpgrade("not json", ScanAccount{}); err == nil {
		t.Fatal("expected error on non-JSON input")
	}
}

func TestParseHelmChartUpgrade_SkipsRowsMissingRelease(t *testing.T) {
	stdout := `[{"chartName":"orphan","outdated":true},{"release":"x","chartName":"y","namespace":"z","Installed":{"version":"1"},"outdated":true}]`
	recs, err := ParseHelmChartUpgrade(stdout, ScanAccount{})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 {
		t.Errorf("recs = %d; want 1 (orphan dropped)", len(recs))
	}
}

func TestFormatHelmObjectID(t *testing.T) {
	r := map[string]any{
		"release":   "loki",
		"chartName": "loki",
		"namespace": "logging",
		"Installed": map[string]any{"version": "5.0.0"},
	}
	if got := formatHelmObjectID(r); got != "loki-loki-logging-5.0.0" {
		t.Errorf("got %q", got)
	}
}

// Nova logs through klog to stderr and the pod log mixes it into stdout, so
// warning lines can come before a good report. They must not fail the scan.
func TestParseHelmChartUpgrade_SkipsKlogLinesBeforeReport(t *testing.T) {
	stdout := "W1117 15:05:01.123456       1 find.go:88] unable to fetch repo index for foo\n" + helmFixture + "\n"
	recs, err := ParseHelmChartUpgrade(stdout, ScanAccount{})
	if err != nil {
		t.Fatalf("ParseHelmChartUpgrade: %v", err)
	}
	if len(recs) != 2 {
		t.Errorf("recs = %d; want 2", len(recs))
	}
}

// When Nova exits through klog.Exit, the shell wrapper still exits 0 and the
// pod log holds only the klog fatal line. The error must carry that line,
// not just "invalid character 'F'".
func TestParseHelmChartUpgrade_KlogFatalQuotesNovaError(t *testing.T) {
	stdout := "F1117 15:05:00.000000       1 find.go:61] list: failed to list: stream error: closed connection\n"
	_, err := ParseHelmChartUpgrade(stdout, ScanAccount{})
	if err == nil {
		t.Fatal("expected error when nova printed no report")
	}
	if !strings.Contains(err.Error(), "stream error: closed connection") {
		t.Errorf("err = %q; want it to quote nova's error", err)
	}
}

func TestParseHelmChartUpgrade_TruncatesQuotedOutput(t *testing.T) {
	_, err := ParseHelmChartUpgrade(strings.Repeat("x", 5000), ScanAccount{})
	if err == nil {
		t.Fatal("expected error on non-JSON input")
	}
	if len(err.Error()) > helmErrorHeadBytes+200 {
		t.Errorf("err is %d bytes; want the quoted output cut to %d", len(err.Error()), helmErrorHeadBytes)
	}
}

func TestParseHelmChartUpgrade_EmptyReport(t *testing.T) {
	recs, err := ParseHelmChartUpgrade("[]\n", ScanAccount{})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 0 {
		t.Errorf("recs = %d; want 0", len(recs))
	}
}

// A nil release list marshals as `null`; that parsed as no releases before
// the klog handling and must keep doing so.
func TestParseHelmChartUpgrade_NullReport(t *testing.T) {
	recs, err := ParseHelmChartUpgrade("I1117 15:05:00.000000       1 find.go:40] no releases\nnull\n", ScanAccount{})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 0 {
		t.Errorf("recs = %d; want 0", len(recs))
	}
}

func TestOutputHead_DoesNotSplitRune(t *testing.T) {
	// "é" is 2 bytes; an odd prefix puts a rune across the 300-byte cut.
	head := outputHead("x" + strings.Repeat("é", 400))
	if !utf8.ValidString(head) {
		t.Errorf("outputHead split a rune: %q", head)
	}
	if len(head) > helmErrorHeadBytes+len("...") {
		t.Errorf("outputHead is %d bytes; want at most %d", len(head), helmErrorHeadBytes+3)
	}
}
