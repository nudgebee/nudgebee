package anomoly

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/event"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
	"nudgebee/services/tenant"
	"strconv"
	"strings"
	"time"
)

// SpendAnomalyTargetDate overrides the detection date. Nil = yesterday. Used for testing.
var SpendAnomalyTargetDate *time.Time

// spendAnomalyConfig holds resolved thresholds (global defaults + tenant overrides).
type spendAnomalyConfig struct {
	BaselineDays               int
	ZScoreThreshold            float64
	MinAbsChange               float64
	MinPctChange               float64
	MinBaselineSpend           float64
	CooldownDays               int
	ResolutionStddevMultiplier float64
	ResolutionConsecutiveDays  int
	TargetDate                 *time.Time // nil = yesterday (CURRENT_DATE - 1 day). Set for testing.
	CurrencySymbol             string     // resolved per-account from spends.unit; defaults to "$".
}

// money formats a monetary value with the account's currency symbol (e.g. "$1234.56", "₹1234.56").
func (c spendAnomalyConfig) money(v float64) string {
	sym := c.CurrencySymbol
	if sym == "" {
		sym = "$"
	}
	return fmt.Sprintf("%s%.2f", sym, v)
}

// getAccountCurrencySymbol resolves the display symbol for an account's billing currency.
// Spend rows for a given cloud_account share a single unit (USD/INR), so one lookup suffices.
// Mirrors the frontend CURRENCY_MAP; unknown codes fall back to the raw code rather than
// mislabeling the amount as dollars.
func getAccountCurrencySymbol(dbms *database.DatabaseManager, accountId string) string {
	if dbms == nil || dbms.Db == nil || accountId == "" {
		return "$"
	}
	var unit string
	err := dbms.Db.Get(&unit, `
		SELECT unit FROM spends
		WHERE cloud_account = $1 AND exclude_aggregate = false AND unit IS NOT NULL AND unit != ''
		ORDER BY date DESC
		LIMIT 1
	`, accountId)
	// No spend rows yet (ErrNoRows) is expected for accounts without data — default silently.
	// Log only unexpected errors to aid debugging.
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		slog.Warn("spend-anomaly: failed to resolve currency unit, defaulting to $", "account", accountId, "error", err)
	}
	return currencySymbolForUnit(unit)
}

// currencySymbolForUnit maps a billing currency code to a display symbol. Mirrors the frontend
// CURRENCY_MAP (USD/INR). Unknown codes fall back to the code itself (prefixed) rather than
// mislabeling the amount as dollars.
func currencySymbolForUnit(unit string) string {
	code := strings.ToUpper(strings.TrimSpace(unit))
	switch code {
	case "INR":
		return "₹"
	case "USD", "":
		return "$"
	default:
		return code + " "
	}
}

func getSpendAnomalyConfig(ctx *security.RequestContext, tenantId string) spendAnomalyConfig {
	cfg := spendAnomalyConfig{
		BaselineDays:               30,
		ZScoreThreshold:            3.0,
		MinAbsChange:               50.0,
		MinPctChange:               20.0,
		MinBaselineSpend:           10.0,
		CooldownDays:               3,
		ResolutionStddevMultiplier: 1.0,
		ResolutionConsecutiveDays:  2,
	}

	// Override from global config if set (non-zero)
	if config.Config.NBSpendAnomalyBaselineDays > 0 {
		cfg.BaselineDays = config.Config.NBSpendAnomalyBaselineDays
	}
	if config.Config.NBSpendAnomalyZScoreThreshold > 0 {
		cfg.ZScoreThreshold = config.Config.NBSpendAnomalyZScoreThreshold
	}
	if config.Config.NBSpendAnomalyMinAbsChange > 0 {
		cfg.MinAbsChange = config.Config.NBSpendAnomalyMinAbsChange
	}
	if config.Config.NBSpendAnomalyMinPctChange > 0 {
		cfg.MinPctChange = config.Config.NBSpendAnomalyMinPctChange
	}
	if config.Config.NBSpendAnomalyMinBaselineSpend > 0 {
		cfg.MinBaselineSpend = config.Config.NBSpendAnomalyMinBaselineSpend
	}
	if config.Config.NBSpendAnomalyCooldownDays > 0 {
		cfg.CooldownDays = config.Config.NBSpendAnomalyCooldownDays
	}
	if config.Config.NBSpendAnomalyResolutionStddevMultiplier > 0 {
		cfg.ResolutionStddevMultiplier = config.Config.NBSpendAnomalyResolutionStddevMultiplier
	}
	if config.Config.NBSpendAnomalyResolutionConsecutiveDays > 0 {
		cfg.ResolutionConsecutiveDays = config.Config.NBSpendAnomalyResolutionConsecutiveDays
	}

	// Override from tenant_attrs if set — single batch query instead of 8 individual queries.
	attrNames := []string{
		"spend_anomaly_baseline_days",
		"spend_anomaly_zscore_threshold",
		"spend_anomaly_min_abs_change",
		"spend_anomaly_min_pct_change",
		"spend_anomaly_min_baseline_spend",
		"spend_anomaly_cooldown_days",
		"spend_anomaly_resolution_stddev_multiplier",
		"spend_anomaly_resolution_consecutive_days",
	}
	attrMap, err := tenant.GetTenantAttributesByNames(ctx, tenantId, attrNames)
	if err != nil {
		slog.Warn("spend-anomaly: failed to fetch tenant overrides, using defaults", "error", err)
	}

	// findValue returns the attribute value for this tenant, or "" if not found.
	findValue := func(name string) string {
		if a, ok := attrMap[name]; ok {
			return a.Value
		}
		return ""
	}
	overrideFloat := func(name string, target *float64) {
		if v, parseErr := strconv.ParseFloat(findValue(name), 64); parseErr == nil && v > 0 {
			*target = v
		}
	}
	overrideInt := func(name string, target *int) {
		if v, parseErr := strconv.Atoi(findValue(name)); parseErr == nil && v > 0 {
			*target = v
		}
	}

	overrideInt("spend_anomaly_baseline_days", &cfg.BaselineDays)
	overrideFloat("spend_anomaly_zscore_threshold", &cfg.ZScoreThreshold)
	overrideFloat("spend_anomaly_min_abs_change", &cfg.MinAbsChange)
	overrideFloat("spend_anomaly_min_pct_change", &cfg.MinPctChange)
	overrideFloat("spend_anomaly_min_baseline_spend", &cfg.MinBaselineSpend)
	overrideInt("spend_anomaly_cooldown_days", &cfg.CooldownDays)
	overrideFloat("spend_anomaly_resolution_stddev_multiplier", &cfg.ResolutionStddevMultiplier)
	overrideInt("spend_anomaly_resolution_consecutive_days", &cfg.ResolutionConsecutiveDays)

	cfg.TargetDate = SpendAnomalyTargetDate

	return cfg
}

// targetDateSQL returns the SQL expression for the target date.
func (c spendAnomalyConfig) targetDateSQL() string {
	if c.TargetDate != nil {
		return fmt.Sprintf("'%s'::date", c.TargetDate.Format("2006-01-02"))
	}
	return "(CURRENT_DATE - INTERVAL '1 day')::date"
}

