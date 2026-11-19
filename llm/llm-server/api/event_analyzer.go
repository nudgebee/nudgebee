package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/llm/agents"
	"nudgebee/llm/agents/core"
	"nudgebee/llm/budget"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/events"
	"nudgebee/llm/knowledge"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/prompts"
	"nudgebee/llm/security"
	"nudgebee/llm/security/egressfilter"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
	"nudgebee/llm/workspace"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// eventAnalysisWorkerPool handles asynchronous event analysis tasks
var eventAnalysisWorkerPool *common.WorkerPool
var eventAnalysisWorkerPoolOnce sync.Once

// maxAnnotationRCAFormatBytes caps the length of an `rca_format` value pulled
// from an alert annotation (#29896). A misconfigured rule could otherwise
// inject an arbitrarily large blob into the RCA prompt, blowing token cost
// and pushing other context out of the window. Account-level `rca_format`
// (set via the admin API) is unaffected.
const maxAnnotationRCAFormatBytes = 4096

func getEventAnalysisWorkerPool() *common.WorkerPool {
	eventAnalysisWorkerPoolOnce.Do(func() {
		eventAnalysisWorkerPool = common.NewWorkerPool("event_analysis", config.Config.EventAnalysisWorkerCount, config.Config.EventAnalysisQueueSize)
	})
	return eventAnalysisWorkerPool
}

func init() {
	getEventAnalysisWorkerPool()
}

type EventAnalysisRequest struct {
	EventId         string `json:"event_id" mapstructure:"required" validate:"required"`
	AccountId       string `json:"account_id" mapstructure:"required" validate:"required"`
	UserId          string `json:"user_id"`
	Regenerate      bool   `json:"regenerate"`
	UpdateEvidences bool   `json:"update_evidences"`
	Source          string `json:"source"`
	// TaskToken, when non-empty, identifies a Temporal workflow activity
	// (in runbook-server) that is suspended waiting for this investigation
	// to finish. After the analysis pipeline reaches a terminal state,
	// processTroubleshootingEventFromMq publishes a completion envelope
	// carrying this token so runbook-server can resume the activity via
	// CompleteActivity. Empty when the request did not originate from a
	// workflow.
	TaskToken string `json:"task_token,omitempty"`
	// Trigger and TriggeredBy record how this run started and who started it.
	// Set by the server at each entry point, never accepted from a caller.
	Trigger     events.AnalysisTrigger `json:"-" mapstructure:"-"`
	TriggeredBy string                 `json:"-" mapstructure:"-"`
	// run is the investigation run the pipeline is on, with the remediation loop on (set by
	// analyzeEventUsingAgentsAndUpdateDb; zero otherwise): its stage turns carry it and stage recovery reads only it.
	run events.EventRun
	// previousConversation is the alert's conversation this run archived (rotateAlertConversation), named on its
	// stage turns; "" when it did not.
	previousConversation string
}

type EventRCAAnalysisRequest struct {
	LegacyAnalysisID string `json:"-"`
	AttemptID        string `json:"-" mapstructure:"-"` // Internal claim identity; never accepted from HTTP.
	EventId          string `json:"event_id" mapstructure:"required" validate:"required"`
	AccountId        string `json:"account_id" mapstructure:"required" validate:"required"`
	UserId           string `json:"user_id"`
	Regenerate       bool   `json:"regenerate"`
	Generate         bool   `json:"generate"`
	// StartedByPerson marks an RCA asked for over HTTP, and TriggeredBy is that
	// person; an investigation this RCA has to re-run is labelled with them.
	// Server-set only; recovery leaves both empty so it never relabels a run.
	StartedByPerson bool   `json:"-" mapstructure:"-"`
	TriggeredBy     string `json:"-" mapstructure:"-"`
}

type GetRCAFormatRequest struct {
	AccountId string `json:"account_id" mapstructure:"required" validate:"required"`
	UserId    string `json:"user_id"`
}

type SetRCAFormatRequest struct {
	AccountId string `json:"account_id" mapstructure:"required" validate:"required"`
	UserId    string `json:"user_id"`
	Format    string `json:"format"`
}

type RCAFormatResponse struct {
	Format    string `json:"format"`
	IsDefault bool   `json:"is_default"`
	// DefaultFormat is always the built-in template, regardless of whether the
	// account has a custom format stored. The settings editor uses it to offer
	// "start from the Nudgebee default" without shipping its own copy of the text.
	DefaultFormat string `json:"default_format"`
}

type EventAnalysisResponse struct {
	EventFingerprint    string `json:"event_fingerprint"`
	RelatedEventId      string `json:"related_event_id"`
	EventId             string `json:"event_id"`
	EventAggregationKey string `json:"event_aggregation_key"`
	Analysis            string `json:"analysis"`
	Summary             string `json:"summary"`
	Investigation       string `json:"investigation"`
	Status              string `json:"status"`
	// StatusReason carries the failure detail for a FAILED analysis. Empty
	// for non-failed states. UI uses this to render an inline reason next to
	// the "Failed" badge instead of leaving users guessing why a run failed.
	StatusReason string `json:"status_reason,omitempty"`
	// GeneratedAt is the newest write timestamp among the rows assembled into
	// this response. Nil when no stored row exists yet.
	// A pointer rather than a bare time.Time because `omitempty` does not omit
	// a zero struct, which would serialize as year 0001.
	GeneratedAt         *time.Time                `json:"generated_at,omitempty"`
	RCAVersions         []events.RCAReportVersion `json:"rca_versions,omitempty"`
	RCAReportID         string                    `json:"rca_report_id,omitempty"`
	AttemptedAt         *time.Time                `json:"attempted_at,omitempty"`
	AnalysisVersions    []EventAnalysisVersion    `json:"analysis_versions,omitempty"`
	TaskStatuses        map[string]string         `json:"task_statuses,omitempty"`
	CodeAnalysisEnabled bool                      `json:"code_analysis_enabled"`
	RcaEnabled          bool                      `json:"rca_enabled"`
	// Outdated is set on a COMPLETED RCA response when any of its input rows
	// (summary, investigation, log analysis) was updated after the RCA report
	// was generated — i.e. the report no longer reflects the latest findings.
	Outdated bool `json:"outdated,omitempty"`
	// FormatSource reports which RCA format level would apply for this event:
	// "rule" (rca_format annotation), "account" (settings editor) or "default".
	FormatSource  string              `json:"format_source,omitempty"`
	FileDetails   EventLogFileDetails `json:"file_details"`
	SourceDetails map[string]any      `json:"source_details"`
	SourceUpdates map[string]any      `json:"source_updates"`

	// Additional fields for code analysis
	Title          string            `json:"title,omitempty"`
	Description    string            `json:"description,omitempty"`
	ErrorMessage   string            `json:"error_message,omitempty"`
	OriginalCode   string            `json:"original_code,omitempty"`
	FixedCode      string            `json:"fixed_code,omitempty"`
	GitDiff        string            `json:"git_diff,omitempty"`
	CommitHash     string            `json:"commit_hash,omitempty"`
	Author         string            `json:"author,omitempty"`
	CommitDate     string            `json:"commit_date,omitempty"`
	PRList         []PullRequestInfo `json:"pr_list,omitempty"`
	Commits        []CommitInfo      `json:"commits,omitempty"`
	AutomatedFixPR PullRequestInfo   `json:"automated_fix_pr,omitempty"`

	// DetailedResponse is an enriched markdown summary combining summary + investigation + log analysis.
	// Falls back to Summary when empty.
	DetailedResponse string `json:"detailed_response,omitempty"`

	// Pipeline status fields — expose review/build/fix details
	RootCauseAnalysis  string         `json:"root_cause_analysis,omitempty"`
	ConfidenceScore    string         `json:"confidence_score,omitempty"`
	ExecutionStatus    string         `json:"execution_status,omitempty"`
	ExecutionSummary   string         `json:"execution_summary,omitempty"`
	FilesModified      any            `json:"files_modified,omitempty"`
	VerificationPassed any            `json:"verification_passed,omitempty"`
	PRCreationStatus   string         `json:"pr_creation_status,omitempty"`
	PRCreationReason   string         `json:"pr_creation_reason,omitempty"`
	Review             map[string]any `json:"review,omitempty"`
	BuildVerification  map[string]any `json:"build_verification,omitempty"`
	FailureSummary     string         `json:"failure_summary,omitempty"`

	// Trigger is how this event's current run started (events.AnalysisTrigger),
	// and TriggeredByName who started it; empty when not recorded.
	Trigger         string `json:"trigger,omitempty"`
	TriggeredByName string `json:"triggered_by_name,omitempty"`
}

// EventAnalysisVersion is one complete historical incident-analysis response
// assembled from the existing event_log_analysis rows.
type EventAnalysisVersion struct {
	ID          string          `json:"id"`
	EventID     string          `json:"event_id"`
	Status      string          `json:"status"`
	GeneratedAt time.Time       `json:"generated_at"`
	Data        json.RawMessage `json:"data,omitempty"`
	// Trigger is how this version's run started (events.AnalysisTrigger) and
	// TriggeredBy the user who started it; both empty when not recorded.
	Trigger     string `json:"trigger,omitempty"`
	TriggeredBy string `json:"triggered_by,omitempty"`
	// TriggeredByName is the display name of TriggeredBy, when known.
	TriggeredByName string `json:"triggered_by_name,omitempty"`
}

func attachEventAnalysisVersions(ctx *security.RequestContext, repo *events.EventAnalysisRepository, accountID string, response *EventAnalysisResponse) {
	// How the event's current run started, so a run still in progress can show it.
	if trigger, name, err := repo.GetAnalysisTrigger(ctx, response.EventId); err == nil {
		response.Trigger, response.TriggeredByName = trigger, name
	}
	storedVersions, err := repo.ListCompletedEventAnalysisVersions(ctx, response.EventFingerprint, accountID, response.EventAggregationKey)
	if err != nil || len(storedVersions) == 0 {
		return
	}
	response.AnalysisVersions = make([]EventAnalysisVersion, 0, len(storedVersions))
	for _, version := range storedVersions {
		analysisVersion, buildErr := buildStoredEventAnalysisVersion(response, version)
		if buildErr != nil {
			ctx.GetLogger().Warn("analyzer: failed to marshal mapped analysis version", "error", buildErr, "event_id", version.EventID)
			continue
		}
		response.AnalysisVersions = append(response.AnalysisVersions, analysisVersion)
	}
}

func buildStoredEventAnalysisVersion(current *EventAnalysisResponse, version events.EventAnalysisEventVersion) (EventAnalysisVersion, error) {
	mappedResponse := EventAnalysisResponse{}
	if version.Analysis != "" {
		// Log-analysis rows already contain the structured metadata used by the
		// complete incident view. Hydrate it without calling the live generation
		// endpoint, which could regenerate historical events.
		_ = json.Unmarshal([]byte(version.Analysis), &mappedResponse)
	}
	mappedResponse.EventId = version.EventID
	mappedResponse.RelatedEventId = version.RelatedEventID
	mappedResponse.EventFingerprint = current.EventFingerprint
	mappedResponse.EventAggregationKey = current.EventAggregationKey
	if mappedResponse.Analysis == "" {
		mappedResponse.Analysis = version.Analysis
	}
	mappedResponse.Summary = version.Summary
	mappedResponse.Investigation = version.Investigation
	mappedResponse.DetailedResponse = version.DetailedResponse
	mappedResponse.Status = string(events.AnalysisStatusCompleted)
	mappedResponse.GeneratedAt = &version.GeneratedAt
	mappedResponse.AnalysisVersions = nil
	mappedResponse.TaskStatuses = map[string]string{
		string(events.AnalysisTypeSummary):          string(events.AnalysisStatusCompleted),
		string(events.AnalysisTypeInvestigation):    string(events.AnalysisStatusCompleted),
		string(events.AnalysisTypeLog):              string(events.AnalysisStatusCompleted),
		string(events.AnalysisTypeDetailedResponse): string(events.AnalysisStatusCompleted),
	}
	payload, err := json.Marshal(mappedResponse)
	if err != nil {
		return EventAnalysisVersion{}, err
	}
	return EventAnalysisVersion{
		ID:      fmt.Sprintf("event-%s-%d", version.EventID, version.VersionRank),
		EventID: version.EventID, Status: string(events.AnalysisStatusCompleted), GeneratedAt: version.GeneratedAt, Data: payload,
		Trigger: version.Trigger, TriggeredBy: version.TriggeredBy, TriggeredByName: version.TriggeredByName,
	}, nil
}

