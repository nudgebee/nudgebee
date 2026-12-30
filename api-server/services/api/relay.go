package api

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/hpa"
	"nudgebee/services/kubectlpolicy"
	"nudgebee/services/security"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// checkRelayReplicaWrite is a var so tests can answer without a cluster.
var checkRelayReplicaWrite = hpa.CheckReplicaWrite

// allowedRelayActions is the set of relay actions the proxy is permitted to forward.
// The gateway routes relay_forward_request to /v1/relay/request only.
var allowedRelayActions = map[string]bool{
	"request": true,
}

// relayProxyActionNames are the agent action_names this proxy forwards: the ones
// the UI sends. Anything else — pod_script_run_enricher, pod_bash_enricher,
// pod_profiler, scanners — let an account admin run any image with any Secret
// mounted through a Nudgebee role (#43748). Backend services reach those actions
// through their own relay clients, not this proxy. Add a name here only together
// with the UI call that sends it.
var relayProxyActionNames = map[string]bool{
	"get_resource":             true,
	"get_resource_yaml":        true,
	"gke_logs":                 true,
	"logs_enricher":            true,
	"service_map":              true,
	"kubectl_command_executor": true,
	"delete_pod":               true,
	"replace_workload":         true,
	"create_workload":          true,
	"rollout_restart":          true,
	"replica_rightsizing":      true,
	"delete_workload":          true,
}

// relayCreatableKinds are the kinds the UI creates through create_workload
// (Karpenter node pools and node classes). The agent creates whatever
// action_params.kind names and overwrites the body's kind with it, so that
// field is the one checked; a body that names a different kind is refused too.
var relayCreatableKinds = map[string]bool{"nodepool": true, "ec2nodeclass": true, "aksnodeclass": true}

// refuseRelayProxyAction refuses action_names outside relayProxyActionNames and
// create_workload for kinds the UI does not create.
func refuseRelayProxyAction(action, actionName string, reqPayload *relayProxyRequest) error {
	if action != "request" {
		return nil
	}
	if !relayProxyActionNames[actionName] {
		return fmt.Errorf("action %q is not available through Nudgebee", actionName)
	}
	if actionName != "create_workload" {
		return nil
	}
	params, _ := reqPayload.Body["action_params"].(map[string]any)
	kind, _ := params["kind"].(string)
	if !relayCreatableKinds[strings.ToLower(kind)] {
		return fmt.Errorf("creating %q through Nudgebee is not supported", kind)
	}
	// The manifest rides under a per-kind field, under "body", or is params itself
	// (whose kind is the one checked above).
	for _, v := range params {
		manifest, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if bodyKind, ok := manifest["kind"].(string); ok && !strings.EqualFold(bodyKind, kind) {
			return fmt.Errorf("manifest kind %q does not match %q", bodyKind, kind)
		}
	}
	return nil
}

// validActionPattern ensures the action contains only safe alphanumeric/underscore/hyphen characters.
var validActionPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

type relayProxyRequest struct {
	Body         map[string]any `json:"body"`
	NoSinks      bool           `json:"no_sinks,omitempty"`
	Cache        bool           `json:"cache,omitempty"`
	TrackHistory bool           `json:"track_history,omitempty"`
}

// relayActionRequest wraps the RPC action envelope sent to the relay handler.
type relayActionRequest struct {
	Action           ActionRequestAction `json:"action"`
	Input            relayProxyRequest   `json:"input"`
	SessionVariables map[string]any      `json:"session_variables"`
}

