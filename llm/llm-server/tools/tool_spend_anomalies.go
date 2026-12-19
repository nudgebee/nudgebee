package tools

import (
	"fmt"
	"sort"

	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
)

func init() {
	core.RegisterNBToolFactory(ToolSpendAnomalies, func(accountId string) (core.NBTool, error) {
		return SpendAnomaliesTool{}, nil
	})
}

const ToolSpendAnomalies = "spend_anomalies"

// spendAnomaliesLimit matches the tab's read: a tenant has a handful, so a full page means the list was cut.
const spendAnomaliesLimit = 5000

// SpendAnomaliesTool lists the spend anomalies the FinOps tab marks: open, or
// marked expected in the last 14 days, from anomaly_spend_markers_v2. Read-only.
type SpendAnomaliesTool struct{}

func (t SpendAnomaliesTool) Name() string             { return ToolSpendAnomalies }
func (t SpendAnomaliesTool) GetType() core.NBToolType { return core.NBToolTypeTool }

func (t SpendAnomaliesTool) Description() string {
	return "The spend anomalies the FinOps tab marks: each open anomaly, and each one marked expected in the last 14 days with its reason, " +
		"per account or per service, with the day it began and the event to triage it on. Use for 'which spend anomalies are open?' " +
		"and 'was this spike expected?'. For the anomaly's statistics (baseline, z-score) use anomaly_execute."
}

func (t SpendAnomaliesTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"scope": {
				Type: core.ToolSchemaTypeString,
				Description: "'account' (default): the conversation's account, or the account named by target. " +
					"'all_accounts': every active account the user can read, as the tab shows them.",
				Enum: []any{spendForecastScopeAccount, spendForecastScopeAllAccounts},
			},
		},
		Required: []string{},
	}
}

// InferToolRequestType classifies this tool as read-only so it can be parallelized safely.
func (t SpendAnomaliesTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeRead, nil
}

type spendAnomalyMarker struct {
	AccountID    string `json:"account_id"`
	AccountName  string `json:"account_name,omitempty"`
	Level        string `json:"level"`
	Name         string `json:"name"`
	Marker       string `json:"marker"`
	StartDate    string `json:"start_date,omitempty"`
	AcceptedAt   string `json:"marked_expected_at,omitempty"`
	AcceptReason string `json:"expected_reason,omitempty"`
	EventID      string `json:"event_id,omitempty"`
}

type spendAnomaliesResult struct {
	Scope    string               `json:"scope"`
	Open     int                  `json:"open"`
	Expected int                  `json:"expected"`
	Markers  []spendAnomalyMarker `json:"markers"`
	Note     string               `json:"note"`
}

const spendAnomaliesNote = "marker=anomaly is open; marker=expected was marked expected in the last 14 days, with the person's reason. " +
	"level=account names the account; level=service names the service. start_date is the first unusual day. These are the markers the FinOps tab shows for this month; it shows none for a past month."

func (t SpendAnomaliesTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	nbCtx = nbCtx.ForTarget()
	scope, msg := finopsResolveScope(nbCtx, input.Arguments, ToolSpendAnomalies)
	if msg != "" {
		return finopsError(msg), nil
	}
	accounts, err := finopsAccounts(nbCtx, scope.AccountID)
	if err != nil {
		return finopsError(fmt.Sprintf("could not read the accounts: %s", err.Error())), nil
	}
	out := spendAnomaliesResult{Scope: scope.Scope, Markers: []spendAnomalyMarker{}, Note: scope.Note + spendAnomaliesNote}
	if len(accounts) == 0 {
		out.Note = scope.Note + "No active account in scope, so no markers."
		return finopsJSON(out)
	}
	names := map[string]string{}
	for _, a := range accounts {
		names[a.ID] = a.Name
	}
	rows, err := finopsRows(nbCtx, "anomaly_spend_markers_v2", map[string]any{
		"columns": []string{"id", "account_id", "anomaly_type", "name", "marker", "start_date", "accepted_at", "accept_reason", "event_id"},
		"where":   map[string]any{"account_id": finopsAccountFilter(finopsAccountIDs(accounts))},
		"limit":   spendAnomaliesLimit,
	})
	if err == nil && len(rows) >= spendAnomaliesLimit {
		err = fmt.Errorf("more than %d markers", spendAnomaliesLimit-1)
	}
	if err != nil {
		return finopsError(fmt.Sprintf("could not read spend anomalies: %s. If it says the user lacks permission, tell the user that anomalies need the Anomalies permission.", err.Error())), nil
	}
	for _, row := range rows {
		m := spendAnomalyMarker{
			AccountID:    finopsString(row, "account_id"),
			Level:        "service",
			Name:         finopsString(row, "name"),
			Marker:       "anomaly",
			StartDate:    finopsString(row, "start_date"),
			AcceptedAt:   finopsString(row, "accepted_at"),
			AcceptReason: finopsString(row, "accept_reason"),
			EventID:      finopsString(row, "event_id"),
		}
		m.AccountName = names[m.AccountID]
		if finopsString(row, "anomaly_type") == "CloudSpendAccount" {
			m.Level = "account"
		}
		if finopsString(row, "marker") == "expected" {
			m.Marker = "expected"
			out.Expected++
		} else {
			out.Open++
		}
		out.Markers = append(out.Markers, m)
	}
	// Open ones first, then the most recent start.
	sort.SliceStable(out.Markers, func(a, b int) bool {
		if out.Markers[a].Marker != out.Markers[b].Marker {
			return out.Markers[a].Marker == "anomaly"
		}
		return out.Markers[a].StartDate > out.Markers[b].StartDate
	})
	if len(out.Markers) == 0 {
		out.Note = scope.Note + "No open spend anomaly, and none marked expected in the last 14 days."
	}
	return finopsJSON(out)
}
