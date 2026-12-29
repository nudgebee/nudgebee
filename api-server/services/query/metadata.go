package query

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/services/account"
	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/security"
	"nudgebee/services/tenant"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/samber/lo"
)

const traceIntegrationCacheTTL = 10 * time.Minute

// traceIntegrationCache caches GetDefaultTraceIntegrationType results per accountId
// with a TTL to avoid repeated DB lookups on every trace query.
var traceIntegrationCache = struct {
	sync.RWMutex
	entries map[string]traceIntCacheEntry
}{entries: make(map[string]traceIntCacheEntry)}

// InvalidateTraceIntegrationCache clears the trace integration lookup cache.
// Call this after any integration create/update/delete operation.
func InvalidateTraceIntegrationCache() {
	traceIntegrationCache.Lock()
	traceIntegrationCache.entries = make(map[string]traceIntCacheEntry)
	traceIntegrationCache.Unlock()
}

func init() {
	common.OnReplicaBroadcast(common.ChangeIntegration, common.ReplicaHandler{
		OnKeys: func(accountIds []string) {
			traceIntegrationCache.Lock()
			defer traceIntegrationCache.Unlock()
			for _, accountId := range accountIds {
				delete(traceIntegrationCache.entries, accountId)
			}
		},
		OnAll: InvalidateTraceIntegrationCache,
	})
}

type traceIntCacheEntry struct {
	value     string
	expiresAt time.Time
}

type TableType string

const (
	Aggregate TableType = "aggregate"
	Normal    TableType = "normal"
	Derived   TableType = "derived"
)

type ColumnDefinitionType string

const (
	ColumnDefinitionTypeString   ColumnDefinitionType = "string"
	ColumnDefinitionTypeInt      ColumnDefinitionType = "integer"
	ColumnDefinitionTypeFloat    ColumnDefinitionType = "float"
	ColumnDefinitionTypeDatetime ColumnDefinitionType = "datetime"
	ColumnDefinitionTypeList     ColumnDefinitionType = "list"
	ColumnDefinitionTypeMap      ColumnDefinitionType = "map"
	ColumnDefinitionTypeJson     ColumnDefinitionType = "json"
	ColumnDefinitionTypeBoolean  ColumnDefinitionType = "boolean"
)

type ColumnDefinition struct {
	Type         ColumnDefinitionType
	Def          string
	IsAggregated bool
	DefGenerator func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error)
	WhereDef     string
	// NumericCompareDef opts a string-typed column into ordered comparison (< <= > >=)
	// by supplying an explicit numeric projection of itself, e.g.
	// "toInt32OrZero(http_status_code)". Ordered operators on a string column are
	// otherwise rejected on purpose: comparing lexicographically against a value the
	// caller means numerically returns plausible wrong rows instead of an error. Set
	// this only where the column genuinely holds a number stored as text, and only the
	// ordered operators use it -- _eq/_like/label-values keep the string Def, so the
	// column's existing behaviour (and the UI built on it) is unchanged.
	NumericCompareDef string
}

// SnapshotColumn marks a table whose rows are states as of a period (levels
// such as open items or $/month), not things that happened in it. Its values
// may never be added across periods, so a chart or stat on it must bucket
// Column by exactly Unit.
type SnapshotColumn struct {
	Column string
	Unit   string
}

type TableDefinition struct {
	// Snapshot is set on a table of levels per period; see SnapshotColumn.
	Snapshot            *SnapshotColumn
	Columns             map[string]ColumnDefinition
	Type                TableType
	Source              database.DatabaseManagerType
	SourceGenerator     func(ctx *security.RequestContext, accountId string, request QueryRequest) database.DatabaseManagerType
	Def                 string
	DefGenerator        func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error)
	Name                string
	TenantIdColumnName  string
	AccountIdColumnName string
	NamespaceColumnName string
	// PermissionModule opts a table into dynamic-RBAC reads: a non-admin holding a
	// custom-role Read grant on this module reads the whole tenant's rows (tenant_id
	// filter only, no account restriction) — or, when the grant is account-scoped
	// (V798), only the granted accounts (via the ScopedAccountIdsForModule branch in
	// service.go, available when the table also has AccountIdColumnName). Set on
	// tenant-catalog tables (accounts/audits/notifications/integrations) AND on the
	// operational modules the product has deliberately made grantable tenant-wide
	// (events, tickets, ai_*, recommendations, insights, k8s — see the RBAC entries
	// in docs/architecture-decisions.md). Setting it on an account-scoped table
	// intentionally lets a tenant-global grant read cross-account rows, so add it
	// only for a module meant to be a tenant-level read persona; leaving it empty
	// keeps the table strictly built-in-role-gated. Module values must match
	// classifyAction in app/src/lib/permissionCatalog.ts.
	PermissionModule string
	UpdateFilters    func(ctx *security.RequestContext, request QueryRequest) (QueryRequest, error)
	// TenantWideReadable makes tenant-wide rows (account_id IS NULL) visible to
	// account-scoped roles. When true, the account-id restriction injected for
	// those roles becomes `account_id IN (...) OR account_id IS NULL` instead of
	// bare `account_id IN (...)`, so account users can still read tenant-level
	// configuration that has no owning account (e.g. feature flags). The tenant_id
	// clause still bounds the result. Leave false for tables whose NULL-account
	// rows are sensitive or global-only.
	TenantWideReadable bool
	// TenantWideOpenToAll lets ANY authenticated tenant member read this
	// table's tenant-wide rows (account_id IS NULL) with no module grant or
	// built-in role at all — for data that carries nothing account-scoped
	// (e.g. feature flags: every role has to read its own tenant's flags to
	// render feature-gated UI, hasFeatureAccess). An ungranted caller is
	// restricted to exactly those rows regardless of what their own request
	// asked for (service.go reuses accountScopeClause with zero accounts, the
	// same resolution an account-scoped role with no accounts gets) — which
	// only resolves to the NULL-account rows when TenantWideReadable is ALSO
	// true; without it the fallback silently returns zero rows instead, so set
	// both together. Requires AccountIdColumnName. Set this only when the
	// NULL-account rows themselves carry nothing sensitive or account-scoped
	// — same bar as GlobalCatalog below, one level narrower. This is strictly
	// more permissive than TenantWideReadable (it removes the grant
	// requirement entirely, not just widens an existing grant's reach), so
	// weigh it the same way: wrong on a sensitive table, right on a handful.
	TenantWideOpenToAll bool
	// GlobalCatalog marks a table that holds no tenant data (feature list,
	// anomaly types, alert-rule knowledge base), so any caller may read it
	// without a tenant filter. A table with no TenantIdColumnName that is not a
	// global catalog is readable only by a super admin or the server itself
	// (see ExecuteQuery). The set is pinned by TestGlobalCatalogTablesArePinned.
	GlobalCatalog bool
	// AccountScope, when set, replaces the account-id restriction applied to
	// account-scoped readers with a table-specific SQL predicate. It must build
	// SQL only from the quoted ids it is given. The result goes to the SQL
	// builder as a separate argument and never through QueryRequest, which
	// callers control.
	AccountScope func(accountIds []string, quote func(any) string) string
	// PostProcessRows, when set, rewrites the fetched rows in place before they
	// are returned (admin_get_integrations_v2 turns its integration_health inputs
	// into a verdict). It runs after the page is cut, so it sees at most one
	// page of rows.
	PostProcessRows func(ctx *security.RequestContext, rows []QueryRow)
	// ExtraAccountScope, when set, is ANDed with the normal account restriction
	// for account-scoped readers (it never replaces it, unlike AccountScope).
	// Applied only while feature_conversation_target_visibility_enabled is on.
	// userId is the caller's user id ("" when unknown). Like AccountScope it
	// must build SQL only from the quoted values it is given.
	ExtraAccountScope func(accountIds []string, userId string, quote func(any) string) string
	// LateProjectionAlias, when set, lets a plain list query pick its page of
	// rows before the select list is applied:
	//
	//	SELECT <columns> FROM (SELECT * FROM <def> WHERE … ORDER BY … LIMIT n) AS <alias> ORDER BY …
	//
	// Postgres evaluates cheap select-list expressions before a sort it has to
	// perform itself, so when no index provides the order, a cast of a large
	// json column is computed (and the value read from TOAST) for every row in
	// scope rather than for the page. Selecting the rows untouched and
	// projecting afterwards keeps that work to the page.
	//
	// The value is the name the page is exposed under. Set it only on a table
	// whose column Defs refer to the def's columns unqualified or through this
	// name. Requests it cannot serve are generated as before; see canProjectLate.
	LateProjectionAlias string
	// ScopedRowFilter, when set, is the last resort before Access Denied for a
	// caller with neither a tenant-wide nor an account-scoped grant for
	// PermissionModule: it lets the table define its OWN fallback scope from a
	// grant dimension the engine's generic account-restriction can't express —
	// e.g. a type-level or entry-level integrations.<type> custom-role grant,
	// which the query engine has no generic "scoped by X" support for the way
	// it does for accounts. Returns the extra WHERE clause to AND onto the
	// query and whether any such scope applies at all; reporting false denies
	// exactly as if this field were unset.
	ScopedRowFilter func(ctx *security.RequestContext) (QueryWhereClause, bool)

	// TransformRows, when set, rewrites the rows a query returns before they
	// leave the service: it runs on the page only, after the SQL, whatever the
	// request's shape. The audit tables use it to hide tenant ids (#43412).
	TransformRows func(ctx *security.RequestContext, rows []QueryRow) []QueryRow
}

var AzureTraceTableDefinition = map[string]ColumnDefinition{
	"trace_id": {
		Type: ColumnDefinitionTypeString,
		Def:  "operation_Id",
	},
	"timestamp": {
		Type: ColumnDefinitionTypeDatetime,
		Def:  "timestamp",
	},
	"http_status_code": {
		Type: ColumnDefinitionTypeString,
		Def:  "tostring(customMeasurements[\"http.status_code\"])",
	},
	"span_id": {
		Type: ColumnDefinitionTypeString,
		Def:  "id",
	},
	"name": {
		Type: ColumnDefinitionTypeString,
		Def:  "name",
	},
	"parent_span_id": {
		Type: ColumnDefinitionTypeString,
		Def:  "operation_ParentId",
	},
	"duration_ns": {
		Type: ColumnDefinitionTypeString,
		Def:  "duration",
	},
	"status_code": {
		Type: ColumnDefinitionTypeString,
		Def:  "resultCode",
	},
	"span_name": {
		Type: ColumnDefinitionTypeString,
		Def:  "name",
	},
	"resource": {
		Type: ColumnDefinitionTypeString,
		Def:  "tostring(customDimensions[\"service.name\"])",
	},
	"destination_workload_name": {
		Type: ColumnDefinitionTypeString,
		Def:  "tostring(customDimensions[\"destination.workload_name\"])",
	},
	"destination_workload_namespace": {
		Type: ColumnDefinitionTypeString,
		Def:  "tostring(customDimensions[\"destination.workload_namespace\"])",
	},
	"workload_name": {
		Type: ColumnDefinitionTypeString,
		Def:  "tostring(customDimensions[\"source.workload_name\"])",
	},
	"workload_namespace": {
		Type: ColumnDefinitionTypeString,
		Def:  "tostring(customDimensions[\"source.workload_namespace\"])",
	},
	"headers": {
		Type: ColumnDefinitionTypeString,
		Def:  "tostring(customDimensions[\"headers\"])",
	},
	"request_payload": {
		Type: ColumnDefinitionTypeString,
		Def:  "tostring(customDimensions[\"http.request_payload\"])",
	},
	"http_response": {
		Type: ColumnDefinitionTypeString,
		Def:  "tostring(customDimensions[\"http.response\"])",
	},
	"service_name": {
		Type: ColumnDefinitionTypeString,
		Def:  "tostring(customDimensions[\"service.name\"])",
	},
}

func GetDefaultTraceIntegrationType(context *security.RequestContext, accountId string) (string, error) {
	// Check cache first
	traceIntegrationCache.RLock()
	if entry, ok := traceIntegrationCache.entries[accountId]; ok {
		if time.Now().Before(entry.expiresAt) {
			traceIntegrationCache.RUnlock()
			return entry.value, nil
		}
		// Expired — evict the stale entry
		traceIntegrationCache.RUnlock()
		traceIntegrationCache.Lock()
		if e, exists := traceIntegrationCache.entries[accountId]; exists && time.Now().After(e.expiresAt) {
			delete(traceIntegrationCache.entries, accountId)
		}
		traceIntegrationCache.Unlock()
	} else {
		traceIntegrationCache.RUnlock()
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		context.GetLogger().Error("integrations: failed to get database manager", "error", err)
		return "", err
	}
	rows, err := dbms.Db.Queryx(`SELECT i.type
			FROM integrations i
			JOIN integrations_cloud_accounts ica
			ON i.id = ica.integration_id
			WHERE ica.cloud_account_id = $1
			AND ica.default_traces_provider = true
			LIMIT 1;`, accountId)
	if err != nil {
		context.GetLogger().Error("integrations: failed to get integration by config values", "error", err)
		return "", err
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			slog.Error("integrations: failed to close integration by config values result", "error", cerr)
		}
	}()
	integrationType := ""

	if rows.Next() {
		if err := rows.Scan(&integrationType); err != nil {
			return "", err
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	// Cache the result (including empty string)
	traceIntegrationCache.Lock()
	traceIntegrationCache.entries[accountId] = traceIntCacheEntry{
		value:     integrationType,
		expiresAt: time.Now().Add(traceIntegrationCacheTTL),
	}
	traceIntegrationCache.Unlock()

	return integrationType, nil
}

func GetTracesTableNames(ctx *security.RequestContext, accountId string) []string {
	agentDetails, err := account.GetAgentConnectionDetails(accountId)
	defaultTables := []string{account.AgentTraceTableConfigKey}
	if err != nil {
		ctx.GetLogger().Error("query: unable to identify traces table, returning default", "error", err)
		return defaultTables
	}
	traceTable := agentDetails.Features.TraceProviderConfig[account.AgentTraceTableConfigKey]
	if traceTable != nil {
		defaultTables[0] = traceTable.(string)
	}
	return defaultTables
}

// traceSourceExpr returns the SQL deriving the synthetic `trace_source` column for a traces
// table without materialized columns. Our own agent table (account.AgentTraceTableConfigKey,
// i.e. otel_traces) carries the instrumentation scope in the ScopeName column the collector's
// clickhouse exporter writes; SpanAttributes['otel.scope.name'] is only populated by exporters
// predating that column, so both are matched. Third-party ClickHouse stores (Last9's
// otel.traces) keep the attribute-only form — they may not expose ScopeName at all, and an
// unknown identifier there would fail every trace query instead of just the eBPF filter.
func traceSourceExpr(tableName string) string {
	if tableName == account.AgentTraceTableConfigKey {
		return "CASE WHEN ScopeName = 'nudgebee-node-agent' OR SpanAttributes['otel.scope.name'] = 'nudgebee-node-agent' THEN 'ebpf' ELSE 'otel' END"
	}
	return "CASE WHEN SpanAttributes['otel.scope.name'] = 'nudgebee-node-agent' THEN 'ebpf' ELSE 'otel' END"
}

// DestinationZoneExpr reads a span's destination zone straight from SpanAttributes, for accounts
// whose otel_traces has no materialized destination_workload_zone column. nudgebee/node-agent
// emits the key misspelled ("availablity"), and the agent builds its materialized column from that
// same spelling, so the misspelled key is the one live spans carry. Do not correct the spelling
// here alone: #37036 did, and the column came back empty (#40498). The correct spelling is the
// fallback, so an agent that later fixes the key keeps working.
const DestinationZoneExpr = "CASE WHEN mapContains(SpanAttributes, 'destination.cloud.availablity_zone') THEN SpanAttributes['destination.cloud.availablity_zone'] ELSE SpanAttributes['destination.cloud.availability_zone'] END"

// TraceResourceExpr reads a span's resource straight from SpanAttributes, for accounts whose
// otel_traces has no materialized resource column. It must match the agent's materialized
// definition (nudgebee/k8s-agent runner/pkg/clickhouse/schema.go). http.url comes before url.full:
// nudgebee/node-agent puts the templated path in http.url so trace groups don't split per ID, and
// keeps the raw URL in url.full. OTel SDKs on semconv >= 1.21 send only url.full, so without the
// last arm their client spans had no resource. The query string is cut so tokens are not shown.
const TraceResourceExpr = "CASE WHEN mapContains(SpanAttributes, 'db.statement') THEN SpanAttributes['db.statement'] WHEN SpanAttributes['http.url'] != '' THEN SpanAttributes['http.url'] ELSE cutQueryStringAndFragment(SpanAttributes['url.full']) END"

func GetTracesProviderAndUrl(ctx *security.RequestContext, accountId string) (string, string, bool) {
	agentDetails, err := account.GetAgentConnectionDetails(accountId)
	traceProvider := "otel_clickhouse"
	traceProviderConfig := "otel_clickhouse"
	hasMaterializedColumn := false
	if err != nil {
		ctx.GetLogger().Error("query: unable to identify traces provider, returning default 'otel_clickhouse'", "error", err)
		return traceProvider, traceProviderConfig, hasMaterializedColumn
	}
	if agentDetails.Features.TraceProvider != nil {
		traceProvider = *agentDetails.Features.TraceProvider
	}
	if agentDetails.Features.TracesUrl != nil {
		traceProviderConfig = *agentDetails.Features.TracesUrl
	}
	if config := agentDetails.Features.TraceProviderConfig; config != nil {
		if val, ok := config["hasMaterializedColumn"].(bool); ok {
			hasMaterializedColumn = val
		} else {
			hasMaterializedColumn = false
		}
	}
	return traceProvider, traceProviderConfig, hasMaterializedColumn
}

func TracesConfigured(accountId string) bool {
	agentDetails, err := account.GetAgentConnectionDetails(accountId)
	if err != nil {
		return false
	}
	f := agentDetails.Features
	return f.TracesEnabled != nil && *f.TracesEnabled && f.TracesUrl != nil && *f.TracesUrl != ""
}

func getSource(tableName string) database.DatabaseManagerType {
	if tableName == "ticket_groupings_v2" || tableName == "spend_groupings_v2" || tableName == "event_groupings_v2" || tableName == "events_v2" || tableName == "k8s_metrics_groupings_v2" || tableName == "metric_groupings_v2" || tableName == "dw_query_groupings_v2" || tableName == "event_rules_groupings_v2" || tableName == "slo_report_groupings_v2" || tableName == "autooptimize_aggregate" {
		return database.Metastore
	}

	if config.Config.ClickhouseEnabled {
		return database.Warehouse
	}
	return database.Metastore
}

func getSourceByAccountId(ctx *security.RequestContext, accountId string) database.DatabaseManagerType {
	agentDetails, err := account.GetAgentConnectionDetails(accountId)
	if err != nil {
		ctx.GetLogger().Error("query: unable to identify traces table, returning default", "error", err)
		return database.AgentWarehouse
	}
	if agentDetails.Features.TraceProvider != nil && *agentDetails.Features.TraceProvider == "bigquery" {
		return database.AgentWarehouseBigQuery
	}
	// if prometheus url contains "chronosphere", use chronosphere
	if agentDetails.Features.PrometheusUrl != nil && strings.Contains(*agentDetails.Features.PrometheusUrl, "chronosphere") {
		return database.AgentWarehouseChronosphere
	}
	integrationType, err := GetDefaultTraceIntegrationType(ctx, accountId)
	if err != nil {
		ctx.GetLogger().Error("query: unable to identify traces table, returning default", "error", err)
		return database.AgentWarehouse
	}
	if integrationType == "azure_app_insights" {
		return database.AzureMonitoring
	}

	return database.AgentWarehouse
}

func getColumnDefinitionValue(traceProvider string, colName string) string {
	if traceProvider == "otel_clickhouse" && colName == "p99_latency" {
		return "quantile(0.99)(duration_ns)"
	} else if traceProvider == "otel_clickhouse" && colName == "p95_latency" {
		return "quantile(0.95)(duration_ns)"
	} else if traceProvider == "otel_clickhouse" && colName == "p50_latency" {
		return "quantile(0.50)(duration_ns)"
	} else if traceProvider == "bigquery" && colName == "p50_latency" {
		return "APPROX_QUANTILES(duration_ns, 100)[OFFSET(50)]"
	} else if traceProvider == "bigquery" && colName == "p95_latency" {
		return "APPROX_QUANTILES(duration_ns, 100)[OFFSET(95)]"
	} else if traceProvider == "bigquery" && colName == "p99_latency" {
		return "APPROX_QUANTILES(duration_ns, 100)[OFFSET(99)]"
	}
	return ""
}

// chronoStringMatchMap maps internal operators to Chronosphere's string match types.
var chronoStringMatchMap = map[BinaryWhereClauseType]string{
	Eq:    "EXACT",
	Nq:    "EXACT_NEGATION",
	In:    "IN",
	NotIn: "NOT_IN",
	Like:  "REGEX",
	NLike: "REGEX_NEGATION",
}

// chronoNumericComparisonMap maps internal operators to Chronosphere's numeric comparison types.
var chronoNumericComparisonMap = map[BinaryWhereClauseType]string{
	Eq:  "EQUAL",
	Nq:  "NOT_EQUAL",
	Gt:  "GREATER_THAN",
	Gte: "GREATER_THAN_OR_EQUAL",
	Lt:  "LESS_THAN",
	Lte: "LESS_THAN_OR_EQUAL",
}

// appendTagFilter is a helper function that creates and appends a correctly formatted
// tag filter to the params map based on the key, operator, and value.
func appendTagFilter(params map[string]any, key string, op BinaryWhereClauseType, value any) {
	// Ensure tag_filters slice exists and is of the correct type.
	if _, ok := params["tag_filters"]; !ok {
		params["tag_filters"] = []map[string]any{}
	}
	tagFilters, ok := params["tag_filters"].([]map[string]any)
	if !ok {
		// If it exists but is the wrong type, we cannot proceed.
		// In a real application, you should log this error.
		return
	}

	tagFilter := map[string]any{"key": key}

	// Case 1: Handle numeric values
	if numValue, isNumeric := convertToNumeric(value); isNumeric {
		if comparison, supported := chronoNumericComparisonMap[op]; supported {
			tagFilter["numeric_value"] = map[string]any{
				"comparison": comparison,
				"value":      numValue,
			}
		} else {
			return // Operator not supported for numeric types
		}
		// Case 2: Handle string values
	} else {
		if matchType, supported := chronoStringMatchMap[op]; supported {
			// Special handling for IN and NOT_IN, which require an array of strings
			if op == In || op == NotIn {
				if values, isSlice := value.([]any); isSlice {
					strValues := make([]string, len(values))
					for i, v := range values {
						strValues[i] = fmt.Sprintf("%v", v)
					}
					tagFilter["value"] = map[string]any{
						"match":     matchType,
						"in_values": strValues,
					}
				} else {
					return // IN/NOT_IN requires a slice value
				}
			} else {
				// Handle standard string comparisons (EXACT, REGEX, etc.)
				tagFilter["value"] = map[string]any{
					"match": matchType,
					"value": fmt.Sprintf("%v", value),
				}
			}
		} else {
			return // Operator not supported for string types
		}
	}

	params["tag_filters"] = append(tagFilters, tagFilter)
}

func ExtractChronosphereParams(request QueryRequest) map[string]any {
	params := map[string]any{
		"query_type": "SERVICE_OPERATION",
	}

	// Extract time range from filters or use defaults (expanded range for better data availability)
	now := time.Now()
	params["start_time"] = now.Add(-15 * time.Minute).Format(time.RFC3339) // 15 mins ago
	params["end_time"] = now.Format(time.RFC3339)

	// Propagate the caller's row limit so the source can bound the result set.
	// Without this, chronosphere trace queries are unbounded and a single
	// workload query can return tens of thousands of spans.
	if request.Limit > 0 {
		params["limit"] = request.Limit
	}

	// Extract service and other parameters from WHERE clause
	extractFromBinaryClause := func(binary BinaryWhereClause) {
		for column, conditions := range binary {
			for condType, value := range conditions {
				switch column {
				case "service", "workload_name":
					if condType == Eq {
						params["service"] = value
					}
				case "start_time", "timestamp":
					switch condType {
					case Gte:
						params["start_time"] = value
					case Lte:
						params["end_time"] = value
					case Between:
						// Handle _between format: {"_gte": "start", "_lte": "end"}
						if betweenMap, ok := value.(map[string]any); ok {
							if startTime, hasStart := betweenMap["_gte"]; hasStart {
								params["start_time"] = startTime
							}
							if endTime, hasEnd := betweenMap["_lte"]; hasEnd {
								params["end_time"] = endTime
							}
						}
					}
				case "end_time":
					if condType == Lte {
						params["end_time"] = value
					}
				case "query_type":
					if condType == Eq {
						params["query_type"] = value
					}
				case "operation":
					if condType == Eq {
						params["operation"] = value
					}
				case "resource":
					appendTagFilter(params, "http.url", condType, value)
				case "span_name":
					appendTagFilter(params, "cumulative_tag", condType, value)
				case "trace_id", "trace_ids":
					if condType == In || condType == Eq {
						if traceIdsList, ok := value.([]any); ok {
							strTraceIds := make([]string, len(traceIdsList))
							for i, id := range traceIdsList {
								strTraceIds[i] = fmt.Sprintf("%v", id)
							}
							params["trace_ids"] = strTraceIds
						} else if traceIdsSlice, ok := value.([]string); ok {
							params["trace_ids"] = traceIdsSlice
						} else {
							params["trace_ids"] = []string{fmt.Sprintf("%v", value)}
						}
					}
				case "spanattributes", "tags":
					var tagMap map[string]any
					if m, ok := value.(map[string]any); ok {
						tagMap = m
					} else if s, ok := value.(string); ok {
						// Attempt to unmarshal if the value is a JSON string
						_ = json.Unmarshal([]byte(s), &tagMap)
					}

					for k, v := range tagMap {
						appendTagFilter(params, k, condType, v)
					}
				}
			}
		}
	}

	// Process WHERE clause
	if len(request.Where.Binary) > 0 {
		extractFromBinaryClause(request.Where.Binary)
	}

	// Process AND clauses
	for _, andClause := range request.Where.And {
		if len(andClause.Binary) > 0 {
			extractFromBinaryClause(andClause.Binary)
		}
	}

	// Handle service parameter - Chronosphere API might not support "*" wildcard
	if service, exists := params["service"]; exists && service == "*" {
		// Remove wildcard service parameter - let Chronosphere query all services
		delete(params, "service")
	}

	// Set query_type to TRACE_IDS if trace_ids are provided
	if traceIds, exists := params["trace_ids"]; exists {
		if traceIdsList, ok := traceIds.([]string); ok && len(traceIdsList) > 0 {
			params["query_type"] = "TRACE_IDS"
		}
	}

	return params
}

// convertToNumeric tries to convert a value to a numeric type for Chronosphere tag filters
// Returns the numeric value and true if successful, otherwise false
func convertToNumeric(value any) (float64, bool) {
	switch v := value.(type) {
	case int:
		return float64(v), true
	case int8:
		return float64(v), true
	case int16:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	case uint:
		return float64(v), true
	case uint8:
		return float64(v), true
	case uint16:
		return float64(v), true
	case uint32:
		return float64(v), true
	case uint64:
		return float64(v), true
	case float32:
		return float64(v), true
	case float64:
		return v, true
	case string:
		// Try to parse string as number
		if numVal, err := strconv.ParseFloat(v, 64); err == nil {
			return numVal, true
		}
		return 0, false
	default:
		return 0, false
	}
}

func GetNamespaceColumnDefForTraceProvider(ctx *security.RequestContext, accountId string) string {
	source := getSourceByAccountId(ctx, accountId)
	switch source {
	case database.AgentWarehouseChronosphere:
		// Return the column name that newChronosphereRows produces
		return "workload_namespace"
	case database.AgentWarehouseBigQuery:
		return "span.attributes.attributeMap.source_workload_namespace"
	default:
		return "CASE WHEN mapContains(SpanAttributes, 'source.workload_namespace') THEN SpanAttributes['source.workload_namespace'] WHEN mapContains(ResourceAttributes, 'k8s.namespace.name') THEN ResourceAttributes['k8s.namespace.name'] ELSE ResourceAttributes['service.namespace'] END"
	}
}

func GetServiceColumnDefForTraceProvider(ctx *security.RequestContext, accountId string) string {
	source := getSourceByAccountId(ctx, accountId)
	switch source {
	case database.AgentWarehouseChronosphere:
		// Return the column name that newChronosphereRows produces
		return "workload_name"
	case database.AgentWarehouseBigQuery:
		return "span.attributes.attributeMap.source_workload_name"
	default:
		return "CASE WHEN mapContains(SpanAttributes, 'source.workload_name') THEN SpanAttributes['source.workload_name'] WHEN mapContains(ResourceAttributes, 'k8s.deployment.name') THEN ResourceAttributes['k8s.deployment.name'] ELSE ResourceAttributes['service.name'] END"
	}
}

func GetSpanNameColumnDefForTraceProvider(ctx *security.RequestContext, accountId string) string {
	source := getSourceByAccountId(ctx, accountId)
	switch source {
	case database.AgentWarehouseChronosphere:
		// Return the column name that newChronosphereRows produces
		return "span_name"
	case database.AgentWarehouseBigQuery:
		return "span.displayName.value"
	default:
		return "SpanName"
	}
}

func GetDurationColumnDefForTraceProvider(ctx *security.RequestContext, accountId string) string {
	source := getSourceByAccountId(ctx, accountId)
	switch source {
	case database.AgentWarehouseChronosphere:
		// Return the column name that newChronosphereRows produces
		return "duration_ns"
	case database.AgentWarehouseBigQuery:
		return "TIMESTAMP_DIFF(span.endTime, span.startTime, MICROSECOND) * 1000"
	default:
		return "Duration"
	}
}

// Columns that depend on the event_duplicates JOIN for fingerprint_first_seen_at / fingerprint_event_count
var fingerprintDependentColumns = map[string]bool{
	"fingerprint_first_seen_at": true,
	"fingerprint_event_count":   true,
	"is_new_issue":              true,
	"count_new_issues":          true,
	"count_recurring_issues":    true,
	"count_new_issue_events":    true,
}

// Columns that depend on the analysed-events JOIN on event_groupings_v2.
//
// Kept separate from prDependentColumns (which serves a different table's
// pr_url/pr_title) because this one joins a PRE-AGGREGATED subquery:
// event_log_analysis holds one row per analysis_type per event, so joining it
// raw would multiply every event row by its stage count and silently inflate
// event_count, count_new_issues and every other aggregate in the same query.
// The subquery collapses to one row per (event, account) before the join.
var analysisDependentColumns = map[string]bool{
	"count_analysed_issues":     true,
	"first_analysed_at":         true,
	"minutes_to_first_analysis": true,
}

// Columns that depend on the event_log_analysis JOIN
var prDependentColumns = map[string]bool{
	"pr_url":   true,
	"pr_title": true,
}

// Columns that add the investigation-status join, keyed on the (fingerprint,
// account, aggregation_key) triple rather than event_id: analysis is cached per
// fingerprint, so a sibling event's run is what /investigate serves.
var investigationStatusDependentColumns = map[string]bool{
	"is_investigated": true,
}

// event_groupings_v2's investigation_queued reads the same lookup: a group whose
// analysis is already running is not shown as waiting.
var groupingInvestigationStatusColumns = map[string]bool{
	"is_investigated":      true,
	"investigation_queued": true,
}

// Columns that add the incident lookup (eim): the incident an event belongs to, read at
// query time from incident_members, so the Triage Inbox can fold an incident's alerts
// into one row. Nothing is stored on events: membership, merges and late attaches stay
// owned by incident_members.
var incidentFoldColumns = map[string]bool{
	"fold_key":                true,
	"incident_id":             true,
	"fold_incident_id":        true,
	"incident_title":          true,
	"incident_status":         true,
	"incident_cause":          true,
	"incident_proven_count":   true,
	"incident_possibly_count": true,
	"row_score":               true,
	"row_priority":            true,
	"row_subject_owner":       true,
	"row_subject_namespace":   true,
	"row_aggregation_key":     true,
	"row_fingerprint":         true,
	"row_event_id":            true,
	"row_title":               true,
	"fold_hidden_child":       true,
}

// IncidentMemberKeySQL is triage.incidentMemberKey in SQL: the alert name plus the
// workload it fired on, with pod and ReplicaSet hashes stripped, lower-cased. A
// difference between the two only leaves an alert unfolded; the parity test pins them.
const IncidentMemberKeySQL = `lower(btrim(coalesce(events.aggregation_key, ''))) || '|' || lower(btrim(coalesce(events.subject_namespace, ''))) || '|' ||
	coalesce(nullif(regexp_replace(lower(btrim(coalesce(events.subject_owner, ''))), '-[bcdfghjklmnpqrstvwxz0-9]{6,10}$', ''), ''),
		regexp_replace(lower(regexp_replace(btrim(coalesce(events.subject_name, '')), '-[bcdfghjklmnpqrstvwxz0-9]{6,10}-[bcdfghjklmnpqrstvwxz0-9]{5}$', '')), '-[bcdfghjklmnpqrstvwxz0-9]{6,10}$', ''))`

// Grouped-row expressions of the incident fold.
const (
	foldOwnerSQL      = "COALESCE(NULLIF(events.subject_owner, ''), events.subject_name, '')"
	foldIncidentIDSQL = "max(eim.incident_id::text)"
	// The incident's lead alert, as the Incidents tab picks it: a proven, non-chronic
	// member first, then any non-chronic one, then the highest score.
	foldLeadOrderSQL = "(coalesce(eim.inc_proven, false) AND NOT coalesce(eim.inc_chronic, false)) DESC, NOT coalesce(eim.inc_chronic, false) DESC, computed_score DESC NULLS LAST, events.created_at DESC"
)

// foldRowSQL is a row's value of expr: the lead alert's on an incident row, the newest
// event's otherwise.
func foldRowSQL(expr string) string {
	return "CASE WHEN " + foldIncidentIDSQL + " IS NULL THEN (array_agg(" + expr + " ORDER BY events.created_at DESC))[1]" +
		" ELSE (array_agg(" + expr + " ORDER BY " + foldLeadOrderSQL + "))[1] END"
}

// Columns that depend on the event_correlations same_incident JOINs
// (same-subject incident grouping, epic #34655).
var incidentDependentColumns = map[string]bool{
	"incident_leader_id":    true,
	"incident_member_count": true,
	// Aggregate forms for grouped (inbox) rows.
	"incident_group_size":      true,
	"is_incident_child":        true,
	"incident_group_leader_id": true,
	"fold_hidden_child":        true,
	"group_hidden_child":       true,
}

func whereReferencesColumns(where QueryWhereClause, cols map[string]bool) bool {
	for col := range where.Binary {
		if cols[col] {
			return true
		}
	}
	for _, c := range where.And {
		if whereReferencesColumns(c, cols) {
			return true
		}
	}
	for _, c := range where.Or {
		if whereReferencesColumns(c, cols) {
			return true
		}
	}
	if where.Not != nil {
		if whereReferencesColumns(*where.Not, cols) {
			return true
		}
	}
	return false
}

// incidentLeaderScanFilter turns a top-level incident_leader_id filter on
// events_v2 into a semi/anti-join on the link table. Left as a filter on the
// computed column, the leader lookup runs for every event in scope before a
// single row can be rejected; as a join the planner can start from the link
// index (members of one incident) or stop at the first page (folded list).
//
// IS [NOT] NULL is exactly "has no / any link", so that filter is dropped from
// the request. Equality keeps its outer filter: a child linked to two leaders
// reports only the lowest one, and the outer filter still enforces that.
//
// The filter is dropped wherever it sits in the _and chain, which
// extractFilterSQL avoids. That is safe here because the pushed-down predicate
// only ever removes rows of `events e` itself: every other filter on the
// request, including the tenant and account scope the security layer adds,
// still applies on top of it.
func incidentLeaderScanFilter(request *QueryRequest) string {
	filter, holder := locateBinaryFilter(&request.Where, "incident_leader_id")
	if holder == nil {
		return ""
	}
	const link = `SELECT 1 FROM event_correlations ecf
						WHERE ecf.correlation_type = 'same_incident'
							AND ecf.event_id = e.id
							AND ecf.cloud_account_id = e.cloud_account_id`
	if isNull, ok := filter[IsNull]; ok && len(filter) == 1 {
		// The request's filter maps are shared with the caller. Drop the
		// filter from a copy, so generating SQL from the same request a second
		// time still sees it.
		request.Where = cloneWhereClause(request.Where)
		_, holder = locateBinaryFilter(&request.Where, "incident_leader_id")
		delete(holder, "incident_leader_id")
		cleanEmptyAndClauses(&request.Where)
		if hasNoLeader, isBool := isNull.(bool); isBool && !hasNoLeader {
			return "EXISTS (" + link + ")"
		}
		return "NOT EXISTS (" + link + ")"
	}
	if eqVal, ok := filter[Eq]; ok {
		dialect := &postgresDialect{}
		return "EXISTS (" + link + `
							AND ecf.related_event_id = ` + dialect.QuoteLiteral(eqVal) + ")"
	}
	return ""
}

// cloneWhereClause copies a where clause down to its per-column filter maps, so
// a column's filter can be removed from the copy without touching the original.
// The operator maps inside are shared: nothing edits those.
func cloneWhereClause(where QueryWhereClause) QueryWhereClause {
	clone := QueryWhereClause{}
	if where.Binary != nil {
		clone.Binary = make(BinaryWhereClause, len(where.Binary))
		for column, filter := range where.Binary {
			clone.Binary[column] = filter
		}
	}
	for _, and := range where.And {
		clone.And = append(clone.And, cloneWhereClause(and))
	}
	for _, or := range where.Or {
		clone.Or = append(clone.Or, cloneWhereClause(or))
	}
	if where.Not != nil {
		not := cloneWhereClause(*where.Not)
		clone.Not = &not
	}
	return clone
}

// distinctArgsReference reports whether a count(DISTINCT ...) transformation on
// a requested column names any of cols in its args. For a count(*) column,
// generateColumnExpression rewrites those args to the named columns' Defs, so
// the request reads them even though the only column it names is the count
// (#39843). Only "distinct" args are column names; a date_unit's args are a
// unit and a period. On any other column the args are ignored when the SQL is
// built, so counting them here costs at most a join nothing reads.
func distinctArgsReference(columns []QueryColumn, cols map[string]bool) bool {
	for _, col := range columns {
		if col.Expr != "distinct" {
			continue
		}
		for _, arg := range col.Args {
			if cols[arg] {
				return true
			}
		}
	}
	return false
}

// requestReferencesColumns reports whether the request reads any of cols, by
// name or through a distinct count's args. It is the check for a DefGenerator
// deciding what its subquery must expose: anything it misses becomes a column
// the outer SELECT names and the subquery never produced.
func requestReferencesColumns(request QueryRequest, cols map[string]bool) bool {
	return requestNamesColumns(request, cols) || distinctArgsReference(request.Columns, cols)
}

// requestNamesColumns is the by-name half: the request selects, groups, orders
// or filters on one of cols itself. Use it where the question is which rows the
// request is about, not which columns must exist.
func requestNamesColumns(request QueryRequest, cols map[string]bool) bool {
	if len(request.Columns) == 0 {
		return true
	}
	for _, col := range request.Columns {
		if cols[col.Name] {
			return true
		}
	}
	for _, ob := range request.OrderBy {
		if cols[ob.Column] {
			return true
		}
	}
	for _, gb := range request.GroupBy {
		if cols[gb] {
			return true
		}
	}
	if whereReferencesColumns(request.Where, cols) {
		return true
	}
	if whereReferencesColumns(request.Having, cols) {
		return true
	}
	return false
}

// locateBinaryFilter finds filterName as a top-level equality/IN condition: first in
// where.Binary, then within the And-chain (recursively, since _and clauses can nest).
// It deliberately does NOT descend into Or or Not clauses — a filter nested under an
// OR/NOT branch is conditional, and hoisting it into an unconditional pushed-down
// "AND col = val" would change the query's meaning. Reads of a nil Binary map and a nil
// And slice are both safe (zero value / zero iterations). It returns the operator map and
// the Binary map that owns it so the caller can remove the entry only when it actually
// pushes it down.
func locateBinaryFilter(where *QueryWhereClause, filterName string) (map[BinaryWhereClauseType]any, BinaryWhereClause) {
	if filter, ok := where.Binary[filterName]; ok {
		return filter, where.Binary
	}
	for i := range where.And {
		if filter, holder := locateBinaryFilter(&where.And[i], filterName); holder != nil {
			return filter, holder
		}
	}
	return nil, nil
}

// extractFilterSQL extracts an equality/IN filter for the given column from request.Where,
// generates the SQL fragment (e.g. " AND col = 'val'" or " AND col IN ('a','b')"), and
// removes the filter from the request to avoid a redundant outer WHERE. It searches both
// request.Where.Binary and the And-chain: the security layer (service.go) and the frontend
// both emit filters as _and lists, so a filter this function is meant to push down is
// frequently found nested under _and rather than in the flat _binary map. Filters under
// Or/Not are left in place (see locateBinaryFilter). The sqlColumn parameter is the actual
// SQL column name to use in the generated fragment.
func extractFilterSQL(request *QueryRequest, filterName string, sqlColumn string) string {
	filter, holder := locateBinaryFilter(&request.Where, filterName)
	if holder == nil {
		return ""
	}
	sql := eqOrInFilterSQL(filter, sqlColumn)
	// Only drop the filter when it came from the top-level Binary map. A filter found
	// inside an _and clause is left in place so the outer WHERE keeps enforcing it, and
	// the pushed-down copy acts purely as a planner hint.
	//
	// This matters because extractFilterSQL is shared by ~14 DefGenerators, and not all
	// of them push into a subquery that constrains the same rows the outer filter would.
	// k8s_workloads_cloud_account_monitoring_v2 pushes account_id into the LEFT JOINed
	// event_count CTE while workload_list stays unscoped and the outer WHERE carries no
	// account predicate — so removing an account restriction there widens the result set
	// across accounts instead of narrowing it. The security layer (service.go) appends
	// exactly such tenant/account restrictions as _and clauses, which is why _and is the
	// dangerous case to delete from and the top-level map is not.
	//
	// (Deleting a top-level Binary filter is long-standing behaviour and is preserved
	// as-is. The same widening is possible through that path for a caller-supplied
	// account_id filter on that table, but it predates this function's _and support and
	// is left for a separate fix.)
	_, fromTopLevelBinary := request.Where.Binary[filterName]
	if sql != "" && fromTopLevelBinary {
		delete(holder, filterName)
	}
	return sql
}

// eqOrInFilterValues returns the values of an equality or IN filter, or nil
// when the filter has neither operator.
func eqOrInFilterValues(filter map[BinaryWhereClauseType]any) []any {
	if eqVal, ok := filter[Eq]; ok {
		return []any{eqVal}
	}
	inVal, ok := filter[In]
	if !ok {
		return nil
	}
	// The security layer's account scope is a []string; a client's IN list
	// decodes as []any.
	if ids, isStrings := inVal.([]string); isStrings {
		return lo.ToAnySlice(ids)
	}
	vals, _ := inVal.([]any)
	return vals
}

// eqOrInFilterSQL renders an equality or IN filter on sqlColumn as
// " AND col = 'v'" or " AND col IN ('a','b')", and "" for anything else.
func eqOrInFilterSQL(filter map[BinaryWhereClauseType]any, sqlColumn string) string {
	dialect := &postgresDialect{}
	if eqVal, ok := filter[Eq]; ok {
		return " AND " + sqlColumn + " = " + dialect.QuoteLiteral(eqVal)
	}
	vals := eqOrInFilterValues(filter)
	if len(vals) == 0 {
		return ""
	}
	quoted := make([]string, len(vals))
	for i, v := range vals {
		quoted[i] = dialect.QuoteLiteral(v)
	}
	return " AND " + sqlColumn + " IN (" + strings.Join(quoted, ",") + ")"
}

// PushdownFilterSQL renders the request's equality or IN filter on filterName
// (top level or in its _and chain) as " AND sqlColumn = 'v'" or
// " AND sqlColumn IN (...)", and leaves the filter in place for the outer
// WHERE. It is for a DefGenerator outside this package whose subquery must
// carry the tenant and account scope the security layer adds, such as one
// that computes a window function before the outer filters apply. Only
// canonical UUID values are pushed to a uuid column: comparing anything else
// with it would fail the query. "" when there is nothing to push.
func PushdownFilterSQL(request QueryRequest, filterName, sqlColumn string, uuidColumn bool) string {
	filter, holder := locateBinaryFilter(&request.Where, filterName)
	if holder == nil {
		return ""
	}
	vals := eqOrInFilterValues(filter)
	if len(vals) == 0 {
		return ""
	}
	for _, v := range vals {
		s, ok := v.(string)
		if !ok || (uuidColumn && !isUUID(s)) {
			return ""
		}
	}
	return eqOrInFilterSQL(filter, sqlColumn)
}

// cleanEmptyAndClauses recursively prunes empty QueryWhereClause nodes from where.And.
func cleanEmptyAndClauses(where *QueryWhereClause) {
	if where == nil || len(where.And) == 0 {
		return
	}
	active := make([]QueryWhereClause, 0, len(where.And))
	for i := range where.And {
		cleanEmptyAndClauses(&where.And[i])
		if len(where.And[i].Binary) > 0 || len(where.And[i].And) > 0 || len(where.And[i].Or) > 0 || where.And[i].Not != nil {
			active = append(active, where.And[i])
		}
	}
	where.And = active
}

// extractCategoryFilterSQL extracts equality/IN filter(s) for "category" from request.Where,
// generates the SQL fragment (e.g. " AND LOWER(it_filter.category) = 'database'"), and
// removes the filter from its owning Binary map, including inside _and clauses.
//
// Unlike extractFilterSQL (which leaves filters inside _and in place for outer WHERE
// enforcement because some DefGenerators push into loosely-scoped subqueries), category
// is NOT a declared column on the outer integrations relation and is fully constrained
// by the EXISTS subquery pushdown against integration_types. Leaving it in _and causes
// generateWhereClause to fail with "column category defined in where clause not found".
func extractCategoryFilterSQL(request *QueryRequest, sqlColumn string) string {
	if request == nil {
		return ""
	}
	dialect := &postgresDialect{}
	var parts []string
	for {
		filter, holder := locateBinaryFilter(&request.Where, "category")
		if holder == nil {
			break
		}
		if eqVal, ok := filter[Eq]; ok {
			parts = append(parts, " AND "+sqlColumn+" = "+dialect.QuoteLiteral(eqVal))
		} else if inVal, ok := filter[In]; ok {
			if vals, ok := inVal.([]any); ok && len(vals) > 0 {
				quoted := make([]string, len(vals))
				for i, v := range vals {
					quoted[i] = dialect.QuoteLiteral(v)
				}
				parts = append(parts, " AND "+sqlColumn+" IN ("+strings.Join(quoted, ",")+")")
			}
		}
		delete(holder, "category")
	}
	cleanEmptyAndClauses(&request.Where)
	return strings.Join(parts, "")
}

// renderFilterSQLForColumn is extractFilterSQL without the delete: it renders the
// eq/IN fragment against an arbitrary sqlColumn and leaves request.Where untouched.
// Must run before extractFilterSQL, which deletes the top-level filter this then
// can't locate.
func renderFilterSQLForColumn(request *QueryRequest, filterName string, sqlColumn string) string {
	if request == nil {
		return ""
	}
	dialect := &postgresDialect{}
	filter, holder := locateBinaryFilter(&request.Where, filterName)
	if holder == nil {
		return ""
	}
	if eqVal, ok := filter[Eq]; ok {
		return " AND " + sqlColumn + " = " + dialect.QuoteLiteral(eqVal)
	}
	if inVal, ok := filter[In]; ok {
		if vals, ok := inVal.([]any); ok && len(vals) > 0 {
			quoted := make([]string, len(vals))
			for i, v := range vals {
				quoted[i] = dialect.QuoteLiteral(v)
			}
			return " AND " + sqlColumn + " IN (" + strings.Join(quoted, ",") + ")"
		}
	}
	return ""
}

// recommendationTerminalStatuses are the statuses the recommendation dedupe
// window sorts last (the first key of its ORDER BY). The window SQL spells them
// out inline; TestRecommendationDedupe_TerminalStatusesMatchTheWindow fails if
// the two drift.
var recommendationTerminalStatuses = []string{"Archive", "Closed"}

// nonTerminalStatusPushdown returns a predicate that keeps terminal rows out of
// the recommendation dedupe window, or "" when dropping them is not safe.
//
// The window orders terminal rows after every other row of their partition, so
// removing them cannot change the rank of any row that is left. That is only
// useful to a request whose own status filter (top-level eq / in) returns no
// terminal row: the rows it returns, and their is_primary_recommendation, are
// then identical with or without the terminal rows in the window. Any other
// request gets "" and ranks the full set as before.
//
// This is not the request's status filter pushed down. That one also removes
// live competitors — a Dismissed row that outranks an Open one — and crowns the
// wrong row primary (#38469), so the status filter itself stays on the outer
// query.
//
// Written as ranges rather than NOT IN: a btree cannot serve "<>", so with NOT
// IN the scan still reads every row of the account and only the sort shrinks.
// With ranges idx_recommendation_tenant_account_status reaches the live rows
// directly. "x < v OR x > v" is exactly "x <> v" under a deterministic
// collation. Measured on a 387k-row account that is 77% archived, warm cache:
// 3.0s -> 0.6s and 112.7k -> 48.4k buffers (NOT IN: 1.0s, buffers unchanged).
// A NULL status ranks as live in the window, so it is kept.
func nonTerminalStatusPushdown(request *QueryRequest, sqlColumn string) string {
	if request == nil {
		return ""
	}
	filter, holder := locateBinaryFilter(&request.Where, "status")
	if holder == nil {
		return ""
	}
	var wanted []any
	if eqVal, ok := filter[Eq]; ok {
		wanted = []any{eqVal}
	} else if inVal, ok := filter[In]; ok {
		switch vals := inVal.(type) {
		case []any:
			wanted = vals
		case []string:
			for _, v := range vals {
				wanted = append(wanted, v)
			}
		}
	}
	// An empty IN list renders as "true" on the outer query: no filter at all.
	if len(wanted) == 0 {
		return ""
	}
	for _, v := range wanted {
		// Same rendering QuoteLiteral gives the outer filter's value.
		if slices.Contains(recommendationTerminalStatuses, fmt.Sprintf("%v", v)) {
			return ""
		}
	}
	dialect := &postgresDialect{}
	live := make([]string, len(recommendationTerminalStatuses))
	for i, status := range recommendationTerminalStatuses {
		literal := dialect.QuoteLiteral(status)
		live[i] = "(" + sqlColumn + " < " + literal + " OR " + sqlColumn + " > " + literal + ")"
	}
	return " AND (" + sqlColumn + " IS NULL OR (" + strings.Join(live, " AND ") + "))"
}

// VulnerabilityRecommendationSQL reconstructs the legacy recommendation.recommendation
// JSON shape (the one every consumer — frontend, LLM security tool, PR-prompt
// generator — was written against) from the deduplicated vulnerabilities row,
// for vm_package_vulnerability and image_scan rows. recAlias is the
// recommendation table's alias in the surrounding query. vulnAccessor is a
// prefix that reaches the joined vulnerabilities row's fields when
// concatenated directly with a field name (id, source, vuln_id,
// package_name, package_arch, package_type, severity, cvss_score,
// cvss_vector, description, data_source, details) — pass "v." for a real
// `LEFT JOIN vulnerabilities v ON v.id = recAlias.vulnerability_id` still in
// scope where this Def is embedded, or "r1.v_" when that join only happens
// inside an inner subquery/CTE and its columns were re-exposed at the outer
// level as sibling columns named v_id, v_source, v_vuln_id, etc. (needed
// wherever the surrounding query does `SELECT r.*, ...` — a bare join alias
// isn't visible past that subquery's boundary, but `r.*`'s sibling columns
// are).
//
// Falls back to the raw, un-reconstructed recAlias.recommendation whenever
// the vulnerabilities row's id IS NULL — covers both any row the migration's
// one-time backfill couldn't match (malformed historical JSON) and any other
// rule_name, which never gets a vulnerability_id and must pass through
// completely unchanged. Without this fallback, jsonb_build_object's
// NULL-valued keys for an unmatched row would silently overwrite real inline
// data with `null` on ||.
//
// package_version/InstalledVersion/fixed_version/FixedVersion/image_name stay
// out of the reconstructed object: the writers (vmpackage/persist.go,
// scan_orchestrator/parser_image_scan.go) already keep those directly in
// recAlias.recommendation — they're per-finding facts (which version is
// installed, which image), not properties of the CVE+package shared by every
// resource/image that has it, so they never lived on the vulnerabilities row.
//
// package.version falls back to the OLD nested {package:{version:...}} path
// (COALESCE) for any historical row the migration's JSON-trim step hasn't
// touched yet — package_version only exists as a flat key from this PR
// forward.
//
// image_scan's reconstructed 'Severity' is the mapped canonical form
// (Critical/High/.../Info, via trivySeverity) from vulnerabilities.severity,
// NOT the raw Trivy value (CRITICAL/HIGH/...) the pre-migration inline
// payload held — deliberate: severity is a property of the CVE+package, so
// it lives once on the shared row rather than per-finding. Known readers
// were checked and none hard-break (KubernetesSecurityDetails.jsx lowercases
// via toDsSeverityLevel for the icon, though it still displays the raw
// Severity string verbatim in one spot; github.go's formatCVELogs
// upper-cases), but any future `=== 'HIGH'` case-sensitive comparison
// against this key will stop matching — mapped form is intentional, not a
// bug. A rescan self-heals any row whose severity this changes; the
// migration's one-time backfill can also pick an arbitrary severity among
// historical duplicates for the same CVE+package.
//
// TODO(vulnerabilities-cleanup): the `v.id IS NULL` fallback branch — and the
// nested `{package,version}` arm of the package_version COALESCE below — must
// outlive V867. Three independent reasons:
//   - V867 is DDL only: it adds vulnerability_id but backfills nothing, because a
//     bulk backfill measured 1.2-3.1 ms/row and would hold ACCESS EXCLUSIVE on
//     recommendation for hours on a production-sized table. Every pre-existing
//     finding is unlinked the moment the column appears;
//   - rescans converge live findings within ~a week, but findings whose image or
//     host no longer exists never get rewritten, so unlinked rows are a permanent
//     supported state, not a transient window;
//   - V867 deliberately does not trim recommendation.recommendation, so the raw
//     payload is still the live source for all of those rows.
//
// Removing either arm is only conceivable after the deferred payload trim (see
// the TODO at the foot of the V867 migration) has run everywhere AND unlinked
// rows have been dealt with. vulnerability_fallback_test.go pins the contract, so
// deleting a guard fails a test rather than silently blanking CVE identity.
func VulnerabilityRecommendationSQL(recAlias, vulnAccessor string) string {
	r, v := recAlias, vulnAccessor
	return `CASE WHEN ` + v + `id IS NULL THEN ` + r + `.recommendation
		WHEN ` + v + `source = 'vm_package_vulnerability' THEN
			(` + r + `.recommendation - 'package_version') || jsonb_build_object(
				'vuln_id', ` + v + `vuln_id,
				'package', jsonb_build_object(
					'name', ` + v + `package_name,
					'version', COALESCE(` + r + `.recommendation->>'package_version', ` + r + `.recommendation#>>'{package,version}'),
					'arch', ` + v + `package_arch, 'type', ` + v + `package_type),
				'cvss_v3_score', ` + v + `cvss_score, 'cvss_v3_vector', ` + v + `cvss_vector,
				'kev', ` + v + `details->'kev', 'epss', ` + v + `details->'epss', 'risk', ` + v + `details->'risk',
				'advisory_ids', ` + v + `details->'advisory_ids', 'data_source', ` + v + `data_source,
				'fix_channel', ` + v + `details->'fix_channel',
				'description', ` + v + `description)
		WHEN ` + v + `source = 'image_scan' THEN
			` + r + `.recommendation || jsonb_build_object(
				'VulnerabilityID', ` + v + `vuln_id, 'PkgID', COALESCE(` + r + `.recommendation->'PkgID', ` + v + `details->'pkg_id'), 'PkgName', ` + v + `package_name,
				'Severity', ` + v + `severity, 'CVSS', ` + v + `details->'cvss', 'Title', ` + v + `details->'title',
				'Description', ` + v + `description, 'CweIDs', ` + v + `details->'cwe_ids', 'VendorIDs', ` + v + `details->'vendor_ids',
				'References', ` + v + `details->'references', 'PrimaryURL', ` + v + `details->'primary_url',
				'DataSource', ` + v + `details->'data_source', 'PublishedDate', ` + v + `details->'published_date',
				'LastModifiedDate', ` + v + `details->'last_modified_date', 'Status', ` + v + `details->'status',
				'SeveritySource', ` + v + `details->'severity_source', 'VendorSeverity', ` + v + `details->'vendor_severity',
				'PkgIdentifier', COALESCE(` + r + `.recommendation->'PkgIdentifier', ` + v + `details->'pkg_identifier'),
					'Layer', COALESCE(` + r + `.recommendation->'Layer', ` + v + `details->'layer'))
		ELSE ` + r + `.recommendation
		END`
}

// imageScanOnlyRuleNameFilter matches renderFilterSQLForColumn's rendering of
// an exact rule_name='image_scan' filter (Eq or single-value In), tolerant of
// whitespace so it doesn't silently stop matching if that helper's formatting
// changes -- see recommendation_groupings_v2's DefGenerator below.
var imageScanOnlyRuleNameFilter = regexp.MustCompile(`^\s*AND\s+r\.rule_name\s*(?:=\s*'image_scan'|IN\s*\(\s*'image_scan'\s*\))\s*$`)

var table_metadata = map[string]TableDefinition{
	"k8s_cluster_groupings_v2": {
		Type:   Normal,
		Source: database.Metastore,
		Name:   "k8s_cluster_groupings_v2",
		// Cluster catalog/summary backs the cluster picker — an accounts:Read
		// (or Write) grant reads it tenant-wide, the same accounts-catalog
		// exception as accounts_list/agent health. Per-cluster operational data
		// (pods/workloads/metrics) stays k8s-gated. Kept in sync with
		// permissionCatalog.ts MODULE_OVERRIDES.
		PermissionModule: "accounts",
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			accountFilter := extractFilterSQL(&request, "account_id", "ksn.cloud_account_id")
			// Build matching filters for workload and pod subqueries using same account
			workloadAccountFilter := strings.Replace(accountFilter, "ksn.cloud_account_id", "ksw.cloud_account_id", 1)
			podAccountFilter := strings.Replace(accountFilter, "ksn.cloud_account_id", "ksp.cloud_account_id", 1)

			def := `
		(
			SELECT
				ksn.cloud_account_id AS account_id,
				ksn.tenant_id,
				node_count,
				node_spot_count,
				node_cpu_capacity,
				node_cpu_allocatable,
				node_memory_capacity,
				node_memory_allocatable,
				workload_type_counts,
				pod_status_counts
			FROM (
				SELECT
					ksn.cloud_account_id,
					ksn.tenant_id,
					COUNT(*) AS node_count,
					SUM(CASE WHEN ksn.node_type = 'spot' THEN 1 ELSE 0 END) AS node_spot_count,
					SUM(ksn.cpu_capacity) AS node_cpu_capacity,
					SUM(ksn.cpu_allocatable) AS node_cpu_allocatable,
					SUM(ksn.memory_capacity) AS node_memory_capacity,
					SUM(ksn.memory_allocatable) AS node_memory_allocatable
				FROM
					k8s_nodes ksn
				WHERE
					ksn.is_active = TRUE` + accountFilter + `
				GROUP BY
					ksn.cloud_account_id,
					ksn.tenant_id
			) AS ksn
			JOIN (
				SELECT
					ksw.cloud_account_id,
					ksw.tenant_id,
					jsonb_object_agg(ksw.kind, workload_count) AS workload_type_counts
				FROM (
					SELECT
						ksw.cloud_account_id,
						ksw.tenant_id,
						ksw.kind,
						COUNT(*) AS workload_count
					FROM
						k8s_workloads ksw
					WHERE
						ksw.is_active` + workloadAccountFilter + `
					GROUP BY
						ksw.cloud_account_id,
						ksw.tenant_id,
						ksw.kind
				) AS ksw
				GROUP BY
					ksw.cloud_account_id,
					ksw.tenant_id
			) AS ksw
			USING (cloud_account_id, tenant_id)
			JOIN (
				-- Pods bucketed the way the pods table names them: the container
				-- reason where there is one, the phase otherwise. Counting the raw
				-- phase instead -- which this did until #36593 -- files every
				-- CrashLoopBackOff pod under "Running" and every ImagePullBackOff
				-- one under "Pending", so a cluster with broken pods reads healthy.
				SELECT
					ksp.cloud_account_id,
					ksp.tenant_id,
					jsonb_object_agg(ksp.status, status_count) AS pod_status_counts
				FROM (
					SELECT
						ksp.cloud_account_id,
						ksp.tenant_id,
						COALESCE(ksp.container_status, ksp.status) AS status,
						COUNT(*) AS status_count
					FROM
						k8s_pods ksp
					WHERE
						ksp.is_active` + podAccountFilter + `
					GROUP BY
						ksp.cloud_account_id,
						ksp.tenant_id,
						COALESCE(ksp.container_status, ksp.status)
				) AS ksp
				GROUP BY
					ksp.cloud_account_id,
					ksp.tenant_id
			) AS ksp
			USING (cloud_account_id, tenant_id)
		) as kcg2`
			return def, request, nil
		},
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
			},
			"node_count": {
				Type: ColumnDefinitionTypeInt,
			},
			"node_spot_count": {
				Type: ColumnDefinitionTypeInt,
			},
			"node_cpu_capacity": {
				Type: ColumnDefinitionTypeFloat,
			},
			"node_cpu_allocatable": {
				Type: ColumnDefinitionTypeFloat,
			},
			"node_memory_capacity": {
				Type: ColumnDefinitionTypeFloat,
			},
			"node_memory_allocatable": {
				Type: ColumnDefinitionTypeFloat,
			},
			"workload_type_counts": {
				Type: ColumnDefinitionTypeJson,
			},
			"pod_status_counts": {
				Type: ColumnDefinitionTypeJson,
			},
		},
	},
	"k8s_metrics_groupings_v2": {
		PermissionModule:    "k8s",
		Type:                Aggregate,
		Source:              getSource("k8s_metrics_groupings_v2"),
		Def:                 "cloud_resource_metrics",
		Name:                "k8s_metrics_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		NamespaceColumnName: "namespace_name",
		UpdateFilters: func(ctx *security.RequestContext, request QueryRequest) (QueryRequest, error) {
			metricsType := []string{}
			for _, c := range request.Columns {
				switch c.Name {
				case "cost":
					metricsType = append(metricsType, "totalCost")
				case "avg_efficiency", "max_efficiency":
					metricsType = append(metricsType, "totalEfficiency")
				case "avg_cpu_used", "max_cpu_used":
					metricsType = append(metricsType, "cpuCoreUsageAverage")
				case "avg_memory_used", "max_memory_used":
					metricsType = append(metricsType, "ramByteUsageAverage")
				case "avg_cpu_request", "max_cpu_request":
					metricsType = append(metricsType, "cpuCoreRequestAverage")
				case "avg_memory_request", "max_memory_request":
					metricsType = append(metricsType, "ramByteRequestAverage")
				case "avg_cpu_efficiency", "max_cpu_efficiency":
					metricsType = append(metricsType, "cpuEfficiency")
				case "avg_ram_efficiency", "max_ram_efficiency":
					metricsType = append(metricsType, "ramEfficiency")
				case "sum_ingress":
					metricsType = append(metricsType, "networkReceiveBytes")
				case "sum_egress":
					metricsType = append(metricsType, "networkTransferBytes")
				}
			}
			if len(metricsType) > 0 {
				request.Where.And = append(request.Where.And, QueryWhereClause{
					Binary: BinaryWhereClause{
						"metric": {
							In: metricsType,
						},
					},
				})
			}
			return request, nil
		},
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"workload_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags ->> 'controllerKind'",
			},
			"workload_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags ->> 'controller'",
			},
			"namespace_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags ->> 'namespace'",
			},
			"pod_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags ->> 'name'",
			},
			"node_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags ->> 'node'",
			},
			"workload_fqdn": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags ->> 'workload_fqdn'",
			},
			"pod_fqdn": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags ->> 'pod_fqdn'",
			},
			"timestamp": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"metric": {
				Type: ColumnDefinitionTypeString,
			},
			"cost": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(case when metric = 'totalCost' then value end)",
				IsAggregated: true,
			},
			"avg_efficiency": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(case when metric = 'totalEfficiency' then value end)",
				IsAggregated: true,
			},
			"max_efficiency": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(case when metric = 'totalEfficiency' then value end)",
				IsAggregated: true,
			},
			"avg_cpu_used": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(case when metric = 'cpuCoreUsageAverage' then value end)",
				IsAggregated: true,
			},
			"max_cpu_used": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(case when metric = 'cpuCoreUsageAverage' then value end)",
				IsAggregated: true,
			},
			"avg_memory_used": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(case when metric = 'ramByteUsageAverage' then value end)",
				IsAggregated: true,
			},
			"max_memory_used": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(case when metric = 'ramByteUsageAverage' then value end)",
				IsAggregated: true,
			},
			"avg_cpu_request": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(case when metric = 'cpuCoreRequestAverage' then value end)",
				IsAggregated: true,
			},
			"max_cpu_request": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(case when metric = 'cpuCoreRequestAverage' then value end)",
				IsAggregated: true,
			},
			"avg_memory_request": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(case when metric = 'ramByteRequestAverage' then value end)",
				IsAggregated: true,
			},
			"max_memory_request": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(case when metric = 'ramByteRequestAverage' then value end)",
				IsAggregated: true,
			},
			"avg_cpu_efficiency": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(case when metric = 'cpuEfficiency' then value end)",
				IsAggregated: true,
			},
			"max_cpu_efficiency": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(case when metric = 'cpuEfficiency' then value end)",
				IsAggregated: true,
			},
			"avg_ram_efficiency": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(case when metric = 'ramEfficiency' then value end)",
				IsAggregated: true,
			},
			"max_ram_efficiency": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(case when metric = 'ramEfficiency' then value end)",
				IsAggregated: true,
			},
			"sum_ingress": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(case when metric = 'networkReceiveBytes' then value end)",
				IsAggregated: true,
			},
			"sum_egress": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(case when metric = 'networkTransferBytes' then value end)",
				IsAggregated: true,
			},
		},
	},
	"metric_groupings_v2": {
		Type:                Aggregate,
		Source:              getSource("metric_groupings_v2"),
		Def:                 "cloud_resource_metrics",
		Name:                "metric_groupings_v2",
		PermissionModule:    "metrics",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_resource_id",
			},
			"metric": {
				Type: ColumnDefinitionTypeString,
				Def:  "metric",
			},
			"timestamp": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "timestamp",
			},
			"count_value": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
			"sum_value": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(value)",
				IsAggregated: true,
			},
			"avg_value": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(value)",
				IsAggregated: true,
			},
			"min_value": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "min(value)",
				IsAggregated: true,
			},
			"max_value": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(value)",
				IsAggregated: true,
			},
		},
	},
	"metrics_v2": {
		Type:                Normal,
		Def:                 "cloud_resource_metrics",
		Name:                "metrics_v2",
		Source:              getSource("metrics_v2"),
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "cloud_account_id",
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"cloud_account_id": {
				Type: ColumnDefinitionTypeString,
			},
			"cloud_resource_id": {
				Type: ColumnDefinitionTypeString,
			},
			"metric": {
				Type: ColumnDefinitionTypeString,
			},
			"metric_type": {
				Type: ColumnDefinitionTypeString,
			},
			"timestamp": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"value": {
				Type: ColumnDefinitionTypeFloat,
			},
			"tags": {
				Type: ColumnDefinitionTypeJson,
			},
		},
	},
	"event_groupings_v2": {
		// events:Read (or Write) reads the events surface tenant-wide — same
		// query-engine mechanism as audits/notifications/accounts-catalog. See
		// the [2026-07] events data-widening entry in docs/architecture-decisions.md.
		PermissionModule: "events",
		Type:             Aggregate,
		Source:           getSource("event_groupings_v2"),
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			from := "events"
			if requestReferencesColumns(request, fingerprintDependentColumns) {
				from += " LEFT JOIN event_duplicates ed ON ed.event_id = events.id AND ed.cloud_account_id = events.cloud_account_id"
			}
			if requestReferencesColumns(request, incidentDependentColumns) {
				// Same-subject incident grouping (#34655): the same incident
				// columns as events_v2, so grouped counts can filter/aggregate on
				// what the list filters on (children folded by default must fold
				// in the counts too).
				//
				// LATERAL, keyed per outer row, rather than a whole-table grouped
				// subquery — bounds cost to the outer result size instead of
				// event_correlations' total size.
				from += ` LEFT JOIN LATERAL (
					SELECT related_event_id
					FROM event_correlations
					WHERE correlation_type = 'same_incident'
						AND event_id = events.id
						AND cloud_account_id = events.cloud_account_id
					ORDER BY related_event_id
					LIMIT 1
				) ecl ON true`
				// Distinct ALERTS, not links. Group links join firings, so one alert firing repeatedly inside an incident contributes several rows
				// counting them would report an incident with two alerts in it
				// as having six members.
				from += ` LEFT JOIN LATERAL (
					SELECT count(DISTINCT me.fingerprint) AS incident_member_count
					FROM event_correlations ec
					JOIN events me ON me.id = ec.event_id AND me.cloud_account_id = ec.cloud_account_id
					WHERE ec.correlation_type = 'same_incident'
						AND ec.related_event_id = events.id
						AND ec.cloud_account_id = events.cloud_account_id
					HAVING count(*) > 0
				) ecc ON true`
			}
			// One row per analysed event, not per analysis stage. event_log_analysis
			// carries a row per analysis_type (summary / log_analysis /
			// investigation / detailed_response), so a raw join would return up to
			// four rows per event and multiply every other aggregate selected
			// alongside these columns.
			//
			// min(recorded_at) is the clock: time to FIRST completed stage is when a
			// reader could first see an explanation, which is what "time to
			// understand" means. Waiting for all four would measure pipeline depth
			// instead.
			//
			// Playbook updates and remediation planning requests are work-queue
			// rows, always COMPLETED and written whenever the work runs: they are
			// not an explanation of the event, so they never count as its analysis.
			if requestReferencesColumns(request, analysisDependentColumns) {
				from += ` LEFT JOIN (
					SELECT event_id, cloud_account_id, min(recorded_at) AS first_analysed_at
					FROM event_log_analysis
					WHERE status = 'COMPLETED' AND analysis_type NOT IN ('playbook_fold', 'remediation_planning')
					GROUP BY event_id, cloud_account_id
				) ela ON ela.event_id = events.id AND ela.cloud_account_id = events.cloud_account_id`
			}
			// LATERAL rather than a whole-table grouped subquery — the same
			// lookup events_v2 runs for is_investigated. The inner DISTINCT ON
			// picks the newest row per stage — V850 keeps history rows.
			// completion_ts is that newest stage's timestamp; is_investigated
			// compares it to created_at.
			// is_running: a stage of the newest run is still going, such as one
			// started from the investigate page while the alert waited in the queue.
			if requestReferencesColumns(request, groupingInvestigationStatusColumns) {
				from += ` LEFT JOIN LATERAL (
					SELECT count(*) FILTER (WHERE latest.status = 'COMPLETED') = 4 AS is_complete,
					       max(latest.ts) FILTER (WHERE latest.status = 'COMPLETED') AS completion_ts,
					       count(*) FILTER (WHERE latest.status = 'IN_PROGRESS') > 0 AS is_running
					FROM (
						SELECT DISTINCT ON (analysis_type)
						       status, coalesce(updated_at, recorded_at) AS ts
						FROM event_log_analysis
						WHERE event_fingerprint = events.fingerprint
							AND cloud_account_id = events.cloud_account_id
							AND event_aggregation_key = events.aggregation_key
							AND analysis_type IN ('summary', 'investigation', 'log_analysis', 'detailed_response')
						ORDER BY analysis_type, coalesce(updated_at, recorded_at) DESC
					) latest
					HAVING count(*) > 0
				) eia ON true`
			}
			// The incident this event fired in: an open or closed, unmerged incident whose
			// member has the event's key and whose lifetime covers the event (both on the
			// receive clock). A merged incident's left-behind rows are skipped; the survivor
			// holds the key. A firing after close belongs to no incident, as on the
			// Incidents tab. Index lookup on incident_members_key_idx per event.
			if requestReferencesColumns(request, incidentFoldColumns) {
				from += ` LEFT JOIN LATERAL (
					SELECT i.id AS incident_id, i.title AS inc_title, i.status AS inc_status, i.analysis->>'cause' AS inc_cause,
					       m.is_chronic AS inc_chronic,
					       i.analysis->'members' @> jsonb_build_array(jsonb_build_object('member_key', m.member_key, 'verdict', 'proven')) AS inc_proven,
					       (SELECT count(*) FROM jsonb_array_elements(i.analysis->'members') v WHERE v->>'verdict' = 'proven') AS inc_proven_count,
					       (SELECT count(*) FROM jsonb_array_elements(i.analysis->'members') v WHERE v->>'verdict' = 'possibly_related') AS inc_possibly_count
					FROM incident_members m
					JOIN incidents i ON i.id = m.incident_id AND i.tenant = events.tenant AND i.status <> 'merged'
					WHERE m.cloud_account_id = events.cloud_account_id
						AND m.member_key = ` + IncidentMemberKeySQL + `
						/* Only alerts the incident's analysis judged part of it (proven or possibly
						   related) leave the list; not judged and not part stay as their own rows. */
						AND (i.analysis->'members' @> jsonb_build_array(jsonb_build_object('member_key', m.member_key, 'verdict', 'proven'))
						  OR i.analysis->'members' @> jsonb_build_array(jsonb_build_object('member_key', m.member_key, 'verdict', 'possibly_related')))
						AND events.created_at >= i.started_at - INTERVAL '10 minutes'
						AND (i.closed_at IS NULL OR events.created_at <= i.closed_at)
					ORDER BY coalesce(i.closed_at, 'infinity'::timestamp)
					LIMIT 1
				) eim ON true`
			}
			return from, request, nil
		},
		Name:                "event_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		NamespaceColumnName: "subject_namespace",
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "events.id",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "events.tenant",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "events.cloud_account_id",
			},
			"cluster": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_resource_id",
			},
			"status": {
				Type: ColumnDefinitionTypeString,
			},
			"service_key": {
				Type: ColumnDefinitionTypeString,
			},
			"subject_node": {
				Type: ColumnDefinitionTypeString,
			},
			"subject_namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"subject_name": {
				Type: ColumnDefinitionTypeString,
			},
			"subject_type": {
				Type: ColumnDefinitionTypeString,
			},
			"subject_owner": {
				Type: ColumnDefinitionTypeString,
				// NULLIF before COALESCE: events.subject_owner is never NULL —
				// producers write '' when the subject has no owning workload
				// (nodes, cloud resources, alerts whose labels resolved no
				// owner), so a plain COALESCE returns '' and never reaches the
				// subject_name fallback the grouped-events view depends on.
				Def: "COALESCE(NULLIF(subject_owner, ''), subject_name, '')",
			},
			"priority": {
				Type: ColumnDefinitionTypeString,
			},
			"category": {
				Type: ColumnDefinitionTypeString,
			},
			"finding_type": {
				Type: ColumnDefinitionTypeString,
			},
			"aggregation_key": {
				Type: ColumnDefinitionTypeString,
			},
			"source": {
				Type: ColumnDefinitionTypeString,
			},
			"fingerprint": {
				Type: ColumnDefinitionTypeString,
				Def:  "events.fingerprint",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "events.created_at",
			},
			"starts_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "events.starts_at",
			},
			"ends_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			// When the source last delivered the alert (#44760). NULL on rows not
			// delivered since the column was added.
			"last_seen_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "events.last_seen_at",
			},
			"principal": {
				Type: ColumnDefinitionTypeString,
			},
			"title": {
				Type: ColumnDefinitionTypeString,
			},
			"finding_id": {
				Type: ColumnDefinitionTypeString,
			},
			"latest_event_id": {
				Type:         ColumnDefinitionTypeString,
				Def:          "(array_agg(events.id ORDER BY events.created_at DESC))[1]",
				IsAggregated: true,
			},
			"latest_computed_score": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "(array_agg(computed_score ORDER BY events.created_at DESC))[1]",
				IsAggregated: true,
			},
			"latest_score_factors": {
				Type:         ColumnDefinitionTypeJson,
				Def:          "(array_agg(score_factors ORDER BY events.created_at DESC))[1]",
				IsAggregated: true,
			},
			"latest_score_confidence": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "cast((array_agg(score_confidence ORDER BY events.created_at DESC))[1] as double precision)",
				IsAggregated: true,
			},
			"latest_computed_priority": {
				Type:         ColumnDefinitionTypeString,
				Def:          "(array_agg(computed_priority ORDER BY events.created_at DESC))[1]",
				IsAggregated: true,
			},
			// The source severity of the same newest event latest_computed_priority
			// reads its rank from. Severity changes within an issue as rank does, so
			// a count of issues by severity needs the one value per issue.
			"latest_priority": {
				Type:         ColumnDefinitionTypeString,
				Def:          "(array_agg(priority ORDER BY events.created_at DESC))[1]",
				IsAggregated: true,
			},
			"latest_nb_status": {
				Type:         ColumnDefinitionTypeString,
				Def:          "(array_agg(nb_status ORDER BY CASE nb_status WHEN 'ACTION_REQUIRED' THEN 1 WHEN 'OPEN' THEN 2 WHEN 'SNOOZED' THEN 3 WHEN 'ACKNOWLEDGED' THEN 4 WHEN 'INVESTIGATING' THEN 5 WHEN 'DUPLICATE' THEN 6 WHEN 'SUPPRESSED' THEN 7 WHEN 'DROPPED' THEN 8 WHEN 'RESOLVED' THEN 9 ELSE 10 END, events.created_at DESC))[1]",
				IsAggregated: true,
			},
			"latest_title": {
				Type:         ColumnDefinitionTypeString,
				Def:          "(array_agg(title ORDER BY events.created_at DESC))[1]",
				IsAggregated: true,
			},
			// Alerts of the row still waiting on the team (one per alert + workload, as the
			// Incidents tab counts them), so an incident row can say how much is left to triage.
			"open_alert_count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(DISTINCT " + IncidentMemberKeySQL + ") FILTER (WHERE nb_status IN ('OPEN', 'ACTION_REQUIRED'))",
				IsAggregated: true,
			},
			"latest_snoozed_until": {
				Type:         ColumnDefinitionTypeDatetime,
				Def:          "(array_agg(events.snoozed_until ORDER BY events.created_at DESC))[1]",
				IsAggregated: true,
			},
			"max_created_at": {
				Type:         ColumnDefinitionTypeDatetime,
				Def:          "max(events.created_at)",
				IsAggregated: true,
			},
			"min_created_at": {
				Type:         ColumnDefinitionTypeDatetime,
				Def:          "min(events.created_at)",
				IsAggregated: true,
			},
			"event_count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
			"count_subject_name": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(distinct subject_name)",
				IsAggregated: true,
			},
			"count_aggregation_key": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(distinct aggregation_key)",
				IsAggregated: true,
			},
			"distinct_status": {
				Type:         "json",
				Def:          "jsonb_agg(distinct status)::text",
				IsAggregated: true,
			},
			"distinct_priority": {
				Type:         "json",
				Def:          "jsonb_agg(distinct priority)::text",
				IsAggregated: true,
			},
			"distinct_aggregation_key": {
				Type:         "json",
				Def:          "jsonb_agg(distinct aggregation_key)::text",
				IsAggregated: true,
			},
			"distinct_subject_name": {
				Type:         "json",
				Def:          "jsonb_agg(distinct subject_name)::text",
				IsAggregated: true,
			},
			"distinct_subject_namespace": {
				Type:         "json",
				Def:          "jsonb_agg(distinct subject_namespace)::text",
				IsAggregated: true,
			},
			// The workloads a group's events fired on: a pod alert names the pod in
			// subject_name, so count_subject_name counts replicas, not workloads.
			"distinct_subject_owner": {
				Type:         "json",
				Def:          "jsonb_agg(distinct " + foldOwnerSQL + ")::text",
				IsAggregated: true,
			},
			"count_priority_high": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when priority = 'HIGH' then 1 end)",
				IsAggregated: true,
			},
			"count_priority_medium": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when priority = 'MEDIUM' then 1 end)",
				IsAggregated: true,
			},
			"count_priority_low": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when priority = 'LOW' then 1 end)",
				IsAggregated: true,
			},
			"count_priority_debug": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when priority = 'DEBUG' then 1 end)",
				IsAggregated: true,
			},
			"count_priority_info": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when priority = 'INFO' then 1 end)",
				IsAggregated: true,
			},
			"count_application_issues": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when aggregation_key in ('HighErrorCriticalLogs', 'ApplicationAPIFailures') and finding_type = 'issue' then 1 end)",
				IsAggregated: true,
			},
			"count_node_issues": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when subject_type = 'node'  and finding_type = 'issue' then 1 end)",
				IsAggregated: true,
			},
			"count_pod_issues": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when subject_type = 'pod' and aggregation_key not in ('HighErrorCriticalLogs', 'ApplicationAPIFailures')  and finding_type = 'issue' then 1 end)",
				IsAggregated: true,
			},
			"labels": {
				Type: ColumnDefinitionTypeJson,
			},
			"computed_score": {
				Type: ColumnDefinitionTypeInt,
			},
			"computed_priority": {
				Type: ColumnDefinitionTypeString,
			},
			"score_factors": {
				Type: ColumnDefinitionTypeJson,
			},
			"score_confidence": {
				Type: ColumnDefinitionTypeFloat,
			},
			"nb_status": {
				Type: ColumnDefinitionTypeString,
			},
			"snoozed_until": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"nb_status_changed_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"nb_status_changed_by": {
				Type: ColumnDefinitionTypeString,
			},
			"max_computed_score": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "max(computed_score)",
				IsAggregated: true,
			},
			"count_priority_p0": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when computed_priority = 'P0' then 1 end)",
				IsAggregated: true,
			},
			"count_priority_p1": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when computed_priority = 'P1' then 1 end)",
				IsAggregated: true,
			},
			"count_priority_p2": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when computed_priority = 'P2' then 1 end)",
				IsAggregated: true,
			},
			"count_priority_p3": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when computed_priority = 'P3' then 1 end)",
				IsAggregated: true,
			},
			"count_new_issues": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(DISTINCT CASE WHEN ed.absolute_first_seen_at > NOW() - INTERVAL '7 days' THEN events.fingerprint END)",
				IsAggregated: true,
			},
			// Raw (non-deduplicated) event count for the same "new issue" predicate as
			// count_new_issues/is_new_issue — matches what events_v2's is_new_issue filter
			// counts in the Events table, so the UI can show both numbers together.
			"count_new_issue_events": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(CASE WHEN ed.absolute_first_seen_at > NOW() - INTERVAL '7 days' THEN 1 END)",
				IsAggregated: true,
			},
			"count_recurring_issues": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(DISTINCT CASE WHEN ed.absolute_first_seen_at <= NOW() - INTERVAL '7 days' THEN events.fingerprint END)",
				IsAggregated: true,
			},
			"fingerprint_first_seen_at": {
				Type:         ColumnDefinitionTypeDatetime,
				Def:          "min(ed.absolute_first_seen_at)",
				IsAggregated: true,
			},
			// Coverage numerator. DISTINCT fingerprint so it shares the issue unit
			// with event_count's distinct transformation — dividing a per-event
			// numerator by a per-chain denominator is the exact mistake this
			// column exists to stop callers making.
			"count_analysed_issues": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(DISTINCT CASE WHEN ela.first_analysed_at IS NOT NULL THEN events.fingerprint END)",
				IsAggregated: true,
			},
			"first_analysed_at": {
				Type:         ColumnDefinitionTypeDatetime,
				Def:          "min(ela.first_analysed_at)",
				IsAggregated: true,
			},
			// Median, not mean: analysis latency has a long tail (a stuck chain
			// sitting for hours drags an average far past anything a reader would
			// recognise). Rows where the analysis predates the event are excluded
			// rather than clamped — a negative interval means the analysis came
			// from an earlier occurrence being reused, which is not this event's
			// time to understand.
			"minutes_to_first_analysis": {
				Type: ColumnDefinitionTypeFloat,
				Def: "percentile_cont(0.5) WITHIN GROUP (ORDER BY " +
					"CASE WHEN ela.first_analysed_at >= events.created_at " +
					"THEN EXTRACT(EPOCH FROM (ela.first_analysed_at - events.created_at)) / 60 END)",
				IsAggregated: true,
			},
			"fingerprint_event_count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "max(ed.occurrence_number)",
				IsAggregated: true,
			},
			"is_new_issue": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "CASE WHEN ed.absolute_first_seen_at > NOW() - INTERVAL '7 days' THEN true ELSE false END",
			},
			"incident_leader_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "ecl.related_event_id",
			},
			"incident_member_count": {
				Type: ColumnDefinitionTypeInt,
				Def:  "coalesce(ecc.incident_member_count, 0)",
			},
			// Row-level group signals for the Triage Inbox (#34655), read from
			// the row's newest event — the firing latest_event_id names and the
			// row's Investigate, priority and status act on. A group is the
			// alerts that fired together in one window, so each firing has its
			// own; a max or bool_or over the row showed the badge of some
			// earlier burst under the newest firing's time.
			"incident_group_size": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "(array_agg(coalesce(ecc.incident_member_count, 0) ORDER BY events.created_at DESC))[1]",
				IsAggregated: true,
			},
			"is_incident_child": {
				Type:         ColumnDefinitionTypeBoolean,
				Def:          "(array_agg(ecl.related_event_id IS NOT NULL ORDER BY events.created_at DESC))[1]",
				IsAggregated: true,
			},
			// eia.* (see the join in DefGenerator) is constant within a
			// fingerprint group; the >= reuses the analysis for events that
			// fired up to 24h after it, or any time before.
			"is_investigated": {
				Type:         ColumnDefinitionTypeBoolean,
				Def:          "bool_and(coalesce(eia.is_complete, false)) AND max(eia.completion_ts) >= max(events.created_at) - INTERVAL '24 hours'",
				IsAggregated: true,
			},
			// An event of the group waits in llm-server's work queue for its first
			// automatic investigation (#37948), and the group's analysis is not
			// already running (eia, see the join in DefGenerator). Rows that already
			// ran and wait for a retry don't count. The subquery is uncorrelated, so
			// Postgres reads the queue once per query; the table holds only work not
			// yet finished, and is empty where the queue is off.
			"investigation_queued": {
				Type: ColumnDefinitionTypeBoolean,
				Def: `coalesce(bool_or((events.cloud_account_id, events.id::text) IN (
					SELECT account_id, ref_id FROM llm_work_queue
					WHERE ref_type = 'event' AND source = 'investigation' AND status = 'waiting' AND claimed_at IS NULL)), false)
					AND NOT coalesce(bool_or(eia.is_running), false)`,
				IsAggregated: true,
			},
			// Incident fold (see incidentFoldColumns). fold_key is the row unit: one
			// incident, or the usual workload + alert + fingerprint when the event is in none.
			"fold_key": {
				Type: ColumnDefinitionTypeString,
				Def: "COALESCE('inc:' || eim.incident_id::text, 'fp:' || " + foldOwnerSQL +
					" || '|' || coalesce(events.subject_namespace, '') || '|' || coalesce(events.aggregation_key, '') || '|' || coalesce(events.fingerprint, ''))",
			},
			// Per event, for listing one incident's alerts.
			"incident_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "eim.incident_id::text",
			},
			"fold_incident_id": {
				Type:         ColumnDefinitionTypeString,
				Def:          foldIncidentIDSQL,
				IsAggregated: true,
			},
			"incident_title": {
				Type:         ColumnDefinitionTypeString,
				Def:          "max(eim.inc_title)",
				IsAggregated: true,
			},
			"incident_status": {
				Type:         ColumnDefinitionTypeString,
				Def:          "max(eim.inc_status)",
				IsAggregated: true,
			},
			"incident_cause": {
				Type:         ColumnDefinitionTypeString,
				Def:          "max(eim.inc_cause)",
				IsAggregated: true,
			},
			// Alerts as the Incidents tab counts them: one per alert + workload, not per pod.
			// The incident's alerts by verdict over its whole life, as the Incidents tab counts them.
			"incident_proven_count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "coalesce(max(eim.inc_proven_count), 0)",
				IsAggregated: true,
			},
			"incident_possibly_count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "coalesce(max(eim.inc_possibly_count), 0)",
				IsAggregated: true,
			},
			// An incident row reads as its lead alert (foldLeadOrderSQL); any other row as its newest event.
			"row_score": {
				Type:         ColumnDefinitionTypeInt,
				Def:          foldRowSQL("computed_score"),
				IsAggregated: true,
			},
			"row_priority": {
				Type:         ColumnDefinitionTypeString,
				Def:          foldRowSQL("computed_priority"),
				IsAggregated: true,
			},
			"row_subject_owner": {
				Type:         ColumnDefinitionTypeString,
				Def:          foldRowSQL(foldOwnerSQL),
				IsAggregated: true,
			},
			"row_subject_namespace": {
				Type:         ColumnDefinitionTypeString,
				Def:          foldRowSQL("events.subject_namespace"),
				IsAggregated: true,
			},
			"row_aggregation_key": {
				Type:         ColumnDefinitionTypeString,
				Def:          foldRowSQL("events.aggregation_key"),
				IsAggregated: true,
			},
			// The Triage Inbox's grouped view hides a row whose newest event is filed under
			// another alert's group (the "GROUPED" chip), as the Events tab's Grouped view does,
			// unless the row is an incident: an incident row is the group.
			"fold_hidden_child": {
				Type:         ColumnDefinitionTypeBoolean,
				Def:          "(" + foldIncidentIDSQL + " IS NULL AND coalesce((array_agg(ecl.related_event_id IS NOT NULL ORDER BY events.created_at DESC))[1], false))",
				IsAggregated: true,
			},
			// The same without the incident lookup, for tenants that have no incidents: the
			// row's newest event is filed under another alert's group.
			"group_hidden_child": {
				Type:         ColumnDefinitionTypeBoolean,
				Def:          "coalesce((array_agg(ecl.related_event_id IS NOT NULL ORDER BY events.created_at DESC))[1], false)",
				IsAggregated: true,
			},
			"row_event_id": {
				Type:         ColumnDefinitionTypeString,
				Def:          foldRowSQL("events.id::text"),
				IsAggregated: true,
			},
			"row_title": {
				Type:         ColumnDefinitionTypeString,
				Def:          foldRowSQL("events.title"),
				IsAggregated: true,
			},
			"row_fingerprint": {
				Type:         ColumnDefinitionTypeString,
				Def:          foldRowSQL("events.fingerprint"),
				IsAggregated: true,
			},
			// The event id the Grouped Alerts drill-down resolves the row's
			// group from: the newest event itself when it leads a group, else
			// the leader it is filed under, else NULL (the drill-down then falls
			// back to latest_event_id and shows no related alerts).
			"incident_group_leader_id": {
				Type: ColumnDefinitionTypeString,
				Def: "(array_agg(CASE WHEN ecc.incident_member_count > 0 THEN events.id::text " +
					"ELSE ecl.related_event_id::text END ORDER BY events.created_at DESC))[1]",
				IsAggregated: true,
			},
		},
	},
	"events_v2": {
		// events:Read (or Write) reads the events surface tenant-wide — same
		// query-engine mechanism as audits/notifications/accounts-catalog. See
		// the [2026-07] events data-widening entry in docs/architecture-decisions.md.
		PermissionModule: "events",
		Type:             Normal,
		Source:           getSource("events_v2"),
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			// Composable optional columns: each requested column family adds its
			// SELECT extras (and a JOIN, where it needs one) once, so families
			// combine without a combinatorial switch.
			//
			// The incident and investigation columns are subqueries in the
			// SELECT list, not joins. Postgres evaluates an expensive
			// select-list expression after ORDER BY and LIMIT, so a page of 20
			// rows runs each lookup 20 times; as joins they ran for every
			// event in scope before the sort. The cost returns for a request
			// that filters or sorts on one of these columns, which is why
			// incident_leader_id filters are rewritten below.
			var selects, joins []string
			var where string
			if requestReferencesColumns(request, prDependentColumns) {
				selects = append(selects,
					`ela.analysis::jsonb->'automated_fix_pr'->>'url' as pr_url`,
					`ela.analysis::jsonb->'automated_fix_pr'->>'title' as pr_title`)
				joins = append(joins, `LEFT JOIN event_log_analysis ela
					ON ela.event_id = e.id
					AND ela.analysis_type = 'log_analysis'
					AND ela.status = 'COMPLETED'
					AND ela.analysis LIKE '{%'
					AND ela.analysis::jsonb->'automated_fix_pr'->>'url' != ''`)
			}
			if requestReferencesColumns(request, fingerprintDependentColumns) {
				selects = append(selects, `ed.absolute_first_seen_at as fingerprint_first_seen_at`)
				joins = append(joins, `LEFT JOIN event_duplicates ed ON ed.event_id = e.id AND ed.cloud_account_id = e.cloud_account_id`)
			}
			if requestReferencesColumns(request, incidentDependentColumns) {
				// Same-subject incident grouping (#34655): a child's leader, and
				// a leader's member count. A child carrying links to two leaders
				// (concurrent-attach race) reports the lowest one.
				selects = append(selects,
					`(SELECT ec.related_event_id
						FROM event_correlations ec
						WHERE ec.correlation_type = 'same_incident'
							AND ec.event_id = e.id
							AND ec.cloud_account_id = e.cloud_account_id
						ORDER BY ec.related_event_id
						LIMIT 1) as incident_leader_id`,
					// Distinct alerts, not links — see the matching join above.
					`(SELECT count(DISTINCT me.fingerprint)
						FROM event_correlations ec
						JOIN events me ON me.id = ec.event_id AND me.cloud_account_id = ec.cloud_account_id
						WHERE ec.correlation_type = 'same_incident'
							AND ec.related_event_id = e.id
							AND ec.cloud_account_id = e.cloud_account_id) as incident_member_count`)
				if scanFilter := incidentLeaderScanFilter(&request); scanFilter != "" {
					where = "\n\t\t\t\tWHERE " + scanFilter
				}
			}
			if requestReferencesColumns(request, investigationStatusDependentColumns) {
				// Per list row this is an index range scan on
				// idx_event_log_analysis_fingerprint_account_agg_type (V850), so
				// cost stays flat as event_log_analysis grows. DISTINCT ON picks
				// the newest row per stage — V850 keeps history rows.
				selects = append(selects, `coalesce((
						SELECT count(*) FILTER (WHERE latest.status = 'COMPLETED') = 4
							AND max(latest.ts) FILTER (WHERE latest.status = 'COMPLETED') >= e.created_at - INTERVAL '24 hours'
						FROM (
							SELECT DISTINCT ON (ela.analysis_type)
							       ela.status, coalesce(ela.updated_at, ela.recorded_at) AS ts
							FROM event_log_analysis ela
							WHERE ela.event_fingerprint = e.fingerprint
								AND ela.cloud_account_id = e.cloud_account_id
								AND ela.event_aggregation_key = e.aggregation_key
								AND ela.analysis_type IN ('summary', 'investigation', 'log_analysis', 'detailed_response')
							ORDER BY ela.analysis_type, coalesce(ela.updated_at, ela.recorded_at) DESC
						) latest
					), false) as is_investigated`)
			}
			if len(selects) == 0 {
				return "events", request, nil
			}
			return `(SELECT e.*, ` + strings.Join(selects, ",\n\t\t\t\t") + `
				FROM events e ` + strings.Join(joins, "\n\t\t\t\t") + where + `) as events`, request, nil
		},
		Name:                "events_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		NamespaceColumnName: "subject_namespace",
		// The list selects labels and score_factors, both large json, and can
		// be sorted by a column no index orders (the triage score).
		LateProjectionAlias: "events",
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			// When the source last delivered the alert (#44760). NULL on rows not
			// delivered since the column was added.
			"last_seen_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"finding_id": {
				Type: ColumnDefinitionTypeString,
			},
			"title": {
				Type: ColumnDefinitionTypeString,
			},
			"description": {
				Type: ColumnDefinitionTypeString,
			},
			"source": {
				Type: ColumnDefinitionTypeString,
			},
			"aggregation_key": {
				Type: ColumnDefinitionTypeString,
			},
			"failure": {
				Type: ColumnDefinitionTypeString,
			},
			"finding_type": {
				Type: ColumnDefinitionTypeString,
			},
			"category": {
				Type: ColumnDefinitionTypeString,
			},
			"priority": {
				Type: ColumnDefinitionTypeString,
			},
			"subject_type": {
				Type: ColumnDefinitionTypeString,
			},
			"subject_name": {
				Type: ColumnDefinitionTypeString,
			},
			"subject_namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"subject_node": {
				Type: ColumnDefinitionTypeString,
			},
			"subject_owner": {
				Type: ColumnDefinitionTypeString,
			},
			"subject_owner_kind": {
				Type: ColumnDefinitionTypeString,
			},
			"service_key": {
				Type: ColumnDefinitionTypeString,
			},
			"cluster": {
				Type: ColumnDefinitionTypeString,
			},
			"ends_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"starts_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"fingerprint": {
				Type: ColumnDefinitionTypeString,
			},
			"evidences": {
				Type: ColumnDefinitionTypeString,
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_resource_id",
			},
			"status": {
				Type: ColumnDefinitionTypeString,
			},
			"principal": {
				Type: ColumnDefinitionTypeString,
			},
			"labels": {
				Type: ColumnDefinitionTypeJson,
			},
			"urgency": {
				Type: ColumnDefinitionTypeString,
			},
			"computed_score": {
				Type: ColumnDefinitionTypeInt,
			},
			"computed_priority": {
				Type: ColumnDefinitionTypeString,
			},
			"score_factors": {
				Type: ColumnDefinitionTypeJson,
			},
			"score_confidence": {
				Type: ColumnDefinitionTypeFloat,
			},
			"nb_status": {
				Type: ColumnDefinitionTypeString,
			},
			"snoozed_until": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"nb_status_changed_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"nb_status_changed_by": {
				Type: ColumnDefinitionTypeString,
			},
			"pr_url": {
				Type: ColumnDefinitionTypeString,
			},
			"pr_title": {
				Type: ColumnDefinitionTypeString,
			},
			// No Def: the LATERAL join in DefGenerator emits the aliased boolean.
			"is_investigated": {
				Type: ColumnDefinitionTypeBoolean,
			},
			"fingerprint_first_seen_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"is_new_issue": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "CASE WHEN fingerprint_first_seen_at > NOW() - INTERVAL '7 days' THEN true ELSE false END",
			},
			"incident_leader_id": {
				Type: ColumnDefinitionTypeString,
			},
			"incident_member_count": {
				Type: ColumnDefinitionTypeInt,
			},
		},
	},
	"dw_queries_v2": {
		Type:                Normal,
		Def:                 "dw_queries",
		Name:                "dw_queries_v2",
		Source:              getSource("dw_queries_v2"),
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
			},
			"tags": {
				Type: ColumnDefinitionTypeJson,
			},
			"database_name": {
				Type: ColumnDefinitionTypeString,
			},
			"db_username": {
				Type: ColumnDefinitionTypeString,
			},
			"query_type": {
				Type: ColumnDefinitionTypeString,
			},
			"query_exec_duration_micro": {
				Type: ColumnDefinitionTypeInt,
			},
			"bill_total_duration_micro": {
				Type: ColumnDefinitionTypeInt,
			},
			"bill_interval_from": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"bill_interval_to": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"bill": {
				Type: ColumnDefinitionTypeFloat,
			},
			"rpu": {
				Type: ColumnDefinitionTypeFloat,
			},
			"query_text": {
				Type: ColumnDefinitionTypeString,
			},
			"query_planning_duration_micro": {
				Type: ColumnDefinitionTypeInt,
			},
			"query_error_message": {
				Type: ColumnDefinitionTypeString,
			},
			"query_returned_rows": {
				Type: ColumnDefinitionTypeInt,
			},
			"query_returned_bytes": {
				Type: ColumnDefinitionTypeInt,
			},
			"query_usage_limit": {
				Type: ColumnDefinitionTypeString,
			},
			"query_transaction_id": {
				Type: ColumnDefinitionTypeString,
			},
			"query_session_id": {
				Type: ColumnDefinitionTypeString,
			},
			"query_status": {
				Type: ColumnDefinitionTypeString,
			},
			"query_result_cache_hit": {
				Type: ColumnDefinitionTypeBoolean,
			},
			"query_started_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"query_ended_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"query_id": {
				Type: ColumnDefinitionTypeString,
			},
			"query_queue_duration_micro": {
				Type: ColumnDefinitionTypeInt,
			},
			"query_normalized": {
				Type: ColumnDefinitionTypeString,
			},
			"query_normalized_md5": {
				Type: ColumnDefinitionTypeString,
			},
			"queue_provision_time": {
				Type: ColumnDefinitionTypeFloat,
			},
			"queue_repair_time": {
				Type: ColumnDefinitionTypeFloat,
			},
			"queue_overload_time": {
				Type: ColumnDefinitionTypeFloat,
			},
			"partitions_scanned": {
				Type: ColumnDefinitionTypeFloat,
			},
			"bytes_scanned": {
				Type: ColumnDefinitionTypeFloat,
			},
			"bytes_spilled_locally": {
				Type: ColumnDefinitionTypeFloat,
			},
			"bytes_spilled_remotely": {
				Type: ColumnDefinitionTypeFloat,
			},
			"transaction_block_time": {
				Type: ColumnDefinitionTypeFloat,
			},
			"table_names": {
				Type: "array",
			},
			"query_remote_ip": {
				Type: ColumnDefinitionTypeString,
			},
			"query_md5": {
				Type: ColumnDefinitionTypeString,
			},
			"warehouse_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags ->> 'warehouse_name'",
			},
		},
	},
	"dw_query_groupings_v2": {
		Type:                Aggregate,
		Source:              getSource("dw_query_groupings_v2"),
		Def:                 "dw_queries",
		Name:                "dw_query_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
			},
			"database_name": {
				Type: ColumnDefinitionTypeString,
			},
			"db_username": {
				Type: ColumnDefinitionTypeString,
			},
			"query_remote_ip": {
				Type: ColumnDefinitionTypeString,
			},
			"query_type": {
				Type: ColumnDefinitionTypeString,
			},
			"query_status": {
				Type: ColumnDefinitionTypeString,
			},
			"warehouse_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags ->> 'warehouse_name'",
			},
			"query_normalized": {
				Type: ColumnDefinitionTypeString,
			},
			"query_normalized_md5": {
				Type: ColumnDefinitionTypeString,
			},
			"query_text": {
				Type: ColumnDefinitionTypeString,
			},
			"query_started_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"query_exec_duration_micro": {
				Type: ColumnDefinitionTypeFloat,
			},
			"avg_query_exec_duration_micro": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(query_exec_duration_micro)",
				IsAggregated: true,
			},
			"max_query_exec_duration_micro": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(query_exec_duration_micro)",
				IsAggregated: true,
			},
			"sum_query_exec_duration_micro": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(query_exec_duration_micro)",
				IsAggregated: true,
			},
			"bill": {
				Type: ColumnDefinitionTypeFloat,
			},
			"avg_bill": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(bill)",
				IsAggregated: true,
			},
			"max_bill": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(bill)",
				IsAggregated: true,
			},
			"sum_bill": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(bill)",
				IsAggregated: true,
			},
			"bytes_spilled_locally": {
				Type: ColumnDefinitionTypeFloat,
			},
			"avg_bytes_spilled_locally": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(bytes_spilled_locally)",
				IsAggregated: true,
			},
			"max_bytes_spilled_locally": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(bytes_spilled_locally)",
				IsAggregated: true,
			},
			"sum_bytes_spilled_locally": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(bytes_spilled_locally)",
				IsAggregated: true,
			},
			"bytes_spilled_remotely": {
				Type: ColumnDefinitionTypeFloat,
			},
			"avg_bytes_spilled_remotely": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(bytes_spilled_remotely)",
				IsAggregated: true,
			},
			"max_bytes_spilled_remotely": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(bytes_spilled_remotely)",
				IsAggregated: true,
			},
			"sum_bytes_spilled_remotely": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(bytes_spilled_remotely)",
				IsAggregated: true,
			},
			"bytes_scanned": {
				Type: ColumnDefinitionTypeFloat,
			},
			"avg_bytes_scanned": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(bytes_scanned)",
				IsAggregated: true,
			},
			"max_bytes_scanned": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(bytes_scanned)",
				IsAggregated: true,
			},
			"sum_bytes_scanned": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(bytes_scanned)",
				IsAggregated: true,
			},
			"partitions_scanned": {
				Type: ColumnDefinitionTypeFloat,
			},
			"avg_partitions_scanned": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(partitions_scanned)",
				IsAggregated: true,
			},
			"max_partitions_scanned": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(partitions_scanned)",
				IsAggregated: true,
			},
			"sum_partitions_scanned": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(partitions_scanned)",
				IsAggregated: true,
			},
			"query_planning_duration_micro": {
				Type: ColumnDefinitionTypeFloat,
			},
			"avg_query_planning_duration_micro": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(query_planning_duration_micro)",
				IsAggregated: true,
			},
			"max_query_planning_duration_micro": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(query_planning_duration_micro)",
				IsAggregated: true,
			},
			"sum_query_planning_duration_micro": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(query_planning_duration_micro)",
				IsAggregated: true,
			},
			"query_queue_duration_micro": {
				Type: ColumnDefinitionTypeFloat,
			},
			"avg_query_queue_duration_micro": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(query_queue_duration_micro)",
				IsAggregated: true,
			},
			"max_query_queue_duration_micro": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(query_queue_duration_micro)",
				IsAggregated: true,
			},
			"sum_query_queue_duration_micro": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(query_queue_duration_micro)",
				IsAggregated: true,
			},
			"query_returned_bytes": {
				Type: ColumnDefinitionTypeFloat,
			},
			"avg_query_returned_bytes": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(query_returned_bytes)",
				IsAggregated: true,
			},
			"max_query_returned_bytes": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(query_returned_bytes)",
				IsAggregated: true,
			},
			"sum_query_returned_bytes": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(query_returned_bytes)",
				IsAggregated: true,
			},
			"query_returned_rows": {
				Type: ColumnDefinitionTypeFloat,
			},
			"avg_query_returned_rows": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(query_returned_rows)",
				IsAggregated: true,
			},
			"max_query_returned_rows": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(query_returned_rows)",
				IsAggregated: true,
			},
			"sum_query_returned_rows": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(query_returned_rows)",
				IsAggregated: true,
			},
			"rpu": {
				Type: ColumnDefinitionTypeFloat,
			},
			"avg_rpu": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(rpu)",
				IsAggregated: true,
			},
			"max_rpu": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(rpu)",
				IsAggregated: true,
			},
			"sum_rpu": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(rpu)",
				IsAggregated: true,
			},
			"max_query_started_at": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(query_started_at)",
				IsAggregated: true,
			},
			"min_query_started_at": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "min(query_started_at)",
				IsAggregated: true,
			},
			"query_count": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "count(*)",
				IsAggregated: true,
			},
			"db_username_list": {
				Type:         "list",
				Def:          "groupArray(distinct db_username)",
				IsAggregated: true,
			},
			"query_remote_ip_list": {
				Type:         "list",
				Def:          "groupArray(distinct query_remote_ip)",
				IsAggregated: true,
			},
			"database_name_list": {
				Type:         "list",
				Def:          "groupArray(distinct database_name)",
				IsAggregated: true,
			},
		},
	},
	"spends_v2": {
		Type:                Normal,
		Def:                 "spends",
		Name:                "spends_v2",
		Source:              getSource("spends_v2"),
		TenantIdColumnName:  "tenant",
		AccountIdColumnName: "cloud_account",
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
			},
			"date": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"amount": {
				Type: ColumnDefinitionTypeFloat,
			},
			"unit": {
				Type: ColumnDefinitionTypeString,
			},
			"business_unit": {
				Type: ColumnDefinitionTypeString,
			},
			"tenant": {
				Type: ColumnDefinitionTypeString,
			},
			"cloud_account": {
				Type: ColumnDefinitionTypeString,
			},
			"cloud_resource_id": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_service_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags -> 'nb_service_name' ->> 0",
			},
			"resource_region": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags -> 'nb_resource_region_code' ->> 0",
			},
			"resource_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags -> 'nb_resource_type' ->> 0",
			},
			"exclude_aggregate": {
				Type: ColumnDefinitionTypeBoolean,
			},
			"tags": {
				Type: ColumnDefinitionTypeJson,
			},
		},
	},
	"spend_groupings_v2": {
		// spend:Read — matches classifyAction("spend_groupings_v2") in
		// permissionCatalog.ts, which is also the gateway gate for the same-named
		// action. Without it a custom-role holder could pass the gateway and still
		// be denied by the engine, and the cost dashboards had no grant to ask for.
		PermissionModule:    "spend",
		Type:                Aggregate,
		Source:              getSource("spend_groupings_v2"),
		Def:                 "spends",
		Name:                "spend_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account",
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_resource_id",
			},
			"resource_service_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags -> 'nb_service_name' ->> 0",
			},
			"resource_region": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags -> 'nb_resource_region_code' ->> 0",
			},
			"resource_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "tags -> 'nb_resource_type' ->> 0",
			},
			"spend_date": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "date",
			},
			"exclude_aggregate": {
				Type: ColumnDefinitionTypeBoolean,
			},
			"amount": {
				Type: ColumnDefinitionTypeFloat,
			},
			"spend_amount": {
				Type:         ColumnDefinitionTypeFloat,
				IsAggregated: true,
				Def:          "sum(amount)",
			},
			"spend_count": {
				Type:         ColumnDefinitionTypeFloat,
				IsAggregated: true,
				Def:          "count(*)",
			},
			"resource_count": {
				Type:         ColumnDefinitionTypeFloat,
				IsAggregated: true,
				Def:          "count(distinct cloud_resource_id)",
			},
			"account_count": {
				Type:         ColumnDefinitionTypeFloat,
				IsAggregated: true,
				Def:          "count(distinct cloud_account)",
			},
			"currency_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "unit",
			},
		},
	},
	// An account's currency, for the currency symbol next to every cost figure.
	// Asked through spend_groupings_v2 this was `GROUP BY unit LIMIT 1`, and the
	// LIMIT only applies after grouping the account's whole spend history
	// (seconds on a large account). A Normal table has no GROUP BY, so
	// `limit: 1` stops at the first matching row. An account's spend rows all
	// carry the same unit.
	"spend_currency_v2": {
		PermissionModule:    "spend",
		Type:                Normal,
		Source:              database.Metastore,
		Def:                 "spends",
		Name:                "spend_currency_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account",
			},
			"exclude_aggregate": {
				Type: ColumnDefinitionTypeBoolean,
			},
			"currency_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "unit",
			},
		},
	},
	"spend_windows_v2": {
		PermissionModule:    "spend",
		Type:                Derived,
		Source:              database.Metastore,
		Name:                "spend_windows_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			return spendWindowsDef(request)
		},
		Columns: map[string]ColumnDefinition{
			"tenant_id":                 {Type: ColumnDefinitionTypeString},
			"account_id":                {Type: ColumnDefinitionTypeString},
			"currency_type":             {Type: ColumnDefinitionTypeString},
			"resource_service_name":     {Type: ColumnDefinitionTypeString},
			"data_through":              {Type: ColumnDefinitionTypeString},
			"mtd_spend":                 {Type: ColumnDefinitionTypeFloat},
			"mtd_charges":               {Type: ColumnDefinitionTypeFloat},
			"mtd_adjustments":           {Type: ColumnDefinitionTypeFloat},
			"mtd_credits":               {Type: ColumnDefinitionTypeFloat},
			"lm_same_period_spend":      {Type: ColumnDefinitionTypeFloat},
			"lm_full_spend":             {Type: ColumnDefinitionTypeFloat},
			"ytd_spend":                 {Type: ColumnDefinitionTypeFloat},
			"run_rate_daily":            {Type: ColumnDefinitionTypeFloat},
			"projected_month_end":       {Type: ColumnDefinitionTypeFloat},
			"change_vs_same_period_pct": {Type: ColumnDefinitionTypeFloat},
			"top_mover_service":         {Type: ColumnDefinitionTypeString},
			"top_mover_delta":           {Type: ColumnDefinitionTypeFloat},
			"service_rank":              {Type: ColumnDefinitionTypeInt},
			"share_of_account_pct":      {Type: ColumnDefinitionTypeFloat},
			"mtd_change":                {Type: ColumnDefinitionTypeFloat},
			"mover_rank":                {Type: ColumnDefinitionTypeInt},
		},
	},
	// The spend-by-tag tables (spend_tags_v2.go). Their filter columns carry no
	// Def: the outer WHERE reads them from the derived row.
	"spend_tag_keys_v2": {
		PermissionModule:    "spend",
		Type:                Derived,
		Source:              database.Metastore,
		Name:                "spend_tag_keys_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			return spendTagKeysDef(request)
		},
		Columns: map[string]ColumnDefinition{
			"tenant_id":     {Type: ColumnDefinitionTypeString},
			"account_id":    {Type: ColumnDefinitionTypeString},
			"currency_type": {Type: ColumnDefinitionTypeString},
			"tag_key":       {Type: ColumnDefinitionTypeString},
			"covered_spend": {Type: ColumnDefinitionTypeFloat},
			"value_count":   {Type: ColumnDefinitionTypeInt},
			"data_through":  {Type: ColumnDefinitionTypeString},
			// The bill the key is measured against (spendTagKeysDef).
			"providers":          {Type: ColumnDefinitionTypeString},
			"scope_spend":        {Type: ColumnDefinitionTypeFloat},
			"scope_accounts":     {Type: ColumnDefinitionTypeInt},
			"scope_data_through": {Type: ColumnDefinitionTypeString},
		},
	},
	"spend_tag_values_v2": {
		PermissionModule:    "spend",
		Type:                Derived,
		Source:              database.Metastore,
		Name:                "spend_tag_values_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			return spendTagValuesDef(request)
		},
		Columns: map[string]ColumnDefinition{
			"tenant_id":             {Type: ColumnDefinitionTypeString},
			"account_id":            {Type: ColumnDefinitionTypeString},
			"currency_type":         {Type: ColumnDefinitionTypeString},
			"tag_key":               {Type: ColumnDefinitionTypeString},
			"row_kind":              {Type: ColumnDefinitionTypeString},
			"tag_value":             {Type: ColumnDefinitionTypeString},
			"resource_service_name": {Type: ColumnDefinitionTypeString},
			"mtd_spend":             {Type: ColumnDefinitionTypeFloat},
			"lm_same_period_spend":  {Type: ColumnDefinitionTypeFloat},
			"resource_count":        {Type: ColumnDefinitionTypeInt},
			"data_through":          {Type: ColumnDefinitionTypeString},
		},
	},
	"spend_tag_resources_v2": {
		PermissionModule:    "spend",
		Type:                Derived,
		Source:              database.Metastore,
		Name:                "spend_tag_resources_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			return spendTagResourcesDef(request)
		},
		Columns: map[string]ColumnDefinition{
			"tenant_id":             {Type: ColumnDefinitionTypeString},
			"account_id":            {Type: ColumnDefinitionTypeString},
			"currency_type":         {Type: ColumnDefinitionTypeString},
			"tag_key":               {Type: ColumnDefinitionTypeString},
			"resource_service_name": {Type: ColumnDefinitionTypeString},
			"resource_id":           {Type: ColumnDefinitionTypeString},
			"resource_name":         {Type: ColumnDefinitionTypeString},
			"mtd_spend":             {Type: ColumnDefinitionTypeFloat},
		},
	},
	"audits_v2": {
		Type:                Normal,
		Source:              getSource("audits_v2"),
		Def:                 "audit",
		Name:                "audits_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		PermissionModule:    "audits",
		TransformRows:       hideTenantIdsInRows,
		UpdateFilters: func(ctx *security.RequestContext, request QueryRequest) (QueryRequest, error) {
			if binaryClause, ok := request.Where.Binary["username"]; ok {
				if usernameAny, ok := binaryClause[Eq]; ok {
					username := usernameAny.(string)
					var userId string
					if username == "SYSTEM" {
						userId = "00000000-0000-0000-0000-000000000000"
					} else {
						manager, err := database.GetDatabaseManager(database.Metastore)
						if err != nil {
							return request, err
						}
						err = manager.Db.Get(&userId, "SELECT id FROM users WHERE username = $1", username)
						if err != nil {
							return request, fmt.Errorf("user not found: %s", username)
						}
					}
					delete(request.Where.Binary, "username")
					request.Where.Binary["user_id"] = map[BinaryWhereClauseType]any{
						Eq: userId,
					}
				}
			}
			return request, nil
		},
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"user_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "user_id",
			},
			"username": {
				Type: ColumnDefinitionTypeString,
				Def:  "user_id",
			},
			"tenant_id": {
				Type:     ColumnDefinitionTypeString,
				Def:      auditTenantIdDef,
				WhereDef: auditTenantIdWhereDef,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_id",
			},
			"event_time": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"event_category": {
				Type: ColumnDefinitionTypeString,
			},
			"event_type": {
				Type: ColumnDefinitionTypeString,
			},
			// Tenant ids are returned as a placeholder, and sign-in and
			// tenant-switch state as null; the row keeps both (#43412).
			"event_prev_state": {
				Type: ColumnDefinitionTypeString,
				Def:  auditHiddenStateDef("event_prev_state"),
			},
			"event_state": {
				Type: ColumnDefinitionTypeString,
				Def:  auditHiddenStateDef("event_state"),
			},
			"event_actor": {
				Type: ColumnDefinitionTypeString,
			},
			"event_target": {
				Type:     ColumnDefinitionTypeString,
				Def:      auditRedactedDef("event_target"),
				WhereDef: "event_target",
			},
			"event_action": {
				Type: ColumnDefinitionTypeString,
			},
			"event_status": {
				Type: ColumnDefinitionTypeString,
			},
			"transaction_id": {
				Type: ColumnDefinitionTypeString,
			},
			"event_attr": {
				Type: ColumnDefinitionTypeJson,
				Def:  auditRedactedDef("event_attr"),
			},
		},
	},
	"audit_groupings_v2": {
		Type:                Aggregate,
		Source:              getSource("audit_groupings_v2"),
		Def:                 "audit",
		Name:                "audits_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		PermissionModule:    "audits",
		TransformRows:       hideTenantIdsInRows,
		UpdateFilters: func(ctx *security.RequestContext, request QueryRequest) (QueryRequest, error) {
			if binaryClause, ok := request.Where.Binary["username"]; ok {
				if usernameAny, ok := binaryClause[Eq]; ok {
					username := usernameAny.(string)
					var userId string
					if username == "SYSTEM" {
						userId = "00000000-0000-0000-0000-000000000000"
					} else {
						manager, err := database.GetDatabaseManager(database.Metastore)
						if err != nil {
							return request, err
						}
						err = manager.Db.Get(&userId, "SELECT id FROM users WHERE username = $1", username)
						if err != nil {
							return request, fmt.Errorf("user not found: %s", username)
						}
					}
					delete(request.Where.Binary, "username")
					request.Where.Binary["user_id"] = map[BinaryWhereClauseType]any{
						Eq: userId,
					}
				}
			}
			return request, nil
		},
		Columns: map[string]ColumnDefinition{
			"user_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "user_id",
			},
			"username": {
				Type: ColumnDefinitionTypeString,
				Def:  "user_id",
			},
			"tenant_id": {
				Type:     ColumnDefinitionTypeString,
				Def:      auditTenantIdDef,
				WhereDef: auditTenantIdWhereDef,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_id",
			},
			"event_time": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"event_category": {
				Type: ColumnDefinitionTypeString,
			},
			"event_type": {
				Type: ColumnDefinitionTypeString,
			},
			"event_actor": {
				Type: ColumnDefinitionTypeString,
			},
			"event_target": {
				Type:     ColumnDefinitionTypeString,
				Def:      auditRedactedDef("event_target"),
				WhereDef: "event_target",
			},
			"event_action": {
				Type: ColumnDefinitionTypeString,
			},
			"event_status": {
				Type: ColumnDefinitionTypeString,
			},
			"transaction_id": {
				Type: ColumnDefinitionTypeString,
			},
			"count": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"traces_v2": {
		Type: Normal,
		SourceGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) database.DatabaseManagerType {
			return getSourceByAccountId(ctx, accountId)
		},
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			source := getSourceByAccountId(ctx, accountId)
			if source == database.AgentWarehouseChronosphere {
				// For Chronosphere, this DefGenerator won't be called since we handle it in ExecuteQuery
				// But we need to return something to avoid errors during table validation
				return "SELECT 1", request, nil
			}

			tableName := GetTracesTableNames(ctx, accountId)[0]
			traceProvider, traceProviderUrl, hasMaterializedColumn := GetTracesProviderAndUrl(ctx, accountId)
			baseQuery := fmt.Sprintf(`(SELECT TraceId AS trace_id, SpanId AS span_id, ParentSpanId AS parent_span_id, workload_namespace, workload_name, Timestamp AS timestamp, StatusCode AS status_code, SpanName AS span_name, resource, Duration AS duration_ns, destination_workload_name, destination_workload_namespace, destination_name, headers, http_status_code, request_payload, http_response, trace_source, SpanAttributes as spanattributes FROM %s) AS traces_v2`, tableName)
			if !hasMaterializedColumn {
				baseQuery = fmt.Sprintf(`(SELECT TraceId AS trace_id, SpanId AS span_id, ParentSpanId AS parent_span_id, CASE WHEN mapContains(SpanAttributes, 'source.workload_namespace') THEN SpanAttributes['source.workload_namespace'] WHEN mapContains(ResourceAttributes, 'k8s.namespace.name') THEN ResourceAttributes['k8s.namespace.name'] ELSE ResourceAttributes['service.namespace'] END AS workload_namespace, CASE WHEN mapContains(SpanAttributes, 'source.workload_name') THEN SpanAttributes['source.workload_name'] WHEN mapContains(ResourceAttributes, 'k8s.deployment.name') THEN ResourceAttributes['k8s.deployment.name'] ELSE ResourceAttributes['service.name'] END AS workload_name, Timestamp AS timestamp, StatusCode AS status_code, SpanName AS span_name, `+TraceResourceExpr+` AS resource, Duration AS duration_ns, CASE WHEN mapContains(SpanAttributes, 'destination.workload_name') THEN SpanAttributes['destination.workload_name'] WHEN mapContains(ResourceAttributes, 'k8s.deployment.name') THEN ResourceAttributes['k8s.deployment.name'] WHEN mapContains(ResourceAttributes, 'service.name') THEN ResourceAttributes['service.name'] ELSE ResourceAttributes['net.peer.name'] END AS destination_workload_name, CASE WHEN mapContains(SpanAttributes, 'destination.workload_namespace') THEN SpanAttributes['destination.workload_namespace'] WHEN mapContains(ResourceAttributes, 'k8s.namespace.name') THEN ResourceAttributes['k8s.namespace.name'] ELSE ResourceAttributes['service.namespace'] END AS destination_workload_namespace, CASE WHEN mapContains(SpanAttributes, 'destination.name') THEN SpanAttributes['destination.name'] WHEN mapContains(ResourceAttributes, 'service.name') THEN ResourceAttributes['service.name'] ELSE ResourceAttributes['net.peer.name'] END AS destination_name, SpanAttributes['http.headers'] AS headers, SpanAttributes['http.status_code'] AS http_status_code, SpanAttributes['http.request_payload'] AS request_payload, SpanAttributes['http.response'] AS http_response, %s AS trace_source, SpanAttributes as spanattributes FROM %s) AS traces_v2`, traceSourceExpr(tableName), tableName)
			}
			if traceProvider == "bigquery" {
				baseQuery = fmt.Sprintf(`(SELECT extendedFields.traceId AS trace_id, span.spanId AS span_id, span.parentSpanId AS parent_span_id, span.attributes.attributeMap.source_workload_namespace AS workload_namespace, span.attributes.attributeMap.source_workload_name AS workload_name, span.startTime AS timestamp, TIMESTAMP_DIFF(span.endTime, span.startTime, MICROSECOND) * 1000 AS duration_ns, CASE WHEN SAFE_CAST(span.attributes.attributeMap._http_status_code AS INT64) >= 400 OR SAFE_CAST(span.attributes.attributeMap._http_status_code AS INT64) < 200 OR SAFE_CAST(span.attributes.attributeMap._http_status_code AS INT64) IS NULL THEN 'STATUS_CODE_ERROR' ELSE 'STATUS_CODE_UNSET' END AS status_code, span.displayName.value AS span_name, CASE WHEN span.attributes.attributeMap.http_url IS NOT NULL THEN span.attributes.attributeMap.http_url ELSE span.attributes.attributeMap._http_path END AS resource, CASE WHEN span.attributes.attributeMap.destination_workload_name IS NOT NULL THEN span.attributes.attributeMap.destination_workload_name ELSE span.attributes.attributeMap.net_peer_name END AS destination_workload_name, CASE WHEN span.attributes.attributeMap.destination_workload_namespace IS NOT NULL THEN span.attributes.attributeMap.destination_workload_namespace ELSE span.attributes.attributeMap.destination_namespace END AS destination_workload_namespace, CASE WHEN span.attributes.attributeMap.destination_name IS NOT NULL THEN span.attributes.attributeMap.destination_name ELSE span.attributes.attributeMap.net_peer_name END AS destination_name, span.attributes.attributeMap.http_headers AS headers, span.attributes.attributeMap._http_status_code AS http_status_code, span.attributes.attributeMap.http_request_payload AS request_payload, span.attributes.attributeMap.http_response AS http_response, CASE WHEN span.attributes.attributeMap.otel_scope_name = 'nudgebee-node-agent' THEN 'ebpf' ELSE 'otel' END AS trace_source FROM %s) AS traces_v2`, traceProviderUrl)
			}
			return baseQuery, request, nil
		},
		Name:                "traces_v2",
		PermissionModule:    "traces",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		NamespaceColumnName: "workload_namespace",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "''",
			},
			"trace_id": {
				Type: ColumnDefinitionTypeString,
			},
			"span_id": {
				Type: ColumnDefinitionTypeString,
			},
			"parent_span_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "''",
			},
			"timestamp": {
				Type: "datetime",
			},
			"workload_name": {
				Type: ColumnDefinitionTypeString,
				DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
					return GetServiceColumnDefForTraceProvider(ctx, accountId), request, nil
				},
			},
			"workload_namespace": {
				Type: ColumnDefinitionTypeString,
				DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
					return GetNamespaceColumnDefForTraceProvider(ctx, accountId), request, nil
				},
			},
			"duration_ns": {
				Type: ColumnDefinitionTypeFloat,
				DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
					return GetDurationColumnDefForTraceProvider(ctx, accountId), request, nil
				},
			},
			"status_code": {
				Type: ColumnDefinitionTypeString,
			},
			"span_name": {
				Type: ColumnDefinitionTypeString,
				DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
					return GetSpanNameColumnDefForTraceProvider(ctx, accountId), request, nil
				},
			},
			"resource": {
				Type: ColumnDefinitionTypeString,
			},
			"destination_workload_namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"destination_name": {
				Type: ColumnDefinitionTypeString,
			},
			"destination_workload_name": {
				Type: ColumnDefinitionTypeString,
			},
			"headers": {
				Type: ColumnDefinitionTypeString,
				DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
					_, _, hasMaterializedColumn := GetTracesProviderAndUrl(ctx, accountId)
					if hasMaterializedColumn {
						return "headers", request, nil
					}
					return "base64Decode(headers)", request, nil
				},
			},
			"http_status_code": {
				Type: ColumnDefinitionTypeString,
			},
			"request_payload": {
				Type: ColumnDefinitionTypeString,
			},
			"http_response": {
				Type: ColumnDefinitionTypeString,
			},
			"service_name": {
				Type: ColumnDefinitionTypeString,
			},
			"trace_source": {
				Type: ColumnDefinitionTypeString,
			},
			"traces": {
				Type: ColumnDefinitionTypeJson,
			},
			"resource_spans": {
				Type: ColumnDefinitionTypeJson,
			},
			"scope_spans": {
				Type: ColumnDefinitionTypeJson,
			},
			"spans": {
				Type: ColumnDefinitionTypeJson,
			},
			"name": {
				Type: ColumnDefinitionTypeString,
			},
			"start_time_unix_nano": {
				Type: ColumnDefinitionTypeString,
			},
			"end_time_unix_nano": {
				Type: ColumnDefinitionTypeString,
			},
			"attributes": {
				Type: ColumnDefinitionTypeJson,
			},
			"events": {
				Type: ColumnDefinitionTypeJson,
			},
			"links": {
				Type: ColumnDefinitionTypeJson,
			},
			"status": {
				Type: ColumnDefinitionTypeJson,
			},
			"service": {
				Type: ColumnDefinitionTypeString,
			},
			"operation": {
				Type: ColumnDefinitionTypeString,
			},
			"query_type": {
				Type: ColumnDefinitionTypeString,
			},
			"start_time": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"end_time": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"tag_filters": {
				Type: ColumnDefinitionTypeJson,
			},
			"trace_ids": {
				Type: ColumnDefinitionTypeList,
			},
			"spanattributes": {
				Type: ColumnDefinitionTypeJson,
			},
			"events_attributes": {
				Type: ColumnDefinitionTypeJson,
			},
		},
	},
	"ticket_groupings_v2": {
		// tickets:Read — the aggregate twin of tickets_v2, which already carries
		// the same module. Reading the counts without being able to read the rows
		// was an inconsistency, not a deliberate narrowing.
		PermissionModule:    "tickets",
		Type:                Aggregate,
		Source:              getSource("ticket_groupings_v2"),
		Def:                 "tickets",
		Name:                "ticket_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_id",
			},
			"ticket_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "ticket_type",
			},
			"reference_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "reference_id",
			},
			"title": {
				Type: ColumnDefinitionTypeString,
			},
			"platform": {
				Type: ColumnDefinitionTypeString,
			},
			"status": {
				Type: ColumnDefinitionTypeString,
			},
			"assignee": {
				Type: ColumnDefinitionTypeString,
			},
			"created_by": {
				Type: ColumnDefinitionTypeString,
			},
			"severity": {
				Type: ColumnDefinitionTypeString,
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"traces_groupings_v2": {
		Type: Aggregate,
		SourceGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) database.DatabaseManagerType {
			return getSourceByAccountId(ctx, accountId)
		},
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			tableName := GetTracesTableNames(ctx, accountId)[0]
			traceProvider, traceProviderUrl, hasMaterializedColumn := GetTracesProviderAndUrl(ctx, accountId)
			baseQuery := fmt.Sprintf(`(SELECT workload_zone, destination_workload_zone, TraceId AS trace_id, SpanId AS span_id, ParentSpanId AS parent_span_id, cloud_availability_zone, workload_namespace,workload_name, Timestamp AS timestamp, StatusCode AS status_code, SpanName AS span_name, resource, Duration AS duration_ns, destination_workload_name, destination_workload_namespace, destination_name, headers, http_status_code, request_payload, http_response, trace_source FROM %s) AS traces_grouping_v2`, tableName)
			if !hasMaterializedColumn {
				baseQuery = fmt.Sprintf(`(SELECT ResourceAttributes['cloud.availability_zone'] AS workload_zone, %s AS destination_workload_zone, TraceId AS trace_id, SpanId AS span_id, ParentSpanId AS parent_span_id, ResourceAttributes['cloud.availability_zone'] AS cloud_availability_zone, CASE WHEN mapContains(SpanAttributes, 'source.workload_namespace') THEN SpanAttributes['source.workload_namespace'] WHEN mapContains(ResourceAttributes, 'k8s.namespace.name') THEN ResourceAttributes['k8s.namespace.name'] ELSE ResourceAttributes['service.namespace'] END AS workload_namespace, CASE WHEN mapContains(SpanAttributes, 'source.workload_name') THEN SpanAttributes['source.workload_name'] WHEN mapContains(ResourceAttributes, 'k8s.deployment.name') THEN ResourceAttributes['k8s.deployment.name'] ELSE ResourceAttributes['service.name'] END AS workload_name, Timestamp AS timestamp, StatusCode AS status_code, SpanName AS span_name, `+TraceResourceExpr+` AS resource, Duration AS duration_ns, CASE WHEN mapContains(SpanAttributes, 'destination.workload_name') THEN SpanAttributes['destination.workload_name'] WHEN mapContains(ResourceAttributes, 'k8s.deployment.name') THEN ResourceAttributes['k8s.deployment.name'] WHEN mapContains(ResourceAttributes, 'service.name') THEN ResourceAttributes['service.name'] ELSE ResourceAttributes['net.peer.name'] END AS destination_workload_name, CASE WHEN mapContains(SpanAttributes, 'destination.workload_namespace') THEN SpanAttributes['destination.workload_namespace'] WHEN mapContains(ResourceAttributes, 'k8s.namespace.name') THEN ResourceAttributes['k8s.namespace.name'] ELSE ResourceAttributes['service.namespace'] END AS destination_workload_namespace, CASE WHEN mapContains(SpanAttributes, 'destination.name') THEN SpanAttributes['destination.name'] WHEN mapContains(ResourceAttributes, 'service.name') THEN ResourceAttributes['service.name'] ELSE ResourceAttributes['net.peer.name'] END AS destination_name, SpanAttributes['http.headers'] AS headers, SpanAttributes['http.status_code'] AS http_status_code, SpanAttributes['http.request_payload'] AS request_payload, SpanAttributes['http.response'] AS http_response, %s AS trace_source FROM %s) AS traces_grouping_v2`, DestinationZoneExpr, traceSourceExpr(tableName), tableName)
			}
			if traceProvider == "bigquery" {
				baseQuery = fmt.Sprintf(`(SELECT span.attributes.attributeMap.source_workload_namespace AS workload_namespace, span.attributes.attributeMap.source_workload_name AS workload_name, span.startTime AS timestamp, span.displayName.value AS span_name, CASE WHEN SAFE_CAST(span.attributes.attributeMap._http_status_code AS INT64) >= 400 OR SAFE_CAST(span.attributes.attributeMap._http_status_code AS INT64) < 200 OR SAFE_CAST(span.attributes.attributeMap._http_status_code AS INT64) IS NULL THEN 'STATUS_CODE_ERROR' ELSE 'STATUS_CODE_UNSET' END AS status_code, span.attributes.attributeMap._http_status_code as http_status_code, TIMESTAMP_DIFF(span.endTime, span.startTime, MICROSECOND) * 1000 AS duration_ns, CASE WHEN span.attributes.attributeMap.http_url IS NOT NULL THEN span.attributes.attributeMap.http_url ELSE span.attributes.attributeMap._http_path END AS resource, CASE WHEN span.attributes.attributeMap.destination_workload_name IS NOT NULL THEN span.attributes.attributeMap.destination_workload_name ELSE span.attributes.attributeMap.net_peer_name END AS destination_workload_name, CASE WHEN span.attributes.attributeMap.destination_workload_namespace IS NOT NULL THEN span.attributes.attributeMap.destination_workload_namespace ELSE span.attributes.attributeMap.destination_namespace END AS destination_workload_namespace FROM %s) AS traces_grouping_v2`, traceProviderUrl)
			}
			return baseQuery, request, nil
		},
		Name:                "traces_groupings_v2",
		AccountIdColumnName: "account_id",
		NamespaceColumnName: "workload_namespace",
		Columns: map[string]ColumnDefinition{
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "''",
			},
			"timestamp": {
				Type: "datetime",
			},
			"workload_name": {
				Type: ColumnDefinitionTypeString,
			},
			"workload_namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"workload_zone": {
				Type: ColumnDefinitionTypeString,
			},
			"duration_ns": {
				Type: ColumnDefinitionTypeFloat,
			},
			"status_code": {
				Type: ColumnDefinitionTypeString,
			},
			"span_name": {
				Type: ColumnDefinitionTypeString,
			},
			"resource": {
				Type: ColumnDefinitionTypeString,
			},
			"headers": {
				Type: ColumnDefinitionTypeString,
				DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
					_, _, hasMaterializedColumn := GetTracesProviderAndUrl(ctx, accountId)
					if hasMaterializedColumn {
						return "headers", request, nil
					}
					return "base64Decode(headers)", request, nil
				},
			},
			"destination_workload_namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"destination_name": {
				Type: ColumnDefinitionTypeString,
			},
			"destination_workload_name": {
				Type: ColumnDefinitionTypeString,
			},
			"destination_workload_zone": {
				Type: ColumnDefinitionTypeString,
			},
			"http_status_code": {
				Type: ColumnDefinitionTypeString,
			},
			"trace_id": {
				Type: ColumnDefinitionTypeString,
			},
			"span_id": {
				Type: ColumnDefinitionTypeString,
			},
			"parent_span_id": {
				Type: ColumnDefinitionTypeString,
			},
			"trace_source": {
				Type: ColumnDefinitionTypeString,
			},
			"count": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "count(*)",
				IsAggregated: true,
			},
			"error_count": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "SUM(CASE WHEN http_status_code LIKE '4%' OR http_status_code LIKE '5%' THEN 1 ELSE 0 END)",
				IsAggregated: true,
			},
			"p99_latency": {
				Type: ColumnDefinitionTypeFloat,
				DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
					traceProvider, _, _ := GetTracesProviderAndUrl(ctx, accountId)
					return getColumnDefinitionValue(traceProvider, "p99_latency"), request, nil
				},
				IsAggregated: true,
			},
			"p50_latency": {
				Type: ColumnDefinitionTypeFloat,
				DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
					traceProvider, _, _ := GetTracesProviderAndUrl(ctx, accountId)
					return getColumnDefinitionValue(traceProvider, "p50_latency"), request, nil
				},
				IsAggregated: true,
			},
			"p95_latency": {
				Type: ColumnDefinitionTypeFloat,
				DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
					traceProvider, _, _ := GetTracesProviderAndUrl(ctx, accountId)
					return getColumnDefinitionValue(traceProvider, "p95_latency"), request, nil
				},
				IsAggregated: true,
			},
			"max_latency": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "MAX(duration_ns)",
				IsAggregated: true,
			},
			"service_name": {
				Type: ColumnDefinitionTypeString,
			},
		},
	},
	"traces_heatmap_v2": {
		Type: Normal,
		SourceGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) database.DatabaseManagerType {
			return getSourceByAccountId(ctx, accountId)
		},
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			source := getSourceByAccountId(ctx, accountId)
			if source == database.AgentWarehouseChronosphere {
				// For Chronosphere, this DefGenerator won't be called since we handle it in ExecuteQuery
				// But we need to return something to avoid errors during table validation
				return "SELECT 1", request, nil
			}

			tableNames := GetTracesTableNames(ctx, accountId)
			baseQuery := fmt.Sprintf(`SELECT TraceId AS trace_id, Timestamp AS timestamp, SpanAttributes AS span_attributes, Duration AS duration_ns, StatusCode AS status_code, ParentSpanId AS parent_span_id, SpanId AS span_id, SpanName AS span_name, ServiceName AS service_name, ResourceAttributes AS resource_attributes, Events.Attributes AS events_attributes, Events.Name AS events_name FROM %s WHERE TraceId = @traceId ORDER BY Timestamp ASC`, tableNames[0])
			traceProvider, traceProviderUrl, _ := GetTracesProviderAndUrl(ctx, accountId)
			if traceProvider == "bigquery" {
				baseQuery = fmt.Sprintf("SELECT extendedFields.traceId AS trace_id, span.startTime AS timestamp, TO_JSON_STRING(STRUCT(span.attributes.attributeMap.http_url AS `http.url`, span.attributes.attributeMap._http_status_code AS `http.status_code`)) AS span_attributes, TIMESTAMP_DIFF(span.endTime, span.startTime, MICROSECOND) * 1000 AS duration_ns, span.attributes.attributeMap._http_status_code AS status_code, span.parentSpanId AS parent_span_id, span.spanId AS span_id, span.displayName.value AS span_name, span.attributes.attributeMap.container_id AS service_name, TO_JSON_STRING(span) AS resource_attributes, '' AS events_attributes, span.spanKind AS events_name FROM %s WHERE extendedFields.traceId = @traceId ORDER BY Timestamp ASC", traceProviderUrl)

			}
			return baseQuery, request, nil
		},
		Name:                "traces_heatmap_v2",
		AccountIdColumnName: "account_id",
		NamespaceColumnName: "workload_namespace",
		Columns: map[string]ColumnDefinition{
			"trace_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "''",
			},
			"timestamp": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"span_attributes": {
				Type: ColumnDefinitionTypeString,
			},
			"duration_ns": {
				Type: ColumnDefinitionTypeFloat,
			},
			"status_code": {
				Type: ColumnDefinitionTypeString,
			},
			"parent_span_id": {
				Type: ColumnDefinitionTypeString,
			},
			"span_id": {
				Type: ColumnDefinitionTypeString,
			},
			"span_name": {
				Type: ColumnDefinitionTypeString,
			},
			"service_name": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_attributes": {
				Type: ColumnDefinitionTypeString,
			},
			"events_attributes": {
				Type: ColumnDefinitionTypeString,
			},
			"events_name": {
				Type: ColumnDefinitionTypeString,
			},
		},
	},
	"recommendation_groupings_v2": {
		// recommendations:Read (or Write) reads recommendations tenant-wide —
		// dynamic-RBAC custom grant, same query-engine mechanism as the events
		// tables. See the [2026-07] Troubleshoot cross-module data-widening entry
		// in docs/architecture-decisions.md.
		PermissionModule: "recommendations",
		Type:             Aggregate,
		Source:           database.Metastore,
		Name:             "recommendation_groupings_v2",
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			request, err := recommendationCostView(request)
			if err != nil {
				return "", request, err
			}
			// joinRequiringCols is only the columns projected out of the cloud_resourses /
			// cloud_accounts joins. The two dedup columns are tracked separately in
			// windowRequiringCols: they need the ROW_NUMBER() window but not the
			// cloud_resourses join, so a savings roll-up (count + sum over
			// is_primary_recommendation — no display column anywhere in it) gets a CTE
			// without it instead of the full one.
			//
			// This does not change any plan Postgres picks: when no display column is
			// referenced, remove_unused_subquery_outputs() nulls them out and the LEFT
			// JOIN on cloud_resourses.id — a primary key, so join removal is legal —
			// is dropped anyway. Measured on PG 17.9 over a 218904-row tenant, the full
			// and lean CTEs produce identical buffers (shared read 250635 vs 250539),
			// identical temp spill (2503 vs 2504 blocks) and identical cost; only
			// planning time moves (5.1ms -> 3.4ms). The split is here so the emitted SQL
			// says what it means rather than leaning on that rewrite. The 6074ms mean in
			// #35107 is the parallel seq scan over recommendation, not this join — see
			// #35172.
			joinRequiringCols := map[string]bool{
				"resource_name":          true,
				"account_name":           true,
				"account_cloud_provider": true,
				"resource_cloud_service": true,
				"resource_region":        true,
				"resource_k8s_namespace": true,
				"resource_meta":          true,
				"resource_type":          true,
				"resource_names":         true, // aggregates resource_name, which only the join supplies
			}
			windowRequiringCols := map[string]bool{
				"sum_estimated_savings":     true, // uses is_primary_recommendation — needs window fn
				"is_primary_recommendation": true, // fast path hardcodes TRUE; window paths compute it
			}
			// Deliberately not the shared requestReferencesColumns helper: that one also
			// inspects Having and treats an empty Columns list as "references everything",
			// either of which would re-route requests that take the fast path today. This
			// closure performs exactly the checks the previous inline loops did, so
			// needsJoin is unchanged for every request. The one addition since is
			// count(DISTINCT ...) args (distinctArgsReference), which only re-routes
			// a request whose distinct args name one of these columns.
			references := func(cols map[string]bool) bool {
				if distinctArgsReference(request.Columns, cols) {
					return true
				}
				for _, col := range request.Columns {
					if cols[col.Name] {
						return true
					}
				}
				for _, col := range request.GroupBy {
					if cols[col] {
						return true
					}
				}
				if whereReferencesColumns(request.Where, cols) {
					return true
				}
				for _, ob := range request.OrderBy {
					if cols[ob.Column] {
						return true
					}
				}
				return false
			}
			needsJoin := references(joinRequiringCols)
			needsWindow := references(windowRequiringCols)

			isFastPath := !needsJoin && !needsWindow

			// status/rule_name pre-window can crown the wrong row primary; only
			// safe fast-path or rule_name='image_scan' (resource_id always NULL).
			pushdownFilters := extractFilterSQL(&request, "account_id", "r.cloud_account_id")
			pushdownFilters += extractFilterSQL(&request, "category", "r.category")
			ruleNameFilterSQL := renderFilterSQLForColumn(&request, "rule_name", "r.rule_name")
			isImageScanOnly := imageScanOnlyRuleNameFilter.MatchString(ruleNameFilterSQL)
			switch {
			case isFastPath:
				pushdownFilters += extractFilterSQL(&request, "status", "r.status")
				pushdownFilters += extractFilterSQL(&request, "rule_name", "r.rule_name")
				pushdownFilters += extractFilterSQL(&request, "severity", "r.severity")
			case isImageScanOnly:
				pushdownFilters += extractFilterSQL(&request, "rule_name", "r.rule_name")
				pushdownFilters += extractFilterSQL(&request, "severity", "r.severity")
			}
			// The windowed paths keep the status filter on the outer query, but
			// can still skip ranking the terminal rows it would discard.
			if !isFastPath {
				pushdownFilters += nonTerminalStatusPushdown(&request, "r.status")
			}

			// Push tenant_id into the CTE for the same reason the sibling recommendations_v2
			// generator does (see its comment): the ROW_NUMBER() window's PARTITION BY does
			// not include tenant_id, so the planner cannot push an outer tenant filter through
			// the window fence. Without it the CTE windows every tenant's recommendations
			// (joined to cloud_resourses, detoasting the meta jsonb) before the outer query
			// narrows to one tenant. It also completes the leading column of the composite
			// idx_recommendation_tenant_account_status index. tenant_id is injected by the
			// security layer as an _and clause, not into _binary, so it is not extracted by
			// the calls above — take it straight from the security context.
			sc := ctx.GetSecurityContext()
			tenantId := sc.GetTenantId()
			if tenantId == "" && !sc.IsSuperAdmin() {
				// Fail closed: a non-super-admin must always be tenant-scoped.
				return "", request, fmt.Errorf("tenant_id is required")
			}
			if tenantId != "" {
				pushdownFilters += " AND r.tenant_id = " + (&postgresDialect{}).QuoteLiteral(tenantId)
			}

			// The search filter (see recommendationSearchColumn) narrows the scan
			// on the fast path. The windowed paths apply it after ranking, like
			// status above, so it can't change which row is primary.
			search, err := extractRecommendationSearch(&request, tenantId)
			if err != nil {
				return "", request, err
			}
			outerSearch := ""
			if search != nil {
				if isFastPath {
					pushdownFilters += " AND " + search("r.id")
				} else {
					outerSearch = "\n\t\tWHERE " + search("a.id")
				}
			}

			// The vulnerabilities join is its own opt-in, separate from needsJoin
			// above: unlike cloud_resourses/cloud_accounts (needed by many common
			// columns), it's only relevant to the 3 columns that actually read
			// from it. Gating it here — rather than joining unconditionally the
			// way an earlier version of this table did — matters because this
			// table backs nearly every recommendation type in the product, not
			// just security ones; an unconditional join here adds cost (plus a
			// wider CTE tuple) to every single request through it, even ones with
			// nothing to do with vulnerabilities. Mirrors the existing
			// needsRecommendation/needsVulnerabilityId/needsPackageId pattern in
			// recommendation_security_groupings_v2 below.
			needsVulnJoin := requestReferencesColumns(request, map[string]bool{
				"recommendation": true, "vuln_id": true, "package_name": true,
			})
			vulnJoin, vulnCols := "", ""
			if needsVulnJoin {
				vulnJoin = "LEFT JOIN vulnerabilities v ON v.id = r.vulnerability_id"
				vulnCols = `,
				v.id AS v_id, v.source AS v_source, v.vuln_id AS v_vuln_id, v.package_name AS v_package_name,
				v.package_arch AS v_package_arch, v.package_type AS v_package_type, v.severity AS v_severity,
				v.cvss_score AS v_cvss_score, v.cvss_vector AS v_cvss_vector, v.description AS v_description,
				v.data_source AS v_data_source, v.details AS v_details`
			}

			if isFastPath {
				def := `(
		SELECT
			r.*` + vulnCols + `,
			TRUE AS is_primary_recommendation
		FROM recommendation r
		` + vulnJoin + `
		WHERE r.cloud_account_id IN (SELECT id FROM cloud_accounts WHERE status = 'active')` + pushdownFilters + `
	) as r1`
				return def, request, nil
			}

			if !needsJoin {
				// Window-only path: the dedup rank is needed but no display column is.
				// Computes the identical ROW_NUMBER() over the identical row set, minus
				// the cloud_resourses join and the display projection.
				//
				// cloud_accounts stays joined — the PARTITION BY's Azure branch gates on
				// ca.cloud_provider, so dropping it would change resource_rank. It is one
				// indexed row per account and is the same join the fast path expresses as
				// an IN (SELECT id FROM cloud_accounts WHERE status = 'active') subquery.
				//
				// Dropping cloud_resourses cannot change the result: it is a LEFT JOIN on
				// cr.id, the table's primary key, so it adds and removes no rows, and no
				// surviving expression references cr. resource_rank, and therefore
				// is_primary_recommendation, are byte-for-byte identical.
				def := `(
		WITH all_recommendations AS (
			SELECT
				r.*,
				ROW_NUMBER() OVER (
					PARTITION BY
						CASE
							WHEN r.dedupe_group IS NOT NULL AND r.dedupe_group <> '' THEN r.dedupe_group
							WHEN r.resource_id IS NOT NULL THEN r.resource_id::text
							WHEN LOWER(ca.cloud_provider) = 'azure' AND r.recommendation->>'recommendation_type_id' IS NOT NULL
								THEN r.cloud_account_id::text || ':'
									|| COALESCE(r.recommendation->>'recommendation_type_id', '') || ':'
									|| COALESCE(r.recommendation->>'ext_subid', r.recommendation->>'subscription_id', '') || ':'
									|| COALESCE(r.recommendation->>'ext_sku', '')
							ELSE r.id::text
						END,
						r.category
					ORDER BY
						-- Terminal rows sort last; must match
						-- tools.PrimaryRecommendationRank in llm-server.
						CASE WHEN r.status IN ('Archive', 'Closed') THEN 1 ELSE 0 END,
						r.estimated_savings DESC, r.updated_at DESC, r.id
				) AS resource_rank` + vulnCols + `
			FROM recommendation r
			LEFT JOIN cloud_accounts ca ON ca.id = r.cloud_account_id
			` + vulnJoin + `
			WHERE ca.status = 'active'` + pushdownFilters + `
		)
		SELECT
			a.*,
			CASE
				WHEN a.resource_rank = 1 THEN TRUE
				ELSE FALSE
			END AS is_primary_recommendation
		FROM all_recommendations a` + outerSearch + `
	) as r1`
				return def, request, nil
			}

			def := `(
		WITH all_recommendations AS (
			SELECT
				r.*,
				cr.name as resource_name,
				COALESCE(cr.service_name, r.recommendation ->> 'service_name') as resource_cloud_service,
				cr.region as resource_region,
				ca.cloud_provider as account_cloud_provider,
				ca.account_name as account_name,
				CASE WHEN cr.meta ->> 'namespace' IS NOT NULL THEN cr.meta ->> 'namespace'
					 WHEN cr.meta -> 'config' ->> 'namespace' IS NOT NULL THEN cr.meta -> 'config' ->> 'namespace'
					 WHEN r.recommendation -> 'spec' -> 'claimRef' ->> 'namespace' IS NOT NULL THEN r.recommendation -> 'spec' -> 'claimRef' ->> 'namespace'
					 WHEN r.recommendation -> 'metadata' ->> 'namespace' IS NOT NULL THEN r.recommendation -> 'metadata' ->> 'namespace'
					 ELSE COALESCE(r.recommendation ->> 'namespace', ` + models.PopeyeNamespaceSQL + `)
				END as resource_k8s_namespace,
				cr.meta as resource_meta,
				CASE
					WHEN cr.meta ->> 'controllerKind' IS NOT NULL THEN cr.meta ->> 'controllerKind'
					WHEN cr.meta -> 'config' ->> 'controllerKind' IS NOT NULL THEN cr.meta -> 'config' ->> 'controllerKind'
					WHEN r.recommendation -> 'spec' -> 'claimRef' ->> 'controllerKind' IS NOT NULL THEN r.recommendation -> 'spec' -> 'claimRef' ->> 'controllerKind'
					WHEN r.recommendation -> 'metadata' ->> 'controllerKind' IS NOT NULL THEN r.recommendation -> 'metadata' ->> 'controllerKind'
					ELSE r.recommendation ->> 'controllerKind'
				END as resource_type,
				ROW_NUMBER() OVER (
					PARTITION BY
						CASE
							-- Producer-set group: collapses alternative recommendations for the same opportunity
							-- (e.g. 8 Savings Plan variants written by Cost Explorer for one workload, or
							-- a Savings Plan / Reserved Instance pair from Cost Optimization Hub on the same commit).
							WHEN r.dedupe_group IS NOT NULL AND r.dedupe_group <> '' THEN r.dedupe_group
							-- Per-resource recommendations: one primary per (resource, category) wins.
							WHEN r.resource_id IS NOT NULL THEN r.resource_id::text
							-- Azure-shaped fallback (kept while Azure ingestion still relies on it).
							-- NOTE: llm-server mirrors this whole partition in
							-- tools.PrimaryRecommendationRank so chat and this page report the
							-- same savings (#36673). Change both together, or Azure/AWS totals
							-- diverge across surfaces again.
							-- Gated on cloud_provider FIRST so the jsonb tests are only reached for
							-- Azure rows. Without the gate every non-Azure row that falls through the
							-- branches above detoasts the recommendation jsonb up to four times just
							-- to conclude it is not Azure — and on a K8s-heavy tenant that is nearly
							-- every row (545161 K8s / 488 GCP / 352 AWS rows reach this branch on dev,
							-- and NONE of them carry recommendation_type_id; only Azure does, 891/976).
							-- Measured on one account (118377 rows): 8594ms -> 915ms, shared buffers
							-- 518400 -> 55244. LOWER() because the provider column is free-form mixed
							-- case (dev holds 'K8s', 'GCP', 'OpenAi', ...); an exact-match gate would
							-- silently disable the Azure branch in any environment storing it
							-- differently, marking every Azure row primary. It costs nothing:
							-- cloud_accounts is one indexed row here and buffer counts are identical.
							WHEN LOWER(ca.cloud_provider) = 'azure' AND r.recommendation->>'recommendation_type_id' IS NOT NULL
								THEN r.cloud_account_id::text || ':'
									|| COALESCE(r.recommendation->>'recommendation_type_id', '') || ':'
									|| COALESCE(r.recommendation->>'ext_subid', r.recommendation->>'subscription_id', '') || ':'
									|| COALESCE(r.recommendation->>'ext_sku', '')
							ELSE r.id::text
						END,
						r.category
					ORDER BY
						-- Terminal rows sort last; must match
						-- tools.PrimaryRecommendationRank in llm-server.
						CASE WHEN r.status IN ('Archive', 'Closed') THEN 1 ELSE 0 END,
						r.estimated_savings DESC, r.updated_at DESC, r.id
				) AS resource_rank` + vulnCols + `
			FROM recommendation r
			LEFT JOIN cloud_resourses cr ON cr.id = r.resource_id
			LEFT JOIN cloud_accounts ca ON ca.id = r.cloud_account_id
			` + vulnJoin + `
			WHERE ca.status = 'active'` + pushdownFilters + `
		)
		SELECT
			a.*,
			CASE
				WHEN a.resource_rank = 1 THEN TRUE
				ELSE FALSE
			END AS is_primary_recommendation
		FROM all_recommendations a` + outerSearch + `
	) as r1`
			return def, request, nil
		},
		NamespaceColumnName: "resource_k8s_namespace",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "cloud_account_id",
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"cloud_account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"account_cloud_provider": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_cloud_provider",
			},
			"account_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_name",
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "resource_id",
			},
			"resource_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "resource_name",
			},
			"resource_cloud_service": {
				Type: ColumnDefinitionTypeString,
				Def:  "resource_cloud_service",
			},
			"resource_region": {
				Type: ColumnDefinitionTypeString,
				Def:  "resource_region",
			},
			"resource_k8s_namespace": {
				Type: ColumnDefinitionTypeString,
				Def:  "resource_k8s_namespace",
			},
			"resource_meta": {
				Type: ColumnDefinitionTypeJson,
				Def:  "resource_meta",
			},
			"resource_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "resource_type",
			},
			"category": {
				Type: ColumnDefinitionTypeString,
				Def:  "category",
			},
			"rule_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "rule_name",
			},
			"estimated_savings": {
				Type: ColumnDefinitionTypeFloat,
				Def:  "estimated_savings",
			},
			"status": {
				Type: ColumnDefinitionTypeString,
				Def:  "status",
			},
			"severity": {
				Type: ColumnDefinitionTypeString,
				Def:  "severity",
			},
			"recommendation": {
				Type: ColumnDefinitionTypeJson,
				Def:  VulnerabilityRecommendationSQL("r1", "r1.v_"),
			},
			"recommendation_action": {
				Type: ColumnDefinitionTypeString,
				Def:  "recommendation_action",
			},
			"account_object_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_object_id",
			},
			"timestamp": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "updated_at",
			},
			"is_primary_recommendation": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "is_primary_recommendation",
			},
			"count": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "count(*)",
				IsAggregated: true,
			},
			// GREATEST clamps at the roll-up, not in the stored row: a negative
			// estimated_savings is a real cost impact (an under-provisioned
			// right-sizing costs more to apply) that the Optimise table and the
			// "Cost increase (< $0)" filter both render, so the row keeps its
			// sign and only the savings headline drops it.
			"sum_estimated_savings": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(CASE WHEN is_primary_recommendation THEN GREATEST(estimated_savings, 0) ELSE 0 END)",
				IsAggregated: true,
			},
			// VM package-scan findings (rule_name = 'vm_package_vulnerability') keep
			// the CVE id and the affected package on the linked vulnerabilities row
			// (r1.v_vuln_id/r1.v_package_name — see the LEFT JOIN vulnerabilities in
			// this table's DefGenerator), not inline in the payload anymore. Exposed
			// as group-by columns so /vm can roll findings up by CVE or by package.
			// COALESCE falls back to the old inline JSON path for any row the
			// migration's backfill couldn't link — same safety net
			// VulnerabilityRecommendationSQL uses for the full payload.
			// TODO(vulnerabilities-cleanup): keep the fallback until the
			// out-of-band backfill has run on every environment — see the TODO on
			// VulnerabilityRecommendationSQL.
			"vuln_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "COALESCE(r1.v_vuln_id, r1.recommendation ->> 'vuln_id')",
			},
			"package_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "COALESCE(r1.v_package_name, r1.recommendation -> 'package' ->> 'name')",
			},
			// Whether the vendor has released a fix for a VM package-scan finding.
			// fixed_version stays on the per-finding payload (it is not promoted to
			// the vulnerabilities row), so the filter needs no join. The /vm list
			// filters on it to hide findings nobody can act on.
			"has_fix": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "(COALESCE(r1.recommendation ->> 'fixed_version', '') <> '')",
			},
			// The resources behind a group, as one comma-separated string — a VM
			// grouping's rows name the machines the CVE or package was found on.
			// In joinRequiringCols above: resource_name comes from the join.
			"resource_names": {
				Type:         ColumnDefinitionTypeString,
				IsAggregated: true,
				Def:          "string_agg(DISTINCT resource_name, ', ')",
			},
			// Worst severity in the group — same weights as severity_weight on
			// recommendations_v2 and the security/misconfig tables.
			"max_severity_weight": {
				Type:         ColumnDefinitionTypeFloat,
				IsAggregated: true,
				Def: `max(case when severity = 'Critical' then 10
						when severity = 'High' then 8
						when severity = 'Medium' then 5
						when severity = 'Low' then 2
						when severity = 'Info' then 1
						else 0 end)`,
			},
			"deleted_version": {
				Type: ColumnDefinitionTypeFloat,
				Def:  "COALESCE(NULLIF(r1.recommendation ->> 'deleted_version', '')::FLOAT, 0)",
			},
			"deprecated_version": {
				Type: ColumnDefinitionTypeFloat,
				Def:  "COALESCE(NULLIF(r1.recommendation ->> 'deprecated_version', '')::FLOAT, 0)",
			},
			// Alias of "timestamp" above. The frontend list query shares one where
			// clause between recommendations_list and this aggregate, and the list
			// view exposes the column as updated_at — both names must resolve here.
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "updated_at",
			},
			// When the finding was first raised. The only age a tenant-wide roll-up
			// can use: updated_at (and "timestamp") is bumped on nearly every open
			// row by the ~6h finops-score cron. Comes from r.* on every path, so it
			// is in neither joinRequiringCols nor windowRequiringCols.
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			// Mirrors recommendations_v2: safety band is stamped into the finops
			// breakdown JSONB, not a dedicated column.
			"safety_band": {
				Type: ColumnDefinitionTypeString,
				Def:  "r1.finops_score_breakdown ->> 'safety_band'",
			},
		},
	},
	"integrations_get_all_accounts": {
		Type:               Derived,
		Source:             database.Metastore,
		Name:               "integrations_all_accounts",
		TenantIdColumnName: "tenant_id",
		PermissionModule:   "integrations",
		Def: `(
			WITH accounts AS (
				SELECT
					tenant,
					json_agg(json_build_object('id', id, 'account_name', account_name, 'cloud_provider', cloud_provider, 'status', status) ORDER BY account_name) as all_accounts
				FROM cloud_accounts
				WHERE cloud_provider IN ('K8s', 'AWS', 'Azure', 'GCP')
				GROUP BY tenant
			),
			messaging AS (
				SELECT
					tenant_id,
					json_agg(json_build_object('id', id, 'username', username, 'team_name', team_name, 'created_at', created_at, 'team_id', team_id, 'channels', channels, 'platform', platform) ORDER BY team_name) as messaging_platforms
				FROM messaging_platforms
				WHERE platform IN ('slack', 'google_chat')
				GROUP BY tenant_id
			),
			integrations_agg AS (
				SELECT
					tenant_id,
					json_agg(json_build_object('type', type, 'status', status, 'name', name) ORDER BY name) as integrations
				FROM integrations
				WHERE type IN (
					'github', 'gitlab', 'jira', 'servicenow', 'pagerduty', 'zenduty', 'freshdesk',
					'pagerduty_webhook', 'zenduty_webhook', 'prometheus_alertmanager_webhook',
					'datadog_webhook', 'azure_monitor_webhook', 'servicenow_webhook',
					'postgresql', 'rabbitmq', 'mysql', 'redis', 'confluence', 'clickhouse',
					'datadog', 'argocd', 'llm', 'loggly', 'loki', 'signoz',
					'azure_app_insights', 'prometheus', 'otel_clickhouse', 'chronosphere',
					'ssh', 'observe', 'jaeger', 'ES', 'newrelic', 'newrelic_webhook', 'ms_teams'
				)
				GROUP BY tenant_id
			)
			SELECT
				t.id as tenant_id,
				COALESCE(a.all_accounts, '[]'::json) as all_accounts,
				COALESCE(m.messaging_platforms, '[]'::json) as messaging_platforms,
				COALESCE(i.integrations, '[]'::json) as integrations
			FROM tenant t
			LEFT JOIN accounts a ON a.tenant = t.id
			LEFT JOIN messaging m ON m.tenant_id = t.id
			LEFT JOIN integrations_agg i ON i.tenant_id = t.id
		) as accounts_data`,
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"all_accounts": {
				Type: ColumnDefinitionTypeJson,
				Def:  "all_accounts",
			},
			"messaging_platforms": {
				Type: ColumnDefinitionTypeJson,
				Def:  "messaging_platforms",
			},
			"integrations": {
				Type: ColumnDefinitionTypeJson,
				Def:  "integrations",
			},
		},
	},
	"recommendation_security_v2": {
		// recommendations:Read — the vulnerability rows are a recommendation
		// surface (they are driven off `recommendation`), and the same-named action
		// classifies to `recommendations` at the gateway.
		PermissionModule: "recommendations",
		Type:             Normal,
		Source:           database.Metastore,
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			// Drive from recommendation using idx_recommendation_severity_weight
			// (cloud_account_id, status, severity_weight DESC) — shared with
			// recommendations_v2 and the CIS/misconfig groupings, not image_scan-
			// specific — so the planner can seek to (account, status='Open') and
			// scan in severity order, stopping at LIMIT without sorting all
			// matching rows.
			// pod_container is an inline subquery (NOT a CTE) so PostgreSQL can pull the entire
			// def up into the outer query — a CTE barrier would prevent the planner from seeing
			// the recommendation table and applying the index for the outer ORDER BY + LIMIT.
			//
			// Namespace filter is pushed into the k8s_pods subquery so the planner uses
			// idx_k8s_pods_active_account_namespace and scans only pods in the target namespace
			// (typically tens of rows) instead of all pods for the account. When a namespace
			// filter is present the join becomes INNER JOIN because namespace=X on a LEFT JOIN
			// result already excludes NULL-namespace rows — making it explicit lets the planner
			// choose a more efficient join strategy.
			podAccountFilter := extractFilterSQL(&request, "account_id", "pc.cloud_account_id")
			recAccountFilter := strings.Replace(podAccountFilter, "pc.cloud_account_id", "rec.cloud_account_id", 1)
			// Tenant filter arrives as an _and clause from the security layer, so
			// extractFilterSQL leaves it enforced in the outer WHERE and the copies
			// pushed here act purely as planner hints — without them a cross-account
			// request (no account filter) scans every tenant's pods and findings
			// inside the subqueries before the outer tenant filter applies.
			podTenantFilter := extractFilterSQL(&request, "tenant_id", "pc.tenant_id")
			recTenantFilter := strings.Replace(podTenantFilter, "pc.tenant_id", "rec.tenant_id", 1)
			recStatusFilter := extractFilterSQL(&request, "status", "rec.status")
			recSeverityFilter := extractFilterSQL(&request, "severity", "rec.severity")
			podNamespaceFilter := extractFilterSQL(&request, "namespace", "pc.\"namespace\"")
			joinKeyword := "LEFT JOIN"
			if podNamespaceFilter != "" {
				joinKeyword = "JOIN"
			}
			// is_active: the finding's image is still run by an active pod. The pod
			// subquery holds active pods only, so "it joined" is the whole test. The
			// column was declared below without being selected here, so any request
			// naming it failed with `column "is_active" does not exist`.
			def := `
		(
			SELECT
				rec.tenant_id,
				rec.cloud_account_id                    AS account_id,
				rec.id,
				rec.severity,
				CASE
					WHEN rec.severity = 'Critical' THEN 10
					WHEN rec.severity = 'High'     THEN 8
					WHEN rec.severity = 'Medium'   THEN 5
					WHEN rec.severity = 'Low'      THEN 2
					WHEN rec.severity = 'Info'     THEN 1
					ELSE 0
				END                                     AS severity_weight,
				rec.status,
				rec.recommendation->>'image_name'       AS image,
				COALESCE(v.vuln_id, rec.recommendation->>'VulnerabilityID')       AS vulnerability_id,
				COALESCE(rec.recommendation->>'PkgID', v.details->>'pkg_id')     AS package_id,
				rec.created_at,
				rec.updated_at,
				cr.workload_name,
				cr.workload_type,
				cr.namespace,
				(cr.image IS NOT NULL)                  AS is_active,
				(` + VulnerabilityRecommendationSQL("rec", "v.") + `)::varchar    AS recommendation
			FROM recommendation rec
			LEFT JOIN vulnerabilities v ON v.id = rec.vulnerability_id
			` + joinKeyword + ` (
				SELECT DISTINCT
					pc.workload_name,
					pc.workload_type,
					pc."namespace",
					pc.cloud_account_id,
					pc.tenant_id,
					container->>'image' AS image
				FROM k8s_pods pc,
					LATERAL jsonb_array_elements(pc.meta->'config'->'containers') AS container
				WHERE pc.is_active IS NOT FALSE` + podAccountFilter + podTenantFilter + podNamespaceFilter + `
			) cr ON cr.cloud_account_id = rec.cloud_account_id
				AND cr.tenant_id        = rec.tenant_id
				AND cr.image            = rec.recommendation->>'image_name'
			WHERE rec.category            = 'Security'
				AND rec.rule_name         = 'image_scan'
				AND rec.account_object_id IS NOT NULL` + recAccountFilter + recTenantFilter + recStatusFilter + recSeverityFilter + `
		) AS t
		`
			return def, request, nil
		},
		Name:                "recommendation_security_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		NamespaceColumnName: "namespace",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
			},
			"id": {
				Type: ColumnDefinitionTypeString,
			},
			"severity": {
				Type: ColumnDefinitionTypeString,
			},
			"severity_weight": {
				Type: ColumnDefinitionTypeInt,
			},
			"status": {
				Type: ColumnDefinitionTypeString,
			},
			"image": {
				Type: ColumnDefinitionTypeString,
			},
			"vulnerability_id": {
				Type: ColumnDefinitionTypeString,
			},
			"package_id": {
				Type: ColumnDefinitionTypeString,
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"is_active": {
				Type: ColumnDefinitionTypeBoolean,
			},
			"workload_name": {
				Type: ColumnDefinitionTypeString,
			},
			"workload_type": {
				Type: ColumnDefinitionTypeString,
			},
			"namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"recommendation": {
				Type: ColumnDefinitionTypeJson,
			},
		},
	},
	"recommendation_security_groupings_v2": {
		// recommendations:Read (or Write) reads recommendations tenant-wide —
		// dynamic-RBAC custom grant, same query-engine mechanism as the events
		// tables. See the [2026-07] Troubleshoot cross-module data-widening entry
		// in docs/architecture-decisions.md.
		PermissionModule: "recommendations",
		Type:             Aggregate,
		Source:           database.Metastore,
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			// Extract filters before building the query. Status and severity filters go
			// inside the LATERAL (referencing rec2.*) so the planner can use the partial
			// index idx_recommendation_security_account_image_name. Account filter is used in both pod_container
			// CTE and the outer WHERE.
			// Namespace filter is pushed into the k8s_pods CTE so the planner can use
			// idx_k8s_pods_active_account_namespace and scan only pods in the target namespace
			// instead of all pods for the account.
			podAccountFilter := extractFilterSQL(&request, "account_id", "cr.cloud_account_id")
			outerAccountFilter := strings.Replace(podAccountFilter, "cr.cloud_account_id", "pc.cloud_account_id", 1)
			// Planner hint for cross-account requests — the tenant filter stays
			// enforced in the outer WHERE (it arrives as an _and clause; see
			// recommendation_security_v2 above). Both CTE paths alias k8s_pods as
			// cr; the recommendation sides already bind tenant via the pod rows.
			podTenantFilter := extractFilterSQL(&request, "tenant_id", "cr.tenant_id")
			podNamespaceFilter := extractFilterSQL(&request, "namespace", "cr.\"namespace\"")
			// rec2 alias is used in the heavy-path LATERAL; r alias is used in the light-path EXISTS.
			recStatusFilter := extractFilterSQL(&request, "status", "rec2.status")
			recSeverityFilter := extractFilterSQL(&request, "severity", "rec2.severity")
			lightRecStatusFilter := strings.Replace(recStatusFilter, "rec2.", "r.", 1)
			lightRecSeverityFilter := strings.Replace(recSeverityFilter, "rec2.", "r.", 1)

			// Light path: when EVERY column name in Columns, GroupBy, OrderBy, Where, and
			// Having is a pod-level field (namespace, workload_name, workload_type,
			// account_id, tenant_id) use an EXISTS query instead of the full
			// pod_container × recommendation join.
			nonPodColumns := map[string]bool{
				"id": true, "severity": true, "severity_weight": true, "status": true,
				"scan_status": true, "max_scan_status": true,
				"image": true, "vulnerability_id": true, "package_id": true,
				"created_at": true, "updated_at": true, "recommendation": true,
				"count": true, "count_severity_critical": true, "count_severity_high": true,
				"count_severity_medium": true, "count_severity_low": true, "count_severity_info": true,
				"count_workload_name": true, "count_image": true, "count_vulnerability_id": true,
				"count_package_id": true, "max_updated_at": true, "max_created_at": true,
			}
			isLightPath := len(request.Columns) > 0 && !requestReferencesColumns(request, nonPodColumns)
			if isLightPath {
				def := `
		(
			WITH pod_images AS MATERIALIZED (
				SELECT DISTINCT
					cr.namespace                   AS namespace,
					cr.workload_name               AS workload_name,
					cr.workload_type               AS workload_type,
					container->>'image'            AS image,
					cr.cloud_account_id            AS cloud_account_id,
					cr.tenant_id                   AS tenant_id
				FROM k8s_pods cr,
					lateral jsonb_array_elements(cr.meta->'config'->'containers') AS container
				WHERE cr.is_active IS NOT FALSE` + podAccountFilter + podTenantFilter + podNamespaceFilter + `
			)
			SELECT DISTINCT
				pi.namespace      AS namespace,
				pi.workload_name  AS workload_name,
				pi.workload_type  AS workload_type,
				pi.cloud_account_id AS account_id,
				pi.tenant_id      AS tenant_id
			FROM pod_images pi
			WHERE EXISTS (
				SELECT 1 FROM recommendation r
				WHERE r.recommendation->>'image_name' = pi.image
					AND r.cloud_account_id = pi.cloud_account_id
					AND r.tenant_id = pi.tenant_id
					AND r.category = 'Security'
					AND r.rule_name = 'image_scan'
					AND r.account_object_id IS NOT NULL` + lightRecStatusFilter + lightRecSeverityFilter + `
			)
		) as t
		`
				return def, request, nil
			}

			// Conditionally include expensive JSONB columns only when actually requested.
			// Skipping them when not needed avoids heap reads for large JSONB payloads.
			needsRecommendation := requestReferencesColumns(request, map[string]bool{"recommendation": true})
			needsVulnerabilityId := requestReferencesColumns(request, map[string]bool{"vulnerability_id": true, "count_vulnerability_id": true})
			needsPackageId := requestReferencesColumns(request, map[string]bool{"package_id": true, "count_package_id": true})

			// includeCleanImages surfaces successfully-scanned images that have ZERO
			// CVEs — they have an image_scan_summary row but no image_scan row — across
			// the Images, Apps, and severity-counter groupings so a clean image no
			// longer silently vanishes. Excluded only where a NULL-CVE synthetic row
			// would be wrong:
			//   - the per-CVE listing GROUPs BY vulnerability_id, so a NULL-CVE row would
			//     create a bogus bucket. That listing selects the RAW `vulnerability_id`
			//     column (nothing else does — `count_vulnerability_id` is fine, DISTINCT
			//     ignores the NULL), so gate on that. By name only, for the same reason:
			//     a count(DISTINCT vulnerability_id) passes the column as an arg.
			//   - a severity filter implies the user wants vulnerable rows, and clean
			//     rows have no severity, so they correctly drop out.
			// The status filter is applied to the clean branch itself (cleanStatusFilter
			// below) rather than disabling clean rows — summary rows are written
			// status='Open', so the default Status=Open view includes them.
			includeCleanImages := !requestNamesColumns(request, map[string]bool{"vulnerability_id": true}) &&
				recSeverityFilter == ""

			// v2 joins vulnerabilities against rec2.vulnerability_id — only added
			// when at least one of the three columns below actually needs it, same
			// "pay for what you use" rule the conditional columns themselves follow.
			// COALESCE falls back to the raw JSON-embedded value (pre-migration
			// shape) for any row the backfill couldn't link — see
			// VulnerabilityRecommendationSQL's doc comment for why that matters.
			lateralVulnJoin := ""
			lateralVulnCol, outerVulnCol := "", ""
			if needsVulnerabilityId {
				lateralVulnJoin = "\n\t\t\t\tLEFT JOIN vulnerabilities v2 ON v2.id = rec2.vulnerability_id"
				lateralVulnCol = ",\n\t\t\t\t\tCOALESCE(v2.vuln_id, rec2.recommendation->>'VulnerabilityID') as vulnerability_id"
				outerVulnCol = ",\n\t\t\t\t\tr.vulnerability_id as vulnerability_id"
			}
			lateralPkgCol, outerPkgCol := "", ""
			if needsPackageId {
				lateralVulnJoin = "\n\t\t\t\tLEFT JOIN vulnerabilities v2 ON v2.id = rec2.vulnerability_id"
				lateralPkgCol = ",\n\t\t\t\t\tCOALESCE(rec2.recommendation->>'PkgID', v2.details->>'pkg_id') as package_id"
				outerPkgCol = ",\n\t\t\t\t\tr.package_id as package_id"
			}
			lateralRecCol, outerRecCol := "", ""
			if needsRecommendation {
				lateralVulnJoin = "\n\t\t\t\tLEFT JOIN vulnerabilities v2 ON v2.id = rec2.vulnerability_id"
				lateralRecCol = ",\n\t\t\t\t\t(" + VulnerabilityRecommendationSQL("rec2", "v2.") + `)::varchar as recommendation`
				outerRecCol = ",\n\t\t\t\t\tr.recommendation as recommendation"
			}

			// cleanUnion adds one synthetic row per scanned-but-clean image (an
			// image_scan_summary row with no live image_scan row). Its column list must
			// line up with the CVE branch above: severity is an untyped NULL (adopts the
			// CVE branch's type, yields severity_weight 0 and no count_severity_* match),
			// status is the summary's own status (a real, valid enum value), and any
			// conditional package_id/recommendation columns mirror the CVE branch.
			// gated: includeCleanImages guarantees vulnerability_id is not selected here.
			cleanUnion := ""
			if includeCleanImages {
				// Column list must line up with the CVE branch, including whichever
				// conditional columns it projects. severity is an untyped NULL (adopts
				// the CVE branch's type → severity_weight 0, no count_severity_* match);
				// vulnerability_id/package_id are NULL (DISTINCT counts ignore them);
				// status is the summary row's own status (a valid enum value).
				cleanVulnCol := ""
				if needsVulnerabilityId {
					cleanVulnCol = ",\n\t\t\t\t\tNULL as vulnerability_id"
				}
				cleanPkgCol := ""
				if needsPackageId {
					cleanPkgCol = ",\n\t\t\t\t\tNULL as package_id"
				}
				cleanRecCol := ""
				if needsRecommendation {
					cleanRecCol = ",\n\t\t\t\t\ts.recommendation::varchar as recommendation"
				}
				// Apply the same status filter the CVE branch uses, retargeted to the
				// summary alias, so Status=Open includes clean rows (status='Open') and
				// Status=Archive excludes them. ReplaceAll (not Replace n=1) in case a
				// future status filter references the alias more than once.
				cleanStatusFilter := strings.ReplaceAll(recStatusFilter, "rec2.", "s.")
				// image_scan_summary rows key account_object_id to the image name, so we
				// match on that indexed column directly instead of parsing the JSON.
				cleanUnion = `
				UNION ALL
				SELECT s.id, NULL as severity, s.status, s.created_at, s.updated_at, s.recommendation->>'status' as scan_status` + cleanVulnCol + cleanPkgCol + cleanRecCol + `
				FROM recommendation s
				WHERE s.cloud_account_id = pc.cloud_account_id
					AND s.tenant_id        = pc.tenant_id
					AND s.account_object_id = pc.image
					AND s.category          = 'Security'
					AND s.rule_name         = 'image_scan_summary'
					AND s.status           != 'Archive'` + cleanStatusFilter + `
					AND NOT EXISTS (
						SELECT 1 FROM recommendation v
						WHERE v.cloud_account_id = pc.cloud_account_id
							AND v.tenant_id        = pc.tenant_id
							AND v.recommendation->>'image_name' = pc.image
							AND v.category          = 'Security'
							AND v.rule_name         = 'image_scan'
							AND v.account_object_id IS NOT NULL
							AND v.status           != 'Archive'
					)`
			}

			// Heavy path: LATERAL + OFFSET 0 forces the planner to use a nested-loop
			// against idx_recommendation_security_image_name_join, probing once per
			// distinct (account, tenant, image) from pod_container. Without OFFSET 0 the planner collapses the LATERAL
			// into a merge join that scans all security rows for the account.
			// MATERIALIZED on pod_container prevents it from being inlined into the outer
			// join, keeping it as a small driving set for the nested loop.
			def := `
		(
			WITH pod_container AS MATERIALIZED (
				SELECT DISTINCT
					cr.workload_name     AS workload_name,
					cr.workload_type     AS workload_type,
					cr."namespace"       AS "namespace",
					cr.cloud_account_id  AS cloud_account_id,
					container->>'image'  AS image,
					cr.tenant_id         AS tenant_id
				FROM k8s_pods cr,
					lateral jsonb_array_elements(cr.meta->'config'->'containers') AS container
				WHERE cr.is_active IS NOT FALSE` + podAccountFilter + podTenantFilter + podNamespaceFilter + `
			)
			SELECT
				pc.tenant_id         AS tenant_id,
				pc.cloud_account_id  AS account_id,
				r.id                 AS id,
				r.severity,
				CASE
					WHEN r.severity = 'Critical' THEN 10
					WHEN r.severity = 'High'     THEN 8
					WHEN r.severity = 'Medium'   THEN 5
					WHEN r.severity = 'Low'      THEN 2
					WHEN r.severity = 'Info'     THEN 1
					ELSE 0
				END AS severity_weight,
				r.status,
				r.scan_status        AS scan_status,
				pc.image             AS image,
				r.created_at         AS created_at,
				r.updated_at         AS updated_at,
				pc.workload_name,
				pc.workload_type,
				pc.namespace` + outerVulnCol + outerPkgCol + outerRecCol + `
			FROM pod_container pc,
			LATERAL (
				SELECT rec2.id, rec2.severity, rec2.status, rec2.created_at, rec2.updated_at, NULL::text as scan_status` + lateralVulnCol + lateralPkgCol + lateralRecCol + `
				FROM recommendation rec2` + lateralVulnJoin + `
				WHERE rec2.cloud_account_id = pc.cloud_account_id
					AND rec2.tenant_id      = pc.tenant_id
					AND rec2.recommendation->>'image_name' = pc.image
					AND rec2.category          = 'Security'
					AND rec2.rule_name         = 'image_scan'
					AND rec2.account_object_id IS NOT NULL` + recStatusFilter + recSeverityFilter + cleanUnion + `
				OFFSET 0
			) r
			WHERE 1=1` + outerAccountFilter + `
		) AS t
		`
			return def, request, nil
		},
		Name:                "recommendation_security_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		NamespaceColumnName: "namespace",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
			},
			"id": {
				Type: ColumnDefinitionTypeString,
			},
			"severity": {
				Type: ColumnDefinitionTypeString,
			},
			"severity_weight": {
				Type: ColumnDefinitionTypeInt,
			},
			"status": {
				Type: ColumnDefinitionTypeString,
			},
			// scan_status is the image's scan OUTCOME (clean|vulnerable|failed|
			// unscannable) from the image_scan_summary row, distinct from `status`
			// (the Open/Archive lifecycle column). NULL on per-CVE rows. Use the
			// aggregated max_scan_status in listings — one image = one group.
			"scan_status": {
				Type: ColumnDefinitionTypeString,
			},
			"max_scan_status": {
				Type:         ColumnDefinitionTypeString,
				Def:          "max(scan_status)",
				IsAggregated: true,
			},
			"image": {
				Type: ColumnDefinitionTypeString,
			},
			"vulnerability_id": {
				Type: ColumnDefinitionTypeString,
			},
			"package_id": {
				Type: ColumnDefinitionTypeString,
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"is_active": {
				Type: ColumnDefinitionTypeBoolean,
			},
			"workload_name": {
				Type: ColumnDefinitionTypeString,
			},
			"workload_type": {
				Type: ColumnDefinitionTypeString,
			},
			"namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
			"count_severity_critical": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when severity = 'Critical' then 1 end)",
				IsAggregated: true,
			},
			"count_severity_high": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when severity = 'High' then 1 end)",
				IsAggregated: true,
			},
			"count_severity_medium": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when severity = 'Medium' then 1 end)",
				IsAggregated: true,
			},
			"count_severity_low": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when severity = 'Low' then 1 end)",
				IsAggregated: true,
			},
			"count_severity_info": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when severity = 'Info' then 1 end)",
				IsAggregated: true,
			},
			"count_workload_name": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(distinct workload_name)",
				IsAggregated: true,
			},
			"count_image": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(distinct image)",
				IsAggregated: true,
			},
			"count_vulnerability_id": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(distinct vulnerability_id)",
				IsAggregated: true,
			},
			"count_package_id": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(distinct package_id)",
				IsAggregated: true,
			},
			"max_updated_at": {
				Type:         ColumnDefinitionTypeDatetime,
				Def:          "max(updated_at)",
				IsAggregated: true,
			},
			"max_created_at": {
				Type:         ColumnDefinitionTypeDatetime,
				Def:          "max(created_at)",
				IsAggregated: true,
			},
		},
	},
	"llm_conversation_feedback_v2": {
		// ai_conversations:Read (or Write) reads AI conversations tenant-wide —
		// dynamic-RBAC custom grant, same query-engine mechanism as the events
		// tables. See the [2026-07] Ask-Nudgebee data-widening entry in
		// docs/architecture-decisions.md.
		PermissionModule:    "ai_conversations",
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 "llm_conversation_feedback",
		Name:                "llm_conversation_feedback_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "cloud_account_id",
		// conversation_id is free text here; only a uuid can name a conversation.
		ExtraAccountScope: conversationTargetScope(feedbackConversationId, conversationOwnerOf(feedbackConversationId)),
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id::varchar",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"cloud_account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"module": {
				Type: ColumnDefinitionTypeString,
				Def:  "module",
			},
			"question": {
				Type: ColumnDefinitionTypeString,
				Def:  "question",
			},
			"useful": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "useful",
			},
			"additional_notes": {
				Type: ColumnDefinitionTypeString,
				Def:  "additional_notes",
			},
			"session_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "session_id",
			},
			"updated_at": {
				Type: ColumnDefinitionTypeString,
				Def:  "updated_at",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			"llm_response": {
				Type: ColumnDefinitionTypeString,
				Def:  "llm_response",
			},
			"user_corrected_response": {
				Type: ColumnDefinitionTypeString,
				Def:  "user_corrected_response",
			},
			"conversation_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "conversation_id",
			},
			"user_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "user_id",
			},
		},
	},
	// llm_conversation_agent_critiques has no tenant_id column of its own —
	// joined in from llm_conversations so the usual tenant/account scoping
	// still applies.
	"llm_conversation_agent_critiques_v2": {
		Type:                Derived,
		Source:              database.Metastore,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Name:                "llm_conversation_agent_critiques_v2",
		ExtraAccountScope:   conversationTargetScope("llm_conversation_agent_critiques_v2.conversation_id::uuid", conversationOwnerOf("llm_conversation_agent_critiques_v2.conversation_id::uuid")),
		PermissionModule:    "critiques",
		Def: `(
			SELECT
				cr.id::text as id,
				cr.conversation_id::text as conversation_id,
				cr.message_id::text as message_id,
				cr.account_id::text as account_id,
				c.tenant_id::text as tenant_id,
				cr.agent_name,
				cr.critiqued_content,
				cr.input,
				cr.critique_type,
				cr.feedback,
				cr.decision,
				cr.created_at
			FROM llm_conversation_agent_critiques cr
			JOIN llm_conversations c ON c.id = cr.conversation_id
		) as llm_conversation_agent_critiques_v2`,
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"conversation_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "conversation_id",
			},
			"message_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "message_id",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_id",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"agent_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "agent_name",
			},
			"critiqued_content": {
				Type: ColumnDefinitionTypeString,
				Def:  "critiqued_content",
			},
			"input": {
				Type: ColumnDefinitionTypeString,
				Def:  "input",
			},
			"critique_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "critique_type",
			},
			"feedback": {
				Type: ColumnDefinitionTypeString,
				Def:  "feedback",
			},
			"decision": {
				Type: ColumnDefinitionTypeString,
				Def:  "decision",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
		},
	},
	"k8s_workloads_v2": {
		PermissionModule:    "k8s",
		Type:                Normal,
		Source:              database.Metastore,
		Def:                 "k8s_workloads",
		Name:                "k8s_workloads_v2",
		AccountIdColumnName: "account_id",
		TenantIdColumnName:  "tenant_id",
		NamespaceColumnName: "namespace",
		UpdateFilters: func(ctx *security.RequestContext, request QueryRequest) (QueryRequest, error) {
			if !tenant.IsFeatureEnabled(ctx, ctx.GetSecurityContext().GetTenantId(), tenant.FEATURE_RBACK_K8S_ACCESS) {
				return request, nil
			}
			accountId := ""
			if binaryClause, ok := request.Where.Binary["account_id"]; ok {
				if accountIdAny, ok := binaryClause[Eq]; ok {
					accountId = accountIdAny.(string)
				}
			}

			if accountId == "" {
				return QueryRequest{}, errors.New("accountId is required")
			}
			workloads, err := ctx.GetSecurityContext().ListK8sObjectNames(accountId, "workloads", security.K8sRbacPermissionTypeList)
			if err != nil {
				return request, err
			}

			request.Where.And = append(request.Where.And, QueryWhereClause{
				Binary: BinaryWhereClause{
					"workload_fqdn": {
						In: workloads,
					},
				},
			})

			return request, err
		},
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_resource_id",
			},
			"external_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "external_id",
			},
			"namespace": {
				Type: ColumnDefinitionTypeString,
				Def:  "namespace",
			},
			"is_active": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "is_active",
			},
			"total_pods": {
				Type: ColumnDefinitionTypeInt,
				Def:  "total_pods",
			},
			"ready_pods": {
				Type: ColumnDefinitionTypeInt,
				Def:  "ready_pods",
			},
			"name": {
				Type: ColumnDefinitionTypeString,
				Def:  "name",
			},
			"kind": {
				Type: ColumnDefinitionTypeString,
				Def:  "kind",
			},
			"creation_time": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "creation_time",
			},
			"last_seen": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "last_seen",
			},
			"labels": {
				Type: ColumnDefinitionTypeJson,
				Def:  "labels",
			},
			"meta": {
				Type: ColumnDefinitionTypeJson,
				Def:  "meta",
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "updated_at",
			},
			"workload_fqdn": {
				Type: ColumnDefinitionTypeString,
				Def:  "concat(namespace, '/', name)",
			},
			"hpa": {
				Type: ColumnDefinitionTypeJson,
				Def:  "hpa",
			},
			// hpa alone cannot tell a workload with no HPA from one the sync has not
			// seen, so read it with this: unknown, present or absent.
			"hpa_status": {
				Type: ColumnDefinitionTypeString,
				Def:  "fn_k8s_workload_hpa_status(k8s_workloads.hpa, k8s_workloads.created_at, (SELECT a.connection_status FROM agent a WHERE a.cloud_account_id = k8s_workloads.cloud_account_id AND a.type = 'k8s' LIMIT 1))",
			},
		},
	},
	"k8s_pods_v2": {
		PermissionModule:    "k8s",
		Type:                Normal,
		Source:              database.Metastore,
		Def:                 "k8s_pods",
		Name:                "k8s_pods_v2",
		AccountIdColumnName: "account_id",
		TenantIdColumnName:  "tenant_id",
		NamespaceColumnName: "namespace",
		UpdateFilters: func(ctx *security.RequestContext, request QueryRequest) (QueryRequest, error) {
			if !tenant.IsFeatureEnabled(ctx, ctx.GetSecurityContext().GetTenantId(), tenant.FEATURE_RBACK_K8S_ACCESS) {
				return request, nil
			}

			accountId := ""
			if binaryClause, ok := request.Where.Binary["account_id"]; ok {
				if accountIdAny, ok := binaryClause[Eq]; ok {
					accountId = accountIdAny.(string)
				}
			}
			if accountId == "" {
				return QueryRequest{}, errors.New("accountId is required")
			}

			workloads, err := ctx.GetSecurityContext().ListK8sObjectNames(accountId, "pods", security.K8sRbacPermissionTypeList)
			if err != nil {
				return request, err
			}

			request.Where.And = append(request.Where.And, QueryWhereClause{
				Binary: BinaryWhereClause{
					"pod_fqdn": {
						In: workloads,
					},
				},
			})
			return request, nil
		},
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_resource_id",
			},
			"external_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "external_id",
			},
			"name": {
				Type: ColumnDefinitionTypeString,
				Def:  "name",
			},
			"workload_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "workload_type",
			},
			"workload_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "workload_name",
			},
			"namespace": {
				Type: ColumnDefinitionTypeString,
				Def:  "namespace",
			},
			"status": {
				Type: ColumnDefinitionTypeString,
				Def:  "status",
			},
			// The status a human recognises, mirroring what kubectl prints. `status`
			// above is only the pod PHASE, which is "Running" for a pod stuck in
			// CrashLoopBackOff and "Pending" for one stuck in ImagePullBackOff -- so
			// on its own it cannot distinguish a broken pod from a healthy one. The
			// reason kubectl shows lives in the container statuses, which the agent
			// ships in meta.status_info.
			//
			// Precedence follows kubectl: an init container that is not done blocks
			// the pod, so its reason wins; then the app containers; falling back to
			// NULL so callers can use `status` when there is nothing more specific.
			// Computed rather than stored: it changes with every container
			// transition, and a column would need a migration plus a writer.
			"container_status": {
				Type: ColumnDefinitionTypeString,
				Def:  `COALESCE(container_status, ` + podContainerStatusExpr("meta") + `)`,
			},
			// What the Status filter and the Summary counts are keyed on: the
			// container reason when there is one, the phase otherwise -- the same
			// value the table renders, so filtering for CrashLoopBackOff returns
			// exactly the rows that read CrashLoopBackOff.
			//
			// The stored column only, with no jsonb fallback: unlike
			// container_status above this one lands in WHERE and GROUP BY, where it
			// is evaluated for every row scanned rather than the 25 on screen.
			"display_status": {
				Type: ColumnDefinitionTypeString,
				Def:  "COALESCE(container_status, status)",
			},
			"node_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "node_name",
			},
			"is_active": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "is_active",
			},
			"restart_count": {
				Type: ColumnDefinitionTypeJson,
				Def:  "restart_count",
			},
			"creation_time": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "creation_time",
			},
			"last_seen": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "creation_time",
			},
			"labels": {
				Type: ColumnDefinitionTypeJson,
				Def:  "labels",
			},
			"meta": {
				Type: ColumnDefinitionTypeJson,
				Def:  "meta",
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "updated_at",
			},
			"pod_fqdn": {
				Type: ColumnDefinitionTypeString,
				Def:  "concat(namespace, '/', name)",
			},
		},
	},
	"k8s_namespaces_v2": {
		PermissionModule:    "k8s",
		Type:                Normal,
		Source:              database.Metastore,
		Def:                 "k8s_namespaces",
		DefGenerator:        k8sNamespacesDef,
		Name:                "k8s_namespaces_v2",
		AccountIdColumnName: "account_id",
		TenantIdColumnName:  "tenant_id",
		NamespaceColumnName: "name",
		UpdateFilters: func(ctx *security.RequestContext, request QueryRequest) (QueryRequest, error) {
			if !tenant.IsFeatureEnabled(ctx, ctx.GetSecurityContext().GetTenantId(), tenant.FEATURE_RBACK_K8S_ACCESS) {
				return request, nil
			}

			accountId := ""
			if binaryClause, ok := request.Where.Binary["account_id"]; ok {
				if accountIdAny, ok := binaryClause[Eq]; ok {
					accountId = accountIdAny.(string)
				}
			}
			if accountId == "" {
				return QueryRequest{}, errors.New("accountId is required")
			}

			namespaces, err := ctx.GetSecurityContext().ListK8sObjectNames(accountId, "namespaces", security.K8sRbacPermissionTypeList)
			if err != nil {
				return request, err
			}

			request.Where.And = append(request.Where.And, QueryWhereClause{
				Binary: BinaryWhereClause{
					"name": {
						In: namespaces,
					},
				},
			})
			return request, nil
		},
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"name": {
				Type: ColumnDefinitionTypeString,
				Def:  "name",
			},
			"is_active": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "is_active",
			},
			// Computed by k8sNamespacesDef. The k8s_namespaces table has columns
			// of the same names, but the agent sends zeros for both
			// (k8s-agent runner/pkg/discovery/converters.go convertNamespace).
			"workload_count": {
				Type: ColumnDefinitionTypeInt,
				Def:  "workload_count",
			},
			"pod_count": {
				Type: ColumnDefinitionTypeInt,
				Def:  "pod_count",
			},
			"creation_time": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "creation_time",
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "updated_at",
			},
		},
	},
	"k8s_workload_groupings_v2": {
		PermissionModule:    "k8s",
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 "k8s_workloads",
		Name:                "k8s_workload_groupings_v2",
		AccountIdColumnName: "account_id",
		TenantIdColumnName:  "tenant_id",
		NamespaceColumnName: "namespace",
		UpdateFilters: func(ctx *security.RequestContext, request QueryRequest) (QueryRequest, error) {
			if !tenant.IsFeatureEnabled(ctx, ctx.GetSecurityContext().GetTenantId(), tenant.FEATURE_RBACK_K8S_ACCESS) {
				return request, nil
			}
			accountId := ""
			if binaryClause, ok := request.Where.Binary["cloud_account_id"]; ok {
				if accountIdAny, ok := binaryClause[Eq]; ok {
					accountId = accountIdAny.(string)
				}
			}

			if accountId == "" {
				return QueryRequest{}, errors.New("accountId is required")
			}
			workloads, err := ctx.GetSecurityContext().ListK8sObjectNames(accountId, "workloads", security.K8sRbacPermissionTypeList)
			if err != nil {
				return request, err
			}

			request.Where.And = append(request.Where.And, QueryWhereClause{
				Binary: BinaryWhereClause{
					"workload_fqdn": {
						In: workloads,
					},
				},
			})

			return request, err
		},
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_resource_id",
			},
			"external_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "external_id",
			},
			"namespace": {
				Type: ColumnDefinitionTypeString,
				Def:  "namespace",
			},
			"is_active": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "is_active",
			},
			"name": {
				Type: ColumnDefinitionTypeString,
				Def:  "name",
			},
			"kind": {
				Type: ColumnDefinitionTypeString,
				Def:  "kind",
			},
			"workload_fqdn": {
				Type: ColumnDefinitionTypeString,
				Def:  "concat(namespace, '/', name)",
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
			"deployment_count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when kind='Deployment' then 1 end)",
				IsAggregated: true,
			},
			"statefulset_count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when kind='StatefulSet' then 1 end)",
				IsAggregated: true,
			},
			"daemonset_count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when kind='DaemonSet' then 1 end)",
				IsAggregated: true,
			},
			"replicaset_count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when kind='ReplicaSet' then 1 end)",
				IsAggregated: true,
			},
			"job_count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when kind='Job' then 1 end)",
				IsAggregated: true,
			},
			"cronjob_count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when kind='CronJob' then 1 end)",
				IsAggregated: true,
			},
			"rollout_count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(case when kind='Rollout' then 1 end)",
				IsAggregated: true,
			},
		},
	},
	"k8s_pod_groupings_v2": {
		PermissionModule:    "k8s",
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 "k8s_pods",
		Name:                "k8s_pod_groupings_v2",
		AccountIdColumnName: "account_id",
		TenantIdColumnName:  "tenant_id",
		NamespaceColumnName: "namespace",
		UpdateFilters: func(ctx *security.RequestContext, request QueryRequest) (QueryRequest, error) {
			if !tenant.IsFeatureEnabled(ctx, ctx.GetSecurityContext().GetTenantId(), tenant.FEATURE_RBACK_K8S_ACCESS) {
				return request, nil
			}

			accountId := ""
			if binaryClause, ok := request.Where.Binary["account_id"]; ok {
				if accountIdAny, ok := binaryClause[Eq]; ok {
					accountId = accountIdAny.(string)
				}
			}
			if accountId == "" {
				return QueryRequest{}, errors.New("accountId is required")
			}

			workloads, err := ctx.GetSecurityContext().ListK8sObjectNames(accountId, "pods", security.K8sRbacPermissionTypeList)
			if err != nil {
				return request, err
			}

			request.Where.And = append(request.Where.And, QueryWhereClause{
				Binary: BinaryWhereClause{
					"pod_fqdn": {
						In: workloads,
					},
				},
			})
			return request, nil
		},
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_resource_id",
			},
			"external_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "external_id",
			},
			"name": {
				Type: ColumnDefinitionTypeString,
				Def:  "name",
			},
			"workload_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "workload_type",
			},
			"workload_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "workload_name",
			},
			"namespace": {
				Type: ColumnDefinitionTypeString,
				Def:  "namespace",
			},
			"status": {
				Type: ColumnDefinitionTypeString,
				Def:  "status",
			},
			"node_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "node_name",
			},
			"is_active": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "is_active",
			},
			"pod_fqdn": {
				Type: ColumnDefinitionTypeString,
				Def:  "concat(namespace, '/', name)",
			},
			// The pods list sends one where to both tables -- rows from
			// k8s_pods_v2, the result count from here -- so a column missing on
			// this side fails the count with "column not found in table" the
			// moment the user picks a status.
			//
			// container_status is the stored column alone here, without the jsonb
			// fallback k8s_pods_v2 adds for display: this table only ever groups
			// and filters, and a jsonb read in a WHERE runs for every row scanned
			// (minutes over the 333k historical pods one account holds), not for
			// the page being shown.
			"container_status": {
				Type: ColumnDefinitionTypeString,
				Def:  "container_status",
			},
			"display_status": {
				Type: ColumnDefinitionTypeString,
				Def:  "COALESCE(container_status, status)",
			},
			"creation_time": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "creation_time",
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"k8s_namespace_groupings_v2": {
		PermissionModule:    "k8s",
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 "k8s_namespaces",
		Name:                "k8s_namespaces_v2",
		AccountIdColumnName: "account_id",
		TenantIdColumnName:  "tenant_id",
		NamespaceColumnName: "name",
		UpdateFilters: func(ctx *security.RequestContext, request QueryRequest) (QueryRequest, error) {
			if !tenant.IsFeatureEnabled(ctx, ctx.GetSecurityContext().GetTenantId(), tenant.FEATURE_RBACK_K8S_ACCESS) {
				return request, nil
			}

			accountId := ""
			if binaryClause, ok := request.Where.Binary["cloud_account_id"]; ok {
				if accountIdAny, ok := binaryClause[Eq]; ok {
					accountId = accountIdAny.(string)
				}
			}
			if accountId == "" {
				return QueryRequest{}, errors.New("accountId is required")
			}

			namespaces, err := ctx.GetSecurityContext().ListK8sObjectNames(accountId, "namespaces", security.K8sRbacPermissionTypeList)
			if err != nil {
				return request, err
			}

			request.Where.And = append(request.Where.And, QueryWhereClause{
				Binary: BinaryWhereClause{
					"name": {
						In: namespaces,
					},
				},
			})
			return request, nil
		},
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"name": {
				Type: ColumnDefinitionTypeString,
				Def:  "name",
			},
			"is_active": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "is_active",
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"k8s_workloads_cloud_account_monitoring_v2": {
		PermissionModule: "k8s",
		Type:             Normal,
		Source:           database.Metastore,
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			// Push down account_id filter into the event_count CTE to avoid full scan of events table (61GB)
			eventAccountFilter := extractFilterSQL(&request, "account_id", "e2.cloud_account_id")
			def := `(WITH event_count AS (
			SELECT
				subject_name,
				subject_namespace,
				count(*) AS event_count,
				e2.aggregation_key,
				e2.cloud_account_id,
				e2.cloud_resource_id,
				DATE_TRUNC('HOUR', e2.created_at) AS event_date,
				SUM(case when aggregation_key in ('KubePodCrashLooping', 'ReportCrashLoop', 'CPUThrottlingHigh', 'image_pull_backoff_reporter', 'pod_oom_killer_enricher') then 1 else 0 end) pod_error_count,
				SUM(case when aggregation_key in ('HighErrorCriticalLogs', 'ApplicationAPIFailures') then 1 else 0 end) application_error_count
			FROM
				events e2
			WHERE
				e2.finding_type = 'issue'
				AND e2.priority != 'DEBUG'` + eventAccountFilter + `
			GROUP BY
				aggregation_key,
				cloud_account_id,
				cloud_resource_id,
				subject_name,
				subject_namespace,
				DATE_TRUNC('HOUR', e2.created_at)
		), workload_slo_report AS (
			SELECT
				status,
				config_id,
				bad_events_count,
				good_events_count,
				RANK() OVER (
					PARTITION BY config_id
					ORDER BY sr.created_at DESC
				) rn
			FROM
				slo_report sr
		), workload_slo AS (
			SELECT
				SUM(CASE WHEN sr.status = 'FIRING' THEN 1 ELSE 0 END) AS failed_slo_count,
				COUNT(*) AS total_slo_count,
				sc.workload_name,
				sc.workload_namespace,
				sc.tenant_id,
				sc.cloud_account_id
			FROM
				slo_config sc
				inner JOIN workload_slo_report sr ON sr.config_id = sc.id
					AND sr.rn = 1
					AND sc.enabled = true
			GROUP BY
				sc.tenant_id,
				sc.cloud_account_id,
				sc.workload_name,
				sc.workload_namespace
		) , workload_list as (
		select
			ksw.tenant_id AS tenant_id,
			ksw.cloud_account_id as cloud_account_id ,
			ksw.name,
			ksw.cloud_resource_id AS cloud_resource_id,
			ksw.namespace,
			ksw.is_active ,
			ksw.kind ,
			ksw.total_pods,
			ksw.creation_time,
			ksw.ready_pods,
			slo.failed_slo_count,
			slo.total_slo_count
		from
		k8s_workloads ksw
		left join workload_slo slo on
		slo.tenant_id = ksw.tenant_id
		and slo.cloud_account_id = ksw.cloud_account_id
		and slo.workload_name = ksw."name"
		and slo.workload_namespace = ksw."namespace"
		)
		SELECT
			kw.tenant_id AS tenant_id,
			kw.name,
			kw.cloud_resource_id AS workload_id,
			kw.namespace,
			kw.total_pods,
			kw.creation_time,
			kw.ready_pods,
			ca.id AS account_id,
			ca.account_name,
			SUM(event_count) AS event_count,
			SUM(pod_error_count) AS pod_error_count,
			SUM(application_error_count) AS application_error_count,
			kw.failed_slo_count AS failed_slo_count,
			kw.total_slo_count AS total_slo_count
		FROM
			workload_list kw
		INNER JOIN cloud_accounts ca ON
			kw.cloud_account_id = ca.id
		LEFT JOIN event_count ON
			event_count.subject_name LIKE kw.name || '%'
			AND event_count.subject_namespace = kw."namespace"
			AND event_count.cloud_account_id = kw.cloud_account_id
			AND event_count.event_date > (CURRENT_TIMESTAMP - INTERVAL '24 hours')
		WHERE
			kw.is_active = true
			AND kw.kind IN ('Deployment', 'StatefulSet', 'DaemonSet', 'Rollout')
			AND kw."namespace" NOT IN ('kube-system')
		GROUP BY
			kw.tenant_id,
			kw.name,
			kw.cloud_resource_id,
			kw."namespace",
			kw.total_pods,
			kw.ready_pods,
			ca.id,
			ca.account_name,
			kw.creation_time,
			kw.failed_slo_count,
			kw.total_slo_count
		) as kwca`
			return def, request, nil
		},
		Name:                "k8s_workloads_cloud_account_monitoring",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		NamespaceColumnName: "namespace",
		Columns: map[string]ColumnDefinition{
			"name": {
				Type: ColumnDefinitionTypeString,
				Def:  "name",
			},
			"account_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_name",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_id",
			},
			"namespace": {
				Type: ColumnDefinitionTypeString,
				Def:  "namespace",
			},
			"workload_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "workload_id",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"ready_pods": {
				Type: ColumnDefinitionTypeInt,
				Def:  "ready_pods",
			},
			"total_pods": {
				Type: ColumnDefinitionTypeInt,
				Def:  "total_pods",
			},
			"event_count": {
				Type: ColumnDefinitionTypeInt,
				Def:  "event_count",
			},
			"creation_time": {
				Type: ColumnDefinitionTypeString,
				Def:  "creation_time",
			},
			"pod_error_count": {
				Type: ColumnDefinitionTypeInt,
				Def:  "pod_error_count",
			},
			"application_error_count": {
				Type: ColumnDefinitionTypeInt,
				Def:  "application_error_count",
			},
			"failed_slo_count": {
				Type: ColumnDefinitionTypeInt,
				Def:  "failed_slo_count",
			},
			"total_slo_count": {
				Type: ColumnDefinitionTypeInt,
				Def:  "total_slo_count",
			},
		},
	},
	"k8s_workloads_cloud_account_monitoring_recommendations_v2": {
		PermissionModule: "k8s",
		Type:             Normal,
		Source:           database.Metastore,
		Def: `(SELECT
			kw.name as workload_name,
			kw.namespace,
			kw.kind as workload_type,
			kw.cloud_account_id,
			kw.tenant_id,
			count(*) as recommendation_count
		FROM
			k8s_workloads kw
		INNER JOIN recommendation r
			ON
			kw.cloud_account_id = r.cloud_account_id
			AND kw.tenant_id = r.tenant_id
			AND kw.cloud_resource_id = r.resource_id
		WHERE
			r.status = 'Open'
			AND rule_name = 'pod_right_sizing'
		GROUP BY
			kw.name,
			kw.namespace,
			kw.kind,
			kw.cloud_account_id,
			kw.tenant_id) as kwcamr`,
		Name:                "k8s_workloads_cloud_account_monitoring_recommendations_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "cloud_account_id",
		NamespaceColumnName: "namespace",
		Columns: map[string]ColumnDefinition{
			"workload_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "workload_name",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"namespace": {
				Type: ColumnDefinitionTypeString,
				Def:  "namespace",
			},
			"recommendation_count": {
				Type: ColumnDefinitionTypeInt,
				Def:  "recommendation_count",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
		},
	},
	"cloud_metric_groupings_v2": {
		Type:                Aggregate,
		Source:              database.AgentMetrices,
		Def:                 "cloud_resource_metric",
		Name:                "cloud_metric_groupings_v2",
		PermissionModule:    "cloud",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"region_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "region_name",
			},
			"service_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "service_name",
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_resource_id",
			},
			"resource_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_resource_type",
			},
			"metric": {
				Type: ColumnDefinitionTypeString,
				Def:  "metric",
			},
			"timestamp": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "timestamp",
			},
			"count_value": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
			"sum_value": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(value)",
				IsAggregated: true,
			},
			"avg_value": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "avg(value)",
				IsAggregated: true,
			},
			"min_value": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "min(value)",
				IsAggregated: true,
			},
			"max_value": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "max(value)",
				IsAggregated: true,
			},
		},
	},
	"recommendation_security_cis_groupings_v2": {
		// recommendations:Read — same module as recommendation_security_v2.
		PermissionModule: "recommendations",
		Type:             Aggregate,
		Source:           database.Metastore,
		Def: `(select *
								, (case when severity = 'Critical' then 10 
										when severity = 'High' then 8 
										when severity = 'Medium' then 5 
										when severity = 'Low' then 2 
										when severity = 'Info' then 1 
										else 0 end) as severity_weight
								from recommendation where rule_name = 'k8s-cis-1.23'
							) as r`,
		Name:                "recommendation_security_cis_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"severity": {
				Type: ColumnDefinitionTypeString,
			},
			"severity_weight": {
				Type: ColumnDefinitionTypeInt,
			},
			"rule_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "recommendation ->> 'Id'",
			},
			"status": {
				Type: ColumnDefinitionTypeString,
				Def:  "status",
			},
			"rule_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "recommendation ->> 'Name'",
			},
			"rule_description": {
				Type: ColumnDefinitionTypeString,
				Def:  "recommendation ->> 'Description'",
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				IsAggregated: true,
				Def:          "count(*)",
			},
			"updated_at": {
				Type:         ColumnDefinitionTypeDatetime,
				IsAggregated: true,
				Def:          "max(updated_at)",
			},
		},
	},
	"recommendations_v2": {
		// recommendations:Read (or Write) reads recommendations tenant-wide —
		// dynamic-RBAC custom grant, same query-engine mechanism as the events
		// tables. See the [2026-07] Troubleshoot cross-module data-widening entry
		// in docs/architecture-decisions.md.
		PermissionModule: "recommendations",
		Type:             Normal,
		Source:           database.Metastore,
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			pushdownFilters := extractFilterSQL(&request, "account_id", "r.cloud_account_id")
			// needsWindow: is_primary_recommendation is a ROW_NUMBER() OVER (...) window,
			// which Postgres cannot compute until it has materialized every row in the
			// partition — that defeats the ORDER BY .. LIMIT top-N pushdown every paginated
			// caller relies on. The two real production callers (the main recommendations
			// table, the vulnerabilities list) never reference this column; only the
			// dashboard-panel "Is primary" filter/column does. Gated the same way as the
			// sibling recommendation_groupings_v2 generator above (windowRequiringCols).
			needsWindow := requestReferencesColumns(request, map[string]bool{"is_primary_recommendation": true})
			// status/id/rule_name/account_object_id pre-window can crown the wrong
			// row primary (same bug class as recommendation_groupings_v2 above).
			if !needsWindow {
				pushdownFilters += extractFilterSQL(&request, "status", "r.status")
				pushdownFilters += extractFilterSQL(&request, "id", "r.id")
				pushdownFilters += extractFilterSQL(&request, "rule_name", "r.rule_name")
				pushdownFilters += extractFilterSQL(&request, "account_object_id", "r.account_object_id")
			} else {
				// Terminal rows can still be kept out of the window when the
				// status filter would discard them anyway.
				pushdownFilters += nonTerminalStatusPushdown(&request, "r.status")
			}
			// Push tenant_id and category into the CTE WHERE so the ROW_NUMBER()
			// window is computed over only the relevant slice. The window's
			// PARTITION BY does NOT include tenant_id, so the planner cannot push
			// an outer tenant filter through the window fence — without this the
			// CTE scans every tenant's recommendations (hundreds of thousands of
			// rows) before the outer query narrows to one tenant. category IS in
			// the PARTITION BY (partitions are per-category, so filtering it keeps
			// resource_rank correct) and lets the composite
			// tenant_status_category_rule_name index drive the scan.
			pushdownFilters += extractFilterSQL(&request, "category", "r.category")
			// Fail closed: a non-super-admin must always be tenant-scoped. The
			// query framework (service.go) also appends a tenant filter on the
			// outer query, but only when tenant_id is non-empty — so guard here
			// rather than silently returning unscoped rows for an empty tenant.
			sc := ctx.GetSecurityContext()
			tenantId := sc.GetTenantId()
			if tenantId == "" && !sc.IsSuperAdmin() {
				return "", request, fmt.Errorf("tenant_id is required")
			}
			if tenantId != "" {
				pushdownFilters += " AND r.tenant_id = " + (&postgresDialect{}).QuoteLiteral(tenantId)
			}
			// Search (see recommendationSearchColumn): narrows the scan on the
			// lean path, applied after ranking on the windowed one.
			search, err := extractRecommendationSearch(&request, tenantId)
			if err != nil {
				return "", request, err
			}
			outerSearch := ""
			if search != nil {
				if !needsWindow {
					pushdownFilters += " AND " + search("r.id")
				} else {
					outerSearch = "\n\t\t\t\t\tWHERE " + search("a.id")
				}
			}
			// Opt-in vulnerabilities join, gated the same way as the sibling
			// recommendation_groupings_v2 generator above (see its comment): this
			// table backs nearly every recommendation type in the product, so an
			// unconditional join here would add cost to every request through it,
			// not just security ones.
			needsVulnJoin := requestReferencesColumns(request, map[string]bool{
				"recommendation": true, "vuln_id": true, "package_name": true,
			})
			vulnJoin, vulnCols := "", ""
			if needsVulnJoin {
				vulnJoin = "LEFT JOIN vulnerabilities v ON v.id = r.vulnerability_id"
				vulnCols = `,
							v.id AS v_id, v.source AS v_source, v.vuln_id AS v_vuln_id, v.package_name AS v_package_name,
							v.package_arch AS v_package_arch, v.package_type AS v_package_type, v.severity AS v_severity,
							v.cvss_score AS v_cvss_score, v.cvss_vector AS v_cvss_vector, v.description AS v_description,
							v.data_source AS v_data_source, v.details AS v_details`
			}
			// resourceCols is shared verbatim by both shapes below — the join and its
			// display projection are unaffected by needsWindow, only the ranking is.
			resourceCols := `
							COALESCE(
								cr.meta ->> 'namespace',
								cr.meta -> 'config' ->> 'namespace',
								r.recommendation -> 'spec' -> 'claimRef' ->> 'namespace',
								r.recommendation -> 'metadata' ->> 'namespace',
								r.recommendation ->> 'namespace',
								` + models.PopeyeNamespaceSQL + `
							) as resource_k8s_namespace,
							cr.meta as resource_meta,
							cr."name" as resource_name,
							COALESCE(
								cr.meta ->> 'controllerKind',
								cr.meta -> 'config' ->> 'controllerKind',
								r.recommendation -> 'spec' -> 'claimRef' ->> 'controllerKind',
								r.recommendation -> 'metadata' ->> 'controllerKind',
								r.recommendation ->> 'controllerKind'
							) as resource_type,
							COALESCE(cr.service_name, r.recommendation ->> 'service_name') as resource_cloud_service,
							cr.is_active as resource_is_active,
							cr.cloud_provider as resource_cloud_provider,
							cr.arn as resource_arn,
							cr.region as resource_region,
							cr.status as resource_status`

			if !needsWindow {
				// Lean path: no CTE, no ROW_NUMBER(). Same join and display columns (the
				// main recommendations table and the vulnerabilities list both need
				// resource_name/resource_type), but skipping the window lets Postgres push
				// ORDER BY .. LIMIT through as a top-N heapsort straight off the join
				// instead of first materializing and ranking every matching row.
				def := `(
					SELECT
						r.*,` + resourceCols + vulnCols + `
					FROM recommendation r
					LEFT JOIN cloud_resourses cr ON cr.id = r.resource_id
					LEFT JOIN cloud_accounts ca ON ca.id = r.cloud_account_id
					` + vulnJoin + `
					WHERE ca.status = 'active'` + pushdownFilters + `
				) as r1`
				return def, request, nil
			}

			def := `(
					WITH all_recommendations AS (
						SELECT
							r.*,` + resourceCols + `,
							ROW_NUMBER() OVER (
								PARTITION BY
									CASE
										WHEN r.resource_id IS NOT NULL THEN r.resource_id::text
										-- Azure-shaped fallback, gated on cloud_provider first: see the
										-- sibling generator above. Reaching the jsonb tests for non-Azure
										-- rows detoasts the recommendation jsonb up to four times per
										-- row to conclude it is not Azure.
										WHEN LOWER(ca.cloud_provider) = 'azure' AND r.recommendation->>'recommendation_type_id' IS NOT NULL
											THEN r.cloud_account_id::text || ':'
												|| COALESCE(r.recommendation->>'recommendation_type_id', '') || ':'
												|| COALESCE(r.recommendation->>'ext_subid', r.recommendation->>'subscription_id', '') || ':'
												|| COALESCE(r.recommendation->>'ext_sku', '')
										ELSE r.id::text
									END,
									r.category
								ORDER BY
						-- Terminal rows sort last; must match
						-- tools.PrimaryRecommendationRank in llm-server.
						CASE WHEN r.status IN ('Archive', 'Closed') THEN 1 ELSE 0 END,
						r.estimated_savings DESC, r.updated_at DESC, r.id
							) AS resource_rank` + vulnCols + `
						FROM recommendation r
						LEFT JOIN cloud_resourses cr ON cr.id = r.resource_id
						LEFT JOIN cloud_accounts ca ON ca.id = r.cloud_account_id
						` + vulnJoin + `
						WHERE ca.status = 'active'` + pushdownFilters + `
					)
					SELECT
						a.*,
						CASE
							WHEN a.resource_rank = 1 THEN TRUE
							ELSE FALSE
						END AS is_primary_recommendation
					FROM all_recommendations a` + outerSearch + `
				) as r1`
			return def, request, nil
		},
		Name:                "recommendations_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		NamespaceColumnName: "resource_k8s_namespace",
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
			},
			"recommendation": {
				Type: ColumnDefinitionTypeJson,
				Def:  VulnerabilityRecommendationSQL("r1", "r1.v_"),
			},
			"recommendation_action": {
				Type: ColumnDefinitionTypeString,
			},
			"note": {
				Type: ColumnDefinitionTypeString,
			},
			"severity": {
				Type: ColumnDefinitionTypeString,
			},
			// Ordering rank for severity — ORDER BY severity puts 'Medium' above
			// 'High' alphabetically. Same weights as the security/misconfig
			// tables so a severity sort ranks identically everywhere. Callers
			// that order by it must also select it: generateOrderByClause emits
			// the column name, which Postgres resolves against the SELECT alias.
			"severity_weight": {
				Type: ColumnDefinitionTypeInt,
				Def: `(case when severity = 'Critical' then 10
						when severity = 'High' then 8
						when severity = 'Medium' then 5
						when severity = 'Low' then 2
						when severity = 'Info' then 1
						else 0 end)`,
			},
			"estimated_savings": {
				Type: ColumnDefinitionTypeFloat,
			},
			"status": {
				Type: ColumnDefinitionTypeString,
			},
			"category": {
				Type: ColumnDefinitionTypeString,
			},
			"rule_name": {
				Type: ColumnDefinitionTypeString,
			},
			"dismissed_reason": {
				Type: ColumnDefinitionTypeString,
			},
			"is_dismissed": {
				Type: ColumnDefinitionTypeBoolean,
			},
			"snoozed_until": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"account_object_id": {
				Type: ColumnDefinitionTypeString,
			},
			"updated_by": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_k8s_namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_meta": {
				Type: ColumnDefinitionTypeJson,
			},
			"resource_name": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_type": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_cloud_service": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_is_active": {
				Type: ColumnDefinitionTypeBoolean,
			},
			"resource_cloud_provider": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_arn": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_region": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_status": {
				Type: ColumnDefinitionTypeString,
			},
			"is_primary_recommendation": {
				Type: ColumnDefinitionTypeBoolean,
			},
			"finops_score": {
				Type: ColumnDefinitionTypeInt,
			},
			"finops_band": {
				Type: ColumnDefinitionTypeString,
			},
			"finops_score_breakdown": {
				Type: ColumnDefinitionTypeJson,
			},
			"safety_band": {
				Type: ColumnDefinitionTypeString,
				Def:  "r1.finops_score_breakdown ->> 'safety_band'",
			},
			// CVE id and affected package of a VM package-scan finding — the /vm
			// grouped views drill down by filtering the list on these. Sourced from
			// the linked vulnerabilities row (r1.v_vuln_id/r1.v_package_name — see
			// the LEFT JOIN vulnerabilities in this table's DefGenerator), not
			// inline in the payload anymore. COALESCE falls back to the old inline
			// JSON path for any row the migration's backfill couldn't link — same
			// safety net VulnerabilityRecommendationSQL uses for the full payload.
			// TODO(vulnerabilities-cleanup): keep the fallback until the
			// out-of-band backfill has run on every environment — see the TODO on
			// VulnerabilityRecommendationSQL.
			"vuln_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "COALESCE(r1.v_vuln_id, r1.recommendation ->> 'vuln_id')",
			},
			"package_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "COALESCE(r1.v_package_name, r1.recommendation -> 'package' ->> 'name')",
			},
			// Whether the vendor has released a fix for a VM package-scan finding.
			// fixed_version stays on the per-finding payload (it is not promoted to
			// the vulnerabilities row), so the filter needs no join. The /vm list
			// filters on it to hide findings nobody can act on.
			"has_fix": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "(COALESCE(r1.recommendation ->> 'fixed_version', '') <> '')",
			},
			"deleted_version": {
				Type: ColumnDefinitionTypeFloat,
				Def:  "COALESCE(NULLIF(r1.recommendation ->> 'deleted_version', '')::FLOAT, 0)",
			},
			"deprecated_version": {
				Type: ColumnDefinitionTypeFloat,
				Def:  "COALESCE(NULLIF(r1.recommendation ->> 'deprecated_version', '')::FLOAT, 0)",
			},
		},
	},
	"recommendation_misconfig_groupings_v2": {
		Type:   Aggregate,
		Source: database.Metastore,
		Def: `(select r.tenant_id
				, r.cloud_account_id
				, r.resource_id
				, r.category
				, r.rule_name
				, r.status
				, r.created_at
				, r.updated_at
				, r.estimated_savings
				, r.account_object_id
				,(case when severity = 'Critical' then 10 
						when severity = 'High' then 8 
						when severity = 'Medium' then 5 
						when severity = 'Low' then 2 
						when severity = 'Info' then 1 
						else 0 end
				) as severity_weight
				,rr ->> 'category' as missconfig_category
				,rr ->> 'message' as missconfig_message
				,rr ->> 'kind' as resource_type
				,rr ->> 'name' as resource_name
				,rr ->> 'container' as resource_k8s_container
				,rr ->> 'namespace' as resource_k8s_namespace
			from recommendation r,
				lateral jsonb_array_elements(r.recommendation) as rr
			where r.category = 'Configuration' and r.rule_name = 'misconfigurations'
			) as rrr`,
		Name:                "recommendation_misconfig_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		NamespaceColumnName: "resource_k8s_namespace",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
			},
			"category": {
				Type: ColumnDefinitionTypeString,
			},
			"rule_name": {
				Type: ColumnDefinitionTypeString,
			},
			"status": {
				Type: ColumnDefinitionTypeString,
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"missconfig_category": {
				Type: ColumnDefinitionTypeString,
			},
			"missconfig_message": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_type": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_k8s_namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_k8s_container": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_name": {
				Type: ColumnDefinitionTypeString,
			},
			"estimated_savings": {
				Type: ColumnDefinitionTypeFloat,
			},
			"account_object_id": {
				Type: ColumnDefinitionTypeString,
			},
			"count": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "count(*)",
				IsAggregated: true,
			},
			"sum_estimated_savings": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(GREATEST(estimated_savings, 0))",
				IsAggregated: true,
			},
		},
	},
	"recommendation_misconfigs_v2": {
		Type:   Normal,
		Source: database.Metastore,
		Def: `(select r.tenant_id
				, r.cloud_account_id
				, r.resource_id
				, r.category
				, r.rule_name
				, r.status
				, r.estimated_savings
				, r.account_object_id
				, r.created_at
				, r.updated_at
				,(case when severity = 'Critical' then 10 
						when severity = 'High' then 8 
						when severity = 'Medium' then 5 
						when severity = 'Low' then 2 
						when severity = 'Info' then 1 
						else 0 end
				) as severity_weight
				,rr ->> 'category' as missconfig_category
				,rr ->> 'message' as missconfig_message
				,rr ->> 'kind' as resource_type
				,rr ->> 'name' as resource_name
				,rr ->> 'container' as resource_k8s_container
				,rr ->> 'namespace' as resource_k8s_namespace
			from recommendation r,
				lateral jsonb_array_elements(r.recommendation) as rr
			where r.category = 'Configuration' and r.rule_name = 'misconfigurations'
			) as rrr`,
		Name:                "recommendation_misconfigs_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		NamespaceColumnName: "resource_k8s_namespace",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
			},
			"category": {
				Type: ColumnDefinitionTypeString,
			},
			"rule_name": {
				Type: ColumnDefinitionTypeString,
			},
			"status": {
				Type: ColumnDefinitionTypeString,
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"missconfig_category": {
				Type: ColumnDefinitionTypeString,
			},
			"missconfig_message": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_type": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_k8s_namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_k8s_container": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_name": {
				Type: ColumnDefinitionTypeString,
			},
			"estimated_savings": {
				Type: ColumnDefinitionTypeFloat,
			},
			"account_object_id": {
				Type: ColumnDefinitionTypeString,
			},
		},
	},
	"slo_report_observation_v2": {
		Type:   Normal,
		Source: database.Metastore,
		Def: `(SELECT sc.name AS config_name,
		sr.workload_namespace,
		sr.workload_name,
		sr.cloud_account_id,
		sr.tenant_id,
		sr.timestamp,
		SUM(sr.good_events_count) AS total_good_events,
		SUM(sr.bad_events_count) AS total_bad_events,
		SUM(sr.events_count) AS total_events,
		sr.status AS status
		FROM slo_report sr
			JOIN slo_config sc
				ON sr.config_id = sc.id
		GROUP BY sc.name,
		  sr.workload_namespace,
		  sr.workload_name,
		  sr.cloud_account_id,
		  sr.tenant_id,
		  sr.timestamp, sr.status) as sro`,
		Name:                "slo_report_observation_v2",
		PermissionModule:    "slo",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"timestamp": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "timestamp",
			},
			"workload_namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"workload_name": {
				Type: ColumnDefinitionTypeString,
			},
			"config_name": {
				Type: ColumnDefinitionTypeString,
			},
			"total_good_events": {
				Type:         ColumnDefinitionTypeString,
				IsAggregated: true,
				Def:          `SUM(total_good_events)`,
			},
			"total_bad_events": {
				Type:         ColumnDefinitionTypeString,
				IsAggregated: true,
				Def:          `SUM(total_bad_events)`,
			},
			"total_events": {
				Type:         ColumnDefinitionTypeString,
				IsAggregated: true,
				Def:          `SUM(total_events)`,
			},
			"status": {
				Type: ColumnDefinitionTypeString,
			},
		},
	},
	"anomaly_v2": {
		// anomalies:Read — matches classifyAction on the anomaly_* action family
		// (anomaly_grouping_v2, anomaly_type_v2, anomaly_template_list).
		PermissionModule:    "anomalies",
		Type:                Normal,
		Source:              database.Metastore,
		Def:                 `anomaly`,
		Name:                "anomaly_v2",
		TenantIdColumnName:  "tenant",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
			},
			"id": {
				Type: ColumnDefinitionTypeString,
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"name": {
				Type: ColumnDefinitionTypeString,
			},
			"reference_value": {
				Type: ColumnDefinitionTypeString,
			},
			"current_value": {
				Type: ColumnDefinitionTypeString,
			},
			"anomaly_type": {
				Type: ColumnDefinitionTypeString,
			},
			"is_anomaly": {
				Type: ColumnDefinitionTypeBoolean,
			},
			"evaluated_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"config_id": {
				Type: ColumnDefinitionTypeString,
			},
			"insights": {
				Type: ColumnDefinitionTypeJson,
			},
		},
	},
	"anomaly_grouping_v2": {
		// anomalies:Read — same module as anomaly_v2; this is its grouped twin.
		PermissionModule:    "anomalies",
		Type:                Normal,
		Source:              database.Metastore,
		Def:                 `anomaly`,
		Name:                "anomaly_grouping_v2",
		TenantIdColumnName:  "tenant",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"name": {
				Type: ColumnDefinitionTypeString,
			},
			"anomaly_type": {
				Type: ColumnDefinitionTypeString,
			},
			"is_anomaly": {
				Type: ColumnDefinitionTypeBoolean,
			},
			"evaluated_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"config_id": {
				Type: ColumnDefinitionTypeString,
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"anomaly_spend_markers_v2": {
		PermissionModule:    "anomalies",
		Type:                Normal,
		Source:              database.Metastore,
		Def:                 SpendAnomalyMarkersDef,
		Name:                "anomaly_spend_markers_v2",
		TenantIdColumnName:  "tenant",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":            {Type: ColumnDefinitionTypeString},
			"tenant":        {Type: ColumnDefinitionTypeString},
			"account_id":    {Type: ColumnDefinitionTypeString},
			"anomaly_type":  {Type: ColumnDefinitionTypeString},
			"name":          {Type: ColumnDefinitionTypeString},
			"marker":        {Type: ColumnDefinitionTypeString},
			"start_date":    {Type: ColumnDefinitionTypeString},
			"accepted_at":   {Type: ColumnDefinitionTypeString},
			"accept_reason": {Type: ColumnDefinitionTypeString},
			"event_id":      {Type: ColumnDefinitionTypeString},
		},
	},
	"anomaly_v3": {
		Type:   Normal,
		Source: database.Metastore,
		Def: `(
			SELECT Count (*) as anomaly_count, namespace, name, anomaly_type, tenant, account_id, Max(evaluated_at) as evaluated_at
			FROM anomaly 
			WHERE evaluated_at >= NOW() - INTERVAL '1 month'
			GROUP BY namespace, name, anomaly_type, account_id, tenant ORDER BY MAX(evaluated_at) DESC) as anomaly_group`,
		Name:                "anomaly_v3",
		PermissionModule:    "anomalies",
		TenantIdColumnName:  "tenant",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
			},
			"namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"name": {
				Type: ColumnDefinitionTypeString,
			},
			"anomaly_type": {
				Type: ColumnDefinitionTypeString,
			},
			"anomaly_count": {
				Type: ColumnDefinitionTypeInt,
				Def:  "anomaly_count",
			},
			"evaluated_at": {
				Type: ColumnDefinitionTypeString,
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"resource_groupings_v2": {
		Type:   Aggregate,
		Source: database.Metastore,
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			var baseQuery string

			spendColumns := []string{"spend_amount", "spend_date"}
			recommendationColumns := []string{
				"recommendation_rule_name", "recommendation_category", "recommendation_status",
				"recommendation_severity", "recommendation_estimated_savings",
			}

			resourcesColumn := []string{
				"resource_id", "resource_name",
				"resource_status", "resource_type", "resource_region", "resource_arn", "resource_service_name", "resource_tags",
			}

			// renameWhereColumns recursively renames column keys by stripping a prefix
			var renameWhereColumns func(where QueryWhereClause, prefix string) QueryWhereClause
			renameWhereColumns = func(where QueryWhereClause, prefix string) QueryWhereClause {
				renamed := QueryWhereClause{Binary: make(BinaryWhereClause)}
				for col, clauses := range where.Binary {
					newCol := strings.ReplaceAll(col, prefix, "")
					renamed.Binary[newCol] = clauses
				}
				for _, andClause := range where.And {
					renamed.And = append(renamed.And, renameWhereColumns(andClause, prefix))
				}
				for _, orClause := range where.Or {
					renamed.Or = append(renamed.Or, renameWhereColumns(orClause, prefix))
				}
				if where.Not != nil {
					child := renameWhereColumns(*where.Not, prefix)
					renamed.Not = &child
				}
				return renamed
			}

			// whereReferencesColumns returns true if any Binary column in the clause
			// tree is present in the given column set. Used to detect unsupported
			// mixed-family filters that survived pushdown splitting.
			// spend/recommendation columns are always pushdown-only (never on outer query).
			// resource columns are only pushdown-only for the service-rollup shape
			// (which drops individual resource fields from its projection).
			isServiceRollup := !slices.Contains(request.GroupBy, "resource_id") &&
				!slices.Contains(request.GroupBy, "resource_name") &&
				slices.Contains(request.GroupBy, "resource_service_name")
			pushdownOnlyColumns := append(append([]string{}, spendColumns...), recommendationColumns...)
			if isServiceRollup {
				pushdownOnlyColumns = append(pushdownOnlyColumns,
					"resource_id", "resource_name",
					"resource_status", "resource_type", "resource_region", "resource_arn", "resource_tags",
				)
			}
			var whereReferencesColumns func(where QueryWhereClause, cols []string) bool
			whereReferencesColumns = func(where QueryWhereClause, cols []string) bool {
				for col := range where.Binary {
					if lo.Contains(cols, col) {
						return true
					}
				}
				for _, andClause := range where.And {
					if whereReferencesColumns(andClause, cols) {
						return true
					}
				}
				for _, orClause := range where.Or {
					if whereReferencesColumns(orClause, cols) {
						return true
					}
				}
				if where.Not != nil {
					if whereReferencesColumns(*where.Not, cols) {
						return true
					}
				}
				return false
			}

			// Split spend filters
			spendWhereClause, afterSpend := splitWhereByColumns(request.Where, spendColumns)

			// Split recommendation filters from the remaining
			recommendationWhereClause, afterRec := splitWhereByColumns(afterSpend, recommendationColumns)

			// Split resource filters from the remaining
			resourcesWhereClause, remaining := splitWhereByColumns(afterRec, resourcesColumn)
			// Strip "resource_" prefix from column names to match actual DB columns
			resourcesWhereClause = renameWhereColumns(resourcesWhereClause, "resource_")

			// Per-service spend must NOT be gated by the live-resource status filter
			// (the Services tab defaults resource_status=Active). A service's period cost
			// includes resources that are now Deleted — churned mid-period, or billing rows
			// a later discovery reconciliation mislabelled Deleted. So split the status
			// predicate out: the resource COUNT keeps the full (status) filter, while the
			// spend rollup uses this status-agnostic clause. All other resource filters
			// (service/region/tag) still apply to both.
			_, resourcesWhereClauseNoStatus := splitWhereByColumns(resourcesWhereClause, []string{"status"})

			// Reject if remaining contains mixed-family _or/_not filters that reference
			// pushdown-only columns — these can't be evaluated on the outer query
			if whereReferencesColumns(remaining, pushdownOnlyColumns) {
				return "", request, fmt.Errorf("unsupported mixed _or/_not filter across resource/spend/recommendation columns in resource_groupings_v2")
			}

			request.Where = remaining
			var spendsWhereStr, recommendationWhereStr, resourceWhereStr, resourceWhereStrNoStatus string
			var err error
			if hasFilters(spendWhereClause) {
				tempTableDef := TableDefinition{
					Columns: map[string]ColumnDefinition{
						"spend_amount": {
							Type: ColumnDefinitionTypeFloat,
						},
						"spend_date": {
							Type: ColumnDefinitionTypeDatetime,
						},
					},
					Type:   Normal,
					Def:    "spends",
					Name:   "spends",
					Source: database.Metastore,
				}
				spendsWhereStr, err = generateWhereClause(spendWhereClause, tempTableDef)
				if err != nil {
					return "", request, fmt.Errorf("failed to generate spends where clause: %w", err)
				}
			} else {
				spendsWhereStr = "1 = 1"
			}

			if hasFilters(recommendationWhereClause) {
				tempTableDef := TableDefinition{
					Columns: map[string]ColumnDefinition{
						"recommendation_rule_name": {
							Type: ColumnDefinitionTypeString,
						},
						"recommendation_category": {
							Type: ColumnDefinitionTypeString,
						},
						"recommendation_status": {
							Type: ColumnDefinitionTypeString,
						},
						"recommendation_severity": {
							Type: ColumnDefinitionTypeString,
						},
						"recommendation_estimated_savings": {
							Type: ColumnDefinitionTypeString,
						},
					},
					Type:   Normal,
					Def:    "recommendation",
					Name:   "recommendation",
					Source: database.Metastore,
				}
				recommendationWhereStr, err = generateWhereClause(recommendationWhereClause, tempTableDef)
				if err != nil {
					return "", request, fmt.Errorf("failed to generate recommendations where clause: %w", err)
				}
			} else {
				recommendationWhereStr = "1 = 1"
			}

			resourceTableDef := TableDefinition{
				Columns: map[string]ColumnDefinition{
					"id": {
						Type: ColumnDefinitionTypeString,
					},
					"name": {
						Type: ColumnDefinitionTypeString,
					},
					"status": {
						Type: ColumnDefinitionTypeString,
					},
					"type": {
						Type: ColumnDefinitionTypeString,
					},
					"arn": {
						Type: ColumnDefinitionTypeString,
					},
					"region": {
						Type: ColumnDefinitionTypeString,
					},
					"service_name": {
						Type: ColumnDefinitionTypeString,
					},
					"tags": {
						Type: ColumnDefinitionTypeJson,
					},
				},
				Type:   Normal,
				Def:    "cloud_resourses",
				Name:   "cloud_resourses",
				Source: database.Metastore,
			}
			if hasFilters(resourcesWhereClause) {
				resourceWhereStr, err = generateWhereClause(resourcesWhereClause, resourceTableDef)
				if err != nil {
					return "", request, fmt.Errorf("failed to generate resources where clause: %w", err)
				}
			} else {
				resourceWhereStr = "1 = 1"
			}
			// Status-agnostic variant for the spend rollup (see the status split above).
			if hasFilters(resourcesWhereClauseNoStatus) {
				resourceWhereStrNoStatus, err = generateWhereClause(resourcesWhereClauseNoStatus, resourceTableDef)
				if err != nil {
					return "", request, fmt.Errorf("failed to generate status-agnostic resources where clause: %w", err)
				}
			} else {
				resourceWhereStrNoStatus = "1 = 1"
			}

			// Scope the spend/recommendation sub-aggregations to the account too;
			// without it the planner rolls those tables up across every account before
			// the join discards all but one (full seq scan of spends). Their columns
			// are named differently, and this must precede the extractFilterSQL below.
			spendAcctTenantWhereSQL := renderFilterSQLForColumn(&request, "account_id", "cloud_account") + renderFilterSQLForColumn(&request, "tenant_id", "tenant")
			recAcctTenantWhereSQL := renderFilterSQLForColumn(&request, "account_id", "cloud_account_id") + renderFilterSQLForColumn(&request, "tenant_id", "tenant_id")

			// Push account_id and tenant_id into the CTE so the planner can use
			// the account/tenant index before the full status+type scan.
			// extractFilterSQL also removes them from request.Where to avoid
			// redundant re-application on the outer query.
			accountTenantWhereSQL := extractFilterSQL(&request, "account_id", "account") + extractFilterSQL(&request, "tenant_id", "tenant")
			resourceWhereStr += accountTenantWhereSQL
			resourceWhereStrNoStatus += accountTenantWhereSQL

			// Skip joins that aren't needed by this request — avoids scanning
			// spends/recommendation when the caller only wants resource counts.
			needsSpend := hasFilters(spendWhereClause) || requestReferencesColumns(request, map[string]bool{
				"spend_date": true, "spend_amount": true, "sum_spend_amount": true,
			})
			needsRec := hasFilters(recommendationWhereClause) || requestReferencesColumns(request, map[string]bool{
				"recommendation_rule_name": true, "recommendation_category": true,
				"recommendation_status": true, "recommendation_severity": true,
				"recommendation_count": true, "recommendation_estimated_savings": true,
				"count_recommendation": true, "sum_recommendation_estimated_savings": true,
			})

			spendSelect := "NULL::float as spend_amount"
			recSelect := "NULL::int as recommendation_count, NULL::float as recommendation_estimated_savings"
			var spendJoin, recJoin string
			if needsSpend {
				spendSelect = "s.spend_amount::float"
			}
			if needsRec {
				recSelect = "r.recommendation_count::int, r.recommendation_estimated_savings::float"
			}

			if isServiceRollup {
				spendResourceBaseCTE := ""
				if needsSpend {
					// Aggregate spend against the status-agnostic resource set so a service's
					// cost includes spend on now-Deleted resources. resource_count below still
					// comes from the status-filtered resource_base.
					spendResourceBaseCTE = `, spend_resource_base as (select tenant, account, id, service_name from cloud_resourses where __resources_nostatus__where__)`
					spendJoin = `left join (select sum(spends1.spend_amount) as spend_amount, cr2.tenant, cr2.service_name, spends1.cloud_account from (select amount as spend_amount, "date" as spend_date, cloud_resource_id, cloud_account from spends where __spends_acct__where__) spends1 join spend_resource_base cr2 on cr2.id = spends1.cloud_resource_id and cr2.account = spends1.cloud_account where __spends__where__ group by cr2.tenant, cr2.service_name, spends1.cloud_account) s on s.tenant = cr.tenant and s.service_name = cr.service_name and s.cloud_account = cr.account`
				}
				if needsRec {
					recJoin = `left join (select count(*) as recommendation_count, sum(r1.recommendation_estimated_savings) as recommendation_estimated_savings, r1.cloud_account_id, cr3.tenant, cr3.service_name from (select id as recommendation_id, rule_name as recommendation_rule_name, category as recommendation_category, status as recommendation_status, severity as recommendation_severity, estimated_savings as recommendation_estimated_savings, resource_id, cloud_account_id from recommendation where __recommendations_acct__where__) r1 join resource_base cr3 on cr3.id = r1.resource_id and cr3.account = r1.cloud_account_id where __recommendations__where__ group by cr3.tenant, cr3.service_name, r1.cloud_account_id) r on r.tenant = cr.tenant and r.service_name = cr.service_name and r.cloud_account_id = cr.account`
				}
				baseQuery = fmt.Sprintf(`(
					with resource_base as (
						select tenant, account, id, service_name from cloud_resourses where __resources__where__
					)%s
					select cr.tenant as tenant_id, cr.account as account_id, cr.service_name
						, resource_count::int
						, %s
						, %s
					from (select tenant, account, service_name, count(*) as resource_count from resource_base group by tenant, account, service_name) cr
					%s
					%s
				) as resource_group`, spendResourceBaseCTE, spendSelect, recSelect, spendJoin, recJoin)
			} else {
				if needsSpend {
					spendJoin = `left join (select sum(spend_amount) as spend_amount, cloud_resource_id, cloud_account from (select amount as spend_amount, "date" as spend_date, cloud_resource_id, cloud_account from spends where __spends_acct__where__) spends1 where __spends__where__ group by cloud_resource_id, cloud_account) s on s.cloud_resource_id = cr.id and s.cloud_account = cr.account`
				}
				if needsRec {
					recJoin = `left join (select count(*) as recommendation_count, sum(recommendation_estimated_savings) as recommendation_estimated_savings, resource_id, cloud_account_id from (select id as recommendation_id, rule_name as recommendation_rule_name, category as recommendation_category, status as recommendation_status, severity as recommendation_severity, estimated_savings as recommendation_estimated_savings, resource_id, cloud_account_id from recommendation where __recommendations_acct__where__ ) r1 where __recommendations__where__ group by resource_id, cloud_account_id ) r on r.resource_id = cr.id and r.cloud_account_id = cr.account`
				}
				baseQuery = fmt.Sprintf(`(
					select cr.tenant as tenant_id, cr.account as account_id, cr.id, cr.name, cr.service_name, cr.status, cr."type", cr.region, cr.arn, cr.tags
						, cr.resource_count::int
						, %s
						, %s
					from (select tenant, account, id, name, service_name, status, "type", region, arn, tags, count(*) as resource_count from cloud_resourses cr1 where __resources__where__ group by tenant, account, id, name, service_name, status, "type", region, arn, tags) cr
					%s
					%s
				) as resource_group`, spendSelect, recSelect, spendJoin, recJoin)
			}

			// One pass: replacing the placeholders one after another would also
			// replace a placeholder name inside a filter value an earlier pass
			// inserted, splicing a quoted fragment into that value.
			baseQuery = strings.NewReplacer(
				"__resources_nostatus__where__", resourceWhereStrNoStatus,
				"__resources__where__", resourceWhereStr,
				"__spends__where__", spendsWhereStr,
				"__recommendations__where__", recommendationWhereStr,
				"__spends_acct__where__", "1 = 1"+spendAcctTenantWhereSQL,
				"__recommendations_acct__where__", "1 = 1"+recAcctTenantWhereSQL,
			).Replace(baseQuery)

			return baseQuery, request, nil
		},
		Name:                "resource_groupings_v2",
		PermissionModule:    "cloud",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
			},
			"resource_service_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "service_name",
			},
			"resource_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"resource_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "name",
			},
			"resource_status": {
				Type: ColumnDefinitionTypeString,
				Def:  "status",
			},
			"resource_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "type",
			},
			"resource_region": {
				Type: ColumnDefinitionTypeString,
				Def:  "region",
			},
			"resource_arn": {
				Type: ColumnDefinitionTypeString,
				Def:  "arn",
			},
			"resource_tags": {
				Type: ColumnDefinitionTypeJson,
				Def:  "tags",
			},
			"spend_date": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"recommendation_rule_name": {
				Type: ColumnDefinitionTypeString,
			},
			"recommendation_category": {
				Type: ColumnDefinitionTypeString,
			},
			"recommendation_status": {
				Type: ColumnDefinitionTypeString,
			},
			"recommendation_severity": {
				Type: ColumnDefinitionTypeString,
			},
			"count_resource": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "sum(resource_count)",
				IsAggregated: true,
			},
			"sum_spend_amount": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(spend_amount)",
				IsAggregated: true,
			},
			"count_recommendation": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "sum(recommendation_count)",
				IsAggregated: true,
			},
			"sum_recommendation_estimated_savings": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(recommendation_estimated_savings)",
				IsAggregated: true,
			},
		},
	},
	"application_profile_v2": {
		Type:                Normal,
		Source:              database.Metastore,
		Def:                 `application_profile`,
		Name:                "application_profile_v2",
		PermissionModule:    "applications",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "cloud_account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
			},
			"cloud_account_id": {
				Type: ColumnDefinitionTypeString,
			},
			"pod_name": {
				Type: ColumnDefinitionTypeString,
			},
			"workload_name": {
				Type: ColumnDefinitionTypeString,
			},
			"namespace": {
				Type: ColumnDefinitionTypeString,
			},
			"created_by": {
				Type: ColumnDefinitionTypeString,
			},
			"profile": {
				Type: ColumnDefinitionTypeJson,
			},
			"source": {
				Type: ColumnDefinitionTypeString,
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
			},
			"profile_type": {
				Type: ColumnDefinitionTypeString,
			},
			"profile_duration": {
				Type: ColumnDefinitionTypeInt,
			},
			"profile_language": {
				Type: ColumnDefinitionTypeString,
			},
			"profile_tool": {
				Type: ColumnDefinitionTypeString,
			},
			"output_type": {
				Type: ColumnDefinitionTypeString,
			},
		},
	},
	"llm_rag_grouping_v2": {
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 `llm_rags`,
		Name:                "llm_rag_grouping_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id", // uuid
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString, // uuid
				Def:  "tenant_id",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_id", // uuid
			},
			"agent_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "agent_id", // varchar
			},
			"data": {
				Type: ColumnDefinitionTypeString,
				Def:  "data", // text
			},
			"created_by": {
				Type: ColumnDefinitionTypeString,
				Def:  "created_by", // uuid
			},
			"updated_by": {
				Type: ColumnDefinitionTypeString,
				Def:  "updated_by", // uuid
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at", // timestamp
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "updated_at", // timestamp
			},
			"data_format": {
				Type: ColumnDefinitionTypeString,
				Def:  "data_format",
			},
			"data_filename": {
				Type: ColumnDefinitionTypeString,
				Def:  "data_filename",
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(agent_id)",
				IsAggregated: true,
			},
		},
	},
	"admin_get_user_tenant_roles_v2": {
		Type:               Derived,
		Source:             database.Metastore,
		Name:               "admin_get_user_tenant_roles_v2",
		TenantIdColumnName: "tenant_id",
		Def: `(
			SELECT
				ur.entity_id::text as entity_id,
				ur.entity_type,
				ur.role,
				ur.tenant_id::text as tenant_id,
				u.username as username
			FROM user_roles ur
			INNER JOIN users u ON u.id = ur.user_id
			UNION ALL
			SELECT
				gr.entity_id,
				gr.entity_type,
				gr.role,
				ug.tenant::text AS tenant_id,
				u.username as username
			FROM group_roles gr
			INNER JOIN user_groups ug ON ug.id = gr.group_id
			INNER JOIN usergroup_users ugu ON ugu."group" = ug.id
			INNER JOIN users u ON u.id = ugu."user"
		) as users_list_tenant_roles`,
		Columns: map[string]ColumnDefinition{
			"entity_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "entity_id",
			},
			"entity_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "entity_type",
			},
			"role": {
				Type: ColumnDefinitionTypeString,
				Def:  "role",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
		},
	},
	// The tenant's people: people pickers, counts and recipients. Bee accounts are
	// left out here, on the server, so a new caller cannot list them by accident.
	"admin_get_users_by_tenant_v2":          usersByTenantTable("admin_get_users_by_tenant_v2", false),
	"admin_get_users_grouping_by_tenant_v2": usersGroupingByTenantTable("admin_get_users_grouping_by_tenant_v2", false),
	// Everyone, bees included: the Users page and lists that show who did something.
	"admin_get_users_with_bees_by_tenant_v2":          usersByTenantTable("admin_get_users_with_bees_by_tenant_v2", true),
	"admin_get_users_with_bees_grouping_by_tenant_v2": usersGroupingByTenantTable("admin_get_users_with_bees_grouping_by_tenant_v2", true),

	"admin_get_user_groups_v2": {
		Type:               Derived,
		Source:             database.Metastore,
		TenantIdColumnName: "tenant_id",
		// Tenant-scoped groups directory — a usergroups:Read (or Write) grant
		// authorizes this tenant-wide read.
		PermissionModule: "usergroups",
		Name:             "admin_get_user_groups_v2",
		Def: `(
			SELECT
				ug.id::text as id,
				ug.name,
				ug.description,
				ug.owner::text as owner,
				ug.created_at,
				ug.tenant::text as tenant_id,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'role', gr.role,
						'entity_type', gr.entity_type,
						'entity_id', gr.entity_id
					))
					FROM group_roles gr
					WHERE gr.group_id = ug.id),
					'[]'::json
				) as group_roles,
				u.display_name as owner_display_name,
				(SELECT COUNT(*)
				 FROM usergroup_users ugu
				 WHERE ugu."group" = ug.id
				) as member_count
			FROM user_groups ug
			LEFT JOIN users u ON u.id = ug.owner
		) as user_groups_v2`,
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"name": {
				Type: ColumnDefinitionTypeString,
				Def:  "name",
			},
			"description": {
				Type: ColumnDefinitionTypeString,
				Def:  "description",
			},
			"owner": {
				Type: ColumnDefinitionTypeString,
				Def:  "owner",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"group_roles": {
				Type: ColumnDefinitionTypeJson,
				Def:  "group_roles",
			},
			"owner_display_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "owner_display_name",
			},
			"member_count": {
				Type: ColumnDefinitionTypeInt,
				Def:  "member_count",
			},
		},
	},
	"admin_get_user_groups_grouping_v2": {
		Type:               Aggregate,
		Source:             database.Metastore,
		TenantIdColumnName: "tenant_id",
		PermissionModule:   "usergroups",
		Name:               "admin_get_user_groups_grouping_v2",
		Def: `(
			SELECT
				ug.id::text as id,
				ug.name,
				ug.description,
				ug.owner::text as owner,
				ug.created_at,
				ug.tenant::text as tenant_id
			FROM user_groups ug
		) as user_groups_grouping`,
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"name": {
				Type: ColumnDefinitionTypeString,
				Def:  "name",
			},
			"description": {
				Type: ColumnDefinitionTypeString,
				Def:  "description",
			},
			"owner": {
				Type: ColumnDefinitionTypeString,
				Def:  "owner",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"admin_get_notification_rules_v2": {
		Type:                Derived,
		Source:              database.Metastore,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		PermissionModule:    "notifications",
		Name:                "admin_get_notification_rules_v2",
		Def: `(
			SELECT
					nr.id::text as id,
					nr.account_id::text as account_id,
					nr.source,
					nr.created_at,
					nr.cluster,
					nr.description,
					nr.aggregation_key,
					nr.expires_at,
					nr.workload,
					nr.name,
					nr.namespace,
					nr.is_suppressed,
					nr.created_by::text as created_by,
					nr.severity,
					nr.delivery_mode,
					nr.frequency,
					nr.event_types,
					nr.scope_mode,
					COALESCE(nra.account_ids, '[]'::jsonb) as account_ids,
					nr.exceptions,
					nr.source_mode,
					COALESCE(to_jsonb(nr.sources), jsonb_build_array(nr.source)) as sources,
					COALESCE(nr.is_active, true) as is_active,
					nr.tenant_id::text as tenant_id,
					u.display_name as created_by_display_name,
					COALESCE(nrm.mappings, '[]'::json) as notification_rule_mappings
			FROM notification_rules nr
			LEFT JOIN users u ON u.id = nr.created_by
			LEFT JOIN (
					SELECT rule_id, jsonb_agg(account_id::text ORDER BY account_id) as account_ids
					FROM notification_rule_accounts
					GROUP BY rule_id
			) nra ON nra.rule_id = nr.id
			LEFT JOIN (
					SELECT
							rule_id,
							json_agg(json_build_object(
									'id', id,
									'channels', channels,
									'platform', platform
							)) as mappings
					FROM notification_rule_mappings
					GROUP BY rule_id
			) nrm ON nrm.rule_id = nr.id
	) as notification_rules_v2`,
		AccountScope: notificationRuleAccountScope("notification_rules_v2"),
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_id",
			},
			"source": {
				Type: ColumnDefinitionTypeString,
				Def:  "source",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			"cluster": {
				Type: ColumnDefinitionTypeString,
				Def:  "cluster",
			},
			"description": {
				Type: ColumnDefinitionTypeString,
				Def:  "description",
			},
			"aggregation_key": {
				Type: ColumnDefinitionTypeString,
				Def:  "aggregation_key",
			},
			"expires_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "expires_at",
			},
			"workload": {
				Type: ColumnDefinitionTypeString,
				Def:  "workload",
			},
			"name": {
				Type: ColumnDefinitionTypeString,
				Def:  "name",
			},
			"namespace": {
				Type: ColumnDefinitionTypeString,
				Def:  "namespace",
			},
			"is_suppressed": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "is_suppressed",
			},
			"created_by": {
				Type: ColumnDefinitionTypeString,
				Def:  "created_by",
			},
			"severity": {
				Type: ColumnDefinitionTypeString,
				Def:  "severity",
			},
			"delivery_mode": {
				Type: ColumnDefinitionTypeString,
				Def:  "delivery_mode",
			},
			"frequency": {
				Type: ColumnDefinitionTypeString,
				Def:  "frequency",
			},
			"event_types": {
				Type: ColumnDefinitionTypeJson,
				Def:  "event_types",
			},
			"scope_mode": {
				Type: ColumnDefinitionTypeString,
				Def:  "scope_mode",
			},
			"account_ids": {
				Type: ColumnDefinitionTypeJson,
				Def:  "account_ids",
			},
			"exceptions": {
				Type: ColumnDefinitionTypeJson,
				Def:  "exceptions",
			},
			"source_mode": {
				Type: ColumnDefinitionTypeString,
				Def:  "source_mode",
			},
			"sources": {
				Type: ColumnDefinitionTypeJson,
				Def:  "sources",
			},
			"is_active": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "is_active",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"created_by_display_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "created_by_display_name",
			},
			"notification_rule_mappings": {
				Type: ColumnDefinitionTypeJson,
				Def:  "notification_rule_mappings",
			},
		},
	},
	"admin_get_notification_rules_grouping_v2": {
		Type:                Aggregate,
		Source:              database.Metastore,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		PermissionModule:    "notifications",
		Name:                "admin_notification_rules_grouping_v2",
		Def: `(
			SELECT
				nr.id::text as id,
				nr.account_id::text as account_id,
				nr.source,
				nr.created_at,
				nr.cluster,
				nr.name,
				nr.namespace,
				nr.is_suppressed,
				nr.severity,
				nr.delivery_mode,
				nr.scope_mode,
				COALESCE(nra.account_ids, '[]'::jsonb) as account_ids,
				nr.tenant_id::text as tenant_id
			FROM notification_rules nr
			LEFT JOIN (
				SELECT rule_id, jsonb_agg(account_id::text ORDER BY account_id) as account_ids
				FROM notification_rule_accounts
				GROUP BY rule_id
			) nra ON nra.rule_id = nr.id
		) as notification_rules_grouping`,
		AccountScope: notificationRuleAccountScope("notification_rules_grouping"),
		Columns: map[string]ColumnDefinition{
			"scope_mode": {
				Type: ColumnDefinitionTypeString,
				Def:  "scope_mode",
			},
			"account_ids": {
				Type: ColumnDefinitionTypeJson,
				Def:  "account_ids",
			},
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_id",
			},
			"source": {
				Type: ColumnDefinitionTypeString,
				Def:  "source",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			"cluster": {
				Type: ColumnDefinitionTypeString,
				Def:  "cluster",
			},
			"name": {
				Type: ColumnDefinitionTypeString,
				Def:  "name",
			},
			"namespace": {
				Type: ColumnDefinitionTypeString,
				Def:  "namespace",
			},
			"is_suppressed": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "is_suppressed",
			},
			"severity": {
				Type: ColumnDefinitionTypeString,
				Def:  "severity",
			},
			"delivery_mode": {
				Type: ColumnDefinitionTypeString,
				Def:  "delivery_mode",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	// Delivery history: Admin -> Notification Rules -> Delivery history, and the alert page's Notifications
	// section. Scoped like alerts: account readers see only their accounts' rows and never rows with no
	// account (summaries, digests); a reader limited to some namespaces of an account sees none of its rows,
	// which carry no namespace; email rows stay with tenant-wide admins. PermissionModule matches the
	// MODULE_OVERRIDES entries for both actions in app/src/lib/permissionCatalog.ts.
	"notification_deliveries_v2": {
		Type:                Normal,
		Source:              database.Metastore,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		PermissionModule:    deliveriesModule,
		Name:                "notification_deliveries_v2",
		Def:                 notificationDeliveriesDef("notification_deliveries", true),
		UpdateFilters:       deliveryReadFilters,
		Columns: map[string]ColumnDefinition{
			"id":               {Type: ColumnDefinitionTypeString},
			"created_at":       {Type: ColumnDefinitionTypeDatetime},
			"tenant_id":        {Type: ColumnDefinitionTypeString},
			"account_id":       {Type: ColumnDefinitionTypeString},
			"fingerprint":      {Type: ColumnDefinitionTypeString},
			"dispatch_id":      {Type: ColumnDefinitionTypeString},
			"attempt":          {Type: ColumnDefinitionTypeInt},
			"kind":             {Type: ColumnDefinitionTypeString},
			"source":           {Type: ColumnDefinitionTypeString},
			"title":            {Type: ColumnDefinitionTypeString},
			"event_id":         {Type: ColumnDefinitionTypeString},
			"platform":         {Type: ColumnDefinitionTypeString},
			"team_id":          {Type: ColumnDefinitionTypeString},
			"destination":      {Type: ColumnDefinitionTypeString},
			"destination_name": {Type: ColumnDefinitionTypeString},
			"message_id":       {Type: ColumnDefinitionTypeString},
			"thread_id":        {Type: ColumnDefinitionTypeString},
			"status":           {Type: ColumnDefinitionTypeString},
			"reason":           {Type: ColumnDefinitionTypeString},
			"error_code":       {Type: ColumnDefinitionTypeString},
			"routed_by":        {Type: ColumnDefinitionTypeJson},
			"is_final":         {Type: ColumnDefinitionTypeBoolean},
			"team_url":         {Type: ColumnDefinitionTypeString},
		},
	},
	// Counts and per-destination summaries of the same rows: totals, the destination filter, the Failing
	// destinations strip (latest delivery per destination) and where an alert's history starts.
	"notification_deliveries_grouping_v2": {
		Type:                Aggregate,
		Source:              database.Metastore,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		PermissionModule:    deliveriesModule,
		Name:                "notification_deliveries_grouping_v2",
		Def:                 notificationDeliveriesDef("notification_deliveries_grouping", false),
		UpdateFilters:       deliveryReadFilters,
		Columns: map[string]ColumnDefinition{
			"created_at":  {Type: ColumnDefinitionTypeDatetime},
			"tenant_id":   {Type: ColumnDefinitionTypeString},
			"account_id":  {Type: ColumnDefinitionTypeString},
			"fingerprint": {Type: ColumnDefinitionTypeString},
			"event_id":    {Type: ColumnDefinitionTypeString},
			"kind":        {Type: ColumnDefinitionTypeString},
			"source":      {Type: ColumnDefinitionTypeString},
			"platform":    {Type: ColumnDefinitionTypeString},
			"team_id":     {Type: ColumnDefinitionTypeString},
			"destination": {Type: ColumnDefinitionTypeString},
			"status":      {Type: ColumnDefinitionTypeString},
			"is_final":    {Type: ColumnDefinitionTypeBoolean},
			"count":       {Type: ColumnDefinitionTypeInt, Def: "count(*)", IsAggregated: true},
			"first_at":    {Type: ColumnDefinitionTypeDatetime, Def: "min(created_at)", IsAggregated: true},
			"last_at":     {Type: ColumnDefinitionTypeDatetime, Def: "max(created_at)", IsAggregated: true},
			"last_status": {Type: ColumnDefinitionTypeString, Def: "(array_agg(status ORDER BY created_at DESC))[1]", IsAggregated: true},
			"last_reason": {Type: ColumnDefinitionTypeString, Def: "(array_agg(reason ORDER BY created_at DESC))[1]", IsAggregated: true},
			"last_destination_name": {
				Type:         ColumnDefinitionTypeString,
				Def:          "(array_agg(destination_name ORDER BY created_at DESC))[1]",
				IsAggregated: true,
			},
		},
	},
	"admin_get_integrations_v2": {
		Type:               Derived,
		Source:             database.Metastore,
		TenantIdColumnName: "tenant_id",
		PermissionModule:   "integrations",
		Name:               "admin_get_integrations_v2",
		PostProcessRows:    enrichIntegrationHealth,
		UpdateFilters:      rejectIntegrationHealthFilters,
		ScopedRowFilter:    integrationScopeRowFilter,
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			// Extract optional config_value_name and config_value_value filters
			// These allow filtering integrations by their config values at the DB level
			configNameFilter := extractFilterSQL(&request, "config_value_name", "icv_filter.name")
			configValueFilter := extractFilterSQL(&request, "config_value_value", "icv_filter.value")

			// Secret config fields are blanked below and must not be matchable by
			// value either, or the filter becomes a guessing oracle for them.
			secretField, err := integrationSecretFieldSQL("ii.type", "icv.name")
			if err != nil {
				return "", request, err
			}
			if configValueFilter != "" {
				secretFilterField, filterErr := integrationSecretFieldSQL("i.type", "icv_filter.name")
				if filterErr != nil {
					return "", request, filterErr
				}
				configValueFilter += " AND NOT COALESCE(icv_filter.is_encrypted, false) AND NOT " + secretFilterField
			}

			existsClause := ""
			if configNameFilter != "" || configValueFilter != "" {
				existsClause = " AND EXISTS (SELECT 1 FROM integration_config_values icv_filter WHERE icv_filter.integration_id = i.id" + configNameFilter + configValueFilter + ")"
			}

			// Optional cloud_account_id filter — restricts the returned list to
			// integrations that are wired to the given cloud account via the
			// integrations_cloud_accounts join table. Lets the workflow webhook
			// trigger picker fetch only the relevant subset instead of pulling
			// every tenant integration and filtering client-side.
			//
			// extractFilterSQL emits "AND <column> = '<val>'" / "AND <column> IN (...)",
			// which has to be re-targeted via an EXISTS subquery because the
			// account lives in a join table, not on the integrations row.
			accountIdFilter := extractFilterSQL(&request, "cloud_account_id", "ica_filter.cloud_account_id")
			accountClause := ""
			if accountIdFilter != "" {
				accountClause = " AND EXISTS (SELECT 1 FROM integrations_cloud_accounts ica_filter WHERE ica_filter.integration_id = i.id" + accountIdFilter + ")"
			}

			// Optional category filter — restricts the returned list to integrations
			// whose type belongs to the specified category in integration_types.
			categoryFilter := extractCategoryFilterSQL(&request, "LOWER(it_filter.category)")
			categoryClause := ""
			if categoryFilter != "" {
				categoryClause = " AND EXISTS (SELECT 1 FROM integration_types it_filter WHERE it_filter.name = i.type" + categoryFilter + ")"
			}

			def := `(
			SELECT
				i.id::text as id,
				i.name,
				i.type,
				i.source,
				i.status,
				i.labels,
				-- MCP verdicts written by llm-server (#40994); NULL = not checked yet.
				i.health,
				-- Inputs for the derived health of every integration (#42309);
				-- PostProcessRows turns them into the verdict.
				` + integrationHealthInputsSQL + ` AS integration_health,
				i.created_at,
				i.updated_at,
				i.created_by::text as created_by,
				i.updated_by::text as updated_by,
				i.tenant_id::text as tenant_id,
				uc.display_name as created_by_display_name,
				uu.display_name as updated_by_display_name,
				COALESCE(ica_agg.cloud_accounts, '[]'::json) as integrations_cloud_accounts,
				COALESCE(icv_agg.config_values, '[]'::json) as integration_config_values
			FROM integrations i
			LEFT JOIN users uc ON uc.id = i.created_by
			LEFT JOIN users uu ON uu.id = i.updated_by
			LEFT JOIN (
				SELECT
					ica.integration_id,
					json_agg(json_build_object(
						'cloud_account_id', ica.cloud_account_id,
						'cloud_account_name', ca.account_name,
						'default_log_provider', ica.default_log_provider,
						'default_traces_provider', ica.default_traces_provider,
						'default_metrics_provider', ica.default_metrics_provider,
						'default_llm_provider', ica.default_llm_provider
					)) as cloud_accounts
				FROM integrations_cloud_accounts ica
				LEFT JOIN cloud_accounts ca ON ca.id = ica.cloud_account_id
				GROUP BY ica.integration_id
			) ica_agg ON ica_agg.integration_id = i.id
			LEFT JOIN (
				-- Secret config values never leave the server. A field is secret
				-- when integrations/core says so (its schema's IsEncrypted, plus
				-- the LLM per-agent / per-tier key prefixes), the same rule the
				-- create and update responses apply. Any row stored encrypted is
				-- blanked too: rows of retired types or renamed fields carry
				-- ciphertext no schema names any more. The UI gets value='' and a
				-- has_value flag, shows a saved mask, and on save sends
				-- is_encrypted=true so the server keeps the stored value
				-- (core.ResolveKeptSecrets).
				SELECT
					icv.integration_id,
					json_agg(json_build_object(
						'id', icv.id,
						'name', icv.name,
						'value', CASE WHEN COALESCE(icv.is_encrypted, false) OR ` + secretField + ` THEN '' ELSE icv.value END,
						'type', icv.type,
						'has_value', icv.value IS NOT NULL AND icv.value <> ''
					)) as config_values
				FROM integration_config_values icv
				JOIN integrations ii ON ii.id = icv.integration_id
				GROUP BY icv.integration_id
			) icv_agg ON icv_agg.integration_id = i.id
			WHERE 1=1` + existsClause + accountClause + categoryClause + `
		) as integrations_v2`
			return def, request, nil
		},
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"name": {
				Type: ColumnDefinitionTypeString,
				Def:  "name",
			},
			"type": {
				Type: ColumnDefinitionTypeString,
				Def:  "type",
			},
			"source": {
				Type: ColumnDefinitionTypeString,
				Def:  "source",
			},
			"status": {
				Type: ColumnDefinitionTypeString,
				Def:  "status",
			},
			"labels": {
				Type: ColumnDefinitionTypeJson,
				Def:  "labels",
			},
			"health": {
				Type: ColumnDefinitionTypeJson,
				Def:  "health",
			},
			// Whether the integration last worked (#42309), from stored signals
			// only; see integration_health.go. Distinct from status, the on/off state.
			"integration_health": {
				Type: ColumnDefinitionTypeJson,
				Def:  "integration_health",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "updated_at",
			},
			"created_by": {
				Type: ColumnDefinitionTypeString,
				Def:  "created_by",
			},
			"updated_by": {
				Type: ColumnDefinitionTypeString,
				Def:  "updated_by",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"created_by_display_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "created_by_display_name",
			},
			"updated_by_display_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "updated_by_display_name",
			},
			"integrations_cloud_accounts": {
				Type: ColumnDefinitionTypeJson,
				Def:  "integrations_cloud_accounts",
			},
			"integration_config_values": {
				Type: ColumnDefinitionTypeJson,
				Def:  "integration_config_values",
			},
		},
	},
	"admin_get_integrations_grouping_v2": {
		Type:               Aggregate,
		Source:             database.Metastore,
		TenantIdColumnName: "tenant_id",
		PermissionModule:   "integrations",
		Name:               "admin_get_integrations_grouping_v2",
		// Mirrors admin_get_integrations_v2's filter — this is its row-count
		// companion (integrations_aggregate alongside integrations_list), and
		// an inconsistent count would either break the response or mislead
		// pagination for a caller only reachable through this fallback.
		ScopedRowFilter: integrationScopeRowFilter,
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			// Mirror the cloud_account_id and category pushdown from admin_get_integrations_v2
			// so the row count stays in sync with the filtered row set when the
			// caller passes a cloud_account_id or category predicate.
			accountIdFilter := extractFilterSQL(&request, "cloud_account_id", "ica_filter.cloud_account_id")
			categoryFilter := extractCategoryFilterSQL(&request, "LOWER(it_filter.category)")
			var whereClauses []string
			if accountIdFilter != "" {
				whereClauses = append(whereClauses, "EXISTS (SELECT 1 FROM integrations_cloud_accounts ica_filter WHERE ica_filter.integration_id = i.id"+accountIdFilter+")")
			}
			if categoryFilter != "" {
				whereClauses = append(whereClauses, "EXISTS (SELECT 1 FROM integration_types it_filter WHERE it_filter.name = i.type"+categoryFilter+")")
			}
			whereClause := ""
			if len(whereClauses) > 0 {
				whereClause = " WHERE " + strings.Join(whereClauses, " AND ")
			}
			def := `(
			SELECT
				i.id::text as id,
				i.name,
				i.type,
				i.source,
				i.status,
				i.created_at,
				i.tenant_id::text as tenant_id
			FROM integrations i` + whereClause + `
		) as integrations_grouping`
			return def, request, nil
		},
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"name": {
				Type: ColumnDefinitionTypeString,
				Def:  "name",
			},
			"type": {
				Type: ColumnDefinitionTypeString,
				Def:  "type",
			},
			"source": {
				Type: ColumnDefinitionTypeString,
				Def:  "source",
			},
			"status": {
				Type: ColumnDefinitionTypeString,
				Def:  "status",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	// Incoming webhook events for the per-integration Activity Log (Admin ->
	// Integrations -> <webhook> -> Activity Log). This is the raw ingestion log,
	// not the processed `events` surface. Tenant-scoped and gated on integrations
	// like the integrations catalog itself (admin_get_integrations_v2); the caller
	// always filters by integration_id, which is the real per-integration scope.
	// Deliberately no AccountIdColumnName: a webhook routes to many accounts and
	// unrouted events carry account_id IS NULL (V697), so an account filter would
	// hide part of the integration's activity — and setting it would flip the
	// integrations module into the account-scopable set (see AccountScopableModules).
	"event_incoming_webhooks_v2": {
		Type:               Normal,
		Source:             database.Metastore,
		TenantIdColumnName: "tenant_id",
		PermissionModule:   "integrations",
		Name:               "event_incoming_webhooks_v2",
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			return "event_incoming_webhooks", request, nil
		},
		Columns: map[string]ColumnDefinition{
			"id":                {Type: ColumnDefinitionTypeString},
			"integration_id":    {Type: ColumnDefinitionTypeString},
			"account_id":        {Type: ColumnDefinitionTypeString},
			"event_title":       {Type: ColumnDefinitionTypeString},
			"event_type":        {Type: ColumnDefinitionTypeString},
			"event_status":      {Type: ColumnDefinitionTypeString},
			"event_priority":    {Type: ColumnDefinitionTypeString},
			"event_url":         {Type: ColumnDefinitionTypeString},
			"event_description": {Type: ColumnDefinitionTypeString},
			"event_created_at":  {Type: ColumnDefinitionTypeDatetime},
			"processing_status": {Type: ColumnDefinitionTypeString},
			"raw":               {Type: ColumnDefinitionTypeString},
			"tenant_id":         {Type: ColumnDefinitionTypeString},
		},
	},
	// Count companion for the two Activity Log widgets: total events (filter on
	// integration_id) and processed events (integration_id + processing_status).
	"event_incoming_webhooks_grouping_v2": {
		Type:               Aggregate,
		Source:             database.Metastore,
		TenantIdColumnName: "tenant_id",
		PermissionModule:   "integrations",
		Name:               "event_incoming_webhooks_grouping_v2",
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			return "event_incoming_webhooks", request, nil
		},
		Columns: map[string]ColumnDefinition{
			"integration_id":    {Type: ColumnDefinitionTypeString},
			"processing_status": {Type: ColumnDefinitionTypeString},
			"account_id":        {Type: ColumnDefinitionTypeString},
			"event_created_at":  {Type: ColumnDefinitionTypeDatetime},
			"tenant_id":         {Type: ColumnDefinitionTypeString},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"get_cloud_accounts_v2": {
		Type:                Normal,
		Source:              database.Metastore,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "id",
		// Deliberate exception to the "account-scoped tables get no
		// PermissionModule" rule: the accounts *catalog* (names/ids/status/
		// provider) is tenant-level metadata backing the account/cluster pickers
		// app-wide, so an accounts:Read custom grant enumerates all tenant
		// accounts. Per-account operational data (k8s/metrics/spend) stays
		// built-in-role-gated — those tables carry no PermissionModule. See
		// docs/architecture-decisions.md (RBAC v1 — scoped data-widening).
		PermissionModule: "accounts",
		Name:             "get_cloud_accounts_v2",
		Def: `(
			SELECT
				ca.account_name,
				ca.account_number,
				ca.id::text AS id,
				ca.created_at,
				ca.created_by,
				u.display_name AS created_by_name,
				ca.status,
				ca.cloud_provider,
				ca.tenant::text AS tenant_id,
				ca.account_type,
				ca.account_env,
				ca.account_access,
				ca.synced_at,
				ca.agent_synced_at,
				ca.sync_status,
				ca.data,
				COALESCE(caa_agg.cloud_account_attrs, '[]'::json) AS cloud_account_attrs,
				COALESCE(ag.agents, '[]'::json) AS agents
			FROM cloud_accounts ca
			LEFT JOIN users u
				ON u.id = ca.created_by
			LEFT JOIN (
				SELECT cloud_account_id,
					json_agg(json_build_object(
						'id', caa.id,
						'name', caa.name,
						'value', caa.value
					)) AS cloud_account_attrs
				FROM cloud_account_attrs caa
				GROUP BY cloud_account_id
			) caa_agg ON caa_agg.cloud_account_id = ca.id
			LEFT JOIN (
				SELECT a.cloud_account_id,
					json_agg(json_build_object(
						'last_connected_at', a.last_connected_at,
						'status', a.status,
						'version', a.version,
						'connection_status', a.connection_status,
						'k8s_provider', a.k8s_provider,
						'k8s_version', a.k8s_version,
						'status_message', a.status_message,
						'last_synced_at', a.last_synced_at
					)) as agents
				FROM agent a
				JOIN cloud_accounts aca ON aca.id = a.cloud_account_id
				WHERE a.type NOT IN ('eventbridge', 'gcp_monitoring_webhook')
					-- On a K8s or cloud account a proxy agent is a secondary
					-- integration and must not mask the real agent's health. A
					-- self-hosted fleet has no other agent, so excluding it there
					-- left the header with no status to show at all (grey dot on a
					-- perfectly healthy forager). Columns are alias-qualified
					-- because cloud_accounts shares names with agent (status, id).
					AND (a.type <> 'proxy' OR aca.cloud_provider = 'SelfHosted')
				GROUP BY a.cloud_account_id
			) ag ON ag.cloud_account_id = ca.id
		) as cloud_accounts_v2`,
		Columns: map[string]ColumnDefinition{
			"account_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_name",
			},
			"account_number": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_number",
			},
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			"created_by": {
				Type: ColumnDefinitionTypeString,
				Def:  "created_by",
			},
			"created_by_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "created_by_name",
			},
			"status": {
				Type: ColumnDefinitionTypeString,
				Def:  "status",
			},
			"cloud_provider": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_provider",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"cloud_account_attrs": {
				Type: ColumnDefinitionTypeJson,
				Def:  "cloud_account_attrs",
			},
			"account_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_type",
			},
			"account_env": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_env",
			},
			"account_access": {
				Type: ColumnDefinitionTypeJson,
				Def:  "account_access",
			},
			"synced_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "synced_at",
			},
			"agent_synced_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "agent_synced_at",
			},
			"sync_status": {
				Type: ColumnDefinitionTypeString,
				Def:  "sync_status",
			},
			"agents": {
				Type: ColumnDefinitionTypeJson,
				Def:  "agents",
			},
			"data": {
				Type: ColumnDefinitionTypeJson,
				Def:  "data",
			},
		},
	},
	"get_cloud_accounts_grouping_v2": {
		Type:                Aggregate,
		Source:              database.Metastore,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "id",
		// Aggregate companion of get_cloud_accounts_v2 — same accounts-catalog
		// exception: an accounts:Read (or Write) grant reads it tenant-wide.
		PermissionModule: "accounts",
		Name:             "get_cloud_accounts_grouping_v2",
		Def: `(
			SELECT
				ca.id::text AS id,
				ca.account_name,
				ca.account_number,
				ca.status,
				ca.cloud_provider,
				ca.created_at,
				ca.created_by,
				ca.tenant::text AS tenant_id
			FROM cloud_accounts ca
		) as cloud_accounts_grouping_v2`,
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"account_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_name",
			},
			"account_number": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_number",
			},
			"status": {
				Type: ColumnDefinitionTypeString,
				Def:  "status",
			},
			"cloud_provider": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_provider",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			"created_by": {
				Type: ColumnDefinitionTypeString,
				Def:  "created_by",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"user_super_admin_role_v2": {
		Type:   Derived,
		Source: database.Metastore,
		Name:   "user_super_admin_role_v2",
		Def: `(
			SELECT user_id::text as user_id, role::text as role
			FROM user_roles
			WHERE role IN ('super_admin', 'super_admin_readonly') AND tenant_id IS NULL
		) as super_admin_roles`,
		Columns: map[string]ColumnDefinition{
			"user_id": {Type: ColumnDefinitionTypeString, Def: "user_id"},
			"role":    {Type: ColumnDefinitionTypeString, Def: "role"},
		},
	},
	"user_account_ids_by_tenant_v2": {
		Type:                Normal,
		Source:              database.Metastore,
		Name:                "user_account_ids_by_tenant_v2",
		PermissionModule:    "users",
		Def:                 "cloud_accounts",
		TenantIdColumnName:  "tenant",
		AccountIdColumnName: "id",
		Columns: map[string]ColumnDefinition{
			"id":     {Type: ColumnDefinitionTypeString, Def: "id"},
			"tenant": {Type: ColumnDefinitionTypeString, Def: "tenant"},
		},
	},
	"tenant_attributes_v2": {
		Type:               Normal,
		Source:             database.Metastore,
		Name:               "tenant_attributes_v2",
		Def:                "tenant_attrs",
		TenantIdColumnName: "tenant_id",
		// Tenant attributes are tenant settings, so tenant_attributes_v2 classifies
		// as tenants:Read at the gateway (app/src/lib/permissionCatalog.ts). Without
		// naming the module here the query engine does not accept that grant, and
		// because this table has no AccountIdColumnName the caller falls into the
		// account-restriction branch of service.go and gets "account id column not
		// found in table tenant_attributes_v2" — a 400, not a 403. Same lockstep
		// requirement as feature_flag_v2 below.
		PermissionModule: "tenants",
		Columns: map[string]ColumnDefinition{
			"id":        {Type: ColumnDefinitionTypeString, Def: "id"},
			"name":      {Type: ColumnDefinitionTypeString, Def: "name"},
			"value":     {Type: ColumnDefinitionTypeString, Def: "value"},
			"tenant_id": {Type: ColumnDefinitionTypeString, Def: "tenant_id"},
		},
	},
	"user_details_v2": {
		Type:   Derived,
		Source: database.Metastore,
		Name:   "user_details_v2",
		Def: `(
			SELECT
				u.id::text as id,
				u.display_name,
				u.username as username,
				u.status::text as status,
				u.kind,
				u.created_at,
				u.updated_at,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'id', ur.id,
						'role', ur.role,
						'entity_type', ur.entity_type,
						'entity_id', ur.entity_id,
						'tenant_id', ur.tenant_id
					))
					FROM user_roles ur
					WHERE ur.user_id = u.id),
					'[]'::json
				) as user_roles,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'id', ua.id,
						'avatar', ua.avatar,
						'name', ua.name,
						'status', ua.status,
						'provider', ua.provider,
						'provider_type', ua.provider_type
					))
					FROM user_auths ua
					WHERE ua."user" = u.id),
					'[]'::json
				) as user_auths,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'id', tu.tenant,
						'is_default', tu.is_default,
						'name', t.name
					))
					FROM tenant_users tu
					JOIN tenant t ON t.id = tu.tenant
					WHERE tu."user" = u.id),
					'[]'::json
				) as tenants,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'name', ug.name,
						'id', ug.id,
						'tenant', ug.tenant,
						'description', ug.description,
						'group_roles', COALESCE(
							(SELECT json_agg(json_build_object(
								'role', gr.role,
								'entity_type', gr.entity_type,
								'entity_id', gr.entity_id
							))
							FROM group_roles gr WHERE gr.group_id = ug.id),
							'[]'::json
						)
					))
					FROM usergroup_users ugu
					INNER JOIN user_groups ug ON ug.id = ugu."group"
					WHERE ugu."user" = u.id),
					'[]'::json
				) as groups,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'id', uattr.id,
						'name', uattr.name,
						'value', uattr.value
					))
					FROM user_attrs uattr
					WHERE uattr."user" = u.id),
					'[]'::json
				) as user_attrs
			FROM users u
		) as user_details`,
		Columns: map[string]ColumnDefinition{
			"id":           {Type: ColumnDefinitionTypeString, Def: "id"},
			"display_name": {Type: ColumnDefinitionTypeString, Def: "display_name"},
			"username":     {Type: ColumnDefinitionTypeString, Def: "username"},
			"status":       {Type: ColumnDefinitionTypeString, Def: "status"},
			"kind":         {Type: ColumnDefinitionTypeString, Def: "kind"},
			"created_at":   {Type: ColumnDefinitionTypeDatetime, Def: "created_at"},
			"updated_at":   {Type: ColumnDefinitionTypeDatetime, Def: "updated_at"},
			"user_roles":   {Type: ColumnDefinitionTypeJson, Def: "user_roles"},
			"user_auths":   {Type: ColumnDefinitionTypeJson, Def: "user_auths"},
			"tenants":      {Type: ColumnDefinitionTypeJson, Def: "tenants"},
			"groups":       {Type: ColumnDefinitionTypeJson, Def: "groups"},
			"user_attrs":   {Type: ColumnDefinitionTypeJson, Def: "user_attrs"},
		},
	},
	"user_by_provider_account_v2": {
		Type:   Derived,
		Source: database.Metastore,
		Name:   "user_by_provider_account_v2",
		Def: `(
			SELECT
				ua_match.id::text as auth_id,
				u.id::text as id,
				u.display_name,
				u.username as username,
				u.status::text as status,
				u.kind,
				u.created_at,
				u.updated_at,
				ua_match.account_id::text as account_id,
				ua_match.provider::text as provider,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'id', ur.id,
						'role', ur.role,
						'entity_type', ur.entity_type,
						'entity_id', ur.entity_id,
						'tenant_id', ur.tenant_id
					))
					FROM user_roles ur
					WHERE ur.user_id = u.id),
					'[]'::json
				) as user_roles,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'id', ua.id,
						'avatar', ua.avatar,
						'name', ua.name,
						'status', ua.status
					))
					FROM user_auths ua
					WHERE ua."user" = u.id),
					'[]'::json
				) as user_auths,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'id', tu.tenant,
						'is_default', tu.is_default,
						'name', t.name
					))
					FROM tenant_users tu
					JOIN tenant t ON t.id = tu.tenant
					WHERE tu."user" = u.id),
					'[]'::json
				) as tenants,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'name', ug.name,
						'id', ug.id,
						'tenant', ug.tenant,
						'group_roles', COALESCE(
							(SELECT json_agg(json_build_object(
								'role', gr.role,
								'entity_type', gr.entity_type,
								'entity_id', gr.entity_id
							))
							FROM group_roles gr WHERE gr.group_id = ug.id),
							'[]'::json
						)
					))
					FROM usergroup_users ugu
					INNER JOIN user_groups ug ON ug.id = ugu."group"
					WHERE ugu."user" = u.id),
					'[]'::json
				) as groups
			FROM user_auths ua_match
			JOIN users u ON u.id = ua_match."user"
		) as user_by_provider`,
		Columns: map[string]ColumnDefinition{
			"auth_id":      {Type: ColumnDefinitionTypeString, Def: "auth_id"},
			"id":           {Type: ColumnDefinitionTypeString, Def: "id"},
			"display_name": {Type: ColumnDefinitionTypeString, Def: "display_name"},
			"username":     {Type: ColumnDefinitionTypeString, Def: "username"},
			"status":       {Type: ColumnDefinitionTypeString, Def: "status"},
			"kind":         {Type: ColumnDefinitionTypeString, Def: "kind"},
			"created_at":   {Type: ColumnDefinitionTypeDatetime, Def: "created_at"},
			"updated_at":   {Type: ColumnDefinitionTypeDatetime, Def: "updated_at"},
			"account_id":   {Type: ColumnDefinitionTypeString, Def: "account_id"},
			"provider":     {Type: ColumnDefinitionTypeString, Def: "provider"},
			"user_roles":   {Type: ColumnDefinitionTypeJson, Def: "user_roles"},
			"user_auths":   {Type: ColumnDefinitionTypeJson, Def: "user_auths"},
			"tenants":      {Type: ColumnDefinitionTypeJson, Def: "tenants"},
			"groups":       {Type: ColumnDefinitionTypeJson, Def: "groups"},
		},
	},
	"get_agent_health_v2": {
		Type:                Normal,
		Source:              database.Metastore,
		Name:                "get_agent_health_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "cloud_account_id",
		// Per-account agent connectivity status — surfaced with the accounts
		// catalog, so an accounts:Read (or Write) grant reads it tenant-wide.
		// Kept in sync with permissionCatalog.ts MODULE_OVERRIDES (agents_list_health).
		PermissionModule: "accounts",
		Def: `(
			SELECT
				id::text as id,
				cloud_account_id,
				tenant::text as tenant_id,
				type,
				version,
				status_message,
				status,
				last_connected_at,
				last_synced_at,
				created_at,
				k8s_version,
				k8s_provider,
				connection_status
			FROM agent
			) as agent_health_v2`,
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"cloud_account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_account_id",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"type": {
				Type: ColumnDefinitionTypeString,
				Def:  "type",
			},
			"version": {
				Type: ColumnDefinitionTypeString,
				Def:  "version",
			},
			"status_message": {
				Type: ColumnDefinitionTypeString,
				Def:  "status_message",
			},
			"status": {
				Type: ColumnDefinitionTypeString,
				Def:  "status",
			},
			"last_connected_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "last_connected_at",
			},
			"last_synced_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "last_synced_at",
			},
			"k8s_version": {
				Type: ColumnDefinitionTypeString,
				Def:  "k8s_version",
			},
			"k8s_provider": {
				Type: ColumnDefinitionTypeString,
				Def:  "k8s_provider",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			"connection_status": {
				Type: ColumnDefinitionTypeJson,
				Def:  "connection_status",
			},
		},
	},
	"event_rules_v2": {
		// events:Read (or Write) reads the events surface tenant-wide — same
		// query-engine mechanism as audits/notifications/accounts-catalog. See
		// the [2026-07] events data-widening entry in docs/architecture-decisions.md.
		PermissionModule:    "events",
		Type:                Normal,
		Source:              database.Metastore,
		Def:                 "event_rules",
		Name:                "event_rules_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":                     {Type: ColumnDefinitionTypeString},
			"created_at":             {Type: ColumnDefinitionTypeDatetime},
			"updated_at":             {Type: ColumnDefinitionTypeDatetime},
			"account_id":             {Type: ColumnDefinitionTypeString},
			"tenant_id":              {Type: ColumnDefinitionTypeString},
			"alert":                  {Type: ColumnDefinitionTypeString},
			"annotations":            {Type: ColumnDefinitionTypeJson},
			"expr":                   {Type: ColumnDefinitionTypeString},
			"duration":               {Type: ColumnDefinitionTypeString},
			"labels":                 {Type: ColumnDefinitionTypeJson},
			"source":                 {Type: ColumnDefinitionTypeString},
			"category":               {Type: ColumnDefinitionTypeString},
			"severity":               {Type: ColumnDefinitionTypeString},
			"enabled":                {Type: ColumnDefinitionTypeBoolean},
			"created_by":             {Type: ColumnDefinitionTypeString},
			"updated_by":             {Type: ColumnDefinitionTypeString},
			"is_editable":            {Type: ColumnDefinitionTypeBoolean},
			"group":                  {Type: ColumnDefinitionTypeString, Def: "\"group\""},
			"name":                   {Type: ColumnDefinitionTypeString},
			"namespace":              {Type: ColumnDefinitionTypeString},
			"alert_type":             {Type: ColumnDefinitionTypeString},
			"metric_provider":        {Type: ColumnDefinitionTypeString},
			"metric_provider_source": {Type: ColumnDefinitionTypeString},
			"provider_config":        {Type: ColumnDefinitionTypeJson},
			"external_rule_id":       {Type: ColumnDefinitionTypeString},
		},
	},
	"event_rules_groupings_v2": {
		// events:Read (or Write) reads the events surface tenant-wide — same
		// query-engine mechanism as audits/notifications/accounts-catalog. See
		// the [2026-07] events data-widening entry in docs/architecture-decisions.md.
		PermissionModule:    "events",
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 "event_rules",
		Name:                "event_rules_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id":  {Type: ColumnDefinitionTypeString},
			"account_id": {Type: ColumnDefinitionTypeString},
			"category":   {Type: ColumnDefinitionTypeString},
			"source":     {Type: ColumnDefinitionTypeString},
			"severity":   {Type: ColumnDefinitionTypeString},
			"enabled":    {Type: ColumnDefinitionTypeBoolean},
			"alert":      {Type: ColumnDefinitionTypeString},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"slo_config_v2": {
		Type:                Normal,
		Source:              database.Metastore,
		Def:                 "slo_config",
		Name:                "slo_config_v2",
		PermissionModule:    "slo",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "cloud_account_id",
		Columns: map[string]ColumnDefinition{
			"id":                 {Type: ColumnDefinitionTypeString},
			"name":               {Type: ColumnDefinitionTypeString},
			"description":        {Type: ColumnDefinitionTypeString},
			"schedule":           {Type: ColumnDefinitionTypeString},
			"created_by":         {Type: ColumnDefinitionTypeString},
			"updated_by":         {Type: ColumnDefinitionTypeString},
			"filter_good_query":  {Type: ColumnDefinitionTypeString},
			"filter_bad_query":   {Type: ColumnDefinitionTypeString},
			"threshold":          {Type: ColumnDefinitionTypeString},
			"created_at":         {Type: ColumnDefinitionTypeDatetime},
			"updated_at":         {Type: ColumnDefinitionTypeDatetime},
			"method":             {Type: ColumnDefinitionTypeString},
			"histogram_query":    {Type: ColumnDefinitionTypeString},
			"cloud_account_id":   {Type: ColumnDefinitionTypeString},
			"tenant_id":          {Type: ColumnDefinitionTypeString},
			"window":             {Type: ColumnDefinitionTypeString, Def: "\"window\""},
			"workload_name":      {Type: ColumnDefinitionTypeString},
			"workload_namespace": {Type: ColumnDefinitionTypeString},
			"goal":               {Type: ColumnDefinitionTypeString},
			"enabled":            {Type: ColumnDefinitionTypeBoolean},
			// The latest forecast of a forecast SLO (forecast.Result); NULL for other types.
			"last_forecast": {Type: ColumnDefinitionTypeJson},
			// The container a memory_saturation SLO watches; NULL for other types.
			"container": {Type: ColumnDefinitionTypeString},
		},
	},
	"slo_report_v2": {
		Type:             Derived,
		Source:           database.Metastore,
		Name:             "slo_report_v2",
		PermissionModule: "slo",
		Def: `(SELECT sr.*,
			json_build_object(
				'name', sc.name,
				'threshold', sc.threshold,
				'window', sc."window",
				'goal', sc.goal
			) as slo_config
			FROM slo_report sr
			LEFT JOIN slo_config sc ON sc.id = sr.config_id
		) as slo_report_v2`,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "cloud_account_id",
		Columns: map[string]ColumnDefinition{
			"id":                     {Type: ColumnDefinitionTypeString},
			"created_at":             {Type: ColumnDefinitionTypeDatetime},
			"updated_at":             {Type: ColumnDefinitionTypeDatetime},
			"config_id":              {Type: ColumnDefinitionTypeString},
			"status":                 {Type: ColumnDefinitionTypeString},
			"cloud_account_id":       {Type: ColumnDefinitionTypeString},
			"tenant_id":              {Type: ColumnDefinitionTypeString},
			"workload_name":          {Type: ColumnDefinitionTypeString},
			"workload_namespace":     {Type: ColumnDefinitionTypeString},
			"error_budget_burn_rate": {Type: ColumnDefinitionTypeString},
			"events_count":           {Type: ColumnDefinitionTypeString},
			"good_events_count":      {Type: ColumnDefinitionTypeString},
			"bad_events_count":       {Type: ColumnDefinitionTypeString},
			"sli_measurement":        {Type: ColumnDefinitionTypeString},
			"slo_config":             {Type: ColumnDefinitionTypeJson},
			"severity":               {Type: ColumnDefinitionTypeString},
			"burn_rates":             {Type: ColumnDefinitionTypeJson},
			"timestamp":              {Type: ColumnDefinitionTypeDatetime},
		},
	},
	"slo_report_groupings_v2": {
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 "slo_report",
		Name:                "slo_report_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "cloud_account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id":          {Type: ColumnDefinitionTypeString},
			"cloud_account_id":   {Type: ColumnDefinitionTypeString},
			"workload_name":      {Type: ColumnDefinitionTypeString},
			"workload_namespace": {Type: ColumnDefinitionTypeString},
			"status":             {Type: ColumnDefinitionTypeString},
			"config_id":          {Type: ColumnDefinitionTypeString},
			"timestamp": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"insight_v2": {
		// insights:Read (or Write) reads cluster insights tenant-wide —
		// dynamic-RBAC custom grant, same query-engine mechanism as the events
		// tables. Backs the Ask-Nudgebee cluster-insights cards. See the
		// [2026-07] Ask-Nudgebee data-widening entry in docs/architecture-decisions.md.
		PermissionModule:    "insights",
		Type:                Normal,
		Source:              database.Metastore,
		Def:                 "insight",
		Name:                "insight_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":           {Type: ColumnDefinitionTypeString},
			"created_at":   {Type: ColumnDefinitionTypeDatetime},
			"updated_at":   {Type: ColumnDefinitionTypeDatetime},
			"title":        {Type: ColumnDefinitionTypeString},
			"type":         {Type: ColumnDefinitionTypeString},
			"source":       {Type: ColumnDefinitionTypeString},
			"account_id":   {Type: ColumnDefinitionTypeString},
			"tenant_id":    {Type: ColumnDefinitionTypeString, Def: "tenant"},
			"unique_id":    {Type: ColumnDefinitionTypeString},
			"resource_id":  {Type: ColumnDefinitionTypeString},
			"status":       {Type: ColumnDefinitionTypeString},
			"rule":         {Type: ColumnDefinitionTypeJson},
			"severity":     {Type: ColumnDefinitionTypeString},
			"applications": {Type: ColumnDefinitionTypeJson},
		},
	},
	"agent_playbook_v2": {
		Type:                Normal,
		Source:              database.Metastore,
		Def:                 "agent_playbook",
		Name:                "agent_playbook_v2",
		PermissionModule:    "agents",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "cloud_account_id",
		Columns: map[string]ColumnDefinition{
			"id":               {Type: ColumnDefinitionTypeString},
			"tenant_id":        {Type: ColumnDefinitionTypeString},
			"cloud_account_id": {Type: ColumnDefinitionTypeString},
			"trigger_params":   {Type: ColumnDefinitionTypeJson},
			"action_params":    {Type: ColumnDefinitionTypeJson},
			"created_at":       {Type: ColumnDefinitionTypeDatetime},
			"updated_at":       {Type: ColumnDefinitionTypeDatetime},
			"source":           {Type: ColumnDefinitionTypeString},
			"processor":        {Type: ColumnDefinitionTypeString},
			"alert_name":       {Type: ColumnDefinitionTypeString},
		},
	},
	"tickets_v2": {
		// tickets:Read (or Write) reads tickets tenant-wide — dynamic-RBAC custom
		// grant, same query-engine mechanism as the events tables. See the
		// [2026-07] Troubleshoot cross-module data-widening entry in docs/architecture-decisions.md.
		PermissionModule: "tickets",
		Type:             Derived,
		Source:           database.Metastore,
		Name:             "tickets_v2",
		Def: `(SELECT t.*,
			u.display_name AS created_by_display_name
			FROM tickets t
			LEFT JOIN users u ON u.id = t.created_by
		) as tickets_v2`,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":                      {Type: ColumnDefinitionTypeString},
			"created_at":              {Type: ColumnDefinitionTypeDatetime},
			"updated_at":              {Type: ColumnDefinitionTypeDatetime},
			"created_by":              {Type: ColumnDefinitionTypeString},
			"tenant_id":               {Type: ColumnDefinitionTypeString, Def: "tenant"},
			"reference_id":            {Type: ColumnDefinitionTypeString},
			"ticket_type":             {Type: ColumnDefinitionTypeString},
			"status":                  {Type: ColumnDefinitionTypeString},
			"ticket_id":               {Type: ColumnDefinitionTypeString},
			"assignee":                {Type: ColumnDefinitionTypeString},
			"integration_id":          {Type: ColumnDefinitionTypeString},
			"url":                     {Type: ColumnDefinitionTypeString},
			"severity":                {Type: ColumnDefinitionTypeString},
			"description":             {Type: ColumnDefinitionTypeString},
			"title":                   {Type: ColumnDefinitionTypeString},
			"source":                  {Type: ColumnDefinitionTypeString},
			"platform":                {Type: ColumnDefinitionTypeString},
			"account_id":              {Type: ColumnDefinitionTypeString},
			"project_key":             {Type: ColumnDefinitionTypeString},
			"created_by_display_name": {Type: ColumnDefinitionTypeString},
		},
	},
	"auto_pilot_v2": {
		Type:             Derived,
		Source:           database.Metastore,
		Name:             "auto_pilot_v2",
		PermissionModule: "autooptimize",
		Def: `(SELECT ap.id, ap.name, ap.account_id, ap.tenant_id, ap.rule, ap.notification,
			ap.schedule_time, ap.next_schedule_time, ap.last_executed_time, ap.last_schedule_time, ap.created_by,
			ap.creation_date, ap.start_at, ap.end_at, ap.attributes,
			ap.status::text as status,
			ap.category::text as category,
			(ap.status::text = 'Dryrun' OR (ap.status::text = 'Disabled' AND COALESCE(ap.attributes->>'dry_run', '') = 'true')) as dry_run,
			u.username as username,
			u.display_name as display_name,
			u2.display_name as updated_by_display_name,
			ca.account_name as account_name,
			COALESCE(aorm_agg.auto_optimize_resource_maps, '[]'::json) as auto_optimize_resource_maps
			FROM auto_pilot ap
			LEFT JOIN users u ON u.id = ap.created_by
			LEFT JOIN users u2 ON u2.id = ap.update_by
			LEFT JOIN cloud_accounts ca ON ca.id = ap.account_id
			LEFT JOIN (
				SELECT
					auto_optimize_id,
					json_agg(json_build_object('resource_identifier', resource_identifier)) as auto_optimize_resource_maps
				FROM auto_optimize_resource_map
				GROUP BY auto_optimize_id
			) aorm_agg ON aorm_agg.auto_optimize_id = ap.id
		) as auto_pilot_v2`,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":                          {Type: ColumnDefinitionTypeString},
			"name":                        {Type: ColumnDefinitionTypeString},
			"account_id":                  {Type: ColumnDefinitionTypeString},
			"tenant_id":                   {Type: ColumnDefinitionTypeString},
			"rule":                        {Type: ColumnDefinitionTypeJson},
			"status":                      {Type: ColumnDefinitionTypeString},
			"category":                    {Type: ColumnDefinitionTypeString},
			"notification":                {Type: ColumnDefinitionTypeJson},
			"auto_optimize_resource_maps": {Type: ColumnDefinitionTypeJson},
			"schedule_time":               {Type: ColumnDefinitionTypeString},
			"next_schedule_time":          {Type: ColumnDefinitionTypeString},
			"last_executed_time":          {Type: ColumnDefinitionTypeDatetime},
			"last_schedule_time":          {Type: ColumnDefinitionTypeDatetime},
			"created_by":                  {Type: ColumnDefinitionTypeString},
			"creation_date":               {Type: ColumnDefinitionTypeDatetime},
			"start_at":                    {Type: ColumnDefinitionTypeDatetime},
			"end_at":                      {Type: ColumnDefinitionTypeDatetime},
			"attributes":                  {Type: ColumnDefinitionTypeJson},
			"dry_run":                     {Type: ColumnDefinitionTypeBoolean},
			"username":                    {Type: ColumnDefinitionTypeString},
			"display_name":                {Type: ColumnDefinitionTypeString},
			"updated_by_display_name":     {Type: ColumnDefinitionTypeString},
			"account_name":                {Type: ColumnDefinitionTypeString},
		},
	},
	"auto_pilot_groupings_v2": {
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 "(SELECT id, tenant_id, account_id, status::text as status, category::text as category, name, (status::text = 'Dryrun' OR (status::text = 'Disabled' AND COALESCE(attributes->>'dry_run', '') = 'true')) as dry_run FROM auto_pilot) as auto_pilot_agg",
		Name:                "auto_pilot_groupings_v2",
		PermissionModule:    "autooptimize",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":         {Type: ColumnDefinitionTypeString},
			"tenant_id":  {Type: ColumnDefinitionTypeString},
			"account_id": {Type: ColumnDefinitionTypeString},
			"status":     {Type: ColumnDefinitionTypeString},
			"category":   {Type: ColumnDefinitionTypeString},
			"name":       {Type: ColumnDefinitionTypeString},
			"dry_run":    {Type: ColumnDefinitionTypeBoolean},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"upgrade_plan_audit_v2": {
		Type:             Derived,
		Source:           database.Metastore,
		Name:             "upgrade_plan_audit_v2",
		PermissionModule: "upgrade",
		Def: `(SELECT upa.*,
			json_build_object('display_name', u.display_name) as user_actioned_by
			FROM upgrade_plan_audit upa
			LEFT JOIN users u ON u.id = upa.actioned_by
		) as upgrade_plan_audit_v2`,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":               {Type: ColumnDefinitionTypeString},
			"created_at":       {Type: ColumnDefinitionTypeDatetime},
			"tenant_id":        {Type: ColumnDefinitionTypeString},
			"plan_id":          {Type: ColumnDefinitionTypeString},
			"step_id":          {Type: ColumnDefinitionTypeString},
			"task_id":          {Type: ColumnDefinitionTypeString},
			"field":            {Type: ColumnDefinitionTypeString},
			"action":           {Type: ColumnDefinitionTypeString},
			"old_value":        {Type: ColumnDefinitionTypeString},
			"new_value":        {Type: ColumnDefinitionTypeString},
			"actioned_by":      {Type: ColumnDefinitionTypeString},
			"account_id":       {Type: ColumnDefinitionTypeString},
			"user_actioned_by": {Type: ColumnDefinitionTypeJson},
		},
	},
	"k8s_nodes_v2": {
		PermissionModule: "k8s",
		Type:             Normal,
		Source:           database.Metastore,
		Def:              "k8s_nodes",
		// pod_count is one grouped pass over the active pods, joined by node
		// name. As a per-row subquery it re-read every active pod of the
		// account for each node it counted (k8s_pods has no node_name index),
		// so a page cost 10 such passes and sorting by pod_count one per node
		// (#39743). The account and tenant filters reach the grouped pods
		// through the join keys. Postgres cannot drop the join when nothing
		// reads pod_count, so it is only added when the request does.
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			if !requestReferencesColumns(request, map[string]bool{"pod_count": true}) {
				return "k8s_nodes", request, nil
			}
			return `(SELECT n.*, COALESCE(pc.pod_count, 0) AS pod_count
			FROM k8s_nodes n
			LEFT JOIN (SELECT cloud_account_id, tenant_id, node_name, COUNT(*) AS pod_count
				FROM k8s_pods
				WHERE is_active = true
				GROUP BY cloud_account_id, tenant_id, node_name) pc
				ON pc.cloud_account_id = n.cloud_account_id AND pc.tenant_id = n.tenant_id AND pc.node_name = n.name) AS k8s_nodes`, request, nil
		},
		Name:                "k8s_nodes_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "cloud_account_id",
		Columns: map[string]ColumnDefinition{
			"name":               {Type: ColumnDefinitionTypeString},
			"is_active":          {Type: ColumnDefinitionTypeBoolean},
			"node_creation_time": {Type: ColumnDefinitionTypeDatetime},
			"updated_at":         {Type: ColumnDefinitionTypeDatetime},
			"conditions":         {Type: ColumnDefinitionTypeJson},
			"node_type":          {Type: ColumnDefinitionTypeString},
			"node_flavor":        {Type: ColumnDefinitionTypeString},
			"node_region":        {Type: ColumnDefinitionTypeString},
			"node_zone":          {Type: ColumnDefinitionTypeString},
			"memory_capacity":    {Type: ColumnDefinitionTypeFloat},
			"cpu_capacity":       {Type: ColumnDefinitionTypeFloat},
			"memory_allocatable": {Type: ColumnDefinitionTypeFloat},
			"cpu_allocatable":    {Type: ColumnDefinitionTypeFloat},
			"memory_limits":      {Type: ColumnDefinitionTypeFloat},
			"cpu_limits":         {Type: ColumnDefinitionTypeFloat},
			"cloud_resource_id":  {Type: ColumnDefinitionTypeString},
			"cloud_account_id":   {Type: ColumnDefinitionTypeString},
			"external_ip":        {Type: ColumnDefinitionTypeString},
			"internal_ip":        {Type: ColumnDefinitionTypeString},
			"labels":             {Type: ColumnDefinitionTypeJson},
			"taints":             {Type: ColumnDefinitionTypeJson},
			"cost":               {Type: ColumnDefinitionTypeFloat},
			"meta":               {Type: ColumnDefinitionTypeJson},
			"tenant_id":          {Type: ColumnDefinitionTypeString},
			"pod_count":          {Type: ColumnDefinitionTypeInt},
		},
	},
	"k8s_nodes_groupings_v2": {
		PermissionModule:    "k8s",
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 "k8s_nodes",
		Name:                "k8s_nodes_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "cloud_account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id":        {Type: ColumnDefinitionTypeString},
			"cloud_account_id": {Type: ColumnDefinitionTypeString},
			"is_active":        {Type: ColumnDefinitionTypeBoolean},
			"node_type":        {Type: ColumnDefinitionTypeString},
			"node_flavor":      {Type: ColumnDefinitionTypeString},
			"name":             {Type: ColumnDefinitionTypeString},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"cloud_resource_v2": {
		Type:             Derived,
		Source:           database.Metastore,
		Name:             "cloud_resource_v2",
		PermissionModule: "cloud",
		Def: `(SELECT cr.*,
			ca.account_name as account_name,
			cr.resourse_id as resource_id,
			cr.resourse_created_on as resource_created_on,
			cr.meta ->> 'namespace' as namespace
			FROM cloud_resourses cr
			LEFT JOIN cloud_accounts ca ON ca.id = cr.account
		) as cloud_resource_v2`,
		TenantIdColumnName:  "tenant",
		AccountIdColumnName: "account",
		NamespaceColumnName: "namespace",
		Columns: map[string]ColumnDefinition{
			"id":                   {Type: ColumnDefinitionTypeString},
			"name":                 {Type: ColumnDefinitionTypeString},
			"arn":                  {Type: ColumnDefinitionTypeString},
			"type":                 {Type: ColumnDefinitionTypeString},
			"status":               {Type: ColumnDefinitionTypeString},
			"is_active":            {Type: ColumnDefinitionTypeBoolean},
			"meta":                 {Type: ColumnDefinitionTypeJson},
			"tags":                 {Type: ColumnDefinitionTypeJson},
			"account":              {Type: ColumnDefinitionTypeString},
			"tenant":               {Type: ColumnDefinitionTypeString},
			"namespace":            {Type: ColumnDefinitionTypeString},
			"service_name":         {Type: ColumnDefinitionTypeString},
			"region":               {Type: ColumnDefinitionTypeString},
			"cloud_provider":       {Type: ColumnDefinitionTypeString},
			"external_resource_id": {Type: ColumnDefinitionTypeString},
			"resource_id":          {Type: ColumnDefinitionTypeString},
			"first_seen":           {Type: ColumnDefinitionTypeDatetime},
			"last_seen":            {Type: ColumnDefinitionTypeDatetime},
			"created_at":           {Type: ColumnDefinitionTypeDatetime},
			"updated_at":           {Type: ColumnDefinitionTypeDatetime},
			"resource_created_on":  {Type: ColumnDefinitionTypeDatetime},
			"created_by":           {Type: ColumnDefinitionTypeString},
			"updated_by":           {Type: ColumnDefinitionTypeString},
			"account_name":         {Type: ColumnDefinitionTypeString},
		},
	},
	"cloud_resource_details_v2": {
		Type:          Derived,
		Source:        database.Metastore,
		Name:          "cloud_resource_details_v2",
		GlobalCatalog: true,
		Def: `(
			SELECT
				id,
				cloud_provider,
				service_name,
				service_type,
				resource_type,
				resource_region,
				resource_cost,
				resource_capacity,
				database_engine,
				deployment_option
			FROM cloud_resource_details
		) as cloud_resource_details_v2`,
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeInt,
				Def:  "id",
			},
			"cloud_provider": {
				Type: ColumnDefinitionTypeString,
				Def:  "cloud_provider",
			},
			"service_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "service_name",
			},
			"service_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "service_type",
			},
			"resource_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "resource_type",
			},
			"resource_region": {
				Type: ColumnDefinitionTypeString,
				Def:  "resource_region",
			},
			"resource_cost": {
				Type: ColumnDefinitionTypeFloat,
				Def:  "resource_cost",
			},
			"resource_capacity": {
				Type: ColumnDefinitionTypeFloat,
				Def:  "resource_capacity",
			},
			"database_engine": {
				Type: ColumnDefinitionTypeString,
				Def:  "database_engine",
			},
			"deployment_option": {
				Type: ColumnDefinitionTypeString,
				Def:  "deployment_option",
			},
		},
	},
	"resource_details_v2": {
		Type:   Derived,
		Source: database.Metastore,
		Name:   "resource_details_v2",
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			baseQuery := `(
				SELECT
					cr.id,
					cr.name,
					cr.arn,
					cr.type,
					cr.status,
					cr.is_active,
					cr.meta,
					cr.tags,
					cr.account,
					cr.tenant,
					cr.service_name,
					cr.region,
					cr.external_resource_id,
					cr.first_seen,
					cr.last_seen,
					cr.created_at,
					cr.updated_at,
					ca.account_name as account_name,
					ca.cloud_provider as cloud_provider,
					ca.synced_at as account_synced_at,
					ca.account_type as account_type,
					ca.sync_status as sync_status,
					cr.resourse_id as resource_id,
					cr.resourse_created_on as resource_created_on,
					cr.meta ->> 'namespace' as namespace,
					'1970-01-01'::timestamp as spend_date,
					COALESCE(s.spend_amount, 0)::float as spend_amount,
					COALESCE(r.recommendation_count, 0)::int as recommendation_count,
					COALESCE(r.recommendation_estimated_savings, 0)::float as recommendation_estimated_savings,
					COALESCE(r.critical_recommendation_count, 0)::int as critical_recommendation_count
				FROM cloud_resourses cr
				LEFT JOIN cloud_accounts ca ON ca.id = cr.account
				LEFT JOIN (
					SELECT cloud_resource_id, cloud_account, SUM(amount) as spend_amount
					FROM (SELECT cloud_resource_id, cloud_account, "date" as spend_date, amount FROM spends) spends_inner
					WHERE __spends__where__
					GROUP BY cloud_resource_id, cloud_account
				) s ON s.cloud_resource_id = cr.id AND s.cloud_account = cr.account
				LEFT JOIN (
					SELECT resource_id,
						COUNT(*) FILTER (WHERE status IN ('Open', 'Assigned')) as recommendation_count,
						SUM(estimated_savings) FILTER (WHERE status IN ('Open', 'Assigned')) as recommendation_estimated_savings,
						COUNT(*) FILTER (WHERE severity = 'Critical' AND status IN ('Open', 'Assigned')) as critical_recommendation_count
					FROM recommendation
					GROUP BY resource_id
				) r ON r.resource_id = cr.id
			) as resource_details_v2`

			// spend_date is intercepted by splitWhereByColumns and pushed into __spends__where__
			// inside the spend subquery, so a _gte/_lte filter on spend_date controls which
			// rows are summed and never reaches the outer WHERE. The outer SELECT exposes a
			// constant placeholder only to satisfy the Columns definition.
			spendColumns := []string{"spend_date"}

			spendWhereClause, remainingWhere := splitWhereByColumns(request.Where, spendColumns)
			// The outer spend_date is a constant, so a spend_date filter left there by a
			// mixed _or/_not would match against 1970-01-01 instead of the spend rows.
			if err := rejectUnsplitColumns("resource_details_v2", remainingWhere, spendColumns...); err != nil {
				return "", request, err
			}
			request.Where = remainingWhere

			var spendsWhereStr string
			var err error
			if hasFilters(spendWhereClause) {
				tempTableDef := TableDefinition{
					Columns: map[string]ColumnDefinition{
						"spend_date": {
							Type: ColumnDefinitionTypeDatetime,
						},
					},
					Type:   Normal,
					Def:    "spends",
					Name:   "spends",
					Source: database.Metastore,
				}
				spendsWhereStr, err = generateWhereClause(spendWhereClause, tempTableDef)
				if err != nil {
					return "", request, fmt.Errorf("failed to generate spends where clause: %w", err)
				}
			} else {
				spendsWhereStr = "1 = 1"
			}

			baseQuery = strings.ReplaceAll(baseQuery, "__spends__where__", spendsWhereStr)
			return baseQuery, request, nil
		},
		PermissionModule:    "cloud",
		TenantIdColumnName:  "tenant",
		AccountIdColumnName: "account",
		NamespaceColumnName: "namespace",
		Columns: map[string]ColumnDefinition{
			"id":                               {Type: ColumnDefinitionTypeString},
			"name":                             {Type: ColumnDefinitionTypeString},
			"arn":                              {Type: ColumnDefinitionTypeString},
			"type":                             {Type: ColumnDefinitionTypeString},
			"status":                           {Type: ColumnDefinitionTypeString},
			"is_active":                        {Type: ColumnDefinitionTypeBoolean},
			"meta":                             {Type: ColumnDefinitionTypeJson},
			"tags":                             {Type: ColumnDefinitionTypeJson},
			"account":                          {Type: ColumnDefinitionTypeString},
			"tenant":                           {Type: ColumnDefinitionTypeString},
			"namespace":                        {Type: ColumnDefinitionTypeString},
			"service_name":                     {Type: ColumnDefinitionTypeString},
			"region":                           {Type: ColumnDefinitionTypeString},
			"cloud_provider":                   {Type: ColumnDefinitionTypeString},
			"external_resource_id":             {Type: ColumnDefinitionTypeString},
			"resource_id":                      {Type: ColumnDefinitionTypeString},
			"first_seen":                       {Type: ColumnDefinitionTypeDatetime},
			"last_seen":                        {Type: ColumnDefinitionTypeDatetime},
			"created_at":                       {Type: ColumnDefinitionTypeDatetime},
			"updated_at":                       {Type: ColumnDefinitionTypeDatetime},
			"resource_created_on":              {Type: ColumnDefinitionTypeDatetime},
			"account_name":                     {Type: ColumnDefinitionTypeString},
			"account_synced_at":                {Type: ColumnDefinitionTypeDatetime},
			"account_type":                     {Type: ColumnDefinitionTypeString},
			"sync_status":                      {Type: ColumnDefinitionTypeString},
			"spend_amount":                     {Type: ColumnDefinitionTypeFloat},
			"recommendation_count":             {Type: ColumnDefinitionTypeInt},
			"recommendation_estimated_savings": {Type: ColumnDefinitionTypeFloat},
			"critical_recommendation_count":    {Type: ColumnDefinitionTypeInt},
			"spend_date":                       {Type: ColumnDefinitionTypeDatetime},
		},
	},
	"cloud_resource_groupings_v2": {
		Type:                Aggregate,
		Source:              database.Metastore,
		PermissionModule:    "cloud",
		Def:                 "cloud_resourses",
		Name:                "cloud_resource_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "account",
			},
			"service_name": {
				Type: ColumnDefinitionTypeString,
			},
			"type": {
				Type: ColumnDefinitionTypeString,
			},
			"status": {
				Type: ColumnDefinitionTypeString,
			},
			"region": {
				Type: ColumnDefinitionTypeString,
			},
			"meta": {
				Type: ColumnDefinitionTypeJson,
			},
			"tags": {
				Type: ColumnDefinitionTypeJson,
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"cloud_resources_list_v2": {
		Type:             Derived,
		Source:           database.Metastore,
		Name:             "cloud_resources_list_v2",
		PermissionModule: "cloud",
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			// cr_base is the request's filtered resource set (this module is always
			// account-scoped). It is referenced twice, so Postgres materialises it
			// once and the spend roll-up joins against those rows instead of
			// SUM-ing the account's entire all-time spend history under a nested
			// loop driven by a rows=1 misestimate -- the shape that made this a
			// 60s+ query. __cr__where__ moves into the CTE for the same reason.
			baseQuery := `(
				WITH cr_base AS (
					SELECT cr.region, cr.resourse_id, cr.service_name, cr.status, cr.name, cr.id,
						cr.meta, cr.account, cr.tags, cr.created_at, cr.resourse_created_on, cr.type, cr.tenant, cr.is_active
					FROM cloud_resourses cr
					__cr__where__
				)
				SELECT cr.region, cr.resourse_id, cr.service_name, cr.status, cr.name, cr.id,
					cr.meta, cr.account, cr.tags, cr.created_at, cr.resourse_created_on, cr.type, cr.tenant, cr.is_active,
					cr.meta ->> 'namespace' as namespace,
					COALESCE(s.spend_amount, 0)::float as spend_amount,
					m.metric as latest_metric,
					m.value::float as latest_metric_value,
					m.timestamp as latest_metric_timestamp,
					COUNT(*) OVER() as total_count
				FROM cr_base cr
				LEFT JOIN (
					SELECT spends.cloud_resource_id, spends.cloud_account, SUM(spends.amount) as spend_amount
					FROM spends
					JOIN cr_base ON cr_base.id = spends.cloud_resource_id AND cr_base.account = spends.cloud_account
					__spends__where__
					GROUP BY spends.cloud_resource_id, spends.cloud_account
				) s ON s.cloud_resource_id = cr.id AND s.cloud_account = cr.account
				LEFT JOIN LATERAL (
					SELECT metric, value, timestamp
					FROM cloud_resource_metrics crm
					WHERE crm.cloud_resource_id = cr.id
						AND __metrics__where__
					ORDER BY timestamp DESC
					LIMIT 1
				) m ON true
			) as cloud_resources_list_v2`

			metricColumns := []string{"metric"}
			// Columns that exist directly on cloud_resourses table and can be pushed down
			crColumns := []string{"region", "resourse_id", "service_name", "status", "name", "id", "type", "account", "tenant", "created_at", "meta", "tags", "is_active", "ip_address"}

			// Split metric filters first. metric picks which metric the LATERAL join
			// returns; it isn't a column of the outer query, so it can't sit in an
			// _or/_not with other columns (#43351).
			metricWhereClause, afterMetric := splitWhereByColumns(request.Where, metricColumns)
			if err := rejectUnsplitColumns("cloud_resources_list_v2", afterMetric, metricColumns...); err != nil {
				return "", request, err
			}

			// Split cloud_resourses filters from the remaining. A mixed _or/_not stays
			// in the outer WHERE, which exposes every one of crColumns unchanged.
			crWhereClause, remaining := splitWhereByColumns(afterMetric, crColumns)
			request.Where = remaining

			// Generate metrics WHERE
			var metricsWhereStr string
			var err error
			if hasFilters(metricWhereClause) {
				tempTableDef := TableDefinition{
					Columns: map[string]ColumnDefinition{
						"metric": {Type: ColumnDefinitionTypeString},
					},
					Type:   Normal,
					Def:    "cloud_resource_metrics",
					Name:   "cloud_resource_metrics",
					Source: database.Metastore,
				}
				metricsWhereStr, err = generateWhereClause(metricWhereClause, tempTableDef)
				if err != nil {
					return "", request, fmt.Errorf("failed to generate metrics where clause: %w", err)
				}
			} else {
				metricsWhereStr = "1 = 1"
			}

			// Generate cloud_resourses WHERE (pushed into subquery for performance)
			var crWhereStr string
			if hasFilters(crWhereClause) {
				crTableDef := TableDefinition{
					Columns: map[string]ColumnDefinition{
						"region":       {Type: ColumnDefinitionTypeString},
						"resourse_id":  {Type: ColumnDefinitionTypeString},
						"service_name": {Type: ColumnDefinitionTypeString},
						"status":       {Type: ColumnDefinitionTypeString},
						"name":         {Type: ColumnDefinitionTypeString},
						"id":           {Type: ColumnDefinitionTypeString},
						"type":         {Type: ColumnDefinitionTypeString},
						"account":      {Type: ColumnDefinitionTypeString},
						"tenant":       {Type: ColumnDefinitionTypeString},
						"created_at":   {Type: ColumnDefinitionTypeDatetime},
						"meta":         {Type: ColumnDefinitionTypeJson},
						"tags":         {Type: ColumnDefinitionTypeJson},
						"is_active":    {Type: ColumnDefinitionTypeBoolean},
						// Lets _ilike do a partial match on the IP meta carries under either
						// naming generation (PrivateIpAddress/PublicIpAddress vs.
						// private_ip/public_ip); meta's own _contains/@> only matches a
						// complete value (#43830). concat_ws, not COALESCE, so a search term
						// can match whichever of the (up to four) keys carries it, not just
						// the first non-null one.
						"ip_address": {
							Type: ColumnDefinitionTypeString,
							Def:  "concat_ws(' ', meta->>'PrivateIpAddress', meta->>'private_ip', meta->>'PublicIpAddress', meta->>'public_ip')",
						},
					},
					Type:   Normal,
					Def:    "cloud_resourses",
					Name:   "cloud_resourses",
					Source: database.Metastore,
				}
				crWhereStr, err = generateWhereClause(crWhereClause, crTableDef)
				if err != nil {
					return "", request, fmt.Errorf("failed to generate cloud_resourses where clause: %w", err)
				}
			}

			// Build spends WHERE to scope aggregation to filtered accounts
			spendsWhereStr := ""
			if accountBinary, ok := crWhereClause.Binary["account"]; ok {
				spendsTableDef := TableDefinition{
					Columns: map[string]ColumnDefinition{
						"cloud_account": {Type: ColumnDefinitionTypeString},
					},
					Type:   Normal,
					Def:    "spends",
					Name:   "spends",
					Source: database.Metastore,
				}
				spendsWhere := QueryWhereClause{
					Binary: BinaryWhereClause{"cloud_account": accountBinary},
				}
				spendsWhereStr, err = generateWhereClause(spendsWhere, spendsTableDef)
				if err != nil {
					spendsWhereStr = "" // non-critical, fall back to no filter
				}
			}

			crWhere, spendsWhere := "", ""
			if crWhereStr != "" {
				crWhere = "WHERE " + crWhereStr
			}
			if spendsWhereStr != "" {
				spendsWhere = "WHERE " + spendsWhereStr
			}
			// One pass, as in resource_groupings_v2: a sequential replace would
			// rewrite a placeholder name inside an inserted filter value.
			baseQuery = strings.NewReplacer(
				"__cr__where__", crWhere,
				"__spends__where__", spendsWhere,
				"__metrics__where__", metricsWhereStr,
			).Replace(baseQuery)
			return baseQuery, request, nil
		},
		TenantIdColumnName:  "tenant",
		AccountIdColumnName: "account",
		NamespaceColumnName: "namespace",
		Columns: map[string]ColumnDefinition{
			"id":                      {Type: ColumnDefinitionTypeString},
			"name":                    {Type: ColumnDefinitionTypeString},
			"resourse_id":             {Type: ColumnDefinitionTypeString},
			"type":                    {Type: ColumnDefinitionTypeString},
			"status":                  {Type: ColumnDefinitionTypeString},
			"meta":                    {Type: ColumnDefinitionTypeJson},
			"tags":                    {Type: ColumnDefinitionTypeJson},
			"is_active":               {Type: ColumnDefinitionTypeBoolean},
			"account":                 {Type: ColumnDefinitionTypeString},
			"tenant":                  {Type: ColumnDefinitionTypeString},
			"namespace":               {Type: ColumnDefinitionTypeString},
			"service_name":            {Type: ColumnDefinitionTypeString},
			"region":                  {Type: ColumnDefinitionTypeString},
			"created_at":              {Type: ColumnDefinitionTypeDatetime},
			"resourse_created_on":     {Type: ColumnDefinitionTypeDatetime},
			"spend_amount":            {Type: ColumnDefinitionTypeFloat},
			"latest_metric":           {Type: ColumnDefinitionTypeString},
			"latest_metric_value":     {Type: ColumnDefinitionTypeFloat},
			"latest_metric_timestamp": {Type: ColumnDefinitionTypeDatetime},
			"total_count":             {Type: ColumnDefinitionTypeInt},
			"metric":                  {Type: ColumnDefinitionTypeString},
		},
	},
	// Installed-package inventory pulled off a self-hosted VM by
	// services/vmpackage. Read-only here: the only writer is that package's
	// archive-then-upsert. `cloud` module because every row is anchored to a
	// cloud_accounts / cloud_resourses pair, same as the sibling
	// cloud_resources_list_v2.
	"cloud_vm_packages_v2": {
		Type:               Normal,
		Source:             database.Metastore,
		Def:                "vm_package",
		Name:               "cloud_vm_packages_v2",
		TenantIdColumnName: "tenant_id",
		// The Columns key, not the physical column: the security layer looks this
		// name up in Columns and emits that entry's Def (cloud_account_id).
		// Naming the physical column here makes the lookup miss.
		AccountIdColumnName: "account_id",
		PermissionModule:    "cloud",
		Columns: map[string]ColumnDefinition{
			"id":                {Type: ColumnDefinitionTypeString},
			"tenant_id":         {Type: ColumnDefinitionTypeString},
			"account_id":        {Type: ColumnDefinitionTypeString, Def: "cloud_account_id"},
			"cloud_resource_id": {Type: ColumnDefinitionTypeString},
			"os_family":         {Type: ColumnDefinitionTypeString},
			"os_version":        {Type: ColumnDefinitionTypeString},
			"pkg_type":          {Type: ColumnDefinitionTypeString},
			"name":              {Type: ColumnDefinitionTypeString},
			"version":           {Type: ColumnDefinitionTypeString},
			"arch":              {Type: ColumnDefinitionTypeString},
			"epoch":             {Type: ColumnDefinitionTypeInt},
			"source_name":       {Type: ColumnDefinitionTypeString},
			"source_version":    {Type: ColumnDefinitionTypeString},
			"is_active":         {Type: ColumnDefinitionTypeBoolean},
			"first_seen_at":     {Type: ColumnDefinitionTypeDatetime},
			"last_seen_at":      {Type: ColumnDefinitionTypeDatetime},
			"updated_at":        {Type: ColumnDefinitionTypeDatetime},
		},
	},
	// Counts for the package listing's pagination, and the per-VM package
	// totals shown on the VM inventory table.
	"cloud_vm_package_groupings_v2": {
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 "vm_package",
		Name:                "cloud_vm_package_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		PermissionModule:    "cloud",
		Columns: map[string]ColumnDefinition{
			"tenant_id":         {Type: ColumnDefinitionTypeString},
			"account_id":        {Type: ColumnDefinitionTypeString, Def: "cloud_account_id"},
			"cloud_resource_id": {Type: ColumnDefinitionTypeString},
			"os_family":         {Type: ColumnDefinitionTypeString},
			"os_version":        {Type: ColumnDefinitionTypeString},
			"pkg_type":          {Type: ColumnDefinitionTypeString},
			"name":              {Type: ColumnDefinitionTypeString},
			"is_active":         {Type: ColumnDefinitionTypeBoolean},
			"last_seen_at":      {Type: ColumnDefinitionTypeDatetime},
			// The rest of a package's identity, so /vm can roll the inventory up
			// per package instead of per (package, VM).
			"version":        {Type: ColumnDefinitionTypeString},
			"arch":           {Type: ColumnDefinitionTypeString},
			"epoch":          {Type: ColumnDefinitionTypeInt},
			"source_name":    {Type: ColumnDefinitionTypeString},
			"source_version": {Type: ColumnDefinitionTypeString},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
			// The VMs a grouped row covers, as ids — the caller already holds an
			// id → name map, so aggregating ids here keeps this table join-free.
			"resource_ids": {
				Type:         ColumnDefinitionTypeString,
				IsAggregated: true,
				Def:          "string_agg(DISTINCT cloud_resource_id::text, ',')",
			},
			"max_last_seen_at": {
				Type:         ColumnDefinitionTypeDatetime,
				Def:          "max(last_seen_at)",
				IsAggregated: true,
			},
		},
	},
	// Credential-free view of the integrations wired to a cloud account, one
	// row per (integration, account). Backs cloud_list_account_integrations so
	// the VM fleet page can list its vm_agent / discovery integrations for
	// account-scoped roles. integrations_list (admin_get_integrations_v2) stays
	// tenant-admin-only because its rows carry integration_config_values, and
	// it has no account column, so it cannot be account-scoped (#39858).
	"cloud_account_integrations_v2": {
		Type:               Normal,
		Source:             database.Metastore,
		Name:               "cloud_account_integrations_v2",
		TenantIdColumnName: "tenant_id",
		// Columns KEY, not the physical column (see cloud_vm_packages_v2).
		AccountIdColumnName: "account_id",
		// Filed under `cloud`, not `integrations`: this is per-account operational
		// data (which agents serve this account), the same grant that reads the
		// account's VMs and packages. Keep in sync with the action's classified
		// module (cloud_list_account_integrations -> cloud:Read).
		PermissionModule: "cloud",
		Def: `(
			SELECT
				i.id::text as id,
				i.name,
				i.type,
				i.source,
				i.status,
				i.created_at,
				i.updated_at,
				i.tenant_id::text as tenant_id,
				ica.cloud_account_id::text as cloud_account_id
			FROM integrations i
			JOIN integrations_cloud_accounts ica ON ica.integration_id = i.id
			) as cloud_account_integrations_v2`,
		Columns: map[string]ColumnDefinition{
			"id":         {Type: ColumnDefinitionTypeString},
			"name":       {Type: ColumnDefinitionTypeString},
			"type":       {Type: ColumnDefinitionTypeString},
			"source":     {Type: ColumnDefinitionTypeString},
			"status":     {Type: ColumnDefinitionTypeString},
			"created_at": {Type: ColumnDefinitionTypeDatetime},
			"updated_at": {Type: ColumnDefinitionTypeDatetime},
			"tenant_id":  {Type: ColumnDefinitionTypeString},
			"account_id": {Type: ColumnDefinitionTypeString, Def: "cloud_account_id"},
		},
	},
	"resource_spend_trend_v2": {
		Type:   Aggregate,
		Source: database.Metastore,
		Name:   "resource_spend_trend_v2",
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			return "spends s LEFT JOIN cloud_resourses cr ON s.cloud_resource_id = cr.id AND s.cloud_account = cr.account", request, nil
		},
		PermissionModule:    "cloud",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "s.tenant",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "s.cloud_account",
			},
			"resource_external_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "cr.resourse_id",
			},
			"spend_date": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  `s."date"`,
			},
			"exclude_aggregate": {
				Type: ColumnDefinitionTypeBoolean,
				Def:  "s.exclude_aggregate",
			},
			"spend_amount": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "sum(s.amount)",
				IsAggregated: true,
			},
			"spend_count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
			"currency_type": {
				Type: ColumnDefinitionTypeString,
				Def:  "s.unit",
			},
		},
	},
	"cloud_resource_attributes_v2": {
		Type:             Derived,
		Source:           database.Metastore,
		Name:             "cloud_resource_attributes_v2",
		PermissionModule: "cloud",
		Def: `(SELECT cra.*,
			cr.id as resource_uuid,
			cr.arn as resource_arn,
			cr.name as resource_name,
			cr.type as resource_type,
			cr.meta as resource_meta,
			cr.status as resource_status,
			cr.created_at as resource_created_at,
			cr.updated_at as resource_updated_at,
			cr.meta ->> 'namespace' as namespace
			FROM cloud_resource_attributes cra
			LEFT JOIN cloud_resourses cr ON cr.id = cra.resource_id
		) as cloud_resource_attributes_v2`,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		NamespaceColumnName: "namespace",
		Columns: map[string]ColumnDefinition{
			"id":                  {Type: ColumnDefinitionTypeString},
			"name":                {Type: ColumnDefinitionTypeString},
			"value":               {Type: ColumnDefinitionTypeString},
			"labels":              {Type: ColumnDefinitionTypeJson},
			"resource_id":         {Type: ColumnDefinitionTypeString},
			"account_id":          {Type: ColumnDefinitionTypeString},
			"tenant_id":           {Type: ColumnDefinitionTypeString},
			"namespace":           {Type: ColumnDefinitionTypeString},
			"created_at":          {Type: ColumnDefinitionTypeDatetime},
			"last_seen_at":        {Type: ColumnDefinitionTypeDatetime},
			"resource_uuid":       {Type: ColumnDefinitionTypeString},
			"resource_arn":        {Type: ColumnDefinitionTypeString},
			"resource_name":       {Type: ColumnDefinitionTypeString},
			"resource_type":       {Type: ColumnDefinitionTypeString},
			"resource_meta":       {Type: ColumnDefinitionTypeJson},
			"resource_status":     {Type: ColumnDefinitionTypeString},
			"resource_created_at": {Type: ColumnDefinitionTypeDatetime},
			"resource_updated_at": {Type: ColumnDefinitionTypeDatetime},
		},
	},
	"notification_channel_account_mapping_v2": {
		Type:   Derived,
		Source: database.Metastore,
		Name:   "notification_channel_account_mapping_v2",
		// Channel↔account mapping is Message Platform config — a messagingplatforms
		// Read (or Write) custom grant authorizes this tenant-wide read. Kept in
		// sync with permissionCatalog.ts MODULE_OVERRIDES for the same actions.
		PermissionModule: "messagingplatforms",
		Def: `(SELECT ncam.*,
			ca.account_name as account_name,
			ca.cloud_provider as cloud_provider,
			u.display_name as created_by_display_name,
			COALESCE((ncam.channel_metadata::jsonb ->> 'system_managed')::boolean, false) as is_system_managed
			FROM notification_channel_account_mappings ncam
			LEFT JOIN cloud_accounts ca ON ca.id = ncam.account_id
			LEFT JOIN users u ON u.id = ncam.created_by
		) as notification_channel_account_mapping_v2`,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":                      {Type: ColumnDefinitionTypeString},
			"account_id":              {Type: ColumnDefinitionTypeString},
			"platform":                {Type: ColumnDefinitionTypeString},
			"team_id":                 {Type: ColumnDefinitionTypeString},
			"channel_id":              {Type: ColumnDefinitionTypeString},
			"channel_metadata":        {Type: ColumnDefinitionTypeJson},
			"created_at":              {Type: ColumnDefinitionTypeDatetime},
			"updated_at":              {Type: ColumnDefinitionTypeDatetime},
			"created_by":              {Type: ColumnDefinitionTypeString},
			"updated_by":              {Type: ColumnDefinitionTypeString},
			"tenant_id":               {Type: ColumnDefinitionTypeString},
			"account_name":            {Type: ColumnDefinitionTypeString},
			"cloud_provider":          {Type: ColumnDefinitionTypeString},
			"created_by_display_name": {Type: ColumnDefinitionTypeString},
			// system_managed flag from channel_metadata (see CommonService._persist_channel_account_mapping
			// in notifications-server): true for channels an automation (e.g. event-investigation)
			// created/bound, false for channels an admin configured by hand.
			"is_system_managed": {Type: ColumnDefinitionTypeBoolean},
		},
	},
	"application_group_v2": {
		Type:   Derived,
		Source: database.Metastore,
		Name:   "application_group_v2",
		Def: `(SELECT ag.*,
			uc.display_name as created_by_display_name,
			uu.display_name as updated_by_display_name
			FROM application_group ag
			LEFT JOIN users uc ON uc.id = ag.created_by
			LEFT JOIN users uu ON uu.id = ag.updated_by
		) as application_group_v2`,
		TenantIdColumnName: "tenant_id",
		// "id" is a placeholder to clear service.go's empty-AccountIdColumnName
		// check; the real restriction is AccountScope below.
		AccountIdColumnName: "id",
		AccountScope:        applicationGroupAccountScope("application_group_v2"),
		PermissionModule:    "applications",
		Columns: map[string]ColumnDefinition{
			"id":                      {Type: ColumnDefinitionTypeString},
			"name":                    {Type: ColumnDefinitionTypeString},
			"description":             {Type: ColumnDefinitionTypeString},
			"created_at":              {Type: ColumnDefinitionTypeDatetime},
			"updated_at":              {Type: ColumnDefinitionTypeDatetime},
			"created_by":              {Type: ColumnDefinitionTypeString},
			"updated_by":              {Type: ColumnDefinitionTypeString},
			"tenant_id":               {Type: ColumnDefinitionTypeString},
			"created_by_display_name": {Type: ColumnDefinitionTypeString},
			"updated_by_display_name": {Type: ColumnDefinitionTypeString},
		},
	},
	"application_group_groupings_v2": {
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 "application_group",
		Name:                "application_group_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "id",
		AccountScope:        applicationGroupAccountScope("application_group"),
		PermissionModule:    "applications",
		Columns: map[string]ColumnDefinition{
			"id":        {Type: ColumnDefinitionTypeString},
			"tenant_id": {Type: ColumnDefinitionTypeString},
			"name":      {Type: ColumnDefinitionTypeString},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"application_group_mapping_v2": {
		Type:             Derived,
		Source:           database.Metastore,
		Name:             "application_group_mapping_v2",
		PermissionModule: "applications",
		Def: `(SELECT agm.*,
			ca.account_name as account_name,
			kw.is_active as workload_is_active,
			kw.name as workload_display_name,
			kw.namespace as workload_namespace
			FROM application_group_mapping agm
			LEFT JOIN cloud_accounts ca ON ca.id = agm.account_id
			LEFT JOIN k8s_workloads kw ON kw.cloud_account_id = agm.account_id
				AND kw.kind = agm.workload_kind
				AND kw.namespace = agm.namespace_name
				AND kw.name = agm.workload_name
		) as application_group_mapping_v2`,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":                    {Type: ColumnDefinitionTypeString},
			"group_id":              {Type: ColumnDefinitionTypeString},
			"account_id":            {Type: ColumnDefinitionTypeString},
			"workload_name":         {Type: ColumnDefinitionTypeString},
			"workload_kind":         {Type: ColumnDefinitionTypeString},
			"cloud_resource_id":     {Type: ColumnDefinitionTypeString},
			"tenant_id":             {Type: ColumnDefinitionTypeString},
			"account_name":          {Type: ColumnDefinitionTypeString},
			"workload_is_active":    {Type: ColumnDefinitionTypeBoolean},
			"workload_display_name": {Type: ColumnDefinitionTypeString},
			"workload_namespace":    {Type: ColumnDefinitionTypeString},
		},
	},
	"application_group_mapping_groupings_v2": {
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 "application_group_mapping",
		Name:                "application_group_mapping_groupings_v2",
		PermissionModule:    "applications",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id":  {Type: ColumnDefinitionTypeString},
			"account_id": {Type: ColumnDefinitionTypeString},
			"group_id":   {Type: ColumnDefinitionTypeString},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"auto_pilot_task_v2": {
		Type:             Derived,
		Source:           database.Metastore,
		Name:             "auto_pilot_task_v2",
		PermissionModule: "autooptimize",
		Def: `(SELECT apt.*,
			ap.category as auto_pilot_category,
			ap.account_id as auto_pilot_account_id,
			COALESCE(aorm_agg.auto_optimize_resource_maps, '[]'::json) as auto_pilot_resource_maps
			FROM auto_pilot_task apt
			LEFT JOIN auto_pilot ap ON ap.id = apt.auto_pilot_id
			LEFT JOIN (
				SELECT
					auto_optimize_id,
					json_agg(json_build_object('resource_identifier', resource_identifier)) as auto_optimize_resource_maps
				FROM auto_optimize_resource_map
				GROUP BY auto_optimize_id
			) aorm_agg ON aorm_agg.auto_optimize_id = ap.id
		) as auto_pilot_task_v2`,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":                       {Type: ColumnDefinitionTypeString},
			"tenant_id":                {Type: ColumnDefinitionTypeString},
			"account_id":               {Type: ColumnDefinitionTypeString},
			"auto_pilot_id":            {Type: ColumnDefinitionTypeString},
			"task_id":                  {Type: ColumnDefinitionTypeString},
			"name":                     {Type: ColumnDefinitionTypeString},
			"command":                  {Type: ColumnDefinitionTypeString},
			"reason":                   {Type: ColumnDefinitionTypeString},
			"status":                   {Type: ColumnDefinitionTypeString},
			"meta":                     {Type: ColumnDefinitionTypeJson},
			"resource_filter":          {Type: ColumnDefinitionTypeJson},
			"recommendation_id":        {Type: ColumnDefinitionTypeString},
			"scheduled_time":           {Type: ColumnDefinitionTypeDatetime},
			"created_at":               {Type: ColumnDefinitionTypeDatetime},
			"updated_at":               {Type: ColumnDefinitionTypeDatetime},
			"auto_pilot_category":      {Type: ColumnDefinitionTypeString},
			"auto_pilot_account_id":    {Type: ColumnDefinitionTypeString},
			"auto_pilot_resource_maps": {Type: ColumnDefinitionTypeJson},
			"attributes":               {Type: ColumnDefinitionTypeJson},
		},
	},
	"auto_pilot_task_groupings_v2": {
		// autooptimize:Read — the Autopilot surface is served by the
		// autooptimize_* action family (autooptimize_list_tasks and friends), so
		// that is the grant an admin ticks for it.
		PermissionModule: "autooptimize",
		Type:             Aggregate,
		Source:           database.Metastore,
		Def: `(SELECT apt.*, ap.category as auto_pilot_category, ap.account_id as auto_pilot_account_id
			FROM auto_pilot_task apt
			LEFT JOIN auto_pilot ap ON ap.id = apt.auto_pilot_id
		) as apt_agg`,
		Name:                "auto_pilot_task_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
			"tenant_id":             {Type: ColumnDefinitionTypeString},
			"account_id":            {Type: ColumnDefinitionTypeString},
			"status":                {Type: ColumnDefinitionTypeString},
			"scheduled_time":        {Type: ColumnDefinitionTypeDatetime},
			"auto_pilot_id":         {Type: ColumnDefinitionTypeString},
			"auto_pilot_category":   {Type: ColumnDefinitionTypeString},
			"auto_pilot_account_id": {Type: ColumnDefinitionTypeString},
		},
	},
	"auto_pilot_approvals_v2": {
		// autooptimize:Read — same module as auto_pilot_task_groupings_v2
		// (autooptimize_list_approvals is the action behind the same surface).
		PermissionModule: "autooptimize",
		Type:             Derived,
		Source:           database.Metastore,
		Name:             "auto_pilot_approvals_v2",
		Def: `(SELECT apa.*,
			apas.description as approval_status_description,
			u.display_name as reviewer_display_name
			FROM auto_pilot_approvals apa
			LEFT JOIN auto_pilot_approval_status apas ON apas.status = apa.status
			LEFT JOIN users u ON u.id = apa.reviewer_id
		) as auto_pilot_approvals_v2`,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":                          {Type: ColumnDefinitionTypeString},
			"tenant_id":                   {Type: ColumnDefinitionTypeString},
			"account_id":                  {Type: ColumnDefinitionTypeString},
			"autopilot_id":                {Type: ColumnDefinitionTypeString},
			"policy_id":                   {Type: ColumnDefinitionTypeString},
			"reviewer_id":                 {Type: ColumnDefinitionTypeString},
			"status":                      {Type: ColumnDefinitionTypeString},
			"auto_pilot_type":             {Type: ColumnDefinitionTypeString},
			"reviewer_comments":           {Type: ColumnDefinitionTypeString},
			"attributes":                  {Type: ColumnDefinitionTypeJson},
			"created_at":                  {Type: ColumnDefinitionTypeDatetime},
			"updated_at":                  {Type: ColumnDefinitionTypeDatetime},
			"approval_status_description": {Type: ColumnDefinitionTypeString},
			"reviewer_display_name":       {Type: ColumnDefinitionTypeString},
		},
	},
	"auto_pilot_approvals_groupings_v2": {
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 "auto_pilot_approvals",
		Name:                "auto_pilot_approvals_groupings_v2",
		PermissionModule:    "autooptimize",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
			"tenant_id":    {Type: ColumnDefinitionTypeString},
			"account_id":   {Type: ColumnDefinitionTypeString},
			"autopilot_id": {Type: ColumnDefinitionTypeString},
		},
	},
	"auto_pilot_approval_policy_v2": {
		Type:             Derived,
		Source:           database.Metastore,
		Name:             "auto_pilot_approval_policy_v2",
		PermissionModule: "autooptimize",
		Def: `(SELECT apap.*,
			ca.account_name as account_name,
			uc.display_name as created_by_display_name,
			uu.display_name as updated_by_display_name
			FROM auto_pilot_approval_policy apap
			LEFT JOIN cloud_accounts ca ON ca.id = apap.account_id
			LEFT JOIN users uc ON uc.id = apap.created_by
			LEFT JOIN users uu ON uu.id = apap.updated_by
		) as auto_pilot_approval_policy_v2`,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":                      {Type: ColumnDefinitionTypeString},
			"tenant_id":               {Type: ColumnDefinitionTypeString},
			"account_id":              {Type: ColumnDefinitionTypeString},
			"created_by":              {Type: ColumnDefinitionTypeString},
			"updated_by":              {Type: ColumnDefinitionTypeString},
			"policy_attributes":       {Type: ColumnDefinitionTypeJson},
			"created_at":              {Type: ColumnDefinitionTypeDatetime},
			"updated_at":              {Type: ColumnDefinitionTypeDatetime},
			"account_name":            {Type: ColumnDefinitionTypeString},
			"created_by_display_name": {Type: ColumnDefinitionTypeString},
			"updated_by_display_name": {Type: ColumnDefinitionTypeString},
		},
	},
	"recommendation_resolution_v2": {
		Type:             Derived,
		Source:           database.Metastore,
		Name:             "recommendation_resolution_v2",
		PermissionModule: "recommendations",
		Def: `(SELECT
			rr.id,
			rr.recommendation_id,
			rr.type,
			rr.status,
			rr.type_reference_id,
			rr.resolver_type,
			rr.resolver_id,
			rr.created_at,
			rr.updated_at,
			rr.status_message,
			-- ticket_id/ticket_key are stored at the TOP level of data by
			-- services/recommendation/ticket_resolution.go, so a projection naming
			-- only 'data' and 'provider_config' dropped both, and every ticket
			-- resolution read out as {"data": null, "provider_config": null} — the
			-- key was written on creation and then visible to nothing.
			CASE WHEN rr.data IS NOT NULL THEN jsonb_build_object(
				'data', rr.data->'data',
				'provider_config', rr.data->'provider_config',
				'ticket_id', rr.data->'ticket_id',
				'ticket_key', rr.data->'ticket_key'
			) END as data,
			r.tenant_id as tenant_id,
			r.cloud_account_id as account_id,
			CASE WHEN r.recommendation IS NOT NULL THEN jsonb_build_object('spec', r.recommendation->'spec', 'metadata', r.recommendation->'metadata', 'namespace', r.recommendation->'namespace') END as rec_recommendation,
			r.rule_name as rec_rule_name,
			r.severity as rec_severity,
			r.status as rec_status,
			r.recommendation_action as rec_recommendation_action,
			r.category as rec_category,
			r.estimated_savings as rec_estimated_savings,
			cr.name as rec_resource_name,
			CASE WHEN cr.meta IS NOT NULL THEN jsonb_build_object('namespace', cr.meta->'namespace', 'config', cr.meta->'config', 'controller', cr.meta->'controller') END as rec_resource_meta,
			u.display_name as resolver_display_name
			FROM recommendation_resolution rr
			LEFT JOIN recommendation r ON r.id = rr.recommendation_id
			LEFT JOIN cloud_resourses cr ON cr.id = r.resource_id
			LEFT JOIN users u ON rr.resolver_type = 'User' AND u.id::text = rr.resolver_id
		) as recommendation_resolution_v2`,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":                        {Type: ColumnDefinitionTypeString},
			"recommendation_id":         {Type: ColumnDefinitionTypeString},
			"type":                      {Type: ColumnDefinitionTypeString},
			"type_reference_id":         {Type: ColumnDefinitionTypeString},
			"status":                    {Type: ColumnDefinitionTypeString},
			"status_message":            {Type: ColumnDefinitionTypeString},
			"resolver_id":               {Type: ColumnDefinitionTypeString},
			"resolver_type":             {Type: ColumnDefinitionTypeString},
			"data":                      {Type: ColumnDefinitionTypeJson},
			"created_at":                {Type: ColumnDefinitionTypeDatetime},
			"updated_at":                {Type: ColumnDefinitionTypeDatetime},
			"tenant_id":                 {Type: ColumnDefinitionTypeString},
			"account_id":                {Type: ColumnDefinitionTypeString},
			"rec_recommendation":        {Type: ColumnDefinitionTypeString},
			"rec_rule_name":             {Type: ColumnDefinitionTypeString},
			"rec_severity":              {Type: ColumnDefinitionTypeString},
			"rec_status":                {Type: ColumnDefinitionTypeString},
			"rec_recommendation_action": {Type: ColumnDefinitionTypeString},
			"rec_category":              {Type: ColumnDefinitionTypeString},
			"rec_estimated_savings":     {Type: ColumnDefinitionTypeFloat},
			"rec_resource_name":         {Type: ColumnDefinitionTypeString},
			"rec_resource_meta":         {Type: ColumnDefinitionTypeJson},
			"resolver_display_name":     {Type: ColumnDefinitionTypeString},
		},
	},
	"recommendation_resolution_groupings_v2": {
		Type:   Aggregate,
		Source: database.Metastore,
		// rec_severity is joined in so a severity-filtered listing can be COUNTED
		// as well as listed: the frontend sends one where clause to the listing and
		// another to this aggregate, and a column missing here would leave
		// pagination reporting totals for a filter it never applied.
		//
		// rec_savings_once carries the recommendation's savings on exactly one
		// resolution row per (recommendation, status), 0 on the rest. Nothing stops
		// one recommendation collecting several Success rows (a ticket and a pull
		// request, or a retried pull request), and summing r.estimated_savings over
		// all of them would count the same saving once per row. The lowest id wins;
		// which row is picked does not matter, since every candidate joins the same
		// recommendation. A correlated NOT EXISTS rather than ROW_NUMBER(): the
		// window's partition would not include tenant_id, so it would rank every
		// tenant's resolutions before the outer tenant filter applied, while this
		// runs per surviving row on idx_rr_recommendation_id, and only when
		// sum_rec_estimated_savings is selected (Postgres drops unused outputs).
		// Caveat: a type/resolver_type filter can exclude the chosen row, and that
		// recommendation then contributes 0 to a filtered sum.
		Def: `(SELECT rr.*, r.tenant_id, r.cloud_account_id as account_id, r.severity as rec_severity,
			CASE WHEN NOT EXISTS (
				SELECT 1 FROM recommendation_resolution d
				WHERE d.recommendation_id = rr.recommendation_id AND d.status = rr.status AND d.id < rr.id
			) THEN GREATEST(COALESCE(r.estimated_savings, 0), 0) ELSE 0 END as rec_savings_once
			FROM recommendation_resolution rr LEFT JOIN recommendation r ON r.id = rr.recommendation_id) as rr_agg`,
		Name:                "recommendation_resolution_groupings_v2",
		PermissionModule:    "recommendations",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
			// Monthly savings of the recommendations these resolutions resolved,
			// each recommendation counted once (see rec_savings_once above). It is
			// the recommendation's current estimate, the same figure the weekly
			// digest's resolved_savings sums, not a value snapshotted at resolution.
			// GREATEST matches recommendation_groupings_v2's sum_estimated_savings:
			// a negative estimate is a cost increase, not a saving.
			"sum_rec_estimated_savings": {
				Type:         ColumnDefinitionTypeFloat,
				Def:          "COALESCE(sum(rec_savings_once), 0)",
				IsAggregated: true,
			},
			"resolver_type":     {Type: ColumnDefinitionTypeString},
			"type":              {Type: ColumnDefinitionTypeString},
			"status":            {Type: ColumnDefinitionTypeString},
			"recommendation_id": {Type: ColumnDefinitionTypeString},
			"tenant_id":         {Type: ColumnDefinitionTypeString},
			"account_id":        {Type: ColumnDefinitionTypeString},
			"rec_severity":      {Type: ColumnDefinitionTypeString},
		},
	},
	"event_resolution_v2": {
		// events:Read (or Write) reads the events surface tenant-wide — same
		// query-engine mechanism as audits/notifications/accounts-catalog. See
		// the [2026-07] events data-widening entry in docs/architecture-decisions.md.
		PermissionModule: "events",
		Type:             Derived,
		Source:           database.Metastore,
		Name:             "event_resolution_v2",
		// event_id is polymorphic: for event-backed resolutions it is an events.id,
		// for AI-investigation-raised resolutions (e.g. agent rightsizing PRs) it is an
		// llm_conversations.id. Tenant/account are COALESCEd across both joins so
		// investigation-backed rows are not dropped by the gateway tenant filter, and
		// conversation_session_id is exposed so the UI can deep-link to /ask-nudgebee.
		Def: `(SELECT er.*,
			COALESCE(e.tenant, c.tenant_id) as tenant_id,
			COALESCE(e.cloud_account_id, c.account_id) as account_id,
			u.display_name as resolver_display_name,
			e.subject_name as event_subject_name,
			e.subject_namespace as event_subject_namespace,
			COALESCE(e.cloud_account_id, c.account_id) as event_cloud_account_id,
			e.priority as event_priority,
			e.category as event_category,
			c.session_id as conversation_session_id,
			c.title as conversation_title
			FROM event_resolution er
			LEFT JOIN events e ON e.id = er.event_id
			LEFT JOIN llm_conversations c ON c.id = er.event_id
			LEFT JOIN users u ON er.resolver_type = 'User' AND u.id::text = er.resolver_id
		) as event_resolution_v2`,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":                      {Type: ColumnDefinitionTypeString},
			"event_id":                {Type: ColumnDefinitionTypeString},
			"type":                    {Type: ColumnDefinitionTypeString},
			"type_reference_id":       {Type: ColumnDefinitionTypeString},
			"status":                  {Type: ColumnDefinitionTypeString},
			"status_message":          {Type: ColumnDefinitionTypeString},
			"resolver_id":             {Type: ColumnDefinitionTypeString},
			"resolver_type":           {Type: ColumnDefinitionTypeString},
			"data":                    {Type: ColumnDefinitionTypeJson},
			"created_at":              {Type: ColumnDefinitionTypeDatetime},
			"updated_at":              {Type: ColumnDefinitionTypeDatetime},
			"tenant_id":               {Type: ColumnDefinitionTypeString},
			"account_id":              {Type: ColumnDefinitionTypeString},
			"resolver_display_name":   {Type: ColumnDefinitionTypeString},
			"event_subject_name":      {Type: ColumnDefinitionTypeString},
			"event_subject_namespace": {Type: ColumnDefinitionTypeString},
			"event_cloud_account_id":  {Type: ColumnDefinitionTypeString},
			"event_priority":          {Type: ColumnDefinitionTypeString},
			"event_category":          {Type: ColumnDefinitionTypeString},
			"conversation_session_id": {Type: ColumnDefinitionTypeString},
			"conversation_title":      {Type: ColumnDefinitionTypeString},
			// A PullRequest row's PR state (created, needs_followup, addressing, stale, merged, closed,
			// unresolvable) and when it was last checked; a merge or close sets both.
			"pr_lifecycle_state": {Type: ColumnDefinitionTypeString},
			"last_pr_check_at":   {Type: ColumnDefinitionTypeDatetime},
		},
	},
	"event_resolution_groupings_v2": {
		// events:Read (or Write) reads the events surface tenant-wide — same
		// query-engine mechanism as audits/notifications/accounts-catalog. See
		// the [2026-07] events data-widening entry in docs/architecture-decisions.md.
		PermissionModule:    "events",
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 "(SELECT er.*, COALESCE(e.tenant, c.tenant_id) as tenant_id, COALESCE(e.cloud_account_id, c.account_id) as account_id, COALESCE(e.cloud_account_id, c.account_id) as event_cloud_account_id FROM event_resolution er LEFT JOIN events e ON e.id = er.event_id LEFT JOIN llm_conversations c ON c.id = er.event_id) as er_agg",
		Name:                "event_resolution_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
			"tenant_id":              {Type: ColumnDefinitionTypeString},
			"account_id":             {Type: ColumnDefinitionTypeString},
			"event_cloud_account_id": {Type: ColumnDefinitionTypeString},
			"resolver_type":          {Type: ColumnDefinitionTypeString},
		},
	},
	"llm_agents_installation_v2": {
		Type:             Derived,
		Source:           database.Metastore,
		Name:             "llm_agents_installation_v2",
		PermissionModule: "ai_agents",
		Def: `(SELECT lai.*,
			ca.tenant as tenant_id
			FROM llm_agents_installation lai
			LEFT JOIN cloud_accounts ca ON ca.id = lai.account_id
		) as llm_agents_installation_v2`,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":                      {Type: ColumnDefinitionTypeString},
			"agent_id":                {Type: ColumnDefinitionTypeString},
			"account_id":              {Type: ColumnDefinitionTypeString},
			"tenant_id":               {Type: ColumnDefinitionTypeString},
			"config":                  {Type: ColumnDefinitionTypeJson},
			"tools":                   {Type: ColumnDefinitionTypeJson},
			"additional_instructions": {Type: ColumnDefinitionTypeString},
			"created_at":              {Type: ColumnDefinitionTypeDatetime},
			"created_by":              {Type: ColumnDefinitionTypeString},
			"updated_at":              {Type: ColumnDefinitionTypeDatetime},
			"updated_by":              {Type: ColumnDefinitionTypeString},
		},
	},
	"llm_functions_v2": {
		// ai_functions:Read (or Write) reads AI functions tenant-wide —
		// dynamic-RBAC custom grant, same query-engine mechanism as the events
		// tables. See the [2026-07] Ask-Nudgebee data-widening entry in
		// docs/architecture-decisions.md.
		PermissionModule:    "ai_functions",
		Type:                Normal,
		Def:                 "llm_functions",
		Name:                "llm_functions_v2",
		Source:              database.Metastore,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":                {Type: ColumnDefinitionTypeString},
			"tenant_id":         {Type: ColumnDefinitionTypeString},
			"account_id":        {Type: ColumnDefinitionTypeString},
			"name":              {Type: ColumnDefinitionTypeString},
			"description":       {Type: ColumnDefinitionTypeString},
			"prompt":            {Type: ColumnDefinitionTypeString},
			"variables":         {Type: ColumnDefinitionTypeJson},
			"variable_defaults": {Type: ColumnDefinitionTypeJson},
			"status":            {Type: ColumnDefinitionTypeString},
			"version":           {Type: ColumnDefinitionTypeInt},
			"created_by":        {Type: ColumnDefinitionTypeString},
			"updated_by":        {Type: ColumnDefinitionTypeString},
			"created_at":        {Type: ColumnDefinitionTypeDatetime},
			"updated_at":        {Type: ColumnDefinitionTypeDatetime},
		},
	},
	"llm_conversation_list_v2": {
		// ai_conversations:Read (or Write) reads AI conversations tenant-wide —
		// dynamic-RBAC custom grant, same query-engine mechanism as the events
		// tables. See the [2026-07] Troubleshoot cross-module data-widening entry
		// in docs/architecture-decisions.md.
		PermissionModule:    "ai_conversations",
		Type:                Derived,
		Source:              database.Metastore,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Name:                "llm_conversation_list_v2",
		ExtraAccountScope:   conversationTargetScope("llm_list_conversations.id::uuid", "llm_list_conversations.user_id"),
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			userId := ctx.GetSecurityContext().GetUserId()
			dialect := &postgresDialect{}

			// When userId is empty (e.g. admin role), use NULL to avoid UUID parse error
			userIdSQL := "NULL::uuid"
			if userId != "" {
				userIdSQL = dialect.QuoteLiteral(userId) + "::uuid"
			}

			// Extract extract_event_ids_from_title flag from WHERE
			extractEventIdsColumns := []string{"extract_event_ids_from_title"}
			extractEventIdsWhere, remaining2 := splitWhereByColumns(request.Where, extractEventIdsColumns)

			// Extract event_status filter from WHERE (filters by event status of IDs in title)
			eventStatusColumns := []string{"event_status"}
			eventStatusWhere, remaining3 := splitWhereByColumns(remaining2, eventStatusColumns)
			request.Where = remaining3

			// Both flags are read only from the top-level Binary map below, and neither
			// is a column of the outer query. Anywhere else they are rejected rather
			// than dropped or turned into an AND (#43351).
			if err := rejectUnsplitColumns("llm_conversation_list_v2", remaining3, "extract_event_ids_from_title", "event_status"); err != nil {
				return "", request, err
			}
			if err := rejectNestedFlagColumns("llm_conversation_list_v2", extractEventIdsWhere, "extract_event_ids_from_title"); err != nil {
				return "", request, err
			}
			if err := rejectNestedFlagColumns("llm_conversation_list_v2", eventStatusWhere, "event_status"); err != nil {
				return "", request, err
			}

			// message_search is not a column of the row: it matches when any of the
			// conversation's messages does. The search box sends it OR'd with title,
			// so it cannot be split out of the tree into its own EXISTS — that turned
			// the OR into an AND (#43351). Instead the whole filter tree is applied in
			// a wrapper query, structure intact, with each message_search filter
			// rewritten to an EXISTS over the conversation's messages.
			wrapperWhereSQL := ""
			if whereReferencesColumns(request.Where, map[string]bool{"message_search": true}) {
				var err error
				wrapperWhereSQL, err = conversationListMessageSearchWhere(request.Where)
				if err != nil {
					return "", request, err
				}
				request.Where = QueryWhereClause{Binary: make(BinaryWhereClause)}
			}

			extractEventIdSQL := ""
			if clauses, ok := extractEventIdsWhere.Binary["extract_event_ids_from_title"]; ok {
				for op, val := range clauses {
					if op == "_eq" {
						if b, ok := val.(bool); ok && b {
							extractEventIdSQL = ` AND c.title ~ '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}'`
						}
					}
				}
			}

			eventStatusSQL := ""
			if clauses, ok := eventStatusWhere.Binary["event_status"]; ok {
				for op, val := range clauses {
					if op == "_eq" {
						if s, ok := val.(string); ok && s != "" {
							quotedStatus := dialect.QuoteLiteral(s)
							eventStatusSQL = fmt.Sprintf(
								` AND EXISTS (SELECT 1 FROM events e WHERE e.id = ANY(ARRAY(SELECT (regexp_matches(c.title, '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}', 'g'))[1]::uuid)) AND e.status = %s AND e.tenant = c.tenant_id)`,
								quotedStatus,
							)
						}
					}
				}
			}

			def := fmt.Sprintf(`
				SELECT
					c.id::text as id,
					c.updated_at,
					c.status,
					c.user_id::text as user_id,
					c.session_id,
					c.created_at,
					c.source,
					c.title,
					c.account_id::text as account_id,
					c.tenant_id::text as tenant_id,
					u.display_name as user_display_name,
					u.username as user_username,
					(SELECT json_build_object('id', m.id::text, 'status', m.status)
					 FROM llm_conversation_messages m
					 WHERE m.conversation_id = c.id AND m.role = 'human' AND m.message_type = 'generation'
					 ORDER BY m.updated_at DESC LIMIT 1)::text as for_status,
					CASE WHEN EXISTS(
						SELECT 1 FROM llm_conversation_saved s
						WHERE s.conversation_id = c.id AND s.user_id = %s
					) THEN true ELSE false END as is_saved
				FROM llm_conversations c
				LEFT JOIN users u ON u.id = c.user_id
				WHERE EXISTS (
					SELECT 1 FROM llm_conversation_messages m
					WHERE m.conversation_id = c.id
					AND m.message_type = 'generation'
					AND m.role = 'human'
				)%s%s`, userIdSQL, extractEventIdSQL, eventStatusSQL)

			if wrapperWhereSQL != "" {
				return "(SELECT * FROM (" + def + ") lc WHERE " + wrapperWhereSQL + ") as llm_list_conversations", request, nil
			}
			return "(" + def + ") as llm_list_conversations", request, nil
		},
		Columns: llmConversationListColumns,
	},
	"llm_conversation_detail_v2": {
		Type:                Derived,
		Source:              database.Metastore,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Name:                "llm_conversation_detail_v2",
		ExtraAccountScope:   conversationTargetScope("llm_conversation_detail_v2.id::uuid", "llm_conversation_detail_v2.user_id"),
		Def: `(
			SELECT
				c.id::text as id,
				c.session_id,
				c.account_id::text as account_id,
				c.created_at,
				c.updated_at,
				c.source,
				c.context,
				c.status,
				c.user_id::text as user_id,
				c.title,
				c.tenant_id::text as tenant_id,
				u.display_name as user_display_name,
				COALESCE((
					SELECT json_agg(msg_row ORDER BY msg_row.created_at ASC)
					FROM (
						SELECT
							m.id::text as id,
							mu.display_name as user_display_name,
							m.created_at,
							m.updated_at,
							m.message,
							m.message_type,
							m.response,
							m.role,
							m.status,
							m.parent_agent_id::text as parent_agent_id,
							m.message_config,
							m.ack_message,
							COALESCE((
								SELECT json_agg(agent_row ORDER BY agent_row.created_at ASC)
								FROM (
									SELECT
										a.id::text as id,
										a.agent_name,
										a.response,
										a.created_at,
										a.updated_at,
										a.query,
										a.thought,
										a.parent_agent_id::text as parent_agent_id,
										a.status,
										a.response_summary,
										a.references,
										COALESCE((
											SELECT json_agg(tool_row ORDER BY tool_row.created_at ASC)
											FROM (
												SELECT
													t.tool_name,
													t.parameters,
													t.response,
													t.created_at,
													t.updated_at,
													t.thought,
													t.tool_type,
													t.child_agent_id,
													t.agent_id::text as agent_id,
													t.references,
													t.tool_id,
													t.status
												FROM llm_conversation_tool_calls t
												WHERE t.agent_id = a.id
											) tool_row
										), '[]'::json) as llm_conversation_tool_calls
									FROM llm_conversation_agent a
									WHERE a.message_id = m.id
								) agent_row
							), '[]'::json) as llm_conversation_agents
						FROM llm_conversation_messages m
						LEFT JOIN users mu ON mu.id = m.user_id
						WHERE m.conversation_id = c.id AND m.message_type IN ('generation', 'followup')
					) msg_row
				), '[]'::json)::text as messages
			FROM llm_conversations c
			LEFT JOIN users u ON u.id = c.user_id
		) as llm_conversation_detail_v2`,
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"session_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "session_id",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_id",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "updated_at",
			},
			"source": {
				Type: ColumnDefinitionTypeString,
				Def:  "source",
			},
			"context": {
				Type: ColumnDefinitionTypeString,
				Def:  "context",
			},
			"status": {
				Type: ColumnDefinitionTypeString,
				Def:  "status",
			},
			"user_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "user_id",
			},
			"title": {
				Type: ColumnDefinitionTypeString,
				Def:  "title",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"user_display_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "user_display_name",
			},
			"messages": {
				Type: ColumnDefinitionTypeJson,
				Def:  "messages",
			},
		},
	},
	"llm_conversation_detail_polling_v2": {
		// ai_conversations:Read (or Write) reads AI conversations tenant-wide —
		// dynamic-RBAC custom grant, same query-engine mechanism as the events
		// tables. Backs the Ask-Nudgebee open-conversation poller. See the
		// [2026-07] Ask-Nudgebee data-widening entry in docs/architecture-decisions.md.
		PermissionModule:    "ai_conversations",
		Type:                Derived,
		Source:              database.Metastore,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Name:                "llm_conversation_detail_polling_v2",
		ExtraAccountScope:   conversationTargetScope("llm_conversation_detail_polling_v2.id::uuid", "llm_conversation_detail_polling_v2.user_id"),
		Def: `(
			SELECT
				c.id::text as id,
				c.session_id,
				c.account_id::text as account_id,
				c.created_at,
				c.updated_at,
				c.source,
				c.context,
				c.status,
				c.user_id::text as user_id,
				c.title,
				c.tenant_id::text as tenant_id,
				u.display_name as user_display_name,
				COALESCE((
					SELECT json_agg(msg_row ORDER BY msg_row.created_at ASC)
					FROM (
						SELECT
							m.id::text as id,
							mu.display_name as user_display_name,
							m.created_at,
							m.updated_at,
							m.message,
							m.message_type,
							CASE
								WHEN m.message_type = 'followup' THEN COALESCE(m.response, '')
								ELSE COALESCE(m.compact_response, '') 
							END as response,
							m.role,
							m.status,
							m.parent_agent_id::text as parent_agent_id,
							m.message_config,
							m.ack_message,
							COALESCE((
								SELECT json_agg(agent_row ORDER BY agent_row.created_at ASC)
								FROM (
									SELECT
										a.id::text as id,
										a.agent_name,
										COALESCE(a.response_summary, '') as response,
										a.created_at,
										a.updated_at,
										a.query,
										a.thought,
										a.parent_agent_id::text as parent_agent_id,
										a.status,
										a.references,
										COALESCE((
											SELECT json_agg(tool_row ORDER BY tool_row.created_at ASC)
											FROM (
												SELECT
													t.tool_name,
													''::text as parameters,
													''::text as response,
													t.created_at,
													t.updated_at,
													t.thought,
													t.tool_type,
													t.child_agent_id,
													t.agent_id::text as agent_id,
													t.references,
													t.tool_id,
													t.status
												FROM llm_conversation_tool_calls t
												WHERE t.agent_id = a.id
											) tool_row
										), '[]'::json) as llm_conversation_tool_calls
									FROM llm_conversation_agent a
									WHERE a.message_id = m.id
								) agent_row
							), '[]'::json) as llm_conversation_agents
						FROM llm_conversation_messages m
						LEFT JOIN users mu ON mu.id = m.user_id
						WHERE m.conversation_id = c.id AND m.message_type IN ('generation', 'followup')
					) msg_row
				), '[]'::json)::text as messages
			FROM llm_conversations c
			LEFT JOIN users u ON u.id = c.user_id
		) as llm_conversation_detail_polling_v2`,
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"session_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "session_id",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_id",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "updated_at",
			},
			"source": {
				Type: ColumnDefinitionTypeString,
				Def:  "source",
			},
			"context": {
				Type: ColumnDefinitionTypeString,
				Def:  "context",
			},
			"status": {
				Type: ColumnDefinitionTypeString,
				Def:  "status",
			},
			"user_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "user_id",
			},
			"title": {
				Type: ColumnDefinitionTypeString,
				Def:  "title",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"user_display_name": {
				Type: ColumnDefinitionTypeString,
				Def:  "user_display_name",
			},
			"messages": {
				Type: ColumnDefinitionTypeJson,
				Def:  "messages",
			},
		},
	},
	"llm_conversation_groupings_v2": {
		// ai_conversations:Read (or Write) reads AI conversations tenant-wide —
		// dynamic-RBAC custom grant, same query-engine mechanism as the events
		// tables. See the [2026-07] Troubleshoot cross-module data-widening entry
		// in docs/architecture-decisions.md.
		PermissionModule:    "ai_conversations",
		Type:                Aggregate,
		Source:              database.Metastore,
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Name:                "llm_conversation_groupings_v2",
		ExtraAccountScope:   conversationTargetScope("llm_conversation_groupings_v2.id::uuid", conversationOwnerOf("llm_conversation_groupings_v2.id::uuid")),
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			// Extract message_created_at filters from WHERE and convert to EXISTS subquery
			messageCreatedAtColumns := []string{"message_created_at"}
			messageCreatedAtWhere, remaining := splitWhereByColumns(request.Where, messageCreatedAtColumns)
			request.Where = remaining

			// Extract extract_event_ids_from_title flag from WHERE
			extractEventIdsColumns := []string{"extract_event_ids_from_title"}
			extractEventIdsWhere, remaining2 := splitWhereByColumns(remaining, extractEventIdsColumns)

			// Extract event_status filter from WHERE (filters by event status of IDs in title)
			eventStatusColumns := []string{"event_status"}
			eventStatusWhere, remaining3 := splitWhereByColumns(remaining2, eventStatusColumns)
			request.Where = remaining3

			// None of the three is a column of the outer query, and the two flags are
			// read only from the top-level Binary map below. A filter on one of them
			// inside a mixed _or/_not, or a flag anywhere but the top level, is rejected
			// rather than dropped or turned into an AND (#43351).
			if err := rejectUnsplitColumns("llm_conversation_groupings_v2", remaining3, "message_created_at", "extract_event_ids_from_title", "event_status"); err != nil {
				return "", request, err
			}
			if err := rejectNestedFlagColumns("llm_conversation_groupings_v2", extractEventIdsWhere, "extract_event_ids_from_title"); err != nil {
				return "", request, err
			}
			if err := rejectNestedFlagColumns("llm_conversation_groupings_v2", eventStatusWhere, "event_status"); err != nil {
				return "", request, err
			}

			existsCondition := ""
			if hasFilters(messageCreatedAtWhere) {
				tempTableDef := TableDefinition{
					Columns: map[string]ColumnDefinition{
						"message_created_at": {
							Type: ColumnDefinitionTypeDatetime,
							Def:  "m.created_at",
						},
					},
					Type:   Normal,
					Def:    "llm_conversation_messages",
					Name:   "llm_conversation_messages",
					Source: database.Metastore,
				}
				whereStr, err := generateWhereClause(messageCreatedAtWhere, tempTableDef)
				if err != nil {
					return "", request, fmt.Errorf("failed to generate message_created_at where clause: %w", err)
				}
				existsCondition = fmt.Sprintf(" AND EXISTS (SELECT 1 FROM llm_conversation_messages m WHERE m.conversation_id = c.id AND (%s))", whereStr)
			}

			extractEventIdSQL := ""
			if clauses, ok := extractEventIdsWhere.Binary["extract_event_ids_from_title"]; ok {
				for op, val := range clauses {
					if op == "_eq" {
						if b, ok := val.(bool); ok && b {
							extractEventIdSQL = ` AND c.title ~ '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}'`
						}
					}
				}
			}

			eventStatusSQL := ""
			if clauses, ok := eventStatusWhere.Binary["event_status"]; ok {
				dialect := &postgresDialect{}
				for op, val := range clauses {
					if op == "_eq" {
						if s, ok := val.(string); ok && s != "" {
							quotedStatus := dialect.QuoteLiteral(s)
							eventStatusSQL = fmt.Sprintf(
								` AND EXISTS (SELECT 1 FROM events e WHERE e.id = ANY(ARRAY(SELECT (regexp_matches(c.title, '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}', 'g'))[1]::uuid)) AND e.status = %s AND e.tenant = c.tenant_id)`,
								quotedStatus,
							)
						}
					}
				}
			}

			def := fmt.Sprintf(`(
				SELECT
					c.id::text as id,
					c.tenant_id::text as tenant_id,
					c.account_id::text as account_id,
					c.source,
					c.status,
					c.created_at,
					c.updated_at,
					c.title
				FROM llm_conversations c
				WHERE 1=1%s%s%s
			) as llm_conversation_groupings_v2`, existsCondition, extractEventIdSQL, eventStatusSQL)

			return def, request, nil
		},
		Columns: map[string]ColumnDefinition{
			"id": {
				Type: ColumnDefinitionTypeString,
				Def:  "id",
			},
			"tenant_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "tenant_id",
			},
			"account_id": {
				Type: ColumnDefinitionTypeString,
				Def:  "account_id",
			},
			"source": {
				Type: ColumnDefinitionTypeString,
				Def:  "source",
			},
			"status": {
				Type: ColumnDefinitionTypeString,
				Def:  "status",
			},
			"created_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "created_at",
			},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
			"updated_at": {
				Type: ColumnDefinitionTypeDatetime,
				Def:  "updated_at",
			},
			"title": {
				Type: ColumnDefinitionTypeString,
				Def:  "title",
			},
		},
	},
	"knowledge_base_v2": {
		Type:          Normal,
		Source:        database.Metastore,
		Name:          "knowledge_base_v2",
		GlobalCatalog: true,
		Def:           "knowledge_base",
		Columns: map[string]ColumnDefinition{
			"id":          {Type: ColumnDefinitionTypeString, Def: "id"},
			"rule_name":   {Type: ColumnDefinitionTypeString, Def: "rule_name"},
			"description": {Type: ColumnDefinitionTypeString, Def: "description"},
			"impact":      {Type: ColumnDefinitionTypeString, Def: "impact"},
			"diagnosis":   {Type: ColumnDefinitionTypeString, Def: "diagnosis"},
			"mitigation":  {Type: ColumnDefinitionTypeString, Def: "mitigation"},
			"created_at":  {Type: ColumnDefinitionTypeDatetime, Def: "created_at"},
			"updated_at":  {Type: ColumnDefinitionTypeDatetime, Def: "updated_at"},
		},
	},
	"feature_flag_v2": {
		Type:                Normal,
		Source:              database.Metastore,
		Name:                "feature_flag_v2",
		Def:                 "feature_flag",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		// Feature flags are tenant settings — the standalone `featureflags` module
		// was folded into `tenants`. GetTenantFeatureFlags and GetAccountFeatureFlags
		// (app/src/lib/auth.tsx) are two GraphQL operation names over the SAME
		// `featureflags_list` action, which is `tenant_agnostic: true` in
		// actions.yaml — the gateway no longer checks this module for either one.
		// This PermissionModule is what actually still gates a specific-account
		// read: TenantWideOpenToAll below only opens the account_id IS NULL rows,
		// so a caller without tenants:Read asking for one account's flags still
		// gets Access Denied here, in the query engine, not at the gateway.
		PermissionModule: "tenants",
		// Tenant-wide feature flags (account_id IS NULL) must be readable by
		// account-scoped users; otherwise b-Cortex tabs show "not enabled for
		// your tenant" for Account Admin/Readonly roles (#34510).
		TenantWideReadable: true,
		// Every role has to read its own tenant's flags to render feature-gated
		// UI (hasFeatureAccess's GetTenantFeatureFlags, which asks only for
		// account_id IS NULL rows) — not an account-scoped read, so no grant
		// should be required for it either.
		TenantWideOpenToAll: true,
		Columns: map[string]ColumnDefinition{
			"id":                {Type: ColumnDefinitionTypeString, Def: "id"},
			"feature_id":        {Type: ColumnDefinitionTypeString, Def: "feature_id"},
			"feature_module_id": {Type: ColumnDefinitionTypeString, Def: "feature_module_id"},
			"status":            {Type: ColumnDefinitionTypeString, Def: "status"},
			"account_id":        {Type: ColumnDefinitionTypeString, Def: "account_id"},
			"tenant_id":         {Type: ColumnDefinitionTypeString, Def: "tenant_id"},
			"created_at":        {Type: ColumnDefinitionTypeDatetime, Def: "created_at"},
		},
	},
	"user_history_v2": {
		Type:                Normal,
		Source:              database.Metastore,
		Name:                "user_history_v2",
		PermissionModule:    "users",
		Def:                 "user_history",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":         {Type: ColumnDefinitionTypeString, Def: "id"},
			"user_id":    {Type: ColumnDefinitionTypeString, Def: "user_id"},
			"tenant_id":  {Type: ColumnDefinitionTypeString, Def: "tenant_id"},
			"account_id": {Type: ColumnDefinitionTypeString, Def: "account_id"},
			"module":     {Type: ColumnDefinitionTypeString, Def: "module"},
			"data":       {Type: ColumnDefinitionTypeString, Def: "data"},
			"meta":       {Type: ColumnDefinitionTypeJson, Def: "meta"},
			"duration":   {Type: ColumnDefinitionTypeFloat, Def: "duration"},
			"status":     {Type: ColumnDefinitionTypeString, Def: "status"},
			"created_at": {Type: ColumnDefinitionTypeDatetime, Def: "created_at"},
			"updated_at": {Type: ColumnDefinitionTypeDatetime, Def: "updated_at"},
		},
	},
	"tenant_v2": {
		Type:               Normal,
		Source:             database.Metastore,
		Name:               "tenant_v2",
		PermissionModule:   "tenants",
		Def:                "tenant",
		TenantIdColumnName: "id",
		Columns: map[string]ColumnDefinition{
			"id":         {Type: ColumnDefinitionTypeString, Def: "id"},
			"name":       {Type: ColumnDefinitionTypeString, Def: "name"},
			"type":       {Type: ColumnDefinitionTypeString, Def: "type"},
			"created_at": {Type: ColumnDefinitionTypeDatetime, Def: "created_at"},
			"updated_at": {Type: ColumnDefinitionTypeDatetime, Def: "updated_at"},
		},
	},
	// Joined to feature_category so the settings screen gets a readable group
	// label and a stable order without hard-coding either in the frontend.
	// feature.category is NOT NULL with an FK to feature_category, so the inner
	// join cannot drop a row.
	"feature_v2": {
		Type:          Derived,
		Source:        database.Metastore,
		Name:          "feature_v2",
		GlobalCatalog: true,
		Def: `(
			SELECT
				f.value as value,
				f.description as description,
				f.display_name as display_name,
				f.category as category,
				c.label as category_label,
				c.sort_order as category_sort_order,
				f.polarity as polarity,
				f.stored_value_inverted as stored_value_inverted
			FROM feature f
			INNER JOIN feature_category c ON c.id = f.category
		) as feature_v2`,
		Columns: map[string]ColumnDefinition{
			"value":                 {Type: ColumnDefinitionTypeString, Def: "value"},
			"description":           {Type: ColumnDefinitionTypeString, Def: "description"},
			"display_name":          {Type: ColumnDefinitionTypeString, Def: "display_name"},
			"category":              {Type: ColumnDefinitionTypeString, Def: "category"},
			"category_label":        {Type: ColumnDefinitionTypeString, Def: "category_label"},
			"category_sort_order":   {Type: ColumnDefinitionTypeInt, Def: "category_sort_order"},
			"polarity":              {Type: ColumnDefinitionTypeString, Def: "polarity"},
			"stored_value_inverted": {Type: ColumnDefinitionTypeBoolean, Def: "stored_value_inverted"},
		},
	},
	"tenant_by_user_v2": {
		Type:   Derived,
		Source: database.Metastore,
		Name:   "tenant_by_user_v2",
		Def: `(
			SELECT
				t.id::text as id,
				t.name as name,
				u.username as username
			FROM tenant t
			INNER JOIN tenant_users tu ON tu.tenant = t.id
			INNER JOIN users u ON u.id = tu."user"
		) as tenant_by_user_v2`,
		Columns: map[string]ColumnDefinition{
			"id":       {Type: ColumnDefinitionTypeString, Def: "id"},
			"name":     {Type: ColumnDefinitionTypeString, Def: "name"},
			"username": {Type: ColumnDefinitionTypeString, Def: "username"},
		},
	},
	"cloud_account_attrs_v2": {
		Type:                Derived,
		Source:              database.Metastore,
		Name:                "cloud_account_attrs_v2",
		PermissionModule:    "cloud",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "cloud_account_id",
		Def: `(
			SELECT
				caa.id::text as id,
				caa.name as name,
				caa.value as value,
				caa.cloud_account_id::text as cloud_account_id,
				caa.created_at,
				caa.updated_at,
				ca.tenant::text as tenant_id
			FROM cloud_account_attrs caa
			INNER JOIN cloud_accounts ca ON ca.id = caa.cloud_account_id
		) as cloud_account_attrs_v2`,
		Columns: map[string]ColumnDefinition{
			"id":               {Type: ColumnDefinitionTypeString, Def: "id"},
			"name":             {Type: ColumnDefinitionTypeString, Def: "name"},
			"value":            {Type: ColumnDefinitionTypeString, Def: "value"},
			"cloud_account_id": {Type: ColumnDefinitionTypeString, Def: "cloud_account_id"},
			"created_at":       {Type: ColumnDefinitionTypeDatetime, Def: "created_at"},
			"updated_at":       {Type: ColumnDefinitionTypeDatetime, Def: "updated_at"},
			"tenant_id":        {Type: ColumnDefinitionTypeString, Def: "tenant_id"},
		},
	},
	"usergroup_users_v2": {
		Type:               Derived,
		Source:             database.Metastore,
		Name:               "usergroup_users_v2",
		TenantIdColumnName: "tenant_id",
		PermissionModule:   "usergroups",
		Def: `(
			SELECT
				ugu.id::text as id,
				ugu."group"::text as group_id,
				u.id::text as user_id,
				u.display_name,
				u.username,
				u.status::text as status,
				ug.tenant::text as tenant_id,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'id', ur.id,
						'role', ur.role,
						'entity_type', ur.entity_type,
						'entity_id', ur.entity_id,
						'roleByRole', json_build_object('display_name', r.display_name)
					))
					FROM user_roles ur
					LEFT JOIN roles r ON r.value = ur.role
					WHERE ur.user_id = u.id
						AND ur.tenant_id = ug.tenant),
					'[]'::json
				) as user_roles,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'user_group', json_build_object('name', ug2.name, 'id', ug2.id)
					))
					FROM usergroup_users ugu2
					INNER JOIN user_groups ug2 ON ug2.id = ugu2."group"
					-- this group's tenant only: a member's groups in other
					-- tenants are not this tenant's to read (#43747)
					WHERE ugu2."user" = u.id
						AND ug2.tenant = ug.tenant),
					'[]'::json
				) as user_groups
			FROM usergroup_users ugu
			INNER JOIN users u ON u.id = ugu."user"
			INNER JOIN user_groups ug ON ug.id = ugu."group"
		) as usergroup_users_v2`,
		Columns: map[string]ColumnDefinition{
			"id":           {Type: ColumnDefinitionTypeString, Def: "id"},
			"group_id":     {Type: ColumnDefinitionTypeString, Def: "group_id"},
			"user_id":      {Type: ColumnDefinitionTypeString, Def: "user_id"},
			"display_name": {Type: ColumnDefinitionTypeString, Def: "display_name"},
			"username":     {Type: ColumnDefinitionTypeString, Def: "username"},
			"status":       {Type: ColumnDefinitionTypeString, Def: "status"},
			"tenant_id":    {Type: ColumnDefinitionTypeString, Def: "tenant_id"},
			"user_roles":   {Type: ColumnDefinitionTypeJson, Def: "user_roles"},
			"user_groups":  {Type: ColumnDefinitionTypeJson, Def: "user_groups"},
		},
	},
	"usergroup_users_grouping_v2": {
		Type:               Aggregate,
		Source:             database.Metastore,
		Name:               "usergroup_users_grouping_v2",
		TenantIdColumnName: "tenant_id",
		PermissionModule:   "usergroups",
		Def: `(
			SELECT
				ugu.id::text as id,
				ugu."group"::text as group_id,
				ug.tenant::text as tenant_id
			FROM usergroup_users ugu
			INNER JOIN user_groups ug ON ug.id = ugu."group"
		) as usergroup_users_grouping`,
		Columns: map[string]ColumnDefinition{
			"id":        {Type: ColumnDefinitionTypeString, Def: "id"},
			"group_id":  {Type: ColumnDefinitionTypeString, Def: "group_id"},
			"tenant_id": {Type: ColumnDefinitionTypeString, Def: "tenant_id"},
			"count": {
				Type:         ColumnDefinitionTypeInt,
				Def:          "count(*)",
				IsAggregated: true,
			},
		},
	},
	"user_auth_by_username_v2": {
		Type:   Derived,
		Source: database.Metastore,
		Name:   "user_auth_by_username_v2",
		Def: `(
			SELECT
				ua.id::text as auth_id,
				ua.credential as credential,
				ua.token_sha256 as token_sha256,
				ua.tenant_id::text as auth_tenant_id,
				ua.expires_at as expires_at,
				ua.kind::text as kind,
				to_jsonb(ua.scopes) as scopes,
				ua.status::text as auth_status,
				ua.provider::text as provider,
				ua."user"::text as user_id,
				u.id::text as id,
				u.display_name,
				u.username as username,
				u.status::text as user_status,
				u.kind as user_kind,
				u.created_at,
				u.updated_at,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'id', ur.id,
						'role', ur.role,
						'entity_type', ur.entity_type,
						'entity_id', ur.entity_id,
						'tenant_id', ur.tenant_id
					))
					FROM user_roles ur
					WHERE ur.user_id = u.id),
					'[]'::json
				) as user_roles,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'id', uattr.id,
						'name', uattr.name,
						'value', uattr.value
					))
					FROM user_attrs uattr
					WHERE uattr."user" = u.id),
					'[]'::json
				) as user_attrs,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'id', ua2.id,
						'avatar', ua2.avatar,
						'name', ua2.name,
						'status', ua2.status
					))
					FROM user_auths ua2
					WHERE ua2."user" = u.id),
					'[]'::json
				) as auth_accounts,
				COALESCE(
					(SELECT json_agg(json_build_object(
						'id', tu.tenant,
						'is_default', tu.is_default,
						'name', t.name
					))
					FROM tenant_users tu
					JOIN tenant t ON t.id = tu.tenant
					WHERE tu."user" = u.id),
					'[]'::json
				) as tenants
			FROM user_auths ua
			JOIN users u ON u.id = ua."user"
		) as user_auth_by_username_v2`,
		Columns: map[string]ColumnDefinition{
			"auth_id":        {Type: ColumnDefinitionTypeString, Def: "auth_id"},
			"credential":     {Type: ColumnDefinitionTypeString, Def: "credential"},
			"token_sha256":   {Type: ColumnDefinitionTypeString, Def: "token_sha256"},
			"auth_tenant_id": {Type: ColumnDefinitionTypeString, Def: "auth_tenant_id"},
			"expires_at":     {Type: ColumnDefinitionTypeDatetime, Def: "expires_at"},
			"kind":           {Type: ColumnDefinitionTypeString, Def: "kind"},
			"scopes":         {Type: ColumnDefinitionTypeJson, Def: "scopes"},
			"auth_status":    {Type: ColumnDefinitionTypeString, Def: "auth_status"},
			"provider":       {Type: ColumnDefinitionTypeString, Def: "provider"},
			"user_id":        {Type: ColumnDefinitionTypeString, Def: "user_id"},
			"id":             {Type: ColumnDefinitionTypeString, Def: "id"},
			"display_name":   {Type: ColumnDefinitionTypeString, Def: "display_name"},
			"username":       {Type: ColumnDefinitionTypeString, Def: "username"},
			"user_status":    {Type: ColumnDefinitionTypeString, Def: "user_status"},
			"user_kind":      {Type: ColumnDefinitionTypeString, Def: "user_kind"},
			"created_at":     {Type: ColumnDefinitionTypeDatetime, Def: "created_at"},
			"updated_at":     {Type: ColumnDefinitionTypeDatetime, Def: "updated_at"},
			"user_roles":     {Type: ColumnDefinitionTypeJson, Def: "user_roles"},
			"user_attrs":     {Type: ColumnDefinitionTypeJson, Def: "user_attrs"},
			"auth_accounts":  {Type: ColumnDefinitionTypeJson, Def: "auth_accounts"},
			"tenants":        {Type: ColumnDefinitionTypeJson, Def: "tenants"},
		},
	},
	"anomaly_type_v2": {
		Type:          Derived,
		Source:        getSource("anomaly_type_v2"),
		Name:          "anomaly_type_v2",
		GlobalCatalog: true,
		Def: `(
			SELECT
				value,
				comment
			FROM anomaly_type
		) as anomaly_type_v2`,
		Columns: map[string]ColumnDefinition{
			"value":   {Type: ColumnDefinitionTypeString, Def: "value"},
			"comment": {Type: ColumnDefinitionTypeString, Def: "comment"},
		},
	},
	"cloud_resource_metrics_v2": {
		Type:                Derived,
		Source:              getSource("cloud_resource_metrics_v2"),
		Name:                "cloud_resource_metrics_v2",
		PermissionModule:    "cloud",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "cloud_account_id",
		// cloud_account_id and tenant_id stay uuid: every caller filters on
		// both plus a time window, and a text cast hides them from the
		// (tenant_id, cloud_account_id, timestamp) index on a multi-GB table
		// (#39743). The select list still returns them as text.
		Def: `(
			SELECT
				crm.id::text as id,
				crm.metric,
				crm.value,
				crm.timestamp,
				crm.cloud_resource_id::text as cloud_resource_id,
				crm.cloud_account_id,
				crm.tenant_id,
				cr.name as resource_name,
				cr.resourse_id as resource_id,
				cr.service_name as service_name
			FROM cloud_resource_metrics crm
			LEFT JOIN cloud_resourses cr ON cr.id = crm.cloud_resource_id
		) as cloud_resource_metrics_v2`,
		Columns: map[string]ColumnDefinition{
			"id":                {Type: ColumnDefinitionTypeString, Def: "id"},
			"metric":            {Type: ColumnDefinitionTypeString, Def: "metric"},
			"value":             {Type: ColumnDefinitionTypeFloat, Def: "value"},
			"timestamp":         {Type: ColumnDefinitionTypeDatetime, Def: "timestamp"},
			"cloud_resource_id": {Type: ColumnDefinitionTypeString, Def: "cloud_resource_id"},
			"cloud_account_id":  {Type: ColumnDefinitionTypeString, Def: "cloud_account_id"},
			"tenant_id":         {Type: ColumnDefinitionTypeString, Def: "tenant_id"},
			"resource_name":     {Type: ColumnDefinitionTypeString, Def: "resource_name"},
			"resource_id":       {Type: ColumnDefinitionTypeString, Def: "resource_id"},
			"service_name":      {Type: ColumnDefinitionTypeString, Def: "service_name"},
		},
	},
}

// tableAliases maps a new (canonical) table-query action name to its legacy
// equivalent in table_metadata. Added as part of the action-naming
// normalization (see CLAUDE.md / PR #31267 follow-up). Both names resolve to
// the same TableDefinition so frontend callers can migrate at their own pace.
var tableAliases = map[string]string{
	"agents_list_health":                  "get_agent_health_v2",
	"accounts_list":                       "get_cloud_accounts_v2",
	"accounts_aggregate":                  "get_cloud_accounts_grouping_v2",
	"users_list_by_tenant":                "admin_get_users_by_tenant_v2",
	"recommendations_list":                "recommendations_v2",
	"ai_list_conversations":               "llm_conversation_list_v2",
	"ai_list_conversation_feedback":       "llm_conversation_feedback_v2",
	"users_list_history":                  "user_history_v2",
	"usergroups_list":                     "admin_get_user_groups_v2",
	"tickets_list":                        "tickets_v2",
	"autooptimize_list":                   "auto_pilot_v2",
	"autooptimize_aggregate":              "auto_pilot_groupings_v2",
	"autooptimize_list_tasks":             "auto_pilot_task_v2",
	"autooptimize_aggregate_tasks":        "auto_pilot_task_groupings_v2",
	"autooptimize_list_approvals":         "auto_pilot_approvals_v2",
	"autooptimize_aggregate_approvals":    "auto_pilot_approvals_groupings_v2",
	"autooptimize_list_approval_policies": "auto_pilot_approval_policy_v2",
	// Application table-query renames (Hasura-style _v2 dropped)
	"applications_list_profiles":            "application_profile_v2",
	"applications_list_groups":              "application_group_v2",
	"applications_aggregate_groups":         "application_group_groupings_v2",
	"applications_list_group_mappings":      "application_group_mapping_v2",
	"applications_aggregate_group_mappings": "application_group_mapping_groupings_v2",
	// llm_* → ai_* migration (table queries). ai_get_conversation_detail (non-polling)
	// was dead code in main and dropped — only the polling variant is still used.
	"ai_get_conversation_detail_polling": "llm_conversation_detail_polling_v2",
	"critiques_list":                     "llm_conversation_agent_critiques_v2",
	"ai_aggregate_conversations":         "llm_conversation_groupings_v2",
	"ai_list_functions":                  "llm_functions_v2",
	"ai_list_agent_installations":        "llm_agents_installation_v2",
	// Tier 1: singular + bare _v2 → plural+verb
	"insights_list":         "insight_v2",
	"features_list":         "feature_v2",
	"featureflags_list":     "feature_flag_v2",
	"anomalies_list":        "anomaly_v3",
	"anomalies_list_v2":     "anomaly_v2",
	"tenants_list":          "tenant_v2",
	"events_list":           "events_v2",
	"agents_list_playbooks": "agent_playbook_v2",
	// Tier 2: admin_get_*_v2 → <entity>_<verb>_*
	"integrations_list":                     "admin_get_integrations_v2",
	"integrations_aggregate":                "admin_get_integrations_grouping_v2",
	"integrations_list_webhook_events":      "event_incoming_webhooks_v2",
	"integrations_aggregate_webhook_events": "event_incoming_webhooks_grouping_v2",
	"notifications_list_rules":              "admin_get_notification_rules_v2",
	"notifications_aggregate_rules":         "admin_get_notification_rules_grouping_v2",
	"notifications_list_deliveries":         "notification_deliveries_v2",
	"notifications_aggregate_deliveries":    "notification_deliveries_grouping_v2",
	"usergroups_aggregate":                  "admin_get_user_groups_grouping_v2",
	"users_aggregate_by_tenant":             "admin_get_users_grouping_by_tenant_v2",
	"users_list_by_tenant_with_bees":        "admin_get_users_with_bees_by_tenant_v2",
	"users_aggregate_by_tenant_with_bees":   "admin_get_users_with_bees_grouping_by_tenant_v2",
	// Tier 3: user_*_v2 / usergroup_*_v2 → users_* / usergroups_*
	"users_get_details":                "user_details_v2",
	"users_get_by_provider_account":    "user_by_provider_account_v2",
	"users_get_auth_by_username":       "user_auth_by_username_v2",
	"users_list_account_ids_by_tenant": "user_account_ids_by_tenant_v2",
	"users_get_super_admin_role":       "user_super_admin_role_v2",
	"usergroups_list_users":            "usergroup_users_v2",
	"usergroups_aggregate_users":       "usergroup_users_grouping_v2",
	// Verb-named read over a credential-free per-account integrations view.
	"cloud_list_account_integrations": "cloud_account_integrations_v2",
}

// RegisterTable adds a table defined outside this package to the registry
// GetTableMetadata reads, so the engine, its RBAC and every check built on the
// registry treat it like any other table. Call it from an init(): the registry
// is read without a lock.
func RegisterTable(name string, def TableDefinition) {
	table_metadata[strings.ToLower(name)] = def
}

func GetTableMetadata(name string) (TableDefinition, bool) {
	lower := strings.ToLower(name)
	if canonical, ok := tableAliases[lower]; ok {
		lower = canonical
	}
	def, ok := table_metadata[lower]
	return def, ok
}

// accountScopableModulesCache is computed once — table_metadata never changes
// at runtime, so recomputing this on every query (ExecuteQuery calls
// AccountScopableModules on its own hot path) would be wasted work.
var accountScopableModulesCache = computeAccountScopableModules()

func computeAccountScopableModules() map[string]bool {
	out := make(map[string]bool)
	for _, def := range table_metadata {
		if def.PermissionModule != "" && def.AccountIdColumnName != "" {
			out[def.PermissionModule] = true
		}
	}
	return out
}

// AccountScopableModules returns the set of dynamic-RBAC modules that own at
// least one query-engine table carrying BOTH a PermissionModule and a per-account
// column (AccountIdColumnName). These are the only modules for which an
// account-scoped custom grant can be honored: the query engine's
// account-restriction block filters reads by AccountIdColumnName, so a module
// whose PermissionModule table has no account column (tenant-catalog tables like
// notifications) cannot be scoped to an account. Derived from table_metadata so
// the customrole write-path guard can never drift from the actual enforcement
// surface. See query/service.go's scoped-grant branch. The returned map is
// shared and must not be mutated by callers.
func AccountScopableModules() map[string]bool {
	return accountScopableModulesCache
}

func getColumnTypeFromClickhouseType(chType string) ColumnDefinitionType {
	switch strings.ToLower(chType) {
	case "string":
		return ColumnDefinitionTypeString
	case "int32", "int64", "uint32", "uint64":
		return ColumnDefinitionTypeInt
	case "float32", "float64":
		return ColumnDefinitionTypeFloat
	case "datetime":
		return ColumnDefinitionTypeDatetime
	case "array(string)":
		return ColumnDefinitionTypeList
	case "map(string, string)":
		return ColumnDefinitionTypeMap
	case "object('json')":
		return ColumnDefinitionTypeJson
	default:
		return ColumnDefinitionTypeString
	}
}

func init() {

	if config.Config.Env == "" {
		return
	}

	// temp, so that we dont have to connect to warehouse on startup
	if len(table_metadata) > 0 {
		return
	}

	// load tables from DB and initialize tableMeta
	warehouse, err := database.GetDatabaseManager(database.Warehouse)
	if err != nil {
		slog.Error("unable to load warehouse connector", "error", err)
		return
	}

	for k, v := range table_metadata {
		if v.Type == Aggregate || v.Type == Derived {
			continue
		}
		// Scoped to its own function so the deferred close runs at the end of THIS
		// iteration. Deferring directly in the loop body stacks every cursor until
		// init() returns, and the MapScan `break` below leaves the cursor undrained
		// — so database/sql does not auto-close it either, pinning one warehouse
		// connection per scan-error table for the rest of init().
		func() {
			tableDef := v

			rows, err := warehouse.Db.Queryx("select name, type from system.columns where table = ? and database = ? ", v.Def, config.Config.ClickhouseDatabase)
			if err != nil {
				slog.Error("unable to query warehouse connector", "error", err, "table", k)
				return
			}
			defer func() {
				if err := rows.Close(); err != nil {
					slog.Error("query: unable to close rows", "error", err, "table", k)
				}
			}()

			columnDefs := tableDef.Columns
			for rows.Next() {
				var row = make(map[string]any)
				err = rows.MapScan(row)
				if err != nil {
					slog.Error("unable to scan rows", "error", err, "table", k)
					break
				}
				columnName := row["name"].(string)
				columnType := getColumnTypeFromClickhouseType(row["type"].(string))
				if _, ok := columnDefs[columnName]; !ok {
					columnDefs[columnName] = ColumnDefinition{
						IsAggregated: false,
						Type:         ColumnDefinitionType(columnType),
						Def:          columnName,
					}
				}
			}
			slog.Info("updating table definition", "table", k, "columns", columnDefs)
			tableDef.Columns = columnDefs
			table_metadata[k] = tableDef
		}()
	}
}

// podContainerStatusExpr renders the pod status a human recognises -- the one
// kubectl prints in its STATUS column -- from the container statuses the agent
// ships in meta.status_info.
//
// It is now the FALLBACK, not the source: the collector writes the same value to
// k8s_pods.container_status, which is what filters and counts read (a jsonb read
// in a WHERE or GROUP BY runs for every row scanned, and is minutes over one
// account's history). This expression stays for the pods table, where it runs for
// the page on screen and covers rows last written before that collector shipped.
//
// It exists because k8s_pods.status holds the pod PHASE, and the phase cannot
// express "running but broken": a pod in CrashLoopBackOff has phase Running and
// one in ImagePullBackOff has phase Pending. Measured on a dev cluster, 402
// active pods carried just two distinct phases, so the phase alone tells a
// reader nothing about health.
//
// Init containers take precedence over app containers, matching kubectl: while
// an init container is stuck the app containers have not started, and their
// generic "PodInitializing" would mask the real reason. Within each group a
// waiting reason wins over a terminated one, since waiting is the current state
// and terminated is the last one. That is what the ORDER BY spells out: grp
// (init before app), then waiting before terminated, then position in the array.
// NULL when nothing is waiting or terminated -- i.e. a healthy pod -- so callers
// fall back to the phase.
//
// One pass, and meta is read once. The obvious shape -- a COALESCE of four
// scalar subqueries, one per (group, state) combination -- is what this was
// until the Summary counts started using it, and each of those four subqueries
// detoasts meta again. Measured on dev, that cost 3.2s over the 1810 pods the
// Summary has to classify and 9.9s over a single 87k-pod account; folding it
// into one subquery over a UNION ALL of both arrays took the same work to 277ms.
// The two forms were verified to agree on all 94,591 active pods on dev.
//
// A container that exited 0 is not a problem and is skipped in BOTH groups. A
// long-running pod alongside a completed sidecar or helper would otherwise read
// "Completed" while its main container is happily running. The consequence is
// that a finished Job pod reports its phase, "Succeeded", where kubectl says
// "Completed" -- the same fact in the vocabulary the rest of this table uses.
//
// exitCode is compared as text rather than cast to int. Every value Go writes
// here comes from an int32 field so it is always numeric, but meta is free-form
// jsonb and a cast raises on anything else, which would fail the whole query
// rather than one row. This is the same reasoning as the jsonb_typeof guards.
//
// jsonb_typeof guards every array: status_info is null for pods last reported by
// an agent that predates it being sent, and jsonb_array_elements errors on a
// non-array rather than returning no rows.
//
// WITH ORDINALITY + ORDER BY ord makes the pick deterministic. jsonb_array_elements
// emits in array order in practice, but nothing guarantees it, and a pod whose
// containers are broken in two different ways (one CrashLoopBackOff, one
// ImagePullBackOff) would otherwise report whichever the executor happened to
// return first, and could report a different one on the next refresh. Ordering by
// position means it always reports the first such container, matching the order the
// pod spec lists them in.
//
// metaColumn is the meta column to read, qualified when the caller's FROM has an
// alias (the cluster-summary subquery says ksp.meta).
func podContainerStatusExpr(metaColumn string) string {
	return `(SELECT cs.reason
	   FROM (SELECT ` + metaColumn + `->'status_info' AS si) src
	   CROSS JOIN LATERAL (
	     SELECT COALESCE(c.value->'state'->'waiting'->>'reason',
	                     c.value->'state'->'terminated'->>'reason') AS reason
	       FROM (
	         SELECT value, ord, 0 AS grp
	           FROM jsonb_array_elements(CASE WHEN jsonb_typeof(src.si->'initContainerStatuses') = 'array'
	                                          THEN src.si->'initContainerStatuses' ELSE '[]'::jsonb END)
	                WITH ORDINALITY AS t(value, ord)
	         UNION ALL
	         SELECT value, ord, 1 AS grp
	           FROM jsonb_array_elements(CASE WHEN jsonb_typeof(src.si->'containerStatuses') = 'array'
	                                          THEN src.si->'containerStatuses' ELSE '[]'::jsonb END)
	                WITH ORDINALITY AS t(value, ord)
	       ) c
	      WHERE c.value->'state'->'waiting'->>'reason' IS NOT NULL
	         OR (c.value->'state'->'terminated'->>'reason' IS NOT NULL
	             AND COALESCE(c.value->'state'->'terminated'->>'exitCode', '') <> '0')
	      ORDER BY c.grp, (c.value->'state'->'waiting'->>'reason') IS NULL, c.ord
	      LIMIT 1
	   ) cs)`
}

// llmConversationListColumns are llm_conversation_list_v2's columns. They live
// outside table_metadata so the table's DefGenerator can build its message
// search wrapper against them (a map entry cannot refer to its own map).
var llmConversationListColumns = map[string]ColumnDefinition{
	"id": {
		Type: ColumnDefinitionTypeString,
		Def:  "id",
	},
	"updated_at": {
		Type: ColumnDefinitionTypeDatetime,
		Def:  "updated_at",
	},
	"status": {
		Type: ColumnDefinitionTypeString,
		Def:  "status",
	},
	"user_id": {
		Type: ColumnDefinitionTypeString,
		Def:  "user_id",
	},
	"session_id": {
		Type: ColumnDefinitionTypeString,
		Def:  "session_id",
	},
	"created_at": {
		Type: ColumnDefinitionTypeDatetime,
		Def:  "created_at",
	},
	"source": {
		Type: ColumnDefinitionTypeString,
		Def:  "source",
	},
	"title": {
		Type: ColumnDefinitionTypeString,
		Def:  "title",
	},
	"account_id": {
		Type: ColumnDefinitionTypeString,
		Def:  "account_id",
	},
	"tenant_id": {
		Type: ColumnDefinitionTypeString,
		Def:  "tenant_id",
	},
	"user_display_name": {
		Type: ColumnDefinitionTypeString,
		Def:  "user_display_name",
	},
	"user_username": {
		Type: ColumnDefinitionTypeString,
		Def:  "user_username",
	},
	"for_status": {
		Type: ColumnDefinitionTypeJson,
		Def:  "for_status",
	},
	"is_saved": {
		Type: ColumnDefinitionTypeBoolean,
		Def:  "is_saved",
	},
	"total_count": {
		Type:         ColumnDefinitionTypeInt,
		Def:          "COUNT(*) OVER()",
		IsAggregated: true,
	},
}

// messageSearchMatchPrefix names the wrapper columns that carry each rewritten
// message_search filter.
const messageSearchMatchPrefix = "message_search_match_"

// conversationMessageSearchExpr is what message_search matches: the first 1000
// characters of each message. It must stay byte-identical to the expression of
// idx_llm_conv_messages_message_trgm (migration V1102), or the planner cannot
// use that index and every search reads all message text again — 140s+ on dev,
// where machine-written investigation prompts hold ~10 GB of it (#43351). What
// people type averages ~600 characters, so the prefix covers it.
const conversationMessageSearchExpr = "left(ms.message, 1000)"

// conversationListMessageSearchWhere renders llm_conversation_list_v2's filter
// tree for the wrapper query (alias lc) that sits over the conversation rows.
// Each message_search filter becomes, in the same place in the tree, a test that
// one of the conversation's messages matches, so `_or: [{message_search},
// {title}]` keeps its OR and `_not: {message_search}` means no message matches.
// The test is an uncorrelated IN rather than a per-row EXISTS: the subquery runs
// once off the trigram index and the outer rows probe its hashed result.
func conversationListMessageSearchWhere(where QueryWhereClause) (string, error) {
	messageDef := TableDefinition{
		Columns: map[string]ColumnDefinition{
			"message_search": {Type: ColumnDefinitionTypeString, Def: conversationMessageSearchExpr},
		},
		Type:   Normal,
		Name:   "llm_conversation_messages",
		Source: database.Metastore,
	}
	wrapperDef := TableDefinition{
		Columns: make(map[string]ColumnDefinition, len(llmConversationListColumns)),
		Type:    Normal,
		Name:    "llm_conversation_list_v2",
		Source:  database.Metastore,
	}
	for name, col := range llmConversationListColumns {
		wrapperDef.Columns[name] = col
	}

	var rewrite func(w QueryWhereClause) (QueryWhereClause, error)
	rewrite = func(w QueryWhereClause) (QueryWhereClause, error) {
		out := QueryWhereClause{Binary: make(BinaryWhereClause, len(w.Binary))}
		for col, clauses := range w.Binary {
			if strings.HasPrefix(col, messageSearchMatchPrefix) {
				return out, fmt.Errorf("column %s defined in where clause not found in table llm_conversation_list_v2", col)
			}
			if col != "message_search" {
				out.Binary[col] = clauses
				continue
			}
			matchSQL, err := generateWhereClause(QueryWhereClause{Binary: BinaryWhereClause{col: clauses}}, messageDef)
			if err != nil {
				return out, fmt.Errorf("failed to generate message search where clause: %w", err)
			}
			// Numbered in tree order, so the SQL is the same on every call.
			// Requests cannot name these (rejected above), so a request key can
			// never stand in for, or collide with, a generated EXISTS.
			name := fmt.Sprintf("%s%d", messageSearchMatchPrefix, len(wrapperDef.Columns)-len(llmConversationListColumns))
			wrapperDef.Columns[name] = ColumnDefinition{
				Type: ColumnDefinitionTypeBoolean,
				// IS NOT NULL keeps a `_not` correct: one NULL in the list
				// would make NOT IN unknown for every row.
				Def: "lc.id::uuid IN (SELECT ms.conversation_id FROM llm_conversation_messages ms WHERE ms.conversation_id IS NOT NULL AND (" + matchSQL + "))",
			}
			out.Binary[name] = map[BinaryWhereClauseType]any{Eq: true}
		}
		for _, c := range w.And {
			r, err := rewrite(c)
			if err != nil {
				return out, err
			}
			out.And = append(out.And, r)
		}
		for _, c := range w.Or {
			r, err := rewrite(c)
			if err != nil {
				return out, err
			}
			out.Or = append(out.Or, r)
		}
		if w.Not != nil {
			r, err := rewrite(*w.Not)
			if err != nil {
				return out, err
			}
			out.Not = &r
		}
		return out, nil
	}

	rewritten, err := rewrite(where)
	if err != nil {
		return "", err
	}
	return generateWhereClause(rewritten, wrapperDef)
}