type PullRequestInfo struct {
	Number    int    `json:"number,omitempty"`
	Title     string `json:"title,omitempty"`
	Author    string `json:"author,omitempty"`
	URL       string `json:"url,omitempty"`
	State     string `json:"state,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	MergedAt  string `json:"merged_at,omitempty"`
}

type CommitInfo struct {
	Hash    string `json:"hash,omitempty"`
	Author  string `json:"author,omitempty"`
	Date    string `json:"date,omitempty"`
	Message string `json:"message,omitempty"`
	Changes string `json:"changes,omitempty"`
}

type EventLogFileDetail struct {
	FilePath   string `json:"file_path,omitempty"`
	Filename   string `json:"file_name,omitempty"`
	LineNumber int    `json:"line_number,omitempty"`
}
type EventLogFileDetails struct {
	Files []EventLogFileDetail `json:"files,omitempty"`
}

// CleanupEventAnalysisResources stops the event analysis worker pool gracefully
func CleanupEventAnalysisResources() {
	if eventAnalysisWorkerPool != nil {
		eventAnalysisWorkerPool.Stop()
	}
}

func handleAnalysisApis(r *gin.Engine, tracer trace.Tracer, meter metric.Meter) {
	groupV2 := r.Group("/v1/analyze")

	groupV2.POST("/event/log", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("event_analyzer")
		processEventAnalysis(c, tracer, meter)
	})

	groupV2.POST("/event", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("event_analyzer")
		processEventAnalysis(c, tracer, meter)
	})

	// Similar past incidents below a completed report (#42424): get reads the stored search, generate starts one.
	groupV2.POST("/event/similar-incidents", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("similar_incidents_get")
		serveSimilarIncidents(c, tracer, meter, HandleGetSimilarIncidentsApi)
	})

	groupV2.POST("/event/similar-incidents/generate", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("similar_incidents_generate")
		serveSimilarIncidents(c, tracer, meter, HandleGenerateSimilarIncidentsApi)
	})

	groupV2.POST("/remediation/generate", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("remediation_generate")
		processRemediationGenerate(c, tracer, meter)
	})

	groupV2.POST("/remediation/get", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("remediation_get")
		processRemediationGet(c, tracer, meter)
	})

	groupV2.POST("/remediation/plan", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("remediation_plan")
		processRemediationPlanRequest(c, tracer, meter)
	})

	groupV2.POST("/remediation/execute", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("remediation_execute")
		processRemediationExecute(c, tracer, meter)
	})

	groupV2.POST("/remediation/thread/sync", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("remediation_thread_sync")
		processRemediationThreadSync(c, tracer, meter)
	})

	groupV2.POST("/event/rca", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("event_analyzer")
		var request EventRCAAnalysisRequest
		var actionRequest ActionRequest
		err := c.ShouldBindJSON(&actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}
		actionRequestPayload := actionRequest.Input
		if v, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = v
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		logger := slog.With("account_id", request.AccountId, "event_id", request.EventId, "user_id", request.UserId)
		context, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(500, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		if request.UserId == "" {
			request.UserId = context.GetSecurityContext().GetUserId()
		}
		request.UserId = attributionUserId(context.GetSecurityContext(), request.UserId)

		// Check if user has access to account
		if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
			!granted(context.GetSecurityContext(), request.AccountId, moduleAiRca, "Read", "Write") {
			c.JSON(403, BuildApiResponse(nil, []error{
				errors.New(errorUserAccessMessage),
			}))
			return
		}

		if request.UserId == "" {
			request.UserId = context.GetSecurityContext().GetUserId()
		}
		_, request.TriggeredBy = httpAnalysisOrigin(request.Regenerate, "", request.UserId)
		request.StartedByPerson = true
		context, err = asSystemUserForVisitingSuperAdmin(context)
		if err != nil {
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		executeEventRCAAnalysis(context, request, c)
	})

	groupV2.POST("/event/rca/format_get", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("get_rca_format")
		var request GetRCAFormatRequest
		var actionRequest ActionRequest
		if err := c.ShouldBindJSON(&actionRequest); err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if v, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = v
		}
		if err := common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}

		logger := slog.With("account_id", request.AccountId)
		context, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}

		if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
			!granted(context.GetSecurityContext(), request.AccountId, moduleAiRca, "Read", "Write") {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		dbManager, err := common.GetDatabaseManager(common.Metastore)
		if err != nil {
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}

		eventAnalysisRepo := events.NewEventAnalysisRepository(dbManager)
		format, err := eventAnalysisRepo.GetAccountRCAFormat(context, request.AccountId)
		if err != nil {
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}

		isDefault := false
		if format == "" {
			format = agents.DefaultPostmortemFormat
			isDefault = true
		}

		c.JSON(200, BuildApiResponse(RCAFormatResponse{
			Format:        format,
			IsDefault:     isDefault,
			DefaultFormat: agents.DefaultPostmortemFormat,
		}, nil))
	})

	groupV2.POST("/event/rca/format_save", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("save_rca_format")
		var request SetRCAFormatRequest
		var actionRequest ActionRequest
		if err := c.ShouldBindJSON(&actionRequest); err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if v, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = v
		}
		if err := common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}

		logger := slog.With("account_id", request.AccountId)
		context, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}

		// Require write access to update format
		if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeUpdate) &&
			!grantedWrite(context.GetSecurityContext(), request.AccountId, moduleAiRca) {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		dbManager, err := common.GetDatabaseManager(common.Metastore)
		if err != nil {
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}

		eventAnalysisRepo := events.NewEventAnalysisRepository(dbManager)
		err = eventAnalysisRepo.SetAccountRCAFormat(context, request.AccountId, request.Format)
		if err != nil {
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}

		responseFormat := request.Format
		isDefault := false
		if responseFormat == "" {
			responseFormat = agents.DefaultPostmortemFormat
			isDefault = true
		}

		c.JSON(200, BuildApiResponse(RCAFormatResponse{
			Format:        responseFormat,
			IsDefault:     isDefault,
			DefaultFormat: agents.DefaultPostmortemFormat,
		}, nil))
	})

}

func processEventAnalysis(c *gin.Context, tracer trace.Tracer, meter metric.Meter) {
	var request EventAnalysisRequest
	var actionRequest ActionRequest
	err := c.ShouldBindJSON(&actionRequest)
	if err != nil {
		slog.Error(errorBindingMessage, "error", err)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{
				Message: err.Error(),
			},
		}))
		return
	}

	actionRequestPayload := actionRequest.Input
	if v, ok := actionRequestPayload["request"].(map[string]any); ok {
		actionRequestPayload = v
	}
	err = common.DecodeMapToStruct(actionRequestPayload, &request)
	if err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{
				Message: err.Error(),
			},
		}))
		return
	}

	logger := slog.With("account_id", request.AccountId, "event_id", request.EventId, "user_id", request.UserId)
	context, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
	if err != nil {
		c.JSON(500, BuildApiResponse(nil, []error{
			common.Error{
				Message: err.Error(),
			},
		}))
		return
	}

	if request.UserId == "" {
		request.UserId = context.GetSecurityContext().GetUserId()
	}
	request.UserId = attributionUserId(context.GetSecurityContext(), request.UserId)

	if request.UserId == "" || request.AccountId == "" || request.EventId == "" {
		slog.Error("analyzer: userId, accountId and eventId are required", "user_id", request.UserId, "account_id", request.AccountId, "event_id", request.EventId)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{
				Message: "userId, accountId and eventId are required",
			},
		}))
		return
	}

	// Check if user has access to account
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiGeneration, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{
			errors.New(errorUserAccessMessage),
		}))
		return
	}

	if request.UserId == "" {
		request.UserId = context.GetSecurityContext().GetUserId()
	}
	request.Trigger, request.TriggeredBy = httpAnalysisOrigin(request.Regenerate, request.Source, request.UserId)
	context, err = asSystemUserForVisitingSuperAdmin(context)
	if err != nil {
		c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	executeEventInvestigation(context, request, c)
}

// httpAnalysisOrigin classifies an analysis asked for over HTTP: a regenerate is a
// re-run, the Slack / Teams button arrives as an instant notification, and any
// other request means someone viewed the alert. userId is recorded as the person
// who asked unless it is the system user.
func httpAnalysisOrigin(regenerate bool, source, userId string) (events.AnalysisTrigger, string) {
	if userId == security.GetSystemUserId() {
		userId = ""
	}
	switch {
	case regenerate:
		return events.AnalysisTriggerRerun, userId
	case source == string(core.ConversationSourceInstantNotification):
		return events.AnalysisTriggerNotification, userId
	default:
		return events.AnalysisTriggerOnView, userId
	}
}

// startFreshStagesForRerun keeps the previous run's finished stage rows when an
// explicit re-run starts (see StartFreshStages). On failure the re-run
// proceeds as before, updating those rows in place.
func startFreshStagesForRerun(ctx *security.RequestContext, repo *events.EventAnalysisRepository, eventId, fingerprint, accountId, aggKey string, stages ...events.EventAnalysisType) {
	if err := repo.StartFreshStages(ctx, eventId, fingerprint, accountId, aggKey, stages...); err != nil {
		ctx.GetLogger().Warn("analyzer: failed to keep previous run's results; re-run will overwrite them", "error", err, "event_id", eventId)
	}
}

// recordAnalysisTrigger stamps the run just claimed with how it started. It is
// bookkeeping only, so a failure is logged and never stops the analysis.
func recordAnalysisTrigger(ctx *security.RequestContext, repo *events.EventAnalysisRepository, request EventAnalysisRequest) {
	if err := repo.SetAnalysisTrigger(ctx, request.EventId, request.Trigger, request.TriggeredBy); err != nil {
		ctx.GetLogger().Warn("analyzer: failed to record analysis trigger", "error", err, "event_id", request.EventId)
	}
}

// shouldAttributeToSystemUser reports whether an event analysis run must be
// attributed to the system user rather than the caller's own identity.
// regenerate is the one signal that reliably means a human asked for this
// (set only by the UI's "Regenerate" action, see RCACard.js). Everything
// else — first-time analyses auto-triggered on event ingestion, and any
// implicit re-trigger, e.g. a plain page view silently retrying a previously
// failed analysis that produced no output — is automated, not user-driven,
// and must not get tagged with whichever operator's session happened to be
// open when it ran (#35805).
func shouldAttributeToSystemUser(existingAnalysis *events.EventAnalysis, regenerate bool) bool {
	return existingAnalysis == nil || !regenerate
}

// isLiveFailure reports whether an existing analysis is a FAILED verdict still
// inside the freshness bound, and therefore worth serving to the caller as-is.
//
// Freshness-gated for the same reason the COMPLETED check is. A FAILED row past
// the bound is a verdict nobody should still be shown: ungated, the `anyFailed`
// early return in executeEventInvestigation fires on every subsequent request
// forever, and the only way to clear a stale failure is an explicit regenerate.
//
// The retry this enables cannot run hot. Every writer that records a failure
// sets updated_at=NOW() (event_analyzer_repository.go:676, :689, :733), so a
// re-failed run immediately reads as fresh and the attempt after it has to wait
// out the whole window.
func isLiveFailure(repo *events.EventAnalysisRepository, analysis *events.EventAnalysis) bool {
	return analysis != nil &&
		analysis.Status == string(events.AnalysisStatusFailed) &&
		!repo.IsAnalysisStale(analysis.UpdatedAt)
}

// shouldForceFreshAnalysis reports whether this request must run as a
// regenerate — what the UI's "Refresh investigation" button sends — so the
// event gets its own live run instead of a related event's analysis. That
// applies when the account turned off reuse_related, or the event is in one of
// its always_fresh_namespaces, and the event has never been analysed. Only the
// first request forces: once the claim binds the event to its own run, later
// requests (UI polling, MQ re-fires) reuse it. Lookup errors fall back to
// normal reuse rather than failing the request.
func shouldForceFreshAnalysis(ctx *security.RequestContext, repo *events.EventAnalysisRepository, eventId, accountId string) bool {
	settings := repo.Settings()
	if settings.ReusesRelated() && len(settings.AlwaysFreshNamespaces) == 0 {
		return false
	}
	if settings.ReusesRelated() {
		namespace, err := repo.GetEventNamespace(ctx, eventId, accountId)
		if err != nil || !settings.IsAlwaysFresh(namespace) {
			return false
		}
	}
	analysed, err := repo.HasAnalysisMapping(ctx, eventId)
	if err != nil || analysed {
		return false
	}
	ctx.GetLogger().Info("analyzer: forcing fresh analysis per account settings", "event_id", eventId, "account_id", accountId)
	return true
}

// bindStagesToEvent gives each non-log stage of a forced-fresh event its own
// in-progress row and mapping. Without them, a stage the run never reached
// (e.g. it failed after the log stage) has no mapping, and a later non-forced
// request would read the related event's completed result for it through
// GetEventAnalysis's fingerprint fallback. With stages given, only those are
// bound (the investigation stage binds itself before its agent runs). Errors
// are logged, not returned: the run itself is already claimed and proceeds
// either way.
func bindStagesToEvent(ctx *security.RequestContext, repo *events.EventAnalysisRepository, eventId, fingerprint, accountId, aggKey string, stages ...events.EventAnalysisType) {
	if len(stages) == 0 {
		stages = []events.EventAnalysisType{events.AnalysisTypeSummary, events.AnalysisTypeInvestigation, events.AnalysisTypeDetailedResponse}
	}
	for _, aType := range stages {
		if err := repo.UpsertEventAnalysisInProgress(ctx, eventId, fingerprint, accountId, aggKey, aType); err != nil {
			ctx.GetLogger().Warn("analyzer: failed to bind stage to forced-fresh event", "error", err, "event_id", eventId, "analysis_type", aType)
		}
	}
}

func executeEventInvestigation(ctx *security.RequestContext, request EventAnalysisRequest, c *gin.Context) {
	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if request.UserId == "" || request.AccountId == "" || request.EventId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: "userId, accountId and eventId are required"}}))
		return
	}
	eventAnalysisRepo := events.NewEventAnalysisRepositoryForAccount(ctx, dbManager, request.AccountId)

	ctx.GetLogger().Info("analyzer: fetching event info from database", "event_id", request.EventId)
	eventInfo, err := eventAnalysisRepo.GetEventInfo(ctx, request.EventId, request.AccountId)
	if err != nil {
		if strings.Contains(err.Error(), "event not found") {
			c.JSON(404, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		} else {
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		}
		return
	}

	if eventInfo.Fingerprint == "" {
		ctx.GetLogger().Warn("analyzer: event fingerprint is empty, using event_id as fingerprint", "event_id", request.EventId)
		eventInfo.Fingerprint = request.EventId
	}

	if answerHiddenSessions(c, ctx.GetSecurityContext(), request.AccountId, []string{events.SessionIdPrefixEvent + eventInfo.Fingerprint}, func() {
		c.JSON(404, BuildApiResponse(nil, []error{common.Error{Message: fmt.Errorf("%w - %s", events.ErrEventNotFound, request.EventId).Error()}}))
	}) {
		return
	}

	forcedFresh := !request.Regenerate && shouldForceFreshAnalysis(ctx, eventAnalysisRepo, request.EventId, request.AccountId)
	if forcedFresh {
		request.Regenerate = true
	}

	analysisTypes := []events.EventAnalysisType{events.AnalysisTypeSummary, events.AnalysisTypeInvestigation, events.AnalysisTypeLog, events.AnalysisTypeDetailedResponse}
	var finalResponse EventAnalysisResponse
	finalResponse.EventId = request.EventId
	finalResponse.RelatedEventId = request.EventId
	finalResponse.EventFingerprint = eventInfo.Fingerprint
	finalResponse.EventAggregationKey = eventInfo.AggregationKey
	finalResponse.TaskStatuses = make(map[string]string)

	finalResponse.CodeAnalysisEnabled = true
	finalResponse.RcaEnabled = true // Assuming RCA is generally enabled

	dbAnalyses := make(map[events.EventAnalysisType]*events.EventAnalysis)
	for _, aType := range analysisTypes {
		existingAnalysis, err := eventAnalysisRepo.GetEventAnalysis(ctx, request.EventId, eventInfo.Fingerprint, eventInfo.AggregationKey, request.AccountId, aType)
		if err == nil && existingAnalysis != nil {
			dbAnalyses[aType] = existingAnalysis
		}
	}

	// Backwards compatibility for legacy single-row data
	if dbAnalyses[events.AnalysisTypeLog] != nil && dbAnalyses[events.AnalysisTypeSummary] == nil && dbAnalyses[events.AnalysisTypeInvestigation] == nil {
		legacyStatus := dbAnalyses[events.AnalysisTypeLog].Status
		dbAnalyses[events.AnalysisTypeSummary] = &events.EventAnalysis{
			Status:  legacyStatus,
			Summary: dbAnalyses[events.AnalysisTypeLog].Summary,
		}
		dbAnalyses[events.AnalysisTypeInvestigation] = &events.EventAnalysis{
			Status:  legacyStatus,
			Summary: "", // Leave empty for legacy data to prevent duplicating the summary content
		}
		// DetailedResponse is not available for legacy data; mark it completed with empty content so
		// allCompleted fires correctly. Frontend falls back to Summary when DetailedResponse is empty.
		dbAnalyses[events.AnalysisTypeDetailedResponse] = &events.EventAnalysis{
			Status:  legacyStatus,
			Summary: "",
		}
	}

	allCompleted := true
	anyFailed := false
	anyInProgress := false
	loopOn := events.RemediationLoopOn(request.AccountId)
	waitingReason := ""
	anyStarted := len(dbAnalyses) > 0
	// Newest completed stage's write time; the post-loop staleness check ages
	// it against the event's created_at.
	var latestAnalysisAt time.Time

	// First-time analyses are system-initiated (auto-triggered on event
	// ingestion), not user-driven. Attribute them to the system user so
	// token-usage, audit, and conversation rows don't get tagged with
	// whichever operator happened to hit the API first. Re-analyses
	// (anyStarted == true) keep the caller's identity.
	if !anyStarted {
		request.UserId = security.GetSystemUserId()
	}

	for _, aType := range analysisTypes {
		existingAnalysis := dbAnalyses[aType]
		if existingAnalysis != nil {
			if existingAnalysis.RelatedEventId != "" {
				finalResponse.RelatedEventId = existingAnalysis.RelatedEventId
			}
			finalResponse.TaskStatuses[string(aType)] = existingAnalysis.Status
			if existingAnalysis.Status != string(events.AnalysisStatusCompleted) {
				allCompleted = false
			}
			if existingAnalysis.UpdatedAt.After(latestAnalysisAt) {
				latestAnalysisAt = existingAnalysis.UpdatedAt
			}
			// #37005: the code-fix stage (log_analysis) is excluded from the
			// failure rollup — a declined or failed code fix is not a failure of
			// the investigation itself; the summary and root cause can be complete
			// and correct. Its status still lands in TaskStatuses above.
			if aType != events.AnalysisTypeLog && isLiveFailure(eventAnalysisRepo, existingAnalysis) {
				anyFailed = true
				// Surface the first non-empty failure reason to the UI. If
				// multiple analysis types fail with different reasons, the
				// first one wins — operators can dig into per-task statuses
				// for the rest.
				if finalResponse.StatusReason == "" && existingAnalysis.StatusReason != "" {
					finalResponse.StatusReason = existingAnalysis.StatusReason
				}
			}
			if existingAnalysis.Status == string(events.AnalysisStatusInProgress) {
				anyInProgress = true
				// With the remediation loop on, a waiting investigation says why (parkInvestigation).
				if loopOn && waitingReason == "" {
					waitingReason = existingAnalysis.StatusReason
				}
			}

			// Aggregate data
			if aType == events.AnalysisTypeSummary && existingAnalysis.Summary != "" {
				finalResponse.Summary = existingAnalysis.Summary
			}
			if aType == events.AnalysisTypeInvestigation && existingAnalysis.Summary != "" {
				finalResponse.Investigation = existingAnalysis.Summary
			}
			if aType == events.AnalysisTypeDetailedResponse && existingAnalysis.Summary != "" {
				finalResponse.DetailedResponse = existingAnalysis.Summary
			}
			if aType == events.AnalysisTypeLog && existingAnalysis.Analysis != "" {
				finalResponse.Analysis = existingAnalysis.Analysis
				response2 := EventAnalysisResponse{}
				err = json.Unmarshal([]byte(existingAnalysis.Analysis), &response2)
				if err == nil {
					finalResponse.FileDetails = response2.FileDetails
					finalResponse.SourceDetails = response2.SourceDetails
					finalResponse.SourceUpdates = response2.SourceUpdates
					finalResponse.Title = response2.Title
					finalResponse.Description = response2.Description
					finalResponse.ErrorMessage = response2.ErrorMessage
					finalResponse.OriginalCode = response2.OriginalCode
					finalResponse.FixedCode = response2.FixedCode
					finalResponse.GitDiff = response2.GitDiff
					finalResponse.CommitHash = response2.CommitHash
					finalResponse.Author = response2.Author
					finalResponse.CommitDate = response2.CommitDate
					finalResponse.PRList = response2.PRList
					finalResponse.Commits = response2.Commits
					finalResponse.AutomatedFixPR = response2.AutomatedFixPR
				} else {
					ctx.GetLogger().Warn("failed to unmarshal existing log analysis", "error", err)
				}
			}
		} else {
			allCompleted = false
		}
	}
	if allCompleted {
		reportTime := dbAnalyses[events.AnalysisTypeDetailedResponse].UpdatedAt
		for _, aType := range []events.EventAnalysisType{events.AnalysisTypeSummary, events.AnalysisTypeInvestigation, events.AnalysisTypeLog} {
			if dbAnalyses[aType].UpdatedAt.After(reportTime) {
				allCompleted = false
				break
			}
		}
	}
	if !latestAnalysisAt.IsZero() {
		generatedAt := latestAnalysisAt
		finalResponse.GeneratedAt = &generatedAt
	}

	// One post-loop check on the newest stage (not per-stage in the loop),
	// mirroring the events-list "View Analysis" test in services/query
	// is_investigated: completion_ts >= event.created_at - window. That test
	// hardcodes 24h, so the two diverge for an account with its own
	// reuse_window_hours (event_analysis setting) or a non-default global window.
	if allCompleted && eventAnalysisRepo.IsAnalysisStaleForEvent(latestAnalysisAt, eventInfo.CreatedAt) {
		allCompleted = false
	}

	if anyStarted && !request.Regenerate {
		if allCompleted {
			finalResponse.Status = string(events.AnalysisStatusCompleted)
			attachEventAnalysisVersions(ctx, eventAnalysisRepo, request.AccountId, &finalResponse)
			c.JSON(200, BuildApiResponse(finalResponse, nil))
			return
		} else if anyInProgress {
			finalResponse.Status = string(events.AnalysisStatusInProgress)
			if waitingReason != "" {
				finalResponse.StatusReason = waitingReason
			}
			attachEventAnalysisVersions(ctx, eventAnalysisRepo, request.AccountId, &finalResponse)
			c.JSON(200, BuildApiResponse(finalResponse, nil))
			return
		} else if anyFailed {
			finalResponse.Status = string(events.AnalysisStatusFailed)
			attachEventAnalysisVersions(ctx, eventAnalysisRepo, request.AccountId, &finalResponse)
			c.JSON(200, BuildApiResponse(finalResponse, nil))
			return
		}
	}

	// Check budget limits
	if budget.CheckBudgetAndRespond(c, ctx.GetSecurityContext().GetTenantId(), request.AccountId, budget.ModuleInvestigation, ctx.GetLogger()) {
		return
	}

	// Atomically claim log_analysis as the lead row before dispatching. This is
	// the same concurrency gate getOrCreateEventAnalysisStatus uses for the MQ
	// path: the HTTP endpoint and the MQ consumers can fire for one event in the
	// same window, all having read a non-terminal status above. Only the winner of
	// the atomic claim dispatches the pipeline; a lost claim reports IN_PROGRESS so
	// the caller doesn't run a duplicate summary → investigation → log →
	// detailed-response cycle (the observed duplicate-task bug).
	//
	// Partial-completion carve-out: preserve completed log analysis, but claim
	// the report row before dispatch. It is both the atomic gate for competing
	// requests and the durable recovery marker if the worker never starts.
	logCompleted := dbAnalyses[events.AnalysisTypeLog] != nil &&
		dbAnalyses[events.AnalysisTypeLog].Status == string(events.AnalysisStatusCompleted) &&
		!eventAnalysisRepo.IsAnalysisStale(dbAnalyses[events.AnalysisTypeLog].UpdatedAt)
	claimedLog := false
	if request.Regenerate || !logCompleted {
		claimed, claimErr := eventAnalysisRepo.ClaimEventAnalysis(ctx, request.EventId, eventInfo.Fingerprint, request.AccountId, eventInfo.AggregationKey, events.AnalysisTypeLog, request.Regenerate)
		if claimErr != nil {
			// Fail closed: a claim DB error means we can't tell whether we own
			// the run, and subsequent DB writes would fail too. Return 500 like
			// the other DB-error paths in this handler rather than reporting a
			// misleading IN_PROGRESS.
			ctx.GetLogger().Error("analyzer: failed to claim analysis", "error", claimErr, "event_id", request.EventId)
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: "analyzer: failed to claim analysis: " + claimErr.Error()}}))
			return
		}
		if !claimed {
			ctx.GetLogger().Info("analyzer: lost analysis claim, another dispatcher owns this run", "event_id", request.EventId)
			finalResponse.Status = string(events.AnalysisStatusInProgress)
			for _, aType := range analysisTypes {
				finalResponse.TaskStatuses[string(aType)] = string(events.AnalysisStatusInProgress)
			}
			attachEventAnalysisVersions(ctx, eventAnalysisRepo, request.AccountId, &finalResponse)
			c.JSON(200, BuildApiResponse(finalResponse, nil))
			return
		}
		claimedLog = true
		recordAnalysisTrigger(ctx, eventAnalysisRepo, request)
		if request.Regenerate {
			// The log claim above already gave this re-run its own log row; give the
			// other stages their own rows too, so the previous run stays in the history.
			startFreshStagesForRerun(ctx, eventAnalysisRepo, request.EventId, eventInfo.Fingerprint, request.AccountId, eventInfo.AggregationKey,
				events.AnalysisTypeSummary, events.AnalysisTypeInvestigation, events.AnalysisTypeDetailedResponse)
		}
	} else {
		claimed, claimErr := eventAnalysisRepo.ClaimEventAnalysis(ctx, request.EventId, eventInfo.Fingerprint, request.AccountId, eventInfo.AggregationKey, events.AnalysisTypeDetailedResponse, true)
		if claimErr != nil {
			ctx.GetLogger().Error("analyzer: failed to claim final report", "error", claimErr, "event_id", request.EventId)
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: "analyzer: failed to claim final report: " + claimErr.Error()}}))
			return
		}
		if !claimed {
			finalResponse.Status = string(events.AnalysisStatusInProgress)
			attachEventAnalysisVersions(ctx, eventAnalysisRepo, request.AccountId, &finalResponse)
			c.JSON(200, BuildApiResponse(finalResponse, nil))
			return
		}
		finalResponse.TaskStatuses[string(events.AnalysisTypeDetailedResponse)] = string(events.AnalysisStatusInProgress)
	}

	// Dispatching. On a fresh claim, mark the remaining stages IN_PROGRESS for
	// the UI. On a partial run the worker owns stage transitions; do not rewrite
	// completed rows from a request that may have raced with another worker.
	for _, aType := range analysisTypes {
		if aType == events.AnalysisTypeLog {
			if claimedLog {
				finalResponse.TaskStatuses[string(aType)] = string(events.AnalysisStatusInProgress)
			}
			continue
		}
		// A forced-fresh event still marks every stage, even when the related
		// event's log is complete: that gives each stage its own mapping row, so a
		// retry after a partial failure can't fall back to the related event's
		// results. The MQ path does the same through bindStagesToEvent.
		if logCompleted && !forcedFresh {
			continue
		}
		if err := eventAnalysisRepo.UpsertEventAnalysisInProgress(ctx, request.EventId, eventInfo.Fingerprint, request.AccountId, eventInfo.AggregationKey, aType); err != nil {
			ctx.GetLogger().Warn("failed to upsert event analysis in progress", "error", err, "analysis_type", aType)
		}
		finalResponse.TaskStatuses[string(aType)] = string(events.AnalysisStatusInProgress)
	}

	finalResponse.Status = string(events.AnalysisStatusInProgress)
	// With the remediation loop on, a run the alert's conversation cannot take now waits, its rows IN_PROGRESS with
	// the reason; the recovery job starts it when nothing holds it back. The pipeline checks again under its lock.
	if loopOn {
		if reason, gateErr := investigationBlocked(ctx.GetContext(), dbManager.Db, request.AccountId, eventInfo.Fingerprint); reason != "" {
			if gateErr != nil {
				ctx.GetLogger().Warn("analyzer: alert conversation not checked", "error", gateErr, "event_id", request.EventId)
			}
			parked := parkInvestigation(ctx, eventAnalysisRepo, request.EventId, eventInfo.Fingerprint, request.AccountId, eventInfo.AggregationKey, reason)
			finalResponse.StatusReason = parked.StatusReason
			attachEventAnalysisVersions(ctx, eventAnalysisRepo, request.AccountId, &finalResponse)
			c.JSON(200, BuildApiResponse(finalResponse, nil))
			return
		}
	}
	attachEventAnalysisVersions(ctx, eventAnalysisRepo, request.AccountId, &finalResponse)

	common.MetricsEventAnalysisOperationsTotal("investigation", "queued", request.AccountId)
	investigationStart := time.Now()
	submissionCtx, cancel := context.WithTimeout(context.Background(), time.Duration(config.Config.AsyncApiTimeoutSeconds)*time.Second)
	defer cancel()
	err = eventAnalysisWorkerPool.Submit(submissionCtx, func() {
		// Use a bounded context to prevent worker goroutines from running indefinitely
		// (e.g., code analysis poll loops stuck on a missing workspace pod).
		execCtx, execCancel := context.WithTimeout(context.Background(), 35*time.Minute)
		defer execCancel()
		newCtx := security.NewRequestContext(execCtx, ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
		_, err := analyzeEventUsingAgentsAndUpdateDb(newCtx, request)
		if err != nil {
			newCtx.GetLogger().Error("unable to process analysis", "error", err, "event_id", request.EventId)
			common.MetricsEventAnalysisOperationsTotal("investigation", "fail", request.AccountId)
			// The owning pipeline records terminal failure before releasing its lock.
			// Errors before ownership leave the claimed row for recovery.
		} else {
			newCtx.GetLogger().Info("analysis completed successfully", "event_id", request.EventId)
			common.MetricsEventAnalysisOperationsTotal("investigation", "success", request.AccountId)
		}
		common.MetricsEventAnalysisLatencySeconds("investigation", request.AccountId, time.Since(investigationStart).Seconds())
	})
	if err != nil {
		common.MetricsApiRequestsFailedTotal("event_analyzer", "timedout")
		common.MetricsEventAnalysisOperationsTotal("investigation", "queue_full", request.AccountId)
		// Keep the claimed row IN_PROGRESS. Recovery can dispatch it when the
		// worker pool is available; failing every stage would erase that marker.
		c.JSON(503, BuildApiResponse(finalResponse, []error{common.Error{Message: "analyzer: unable to queue analysis request, please try again later"}}))
		return
	}

	c.JSON(200, BuildApiResponse(finalResponse, nil))
}

func getOrCreateEventAnalysisStatus(ctx *security.RequestContext, request EventAnalysisRequest, dbManager *common.DatabaseManager, createAnalysis bool) (EventAnalysisResponse, error) {
	eventAnalysisRepo := events.NewEventAnalysisRepositoryForAccount(ctx, dbManager, request.AccountId)
	if request.EventId == "" || request.AccountId == "" {
		ctx.GetLogger().Warn("analyzer: event_id/account_id is required", "event_id", request.EventId, "account_id", request.AccountId)
		return EventAnalysisResponse{}, common.Error{
			Message: "event_id is required",
		}
	}
	ctx.GetLogger().Info("analyzer: fetching existing analysis from database", "event_id", request.EventId)
	eventInfo, err := eventAnalysisRepo.GetEventInfo(ctx, request.EventId, request.AccountId)
	if err != nil {
		return EventAnalysisResponse{}, err
	}

	if eventInfo.Fingerprint == "" {
		ctx.GetLogger().Warn("analyzer: event fingerprint is empty, using event_id as fingerprint", "event_id", request.EventId)
		eventInfo.Fingerprint = request.EventId
	}

	existingAnalysis, err := eventAnalysisRepo.GetEventAnalysis(ctx, request.EventId, eventInfo.Fingerprint, eventInfo.AggregationKey, request.AccountId, events.AnalysisTypeLog)
	if err != nil {
		return EventAnalysisResponse{}, err
	}

	response := EventAnalysisResponse{
		EventId:             request.EventId,
		RelatedEventId:      request.EventId,
		EventFingerprint:    eventInfo.Fingerprint,
		EventAggregationKey: eventInfo.AggregationKey,
	}

	if existingAnalysis != nil {
		response.RelatedEventId = existingAnalysis.RelatedEventId
		response.Analysis = existingAnalysis.Analysis
		response.Status = existingAnalysis.Status
		response.Summary = existingAnalysis.Summary
		response.StatusReason = existingAnalysis.StatusReason
	}

	if strings.EqualFold(response.Status, string(core.ConversationStatusInProgress)) && !request.Regenerate {
		return response, nil
	}

	// Full-pipeline completion check across all four analysis types. The original
	// code checked only log_analysis and gated the early return on
	// response.Analysis != "". CloudWatch alarms complete log_analysis with
	// analysis="" ("skipped - no logs"), so the empty-analysis gate caused this
	// function to fall through and reset log_analysis to IN_PROGRESS on every
	// MQ re-fire — triggering a full redundant pipeline run.
	if !request.Regenerate && allEventAnalysisTypesCompleted(ctx, eventAnalysisRepo, request.EventId, eventInfo.Fingerprint, eventInfo.AggregationKey, request.AccountId) {
		ctx.GetLogger().Debug("analyzer: returning existing completed analysis", "analysis", slog.AnyValue(response.Analysis), "event_id", request.EventId)
		response.Status = string(core.ConversationStatusCompleted)
		if response.Analysis != "" {
			var logResp EventAnalysisResponse
			if err = common.UnmarshalJson([]byte(response.Analysis), &logResp); err != nil {
				ctx.GetLogger().Warn("analyzer: failed to unmarshal analysis from database", "error", err, "event_id", request.EventId)
			} else {
				copyLogAnalysisFields(&response, logResp)
			}
			if response.Status == "" {
				response.Status = string(core.ConversationStatusCompleted)
			}
		}
		if err := populateCompletedEventAnalysis(ctx, eventAnalysisRepo, request.EventId, eventInfo.Fingerprint, eventInfo.AggregationKey, request.AccountId, &response); err != nil {
			return EventAnalysisResponse{}, fmt.Errorf("load completed event analysis: %w", err)
		}
		return response, nil
	}

	if (strings.EqualFold(response.Status, string(core.ConversationStatusWaiting)) || strings.EqualFold(response.Status, string(core.ConversationStatusWaitingForClientTool))) && !request.Regenerate {
		ctx.GetLogger().Debug("analyzer: returning existing analysis from database", "analysis", slog.AnyValue(response.Analysis), "status", response.Status, "event_id", request.EventId)
		return response, nil
	}

	if createAnalysis {
		// Atomically claim log_analysis as the pipeline's lead row. This is the
		// concurrency gate: multiple dispatchers (the two MQ consumers, the HTTP
		// endpoint, sync-recovery) can reach this point for the same event in the
		// same window, having all read a non-terminal status above. ClaimEventAnalysis
		// transitions to IN_PROGRESS in a single statement and reports whether THIS
		// caller won; a lost claim means another dispatcher already owns the run, so
		// we report IN_PROGRESS and let the caller skip its own pipeline instead of
		// running a duplicate summary → investigation → log → detailed-response cycle.
		//
		// A COMPLETED row is never re-claimed (ClaimEventAnalysis's WHERE excludes it),
		// so completed log analysis keeps its cached result and the per-step caches in
		// analyzeEventUsingAgentsAndUpdateDb still skip finished steps and only re-run
		// what's missing.
		// Partial-completion carve-out (non-regenerate only): keep completed log
		// analysis and atomically claim the final report instead. A second MQ or
		// HTTP dispatcher then sees IN_PROGRESS, and recovery can find the report
		// claim even if this worker never reaches the pipeline.
		// Stale rows do not qualify for the carve-out: preserving a COMPLETED
		// log_analysis is only worth doing while it is still worth reusing.
		if !request.Regenerate && existingAnalysis != nil && existingAnalysis.Status == string(events.AnalysisStatusCompleted) &&
			!eventAnalysisRepo.IsAnalysisStale(existingAnalysis.UpdatedAt) {
			claimed, claimErr := eventAnalysisRepo.ClaimEventAnalysis(ctx, request.EventId, eventInfo.Fingerprint, request.AccountId, eventInfo.AggregationKey, events.AnalysisTypeDetailedResponse, true)
			if claimErr != nil {
				return EventAnalysisResponse{}, fmt.Errorf("claim event report: %w", claimErr)
			}
			if !claimed {
				response.Status = string(events.AnalysisStatusInProgress)
				return response, nil
			}
			response.Status = string(events.AnalysisStatusCreated)
			response.RelatedEventId = request.EventId
			return response, nil
		}
		claimed, err := eventAnalysisRepo.ClaimEventAnalysis(ctx, request.EventId, eventInfo.Fingerprint, request.AccountId, eventInfo.AggregationKey, events.AnalysisTypeLog, request.Regenerate)
		if err != nil {
			return EventAnalysisResponse{}, err
		}
		if !claimed {
			// Another dispatcher won the claim between our status read and here.
			ctx.GetLogger().Info("analyzer: lost analysis claim, another dispatcher owns this run", "event_id", request.EventId)
			response.Status = string(core.ConversationStatusInProgress)
			return response, nil
		}
		recordAnalysisTrigger(ctx, eventAnalysisRepo, request)
		response.Status = string(events.AnalysisStatusCreated)
		response.RelatedEventId = request.EventId
	} else if strings.EqualFold(response.Status, string(events.AnalysisStatusCompleted)) {
		// When createAnalysis == false and full pipeline completion check returned false,
		// the lead log stage row may already be COMPLETED but downstream stages
		// (investigation or synthesis) are still running. Keep overall status IN_PROGRESS.
		response.Status = string(core.ConversationStatusInProgress)
	}
	return response, nil
}

// copyLogAnalysisFields transfers log investigation and code fix fields from
// a serialized log response into the target EventAnalysisResponse without
// overwriting identity (EventId, Fingerprint), stage, or status fields.
func copyLogAnalysisFields(target *EventAnalysisResponse, src EventAnalysisResponse) {
	if target == nil {
		return
	}
	target.FileDetails = src.FileDetails
	target.SourceDetails = src.SourceDetails
	target.SourceUpdates = src.SourceUpdates
	target.Title = src.Title
	target.Description = src.Description
	target.ErrorMessage = src.ErrorMessage
	target.OriginalCode = src.OriginalCode
	target.FixedCode = src.FixedCode
	target.GitDiff = src.GitDiff
	target.CommitHash = src.CommitHash
	target.Author = src.Author
	target.CommitDate = src.CommitDate
	target.PRList = src.PRList
	target.Commits = src.Commits
	target.AutomatedFixPR = src.AutomatedFixPR
}

// populateCompletedEventAnalysis enriches an EventAnalysisResponse with outputs
// from all four pipeline stages (summary, investigation, log, detailed_response)
// when an analysis has fully completed.
func populateCompletedEventAnalysis(ctx *security.RequestContext, repo *events.EventAnalysisRepository, eventId, fingerprint, aggKey, accountId string, response *EventAnalysisResponse) error {
	if repo == nil || response == nil {
		return fmt.Errorf("completed event analysis repository or response is nil")
	}
	// Decode log fields into an intermediate struct and copy specific fields so
	// identity, status, and authoritative stage outputs are never corrupted.
	logRow, err := repo.GetEventAnalysis(ctx, eventId, fingerprint, aggKey, accountId, events.AnalysisTypeLog)
	if err != nil || logRow == nil {
		return fmt.Errorf("load completed log analysis: %w", completedStageReadError(err))
	}
	if logRow.Status != string(events.AnalysisStatusCompleted) {
		return fmt.Errorf("completed log analysis changed status to %s", logRow.Status)
	}
	if response.Analysis == "" && logRow.Analysis != "" {
		response.Analysis = logRow.Analysis
		var logResp EventAnalysisResponse
		if err := common.UnmarshalJson([]byte(logRow.Analysis), &logResp); err == nil {
			copyLogAnalysisFields(response, logResp)
		}
	}
	if response.Summary == "" {
		response.Summary = logRow.Summary
	}
	if logRow.RelatedEventId != "" {
		response.RelatedEventId = logRow.RelatedEventId
	}

	summaryRow, err := repo.GetEventAnalysis(ctx, eventId, fingerprint, aggKey, accountId, events.AnalysisTypeSummary)
	if err != nil || summaryRow == nil {
		return fmt.Errorf("load completed summary: %w", completedStageReadError(err))
	}
	if summaryRow.Status != string(events.AnalysisStatusCompleted) {
		return fmt.Errorf("completed summary changed status to %s", summaryRow.Status)
	}
	if summaryRow.Summary != "" {
		response.Summary = summaryRow.Summary
	}
	invRow, err := repo.GetEventAnalysis(ctx, eventId, fingerprint, aggKey, accountId, events.AnalysisTypeInvestigation)
	if err != nil || invRow == nil {
		return fmt.Errorf("load completed investigation: %w", completedStageReadError(err))
	}
	if invRow.Status != string(events.AnalysisStatusCompleted) {
		return fmt.Errorf("completed investigation changed status to %s", invRow.Status)
	}
	if invRow.Summary != "" {
		response.Investigation = invRow.Summary
	}
	drRow, err := repo.GetEventAnalysis(ctx, eventId, fingerprint, aggKey, accountId, events.AnalysisTypeDetailedResponse)
	if err != nil || drRow == nil {
		return fmt.Errorf("load completed report: %w", completedStageReadError(err))
	}
	if drRow.Status != string(events.AnalysisStatusCompleted) {
		return fmt.Errorf("completed report changed status to %s", drRow.Status)
	}
	if drRow.Summary != "" {
		response.DetailedResponse = drRow.Summary
	}
	if response.DetailedResponse == "" {
		response.DetailedResponse = response.Summary
	}
	return nil
}

func completedStageReadError(err error) error {
	if err != nil {
		return err
	}
	return errors.New("completed stage disappeared")
}

// getConfirmedTerminalAnalysis verifies whether an event analysis has reached a
// confirmed terminal state (COMPLETED across all 4 stages, or FAILED).
//
// For COMPLETED: requires confirmed completion and freshness of all four stages
// (summary, investigation, log, detailed_response) via allEventAnalysisTypesCompleted,
// and loads the full persisted report (including DetailedResponse).
//
// For FAILED: returns true if any stage is confirmed FAILED and no stage is
// IN_PROGRESS or WAITING.
//
// Returns (response, true) if confirmed terminal, or (EventAnalysisResponse{}, false) otherwise.
func getConfirmedTerminalAnalysis(ctx *security.RequestContext, request EventAnalysisRequest, dbManager *common.DatabaseManager) (EventAnalysisResponse, bool) {
	if request.EventId == "" || request.AccountId == "" || dbManager == nil {
		return EventAnalysisResponse{}, false
	}
	repo := events.NewEventAnalysisRepositoryForAccount(ctx, dbManager, request.AccountId)
	eventInfo, err := repo.GetEventInfo(ctx, request.EventId, request.AccountId)
	if err != nil {
		return EventAnalysisResponse{}, false
	}
	fp := eventInfo.Fingerprint
	if fp == "" {
		fp = request.EventId
	}
	aggKey := eventInfo.AggregationKey

	if allEventAnalysisTypesCompleted(ctx, repo, request.EventId, fp, aggKey, request.AccountId) {
		resp := EventAnalysisResponse{
			EventId:             request.EventId,
			RelatedEventId:      request.EventId,
			EventFingerprint:    fp,
			EventAggregationKey: aggKey,
			Status:              string(events.AnalysisStatusCompleted),
		}
		if err := populateCompletedEventAnalysis(ctx, repo, request.EventId, fp, aggKey, request.AccountId, &resp); err != nil {
			ctx.GetLogger().Warn("analyzer: unable to load confirmed completed result", "error", err, "event_id", request.EventId)
			return EventAnalysisResponse{}, false
		}
		resp.Status = string(events.AnalysisStatusCompleted)
		return resp, true
	}

	analysisTypes := []events.EventAnalysisType{
		events.AnalysisTypeLog,
		events.AnalysisTypeSummary,
		events.AnalysisTypeInvestigation,
		events.AnalysisTypeDetailedResponse,
	}
	var failedReason string
	hasFailed := false
	for _, aType := range analysisTypes {
		row, err := repo.GetEventAnalysis(ctx, request.EventId, fp, aggKey, request.AccountId, aType)
		if err != nil {
			// DB read error means stage status cannot be verified. Return false
			// to prevent falsely confirming a terminal failure.
			return EventAnalysisResponse{}, false
		}
		if row != nil {
			if strings.EqualFold(row.Status, string(events.AnalysisStatusInProgress)) ||
				strings.EqualFold(row.Status, string(core.ConversationStatusWaiting)) ||
				strings.EqualFold(row.Status, string(core.ConversationStatusWaitingForClientTool)) {
				return EventAnalysisResponse{}, false
			}
			if strings.EqualFold(row.Status, string(events.AnalysisStatusFailed)) {
				hasFailed = true
				if failedReason == "" {
					failedReason = row.StatusReason
				}
			}
		}
	}
	if hasFailed {
		return EventAnalysisResponse{
			EventId:             request.EventId,
			RelatedEventId:      request.EventId,
			EventFingerprint:    fp,
			EventAggregationKey: aggKey,
			Status:              string(events.AnalysisStatusFailed),
			StatusReason:        failedReason,
		}, true
	}

	return EventAnalysisResponse{}, false
}

// allEventAnalysisTypesCompleted returns true when every analysis type for an
// event (summary, investigation, log, detailed_response) is in COMPLETED state
// and recent enough to reuse. A DB read error, any non-COMPLETED row, or a stage
// past the freshness bound is treated as "not completed" — the safe fallback that
// lets the pipeline proceed rather than incorrectly skipping.
// This mirrors the defense-in-depth check inside analyzeEventUsingAgentsAndUpdateDb.
//
// This is the gate that actually decides reuse for the common case: a new event
// whose fingerprint is already fully analysed. It returns before the claim path,
// so without the staleness term here the freshness bound is never consulted for
// exactly the events it exists to protect.
func allEventAnalysisTypesCompleted(ctx *security.RequestContext, repo *events.EventAnalysisRepository, eventId, fingerprint, aggKey, accountId string) bool {
	var newestInput, reportTime time.Time
	for _, aType := range []events.EventAnalysisType{
		events.AnalysisTypeSummary,
		events.AnalysisTypeInvestigation,
		events.AnalysisTypeLog,
		events.AnalysisTypeDetailedResponse,
	} {
		analysis, err := repo.GetEventAnalysis(ctx, eventId, fingerprint, aggKey, accountId, aType)
		if err != nil {
			ctx.GetLogger().Warn("analyzer: failed to read analysis type for completion check, treating as incomplete", "error", err, "analysis_type", aType, "event_id", eventId, "fingerprint", fingerprint)
			return false
		}
		if analysis == nil || analysis.Status != string(events.AnalysisStatusCompleted) ||
			repo.IsAnalysisStale(analysis.UpdatedAt) {
			return false
		}
		if aType == events.AnalysisTypeDetailedResponse {
			reportTime = analysis.UpdatedAt
		} else if analysis.UpdatedAt.After(newestInput) {
			newestInput = analysis.UpdatedAt
		}
	}
	return !newestInput.After(reportTime)
}

// eventId, when set, limits recovery to this event's run (see messagesForEvent); run, when set (remediation loop
// on), to that run's own messages (messagesOfRun), so a re-investigation never takes the previous run's answer.
func getAgentResponseFromConversation(ctx *security.RequestContext, sessionId string, accountId string, agentName string, eventId string, run events.EventRun) (string, bool) {
	dao := core.GetConversationDao()
	if dao == nil {
		return "", false
	}
	conv, err := dao.GetConversationBySession(accountId, sessionId)
	if err != nil || conv.ID == uuid.Nil {
		return "", false
	}
	msg, ok := latestStageMessage(ctx, dao, accountId, conv.ID.String(), agentName, eventId, run)
	return msg.Response, ok
}

// followedProceduresFromConversation names the procedures the stored investigation for this
// event loaded, for a report built from a reused or recovered investigation that has no run
// of its own to ask. It reads the same message getAgentResponseFromConversation returns.
func followedProceduresFromConversation(ctx *security.RequestContext, sessionId, accountId, agentName, eventId string, run events.EventRun) []string {
	dao := core.GetConversationDao()
	if dao == nil {
		return nil
	}
	conv, err := dao.GetConversationBySession(accountId, sessionId)
	if err != nil || conv.ID == uuid.Nil {
		return nil
	}
	msg, ok := latestStageMessage(ctx, dao, accountId, conv.ID.String(), agentName, eventId, run)
	if !ok {
		return nil
	}
	titles, err := core.ListFollowedProcedures(accountId, conv.ID.String(), msg.ID.String())
	if err != nil {
		ctx.GetLogger().Warn("analyzer: unable to list followed procedures", "error", err, "session_id", sessionId)
		return nil
	}
	return titles
}

// latestStageMessage is agentName's latest generation in the conversation, scoped by run and event as
// messagesOfRun and messagesForEvent describe, and accepted only as latestAgentGenerationMessage allows. The scoping
// reads message headers only; the text of the one message it returns is read on its own, so a conversation with
// hundreds of runs is never loaded whole (#44638).
func latestStageMessage(ctx *security.RequestContext, dao core.IConversationDao, accountId, conversationId, agentName, eventId string, run events.EventRun) (core.ConversationMessage, bool) {
	headers, err := dao.ListConversationMessageHeaders(conversationId, eventId)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: stage answer not recovered, messages not read", "error", err, "conversation_id", conversationId, "agent", agentName)
		return core.ConversationMessage{}, false
	}
	scoped := messagesForEvent(messagesOfRun(headers, run), eventId)
	for i := len(scoped) - 1; i >= 0; i-- {
		h := scoped[i]
		if h.MessageType != string(core.MessageTypeGeneration) || h.AgentName == nil || *h.AgentName != agentName {
			continue
		}
		msg, err := dao.GetConversationMessage(h.ID.String(), accountId, conversationId)
		if err != nil {
			ctx.GetLogger().Warn("analyzer: stage answer not recovered, its message not read", "error", err, "conversation_id", conversationId, "message_id", h.ID.String(), "agent", agentName)
			return core.ConversationMessage{}, false
		}
		return latestAgentGenerationMessage([]core.ConversationMessage{msg}, agentName)
	}
	return core.ConversationMessage{}, false
}

// reusedInvestigationSource is the event, and its run, whose messages hold a reused investigation.
// GetEventAnalysis falls back to the fingerprint's latest row, so the report can come from an earlier
// firing; that firing's messages quote its own id and carry its own run, and looking them up by this
// event's id and run finds nothing. runOf is called only with the remediation loop on (run set); when
// it fails or finds no run (an empty run would read the whole conversation), ok is false and the
// report gets no footer rather than one read from the wrong turn.
func reusedInvestigationSource(eventId string, run events.EventRun, reportEventId string, runOf func(eventId string) (events.EventRun, error)) (string, events.EventRun, bool) {
	if reportEventId == "" || reportEventId == eventId {
		return eventId, run, true
	}
	if run.Id == "" {
		return reportEventId, events.EventRun{}, true
	}
	reportRun, err := runOf(reportEventId)
	if err != nil || reportRun.Id == "" {
		return "", events.EventRun{}, false
	}
	return reportEventId, reportRun, true
}

// messagesForEvent drops the messages written before this event's run began.
// The event-analysis conversation is shared by every firing of a fingerprint,
// and each stage row is marked IN_PROGRESS before its agent runs, which makes
// it eligible for recovery. Without this cut, recovery for a new firing
// returned the previous firing's answer and saved it as this event's analysis
// without running any agent (dev events 11271ebc, f2581730). A run starts with
// the summary or investigation message, and both quote the event id; later
// stages (code fix, synthesis) follow it. No message quoting the id means this
// event never ran here, so nothing is recoverable. An empty eventId keeps the
// whole conversation (RCA attempts own their session).
func messagesForEvent(messages []core.ConversationMessage, eventId string) []core.ConversationMessage {
	if eventId == "" {
		return messages
	}
	for i, msg := range messages {
		if msg.MentionsEvent {
			return messages[i:]
		}
	}
	return nil
}

// latestAgentGenerationMessage returns the latest generation only
// when that generation completed with content. Messages are ordered oldest
// first by ListConversationMessageHeaders. Never skip a newer unfinished/failed
// generation to recover an older answer for the same agent (#37865).
// Only `generation` rows carry an agent answer: a `followup` row is
// the tool-approval prompt the agent raised, and its Response column holds the
// *user's* reply ("yes"/"no"), not analysis. Because the followup row is created
// after the generation row it answers, an unfiltered backwards scan picks it
// first — that is how event a1ffed9c stored "yes" as its whole investigation and
// synthesised a "root cause undetermined" report on top of a completed RCA.
func latestAgentGenerationMessage(messages []core.ConversationMessage, agentName string) (core.ConversationMessage, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		msg := messages[i]
		if msg.MessageType != string(core.MessageTypeGeneration) {
			continue
		}
		if msg.AgentName == nil || *msg.AgentName != agentName {
			continue
		}
		if msg.Status != core.ConversationStatusCompleted || strings.TrimSpace(msg.Response) == "" {
			return core.ConversationMessage{}, false
		}
		return msg, true
	}
	return core.ConversationMessage{}, false
}

// shouldRecoverStageFromConversation limits conversation-history recovery to
// interrupted writes and still-fresh stages. Once the analysis row is stale,
// its agent response is stale too: recovering it would refresh the database
// timestamp without collecting current evidence, while only synthesis reruns.
func shouldRecoverStageFromConversation(repo *events.EventAnalysisRepository, analysis *events.EventAnalysis, regenerate bool) bool {
	if regenerate {
		return false
	}
	if analysis == nil {
		return true
	}
	// An IN_PROGRESS row is actively awaiting completion/recovery; its age reflects
	// the wait/approval duration, not obsolete completed evidence (#37865).
	if strings.EqualFold(analysis.Status, string(events.AnalysisStatusInProgress)) {
		return true
	}
	return !repo.IsAnalysisStale(analysis.UpdatedAt)
}

// stripRCAFormatScaffolding removes the template's scaffolding header — a
// leading `<<...>>` marker line plus an optional dashed separator — that models
// echo verbatim from the format block. Left in place, the marker renders as a
// stray `<>` heading in the UI (the inner `<...>` is sanitized away as an
// unknown HTML tag and the dashed line promotes the leftover to a heading).
func stripRCAFormatScaffolding(report string) string {
	trimmed := strings.TrimLeft(report, " \t\r\n")
	if !strings.HasPrefix(trimmed, "<<") {
		return report
	}
	firstLine, rest, found := strings.Cut(trimmed, "\n")
	if !found || !strings.HasSuffix(strings.TrimRight(firstLine, " \t\r"), ">>") {
		return report
	}
	rest = strings.TrimLeft(rest, " \t\r\n")
	// Drop a separator line made only of dashes, if present.
	if sepLine, afterSep, sepFound := strings.Cut(rest, "\n"); sepFound {
		sep := strings.TrimRight(sepLine, " \t\r")
		if len(sep) >= 3 && strings.Count(sep, "-") == len(sep) {
			rest = strings.TrimLeft(afterSep, " \t\r\n")
		}
	}
	return rest
}

// enrichRCAResponseMetadata fills the RCA-only response fields: whether the
// completed report is stale relative to its inputs, and which format level
// (rule / account / default) applies to this event.
func enrichRCAResponseMetadata(ctx *security.RequestContext, repo *events.EventAnalysisRepository, fingerprint, aggKey, accountId string, rcaUpdatedAt time.Time, response *EventAnalysisResponse) {
	if !rcaUpdatedAt.IsZero() {
		inputTypes := []events.EventAnalysisType{events.AnalysisTypeSummary, events.AnalysisTypeInvestigation, events.AnalysisTypeLog}
		latestInput, err := repo.GetLatestAnalysisUpdatedAt(ctx, fingerprint, aggKey, accountId, inputTypes)
		if err != nil {
			ctx.GetLogger().Warn("analyzer: unable to check RCA staleness", "error", err)
		} else if latestInput.After(rcaUpdatedAt) {
			response.Outdated = true
		}
	}

	response.FormatSource = "default"
	if accountFormat, err := repo.GetAccountRCAFormat(ctx, accountId); err == nil && accountFormat != "" {
		response.FormatSource = "account"
	}
	if _, annotations, err := repo.GetEventRuleDefinition(ctx, accountId, aggKey); err == nil && annotations != nil {
		if format, ok := annotations["rca_format"].(string); ok && format != "" && len(format) <= maxAnnotationRCAFormatBytes {
			response.FormatSource = "rule"
		}
	}
}

func analyzeEventRCAUsingAgentsAndUpdateDb(ctx *security.RequestContext, request EventRCAAnalysisRequest) (result EventAnalysisResponse, resultErr error) {
	dbManager, dbErr := common.GetDatabaseManager(common.Metastore)
	if dbErr != nil {
		ctx.GetLogger().Error("unable to get db manager for rca analysis", "error", dbErr, "event_id", request.EventId)
		return EventAnalysisResponse{}, dbErr
	}
	eventAnalysisRepo := events.NewEventAnalysisRepositoryForAccount(ctx, dbManager, request.AccountId)
	defer func() {
		if request.AttemptID != "" && resultErr != nil {
			if err := eventAnalysisRepo.UpdateRCAAttemptStatus(ctx, request.AttemptID, request.EventId, request.AccountId, string(events.AnalysisStatusFailed), "RCA could not complete. Please retry."); err != nil {
				ctx.GetLogger().Error("failed to record RCA attempt failure", "error", err)
			}
		}
	}()
	updateStatus := func(status, reason string) error {
		if request.AttemptID != "" {
			return eventAnalysisRepo.UpdateRCAAttemptStatus(ctx, request.AttemptID, request.EventId, request.AccountId, status, reason)
		}
		return eventAnalysisRepo.UpdateLegacyRCAStatus(ctx, request.LegacyAnalysisID, request.EventId, request.AccountId, status, reason)
	}

	eventRequest := EventAnalysisRequest{
		EventId:    request.EventId,
		AccountId:  request.AccountId,
		UserId:     request.UserId,
		Regenerate: request.Regenerate,
	}

	eventData, err := getEventData(ctx, eventRequest)

	if err != nil {
		ctx.GetLogger().Error("unable to get event data", "event_id", request.EventId, "error", err)
		return EventAnalysisResponse{}, err
	}

	eventFingerprint := eventData.Fingerprint
	if eventFingerprint == "" {
		ctx.GetLogger().Warn("analyzer: event fingerprint is empty, using event_id as fingerprint", "event_id", request.EventId)
		eventFingerprint = request.EventId
		eventData.Fingerprint = request.EventId
	}
	eventAggregationKey := eventData.AggregationKey

	// First ensure analysis is done or in progress and fresh
	existingLogAnalysis, _ := eventAnalysisRepo.GetEventAnalysis(ctx, request.EventId, eventFingerprint, eventAggregationKey, request.AccountId, events.AnalysisTypeLog)
	if existingLogAnalysis == nil || eventAnalysisRepo.IsAnalysisStale(existingLogAnalysis.UpdatedAt) || (existingLogAnalysis.Status != string(events.AnalysisStatusCompleted) && existingLogAnalysis.Status != string(events.AnalysisStatusInProgress)) {
		ctx.GetLogger().Info("analyzer: log analysis not done or started, triggering it before RCA", "event_id", request.EventId)

		if request.Regenerate {
			// A regenerate is a new run: keep the previous run's finished rows before
			// they are marked IN_PROGRESS below.
			startFreshStagesForRerun(ctx, eventAnalysisRepo, request.EventId, eventFingerprint, request.AccountId, eventAggregationKey,
				events.AnalysisTypeSummary, events.AnalysisTypeInvestigation, events.AnalysisTypeLog, events.AnalysisTypeDetailedResponse)
		}
		// Mark analysis tasks as IN_PROGRESS to prevent concurrent executions
		analysisTypes := []events.EventAnalysisType{events.AnalysisTypeSummary, events.AnalysisTypeInvestigation, events.AnalysisTypeLog}
		for _, aType := range analysisTypes {
			if err := eventAnalysisRepo.UpsertEventAnalysisInProgress(ctx, request.EventId, eventFingerprint, request.AccountId, eventAggregationKey, aType); err != nil {
				ctx.GetLogger().Warn("failed to upsert event analysis in progress", "error", err, "analysis_type", aType)
			}
		}
		if request.StartedByPerson {
			// Same rule as the investigation endpoint: only a regenerate is a re-run;
			// the RCA card asking on its own means someone viewed the alert.
			trigger, _ := httpAnalysisOrigin(request.Regenerate, "", "")
			recordAnalysisTrigger(ctx, eventAnalysisRepo, EventAnalysisRequest{EventId: request.EventId, Trigger: trigger, TriggeredBy: request.TriggeredBy})
		}

		// Trigger the normal analysis
		eventRequestAnalysis := EventAnalysisRequest{
			EventId:    request.EventId,
			AccountId:  request.AccountId,
			UserId:     request.UserId,
			Regenerate: request.Regenerate,
		}
		_, errAnalysis := analyzeEventUsingAgentsAndUpdateDb(ctx, eventRequestAnalysis)
		if errAnalysis != nil {
			ctx.GetLogger().Error("analyzer: failed to perform prerequisite log analysis", "error", errAnalysis)
			return EventAnalysisResponse{}, errAnalysis
		}
	} else if existingLogAnalysis.Status == string(events.AnalysisStatusInProgress) {
		ctx.GetLogger().Info("analyzer: prerequisite log analysis is already in progress, waiting for it", "event_id", request.EventId)
		// We could wait or return a specific status. For now, let's wait a bit or return an error to retry.
		return EventAnalysisResponse{Status: string(events.AnalysisStatusInProgress)}, nil
	}

	// Check if RCA is already completed and fresh
	existingRCA, _ := eventAnalysisRepo.GetEventAnalysis(ctx, request.EventId, eventFingerprint, eventAggregationKey, request.AccountId, events.AnalysisTypeRCA)
	if request.AttemptID == "" && existingRCA != nil && existingRCA.Status == string(events.AnalysisStatusCompleted) && !request.Regenerate && !eventAnalysisRepo.IsAnalysisStale(existingRCA.UpdatedAt) {
		return EventAnalysisResponse{
			RelatedEventId:   existingRCA.RelatedEventId,
			EventId:          request.EventId,
			EventFingerprint: eventFingerprint,
			Status:           string(events.AnalysisStatusCompleted),
			Summary:          existingRCA.Summary,
		}, nil
	}

	_, annotations, errRule := eventAnalysisRepo.GetEventRuleDefinition(ctx, request.AccountId, eventAggregationKey)
	if errRule != nil {
		ctx.GetLogger().Error("analyzer: unable to get rule definition", "error", errRule, "rule", eventAggregationKey)
	}

	customRCAFormat := ""
	accountFormat, errFormat := eventAnalysisRepo.GetAccountRCAFormat(ctx, request.AccountId)
	if errFormat == nil && accountFormat != "" {
		customRCAFormat = accountFormat
	}

	// Rule-level format overrides account-level format. Reject oversized
	// annotation values (#29896) — fall back to the account-level format
	// rather than letting a misconfigured rule blow up the prompt.
	if annotations != nil && annotations["rca_format"] != nil {
		if format, ok := annotations["rca_format"].(string); ok && format != "" {
			if len(format) > maxAnnotationRCAFormatBytes {
				ctx.GetLogger().Warn("analyzer: rca_format annotation exceeds size cap, ignoring override",
					"limit_bytes", maxAnnotationRCAFormatBytes,
					"actual_bytes", len(format),
					"event_id", request.EventId,
					"fingerprint", eventFingerprint)
			} else {
				customRCAFormat = format
			}
		}
	}

	parentSessionId := events.SessionIdPrefixEventRCA + eventFingerprint
	if request.AttemptID != "" {
		parentSessionId = events.RCAAttemptSessionID(request.AttemptID)
	}
	response := EventAnalysisResponse{
		RelatedEventId:   request.EventId,
		EventId:          request.EventId,
		EventFingerprint: eventFingerprint,
		Status:           string(events.AnalysisStatusCompleted),
	}

	// Check if a previous analysis is still running or waiting for a client tool response.
	// WAITING_FOR_CLIENT_TOOL means sub-agents are blocked on relay execution — restarting
	// would create a duplicate cycle that hits the same relay timeout repeatedly.
	conv, err := core.GetConversationDao().GetConversationBySession(request.AccountId, parentSessionId)
	if err == nil && conv.ID != uuid.Nil && (conv.Status == core.ConversationStatusInProgress ||
		conv.Status == core.ConversationStatusWaiting ||
		conv.Status == core.ConversationStatusWaitingForClientTool) {
		ctx.GetLogger().Info("analyzer: skipping RCA analysis, conversation still active", "session_id", parentSessionId, "status", conv.Status)
		return EventAnalysisResponse{Status: string(events.AnalysisStatusInProgress)}, nil
	}

	// If regenerating, or if no conversation exists, or if conversation failed, we might need to delete old conversation
	if request.AttemptID == "" && (request.Regenerate || conv.ID == uuid.Nil || conv.Status == core.ConversationStatusFailed) {
		err = core.DeleteConversationBySession(parentSessionId, request.AccountId, request.UserId)
		if err != nil {
			ctx.GetLogger().Error("analyzer: unable to delete conversation", "error", err)
		}
	}

	rcaAgent, ok := core.GetNBAgent(ctx, llmruntime.ToolLlm, request.AccountId, core.AgentStatusEnabled)
	if !ok || rcaAgent == nil {
		ctx.GetLogger().Error("analyzer: LLM agent not found for RCA")
		if statusErr := updateStatus(string(events.AnalysisStatusFailed), "LLM agent not found"); statusErr != nil {
			ctx.GetLogger().Warn("failed to update RCA status", "error", statusErr)
		}
		return EventAnalysisResponse{}, errors.New("LLM agent not found")
	}

	var rcaResponse string
	var hasResponse bool

	// Try to recover from existing COMPLETED conversation if not regenerating
	if request.AttemptID != "" || !request.Regenerate {
		rcaResponse, hasResponse = getAgentResponseFromConversation(ctx, parentSessionId, request.AccountId, rcaAgent.GetName(), "", events.EventRun{})
	}

	if hasResponse {
		ctx.GetLogger().Info("analyzer: recovered RCA response from conversation history", "session_id", parentSessionId)
	} else {
		// Gather all available analysis data to format into RCA
		summary, errSummary := eventAnalysisRepo.GetEventAnalysis(ctx, request.EventId, eventFingerprint, eventAggregationKey, request.AccountId, events.AnalysisTypeSummary)
		if errSummary != nil {
			ctx.GetLogger().Warn("analyzer: failed to fetch summary for RCA", "error", errSummary)
		}
		investigation, errInv := eventAnalysisRepo.GetEventAnalysis(ctx, request.EventId, eventFingerprint, eventAggregationKey, request.AccountId, events.AnalysisTypeInvestigation)
		if errInv != nil {
			ctx.GetLogger().Warn("analyzer: failed to fetch investigation for RCA", "error", errInv)
		}
		logAnalysis, errLog := eventAnalysisRepo.GetEventAnalysis(ctx, request.EventId, eventFingerprint, eventAggregationKey, request.AccountId, events.AnalysisTypeLog)
		if errLog != nil {
			ctx.GetLogger().Warn("analyzer: failed to fetch log analysis for RCA", "error", errLog)
		}

		var dataBuilder strings.Builder
		if summary != nil && summary.Summary != "" {
			dataBuilder.WriteString("## Event Summary\n")
			dataBuilder.WriteString(summary.Summary)
			dataBuilder.WriteString("\n\n")
		}
		if investigation != nil && investigation.Summary != "" {
			dataBuilder.WriteString("## Investigation Findings\n")
			dataBuilder.WriteString(investigation.Summary)
			dataBuilder.WriteString("\n\n")
		}
		// Content, not presence: a skipped code-fix stage stores a parseable
		// empty result (events.ClearedAnalysisDoc), which is not "" and would
		// otherwise be handed to the RCA writer as findings.
		if logAnalysis != nil && events.HasStoredAnalysisContent(logAnalysis.Analysis) {
			dataBuilder.WriteString("## Log Analysis & Code Insights\n")
			dataBuilder.WriteString(logAnalysis.Analysis)
			dataBuilder.WriteString("\n\n")
		}

		// The postmortem's timeline, fix and the alert's other runs are stored rows, not the model's recall (#42462).
		investigationEventId := ""
		if investigation != nil {
			investigationEventId = investigation.RelatedEventId
		}
		if facts := buildPostmortemFacts(ctx, request.AccountId, request.EventId, investigationEventId); facts != "" {
			dataBuilder.WriteString("## Incident Facts (from NudgeBee's records)\n")
			dataBuilder.WriteString(facts)
			dataBuilder.WriteString("\n\n")
		}

		rcaPrompt := "Write the incident report based on the provided event summary, investigation findings, log analysis and incident facts. " +
			"Take the timeline, the fix, who acted and the alert's other runs only from the incident facts, and write \"not recorded\" where they are silent. " +
			"State the root cause as the investigation findings give it; do not re-derive it. " +
			"Keep the findings' citations, links of the form [label](#task-<id>), unchanged next to each statement you take from them. " +
			"Do not write a Supporting Information section; it is added after the report."
		reportFormat := customRCAFormat
		if reportFormat == "" {
			reportFormat = agents.DefaultPostmortemFormat
		}
		rcaPrompt += "\n\nUse the following report format:\n" + reportFormat

		resp, err := core.HandleConversationSessionRequest(core.WithReadOnlyRun(ctx), rcaAgent, eventRequest.UserId, eventRequest.AccountId, parentSessionId, rcaPrompt, core.ConversationSessionRequestWithSource(core.ConversationSourceInvestigation), core.ConversationSessionRequestWithCallerSource(core.ConversationSourceInvestigation), core.ConversationSessionRequestWithEnableCritique(true), core.ConversationSessionRequestWithQueryContext(dataBuilder.String()), core.ConversationSessionRequestWithoutConversationHistory())
		if err != nil {
			if errors.Is(err, core.ErrConversationInProgress) {
				ctx.GetLogger().Info("analyzer: RCA analysis already in progress via conversation", "session_id", parentSessionId)
				return EventAnalysisResponse{Status: string(events.AnalysisStatusInProgress)}, nil
			}
			ctx.GetLogger().Warn("analyzer: failed to get rca analysis", "error", err, "event_id", response.EventId)
			statusErr := updateStatus(string(events.AnalysisStatusFailed), "RCA could not complete. Please retry.")
			if statusErr != nil {
				ctx.GetLogger().Error("unable to update status", "error", statusErr)
			}
			return EventAnalysisResponse{}, err
		}
		if len(resp.Response) > 0 && resp.Status == core.ConversationStatusCompleted {
			rcaResponse = resp.Response[0]
			hasResponse = true
		} else if resp.Status == core.ConversationStatusWaiting || resp.Status == core.ConversationStatusWaitingForClientTool {
			ctx.GetLogger().Info("analyzer: RCA analysis paused awaiting approval or client tool", "session_id", parentSessionId, "status", resp.Status)
			if updateErr := updateStatus(string(events.AnalysisStatusInProgress), "RCA paused awaiting approval"); updateErr != nil {
				ctx.GetLogger().Warn("failed to update RCA status on pause", "error", updateErr)
			}
			return EventAnalysisResponse{Status: string(events.AnalysisStatusInProgress), StatusReason: "RCA paused awaiting approval"}, nil
		} else {
			ctx.GetLogger().Warn("analyzer: RCA returned without completion", "session_id", parentSessionId, "status", resp.Status)
			if updateErr := updateStatus(string(events.AnalysisStatusFailed), "RCA returned without completion"); updateErr != nil {
				ctx.GetLogger().Warn("failed to update RCA status on failure", "error", updateErr)
			}
			return EventAnalysisResponse{Status: string(events.AnalysisStatusFailed), StatusReason: "RCA returned without completion"}, errors.New("RCA returned without completion")
		}
	}

	if hasResponse {
		rcaResponse = stripRCAFormatScaffolding(rcaResponse)
		report, steps := referenceStepCitations(rcaResponse, request.EventId, request.AccountId)
		rcaResponse = withLinkDefinitions(withSupportingInfo(report, postmortemSupportingInfo(ctx, request.AccountId, request.EventId, steps)), steps)
		ctx.GetLogger().Debug("analyzer: saving RCA report to database")
		// Save the response to the database
		if request.AttemptID != "" {
			err = eventAnalysisRepo.FinishRCAAttempt(ctx, request.AttemptID, request.EventId, request.AccountId, rcaResponse)
		} else {
			err = eventAnalysisRepo.SaveEventRCAAnalysis(ctx, request.LegacyAnalysisID, response.EventId, eventFingerprint, request.AccountId, eventAggregationKey, rcaResponse)
		}
		if err != nil {
			ctx.GetLogger().Warn("analyzer: failed to insert analysis from database", "error", err, "event_id", request.EventId)
			statusErr := updateStatus(string(events.AnalysisStatusFailed), "Unable to save RCA. Please retry.")
			if statusErr != nil {
				ctx.GetLogger().Error("unable to update status", "error", statusErr)
			}
			return EventAnalysisResponse{}, err
		}
		response.Summary = rcaResponse
	} else {
		return EventAnalysisResponse{}, errors.New("failed to get RCA response")
	}

	return response, nil
}

// maxInvestigationEvidenceBytes caps how much collected evidence is inlined
// into the investigation prompt. The event's evidence is already gathered on
// the Event object (populated by the events tool's evidence enrichment), so
// surfacing it lets the investigation reach a verdict instead of reporting
// "insufficient" for data the event actually carries. The cap bounds token
// cost the same way maxAnnotationRCAFormatBytes does for rca_format.
const maxInvestigationEvidenceBytes = 12000

// maxErrorLogLinesBytes bounds the extracted error/warning log lines section;
// middle-truncated so both the first and last errors of the window survive.
const maxErrorLogLinesBytes = 4096

// Reserve space for observations even when enrichment produces verbose insights.
const maxEvidenceInsightBytes = 2000
const maxEvidencePatternBytes = 1500
const maxLogCoverageNoteBytes = 400
const maxInlineRawLogBytes = 1000

// maxLogPatternCount bounds how many enricher log-pattern templates are
// rendered into the prompt digest.
const maxLogPatternCount = 10

// maxEventLabelValueBytes caps the rendered size of any single event-label
// value injected into the investigation prompt. This is a generic, key-agnostic
// guard: any value larger than this — from any provider, under any key — is
// moved to the conversation workspace and replaced inline with a pointer to that
// file (grep-retrievable, not discarded). It has no knowledge of which key or
// provider produced the bloat (the motivating case, an internal series array
// carrying hundreds of KB under one label, is caught purely by its size).
const maxEventLabelValueBytes = 2048

// maxInvestigationPromptBytes is a last-resort ceiling on the FULLY assembled
// event-investigation prompt. Per-field guards (sanitizeEventLabelsForPrompt,
// the 12KB evidence cap) bound the known inputs; this backstop catches ANY
// future field or provider that slips an oversized value through, so no single
// RCA prompt can ever again re-bill hundreds of KB on every planner iteration.
// Set well above a healthy RCA prompt (~20-30KB); when it fires it is a signal
// (logged) that some input needs its own per-field bound.
const maxInvestigationPromptBytes = 64000

// buildInvestigationEvidenceContext renders the evidence already collected on
// the event into a compact markdown block for the investigation prompt.
// Sections are ordered dense-signal-first with per-section budgets: insights,
// then the enricher's pattern digest, then extracted error lines, and the raw
// log body only with whatever budget remains. Previously the raw body came
// first under a single head-truncation cap, which silently deleted the
// insights whenever logs were large — the failure behind the wrong RCA on
// event 15d3e867, where 481KB of access-log noise consumed the entire budget
// and the "deployment 35 minutes before the event" insight never reached the
// agent. Returns "" when no usable evidence is present.
func buildInvestigationEvidenceContext(ev events.InvestigateData) string {
	var b strings.Builder

	// 0. Anomaly events: what the detector measured and compared. The event's
	// only other trace of it is a bare value label, and without the metric,
	// unit and baseline the agent went looking for the detector's code.
	if ev.AnomalyDetection != nil {
		b.WriteString("### Anomaly Detection\n")
		b.WriteString(ev.AnomalyDetection.Render())
		b.WriteString("\n")
	}

	// 1. Insight messages summarise the metric / trace / alert / dependency
	// findings the enrichers attached to the event. Short, pre-ranked,
	// highest signal per byte — always first so a large log body can never
	// push them past the cap.
	if insights := collectEvidenceInsights(ev); len(insights) > 0 {
		b.WriteString("### Collected Insights\n")
		var insightText strings.Builder
		for _, msg := range insights {
			insightText.WriteString("- " + msg + "\n")
		}
		b.WriteString(core.TruncateMiddle(insightText.String(), maxEvidenceInsightBytes/2, maxEvidenceInsightBytes/2))
		b.WriteString("\n")
	}

	// 1b. Error-log-spike alerts: which log patterns rose against normal.
	if breakdown := renderLogPatternBreakdown(ev); breakdown != "" {
		b.WriteString("### Error Patterns Against Normal\n")
		b.WriteString(breakdown)
		b.WriteString("\n")
	}

	// 1c. CPUThrottlingHigh / PodMemoryReachingLimit: the alert's daily trend.
	if trend := renderAlertTrendCards(ev); trend != "" {
		b.WriteString("### Alert Trend\n")
		b.WriteString(trend)
		b.WriteString("\n")
	}

	// 2. Metric values: one line per series with its span, first/min/max/last.
	// Insight messages name the metric fetch but carry none of its numbers.
	if digest := renderMetricDigest(ev); digest != "" {
		b.WriteString("### Metric Values\n")
		b.WriteString(digest)
		b.WriteString("\n")
	}

	// What the collected logs below cover. A log card holds a fixed number of
	// lines, so on a busy workload it is the newest part of the window; the
	// sections below must not read as the whole of it.
	hasLogEvidence := ev.LogSummary != nil || len(ev.ErrorLogData) > 0 || strings.TrimSpace(ev.LogData) != ""
	if note := strings.TrimSpace(ev.LogCoverageNote); note != "" && hasLogEvidence {
		b.WriteString("### Log Coverage\n")
		b.WriteString(core.TruncateHead(note, maxLogCoverageNoteBytes))
		b.WriteString("\n\n")
	}

	// 3. The log enricher's pattern digest: top templates with counts plus
	// the severity breakdown.
	if digest := renderLogPatternDigest(ev.LogSummary); digest != "" {
		b.WriteString("### Log Patterns\n")
		b.WriteString(core.TruncateMiddle(digest, maxEvidencePatternBytes/2, maxEvidencePatternBytes/2))
		b.WriteString("\n")
	}

	// 4. Extracted error/warning lines (see formatErrorLogLine in the events
	// tool). Middle-truncated so the start and end of the window both survive.
	if len(ev.ErrorLogData) > 0 {
		if errText := strings.TrimSpace(strings.Join(ev.ErrorLogData, "\n")); errText != "" {
			// The sections above have their own budgets; when they are all
			// full, what is left decides this one, so the block's final cap
			// never cuts the last errors off the end.
			errBudget := min(maxErrorLogLinesBytes, maxInvestigationEvidenceBytes-b.Len()-128)
			b.WriteString("### Error Log Lines\n```\n")
			b.WriteString(core.TruncateMiddle(errText, errBudget/2, errBudget/2))
			b.WriteString("\n```\n\n")
		}
	}

	// 5. The raw log body, only if it fits the remaining budget. When it does
	// not, the caller saves it to the conversation workspace instead and the
	// prompt points the agent at that file.
	if logText := strings.TrimSpace(ev.LogData); logText != "" {
		remaining := min(maxInlineRawLogBytes, maxInvestigationEvidenceBytes-b.Len()-128)
		if remaining > 512 {
			b.WriteString("### Collected Logs\n```\n")
			if len(logText) > remaining {
				b.WriteString(core.TruncateMiddle(logText, remaining/2, remaining/2))
			} else {
				b.WriteString(logText)
			}
			b.WriteString("\n```\n\n")
		}
	}

	return strings.TrimSpace(b.String())
}

