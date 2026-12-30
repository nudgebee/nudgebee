package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"nudgebee/services/event"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
)

const (
	eventsGrantEventID = "44444444-4444-4444-4444-444444444444"
	eventsGrantRuleID  = "55555555-5555-5555-5555-555555555555"
	eventsGrantNodeID  = "66666666-6666-6666-6666-666666666666"
	eventsGrantScanID  = "77777777-7777-7777-7777-777777777777"
	eventsGrantDashID  = "88888888-8888-8888-8888-888888888888"
)

func triageCase(a *ActionRequest, c *gin.Context) { handleTriageAction(a, c, nil, nil, slog.Default()) }
func eventCase(a *ActionRequest, c *gin.Context)  { handleEventAction(a, c, nil, nil, slog.Default()) }
func eventRuleCase(a *ActionRequest, c *gin.Context) {
	handleEventRuleAction(a, c, nil, nil, slog.Default())
}
func dashboardCase(a *ActionRequest, c *gin.Context) {
	handleDashboardAction(a, c, nil, nil, slog.Default())
}
func kgCase(a *ActionRequest, c *gin.Context) {
	handleKnowledgeGraphAction(a, c, nil, nil, slog.Default())
}
func recommendationCase(a *ActionRequest, c *gin.Context) {
	handleRecommendationAction(a, c, nil, nil, slog.Default())
}

// serveExportRequest posts the action to /v1/export/recommendations as the
// gateway does, with the caller's identity headers.
func serveExportRequest(a *ActionRequest, c *gin.Context) {
	router := gin.New()
	handleExportApis(router, nil, nil, slog.Default())
	raw, _ := json.Marshal(map[string]any{"action": map[string]any{"name": a.Action.Name}, "input": a.Input})
	req := httptest.NewRequest(http.MethodPost, "/v1/export/recommendations", bytes.NewReader(raw))
	req.Header = c.Request.Header.Clone()
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(c.Writer, req)
}

// eventOnGrantAccount answers the event load with an event of miscGrantAccount.
func eventOnGrantAccount(_ *testing.T, mock sqlmock.Sqlmock) {
	mock.ExpectQuery(triageEventLoadSQL).WillReturnRows(sqlmock.NewRows([]string{"id", "tenant", "cloud_account_id", "fingerprint"}).
		AddRow(eventsGrantEventID, nil, miscGrantAccount, "fp-1"))
}

// tuningSuggestionOnGrantAccount answers the suggestion load with a row of
// miscGrantAccount; an admitted caller then fails on the unmocked claim, not on access.
func tuningSuggestionOnGrantAccount(_ *testing.T, mock sqlmock.Sqlmock) {
	mock.ExpectQuery("FROM alert_tuning_suggestions").WillReturnRows(sqlmock.NewRows(
		[]string{"id", "tenant_id", "account_id", "kind", "status", "proposal"}).
		AddRow(eventsGrantRuleID, "tenant-misc", miscGrantAccount, "mute", "suggested", []byte(`{}`)))
}

// fullEventOnGrantAccount is eventOnGrantAccount with every field UpdateEvent
// copies into the re-saved row.
func fullEventOnGrantAccount(_ *testing.T, mock sqlmock.Sqlmock) {
	mock.ExpectQuery(triageEventLoadSQL).WillReturnRows(sqlmock.NewRows([]string{
		"id", "tenant", "cloud_account_id", "fingerprint", "urgency", "finding_id", "title", "description", "source",
		"aggregation_key", "priority", "service_key", "status", "finding_type", "cluster", "evidences",
	}).AddRow(eventsGrantEventID, "tenant-misc", miscGrantAccount, "fp-1", "high", "f", "t", "d", "s",
		"a", "HIGH", "k", "FIRING", "issue", "c", []byte("[]")))
}

// manualNodeOnGrantAccount answers the declaration load with a node of miscGrantAccount.
func manualNodeOnGrantAccount(_ *testing.T, mock sqlmock.Sqlmock) {
	mock.ExpectQuery("FROM kg_manual_nodes").WillReturnRows(sqlmock.NewRows([]string{
		"id", "tenant_id", "cloud_account_id", "cloud_provider", "node_type", "specific_type", "name",
		"region", "namespace", "network_node_id", "description", "properties", "labels",
		"kg_node_id", "unique_key", "base_properties", "status", "duplicate_node_id", "declared_by_user_id",
		"created_at", "updated_at",
	}).AddRow(int64(7), "tenant-misc", miscGrantAccount, "AWS", "MessageQueue", "SQSQueue", "orders",
		"", "", "", "", nil, nil, eventsGrantNodeID, "k", nil, "possible_duplicate", "dddddddd-0000-0000-0000-000000000000", "",
		time.Now(), time.Now()))
}

