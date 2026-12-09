package alertrule

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/security"
)

// SolarWindsAlertRuleSource manages alert rules in SolarWinds Observability.
//
// What it can and cannot do is dictated by the API, not by what is implemented
// so far:
//
//   - Reads are by id only. SolarWinds ships no list, search or enumerate
//     operation, and /v1/tfproxy allowlists exactly the operations its Terraform
//     provider ships — so there is nothing to allowlist. This type therefore
//     does NOT implement AlertRuleLister, and must not: an alert Nudgebee has
//     never seen fire cannot be discovered at all, and deletion reconciliation
//     is impossible. See solarwinds_graphql.go.
//   - An id is learned when an alert fires. Every webhook delivery carries
//     alertDefinitionId, which the SolarWinds webhook parser records as the
//     rule's external_rule_id.
//
// Stateless and zero-value usable, because getAlertRuleSource returns a fresh
// &SolarWindsAlertRuleSource{} per call.
type SolarWindsAlertRuleSource struct{}

// solarWindsRequestTimeout is deliberately below the proxy's own ~60s ceiling.
// /v1/tfproxy answers a document it does not recognise by hanging until it 504s,
// so a framing regression surfaces as a named client timeout in 30s rather than
// as a request thread parked for a minute.
const solarWindsRequestTimeout = 30 * time.Second

// solarWindsGraphQLRequest is the request body shape. A struct rather than a map
// so field order is deterministic — the allowlist is byte-sensitive about the
// document, and there is no reason to hand it a body that varies between calls.
type solarWindsGraphQLRequest struct {
	OperationName string `json:"operationName"`
	Query         string `json:"query"`
	Variables     any    `json:"variables"`
}

// solarWindsAlertAction is one notification attached to an alert.
//
// This is the field a careless update destroys: AlertDefinitionInput is a full
// replace, so an update built without carrying these over removes the alert's
// paging. Reading it is what makes a non-destructive update possible.
type solarWindsAlertAction struct {
	ConfigurationIDs      []string `json:"configurationIds"`
	Type                  string   `json:"type"`
	ReceivingType         string   `json:"receivingType"`
	IncludeDetails        bool     `json:"includeDetails"`
	ResendIntervalSeconds int      `json:"resendIntervalSeconds"`
}

// SolarWindsAlertDefinition is one alert as SolarWinds holds it.
//
// The field set is not a choice: it is whatever the allowlisted
// getAlertDefinitionById document selects, and it cannot be extended without a
// document SolarWinds' own provider ships. FlatCondition is kept as raw JSON
// because it is a node graph keyed by uuid rather than the conditions[] array
// the Terraform resource exposes — translating it is not needed to display a
// rule, and guessing at it would be the wrong thing to do on a full-replace API.
type SolarWindsAlertDefinition struct {
	ID                  string                  `json:"id"`
	Name                string                  `json:"name"`
	Description         string                  `json:"description"`
	Severity            string                  `json:"severity"`
	Enabled             bool                    `json:"enabled"`
	RunbookLink         string                  `json:"runbookLink"`
	TriggerDelaySeconds int                     `json:"triggerDelaySeconds"`
	NoDataResetSeconds  int                     `json:"noDataResetSeconds"`
	TriggerResetActions bool                    `json:"triggerResetActions"`
	TargetEntityTypes   []string                `json:"targetEntityTypes"`
	ConditionType       string                  `json:"conditionType"`
	Actions             []solarWindsAlertAction `json:"actions"`
	FlatCondition       json.RawMessage         `json:"flatCondition"`
}

// GetAlertRule reads one alert from SolarWinds by its id.
func (s *SolarWindsAlertRuleSource) GetAlertRule(ctx *security.RequestContext, accountId, externalRuleId string) (*ExternalAlertRule, error) {
	definition, err := s.getAlertDefinition(ctx, accountId, externalRuleId)
	if err != nil {
		return nil, err
	}
	return solarWindsDefinitionToExternalRule(definition), nil
}

// getAlertDefinition resolves the account's SolarWinds credentials and fetches
// the raw definition, which is what an update needs in order to preserve the
// fields it is not changing.
func (s *SolarWindsAlertRuleSource) getAlertDefinition(ctx *security.RequestContext, accountId, externalRuleId string) (*SolarWindsAlertDefinition, error) {
	if strings.TrimSpace(externalRuleId) == "" {
		return nil, fmt.Errorf("solarwinds: an alert id is required; SolarWinds cannot be searched by name")
	}

	conn, err := getSolarWindsConfigs(ctx, accountId)
	if err != nil {
		return nil, err
	}
	return fetchSolarWindsAlertDefinition(conn, externalRuleId)
}

