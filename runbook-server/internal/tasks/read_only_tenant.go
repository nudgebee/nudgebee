package tasks

import (
	"fmt"
	"strings"

	"nudgebee/runbook/common"

	"go.temporal.io/sdk/temporal"
)

// AIReadOnlyModeFeature is the tenant flag that makes a workspace read-only
// (registered by llm-server's migration; llm-server enforces it for AI runs).
const AIReadOnlyModeFeature = "AI_READ_ONLY_MODE"

// tenantReadOnlyLookup reads the tenant-wide flag. Tests replace it.
var tenantReadOnlyLookup = func(tenantID string) (bool, error) {
	return common.IsFeatureEnabledForAccount(AIReadOnlyModeFeature, tenantID, "")
}

// readOnlyTenantChecksStep reports whether a step is held to the read-only
// tenant rule: any step above TierRead. Messages are exempt (they change
// nothing in the customer's systems), and so are AI steps and child
// automations, whose own steps are checked where they run.
func readOnlyTenantChecksStep(taskName string) bool {
	if strings.HasPrefix(taskName, "notifications.") {
		return false
	}
	switch taskName {
	case "llm.nubi", "llm.investigate", "llm.event_investigate", "core.call-workflow":
		return false
	}
	tier, _ := TierFor(taskName)
	return tier > TierRead
}

// readOnlyTenantRefusal refuses a step that would change something when the
// tenant is read-only. A flag that cannot be read refuses the step.
func readOnlyTenantRefusal(taskName, tenantID string) error {
	if tenantID == "" || !readOnlyTenantChecksStep(taskName) {
		return nil
	}
	on, err := tenantReadOnlyLookup(tenantID)
	if err == nil && !on {
		return nil
	}
	reason := "this workspace is read-only"
	if err != nil {
		reason = "the workspace's read-only setting could not be read"
	}
	return temporal.NewNonRetryableApplicationError(
		fmt.Sprintf("step %s would change something, and %s, so it was not run", taskName, reason), "ReadOnlyTenant", nil)
}