// readActions is the allow-list of relay action_names that only read/observe
// cluster or telemetry state and are therefore safe for read-only roles
// (tenant_admin_readonly, account_admin_readonly).
//
// This is intentionally a READ allow-list, not a write deny-list: any
// action_name NOT listed here requires write access (fail-closed). A
// write/exec/job-creating relay action (replica_rightsizing, rightsize_pvc,
// volume_delete, delete_pod, replace_workload, *_bash/_script/_kubectl exec,
// image_scanner, pod_profiler, ...) must never default to read just because
// someone forgot to enumerate it. tenant_admin and account_admin pass write
// checks anyway, so this only bounds the read-only roles.
//
// Only add an action here once you are sure it performs no mutation, no
// exec-in-pod, and creates no job on the cluster or external system.
var readActions = map[string]bool{
	// Live Kubernetes resource reads (PVC/PV/Services/etc. tabs).
	"get_resource":      true,
	"get_resource_yaml": true,
	"get_silences":      true,

	// Metrics / logs / traces / query reads.
	"metrics":                         true,
	"logs":                            true,
	"gke_logs":                        true,
	"cloud_logs":                      true,
	"traces":                          true,
	"traces_dependency_map":           true,
	"db_query":                        true,
	"query_data":                      true,
	"query_es":                        true,
	"query_es_indices":                true,
	"query_es_index_field":            true,
	"query_loki_labels":               true,
	"query_grafana_loki_label_values": true,
	"prometheus_enricher":             true,
	"prometheus_labels":               true,
	"prometheus_queries_enricher":     true,

	// Service maps / stats / cloud reads.
	"service_map":                 true,
	"cloud_service_map":           true,
	"knowledge_graph_service_map": true,
	"application_stats":           true,
	"cloud_resources":             true,
	"cloud_performance_insights":  true,

	// Read-only diagnostic enrichers (gather data, never mutate or exec).
	"event_resource_events_enricher":      true,
	"resource_events_enricher":            true,
	"impacted_services_enricher":          true,
	"job_events_enricher":                 true,
	"job_info_enricher":                   true,
	"job_pod_enricher":                    true,
	"logs_enricher":                       true,
	"node_allocatable_resources_enricher": true,
	"node_running_pods_enricher":          true,
	"node_status_enricher":                true,
	"noisy_neighbours_enricher":           true,
	"oom_killer_enricher":                 true,
	"pod_metric_enricher":                 true,
	"pod_node_metrics_enricher":           true,
	"service_endpoints_enricher":          true,

	// External observability/incident fetches (read details only).
	"alert_rule_details":           true,
	"chronosphere_query_traces":    true,
	"datadog_error_tracking_issue": true,
	"datadog_event_details":        true,
	"datadog_incident":             true,
	"datadog_metrics":              true,
	"datadog_monitor":              true,
	"datadog_traces":               true,
	"jaeger_query_traces":          true,
	"newrelic_entity_details":      true,
	"newrelic_incident_details":    true,
	"newrelic_incidents":           true,
	"newrelic_issue_details":       true,
	"servicenow_incident":          true,
	"servicenow_incident_enriched": true,
	"solarwinds_alert_details":     true,
	"splunk_alert_details":         true,
}

// requiredPermission returns the minimum access type needed for a given relay
// action_name. Unknown action_names are treated as writes (fail-closed) so a
// read-only role can never invoke a mutating relay action that simply hasn't
// been enumerated.
func requiredPermission(actionName string) security.SecurityAccessType {
	if readActions[actionName] {
		return security.SecurityAccessTypeRead
	}
	return security.SecurityAccessTypeUpdate
}

func validateRelayAction(action string) bool {
	if !validActionPattern.MatchString(action) {
		return false
	}
	return allowedRelayActions[action]
}

func parseRelayIdentity(c *gin.Context, sessionVars map[string]any) (tenantId, userId string, ok bool) {
	tenantId = c.Request.Header.Get("x-tenant-id")
	userId = c.Request.Header.Get("x-user-id")

	// Fall back to session_variables when HTTP headers are absent.
	if tenantId == "" {
		tenantId = sessionString(sessionVars, "tenant_id")
	}
	if userId == "" {
		userId = sessionString(sessionVars, "user_id")
	}

	ok = tenantId != "" && userId != ""
	return
}

func validateRelayAccountAccess(reqPayload *relayProxyRequest, sc *security.SecurityContext) (accountId, actionName string, err error) {
	accountIdVal, ok := reqPayload.Body["account_id"].(string)
	if !ok || accountIdVal == "" {
		return "", "", errors.New("account_id is required and must be a string")
	}
	accountId = accountIdVal

	actionName, _ = reqPayload.Body["action_name"].(string)
	permission := requiredPermission(actionName)

	// Authorize via a built-in account role OR a dynamic-RBAC k8s custom grant
	// (relay_forward_request is re-homed to the k8s module — see
	// app/src/lib/permissionCatalog.ts). Reads accept k8s:Read (CanReadAccountData
	// also covers the built-in Read path); mutating action_names require k8s:Write
	// or a built-in Update role, so a k8s:Read-only holder can list but never
	// mutate. The account in the request body is enforced here, which is what lets
	// the gateway admit an account-scoped k8s grant (`account_enforced` in actions.yaml).
	var allowed bool
	if permission == security.SecurityAccessTypeRead {
		allowed = sc.CanReadAccountData(accountId, "k8s")
	} else {
		allowed = sc.HasAccountAccess(accountId, permission) || sc.HasScopedPermission(accountId, "k8s", "Write")
	}
	if !allowed {
		return "", "", errors.New("access denied")
	}
	return accountId, actionName, nil
}

