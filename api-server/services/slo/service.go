package slo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/event"
	"nudgebee/services/forecast"
	"nudgebee/services/internal/database"
	"nudgebee/services/observability"
	"nudgebee/services/relay"
	"nudgebee/services/security"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// mqPublish is common.MqPublish. A variable so tests can read what the package
// publishes without a broker.
var mqPublish = common.MqPublish

func Execute() error {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return err
	}
	// One run at a time across all pods (see executeLockKey).
	unlock, ok, err := tryExecuteLock(context.Background(), dbms.Db)
	if err != nil {
		return err
	}
	if !ok {
		slog.Warn("slo: previous run still in progress, skipping this one")
		return nil
	}
	defer unlock()
	var sloConfigs []string
	if err = dbms.Db.Select(&sloConfigs, `SELECT distinct s.cloud_account_id FROM public.slo_config s inner join agent a on s.cloud_account_id = a.cloud_account_id  where s.enabled = true and a.status = 'CONNECTED'`); err != nil {
		return err
	}
	// Two passes: every account's classic SLOs first, then the CPU SLO forecasts. A
	// forecast fetches three days of samples, so evaluating it in the same pass would
	// delay the next account's availability and latency SLOs behind it.
	for _, forecasts := range []bool{false, true} {
		for _, accountId := range sloConfigs {
			if err := executeAccountSLOs(accountId, forecasts); err != nil {
				slog.Error("slo: error running slo config", "error", err, "cloud account id", accountId, "forecasts", forecasts)
			}
		}
	}
	return nil
}

// ExecuteSLO evaluates every enabled SLO of one account, classic SLOs before forecasts.
func ExecuteSLO(accountId string) error {
	if accountId == "" {
		return fmt.Errorf("slo: ExecuteSLO called with empty accountId")
	}
	return errors.Join(executeAccountSLOs(accountId, false), executeAccountSLOs(accountId, true))
}

// configsOfPass picks the configs one pass evaluates: the forecast (CPU) SLOs, or the rest.
func configsOfPass(configs []DBSLOConfig, forecasts bool) []DBSLOConfig {
	out := make([]DBSLOConfig, 0, len(configs))
	for _, c := range configs {
		if isForecastConfig(c) == forecasts {
			out = append(out, c)
		}
	}
	return out
}

func executeAccountSLOs(accountId string, forecasts bool) error {
	if accountId == "" {
		return fmt.Errorf("slo: ExecuteSLO called with empty accountId")
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return err
	}

	sloConfigs := make([]DBSLOConfig, 0)
	if err = dbms.Db.Select(&sloConfigs, `SELECT id, "name", description, "window", goal, schedule, created_by, updated_by, "method",
			histogram_query, filter_good_query, filter_bad_query, threshold, created_at, updated_at,
			cloud_account_id, tenant_id, enabled, workload_name, workload_namespace, container
		FROM public.slo_config WHERE cloud_account_id=$1 AND enabled = true`, accountId); err != nil {
		return err
	}
	for _, config := range configsOfPass(sloConfigs, forecasts) {
		err := executeSLOConfig(config, accountId, dbms)
		if err != nil {
			slog.Error("slo: error running slo config", "error", err, "configId", config.Id, "accountId", accountId)
		}
	}
	return nil
}

func executeSLOConfig(config DBSLOConfig, accountId string, dbms *database.DatabaseManager) error {
	if isForecastConfig(config) {
		return executeForecastConfig(config, accountId, dbms)
	}
	reports, err := executeSlo(config, accountId)
	if err != nil {
		slog.Error("slo: error executing slo", "error", err, "configId", config.Id, "accountId", accountId)
		return err
	}

	var accountName string
	query := `SELECT ca.account_name FROM cloud_accounts ca WHERE id = $1`
	err = dbms.Db.Get(&accountName, query, accountId)
	if err != nil {
		slog.Error("slo: error in fetching cloud account name", "error", err)
		return err
	}

	// Batch all report INSERTs in a single transaction to avoid per-report
	// BEGIN/COMMIT round trips. Notifications are deferred until after commit.
	tx, err := dbms.BeginTx()
	if err != nil {
		slog.Error("slo: error starting transaction", "error", err, "configId", config.Id, "accountId", accountId)
		return err
	}
	defer database.LogRollback(tx)

	// Every measured column is refreshed on conflict. Updating only gap/status/
	// burn_rate left the counts and error-budget figures frozen at whatever the
	// first run of the hour saw, and slo_report_observation_v2 aggregates
	// exactly those columns.
	//
	// The WHERE guard keeps a NO_DATA re-run from erasing a measurement already
	// recorded for that hour: an invalid report carries zeroed counts and SLI,
	// so without it a single unmeasurable sample would blank the bucket. Only
	// matters once more than one run lands in an hour — harmless at the current
	// hourly cadence, load-bearing if SLO Execute ever moves to */5.
	query = `INSERT INTO slo_report (config_id, gap, error_budget_target, error_budget_measurement, error_budget_burn_rate,
			error_budget_burn_rate_threshold, error_budget_minutes, error_budget_remaining_minutes, error_minutes, error_budget_consumed_ratio,
			status, bad_events_count, good_events_count, events_count, sli_measurement, tenant_id, cloud_account_id, workload_name, workload_namespace, timestamp,
			severity, burn_rates)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)
			ON CONFLICT (tenant_id, cloud_account_id, config_id, workload_name, workload_namespace, timestamp)
			DO UPDATE SET gap = EXCLUDED.gap,
				status = EXCLUDED.status,
				error_budget_target = EXCLUDED.error_budget_target,
				error_budget_measurement = EXCLUDED.error_budget_measurement,
				error_budget_burn_rate = EXCLUDED.error_budget_burn_rate,
				error_budget_burn_rate_threshold = EXCLUDED.error_budget_burn_rate_threshold,
				error_budget_minutes = EXCLUDED.error_budget_minutes,
				error_budget_remaining_minutes = EXCLUDED.error_budget_remaining_minutes,
				error_minutes = EXCLUDED.error_minutes,
				error_budget_consumed_ratio = EXCLUDED.error_budget_consumed_ratio,
				bad_events_count = EXCLUDED.bad_events_count,
				good_events_count = EXCLUDED.good_events_count,
				events_count = EXCLUDED.events_count,
				sli_measurement = EXCLUDED.sli_measurement,
				severity = EXCLUDED.severity,
				burn_rates = EXCLUDED.burn_rates,
				updated_at = now()
			WHERE EXCLUDED.status <> 'NO_DATA' OR slo_report.status = 'NO_DATA'`

	alertingReports := make([]SLOReport, 0)
	for _, report := range reports {
		status := statusForReport(report)
		if status == SLOStatusFiring {
			alertingReports = append(alertingReports, report)
		}
		burnRates, mErr := marshalBurnRates(report.BurnRates)
		if mErr != nil {
			slog.Error("slo: error marshalling burn rates", "error", mErr, "configId", config.Id, "workload", report.Workload)
		}
		timestamp := timestampToPostgresFormat(report.EndTime)
		_, err = tx.Exec(query, config.Id, report.Gap, report.ErrorBudgetTarget, report.ErrorBudgetMeasurement, report.ErrorBudgetBurnRate, report.ErrorBudgetBurnRateThreshold,
			report.ErrorBudgetMinutes, report.ErrorBudgetRemainingMinutes, report.ErrorMinutes, report.ErrorBudgetConsumedRatio, status, report.BadEventsCount, report.GoodEventsCount, report.EventsCount,
			report.SLIMeasurement, config.TenantId, config.CloudAccountId, report.Workload, report.Namespace, timestamp, nullableSeverity(report), burnRates)
		if err != nil {
			return err
		}
	}

	if err = tx.Commit(); err != nil {
		slog.Error("slo: error committing transaction", "error", err, "configId", config.Id, "accountId", accountId)
		return err
	}

	for _, report := range alertingReports {
		if err := triggerNotification(config, report, accountName); err != nil {
			slog.Error("slo: error triggering notification", "error", err, "configId", config.Id, "accountId", accountId)
		}
	}
	// GenerateSLOEvent queries the latest FIRING report by config/workload — it
	// does not use per-report data, so call it once after all reports are committed.
	if len(alertingReports) > 0 {
		if err := GenerateSLOEvent(dbms, config, accountName); err != nil {
			slog.Error("slo: error generating event", "error", err, "configId", config.Id, "accountId", accountId)
		}
	} else {
		closeSLOEventIfRecovered(dbms, config, reports, accountName)
	}
	return nil
}

