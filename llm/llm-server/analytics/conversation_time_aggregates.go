package analytics

import (
	"fmt"
	"time"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
)

// EventDetailsRetrievalTitle is excluded from productivity aggregates because
// it represents an internal event lookup, not a user-facing investigation.
// Mirrors the constant used by the frontend troubleshoot summary widget.
const EventDetailsRetrievalTitle = "Event details retrieval by ID"

// EventDetailsRetrievalTitlePrefix covers the same internal lookup under its
// other title, which appends the event id and so can never match an exact
// string. That id also makes the title UUID-bearing, so an EventScoped rollup
// counted these lookups as investigations until this prefix was excluded.
const EventDetailsRetrievalTitlePrefix = "Get the details of Event with id"

type ConversationTimeAggregatesRequest struct {
	AccountIds []string `json:"account_ids"`
	UserId     string   `json:"user_id"`

	// StartDate / EndDate are inclusive bounds on llm_conversations.created_at
	// (RFC3339) — when the work started, not when the row was last touched.
	// The frontend supplies UTC ISO timestamps for the window it is showing.
	StartDate string `json:"start_date" validate:"required"`
	EndDate   string `json:"end_date" validate:"required"`

	// Sources scopes to specific ConversationSource values (e.g.
	// ["Investigation"] for the auto tab, ["UserInvestigation"] for manual).
	// Empty includes all sources.
	Sources []string `json:"sources,omitempty"`

	// EventScoped narrows to conversations whose title contains a UUID,
	// matching the auto-investigation tab semantics in groupings_v2.
	EventScoped bool `json:"event_scoped,omitempty"`

	// TimeZone is the viewer's IANA zone, for the off-hours share. Empty is UTC.
	TimeZone string `json:"time_zone,omitempty"`
}

// ConversationTimeAggregatesResponse exposes both the rolled-up time numbers
// and the productivity tunables so the frontend renders consistent values
// without owning either source of truth.
type ConversationTimeAggregatesResponse struct {
	CompletedCount              int     `json:"completed_count"`
	TotalCount                  int     `json:"total_count"`
	TotalWallTimeSeconds        float64 `json:"total_wall_time_seconds"`
	TotalAgentActiveTimeSeconds float64 `json:"total_agent_active_time_seconds"`
	TotalToolTimeSeconds        float64 `json:"total_tool_time_seconds"`

	// What the completed conversations did with SOPs, how long their first run took, and the thumbs given on
	// alert investigations: see ConversationTimeAggregates.
	SopFoundCount         int     `json:"sop_found_count"`
	SopFollowedCount      int     `json:"sop_followed_count"`
	MedianSecondsToSop    float64 `json:"median_seconds_to_sop"`
	FirstRunMeasuredCount int     `json:"first_run_measured_count"`
	MedianFirstRunSeconds float64 `json:"median_first_run_seconds"`
	HelpfulVotes          int     `json:"helpful_votes"`
	NotHelpfulVotes       int     `json:"not_helpful_votes"`
	FixProposedCount      int     `json:"fix_proposed_count"`
	PickupMeasuredCount   int     `json:"pickup_measured_count"`
	MedianPickupSeconds   float64 `json:"median_pickup_seconds"`
	// When the alert's automatic investigation had its root cause: see ConversationTimeAggregates.
	RootCauseMeasuredCount int     `json:"root_cause_measured_count"`
	MedianRootCauseSeconds float64 `json:"median_root_cause_seconds"`
	// Checks, data sources and off-hours share of the completed conversations: see ConversationTimeAggregates.
	ChecksTotal      int     `json:"checks_total"`
	MedianChecks     float64 `json:"median_checks"`
	SourcesTwoPlus   int     `json:"sources_two_plus"`
	SourcesThreePlus int     `json:"sources_three_plus"`
	OffHoursCount    int     `json:"off_hours_count"`
	OffHoursTimeZone string  `json:"off_hours_time_zone"`
	// Alerts against incidents on the accounts that use incidents: see ConversationTimeAggregates.
	AlertsReceived    int `json:"alerts_received"`
	AlertsDuplicate   int `json:"alerts_duplicate"`
	AlertsLowPriority int `json:"alerts_low_priority"`
	IncidentsOpened   int `json:"incidents_opened"`

	// How started investigations ended, how runs started, and what was done about the fixes: see
	// ConversationTimeAggregates.
	FailedCount             int             `json:"failed_count"`
	InterruptedCount        int             `json:"interrupted_count"`
	LapsedCount             int             `json:"lapsed_count"`
	FailureReasons          []FailureReason `json:"failure_reasons"`
	RunsAutomatic           int             `json:"runs_automatic"`
	RunsOnView              int             `json:"runs_on_view"`
	RunsRerun               int             `json:"runs_rerun"`
	RunsRunbook             int             `json:"runs_runbook"`
	RunsTotal               int             `json:"runs_total"`
	FixStepsRun             int             `json:"fix_steps_run"`
	FixStepsSucceeded       int             `json:"fix_steps_succeeded"`
	FixVerdictFixed         int             `json:"fix_verdict_fixed"`
	FixVerdictNotFixed      int             `json:"fix_verdict_not_fixed"`
	FixVerdictUnclear       int             `json:"fix_verdict_unclear"`
	FixVerdictClearedBefore int             `json:"fix_verdict_cleared_before"`
	FixPRsRaised            int             `json:"fix_prs_raised"`
	FixPRsMerged            int             `json:"fix_prs_merged"`

	// ManualBaselineMinutes is the assumed time a human investigator would
	// spend per task; productivity = (baseline - avg AI time) / baseline.
	ManualBaselineMinutes int `json:"manual_baseline_minutes"`

	// EngineerHourlyRateUsd converts saved hours into the cost-saved widget.
	EngineerHourlyRateUsd float64 `json:"engineer_hourly_rate_usd"`
}

