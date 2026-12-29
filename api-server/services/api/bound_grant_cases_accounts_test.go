package api

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"nudgebee/services/config"
	"nudgebee/services/crawl"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/agiledragon/gomonkey/v2"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// #43860: actions of the account, cloud, observability, logs, traces,
// applications, cluster-health, upgrade, anomaly, ml and insights handlers whose
// handler checks every account it touches, so actions.yaml flags them
// account_enforced. Each runs as every miscGrantCallers caller.
// (agents_create_token, ml_get_metrics, ml_generate_node_recommendations and
// vm_get_service_map are cases of miscGrantCases.)
var accountsBoundGrantCases = []miscGrantCase{
	// One account check before the switch covers every logs action.
	{action: "log_group", key: "logs:Read", handler: acctHandler(handleLogsAction), input: acctRequest(nil), readers: true},
	{action: "logs_check_vm_status", key: "logs:Read", handler: acctHandler(handleLogsAction), input: acctRequest(nil), readers: true},
	{action: "logs_get_query", key: "logs:Read", handler: acctHandler(handleLogsAction), input: acctRequest(nil), readers: true},
	{action: "logs_list", key: "logs:Read", handler: acctHandler(handleLogsAction), input: acctRequest(nil), readers: true},
	{action: "logs_list_label_values", key: "logs:Read", handler: acctHandler(handleLogsAction), input: acctRequest(nil), readers: true},
	{action: "logs_list_labels", key: "logs:Read", handler: acctHandler(handleLogsAction), input: acctRequest(nil), readers: true},

	{action: "traces_list", key: "traces:Read", handler: acctHandler(handleTracesAction), input: acctRequest(nil), readers: true},
	{action: "traces_counts", key: "traces:Read", handler: acctHandler(handleTracesAction), input: acctRequest(nil), readers: true},
	{action: "traces_by_trace_v3", key: "traces:Read", handler: acctHandler(handleTracesAction), input: acctRequest(nil), readers: true},
	{action: "traces_by_trace_count_v3", key: "traces:Read", handler: acctHandler(handleTracesAction), input: acctRequest(nil), readers: true},
	{action: "traces_grouping_v3", key: "traces:Read", handler: acctHandler(handleTracesAction), input: acctRequest(nil), readers: true},
	{action: "traces_grouping_count_v3", key: "traces:Read", handler: acctHandler(handleTracesAction), input: acctRequest(nil), readers: true},
	{action: "traces_list_labels", key: "traces:Read", handler: acctHandler(handleTracesAction), input: acctRequest(nil), readers: true},
	{action: "traces_label_values", key: "traces:Read", handler: acctHandler(handleTracesAction),
		input: acctRequest(map[string]any{"label": "service.name"}), readers: true},
	{action: "traces_get_heatmap", key: "traces:Read", handler: acctHandler(handleTracesAction),
		input: acctRequest(map[string]any{"trace_id": "t1"}), readers: true},
	{action: "traces_get_service_map", key: "traces:Read", handler: acctHandler(handleApplicationEvent),
		input: map[string]any{"account_id": miscGrantAccount}, readers: true},

	{action: "cloud_list_metrics", key: "cloud:Read", handler: acctHandler(handleCloudAction),
		input: acctRequest(map[string]any{"query": map[string]any{"namespace": "AWS/EC2", "metric_name": "CPUUtilization"}}), readers: true},
	{action: "database_performance_insights", key: "database:Read", handler: acctHandler(handleCloudAction), input: acctRequest(nil), readers: true},

	// Each provider branch uses the stored credentials of the account it names,
	// which takes a cloud grant there: the accounts:Read the gateway admits on
	// does not (TestStoredCredentialChecksNeedACloudGrant).
	{action: "cloud_check_credentials", key: "accounts:Read", grant: "cloud:Read", handler: acctHandler(handleAccountAction),
		input: map[string]any{"account_id": miscGrantAccount, "cloud_provider": "AWS"}, readers: true},
	{action: "cloud_check_credentials", key: "accounts:Read", grant: "cloud:Read", handler: acctHandler(handleAccountAction),
		input: map[string]any{"account_id": miscGrantAccount, "cloud_provider": "Azure"}, readers: true},
	{action: "cloud_check_credentials", key: "accounts:Read", grant: "cloud:Read", handler: acctHandler(handleAccountAction),
		input: map[string]any{"account_id": miscGrantAccount, "cloud_provider": "GCP"}, readers: true},
	{action: "cloud_check_monitoring_permission", key: "accounts:Read", grant: "cloud:Read", handler: acctHandler(handleAccountAction),
		input: map[string]any{"account_id": miscGrantAccount}, readers: true},
	{action: "cloud_setup_monitoring_webhook", key: "accounts:Execute", handler: acctHandler(handleAccountAction),
		input: map[string]any{"account_id": miscGrantAccount}},
	{action: "cloud_update_cloudformation_permissions", key: "accounts:Write", handler: acctHandler(handleAccountAction),
		input: map[string]any{"account_id": miscGrantAccount}},
	{action: "aws_get_onboard_eventbridge_url", key: "aws:Write", handler: acctHandler(handleAccountAction),
		input: map[string]any{"account_id": miscGrantAccount}},
	{action: "azure_get_onboard_eventgrid_url", key: "azure:Write", handler: acctHandler(handleAccountAction),
		input: map[string]any{"account_id": miscGrantAccount}},
	{
		// account.UpsertAccountAttrs admits only a tenant admin or an admin of the
		// account (canWriteAccountAttrs), for every attribute: a custom-role grant
		// is refused, tenant-wide or bound.
		action: "cloud_account_attrs_upsert", key: "cloud:Write", handler: acctHandler(handleAccountAction),
		input:       map[string]any{"objects": []any{map[string]any{"cloud_account_id": miscGrantAccount, "name": "owner_team", "value": "payments"}}},
		refused:     acctRefusedWith("not allowed"),
		builtInOnly: true,
	},
	{
		action: "cloud_resource_attributes_upsert", key: "cloud:Write", handler: acctHandler(handleTenantAction),
		input: map[string]any{"objects": []any{map[string]any{"resource_id": acctResource, "account_id": miscGrantAccount,
			"name": "owner_team", "value": "payments", "labels": "{}"}}},
		// The resource is the account's; an admitted caller then fails on the
		// unmocked insert.
		setup: func(t *testing.T, mock sqlmock.Sqlmock) {
			mock.ExpectQuery(regexp.QuoteMeta("FROM unnest($1::uuid[], $2::uuid[])")).
				WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "tenant-misc").
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		},
		refused: acctRefusedWith("not allowed"),
	},

	{
		// An admitted call starts a detached run; its first query is primed to
		// fail and the case waits for it, so the run cannot outlive its mock.
		action: "anomaly_execute", key: "anomalies:Execute",
		handler: func(a *ActionRequest, c *gin.Context) {
			handleAnomaly(a, c, nil, nil, slog.Default())
			if c.Writer.Status() == http.StatusOK {
				acctAwaitAnomalyRun()
			}
		},
		input: map[string]any{"account_id": miscGrantAccount},
		setup: func(t *testing.T, mock sqlmock.Sqlmock) {
			acctAnomalyRun = mock
			mock.ExpectQuery("FROM cloud_accounts ca").WithArgs(miscGrantAccount).WillReturnError(errors.New("stop"))
		},
	},
	{
		// Keyed by the anomaly: its row names the account. Already resolved, so an
		// admitted caller stops with 409 and nothing is written.
		action: "anomaly_update_spend_status", key: "anomalies:Write", handler: acctHandler(handleAnomaly),
		input: map[string]any{"anomaly_id": acctResource, "status": "accepted", "reason": "planned migration"},
		setup: func(t *testing.T, mock sqlmock.Sqlmock) {
			mock.ExpectQuery("FROM anomaly").
				WillReturnRows(sqlmock.NewRows([]string{"id", "tenant", "account_id", "name", "namespace", "anomaly_type",
					"anomaly_status", "reference_value", "current_value"}).
					AddRow(acctResource, "tenant-misc", miscGrantAccount, "AmazonEC2", nil, "CloudSpendService", "resolved", []byte("{}"), 0.0))
		},
	},

	{action: "insights_aggregate", key: "insights:Read", handler: acctHandler(handleInsights), input: acctRequest(nil), readers: true},
	// A run starts a debugger pod on the account: write access, so not the read-only roles.
	{action: "applications_execute_profile", key: "applications:Execute", handler: acctHandler(handleApplicationEvent),
		input: map[string]any{"account_id": miscGrantAccount, "namespace": "ns", "pod_name": "pod"}},
	{action: "applications_get_profile_status", key: "applications:Read", handler: acctHandler(handleApplicationEvent),
		input: map[string]any{"account_id": miscGrantAccount, "profile_id": "task-1"}, readers: true},

	{action: "observability_list_provider_capabilities", key: "observability:Read", handler: acctHandler(handleAccountProviderAction),
		input: acctRequest(map[string]any{"provider_type": "logs"}), readers: true, refused: acctRefusedWith("not allowed")},
	{action: "observability_get_label_mapping", key: "observability:Read", handler: acctHandler(handleAccountProviderAction),
		input: acctRequest(map[string]any{"provider_type": "logs"}), readers: true, refused: acctRefusedWith("not allowed")},
	{action: "observability_get_default_provider", key: "observability:Read", handler: acctHandler(handleAccountProviderAction),
		input: acctRequest(map[string]any{"provider_type": "logs"}), readers: true, refused: acctRefusedWith("not allowed")},

	// The linked cloud account of the load-balancer and node-group checks is
	// pinned by TestCloudAccountAttributesNeedTheLinkedAccount (k8s_upgrade).
	{action: "clusters_check_health", key: "clusters:Read", handler: acctHandler(handleClusterHealthAction),
		input: map[string]any{"account_id": miscGrantAccount}, readers: true},
	{action: "upgrade_pre_flight_check", key: "upgrade:Execute", handler: acctHandler(handleClusterHealthAction),
		input: map[string]any{"account_id": miscGrantAccount, "plan_id": "plan-1"}},
	{action: "upgrade_post_flight_check", key: "upgrade:Execute", handler: acctHandler(handleClusterHealthAction),
		input: map[string]any{"account_id": miscGrantAccount, "plan_id": "plan-1"}},
	{action: "upgrade_execute_command", key: "upgrade:Execute", handler: acctHandler(handleClusterHealthAction),
		input: map[string]any{"account_id": miscGrantAccount, "plan_id": "plan-1", "step_id": "step-1", "task_id": "task-1",
			"command": "get pods", "command_type": "unsupported"}},
	{action: "upgrade_plan_create_one", key: "upgrade:Write", handler: acctHandler(handleUpgradePlanAction),
		input: map[string]any{"account_id": miscGrantAccount}},
	{action: "upgrade_plan_fetch_all", key: "upgrade:Read", handler: acctHandler(handleUpgradePlanAction),
		input: map[string]any{"account_id": miscGrantAccount}, readers: true},
	{action: "upgradeplans_upsert_task", key: "upgradeplans:Write", handler: acctHandler(handleUpgradePlanAction),
		input: map[string]any{"account_id": miscGrantAccount}},

	// #44286: dashboardWriteAllowed's per-account loop now checks HasScopedPermission
	// alongside the built-in HasAccountAccess, so a dashboards:Write grant bound to
	// one account authors dashboards same as a tenant-wide grant. Empty panels keep
	// these cases isolated to that gate; dashboardPanelAccountsAllowed's per-panel
	// CanReadAccountData check already has its own bound-grant coverage above
	// (dashboards_execute_query / dashboards_execute_entity_query).
	{action: "dashboards_create", key: "dashboards:Write", handler: acctHandler(handleDashboardAction),
		input: map[string]any{"title": "t", "definition": map[string]any{"panels": []any{}}}},
	{action: "dashboards_update", key: "dashboards:Write", handler: acctHandler(handleDashboardAction),
		input: map[string]any{"id": acctResource, "title": "t", "definition": map[string]any{"panels": []any{}}}},
	{action: "dashboards_delete", key: "dashboards:Write", handler: acctHandler(handleDashboardAction),
		input: map[string]any{"id": acctResource}},
}

