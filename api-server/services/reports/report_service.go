package reports

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"nudgebee/services/account"
	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/notification"
	"nudgebee/services/query"
	"nudgebee/services/security"
	"nudgebee/services/tenant"
	"nudgebee/services/user"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/samber/lo"
	"golang.org/x/sync/errgroup"
)

func getEmailsFromUsers(users []models.User) []string {
	emails := lo.Map(users, func(u models.User, i int) string {
		return u.Username
	})
	return lo.Uniq(emails)
}

func prepareEmailMessage(emails []string, totalPotentialSavings float64, totalOpportunityLost float64, dayMinus1Highlights any, dayMinus2Highlights any, insights any, tenant models.Tenant, clusterCount, attentionCount int) map[string]interface{} {
	today := time.Now().Format("2 Jan")
	subject := config.Config.BrandingName + subjectClausePart(dailySummarySubjectClause(attentionCount, totalPotentialSavings), "Daily Insights") + " - " + today
	return map[string]interface{}{
		"kind":      "email",
		"email":     emails,
		"source":    "daily_recap",
		"tenant_id": tenant.Id,
		"type":      "daily_highlight_report",
		"subject":   subject,
		"parameters": map[string]interface{}{
			"title":                   "Daily highlight report",
			"total_potential_savings": totalPotentialSavings,
			"total_opportunity_lost":  totalOpportunityLost,
			"highlight1":              dayMinus1Highlights,
			"highlight2":              dayMinus2Highlights,
			"insights":                insights,
			"organization_name":       tenant.Name,
			"cluster_count":           clusterCount,
			"attention_count":         attentionCount,
			"base_url":                config.Config.BaseUrl,
			"links": map[string]interface{}{
				"base_url": config.Config.BaseUrl,
			},
		},
	}
}

// dailySummarySubjectClause builds the dynamic clause inserted between
// "{Brand}" and " - {date}" in the daily recap subject, e.g.
// " · 2 clusters need attention, $535.79/mo savings". Returns "" when nothing
// needs attention, so the subject falls back to the static
// "{Brand} - {date}" form with the date still at the end.
func dailySummarySubjectClause(attentionCount int, totalPotentialSavings float64) string {
	if attentionCount <= 0 {
		return ""
	}
	clusterWord := "clusters need"
	if attentionCount == 1 {
		clusterWord = "cluster needs"
	}
	suffix := fmt.Sprintf(" · %d %s attention", attentionCount, clusterWord)
	if totalPotentialSavings > 0 {
		suffix += fmt.Sprintf(", $%.2f/mo savings", totalPotentialSavings)
	}
	return suffix
}

// subjectClausePart returns the dynamic clause when non-empty, otherwise a
// short static label (e.g. " Daily Insights") so an all-healthy subject still
// identifies which report it is instead of collapsing to a bare
// "{Brand} - {date}" that's indistinguishable across report types.
func subjectClausePart(clause, fallbackLabel string) string {
	if clause != "" {
		return clause
	}
	return " " + fallbackLabel
}

// computeDailySummaryStats mirrors the per-account cluster/attention counting
// logic in daily_highlight_report.html (events + recommendations + security +
// insights) so the email subject and body always report the same numbers.
func computeDailySummaryStats(insights common.GqlResponse, highlight1 map[string]interface{}) (clusterCount, attentionCount int) {
	accounts := toStringMapSlice(insights.Data["cloud_accounts"])
	insightRows := toStringMapSlice(insights.Data["insight"])
	securityRows := toStringMapSlice(rowsOf(insights.Data["recommendation_security_groupings_v2"]))

	h1Data, _ := highlight1["data"].(map[string]interface{})
	recommendationRows := toStringMapSlice(rowsOf(h1Data["recommendation_groupings"]))
	appRows := toStringMapSlice(rowsOf(h1Data["app_events"]))
	nodeRows := toStringMapSlice(rowsOf(h1Data["node_events"]))
	podRows := toStringMapSlice(rowsOf(h1Data["pod_events"]))

	clusterCount = len(accounts)
	for _, acc := range accounts {
		accountId, _ := acc["id"].(string)

		insightCount := countForAccount(insightRows, accountId)
		recCount := countForAccount(recommendationRows, accountId)
		secCount := countForAccount(securityRows, accountId)
		evTotal := sumEventCountForAccount(appRows, accountId) +
			sumEventCountForAccount(nodeRows, accountId) +
			sumEventCountForAccount(podRows, accountId)

		if int64(insightCount+recCount+secCount)+evTotal > 0 {
			attentionCount++
		}
	}
	return clusterCount, attentionCount
}

// rowsOf extracts the "rows" slice from a {"rows": [...]} shaped map, as
// produced by getTroubleshootHighlights and the security groupings payload.
func rowsOf(v interface{}) interface{} {
	if m, ok := v.(map[string]interface{}); ok {
		return m["rows"]
	}
	return nil
}

// toStringMapSlice normalizes a rows value into []map[string]interface{},
// accepting either the []interface{} shape (JSON round-tripped payloads like
// cloud_accounts/insight) or the []query.QueryRow shape (raw query results).
func toStringMapSlice(v interface{}) []map[string]interface{} {
	switch rows := v.(type) {
	case []interface{}:
		out := make([]map[string]interface{}, 0, len(rows))
		for _, r := range rows {
			if m, ok := r.(map[string]interface{}); ok {
				out = append(out, m)
			}
		}
		return out
	case []query.QueryRow:
		out := make([]map[string]interface{}, 0, len(rows))
		for _, r := range rows {
			out = append(out, map[string]interface{}(r))
		}
		return out
	default:
		return nil
	}
}

func countForAccount(rows []map[string]interface{}, accountId string) int {
	count := 0
	for _, row := range rows {
		if id, _ := row["account_id"].(string); id == accountId {
			count++
		}
	}
	return count
}

func sumEventCountForAccount(rows []map[string]interface{}, accountId string) int64 {
	var total int64
	for _, row := range rows {
		if id, _ := row["account_id"].(string); id != accountId {
			continue
		}
		total += toInt64(row["event_count"])
	}
	return total
}

func toInt64(v interface{}) int64 {
	switch val := v.(type) {
	case int64:
		return val
	case int:
		return int64(val)
	case int32:
		return int64(val)
	case float64:
		return int64(val)
	case float32:
		return int64(val)
	case string:
		var n int64
		_, _ = fmt.Sscan(val, &n)
		return n
	case []uint8:
		var n int64
		_, _ = fmt.Sscan(string(val), &n)
		return n
	default:
		return 0
	}
}

