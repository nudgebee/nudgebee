package scan_orchestrator

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// A scanner whose report runs to megabytes writes it to the pod log as one
// gzip+base64 block between two marker lines, instead of as raw JSON.
//
// Why: the kubelet rotates a container's log file once it passes
// containerLogMaxSize (10 MiB by default), and the pod-logs API returns only
// the newest file. Trivy prints its whole CIS report in one burst at the end,
// so on a large cluster the head of the report lands in a rotated file and the
// agent reads a copy that starts mid-JSON (#45865). Trivy CIS JSON compresses
// about 8-10x, which keeps the block well under the rotation size.
const (
	reportEnvelopeBegin = "NB_REPORT_GZIP_BASE64_BEGIN"
	reportEnvelopeEnd   = "NB_REPORT_GZIP_BASE64_END"

	// reportEnvelopeDir is an emptyDir the wrapped scanner writes its report to
	// before encoding it, so the scanner's own stderr logs can't interleave with
	// the encoded block.
	reportEnvelopeDir    = "/nb-report"
	reportEnvelopeVolume = "nb-report"
)

// reportEnvelopeScript runs "$@" with stdout to a file, then prints the file
// gzipped and base64'd between the markers, and exits with the scanner's own
// exit code. stderr still goes straight to the pod log, ahead of the block.
// Needs sh, gzip and base64 in the scanner image; the trivy and kube-bench
// images carry all three through busybox.
const reportEnvelopeScript = `out=` + reportEnvelopeDir + `/report
"$@" > "$out"
rc=$?
echo
echo ` + reportEnvelopeBegin + `
gzip -c "$out" | base64
echo ` + reportEnvelopeEnd + `
exit $rc`

// wrapInReportEnvelope rewrites spec so the scanner command argv runs inside
// reportEnvelopeScript, and adds the emptyDir the script writes to.
func wrapInReportEnvelope(spec JobSpec, argv ...string) JobSpec {
	spec.Command = []string{"/bin/sh", "-c", reportEnvelopeScript, "nb-report"}
	spec.Args = argv
	spec.Volumes = append(spec.Volumes, map[string]any{"name": reportEnvelopeVolume, "emptyDir": map[string]any{}})
	spec.VolumeMounts = append(spec.VolumeMounts, map[string]any{"name": reportEnvelopeVolume, "mountPath": reportEnvelopeDir})
	return spec
}

// errReportHeadLost: the log carries the end of the encoded block but not its
// start, so the kubelet rotated the start away even after compression.
var errReportHeadLost = errors.New("report envelope end marker found without its begin marker: the start of the report was rotated out of the pod log")

// unwrapReportEnvelope returns the log with the encoded block replaced by the
// report it carries: the text before the block (the scanner's stderr) followed
// by the decoded report. A log with no block is returned unchanged, so plain
// JSON output (an older scan spec, or a scanner that isn't wrapped) still parses.
func unwrapReportEnvelope(log string) (string, error) {
	begin := markerLineIndex(log, reportEnvelopeBegin)
	end := markerLineIndex(log, reportEnvelopeEnd)
	switch {
	case begin < 0 && end < 0:
		return log, nil
	case begin < 0:
		return "", errReportHeadLost
	case end < 0 || end < begin:
		return "", fmt.Errorf("report envelope has no end marker after its begin marker (log size=%d): the report was cut off", len(log))
	}
	encoded := log[begin+len(reportEnvelopeBegin) : end]
	// busybox base64 wraps its output at 76 columns.
	encoded = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, encoded)
	report, err := decodeStdoutB64Gzip(encoded)
	if err != nil {
		return "", fmt.Errorf("report envelope: %w", err)
	}
	return log[:begin] + report, nil
}

// markerLineIndex returns the index of marker where it stands alone on a line,
// or -1.
func markerLineIndex(log, marker string) int {
	for from := 0; ; {
		i := strings.Index(log[from:], marker)
		if i < 0 {
			return -1
		}
		i += from
		atLineStart := i == 0 || log[i-1] == '\n'
		after := i + len(marker)
		atLineEnd := after == len(log) || log[after] == '\n' || log[after] == '\r'
		if atLineStart && atLineEnd {
			return i
		}
		from = after
	}
}