// fetchSolarWindsAlertDefinition reads one alert for an already-resolved
// connection. Split from getAlertDefinition so the fetch can be exercised
// against a real organisation without a database (see the liveSolarWinds test)
// and against an httptest server without a data center.
// solarWindsEndpoint resolves the GraphQL endpoint for a connection. A
// package-level seam so tests can point the read at an httptest server without a
// real data center, mirroring solarWindsDoGET in observability/solarwinds_logs.go.
var solarWindsEndpoint = func(conn solarWindsConn) string { return conn.graphQLURL() }

func fetchSolarWindsAlertDefinition(conn solarWindsConn, externalRuleId string) (*SolarWindsAlertDefinition, error) {
	if strings.TrimSpace(externalRuleId) == "" {
		return nil, fmt.Errorf("solarwinds: an alert id is required; SolarWinds cannot be searched by name")
	}

	var response struct {
		Data struct {
			AlertQueries struct {
				AlertDefinitions struct {
					AlertDefinitions []SolarWindsAlertDefinition `json:"alertDefinitions"`
				} `json:"alertDefinitions"`
			} `json:"alertQueries"`
		} `json:"data"`
	}
	if err := solarWindsGraphQL(solarWindsEndpoint(conn), conn.APIToken, swoOpGetAlertDefinitionByID,
		map[string]any{"id": externalRuleId}, &response); err != nil {
		return nil, err
	}

	definitions := response.Data.AlertQueries.AlertDefinitions.AlertDefinitions
	if len(definitions) == 0 {
		// Distinct from a transport failure, and not retryable: the alert was
		// deleted in SolarWinds and Nudgebee's copy is stale.
		return nil, fmt.Errorf("solarwinds: alert %s no longer exists in SolarWinds", externalRuleId)
	}
	return &definitions[0], nil
}

// solarWindsDefinitionToExternalRule maps a SolarWinds alert onto the shape the
// alert-rule layer speaks.
//
// Query is left empty on purpose. SolarWinds expresses its condition as a node
// graph (flatCondition), not as a query string, and inventing a PromQL-looking
// rendering of it would put a value in the field that cannot be written back.
// ProviderConfig carries the SolarWinds-specific truth instead.
func solarWindsDefinitionToExternalRule(definition *SolarWindsAlertDefinition) *ExternalAlertRule {
	configurationIDs := []string{}
	resendIntervalSeconds := 0
	for _, action := range definition.Actions {
		configurationIDs = append(configurationIDs, action.ConfigurationIDs...)
		if action.ResendIntervalSeconds > resendIntervalSeconds {
			resendIntervalSeconds = action.ResendIntervalSeconds
		}
	}

	annotations := map[string]string{"summary": definition.Name}
	if definition.Description != "" {
		annotations["description"] = definition.Description
	}
	if definition.RunbookLink != "" {
		annotations["runbook"] = definition.RunbookLink
	}

	return &ExternalAlertRule{
		ExternalRuleId: definition.ID,
		Name:           definition.Name,
		AlertType:      "metric",
		Severity:       normalizeSolarWindsSeverity(definition.Severity),
		Duration:       solarWindsDurationString(definition.TriggerDelaySeconds),
		Annotations:    annotations,
		Labels:         map[string]string{"severity": normalizeSolarWindsSeverity(definition.Severity)},
		Enabled:        definition.Enabled,
		ProviderConfig: map[string]any{
			"condition_type":          definition.ConditionType,
			"target_entity_types":     definition.TargetEntityTypes,
			"trigger_delay_seconds":   definition.TriggerDelaySeconds,
			"no_data_reset_seconds":   definition.NoDataResetSeconds,
			"trigger_reset_actions":   definition.TriggerResetActions,
			"notification_ids":        configurationIDs,
			"resend_interval_seconds": resendIntervalSeconds,
		},
	}
}

// normalizeSolarWindsSeverity maps a SolarWinds severity onto the values
// event_rule_severity accepts. Unknown values become warning rather than being
// passed through, so a row never carries a severity the UI cannot render.
func normalizeSolarWindsSeverity(severity string) string {
	switch strings.ToUpper(strings.TrimSpace(severity)) {
	case "CRITICAL", "FATAL", "ERROR":
		return "critical"
	case "INFO", "INFORMATIONAL":
		return "info"
	default:
		return "warning"
	}
}