// toFloat64 coerces numeric values scanned from SQL or JSON into float64.
// lib/pq + sqlx.MapScan typically yield string or []uint8 for numeric/decimal
// columns, and float64 for float8. Unparseable input returns 0; note that
// "NaN" is a valid Postgres numeric and parses to NaN, so callers doing
// arithmetic must reject non-finite values themselves.
func toFloat64(v interface{}) float64 {
	switch val := v.(type) {
	case float64:
		return val
	case float32:
		return float64(val)
	case int64:
		return float64(val)
	case int:
		return float64(val)
	case int32:
		return float64(val)
	case string:
		n, _ := strconv.ParseFloat(val, 64)
		return n
	case []uint8:
		n, _ := strconv.ParseFloat(string(val), 64)
		return n
	default:
		return 0
	}
}

// ownNamespacesForReport returns the namespaces the tenant's reports leave out
// on each account (see notification.OwnNamespacesByAccount). On an error it
// logs and leaves nothing out.
func ownNamespacesForReport(context *security.RequestContext, tenantId string) map[string][]string {
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		context.GetLogger().Error("error getting database manager", "error", err)
		return nil
	}
	own, err := notification.OwnNamespacesByAccount(dbManager.Db, tenantId)
	if err != nil {
		context.GetLogger().Error("error reading NudgeBee's own namespaces, reporting everything", "error", err, "tenant", tenantId)
		return nil
	}
	return own
}

// notOwnNamespaceClauses keeps rows on NudgeBee's own workloads out of a report
// query: a row is dropped only when it is on an account in own and its
// namespaceColumn names one of that account's namespaces.
func notOwnNamespaceClauses(own map[string][]string, namespaceColumn string) []query.QueryWhereClause {
	accountIds := lo.Keys(own)
	sort.Strings(accountIds)
	clauses := make([]query.QueryWhereClause, 0, len(accountIds))
	for _, accountId := range accountIds {
		if len(own[accountId]) == 0 {
			continue
		}
		clauses = append(clauses, query.QueryWhereClause{Or: []query.QueryWhereClause{
			{Binary: query.BinaryWhereClause{"account_id": map[query.BinaryWhereClauseType]any{query.Nq: accountId}}},
			{Binary: query.BinaryWhereClause{namespaceColumn: map[query.BinaryWhereClauseType]any{query.IsNull: true}}},
			{Binary: query.BinaryWhereClause{namespaceColumn: map[query.BinaryWhereClauseType]any{query.NotIn: own[accountId]}}},
		}})
	}
	return clauses
}

func prepareCombinedHighlightQuery(tenant, startDate, endDate string, accountIds []string, own map[string][]string) query.QueryRequest {
	whereClauses := []query.QueryWhereClause{
		{Binary: query.BinaryWhereClause{"tenant_id": map[query.BinaryWhereClauseType]any{query.Eq: tenant}}},
		{Binary: query.BinaryWhereClause{"created_at": map[query.BinaryWhereClauseType]any{query.Lte: any(endDate)}}},
		{Binary: query.BinaryWhereClause{"created_at": map[query.BinaryWhereClauseType]any{query.Gt: any(startDate)}}},
		{Binary: query.BinaryWhereClause{"subject_type": map[query.BinaryWhereClauseType]any{query.In: []string{"node", "pod", "HighErrorCriticalLogs"}}}},
	}

	if len(accountIds) > 0 {
		whereClauses = append(whereClauses, query.QueryWhereClause{
			Binary: query.BinaryWhereClause{"account_id": map[query.BinaryWhereClauseType]any{query.In: accountIds}},
		})
	}
	whereClauses = append(whereClauses, notOwnNamespaceClauses(own, "subject_namespace")...)

	return query.QueryRequest{
		Table: "event_groupings_v2",
		Where: query.QueryWhereClause{
			And: whereClauses,
		},
		Columns: []query.QueryColumn{
			{Name: "event_count", Expr: "distinct", Args: []string{"fingerprint"}},
			{Name: "account_id"},
			{Name: "subject_type"},
		},
		GroupBy: []string{"account_id", "subject_type"},
	}
}

// optimizationRuleNames are the cost-optimization rules the report covers. Each
// entry must be the rule_name its producer actually writes: a name that matches
// no row drops that rule's findings from both the summary and the
// opportunity-lost total, with nothing to show that it happened.
var optimizationRuleNames = []string{"pod_right_sizing", "unused_pvc", "pv_rightsize", "replica_right_sizing", "abandoned_resource", "eks_cluster_upgrade"}

func prepareRecommendationQuery(tenant string, accountIds []string, own map[string][]string) query.QueryRequest {
	whereClauses := []query.QueryWhereClause{
		{Binary: query.BinaryWhereClause{"tenant_id": map[query.BinaryWhereClauseType]any{query.Eq: tenant}}},
		{Binary: query.BinaryWhereClause{"status": map[query.BinaryWhereClauseType]any{query.In: []string{"Open", "InProgress"}}}},
		{Binary: query.BinaryWhereClause{"rule_name": map[query.BinaryWhereClauseType]any{query.In: optimizationRuleNames}}},
	}

	if len(accountIds) > 0 {
		whereClauses = append(whereClauses, query.QueryWhereClause{
			Binary: query.BinaryWhereClause{"account_id": map[query.BinaryWhereClauseType]any{query.In: accountIds}},
		})
	}
	whereClauses = append(whereClauses, notOwnNamespaceClauses(own, "resource_k8s_namespace")...)

	return query.QueryRequest{
		Table: "recommendation_groupings_v2",
		Where: query.QueryWhereClause{
			And: whereClauses,
		},
		Columns: []query.QueryColumn{
			{Name: "category"},
			{Name: "rule_name"},
			{Name: "count"},
			{Name: "account_id"},
			{Name: "sum_estimated_savings"},
		},
		GroupBy: []string{"category", "rule_name"},
	}
}

// executeQuery is query.ExecuteQuery, swappable in tests.
var executeQuery = query.ExecuteQuery

// executeReportQuery runs a report query and turns a failure reported in the
// response into an error. query.ExecuteQuery returns most failures in
// QueryResponse.Errors with a nil error; checking only the error made a failed
// query read as "no events" in a report.
func executeReportQuery(context *security.RequestContext, req query.QueryRequest) (query.QueryResponse, error) {
	resp, err := executeQuery(context, req)
	if err != nil {
		return resp, err
	}
	if len(resp.Errors) > 0 {
		return resp, fmt.Errorf("report query on %s failed: %s", req.Table, resp.Errors[0].Message)
	}
	if resp.HasMore {
		context.GetLogger().Warn("report query hit its row limit; report may be incomplete", "table", req.Table, "rows", len(resp.Rows))
	}
	return resp, nil
}