// #43860: actions of the same handlers that read or write no account's data,
// flagged account_agnostic.
var accountsAgnosticCases = []miscGrantCase{
	// The embedded anomaly template catalog.
	{action: "anomaly_template_list", key: "anomalies:Read", handler: acctHandler(handleAnomaly), input: map[string]any{}},
	// Converts the pprof the caller sends; reads nothing stored.
	{action: "applications_convert_profile", key: "applications:Execute", handler: acctHandler(handleApplicationEvent),
		input: map[string]any{"account_id": miscGrantAccount}},
	{
		// The public Kubernetes release list, crawled from GitHub: stubbed, since
		// only the access path is under test.
		action: "k8s_list_versions", key: "k8s:Read", input: map[string]any{},
		handler: func(a *ActionRequest, c *gin.Context) {
			patch := gomonkey.ApplyFunc(crawl.FetchKubernetesVersionsWithDates, func() ([]crawl.VersionInfo, error) {
				return []crawl.VersionInfo{}, nil
			})
			defer patch.Reset()
			handleNbAction(a, c, nil, nil, slog.Default())
		},
	},
}

func TestAccountsHandlersHonourBoundGrants(t *testing.T) {
	// Past the account check some handlers call the cloud collector; a closed
	// local port fails them at once instead of resolving the in-cluster name.
	collector := config.Config.CloudCollectorServerUrl
	config.Config.CloudCollectorServerUrl = "http://127.0.0.1:1"
	t.Cleanup(func() { config.Config.CloudCollectorServerUrl = collector })

	runGrantCases(t, accountsBoundGrantCases, miscGrantCallers)
	runGrantCases(t, accountsAgnosticCases, agnosticGrantCallers)
}