// HandleConversationTimeAggregatesApi rolls up wall / agent-active / tool
// time across many conversations for the troubleshoot dashboard. It
// intentionally returns raw seconds plus the productivity tunables — the
// frontend still renders averages and percentages, but it no longer owns the
// arithmetic on raw conversation timestamps.
func HandleConversationTimeAggregatesApi(ctx *security.RequestContext, request ConversationTimeAggregatesRequest) (ConversationTimeAggregatesResponse, error) {
	startDate, err := time.Parse(time.RFC3339, request.StartDate)
	if err != nil {
		return ConversationTimeAggregatesResponse{}, fmt.Errorf("HandleConversationTimeAggregatesApi: invalid start_date: %w", err)
	}
	endDate, err := time.Parse(time.RFC3339, request.EndDate)
	if err != nil {
		return ConversationTimeAggregatesResponse{}, fmt.Errorf("HandleConversationTimeAggregatesApi: invalid end_date: %w", err)
	}

	// Shared with the other cost/usage dashboard handlers.
	accountIDs, err := resolveAccessibleAccounts(ctx, request.AccountIds, "ai_conversations")
	if err != nil {
		return ConversationTimeAggregatesResponse{}, fmt.Errorf("HandleConversationTimeAggregatesApi: %w", err)
	}

	filter := ConversationTimeAggregatesFilter{
		AccountIDs:            accountIDs,
		StartDate:             startDate,
		EndDate:               endDate,
		Sources:               request.Sources,
		ExcludedTitles:        []string{EventDetailsRetrievalTitle},
		ExcludedTitlePrefixes: []string{EventDetailsRetrievalTitlePrefix},
		EventScoped:           request.EventScoped,
		TimeZone:              request.TimeZone,
		TenantID:              ctx.GetSecurityContext().GetTenantId(),
	}

	aggregates, err := GetStore().GetConversationTimeAggregates(filter)
	if err != nil {
		return ConversationTimeAggregatesResponse{}, err
	}

	return ConversationTimeAggregatesResponse{
		CompletedCount:              aggregates.CompletedCount,
		TotalCount:                  aggregates.TotalCount,
		TotalWallTimeSeconds:        aggregates.TotalWallTimeSeconds,
		TotalAgentActiveTimeSeconds: aggregates.TotalAgentActiveTimeSeconds,
		TotalToolTimeSeconds:        aggregates.TotalToolTimeSeconds,
		SopFoundCount:               aggregates.SopFoundCount,
		SopFollowedCount:            aggregates.SopFollowedCount,
		MedianSecondsToSop:          aggregates.MedianSecondsToSop,
		FirstRunMeasuredCount:       aggregates.FirstRunMeasuredCount,
		MedianFirstRunSeconds:       aggregates.MedianFirstRunSeconds,
		HelpfulVotes:                aggregates.HelpfulVotes,
		NotHelpfulVotes:             aggregates.NotHelpfulVotes,
		FixProposedCount:            aggregates.FixProposedCount,
		PickupMeasuredCount:         aggregates.PickupMeasuredCount,
		MedianPickupSeconds:         aggregates.MedianPickupSeconds,
		RootCauseMeasuredCount:      aggregates.RootCauseMeasuredCount,
		MedianRootCauseSeconds:      aggregates.MedianRootCauseSeconds,
		ChecksTotal:                 aggregates.ChecksTotal,
		MedianChecks:                aggregates.MedianChecks,
		SourcesTwoPlus:              aggregates.SourcesTwoPlus,
		SourcesThreePlus:            aggregates.SourcesThreePlus,
		OffHoursCount:               aggregates.OffHoursCount,
		OffHoursTimeZone:            aggregates.OffHoursTimeZone,
		AlertsReceived:              aggregates.AlertsReceived,
		AlertsDuplicate:             aggregates.AlertsDuplicate,
		AlertsLowPriority:           aggregates.AlertsLowPriority,
		IncidentsOpened:             aggregates.IncidentsOpened,
		FailedCount:                 aggregates.FailedCount,
		InterruptedCount:            aggregates.InterruptedCount,
		LapsedCount:                 aggregates.LapsedCount,
		FailureReasons:              aggregates.FailureReasons,
		RunsAutomatic:               aggregates.RunsAutomatic,
		RunsOnView:                  aggregates.RunsOnView,
		RunsRerun:                   aggregates.RunsRerun,
		RunsRunbook:                 aggregates.RunsRunbook,
		RunsTotal:                   aggregates.RunsTotal,
		FixStepsRun:                 aggregates.FixStepsRun,
		FixStepsSucceeded:           aggregates.FixStepsSucceeded,
		FixVerdictFixed:             aggregates.FixVerdictFixed,
		FixVerdictNotFixed:          aggregates.FixVerdictNotFixed,
		FixVerdictUnclear:           aggregates.FixVerdictUnclear,
		FixVerdictClearedBefore:     aggregates.FixVerdictClearedBefore,
		FixPRsRaised:                aggregates.FixPRsRaised,
		FixPRsMerged:                aggregates.FixPRsMerged,
		ManualBaselineMinutes:       config.Config.ProductivityManualBaselineMinutes,
		EngineerHourlyRateUsd:       config.Config.ProductivityEngineerHourlyRateUsd,
	}, nil
}