// calculateOpportunityLost calculates the total opportunity lost by not applying recommendations
// over the last 30 days. Formula: sum(estimated_savings * min(days_open, 30) / 30)
func calculateOpportunityLost(context *security.RequestContext, tenantId string, accountIds []string) (float64, error) {
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return 0, err
	}

	// Calculate opportunity lost using DISTINCT ON to pick the primary recommendation
	// per (resource_id, category), avoiding double-counting
	const opportunityLostQuery = `
		SELECT COALESCE(SUM(
			estimated_savings * LEAST(EXTRACT(EPOCH FROM (NOW() - created_at)) / 86400.0, 30) / 30.0
		), 0) as opportunity_lost
		FROM (
			SELECT DISTINCT ON (r.resource_id, r.category)
				r.estimated_savings, r.created_at
			FROM recommendation r
			INNER JOIN cloud_accounts ca ON ca.id = r.cloud_account_id
			WHERE r.tenant_id = $1
			  AND ` + notification.NotOwnRecommendationSQL + `
			  AND r.status IN ('Open', 'InProgress')
			  AND r.rule_name = ANY($2)
			  AND (CARDINALITY($3::uuid[]) = 0 OR r.cloud_account_id = ANY($3))
			  AND ca.status = 'active'
			  AND r.estimated_savings > 0
			ORDER BY r.resource_id, r.category, r.estimated_savings DESC, r.updated_at DESC, r.id
		) ranked
	`

	var opportunityLost float64
	err = dbManager.QueryRowAndScan(&opportunityLost, opportunityLostQuery, tenantId, pq.Array(optimizationRuleNames), pq.Array(accountIds))
	if err != nil {
		context.GetLogger().Error("Error calculating opportunity lost", "error", err)
		return 0, err
	}

	return opportunityLost, nil
}

func getTroubleshootHighlights(context *security.RequestContext, tenantId string, startDate, endDate string, accountIds []string, own map[string][]string) (map[string]interface{}, error) {
	subjectTypeToKey := map[string]string{
		"node":                  "node_events",
		"HighErrorCriticalLogs": "app_events",
		"pod":                   "pod_events",
	}

	// Single combined query for all event types grouped by subject_type
	combinedQuery := prepareCombinedHighlightQuery(tenantId, startDate, endDate, accountIds, own)
	resp, err := executeReportQuery(context, combinedQuery)
	if err != nil {
		return nil, err
	}

	// Split rows by subject_type
	data := map[string]interface{}{
		"node_events": map[string]interface{}{"rows": []query.QueryRow{}},
		"app_events":  map[string]interface{}{"rows": []query.QueryRow{}},
		"pod_events":  map[string]interface{}{"rows": []query.QueryRow{}},
	}
	for _, row := range resp.Rows {
		subjectType, _ := row["subject_type"].(string)
		if key, ok := subjectTypeToKey[subjectType]; ok {
			bucket := data[key].(map[string]interface{})
			bucket["rows"] = append(bucket["rows"].([]query.QueryRow), row)
		}
	}

	queryRequest := prepareRecommendationQuery(tenantId, accountIds, own)
	recommendationData, err := executeReportQuery(context, queryRequest)
	if err != nil {
		context.GetLogger().Error("Error executing query", "error", err)
		return nil, err
	}
	data["recommendation_groupings"] = map[string]interface{}{
		"rows": recommendationData.Rows,
	}

	return map[string]interface{}{"data": data}, nil
}

func SendDailyHighlightEmailReport(context *security.RequestContext, request TenantReportRequest) error {
	startTime := time.Now()

	tenants, err := tenant.ListTenantsWithActiveAccounts(context, false)
	if err != nil {
		context.GetLogger().Error("error sending daily_highlight_report slack notification", "error", err)
		return err
	}

	for _, tenant := range tenants {

		accounts, err := account.ListActiveAccountsWithConnectedAgents(context, tenant.Id, false)
		if err != nil {
			context.GetLogger().Error("error getting agent status by tenant", "error", err)
			continue
		}
		if len(accounts) == 0 {
			context.GetLogger().Warn("no active account found for tenant", "tenant", tenant.Id)
			continue
		}

		accountIds := make([]string, len(accounts))
		for i, acc := range accounts {
			accountIds[i] = acc.Id
		}

		users, err := user.GetUserByTenant(context, tenant.Id)
		if err != nil || len(users) == 0 {
			context.GetLogger().Error("error getting users by tenant or no users found in tenant", "error", err)
			continue
		}

		emails := getEmailsFromUsers(users)

		dateNow := time.Now().Truncate(time.Minute)
		yesterday := dateNow.AddDate(0, 0, -1)

		dateNowFormatted := dateNow.Format("2006-01-02 15:04:05-07:00")
		yesterdayFormatted := yesterday.Format("2006-01-02 15:04:05-07:00")
		dayBeforeFormatted := yesterday.AddDate(0, 0, -1).Format("2006-01-02 15:04:05-07:00")

		// Run independent queries concurrently
		var (
			highlight1           map[string]interface{}
			highlight2           map[string]interface{}
			insights             common.GqlResponse
			totalOpportunityLost float64
		)

		own := ownNamespacesForReport(context, tenant.Id)
		g, _ := errgroup.WithContext(context.GetContext())
		g.Go(func() error {
			var err error
			highlight1, err = getTroubleshootHighlights(context, tenant.Id, yesterdayFormatted, dateNowFormatted, accountIds, own)
			return err
		})
		g.Go(func() error {
			// The day before only feeds the "vs yesterday" comparison. Without it the
			// report is still right, so send it with no comparison (highlight2 nil:
			// the templates then show none) rather than skip the tenant's report.
			prev, err := getTroubleshootHighlights(context, tenant.Id, dayBeforeFormatted, yesterdayFormatted, accountIds, own)
			if err != nil {
				context.GetLogger().Warn("daily highlight: previous day's counts unavailable, sending without comparison", "tenant", tenant.Id, "error", err)
				return nil
			}
			highlight2 = prev
			return nil
		})
		g.Go(func() error {
			var err error
			insights, err = fetchDailyK8sInsights(tenant.Id)
			return err
		})
		g.Go(func() error {
			val, err := calculateOpportunityLost(context, tenant.Id, accountIds)
			if err != nil {
				context.GetLogger().Warn("error calculating opportunity lost, defaulting to 0", "error", err)
				return nil // non-fatal, default to 0
			}
			totalOpportunityLost = val
			return nil
		})

		if err := g.Wait(); err != nil {
			context.GetLogger().Error("error running parallel queries", "error", err)
			continue
		}

		// Filter cloud_accounts to only include accounts with connected agents
		if cloudAccounts, ok := insights.Data["cloud_accounts"].([]interface{}); ok {
			accountIdSet := make(map[string]struct{}, len(accountIds))
			for _, id := range accountIds {
				accountIdSet[id] = struct{}{}
			}
			filtered := make([]interface{}, 0, len(cloudAccounts))
			for _, acc := range cloudAccounts {
				if accMap, ok := acc.(map[string]interface{}); ok {
					if id, ok := accMap["id"].(string); ok {
						if _, exists := accountIdSet[id]; exists {
							filtered = append(filtered, acc)
						}
					}
				}
			}
			insights.Data["cloud_accounts"] = filtered
		}

		if isPayloadEmpty(insights) {
			context.GetLogger().Info("Skipping message publish due to empty payload", "tenant", tenant.Id)
			continue
		}

		h1Data, _ := highlight1["data"].(map[string]interface{})
		recommendationGroupings, _ := h1Data["recommendation_groupings"].(map[string]interface{})
		totalPotentialSavings := calculateTotalPotentialSavings(recommendationGroupings)

		context.GetLogger().Info("preparing daily_highlight_report email to ", "users", slog.AnyValue(emails), "tenant", tenant.Id)
		insights.Data["recommendation_security_groupings_v2"] = map[string]interface{}{"rows": []interface{}{}}
		clusterCount, attentionCount := computeDailySummaryStats(insights, highlight1)
		message := prepareEmailMessage(emails, totalPotentialSavings, totalOpportunityLost, highlight1, highlight2, insights, tenant, clusterCount, attentionCount)
		context.GetLogger().Debug("Payload", "Payload", message)
		err = common.MqPublishNotification(context.GetContext(), message)
		if err != nil {
			context.GetLogger().Error("error sending daily_highlight_report email", "error", err)
			continue
		}
	}

	context.GetLogger().Info("time taken to send report email", "time", time.Since(startTime).String())
	return nil
}