// FailedRequestStatusRe matches the statuses that count against an availability
// SLO, mirroring coroot's model.IsRequestStatusFailed: 5xx, the synthetic
// "failed" status the agent emits for requests that never got a response, and
// any non-OK gRPC code.
//
// Prometheus regexes are fully anchored, so `grpc:OK` is excluded by requiring
// the character after `grpc:O` to be something other than `K`.
const FailedRequestStatusRe = `5..|failed|grpc:[^O].*|grpc:O[^K].*`

// AvailabilityGoodQuery and AvailabilityBadQuery partition every inbound
// request into good and bad, so good+bad is the true total and the SLI works
// out to 1 - failed/total.
//
// Namespace and workload come from the SLO config, so they are written with %q:
// a Go-quoted string is a valid PromQL string literal with \ and " escaped.
//
// The previous pair matched `status=~"2.."` and `status=~"5.."`, which made the
// SLI 2xx/(2xx+5xx): 3xx and 4xx were counted in neither the numerator nor the
// denominator and vanished from the measurement entirely, and gRPC errors and
// the "failed" status were never counted as bad at all.
func AvailabilityGoodQuery(namespace, workload string) string {
	return fmt.Sprintf(`container_http_requests_total{destination_workload_namespace=%q, destination_workload_name=%q, status!~"%s"}`,
		namespace, workload, FailedRequestStatusRe)
}

func AvailabilityBadQuery(namespace, workload string) string {
	return fmt.Sprintf(`container_http_requests_total{destination_workload_namespace=%q, destination_workload_name=%q, status=~"%s"}`,
		namespace, workload, FailedRequestStatusRe)
}

// LatencyHistogramQuery drops the old `destination_workload_namespace!="external"`
// matcher, which was dead — the same label is already pinned to an exact
// namespace on the preceding matcher — and which made the latency and
// availability SLIs look like they measured different request populations.
func LatencyHistogramQuery(namespace, workload string) string {
	return fmt.Sprintf(`container_http_requests_duration_seconds_total_bucket{destination_workload_namespace=%q, destination_workload_name=%q}`,
		namespace, workload)
}

func timestampToPostgresFormat(timestamp float64) string {
	// Convert timestamp to a time.Time object
	t := time.Unix(int64(timestamp), int64((timestamp-float64(int64(timestamp)))*1e9))
	// Truncate to the containing hour. Rounding to the NEAREST hour stamped a
	// run at 10:31 into the 11:00 bucket, so a cron drifting across the
	// half-hour boundary wrote into the next hour and collided with it.
	//
	// UTC first: Truncate is a multiple of the duration since the zero time, so
	// on a host in a half-hour offset zone (IST) truncating a local-zone time
	// and then formatting it yields :30 buckets. The agent stamps end_time in
	// UTC, so the bucket is UTC too.
	bucket := t.UTC().Truncate(time.Hour)
	// Format to PostgreSQL datetime format
	postgresFormat := bucket.Format("2006-01-02 15:04:05")

	return postgresFormat
}

// statusForReport maps an agent report onto a slo_report.status.
//
// A report the agent marked invalid — no data, fewer than MIN_VALID_EVENTS, or
// an SLI outside [0,1] — is NO_DATA, never OK. An untrafficked workload is not
// a healthy one, and recording it as OK silently inflates the 30-day
// attainment aggregate that slo_report_observation_v2 feeds.
//
// Otherwise the multi-window burn-rate severity decides. Agents that predate
// burn_rates send only the single-window `alert` flag, so fall back to it —
// a cluster running an older agent keeps reporting rather than going dark.
func statusForReport(r SLOReport) string {
	if !r.Valid {
		return SLOStatusNoData
	}
	if len(r.BurnRates) > 0 {
		if r.Severity != "" && r.Severity != SeverityOK {
			return SLOStatusFiring
		}
		return SLOStatusOK
	}
	if r.Alert {
		return SLOStatusFiring
	}
	return SLOStatusOK
}

// firingBurnRate returns the burn rate that pushed the report into FIRING, so
// notifications can name the window that actually breached.
func firingBurnRate(r SLOReport) (BurnRate, bool) {
	for _, br := range r.BurnRates {
		if br.Severity != "" && br.Severity != SeverityOK {
			return br, true
		}
	}
	return BurnRate{}, false
}

