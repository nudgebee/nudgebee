package knowledge

import (
	"log/slog"

	"nudgebee/llm/common"
)

// RunbookStepsFeatureFlag gates the runbook-steps answer section (event investigations and chat).
// Off unless a feature_flag row enables it, tenant-wide or for one account (an account row wins
// over the tenant row). Enrol an account with:
//
//	INSERT INTO public.feature_flag (feature_id, tenant_id, account_id, status)
//	VALUES ('NUBI_RUNBOOK_STEPS', '<tenant-uuid>', '<account-uuid>', 'enabled');
const RunbookStepsFeatureFlag = "NUBI_RUNBOOK_STEPS"

// runbookStepsFlagFn is swapped out in tests.
var runbookStepsFlagFn = common.IsFeatureEnabledForAccount

// RunbookStepsEnabled reports whether the runbook-steps section is on for this account. It
// fails closed: an unreadable flag means the section stays off, and the error is logged so a
// missing section can be traced.
func RunbookStepsEnabled(logger *slog.Logger, tenantID, accountID string) bool {
	on, err := runbookStepsFlagFn(RunbookStepsFeatureFlag, tenantID, accountID)
	if err != nil {
		if logger == nil {
			logger = slog.Default()
		}
		logger.Error("runbook steps: failed to read the "+RunbookStepsFeatureFlag+" flag, leaving the section off", "error", err, "account_id", accountID)
		return false
	}
	return on
}