// relayResourceReadActions return whole objects for a `resource_type` (comma
// list) or `kind`. Both are read actions, open to read-only roles, and agents
// before k8s-agent#714 return Secret values unredacted, so secret-bearing kinds
// are refused here.
var relayResourceReadActions = map[string]bool{"get_resource": true, "get_resource_yaml": true}

func refuseRelaySecretResource(action, actionName string, reqPayload *relayProxyRequest) error {
	if action != "request" || !relayResourceReadActions[actionName] {
		return nil
	}
	params, _ := reqPayload.Body["action_params"].(map[string]any)
	var names []string
	for _, key := range []string{"resource_type", "kind"} {
		switch v := params[key].(type) {
		case string:
			names = append(names, strings.Split(v, ",")...)
		case []any:
			for _, item := range v {
				if str, ok := item.(string); ok {
					names = append(names, strings.Split(str, ",")...)
				}
			}
		}
	}
	for _, name := range names {
		if kubectlpolicy.IsSecretBearingKind(name) {
			return fmt.Errorf("reading %q through Nudgebee is blocked", strings.TrimSpace(name))
		}
	}
	return nil
}

// relayKubectlAction is the agent's kubectl action. This RPC never forwards a
// command string for it from the client: the only caller, the workload Logs tab,
// sends structured fields and buildRelayKubectlLogs assembles the command here,
// so this RPC is not a general-purpose kubectl channel.
const relayKubectlAction = "kubectl_command_executor"

// relayKubectlLogKinds are the kinds `kubectl logs <kind>/<name>` resolves to pods
// (observability kubectlLogKinds has the same set).
var relayKubectlLogKinds = map[string]bool{
	"deployment": true, "statefulset": true, "daemonset": true,
	"replicaset": true, "job": true, "pod": true,
}

var (
	relayK8sLabelPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	relayK8sNamePattern  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
)

const (
	relayLogsDefaultTail = 1000
	relayLogsMaxTail     = 10000
)

// buildRelayKubectlLogs rewrites a kubectl_command_executor request into a
// `kubectl logs` command built from action_params {kind, name, namespace,
// container?, tail?}. Every interpolated value is from a fixed set, matches a
// Kubernetes name pattern, or is a bounded integer. A request carrying any other
// shape, a raw `command` included, is refused.
func buildRelayKubectlLogs(action, actionName string, reqPayload *relayProxyRequest) error {
	if action != "request" || actionName != relayKubectlAction {
		return nil
	}
	params, _ := reqPayload.Body["action_params"].(map[string]any)
	if _, ok := params["command"]; ok {
		return errors.New("kubectl commands are not accepted here; send kind, name and namespace to read workload logs")
	}
	kind, _ := params["kind"].(string)
	name, _ := params["name"].(string)
	namespace, _ := params["namespace"].(string)
	container, _ := params["container"].(string)
	kind = strings.ToLower(kind)
	if !relayKubectlLogKinds[kind] {
		return fmt.Errorf("logs are not available for kind %q", kind)
	}
	if len(name) == 0 || len(name) > 253 || !relayK8sNamePattern.MatchString(name) {
		return errors.New("invalid workload name")
	}
	if len(namespace) == 0 || len(namespace) > 63 || !relayK8sLabelPattern.MatchString(namespace) {
		return errors.New("invalid namespace")
	}
	if container != "" && (len(container) > 63 || !relayK8sLabelPattern.MatchString(container)) {
		return errors.New("invalid container name")
	}
	tail := relayLogsDefaultTail
	if v, ok := params["tail"]; ok {
		f, isNum := v.(float64)
		if !isNum || f != float64(int(f)) || f < 1 || f > relayLogsMaxTail {
			return fmt.Errorf("tail must be a whole number from 1 to %d", relayLogsMaxTail)
		}
		tail = int(f)
	}
	containers := "--all-containers=true"
	if container != "" {
		containers = "-c " + container
	}
	reqPayload.Body["action_params"] = map[string]any{
		"command": fmt.Sprintf("kubectl logs %s/%s -n %s --tail=%d %s", kind, name, namespace, tail, containers),
	}
	return nil
}

// refuseRelayReplicaWrite is the workloads page's scale. It reaches the agent here,
// not through an account adapter.
func refuseRelayReplicaWrite(reqCtx *security.RequestContext, action, actionName, accountId string, reqPayload *relayProxyRequest) error {
	if action != "request" || actionName != hpa.ReplicaWriteAction {
		return nil
	}
	params, _ := reqPayload.Body["action_params"].(map[string]any)
	target, replicas := hpa.ReplicaWriteFromParams(params)
	return checkRelayReplicaWrite(reqCtx.GetContext(), reqCtx.GetLogger(), accountId, target, replicas)
}