// solarWindsDurationString renders seconds as the Prometheus-style string the
// alert-rule layer uses elsewhere. Zero stays "0": SolarWinds really does mean
// "fire on the first breach", and rendering that as "" would read as unknown.
func solarWindsDurationString(seconds int) string {
	if seconds <= 0 {
		return "0"
	}
	if seconds%60 == 0 {
		return fmt.Sprintf("%dm", seconds/60)
	}
	return fmt.Sprintf("%ds", seconds)
}

// solarWindsGraphQL posts one allowlisted operation and decodes its response.
//
// Takes the endpoint and token rather than a solarWindsConn so the transport can
// be exercised against an httptest server without a database or a real data
// center — the same reason cubeAPMAdminRequest takes its config by value.
func solarWindsGraphQL(endpoint, apiToken, operationName string, variables any, out any) error {
	document, held := swoAlertDocuments[operationName]
	if !held {
		// Not a user-facing condition: it means code asked for an operation whose
		// document was never captured. Only the allowlisted set can be sent.
		return fmt.Errorf("solarwinds: no allowlisted GraphQL document for operation %q", operationName)
	}

	body := solarWindsGraphQLRequest{
		OperationName: operationName,
		Query:         document,
		Variables:     variables,
	}

	resp, err := common.HttpPost(endpoint,
		common.HttpWithHeaders(map[string]string{
			"Authorization": "Bearer " + apiToken,
			"Content-Type":  "application/json",
			"Accept":        "application/json",
		}),
		common.HttpWithJsonBody(body),
		common.HttpWithTimeout(solarWindsRequestTimeout),
	)
	if err != nil {
		return solarWindsTransportError(operationName, err)
	}
	defer func() { _ = resp.Body.Close() }()

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("solarwinds: failed to read the response to %s: %w", operationName, err)
	}
	if resp.StatusCode != http.StatusOK {
		return solarWindsStatusError(operationName, resp.StatusCode, responseBody)
	}

	// GraphQL answers a logical failure with HTTP 200 and an errors array, so
	// this check is what separates success from failure — not the status code.
	var envelope struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(responseBody, &envelope); err != nil {
		return fmt.Errorf("solarwinds: failed to parse the response to %s: %w", operationName, err)
	}
	if len(envelope.Errors) > 0 {
		return fmt.Errorf("solarwinds: %s failed: %s", operationName, envelope.Errors[0].Message)
	}

	if err := json.Unmarshal(responseBody, out); err != nil {
		return fmt.Errorf("solarwinds: failed to parse the %s result: %w", operationName, err)
	}
	return nil
}

// solarWindsTransportError names the framing as a likely cause of a timeout,
// because that is how /v1/tfproxy behaves when it does not recognise a document.
func solarWindsTransportError(operationName string, err error) error {
	if strings.Contains(err.Error(), "context deadline exceeded") || strings.Contains(err.Error(), "Timeout") {
		return fmt.Errorf("solarwinds: %s did not answer within %s, which is how /v1/tfproxy behaves "+
			"when a GraphQL document is sent without its framing newlines: %w",
			operationName, solarWindsRequestTimeout, err)
	}
	return fmt.Errorf("solarwinds: %s failed: %w", operationName, err)
}

// solarWindsStatusError turns a status code into something that names the real
// cause, so the allowlist case is not mistaken for a credentials problem.
func solarWindsStatusError(operationName string, statusCode int, body []byte) error {
	text := string(body)
	if len(text) > 500 {
		text = text[:500] + "…"
	}

	switch {
	case statusCode == http.StatusForbidden && strings.Contains(text, "GraphQL request is not allowed"):
		return fmt.Errorf("solarwinds: %s was rejected by the /v1/tfproxy allowlist, not by the "+
			"credentials. The allowlist matches the GraphQL document byte for byte, so the copy in "+
			"solarwinds_graphql.go has drifted from what SolarWinds accepts. This is not a "+
			"configuration problem: HTTP %d: %s", operationName, statusCode, text)
	case statusCode == http.StatusUnauthorized:
		return fmt.Errorf("solarwinds: %s was refused — check the integration's api_token: HTTP %d: %s",
			operationName, statusCode, text)
	case statusCode == http.StatusForbidden:
		return fmt.Errorf("solarwinds: %s was refused — the api_token may be an Ingestion token rather "+
			"than an API Access token: HTTP %d: %s", operationName, statusCode, text)
	default:
		return fmt.Errorf("solarwinds: %s failed with HTTP %d: %s", operationName, statusCode, text)
	}
}

