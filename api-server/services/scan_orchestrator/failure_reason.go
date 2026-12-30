package scan_orchestrator

import (
	"errors"
	"strings"
)

// Reasons a scheduled scan failed, as Agent Details shows them under a Failed job
// status. Each is fixed text chosen where the error is made, never the error
// itself: scan errors can carry scanner stdout, image references and node names,
// and the full error already goes to the api-server log next to every stamp.
const (
	reasonAgentAtCap       = "Agent stayed at its scan job limit, so the scan never started"
	reasonNotStarted       = "Agent did not start the scan job"
	reasonAgentLost        = "Lost contact with the agent while the scan ran"
	reasonTimedOut         = "Scan job timed out"
	reasonJobGone          = "Scan job was removed from the cluster before it finished"
	reasonImagePull        = "Scanner image could not be pulled"
	reasonUnschedulable    = "No node could run the scan job"
	reasonPodFailed        = "Scan job's pod failed"
	reasonOutputNotFetched = "Could not fetch the scan job's output"
	reasonNoOutput         = "Scanner produced no output"
	reasonOutputUnreadable = "Scanner output could not be parsed"
	reasonAbandoned        = "Scan kept stopping before it finished, so it waits for its next scheduled run"
	reasonResourcesNotRead = "Could not read cluster resources through the agent"
	reasonUnclassified     = "Unclassified error; see api-server logs"
)

// scanFailure attaches a fixed reason to a scan error. Error and Unwrap pass
// through, so log lines and errors.Is/As checks see the original error.
type scanFailure struct {
	reason string
	err    error
}

func (f *scanFailure) Error() string { return f.err.Error() }
func (f *scanFailure) Unwrap() error { return f.err }

// withReason tags err with reason, unless a reason was already attached closer
// to the cause: the innermost reason is the most specific one. A nil err stays
// nil, so `return withReason(r, f())` can't turn success into a failure.
func withReason(reason string, err error) error {
	if err == nil {
		return nil
	}
	var tagged *scanFailure
	if errors.As(err, &tagged) {
		return err
	}
	return &scanFailure{reason: reason, err: err}
}

// failureReason returns the fixed reason attached to a scan error, or
// reasonUnclassified for an error that carries none.
func failureReason(err error) string {
	var tagged *scanFailure
	if errors.As(err, &tagged) {
		return tagged.reason
	}
	return reasonUnclassified
}

// jobFailureReason reads why a scan Job ended without completing. The agent's
// failure_reason is the Job's Failed condition message, or one of the agent's
// own messages for a pod that never started (see k8s-agent's
// runner/pkg/scanners: imagePullFailure and unschedulable).
func jobFailureReason(final jobStatus) string {
	if final.Status == "NotFound" {
		return reasonJobGone
	}
	msg := strings.ToLower(final.FailureReason)
	switch {
	case strings.Contains(msg, imagePullFailureMarker):
		return reasonImagePull
	case strings.HasPrefix(msg, unschedulableMarker):
		return reasonUnschedulable
	case strings.Contains(msg, "deadline"):
		// Kubernetes' DeadlineExceeded: "Job was active longer than specified deadline".
		return reasonTimedOut
	default:
		// The agent sets BackoffLimit=0, so any other Failed condition is the
		// scanner pod failing once ("Job has reached the specified backoff limit").
		return reasonPodFailed
	}
}