func isPayloadEmpty(insights common.GqlResponse) bool {
	insightData, ok := insights.Data["insight"]
	if !ok || insightData == nil {
		return true
	}
	insightSlice, ok := insightData.([]interface{})
	return !ok || len(insightSlice) == 0
}

func calculateTotalPotentialSavings(data map[string]interface{}) float64 {
	var totalSavings float64
	for _, row := range toStringMapSlice(rowsOf(data)) {
		// Skip zero, NaN and ±Inf: Postgres numeric accepts 'NaN', and a
		// non-finite value would poison the running total.
		if s := toFloat64(row["sum_estimated_savings"]); s != 0 && !math.IsNaN(s) && !math.IsInf(s, 0) {
			totalSavings += s
		}
	}
	return totalSavings
}

func SendDailyAgentStatusEmail(context *security.RequestContext, query TenantReportRequest) error {
	startTime := time.Now()

	tenants, err := tenant.ListTenantsWithActiveAccounts(context, false)
	if err != nil {
		context.GetLogger().Error("Error listing tenants", "error", err)
		return err
	}

	for _, tenant := range tenants {

		accounts, err := account.ListActiveAccountsWithConnectedAgents(context, tenant.Id, false)
		if err != nil {
			context.GetLogger().Error("Error listing active accounts with connected agents for tenant", "tenant", tenant.Id, "error", err)
			continue
		}
		if len(accounts) == 0 {
			context.GetLogger().Warn("No active accounts found for tenant", "tenant", tenant.Id)
			continue
		}

		users, err := user.GetUserByTenant(context, tenant.Id)
		if err != nil {
			context.GetLogger().Error("Error getting users for tenant", "tenant", tenant.Id, "error", err)
			continue
		}
		if len(users) == 0 {
			context.GetLogger().Warn("No users found for tenant", "tenant", tenant.Id)
			continue
		}

		emails := getEmailsFromUsers(users)

		accountIds := make([]string, len(accounts))
		for i, acc := range accounts {
			accountIds[i] = acc.Id
		}

		// Batch query: fetch all agents for all accounts in one call
		batchedAgentStatus, err := fetchBatchedAgentStatus(accountIds, "k8s")
		if err != nil {
			context.GetLogger().Error("Error executing batched DB query for agent status", "tenant", tenant.Id, "error", err)
			continue
		}

		// Group agent results by cloud_account_id
		agentsByAccount := make(map[string][]interface{})
		if agents, ok := batchedAgentStatus.Data["agent"].([]interface{}); ok {
			for _, agent := range agents {
				if agentMap, ok := agent.(map[string]interface{}); ok {
					if accID, ok := agentMap["cloud_account_id"].(string); ok {
						agentsByAccount[accID] = append(agentsByAccount[accID], agent)
					}
				}
			}
		}

		var accountAgentStatus []map[string]interface{}
		for _, act := range accounts {
			agentDetails := agentsByAccount[act.Id]
			accountAgentDetails := map[string]interface{}{
				"account_name": act.AccountName,
				"account_id":   act.Id,
				"agent_details": common.GqlResponse{
					Data: map[string]any{"agent": agentDetails},
				},
			}
			accountAgentStatus = append(accountAgentStatus, accountAgentDetails)
		}

		context.GetLogger().Info("Preparing daily_agent_status report email", "users", emails, "tenant", tenant.Id)

		total, disconnected, partial := computeAgentStatusStats(accounts, agentsByAccount)
		message := prepareAgentEmailMessage(emails, accountAgentStatus, tenant, total, disconnected, partial)
		context.GetLogger().Debug("Message payload prepared", "payload", message)
		err = common.MqPublishNotification(context.GetContext(), message)
		if err != nil {
			context.GetLogger().Error("Error publishing message to RabbitMQ", "error", err)
			continue
		}
	}

	context.GetLogger().Info("Time taken to send daily agent status email", "duration", time.Since(startTime).String())
	return nil
}

func prepareAgentEmailMessage(emails []string, accountAgentStatus any, tenant models.Tenant, total, disconnected, partial int) map[string]interface{} {
	today := time.Now().Format("2 Jan")
	subject := config.Config.BrandingName + subjectClausePart(agentStatusSubjectClause(disconnected, partial), "Agent Status") + " - " + today
	return map[string]interface{}{
		"kind":      "email",
		"email":     emails,
		"source":    "daily_recap",
		"tenant_id": tenant.Id,
		"type":      "agent_status_report",
		"subject":   subject,
		"parameters": map[string]interface{}{
			"title":              "Agent Status Report",
			"accounts":           accountAgentStatus,
			"organization_name":  tenant.Name,
			"agent_total":        total,
			"agent_disconnected": disconnected,
			"agent_partial":      partial,
			"base_url":           config.Config.BaseUrl,
			"links": map[string]interface{}{
				"base_url": config.Config.BaseUrl,
			},
		},
	}
}