// graphNodeOnGrantAccount answers the node-role write's lock with a workload of
// miscGrantAccount. The same-as walk before it is not mocked and falls back to
// the node alone.
func graphNodeOnGrantAccount(_ *testing.T, mock sqlmock.Sqlmock) {
	mock.ExpectBegin()
	mock.ExpectQuery("FROM knowledge_graph_node").WillReturnRows(sqlmock.NewRows([]string{
		"id", "unique_key", "node_type", "cloud_account_id", "properties", "query_attributes",
	}).AddRow(eventsGrantNodeID, "k", "Workload", miscGrantAccount, []byte("{}"), []byte("{}")))
}

// emptyList reports a 200 whose body (or the named field of it) is an empty list:
// a read that leaves out what the caller may not see.
func emptyList(field string) func(*httptest.ResponseRecorder) bool {
	return func(rec *httptest.ResponseRecorder) bool {
		if rec.Code != http.StatusOK {
			return true
		}
		var list []any
		if field == "" {
			_ = json.Unmarshal(rec.Body.Bytes(), &list)
		} else {
			var body map[string][]any
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			list = body[field]
		}
		return len(list) == 0
	}
}

// refusedWith reports a 403, or a 400 carrying one of messages: RespondError
// answers a typed 403 or 404 with a 400 that keeps its message.
func refusedWith(messages ...string) func(*httptest.ResponseRecorder) bool {
	return func(rec *httptest.ResponseRecorder) bool {
		if rec.Code == http.StatusForbidden {
			return true
		}
		for _, m := range messages {
			if rec.Code == http.StatusBadRequest && bytes.Contains(rec.Body.Bytes(), []byte(m)) {
				return true
			}
		}
		return false
	}
}

