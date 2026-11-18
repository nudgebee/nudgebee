package scan_orchestrator

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Nova `./nova find` output shape:
//
//	[
//	  {
//	    "release":      "actions-runner-controller",
//	    "chartName":    "actions-runner-controller",
//	    "namespace":    "actions-runner-system-1",
//	    "description":  "...",
//	    "Installed":    {"version": "0.23.7", "appVersion": "0.27.6", ...},
//	    "Latest":       {"version": "0.23.7", "appVersion": "0.27.6", ...},
//	    "outdated":     false,
//	    "deprecated":   false,
//	    "helmVersion":  "3",
//	    "overridden":   false,
//	    "repositoryUrl": "..."
//	  }, ...
//	]
//
// Mirrors the collector's handle_helm_chart_upgrade_report
// (collector-server/k8s-collector/app/handlers/event_handler.py:2287-2329):
// one row per outdated release; severity is "Info" (the collector ran
// get_severity on a row.priority field that doesn't exist in the raw Nova
// output — Robusta added it via the playbook wrap, not Nova). Rows with
// outdated=false are skipped entirely.

// helmErrorHeadBytes caps how much of Nova's non-JSON output goes into a parse
// error, so the log line says why Nova failed without dumping a whole report.
const helmErrorHeadBytes = 300

// ParseHelmChartUpgrade turns Nova `find` stdout into Recommendation rows.
// Only outdated releases get a row; current releases produce nothing.
//
// The "stdout" is the pod log, which mixes Nova's stdout and stderr. Nova logs
// through klog to stderr, so klog lines ("I1117 ...", "W1117 ...") can come
// before the JSON report, and when Nova fails (klog.Exit) the output is only an
// "F1117 ..." line with no report at all. The report is read from the first
// line that starts with "[" or is "null"; klog lines never do. Without one,
// the error quotes the start of the output so the log shows Nova's own error.
func ParseHelmChartUpgrade(stdout string, account ScanAccount) ([]Recommendation, error) {
	start := helmReportStart(stdout)
	if start < 0 {
		return nil, fmt.Errorf("helm_chart_upgrade: nova printed no JSON report: %q", outputHead(stdout))
	}
	var releases []map[string]any
	if err := json.NewDecoder(strings.NewReader(stdout[start:])).Decode(&releases); err != nil {
		return nil, fmt.Errorf("helm_chart_upgrade: parse json: %w; output starts: %q", err, outputHead(stdout))
	}
	out := make([]Recommendation, 0)
	for _, release := range releases {
		outdated, _ := release["outdated"].(bool)
		if !outdated {
			continue
		}
		objectID := formatHelmObjectID(release)
		if objectID == "" {
			continue
		}
		recommendationJSON, err := json.Marshal(release)
		if err != nil {
			return nil, fmt.Errorf("helm_chart_upgrade: encode recommendation: %w", err)
		}
		out = append(out, Recommendation{
			CloudAccountID:       account.AccountID,
			TenantID:             account.TenantID,
			Category:             "InfraUpgrade",
			RuleName:             HelmChartUpgradeRuleName,
			RecommendationAction: "Modify",
			Recommendation:       string(recommendationJSON),
			// Collector hardcoded severity from the Robusta wrap's priority
			// (which was always 1 for the helm playbook). Info matches the
			// effective behaviour the UI saw.
			Severity:        "Info",
			Status:          "Open",
			AccountObjectID: objectID,
		})
	}
	return out, nil
}

// helmReportStart returns the offset of the first line whose first non-space
// character is "[", or that is "null" (a nil release list, i.e. no releases),
// or -1 when there is none.
func helmReportStart(out string) int {
	offset := 0
	for _, line := range strings.SplitAfter(out, "\n") {
		trimmed := strings.TrimLeft(line, " \t\r")
		if strings.HasPrefix(trimmed, "[") || strings.TrimSpace(trimmed) == "null" {
			return offset + len(line) - len(trimmed)
		}
		offset += len(line)
	}
	return -1
}

// outputHead returns the trimmed output cut to at most helmErrorHeadBytes,
// backing off to a rune boundary so a multi-byte character is not split.
func outputHead(out string) string {
	out = strings.TrimSpace(out)
	if len(out) <= helmErrorHeadBytes {
		return out
	}
	cut := helmErrorHeadBytes
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	return out[:cut] + "..."
}

// formatHelmObjectID matches the collector's
// f"{release}-{chartName}-{namespace}-{Installed.version}" key so
// existing recommendation rows for outdated releases UPSERT in place
// after the migration.
func formatHelmObjectID(release map[string]any) string {
	rel, _ := release["release"].(string)
	chart, _ := release["chartName"].(string)
	ns, _ := release["namespace"].(string)
	installed, _ := release["Installed"].(map[string]any)
	version, _ := installed["version"].(string)
	if rel == "" || chart == "" {
		return ""
	}
	return fmt.Sprintf("%s-%s-%s-%s", rel, chart, ns, version)
}