// agentStatusSubjectClause builds the dynamic clause inserted between
// "{Brand}" and " - {date}" in the agent-status subject, e.g.
// " · 1 agent disconnected, 2 agents partial connectivity". Returns "" when
// every agent is fully healthy, so the subject falls back to the static
// "{Brand} - {date}" form.
func agentStatusSubjectClause(disconnected, partial int) string {
	if disconnected <= 0 && partial <= 0 {
		return ""
	}
	var parts []string
	if disconnected > 0 {
		agentWord := "agent"
		if disconnected != 1 {
			agentWord = "agents"
		}
		parts = append(parts, fmt.Sprintf("%d %s disconnected", disconnected, agentWord))
	}
	if partial > 0 {
		agentWord := "agent"
		if partial != 1 {
			agentWord = "agents"
		}
		parts = append(parts, fmt.Sprintf("%d %s partial connectivity", partial, agentWord))
	}
	return " · " + strings.Join(parts, ", ")
}

// computeAgentStatusStats mirrors the per-account connectivity counting logic
// in agent_status_report.html so the email subject and body always report the
// same numbers. An account with no agent row is counted as disconnected.
func computeAgentStatusStats(accounts []models.Account, agentsByAccount map[string][]interface{}) (total, disconnected, partial int) {
	requiredKeys := []string{"alertManagerConnection", "grafanaEnabled", "logsConnection", "opencostConnection"}

	for _, acc := range accounts {
		total++
		agents := agentsByAccount[acc.Id]
		if len(agents) == 0 {
			disconnected++
			continue
		}
		agentMap, ok := agents[0].(map[string]interface{})
		if !ok {
			disconnected++
			continue
		}
		status, _ := agentMap["status"].(string)
		switch strings.ToLower(status) {
		case "running", "connected", "active":
		default:
			disconnected++
			continue
		}

		connStatus, _ := agentMap["connection_status"].(map[string]interface{})
		connectionKeys := requiredKeys
		if karpenterExpected(connStatus) {
			connectionKeys = append([]string{"karpenterEnabled"}, requiredKeys...)
		}
		connectedCount := 0
		for _, key := range connectionKeys {
			if v, ok := connStatus[key].(bool); ok && v {
				connectedCount++
			}
		}
		if connectedCount < len(connectionKeys) {
			partial++
		}
	}
	return total, disconnected, partial
}

// karpenterExpected reports whether Karpenter counts as one of a cluster's
// connections. Most clusters don't run Karpenter, and karpenterEnabled is false
// on all of them, so a false flag alone says nothing is wrong. Karpenter counts
// only when the agent detected it, or reports it as the cluster's autoscaler.
func karpenterExpected(connStatus map[string]interface{}) bool {
	if v, ok := connStatus["karpenterEnabled"].(bool); ok && v {
		return true
	}
	autoscalerType, _ := connStatus["autoScalerType"].(string)
	return strings.EqualFold(autoscalerType, "karpenter")
}

func prepareDailyTroubleshootCountsQuery(tenant, startDate, endDate string, accountIds []string, own map[string][]string) query.QueryRequest {
	whereClauses := []query.QueryWhereClause{
		{Binary: query.BinaryWhereClause{"tenant_id": map[query.BinaryWhereClauseType]any{query.Eq: tenant}}},
		{Binary: query.BinaryWhereClause{"created_at": map[query.BinaryWhereClauseType]any{query.Lte: endDate}}},
		{Binary: query.BinaryWhereClause{"created_at": map[query.BinaryWhereClauseType]any{query.Gt: startDate}}},
	}

	if len(accountIds) > 0 {
		whereClauses = append(whereClauses, query.QueryWhereClause{
			Binary: query.BinaryWhereClause{"account_id": map[query.BinaryWhereClauseType]any{query.In: accountIds}},
		})
	}
	whereClauses = append(whereClauses, notOwnNamespaceClauses(own, "subject_namespace")...)

	return query.QueryRequest{
		Table: "event_groupings_v2",
		Where: query.QueryWhereClause{
			And: whereClauses,
		},
		Columns: []query.QueryColumn{
			{Name: "created_at", Expr: "date_unit", Args: []string{"day"}},
			{Name: "account_id"},
			{Name: "aggregation_key"},
			{Name: "event_count"},
			{Name: "count_priority_high"},
			{Name: "count_priority_medium"},
			{Name: "count_priority_low"},
			{Name: "count_priority_debug"},
			{Name: "count_priority_info"},
			{Name: "count_application_issues"},
			{Name: "count_node_issues"},
			{Name: "count_pod_issues"},
		},
		GroupBy: []string{"account_id"},
	}
}

func prepareTroubleshootSummaryQuery(tenant, startDate, endDate string, accountIds []string, own map[string][]string) query.QueryRequest {
	whereClauses := []query.QueryWhereClause{
		{Binary: query.BinaryWhereClause{"tenant_id": map[query.BinaryWhereClauseType]any{query.Eq: tenant}}},
		{Binary: query.BinaryWhereClause{"priority": map[query.BinaryWhereClauseType]any{query.Eq: "HIGH"}}},
		{Binary: query.BinaryWhereClause{"created_at": map[query.BinaryWhereClauseType]any{query.Lte: endDate}}},
		{Binary: query.BinaryWhereClause{"created_at": map[query.BinaryWhereClauseType]any{query.Gt: startDate}}},
	}

	if len(accountIds) > 0 {
		whereClauses = append(whereClauses, query.QueryWhereClause{
			Binary: query.BinaryWhereClause{"account_id": map[query.BinaryWhereClauseType]any{query.In: accountIds}},
		})
	}
	whereClauses = append(whereClauses, notOwnNamespaceClauses(own, "subject_namespace")...)

	return query.QueryRequest{
		Table: "event_groupings_v2",
		Where: query.QueryWhereClause{
			And: whereClauses,
		},
		Columns: []query.QueryColumn{
			{Name: "created_at", Expr: "date_unit", Args: []string{"day"}},
			{Name: "account_id"},
			{Name: "max_created_at"},
			{Name: "event_count"},
			{Name: "subject_namespace"},
			{Name: "subject_name"},
			{Name: "aggregation_key", Expr: "distinct"},
		},
		GroupBy: []string{"account_id", "aggregation_key"},
		OrderBy: []query.QueryOrderBy{
			{Column: "event_count", Order: "desc"},
		},
	}
}

