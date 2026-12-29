package scan_orchestrator

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// The reason closest to the cause wins, and tagging must not change what the
// error says or which sentinels it matches: logs, isImagePullFailure and
// classifyCandidateError all read the original error.
func TestWithReasonKeepsTheOriginalError(t *testing.T) {
	err := withReason(reasonNotStarted, fmt.Errorf("schedule: %w", withReason(reasonAgentAtCap, ErrAgentAtCap)))
	if got := failureReason(err); got != reasonAgentAtCap {
		t.Errorf("failureReason = %q, want the inner %q", got, reasonAgentAtCap)
	}
	if !errors.Is(err, ErrAgentAtCap) {
		t.Error("errors.Is(err, ErrAgentAtCap) = false after tagging")
	}
	if want := "schedule: " + ErrAgentAtCap.Error(); err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}

	abandoned := withReason(reasonAbandoned, fmt.Errorf("%w: popeye_scan abandoned after 3 unfinished runs", errScanNotStarted))
	if !errors.Is(abandoned, errScanNotStarted) {
		t.Error("an abandoned run no longer matches errScanNotStarted, so the heartbeat would stamp it twice")
	}

	pull := withReason(reasonImagePull, errors.New(`scan_orchestrator: job x ended in Failed: image pull failed for container "scanner": Back-off`))
	if !isImagePullFailure(pull) {
		t.Error("isImagePullFailure no longer sees a tagged image-pull error")
	}
}

// A nil error must come back as an untyped nil, not a non-nil error holding nil.
func TestWithReasonNilStaysNil(t *testing.T) {
	if err := withReason(reasonTimedOut, nil); err != nil {
		t.Fatalf("withReason(_, nil) = %#v, want nil", err)
	}
}

func TestFailureReasonUntaggedIsUnclassified(t *testing.T) {
	if got := failureReason(errors.New("certificate_scanner: upsert: connection refused")); got != reasonUnclassified {
		t.Errorf("failureReason = %q, want %q", got, reasonUnclassified)
	}
}

// The stored reason is the fixed text alone, even when the error quotes scanner
// stdout, as the trivy_cis and kube_bench parse errors do.
func TestFailureReasonDropsErrorText(t *testing.T) {
	stdout := "ERROR cluster prod-eu-1 node ip-10-0-3-17 unable to load kubeconfig"
	err := withReason(reasonOutputUnreadable, fmt.Errorf("parse: %w",
		fmt.Errorf("trivy_cis: stdout has no JSON object (size=%d, first %d bytes: %q)", len(stdout), len(stdout), stdout)))
	got := failureReason(err)
	if got != reasonOutputUnreadable || strings.Contains(got, "prod-eu-1") {
		t.Errorf("failureReason = %q, want only %q", got, reasonOutputUnreadable)
	}
}

// The failure_reason shapes are the ones k8s-agent's wait_for_k8s_job sends:
// a Job's Failed condition message, or its own message for a pod that never
// started.
func TestJobFailureReason(t *testing.T) {
	cases := []struct {
		name  string
		final jobStatus
		want  string
	}{
		{"job gone", jobStatus{Status: "NotFound", FailureReason: "job no longer exists (TTL expired or never created)"}, reasonJobGone},
		{"image pull", jobStatus{Status: "Failed", FailureReason: `image pull failed for container "scanner": Back-off pulling image "registry.example.com/app:1"`}, reasonImagePull},
		{"unschedulable", jobStatus{Status: "Failed", FailureReason: "unschedulable: 0/3 nodes are available: 3 Insufficient memory."}, reasonUnschedulable},
		{"k8s deadline", jobStatus{Status: "Failed", FailureReason: "Job was active longer than specified deadline"}, reasonTimedOut},
		{"pod failed", jobStatus{Status: "Failed", FailureReason: "Job has reached the specified backoff limit"}, reasonPodFailed},
		{"no message", jobStatus{Status: "Failed"}, reasonPodFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := jobFailureReason(tc.final); got != tc.want {
				t.Errorf("jobFailureReason(%+v) = %q, want %q", tc.final, got, tc.want)
			}
		})
	}
}