// ---------------------------------------------------------------------------
// AlertRuleSource — writes switch an alert on or off, and nothing else
// ---------------------------------------------------------------------------

// errSolarWindsOnlyEnable is returned for any write other than switching an
// alert on or off. Changing the condition or the trigger delay is not offered:
// the condition is a node graph Nudgebee only holds a flattened copy of, and
// the update replaces the whole definition, so anything not read back exactly
// would be lost.
var errSolarWindsOnlyEnable = fmt.Errorf(
	"solarwinds: only switching an alert on or off is supported; change its condition in SolarWinds")

var errSolarWindsEnabledUnchanged = errors.New("the write was accepted but the alert's enabled flag did not change")

// solarWindsWritableNodeTypes are the condition node types a read is known to
// carry in full, proven by a no-op write against a real organisation (see the
// liveSolarWinds test). The write input has fields the allowlisted read cannot
// return — fallbackValue and logGroupIds on a node, entityGroupIds and
// timeRangeSeconds on an entity filter — so an alert built from any other node
// type may hold one of them, and writing it back would silently drop it.
//
// Proven 2026-11-01 on the na-01 dev organisation: all 15 of its alerts are
// built from exactly these four (a comparison of an aggregated metric with a
// constant), and an off/on round trip left every one of their fields unchanged.
//
// The write is built from a read moments earlier, so an edit made in SolarWinds
// between the two is overwritten; the re-read then reports it as a difference.
var solarWindsWritableNodeTypes = map[string]bool{
	"binaryOperator":      true,
	"aggregationOperator": true,
	"metricField":         true,
	"constantValue":       true,
}

// solarWindsWritableConditionTypes is the same guard one level up: a log alert
// keeps its log groups in logGroupIds, which cannot be read.
var solarWindsWritableConditionTypes = map[string]bool{"ENTITY_METRIC": true}

// solarWindsComparedFields are the definition fields a write must leave as they
// were. enabled is the one field a write changes, and is checked on its own.
var solarWindsComparedFields = []string{
	"name", "description", "severity", "runbookLink", "templateId",
	"triggerDelaySeconds", "noDataResetSeconds", "triggerResetActions",
	"targetEntityTypes", "conditionType", "actions", "flatCondition",
}

func (s *SolarWindsAlertRuleSource) CreateAlertRule(ctx *security.RequestContext, config AlertRuleConfig) (*AlertRuleResult, error) {
	return nil, fmt.Errorf("solarwinds: creating an alert from Nudgebee is not supported; create it in SolarWinds")
}

// DeleteAlertRule is refused rather than implemented: Nudgebee switches a
// customer's alert off, it never deletes one.
func (s *SolarWindsAlertRuleSource) DeleteAlertRule(ctx *security.RequestContext, accountId string, externalRuleId string) error {
	return fmt.Errorf("solarwinds: deleting an alert from Nudgebee is not supported; switch it off instead")
}

// UpdateAlertRule switches an alert on or off in SolarWinds.
//
// Read-merge-write: SolarWinds' update replaces the whole definition, and
// Nudgebee's own row is a lossy copy (no notification actions, a flattened
// condition), so the write is built from the alert as SolarWinds holds it right
// now with only enabled changed. The alert is then read again and the write is
// reported as failed if anything else moved.
func (s *SolarWindsAlertRuleSource) UpdateAlertRule(ctx *security.RequestContext, externalRuleId string, config AlertRuleConfig) (*AlertRuleResult, error) {
	enable, err := solarWindsRequestedEnabled(config)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(externalRuleId) == "" {
		return nil, fmt.Errorf("solarwinds: an alert id is required; SolarWinds cannot be searched by name")
	}
	conn, err := getSolarWindsConfigs(ctx, config.AccountId)
	if err != nil {
		return nil, err
	}
	return setSolarWindsAlertEnabled(conn, externalRuleId, enable)
}

// solarWindsRequestedEnabled extracts the one change a write may carry: SetEnabled
// for a disable/enable, or the recorded "enabled" of an earlier write to undo it.
func solarWindsRequestedEnabled(config AlertRuleConfig) (bool, error) {
	if config.SetEnabled != nil {
		return *config.SetEnabled, nil
	}
	if previous, ok := config.Restore["enabled"].(bool); ok {
		return previous, nil
	}
	return false, errSolarWindsOnlyEnable
}