// saveEvidenceLogsToWorkspace persists the event's collected log evidence to
// the analysis conversation's workspace when it is too large to inline, and
// returns the prompt note pointing the agent at the file. Best-effort: returns
// "" for small/absent logs or on save failure (the inline digest built by
// buildInvestigationEvidenceContext still covers the evidence). Mirrors
// saveLogsToWorkspace in the log-fetch agent; local because the evidence body
// is already plain line-per-message text.
//
// sessionId is the analysis session ("event-<fingerprint>"), not the
// conversation UUID. The workspace scopes both saved files and shell execution
// to a per-conversation directory keyed by the conversation UUID, so the file
// must be saved under the UUID the agent's shell_execute will run in — saving
// under the session string lands it in a directory the agent never sees. The
// conversation row exists by this point: Step 1 (summary) created it.
func saveEvidenceLogsToWorkspace(ctx *security.RequestContext, accountId, sessionId, eventId string, event events.Event, window investigationWindow, hasWindow bool) string {
	logText := strings.TrimSpace(event.Evidences.LogData)
	if len(logText) <= maxInlineRawLogBytes {
		return ""
	}
	conv, convErr := core.GetConversationDao().GetConversationBySession(accountId, sessionId)
	if convErr != nil || conv.ID == uuid.Nil {
		ctx.GetLogger().Warn("analyzer: cannot resolve conversation for evidence log save", "error", convErr, "session_id", sessionId)
		return ""
	}
	filename := fmt.Sprintf("evidence_logs_%s.txt", eventId)
	wm := workspace.NewWorkspaceManager()
	if err := wm.SaveFile(ctx, accountId, conv.ID.String(), filename, logText); err != nil {
		ctx.GetLogger().Warn("analyzer: failed to save evidence logs to workspace", "error", err, "file", filename, "event_id", eventId)
		return ""
	}
	ctx.GetLogger().Info("analyzer: evidence logs saved to workspace", "file", filename, "bytes", len(logText), "event_id", eventId)
	windowNote := ""
	if hasWindow {
		windowNote = fmt.Sprintf(" for the incident window (%s → %s)", window.startString(), window.endString())
	}
	note := fmt.Sprintf("## Stored Log Evidence\nThe full logs already collected%s are saved in your workspace at `%s` (%s). Grep this file first (e.g. `grep -iE \"error|timeout|fail\" %s | head -40`) before fetching live logs — logs fetched live at analysis time include activity from after the incident window.", windowNote, filename, agents.DescribeLogLines(logText, false).Describe(), filename)
	if coverage := strings.TrimSpace(event.Evidences.LogCoverageNote); coverage != "" {
		note += " What this file covers: " + core.TruncateHead(coverage, maxLogCoverageNoteBytes)
	}
	return note
}