func marshalBurnRates(rates []BurnRate) (any, error) {
	if len(rates) == 0 {
		return nil, nil
	}
	b, err := common.MarshalJson(rates)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

func nullableSeverity(r SLOReport) any {
	if r.Severity == "" {
		return nil
	}
	return r.Severity
}

func executeSlo(config DBSLOConfig, accountId string) ([]SLOReport, error) {
	sloConfig := SLOConfig{
		Name:            config.Name,
		Window:          config.Window,
		Goal:            config.Goal,
		Expression:      config.Expression,
		FilterGood:      config.FilterGood,
		FilterBad:       config.FilterBad,
		Method:          config.Method,
		ThresholdBucket: config.ThresholdBucket / 1000,
	}
	resp, err := relay.Execute(relay.RelayExecuteRequest{
		NoSinks: true,
		Cache:   false,
		Body: relay.ActionExecuteBody{
			ActionName: "slo_generator",
			AccountID:  accountId,
			ActionParams: map[string]any{
				"slo_config": sloConfig,
			},
		},
	})
	if err != nil {
		if strings.Contains(err.Error(), "agent not connected") {
			slog.Warn("slo: agent not connected, skipping slo task", "accountId", accountId)
			return nil, nil
		}
		slog.Error("slo: failed to execute slo task", "error", err, "accountId", accountId)
		return nil, err
	}
	if replyErr := sloAgentReplyError(resp); replyErr != nil {
		slog.Error("slo: failed to execute slo task", "error", replyErr, "accountId", accountId)
		return nil, fmt.Errorf("slo: failed to execute slo task for account %s: %w", accountId, replyErr)
	}
	if resp["data"] == nil {
		return nil, nil
	}
	dataMap, ok := resp["data"].(map[string]any)
	if !ok || dataMap["data"] == nil {
		return nil, nil
	}
	// Marshal the entire array once instead of per-item marshal+unmarshal.
	jsonData, err := common.MarshalJson(dataMap["data"])
	if err != nil {
		return nil, fmt.Errorf("slo: failed to marshal relay reports: %w", err)
	}
	var reports []SLOReport
	if err := common.UnmarshalJson(jsonData, &reports); err != nil {
		return nil, fmt.Errorf("slo: failed to unmarshal relay reports: %w", err)
	}
	return reports, nil
}

// sloAgentReplyError returns the failure an agent reported, or nil. The Go
// k8s-agent answers a failed action with {"status_code": 5xx, "data": {"error":
// "..."}} and a failed SLO run with {"data": {"success": false, "msg": "..."}}.
// JSON numbers decode as float64, so the old `resp["status_code"] == 500` never
// matched, and every agent failure was stored as "no reports" (#39800).
func sloAgentReplyError(resp map[string]any) error {
	data, _ := resp["data"].(map[string]any)
	code, hasCode := resp["status_code"].(float64)
	if msg, _ := data["error"].(string); msg != "" {
		if hasCode {
			return fmt.Errorf("agent returned an error (status %d): %s", int(code), msg)
		}
		return fmt.Errorf("agent returned an error: %s", msg)
	}
	if ok, isBool := data["success"].(bool); isBool && !ok {
		msg, _ := data["msg"].(string)
		if msg == "" {
			msg = "no reason given"
		}
		return fmt.Errorf("agent could not run the SLO: %s", msg)
	}
	if hasCode && code >= 400 {
		return fmt.Errorf("agent returned status %d", int(code))
	}
	return nil
}

func CreateOrUpdateSLOConfig(context *security.RequestContext, sloConfigRequest SLORequest) (map[string]bool, error) {
	data := make(map[string]bool)
	if context.GetSecurityContext().GetUserId() == "" || context.GetSecurityContext().GetTenantId() == "" {
		return data, fmt.Errorf("unauthorized")
	}

	if !context.GetSecurityContext().CanAccessAccount(sloConfigRequest.AccountId, security.SecurityAccessTypeCreate) {
		return data, fmt.Errorf("unauthorized")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return data, err
	}
	context.GetLogger().Info("CreateSLOConfig", "data", sloConfigRequest)
	if err := checkOneSubjectKind(sloConfigRequest.Config); err != nil {
		return data, err
	}
	for _, config := range sloConfigRequest.Config {
		filterGoodQuery := ""
		filterBadQuery := ""
		method := ""
		histogramQuery := ""
		window := 60 * 60
		var container *string
		previousContainer := ""
		if strings.ToLower(config.Name) == "latency" {
			histogramQuery = LatencyHistogramQuery(sloConfigRequest.Namespace, sloConfigRequest.WorkloadName)
			method = "distribution_cut"
		} else if strings.ToLower(config.Name) == "availability" {
			filterGoodQuery = AvailabilityGoodQuery(sloConfigRequest.Namespace, sloConfigRequest.WorkloadName)
			filterBadQuery = AvailabilityBadQuery(sloConfigRequest.Namespace, sloConfigRequest.WorkloadName)
			method = "good_bad_ratio"
		} else if isForecastType(config.Name) {
			if err := validateForecastConfig(context, sloConfigRequest, config); err != nil {
				return data, err
			}
			// goal and window are written explicitly: DBSLOConfig scans them into
			// non-nullable fields, and one NULL row would fail ExecuteSLO for every
			// SLO on the account. The threshold is a percent.
			config.Name = strings.ToLower(config.Name)
			config.Goal = 0
			method = forecastMethod
			if isContainerScoped(config.Name) {
				// Read before the upsert overwrites it: a changed container leaves the
				// old one's alerts with no evaluator (closed below; the hourly run also
				// repairs any it misses).
				previousContainer = storedContainer(dbms, context.GetSecurityContext().GetTenantId(), sloConfigRequest, config.Name)
				// A request that names no container (a disable sent without it) keeps the
				// stored one, so the close below still finds that container's alerts.
				c := strings.TrimSpace(config.Container)
				if c == "" {
					c = previousContainer
				}
				container = &c
			}
		} else {
			return data, fmt.Errorf("invalid config provided %s", config.Name)
		}
		query := `INSERT INTO slo_config ("name", schedule, description, created_by, updated_by, filter_good_query, filter_bad_query, threshold, "method", histogram_query, cloud_account_id, tenant_id, "window", workload_name, workload_namespace, enabled, goal, container) 
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18) 
			ON CONFLICT (tenant_id, cloud_account_id, workload_name, workload_namespace, name)
			DO UPDATE SET threshold = EXCLUDED.threshold,
				goal = EXCLUDED.goal,
				enabled = EXCLUDED.enabled,
				container = EXCLUDED.container,
				updated_by = EXCLUDED.updated_by,
				updated_at = now()`
		_, err = dbms.Db.Exec(query, config.Name, "", "", context.GetSecurityContext().GetUserId(), context.GetSecurityContext().GetUserId(), filterGoodQuery, filterBadQuery, config.Threshold, method, histogramQuery, sloConfigRequest.AccountId, context.GetSecurityContext().GetTenantId(), window, sloConfigRequest.WorkloadName, sloConfigRequest.Namespace, config.Enabled, config.Goal, container)
		if err != nil {
			return data, err
		}
		if previousContainer != "" && container != nil && previousContainer != *container {
			closeForecastEvents(context.GetSecurityContext().GetTenantId(), sloConfigRequest.AccountId, config.Name, sloConfigRequest.WorkloadName, sloConfigRequest.Namespace, previousContainer)
		}
		if !config.Enabled {
			// A disabled config never evaluates again, so it never has another
			// chance to close its own event — same failure class as delete (see
			// DeleteSLOConfig).
			if isForecastType(config.Name) {
				closeForecastEvents(context.GetSecurityContext().GetTenantId(), sloConfigRequest.AccountId, config.Name, sloConfigRequest.WorkloadName, sloConfigRequest.Namespace, common.StrVal(container))
			} else {
				fingerprint := sloFingerprint(sloConfigRequest.AccountId, config.Name, sloConfigRequest.WorkloadName, sloConfigRequest.Namespace)
				closeSLOEventByFingerprint(dbms, context.GetSecurityContext().GetTenantId(), sloConfigRequest.AccountId, fingerprint)
			}
		}
		data["success"] = true
	}
	return data, nil
}

// DeleteSLOConfig removes a workload's SLO configs and the reports they own.
//
// There was no delete path at all: the only write action was an upsert, so a
// config created by mistake stayed and kept evaluating forever.
func DeleteSLOConfig(context *security.RequestContext, request SLODeleteRequest) (map[string]bool, error) {
	data := make(map[string]bool)
	sc := context.GetSecurityContext()
	if sc.GetUserId() == "" || sc.GetTenantId() == "" {
		return data, fmt.Errorf("unauthorized")
	}
	if !context.GetSecurityContext().CanAccessAccount(request.AccountId, security.SecurityAccessTypeDelete) {
		return data, fmt.Errorf("unauthorized")
	}
	if request.WorkloadName == "" || request.Namespace == "" {
		return data, fmt.Errorf("workload_name and namespace are required")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return data, err
	}

	tx, err := dbms.BeginTx()
	if err != nil {
		return data, err
	}
	defer database.LogRollback(tx)

	args := []any{sc.GetTenantId(), request.AccountId, request.WorkloadName, request.Namespace}
	nameFilter := ""
	if request.Name != "" {
		nameFilter = ` AND lower("name") = lower($5)`
		args = append(args, request.Name)
	} else {
		// A workload's delete leaves a same-named claim's SLOs alone: those are removed
		// by name, from the claim.
		nameFilter = ` AND NOT (lower("name") = ANY($5))`
		args = append(args, pq.Array(forecast.PVCScopedNames()))
	}

	// Read the config names being removed before they're deleted, so their
	// events can be closed afterward — a deleted config never runs again, so
	// without this a still-open SLOViolation event it owns has no evaluator
	// left to ever resolve it (same failure class this whole change fixes).
	var deletedConfigs []struct {
		Name      string  `db:"name"`
		Container *string `db:"container"`
	}
	if err = tx.Select(&deletedConfigs, fmt.Sprintf(`SELECT "name", container FROM slo_config
		WHERE tenant_id=$1 AND cloud_account_id=$2 AND workload_name=$3 AND workload_namespace=$4%s`, nameFilter), args...); err != nil {
		return data, err
	}

	// slo_report.config_id is ON DELETE restrict, so the reports have to go
	// first or the config delete is rejected.
	selectIds := fmt.Sprintf(`SELECT id FROM slo_config
		WHERE tenant_id=$1 AND cloud_account_id=$2 AND workload_name=$3 AND workload_namespace=$4%s`, nameFilter)
	if _, err = tx.Exec(fmt.Sprintf(`DELETE FROM slo_report WHERE config_id IN (%s)`, selectIds), args...); err != nil {
		return data, err
	}
	res, err := tx.Exec(fmt.Sprintf(`DELETE FROM slo_config
		WHERE tenant_id=$1 AND cloud_account_id=$2 AND workload_name=$3 AND workload_namespace=$4%s`, nameFilter), args...)
	if err != nil {
		return data, err
	}
	if err = tx.Commit(); err != nil {
		return data, err
	}

	for _, cfg := range deletedConfigs {
		name := cfg.Name
		if isForecastType(name) {
			closeForecastEvents(sc.GetTenantId(), request.AccountId, name, request.WorkloadName, request.Namespace, common.StrVal(cfg.Container))
			continue
		}
		fingerprint := sloFingerprint(request.AccountId, name, request.WorkloadName, request.Namespace)
		closeSLOEventByFingerprint(dbms, sc.GetTenantId(), request.AccountId, fingerprint)
	}

	deleted, err := res.RowsAffected()
	if err != nil {
		// The delete already committed; report success rather than failing on a
		// driver that cannot count rows.
		context.GetLogger().Warn("slo: could not read rows affected for delete", "error", err)
		data["success"] = true
		return data, nil
	}
	data["success"] = deleted > 0
	return data, nil
}

func GetSLOConfig(context *security.RequestContext, sloListRequest SLOListRequest) ([]SLOResponse, error) {
	if context.GetSecurityContext().GetUserId() == "" || context.GetSecurityContext().GetTenantId() == "" {
		return nil, fmt.Errorf("unauthorized")
	}

	if !context.GetSecurityContext().CanAccessAccount(sloListRequest.AccountId, security.SecurityAccessTypeRead) {
		return nil, fmt.Errorf("unauthorized")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, err
	}

	whereClause, args, err := configListFiltersToWhereClause(context.GetSecurityContext().GetTenantId(), sloListRequest)
	if err != nil {
		return nil, err
	}

	query := fmt.Sprintf(`SELECT id, "name", description, schedule, created_by, updated_by, filter_good_query, filter_bad_query, threshold, created_at, updated_at, "method", histogram_query, cloud_account_id, tenant_id, "window", workload_name, workload_namespace, goal, enabled, last_forecast, container FROM public.slo_config where %s`, whereClause)
	// Use sqlx.In to handle slice arguments and prevent SQL injection
	query, args, err = sqlx.In(query, args...)
	if err != nil {
		return nil, err
	}
	query = dbms.Db.Rebind(query)

	sloConfigs := make([]DBSLOConfig, 0)
	if err = dbms.Db.Select(&sloConfigs, query, args...); err != nil {
		return nil, err
	}

	sloResponseMap := make(map[string]SLOResponse)
	for _, config := range sloConfigs {
		configKey := fmt.Sprintf("%s-%s-%s", config.Name, config.WorkloadName, config.Namespace)
		if response, ok := sloResponseMap[configKey]; ok {
			configResponse := SLOConfigResponse{Id: config.Id, Name: config.Name, Goal: config.Goal, Threshold: config.ThresholdBucket, Enabled: config.Enabled, LastForecast: lastForecastJSON(config.LastForecast), Container: common.StrVal(config.Container)}
			response.Config = append(response.Config, configResponse)
			sloResponseMap[configKey] = response
		} else {
			response := SLOResponse{Id: config.Id, SubjectKind: subjectKindOf(config.Name), AccountId: config.CloudAccountId, WorkloadName: config.WorkloadName, Namespace: config.Namespace, Config: make([]SLOConfigResponse, 0)}
			configResponse := SLOConfigResponse{Id: config.Id, Name: config.Name, Goal: config.Goal, Threshold: config.ThresholdBucket, Enabled: config.Enabled, LastForecast: lastForecastJSON(config.LastForecast), Container: common.StrVal(config.Container)}
			response.Config = append(response.Config, configResponse)
			sloResponseMap[configKey] = response
		}
	}
	values := make([]SLOResponse, 0, len(sloResponseMap))
	for _, v := range sloResponseMap {
		values = append(values, v)
	}
	return values, nil
}

func configListFiltersToWhereClause(tenantId string, filters SLOListRequest) (string, []interface{}, error) {
	conditions := make([]string, 0)
	args := make([]interface{}, 0)

	conditions = append(conditions, "tenant_id = ?")
	args = append(args, tenantId)

	if filters.AccountId != "" {
		conditions = append(conditions, "cloud_account_id = ?")
		args = append(args, filters.AccountId)
	}
	if len(filters.Namespace) > 0 {
		conditions = append(conditions, "workload_namespace in (?)")
		args = append(args, filters.Namespace)
	}
	if len(filters.WorkloadName) > 0 {
		conditions = append(conditions, "workload_name in (?)")
		args = append(args, filters.WorkloadName)
	}
	switch filters.Scope {
	case "", ScopeWorkload:
		conditions = append(conditions, `lower("name") not in (?)`)
		args = append(args, forecast.PVCScopedNames())
	case ScopePVC:
		conditions = append(conditions, `lower("name") in (?)`)
		args = append(args, forecast.PVCScopedNames())
	case ScopeAll:
	default:
		return "", nil, fmt.Errorf("invalid scope %q; one of %s, %s, %s", filters.Scope, ScopeWorkload, ScopePVC, ScopeAll)
	}
	return strings.Join(conditions, " AND "), args, nil
}

func triggerNotification(sloConfig DBSLOConfig, sloReport SLOReport, accountName string) (err error) {
	slog.Info(fmt.Sprintf("Publishing slo notification - %s", sloConfig.Id))
	//gather previous slo report data and find out failing since
	previousReport, err := getPreviousSLOReport(sloConfig.Id, sloReport.Workload, sloReport.Namespace)
	if err != nil {
		slog.Error("slo: error getting previous slo report", "error", err)
		return err
	}

	failingSince := timestampToPostgresFormat(sloReport.EndTime)
	if previousReport.Id != "" {
		failingSince = previousReport.Timestamp.Format("2006-01-02 15:04:05")
	}

	currentGap := fmt.Sprintf("%.2f", sloReport.Gap)
	// Prefer the window that actually breached over the legacy single-window
	// figure, so the alert says which burn-rate rule fired. The fallbacks are
	// the figures the legacy path actually judged against — not zero, which
	// would render as a threshold nobody could breach.
	burnRate := math.Round(sloReport.ErrorBudgetBurnRate)
	burnRateWindow := sloConfig.Window
	burnRateThreshold := sloReport.ErrorBudgetBurnRateThreshold
	if br, ok := firingBurnRate(sloReport); ok {
		burnRate = math.Round(br.LongWindowBurnRate)
		burnRateWindow = br.LongWindow
		burnRateThreshold = br.Threshold
	}
	// finding_id is the SLO event's finding id (see GenerateSLOEvent). The digest
	// keeps one line per finding, so an hourly repeat and the resolve that follows
	// it (triggerResolvedNotification) show as one SLO.
	message := map[string]any{
		"kind":      "notification",
		"source":    "slo",
		"type":      "slo_alert",
		"tenant_id": sloConfig.TenantId,

		"parameters": map[string]any{
			"account_id":             sloConfig.CloudAccountId,
			"namespace":              sloReport.Namespace,
			"workload":               sloReport.Workload,
			"slo_name":               sloConfig.Name,
			"slo_type":               sloConfig.Name,
			"status":                 "FIRING",
			"finding_id":             sloFingerprint(sloConfig.CloudAccountId, sloConfig.Name, sloConfig.WorkloadName, sloConfig.Namespace),
			"slo_target":             sloConfig.Goal,
			"current_value":          currentGap,
			"firing_since":           failingSince,
			"burn_rate":              burnRate,
			"burn_rate_window":       burnRateWindow,
			"burn_rate_threshold":    burnRateThreshold,
			"error_budget_remaining": math.Round(sloReport.ErrorBudgetRemainingMinutes),
			"account_name":           accountName,
			"threshold":              sloConfig.ThresholdBucket,
			"bad_event_count":        sloReport.BadEventsCount,
			"good_event_count":       sloReport.GoodEventsCount,
		},
	}

	//log the message in json format
	messageJson, err := common.MarshalJson(message)
	if err != nil {
		slog.Error("slo: error marshalling message", "error", err)
		return err
	}
	slog.Info(fmt.Sprintf("SLO Notification - %s", string(messageJson)))

	err = mqPublish(config.Config.RabbitMqNotificationsExchange, config.Config.RabbitMqNotificationsQueue, message,
		common.MqPublishWithPersistentDelivery())
	if err != nil {
		slog.Error("slo: error publishing message to queue", "error", err)
		return err
	}

	return nil
}

// triggerResolvedNotification queues a recovered SLO for the SLO digest: the item
// triggerNotification publishes while the SLO is firing, as RESOLVED and under
// the same finding_id, so notifications-server lists it once, under "Resolved".
//
// It carries every field that digest's model requires, not only the ones a
// resolved line shows: one item failing validation fails the whole channel's
// digest, and a notifications-server that predates the Resolved section renders
// the item as a firing line. firing_since is one of those; nothing here knows
// when the breach began, so it is this report's hour, triggerNotification's own
// fallback. ends_at is the recovery.
func triggerResolvedNotification(sloConfig DBSLOConfig, sloReport SLOReport, accountName string, fingerprint string) error {
	slog.Info("slo: publishing resolved slo notification", "configId", sloConfig.Id, "finding_id", fingerprint)
	message := map[string]any{
		"kind":      "notification",
		"source":    "slo",
		"type":      "slo_alert",
		"tenant_id": sloConfig.TenantId,

		"parameters": map[string]any{
			"account_id":       sloConfig.CloudAccountId,
			"namespace":        sloConfig.Namespace,
			"workload":         sloConfig.WorkloadName,
			"slo_name":         sloConfig.Name,
			"slo_type":         sloConfig.Name,
			"status":           "RESOLVED",
			"finding_id":       fingerprint,
			"slo_target":       sloConfig.Goal,
			"current_value":    fmt.Sprintf("%.2f", sloReport.Gap),
			"firing_since":     timestampToPostgresFormat(sloReport.EndTime),
			"ends_at":          time.Now().UTC().Format(time.RFC3339),
			"account_name":     accountName,
			"threshold":        sloConfig.ThresholdBucket,
			"bad_event_count":  sloReport.BadEventsCount,
			"good_event_count": sloReport.GoodEventsCount,
		},
	}
	// Retried in the background: a firing item is published again every run, but
	// a recovery is published once, and later runs find no row left to close.
	return mqPublish(config.Config.RabbitMqNotificationsExchange, config.Config.RabbitMqNotificationsQueue, message,
		common.MqPublishWithPersistentDelivery(), common.MqPublishWithBackgroundRetry())
}

func getPreviousSLOReport(configId string, workload string, namespace string) (DBSLOReport, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		slog.Error("slo: error getting database manager", "error", err)
		return DBSLOReport{}, err
	}

	report := DBSLOReport{}
	if err := dbms.Db.QueryRowx(`SELECT id, config_id, gap, error_budget_target, error_budget_measurement, error_budget_burn_rate,
			error_budget_burn_rate_threshold, error_budget_minutes, error_budget_remaining_minutes,
			error_minutes, error_budget_consumed_ratio, status, bad_events_count, good_events_count,
			events_count, sli_measurement, tenant_id, cloud_account_id, workload_name,
			workload_namespace, severity, burn_rates, timestamp, created_at, updated_at
		FROM slo_report
		WHERE config_id=$1 AND workload_name=$2 AND workload_namespace=$3 AND status='FIRING'
		ORDER BY timestamp DESC LIMIT 1`, configId, workload, namespace).StructScan(&report); err != nil && !errors.Is(err, sql.ErrNoRows) {
		slog.Error("slo: error in fetching previous slo report", "error", err)
		return DBSLOReport{}, err
	}

	// find out if there was any non firing status after firing status if yes then return none else return report
	if report.Id != "" {
		count := 0
		if err := dbms.Db.QueryRowx(`SELECT count(*) FROM slo_report where config_id=$1 and workload_name=$2 and workload_namespace=$3 and status!='FIRING' and timestamp > $4`, configId, workload, namespace, timestampToPostgresFormat(float64(report.Timestamp.Unix()))).Scan(&count); err != nil && !errors.Is(err, sql.ErrNoRows) {
			slog.Error("slo: error in fetching previous slo report", "error", err)
			return DBSLOReport{}, err
		}
		if count > 0 {
			return DBSLOReport{}, nil
		}
		return report, nil
	}
	return DBSLOReport{}, nil
}