// setSolarWindsAlertEnabled is UpdateAlertRule for an already-resolved
// connection, so it can run against a real organisation without a database.
func setSolarWindsAlertEnabled(conn solarWindsConn, externalRuleId string, enable bool) (*AlertRuleResult, error) {
	before, err := fetchSolarWindsAlertDefinitionRaw(conn, externalRuleId)
	if err != nil {
		return nil, err
	}
	var wasEnabled bool
	if err := json.Unmarshal(before["enabled"], &wasEnabled); err != nil {
		return nil, fmt.Errorf("solarwinds: alert %s has no readable enabled flag: %w", externalRuleId, err)
	}
	result := &AlertRuleResult{
		ExternalRuleId: externalRuleId,
		Status:         "updated",
		Previous:       map[string]any{"enabled": wasEnabled},
	}
	if wasEnabled == enable {
		// Already in the requested state: no write, so nothing can be lost.
		return result, nil
	}

	input, err := solarWindsDefinitionInput(before)
	if err != nil {
		return nil, fmt.Errorf("solarwinds: alert %s cannot be changed safely: %w", externalRuleId, err)
	}
	input["enabled"] = enable

	var response json.RawMessage
	if err := solarWindsGraphQL(solarWindsEndpoint(conn), conn.APIToken, swoOpUpdateAlertDefinition,
		map[string]any{"definition": input, "updateAlertDefinitionId": externalRuleId}, &response); err != nil {
		return nil, err
	}

	// From here the write has been accepted, so the result comes back with any
	// error: the switch landed, and a caller recording it must not be told otherwise.
	after, err := fetchSolarWindsAlertDefinitionRaw(conn, externalRuleId)
	if err != nil {
		return result, fmt.Errorf("solarwinds: alert %s was written but could not be read back to check it: %w", externalRuleId, err)
	}
	if err := solarWindsCheckOnlyEnabledChanged(before, after, enable); err != nil {
		if !errors.Is(err, errSolarWindsEnabledUnchanged) {
			return result, fmt.Errorf("solarwinds: alert %s: %w", externalRuleId, err)
		}
		return nil, fmt.Errorf("solarwinds: alert %s: %w", externalRuleId, err)
	}
	return result, nil
}

// fetchSolarWindsAlertDefinitionRaw reads one alert keeping every field exactly
// as SolarWinds returned it, nulls included, because the write is built from it.
func fetchSolarWindsAlertDefinitionRaw(conn solarWindsConn, externalRuleId string) (map[string]json.RawMessage, error) {
	var response struct {
		Data struct {
			AlertQueries struct {
				AlertDefinitions struct {
					AlertDefinitions []map[string]json.RawMessage `json:"alertDefinitions"`
				} `json:"alertDefinitions"`
			} `json:"alertQueries"`
		} `json:"data"`
	}
	if err := solarWindsGraphQL(solarWindsEndpoint(conn), conn.APIToken, swoOpGetAlertDefinitionByID,
		map[string]any{"id": externalRuleId}, &response); err != nil {
		return nil, err
	}
	definitions := response.Data.AlertQueries.AlertDefinitions.AlertDefinitions
	if len(definitions) == 0 {
		return nil, fmt.Errorf("solarwinds: alert %s no longer exists in SolarWinds", externalRuleId)
	}
	return definitions[0], nil
}

// solarWindsDefinitionInputFields are the AlertDefinitionInput fields that the
// read returns under the same name and shape, so they are copied unchanged.
// condition is built from flatCondition separately; conditionType and
// targetEntityTypes are not part of the input (SolarWinds derives them).
var solarWindsDefinitionInputFields = []string{
	"actions", "description", "enabled", "name", "noDataResetSeconds",
	"runbookLink", "severity", "templateId", "triggerDelaySeconds", "triggerResetActions",
}

// solarWindsDefinitionInput converts a raw read into AlertDefinitionInput.
func solarWindsDefinitionInput(definition map[string]json.RawMessage) (map[string]any, error) {
	var conditionType string
	_ = json.Unmarshal(definition["conditionType"], &conditionType)
	if !solarWindsWritableConditionTypes[conditionType] {
		return nil, fmt.Errorf("its condition type %q has not been proven to survive a write", conditionType)
	}

	input := map[string]any{}
	for _, field := range solarWindsDefinitionInputFields {
		if value, ok := definition[field]; ok {
			input[field] = value
		}
	}
	condition, err := solarWindsConditionInput(definition["flatCondition"])
	if err != nil {
		return nil, err
	}
	input["condition"] = condition
	return input, nil
}

