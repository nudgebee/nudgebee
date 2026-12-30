package scan_orchestrator

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// runEnvelopeScript runs the real reportEnvelopeScript under sh, the way the
// Job's container does, with the scanner replaced by a shell snippet that prints
// report on stdout and a log line on stderr. Returns the combined output, which
// is what the pod log holds.
func runEnvelopeScript(t *testing.T, report string, exitCode int) (string, int) {
	t.Helper()
	dir := t.TempDir()
	reportFile := filepath.Join(dir, "fixture.json")
	if err := os.WriteFile(reportFile, []byte(report), 0o600); err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(reportEnvelopeScript, reportEnvelopeDir, dir)
	scanner := `echo "2026-12-01T08:00:00Z INFO scanning cluster" >&2; cat "$1"; exit "$2"`
	cmd := exec.Command("sh", "-c", script, "nb-report", "sh", "-c", scanner, "scanner", reportFile, strconv.Itoa(exitCode))
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("run script: %v\n%s", err, out)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

func TestReportEnvelope_RoundTripsThroughParsers(t *testing.T) {
	account := ScanAccount{AccountID: "acc-1", TenantID: "tenant-1"}
	for _, tc := range []struct {
		name    string
		fixture string
		parse   func(string, ScanAccount) ([]Recommendation, error)
	}{
		{"trivy_cis", trivyCISFixture, ParseTrivyCIS},
		{"kube_bench", kubeBenchFixture, ParseKubeBench},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, code := runEnvelopeScript(t, tc.fixture, 0)
			if code != 0 {
				t.Fatalf("exit = %d; want 0", code)
			}
			if strings.Contains(log, `"Results"`) || strings.Contains(log, `"Controls"`) {
				t.Fatalf("raw JSON leaked into the pod log:\n%s", log)
			}
			got, err := unwrapReportEnvelope(log)
			if err != nil {
				t.Fatalf("unwrap: %v", err)
			}
			want, err := tc.parse(tc.fixture, account)
			if err != nil {
				t.Fatalf("parse fixture: %v", err)
			}
			recs, err := tc.parse(got, account)
			if err != nil {
				t.Fatalf("parse unwrapped log: %v", err)
			}
			if len(recs) != len(want) || len(recs) == 0 {
				t.Fatalf("recs = %d; want %d", len(recs), len(want))
			}
		})
	}
}

// The Job keeps the scanner's exit code, so a scanner that fails still fails
// the Job instead of being masked by the encode step.
func TestReportEnvelope_KeepsScannerExitCode(t *testing.T) {
	if _, code := runEnvelopeScript(t, "{}", 127); code != 127 {
		t.Fatalf("exit = %d; want 127", code)
	}
}

// What #45865 saw: a large raw report starts mid-JSON once the kubelet rotates
// the log. The same report gzipped is a fraction of the size.
func TestReportEnvelope_ShrinksLargeReport(t *testing.T) {
	var b strings.Builder
	for b.Len() < 20<<20 {
		b.WriteString(`{"Target":"Deployment/app-` + string(rune('a'+b.Len()%26)) + `","Misconfigurations":[{"ID":"KSV001","Message":"Container 'app' of Deployment 'app' should set 'securityContext.allowPrivilegeEscalation' to false"}]},` + "\n")
	}
	log, _ := runEnvelopeScript(t, b.String(), 0)
	if len(log) > 10<<20/4 {
		t.Fatalf("encoded log = %d bytes for a %d-byte report; want well under the 10 MiB rotation size", len(log), b.Len())
	}
	got, err := unwrapReportEnvelope(log)
	if err != nil {
		t.Fatalf("unwrap: %v", err)
	}
	if !strings.HasSuffix(got, b.String()) {
		t.Fatal("unwrapped report differs from the original")
	}
}

func envelope(t *testing.T, report string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = gz.Write([]byte(report))
	_ = gz.Close()
	return reportEnvelopeBegin + "\n" + base64.StdEncoding.EncodeToString(buf.Bytes()) + "\n" + reportEnvelopeEnd + "\n"
}

func TestUnwrapReportEnvelope(t *testing.T) {
	t.Run("plain output is returned unchanged", func(t *testing.T) {
		got, err := unwrapReportEnvelope("INFO x\n{\"a\":1}\n")
		if err != nil || got != "INFO x\n{\"a\":1}\n" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("stderr before the block is kept", func(t *testing.T) {
		got, err := unwrapReportEnvelope("INFO x\n\n" + envelope(t, `{"a":1}`))
		if err != nil || got != "INFO x\n\n{\"a\":1}" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("rotated-away head is reported as such", func(t *testing.T) {
		full := envelope(t, `{"a":1}`)
		_, err := unwrapReportEnvelope(full[len(reportEnvelopeBegin)+5:])
		if !errors.Is(err, errReportHeadLost) {
			t.Fatalf("err = %v; want errReportHeadLost", err)
		}
	})
	t.Run("missing end marker is an error", func(t *testing.T) {
		full := envelope(t, `{"a":1}`)
		if _, err := unwrapReportEnvelope(strings.TrimSuffix(full, reportEnvelopeEnd+"\n")); err == nil {
			t.Fatal("want error for a cut-off block")
		}
	})
	t.Run("marker text inside a line is not a marker", func(t *testing.T) {
		in := "INFO saw " + reportEnvelopeBegin + " in a message\n{}"
		got, err := unwrapReportEnvelope(in)
		if err != nil || got != in {
			t.Fatalf("got %q, %v", got, err)
		}
	})
}

func TestEnvelopedSpecs(t *testing.T) {
	for name, argv0 := range map[string]string{"trivy_cis_scan": "trivy", "kube_bench_scan": "kube-bench"} {
		spec := ScannerCatalog[name].BuildSpec(ScanAccount{}, nil)
		if len(spec.Command) != 4 || spec.Command[0] != "/bin/sh" || spec.Command[2] != reportEnvelopeScript {
			t.Errorf("%s: Command = %v; want the report envelope script", name, spec.Command)
		}
		if len(spec.Args) == 0 || spec.Args[0] != argv0 {
			t.Errorf("%s: Args = %v; want to start with %s", name, spec.Args, argv0)
		}
		mounted := false
		for _, m := range spec.VolumeMounts {
			if m["name"] == reportEnvelopeVolume && m["mountPath"] == reportEnvelopeDir {
				mounted = true
			}
		}
		if !mounted {
			t.Errorf("%s: %s not mounted at %s", name, reportEnvelopeVolume, reportEnvelopeDir)
		}
	}
}