func GenerateSLOEvent(dbms *database.DatabaseManager, sloConfig DBSLOConfig, accountName string) error {
	slo := DBSLOReport{}
	if err := dbms.Db.QueryRowx(`SELECT id, config_id, gap, error_budget_target, error_budget_measurement, error_budget_burn_rate,
			error_budget_burn_rate_threshold, error_budget_minutes, error_budget_remaining_minutes,
			error_minutes, error_budget_consumed_ratio, status, bad_events_count, good_events_count,
			events_count, sli_measurement, tenant_id, cloud_account_id, workload_name,
			workload_namespace, severity, burn_rates, timestamp, created_at, updated_at
		FROM slo_report
		WHERE config_id=$1 AND workload_name=$2 AND workload_namespace=$3 AND status='FIRING'
		ORDER BY timestamp DESC LIMIT 1`, sloConfig.Id, sloConfig.WorkloadName, sloConfig.Namespace).StructScan(&slo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			slog.Info("No SLO report found for config", "sloConfigId", sloConfig.Id, "accountName", accountName)
			return nil
		}
		slog.Error("slo: error in fetching previous slo report", "error", err)
		return err
	}
	// Resolved once: the event's subject type and the workload metrics below both
	// need the real kind.
	subjectType := resolveSubjectType(dbms, sloConfig)
	evidences, err := collectEvidences(slo, sloConfig, subjectType)
	if err != nil {
		slog.Error("slo: error collecting evidences", "error", err)
		evidences = []any{}
	}
	// FindingId is the dedup fingerprint, not slo.Id (the latest slo_report row,
	// a new id every hourly bucket) — otherwise InsertEvent's ON CONFLICT(tenant,
	// cloud_account_id, finding_id) upsert never matches a prior cycle's row,
	// and every cycle inserts a brand-new FIRING event instead of refreshing the
	// existing one. See closeSLOEventIfRecovered for the corresponding close.
	fingerprint := sloFingerprint(slo.CloudAccountId, sloConfig.Name, slo.WorkloadName, slo.WorkloadNamespace)
	eventObj := event.Event{
		AccountId:        slo.CloudAccountId,
		Tenant:           slo.TenantId,
		Source:           "slo",
		Title:            fmt.Sprintf("%s SLO violation for %s in namespace %s", sloConfig.Name, slo.WorkloadName, slo.WorkloadNamespace),
		Failure:          "true",
		FindingType:      "SLO",
		Category:         "SLO",
		Priority:         "HIGH",
		SubjectName:      slo.WorkloadName,
		SubjectNamespace: slo.WorkloadNamespace,
		Evidences:        evidences,
		FindingId:        fingerprint,
		AggregationKey:   "SLOViolation",
		Description:      fmt.Sprintf("%s SLO violation for %s in namespace %s", sloConfig.Name, slo.WorkloadName, slo.WorkloadNamespace),
		SubjectType:      subjectType,
		SubjectNode:      "",
		Status:           "FIRING",
		StartsAt:         slo.Timestamp,
		Fingerprint:      fingerprint,
		Cluster:          accountName,
	}
	_, err = event.InsertEvent(eventObj, "", event.ScheduledDetection())
	if err != nil {
		slog.Error("slo: error inserting event", "error", err)
		return err
	}
	return err
}