// structuredEvidenceForWorkspace returns the event's structured evidence (metric
// series, pod and node data, events, deployment diff) as the JSON the
// investigation reads from the workspace, and whether it is worth saving.
//
// The Collected Evidence prompt section carries only insights, log patterns,
// error lines and logs — never the metric series or pod spec/status — and the
// investigation agent has no event-evidence tool of its own. Before this, the
// only copy it could find was the file the summary stage's get_event_by_id
// happened to leave in the shared workspace, undocumented in this prompt.
//
// LogData is dropped: the logs are already inline or in the evidence_logs file,
// so the investigation workspace holds each piece of evidence once.
//
// Saved whenever anything besides logs is present, however small: there is no
// inline fallback for this data (Collected Evidence renders insight messages,
// never a section's Data), so a size threshold would lose a small pod_data or
// metric series entirely.
func structuredEvidenceForWorkspace(ev events.InvestigateData) (string, bool) {
	ev.LogData = ""
	b, err := common.MarshalJson(ev)
	if err != nil {
		return "", false
	}
	content := string(b)
	if content == emptyInvestigateDataJSON {
		return "", false
	}
	return content, true
}

// emptyInvestigateDataJSON is the serialized form of evidence with no sections,
// computed once for structuredEvidenceForWorkspace's "anything to save" check.
var emptyInvestigateDataJSON = func() string {
	b, _ := common.MarshalJson(events.InvestigateData{})
	return string(b)
}()

// structuredEvidenceNote is the prompt pointer to the saved structured evidence,
// with the file's shape so the agent can read the sections it needs directly.
// ev is the evidence as saved (structuredEvidenceForWorkspace drops LogData).
func structuredEvidenceNote(file string, ev events.InvestigateData) string {
	ev.LogData = ""
	return fmt.Sprintf("## Stored Structured Evidence\nThe event's structured evidence (metric series, pod and node data, events, deployment diff) is saved in your workspace at `%s` as JSON. Read it before fetching live data. Logs are not in this file — use the Collected Evidence section or the stored log file.\n%s", file, strings.TrimSpace(tools.EventEvidenceShape(ev)))
}

// Padding applied when an event's own window has no width. Collectors stamp
// ends_at = starts_at for point events (ECS task stopped, EC2 state change) and for
// alarms at ingest — 74% of one production tenant's EventBridge events — so the investigation was
// told the incident lasted zero seconds. With the "post-window evidence cannot be the
// cause" rule that excluded a termination 4 minutes after a state change, and an
// alarm's own evaluation periods before it fired.
const (
	zeroWidthWindowLeadIn = 15 * time.Minute
	zeroWidthWindowTail   = 15 * time.Minute
)

// investigationWindow is the incident window an investigation is scoped to. End is
// nil while the event is still firing.
type investigationWindow struct {
	Start time.Time
	End   *time.Time
}

func (w investigationWindow) startString() string {
	return common.FormatPresentationTime(&w.Start)
}

// endString renders the window end for the prompt: a still-firing occurrence has no
// end yet, and "ongoing" reads better to the model than the generic "unknown" the
// shared formatter falls back to.
func (w investigationWindow) endString() string {
	if w.End == nil {
		return "ongoing"
	}
	return common.FormatPresentationTime(w.End)
}

// resolveInvestigationWindow derives the incident window from the event and the
// span of its nearby duplicate-chain occurrences (nil when unknown):
//   - the window starts at the earlier of the event and its chain, so a re-fire of
//     an episode that began earlier (an alarm flapping OK→ALARM) is scoped to the
//     episode, not to the re-fire;
//   - a zero-width window is padded by zeroWidthWindowLeadIn before and
//     zeroWidthWindowTail after, and extended to the chain's last occurrence;
//   - a FIRING event is open-ended regardless of its stamped ends_at.
//
// Returns false when the event has no start time.
func resolveInvestigationWindow(event events.Event, chainFirst, chainLast *time.Time) (investigationWindow, bool) {
	if event.StartsAt == nil {
		return investigationWindow{}, false
	}
	start := *event.StartsAt
	zeroWidth := event.EndsAt == nil || !event.EndsAt.After(start)
	if chainFirst != nil && chainFirst.Before(start) {
		start = *chainFirst
	}
	if zeroWidth {
		start = start.Add(-zeroWidthWindowLeadIn)
	}
	window := investigationWindow{Start: start}
	if strings.EqualFold(event.Status, "FIRING") {
		return window, true
	}
	end := event.StartsAt.Add(zeroWidthWindowTail)
	if !zeroWidth {
		end = *event.EndsAt
	}
	if chainLast != nil && chainLast.After(end) {
		end = *chainLast
	}
	window.End = &end
	return window, true
}

// investigationWindowFor resolves the event's incident window, reading its
// duplicate-chain span from the repository. A chain lookup failure degrades to the
// event's own times.
func investigationWindowFor(ctx *security.RequestContext, repo *events.EventAnalysisRepository, accountId string, event events.Event) (investigationWindow, bool) {
	if event.StartsAt == nil {
		return investigationWindow{}, false
	}
	var chainFirst, chainLast *time.Time
	if repo != nil {
		first, last, err := repo.GetDuplicateChainSpan(ctx, accountId, event.Id, *event.StartsAt)
		if err != nil {
			ctx.GetLogger().Warn("analyzer: unable to read duplicate chain span for incident window", "error", err, "event_id", event.Id)
		} else {
			chainFirst, chainLast = first, last
		}
	}
	return resolveInvestigationWindow(event, chainFirst, chainLast)
}

// renderLogPatternDigest renders the log enricher's pattern summary (top
// templates with counts and the severity-level breakdown) as markdown.
// Returns "" when the summary is absent or not the expected shape.
func renderLogPatternDigest(summary any) string {
	m, ok := summary.(map[string]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	if lb, ok := m["level_breakdown"].(map[string]any); ok && len(lb) > 0 {
		levels := make([]string, 0, len(lb))
		for level := range lb {
			levels = append(levels, level)
		}
		sort.Strings(levels)
		b.WriteString("Level breakdown:")
		for _, level := range levels {
			fmt.Fprintf(&b, " %s=%v", level, lb[level])
		}
		b.WriteString("\n")
	}
	patterns, _ := m["log_patterns"].([]any)
	for i, pAny := range patterns {
		if i >= maxLogPatternCount {
			break
		}
		p, ok := pAny.(map[string]any)
		if !ok {
			continue
		}
		template, _ := p["template"].(string)
		if strings.TrimSpace(template) == "" {
			continue
		}
		fmt.Fprintf(&b, "- %v× `%s`\n", p["count"], template)
		if example, ok := p["example"].(string); ok && example != "" {
			b.WriteString("  e.g. `")
			b.WriteString(core.TruncateHead(example, 300))
			b.WriteString("`\n")
		}
	}
	return b.String()
}

// collectEvidenceInsights gathers de-duplicated, non-empty insight messages from
// every insight-bearing field of the collected evidence, preserving encounter
// order.
func collectEvidenceInsights(ev events.InvestigateData) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(insights []events.Insight) {
		for _, in := range insights {
			msg := strings.TrimSpace(in.Message)
			if msg == "" || seen[msg] {
				continue
			}
			seen[msg] = true
			out = append(out, msg)
		}
	}
	for _, d := range []events.InvestigateDataInsight{
		ev.PodData, ev.NodeData, ev.Deployment, ev.AlertLabels, ev.JobInformation,
		ev.JobEvents, ev.JobPodEvents, ev.RelatedEvents, ev.ContainerMetrics,
		ev.Traces, ev.AlertData, ev.ServiceMap, ev.LogPatternBreakdown,
	} {
		add(d.Insight)
	}
	for _, list := range [][]events.InvestigateDataInsight{
		ev.PodMetrics, ev.NodeMetrics, ev.NoisyNeighbours, ev.ApiFailures,
		ev.PodEvents, ev.NodeEvents, ev.Markdowns, ev.UserActions,
		ev.RDBMSQueryData, ev.MetricsData, ev.Others,
	} {
		for _, d := range list {
			add(d.Insight)
		}
	}
	return out
}

// saveOverflowToWorkspace persists content too large to inline into the analysis
// conversation's workspace and returns the filename to point the agent at (""=
// disabled or on failure). The event-RCA orchestrator has shell_execute in this
// same workspace, so capped content is offloaded and grep-retrievable rather
// than discarded. Mirrors saveEvidenceLogsToWorkspace. sessionId is the analysis
// session ("event-<fingerprint>"); the conversation (and its workspace) exists
// by prompt-build time (Step 1 created it). An empty sessionId disables offload.
func saveOverflowToWorkspace(ctx *security.RequestContext, accountId, sessionId, filename, content string) string {
	if sessionId == "" {
		return ""
	}
	// This is a best-effort offload; degrade gracefully instead of panicking if
	// the DAO is unavailable (GetConversationDao returns nil when the metastore
	// DB manager can't be resolved).
	dao := core.GetConversationDao()
	if dao == nil {
		ctx.GetLogger().Warn("analyzer: conversation DAO unavailable for workspace overflow", "session_id", sessionId)
		return ""
	}
	conv, err := dao.GetConversationBySession(accountId, sessionId)
	if err != nil || conv.ID == uuid.Nil {
		ctx.GetLogger().Warn("analyzer: cannot resolve conversation for workspace overflow", "error", err, "session_id", sessionId)
		return ""
	}
	if err := workspace.NewWorkspaceManager().SaveFile(ctx, accountId, conv.ID.String(), filename, content); err != nil {
		ctx.GetLogger().Warn("analyzer: failed to save overflow to workspace", "error", err, "file", filename)
		return ""
	}
	return filename
}

// sanitizeEventLabelsForPrompt returns a copy of the event's labels safe to
// render into the investigation prompt: any single value larger than
// maxEventLabelValueBytes is replaced inline with a pointer to a workspace file,
// and its full content is recorded in pending (filename -> content) for the
// caller to persist ON THE RUN BRANCH ONLY. Deferring the write keeps this
// function pure (no I/O) and ensures recovered / re-polled investigations —
// which build the prompt but never run the agent — do not touch the workspace,
// mirroring saveEvidenceLogsToWorkspace. The guard is generic and key-agnostic:
// it bounds values by size alone, with no knowledge of which key or provider
// produced them. It never mutates the stored event or the parsedLabels map used
// for workload resolution. Input is event.Labels (an `any` normally a
// JSON-object string); non-string or unparseable input is returned unchanged.
func sanitizeEventLabelsForPrompt(ctx *security.RequestContext, labels any, eventId string, pending map[string]string) any {
	labelsStr, ok := labels.(string)
	if !ok || labelsStr == "" {
		return labels
	}
	// Decode only the top level — values stay as raw JSON bytes (json.RawMessage),
	// so a huge nested value (e.g. a 460KB series array) is never recursively
	// decoded into Go structures just to measure and re-emit it. len(raw) is the
	// serialized size directly, and re-marshaling a RawMessage emits it verbatim
	// (no double-encoding).
	parsed := map[string]json.RawMessage{}
	if err := common.UnmarshalJson([]byte(labelsStr), &parsed); err != nil {
		// Not a JSON object we can filter key-by-key; bound the whole blob and
		// offload the full value.
		if len(labelsStr) > maxEventLabelValueBytes {
			file := fmt.Sprintf("event_labels_%s.txt", eventId)
			pending[file] = labelsStr
			return core.TruncateHead(labelsStr, maxEventLabelValueBytes) + fmt.Sprintf("\n…[%d bytes truncated — full labels in workspace file %s; if relevant, grep it, e.g. grep -i \"<keyword>\" %s | head -40]", len(labelsStr), file, file)
		}
		return labels
	}
	overflow := map[string]json.RawMessage{}
	sizes := map[string]int{}
	for k, raw := range parsed {
		if len(raw) > maxEventLabelValueBytes {
			overflow[k] = raw
			sizes[k] = len(raw)
		}
	}
	if len(overflow) == 0 {
		return labels
	}
	// Collect all oversized values into one workspace file, keyed by label name;
	// point each label at a bounded grep of it. The write happens on the run branch.
	blob, err := common.MarshalJsonIndent(overflow, "", "  ")
	if err != nil {
		return labels // can't offload safely; the total-prompt backstop still bounds it
	}
	file := fmt.Sprintf("event_labels_overflow_%s.txt", eventId)
	pending[file] = string(blob)
	for k := range overflow {
		ptr := fmt.Sprintf("[%d bytes — moved to workspace file %s (label %q); if relevant, inspect with a bounded grep, e.g. grep -i \"<keyword>\" %s | head -40]", sizes[k], file, k, file)
		if b, err := common.MarshalJson(ptr); err == nil {
			parsed[k] = b // replace the oversized value with the pointer string
		}
	}
	ctx.GetLogger().Warn("analyzer: offloaded oversized event-label values", "labels", sizes, "workspace_file", file)
	cleaned, err := common.MarshalJson(parsed)
	if err != nil {
		return labels
	}
	return string(cleaned)
}

// capInvestigationPrompt bounds the fully assembled investigation prompt to
// maxInvestigationPromptBytes. When over budget the FULL text is recorded in
// pending (for the caller to persist on the run branch) and the inline prompt is
// condensed to the head (event context) and tail (required output-section
// instructions) with a pointer to that file — nothing is lost, the agent can
// grep the full context on demand, yet the per-iteration prompt stays bounded.
// Returns the input unchanged when within budget; logs when it fires.
func capInvestigationPrompt(ctx *security.RequestContext, prompt, eventId string, pending map[string]string) string {
	if len(prompt) <= maxInvestigationPromptBytes {
		return prompt
	}
	file := fmt.Sprintf("event_investigation_context_%s.txt", eventId)
	pending[file] = prompt
	ctx.GetLogger().Warn("analyzer: assembled investigation prompt exceeded cap",
		"original_bytes", len(prompt), "cap", maxInvestigationPromptBytes, "workspace_file", file)
	truncated := core.TruncateMiddle(prompt, maxInvestigationPromptBytes*3/4, maxInvestigationPromptBytes/4)
	return truncated + fmt.Sprintf("\n\n[The investigation context above was condensed from %d bytes; the full context is in workspace file %s. If you need a detail truncated above, grep it, e.g. grep -in \"<keyword>\" %s | head -40.]", len(prompt), file, file)
}

// codeAlreadyThereRule is shared by both code-analysis blocks.
//
// 09-20 benchmark, clean-run failures R0159 / R0167 / R0219 and the three
// llm-gateway runs: each prescribed a change that was already merged. The
// investigation never asks whether what it is about to recommend exists. The
// code stage does ask (codeOutcomeNoOp) but it runs afterwards, once the
// recommendation is already written.
const codeAlreadyThereRule = "- Before you recommend a code change, establish whether it is already there: ask `code_analyzer` for the BEHAVIOUR you are about to request — the retry, the guard, the readiness check — not only for the failing code.\n"

// buildCodeCapabilityBlock is the guidance appended to the investigation prompt
// (#37005): it tells the debug agent which repository / values file is reachable
// for this workload, that it should localise a concluded change with
// code_analyzer, and to end with a <change_plan> block the pipeline can act on.
// Returns "" when nothing is reachable.
func buildCodeCapabilityBlock(caps *services_server.EventCodeCapabilities, namespace, workload string) string {
	if !caps.HasAny() {
		return ""
	}

	var b strings.Builder
	b.WriteString("\n\n## Code Analysis\n")
	if caps.Source != nil {
		if namespace == "" {
			// A VM service: no workload or namespace to name.
			fmt.Fprintf(&b, "The application source for this VM service is `%s`", caps.Source.Repo)
		} else {
			fmt.Fprintf(&b, "The application source for `%s` in `%s` is `%s`", workload, namespace, caps.Source.Repo)
		}
		if caps.Source.Commit != "" {
			fmt.Fprintf(&b, " at commit `%s`", caps.Source.Commit)
		}
		b.WriteString(". `code_analyzer` is available.\n")
		if caps.Source.Branch != "" {
			fmt.Fprintf(&b, "- The service runs the `%s` branch: pass it as the branch to `code_analyzer`.\n", caps.Source.Branch)
		}
		b.WriteString("- When incident-window evidence supports a code defect, call `code_analyzer` in **explore mode** with the resource, time window, observed failure, causal mechanism, and distinctive log strings (including any filename:lineno). Ask it to verify the mechanism against the deployed revision and identify the exact repo-relative file(s). A log-string match alone does not establish a defect. Keep optional hardening suggestions in prose; they do not justify an automated change plan.\n")
		b.WriteString(codeAlreadyThereRule)
		// Only ~2.5% of workloads carry a revision annotation today and they are
		// almost all ours, so this bullet is absent for most workloads. Keep it
		// to the fact and the disclosure: which branch *should* be deployed is
		// the operator's release policy, not something to infer here (prod
		// legitimately lags the default branch under main -> test -> prod).
		if caps.Source.Commit != "" {
			fmt.Fprintf(&b, "- `%s` is the revision the running image was built from. Compare the code at that revision with the repository's default branch in the area you are about to change, and report what differs and which commit introduced it. Do not propose a change that another revision already contains; state where it already exists instead. Which revision ought to be deployed is not yours to decide.\n", caps.Source.Commit)
		}
	}
	if caps.Deployment != nil {
		fmt.Fprintf(&b, "The deployment values for `%s` are in `%s`: `%s`.\n", workload, caps.Deployment.Repo, caps.Deployment.ValuesPath)
		b.WriteString("- If you conclude a resource limit is genuinely too low, that is an actionable change: name the values file and the exact target value.\n")
	}
	b.WriteString("\nIf — and ONLY if — you concluded an actionable change, end your response with this block (omit it entirely for an intentional change, an infra fault, an inconclusive result, or a purely operational remedy such as restarting or adding an integration):\n")
	b.WriteString("<change_plan>\n")
	b.WriteString("kind: source | deployment\n")
	b.WriteString("files: <repo-relative path(s) code_analyzer identified, comma-separated; or the values file>\n")
	b.WriteString("change: <what to change, the incident evidence establishing why it is needed, and a focused regression check with its expected result; distinguish observed facts from hypotheses>\n")
	b.WriteString("target_value: <for a deployment change only: the exact value, e.g. 512Mi>\n")
	b.WriteString("</change_plan>\n")
	return b.String()
}

// buildNamedRepoBlock is the code-analysis offer for an event that no workload
// annotation maps to code but whose own labels name one of the account's
// repositories — a CI failure, for one. Without it such an investigation is
// never told code_analyzer can be used, and almost never reaches for it.
//
// It carries no <change_plan> contract: the repository is what the event says
// it concerns, not a mapping to what is deployed, so the code-fix stage stays
// behind the annotation-resolved capabilities. It makes no claim about a
// deployed revision for the same reason.
func buildNamedRepoBlock(repo string) string {
	if repo == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n## Code Analysis\n")
	fmt.Fprintf(&b, "This event names the repository `%s`. `code_analyzer` is available.\n", repo)
	b.WriteString("- When the evidence supports a code defect, call `code_analyzer` in **explore mode** with the observed failure, the causal mechanism, and distinctive log strings (including any filename:lineno). If the event names a branch or commit, pass it, so the code read is the code that failed. Ask it to verify the mechanism and identify the exact repo-relative file(s). A log-string match alone does not establish a defect.\n")
	b.WriteString(codeAlreadyThereRule)
	return b.String()
}

// vmServiceContainerID is the node-agent container_id an alert kept, which for a
// systemd service is its cgroup path. Event webhooks store their labels flat;
// other sources nest them under "labels", so both are read.
func vmServiceContainerID(parsedLabels map[string]any) string {
	if containerID, _ := parsedLabels["container_id"].(string); containerID != "" {
		return containerID
	}
	labels, _ := parsedLabels["labels"].(map[string]any)
	containerID, _ := labels["container_id"].(string)
	return containerID
}

// vmServiceCodeLink returns the repository and branch a user linked to the VM
// service an alert is about. Only an alert that kept the series' container_id
// label names its service; a host-level alert has no link to look up.
func vmServiceCodeLink(ctx *security.RequestContext, eventId string, parsedLabels map[string]any) services_server.VMServiceCodeLink {
	containerID := vmServiceContainerID(parsedLabels)
	if containerID == "" {
		return services_server.VMServiceCodeLink{}
	}
	dbm, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: unable to look up the VM service's linked repository", "error", err, "event_id", eventId)
		return services_server.VMServiceCodeLink{}
	}
	link, err := services_server.GetVMServiceCodeLink(dbm, eventId, containerID)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: unable to look up the VM service's linked repository", "error", err, "event_id", eventId, "container_id", containerID)
	}
	return link
}

// eventLabelValues returns the string values among an event's labels, one level
// of nesting included, for IntegrationRepoNamedBy. Label names are not
// consulted: which label carries a repository differs per event source.
func eventLabelValues(parsedLabels map[string]any) []string {
	values := []string{}
	for _, v := range parsedLabels {
		switch typed := v.(type) {
		case string:
			values = append(values, typed)
		case map[string]any:
			for _, nested := range typed {
				if s, ok := nested.(string); ok {
					values = append(values, s)
				}
			}
		}
	}
	return values
}

// genericEventKinds are category and finding type values that name no kind of event. Most alerts carry "issue" in
// both, and a search that leads with them finds nothing for some alert names (#42793).
var genericEventKinds = map[string]bool{"issue": true, "alert": true}

// eventKnowledgeHints names the kind of event for knowledge discovery. The
// title is left out: it describes one occurrence, and the investigation
// prompt already starts with it. Generic and repeated values are left out too.
func eventKnowledgeHints(event events.Event) []string {
	var hints []string
	seen := map[string]bool{}
	for _, v := range []string{event.Category, event.FindingType, event.AggregationKey} {
		v = strings.TrimSpace(v)
		key := strings.ToLower(v)
		if v == "" || genericEventKinds[key] || seen[key] {
			continue
		}
		seen[key] = true
		hints = append(hints, v)
	}
	return hints
}

// forecastTrendGuidance asks the report to lead with the climb an SLO forecast alert
// was raised on. Those alerts (source "forecast", from api-server's forecast package)
// fire on a trend over days, and their insights carry it: without this the
// investigation explains what is consuming the resource but never says how it got
// there or where it is heading, which is the point of the alert. condition is the
// event's condition label (cpu_throttling, cpu_saturation, memory_saturation).
func forecastTrendGuidance(source, condition string) string {
	if source != "forecast" {
		return ""
	}
	switch condition {
	case "memory_saturation":
		return memoryForecastTrendGuidance
	case "disk_saturation":
		return diskForecastTrendGuidance
	}
	return "\n\n## CPU SLO Forecast Alert\n" +
		"This alert was raised by Nudgebee's CPU SLO forecast on a gradual climb over days, not on a single spike. " +
		"In Quick Investigation, before the cause, state the trend from the Collected Evidence insights: the value on " +
		"each day (\"by day (daily mean)\"), the current value, the rate of increase, and CPU usage per pod against the " +
		"CPU limit. Show the daily values as a small markdown table (day | value | CPU usage per pod) inside Quick " +
		"Investigation, not under a heading of its own. When the forecast insight lists a \"projected daily mean\", " +
		"continue the same table with one row per projected day after the observed days, marking each day " +
		"\"(projected)\" and leaving its CPU usage per pod as \"-\"; never invent rows the insights do not give. For a " +
		"projection, also state when the threshold is expected to be reached and the suggested CPU limit from the " +
		"forecast insight; for a breach, say that the climb is still rising when the insight says so. Then explain " +
		"what is driving the climb."
}

// memoryForecastTrendGuidance is forecastTrendGuidance for a memory SLO: one container's
// RSS against its own memory limit, with OOM restarts as evidence only.
const memoryForecastTrendGuidance = "\n\n## Memory SLO Forecast Alert\n" +
	"This alert was raised by Nudgebee's memory SLO forecast on a gradual climb over days of ONE container's RSS " +
	"(the container named in the title and the container label) as a share of its own memory limit, per pod and " +
	"the highest pod. In Quick Investigation, before the cause, state the trend from the Collected Evidence " +
	"insights: the value on each day (\"by day (daily mean of hourly peaks)\"), the current value, the rate of " +
	"increase, and the busiest pod's peak RSS against the memory limit, in MiB. The values are hourly peaks because " +
	"a container is OOM-killed at its peak, not its average. Show the daily values as a small markdown table (day | " +
	"value | peak RSS of busiest pod) inside Quick Investigation, not under a heading of its own. When the forecast " +
	"insight lists a \"projected daily mean\", continue the same table with one row per projected day after the " +
	"observed days, marking each day \"(projected)\" and leaving its RSS as \"-\"; never invent rows the insights " +
	"do not give. For a projection, also state when the threshold is expected to be reached and the suggested " +
	"memory limit from the forecast insight. If an insight reports restarts with last exit OOMKilled, say so, and " +
	"say that the container's OOMKilled alert (if one was raised) covers the kills; never present that count as a " +
	"number of OOM kills. Then explain what is driving the climb (a leak, a growing cache or working data, more " +
	"load), naming the container."

// diskForecastTrendGuidance is forecastTrendGuidance for a disk SLO: one
// PersistentVolumeClaim's used bytes against its capacity. The fix is a resize, not a
// limit, and it is only possible when the StorageClass allows volume expansion.
const diskForecastTrendGuidance = "\n\n## Disk SLO Forecast Alert\n" +
	"This alert was raised by Nudgebee's disk SLO forecast on a gradual climb over days of ONE PersistentVolumeClaim's " +
	"used bytes (the claim named in the title and the persistentvolumeclaim label) as a share of its capacity. In " +
	"Quick Investigation, before the cause, state the trend from the Collected Evidence insights: the value on each " +
	"day (\"by day (daily mean)\"), the current value, the rate of increase, and the used GiB against the capacity. " +
	"Show the daily values as a small markdown table (day | value | disk used) inside Quick Investigation, not under " +
	"a heading of its own. When the forecast insight lists a \"projected daily mean\", continue the same table with " +
	"one row per projected day after the observed days, marking each day \"(projected)\" and leaving its used GiB as " +
	"\"-\"; never invent rows the insights do not give. For a projection, lead with when the volume is expected to " +
	"reach the threshold, and give the suggested capacity from the forecast insight. A volume can only be resized " +
	"when its StorageClass has allowVolumeExpansion: true, and a resize cannot be undone. Then explain what is " +
	"filling it (data growth, logs or WAL that are not rotated or compacted, a retention setting), and whether " +
	"removing data is an alternative to a resize."