// currentDateSQL returns the SQL expression for "today" relative to the target.
func (c spendAnomalyConfig) currentDateSQL() string {
	if c.TargetDate != nil {
		nextDay := c.TargetDate.AddDate(0, 0, 1)
		return fmt.Sprintf("'%s'::date", nextDay.Format("2006-01-02"))
	}
	return "CURRENT_DATE::date"
}

// targetDateValue returns the actual target date as a time.Time.
func (c spendAnomalyConfig) targetDateValue() time.Time {
	if c.TargetDate != nil {
		return *c.TargetDate
	}
	return time.Now().UTC().AddDate(0, 0, -1)
}

type cloudAccountInfo struct {
	AccountID     string `db:"cloud_account_id"`
	TenantID      string `db:"tenant"`
	AccountName   string `db:"account_name"`
	CloudProvider string `db:"cloud_provider"`
}

// ExecuteSpendAnomaly detects cloud spend anomalies for all eligible accounts.
func ExecuteSpendAnomaly(ctx *security.RequestContext) error {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return err
	}

	rows, err := dbms.Db.Queryx(`
		SELECT ca.id AS cloud_account_id, ca.tenant, ca.account_name, ca.cloud_provider
		FROM cloud_accounts ca
		WHERE ca.cloud_provider IN ('AWS', 'Azure', 'GCP')
		  AND ca.status != 'DELETED'
		GROUP BY ca.tenant, ca.id, ca.account_name, ca.cloud_provider
	`)
	if err != nil {
		slog.Error("spend-anomaly: failed to query cloud accounts", "error", err)
		return err
	}
	defer func() { _ = rows.Close() }()

	var accounts []cloudAccountInfo
	for rows.Next() {
		var acc cloudAccountInfo
		if err := rows.StructScan(&acc); err != nil {
			slog.Error("spend-anomaly: failed to scan account", "error", err)
			continue
		}
		accounts = append(accounts, acc)
	}
	if err := rows.Err(); err != nil {
		slog.Error("spend-anomaly: error iterating cloud accounts", "error", err)
		return err
	}

	slog.Info("spend-anomaly: found cloud accounts", "count", len(accounts))

	resolveAnomaliesOfDeletedAccounts(dbms)

	for _, acc := range accounts {
		if !tenant.IsFeatureEnabled(ctx, acc.TenantID, tenant.FEATURE_ANOMALY_DETECTION) {
			resolveAnomaliesWithDetectionOff(dbms, acc.AccountID, acc.AccountName)
			continue
		}
		if err := executeSpendAnomalyForAccount(ctx, acc); err != nil {
			slog.Error("spend-anomaly: failed for account", "error", err, "account", acc.AccountName)
		}
	}

	return nil
}

// ExecuteSpendAnomalyForAccount runs spend anomaly detection for a single account.
func ExecuteSpendAnomalyForAccount(ctx *security.RequestContext, accountId string) error {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return err
	}

	var acc cloudAccountInfo
	err = dbms.Db.Get(&acc, `
		SELECT ca.id AS cloud_account_id, ca.tenant, ca.account_name, ca.cloud_provider
		FROM cloud_accounts ca
		WHERE ca.id = $1
		  AND ca.cloud_provider IN ('AWS', 'Azure', 'GCP')
		  AND ca.status != 'DELETED'
	`, accountId)
	if err != nil {
		return fmt.Errorf("account %s not found or not eligible: %w", accountId, err)
	}

	return executeSpendAnomalyForAccount(ctx, acc)
}

func executeSpendAnomalyForAccount(ctx *security.RequestContext, acc cloudAccountInfo) error {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return err
	}

	cfg := getSpendAnomalyConfig(ctx, acc.TenantID)
	cfg.CurrencySymbol = getAccountCurrencySymbol(dbms, acc.AccountID)

	if !hasTargetDateData(dbms, acc.AccountID, cfg) {
		slog.Debug("spend-anomaly: no target date data, checking for stale anomalies", "account", acc.AccountName)
		markStaleAnomalies(dbms, acc.AccountID, acc.AccountName, cfg)
		return nil
	}

	// Data is back: a stale anomaly carries on rather than a new one opening.
	reopenStaleAnomalies(dbms, acc.AccountID, acc.AccountName)

	// Phase 1: Update open anomalies
	processOpenAnomalies(ctx, dbms, acc.AccountID, acc.TenantID, acc.AccountName, acc.CloudProvider, cfg)

	// Phase 2: Resolve recovered anomalies
	resolveRecoveredAnomalies(ctx, dbms, acc.AccountID, acc.TenantID, acc.AccountName, acc.CloudProvider, cfg)

	// Phase 3: Detect new anomalies. Services first, so an account jump they
	// explain raises no event of its own.
	detectNewServiceLevelAnomalies(ctx, dbms, acc.AccountID, acc.TenantID, acc.AccountName, acc.CloudProvider, cfg)
	detectNewAccountLevelAnomalies(ctx, dbms, acc.AccountID, acc.TenantID, acc.AccountName, acc.CloudProvider, cfg)

	return nil
}

func hasTargetDateData(dbms *database.DatabaseManager, accountId string, cfg spendAnomalyConfig) bool {
	var count int
	query := fmt.Sprintf(`
		SELECT COUNT(*) FROM spends
		WHERE cloud_account = $1
		  AND date::date = %s
		  AND exclude_aggregate = false
	`, cfg.targetDateSQL())
	err := dbms.Db.Get(&count, query, accountId)
	return err == nil && count > 0
}

// =============================================================================
// Phase 1: Update Open Anomalies
// =============================================================================

func getOpenSpendAnomalies(dbms *database.DatabaseManager, accountId string) ([]OpenSpendAnomaly, error) {
	var anomalies []OpenSpendAnomaly
	err := dbms.Db.Select(&anomalies, `
		SELECT id, tenant, account_id, name, namespace, anomaly_type, anomaly_status,
		       reference_value, current_value
		FROM anomaly
		WHERE account_id = $1
		  AND anomaly_status = $2
		  AND anomaly_type IN ($3, $4)
	`, accountId, string(SpendAnomalyStatusOpen), string(MetricAnomolyTypeCloudSpendAccount), string(MetricAnomolyTypeCloudSpendService))
	if err != nil {
		return nil, err
	}
	for i := range anomalies {
		anomalies[i].ParseReferenceValue()
	}
	return anomalies, nil
}

