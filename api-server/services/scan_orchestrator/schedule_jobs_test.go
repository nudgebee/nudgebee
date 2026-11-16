package scan_orchestrator

import (
	"reflect"
	"testing"
)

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

// A schedule_jobs entry the Robusta agent wrote for a job nothing reports any
// more is dropped; every other entry, including one this package does not own
// and a malformed one, is kept as it was.
func TestPruneRetiredScheduleJobs(t *testing.T) {
	entry := func(name string) map[string]any {
		return map[string]any{
			"runnable_params": map[string]any{"action_func_name": name},
			"state":           map[string]any{"exec_count": float64(7), "last_exec_time_sec": float64(1750000000)},
		}
	}
	existing := []any{
		entry("krr_scan"),
		entry("popeye_scan"),
		entry("volume_analyzer"),
		entry("image_scanner"),
		entry("spot_scan"),
		entry("k8s_helm_compatibility_check"),
		"not-a-map",
		map[string]any{"state": map[string]any{}},
	}

	kept, pruned := pruneRetiredScheduleJobs(existing)

	wantPruned := []string{"krr_scan", "volume_analyzer", "k8s_helm_compatibility_check"}
	if !reflect.DeepEqual(pruned, wantPruned) {
		t.Errorf("pruned = %v; want %v", pruned, wantPruned)
	}
	wantKept := []any{existing[1], existing[3], existing[4], existing[6], existing[7]}
	if !reflect.DeepEqual(kept, wantKept) {
		t.Errorf("kept = %v; want %v", kept, wantKept)
	}
}

func TestPruneRetiredScheduleJobs_NothingRetired(t *testing.T) {
	existing := []any{map[string]any{"runnable_params": map[string]any{"action_func_name": "trivy_cis_scan"}}}
	kept, pruned := pruneRetiredScheduleJobs(existing)
	if len(pruned) != 0 {
		t.Errorf("pruned = %v; want none", pruned)
	}
	if !reflect.DeepEqual(kept, existing) {
		t.Errorf("kept = %v; want %v", kept, existing)
	}
}

// A retired name that is also a scanner this package runs would have its fresh
// entry deleted on every other scanner's write.
func TestRetiredScheduleJobsAreNotScannersWeRun(t *testing.T) {
	for name := range retiredScheduleJobs {
		if _, ok := ScannerCatalog[name]; ok {
			t.Errorf("%s is retired but is in ScannerCatalog", name)
		}
		if _, ok := DirectAPIScanners[name]; ok {
			t.Errorf("%s is retired but is in DirectAPIScanners", name)
		}
	}
}