// sloFingerprint is the single source of truth for an SLO violation's dedup/
// close identity — the same instance (account, SLO config name, workload,
// namespace) always produces the same string, across every hourly cycle,
// which is what lets InsertEvent's ON CONFLICT(tenant, cloud_account_id,
// finding_id) upsert collapse repeat violations into one row instead of
// inserting a new row every cycle.
//
// Uses "|" as the field separator, not "-": account is a UUID and workload/
// namespace are Kubernetes DNS-1123 labels, both of which routinely contain
// "-" themselves. Joining with "-" is ambiguous — workload="api",
// namespace="prod-payments" and workload="api-prod", namespace="payments"
// both serialize to the identical string for the same account+config name —
// so two unrelated workloads could silently share one event and incorrectly
// close each other's violations. "|" cannot appear in a UUID, an SLO config
// name ("latency"/"availability"), or a DNS-1123 label, so it can't collide.
func sloFingerprint(accountId, configName, workloadName, namespace string) string {
	return fmt.Sprintf("slo|%s|%s|%s|%s", accountId, configName, workloadName, namespace)
}

// closeSLOEventIfRecovered auto-resolves sloConfig's open SLOViolation event
// once the workload reports a real recovery this cycle.
//
// Unlike anomaly detection, SLO evaluation is synchronous (executeSlo returns
// reports in the same call), so there's a reliable per-cycle signal — no
// staleness buffer needed. But it must close only on an EXPLICIT SLOStatusOK
// report, not merely "no FIRING report found": executeSlo returns an empty/nil
// report set on relay or agent-connectivity failures ("agent not connected"),
// which looks identical to "no violation" from here but isn't a real recovery
// signal — closing on that would false-resolve a violation that's still
// ongoing during a connectivity blip.
//
// The recovery is also announced in the SLO digest (FeatureSLOResolvedDigestEnabled),
// from here and nowhere else: the other callers of closeSLOEventByFingerprint
// close the event of an SLO that was disabled or deleted, which did not recover.
// And only when the close changed a FIRING row — a healthy SLO reports OK on
// every run, and all but the first of those runs find nothing to close.
func closeSLOEventIfRecovered(dbms *database.DatabaseManager, sloConfig DBSLOConfig, reports []SLOReport, accountName string) {
	var recovered *SLOReport
	for i := range reports {
		if statusForReport(reports[i]) == SLOStatusOK {
			recovered = &reports[i]
			break
		}
	}
	if recovered == nil {
		return
	}

	fingerprint := sloFingerprint(sloConfig.CloudAccountId, sloConfig.Name, sloConfig.WorkloadName, sloConfig.Namespace)
	if !closeSLOEventByFingerprint(dbms, sloConfig.TenantId, sloConfig.CloudAccountId, fingerprint) {
		return
	}
	if config.Config.FeatureSLOResolvedDigestEnabled {
		if err := triggerResolvedNotification(sloConfig, *recovered, accountName, fingerprint); err != nil {
			slog.Error("slo: error triggering resolved notification", "error", err, "configId", sloConfig.Id, "accountId", sloConfig.CloudAccountId)
		}
	}
}

