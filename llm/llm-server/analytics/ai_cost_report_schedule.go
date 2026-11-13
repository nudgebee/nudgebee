package analytics

import (
	"database/sql"
	"fmt"
	"strconv"
	"time"

	"nudgebee/llm/common"
)

// Per-tenant custom send hour for the AI Cost Daily Report, backed by
// configuration_store (see V598 / V894). Stored as a plain "0"-"23" string —
// always UTC, no timezone concept anywhere in this codebase.

const (
	aiCostReportScheduleConfigType = "ai_cost_report_schedule"
	aiCostReportScheduleKey        = "send_hour_utc"
	defaultAiCostReportSendHourUTC = 6 // the historical fixed cron time, before this was configurable
)

// aiCostReportName marks this report's rows in report_dispatch_log.
const aiCostReportName = "ai_cost"

// resolveSendHour falls back to the default on any bad value (missing,
// malformed, out of range) rather than erroring, so a tenant never silently
// drops out of the dispatch loop over a corrupt stored value.
func resolveSendHour(value sql.NullString) int {
	if !value.Valid {
		return defaultAiCostReportSendHourUTC
	}
	hour, err := strconv.Atoi(value.String)
	if err != nil || hour < 0 || hour > 23 {
		return defaultAiCostReportSendHourUTC
	}
	return hour
}

// tryClaimDispatch returns true only for the caller that wins the
// (tenant, report_date) claim in report_dispatch_log — a second attempt
// (Temporal catch-up, a retry) finds the row already present and returns
// false, not an error. Reports sent before this moved to report_dispatch_log
// are recorded only in ai_cost_report_dispatch_log, so a day found there is
// not claimed again; that check goes when the old table is dropped.
func tryClaimDispatch(dbManager *common.DatabaseManager, tenantID string, reportDate time.Time) (bool, error) {
	var claimedID string
	err := dbManager.Db.QueryRowx(
		`INSERT INTO report_dispatch_log (tenant_id, report, report_date, kind)
		 SELECT $1::uuid, $2, $3::date, 'scheduled'
		 WHERE NOT EXISTS (
		     SELECT 1 FROM ai_cost_report_dispatch_log WHERE tenant_id = $1::uuid AND report_date = $3::date)
		 ON CONFLICT (tenant_id, report, report_date) WHERE kind = 'scheduled' DO NOTHING
		 RETURNING id`,
		tenantID, aiCostReportName, reportDate.UTC().Format("2006-01-02"),
	).Scan(&claimedID)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("tryClaimDispatch: %w", err)
	}
	return true, nil
}

// releaseDispatchClaim undoes tryClaimDispatch after a failed compute or
// publish, so a later retry (Temporal catch-up, a same-hour reattempt) can
// claim the slot again instead of finding it permanently taken. A day already
// marked sent is kept.
func releaseDispatchClaim(dbManager *common.DatabaseManager, tenantID string, reportDate time.Time) error {
	_, err := dbManager.Db.Exec(
		`DELETE FROM report_dispatch_log
		 WHERE tenant_id = $1 AND report = $2 AND report_date = $3 AND kind = 'scheduled' AND sent_at IS NULL`,
		tenantID, aiCostReportName, reportDate.UTC().Format("2006-01-02"),
	)
	if err != nil {
		return fmt.Errorf("releaseDispatchClaim: %w", err)
	}
	return nil
}

// markDispatchSent records the outcome of a claimed day, so the send record
// shows it went out rather than a claim still in progress.
func markDispatchSent(dbManager *common.DatabaseManager, tenantID string, reportDate time.Time, outcome string) error {
	_, err := dbManager.Db.Exec(
		`UPDATE report_dispatch_log SET sent_at = now(), outcome = $4
		 WHERE tenant_id = $1 AND report = $2 AND report_date = $3 AND kind = 'scheduled'`,
		tenantID, aiCostReportName, reportDate.UTC().Format("2006-01-02"), outcome,
	)
	if err != nil {
		return fmt.Errorf("analytics: recording the AI cost report send: %w", err)
	}
	return nil
}

// GetAiCostReportSchedule returns a tenant's configured send hour (UTC), or
// defaultAiCostReportSendHourUTC if they've never set one.
func GetAiCostReportSchedule(dbManager *common.DatabaseManager, tenantID string) (int, error) {
	if dbManager == nil {
		return 0, fmt.Errorf("GetAiCostReportSchedule: database manager unavailable")
	}
	var value sql.NullString
	err := dbManager.Db.QueryRowx(
		`SELECT value FROM configuration_store
		 WHERE tenant_id = $1 AND config_type = $2 AND key = $3 AND is_active AND account_id IS NULL`,
		tenantID, aiCostReportScheduleConfigType, aiCostReportScheduleKey,
	).Scan(&value)
	if err != nil && err != sql.ErrNoRows {
		return 0, fmt.Errorf("GetAiCostReportSchedule: %w", err)
	}
	return resolveSendHour(value), nil
}

// UpsertAiCostReportSchedule sets a tenant's send hour (UTC, 0-23). The V894
// partial unique index is what makes this a plain ON CONFLICT upsert — the
// conflict target's WHERE clause must match that index's predicate exactly.
func UpsertAiCostReportSchedule(dbManager *common.DatabaseManager, tenantID, userID string, sendHourUTC int) error {
	if dbManager == nil {
		return fmt.Errorf("UpsertAiCostReportSchedule: database manager unavailable")
	}
	if tenantID == "" {
		return fmt.Errorf("UpsertAiCostReportSchedule: tenant is required")
	}
	if sendHourUTC < 0 || sendHourUTC > 23 {
		return fmt.Errorf("UpsertAiCostReportSchedule: send hour must be between 0 and 23 (got %d)", sendHourUTC)
	}
	_, err := dbManager.Db.Exec(
		`INSERT INTO configuration_store (config_type, key, value, tenant_id, created_by)
		 VALUES ($1, $2, $3, $4, NULLIF($5, '')::uuid)
		 ON CONFLICT (tenant_id, config_type, key) WHERE is_active AND account_id IS NULL
		 DO UPDATE SET value = EXCLUDED.value`,
		aiCostReportScheduleConfigType, aiCostReportScheduleKey, strconv.Itoa(sendHourUTC), tenantID, userID,
	)
	if err != nil {
		return fmt.Errorf("UpsertAiCostReportSchedule: %w", err)
	}
	return nil
}