func processOpenAnomalies(
	ctx *security.RequestContext,
	dbms *database.DatabaseManager,
	accountId, tenantId, accountName, cloudProvider string,
	cfg spendAnomalyConfig,
) {
	openAnomalies, err := getOpenSpendAnomalies(dbms, accountId)
	if err != nil {
		slog.Error("spend-anomaly: failed to get open anomalies", "error", err, "account", accountName)
		return
	}

	if len(openAnomalies) == 0 {
		return
	}

	slog.Info("spend-anomaly: processing open anomalies", "account", accountName, "count", len(openAnomalies))

	for _, oa := range openAnomalies {
		yesterdaySpend := getYesterdaySpend(dbms, accountId, oa, cfg)
		threshold := oa.FrozenMean + cfg.ResolutionStddevMultiplier*oa.FrozenStddev

		if yesterdaySpend > threshold {
			// Still elevated — update tracking
			dailyExcess := yesterdaySpend - oa.FrozenMean
			oa.AnomalyDays++
			oa.TotalImpact += dailyExcess
			if dailyExcess > oa.MaxDailyImpact {
				oa.MaxDailyImpact = dailyExcess
			}
			oa.ConsecutiveNormalDays = 0

			slog.Info("spend-anomaly: open anomaly still elevated",
				"account", accountName, "name", oa.Name, "type", oa.AnomalyType,
				"yesterday_spend", yesterdaySpend, "threshold", threshold,
				"anomaly_days", oa.AnomalyDays, "total_impact", oa.TotalImpact)
		} else {
			// Normalized — increment consecutive normal days
			oa.ConsecutiveNormalDays++
			slog.Info("spend-anomaly: open anomaly normalized for day",
				"account", accountName, "name", oa.Name, "type", oa.AnomalyType,
				"yesterday_spend", yesterdaySpend, "threshold", threshold,
				"consecutive_normal_days", oa.ConsecutiveNormalDays)
		}

		// Update reference_value with new tracking data
		oa.CurrentValue = yesterdaySpend
		stillOpen, err := updateOpenAnomalyTracking(dbms, oa, yesterdaySpend)
		if err != nil {
			slog.Error("spend-anomaly: failed to update open anomaly", "error", err, "id", oa.ID)
			continue
		}
		if !stillOpen {
			// A person closed it (Expected) since it was read; leave its event alone.
			continue
		}

		// Update event evidence with cumulative data
		if !oa.EventSuppressed {
			updateOpenAnomalyEvent(dbms, oa, accountName, cloudProvider, accountId, cfg)
		}
	}
}

func getYesterdaySpend(dbms *database.DatabaseManager, accountId string, oa OpenSpendAnomaly, cfg spendAnomalyConfig) float64 {
	var spend float64
	var query string

	if oa.AnomalyType == MetricAnomolyTypeCloudSpendAccount {
		query = fmt.Sprintf(`
			SELECT COALESCE(SUM(s.amount), 0)
			FROM spends s
			WHERE s.cloud_account = $1
			  AND s.exclude_aggregate = false
			  AND s.date::date = %s
		`, cfg.targetDateSQL())
		_ = dbms.Db.Get(&spend, query, accountId)
	} else {
		query = fmt.Sprintf(`
			SELECT COALESCE(SUM(s.amount), 0)
			FROM spends s
			INNER JOIN cloud_resourses cr ON s.cloud_resource_id = cr.id
			WHERE s.cloud_account = $1
			  AND cr.service_name = $2
			  AND s.exclude_aggregate = false
			  AND s.date::date = %s
		`, cfg.targetDateSQL())
		_ = dbms.Db.Get(&spend, query, accountId, oa.Name)
	}
	return spend
}