// closeSLOEventByFingerprint resolves the FIRING SLOViolation event matching
// fingerprint, if any, and delivers the resolved notification the same way
// webhook-driven resolves do (integrations/core/integration_webhook.go
// resolveEvent). A no-op when nothing is open for this fingerprint. Reports
// whether it closed an event.
func closeSLOEventByFingerprint(dbms *database.DatabaseManager, tenantId, accountId, fingerprint string) bool {
	var id string
	err := dbms.Db.QueryRowx(
		// events.ends_at is `timestamp` with no timezone (see V175); binding an
		// explicit UTC value here — rather than the SQL now(), which would cast
		// through the session's timezone setting — keeps it consistent with
		// every other write in this codebase, which timestamps in Go as UTC.
		`UPDATE events SET status = 'RESOLVED', ends_at = $4
		 WHERE tenant = $1 AND cloud_account_id = $2 AND finding_id = $3 AND status = 'FIRING'
		 RETURNING id`,
		tenantId, accountId, fingerprint, time.Now().UTC(),
	).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false
		}
		slog.Error("slo: failed to close recovered slo event", "error", err, "fingerprint", fingerprint)
		return false
	}

	_ = mqPublish(
		config.Config.RabbitMqEventPostProcessExchange,
		config.Config.RabbitMqEventPostProcessQueue,
		map[string]any{"event_id": id, "notify_resolved": true},
		common.MqPublishWithExpiration(1*time.Hour),
		common.MqPublishWithBackgroundRetry(),
	)
	return true
}

