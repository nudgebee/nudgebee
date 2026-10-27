package scan_orchestrator

import "testing"

// TestScheduleJobStatusCodes pins the job_status codes the Agent Health page
// reads (JOB_STATUS in app/src/pages/agentHealth.jsx, pinned there by the
// "toScheduledJob status" test). Changing a value here without changing the page
// makes it mislabel every scan, as it did when the page read 2 as "Running".
func TestScheduleJobStatusCodes(t *testing.T) {
	if scheduleJobStatusDone != 2 {
		t.Errorf("scheduleJobStatusDone = %d, want 2 (the page reads 2 as Done)", scheduleJobStatusDone)
	}
	if scheduleJobStatusFailed != 3 {
		t.Errorf("scheduleJobStatusFailed = %d, want 3 (the page reads 3 as Failed)", scheduleJobStatusFailed)
	}
}