type solarWindsFlatLink struct {
	Name   string   `json:"name"`
	Values []string `json:"values"`
}

type solarWindsFlatNode struct {
	ID    string                     `json:"id"`
	Links []solarWindsFlatLink       `json:"links"`
	Value map[string]json.RawMessage `json:"value"`
}

// solarWindsConditionInput turns the read's flatCondition into the write's
// condition list. The two describe the same graph: the read links a node to its
// operands through links[{name:"operands"}], the write through operandIds, and
// the node's own fields sit under value on the read and at the top on the write.
//
// Node ids differ in kind, not just name: the read returns uuids (minted afresh
// on every read), while the input takes integers local to the request
// (measured: a uuid id fails with `Int cannot represent non-integer value`). So
// each node is numbered by its position and operands are rewritten to match.
func solarWindsConditionInput(raw json.RawMessage) ([]map[string]any, error) {
	var nodes []solarWindsFlatNode
	if err := json.Unmarshal(raw, &nodes); err != nil {
		return nil, fmt.Errorf("its condition could not be parsed: %w", err)
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("it has no condition")
	}
	localID := make(map[string]int, len(nodes))
	for i, node := range nodes {
		localID[node.ID] = i + 1
	}

	out := make([]map[string]any, 0, len(nodes))
	for _, node := range nodes {
		var nodeType string
		_ = json.Unmarshal(node.Value["type"], &nodeType)
		if !solarWindsWritableNodeTypes[nodeType] {
			return nil, fmt.Errorf("its condition has a %q node, which has not been proven to survive a write", nodeType)
		}

		input := map[string]any{"id": localID[node.ID]}
		var operands []int
		for _, link := range node.Links {
			if link.Name != "operands" {
				return nil, fmt.Errorf("its condition links nodes by %q, which is not understood", link.Name)
			}
			for _, operand := range link.Values {
				id, ok := localID[operand]
				if !ok {
					return nil, fmt.Errorf("its condition refers to a missing node %q", operand)
				}
				operands = append(operands, id)
			}
		}
		if operands != nil {
			input["operandIds"] = operands
		}
		for key, value := range node.Value {
			if isJSONNull(value) {
				continue
			}
			if key == "metricFilter" {
				filter, err := solarWindsMetricFilterInput(value)
				if err != nil {
					return nil, err
				}
				input[key] = filter
				continue
			}
			input[key] = value
		}
		out = append(out, input)
	}
	return out, nil
}

type solarWindsFlatFilter struct {
	ID    string                     `json:"id"`
	Links []solarWindsFlatLink       `json:"links"`
	Value map[string]json.RawMessage `json:"value"`
}

// solarWindsMetricFilterInput rebuilds the filter tree the write takes
// (AlertFilterExpressionInput.children) from the flat list the read returns.
func solarWindsMetricFilterInput(raw json.RawMessage) (map[string]any, error) {
	var filters []solarWindsFlatFilter
	if err := json.Unmarshal(raw, &filters); err != nil {
		return nil, fmt.Errorf("its metric filter could not be parsed: %w", err)
	}
	if len(filters) == 0 {
		return nil, nil
	}

	byID := map[string]solarWindsFlatFilter{}
	isChild := map[string]bool{}
	for _, filter := range filters {
		byID[filter.ID] = filter
		for _, link := range filter.Links {
			if link.Name != "children" {
				return nil, fmt.Errorf("its metric filter links expressions by %q, which is not understood", link.Name)
			}
			for _, child := range link.Values {
				isChild[child] = true
			}
		}
	}
	var roots []string
	for _, filter := range filters {
		if !isChild[filter.ID] {
			roots = append(roots, filter.ID)
		}
	}
	if len(roots) != 1 {
		return nil, fmt.Errorf("its metric filter has %d roots, expected one", len(roots))
	}

	var build func(id string, depth int) (map[string]any, error)
	build = func(id string, depth int) (map[string]any, error) {
		filter, ok := byID[id]
		if !ok || depth > len(filters) {
			return nil, fmt.Errorf("its metric filter refers to a missing or cyclic expression %q", id)
		}
		node := map[string]any{}
		for key, value := range filter.Value {
			if !isJSONNull(value) {
				node[key] = value
			}
		}
		var children []map[string]any
		for _, link := range filter.Links {
			for _, childID := range link.Values {
				child, err := build(childID, depth+1)
				if err != nil {
					return nil, err
				}
				children = append(children, child)
			}
		}
		if len(children) > 0 {
			node["children"] = children
		}
		return node, nil
	}
	return build(roots[0], 0)
}