// resolveSubjectType returns the workload's real kind, lower-cased to match the
// subject_type convention used elsewhere ("deployment", "statefulset", …).
//
// SLO events hardcoded "deployment", which mislabelled every StatefulSet,
// DaemonSet and Rollout and broke drilldown and correlation by subject type.
// Falls back to the old value when the workload cannot be resolved, so an event
// is still emitted rather than dropped.
func resolveSubjectType(dbms *database.DatabaseManager, sloConfig DBSLOConfig) string {
	const fallback = "deployment"
	var kind string
	err := dbms.Db.Get(&kind, `SELECT kind FROM k8s_workloads
		WHERE tenant_id=$1 AND cloud_account_id=$2 AND "name"=$3 AND namespace=$4
		ORDER BY is_active DESC LIMIT 1`,
		sloConfig.TenantId, sloConfig.CloudAccountId, sloConfig.WorkloadName, sloConfig.Namespace)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Error("slo: error resolving workload kind", "error", err,
				"workload", sloConfig.WorkloadName, "namespace", sloConfig.Namespace)
		}
		return fallback
	}
	if kind == "" {
		return fallback
	}
	return strings.ToLower(kind)
}

func collectEvidences(slo DBSLOReport, sloConfig DBSLOConfig, workloadKind string) ([]any, error) {
	// 1 hour back time in utc
	startTime := time.Now().UTC().Add(-time.Hour)
	endTime := time.Now().UTC()
	evidences := []any{}

	logStep := func(step string, tStart time.Time) {
		slog.Info("Step completed", "step", step, "duration", time.Since(tStart).String())
	}
	// Step 1: Add SLO report/config as evidence
	t0 := time.Now()
	sloMap, err := common.MarshalStructToMap(slo)
	if err != nil {
		return nil, fmt.Errorf("slo: convert SLOReport to map: %w", err)
	}
	sloConfigMap, err := common.MarshalStructToMap(sloConfig)
	if err != nil {
		return nil, fmt.Errorf("slo: convert SLOConfig to map: %w", err)
	}
	evidences = append(evidences, map[string]any{
		"name":      "SLO",
		"SLOReport": sloMap,
		"SLOConfig": sloConfigMap,
	})
	logStep("add SLO report/config evidence", t0)

	// Step 2: Collect workload metrics (memory, cpu, latency, cpu_throttling)
	// through the metrics layer, so the account's default metrics provider answers.
	metricsCtx := security.NewRequestContextForTenantAdmin(sloConfig.TenantId, slog.Default(), nil, nil)
	for _, metricName := range []string{"memory", "cpu", "latency", "cpu_throttling"} {
		t := time.Now()
		title := fmt.Sprintf("%s Metric", strings.ToTitle(strings.ReplaceAll(metricName, "_", " ")))
		res, err := observability.WorkloadMetricEvidence(metricsCtx, sloConfig.CloudAccountId, sloConfig.WorkloadName, sloConfig.Namespace, workloadKind, metricName, title, startTime, endTime)
		if err != nil {
			slog.Error("slo: error getting workload ", "error", err, "metric", metricName, "workload", sloConfig.WorkloadName, "namespace", sloConfig.Namespace)
			continue
		}
		evidences = append(evidences, res)
		logStep(fmt.Sprintf("collect workload %s", metricName), t)
	}

	// Step 3: Collect workload traces
	t1 := time.Now()
	traceParams := map[string]any{
		"destination_workload_name":      sloConfig.WorkloadName,
		"destination_workload_namespace": sloConfig.Namespace,
		"duration_minutes":               sloConfig.Window / 60 * 2,
	}
	switch sloConfig.Name {
	case "latency":
		traceParams["order_by"] = "Duration desc"
	case "availability":
		traceParams["status_code"] = []string{"STATUS_CODE_ERROR"}
	}
	evTrace, err := relay.PodActionExecutor(
		sloConfig.CloudAccountId,
		sloConfig.WorkloadName,
		sloConfig.Namespace,
		relay.WorkloadTracesEnricherActionName,
		traceParams,
	)
	if err != nil {
		slog.Error("slo: error getting workload traces", "error", err)
	} else {
		resTrace, err := relay.FormatEvidenceResponseFromAgent("Workload Traces", evTrace)
		if err != nil {
			slog.Error("slo: error formatting workload trace evidence", "error", err)
		} else {
			insight, err := CheckTracesEvidence(resTrace, sloConfig)
			if err != nil {
				slog.Error("slo: error checking traces evidence", "error", err)
			} else if len(insight) > 0 {
				resTrace["insight"] = insight
			}
			evidences = append(evidences, resTrace)
			logStep("collect workload traces & latency insight", t1)
		}
	}

	// Step 4: Check neighboring workload health via service‐map
	t2 := time.Now()
	healthParams := map[string]interface{}{
		"workload_filter": map[string]string{
			"workload_name":      sloConfig.WorkloadName,
			"workload_namespace": sloConfig.Namespace,
		},
		"r_start_time": startTime.Format("2006-01-02T15:04:05.000000Z"),
		"r_end_time":   endTime.Format("2006-01-02T15:04:05.000000Z"),
	}
	evHealth, err := relay.PodActionExecutor(
		sloConfig.CloudAccountId,
		sloConfig.WorkloadName,
		sloConfig.Namespace,
		relay.ServiceMapActionName,
		healthParams,
	)
	if err != nil {
		slog.Error("slo: error getting neighboring workload health", "error", err)
	} else {
		resHealth, err := relay.FormatEvidenceResponseFromAgent("Service Map", evHealth)
		if err != nil {
			slog.Error("slo: error formatting health evidence", "error", err)
		} else {
			insight, err := common.CheckNeighboringWorkloadHealth(resHealth, map[string]string{
				"WorkloadName": sloConfig.WorkloadName,
				"Namespace":    sloConfig.Namespace,
			})
			if err != nil {
				slog.Error("slo: error checking neighboring workload health", "error", err)
			} else if len(insight) > 0 {
				resHealth["insight"] = insight
			}
			// enrich result with context
			resHealth["type"] = relay.ServiceMapActionName
			resHealth["start_time"] = startTime.Format(time.RFC3339Nano)
			resHealth["end_time"] = endTime.Format(time.RFC3339Nano)
			resHealth["workload_name"] = sloConfig.WorkloadName
			resHealth["workload_namespace"] = sloConfig.Namespace

			evidences = append(evidences, resHealth)
			logStep("collect neighboring workload health", t2)
		}
	}

	return evidences, nil
}

