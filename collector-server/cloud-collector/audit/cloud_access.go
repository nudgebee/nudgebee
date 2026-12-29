package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/security"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Headers a caller sends to say who it is and which automation run the request
// belongs to. The shared collector token is all that authenticates a caller,
// so these are claims: a record shows what the caller said, not what it is.
const (
	HeaderSource        = "x-nb-source"
	HeaderWorkflowID    = "x-nb-workflow-id"
	HeaderWorkflowRunID = "x-nb-workflow-run-id"
	// HeaderTrigger says what started a request made outside an automation
	// run, such as TriggerTaskRunner.
	HeaderTrigger = "x-nb-trigger"
)

// TriggerTaskRunner is a task a person runs by hand outside any automation
// run: runbook-server's "Run Task" tester and its MCP tool path. Every other
// value is counted as triggerOther, so a caller cannot grow the label set.
const (
	TriggerTaskRunner = "task_runner"
	triggerOther      = "other"
)

// Routes that reach into a customer's cloud account on a caller's behalf.
const (
	RouteCliCredentials  = "cli_credentials"
	RouteExecuteCli      = "execute_cli"
	RouteExecuteCliV2    = "execute_cli_v2"
	RouteExecuteCliBatch = "execute_cli_batch"
)

// EventTypeCliCredentials records credentials handed to a caller.
const EventTypeCliCredentials EventType = "CLI_CREDENTIALS"

// callerUnknown labels a caller that sent no x-nb-source, or one this service
// does not know. Only known names reach the metric, so a caller cannot grow its
// label set; the claimed value is still in the log line and the audit row.
const callerUnknown = "unknown"

var knownCallers = map[string]bool{
	"api-server":     true,
	"llm-server":     true,
	"runbook-server": true,
}

// CloudAccess is one request for an account's credentials, or for commands run
// in it.
type CloudAccess struct {
	Route         string
	Caller        string
	WorkflowID    string
	WorkflowRunID string
	Trigger       string
	AccountID     string
	// Commands run, for the command routes. Redacted before it is stored.
	Commands []string
	// DurationSeconds is what a cli_credentials caller asked for.
	DurationSeconds int
	Err             error
}

// CallerLabel is the metric label for a claimed caller.
func CallerLabel(caller string) string {
	if knownCallers[caller] {
		return caller
	}
	return callerUnknown
}

// TriggerLabel is the metric label for a claimed trigger.
func TriggerLabel(trigger string) string {
	if trigger == TriggerTaskRunner {
		return trigger
	}
	return triggerOther
}

// storesRow reports whether a request gets a row in the audit table as well as
// a log line and a count. Credentials always do. A single command does only
// when it belongs to an automation run: the rest is api-server's background
// reads (knowledge graph, traces) on execute_cli and llm-server's agent
// commands on execute_cli_v2, which llm_conversation_tool_calls already records
// per conversation. Their volume belongs in logs, not in the tenant's Audit
// Log. execute_cli_batch writes its own row in LogCliBatchCommand.
func storesRow(a CloudAccess) bool {
	switch a.Route {
	case RouteCliCredentials:
		return true
	case RouteExecuteCli, RouteExecuteCliV2:
		return a.WorkflowRunID != ""
	default:
		return false
	}
}

var cloudAccessCounter metric.Int64Counter

func init() {
	c, err := otel.Meter("nudgebee/collector/cloud/audit").Int64Counter(
		"nb_cloud_collector_access_total",
		metric.WithDescription("Requests for a customer account's credentials or to run commands in it, by route, claimed caller, whether an automation run was named, what started a request outside a run, and outcome"),
	)
	if err != nil {
		slog.Error("audit: could not create the cloud access counter", "error", err)
		return
	}
	cloudAccessCounter = c
}

// ZeroCloudAccessCounters creates the credential series that the alert reads,
// at zero, once the meter provider is installed. A counter series otherwise
// appears only on its first increment, which increase() cannot see, and an
// absent series could not be told apart from metrics that are not exported.
func ZeroCloudAccessCounters() {
	if cloudAccessCounter == nil {
		return
	}
	callers := []string{callerUnknown}
	for caller := range knownCallers {
		callers = append(callers, caller)
	}
	for _, caller := range callers {
		for _, outcome := range []string{"ok", "error"} {
			cloudAccessCounter.Add(context.Background(), 0, metric.WithAttributes(
				attribute.String("route", RouteCliCredentials),
				attribute.String("caller", caller),
				attribute.Bool("run", false),
				attribute.String("trigger", triggerOther),
				attribute.String("outcome", outcome),
			))
		}
	}
}

// insertCloudAccess writes an audit row. A variable so tests can see the row
// without a database.
var insertCloudAccess = insertAuditRow