func SendDailyEventsSummaryReport(context *security.RequestContext, request TenantReportRequest) error {
	startTime := time.Now()

	tenants, err := tenant.ListTenantsWithActiveAccounts(context, false)
	if err != nil {
		context.GetLogger().Error("error sending events summary notification", "error", err)
		return err
	}

	for _, tenant := range tenants {

		accounts, err := account.ListActiveAccountsWithConnectedAgents(context, tenant.Id, false)
		if err != nil {
			context.GetLogger().Error("error getting agent status by tenant", "error", err)
			continue
		}
		if len(accounts) == 0 {
			context.GetLogger().Warn("no active account found for tenant", "tenant", tenant.Id)
			continue
		}

		accountIds := make([]string, len(accounts))
		for i, acc := range accounts {
			accountIds[i] = acc.Id
		}

		users, err := user.GetUserByTenant(context, tenant.Id)
		if err != nil || len(users) == 0 {
			context.GetLogger().Error("error getting users by tenant or no users found in tenant", "error", err)
			continue
		}

		emails := getEmailsFromUsers(users)

		dateNow := time.Now().Truncate(time.Minute)
		yesterday := dateNow.AddDate(0, 0, -1)

		dateNowFormatted := dateNow.Format("2006-01-02 15:04:05-07:00")
		yesterdayFormatted := yesterday.Format("2006-01-02 15:04:05-07:00")

		own := ownNamespacesForReport(context, tenant.Id)
		queryRequest := prepareDailyTroubleshootCountsQuery(tenant.Id, yesterdayFormatted, dateNowFormatted, accountIds, own)
		response, err := executeReportQuery(context, queryRequest)
		if err != nil {
			context.GetLogger().Error("Error executing query", "error", err)
			continue
		}

		dailyEventCounts := map[string]interface{}{
			"data": map[string]interface{}{
				"event_groupings": map[string]interface{}{
					"rows": response.Rows,
				},
			},
		}

		queryRequest = prepareTroubleshootSummaryQuery(tenant.Id, yesterdayFormatted, dateNowFormatted, accountIds, own)
		response, err = executeReportQuery(context, queryRequest)
		if err != nil {
			context.GetLogger().Error("Error executing query", "error", err)
			continue
		}
		dailyEventSummarised := map[string]interface{}{
			"data": map[string]interface{}{
				"event_groupings": map[string]interface{}{
					"rows": response.Rows,
				},
			},
		}

		accountList, err := fetchK8sAccountList(tenant.Id)
		if err != nil {
			context.GetLogger().Error("Error executing query", "error", err)
			continue
		}

		totalEvents, totalHigh, accountCount := computeEventsSummaryStats(accountList, dailyEventCounts)
		message := prepareEventsSummaryEmailMessage(emails, dailyEventCounts, dailyEventSummarised, accountList, tenant, totalEvents, totalHigh, accountCount)
		eventCountRows, err := ExtractEventsSummarisedRows(message, "parameters")
		if err != nil {
			context.GetLogger().Warn("could not extract summarized rows", "error", err)
			continue
		}
		eventSummarizedRows, err := ExtractEventCountRows(message, "parameters")
		if err != nil {
			context.GetLogger().Warn("could not extract rows", "error", err)
			continue
		}
		if len(eventCountRows) == 0 || len(eventSummarizedRows) == 0 {
			context.GetLogger().Warn("no events to send, skipping publish")
			continue
		}
		context.GetLogger().Debug("Message payload prepared", "payload", message)
		err = common.MqPublishNotification(context.GetContext(), message)
		if err != nil {
			context.GetLogger().Error("Error publishing message to RabbitMQ", "error", err)
			continue
		}
	}

	context.GetLogger().Info("time taken to send report email", "time", time.Since(startTime).String())
	return nil
}

func prepareEventsSummaryEmailMessage(emails []string, dailyEventCounts any, dailyEventSummarised any, accountList any, tenant models.Tenant, totalEvents, totalHigh int64, accountCount int) map[string]interface{} {
	today := time.Now().Format("2 Jan")
	subject := config.Config.BrandingName + subjectClausePart(eventsSummarySubjectClause(totalHigh), "Events Summary") + " - " + today
	return map[string]interface{}{
		"kind":      "email",
		"email":     emails,
		"source":    "daily_recap",
		"tenant_id": tenant.Id,
		"type":      "events_summary",
		"subject":   subject,
		"parameters": map[string]interface{}{
			"title":               "Events Summary",
			"accounts":            accountList,
			"event_counts":        dailyEventCounts,
			"events_summarised":   dailyEventSummarised,
			"organization_name":   tenant.Name,
			"total_events":        totalEvents,
			"total_high_events":   totalHigh,
			"event_account_count": accountCount,
			"base_url":            config.Config.BaseUrl,
			"links": map[string]interface{}{
				"base_url": config.Config.BaseUrl,
			},
		},
	}
}

// eventsSummarySubjectClause builds the dynamic clause inserted between
// "{Brand}" and " - {date}" in the events-summary subject, e.g.
// " · 12 high-priority events". Returns "" when nothing is high priority, so
// the subject falls back to the static "{Brand} - {date}" form.
func eventsSummarySubjectClause(totalHigh int64) string {
	if totalHigh <= 0 {
		return ""
	}
	eventWord := "events"
	if totalHigh == 1 {
		eventWord = "event"
	}
	return fmt.Sprintf(" · %d high-priority %s", totalHigh, eventWord)
}

// computeEventsSummaryStats mirrors the per-account event counting logic in
// events_summary.html so the email subject and body always report the same
// numbers.
func computeEventsSummaryStats(accountList common.GqlResponse, dailyEventCounts map[string]interface{}) (totalEvents, totalHigh int64, accountCount int) {
	accounts := toStringMapSlice(accountList.Data["accounts"])
	ecData, _ := dailyEventCounts["data"].(map[string]interface{})
	eventRows := toStringMapSlice(rowsOf(ecData["event_groupings"]))

	for _, acc := range accounts {
		accountId, _ := acc["id"].(string)
		rows := 0
		for _, row := range eventRows {
			if id, _ := row["account_id"].(string); id != accountId {
				continue
			}
			rows++
			totalEvents += toInt64(row["event_count"])
			totalHigh += toInt64(row["count_priority_high"])
		}
		if rows > 0 {
			accountCount++
		}
	}
	return totalEvents, totalHigh, accountCount
}