func CheckTracesEvidence(evidence map[string]any, sloConfig DBSLOConfig) ([]map[string]string, error) {
	// Step 1: Extract data map
	raw := evidence["data"].(string)
	dataMap := make(map[string]any)
	if err := common.UnmarshalJson([]byte(raw), &dataMap); err != nil {
		return nil, fmt.Errorf("slo: failed to unmarshal data: %v", err)
	}

	rawData, ok := dataMap["data"].([]any)
	if !ok {
		return nil, fmt.Errorf("slo: failed to fetch metrics from server: response data is empty or not an array")
	}

	traces := make([]map[string]any, 0, len(rawData))
	for _, item := range rawData {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("slo: invalid item in data array: not a map")
		}
		traces = append(traces, m)
	}
	insights := make([]map[string]string, 0)
	if sloConfig.Name == "latency" {

		// Step 4: Filter
		invalid := FilterLongTracesByWorkload(traces, sloConfig.ThresholdBucket, sloConfig.WorkloadName, sloConfig.Namespace)
		if len(invalid) == 0 {
			return nil, nil
		}

		// Step 5: Return insight
		insight := map[string]string{
			"message":  fmt.Sprintf("Found %d traces breaking the threshold of %.2f miliseconds", len(invalid), sloConfig.ThresholdBucket),
			"severity": "Critical",
		}
		insights = append(insights, insight)
	} else {
		// Step 4: Filter
		invalid := FilterErrorTracesByWorkload(traces, sloConfig.WorkloadName, sloConfig.Namespace)
		if len(invalid) == 0 {
			return nil, nil
		}

		// Step 5: Return insight
		insight := map[string]string{
			"message":  fmt.Sprintf("Found %d traces with error status", len(invalid)),
			"severity": "Critical",
		}
		insights = append(insights, insight)
	}
	return insights, nil
}

// traceDurationNs reads a trace's Duration cell. otel_traces.Duration is a
// ClickHouse Int64 and the relay serves rows as `FORMAT JSON`, which quotes
// 64-bit integers by default — so the cell arrives as a string on the
// ClickHouse-backed path and as a float64 only when the agent decoded it
// natively. A strict float64 assertion silently dropped every row on the
// former.
func traceDurationNs(raw any) (float64, bool) {
	switch v := raw.(type) {
	case float64:
		return v, true
	case string:
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

func FilterLongTracesByWorkload(traces []map[string]any, threshold float64, workloadName string, workloadNamespace string) []map[string]any {
	result := make([]map[string]any, 0)

	for _, trace := range traces {
		duration, ok := traceDurationNs(trace["Duration"])
		if !ok {
			continue // skip if duration is neither a number nor a numeric string
		}
		// Convert nanoseconds to milliseconds. threshold is the configured
		// latency objective bucket, which slo_config stores in milliseconds —
		// converting to seconds here compared seconds against milliseconds, so
		// a 500ms objective only flagged traces slower than 500 SECONDS and the
		// insight effectively never fired.
		duration /= 1e+6
		if trace["workload_name"] == workloadName && trace["workload_namespace"] == workloadNamespace && duration > (threshold) {
			result = append(result, trace)
		}
	}

	return result
}

func FilterErrorTracesByWorkload(traces []map[string]any, workloadName string, workloadNamespace string) []map[string]any {
	result := make([]map[string]any, 0)

	for _, trace := range traces {
		// Type assertion for status code
		status_code, ok := trace["status_code"].(string)
		if !ok {
			continue // skip if duration is not a float64
		}

		if trace["workload_name"] == workloadName && trace["workload_namespace"] == workloadNamespace && status_code == "STATUS_CODE_ERROR" {
			result = append(result, trace)
		}
	}

	return result
}