func forwardRelayRequest(c *gin.Context, action string, reqPayload *relayProxyRequest, userId, tenantId string, reqCtx *security.RequestContext) {
	metricName := "relay_" + action
	relayURL := config.Config.RelayServerEndpoint + "/" + action

	resp, err := common.HttpPost(relayURL,
		common.HttpWithJsonBody(reqPayload),
		common.HttpWithHeaders(map[string]string{
			"Content-Type": "application/json",
			"X-SECRET-KEY": config.Config.RelayServerSecretKey,
			"X-USER-ID":    userId,
			"X-TENANT-ID":  tenantId,
		}),
		common.HttpWithContext(reqCtx.GetContext()),
	)
	if err != nil {
		common.MetricsApiRequestsFailedTotal(reqCtx.GetContext(), metricName, "relay_request_failed")
		reqCtx.GetLogger().Error("relay: failed to forward request", "error", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "relay server unavailable"})
		return
	}
	defer func() { _ = resp.Body.Close() }()

	// Streamed, not read whole: an agent reply can be tens of megabytes, and
	// this pod serves every other API besides. A read that fails part-way can
	// only cut the response short, since its status is already sent.
	errsBefore := len(c.Errors)
	c.DataFromReader(resp.StatusCode, resp.ContentLength, "application/json", resp.Body, nil)
	if len(c.Errors) > errsBefore {
		err := c.Errors.Last()
		common.MetricsApiRequestsFailedTotal(reqCtx.GetContext(), metricName, "relay_read_failed")
		reqCtx.GetLogger().Error("relay: failed to stream relay response", "error", err)
	}
}

func handleRelayApis(r *gin.Engine, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) {
	group := r.Group("/v1/relay")

	group.POST("/:action", func(c *gin.Context) {
		action := c.Param("action")
		metricName := "relay_" + action
		common.MetricsApiRequestsTotal(c.Request.Context(), metricName)

		// Validate action against allowlist
		if !validateRelayAction(action) {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), metricName, "invalid_action")
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid relay action"})
			return
		}

		// Parse RPC action envelope (session_variables + input).
		var actionReq relayActionRequest
		if err := c.ShouldBindJSON(&actionReq); err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), metricName, "invalid_json")
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}
		reqPayload := actionReq.Input

		// Resolve identity from headers first, then RPC session variables.
		tenantId, userId, ok := parseRelayIdentity(c, actionReq.SessionVariables)
		if !ok {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), metricName, "missing_identity")
			c.JSON(http.StatusBadRequest, gin.H{"error": "missing x-tenant-id or x-user-id headers"})
			return
		}

		securityContext, err := security.NewSecurityContext(tenantId, userId)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), metricName, "invalid_security_context")
			logger.Error("relay: failed to build security context", "error", err)
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid security context"})
			return
		}

		accountId, actionName, err := validateRelayAccountAccess(&reqPayload, securityContext)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), metricName, "access_denied")
			c.JSON(http.StatusForbidden, gin.H{"error": "forbidden", "description": "access denied"})
			return
		}

		// trace_id/span_id are stamped by NewRequestContext from the request context.
		childLogger := logger.With("service", "relay", "action", action, "action_name", actionName,
			"account_id", accountId)

		reqCtx := security.NewRequestContext(c.Request.Context(), securityContext, childLogger, tracer, meter)
		if err := refuseRelayProxyAction(action, actionName, &reqPayload); err != nil {
			childLogger.Warn("relay: refused proxy action", "error", err,
				"enforced", config.Config.RelayProxyAllowlistEnforced)
			if config.Config.RelayProxyAllowlistEnforced {
				common.MetricsApiRequestsFailedTotal(c.Request.Context(), metricName, "action_not_allowed")
				c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "msg": err.Error()}})
				return
			}
		}
		if err := refuseRelaySecretResource(action, actionName, &reqPayload); err != nil {
			c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "msg": err.Error()}})
			return
		}
		if err := buildRelayKubectlLogs(action, actionName, &reqPayload); err != nil {
			c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "msg": err.Error()}})
			return
		}
		if err := refuseRelayReplicaWrite(reqCtx, action, actionName, accountId, &reqPayload); err != nil {
			// The shape of an agent's own refusal, so callers read it the same way.
			c.JSON(http.StatusOK, gin.H{"data": gin.H{"success": false, "msg": err.Error()}})
			return
		}
		forwardRelayRequest(c, action, &reqPayload, userId, tenantId, reqCtx)
	})
}
