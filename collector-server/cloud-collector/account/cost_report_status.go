package account

import (
	"fmt"
	"time"

	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/security"
)

// costReportMaxAttempts is how many times a failed billing month is tried
// (the first run plus re-sends by the daily enqueuer) before it is left as
// failed for good.
const costReportMaxAttempts = 5

const (
	costReportStatusOK     = "ok"
	costReportStatusFailed = "failed"
)

const upsertCostReportStatusQuery = `
INSERT INTO cloud_account_cost_report_status (account_id, tenant_id, year, month, status, attempts, error, updated_at)
VALUES ($1::uuid, $2::uuid, $3, $4, $5, CASE WHEN $5 = 'failed' THEN 1 ELSE 0 END, $6, now())
ON CONFLICT (account_id, year, month) DO UPDATE SET
    tenant_id = EXCLUDED.tenant_id,
    status = EXCLUDED.status,
    attempts = CASE WHEN EXCLUDED.status = 'failed' THEN cloud_account_cost_report_status.attempts + 1 ELSE 0 END,
    error = EXCLUDED.error,
    updated_at = now()`

// recordCostReportStatus stores how one account's billing month went. A
// failure is what the daily enqueuer re-sends (failedCostReportMonths); a
// success clears it. Best-effort: the outcome is already logged, and a status
// that did not land costs at most one missed re-send.
func recordCostReportStatus(ctx *security.RequestContext, accountId, tenantId string, month time.Month, year int, runErr error) {
	if accountId == "" || tenantId == "" {
		return
	}
	status, errText := costReportStatusOK, any(nil)
	if runErr != nil {
		status = costReportStatusFailed
		msg := runErr.Error()
		if len(msg) > 2000 {
			msg = msg[:2000]
		}
		errText = msg
	}
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		ctx.GetLogger().Error("usagereport: unable to record cost report status", "error", err, "accountId", accountId)
		return
	}
	if _, err := dbms.Exec(upsertCostReportStatusQuery, accountId, tenantId, year, int(month), status, errText); err != nil {
		ctx.GetLogger().Error("usagereport: unable to record cost report status", "error", err, "accountId", accountId, "month", month, "year", year)
	}
}

type costReportMonth struct {
	AccountId string
	TenantId  string
	Month     time.Month
	Year      int
}

// failedCostReportMonths lists the billing months of active accounts that
// failed and still have attempts left.
func failedCostReportMonths(dbms *common.DatabaseManager) ([]costReportMonth, error) {
	rows := []map[string]any{}
	err := dbms.QueryAndScan(&rows, `
		SELECT s.account_id::text AS account_id, s.tenant_id::text AS tenant_id, s.year, s.month
		FROM cloud_account_cost_report_status s
		JOIN cloud_accounts ca ON ca.id = s.account_id AND ca.status = 'active'
		WHERE s.status = 'failed' AND s.attempts < $1`, costReportMaxAttempts)
	if err != nil {
		return nil, err
	}
	months := make([]costReportMonth, 0, len(rows))
	for _, r := range rows {
		accountId, _ := r["account_id"].(string)
		tenantId, _ := r["tenant_id"].(string)
		year, okY := asInt(r["year"])
		month, okM := asInt(r["month"])
		if accountId == "" || tenantId == "" || !okY || !okM {
			return nil, fmt.Errorf("unexpected cost report status row: %v", r)
		}
		months = append(months, costReportMonth{AccountId: accountId, TenantId: tenantId, Month: time.Month(month), Year: year})
	}
	return months, nil
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int64:
		return int(n), true
	case int32:
		return int(n), true
	case int:
		return n, true
	case float64:
		return int(n), true
	}
	return 0, false
}