// updateOpenAnomalyTracking merges the day's tracking into the row, and only
// while it is still OPEN: a person may have marked it expected since it was
// read, and that decision must not be overwritten. It reports whether the row
// was still open.
func updateOpenAnomalyTracking(dbms *database.DatabaseManager, oa OpenSpendAnomaly, currentSpend float64) (bool, error) {
	refJSON, err := json.Marshal(map[string]any{
		"total_impact":            oa.TotalImpact,
		"max_daily_impact":        oa.MaxDailyImpact,
		"anomaly_days":            oa.AnomalyDays,
		"consecutive_normal_days": oa.ConsecutiveNormalDays,
	})
	if err != nil {
		return false, err
	}

	res, err := dbms.Db.Exec(`
		UPDATE anomaly
		SET reference_value = reference_value || $1::jsonb, current_value = $2
		WHERE id = $3 AND anomaly_status = $4
	`, string(refJSON), currentSpend, oa.ID, string(SpendAnomalyStatusOpen))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func updateOpenAnomalyEvent(dbms *database.DatabaseManager, oa OpenSpendAnomaly, accountName, cloudProvider, accountId string, cfg spendAnomalyConfig) {
	evidences := buildSpendEvidences(dbms, &Anomaly{
		Id:           oa.ID,
		AccountId:    oa.AccountID,
		Tenant:       oa.Tenant,
		Name:         oa.Name,
		AnomalyType:  oa.AnomalyType,
		CurrentValue: oa.CurrentValue,
		OldValue: map[string]any{
			"mean":                    oa.FrozenMean,
			"stddev":                  oa.FrozenStddev,
			"frozen_mean":             oa.FrozenMean,
			"frozen_stddev":           oa.FrozenStddev,
			"start_date":              oa.StartDate,
			"total_impact":            oa.TotalImpact,
			"max_daily_impact":        oa.MaxDailyImpact,
			"anomaly_days":            oa.AnomalyDays,
			"consecutive_normal_days": oa.ConsecutiveNormalDays,
		},
	}, accountName, cloudProvider, accountId, cfg)

	var title, description string
	if oa.AnomalyType == MetricAnomolyTypeCloudSpendAccount {
		title = fmt.Sprintf("Cloud Spend Anomaly: %s account spend elevated for %d days", accountName, oa.AnomalyDays)
		description = fmt.Sprintf("Account %s spend anomaly ongoing since %s. Total excess: %s over %d days (frozen baseline: %s/day)",
			accountName, oa.StartDate, cfg.money(oa.TotalImpact), oa.AnomalyDays, cfg.money(oa.FrozenMean))
	} else {
		title = fmt.Sprintf("Cloud Spend Anomaly: %s in %s elevated for %d days", oa.Name, accountName, oa.AnomalyDays)
		description = fmt.Sprintf("Service %s in %s spend anomaly ongoing since %s. Total excess: %s over %d days (frozen baseline: %s/day)",
			oa.Name, accountName, oa.StartDate, cfg.money(oa.TotalImpact), oa.AnomalyDays, cfg.money(oa.FrozenMean))
	}

	namespace := ""
	if oa.Namespace != nil {
		namespace = *oa.Namespace
	}

	evalTime := time.Now().UTC()
	eventObj := event.Event{
		AccountId:        oa.AccountID,
		Tenant:           oa.Tenant,
		Source:           "anomaly",
		Title:            title,
		Failure:          "true",
		FindingType:      "Anomaly",
		Category:         "CostAnomaly",
		Priority:         "HIGH",
		SubjectName:      oa.Name,
		SubjectNamespace: namespace,
		Evidences:        evidences,
		FindingId:        oa.ID,
		AggregationKey:   "CostAnomaly",
		Description:      description,
		SubjectType:      "cloud_account",
		Status:           "FIRING",
		StartsAt:         &evalTime,
		Fingerprint:      spendAnomalyFingerprint(oa.AccountID, string(oa.AnomalyType), oa.Name),
		Cluster:          accountName,
	}

	if _, err := event.InsertEvent(eventObj, "", event.ScheduledDetection()); err != nil {
		slog.Error("spend-anomaly: failed to update event for open anomaly", "error", err, "name", oa.Name)
	}
}

// =============================================================================
// Phase 2: Resolve Recovered Anomalies
// =============================================================================

func resolveRecoveredAnomalies(
	ctx *security.RequestContext,
	dbms *database.DatabaseManager,
	accountId, tenantId, accountName, cloudProvider string,
	cfg spendAnomalyConfig,
) {
	// Find OPEN anomalies where consecutive_normal_days >= threshold
	openAnomalies, err := getOpenSpendAnomalies(dbms, accountId)
	if err != nil {
		slog.Error("spend-anomaly: failed to get open anomalies for resolution", "error", err)
		return
	}

	for _, oa := range openAnomalies {
		if oa.ConsecutiveNormalDays < cfg.ResolutionConsecutiveDays {
			continue
		}

		slog.Info("spend-anomaly: resolving anomaly",
			"account", accountName, "name", oa.Name, "type", oa.AnomalyType,
			"anomaly_days", oa.AnomalyDays, "total_impact", oa.TotalImpact)

		// Calculate end date (target date minus consecutive normal days)
		endDate := cfg.targetDateValue().AddDate(0, 0, -oa.ConsecutiveNormalDays+1)

		// Mark RESOLVED with end_date, only while still OPEN, so a person's
		// Expected since the read is neither overwritten nor announced twice.
		res, err := dbms.Db.Exec(`
			UPDATE anomaly SET anomaly_status = $1, reference_value = reference_value || jsonb_build_object('anomaly_status', $1::text, 'end_date', $2::text)
			WHERE id = $3 AND anomaly_status = $4
		`, string(SpendAnomalyStatusResolved), endDate.Format("2006-01-02"), oa.ID, string(SpendAnomalyStatusOpen))
		if err != nil {
			slog.Error("spend-anomaly: failed to resolve anomaly", "error", err, "id", oa.ID)
			continue
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}

		// Update event to RESOLVED
		if !oa.EventSuppressed {
			resolveAnomalyEvent(dbms, oa, accountName, cloudProvider, accountId, endDate, "", cfg)
		}
	}
}

// resolveAnomalyEvent publishes the anomaly's event as RESOLVED. acceptReason is
// set when a person marked the anomaly expected; the event then says so instead
// of reading as a recovery.
func resolveAnomalyEvent(dbms *database.DatabaseManager, oa OpenSpendAnomaly, accountName, cloudProvider, accountId string, endDate time.Time, acceptReason string, cfg spendAnomalyConfig) {
	namespace := ""
	if oa.Namespace != nil {
		namespace = *oa.Namespace
	}

	var title, description string
	switch {
	case acceptReason != "" && oa.AnomalyType == MetricAnomolyTypeCloudSpendAccount:
		title = fmt.Sprintf("Cloud Spend Anomaly Marked Expected: %s (%d days, %s excess)", accountName, oa.AnomalyDays, cfg.money(oa.TotalImpact))
		description = fmt.Sprintf("Account %s spend anomaly since %s was marked expected: %s. Total excess: %s over %d days",
			accountName, oa.StartDate, acceptReason, cfg.money(oa.TotalImpact), oa.AnomalyDays)
	case acceptReason != "":
		title = fmt.Sprintf("Cloud Spend Anomaly Marked Expected: %s in %s (%d days, %s excess)", oa.Name, accountName, oa.AnomalyDays, cfg.money(oa.TotalImpact))
		description = fmt.Sprintf("Service %s in %s spend anomaly since %s was marked expected: %s. Total excess: %s over %d days",
			oa.Name, accountName, oa.StartDate, acceptReason, cfg.money(oa.TotalImpact), oa.AnomalyDays)
	case oa.AnomalyType == MetricAnomolyTypeCloudSpendAccount:
		title = fmt.Sprintf("Cloud Spend Anomaly Resolved: %s (lasted %d days, %s excess)", accountName, oa.AnomalyDays, cfg.money(oa.TotalImpact))
		description = fmt.Sprintf("Account %s spend anomaly resolved. Duration: %s to %s (%d days). Total excess: %s",
			accountName, oa.StartDate, endDate.Format("2006-01-02"), oa.AnomalyDays, cfg.money(oa.TotalImpact))
	default:
		title = fmt.Sprintf("Cloud Spend Anomaly Resolved: %s in %s (lasted %d days, %s excess)", oa.Name, accountName, oa.AnomalyDays, cfg.money(oa.TotalImpact))
		description = fmt.Sprintf("Service %s in %s spend anomaly resolved. Duration: %s to %s (%d days). Total excess: %s",
			oa.Name, accountName, oa.StartDate, endDate.Format("2006-01-02"), oa.AnomalyDays, cfg.money(oa.TotalImpact))
	}

	evidences := buildSpendEvidences(dbms, &Anomaly{
		Id:           oa.ID,
		AccountId:    oa.AccountID,
		Tenant:       oa.Tenant,
		Name:         oa.Name,
		AnomalyType:  oa.AnomalyType,
		CurrentValue: oa.CurrentValue,
		OldValue: map[string]any{
			"mean":             oa.FrozenMean,
			"stddev":           oa.FrozenStddev,
			"frozen_mean":      oa.FrozenMean,
			"frozen_stddev":    oa.FrozenStddev,
			"start_date":       oa.StartDate,
			"end_date":         endDate.Format("2006-01-02"),
			"marked_expected":  acceptReason != "",
			"total_impact":     oa.TotalImpact,
			"max_daily_impact": oa.MaxDailyImpact,
			"anomaly_days":     oa.AnomalyDays,
		},
	}, accountName, cloudProvider, accountId, cfg)

	// starts_at is the day the anomaly began, so the event carries the interval the
	// anomaly covered. The evaluation time is later than endDate, and InsertEvent
	// reads ends_at <= starts_at as a point-in-time event: it would store this
	// resolve CLOSED and re-run event-trigger workflows instead of publishing the
	// resolved notification.
	endsAt := endDate
	startsAt, err := time.Parse("2006-01-02", oa.StartDate)
	if err != nil {
		slog.Warn("spend-anomaly: unreadable start_date on resolve, using evaluation time", "error", err, "id", oa.ID, "start_date", oa.StartDate)
		startsAt = time.Now().UTC()
	}
	eventObj := event.Event{
		AccountId:        oa.AccountID,
		Tenant:           oa.Tenant,
		Source:           "anomaly",
		Title:            title,
		Failure:          "true",
		FindingType:      "Anomaly",
		Category:         "CostAnomaly",
		Priority:         "HIGH",
		SubjectName:      oa.Name,
		SubjectNamespace: namespace,
		Evidences:        evidences,
		FindingId:        oa.ID,
		AggregationKey:   "CostAnomaly",
		Description:      description,
		SubjectType:      "cloud_account",
		Status:           "RESOLVED",
		StartsAt:         &startsAt,
		EndsAt:           &endsAt,
		Fingerprint:      spendAnomalyFingerprint(oa.AccountID, string(oa.AnomalyType), oa.Name),
		Cluster:          accountName,
	}

	if _, err := event.InsertEvent(eventObj, ""); err != nil {
		slog.Error("spend-anomaly: failed to update event for resolved anomaly", "error", err, "name", oa.Name)
	}
}

// =============================================================================
// Phase 3: Detect New Anomalies (with clean baseline)
// =============================================================================

func hasOpenAnomaly(dbms *database.DatabaseManager, accountId string, anomalyType AnomalyType, name string) bool {
	var count int
	err := dbms.Db.Get(&count, `
		SELECT COUNT(*) FROM anomaly
		WHERE account_id = $1
		  AND anomaly_type = $2
		  AND name = $3
		  AND anomaly_status = $4
	`, accountId, anomalyType, name, string(SpendAnomalyStatusOpen))
	return err == nil && count > 0
}

// getOpenAnomalyNameSet fetches all open anomaly names for a given account and type
// in a single query, returning a set for O(1) lookups. Uses the partial index
// idx_anomaly_open_account_type_name.
func getOpenAnomalyNameSet(dbms *database.DatabaseManager, accountId string, anomalyType AnomalyType) (map[string]bool, error) {
	if dbms == nil || dbms.Db == nil || accountId == "" {
		return nil, fmt.Errorf("spend-anomaly: invalid arguments for open anomaly lookup")
	}
	var names []string
	err := dbms.Db.Select(&names, `
		SELECT DISTINCT name FROM anomaly
		WHERE account_id = $1
		  AND anomaly_type = $2
		  AND anomaly_status = 'OPEN'
	`, accountId, anomalyType)
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return set, nil
}

func detectNewAccountLevelAnomalies(
	ctx *security.RequestContext,
	dbms *database.DatabaseManager,
	accountId, tenantId, accountName, cloudProvider string,
	cfg spendAnomalyConfig,
) {
	// Skip if already have an OPEN account-level anomaly
	if hasOpenAnomaly(dbms, accountId, MetricAnomolyTypeCloudSpendAccount, accountName) {
		slog.Debug("spend-anomaly: open account-level anomaly exists, skipping detection", "account", accountName)
		return
	}

	targetDate := cfg.targetDateSQL()
	currentDate := cfg.currentDateSQL()

	// No other anomaly's dates are left out: detection is skipped while this
	// account has its own open anomaly (above), and a service anomaly's days are
	// still the account's real spend. After a person marked an account anomaly
	// expected, the baseline counts only days from when it began (acceptedFloor).
	query := fmt.Sprintf(`
		WITH %s,
		daily_spend AS (
			SELECT s.cloud_account, s.date::date AS spend_date, SUM(s.amount) AS daily_amount
			FROM spends s
			LEFT JOIN accepted_floor f ON true
			WHERE s.tenant = $2 AND s.cloud_account = $1
			  AND s.exclude_aggregate = false
			  AND s.date >= (%s - INTERVAL '%d days')
			  AND s.date < %s
			  AND (f.floor_date IS NULL OR s.date::date >= f.floor_date)
			GROUP BY s.cloud_account, s.date::date
		),
		baseline AS (
			SELECT cloud_account,
				AVG(daily_amount) AS mean_spend,
				STDDEV_SAMP(daily_amount) AS stddev_spend,
				COUNT(*) AS baseline_days
			FROM daily_spend
			WHERE spend_date < %s
			GROUP BY cloud_account
		),
		yesterday AS (
			SELECT s.cloud_account, SUM(s.amount) AS current_spend
			FROM spends s
			WHERE s.tenant = $2 AND s.cloud_account = $1
			  AND s.exclude_aggregate = false
			  AND s.date::date = %s
			GROUP BY s.cloud_account
		)
		SELECT y.cloud_account,
			y.current_spend,
			b.mean_spend,
			b.stddev_spend,
			b.baseline_days,
			CASE WHEN b.stddev_spend > 0 THEN (y.current_spend - b.mean_spend) / b.stddev_spend ELSE 0 END AS z_score,
			CASE WHEN b.mean_spend > 0 THEN ((y.current_spend - b.mean_spend) / b.mean_spend) * 100 ELSE 0 END AS pct_change,
			(y.current_spend - b.mean_spend) AS abs_change
		FROM yesterday y
		INNER JOIN baseline b ON y.cloud_account = b.cloud_account
		WHERE b.baseline_days >= 14
		  AND b.mean_spend >= $3
		  AND b.stddev_spend > 0
	`, acceptedFloorCTE(MetricAnomolyTypeCloudSpendAccount), currentDate, cfg.BaselineDays+1, currentDate, targetDate, targetDate)

	var results []SpendAnomalyResult
	err := dbms.Db.Select(&results, query, accountId, tenantId, cfg.MinBaselineSpend)
	if err != nil {
		slog.Error("spend-anomaly: account-level detection query failed", "error", err, "account", accountName)
		return
	}

	for _, r := range results {
		if !isSpendAnomaly(r, cfg) {
			continue
		}

		explainedBy := servicesExplainingAccountJump(dbms, accountId, r.AbsChange, cfg)
		slog.Info("spend-anomaly: new account-level anomaly detected",
			"account", accountName, "current", r.CurrentSpend, "mean", r.MeanSpend,
			"z_score", r.ZScore, "pct_change", r.PctChange, "explained_by_services", len(explainedBy))

		insertNewSpendAnomaly(dbms, r, accountId, tenantId, accountName, cloudProvider, MetricAnomolyTypeCloudSpendAccount, accountName, "", explainedBy, cfg)
	}
}

func detectNewServiceLevelAnomalies(
	ctx *security.RequestContext,
	dbms *database.DatabaseManager,
	accountId, tenantId, accountName, cloudProvider string,
	cfg spendAnomalyConfig,
) {
	targetDate := cfg.targetDateSQL()
	currentDate := cfg.currentDateSQL()

	// No other anomaly's dates are left out of a service's baseline: a service
	// with its own open anomaly is skipped below, and leaving out every open
	// anomaly's dates used to empty the baseline of every other service in the
	// account. After a person marked a service anomaly expected, that service's
	// baseline counts only days from when it began (acceptedFloor).
	query := fmt.Sprintf(`
		WITH %s,
		daily_service_spend AS (
			SELECT s.cloud_account, cr.service_name, s.date::date AS spend_date, SUM(s.amount) AS daily_amount
			FROM spends s
			INNER JOIN cloud_resourses cr ON s.cloud_resource_id = cr.id
			LEFT JOIN accepted_floor f ON f.name = cr.service_name
			WHERE s.tenant = $2 AND s.cloud_account = $1
			  AND s.exclude_aggregate = false
			  AND cr.service_name IS NOT NULL AND cr.service_name != ''
			  AND s.date >= (%s - INTERVAL '%d days')
			  AND s.date < %s
			  AND (f.floor_date IS NULL OR s.date::date >= f.floor_date)
			GROUP BY s.cloud_account, cr.service_name, s.date::date
		),
		baseline AS (
			SELECT cloud_account, service_name,
				AVG(daily_amount) AS mean_spend,
				STDDEV_SAMP(daily_amount) AS stddev_spend,
				COUNT(*) AS baseline_days
			FROM daily_service_spend
			WHERE spend_date < %s
			GROUP BY cloud_account, service_name
		),
		yesterday AS (
			SELECT s.cloud_account, cr.service_name, SUM(s.amount) AS current_spend
			FROM spends s
			INNER JOIN cloud_resourses cr ON s.cloud_resource_id = cr.id
			WHERE s.tenant = $2 AND s.cloud_account = $1
			  AND s.exclude_aggregate = false
			  AND cr.service_name IS NOT NULL AND cr.service_name != ''
			  AND s.date::date = %s
			GROUP BY s.cloud_account, cr.service_name
		)
		SELECT y.cloud_account,
			y.service_name,
			y.current_spend,
			b.mean_spend,
			b.stddev_spend,
			b.baseline_days,
			CASE WHEN b.stddev_spend > 0 THEN (y.current_spend - b.mean_spend) / b.stddev_spend ELSE 0 END AS z_score,
			CASE WHEN b.mean_spend > 0 THEN ((y.current_spend - b.mean_spend) / b.mean_spend) * 100 ELSE 0 END AS pct_change,
			(y.current_spend - b.mean_spend) AS abs_change
		FROM yesterday y
		INNER JOIN baseline b ON y.cloud_account = b.cloud_account AND y.service_name = b.service_name
		WHERE b.baseline_days >= 14
		  AND b.mean_spend >= $3
		  AND b.stddev_spend > 0
	`, acceptedFloorCTE(MetricAnomolyTypeCloudSpendService), currentDate, cfg.BaselineDays+1, currentDate, targetDate, targetDate)

	var results []SpendAnomalyResult
	err := dbms.Db.Select(&results, query, accountId, tenantId, cfg.MinBaselineSpend)
	if err != nil {
		slog.Error("spend-anomaly: service-level detection query failed", "error", err, "account", accountName)
		return
	}

	// Batch-fetch all open service-level anomaly names in one query instead of
	// issuing a per-service SELECT COUNT(*) inside the loop (N+1 → 1).
	openNames, err := getOpenAnomalyNameSet(dbms, accountId, MetricAnomolyTypeCloudSpendService)
	if err != nil {
		slog.Error("spend-anomaly: failed to fetch open anomaly names, aborting detection", "error", err, "account", accountName)
		return
	}

	for _, r := range results {
		if !isSpendAnomaly(r, cfg) {
			continue
		}

		if openNames[r.ServiceName] {
			slog.Debug("spend-anomaly: open service-level anomaly exists, skipping",
				"account", accountName, "service", r.ServiceName)
			continue
		}

		slog.Info("spend-anomaly: new service-level anomaly detected",
			"account", accountName, "service", r.ServiceName,
			"current", r.CurrentSpend, "mean", r.MeanSpend,
			"z_score", r.ZScore, "pct_change", r.PctChange)

		insertNewSpendAnomaly(dbms, r, accountId, tenantId, accountName, cloudProvider, MetricAnomolyTypeCloudSpendService, r.ServiceName, accountName, nil, cfg)
	}
}

func isSpendAnomaly(r SpendAnomalyResult, cfg spendAnomalyConfig) bool {
	if r.AbsChange <= 0 {
		return false
	}
	return r.ZScore >= cfg.ZScoreThreshold &&
		r.AbsChange >= cfg.MinAbsChange &&
		r.PctChange >= cfg.MinPctChange
}

// =============================================================================
// Insert new anomaly (Phase 3)
// =============================================================================

func insertNewSpendAnomaly(
	dbms *database.DatabaseManager,
	r SpendAnomalyResult,
	accountId, tenantId, accountName, cloudProvider string,
	anomalyType AnomalyType,
	name, namespace string,
	explainedBy []string,
	cfg spendAnomalyConfig,
) {
	evalTime := time.Now().UTC()
	targetDate := cfg.targetDateValue()
	absChange := r.CurrentSpend - r.MeanSpend

	// Build reference_value with frozen baseline + tracking fields
	refValue := map[string]any{
		"mean":                    r.MeanSpend,
		"stddev":                  r.StddevSpend,
		"z_score":                 r.ZScore,
		"pct_change":              r.PctChange,
		"baseline_days":           r.BaselineDays,
		"frozen_mean":             r.MeanSpend,
		"frozen_stddev":           r.StddevSpend,
		"anomaly_status":          string(SpendAnomalyStatusOpen),
		"start_date":              targetDate.Format("2006-01-02"),
		"total_impact":            absChange,
		"max_daily_impact":        absChange,
		"anomaly_days":            1,
		"consecutive_normal_days": 0,
	}
	if r.ServiceName != "" {
		refValue["service_name"] = r.ServiceName
	}
	// The service anomalies that explain this jump raise the events; the row
	// is still written and links to them.
	if len(explainedBy) > 0 {
		refValue["explained_by"] = explainedBy
		refValue["event_suppressed"] = true
	}

	anomalyId := common.GenerateUUID()

	anomaly := Anomaly{
		Id:           anomalyId,
		AccountId:    accountId,
		Tenant:       tenantId,
		Name:         name,
		Namespace:    namespace,
		OldValue:     refValue,
		CurrentValue: r.CurrentSpend,
		AnomalyType:  anomalyType,
		IsAnomaly:    true,
		EvaluatedAt:  &evalTime,
	}

	// Generate event first
	if len(explainedBy) == 0 {
		if err := generateSpendAnomalyEvent(dbms, &anomaly, accountName, cloudProvider, accountId, cfg); err != nil {
			slog.Error("spend-anomaly: failed to generate event", "error", err, "account", accountName, "name", name)
		}
	}

	// Insert anomaly record with status
	oldValueStr, _ := common.MarshalJson(anomaly.OldValue)

	var namespacePtr *string
	if namespace != "" {
		namespacePtr = &namespace
	}

	query := `INSERT INTO anomaly (id, account_id, tenant, name, namespace, reference_value, current_value, anomaly_type, is_anomaly, evaluated_at, pod_name, training_end_time, anomaly_status)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, '', NULL, $11)`

	_, err := dbms.Db.Exec(query,
		anomaly.Id, anomaly.AccountId, anomaly.Tenant, anomaly.Name, namespacePtr,
		string(oldValueStr), anomaly.CurrentValue, anomaly.AnomalyType, anomaly.IsAnomaly,
		anomaly.EvaluatedAt.Format(dateTimeFormat),
		string(SpendAnomalyStatusOpen),
	)
	if err != nil {
		slog.Error("spend-anomaly: failed to insert anomaly", "error", err, "account", accountName, "name", name)
	}
}

// firstFireLabels are the labels a spend anomaly's event carries from its first
// detection: the stats and the first day's facts.
func firstFireLabels(anomaly *Anomaly, evidences []any, cfg spendAnomalyConfig) map[string]string {
	labels := spendStatLabels(anomaly, cfg.money)
	if labels == nil {
		labels = map[string]string{}
	}
	for k, v := range spendFactsLabels(anomaly.Id, factsOf(evidences)) {
		labels[k] = v
	}
	return labels
}

// spendAnomalyFingerprint is the fingerprint of a spend anomaly's event. The
// Spend tab's markers (query.SpendAnomalyMarkersDef) find the event by
// rebuilding it in SQL; TestSpendAnomalyMarkers_DB keeps the two in step.
func spendAnomalyFingerprint(accountId, anomalyType, name string) string {
	return fmt.Sprintf("spend-anomaly-%s-%s-%s", accountId, anomalyType, name)
}

func generateSpendAnomalyEvent(dbms *database.DatabaseManager, anomaly *Anomaly, cloudAccountName, cloudProvider, accountId string, cfg spendAnomalyConfig) error {
	evidences := buildSpendEvidences(dbms, anomaly, cloudAccountName, cloudProvider, accountId, cfg)

	meanVal, _ := anomaly.OldValue["mean"].(float64)

	var title, description string
	if anomaly.AnomalyType == MetricAnomolyTypeCloudSpendAccount {
		title = fmt.Sprintf("Cloud Spend Anomaly: %s account spend increased by %.1f%%", cloudAccountName, anomaly.OldValue["pct_change"])
		description = fmt.Sprintf("Daily spend of %s for account %s exceeds baseline average of %s (z-score: %.2f)",
			cfg.money(anomaly.CurrentValue), cloudAccountName, cfg.money(meanVal), anomaly.OldValue["z_score"])
	} else {
		title = fmt.Sprintf("Cloud Spend Anomaly: %s in %s increased by %.1f%%", anomaly.Name, cloudAccountName, anomaly.OldValue["pct_change"])
		description = fmt.Sprintf("Daily spend of %s for %s in account %s exceeds baseline average of %s (z-score: %.2f)",
			cfg.money(anomaly.CurrentValue), anomaly.Name, cloudAccountName, cfg.money(meanVal), anomaly.OldValue["z_score"])
	}

	eventObj := event.Event{
		AccountId:        anomaly.AccountId,
		Tenant:           anomaly.Tenant,
		Source:           "anomaly",
		Title:            title,
		Failure:          "true",
		FindingType:      "Anomaly",
		Category:         "CostAnomaly",
		Priority:         "HIGH",
		SubjectName:      anomaly.Name,
		SubjectNamespace: anomaly.Namespace,
		Evidences:        evidences,
		FindingId:        anomaly.Id,
		AggregationKey:   "CostAnomaly",
		Description:      description,
		SubjectType:      "cloud_account",
		Status:           "FIRING",
		StartsAt:         anomaly.EvaluatedAt,
		Fingerprint:      spendAnomalyFingerprint(anomaly.AccountId, string(anomaly.AnomalyType), anomaly.Name),
		Cluster:          cloudAccountName,
		Labels:           firstFireLabels(anomaly, evidences, cfg),
	}

	_, err := event.InsertEvent(eventObj, "", event.ScheduledDetection())
	if err != nil {
		slog.Error("spend-anomaly: error inserting event", "error", err,
			"account", cloudAccountName, "name", anomaly.Name)
	}
	return err
}

// =============================================================================
// Evidence builders (shared across all phases)
// =============================================================================

func buildSpendEvidences(dbms *database.DatabaseManager, anomaly *Anomaly, cloudAccountName, cloudProvider, accountId string, cfg spendAnomalyConfig) []any {
	var evidences []any

	// The facts are computed first, for the breakdown, and stored last: chat
	// notifications show the first few evidences and have no renderer for
	// them, while the event page draws them first.
	facts := buildSpendFacts(dbms, anomaly, accountId, cfg)

	// Evidence 1: Anomaly summary
	mean, _ := anomaly.OldValue["mean"].(float64)
	absChange := anomaly.CurrentValue - mean
	var pctChange float64
	if mean > 0 {
		pctChange = absChange / mean * 100
	}

	summaryRows := spendSummaryRows(anomaly, cloudProvider, cfg)

	// A resolved anomaly's last tracked day is back at or under the baseline;
	// saying it "exceeds" it by a negative percent would read as nonsense.
	insightMsg := fmt.Sprintf("Daily spend of %s exceeds baseline average of %s by %.1f%%",
		cfg.money(anomaly.CurrentValue), cfg.money(mean), pctChange)
	insightSeverity := "HIGH"
	if absChange <= 0 {
		insightMsg = fmt.Sprintf("Daily spend of %s is back within the baseline average of %s",
			cfg.money(anomaly.CurrentValue), cfg.money(mean))
		insightSeverity = "INFO"
	}

	evidences = append(evidences, map[string]any{
		"type": "table",
		"data": map[string]any{
			"table_name": "Spend Anomaly Summary",
			"headers":    []string{"Metric", "Value", "What it means"},
			"rows":       summaryRows,
		},
		"additional_info": map[string]any{
			"title": "Spend Anomaly Details",
		},
		"insight": []map[string]any{
			{"message": insightMsg, "severity": insightSeverity},
		},
	})

	// Evidence 2: Root cause breakdown, from the facts' contributors
	if rootCauseEvidence := spendBreakdownEvidence(anomaly, facts, cfg); rootCauseEvidence != nil {
		evidences = append(evidences, rootCauseEvidence)
	}

	// Evidence 3: Spend trend (last 30 days)
	trendEvidence := buildSpendTrendEvidence(dbms, anomaly, accountId, cfg)
	if trendEvidence != nil {
		evidences = append(evidences, trendEvidence)
	}

	if facts != nil {
		evidences = append(evidences, spendFactsEvidence(facts))
		saveContextStatuses(dbms, anomaly.Id, facts.Context)
	}

	return evidences
}

// signedChange formats the summary's change with its own sign: "+$12.00
// (+20.0%)", or "-$5.00 (-5.0%)" once spend is back under the baseline.
func signedChange(abs, pct float64, cfg spendAnomalyConfig) string {
	if abs < 0 {
		return fmt.Sprintf("-%s (%.1f%%)", cfg.money(-abs), pct)
	}
	return fmt.Sprintf("+%s (+%.1f%%)", cfg.money(abs), pct)
}

// spendSummaryRows is the summary table: each figure in plain words, with a
// line saying what it means in this anomaly's own numbers, so a reader needs
// no statistics to follow it. All of it is measured against the baseline
// frozen on the first day.
func spendSummaryRows(anomaly *Anomaly, cloudProvider string, cfg spendAnomalyConfig) []any {
	mean, _ := anomaly.OldValue["mean"].(float64)
	stddev, _ := anomaly.OldValue["stddev"].(float64)
	startDate, _ := anomaly.OldValue["start_date"].(string)
	absChange := anomaly.CurrentValue - mean
	// Worked out from the latest spend against the frozen baseline: the daily
	// update does not carry the pct_change and z_score of the first day, and
	// read from there they showed as 0.
	var zScore, pctChange float64
	if stddev > 0 {
		zScore = absChange / stddev
	}
	if mean > 0 {
		pctChange = absChange / mean * 100
	}

	normalMeaning := fmt.Sprintf("The average day in up to %d days before the anomaly began", cfg.BaselineDays)
	if startDate != "" {
		normalMeaning = fmt.Sprintf("The average day in up to %d days before %s", cfg.BaselineDays, startDate)
	}

	var changeMeaning string
	switch {
	case absChange <= 0:
		changeMeaning = "Back at or under the normal day"
	case mean > 0 && anomaly.CurrentValue >= 2*mean:
		changeMeaning = fmt.Sprintf("About %s× the normal day", times(anomaly.CurrentValue/mean))
	case mean > 0:
		changeMeaning = fmt.Sprintf("%.0f%% more than the normal day", pctChange)
	default:
		changeMeaning = "Up from no spend before"
	}

	unusual := "Not measured"
	unusualMeaning := "Spend did not vary before the anomaly, so there is no normal swing to compare with"
	if stddev > 0 {
		switch {
		case zScore >= 1:
			unusual = times(zScore) + "× the normal swing"
		case zScore <= -1:
			unusual = times(-zScore) + "× the normal swing, below normal"
		default:
			unusual = "Within the normal swing"
		}
		unusualMeaning = fmt.Sprintf("Z-score %.2f; a new anomaly needs %g or more", zScore, cfg.ZScoreThreshold)
	}

	rows := []any{
		[]any{"Latest day's spend", cfg.money(anomaly.CurrentValue), "The most recent billed day checked"},
		[]any{"Normal daily spend", cfg.money(mean), normalMeaning},
		[]any{"Normal day-to-day swing", cfg.money(stddev),
			fmt.Sprintf("Standard deviation: a normal day typically landed within %s of %s", cfg.money(stddev), cfg.money(mean))},
		[]any{"Compared with normal", signedChange(absChange, pctChange, cfg), changeMeaning},
		[]any{"How unusual", unusual, unusualMeaning},
		[]any{"Cloud provider", cloudProvider, ""},
	}

	days := 0
	switch v := anomaly.OldValue["anomaly_days"].(type) {
	case float64:
		days = int(v)
	case int:
		days = v
	}
	endDate, _ := anomaly.OldValue["end_date"].(string)
	markedExpected, _ := anomaly.OldValue["marked_expected"].(bool)
	// A day counts while its spend is over this line; once enough days in a
	// row are at or under it, the anomaly closes.
	closeLine := cfg.money(mean + cfg.ResolutionStddevMultiplier*stddev)

	if days > 1 {
		totalImpact, _ := anomaly.OldValue["total_impact"].(float64)
		maxDailyImpact, _ := anomaly.OldValue["max_daily_impact"].(float64)
		daysMeaning := fmt.Sprintf("Days with spend over %s; it closes after %d days in a row at or under that",
			closeLine, cfg.ResolutionConsecutiveDays)
		totalLabel := "Extra spent so far"
		if endDate != "" {
			daysMeaning = "Days with spend over " + closeLine
			totalLabel = "Extra spent in total"
		}
		rows = append(rows,
			[]any{"Days above normal", fmt.Sprintf("%d (since %s)", days, startDate), daysMeaning},
			[]any{totalLabel, cfg.money(totalImpact), fmt.Sprintf("Spend above %s on those days, added up", cfg.money(mean))},
			[]any{"Highest extra in one day", cfg.money(maxDailyImpact), "The largest single day's spend above normal"},
		)
	}
	// A one-day anomaly can close too, by recovering or by being marked expected.
	if endDate != "" {
		closedMeaning := fmt.Sprintf("First of %d days in a row at or under %s", cfg.ResolutionConsecutiveDays, closeLine)
		if markedExpected {
			closedMeaning = "Marked expected"
		}
		rows = append(rows, []any{"Closed on", endDate, closedMeaning})
	}
	return rows
}

// times writes a multiple for a reader: whole above 10 ("90"), one decimal
// below it ("2.5").
func times(v float64) string {
	if v >= 10 {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.1f", v)
}

// spendBreakdownEvidence lists the contributors to the rise: each one's daily
// average since the anomaly began against before it. Comparing against a
// trailing 30-day average instead would hide a long anomaly, whose own days are
// in that average.
func spendBreakdownEvidence(anomaly *Anomaly, facts *spendFacts, cfg spendAnomalyConfig) map[string]any {
	if facts == nil || len(facts.Contributors) == 0 {
		return nil
	}
	tableName, title := "Top Contributors to Spend Change", "Service Breakdown"
	if anomaly.AnomalyType != MetricAnomolyTypeCloudSpendAccount {
		tableName, title = "Top Resources Contributing to Change", "Resource Breakdown"
	}
	tableRows := make([]any, 0, len(facts.Contributors))
	for _, c := range facts.Contributors {
		change := c.SinceDaily - c.BeforeDaily
		changeStr := "+" + cfg.money(change)
		if change < 0 {
			changeStr = "-" + cfg.money(-change)
		}
		isNew := ""
		if start, err := time.Parse("2006-01-02", facts.StartDate); err == nil && isNewAt(c.FirstSeen, start) || c.BeforeDaily == 0 {
			isNew = "NEW"
		}
		tableRows = append(tableRows, []any{c.Name, cfg.money(c.SinceDaily), cfg.money(c.BeforeDaily), changeStr, isNew})
	}
	return map[string]any{
		"type": "table",
		"data": map[string]any{
			"table_name": tableName,
			"headers":    []string{"Name", "Since start (daily)", "Before (daily)", "Change", "New?"},
			"rows":       tableRows,
		},
		"additional_info": map[string]any{
			"title": title,
		},
	}
}

func buildSpendTrendEvidence(dbms *database.DatabaseManager, anomaly *Anomaly, accountId string, cfg spendAnomalyConfig) map[string]any {
	var query string
	var args []any
	currentDate := cfg.currentDateSQL()

	if anomaly.AnomalyType == MetricAnomolyTypeCloudSpendAccount {
		query = fmt.Sprintf(`
			SELECT s.date::date AS spend_date, ROUND(SUM(s.amount)::numeric, 2) AS daily_amount
			FROM spends s
			WHERE s.cloud_account = $1
			  AND s.exclude_aggregate = false
			  AND s.date >= (%s - INTERVAL '%d days')
			  AND s.date < %s
			GROUP BY s.date::date
			ORDER BY s.date::date
		`, currentDate, cfg.BaselineDays, currentDate)
		args = []any{accountId}
	} else {
		query = fmt.Sprintf(`
			SELECT s.date::date AS spend_date, ROUND(SUM(s.amount)::numeric, 2) AS daily_amount
			FROM spends s
			INNER JOIN cloud_resourses cr ON s.cloud_resource_id = cr.id
			WHERE s.cloud_account = $1
			  AND cr.service_name = $2
			  AND s.exclude_aggregate = false
			  AND s.date >= (%s - INTERVAL '%d days')
			  AND s.date < %s
			GROUP BY s.date::date
			ORDER BY s.date::date
		`, currentDate, cfg.BaselineDays, currentDate)
		args = []any{accountId, anomaly.Name}
	}

	type trendRow struct {
		SpendDate   time.Time `db:"spend_date"`
		DailyAmount float64   `db:"daily_amount"`
	}

	var rows []trendRow
	err := dbms.Db.Select(&rows, query, args...)
	if err != nil {
		slog.Error("spend-anomaly: trend query failed", "error", err)
		return nil
	}

	if len(rows) == 0 {
		return nil
	}

	tableRows := make([]any, 0, len(rows))
	for _, r := range rows {
		tableRows = append(tableRows, []any{r.SpendDate.Format("2006-01-02"), cfg.money(r.DailyAmount)})
	}

	return map[string]any{
		"type": "table",
		"data": map[string]any{
			"table_name": "Daily Spend Trend",
			"headers":    []string{"Date", "Amount"},
			"rows":       tableRows,
		},
		"additional_info": map[string]any{
			"title": "Spend History",
		},
	}
}