// capNamespace / capWorkload are the event's resolved workload
// (resolveEventWorkload); the caller resolves them once and reuses them.
func generateEventAnalysisPrompt(ctx *security.RequestContext, event events.Event, request EventAnalysisRequest, response EventAnalysisResponse, parsedLabels map[string]any, anaylsisRepo *events.EventAnalysisRepository, pending map[string]string, window investigationWindow, hasWindow bool, capNamespace, capWorkload string) (string, string, bool, string, *tools.RunbookRef, *services_server.EventCodeCapabilities, string, error) {
	// runbookRef holds the runbook resolved from the event's runbook_url label
	// (if any), so the caller can cite it in the synthesized analysis.
	var runbookRef *tools.RunbookRef
	eventDefinition, annotations, err := anaylsisRepo.GetEventRuleDefinition(ctx, request.AccountId, event.AggregationKey)
	if err != nil {
		ctx.GetLogger().Error("analyzer: unable to get rule definition", "error", err, "rule", event.AggregationKey)
		eventDefinition = "n/a" // Default value if fetching fails
	}

	windowStart, windowEnd := common.FormatPresentationTime(event.StartsAt), "ongoing"
	if event.EndsAt != nil {
		windowEnd = common.FormatPresentationTime(event.EndsAt)
	}
	if hasWindow {
		windowStart, windowEnd = window.startString(), window.endString()
	}

	// do rootcause analysis
	// Arg order must match the %s placeholders in event_investigation.txt:
	// id, definition, title, description, labels, time, window start, window
	// end, source, summary.
	eventAnalsysisPrompt := prompts.GetPromptWithRunbookSteps(ctx.GetContext(), prompts.PromptEventInvestigation, request.AccountId, knowledge.RunbookStepsEnabled(ctx.GetLogger(), ctx.GetSecurityContext().GetTenantId(), request.AccountId), request.EventId, eventDefinition, event.Title, event.Description, sanitizeEventLabelsForPrompt(ctx, event.Labels, request.EventId, pending), common.FormatPresentationTime(event.UpdatedAt), windowStart, windowEnd, event.Source, response.Summary)

	// Add account context (cloud provider) to help the LLM tailor its output
	if cloudProvider := agents.GetCloudProviderForAccount(request.AccountId); cloudProvider != "" {
		eventAnalsysisPrompt = eventAnalsysisPrompt + "\n\n**Account Context:** This account's infrastructure is on " + cloudProvider + ". Tailor your analysis, examples, and recommendations to this infrastructure type."
	}

	// #37005: resolve which repository / deployment values file this workload maps
	// to BEFORE the investigation runs, tell the debug agent so it can localise a
	// concluded change with code_analyzer, and require a <change_plan> block the
	// pipeline gates on. Only appended when a git integration is configured — with
	// no integration there is nothing to act on.
	var codeCapabilities *services_server.EventCodeCapabilities
	var namedRepo string
	if isGitIntegrationConfigured(request.AccountId) {
		if capNamespace != "" && capWorkload != "" {
			if dbm, dbErr := common.GetDatabaseManager(common.Metastore); dbErr == nil {
				if resolved, capErr := services_server.ResolveEventCodeCapabilities(ctx, dbm, request.AccountId, services_server.SourceCodeAnnotationOptions{
					EventId:      request.EventId,
					WorkloadName: capWorkload,
					Namespace:    capNamespace,
				}); capErr == nil {
					codeCapabilities = resolved
				} else {
					ctx.GetLogger().Warn("analyzer: unable to resolve code capabilities for investigation prompt", "error", capErr, "event_id", request.EventId)
				}
			}
			eventAnalsysisPrompt = eventAnalsysisPrompt + buildCodeCapabilityBlock(codeCapabilities, capNamespace, capWorkload)
		}
		// No annotation maps this event to code. A VM service the user linked to a
		// repository is a source capability like a workload's git.repo annotation,
		// so the code-fix stage can act on it. Otherwise the event's own labels
		// may name a repository, which is offered for verifying a cause and kept
		// out of codeCapabilities, the thing the code-fix stage gates on.
		if !codeCapabilities.HasAny() {
			if link := vmServiceCodeLink(ctx, request.EventId, parsedLabels); link.Repo != "" {
				namedRepo = link.Repo
				codeCapabilities = &services_server.EventCodeCapabilities{
					Source: &services_server.SourceCapability{Repo: link.Repo, Branch: link.Branch},
				}
				eventAnalsysisPrompt = eventAnalsysisPrompt + buildCodeCapabilityBlock(codeCapabilities, "", "")
			} else {
				namedRepo = agents.IntegrationRepoNamedBy(ctx, request.AccountId, eventLabelValues(parsedLabels))
				eventAnalsysisPrompt = eventAnalsysisPrompt + buildNamedRepoBlock(namedRepo)
			}
		}
	}

	// Surface the evidence already collected on this event (logs plus metric /
	// trace / alert insights) into the investigation prompt. The investigation
	// prompt is an audit of "what is provided" — but previously it only received
	// the event definition, labels and preliminary summary, never the enriched
	// evidence the events tool attaches to the event. That made thin-payload
	// alerts (cloud metric alerts especially) report "Data Assessment:
	// Insufficient" for logs the event actually carried (e.g. a GCP load-balancer
	// 429 event whose access logs — source IP, URI, Cloud Armor policy — sat in
	// ErrorLogData but never reached the agent). Treat it as provided data.
	if evidenceContext := buildInvestigationEvidenceContext(event.Evidences); evidenceContext != "" {
		eventAnalsysisPrompt = eventAnalsysisPrompt +
			"\n\n## Collected Evidence\nThe following evidence was already gathered for this event. Treat it as part of the provided data and use it in your assessment before judging whether data is sufficient:\n\n" +
			core.TruncateHead(evidenceContext, maxInvestigationEvidenceBytes)
	}
	forecastCondition, _ := parsedLabels["condition"].(string)
	eventAnalsysisPrompt += forecastTrendGuidance(event.Source, forecastCondition)

	// #41579: the assembly is fetched here and put in the prompt. The
	// orchestrator does not declare get_event_incident_assembly, so the
	// gap-filling wording below sent it to the events sub-agent for the same
	// data in ~65% of runs; that wording is now only the fetch-failed fallback.
	if assembly, ok := incidentAssemblyForPrompt(ctx, request, parsedLabels); ok {
		eventAnalsysisPrompt = eventAnalsysisPrompt + buildInlinedRelatedAlertsBlock(assembly, request.AccountId)
	} else {
		eventAnalsysisPrompt = eventAnalsysisPrompt + buildRelatedAlertsUnavailableBlock()
	}

	accountPrompt, _, _ := core.AgentAdditionalInstructionsAndToolsAndConfigs(ctx, request.AccountId, "event_log_analysis")
	debugAnalysisEnabled := true
	debugAnalysisSkipReason := ""
	if source, ok := parsedLabels["nb_webhook_source"].(string); ok && strings.HasPrefix(source, "datadog") {
		// Allow accounts to bypass the service label requirement via feature flag
		serviceCheckDisabled, _ := common.IsFeatureEnabledForAccount("EVENT_INVESTIGATION_SKIP_SERVICE_LABEL_CHECK", ctx.GetSecurityContext().GetTenantId(), request.AccountId)
		if !serviceCheckDisabled {
			// The gate is "we cannot tell which service this is about", but it was
			// asking only whether Datadog happened to send a service/services
			// label. By this point the pipeline has already resolved the subject
			// itself — and the log query that ran for this very event used it.
			// Without this fallback, an event with subject_owner=workflow-server,
			// subject_owner_kind=Deployment, subject_namespace=nudgebee and 1000
			// collected log lines had its log analysis AND its investigation
			// written as COMPLETED with an empty body, so the investigate page
			// showed nothing at all.
			hasServiceLabel := common.HasNonEmptyValue(parsedLabels["services"]) || common.HasNonEmptyValue(parsedLabels["service"])
			hasResolvedSubject := event.SubjectNamespace != "" &&
				(event.SubjectOwner != "" || event.SubjectName != "")
			if !hasServiceLabel && !hasResolvedSubject {
				debugAnalysisEnabled = false
				debugAnalysisSkipReason = "skipped - event identifies no service: no 'service'/'services' label and no resolved subject"
			} else {
				debugAnalysisEnabled = true
				debugAnalysisSkipReason = ""
			}
		}
	}
	if debugAnalysisEnabled {
		// check prompt instructions
		userPrompt := ""
		// Prometheus/Alertmanager and NewRelic alerts carry a `runbook_url`
		// label. Resolve it to real runbook *content* — Confluence and
		// ServiceNow are fetched with the account's integration credentials,
		// any other host is fetched as a public page — and inject the body so
		// automatic RCA actually reads the runbook instead of the operator's
		// curated steps never reaching the LLM. Fetch is bounded and fails
		// open: on any error we fall through to the runbook annotation / DB
		// knowledge_base below.
		var labelFailure *tools.RunbookRef
		if rbURL, ok := parsedLabels["runbook_url"].(string); ok && strings.TrimSpace(rbURL) != "" {
			if ref, rbErr := tools.ResolveRunbook(request.AccountId, rbURL); rbErr != nil {
				ctx.GetLogger().Debug("analyzer: unable to resolve runbook_url", "error", rbErr, "runbook_url", rbURL)
				labelFailure = tools.RunbookFailure(rbURL, rbErr)
			} else {
				runbookRef = &ref
				userPrompt = "Refer to the following runbook while analyzing the event:\n" + ref.Text
			}
		}
		// Some teams write the runbook link into the alert description
		// ("runbook: https://confluence…/display/OPS/Page") instead of setting
		// the label. The label wins when it resolved.
		if runbookRef == nil {
			if ref := tools.ResolveRunbookFromText(request.AccountId, event.Description); ref != nil {
				runbookRef = ref
				if ref.Err != "" {
					ctx.GetLogger().Warn("analyzer: unable to resolve runbook link in description", "error", ref.Err, "runbook_url", ref.URL)
				} else {
					userPrompt = "Refer to the following runbook while analyzing the event:\n" + ref.Text
				}
			}
		}
		// A label that failed to read is reported in the RCA unless the
		// description supplied a runbook that did.
		if labelFailure != nil && (runbookRef == nil || runbookRef.Err != "") {
			runbookRef = labelFailure
		}
		if userPrompt == "" && annotations != nil && annotations["runbook"] != nil {
			if r, ok := annotations["runbook"].(string); ok {
				userPrompt = r
			}
		}
		// check for knowledge base articles
		if userPrompt == "" {
			if kb, found := anaylsisRepo.GetKnowledgebase(ctx, event.AggregationKey); found {
				userPrompt = "Refer to the following knowledge base article(s) while analyzing the event:\n"
				userPrompt += "**Description:**" + kb.Description + "\n"
				userPrompt += "**Diagnosis:**" + kb.Diagnosis + "\n"
				userPrompt += "**Impact:**" + kb.Impact + "\n"
				userPrompt += "**Mitigation:**" + kb.Mitigation + "\n"
			}
		}
		if userPrompt != "" {
			eventAnalsysisPrompt = "## Troubleshooting Steps For Investigation (CRITICAL) -\n" + userPrompt + "\n\n" + eventAnalsysisPrompt
		}
	}
	return capInvestigationPrompt(ctx, eventAnalsysisPrompt, request.EventId, pending), accountPrompt, debugAnalysisEnabled, debugAnalysisSkipReason, runbookRef, codeCapabilities, namedRepo, err
}

// saveEventRunbookReference persists the runbook resolved for this event as a
// knowledge_base conversation reference, so it appears in the Additional
// Contexts panel alongside every other context source — not only as a prose
// footer inside the analysis text. Keyed to the investigation's message, so a
// regenerate writes its own row and a re-served analysis writes none.
// Best-effort: a failed insert must not fail the analysis.
func saveEventRunbookReference(ctx *security.RequestContext, accountId string, resp core.NBAgentResponse, ref *tools.RunbookRef) {
	if ref == nil || ref.Err != "" || resp.ConversationId == "" {
		return
	}
	url := strings.TrimSpace(ref.URL)
	if url == "" {
		return
	}
	title := strings.TrimSpace(ref.Title)
	if title == "" {
		title = url
	}
	metadata := map[string]any{
		"name":    title,
		"subject": title,
		"url":     url,
		"source":  ref.Source,
		"via":     "event_runbook",
	}
	// Snippet of the fetched runbook body so the Additional Contexts row shows
	// what was actually injected — there is no llm_knowledgebases row to pull
	// content from for a fetched page.
	if snippet := strings.TrimSpace(ref.Text); snippet != "" {
		metadata["content"] = core.TruncateHead(snippet, 700)
	}
	err := core.GetConversationDao().SaveAgentReferences(accountId, resp.ConversationId, resp.MessageId, resp.AgentId, []core.AgentReference{{
		Type: core.AgentReferenceTypeKB,
		// The runbook is a fetched page, not an llm_knowledgebases row — use a
		// stable URL-derived id so repeated saves of the same runbook dedupe.
		ReferenceID: fmt.Sprintf("runbook:%x", sha256.Sum256([]byte(url))),
		Metadata:    metadata,
	}})
	if err != nil {
		ctx.GetLogger().Warn("analyzer: unable to save runbook reference", "error", err, "conversation_id", resp.ConversationId)
	}
}

// appendRunbookReference adds a deterministic, clickable citation for the
// resolved runbook to the synthesized analysis, so the source stays visible in
// the UI even when the model doesn't echo it in its own output. No-op when no
// runbook was resolved from the event's runbook_url label.
func appendRunbookReference(detailed string, ref *tools.RunbookRef) string {
	if ref == nil || strings.TrimSpace(ref.URL) == "" {
		return detailed
	}
	if ref.Err != "" {
		return strings.TrimRight(detailed, "\n") + "\n\n---\n\n**📖 Runbook not read:** the alert links to " + ref.URL + " but it could not be read (" + ref.Err + "). This analysis did not follow that runbook.\n"
	}
	label := strings.TrimSpace(ref.Title)
	if label == "" {
		label = ref.URL
	}
	src := ""
	if ref.Source != "" {
		src = " (" + ref.Source + ")"
	}
	return strings.TrimRight(detailed, "\n") + "\n\n---\n\n**📖 Runbook reference" + src + ":** [" + label + "](" + ref.URL + ")\n"
}

// appendFollowedProcedures names the knowledge-base procedures (SOPs, runbooks)
// the investigation loaded, from what the run recorded rather than from the
// model's own prose, so the answer names them even when the model forgets.
// No-op when none was loaded.
func appendFollowedProcedures(detailed string, titles []string) string {
	if len(titles) == 0 {
		return detailed
	}
	return strings.TrimRight(detailed, "\n") + "\n\n**📖 Runbook followed:** " + strings.Join(titles, ", ") + "\n"
}

// buildEventSummaryQuery is the step-1 prompt of the automatic analysis pipeline.
//
// It is framed as an on-call brief on purpose. Step 1 is the only stage that runs
// the events agent, so it is still where the triage tools get exercised — but the
// triage *mechanics* (score-factor arithmetic, triage rule ids, nb_status internals,
// dedup-chain bookkeeping) are internal bookkeeping already stored in structured
// columns, and the earlier version of this query asked for them in prose. Measured
// over 423 dev summaries, that pushed ~77% of the summary body into triage narration
// before the reader learned what was broken — and because the summary is fed verbatim
// into the investigation prompt and into synthesizeDetailedResponse, every later stage
// paid for it too. The tools are still called; only their output framing is
// constrained. Degrades to a plain summary when no triage data is recorded yet.
func buildEventSummaryQuery(eventId string) string {
	return buildEventBriefQuery(eventId, false)
}

// investigationConversationTitle names an event investigation's conversation.
// The Investigations tab and the investigation counts find the event by the id
// in this title, so it is set here rather than left to title generation: once
// step 1 ran through the plain LLM agent (#41579), every investigation was
// titled "Processing LLM Request" and dropped out of both.
func investigationConversationTitle(eventId string) string {
	return "Event details - " + eventId
}

// resetInvestigationConversation deletes the investigation's conversation in session before a run that regenerates,
// or when there is none or it failed, so the run starts in a fresh one. With the remediation loop on the
// conversation is the alert's one conversation (its plans, approvals and runs too), so it is never deleted: the
// run's own messages are told apart by its run id (stage recovery), and the title names the event now investigated
// so the Investigations tab lists it. Only a flag read as off deletes: when the flag cannot be read nothing is
// changed, and false says the run must not start now (it is retried, as a stuck analysis is). A conversation it
// keeps that has grown past alertConversationRotateAfter is archived instead (rotateAlertConversation).
func resetInvestigationConversation(ctx *security.RequestContext, request *EventAnalysisRequest, session string, conv core.Conversation) bool {
	deletes := request.Regenerate || conv.ID == uuid.Nil || conv.Status == core.ConversationStatusFailed
	loopOn, err := events.RemediationLoopRead(request.AccountId)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: remediation loop flag not read, the alert's conversation is left as it is", "error", err, "session_id", session)
		return !deletes || conv.ID == uuid.Nil
	}
	if conv.ID != uuid.Nil && (loopOn || !deletes) && rotateAlertConversation(ctx, request.AccountId, request.EventId, session, conv, loopOn) {
		// The stages create a fresh conversation in session, titled with this event, and name the archived one.
		request.previousConversation = conv.ID.String()
		return true
	}
	if loopOn {
		title := investigationConversationTitle(request.EventId)
		if conv.ID != uuid.Nil && (conv.Title == nil || *conv.Title != title) {
			if err := core.GetConversationDao().UpdateConversationTitle(conv.ID.String(), title); err != nil {
				ctx.GetLogger().Warn("analyzer: conversation title not updated", "error", err, "session_id", session)
			}
		}
		return true
	}
	if deletes {
		if err := core.DeleteConversationBySession(session, request.AccountId, request.UserId); err != nil {
			ctx.GetLogger().Error("analyzer: unable to delete conversation", "error", err)
		}
	}
	return true
}

// alertConversationRotateAfter is how many generation messages (one per stage turn) an alert's conversation
// holds before the next investigation run archives it and starts a fresh one, so it stops growing with every firing
// (#44529: 600 runs, and loading them took the app down). The app's first load shows the same window (#44530).
const alertConversationRotateAfter = 50

// rotateAlertConversation archives the alert's conversation conv (in session, event-<fingerprint>) when it holds
// more than alertConversationRotateAfter generation messages, and reports whether it did. Archiving renames its
// session_id to events.SessionIdPrefixEventArchived + <fingerprint> + "-" + <unix ms> in one UPDATE: nothing is
// deleted or moved, every row stays with its conversation (its cost history too), and renaming it back undoes it.
// Its stages ran without conversation history and found their messages by run id, so the next run needs nothing
// from it. It is never archived while a turn runs or waits in it, and with the remediation loop on only when
// nothing of the alert is open (investigationBlocked) and no plan was proposed in its chat within 24 hours, which
// the proposal cap counts by session (chatProposalCount). A conversation that already has a turn for eventId is
// kept: this is a retry of that event's run, whose stages recover what they wrote from it (messagesForEvent). Any
// read that fails leaves it as it is.
func rotateAlertConversation(ctx *security.RequestContext, accountId, eventId, session string, conv core.Conversation, loopOn bool) bool {
	switch conv.Status {
	case core.ConversationStatusInProgress, core.ConversationStatusWaiting, core.ConversationStatusWaitingForClientTool:
		return false
	}
	fingerprint, ok := events.AlertFingerprintOfSession(session)
	if !ok || eventId == "" {
		return false
	}
	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: alert conversation not checked for archiving", "error", err, "session_id", session)
		return false
	}
	if loopOn {
		reason, err := investigationBlocked(ctx.GetContext(), dbManager.Db, accountId, fingerprint)
		if err != nil {
			ctx.GetLogger().Warn("analyzer: alert conversation not archived, its open remediation not read", "error", err, "session_id", session)
			return false
		}
		if reason != "" {
			return false
		}
		proposed, err := chatProposalCount(ctx.GetContext(), dbManager.Db, session, accountId)
		if err != nil {
			ctx.GetLogger().Warn("analyzer: alert conversation not archived, its chat proposals not counted", "error", err, "session_id", session)
			return false
		}
		if proposed > 0 {
			return false
		}
	}
	archived := events.SessionIdPrefixEventArchived + fingerprint + "-" + strconv.FormatInt(time.Now().UnixMilli(), 10)
	// The status is checked again in the UPDATE: a person's turn may start in the conversation meanwhile.
	result, err := dbManager.Db.ExecContext(ctx.GetContext(), `UPDATE llm_conversations SET session_id = $2
		 WHERE id = $1::uuid AND session_id = $3 AND status NOT IN ('IN_PROGRESS', 'WAITING', 'WAITING_FOR_CLIENT_TOOL')
		   AND EXISTS (SELECT 1 FROM llm_conversation_messages WHERE conversation_id = $1::uuid AND message_type = 'generation' OFFSET $4)
		   AND NOT EXISTS (SELECT 1 FROM llm_conversation_messages WHERE conversation_id = $1::uuid AND message_type = 'generation' AND strpos(message, $5) > 0)`,
		conv.ID.String(), archived, session, alertConversationRotateAfter, eventId)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: alert conversation not archived", "error", err, "session_id", session)
		return false
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return false
	}
	ctx.GetLogger().Info("analyzer: alert conversation archived, the run starts a fresh one", "session_id", session,
		"archived_session_id", archived, "conversation_id", conv.ID.String())
	return true
}

// buildEventBriefQuery is the step-1 instruction. With prefetched=false it asks
// the events agent to call the tools; with prefetched=true (#41579) the reads
// have already run (buildDirectEventBriefQuery appends their outputs), so the
// same five sections are asked "from" each output instead. Only those source
// phrases differ; the format is one text so the two paths cannot drift.
func buildEventBriefQuery(eventId string, prefetched bool) string {
	opening := "Get the details of Event with id - " + eventId + ". "
	triageSource := "Call get_event_triage_explanation and state"
	assemblySource := "Call get_event_incident_assembly and report"
	if prefetched {
		opening = "The details of Event with id - " + eventId + " (get_event_by_id), its get_event_triage_explanation, its " +
			"get_event_incident_assembly and a summary of its metric evidence (get_event_evidence) are provided below; " +
			"look for the measured value anywhere in the event details first (alert data, log and kernel lines, pod status), " +
			"then in the metric summary. These outputs are a subset of the event's evidence: when a value is not in them, " +
			"leave it out — never write that it is unavailable, missing or unknown, because the later investigation reads " +
			"this brief and would take that as proof the data does not exist. " +
			"An output that reads NOT LOADED was not fetched: for every section drawn from it (get_event_by_id for What is " +
			"broken and Priority, get_event_triage_explanation for Since when, get_event_incident_assembly for What changed " +
			"just before and What else is firing), write the single bullet \"- Not checked in this brief.\" instead of " +
			"saying that nothing qualifies. "
		triageSource = "From the get_event_triage_explanation output, state"
		assemblySource = "From the get_event_incident_assembly output, report"
	}
	return opening +
		"Write it up as an on-call brief for an engineer who was just paged and has never seen this alert before.\n\n" +
		"Reply with EXACTLY these five sections, in this order, using these headings verbatim as markdown H3 headings " +
		"(`### What is broken`) and `- ` bullets under each. Do not number the sections, do not bold the headings, " +
		"do not add sections of your own:\n" +
		"### What is broken\n" +
		"The affected resource, the symptom, and the measured value against the threshold that fired. Include the " +
		"specific failing identifier the alert carries when there is one — endpoint/path and status code, container " +
		"name, volume, query, error message — and the actual measured value, not just the threshold.\n" +
		"### Since when\n" +
		triageSource + " the firing history in ONE bullet: first seen, occurrence number in " +
		"the current chain, how often it has fired recently.\n" +
		"### What changed just before\n" +
		assemblySource + " its cause tiers (cause.config_changes and cause.upstream): changes " +
		"and deploys on the affected resource itself or on something it depends on, each with how long before the alert " +
		"it happened. If nothing qualifies, say so in one bullet.\n" +
		"### What else is firing\n" +
		"From the same get_event_incident_assembly result, list the same_incident entries (other signals and cross-source " +
		"copies of this same incident) and the impact entries (alerts on things that depend on this resource), each with " +
		"its subject and how long before or after this alert it fired. Nearest in time first, at most 5 bullets, and say " +
		"which are confirmed part of this incident versus unconfirmed candidates — the assembly groups by timing and " +
		"topology, not by proven causality. SKIP the chronic tier entirely — those fire at their normal background rate " +
		"and are not part of this incident. Omit anything you cannot tie to this event. If nothing qualifies, say so in " +
		"one bullet.\n" +
		"### Priority\n" +
		"The computed priority and score, in ONE bullet.\n\n" +
		"Do NOT include a section on how Nudgebee triaged the event. Do NOT reproduce the score-factor arithmetic, " +
		"triage rule ids, nb_status internals or deduplication-chain mechanics — they are internal bookkeeping, not " +
		"incident content. Keep the whole brief under 300 words, in short bullets."
}

// maxInlinedAssemblyBytes caps the incident assembly put in the investigation
// prompt. Dev 10-17..19: assembly output p50 4.8 KB, p99 10.3 KB (chronic items
// included, which are folded to a count here); investigation prompts peak at
// 43 KB, so this keeps them under maxInvestigationPromptBytes and out of its
// middle cut.
const maxInlinedAssemblyBytes = 8000

// incidentAssemblyForPrompt fetches the event's incident assembly for the
// investigation prompt. ok=false (the fetch failed) keeps the
// fetch-it-yourself wording.
func incidentAssemblyForPrompt(ctx *security.RequestContext, request EventAnalysisRequest, parsedLabels map[string]any) (string, bool) {
	data, err := callEventReadTool(ctx, request, parsedLabels, tools.IncidentAssemblyTool{}, map[string]any{"event_id": request.EventId})
	if err != nil {
		ctx.GetLogger().Warn("analyzer: incident assembly unavailable for the investigation prompt, leaving it to the agent", "error", err, "event_id", request.EventId)
		return "", false
	}
	return data, true
}

// buildRelatedAlertsUnavailableBlock replaces the Related-Alert Candidates
// section when the assembly fetch failed. It names no tool: the orchestrator
// does not declare get_event_incident_assembly, and the old "call it if
// missing" wording sent it to the events sub-agent instead (#41579).
func buildRelatedAlertsUnavailableBlock() string {
	return "\n\n## Related-Alert Candidates\nThe related-alert data for this event could not be loaded for this run. Do not " +
		"try to fetch it, and do not ask the events tool for this event's related alerts, details or triage explanation. " +
		"REQUIRED: end your analysis with a '### Related Alerts Check' section that says in one line that related alerts " +
		"could not be checked for this run."
}

// inlinedAssemblyKeyOrder writes the strongest candidates first, so the
// maxInlinedAssemblyBytes cut drops the weakest (co_firing, then bookkeeping).
// json.Marshal of a map would sort the keys and cut same_incident first.
var inlinedAssemblyKeyOrder = []string{"event_id", "root_identity", "topology_coverage", "same_incident", "cause", "impact", "same_node", "chronic_count", "co_firing"}

func marshalAssemblyFields(fields map[string]json.RawMessage) string {
	keys := append([]string(nil), inlinedAssemblyKeyOrder...)
	rest := make([]string, 0, len(fields))
	for k := range fields {
		if !slices.Contains(inlinedAssemblyKeyOrder, k) {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	keys = append(keys, rest...)

	var b strings.Builder
	b.WriteString("{")
	first := true
	for _, k := range keys {
		raw, ok := fields[k]
		if !ok {
			continue
		}
		if !first {
			b.WriteString(",")
		}
		first = false
		name, _ := json.Marshal(k)
		b.Write(name)
		b.WriteString(":")
		b.Write(raw)
	}
	b.WriteString("}")
	return b.String()
}

// buildInlinedRelatedAlertsBlock is the Related-Alert Candidates section when
// the assembly is already in hand. The chronic tier becomes a count: it is
// background noise the investigation must not cite as a cause, and it is the
// largest tier.
func buildInlinedRelatedAlertsBlock(assembly, accountId string) string {
	note := ""
	body := assembly
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(assembly), &fields); err == nil && fields != nil {
		if raw, ok := fields["note"]; ok {
			_ = json.Unmarshal(raw, &note)
			delete(fields, "note")
		}
		if raw, ok := fields["chronic"]; ok {
			var chronic []json.RawMessage
			if json.Unmarshal(raw, &chronic) == nil {
				fields["chronic_count"], _ = json.Marshal(len(chronic))
				delete(fields, "chronic")
			}
		}
		body = marshalAssemblyFields(fields)
	}
	var b strings.Builder
	b.WriteString("\n\n## Related-Alert Candidates\n")
	b.WriteString("This event's incident assembly (get_event_incident_assembly) is already included below. Do not call " +
		"get_event_incident_assembly, and do not ask the events tool for this event's related alerts, details or triage " +
		"explanation — that data is already here. It lists the alerts around this event grouped by timing and topology: " +
		"same_incident (this alert's other firings and cross-source copies), cause (config changes and upstream-dependency " +
		"alerts shortly before it), impact (dependent services alerting after it), co_firing (other alerts in the account " +
		"close in time with no known topology link) and chronic_count (how many background-noise alerts fire for that " +
		"subject at their normal rate — never a cause). These are candidates only — they may or may not be related. Verify " +
		"each against evidence before using it in your root-cause reasoning, and distinguish active causes from chronic " +
		"background noise.\n")
	b.WriteString("REQUIRED: end your analysis with a '### Related Alerts Check' section — one line per cause/impact candidate " +
		"listed below, each marked confirmed (with the evidence), ruled out (with the reason), or not assessed. Render each " +
		"candidate's alert name as a markdown link to its event page using that candidate's event_id from the data below: " +
		"[<alert title>](/investigate?id=<event_id>&accountId=" + accountId + "). If there are no cause or impact candidates, " +
		"say so in one line.\n")
	if note != "" {
		b.WriteString("\n" + note + "\n")
	}
	b.WriteString("\n```json\n" + core.TruncateHead(body, maxInlinedAssemblyBytes) + "\n```")
	return b.String()
}

// eventDirectBriefFlag switches step 1 from the events ReAct agent to a
// direct brief: the reads run in code and the LLM agent writes the brief in one
// call (#41579). On by default; a feature_flag row with status 'disabled' turns
// it off for that account or tenant.
const eventDirectBriefFlag = "EVENT_INVESTIGATION_DIRECT_BRIEF"

// eventDirectBriefEnabled is a variable so the e2e tests can pick either path
// without writing a feature_flag row.
var eventDirectBriefEnabled = readEventDirectBriefFlag

func readEventDirectBriefFlag(ctx *security.RequestContext, accountId string) bool {
	if ctx == nil || ctx.GetSecurityContext() == nil {
		return false
	}
	// Fails open: a DB error reads as enabled, the default.
	enabled, err := common.IsFeatureEnabledByDefaultForAccount(eventDirectBriefFlag, ctx.GetSecurityContext().GetTenantId(), accountId)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: unable to read direct brief flag, using the default", "error", err, "account_id", accountId, "enabled", enabled)
	}
	return enabled
}

// A report persistence error leaves the claimed report IN_PROGRESS for the
// recovery job instead of converting a transient database failure into FAILED.
var errEventReportPersistence = errors.New("event report persistence requires retry")