// RecordCloudAccess logs and counts every credential or command request, and
// stores the ones storesRow selects. It never fails the request: a missing
// record is logged, and the log line and count are written first.
func RecordCloudAccess(ctx *security.RequestContext, a CloudAccess) {
	outcome := "ok"
	if a.Err != nil {
		outcome = "error"
	}
	hasRun := a.WorkflowRunID != ""

	var tenantID, userID string
	if sc := ctx.GetSecurityContext(); sc != nil {
		tenantID = sc.GetTenantId()
		userID = sc.GetUserId()
	}

	// The logger already carries tenantId, userId and accountId.
	ctx.GetLogger().Info("cloud access",
		"route", a.Route,
		"caller", a.Caller,
		"workflow_id", a.WorkflowID,
		"workflow_run_id", a.WorkflowRunID,
		"trigger", a.Trigger,
		"outcome", outcome,
		"commands", len(a.Commands),
	)

	if cloudAccessCounter != nil {
		cloudAccessCounter.Add(ctx.GetContext(), 1, metric.WithAttributes(
			attribute.String("route", a.Route),
			attribute.String("caller", CallerLabel(a.Caller)),
			attribute.Bool("run", hasRun),
			attribute.String("trigger", TriggerLabel(a.Trigger)),
			attribute.String("outcome", outcome),
		))
	}

	if !storesRow(a) {
		return
	}

	attr := cloudAccessAttr(a, userID)
	if a.Err != nil {
		attr["error_message"] = a.Err.Error()
	}
	attr = redactEventAttr(attr)
	// The Audit Log's detail view shows event_state, so it carries who asked,
	// for which run, and why it failed. Commands have their own tab.
	state := make(map[string]any, len(attr))
	for k, v := range attr {
		if k != "commands" {
			state[k] = v
		}
	}
	stateJSON, err := json.Marshal(state)
	if err != nil {
		stateJSON = []byte(a.Route)
	}

	eventType, action := EventTypeCliExecute, EventActionExecute
	if a.Route == RouteCliCredentials {
		eventType, action = EventTypeCliCredentials, EventActionRead
	}
	status := EventStatusSuccess
	if a.Err != nil {
		status = EventStatusFailure
	}
	row := ResourceActionAudit{
		UserID:        userID,
		TenantID:      tenantID,
		AccountID:     a.AccountID,
		EventTime:     time.Now().UTC(),
		EventCategory: EventCategoryCloudCommand,
		EventType:     eventType,
		EventState:    string(stateJSON),
		EventActor:    EventActorCloudCollector,
		EventTarget:   a.AccountID,
		EventAction:   action,
		EventStatus:   status,
		EventAttr:     attr,
	}
	if err := insertCloudAccess(row); err != nil {
		ctx.GetLogger().Error("audit: could not store cloud access record", "route", a.Route, "error", err)
	}
}

// cloudAccessAttr holds who asked and for which run, for every stored record,
// including execute_cli_batch's own.
func cloudAccessAttr(a CloudAccess, userID string) map[string]any {
	attr := map[string]any{
		"route":  a.Route,
		"caller": a.Caller,
	}
	if a.WorkflowID != "" {
		attr["workflow_id"] = a.WorkflowID
	}
	if a.WorkflowRunID != "" {
		attr["workflow_run_id"] = a.WorkflowRunID
	}
	if a.Trigger != "" {
		attr["trigger"] = a.Trigger
	}
	// user_id is a uuid column. A caller that names no user is recorded as
	// "admin", which the column cannot take, so the claim is kept here.
	if userID != "" && !isUUID(userID) {
		attr["claimed_user_id"] = userID
	}
	if len(a.Commands) > 0 {
		attr["commands"] = commandEntries(a)
	}
	if a.DurationSeconds > 0 {
		attr["duration_seconds"] = a.DurationSeconds
	}
	return attr
}

// commandEntries stores commands in the shape LogCliBatchCommand writes and
// the Audit Log's Command tab reads: {command, status, error}.
func commandEntries(a CloudAccess) []CommandExecutionResult {
	entries := make([]CommandExecutionResult, 0, len(a.Commands))
	for _, c := range a.Commands {
		entry := CommandExecutionResult{Command: c, Status: CommandStatusSuccess}
		if a.Err != nil {
			entry.Status = CommandStatusFailed
			entry.Error = a.Err.Error()
		}
		entries = append(entries, entry)
	}
	return entries
}

func isUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}

// uuidOrNil is valueOrNil for uuid columns: a value the column cannot take is
// stored as NULL rather than failing the insert.
func uuidOrNil(s string) any {
	if !isUUID(s) {
		return nil
	}
	return s
}

func insertAuditRow(row ResourceActionAudit) error {
	attrJSON, err := json.Marshal(row.EventAttr)
	if err != nil {
		attrJSON = []byte("{}")
	}
	dbm, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return fmt.Errorf("audit: failed to get database manager: %w", err)
	}
	_, err = dbm.Exec(`
		INSERT INTO audit (
			user_id, tenant_id, account_id, event_time, event_category, event_type,
			event_prev_state, event_state, event_actor, event_target, event_action,
			event_status, transaction_id, event_attr
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14
		)`,
		uuidOrNil(row.UserID),
		row.TenantID,
		row.AccountID,
		row.EventTime,
		row.EventCategory,
		row.EventType,
		row.EventPrevState,
		row.EventState,
		row.EventActor,
		row.EventTarget,
		row.EventAction,
		row.EventStatus,
		row.TransactionID,
		string(attrJSON),
	)
	if err != nil {
		return fmt.Errorf("audit: failed to insert record: %w", err)
	}
	return nil
}
