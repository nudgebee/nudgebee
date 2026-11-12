package k8s_upgrade

import (
	"strings"
	"testing"
)

// upgrade_plan_audit kept each executed command and its full output as plain
// text, readable by every role that can view the plan.
func TestCommandExecutionAudit_RedactsCommandAndOutput(t *testing.T) {
	req := ExecuteCommandRequest{
		AccountID: "acc",
		PlanID:    "plan",
		StepID:    "step",
		TaskID:    "task",
		Command:   "kubectl get deploy api -n prod -o yaml --token tok3nvalue4",
	}
	output := "spec:\n  containers:\n  - env:\n    - name: DB_PASSWORD\n      value: hunter2output\n    image: api:1.2\n"

	row := commandExecutionAudit("tenant", req, output, true, "user-1")

	if strings.Contains(row.OldValue, "tok3nvalue4") || !strings.Contains(row.OldValue, "kubectl get deploy api -n prod -o yaml") {
		t.Errorf("command = %q", row.OldValue)
	}
	if strings.Contains(row.NewValue, "hunter2output") || !strings.Contains(row.NewValue, "image: api:1.2") {
		t.Errorf("output = %q", row.NewValue)
	}
	if row.TenantID != "tenant" || row.TaskID != "task" || row.ActionedBy != "user-1" || row.Comment != "Success: true" {
		t.Errorf("row fields changed: %+v", row)
	}
}