func analyzeEventUsingAgentsAndUpdateDb(ctx *security.RequestContext, request EventAnalysisRequest) (result EventAnalysisResponse, runErr error) {
	// Every investigation completion path ends here; with the loop on, the alert's plan is built now (#40734).
	// Only a completion the database confirms counts: the returned status isn't the record (the last return has none).
	defer func() {
		if runErr != nil || strings.EqualFold(result.Status, string(events.AnalysisStatusInProgress)) || !events.RemediationLoopOn(request.AccountId) {
			return
		}
		if dbManager, err := common.GetDatabaseManager(common.Metastore); err == nil {
			if confirmed, terminal := getConfirmedTerminalAnalysis(ctx, request, dbManager); terminal &&
				strings.EqualFold(confirmed.Status, string(events.AnalysisStatusCompleted)) {
				planAfterInvestigation(ctx, request.AccountId, request.EventId)
			}
		}
	}()
	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		ctx.GetLogger().Error("unable to get db", "error", err)
		return EventAnalysisResponse{}, err
	}
	eventAnalysisRepo := events.NewEventAnalysisRepositoryForAccount(ctx, dbManager, request.AccountId)

	eventData, err := getEventData(ctx, request)
	if err != nil {
		return EventAnalysisResponse{}, err
	}

	eventFingerprint := eventData.Fingerprint
	eventAggregationKey := eventData.AggregationKey

	parsedLabels := eventParsedLabels(eventData)

	// One incident window drives the prompt, the stored-log note and the tools'
	// default time range, so they cannot disagree about when the incident was.
	window, hasWindow := investigationWindowFor(ctx, eventAnalysisRepo, request.AccountId, eventData)
	if parsedLabels["start"] == nil && hasWindow {
		parsedLabels["start"] = window.Start.UnixMilli()
	}

	if parsedLabels["end"] == nil && hasWindow && window.End != nil {
		parsedLabels["end"] = window.End.UnixMilli()
	} else if parsedLabels["end"] == nil && !hasWindow && eventData.EndsAt != nil {
		parsedLabels["end"] = eventData.EndsAt.UnixMilli()
	} else if parsedLabels["end"] == nil {
		parsedLabels["end"] = time.Now().UnixMilli()
	}

	if eventFingerprint == "" {
		ctx.GetLogger().Warn("analyzer: event fingerprint is empty, using event_id as fingerprint", "event_id", request.EventId)
		eventFingerprint = request.EventId
		eventData.Fingerprint = request.EventId
	}

	parentConversationId := events.SessionIdPrefixEvent + eventFingerprint
	unlock, acquired, err := tryEventAnalysisLock(ctx.GetContext(), dbManager.Db, request.AccountId, eventFingerprint)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: unable to acquire event pipeline lock; leaving analysis for recovery", "event_id", request.EventId, "error", err)
		return EventAnalysisResponse{Status: string(events.AnalysisStatusInProgress), StatusReason: "event pipeline lock unavailable"}, nil
	}
	if !acquired {
		ctx.GetLogger().Info("analyzer: another worker owns the event pipeline", "event_id", request.EventId, "fingerprint", eventFingerprint)
		return EventAnalysisResponse{Status: string(events.AnalysisStatusInProgress)}, nil
	}
	defer unlock()
	defer func() {
		failureCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), 10*time.Second)
		defer cancel()
		persistCtx := security.NewRequestContext(failureCtx, ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
		if p := recover(); p != nil {
			markAllAnalysisFailed(persistCtx, eventAnalysisRepo, request.EventId, eventFingerprint, request.AccountId, eventAggregationKey, fmt.Sprint(p))
			panic(p)
		}
		if runErr != nil && !errors.Is(runErr, errEventReportPersistence) {
			markAllAnalysisFailed(persistCtx, eventAnalysisRepo, request.EventId, eventFingerprint, request.AccountId, eventAggregationKey, runErr.Error())
		}
	}()

	// The run marks its rows live while it holds the lock, whatever the remediation loop flag says, so a flip of the
	// flag mid-run neither restarts it (recovery and the automatic turns see a live run) nor runs it twice (the lock).
	defer startPipelineHeartbeat(dbManager.Db, request.AccountId, request.EventId)()
	// With the remediation loop on the pipeline holds the alert's one conversation for its whole run (the lock
	// above, kept live by the heartbeat), names its run on every stage turn, and waits while the conversation is
	// someone else's (investigationBlocked) instead of deleting it. The flag is read once: the run keeps the mode it
	// started in.
	loopOn, flagErr := events.RemediationLoopRead(request.AccountId)
	if flagErr != nil {
		// Unknown is not off: nothing below may take the alert's conversation from whoever is using it.
		ctx.GetLogger().Warn("analyzer: remediation loop flag not read", "error", flagErr, "event_id", request.EventId)
	}
	if loopOn {
		run, err := events.RunOfEvent(ctx.GetContext(), dbManager.Db, request.AccountId, request.EventId)
		if err != nil {
			ctx.GetLogger().Warn("analyzer: investigation run not read; stage recovery is off for this run", "error", err, "event_id", request.EventId)
		}
		request.run = run
		reason, gateErr := investigationBlocked(ctx.GetContext(), dbManager.Db, request.AccountId, eventFingerprint)
		if gateErr != nil {
			ctx.GetLogger().Warn("analyzer: alert conversation not checked", "error", gateErr, "event_id", request.EventId)
		}
		if reason != "" {
			return parkInvestigation(ctx, eventAnalysisRepo, request.EventId, eventFingerprint, request.AccountId, eventAggregationKey, reason), nil
		}
	}

	response := EventAnalysisResponse{
		RelatedEventId:   request.EventId,
		EventId:          request.EventId,
		EventFingerprint: eventFingerprint,
		Status:           string(events.AnalysisStatusCompleted),
	}

	// Skip if a previous analysis is still running or waiting for a client tool response.
	conv, err := core.GetConversationDao().GetConversationBySession(request.AccountId, parentConversationId)
	if err == nil && conv.ID != uuid.Nil && (conv.Status == core.ConversationStatusInProgress ||
		conv.Status == core.ConversationStatusWaiting ||
		conv.Status == core.ConversationStatusWaitingForClientTool) && (!request.Regenerate || loopOn || flagErr != nil) {
		ctx.GetLogger().Info("analyzer: skipping event analysis, conversation still active", "session_id", parentConversationId, "status", conv.Status)
		if loopOn {
			// A regenerate cannot take the alert's conversation from the turn using it: it waits for it.
			reason := gateReasonTurn
			if conv.Status != core.ConversationStatusInProgress {
				reason = gateReasonApproval
			}
			return parkInvestigation(ctx, eventAnalysisRepo, request.EventId, eventFingerprint, request.AccountId, eventAggregationKey, reason), nil
		}
		return EventAnalysisResponse{Status: string(events.AnalysisStatusInProgress)}, nil
	}

	// Defense-in-depth: skip when every analysis type is already COMPLETED.
	// Callers (executeEventInvestigation HTTP handler, MQ consumer, sync job)
	// each have their own short-circuit for this case, but they all race on a
	// read-then-submit pattern — a late-arriving worker can reach here after
	// the first one already finished the work. Without this check the late
	// worker runs the full pipeline again, dispatching a redundant k8s_debug
	// (or whichever debug agent) sub-agent and burning LLM tokens on work
	// whose results already exist.
	if !request.Regenerate {
		if allEventAnalysisTypesCompleted(ctx, eventAnalysisRepo, request.EventId, eventFingerprint, eventAggregationKey, request.AccountId) {
			ctx.GetLogger().Info("analyzer: skipping event analysis, all analysis types already completed",
				"session_id", parentConversationId, "event_id", request.EventId)
			return EventAnalysisResponse{Status: string(events.AnalysisStatusCompleted)}, nil
		}
	}
	// Keep the final-report stage visible to syncStuckEventAnalyses throughout
	// the run. MQ only claims log_analysis at dispatch, so a crash after that
	// stage completes otherwise leaves no IN_PROGRESS row for recovery to find.
	if err := eventAnalysisRepo.UpsertEventAnalysisInProgress(ctx, request.EventId, eventFingerprint, request.AccountId, eventAggregationKey, events.AnalysisTypeDetailedResponse); err != nil {
		return EventAnalysisResponse{}, fmt.Errorf("%w: register pending report for event %s: %w", errEventReportPersistence, request.EventId, err)
	}

	// If regenerating, or if no conversation exists, or if conversation failed, we might need to delete old conversation
	if !resetInvestigationConversation(ctx, &request, parentConversationId, conv) {
		return EventAnalysisResponse{Status: string(events.AnalysisStatusInProgress)}, nil
	}

	// Every stage below runs WithoutConversationHistory. The session is keyed by
	// fingerprint, so it holds earlier occurrences' answers; loaded as history,
	// the agents reworded those answers for the new occurrence instead of
	// investigating it (0 tool calls). Each stage gets its current inputs in the
	// prompt, so history adds nothing it needs.
	// Step 1: Summary
	// Each per-step cache carries the same staleness term as the outer gates. They
	// have to agree: a gate that rejects a stale stage dispatches this pipeline,
	// and a cache here that still considers it fresh would skip the regeneration,
	// write nothing, and leave the timestamp unchanged — so every later event for
	// the fingerprint would repeat the round forever.
	existingSummary, _ := eventAnalysisRepo.GetEventAnalysis(ctx, request.EventId, eventFingerprint, eventAggregationKey, request.AccountId, events.AnalysisTypeSummary)
	if existingSummary != nil && existingSummary.Status == string(events.AnalysisStatusCompleted) && !request.Regenerate &&
		!eventAnalysisRepo.IsAnalysisStale(existingSummary.UpdatedAt) {
		response.Summary = existingSummary.Summary
		if existingSummary.RelatedEventId != "" {
			response.RelatedEventId = existingSummary.RelatedEventId
		}
		ctx.GetLogger().Info("analyzer: using existing summary", "event_id", request.EventId)
	} else {
		//generate initial summary if not present
		// The direct brief runs through the plain LLM agent, as the RCA report
		// does: the reads happen in code, so there is nothing for a ReAct loop
		// to decide.
		directBrief := eventDirectBriefEnabled(ctx, request.AccountId)
		summaryAgentName := agents.EventsAgentName
		if directBrief {
			summaryAgentName = llmruntime.ToolLlm
		}
		eventSummaryAgent, ok := core.GetNBAgent(ctx, summaryAgentName, request.AccountId, core.AgentStatusEnabled)
		if !ok || eventSummaryAgent == nil {
			updateAllFailed(ctx, eventAnalysisRepo, eventData, request.AccountId, "summary agent not found")
			return EventAnalysisResponse{}, errors.New("summary agent not found")
		}

		var summaryResponseStr string
		var hasSummary bool

		if shouldRecoverStageFromConversation(eventAnalysisRepo, existingSummary, request.Regenerate) {
			// Either agent may have written this run's summary: the flag can
			// change between the run that started and the one recovering it.
			for _, name := range []string{eventSummaryAgent.GetName(), agents.EventsAgentName, llmruntime.ToolLlm} {
				if summaryResponseStr, hasSummary = getAgentResponseFromConversation(ctx, parentConversationId, request.AccountId, name, request.EventId, request.run); hasSummary {
					break
				}
			}
		}

		if hasSummary {
			ctx.GetLogger().Info("analyzer: recovered summary from conversation history", "session_id", parentConversationId)
		} else {
			// Same as the investigation stage below: the summary this run writes
			// is this event's, so a pause or failure must not land on an older
			// firing's row.
			bindStagesToEvent(ctx, eventAnalysisRepo, request.EventId, eventFingerprint, request.AccountId, eventAggregationKey, events.AnalysisTypeSummary)
			summaryQuery := buildEventSummaryQuery(eventData.Id)
			if directBrief {
				summaryQuery = buildDirectEventBriefQuery(ctx, request, eventData.Id, parsedLabels)
			}
			summaryResp, err := core.HandleConversationSessionRequest(ctx, eventSummaryAgent, request.UserId, request.AccountId, parentConversationId, summaryQuery, core.ConversationSessionRequestWithSource(core.ConversationSourceInvestigation), core.ConversationSessionRequestWithCallerSource(core.ConversationSourceInvestigation), core.ConversationSessionRequestWithTitle(investigationConversationTitle(request.EventId)), core.ConversationSessionRequestWithEnableCritique(false), core.ConversationSessionRequestWithConfig(request.stageConfig(toolcore.NBQueryConfig{Labels: parsedLabels}, "Nubi wrote the alert's brief")), core.ConversationSessionRequestWithoutConversationHistory())
			if err != nil {
				if conversationHeld(err, loopOn || flagErr != nil) {
					ctx.GetLogger().Info("analyzer: summary already in progress via conversation", "session_id", parentConversationId)
					if loopOn {
						return parkInvestigation(ctx, eventAnalysisRepo, request.EventId, eventFingerprint, request.AccountId, eventAggregationKey, heldReason(ctx, request.AccountId, eventFingerprint, err)), nil
					}
					return EventAnalysisResponse{Status: string(events.AnalysisStatusInProgress)}, nil
				}
				ctx.GetLogger().Error("analyzer: unable to generate summary", "error", err)
				updateAllFailed(ctx, eventAnalysisRepo, eventData, request.AccountId, err.Error())
				return EventAnalysisResponse{}, err
			}
			if len(summaryResp.Response) > 0 && summaryResp.Status == core.ConversationStatusCompleted {
				summaryResponseStr = summaryResp.Response[0]
				hasSummary = true
			} else if summaryResp.Status == core.ConversationStatusWaiting || summaryResp.Status == core.ConversationStatusWaitingForClientTool {
				ctx.GetLogger().Info("analyzer: summary paused awaiting approval or client tool", "session_id", parentConversationId, "status", summaryResp.Status)
				if upErr := eventAnalysisRepo.UpdateEventAnalysisStatusForEvent(ctx, request.EventId, events.AnalysisTypeSummary, string(events.AnalysisStatusInProgress), "summary paused awaiting approval"); upErr != nil {
					ctx.GetLogger().Warn("failed to update summary status on pause", "error", upErr)
				}
				return EventAnalysisResponse{Status: string(events.AnalysisStatusInProgress), StatusReason: "summary paused awaiting approval"}, nil
			} else {
				ctx.GetLogger().Warn("analyzer: summary returned without completion", "event_id", request.EventId, "session_id", parentConversationId, "status", summaryResp.Status)
				if upErr := eventAnalysisRepo.UpdateEventAnalysisStatusForEvent(ctx, request.EventId, events.AnalysisTypeSummary, string(events.AnalysisStatusFailed), "summary returned without completion"); upErr != nil {
					ctx.GetLogger().Warn("failed to update summary status on failure", "error", upErr)
				}
				return EventAnalysisResponse{Status: string(events.AnalysisStatusFailed), StatusReason: "summary returned without completion"}, errors.New("summary returned without completion")
			}
		}

		if hasSummary {
			response.Summary = summaryResponseStr
			// update status based on current summary
			err = eventAnalysisRepo.UpsertEventAnalysis(ctx, request.EventId, "", summaryResponseStr, string(events.AnalysisStatusCompleted), eventData.Fingerprint, request.AccountId, eventData.AggregationKey, events.AnalysisTypeSummary)
			if err != nil {
				return response, fmt.Errorf("%w: save summary for event %s: %w", errEventReportPersistence, request.EventId, err)
			}
		} else {
			updateAllFailed(ctx, eventAnalysisRepo, eventData, request.AccountId, "empty summary response")
			return EventAnalysisResponse{}, errors.New("empty summary response")
		}
	}

	// Preserve the initial summary before investigation overwrites response.Summary
	initialSummary := response.Summary

	// Register or retrieve our custom event analyzer agent
	// pendingWorkspaceWrites collects oversized prompt inputs (labels / the whole
	// assembled prompt) that the guardrail condensed to a workspace-file pointer.
	// They are persisted below only on the branch that actually runs the agent, so
	// recovered / re-polled investigations never touch the workspace.
	pendingWorkspaceWrites := map[string]string{}
	workloadNamespace, workloadName := resolveEventWorkload(ctx, eventData, parsedLabels)
	eventAnalsysisPrompt, accountPrompt, debugAnalysisEnabled, debugSkipReason, runbookRef, codeCapabilities, namedRepo, err := generateEventAnalysisPrompt(ctx, eventData, request, response, parsedLabels, eventAnalysisRepo, pendingWorkspaceWrites, window, hasWindow, workloadNamespace, workloadName)
	if err != nil {
		return EventAnalysisResponse{}, err
	}

	if !debugAnalysisEnabled {
		ctx.GetLogger().Info("analyzer: debug analysis is disabled, skipping log analysis", "event_id", request.EventId, "reason", debugSkipReason)
		// Upsert, not update: these stages are being marked COMPLETED without ever
		// having run, so there is usually no row to update. A plain UPDATE would
		// match nothing and leave the pipeline permanently unable to report itself
		// complete.
		if err := eventAnalysisRepo.UpsertEventAnalysisStatus(ctx, request.EventId, eventData.Fingerprint, request.AccountId, eventData.AggregationKey, string(events.AnalysisStatusCompleted), debugSkipReason, events.AnalysisTypeInvestigation, false); err != nil {
			return response, fmt.Errorf("%w: skip investigation for event %s: %w", errEventReportPersistence, request.EventId, err)
		}
		if err := eventAnalysisRepo.UpsertEventAnalysisStatus(ctx, request.EventId, eventData.Fingerprint, request.AccountId, eventData.AggregationKey, string(events.AnalysisStatusCompleted), debugSkipReason, events.AnalysisTypeLog, true); err != nil {
			return response, fmt.Errorf("%w: skip log analysis for event %s: %w", errEventReportPersistence, request.EventId, err)
		}
		// DetailedResponse = initial summary when debug is disabled (no deeper analysis to enrich with)
		if err := eventAnalysisRepo.UpsertEventAnalysis(ctx, request.EventId, "", response.Summary, string(events.AnalysisStatusCompleted), eventData.Fingerprint, request.AccountId, eventData.AggregationKey, events.AnalysisTypeDetailedResponse); err != nil {
			return response, fmt.Errorf("%w: save skipped report for event %s: %w", errEventReportPersistence, request.EventId, err)
		}
		response.DetailedResponse = response.Summary
		return response, nil
	}

	// Step 2: Investigation (Root Cause Analysis Prompt)
	// investigationText is captured at function scope so Step 4 (synthesis) can use it.
	// changePlan is the <change_plan> block the debug agent emits when it concludes
	// an actionable code change (#37005); it is lifted out of the investigation
	// text here and drives Step 3.
	var investigationText string
	// followedProcedures are the SOPs/runbooks the investigation loaded from the
	// knowledge base; Step 4 names them in the report.
	var followedProcedures []string
	var changePlan *codeChangePlan
	var criticalLine string
	existingInvestigation, _ := eventAnalysisRepo.GetEventAnalysis(ctx, request.EventId, eventFingerprint, eventAggregationKey, request.AccountId, events.AnalysisTypeInvestigation)
	if existingInvestigation != nil && existingInvestigation.Status == string(events.AnalysisStatusCompleted) && !request.Regenerate &&
		!eventAnalysisRepo.IsAnalysisStale(existingInvestigation.UpdatedAt) {
		// A reused report may predate this firing, or the outlook line; the line
		// is recomputed then, and a re-poll keeps it (see outlookLineCurrent).
		refreshed := existingInvestigation.Summary
		if !outlookLineCurrent(refreshed, eventData.StartsAt) {
			refreshed = withOutlookLine(refreshed, eventOutlookLine(ctx, eventAnalysisRepo, request.AccountId, eventData, time.Now()))
		}
		if refreshed != existingInvestigation.Summary {
			if err := eventAnalysisRepo.UpdateAnalysisSummary(ctx, existingInvestigation.ID, existingInvestigation.Summary, refreshed); err != nil {
				ctx.GetLogger().Warn("analyzer: outlook line not refreshed", "error", err, "event_id", request.EventId)
			}
		}
		response.Summary = refreshed
		investigationText = refreshed
		// The stripped investigation text no longer carries the block; the plan
		// was stashed as JSON in the investigation row's analysis column so a
		// log-only regenerate re-gates without re-running the agent.
		changePlan = unmarshalCodeChangePlan(existingInvestigation.Analysis)
		if existingInvestigation.RelatedEventId != "" {
			response.RelatedEventId = existingInvestigation.RelatedEventId
		}
		ctx.GetLogger().Info("analyzer: using existing investigation", "event_id", request.EventId)
		if agentName := agents.GetDebugAgentName(request.AccountId); agentName != "" {
			if rootcauseAgent, ok := core.GetNBAgent(ctx, agentName, request.AccountId, core.AgentStatusEnabled); ok && rootcauseAgent != nil {
				sourceEventId, sourceRun, ok := reusedInvestigationSource(request.EventId, request.run, existingInvestigation.RelatedEventId, func(eventId string) (events.EventRun, error) {
					run, err := events.RunOfEvent(ctx.GetContext(), dbManager.Db, request.AccountId, eventId)
					if err != nil {
						ctx.GetLogger().Warn("analyzer: reused investigation's run not read; report has no runbook footer", "error", err, "event_id", request.EventId, "report_event_id", eventId)
					}
					return run, err
				})
				if ok {
					followedProcedures = followedProceduresFromConversation(ctx, parentConversationId, request.AccountId, rootcauseAgent.GetName(), sourceEventId, sourceRun)
				}
			}
		}
	} else {
		// This run's investigation gets its own row before anything is written
		// about it, and its pause/failure writes below target that row only.
		// They used to go to the fingerprint's latest row: an older firing's
		// finished investigation was marked in progress, and once this turn's
		// approval expired the stuck-analysis reaper re-ran the old event and
		// its report was stored as this one's (dev 10-06, db3acbce / b266129a).
		bindStagesToEvent(ctx, eventAnalysisRepo, request.EventId, eventFingerprint, request.AccountId, eventAggregationKey, events.AnalysisTypeInvestigation)
		rootcauseAgent, ok := core.GetNBAgent(ctx, agents.GetDebugAgentName(request.AccountId), request.AccountId, core.AgentStatusEnabled)
		if !ok || rootcauseAgent == nil {
			if updateErr := eventAnalysisRepo.UpdateEventAnalysisStatusForEvent(ctx, request.EventId, events.AnalysisTypeInvestigation, string(events.AnalysisStatusFailed), "investigation agent not found"); updateErr != nil {
				ctx.GetLogger().Warn("failed to update event analysis status on investigation agent missing", "error", updateErr)
			}
			return response, errors.New("investigation agent not found")
		}
		rootcauseAgentName := rootcauseAgent.GetName()
		var investigationResponse string
		// investigationMessageId is this run's message; empty when the answer was
		// recovered from conversation history.
		var investigationMessageId string
		var hasInvestigation bool
		// playbook is the investigation's part in the alert-playbook trial (flagged):
		// its arm and the playbook it was given. Set only where the agent runs below,
		// so a recovered investigation neither reads the playbook nor adds to it.
		var playbook *alertPlaybookRun

		if shouldRecoverStageFromConversation(eventAnalysisRepo, existingInvestigation, request.Regenerate) {
			investigationResponse, hasInvestigation = getAgentResponseFromConversation(ctx, parentConversationId, request.AccountId, rootcauseAgentName, request.EventId, request.run)
		}

		if hasInvestigation {
			ctx.GetLogger().Info("analyzer: recovered investigation from conversation history", "session_id", parentConversationId)
			followedProcedures = followedProceduresFromConversation(ctx, parentConversationId, request.AccountId, rootcauseAgentName, request.EventId, request.run)
		} else {
			// When the collected log evidence is too large to inline, persist
			// it to the analysis conversation's workspace so the agent can
			// grep the full incident-window logs instead of re-fetching live
			// logs at analysis time (live fetches see the analyzer's own
			// runtime, which is how event 15d3e867 blamed post-window errors
			// the pipeline itself produced). Done only on this branch — the
			// one that actually runs the agent — so re-polls and recovered
			// investigations never touch the workspace.
			if fileNote := saveEvidenceLogsToWorkspace(ctx, request.AccountId, parentConversationId, request.EventId, eventData, window, hasWindow); fileNote != "" {
				eventAnalsysisPrompt = eventAnalsysisPrompt + "\n\n" + fileNote
			}
			if content, ok := structuredEvidenceForWorkspace(eventData.Evidences); ok {
				if file := saveOverflowToWorkspace(ctx, request.AccountId, parentConversationId, tools.EventEvidenceFileName(request.EventId), content); file != "" {
					eventAnalsysisPrompt = eventAnalsysisPrompt + "\n\n" + structuredEvidenceNote(file, eventData.Evidences)
				}
			}
			note, critical := saveAlertMetricHistory(ctx, eventAnalysisRepo, request.AccountId, parentConversationId, eventData, parsedLabels, window, hasWindow)
			if note != "" {
				eventAnalsysisPrompt = eventAnalsysisPrompt + "\n\n" + note
			}
			criticalLine = critical
			// What earlier investigations and chat follow-ups of this alert learned
			// (inject arm only), as data and hypotheses to re-check. Appended after
			// the prompt cap with its own byte bound.
			playbook = resolveAlertPlaybook(ctx, dbManager, request.AccountId, request.EventId, eventAggregationKey, playbookWorkloadKey(eventData, workloadNamespace, workloadName))
			if block := playbook.promptBlock(); block != "" {
				eventAnalsysisPrompt = eventAnalsysisPrompt + "\n\n" + block
			}
			// Persist any oversized prompt inputs the guardrail condensed to a
			// workspace-file pointer. Best-effort: on failure the pointer simply
			// resolves to a missing file (an empty grep), never a hard error.
			for fn, content := range pendingWorkspaceWrites {
				saveOverflowToWorkspace(ctx, request.AccountId, parentConversationId, fn, content)
			}
			// #37005: record what the debug agent was told about code before it
			// runs — whether a repo/values file resolved and whether the prompt
			// carries the code_analyzer offer it needs to localise a change.
			ctx.GetLogger().Info("analyzer: dispatching investigation to debug agent",
				"event_id", request.EventId, "session_id", parentConversationId,
				"debug_agent", rootcauseAgentName,
				"code_capabilities_present", codeCapabilities.HasAny(),
				"has_source_repo", codeCapabilities != nil && codeCapabilities.Source != nil,
				"has_deployment_values", codeCapabilities != nil && codeCapabilities.Deployment != nil,
				"named_repo", namedRepo,
				"prompt_offers_code_analyzer", strings.Contains(eventAnalsysisPrompt, "`code_analyzer` is available"),
				"alert_playbook_arm", playbook.armName(),
				"prompt_bytes", len(eventAnalsysisPrompt))
			rootcauseAnalysis, err := core.HandleConversationSessionRequest(core.WithReadOnlyRun(ctx), rootcauseAgent, request.UserId, request.AccountId, parentConversationId, eventAnalsysisPrompt, core.ConversationSessionRequestWithSource(core.ConversationSourceInvestigation), core.ConversationSessionRequestWithCallerSource(core.ConversationSourceInvestigation), core.ConversationSessionRequestWithTitle(investigationConversationTitle(request.EventId)), core.ConversationSessionRequestWithConfig(request.stageConfig(toolcore.NBQueryConfig{Labels: parsedLabels, EventId: request.EventId, KnowledgeHints: eventKnowledgeHints(eventData), Namespace: workloadNamespace, Workload: workloadName, GitRepo: namedRepo}, "Nubi investigated the alert")), core.ConversationSessionRequestWitAdditionalSystemPrompt(accountPrompt), core.ConversationSessionRequestWithEnableCritique(true), core.ConversationSessionRequestWithoutConversationHistory())

			if err != nil {
				if conversationHeld(err, loopOn || flagErr != nil) {
					ctx.GetLogger().Info("analyzer: investigation already in progress via conversation", "session_id", parentConversationId)
					if loopOn {
						return parkInvestigation(ctx, eventAnalysisRepo, request.EventId, eventFingerprint, request.AccountId, eventAggregationKey, heldReason(ctx, request.AccountId, eventFingerprint, err)), nil
					}
					return EventAnalysisResponse{Status: string(events.AnalysisStatusInProgress)}, nil
				}
				ctx.GetLogger().Error("analyzer: unable to generate rootcause analysis", "event_id", request.EventId, "session_id", parentConversationId, "error", err)
				if updateErr := eventAnalysisRepo.UpdateEventAnalysisStatusForEvent(ctx, request.EventId, events.AnalysisTypeInvestigation, string(events.AnalysisStatusFailed), "investigation failed - "+err.Error()); updateErr != nil {
					ctx.GetLogger().Warn("failed to update event analysis status on investigation failure", "error", updateErr)
				}
			} else if len(rootcauseAnalysis.Response) > 0 && rootcauseAnalysis.Status == core.ConversationStatusCompleted {
				investigationResponse = rootcauseAnalysis.Response[0]
				investigationMessageId = rootcauseAnalysis.MessageId
				hasInvestigation = true
				// Attach the resolved runbook to the investigation conversation
				// as a context reference (Additional Contexts panel), mirroring
				// the prose footer appendRunbookReference adds to the text.
				saveEventRunbookReference(ctx, request.AccountId, rootcauseAnalysis, runbookRef)
				playbook.saveReference(ctx, request.AccountId, request.EventId, rootcauseAnalysis)
				if titles, listErr := core.ListFollowedProcedures(request.AccountId, rootcauseAnalysis.ConversationId, rootcauseAnalysis.MessageId); listErr != nil {
					ctx.GetLogger().Warn("analyzer: unable to list followed procedures", "error", listErr, "conversation_id", rootcauseAnalysis.ConversationId)
				} else {
					followedProcedures = titles
				}
				// #37005: record whether the debug agent reached code_analyzer to
				// localise the change (the gate in Step 3 depends on it).
				logInvestigationToolUsage(ctx, dbManager, rootcauseAnalysis.ConversationId, request.EventId)
			} else if rootcauseAnalysis.Status == core.ConversationStatusWaiting || rootcauseAnalysis.Status == core.ConversationStatusWaitingForClientTool {
				ctx.GetLogger().Info("analyzer: investigation paused awaiting approval or client tool", "event_id", request.EventId, "session_id", parentConversationId, "status", rootcauseAnalysis.Status)
				if updateErr := eventAnalysisRepo.UpdateEventAnalysisStatusForEvent(ctx, request.EventId, events.AnalysisTypeInvestigation, string(events.AnalysisStatusInProgress), "investigation paused awaiting tool approval"); updateErr != nil {
					ctx.GetLogger().Warn("failed to update event analysis status on investigation pause", "error", updateErr)
				}
				return EventAnalysisResponse{Status: string(events.AnalysisStatusInProgress), StatusReason: "investigation paused awaiting tool approval"}, nil
			} else {
				ctx.GetLogger().Warn("analyzer: investigation returned without findings or completion", "event_id", request.EventId, "session_id", parentConversationId, "status", rootcauseAnalysis.Status)
				if updateErr := eventAnalysisRepo.UpdateEventAnalysisStatusForEvent(ctx, request.EventId, events.AnalysisTypeInvestigation, string(events.AnalysisStatusFailed), "investigation returned without completion"); updateErr != nil {
					ctx.GetLogger().Warn("failed to update event analysis status on empty investigation", "error", updateErr)
				}
				return EventAnalysisResponse{Status: string(events.AnalysisStatusFailed), StatusReason: "investigation returned without completion"}, errors.New("investigation returned without completion")
			}
		}

		if hasInvestigation {
			// #37005: lift the <change_plan> block out of the investigation text
			// before it is stored / synthesised / shown, and stash the parsed plan
			// as JSON in this row's analysis column for Step 3 and log-only reruns.
			changePlan = parseChangePlanBlock(investigationResponse)
			if changePlan != nil {
				// #38488: carry the code the investigation actually read into the
				// plan. The fix agent's only input is its query, so without this it
				// re-explores from scratch and can contradict the investigation
				// (event ed0fd316: it found the retry the investigation asked for
				// and stopped, never doing the other half of the plan).
				changePlan.Evidence = collectInvestigationCodeCitations(ctx, dbManager, parentConversationId, request.AccountId, rootcauseAgentName, changePlan.Files)
				ctx.GetLogger().Info("analyzer: debug agent emitted a change plan",
					"event_id", request.EventId, "kind", changePlan.Kind,
					"files", strings.Join(changePlan.Files, ","),
					"target_value", changePlan.TargetValue, "change_bytes", len(changePlan.Change),
					"evidence_bytes", len(changePlan.Evidence))
			} else {
				ctx.GetLogger().Info("analyzer: no <change_plan> block in investigation",
					"event_id", request.EventId, "investigation_bytes", len(investigationResponse))
			}
			stripped := stripConfirmingCheckBlock(stripChangePlanBlock(investigationResponse))
			cleaned := withOutlookLine(stripped, joinOutlookLines(fallbackCriticalLine(stripped, criticalLine), eventOutlookLine(ctx, eventAnalysisRepo, request.AccountId, eventData, time.Now())))
			response.Summary = cleaned
			investigationText = cleaned
			err = eventAnalysisRepo.UpsertEventAnalysis(ctx, request.EventId, marshalInvestigationAnalysis(changePlan, playbook.record()), cleaned, string(events.AnalysisStatusCompleted), eventData.Fingerprint, request.AccountId, eventData.AggregationKey, events.AnalysisTypeInvestigation)
			if err != nil {
				ctx.GetLogger().Error("unable to update status after root-cause", "error", err, "eventId", request.EventId)
			} else {
				stripInvestigationMessage(ctx, investigationMessageId, investigationResponse, stripped)
				// Both arms add what this run learned to the alert's playbook.
				playbook.enqueueRunFold(ctx, dbManager, request.AccountId, request.EventId, investigationMessageId, parentConversationId)
			}
		}
	}

	// Step 3: Log Analysis
	// codeFixText holds the plain-text analysis used by Step 4 synthesis.
	var codeFixText string

	existingLog, _ := eventAnalysisRepo.GetEventAnalysis(ctx, request.EventId, eventFingerprint, eventAggregationKey, request.AccountId, events.AnalysisTypeLog)
	if existingLog != nil && existingLog.Status == string(events.AnalysisStatusCompleted) && !request.Regenerate &&
		!eventAnalysisRepo.IsAnalysisStale(existingLog.UpdatedAt) {
		response.Analysis = existingLog.Analysis
		if existingLog.RelatedEventId != "" {
			response.RelatedEventId = existingLog.RelatedEventId
		}
		codeFixText = existingLog.Analysis
		if cached := (EventAnalysisResponse{}); json.Unmarshal([]byte(existingLog.Analysis), &cached) == nil {
			response.SourceUpdates = cached.SourceUpdates
			// #38488: synthesis used to receive the whole marshaled response
			// envelope on this path and the plain analysis text on the fresh one,
			// so the same event produced different reports depending on which run
			// synthesised it. Normalise both through codeFixSummary.
			codeFixText = codeFixSummary(cached)
		}
		ctx.GetLogger().Info("analyzer: using existing log analysis", "event_id", request.EventId)

	} else {
		// #37005: Step 3 no longer investigates. It acts on the <change_plan> the
		// debug agent produced in Step 2 — handing the localised change to
		// code_analyzer in fix mode (or diff-only when auto-raise is off).
		codeFixResponse, err := runCodeFixStage(ctx, request, response, parentConversationId, eventAnalysisRepo, eventData, parsedLabels, codeCapabilities, changePlan, shouldRecoverStageFromConversation(eventAnalysisRepo, existingLog, request.Regenerate))
		if err != nil {
			if conversationHeld(err, loopOn || flagErr != nil) {
				ctx.GetLogger().Info("analyzer: code analysis paused awaiting approval or in progress", "event_id", request.EventId)
				if dbErr := eventAnalysisRepo.UpsertEventAnalysisStatus(ctx, request.EventId, eventData.Fingerprint, request.AccountId, eventData.AggregationKey, string(events.AnalysisStatusInProgress), "code analysis paused awaiting approval", events.AnalysisTypeLog, false); dbErr != nil {
					ctx.GetLogger().Warn("failed to update log analysis status on pause", "error", dbErr)
				}
				if loopOn {
					return parkInvestigation(ctx, eventAnalysisRepo, request.EventId, eventFingerprint, request.AccountId, eventAggregationKey, heldReason(ctx, request.AccountId, eventFingerprint, err)), nil
				}
				return EventAnalysisResponse{Status: string(events.AnalysisStatusInProgress), StatusReason: "code analysis paused awaiting approval"}, nil
			} else if errors.Is(err, errCodeFixSkipped) {
				// The row is already written COMPLETED with a status_reason — do
				// NOT fall through to the re-marshal below, which would overwrite it.
				ctx.GetLogger().Info("analyzer: code analysis produced no fix", "event_id", request.EventId, "reason", codeFixResponse.StatusReason)
			} else {
				// Unexpected error. Keep the pipeline completable — write the row
				// COMPLETED empty with the reason rather than FAILED (a code-stage
				// failure must not fail the whole investigation or trip a
				// re-dispatch loop, #37005 §6).
				ctx.GetLogger().Warn("analyzer: code analysis errored, completing empty", "error", err, "event_id", request.EventId)
				if dbErr := eventAnalysisRepo.UpsertEventAnalysisStatus(ctx, request.EventId, eventData.Fingerprint, request.AccountId, eventData.AggregationKey, string(events.AnalysisStatusCompleted), "code analysis error: "+err.Error(), events.AnalysisTypeLog, true); dbErr != nil {
					ctx.GetLogger().Warn("failed to update log analysis status", "error", dbErr)
				}
			}
			// codeFixText remains "" — synthesis proceeds with available data
		} else {
			ctx.GetLogger().Debug("analyzer: saving code analysis result to database")
			jsonResponse, marshalErr := common.MarshalJson(codeFixResponse)
			if marshalErr != nil {
				ctx.GetLogger().Warn("analyzer: failed to marshal response to JSON", "error", marshalErr, "event_id", response.EventId)
				if dbErr := eventAnalysisRepo.UpsertEventAnalysisStatus(ctx, request.EventId, eventData.Fingerprint, request.AccountId, eventData.AggregationKey, string(events.AnalysisStatusCompleted), "unable to serialize result - "+marshalErr.Error(), events.AnalysisTypeLog, true); dbErr != nil {
					ctx.GetLogger().Error("unable to update status", "error", dbErr)
				}
			} else {
				response.Analysis = string(jsonResponse)
				response.SourceUpdates = codeFixResponse.SourceUpdates
				if upErr := eventAnalysisRepo.UpsertEventAnalysis(ctx, response.EventId, response.Analysis, response.Summary, string(events.AnalysisStatusCompleted), eventFingerprint, request.AccountId, eventAggregationKey, events.AnalysisTypeLog); upErr != nil {
					ctx.GetLogger().Warn("analyzer: failed to store code analysis result", "error", upErr, "event_id", request.EventId)
				}
				codeFixText = codeFixSummary(codeFixResponse)
			}
		}
	}

	// Step 4: assemble the report. Skip when COMPLETED unless Regenerate so a
	// re-dispatch does not rewrite a report that is already stored and fresh.
	existingDR, err := eventAnalysisRepo.GetEventAnalysis(ctx, request.EventId, eventFingerprint, eventAggregationKey, request.AccountId, events.AnalysisTypeDetailedResponse)
	if err != nil {
		return response, fmt.Errorf("%w: inspect report for event %s: %w", errEventReportPersistence, request.EventId, err)
	}
	if existingDR != nil && existingDR.Status == string(events.AnalysisStatusCompleted) && existingDR.Summary != "" && !request.Regenerate &&
		!eventAnalysisRepo.IsAnalysisStale(existingDR.UpdatedAt) {
		ctx.GetLogger().Info("analyzer: detailed response already completed, skipping assembly", "event_id", request.EventId)
		response.DetailedResponse = existingDR.Summary
		if response.Investigation == "" {
			response.Investigation = investigationText
		}
		return response, nil
	}

	// #38925: the report is a view of the investigation, so with no
	// investigation there is nothing to report. This used to fall back to the
	// initial summary and write the row COMPLETED, which is how an AWS run
	// whose investigation timed out still produced a confident write-up.
	if strings.TrimSpace(investigationText) == "" {
		inv, _ := eventAnalysisRepo.GetEventAnalysis(ctx, request.EventId, eventFingerprint, eventAggregationKey, request.AccountId, events.AnalysisTypeInvestigation)
		reason := detailedResponseFailureReason(inv)
		ctx.GetLogger().Warn("analyzer: no investigation to report on, failing detailed response", "event_id", request.EventId, "reason", reason)
		if dbErr := eventAnalysisRepo.UpsertEventAnalysisStatus(ctx, request.EventId, eventFingerprint, request.AccountId, eventAggregationKey, string(events.AnalysisStatusFailed), reason, events.AnalysisTypeDetailedResponse, true); dbErr != nil {
			ctx.GetLogger().Warn("analyzer: failed to record detailed response failure", "error", dbErr, "event_id", request.EventId)
		}
		response.Status = string(events.AnalysisStatusFailed)
		response.StatusReason = reason
		return response, errors.New("detailed response not produced: " + reason)
	}

	// #38925: composed in Go from the investigation, the Step 3 code findings
	// and the event's own columns — no second LLM pass. Cite the resolved
	// runbook so its source stays visible in the UI.
	detailedResponse := appendFollowedProcedures(appendRunbookReference(composeDetailedResponse(investigationText, initialSummary, codeFixText, eventData), runbookRef), followedProcedures)
	if err := eventAnalysisRepo.UpsertEventAnalysis(ctx, response.EventId, "", detailedResponse, string(events.AnalysisStatusCompleted), eventFingerprint, request.AccountId, eventAggregationKey, events.AnalysisTypeDetailedResponse); err != nil {
		return response, fmt.Errorf("%w: save report for event %s: %w", errEventReportPersistence, request.EventId, err)
	}
	response.DetailedResponse = detailedResponse
	if response.Investigation == "" {
		response.Investigation = investigationText
	}

	return response, nil
}