// cloud_check_credentials and cloud_check_monitoring_permission are
// accounts:Read at the gateway, but they use the account's stored credentials
// (validating a supplied secret against them, probing a permission), which an
// accounts grant must never unlock: it enumerates the accounts catalog only
// (docs/architecture-decisions.md, 2026-07). The accounts:Read grant the
// gateway admitted them on is refused, bound to the account or tenant-wide.
func TestStoredCredentialChecksNeedACloudGrant(t *testing.T) {
	var cases []miscGrantCase
	for _, tc := range accountsBoundGrantCases {
		if tc.grant == "cloud:Read" {
			tc.grant = tc.key
			cases = append(cases, tc)
		}
	}
	if len(cases) != 4 {
		t.Fatalf("want the 4 stored-credential cases, got %d", len(cases))
	}
	runGrantCases(t, cases, []grantCaller{
		{
			name:    "custom role, accounts:Read bound to the account",
			context: `{"AccountIds":["` + miscGrantAccount + `"],"Roles":[],"ScopedCustomPermissions":{"` + miscGrantAccount + `":{"KEY":true}}}`,
			allowed: func(miscGrantCase) bool { return false },
		},
		{
			name:    "custom role, tenant-wide accounts:Read",
			context: `{"AccountIds":["` + miscGrantAccount + `"],"Roles":[],"CustomPermissions":{"KEY":true}}`,
			allowed: func(miscGrantCase) bool { return false },
		},
	})
}

const acctResource = "33333333-3333-3333-3333-333333333333"

func acctHandler(handle func(*ActionRequest, *gin.Context, *trace.Tracer, *metric.Meter, *slog.Logger)) func(*ActionRequest, *gin.Context) {
	return func(a *ActionRequest, c *gin.Context) { handle(a, c, nil, nil, slog.Default()) }
}

// acctRequest is the {"request": {...}} input of the handlers that nest it,
// naming miscGrantAccount.
func acctRequest(fields map[string]any) map[string]any {
	request := map[string]any{"account_id": miscGrantAccount}
	for k, v := range fields {
		request[k] = v
	}
	return map[string]any{"request": request}
}

// acctRefusedWith is the refusal of a handler that answers it with 400 and
// this text rather than 403.
func acctRefusedWith(text string) func(*httptest.ResponseRecorder) bool {
	return func(rec *httptest.ResponseRecorder) bool {
		return strings.Contains(strings.ToLower(rec.Body.String()), text)
	}
}

// acctAnomalyRun is the metastore mock of the anomaly_execute call being run.
var acctAnomalyRun sqlmock.Sqlmock

func acctAwaitAnomalyRun() {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if acctAnomalyRun.ExpectationsWereMet() == nil {
			return
		}
	}
}