func ExtractEventCountRows(root map[string]interface{}, parameter string) ([]interface{}, error) {
	paramsRaw, ok := root[parameter]
	if !ok {
		return nil, errors.New(`ExtractEventCountRows: missing "parameters"`)
	}
	params, ok := paramsRaw.(map[string]interface{})
	if !ok {
		return nil, errors.New("ExtractEventCountRows: missing parameters")
	}

	ecRaw, ok := params["event_counts"]
	if !ok {
		return nil, errors.New(`ExtractEventCountRows: missing "event_counts" under parameters`)
	}
	ecMap, ok := ecRaw.(map[string]interface{})
	if !ok {
		return nil, errors.New(`ExtractEventCountRows: "event_counts", want map[string]interface{}`)
	}

	dataRaw, ok := ecMap["data"]
	if !ok {
		return nil, errors.New(`ExtractEventCountRows: missing "data" under event_counts`)
	}
	data, ok := dataRaw.(map[string]interface{})
	if !ok {
		return nil, errors.New(`ExtractEventCountRows: "data", want map[string]interface{}`)
	}

	egRaw, ok := data["event_groupings"]
	if !ok {
		return nil, errors.New(`ExtractEventCountRows: missing "event_groupings" under data`)
	}
	egMap, ok := egRaw.(map[string]interface{})
	if !ok {
		return nil, errors.New(`ExtractEventCountRows: "event_groupings", want map[string]interface{}`)
	}

	rowsRaw, ok := egMap["rows"]
	if !ok {
		return nil, errors.New(`ExtractEventCountRows: missing "rows" under event_groupings`)
	}
	if typedRows, ok := rowsRaw.([]query.QueryRow); ok {
		row := make([]interface{}, len(typedRows))
		for i, r := range typedRows {
			row[i] = r
		}
		return row, nil

	}
	return nil, nil
}

func ExtractEventsSummarisedRows(root map[string]interface{}, parameter string) ([]interface{}, error) {
	paramsRaw, ok := root[parameter]
	if !ok {
		return nil, errors.New(`ExtractEventsSummarisedRows: missing "parameters"`)
	}
	params, ok := paramsRaw.(map[string]interface{})
	if !ok {
		return nil, errors.New(`ExtractEventsSummarisedRows: "parameters", want map[string]interface{}`)
	}

	esRaw, ok := params["events_summarised"]
	if !ok {
		return nil, errors.New(`ExtractEventsSummarisedRows: missing "events_summarised" under parameters`)
	}
	esMap, ok := esRaw.(map[string]interface{})
	if !ok {
		return nil, errors.New(`ExtractEventsSummarisedRows: "events_summarised", want map[string]interface{}`)
	}

	dataRaw, ok := esMap["data"]
	if !ok {
		return nil, errors.New(`ExtractEventsSummarisedRows: missing "data" under events_summarised`)
	}
	data, ok := dataRaw.(map[string]interface{})
	if !ok {
		return nil, errors.New(`ExtractEventsSummarisedRows: "data", want map[string]interface{}`)
	}

	egRaw, ok := data["event_groupings"]
	if !ok {
		return nil, errors.New(`ExtractEventsSummarisedRows: missing "event_groupings" under data`)
	}
	egMap, ok := egRaw.(map[string]interface{})
	if !ok {
		return nil, errors.New(`ExtractEventsSummarisedRows: "event_groupings", want map[string]interface{}`)
	}

	rowsRaw, ok := egMap["rows"]
	if !ok {
		return nil, errors.New(`ExtractEventsSummarisedRows: missing "rows" under event_groupings`)
	}
	if typedRows, ok := rowsRaw.([]query.QueryRow); ok {
		row := make([]interface{}, len(typedRows))
		for i, r := range typedRows {
			row[i] = r
		}
		return row, nil
	}

	return nil, nil
}

type Account struct {
	ID          string `json:"id"`
	AccountName string `json:"account_name"`
}

type AccountsData struct {
	Accounts []Account `json:"accounts"`
}

type AccountsDataD struct {
	Data AccountsData `json:"data"`
}

type BatchedFinding struct {
	ID               string    `json:"id"`
	Title            string    `json:"title"`
	AggregationKey   string    `json:"aggregation_key"`
	Severity         string    `json:"severity"`
	Count            int       `json:"count"`
	Cluster          string    `json:"cluster"`
	SubjectName      string    `json:"subject_name"`
	SubjectNamespace string    `json:"subject_namespace"`
	AccountID        string    `json:"account_id"`
	CreatedAt        time.Time `json:"created_at"`
}

type BatchedFindingsPayload struct {
	OrganizationID     string                    `json:"organization_id"`
	OrganizationName   string                    `json:"organization_name"`
	Accounts           AccountsDataD             `json:"accounts"`
	CriticalFindings   []BatchedFinding          `json:"critical_findings"`
	CriticalCount      int                       `json:"critical_count"`      // distinct critical types, pre-cap (CriticalFindings is capped at 5)
	AggregatedFindings map[string]map[string]int `json:"aggregated_findings"` // account_id -> {aggregation_key -> count}
	TotalFindingsCount int                       `json:"total_findings_count"`
	BatchStartTime     time.Time                 `json:"batch_start_time"`
	BatchEndTime       time.Time                 `json:"batch_end_time"`
}

// An empty rule severity means any severity. Rules store it lowercase while
// events.priority is uppercase.
func batchRuleMatchesPriority(ruleSeverity, priority string) bool {
	return ruleSeverity == "" || strings.EqualFold(ruleSeverity, priority)
}

// hourlyBatchWindow is the last whole hour before now. The job runs a few
// minutes past each hour, so each hour is reported once.
func hourlyBatchWindow(now time.Time) (time.Time, time.Time) {
	end := now.UTC().Truncate(time.Hour)
	return end.Add(-time.Hour), end
}

type batchAccountRules struct {
	TenantID    string
	AccountName string
	Severities  []string
}

// queryBatchRuleAccounts returns the batch rules covering each account. A rule
// scoped to all accounts covers every active account of its tenant.
func queryBatchRuleAccounts(db *sqlx.DB) (map[string]*batchAccountRules, error) {
	var rows []struct {
		AccountID   string `db:"account_id"`
		AccountName string `db:"account_name"`
		Severity    string `db:"severity"`
		TenantID    string `db:"tenant_id"`
	}
	err := db.Select(&rows, `
		SELECT nra.account_id, COALESCE(ca.account_name, '') AS account_name, COALESCE(nr.severity, '') AS severity, nr.tenant_id
		FROM notification_rules nr
		JOIN notification_rule_accounts nra ON nra.rule_id = nr.id
		JOIN cloud_accounts ca ON ca.id = nra.account_id
		WHERE nr.delivery_mode = 'batch' AND nr.is_active = true AND nr.is_suppressed = false
		  AND nr.scope_mode = 'accounts'
		UNION ALL
		SELECT ca.id, COALESCE(ca.account_name, ''), COALESCE(nr.severity, ''), nr.tenant_id
		FROM notification_rules nr
		JOIN cloud_accounts ca ON ca.tenant = nr.tenant_id AND ca.status = 'active'
		WHERE nr.delivery_mode = 'batch' AND nr.is_active = true AND nr.is_suppressed = false
		  AND nr.scope_mode = 'all'
	`)
	if err != nil {
		return nil, err
	}
	accountRules := make(map[string]*batchAccountRules, len(rows))
	for _, r := range rows {
		rules, ok := accountRules[r.AccountID]
		if !ok {
			rules = &batchAccountRules{TenantID: r.TenantID, AccountName: r.AccountName}
			accountRules[r.AccountID] = rules
		}
		rules.Severities = append(rules.Severities, r.Severity)
	}
	return accountRules, nil
}