// logInvestigationToolUsage records which tools the Step 2 investigation
// conversation invoked — in particular whether the debug agent reached
// code_analyzer and how much context that call returned. This is the observable
// half of the #37005 gate: Step 3 only produces a fix when the debug agent
// concluded (and localised) a code change here. Best-effort; never affects the
// pipeline.
func logInvestigationToolUsage(ctx *security.RequestContext, dbManager *common.DatabaseManager, conversationId, eventId string) {
	if dbManager == nil || conversationId == "" {
		return
	}
	if _, err := uuid.Parse(conversationId); err != nil {
		return
	}

	// 1) Full tool histogram for the conversation — one line, whole picture.
	var histo []struct {
		ToolName string `db:"tool_name"`
		N        int    `db:"n"`
	}
	if err := dbManager.Db.Select(&histo, `
		SELECT COALESCE(tool_name, '') AS tool_name, COUNT(*) AS n
		FROM llm_conversation_tool_calls
		WHERE conversation_id = $1
		GROUP BY 1 ORDER BY 2 DESC`, conversationId); err != nil {
		ctx.GetLogger().Warn("analyzer: investigation tool-usage probe failed", "error", err, "conversation_id", conversationId)
		return
	}
	histoPairs := make([]string, 0, len(histo))
	for _, h := range histo {
		histoPairs = append(histoPairs, fmt.Sprintf("%s=%d", h.ToolName, h.N))
	}
	ctx.GetLogger().Debug("analyzer: investigation tool histogram",
		"event_id", eventId, "conversation_id", conversationId, "tools", strings.Join(histoPairs, " "))

	// 2) Detail on the code / delegate / search calls — did the debug agent pull
	// context from code_analyzer, and did that call succeed? tool `parameters`
	// carry raw log excerpts / query strings, so the per-call line stays at Debug.
	var rows []struct {
		ToolName   string     `db:"tool_name"`
		Status     string     `db:"status"`
		ChildAgent string     `db:"child_agent_id"`
		RespLen    int        `db:"resp_len"`
		CreatedAt  time.Time  `db:"created_at"`
		UpdatedAt  *time.Time `db:"updated_at"`
	}
	if err := dbManager.Db.Select(&rows, `
		SELECT COALESCE(tool_name, '') AS tool_name,
		       COALESCE(status, '') AS status,
		       COALESCE(child_agent_id::text, '') AS child_agent_id,
		       LENGTH(COALESCE(response, '')) AS resp_len,
		       created_at, updated_at
		FROM llm_conversation_tool_calls
		WHERE conversation_id = $1
		  AND (LOWER(COALESCE(tool_name, '')) LIKE '%code_analyz%'
		       OR LOWER(COALESCE(tool_name, '')) = 'agent_code_2'
		       OR LOWER(COALESCE(tool_name, '')) IN ('delegate_agent', 'search_tools'))
		ORDER BY created_at`, conversationId); err != nil {
		ctx.GetLogger().Warn("analyzer: investigation code-tool detail probe failed", "error", err, "conversation_id", conversationId)
		return
	}

	codeCalls := 0
	for _, r := range rows {
		name := strings.ToLower(r.ToolName)
		isCode := strings.Contains(name, "code_analyz") || name == "agent_code_2"
		if isCode {
			codeCalls++
		}
		dur := 0.0
		if r.UpdatedAt != nil {
			dur = r.UpdatedAt.Sub(r.CreatedAt).Seconds()
		}
		ctx.GetLogger().Debug("analyzer: investigation tool call detail",
			"event_id", eventId, "conversation_id", conversationId,
			"tool", r.ToolName, "status", r.Status, "child_agent_id", r.ChildAgent,
			"is_code_analyzer", isCode, "duration_s", dur, "response_bytes", r.RespLen)
	}
	ctx.GetLogger().Info("analyzer: investigation code_analyzer usage summary",
		"event_id", eventId, "conversation_id", conversationId,
		"code_analyzer_calls", codeCalls, "code_analyzer_used", codeCalls > 0)
}

func updateAllFailed(ctx *security.RequestContext, repo *events.EventAnalysisRepository, eventData events.Event, accountId, errMsg string) {
	analysisTypes := []events.EventAnalysisType{events.AnalysisTypeSummary, events.AnalysisTypeInvestigation, events.AnalysisTypeLog, events.AnalysisTypeDetailedResponse}
	for _, aType := range analysisTypes {
		if updateErr := repo.UpdateEventAnalysisStatus(ctx, eventData.Fingerprint, accountId, eventData.AggregationKey, string(events.AnalysisStatusFailed), "event analysis failed - "+errMsg, aType); updateErr != nil {
			ctx.GetLogger().Error("unable to update status", "error", updateErr, "analysis_type", aType)
		}
	}
}

func isGitIntegrationConfigured(accountId string) bool {
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return false
	}
	var count int
	err = dbms.Db.Get(&count, `
		SELECT COUNT(*)
		FROM integrations i
		WHERE i.tenant_id IN (SELECT tenant FROM cloud_accounts WHERE id = $1)
		  AND i.status = 'enabled'
		  AND i.type IN ('github', 'gitlab')
	`, accountId)
	if err != nil {
		return false
	}
	return count > 0
}

// workloadOwnerKinds are the subject_owner_kind values for which SubjectOwner is
// the stable workload name recorded in k8s_workloads. Excludes replicaset (the
// owner name carries a pod-template hash), pod, and runner.
var workloadOwnerKinds = map[string]bool{
	"deployment":  true,
	"statefulset": true,
	"daemonset":   true,
	"rollout":     true,
	"job":         true,
}

// eventParsedLabels is the event's labels as the analysis reads them, or its subject fields when it has none.
func eventParsedLabels(eventData events.Event) map[string]any {
	parsedLabels := make(map[string]any)
	if labelsStr, ok := eventData.Labels.(string); ok {
		parsedLabels = parseEventLabels(labelsStr)
	}
	if parsedLabels == nil {
		parsedLabels = make(map[string]any)
	}
	if len(parsedLabels) == 0 {
		parsedLabels["subject"] = eventData.SubjectName
		parsedLabels["subject_namespace"] = eventData.SubjectNamespace
		parsedLabels["subject_node"] = eventData.SubjectNode
		parsedLabels["subject_type"] = eventData.SubjectType
		parsedLabels["subject_owner"] = eventData.SubjectOwner
		parsedLabels["aggregation_key"] = eventData.AggregationKey
	}
	return parsedLabels
}

// resolveEventWorkload determines the namespace and owning workload for an event
// so downstream code analysis can look up source-code annotations. Returns empty
// strings when no strategy resolves.
func resolveEventWorkload(ctx *security.RequestContext, eventData events.Event, parsedLabels map[string]any) (string, string) {
	var namespace, workload string
	subjectType := strings.ToLower(eventData.SubjectType)

	// Strategy 1: Use SubjectOwner and SubjectNamespace directly from event data.
	// For pods this is only safe when SubjectOwnerKind names a stable workload
	// kind — a pod's owner may otherwise be a ReplicaSet (hash-suffixed name).
	if eventData.SubjectOwner != "" && eventData.SubjectNamespace != "" &&
		(subjectType != "pod" || workloadOwnerKinds[strings.ToLower(eventData.SubjectOwnerKind)]) {
		workload = eventData.SubjectOwner
		namespace = eventData.SubjectNamespace
		ctx.GetLogger().Info("using subject owner and namespace from event data",
			"namespace", namespace, "workload", workload, "subject_owner_kind", eventData.SubjectOwnerKind)
	}

	// Strategy 2: For deployment/statefulset events, SubjectName IS the workload name
	if workload == "" && eventData.SubjectNamespace != "" && eventData.SubjectName != "" {
		if subjectType == "deployment" || subjectType == "statefulset" || subjectType == "daemonset" {
			workload = eventData.SubjectName
			namespace = eventData.SubjectNamespace
			ctx.GetLogger().Info("using subject name as workload for workload-level event",
				"namespace", namespace, "workload", workload, "subject_type", eventData.SubjectType)
		}
	}

	// Strategy 3: Check parsedLabels (populated from event labels or subject fields)
	if workload == "" {
		if owner, ok := parsedLabels["subject_owner"].(string); ok && owner != "" {
			if ns, ok := parsedLabels["subject_namespace"].(string); ok && ns != "" {
				workload = owner
				namespace = ns
				ctx.GetLogger().Info("using subject owner and namespace from parsed labels",
					"namespace", namespace, "workload", workload)
			}
		}
	}

	// Strategy 4: Check labels for app_id pattern "/k8s/{namespace}/{workload}"
	if workload == "" {
		if labels, ok := parsedLabels["labels"].(map[string]any); ok {
			if appID, ok := labels["app_id"].(string); ok {
				parts := strings.Split(appID, "/")
				if len(parts) >= 4 && parts[1] == "k8s" {
					namespace = parts[2]
					workload = parts[3]
					ctx.GetLogger().Info("extracted namespace and workload from app_id",
						"namespace", namespace, "workload", workload, "app_id", appID)
				}
			}
		}
	}

	return namespace, workload
}

// codeChangePlan is the change plan the debug agent writes at the end of its
// investigation, in a <change_plan> block, once it has localised the code with
// code_analyzer (#37005). The block is lifted out of the investigation text in
// Go (parseChangePlanBlock) and stored on the log_analysis row. A missing block
// means the investigation concluded no actionable code change — the code agent
// does not run.
type codeChangePlan struct {
	Kind        string   `json:"kind"`         // "source" | "deployment"
	Files       []string `json:"files"`        // repo-relative path(s) code_analyzer identified, or the values file
	Change      string   `json:"change"`       // instructions to a code-fixing agent
	TargetValue string   `json:"target_value"` // for a deployment/limit change: the exact value, e.g. "512Mi"
	// Evidence is the code the investigation actually read, rendered from
	// code_analyzer's citations (#38488). It travels with the plan so the fix
	// agent starts from the same code the investigation saw, on the fresh path
	// and on every later rerun that reloads the stored plan.
	Evidence string `json:"evidence,omitempty"`
}

var (
	changePlanBlockPattern = regexp.MustCompile(`(?is)<change_plan>(.*?)</change_plan>`)
	changePlanKeyPattern   = regexp.MustCompile(`(?i)^[ \t]*(kind|files|change|target_value)[ \t]*:[ \t]*(.*)$`)
)

// parseChangePlanBlock extracts the <change_plan> block from the investigation
// text. Returns nil when the block is absent, carries no recognisable fields, or
// names neither a change nor a file — callers treat nil as "no actionable code
// change concluded". Values may span multiple lines: a line is a continuation of
// the current field until the next `key:` line.
func parseChangePlanBlock(investigationText string) *codeChangePlan {
	m := changePlanBlockPattern.FindStringSubmatch(investigationText)
	if m == nil {
		return nil
	}
	fields := map[string]string{}
	currentKey := ""
	for line := range strings.SplitSeq(m[1], "\n") {
		if kv := changePlanKeyPattern.FindStringSubmatch(line); kv != nil {
			currentKey = strings.ToLower(kv[1])
			fields[currentKey] = kv[2]
		} else if currentKey != "" {
			fields[currentKey] += "\n" + line
		}
	}
	plan := &codeChangePlan{
		Kind:        strings.ToLower(strings.TrimSpace(fields["kind"])),
		Change:      strings.TrimSpace(fields["change"]),
		TargetValue: strings.TrimSpace(fields["target_value"]),
	}
	for _, part := range strings.FieldsFunc(fields["files"], func(r rune) bool { return r == ',' || r == '\n' }) {
		p := strings.TrimSpace(part)
		p = strings.TrimPrefix(p, "-")
		p = strings.TrimPrefix(p, "*")
		p = strings.TrimSpace(p)
		if p != "" && !strings.HasPrefix(p, "<") {
			plan.Files = append(plan.Files, p)
		}
	}
	// A target value the agent left as a placeholder ("<valid-image-tag>") is not
	// a value: carrying it forward guarantees the produced diff fails the
	// "does not set the value the investigation asked for" check (#38488). Drop
	// it and let the plan run without a target, as it does when none was given.
	if strings.HasPrefix(plan.TargetValue, "<") {
		plan.TargetValue = ""
	}
	if plan.Change == "" && len(plan.Files) == 0 {
		return nil
	}
	return plan
}

// Check both fresh and recovered plans before paying for a fix invocation.
// Structural validity is necessary, but does not prove the diagnosis correct.
func validateCodeChangePlan(plan *codeChangePlan) string {
	if plan == nil {
		return "skipped - investigation concluded no actionable code change"
	}
	if plan.Kind != "source" && plan.Kind != "deployment" {
		return "skipped - change plan has an unsupported kind"
	}
	if strings.TrimSpace(plan.Change) == "" || len(plan.Files) == 0 {
		return "skipped - change plan needs explicit instructions and located files"
	}
	if strings.HasPrefix(strings.TrimSpace(plan.Change), "<") {
		return "skipped - change plan instructions are an unfilled placeholder"
	}
	for _, file := range plan.Files {
		clean := path.Clean(strings.TrimSpace(file))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) || strings.ContainsAny(file, "<>*?\\\n\r") {
			return "skipped - change plan files must be concrete repository-relative paths"
		}
	}
	return ""
}

// defaultCodeFixMaxEvidenceAgeDays is how old an event may be before a change
// plan built on its stored evidence is declined (#39104). Log retention is not
// known to this service, so the cutoff is configurable per deployment via
// EVENT_CODE_FIX_MAX_EVIDENCE_AGE_DAYS; 0 or a negative value disables it.
const defaultCodeFixMaxEvidenceAgeDays = 7

// staleEvidenceReason declines a change plan when the event fired longer ago
// than maxAge. A re-analysis of such an event works from evidence collected
// back then (event eab45d8f: mislabelled "error" lines from months earlier led
// to a fix for a warning the alert never counted) and the live logs for the
// incident window are usually gone, so nothing can correct it. Returns "" when
// the evidence is fresh enough, the cutoff is disabled, or the start is unknown.
func staleEvidenceReason(startsAt *time.Time, now time.Time, maxAge time.Duration) string {
	if maxAge <= 0 || startsAt == nil || now.Sub(*startsAt) <= maxAge {
		return ""
	}
	return fmt.Sprintf("skipped - event fired %d days ago; its stored evidence is too old to base a code change on", int(now.Sub(*startsAt).Hours()/24))
}

// stripInvestigationMessage saves stripped over the investigation's chat message (#42891), which still holds the
// blocks the analyzer parsed out of it. Called once the analysis row holds what they said: the recovery that re-reads
// the message only runs while that row is unfinished. No-op when nothing was stripped or the message is unknown.
func stripInvestigationMessage(ctx *security.RequestContext, messageId, response, stripped string) {
	if messageId == "" || stripped == strings.TrimRight(response, " \t\r\n") {
		return
	}
	if err := core.GetConversationDao().UpdateConversationMessage(messageId, stripped, core.ConversationStatusCompleted); err != nil {
		ctx.GetLogger().Warn("analyzer: investigation message not stripped", "error", err, "message_id", messageId)
	}
}

// stripChangePlanBlock removes the <change_plan> block (and trailing blank
// space) from investigation text before it is stored in the investigation row,
// fed to synthesis, or shown in the UI. No-op when the block is absent.
func stripChangePlanBlock(s string) string {
	return strings.TrimRight(changePlanBlockPattern.ReplaceAllString(s, ""), " \t\r\n")
}

// marshalCodeChangePlan / unmarshalCodeChangePlan round-trip the plan for the
// log_analysis row. Nil-safe both ways.
func marshalCodeChangePlan(p *codeChangePlan) string {
	if p == nil {
		return ""
	}
	b, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	return string(b)
}

func unmarshalCodeChangePlan(s string) *codeChangePlan {
	s = strings.TrimSpace(s)
	if s == "" || s == "null" {
		return nil
	}
	var p codeChangePlan
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		return nil
	}
	if p.Change == "" && len(p.Files) == 0 {
		return nil
	}
	return &p
}

// errCodeFixSkipped signals that runCodeFixStage already
// persisted a terminal COMPLETED log_analysis row (with its own status_reason)
// and the caller must NOT re-marshal `response` over it.
var errCodeFixSkipped = errors.New("analyzer: code fix stage skipped - no actionable code change")

// minCodeFixDiffBytes rejects a diff too small to be a real change — the
// "Analysis Response Parse Error" rows in #37005 were 56 bytes.
const minCodeFixDiffBytes = 120

// maxStoredCitationBytes bounds the code citations rendered into a stored
// no-diff result. Generous enough for the handful of snippets that justify a
// verdict, small enough that the log_analysis row stays a row and not a dump.
const maxStoredCitationBytes = 8000

// validateFixAgainstCapabilities is the deterministic, no-LLM check on a
// produced diff (#37005 §5). The diff must be a real change; for a deployment
// change it must edit the annotated values file to the value the investigation
// asked for; for a source change it must touch a file the debug agent named in
// the plan (those paths came from code_analyzer's grep of the actual repo, not
// an LLM guess). Returns "" when the diff passes, otherwise the rejection
// reason.
func validateFixAgainstCapabilities(diff string, plan *codeChangePlan, caps *services_server.EventCodeCapabilities) string {
	if len(diff) < minCodeFixDiffBytes {
		return "skipped - proposed diff too small to be a real fix"
	}
	if plan == nil {
		return ""
	}

	if plan.Kind == "deployment" {
		if caps == nil || caps.Deployment == nil {
			return "skipped - a deployment-values change was proposed but no values file is annotated for this workload"
		}
		if !strings.Contains(diff, caps.Deployment.ValuesPath) {
			return "skipped - proposed diff does not edit the annotated deployment values file"
		}
		if plan.TargetValue != "" && !strings.Contains(diff, plan.TargetValue) {
			return "skipped - proposed diff does not set the value the investigation asked for"
		}
		return ""
	}

	// Source change: the diff must touch at least one file the plan named.
	if len(plan.Files) == 0 {
		return "" // nothing to check the diff against
	}
	changed := diffChangedFiles(diff)
	if len(changed) == 0 {
		return "skipped - proposed diff has no recognisable file headers"
	}
	for _, planned := range plan.Files {
		planned = strings.TrimSpace(planned)
		if planned == "" {
			continue
		}
		plannedBase := planned[strings.LastIndexByte(planned, '/')+1:]
		for _, c := range changed {
			if c == planned || strings.HasSuffix(c, "/"+plannedBase) || c == plannedBase {
				return ""
			}
		}
	}
	return "skipped - proposed diff does not touch the file the investigation named"
}

var diffFileHeaderPattern = regexp.MustCompile(`(?m)^\+\+\+ "?b/(.+?)"?$`)

// diffChangedFiles extracts the repo-relative paths from a unified diff's
// `+++ b/<path>` headers.
func diffChangedFiles(diff string) []string {
	var files []string
	for _, m := range diffFileHeaderPattern.FindAllStringSubmatch(diff, -1) {
		p := strings.TrimSpace(m[1])
		if p != "" && p != "/dev/null" {
			files = append(files, p)
		}
	}
	return files
}

// Outcomes of a code-agent fix run, as stored in source_updates.outcome and
// rendered by the investigate page. They mirror code-analysis's execution_status
// (#38488): the service is the authority on how its run ended, and llm-server
// must not re-derive that from which JSON keys happen to be populated.
const (
	codeOutcomeSuccess = "success" // a diff (and possibly a PR) was produced
	codeOutcomeNoOp    = "no_op"   // the agent read the code and the change is already present
	codeOutcomeFailed  = "failed"  // the run could not finish or errored out
)

// codeAgentOutcome classifies a fix-mode response that carried no diff, and
// returns the text to show alongside it. The explanation is the agent's own
// wording plus whatever code it cited, so the page and the synthesised report
// can say WHY no change was made instead of silently omitting the stage.
func codeAgentOutcome(actualResponse map[string]any, response EventAnalysisResponse) (string, string) {
	outcome := ""
	switch response.ExecutionStatus {
	case codeOutcomeNoOp:
		// A no-op only means the change is already there when the agent looked
		// and said so. A run that proposed nothing established nothing about the
		// code, and is inconclusive rather than a clean bill of health.
		if basis, _ := actualResponse[agents.CodeAnalysisNoOpBasisKey].(string); basis == agents.CodeAnalysisNoOpBasisSpecialist {
			outcome = codeOutcomeNoOp
		} else {
			outcome = codeOutcomeFailed
		}
	case codeOutcomeFailed:
		outcome = codeOutcomeFailed
	case "":
		// An older code-analysis build (or a followup shape) that never stamped a
		// status. Treat it as inconclusive rather than inventing "already present".
		outcome = codeOutcomeFailed
	default:
		outcome = codeOutcomeFailed
	}

	var b strings.Builder
	for _, key := range []string{"answer", "description", "pr_creation_reason", "execution_summary", "root_cause_analysis"} {
		if v, ok := actualResponse[key].(string); ok && strings.TrimSpace(v) != "" {
			b.WriteString(strings.TrimSpace(v))
			break
		}
	}
	if b.Len() == 0 && strings.TrimSpace(response.ErrorMessage) != "" {
		b.WriteString(strings.TrimSpace(response.ErrorMessage))
	}
	if cites := renderCodeCitations(actualResponse["citations"], maxStoredCitationBytes); cites != "" {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(cites)
	}
	return outcome, b.String()
}