// solarWindsCheckOnlyEnabledChanged compares a read taken before a write with
// one taken after it. A difference is reported, not repaired: the write cannot
// be undone with the same conversion that caused it.
func solarWindsCheckOnlyEnabledChanged(before, after map[string]json.RawMessage, enable bool) error {
	var nowEnabled bool
	if err := json.Unmarshal(after["enabled"], &nowEnabled); err != nil || nowEnabled != enable {
		return errSolarWindsEnabledUnchanged
	}
	var changed []string
	for _, field := range solarWindsComparedFields {
		same := jsonEquivalent(before[field], after[field])
		if field == "flatCondition" {
			same = solarWindsSameCondition(before[field], after[field])
		}
		if !same {
			changed = append(changed, field)
		}
	}
	if len(changed) > 0 {
		return fmt.Errorf("the alert was switched %s, but SolarWinds now reports a different %s than before; "+
			"check the alert in SolarWinds", map[bool]string{true: "on", false: "off"}[enable], strings.Join(changed, ", "))
	}
	return nil
}

// solarWindsSameCondition compares two flatConditions by structure: each node's
// fields and its operands in order, starting from the root. Node ids are left
// out because SolarWinds mints new ones on every read.
func solarWindsSameCondition(a, b json.RawMessage) bool {
	left, errA := solarWindsConditionTree(a)
	right, errB := solarWindsConditionTree(b)
	if errA != nil || errB != nil {
		return false
	}
	return reflect.DeepEqual(left, right)
}

// solarWindsConditionTree renders a flatCondition as a tree with no ids.
func solarWindsConditionTree(raw json.RawMessage) (any, error) {
	var nodes []solarWindsFlatNode
	if err := json.Unmarshal(raw, &nodes); err != nil {
		return nil, err
	}
	byID := map[string]solarWindsFlatNode{}
	isOperand := map[string]bool{}
	for _, node := range nodes {
		byID[node.ID] = node
		for _, link := range node.Links {
			for _, operand := range link.Values {
				isOperand[operand] = true
			}
		}
	}
	var roots []string
	for _, node := range nodes {
		if !isOperand[node.ID] {
			roots = append(roots, node.ID)
		}
	}
	if len(roots) != 1 {
		return nil, fmt.Errorf("condition has %d roots", len(roots))
	}

	var build func(id string, depth int) (any, error)
	build = func(id string, depth int) (any, error) {
		node, ok := byID[id]
		if !ok || depth > len(nodes) {
			return nil, fmt.Errorf("condition refers to a missing or cyclic node %q", id)
		}
		out := map[string]any{}
		for key, value := range node.Value {
			if isJSONNull(value) {
				continue
			}
			if key == "metricFilter" {
				filter, err := solarWindsMetricFilterInput(value)
				if err != nil {
					return nil, err
				}
				// The filter's leaves are still raw bytes (kept raw for the write);
				// decode them so formatting differences don't count as a change.
				value, err = json.Marshal(filter)
				if err != nil {
					return nil, err
				}
			}
			var decoded any
			if err := json.Unmarshal(value, &decoded); err != nil {
				return nil, err
			}
			out[key] = decoded
		}
		var operands []any
		for _, link := range node.Links {
			for _, operand := range link.Values {
				child, err := build(operand, depth+1)
				if err != nil {
					return nil, err
				}
				operands = append(operands, child)
			}
		}
		out["operands"] = operands
		return out, nil
	}
	return build(roots[0], 0)
}

func isJSONNull(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null"
}

// jsonEquivalent compares two JSON values by meaning rather than by bytes, so
// key order and whitespace do not count as a change.
func jsonEquivalent(a, b json.RawMessage) bool {
	if isJSONNull(a) || isJSONNull(b) {
		return isJSONNull(a) == isJSONNull(b)
	}
	var left, right any
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return string(a) == string(b)
	}
	return reflect.DeepEqual(left, right)
}