func ProcessHourlyEventsBatchNotification(ctx *security.RequestContext) error {
	startTime := time.Now()
	start, end := hourlyBatchWindow(startTime)

	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("error getting database manager", "error", err)
		return err
	}

	accountRules, err := queryBatchRuleAccounts(dbManager.Db)
	if err != nil {
		ctx.GetLogger().Error("error querying notification rules", "error", err)
		return err
	}
	if len(accountRules) == 0 {
		ctx.GetLogger().Info("No active notification rules found")
		return nil
	}
	allowedAccountIDs := lo.Keys(accountRules)

	eventQuery := `
		SELECT
			id, cloud_account_id, title, cluster, subject_name,
			subject_namespace, aggregation_key, created_at, priority
		FROM events
		WHERE cloud_account_id = ANY($1)
		  AND created_at >= $2
		  AND created_at < $3
		  AND priority NOT IN ('DEBUG', 'INFO')
		  AND ` + notification.NotOwnEventSQL("events") + `
	`
	eventRows, err := dbManager.Query(eventQuery, pq.Array(allowedAccountIDs), start, end)
	defer func() {
		if eventRows != nil {
			if cerr := eventRows.Close(); cerr != nil {
				ctx.GetLogger().Error("error closing event rows", "error", cerr)
			}
		}
	}()
	if err != nil {
		return err
	}

	tenantCriticalMap := make(map[string]map[string]*BatchedFinding)
	tenantAgg := make(map[string]map[string]map[string]int)
	tenantCount := make(map[string]int)

	for eventRows.Next() {
		var (
			id, accID, title, cluster, subjectName, aggregationKey, priority string
			subjectNamespace                                                 sql.NullString
			createdAt                                                        time.Time
		)
		if err := eventRows.Scan(&id, &accID, &title, &cluster, &subjectName,
			&subjectNamespace, &aggregationKey, &createdAt, &priority); err != nil {
			ctx.GetLogger().Error("error scanning event row", "error", err)
			continue
		}

		rule, ok := accountRules[accID]
		if !ok {
			continue
		}

		if !slices.ContainsFunc(rule.Severities, func(severity string) bool {
			return batchRuleMatchesPriority(severity, priority)
		}) {
			continue
		}

		tenantID := rule.TenantID
		if tenantAgg[tenantID] == nil {
			tenantAgg[tenantID] = make(map[string]map[string]int)
		}
		if tenantAgg[tenantID][accID] == nil {
			tenantAgg[tenantID][accID] = make(map[string]int)
		}
		tenantAgg[tenantID][accID][aggregationKey]++
		tenantCount[tenantID]++

		if priority == "HIGH" {
			if tenantCriticalMap[tenantID] == nil {
				tenantCriticalMap[tenantID] = make(map[string]*BatchedFinding)
			}
			existing, exists := tenantCriticalMap[tenantID][aggregationKey]
			if exists {
				existing.Count++
				if createdAt.After(existing.CreatedAt) {
					existing.ID, existing.Title, existing.Cluster = id, title, cluster
					existing.SubjectName, existing.AccountID = subjectName, accID
					if subjectNamespace.Valid {
						existing.SubjectNamespace = subjectNamespace.String
					} else {
						existing.SubjectNamespace = ""
					}
					existing.CreatedAt = createdAt
				}
			} else {
				ns := ""
				if subjectNamespace.Valid {
					ns = subjectNamespace.String
				}
				tenantCriticalMap[tenantID][aggregationKey] = &BatchedFinding{
					ID:               id,
					Title:            title,
					AggregationKey:   aggregationKey,
					Severity:         priority,
					Count:            1,
					Cluster:          cluster,
					SubjectName:      subjectName,
					SubjectNamespace: ns,
					AccountID:        accID,
					CreatedAt:        createdAt,
				}
			}
		}
	}
	if err := eventRows.Err(); err != nil {
		return err
	}

	accountsMap := make(map[string][]Account, len(accountRules))
	for accountID, rule := range accountRules {
		accountsMap[rule.TenantID] = append(accountsMap[rule.TenantID], Account{
			ID:          accountID,
			AccountName: rule.AccountName,
		})
	}

	for tenantID, accounts := range accountsMap {
		if tenantCount[tenantID] == 0 {
			continue
		}

		tenantInfo, err := tenant.GetTenant(ctx, tenantID)
		if err != nil {
			ctx.GetLogger().Error("error getting tenant info", "tenant", tenantID, "error", err)
			continue
		}

		// Distinct critical types before the top-5 cap, so the alert headline can
		// state the true count even though only the top few are rendered.
		criticalCount := len(tenantCriticalMap[tenantID])

		var topCriticalFindings []BatchedFinding
		if criticalMap := tenantCriticalMap[tenantID]; criticalMap != nil {
			allCritical := make([]*BatchedFinding, 0, len(criticalMap))
			for _, f := range criticalMap {
				allCritical = append(allCritical, f)
			}
			sort.Slice(allCritical, func(i, j int) bool {
				if allCritical[i].Count != allCritical[j].Count {
					return allCritical[i].Count > allCritical[j].Count
				}
				return allCritical[i].CreatedAt.After(allCritical[j].CreatedAt)
			})
			if len(allCritical) > 5 {
				allCritical = allCritical[:5]
			}
			topCriticalFindings = make([]BatchedFinding, len(allCritical))
			for i, f := range allCritical {
				topCriticalFindings[i] = *f
			}
		}

		payload := BatchedFindingsPayload{
			OrganizationID:     tenantID,
			OrganizationName:   tenantInfo.Name,
			Accounts:           AccountsDataD{Data: AccountsData{Accounts: accounts}},
			CriticalFindings:   topCriticalFindings,
			CriticalCount:      criticalCount,
			AggregatedFindings: tenantAgg[tenantID],
			TotalFindingsCount: tenantCount[tenantID],
			BatchStartTime:     start,
			BatchEndTime:       end,
		}

		message := map[string]any{
			"kind":       "notification",
			"type":       "batched_findings",
			"tenant_id":  tenantID,
			"source":     "hourly_batch",
			"parameters": payload,
		}

		ctx.GetLogger().Debug("Message payload prepared", "tenant", tenantID, "total", tenantCount[tenantID])
		if err := common.MqPublishNotification(ctx.GetContext(), message); err != nil {
			ctx.GetLogger().Error("error publishing batched findings message", "tenant", tenantID, "error", err)
		}
	}

	ctx.GetLogger().Info("Completed hourly events batch processing", "duration", time.Since(startTime))
	return nil
}