// collectInvestigationCodeCitations returns the code_analyzer citations gathered
// during the investigation, rendered as markdown for the fix-mode query (#38488).
//
// Scoped to the LATEST investigation generation in this conversation — messages
// whose agent_name is the debug agent — so it can never pick up a previous
// fix-mode run's own verdict (which is itself stored as a code_analyzer row on a
// separate message, and would otherwise feed the next fix run its own output).
// Citations are filtered to the files the plan named; a citation for an
// unrelated file is what would make the fix agent confidently answer about the
// wrong code. Best-effort: on any error the query degrades to plan-only.
func collectInvestigationCodeCitations(ctx *security.RequestContext, dbManager *common.DatabaseManager, sessionId, accountId, debugAgentName string, planFiles []string) string {
	if dbManager == nil || sessionId == "" || accountId == "" || debugAgentName == "" {
		return ""
	}
	// The pipeline addresses its conversation by session id ("event-<fingerprint>"),
	// not by conversation UUID, so resolve it through llm_conversations. Filtering
	// llm_conversation_messages.conversation_id on the session string matched
	// nothing and silently dropped every citation (#38488 follow-up).
	var responses []string
	if err := dbManager.Db.Select(&responses, `
		WITH investigation AS (
		    SELECT m.id
		    FROM llm_conversation_messages m
		    JOIN llm_conversations c ON c.id = m.conversation_id
		    WHERE c.session_id = $1 AND c.account_id = $2 AND m.agent_name = $3
		    ORDER BY m.created_at DESC
		    LIMIT 1)
		SELECT COALESCE(a.response, '')
		FROM llm_conversation_agent a
		JOIN investigation i ON i.id = a.message_id
		WHERE a.agent_name = 'code_analyzer'
		  AND a.status = 'success'
		ORDER BY a.created_at`, sessionId, accountId, debugAgentName); err != nil {
		ctx.GetLogger().Warn("analyzer: unable to collect investigation code citations", "error", err, "session_id", sessionId)
		return ""
	}

	var b strings.Builder
	for _, raw := range responses {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			continue
		}
		rendered := renderCodeCitations(filterCitationsToFiles(parsed["citations"], planFiles), maxStoredCitationBytes-b.Len())
		if rendered == "" {
			continue
		}
		b.WriteString(rendered)
		if b.Len() >= maxStoredCitationBytes {
			break
		}
	}
	return b.String()
}

// filterCitationsToFiles keeps only the citations naming a file the plan targets,
// matched on the full path or a directory-qualified suffix for workspace-absolute
// and service-relative citations. Basenames alone cannot identify monorepo files.
// An empty file list keeps
// everything — the plan named no file to check against.
func filterCitationsToFiles(raw any, planFiles []string) any {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 || len(planFiles) == 0 {
		return raw
	}
	wanted := make(map[string]bool, len(planFiles))
	for _, f := range planFiles {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		wanted[path.Clean(f)] = true
	}
	kept := make([]any, 0, len(list))
	for _, item := range list {
		c, ok := item.(map[string]any)
		if !ok {
			continue
		}
		file, _ := c["file_path"].(string)
		if strings.TrimSpace(file) == "" {
			continue
		}
		file = path.Clean(strings.TrimSpace(file))
		for target := range wanted {
			if file == target || (strings.Contains(target, "/") && strings.HasSuffix(file, "/"+target)) {
				kept = append(kept, item)
				break
			}
		}
	}
	return kept
}

// codeFixSummary renders what the code stage concluded, for the synthesis step.
// A run that produced a diff contributes its analysis text as before; a run that
// produced none contributes its outcome and the agent's reasoning, so the report
// is written knowing the code was checked and what the check found (#38488).
func codeFixSummary(resp EventAnalysisResponse) string {
	outcome, _ := resp.SourceUpdates["outcome"].(string)
	explanation, _ := resp.SourceUpdates["explanation"].(string)
	if outcome == "" || outcome == codeOutcomeSuccess {
		return resp.Analysis
	}
	header := "Code check result: the requested change is already present in the code, so no change was made."
	if outcome != codeOutcomeNoOp {
		header = "Code check result: the check could not be completed, so the code was not verified."
	}
	if strings.TrimSpace(explanation) == "" {
		return header
	}
	return header + "\n\n" + explanation
}

// renderCodeCitations formats code-analysis citations (file, line range, note,
// snippet) as markdown, bounded by budget bytes. Returns "" when there are none.
func renderCodeCitations(raw any, budget int) string {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("**Code examined**\n")
	for _, item := range list {
		c, ok := item.(map[string]any)
		if !ok {
			continue
		}
		path, _ := c["file_path"].(string)
		if strings.TrimSpace(path) == "" {
			continue
		}
		entry := "\n- `" + path + "`"
		if start, ok := toInt(c["line_start"]); ok {
			entry += fmt.Sprintf(":%d", start)
			if end, ok := toInt(c["line_end"]); ok && end != start {
				entry += fmt.Sprintf("-%d", end)
			}
		}
		if note, _ := c["note"].(string); strings.TrimSpace(note) != "" {
			entry += " — " + strings.TrimSpace(note)
		}
		if snippet, _ := c["snippet"].(string); strings.TrimSpace(snippet) != "" {
			entry += "\n\n```\n" + strings.TrimSpace(snippet) + "\n```\n"
		}
		if b.Len()+len(entry) > budget {
			break
		}
		b.WriteString(entry)
	}
	if strings.TrimSpace(strings.TrimPrefix(b.String(), "**Code examined**")) == "" {
		return ""
	}
	return b.String()
}

// toInt accepts the numeric shapes encoding/json produces for a citation's line
// numbers (float64 for a plain unmarshal, json.Number when decoding is buffered).
func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
	}
	return 0, false
}

// buildFixModeQuery turns the debug agent's <change_plan> into a short
// code_analyzer fix-mode query. The investigation already localised the change
// with code_analyzer, so this is a one-line implementation instruction plus the
// file(s) it named — not the event, the investigation text, or the raw logs.
func buildFixModeQuery(plan *codeChangePlan, caps *services_server.EventCodeCapabilities) string {
	var b strings.Builder
	b.WriteString(plan.Change)
	if len(plan.Files) > 0 {
		fmt.Fprintf(&b, "\n\nFiles located during the investigation: %s", strings.Join(plan.Files, ", "))
	}
	if plan.Kind == "deployment" && caps != nil && caps.Deployment != nil {
		fmt.Fprintf(&b, "\n\nEdit the deployment values file %s", caps.Deployment.ValuesPath)
		if plan.TargetValue != "" {
			fmt.Fprintf(&b, " to %s", plan.TargetValue)
		}
	}
	// #38488: hand over the code the investigation read, and say what to do when
	// it already satisfies the request — without this the agent re-explores, and
	// on a plan offering two alternatives it answers about the first one only.
	if strings.TrimSpace(plan.Evidence) != "" {
		b.WriteString("\n\nThe investigation already read this code:\n")
		b.WriteString(plan.Evidence)
		b.WriteString("\n\nIf part of the requested change is already present in the code above, do not repeat it: implement the part that is missing. If the whole request is already satisfied, make no change and report that, citing the code that satisfies it.")
	}
	return b.String()
}

func runCodeFixStage(ctx *security.RequestContext, request EventAnalysisRequest, response EventAnalysisResponse, parentConversationId string, eventAnalysisRepo *events.EventAnalysisRepository, eventData events.Event, parsedLabels map[string]any, caps *services_server.EventCodeCapabilities, plan *codeChangePlan, recoverConversation bool) (EventAnalysisResponse, error) {
	// skipCodeFix writes the log_analysis row terminal (COMPLETED, with a
	// reason, analysis/summary blanked) and returns errCodeFixSkipped so the
	// caller leaves the row alone. Every non-fix exit of this function goes
	// through it (#37005).
	skipCodeFix := func(reason string) (EventAnalysisResponse, error) {
		if dbErr := eventAnalysisRepo.UpsertEventAnalysisStatus(ctx, request.EventId, eventData.Fingerprint, request.AccountId, eventData.AggregationKey, string(events.AnalysisStatusCompleted), reason, events.AnalysisTypeLog, true); dbErr != nil {
			ctx.GetLogger().Warn("analyzer: failed to persist code analysis skip", "error", dbErr, "reason", reason)
		}
		common.MetricsEventAnalysisOperationsTotal("code_change_plan", "declined", request.AccountId)
		response.Status = string(events.AnalysisStatusCompleted)
		response.StatusReason = reason
		return response, errCodeFixSkipped
	}

	// EVENT_AUTO_RAISE_PR_ENABLED on ⇒ code_analyzer opens the PR directly;
	// off (default) ⇒ it produces a diff only and the existing "Raise PR" card
	// lets the user open it. Fails closed to diff-only on a flag read error.
	raisePR, ffErr := common.IsFeatureEnabled("EVENT_AUTO_RAISE_PR_ENABLED", ctx.GetSecurityContext().GetTenantId())
	if ffErr != nil {
		ctx.GetLogger().Warn("analyzer: failed to read EVENT_AUTO_RAISE_PR_ENABLED, defaulting to diff-only", "error", ffErr, "event_id", request.EventId)
		raisePR = false
	}

	// #37005: what Step 3 received from the debug agent and how it will act on it.
	planKind := ""
	if plan != nil {
		planKind = plan.Kind
	}
	ctx.GetLogger().Info("analyzer: Step 3 code-fix stage entry",
		"event_id", request.EventId,
		"has_change_plan", plan != nil,
		"plan_kind", planKind,
		"git_integration_configured", isGitIntegrationConfigured(request.AccountId),
		"code_capabilities_present", caps.HasAny(),
		"auto_raise_pr_enabled", raisePR)

	if reason := validateCodeChangePlan(plan); reason != "" {
		return skipCodeFix(reason)
	}
	if reason := staleEvidenceReason(eventData.StartsAt, time.Now(), time.Duration(config.Config.GetInt("event_code_fix_max_evidence_age_days", defaultCodeFixMaxEvidenceAgeDays))*24*time.Hour); reason != "" {
		ctx.GetLogger().Info("analyzer: declining change plan built on stale evidence", "event_id", request.EventId, "reason", reason)
		return skipCodeFix(reason)
	}
	if !isGitIntegrationConfigured(request.AccountId) {
		return skipCodeFix("skipped - no git integration configured")
	}
	if !caps.HasAny() {
		return skipCodeFix("skipped - no repository mapped for this workload")
	}
	// The plan names a kind ("source" | "deployment"); require the matching
	// capability. Without this a deployment plan on a source-only workload (or
	// vice versa) reaches code_analyzer pointed at the wrong repo and produces a
	// diff that can't be verified.
	if plan.Kind == "deployment" && caps.Deployment == nil {
		return skipCodeFix("skipped - a deployment-values change was proposed but no values file is annotated for this workload")
	}
	if plan.Kind == "source" && caps.Source == nil {
		return skipCodeFix("skipped - a source-code change was proposed but no source repository is mapped for this workload")
	}

	common.MetricsEventAnalysisOperationsTotal("code_change_plan", "produced", request.AccountId)

	// Hand the debug agent's localised change straight to code_analyzer in fix
	// mode. The investigation already found the file(s); this is a short
	// implementation call, not a re-investigation.
	llm := agents.CodeAgent2{}
	namespace, workload := resolveEventWorkload(ctx, eventData, parsedLabels)
	eventConfig := toolcore.NBQueryConfig{EventId: request.EventId}
	if namespace != "" && workload != "" {
		eventConfig.Namespace = namespace
		eventConfig.Workload = workload
	}

	query := buildFixModeQuery(plan, caps)
	params := map[string]any{"query": query, "mode": "fix", "raise_pr": raisePR}
	// Pin the repo to the one the plan targets. A deployment-values change lives
	// in the CI / infra repo (caps.Deployment.Repo), NOT the application source
	// repo the workload's git.repo annotation points at — and code_analyzer's
	// own auto-detection prefers the source repo, so it would clone the wrong one.
	if plan.Kind == "deployment" {
		if caps.Deployment != nil && caps.Deployment.Repo != "" {
			params["git_repo"] = caps.Deployment.Repo
			if caps.Deployment.Commit != "" {
				params["git_commit"] = caps.Deployment.Commit
			}
		}
	} else if caps.Source != nil && caps.Source.Repo != "" {
		params["git_repo"] = caps.Source.Repo
		if caps.Source.Commit != "" {
			params["git_commit"] = caps.Source.Commit
		}
		if caps.Source.Branch != "" {
			params["target_branch"] = caps.Source.Branch
		}
	}
	llmParamsJSON, err := json.Marshal(params)
	if err != nil {
		ctx.GetLogger().Warn("analyzer: failed to marshal code agent params to JSON", "error", err, "event_id", request.EventId)
	}

	var llmResponse core.NBAgentResponse
	var hasResponse bool
	if recoverConversation {
		if respStr, found := getAgentResponseFromConversation(ctx, parentConversationId, request.AccountId, llm.GetName(), request.EventId, request.run); found {
			llmResponse = core.NBAgentResponse{Response: []string{respStr}, Status: core.ConversationStatusCompleted}
			hasResponse = true
			ctx.GetLogger().Info("analyzer: recovered code analysis response from conversation history", "session_id", parentConversationId)
		}
	}
	if !hasResponse {
		llmResponse, err = core.HandleConversationSessionRequest(
			ctx, llm, request.UserId, request.AccountId, parentConversationId, string(llmParamsJSON),
			core.ConversationSessionRequestWithSource(core.ConversationSourceInvestigation), core.ConversationSessionRequestWithCallerSource(core.ConversationSourceInvestigation),
			core.ConversationSessionRequestWithTitle(investigationConversationTitle(request.EventId)),
			core.ConversationSessionRequestWithConfig(request.stageConfig(eventConfig, "Nubi drafted the code fix")),
			core.ConversationSessionRequestWithEnableCritique(true),
			core.ConversationSessionRequestWithoutConversationHistory(),
		)
	}

	if err != nil {
		if conversationHeld(err, events.RemediationLoopOn(request.AccountId)) {
			return response, err
		}
		ctx.GetLogger().Warn("analyzer: code analysis fix-mode call errored", "error", err, "event_id", request.EventId)
		return skipCodeFix("code analysis failed: " + err.Error())
	}
	if llmResponse.Status == core.ConversationStatusWaiting || llmResponse.Status == core.ConversationStatusWaitingForClientTool {
		ctx.GetLogger().Info("analyzer: code analysis paused awaiting approval or client tool", "event_id", request.EventId, "status", llmResponse.Status)
		return EventAnalysisResponse{Status: string(events.AnalysisStatusInProgress), StatusReason: "code analysis paused awaiting approval"}, core.ErrConversationInProgress
	}
	if llmResponse.Status == core.ConversationStatusFailed {
		reason := "code analysis agent failed"
		if len(llmResponse.Response) > 0 {
			reason = llmResponse.Response[0]
		}
		ctx.GetLogger().Error("analyzer: code analysis conversation failed", "event_id", request.EventId, "reason", reason)
		return skipCodeFix("code analysis failed: " + reason)
	}
	if len(llmResponse.Response) == 0 {
		return skipCodeFix("skipped - code analysis found no change to make")
	}

	codeFixResponse := map[string]any{}
	if err = common.ExtractAndUnmarshalJSON([]byte(llmResponse.Response[0]), &codeFixResponse); err != nil {
		ctx.GetLogger().Error("analyzer: unable to parse code analysis response", "error", err, "event_id", request.EventId)
		return skipCodeFix("code analysis failed: malformed response")
	}

	// Handle new format with nested structure
	var actualResponse map[string]any
	if data, ok := codeFixResponse["data"].(map[string]any); ok {
		if result, ok := data["result"].(map[string]any); ok {
			if agentResponse, ok := result["agent_response"].(map[string]any); ok {
				actualResponse = agentResponse
			} else if analysisResult, ok := result["analysis_result"].(map[string]any); ok {
				actualResponse = analysisResult
			}
		}
	}

	// Fallback to old format if new format not found
	if actualResponse == nil {
		actualResponse = codeFixResponse
	}
	response.Commits = parseGitCommits(actualResponse)
	response.SourceDetails = map[string]any{}
	response.SourceUpdates = map[string]any{}
	// Parse response field (old format) or description field (new format).
	// Use comma-ok so a non-string value (LLMs occasionally return objects/arrays)
	// is skipped instead of panicking the analysis goroutine.
	if v, ok := actualResponse["response"].(string); ok {
		response.Analysis = v
	} else if v, ok := actualResponse["description"].(string); ok {
		response.Analysis = v
		response.SourceUpdates["explanation"] = response.Analysis
	}

	// Parse summary field (new format) or title field
	if v, ok := actualResponse["title"].(string); ok {
		response.Title = v
	}

	// Parse additional fields from new format
	if actualResponse["description"] != nil {
		if desc, ok := actualResponse["description"].(string); ok {
			response.Description = desc
			// If Analysis wasn't set from response field, use description
			if response.Analysis == "" {
				response.Analysis = desc
			}
		}
	}

	if actualResponse["error_message"] != nil {
		if errMsg, ok := actualResponse["error_message"].(string); ok {
			response.ErrorMessage = errMsg
		}
	}

	if actualResponse["original_code"] != nil {
		if origCode, ok := actualResponse["original_code"].(string); ok {
			response.OriginalCode = origCode
		}
	}

	if actualResponse["fixed_code"] != nil {
		if fixedCode, ok := actualResponse["fixed_code"].(string); ok {
			response.FixedCode = fixedCode
		}
	}

	if actualResponse["git_diff"] != nil {
		if gitDiff, ok := actualResponse["git_diff"].(string); ok {
			response.GitDiff = gitDiff
			response.SourceUpdates["gitDiff"] = gitDiff
		}
	}

	if actualResponse["commit_hash"] != nil {
		if commitHash, ok := actualResponse["commit_hash"].(string); ok {
			response.CommitHash = commitHash
		} else if len(response.Commits) > 0 {
			response.CommitHash = response.Commits[0].Hash
		}
	}

	if actualResponse["author"] != nil {
		if author, ok := actualResponse["author"].(string); ok {
			response.Author = author
		} else if len(response.Commits) > 0 {
			response.Author = response.Commits[0].Author
		}
	}

	if actualResponse["commit_date"] != nil {
		if commitDate, ok := actualResponse["commit_date"].(string); ok {
			response.CommitDate = commitDate
		} else if len(response.Commits) > 0 {
			response.CommitDate = response.Commits[0].Date
		}
	}

	// Parse PR list
	if actualResponse["pr_list"] != nil {
		if prList, ok := actualResponse["pr_list"].([]any); ok {
			prs := make([]PullRequestInfo, 0, len(prList))
			for _, pr := range prList {
				if prMap, ok := pr.(map[string]any); ok {
					prInfo := PullRequestInfo{}

					if number, ok := prMap["number"].(float64); ok {
						prInfo.Number = int(number)
					}
					if title, ok := prMap["title"].(string); ok {
						prInfo.Title = title
					}
					if author, ok := prMap["author"].(string); ok {
						prInfo.Author = author
					}
					if url, ok := prMap["url"].(string); ok {
						prInfo.URL = url
					}
					if state, ok := prMap["state"].(string); ok {
						prInfo.State = state
					}
					if createdAt, ok := prMap["created_at"].(string); ok {
						prInfo.CreatedAt = createdAt
					}
					if mergedAt, ok := prMap["merged_at"].(string); ok {
						prInfo.MergedAt = mergedAt
					}

					prs = append(prs, prInfo)
				}
			}
			response.PRList = prs
		}
	}

	if actualResponse["automated_fix_pr_info"] != nil {
		if prMap, ok := actualResponse["automated_fix_pr_info"].(map[string]any); ok {
			prInfo := PullRequestInfo{}
			if number, ok := prMap["number"].(float64); ok {
				prInfo.Number = int(number)
			}
			if title, ok := prMap["title"].(string); ok {
				prInfo.Title = title
			}
			if author, ok := prMap["author"].(string); ok {
				prInfo.Author = author
			}
			if url, ok := prMap["url"].(string); ok {
				prInfo.URL = url
			}
			if state, ok := prMap["state"].(string); ok {
				prInfo.State = state
			}
			if createdAt, ok := prMap["created_at"].(string); ok {
				prInfo.CreatedAt = createdAt
			}
			if mergedAt, ok := prMap["merged_at"].(string); ok {
				prInfo.MergedAt = mergedAt
			}
			response.AutomatedFixPR = prInfo
			// Resolution row is now created centrally by agent_code_2 (trackPRInResolution)
			// with full PR metadata needed for automated follow-up.
		}
	}

	// Handle file details - support both old and new formats
	if actualResponse["files"] != nil {
		if files, ok := actualResponse["files"].([]any); ok {
			fileDetails := make([]EventLogFileDetail, 0, len(files))
			for _, f := range files {
				if fileMap, ok := f.(map[string]any); ok {
					detail := EventLogFileDetail{}
					if path, ok := fileMap["file_path"].(string); ok {
						detail.FilePath = path
					}
					if name, ok := fileMap["file_name"].(string); ok {
						detail.Filename = name
					}
					if lineNum, ok := fileMap["line_number"].(float64); ok {
						detail.LineNumber = int(lineNum)
					}
					fileDetails = append(fileDetails, detail)
				}
			}
			response.FileDetails = EventLogFileDetails{
				Files: fileDetails,
			}
		}
	} else if actualResponse["file_path"] != nil {
		// Handle single file from new format
		detail := EventLogFileDetail{}
		if path, ok := actualResponse["file_path"].(string); ok {
			detail.FilePath = path
			response.SourceUpdates["file_path"] = path
		}
		if lineNum, ok := actualResponse["line_number"].(float64); ok {
			detail.LineNumber = int(lineNum)
		}
		response.FileDetails = EventLogFileDetails{
			Files: []EventLogFileDetail{detail},
		}
	}
	if actualResponse["source_updates"] != nil {
		if sourceUpdates, ok := actualResponse["source_updates"].(map[string]any); ok {
			response.SourceUpdates = sourceUpdates
		} else {
			ctx.GetLogger().Warn("analyzer: source_updates is not a map[string]any", "type", fmt.Sprintf("%T", actualResponse["source_updates"]))
		}
	}

	// Handle source_details (keep existing source_details only)
	if actualResponse["source_details"] != nil {
		if sourceDetails, ok := actualResponse["source_details"].(map[string]any); ok {
			response.SourceDetails = sourceDetails
		}
	}

	// Parse pipeline status fields
	if v, ok := actualResponse["root_cause_analysis"].(string); ok {
		response.RootCauseAnalysis = v
	}
	if v, ok := actualResponse["confidence_score"].(string); ok {
		response.ConfidenceScore = v
	}
	if v, ok := actualResponse["execution_status"].(string); ok {
		response.ExecutionStatus = v
	}
	if v, ok := actualResponse["execution_summary"].(string); ok {
		response.ExecutionSummary = v
	}
	if v, ok := actualResponse["pr_creation_status"].(string); ok {
		response.PRCreationStatus = v
	}
	if v, ok := actualResponse["pr_creation_reason"].(string); ok {
		response.PRCreationReason = v
	}
	if v, ok := actualResponse["failure_summary"].(string); ok {
		response.FailureSummary = v
	}
	if v := actualResponse["files_modified"]; v != nil {
		response.FilesModified = v
	}
	if v := actualResponse["verification_passed"]; v != nil {
		response.VerificationPassed = v
	}
	if v, ok := actualResponse["review"].(map[string]any); ok {
		response.Review = v
	}
	if v, ok := actualResponse["build_verification"].(map[string]any); ok {
		response.BuildVerification = v
	}

	// #37005 §5: deterministic, no-LLM check on the produced diff before it is
	// stored. A rejected diff completes the row empty with the reason.
	//
	// #38488: a run that produced no diff is not automatically a dead end. The
	// code agent distinguishes "the change is already present" (no_op) from "the
	// run could not finish" (failed), and both are results the user must see —
	// blanking them is what left the event page showing a root cause the code
	// check had disproved. Only a response that says nothing at all still skips.
	if strings.TrimSpace(response.GitDiff) == "" && response.AutomatedFixPR.URL == "" {
		outcome, explanation := codeAgentOutcome(actualResponse, response)
		if outcome == "" || strings.TrimSpace(explanation) == "" {
			return skipCodeFix("skipped - code analysis returned no result")
		}
		response.SourceUpdates["outcome"] = outcome
		response.SourceUpdates["explanation"] = explanation
		if outcome == codeOutcomeNoOp {
			response.StatusReason = "no code change needed"
		} else {
			response.StatusReason = "code check could not finish"
		}
		ctx.GetLogger().Info("analyzer: code analysis produced no diff", "event_id", request.EventId, "outcome", outcome)
		return response, nil
	}
	response.SourceUpdates["outcome"] = codeOutcomeSuccess
	if reject := validateFixAgainstCapabilities(response.GitDiff, plan, caps); reject != "" {
		// EVENT_AUTO_RAISE_PR_ENABLED opens the PR inside the code_analyzer call
		// above, before this check runs. If the PR is already on GitHub, dropping
		// the row hides it — GithubReview.js reads automated_fix_pr out of this
		// stored analysis. Keep the row and record the reservation in the reason.
		if response.AutomatedFixPR.URL != "" {
			ctx.GetLogger().Warn("analyzer: produced code fix failed consistency check but PR is already open - keeping row",
				"event_id", request.EventId, "reason", reject, "kind", plan.Kind, "pr_url", response.AutomatedFixPR.URL)
			response.StatusReason = "raised as " + response.AutomatedFixPR.URL + "; note: the diff failed a post-hoc consistency check (" + reject + ")"
			return response, nil
		}
		ctx.GetLogger().Warn("analyzer: rejecting produced code fix - failed consistency check",
			"event_id", request.EventId, "reason", reject, "kind", plan.Kind)
		return skipCodeFix(reject)
	}

	return response, nil
}

func parseGitCommits(actualResponse map[string]any) []CommitInfo {
	var commitInfos []CommitInfo
	if actualResponse["commits"] != nil {
		if commits, ok := actualResponse["commits"].([]any); ok {
			commitInfos = make([]CommitInfo, 0, len(commits))
			for _, c := range commits {
				commitInfo := CommitInfo{}
				if commitMap, ok := c.(map[string]any); ok {

					if hash, ok := commitMap["hash"].(string); ok {
						commitInfo.Hash = hash
					}
					if author, ok := commitMap["author"].(string); ok {
						commitInfo.Author = author
					}
					if date, ok := commitMap["date"].(string); ok {
						commitInfo.Date = date
					}
					if message, ok := commitMap["message"].(string); ok {
						commitInfo.Message = message
					}
					if changes, ok := commitMap["changes"].(string); ok {
						commitInfo.Changes = changes
					}

					commitInfos = append(commitInfos, commitInfo)
				}
			}
		}
	}

	return commitInfos
}

func parseEventLabels(labelsStr string) map[string]any {
	result := map[string]any{}
	if labelsStr == "" {
		return result
	}
	if err := common.UnmarshalJson([]byte(labelsStr), &result); err != nil {
		// If unmarshaling as a map fails, try unmarshaling as an array of maps
		var list []map[string]any
		if err2 := common.UnmarshalJson([]byte(labelsStr), &list); err2 == nil {
			for _, m := range list {
				for k, v := range m {
					result[k] = v
				}
			}
			return result
		}
		slog.Error("analyzer: failed to parse event labels", "error", err, "labels", labelsStr)
	}

	return result
}

func getEventData(ctx *security.RequestContext, request EventAnalysisRequest) (events.Event, error) {
	ctx.GetLogger().Info("analyzer: executing Event Log Analysis", "request", request)

	// Validate UUIDs to prevent SQL injection
	_, err := uuid.Parse(request.EventId)
	if err != nil {
		return events.Event{}, fmt.Errorf("invalid event_id format")
	}
	_, err = uuid.Parse(request.AccountId)
	if err != nil {
		return events.Event{}, fmt.Errorf("invalid account_id format")
	}

	// FullEvidence keeps the complete collected log body on the row — the
	// analyzer inlines a digest and saves the full body to the conversation
	// workspace, so it must not receive the scratchpad-lean truncation.
	eventTool := tools.EventsExecuteTool{FullEvidence: true}
	toolCtx := toolcore.NewNbToolContext(ctx, eventTool, request.AccountId, request.UserId, uuid.NewString(), uuid.NewString(), uuid.NewString(), "", []llms.MessageContent{}, "", toolcore.NBQueryConfig{}, "")
	data, err := eventTool.Call(toolCtx, toolcore.NBToolCallRequest{
		Command: fmt.Sprintf(`select * from events where id = '%s' and cloud_account_id = '%s'`, request.EventId, request.AccountId),
	})
	if err != nil {
		return events.Event{}, err
	}
	var event []events.Event
	// Event evidence carries collected logs; secrets in them must not reach
	// the analysis prompts.
	err = common.UnmarshalJson([]byte(egressfilter.RedactToolOutput(ctx, "", eventTool.Name(), data.Data)), &event)
	if err != nil {
		return events.Event{}, err
	}
	if len(event) == 0 {
		return events.Event{}, errors.New("event not found")
	}
	return event[0], nil
}

// markIncompleteAnalysisFailed marks only IN_PROGRESS analysis types as FAILED
// to prevent stuck state, without overwriting already-completed results.
func markAllAnalysisFailed(ctx *security.RequestContext, repo *events.EventAnalysisRepository, eventId, fingerprint, accountId, aggKey, errMsg string) {
	if repo == nil || accountId == "" || fingerprint == "" {
		return
	}
	// #29838 (getOrCreateEventAnalysisStatus) and the duplicate-dispatch defense
	// in #29472 both treat a non-COMPLETED row as "still running". Omitting
	// detailed_response here leaves it stuck IN_PROGRESS forever after a
	// failure, which keeps syncStuckEventAnalyses re-submitting the worker.
	for _, aType := range []events.EventAnalysisType{
		events.AnalysisTypeSummary,
		events.AnalysisTypeInvestigation,
		events.AnalysisTypeLog,
		events.AnalysisTypeDetailedResponse,
	} {
		existing, err := repo.GetEventAnalysis(ctx, eventId, fingerprint, aggKey, accountId, aType)
		if err != nil || existing == nil {
			continue
		}
		if existing.Status == string(events.AnalysisStatusCompleted) {
			continue
		}
		if updateErr := repo.UpdateEventAnalysisStatusById(ctx, existing.ID, string(events.AnalysisStatusFailed), "analysis failed - "+errMsg); updateErr != nil {
			ctx.GetLogger().Warn("failed to update analysis status on error", "error", updateErr, "analysis_type", aType)
		}
	}
}
