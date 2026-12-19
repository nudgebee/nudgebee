package notifications

import (
	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/tasks/types"
	"strings"
)

// footerAutomation returns the automation a message footer links to and its name.
// A dry run's own id is no automation: link the saved one it came from, or nothing.
func footerAutomation(taskCtx types.TaskContext) (linkID, label string) {
	wfID, name := taskCtx.GetWorkflowID(), taskCtx.GetWorkflowName()
	if !strings.HasPrefix(wfID, model.DryRunWorkflowIDPrefix) {
		return wfID, name
	}
	if sourceID := taskCtx.GetSourceWorkflowID(); sourceID != "" {
		return sourceID, name + " (dry run)"
	}
	return "", name + " (dry run of an unsaved automation)"
}