// #43860: actions of the event, triage, eventrule, alertmanager, knowledge-graph,
// dashboard, recommendation, security, workload and ai handlers whose handler
// checks every account it touches, so actions.yaml flags them account_enforced.
// Each runs as every miscGrantCallers caller.
var eventsBoundGrantCases = []miscGrantCase{
	{
		action:  "ai_get_conversation_v3",
		key:     "ai_conversations:Read",
		handler: func(a *ActionRequest, c *gin.Context) { handleAiFeedbackAction(a, c, nil, nil, slog.Default()) },
		input:   map[string]any{"account_id": miscGrantAccount, "conversation_id": "conv"},
		readers: true,
	},
	// Alert rules. Let through, a create or update without a name stops before
	// any provider; a disable or change of an unknown rule finds nothing.
	{
		action:  "alertmanager_create_rule",
		key:     "alertmanager:Write",
		handler: eventRuleCase,
		input:   map[string]any{"accountId": miscGrantAccount, "alert_type": "log"},
	},
	{
		action:  "alertmanager_update_rule",
		key:     "alertmanager:Write",
		handler: eventRuleCase,
		input:   map[string]any{"accountId": miscGrantAccount},
	},
	{
		action:  "alertmanager_disable_rule",
		key:     "alertmanager:Execute",
		handler: eventRuleCase,
		input:   map[string]any{"accountId": miscGrantAccount, "id": "not-a-rule"},
	},
	{
		// A non-Prometheus source runs no probe: past the check it reads the catalog.
		action:  "alertmanager_list_actions",
		key:     "alertmanager:Read",
		handler: eventRuleCase,
		input:   map[string]any{"cloud_account_id": miscGrantAccount, "source": "datadog"},
		readers: true,
	},
	{
		action:  "eventrules_apply_rule_change",
		key:     "eventrules:Execute",
		handler: eventRuleCase,
		input:   map[string]any{"account_id": miscGrantAccount, "rule_id": "not-a-rule"},
	},
	{
		// A rule of an account the caller may not read is left out.
		action:  "eventrules_get_capabilities",
		key:     "eventrules:Read",
		handler: eventRuleCase,
		input:   map[string]any{"rule_ids": []any{eventsGrantRuleID}},
		readers: true,
		setup: func(_ *testing.T, mock sqlmock.Sqlmock) {
			mock.ExpectQuery(regexp.QuoteMeta(`FROM event_rules WHERE tenant_id = $1 AND id = ANY($2::uuid[])`)).
				WillReturnRows(sqlmock.NewRows([]string{"id", "account_id", "alert", "source"}).
					AddRow(eventsGrantRuleID, miscGrantAccount, "HighCPU", "AWS_CloudWatch_Alarm"))
			mock.ExpectQuery(regexp.QuoteMeta(`FROM event_triage_rules`)).WillReturnRows(sqlmock.NewRows([]string{"id"}))
		},
		refused: emptyList("capabilities"),
	},
	{
		action:  "eventrules_get_event_alert_controls",
		key:     "eventrules:Read",
		handler: eventRuleCase,
		input:   map[string]any{"account_id": miscGrantAccount, "event_id": eventsGrantEventID},
		readers: true,
	},
	{
		action:  "eventrules_sync_provider_rules",
		key:     "eventrules:Execute",
		handler: eventRuleCase,
		input:   map[string]any{"account_id": miscGrantAccount, "sources": []any{"datadog"}},
	},
	{
		action:  "eventrules_update_event_mute",
		key:     "eventrules:Write",
		handler: eventRuleCase,
		input:   map[string]any{"account_id": miscGrantAccount, "event_id": eventsGrantEventID},
	},
	{
		action:  "eventrules_update_mute",
		key:     "eventrules:Write",
		handler: eventRuleCase,
		input:   map[string]any{"account_id": miscGrantAccount, "rule_id": "not-a-rule"},
	},
	// Dashboards
	{
		action:  "dashboards_list_contextual",
		key:     "dashboards:Read",
		handler: dashboardCase,
		input:   map[string]any{"account_id": miscGrantAccount, "scope_type": "workload"},
		readers: true,
	},
	{
		action:  "dashboards_list_integrations",
		key:     "dashboards:Read",
		handler: dashboardCase,
		input:   map[string]any{"account_id": miscGrantAccount, "datasource": "redis"},
		readers: true,
	},
	// Events
	{
		action:  "event_get_filter_values",
		key:     "events:Read",
		handler: eventCase,
		input:   map[string]any{"account_id": miscGrantAccount, "filter_types": []any{"source"}},
		readers: true,
		// Refused with a 400 naming the account.
		refused: func(rec *httptest.ResponseRecorder) bool {
			return rec.Code == http.StatusBadRequest && bytes.Contains(rec.Body.Bytes(), []byte("access denied to account"))
		},
	},
	{
		// A status change on an account the caller may not read is left out.
		action:  "event_get_status_change",
		key:     "events:Read",
		handler: eventCase,
		input:   map[string]any{"event_ids": []any{eventsGrantEventID}},
		readers: true,
		setup: func(_ *testing.T, mock sqlmock.Sqlmock) {
			closed, _ := json.Marshal(string(event.EventStatusClosed))
			mock.ExpectQuery("FROM event_history eh").WillReturnRows(sqlmock.NewRows([]string{
				"event_id", "cloud_account_id", "changed_by", "new_value", "change_reason", "changed_at", "metadata", "changed_by_name",
			}).AddRow(eventsGrantEventID, miscGrantAccount, "user-1", closed, "manual_close", time.Now(), []byte("{}"), "User"))
		},
		refused: emptyList(""),
	},
	{
		action:  "event_update",
		key:     "events:Write",
		handler: eventCase,
		input:   map[string]any{"request": map[string]any{"event_id": eventsGrantEventID, "urgency": "high"}},
		setup:   fullEventOnGrantAccount,
		refused: refusedWith("access denied for account"),
	},
	{
		action:  "event_update_status",
		key:     "events:Write",
		handler: eventCase,
		input:   map[string]any{"event_id": eventsGrantEventID, "status": string(event.EventStatusClosed), "reason_code": "false_alarm"},
		setup:   eventOnGrantAccount,
		refused: refusedWith("access denied for account"),
	},
	{
		action:  "events_check_rollback",
		key:     "events:Write",
		handler: eventCase,
		input:   map[string]any{"account_id": miscGrantAccount, "event_id": eventsGrantEventID},
		refused: refusedWith("account access not found"),
	},
	{
		action:  "events_update_resolution",
		key:     "events:Write",
		handler: eventCase,
		input:   map[string]any{"account_id": miscGrantAccount, "event_id": eventsGrantEventID, "data": map[string]any{}},
		refused: refusedWith("account access not found"),
	},
	// Triage
	{
		action:  "event_apply_threshold_suggestion",
		key:     "events:Execute",
		handler: triageCase,
		input:   map[string]any{"alert_rule_key": "k", "cloud_account_id": miscGrantAccount, "method": "direct"},
	},
	{
		action:  "event_revert_threshold_suggestion",
		key:     "events:Execute",
		handler: triageCase,
		input:   map[string]any{"alert_rule_key": "k", "cloud_account_id": miscGrantAccount},
	},
	{
		action:  "event_get_threshold_apply_options",
		key:     "events:Read",
		handler: triageCase,
		input:   map[string]any{"alert_rule_key": "k", "cloud_account_id": miscGrantAccount},
		readers: true,
	},
	{
		action:  "event_get_threshold_suggestion",
		key:     "events:Read",
		handler: triageCase,
		input:   map[string]any{"event_id": eventsGrantEventID},
		readers: true,
		setup:   eventOnGrantAccount,
	},
	{
		action:  "event_list_threshold_suggestions",
		key:     "events:Read",
		handler: triageCase,
		input:   map[string]any{"cloud_account_id": miscGrantAccount},
		readers: true,
	},
	// Tuning suggestions (#44030): checked against the loaded suggestion's account.
	{
		action:  "events_apply_tuning_suggestion",
		key:     "events:Execute",
		handler: triageCase,
		input:   map[string]any{"id": eventsGrantRuleID},
		setup:   tuningSuggestionOnGrantAccount,
	},
	{
		action:  "event_create_triage_rule",
		key:     "events:Write",
		handler: triageCase,
		input:   map[string]any{"cloud_account_id": miscGrantAccount, "rule_type": "suppression", "action": "suppress", "name": "r"},
	},
	{
		action:  "event_update_triage_rule",
		key:     "events:Write",
		handler: triageCase,
		input: map[string]any{"cloud_account_id": miscGrantAccount, "rule_id": eventsGrantRuleID,
			"rule_type": "suppression", "action": "suppress", "name": "r"},
	},
	{
		action:  "event_delete_triage_rule",
		key:     "events:Write",
		handler: triageCase,
		input:   map[string]any{"cloud_account_id": miscGrantAccount, "rule_id": eventsGrantRuleID},
	},
	{
		action:  "event_get_triage_rules",
		key:     "events:Read",
		handler: triageCase,
		input:   map[string]any{"cloud_account_id": miscGrantAccount},
		readers: true,
	},
	{
		action:  "event_get_triage_rule_events",
		key:     "events:Read",
		handler: triageCase,
		input:   map[string]any{"rule_id": eventsGrantRuleID, "account_id": miscGrantAccount},
		readers: true,
	},
	{
		action:  "event_list_triage_sources",
		key:     "events:Read",
		handler: triageCase,
		input:   map[string]any{"cloud_account_id": miscGrantAccount},
		readers: true,
	},
	{
		action:  "events_dryrun_triage_rule",
		key:     "events:Execute",
		handler: triageCase,
		input:   map[string]any{"cloud_account_id": miscGrantAccount, "rule_type": "suppression", "action": "suppress"},
		readers: true,
	},
	{
		action:  "events_update_rule_override",
		key:     "events:Write",
		handler: triageCase,
		input:   map[string]any{"cloud_account_id": miscGrantAccount, "system_rule_id": "s", "disabled": true},
	},
	{
		action:  "event_get_duplicates",
		key:     "events:Read",
		handler: triageCase,
		input:   map[string]any{"event_id": eventsGrantEventID},
		readers: true,
		setup:   eventOnGrantAccount,
	},
	{
		action:  "event_get_duplicate_suggestions",
		key:     "events:Read",
		handler: triageCase,
		input:   map[string]any{"event_id": eventsGrantEventID},
		readers: true,
		setup:   eventOnGrantAccount,
	},
	{
		action:  "event_get_timeline",
		key:     "events:Read",
		handler: triageCase,
		input:   map[string]any{"event_id": eventsGrantEventID},
		readers: true,
		setup:   eventOnGrantAccount,
	},
	{
		action:  "event_get_recurrence_info",
		key:     "events:Read",
		handler: triageCase,
		input:   map[string]any{"event_id": eventsGrantEventID},
		readers: true,
		setup:   eventOnGrantAccount,
	},
	{
		action:  "events_dryrun_classification",
		key:     "events:Execute",
		handler: triageCase,
		input:   map[string]any{"event_id": eventsGrantEventID, "classification": "false_positive"},
		readers: true,
		setup:   eventOnGrantAccount,
	},
	{
		action:  "events_update_classification",
		key:     "events:Write",
		handler: triageCase,
		input:   map[string]any{"event_id": eventsGrantEventID, "classification": "false_positive", "reason_code": "noise"},
		setup:   eventOnGrantAccount,
	},
	{
		action:  "event_update_nb_status",
		key:     "events:Write",
		handler: triageCase,
		input:   map[string]any{"event_id": eventsGrantEventID, "nb_status": "acknowledged"},
		setup:   eventOnGrantAccount,
	},
	{
		action:  "events_apply_remediation_resolve",
		key:     "events:Execute",
		handler: triageCase,
		input:   map[string]any{"account_id": miscGrantAccount, "event_id": eventsGrantEventID, "run_id": "run-1"},
	},
	{
		action:  "incidents_list",
		key:     "incidents:Read",
		handler: triageCase,
		input:   map[string]any{"cloud_account_ids": []any{miscGrantAccount}},
		readers: true,
	},
	{
		action:  "workload_list_criticality",
		key:     "workload:Read",
		handler: triageCase,
		input:   map[string]any{"cloud_account_id": miscGrantAccount},
		readers: true,
	},
	{
		action:  "workload_upsert_criticality",
		key:     "workload:Write",
		handler: triageCase,
		input:   map[string]any{"cloud_account_id": miscGrantAccount, "cloud_resource_id": "r", "criticality": "tier1"},
	},
	{
		action:  "workload_delete_criticality",
		key:     "workload:Write",
		handler: triageCase,
		input:   map[string]any{"cloud_account_id": miscGrantAccount, "cloud_resource_id": "r"},
	},
	// Recommendations and security scans
	{
		action:  "recommendation_export",
		key:     "recommendations:Execute",
		handler: serveExportRequest,
		input:   map[string]any{"account_id": miscGrantAccount, "category": "Configuration", "format": "csv"},
		readers: true,
	},
	{
		action:  "recommendation_job_create",
		key:     "recommendations:Write",
		handler: recommendationCase,
		input:   map[string]any{"account_id": miscGrantAccount, "job_name": "cis"},
		refused: refusedWith("account access not found"),
	},
	{
		action:  "recommendation_resolution_retry",
		key:     "recommendations:Execute",
		handler: recommendationCase,
		input:   map[string]any{"account_id": miscGrantAccount, "resolution_id": "res-1"},
	},
	{
		action:  "recommendations_apply",
		key:     "recommendations:Execute",
		handler: recommendationCase,
		input:   map[string]any{"account_id": miscGrantAccount, "recommendation_id": "rec-1", "data": map[string]any{}},
		refused: refusedWith("account access not found"),
	},
	{
		action:  "recommendations_create_ticket_resolution",
		key:     "recommendations:Write",
		handler: recommendationCase,
		input:   map[string]any{"account_id": miscGrantAccount, "recommendation_id": "rec-1", "ticket_id": "t1"},
		refused: refusedWith("account access not found"),
	},
	{
		action:  "recommendations_update_dismissal",
		key:     "recommendations:Write",
		handler: recommendationCase,
		input:   map[string]any{"account_id": miscGrantAccount, "recommendation_id": "rec-1", "dismissed": true},
		refused: refusedWith("account access not found"),
	},
	{
		action:  "security_scan_image",
		key:     "security:Execute",
		handler: recommendationCase,
		input:   map[string]any{"account_id": miscGrantAccount, "namespace": "ns", "workload": "w"},
	},
	{
		action:  "security_execute_image_candidate_scan",
		key:     "security:Execute",
		handler: recommendationCase,
		input: map[string]any{"account_id": miscGrantAccount, "namespace": "ns", "workload": "w",
			"image": "docker.io/library/nginx:1.25"},
	},
	{
		// A scan of an account the caller may not read reads as not found.
		action:  "security_get_image_candidate_scan",
		key:     "security:Read",
		handler: recommendationCase,
		input:   map[string]any{"scan_id": eventsGrantScanID},
		readers: true,
		setup: func(_ *testing.T, mock sqlmock.Sqlmock) {
			mock.ExpectQuery("FROM image_candidate_scans").WillReturnRows(sqlmock.NewRows([]string{
				"cloud_account_id", "status", "result",
			}).AddRow(miscGrantAccount, "running", nil))
		},
		refused: refusedWith("image candidate scan not found"),
	},
	{
		action:  "security_scan_vm",
		key:     "security:Execute",
		handler: recommendationCase,
		input:   map[string]any{"account_id": miscGrantAccount, "datasource_id": "d", "cloud_resource_id": "r"},
	},
	{
		action:  "security_scan_vm_account",
		key:     "security:Execute",
		handler: recommendationCase,
		input:   map[string]any{"account_id": miscGrantAccount},
	},
	{
		action:  "security_update_vm_active",
		key:     "security:Write",
		handler: recommendationCase,
		input:   map[string]any{"account_id": miscGrantAccount, "cloud_resource_id": "r", "is_active": false},
	},
	{
		action:  "security_list_vm_scan_statuses",
		key:     "security:Read",
		handler: recommendationCase,
		input:   map[string]any{"account_id": miscGrantAccount},
		readers: true,
	},
	{
		action:  "security_list_vm_scan_datasources",
		key:     "security:Read",
		handler: recommendationCase,
		input:   map[string]any{"account_id": miscGrantAccount},
		readers: true,
	},
}

// #43860: actions of the same handlers that read or write no account's data,
// flagged account_agnostic. A dashboard is a tenant-shared definition whose
// panels each re-check their own account when they render; the node-role
// vocabulary is the built-in roles plus the tenant's custom role names.
var eventsAgnosticCases = []miscGrantCase{
	{
		action:  "dashboards_list",
		key:     "dashboards:Read",
		handler: dashboardCase,
		input:   map[string]any{},
	},
	{
		action:  "dashboards_get",
		key:     "dashboards:Read",
		handler: dashboardCase,
		input:   map[string]any{"id": eventsGrantDashID},
	},
	{
		action:  "dashboards_list_versions",
		key:     "dashboards:Read",
		handler: dashboardCase,
		input:   map[string]any{"id": eventsGrantDashID},
	},
}

func TestEventsHandlersHonourBoundGrants(t *testing.T) {
	runGrantCases(t, eventsBoundGrantCases, miscGrantCallers)
	runGrantCases(t, eventsAgnosticCases, agnosticGrantCallers)
}

// Knowledge-graph manual node and node-role writes check the node's own
// account. They are not flagged: the knowledge graph is held for a product
// decision (its reads have no account check, a manual node's delete or merge
// also rewrites dependency edges into other accounts, and node-role writes
// echo skipped node ids of other accounts), so a bound grant never reaches
// them. These cases keep the handlers' own account checks pinned.
var kgHandlerGrantCases = []miscGrantCase{
	{
		action:  "kg_create_manual_node",
		key:     "kg:Write",
		handler: kgCase,
		input: map[string]any{"request": map[string]any{"cloud_account_id": miscGrantAccount,
			"node_type": "MessageQueue", "specific_type": "SQSQueue", "name": "orders"}},
		setup: func(_ *testing.T, mock sqlmock.Sqlmock) {
			mock.ExpectQuery("FROM cloud_accounts").WillReturnRows(sqlmock.NewRows([]string{
				"id", "cloud_provider", "account_number", "account_name",
			}).AddRow(miscGrantAccount, "AWS", "123456789012", "acc"))
		},
	},
	{
		action:  "kg_update_manual_node",
		key:     "kg:Write",
		handler: kgCase,
		input:   map[string]any{"request": map[string]any{"id": 7}},
		setup:   manualNodeOnGrantAccount,
	},
	{
		action:  "kg_delete_manual_node",
		key:     "kg:Write",
		handler: kgCase,
		input:   map[string]any{"request": map[string]any{"id": 7}},
		setup:   manualNodeOnGrantAccount,
	},
	{
		action:  "kg_apply_manual_node_merge",
		key:     "kg:Execute",
		handler: kgCase,
		input:   map[string]any{"request": map[string]any{"id": 7}},
		setup:   manualNodeOnGrantAccount,
	},
	{
		action:  "kg_upsert_node_role",
		key:     "kg:Write",
		handler: kgCase,
		input:   map[string]any{"request": map[string]any{"node_id": eventsGrantNodeID, "role": "cache"}},
		setup:   graphNodeOnGrantAccount,
	},
	{
		action:  "kg_delete_node_role",
		key:     "kg:Write",
		handler: kgCase,
		input:   map[string]any{"request": map[string]any{"node_id": eventsGrantNodeID}},
		setup:   graphNodeOnGrantAccount,
	},
}

func TestKGWriteHandlersCheckTheNodesAccount(t *testing.T) {
	runGrantCases(t, kgHandlerGrantCases, miscGrantCallers)
}
