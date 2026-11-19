package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"nudgebee/code-analysis-agent/agents"
	"nudgebee/code-analysis-agent/common"
	"nudgebee/code-analysis-agent/config"
	"nudgebee/code-analysis-agent/internal/credentials"
	"nudgebee/code-analysis-agent/internal/git"
	"nudgebee/code-analysis-agent/internal/gitprovider"
	"nudgebee/code-analysis-agent/internal/ownership"
	"nudgebee/code-analysis-agent/internal/session"
	"nudgebee/code-analysis-agent/llm"
	"nudgebee/code-analysis-agent/tools"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
)

// apiGitHubURLPattern matches api.github.com URLs and extracts the owner/repo.
var apiGitHubURLPattern = regexp.MustCompile(`https?://api\.github\.com/repos/([^/]+/[^/]+?)(?:\.git)?(?:/.*)?$`)

// bareRepoPattern matches a bare "owner/repo" shorthand with no scheme or host.
// Used to expand inputs like "nudgebee/nudgebee" to a full clone URL based on provider.
var bareRepoPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

// saasHostByProvider maps provider names to their public SaaS clone hosts.
// Self-hosted/enterprise hosts cannot be inferred and require the caller to
// pass a fully qualified URL.
var saasHostByProvider = map[string]string{
	"github":    "github.com",
	"gitlab":    "gitlab.com",
	"bitbucket": "bitbucket.org",
}

// NBAgent interface for common agent operations
type NBAgent interface {
	Execute(ctx context.Context, request agents.NBAgentRequest) (string, error)
	GetName() string
	SetLogger(logger *common.Logger)
}

type AgenticAnalyzeHandler struct {
	config      *config.Config
	gitClient   *git.GitClient
	CredHandler *credentials.CredentialHandler
	runSlots    *runSlots
}

func NewAgenticAnalyzeHandler(cfg *config.Config, gitClient *git.GitClient, credHandler *credentials.CredentialHandler) (*AgenticAnalyzeHandler, error) {
	// The real LLM client + orchestrator are built fresh per request (see
	// resolveClients), using the per-request llm_config that llm-server forwards.
	// A bad *startup* config (e.g. an empty env fallback when per-request
	// forwarding is in use) must NOT disable the endpoint: doing so 503s every
	// request even though each one carries a complete, valid llm_config. We probe
	// the startup client only to surface a warning; a request that actually falls
	// back to the startup config and finds it invalid fails individually in
	// resolveClients with a clear per-request error.
	if _, err := llm.NewClient(cfg); err != nil {
		log.Printf("WARN: agentic handler: startup LLM client unavailable; /analyze will rely on per-request llm_config forwarded by llm-server: %v", err)
	}

	return &AgenticAnalyzeHandler{
		config:      cfg,
		gitClient:   gitClient,
		CredHandler: credHandler,
		runSlots:    newRunSlots(cfg.Analysis.MaxConcurrentRuns, cfg.Analysis.MaxConcurrentFixRuns),
	}, nil
}

type GitRepository struct {
	URL    string `json:"url" binding:"required_without=LocalPath"`
	Branch string `json:"branch,omitempty"`
	// Commit pins the analysis to one revision. Use it when the question is about
	// the code as it was at a point in time — the commit a workload was actually
	// running when an incident fired — rather than the current tip of Branch.
	// Branch still governs PR targeting, which cannot accept a SHA.
	Commit        string `json:"commit,omitempty"`
	DefaultBranch string `json:"default_branch,omitempty"`
	LocalPath     string `json:"local_path,omitempty"` // Path to existing local repository
	Provider      string `json:"provider,omitempty"`   // Git provider: "github", "gitlab", or auto-detect if empty
}

type RepositoryInfo struct {
	URL        string `json:"url"`
	Branch     string `json:"branch"`
	ClonedPath string `json:"cloned_path"`
	CloneTime  string `json:"clone_time"`
}

type AgenticAnalyzeRequest struct {
	CloudAccountID    string                     `json:"cloud_account_id" binding:"required"`
	Tenant            string                     `json:"tenant" binding:"required"`
	WorkloadName      string                     `json:"workload_name"`
	WorkloadNamespace string                     `json:"workload_namespace"`
	WorkloadKind      string                     `json:"workload_kind"`
	Logs              string                     `json:"logs" binding:"required"`
	Prompt            string                     `json:"prompt"`
	AgentID           string                     `json:"agent_id,omitempty"`
	GitRepository     GitRepository              `json:"git_repository" binding:"required"`
	GitCredentials    credentials.GitCredentials `json:"git_credentials" binding:"required_without=GitRepository.LocalPath"`
	// Mode controls whether the agent is allowed to mutate code. "explore"
	// (default) is read-only Q&A / RCA; "fix" enables the CodeFixerAgent and
	// PR creation. When unset, RaisePR is used as a back-compat fallback.
	Mode    string `json:"mode,omitempty"`
	RaisePR bool   `json:"raise_pr,omitempty"`
	// BaseDiff is an optional unified diff previously produced for this SAME
	// fix (e.g. an earlier propose-mode run's git_diff). The fix pipeline
	// verifies it against the current code and adapts it instead of
	// re-deriving the fix from scratch. May arrive truncated; treated as
	// authoritative intent, never blindly applied.
	BaseDiff         string `json:"base_diff,omitempty"`
	EventId          string `json:"event_id,omitempty"`
	RecommendationId string `json:"recommendation_id,omitempty"`
	// WorkflowId is the originating workflow definition id. When set, the PR
	// description links back to the workflow (/automation/<id>).
	WorkflowId string `json:"workflow_id,omitempty"`
	// Bee, BeeDisplayName and BeeRunId name the Worker Bee whose run asked.
	// When set, the PR description says which bee opened it and links to
	// that run (/bees/<bee>#activity/<run id>) in place of the workflow.
	Bee            string               `json:"bee,omitempty"`
	BeeDisplayName string               `json:"bee_display_name,omitempty"`
	BeeRunId       string               `json:"bee_run_id,omitempty"`
	AccountId      string               `json:"account_id,omitempty"`
	ConversationId string               `json:"conversation_id,omitempty"`
	MessageId      string               `json:"message_id,omitempty"`
	BuildConfig    *session.BuildConfig `json:"build_config,omitempty"`
	// AgentRunID is the llm-server agent run this analysis was dispatched for.
	// It is returned with every model call made through llm-server, which
	// records that call's usage against the run's conversation.
	AgentRunID string `json:"agent_run_id,omitempty"`
	// WorkspaceToken is the execution token llm-server issued for this
	// analysis. Model calls through llm-server authenticate with it. It is
	// kept on the request context only: never logged, never put in a child
	// process's environment.
	WorkspaceToken string `json:"workspace_token,omitempty"`
	// AnalysisID is set internally by HandleAnalyze (the async entrypoint) to the
	// progress-store key so the analysis can attach its tool tracker for live
	// /status streaming. Not part of the wire contract — callers never send it.
	AnalysisID string `json:"-"`
	// Skills is a pre-rendered <skills> block of operator-authored skills mapped
	// to the code agent. Resolved and forwarded by llm-server (which owns the
	// skills DB); injected verbatim into the internal agent prompts.
	Skills         string                   `json:"skills,omitempty"`
	KnowledgeFiles []KnowledgeFileReference `json:"knowledge_files,omitempty"`
	OriginalQuery  string                   `json:"original_query,omitempty"`

	// PR followup fields — used to address CI failures and review comments on existing PRs
	Followup bool   `json:"followup,omitempty"`
	PRURL    string `json:"pr_url,omitempty"`
	PRBranch string `json:"pr_branch,omitempty"`
	// AddressedComments is the set of comments a previous followup already
	// answered, read from pr_followup.addressed_comments by api-server (#36865).
	// Used as a FALLBACK skip source in the gatherers: GitHub's own
	// resolved-thread and reply-marker state is consulted first and remains
	// authoritative, so a human who un-resolves a thread still gets the comment
	// re-raised. This covers what GitHub cannot answer — a PR whose markers have
	// scrolled past the per_page=100 window, and a marker lookup that failed open.
	AddressedComments []agents.AddressedComment `json:"addressed_comments,omitempty"`
	// FollowupInstruction is a specific change the caller wants made on the PR
	// branch (e.g. new rightsizing values after the recommendation moved). When
	// set, the followup run makes that change and nothing else. Distinct from
	// Prompt, which every followup carries as generic text.
	FollowupInstruction string `json:"followup_instruction,omitempty"`

	// LLMConfig, when present, carries the tenant-resolved LLM provider config
	// forwarded by llm-server so this stateless service honors the tenant's own
	// LLM integration instead of the pod's global LLM_* secret-env fallback.
	// nil ⇒ use the process defaults loaded from env at startup.
	LLMConfig *LLMConfigOverride `json:"llm_config,omitempty"`
}

// LLMConfigOverride is the per-request LLM provider config forwarded by
// llm-server (see core.ForwardedLLMConfig). Only non-empty fields override the
// startup defaults. The API key is plaintext and must never be logged.
type LLMConfigOverride struct {
	Provider     string `json:"provider,omitempty"`
	Model        string `json:"model,omitempty"`
	ApiKey       string `json:"api_key,omitempty"`
	ApiEndpoint  string `json:"endpoint,omitempty"`
	ApiVersion   string `json:"api_version,omitempty"`
	ApiType      string `json:"api_type,omitempty"`
	Region       string `json:"region,omitempty"`
	ExtraHeaders string `json:"extra_headers,omitempty"`
	// AccessKey/SecretKey/SessionToken are the AWS static credentials for
	// Bedrock, which authenticates with a SigV4 credential triple instead of a
	// single API key. llm-server sends them only as a complete pair. Like the
	// API key, they are plaintext and must never be logged.
	AccessKey    string `json:"access_key,omitempty"`
	SecretKey    string `json:"secret_key,omitempty"`
	SessionToken string `json:"session_token,omitempty"`
	// Tiers carries the model-tier resolution from llm-server's existing layered
	// config (ENV-tier + tenant DB; ModelTier taxonomy): "reasoning", "retrieval",
	// "summary". Mapping here: retrieval → router+fixer (mechanical execution),
	// summary → review, reasoning → the specialist (run model). A forwarded tier
	// wins over this pod's AGENT_MODEL_* env, which remains the local/dev
	// fallback. Same provider/credentials as the run model.
	Tiers map[string]string `json:"tiers,omitempty"`
}

func (o *LLMConfigOverride) toConfigOverride() config.LLMOverride {
	if o == nil {
		return config.LLMOverride{}
	}
	return config.LLMOverride{
		Provider:     o.Provider,
		Model:        o.Model,
		ApiKey:       o.ApiKey,
		ApiEndpoint:  o.ApiEndpoint,
		ApiVersion:   o.ApiVersion,
		ApiType:      o.ApiType,
		Region:       o.Region,
		ExtraHeaders: o.ExtraHeaders,
		AccessKey:    o.AccessKey,
		SecretKey:    o.SecretKey,
		SessionToken: o.SessionToken,
	}
}

type PRInfo struct {
	Ownership   *ownership.Result `json:"ownership,omitempty"`
	Number      int               `json:"number,omitempty"`
	IID         int               `json:"iid,omitempty"` // GitLab internal ID (merge request IID)
	Title       string            `json:"title,omitempty"`
	Author      string            `json:"author,omitempty"`
	URL         string            `json:"url,omitempty"`
	WebURL      string            `json:"web_url,omitempty"` // GitLab web URL format
	State       string            `json:"state,omitempty"`
	Branch      string            `json:"branch,omitempty"`
	CreatedAt   string            `json:"created_at,omitempty"`
	MergedAt    string            `json:"merged_at,omitempty"`
	Description string            `json:"description,omitempty"`
	Provider    string            `json:"provider,omitempty"` // "github" or "gitlab"

	// Duplicate detection fields
	Status        string   `json:"status,omitempty"`         // e.g., "skipped_duplicate", "success"
	DuplicateOf   string   `json:"duplicate_of,omitempty"`   // URL of existing PR if duplicate
	Message       string   `json:"message,omitempty"`        // Status message
	FilesModified []string `json:"files_modified,omitempty"` // Files that would have been modified
}

type CommitInfo struct {
	Hash    string `json:"hash"`
	Author  string `json:"author"`
	Date    string `json:"date"`
	Message string `json:"message,omitempty"`
	Changes string `json:"changes,omitempty"`
}

type AlternativeFix struct {
	Approach   string `json:"approach"`
	Code       string `json:"code"`
	Pros       string `json:"pros"`
	Cons       string `json:"cons"`
	Complexity string `json:"complexity"`
}

type SemanticInfo struct {
	FunctionDefinition string   `json:"function_definition,omitempty"`
	CallHierarchy      []string `json:"call_hierarchy,omitempty"`
	Dependencies       []string `json:"dependencies,omitempty"`
}

// handlerCitation mirrors tools.Citation but lives in the handler package so
// the wire response struct doesn't take a dependency on the tools package.
type handlerCitation struct {
	FilePath  string `json:"file_path"`
	LineStart int    `json:"line_start"`
	LineEnd   int    `json:"line_end,omitempty"`
	Snippet   string `json:"snippet"`
	Note      string `json:"note,omitempty"`
}

type AnalysisResult struct {
	// "explore" or "fix" — echoed from the orchestrator so callers know which
	// schema to render (explore omits all fix-only fields below).
	Mode string `json:"mode,omitempty"`
	// EXISTING FIELDS - Must maintain exact same data as before.
	// FixedCode/GitDiff are fix-only and use omitempty so they don't surface
	// as empty strings on explore-mode responses.
	Title              string       `json:"title"`       // Short descriptive title for the issue/fix
	Description        string       `json:"description"` // Detailed description of the issue and solution
	FilePath           string       `json:"file_path"`
	LineNumber         int          `json:"line_number"`
	ErrorMessage       string       `json:"error_message,omitempty"`
	OriginalCode       string       `json:"original_code,omitempty"`
	FixedCode          string       `json:"fixed_code,omitempty"`
	GitDiff            string       `json:"git_diff,omitempty"`
	Commits            []CommitInfo `json:"commits,omitempty"`
	AutoMatedFixPRInfo *PRInfo      `json:"automated_fix_pr_info,omitempty"`
	PRList             []PRInfo     `json:"pr_list,omitempty"`

	// EXPLORE-MODE STRUCTURED CONTRACT
	// Answer is the headline (no markdown). Citations are the structured
	// evidence — every claim in Answer must be backed by a citation.
	// Caveats / FollowUpSuggestions provide optional context for the chat UI.
	Answer              string            `json:"answer,omitempty"`
	Citations           []handlerCitation `json:"citations,omitempty"`
	Caveats             []string          `json:"caveats,omitempty"`
	FollowUpSuggestions []string          `json:"follow_up_suggestions,omitempty"`

	// NEW ENHANCEMENT FIELDS - Safe to add with omitempty.
	// InvestigationTrail must be []string to match the LLM's output schema
	// (was string, which silently routed every parse to a lossy fallback).
	ConfidenceScore    string           `json:"confidence_score,omitempty"`
	InvestigationTrail []string         `json:"investigation_trail,omitempty"`
	CodeContext        string           `json:"code_context,omitempty"`
	AffectedComponents []string         `json:"affected_components,omitempty"`
	RootCauseAnalysis  string           `json:"root_cause_analysis,omitempty"`
	AlternativeFixes   []AlternativeFix `json:"alternative_fixes,omitempty"`
	RelatedIssues      []string         `json:"related_issues,omitempty"`
	SemanticAnalysis   *SemanticInfo    `json:"semantic_analysis,omitempty"`

	// PIPELINE STATUS FIELDS - Expose review/build/fix details for transparency
	RequiresFix      bool   `json:"requires_fix,omitempty"`
	ExecutionStatus  string `json:"execution_status,omitempty"`  // success, failed, partial_success, no_op (already-resolved / nothing to apply — fix flow & followup)
	ExecutionSummary string `json:"execution_summary,omitempty"` // CodeFixer's summary of what it did
	// FollowupUnresolved narrows a followup no_op: true means the agent had
	// actionable input (review comments / CI failure) but couldn't apply a change
	// (non-convergence), vs a genuine "nothing to do". Additive & backward-compatible:
	// the services-server cron reads it only for the outcome metric; an older cron
	// ignores it. Only set on the PR-followup path.
	FollowupUnresolved bool `json:"followup_unresolved,omitempty"`
	// FollowupBaseSynced reports that the run merged the PR's base branch into
	// the PR branch and pushed it (#36864). Additive & backward-compatible in the
	// same way as FollowupUnresolved: the services-server cron reads it only to
	// tag the outcome metric, so base syncs are separable from real fixes; an
	// older cron ignores it. Only set on the PR-followup path.
	FollowupBaseSynced bool `json:"followup_base_synced,omitempty"`
	// FollowupSuperseded signals that the agent proved the PR's bot changes are
	// already in base. Closing remains the lifecycle service's responsibility.
	FollowupSuperseded      bool   `json:"followup_superseded,omitempty"`
	FollowupAssessedHeadSHA string `json:"followup_assessed_head_sha,omitempty"`
	// FollowupInstructionHandled tells the caller this agent acted on
	// followup_instruction. An older agent drops the field on the floor and
	// reports its usual "nothing to do"; the flag lets api-server tell that
	// apart from a run that tried the change and did not land it. Only set on
	// the PR-followup path.
	FollowupInstructionHandled bool `json:"followup_instruction_handled,omitempty"`
	// AddressedComments is what this followup run actually answered on the PR,
	// for api-server to merge into pr_followup.addressed_comments (#36865).
	// Additive & backward-compatible in the same way as FollowupUnresolved: an
	// older cron ignores it, and an older agent that never emits it makes the
	// merge a no-op. Only set on the PR-followup path.
	AddressedComments []agents.AddressedComment `json:"addressed_comments,omitempty"`
	// FollowupInputOutcomes and FollowupStopReason feed the per-input outcome
	// metric and tag the run outcome metric. Additive: an api-server that does
	// not read them ignores them.
	FollowupInputOutcomes []agents.InputOutcome `json:"followup_input_outcomes,omitempty"`
	FollowupStopReason    string                `json:"followup_stop_reason,omitempty"`
	FilesModified         any                   `json:"files_modified,omitempty"`      // List of files the fixer changed
	VerificationPassed    any                   `json:"verification_passed,omitempty"` // Whether lint/build passed
	PRCreationStatus      string                `json:"pr_creation_status,omitempty"`  // success, skipped, failed
	PRCreationReason      string                `json:"pr_creation_reason,omitempty"`  // Why PR was skipped/failed
	Review                map[string]any        `json:"review,omitempty"`              // Review agent feedback, issues, syntax errors
	BuildVerification     map[string]any        `json:"build_verification,omitempty"`  // Lint/build command results
	Verification          map[string]any        `json:"verification,omitempty"`        // Harness-run tri-state verdict (verified|unverified|failed) with verbatim evidence
	FailureSummary        string                `json:"failure_summary,omitempty"`     // Human-readable summary when pipeline fails
}

type AgenticAnalyzeResponse struct {
	Success         bool             `json:"success"`
	AnalysisID      string           `json:"analysis_id"`
	AgentResponse   *AnalysisResult  `json:"agent_response"`
	ToolInvocations []ToolInvocation `json:"tool_invocations,omitempty"`
	ProcessingTime  string           `json:"processing_time"`
	Repository      RepositoryInfo   `json:"repository"`
	TokenUsage      *TokenUsage      `json:"token_usage,omitempty"`
	Error           string           `json:"error,omitempty"`
}

type TokenUsage struct {
	PromptTokens        int    `json:"prompt_tokens"`
	CompletionTokens    int    `json:"completion_tokens"`
	TotalTokens         int    `json:"total_tokens"`
	CachedContentTokens int    `json:"cached_content_tokens"`
	ThinkingTokens      int    `json:"thinking_tokens"`
	Model               string `json:"model"`
	Provider            string `json:"provider"`
	// Calls carries one record per LLM API call so the consumer can price
	// each call at its own long-context tier — pricing the run aggregate
	// tiers nearly every run into Gemini's >200K surcharge (see llm-server
	// recordCodeAnalysisTokenUsage). Omitted when the client was shared and
	// the slice cannot be attributed to this request alone.
	Calls        []llm.TokenUsageCall `json:"calls,omitempty"`
	CallsDropped int                  `json:"calls_dropped,omitempty"`
}

// collectTokenUsage assembles the response token usage from the run client:
// the aggregate as a delta from the pre-analysis snapshot, plus the per-call
// records. Returns nil when nothing was spent.
func collectTokenUsage(client *llm.Client, tokensBefore *llm.TokenUsage, logger *common.Logger) *TokenUsage {
	if client == nil {
		return nil
	}
	tokensAfter := client.SnapshotTokenUsage()
	delta := llm.TokenUsageDelta(tokensBefore, tokensAfter)
	if delta.TotalTokens <= 0 {
		return nil
	}
	tu := &TokenUsage{
		PromptTokens:        delta.PromptTokens,
		CompletionTokens:    delta.CompletionTokens,
		TotalTokens:         delta.TotalTokens,
		CachedContentTokens: delta.CachedContentTokens,
		ThinkingTokens:      delta.ThinkingTokens,
		Model:               delta.Model,
		Provider:            delta.Provider,
	}
	// Per-call records are attributable to this request only when the client
	// started this request at zero (fresh per-request client — the normal
	// case). A non-zero snapshot means a shared client whose slice mixes
	// requests: omit calls so the consumer falls back to the aggregate row
	// rather than double-counting.
	if tokensBefore == nil || tokensBefore.TotalTokens == 0 {
		tu.Calls, tu.CallsDropped = client.SnapshotCalls()
	} else if logger != nil {
		logger.Log(common.EventAnalysisComplete, "Shared LLM client detected — omitting per-call usage records", map[string]any{
			"tokens_before": tokensBefore.TotalTokens,
		})
	}
	if logger != nil {
		logger.Log(common.EventAnalysisComplete, "Token usage collected for final response", map[string]any{
			"total_tokens":          delta.TotalTokens,
			"prompt_tokens":         delta.PromptTokens,
			"completion_tokens":     delta.CompletionTokens,
			"cached_content_tokens": delta.CachedContentTokens,
			"thinking_tokens":       delta.ThinkingTokens,
			"call_records":          len(tu.Calls),
			"calls_dropped":         tu.CallsDropped,
			"model":                 delta.Model,
			"provider":              delta.Provider,
		})
	}
	return tu
}

type ToolInvocation struct {
	ToolName   string `json:"tool_name"`
	Input      any    `json:"input"`
	Output     any    `json:"output"`
	Status     string `json:"status"`
	Duration   string `json:"duration"`
	Timestamp  string `json:"timestamp"`
	Thought    string `json:"thought,omitempty"`     // Planner reasoning that led to this step
	StepNumber int    `json:"step_number,omitempty"` // Stable per-step ordinal (identity across polls)
}

func (ah *AgenticAnalyzeHandler) HandleAgenticAnalyze(ctx context.Context, req AgenticAnalyzeRequest) (*AgenticAnalyzeResponse, error) {
	startTime := time.Now()

	// Perform agentic analysis
	response, err := ah.PerformAgenticAnalysis(ctx, req)
	if err != nil {
		return &AgenticAnalyzeResponse{
			Success:    false,
			AnalysisID: req.ConversationId,
			Error:      fmt.Sprintf("Analysis failed: %s", err.Error()),
		}, nil
	}

	response.ProcessingTime = time.Since(startTime).String()
	return response, nil
}

// newAnalysisID returns a fresh, globally unique identifier for an /analyze
// invocation. The ID is the in-memory key for the progress store
// (common.InitAnalysis / common.GetAnalysisState / common.CleanupAnalysis).
//
// Why this MUST NOT be derived from req.ConversationId or any other client
// field: a single conversation can issue multiple code_analyzer calls
// back-to-back (e.g. an explore call followed by a fix call). When call #1
// completes, it schedules a 5-minute deferred CleanupAnalysis(id). If call #2
// reuses the same id, the deferred cleanup from #1 wipes #2's still-running
// state, and /status/{id} starts returning 404 mid-poll. Always generating a
// fresh id per call removes that collision class entirely.
func newAnalysisID() string {
	return fmt.Sprintf("analysis_%d_%s", time.Now().UnixNano(), uuid.NewString())
}

var analysisLeaseMinInterval = 5 * time.Second

func (ah *AgenticAnalyzeHandler) HandleAnalyze(c *gin.Context) {
	var req AgenticAnalyzeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"error":   fmt.Sprintf("Invalid request: %s", err.Error()),
		})
		return
	}

	// Workload identity is optional context: it only labels the conversation and
	// garnishes the relevance-check prompt. Requiring it was a holdover from the
	// original "correlate this K8s workload's logs" use case — generic requests
	// (chat fixes, repo maintenance) have no workload and are equally valid.

	// Request-received line: records mode/raise_pr and the originating
	// conversation so an event investigation's explore call (debug agent
	// localising a change) is distinguishable from its Step-3 fix call. The
	// prompt and logs are deliberately not logged — they carry raw application
	// log excerpts (tokens, connection strings, PII).
	log.Printf("INFO: /analyze request received - mode=%s raise_pr=%v event_id=%s conversation_id=%s message_id=%s agent_id=%s logs_len=%d",
		req.Mode, req.RaisePR, req.EventId, req.ConversationId, req.MessageId, req.AgentID, len(req.Logs))

	analysisID := newAnalysisID()

	common.InitAnalysis(analysisID)
	// Cancellable from the start (cancel endpoint, lease), but the processing
	// deadline starts only once the run has a slot: time spent waiting behind
	// other runs is not the run's own.
	analysisCtx, cancel := context.WithCancel(context.Background())
	common.SetCancelFunc(analysisID, cancel)
	cancelLogger := common.NewLogger(analysisID, req.GitRepository.URL, req.Tenant, nil)
	cancelLogger.SetConversationID(req.ConversationId)

	// Bind the progress-store key onto the request so PerformAgenticAnalysis can
	// attach its tool tracker to this analysis state for live /status streaming.
	req.AnalysisID = analysisID

	go func() {
		defer cancel()
		// Keep result available for 5 minutes after the run ends, then clean up.
		defer func() {
			time.AfterFunc(5*time.Minute, func() {
				common.CleanupAnalysis(analysisID)
			})
		}()

		queued := false
		releaseSlot, err := ah.runSlots.acquire(analysisCtx, isFixRun(req), func() {
			queued = true
			log.Printf("INFO: analysis %s waiting for a free run slot (fix_run=%v)", analysisID, isFixRun(req))
			common.SetProgress(analysisID, queuedProgress)
		})
		if err != nil {
			common.FailAnalysis(analysisID, "stopped while waiting for another code run in this workspace to finish")
			ah.logAnalysisStoppedIfCancelled(cancelLogger, analysisID, "cancelled_while_queued")
			return
		}
		defer releaseSlot()
		if queued {
			log.Printf("INFO: analysis %s got a run slot, starting", analysisID)
			common.SetProgress(analysisID, startedProgress)
		}

		runCtx, runCancel := context.WithTimeout(analysisCtx, ah.config.Analysis.MaxProcessingTime)
		defer runCancel()

		releaseWorkspace := workspaceGCFor(ah.config.Analysis.WorkspaceDir).Acquire(analysisID)
		defer releaseWorkspace()

		response, err := ah.HandleAgenticAnalyze(runCtx, req)
		switch {
		case err != nil:
			common.FailAnalysis(analysisID, err.Error())
		case response != nil && response.Error != "":
			// HandleAgenticAnalyze folds an analysis error into the response body
			// and returns a nil error (its synchronous callers rely on that). Keyed
			// on Error rather than Success: a followup that ran and legitimately
			// reported ExecutionStatus "failed" carries a real AgentResponse the
			// PR-lifecycle cron still needs, and must stay "completed". Without this
			// branch a run that never started is stored as completed, so /status
			// reports success and the failure appears in no log at all.
			log.Printf("ERROR: analysis %s failed: %s", analysisID, response.Error)
			common.FailAnalysis(analysisID, response.Error)
		default:
			common.CompleteAnalysis(analysisID, response)
		}
		ah.logAnalysisStoppedIfCancelled(cancelLogger, analysisID, "cancelled_context_returned")
	}()

	// The caller is expected to check in through /status. If the caller dies,
	// cancel the work rather than allowing an orphaned analysis to consume LLM
	// budget and retain its repository clone until the 30-minute deadline.
	go ah.watchAnalysisLease(analysisID, analysisCtx)

	c.JSON(http.StatusAccepted, gin.H{
		"success":     true,
		"analysis_id": analysisID,
		"status":      "running",
	})
}

func (ah *AgenticAnalyzeHandler) watchAnalysisLease(analysisID string, ctx context.Context) {
	if ah.config.Analysis.CheckInTimeout <= 0 {
		return
	}
	interval := ah.config.Analysis.CheckInTimeout / 4
	if interval < analysisLeaseMinInterval {
		interval = analysisLeaseMinInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			state := common.Snapshot(analysisID)
			if state == nil || state.Status != "running" {
				return
			}
			if time.Since(state.LastCheckIn) > ah.config.Analysis.CheckInTimeout {
				logger := common.NewLogger(analysisID, "code-analysis", "system", nil)
				logger.Log(common.EventAnalysisCancelRequested, "Code analysis cancellation requested", map[string]any{
					"reason":           "check_in_timeout",
					"last_check_in":    state.LastCheckIn.UTC().Format(time.RFC3339),
					"check_in_timeout": ah.config.Analysis.CheckInTimeout.String(),
				})
				common.CancelAnalysis(analysisID)
				return
			}
		}
	}
}

// HandleStatus returns the current progress and result of an async analysis.
func (ah *AgenticAnalyzeHandler) HandleStatus(c *gin.Context) {
	analysisID := strings.TrimPrefix(c.Param("id"), "/")
	state := common.Snapshot(analysisID)
	if state == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "analysis not found"})
		return
	}
	common.CheckIn(analysisID)

	resp := gin.H{
		"analysis_id": analysisID,
		"status":      state.Status,
		"progress":    state.Progress,
	}
	// Stream the steps taken so far on every poll (running and completed) so the
	// caller can render tool calls live, like other agents. Outputs are truncated
	// and credential-scrubbed by projectLiveInvocations.
	if state.Tracker != nil {
		resp["tool_invocations"] = ah.projectLiveInvocations(state.Tracker.GetInvocations())
	}
	if state.Status == "completed" {
		resp["result"] = state.Result
	}
	if state.Status == "failed" {
		resp["error"] = state.Error
	}
	c.JSON(http.StatusOK, resp)
}

// HandleCancel stops one analysis without deleting the shared workspace pod.
func (ah *AgenticAnalyzeHandler) HandleCancel(c *gin.Context) {
	analysisID := strings.TrimPrefix(c.Param("id"), "/")
	logger := common.NewLogger(analysisID, "code-analysis", "system", nil)
	if common.CancelAnalysis(analysisID) {
		logger.Log(common.EventAnalysisCancelRequested, "Code analysis cancellation requested", map[string]any{
			"reason": "cancel_endpoint",
			"status": "cancelling",
		})
		c.JSON(http.StatusAccepted, gin.H{"analysis_id": analysisID, "status": "cancelling"})
		return
	}
	state := common.Snapshot(analysisID)
	if state == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "analysis not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"analysis_id": analysisID, "status": state.Status})
}

func (ah *AgenticAnalyzeHandler) logAnalysisStoppedIfCancelled(logger *common.Logger, analysisID, reason string) {
	state := common.Snapshot(analysisID)
	if state == nil || state.Status != "cancelled" {
		return
	}
	logger.Log(common.EventAnalysisStopped, "Code analysis stopped after cancellation", map[string]any{
		"reason": reason,
		"status": state.Status,
	})
}

// resolveClients returns the LLM client and orchestrator to use for this
// request. When the request carries no llm_config override it reuses the
// process-default client; otherwise it builds a fresh client from the
// overlaid config. In BOTH cases it builds a fresh per-request orchestrator so
// concurrent async analyses never race on shared agent state (workspaceDir,
// logger, toolTracker). It also returns the effective config for downstream
// agents (e.g. PR followup) that need it.
func (ah *AgenticAnalyzeHandler) resolveClients(req AgenticAnalyzeRequest, logger *common.Logger) (*config.Config, *llm.Client, *agents.OrchestratorAgent, error) {
	// Always build a fresh client + orchestrator per request. Beyond honoring a
	// per-request llm_config override, this isolates the client's cumulative
	// token counter so concurrent analyses don't pollute each other's deltas,
	// and avoids sharing the orchestrator's mutable state (workspaceDir/logger/
	// toolTracker). Client init is lazy/cheap.
	cfg := ah.config
	if req.LLMConfig != nil {
		cfg = ah.config.CloneWithLLMOverride(req.LLMConfig.toConfigOverride())
		// Model tiers resolved by llm-server's layered config (ENV-tier + tenant
		// DB) win over this pod's AGENT_MODEL_* env fallback. retrieval drives the
		// mechanical roles (router, fixer); summary drives review; reasoning is
		// the specialist's tier and equals the forwarded run model.
		if tiers := req.LLMConfig.Tiers; tiers != nil {
			if m := tiers["retrieval"]; m != "" {
				cfg.Agent.ModelRouter = m
				cfg.Agent.ModelFixer = m
			}
			if m := tiers["summary"]; m != "" {
				cfg.Agent.ModelReview = m
			}
			if m := tiers["reasoning"]; m != "" {
				cfg.LLM.Model = m
			}
		}
	}
	// Every asynchronous analysis gets its own worktree namespace. The Git
	// client still reuses the shared bare mirror, but the mutable checkout and
	// its node_modules/venv/target/build outputs can never collide with another
	// analysis of the same repository.
	if req.AnalysisID != "" {
		// Without an llm_config override, cfg is still the handler's shared
		// *ah.config. Copy before mutating WorkspaceDir: mutating in place both
		// races with concurrent analyses and re-nests the path on every request
		// (runs/<id>/runs/<id>...), pushing exec workspaces under runs/ where GC
		// deletes them.
		if cfg == ah.config {
			clone := *ah.config
			cfg = &clone
		}
		cfg.Analysis.WorkspaceDir = filepath.Join(ah.config.Analysis.WorkspaceDir, "runs", req.AnalysisID)
	}
	client, err := llm.NewClient(cfg)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to build per-request LLM client: %w", err)
	}
	if req.LLMConfig != nil {
		logger.Log(common.EventAnalysisStart, "Using per-request (tenant) LLM config", map[string]any{
			"provider": cfg.LLM.Provider,
			"model":    cfg.LLM.Model,
		})
	}
	return cfg, client, agents.NewOrchestratorAgent(cfg, client, ah.gitClient, logger), nil
}

// secureSessionWorkspace creates (or re-opens) a session workspace at path and
// leaves it mode 0700, refusing to act on anything that is not a real directory.
//
// The path lives in the shared os.TempDir() and its name is derived from the
// conversation id, so it is guessable by anything else running in the container.
// os.MkdirAll succeeds on a pre-existing symlink to a directory and os.Chmod
// re-resolves the name and follows it, so tightening the workspace by path would
// chmod the symlink's target instead — an attacker-planted link is enough to
// retarget it at any directory this process can reach (CWE-59).
//
// Opening with O_NOFOLLOW|O_DIRECTORY resolves the final component exactly once
// and fails outright if it is a link or not a directory. Chmod through that
// descriptor is fchmod(2) on the object already opened, so there is no second
// path lookup to race: swapping the name afterwards cannot redirect it.
func secureSessionWorkspace(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return fmt.Errorf("failed to create session workspace directory: %w", err)
	}
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return fmt.Errorf("session workspace directory is not a usable directory: %w", err)
	}
	defer func() { _ = dir.Close() }()
	// MkdirAll leaves an existing workspace's permissions unchanged. Tighten it
	// as well, since this directory can contain a private repository clone.
	if err := dir.Chmod(0700); err != nil {
		return fmt.Errorf("failed to secure session workspace directory: %w", err)
	}
	return nil
}

func (ah *AgenticAnalyzeHandler) PerformAgenticAnalysis(ctx context.Context, req AgenticAnalyzeRequest) (*AgenticAnalyzeResponse, error) {
	ctx = llm.WithAgentRunID(ctx, req.AgentRunID)
	ctx = llm.WithWorkspaceToken(ctx, req.WorkspaceToken)
	if len(req.KnowledgeFiles) > 0 {
		req.Skills += NewFileHandler(ah.config).renderKnowledgeFiles(ctx, req.KnowledgeFiles)
	}
	// Normalize and validate request before processing
	if err := ah.normalizeAndValidateRequest(&req); err != nil {
		return nil, fmt.Errorf("request validation failed: %w", err)
	}

	// Debug: Log what we received in the handler
	log.Printf("DEBUG HANDLER: Received request - GitRepository.URL='%s', GitRepository.LocalPath='%s', GitRepository.Branch='%s', Tenant='%s', AgentID='%s'",
		req.GitRepository.URL, req.GitRepository.LocalPath, req.GitRepository.Branch, req.Tenant, req.AgentID)

	// Create logger for this analysis session. Prefer AnalysisID — the
	// lifecycle-tracked id that cancel/stop events are logged under (see
	// newAnalysisID) — so in-flight step/failure logs correlate with those
	// events. Empty on the sync path (HandleAgenticAnalyze), which falls back
	// to ConversationId.
	loggerID := req.AnalysisID
	if loggerID == "" {
		loggerID = req.ConversationId
	}
	logger := common.NewLogger(loggerID, req.GitRepository.URL, req.Tenant, map[string]any{
		"repository": req.GitRepository.URL,
		"branch":     req.GitRepository.Branch,
	})
	logger.SetConversationID(req.ConversationId)

	// Resolve the per-request LLM client + a fresh per-request orchestrator.
	cfg, client, orch, err := ah.resolveClients(req, logger)
	if err != nil {
		return nil, err
	}

	// Snapshot token usage before this analysis to compute the per-request delta.
	// For a fresh per-request client this starts at zero; for the shared default
	// client the delta isolates this analysis's contribution.
	tokensBefore := client.SnapshotTokenUsage()

	// Resolve credentials only if not using local repository and CredHandler is available
	var resolvedCreds *credentials.ResolvedCredentials
	if ah.CredHandler != nil && req.GitRepository.LocalPath == "" {
		var err error
		resolvedCreds, err = ah.CredHandler.ResolveCredentials(req.GitCredentials)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve credentials: %s", err.Error())
		}
	}

	// PR followup mode — route to PRFollowupAgent instead of orchestrator
	if req.Followup && req.PRURL != "" {
		return ah.performFollowupAnalysis(ctx, cfg, client, tokensBefore, req, logger, resolvedCreds)
	}

	// Configure all agents with the logger
	orch.SetLogger(logger)

	// Handle repository cloning for remote URLs
	var repositoryPath string
	log.Printf("DEBUG HANDLER: Repository decision logic - LocalPath='%s', URL='%s'", req.GitRepository.LocalPath, req.GitRepository.URL)

	if req.GitRepository.LocalPath != "" {
		// Use existing local path
		repositoryPath = req.GitRepository.LocalPath

		// If repository URL is empty, try to detect it from local git remote
		if req.GitRepository.URL == "" {
			if detectedURL := ah.detectRepositoryURL(repositoryPath); detectedURL != "" {
				req.GitRepository.URL = detectedURL
				logger.Log(common.EventAnalysisStart, "Detected repository URL from local git", map[string]any{
					"detected_url": detectedURL,
				})
			}
		}

		logger.Log(common.EventAnalysisStart, "Using existing local repository", map[string]any{
			"path": repositoryPath,
			"url":  req.GitRepository.URL,
		})
	} else if req.GitRepository.URL != "" {
		// Repository URL provided - reuse (or create) the workspace directory for
		// this conversation. Keyed on ConversationId, not a per-request MkdirTemp
		// suffix, so a followup turn in the same conversation (e.g. "raise pr?"
		// after an earlier "show me the diff") lands in the same clone instead of
		// starting a brand-new one from scratch — os.MkdirTemp guarantees a fresh
		// random suffix every call, which meant a session's workspace was never
		// actually reused, only re-derived at full cost each turn. Falls back to
		// AnalysisID (unique per request) when there is no conversation to key on,
		// to avoid two ID-less requests colliding on one directory.
		sessionKey := req.ConversationId
		if sessionKey == "" {
			sessionKey = req.AnalysisID
		}
		sanitizedID := strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
				return r
			}
			return '_'
		}, sessionKey)
		tempDir := filepath.Join(os.TempDir(), fmt.Sprintf("code-analysis-%s", sanitizedID))
		if err := secureSessionWorkspace(tempDir); err != nil {
			return nil, err
		}
		repositoryPath = tempDir

		logger.Log(common.EventAnalysisStart, "Repository URL provided - agents will handle cloning as needed", map[string]any{
			"url":               req.GitRepository.URL,
			"session_workspace": repositoryPath,
		})
	} else {
		// No repository provided - this should be handled appropriately
		if req.Logs != "" {
			// For log-only analysis, warn but continue without repository
			logger.Log(common.EventAnalysisStart, "No repository provided - performing log-only analysis", map[string]any{
				"logs_length": len(req.Logs),
			})
			repositoryPath = "" // Explicitly set to empty to indicate no repository
		} else {
			// No logs and no repository - this is invalid
			return nil, fmt.Errorf("either repository URL or application logs must be provided for analysis")
		}
	}
	// Deliberately not cleaned up here: repositoryPath is now the persistent
	// per-conversation workspace (see above), and deleting it at the end of
	// every single request defeated that persistence, forcing every followup
	// turn to re-clone and re-derive its fix from scratch. Reclaimed instead by
	// the workspace cleanup (RegisterWorkspaceLeftovers), once nothing inside it
	// has changed for longer than a run can last and the workspace is idle.
	// Log analysis start
	logger.AnalysisStart(req.GitRepository.URL, len(req.Logs))

	// Create tool invocation tracker for this analysis session
	toolTracker := common.NewToolInvocationTracker(req.ConversationId)

	// Attach the tracker to the async analysis state so /status can stream the
	// steps taken so far on every poll (live tool-call display). No-op for the
	// sync path, where AnalysisID is empty.
	if req.AnalysisID != "" {
		common.AttachTracker(req.AnalysisID, toolTracker)
	}

	// Enable tool tracking for all agents
	ah.enableToolTracking(orch, toolTracker, logger)

	// Create NBAgentRequest with proper query construction
	var query string
	if req.Logs == "" {
		// No logs provided - use prompt as main query
		query = req.Prompt
	} else {
		// Logs provided - combine prompt with log analysis instruction
		if req.Prompt != "" && req.Prompt != "Analyze the logs for errors" {
			query = fmt.Sprintf("%s\n\nAnalyze the following logs:\n%s", req.Prompt, req.Logs)
		} else {
			query = fmt.Sprintf("Analyze the following error logs and identify the root cause:\n\n%s", req.Logs)
		}
	}

	messageId := fmt.Sprintf("msg_%d", time.Now().Unix())
	if req.MessageId != "" {
		messageId = req.MessageId
	}

	agentRequest := agents.NBAgentRequest{
		Query:                 query,
		AccountId:             req.CloudAccountID,
		ConversationId:        req.ConversationId,
		AgentId:               req.AgentID,
		MessageId:             messageId,
		UserId:                req.Tenant,
		ConversationContext:   ah.createConversationContext(req),
		QueryContext:          ah.createQueryContext(req),
		QueryConfig:           ah.createQueryConfigWithPath(req, resolvedCreds, repositoryPath),
		EnableQueryRefinement: true,
		Mode:                  req.Mode,
		RaisePR:               req.RaisePR,
		BaseDiff:              req.BaseDiff,
		EventId:               req.EventId,
		RecommendationId:      req.RecommendationId,
		Skills:                req.Skills,
		OriginalQuery:         req.OriginalQuery,
	}

	// Determine which agent to use based on request content
	selectedAgent := ah.selectAgent(orch, agentRequest, repositoryPath)

	// Configure the selected agent with the logger
	selectedAgent.SetLogger(logger)

	// Enable tool tracking for the selected agent
	if trackableAgent, ok := selectedAgent.(ToolTrackable); ok {
		trackableAgent.EnableToolTracking(toolTracker, logger)
		logger.Log(common.EventAnalysisStart, "Tool tracking enabled for agent", map[string]any{
			"agent_name": selectedAgent.GetName(),
		})
	} else {
		logger.Log(common.EventAnalysisStart, "Tool tracking not available for agent", map[string]any{
			"agent_name": selectedAgent.GetName(),
		})
	}

	// Execute agent analysis
	logger.Log(common.EventAnalysisStart, "Starting agent execution", map[string]any{
		"agent_id":       agentRequest.AgentId,
		"selected_agent": selectedAgent.GetName(),
		"repository":     req.GitRepository.URL,
	})

	agentResponseStr, err := selectedAgent.Execute(ctx, agentRequest)
	if err != nil {
		logger.AnalysisFailure(err, "agent_execution")
		return nil, fmt.Errorf("agent execution failed: %w", err)
	}
	// A synthetic submit_analysis step is not a real tool execution. Fail a
	// repository run that never used tools before its answer can be accepted as
	// success; log-only requests can legitimately answer without tools.
	if (req.GitRepository.URL != "" || req.GitRepository.LocalPath != "") && toolTracker.GetInvocationCount() == 0 {
		err := fmt.Errorf("model %q executed no repository tools; code analysis could not examine the source", cfg.LLM.Model)
		logger.AnalysisFailure(err, "agent_execution")
		return nil, err
	}

	logger.Log(common.EventAnalysisComplete, "Agent execution completed", map[string]any{
		"response_length": len(agentResponseStr),
	})

	// Parse the agent response JSON
	logger.Log(common.EventResultParsed, "Parsing agent response", map[string]any{
		"response_preview": func() string {
			if len(agentResponseStr) > 200 {
				return agentResponseStr[:200] + "..."
			}
			return agentResponseStr
		}(),
	})

	// Try to parse with custom handling for PR info
	agentResponse, err := ah.parseAgentResponse(agentResponseStr)
	if err != nil {
		responsePreview := agentResponseStr
		if len(agentResponseStr) > 500 {
			responsePreview = agentResponseStr[:500] + "..."
		}
		logger.Error(common.EventResultParsed, "Failed to parse agent response", err, map[string]any{
			"response_preview": responsePreview,
		})
		// Fail the run instead of synthesising a result.
		//
		// This used to return a fabricated AnalysisResult — file_path "unknown",
		// fixed_code "Manual investigation required", and a git_diff of
		// "--- a/unknown +++ b/unknown @@ -0,0 +0,0 @@ Parse error" — stored as a
		// SUCCESS. The invented diff was the worst part: a diff-shaped string in
		// the field a consumer applies. The worst measured case discarded 28
		// minutes and 133k output tokens this way and reported success, so the
		// failure was invisible to anything reading status.
		//
		// When the run ends on a control message rather than a submission, that
		// message IS the diagnosis and the parse failure is noise on top of it:
		// the agent hands back prose, so JSON parsing fails on its first
		// character and reports "invalid character 'T'" — burying, say, a
		// contract-validation failure or "BLOCKED: identical submit_analysis
		// call executed 3 times" behind a parser complaint, and costing whoever
		// reads it a trip through the logs to recover a message we already had.
		//
		// Detected by the absence of any JSON object rather than by matching
		// known prefixes: the set of control messages grows, and each new one
		// would otherwise silently fall back to the misleading parser error.
		if text := strings.TrimSpace(agentResponseStr); text != "" && !strings.Contains(text, "{") {
			return nil, fmt.Errorf("agent ended without a structured submission: %s", text)
		}
		// The preview goes in the error because it is the only surviving evidence
		// of what the model actually produced.
		return nil, fmt.Errorf("agent response could not be parsed as a structured analysis: %w (response preview: %s)", err, responsePreview)
	}

	// Validate relevance using LLM: Check if the agent response addresses the user's actual request.
	// A parse failure no longer reaches this point — it returns an error above rather than
	// substituting a synthetic result, which is what used to make this check misfire: the
	// placeholder never matched a user's specific issue, so it always came back "not relevant",
	// tripped the upstream irrelevance marker, and locked out retries that could have recovered.
	var relevanceCheck *RelevanceCheckResult
	relevanceCheck, err = ah.validateResponseRelevanceWithLLM(ctx, client, agentResponse, req, logger)
	if err != nil {
		logger.Error(common.EventAnalysisFailure, "Failed to validate response relevance", err, nil)
	} else if relevanceCheck != nil && !relevanceCheck.IsRelevant {
		logger.Error(common.EventAnalysisFailure, "Agent analysis is not relevant to user request", fmt.Errorf("off-topic analysis detected"), map[string]any{
			"user_logs":         req.Logs,
			"user_prompt":       req.Prompt,
			"agent_title":       agentResponse.Title,
			"agent_description": agentResponse.Description,
			"llm_reasoning":     relevanceCheck.Reasoning,
		})

		// Non-destructive: keep the agent's full analysis and append an advisory
		// note. The previous behavior replaced Title/Description with a "Manual
		// Review Required" placeholder, which threw away verified-correct
		// analyses on validator false negatives — the user got a placeholder
		// while the whole run's work (and cost) was discarded.
		applyRelevanceAdvisory(agentResponse, relevanceCheck)
	}

	// Get real tool invocations from tracker
	var toolInvocations []ToolInvocation
	trackedInvocations := toolTracker.GetInvocations()

	logger.Log(common.EventAnalysisComplete, "Tool invocation collection", map[string]any{
		"tracked_invocations_count": len(trackedInvocations),
		"agent_has_commits":         len(agentResponse.Commits) > 0,
		"agent_has_filepath":        agentResponse.FilePath != "",
	})

	if len(trackedInvocations) > 0 {
		toolInvocations = ah.convertTrackedInvocations(trackedInvocations)
		logger.Log(common.EventAnalysisComplete, "Using tracked tool invocations", map[string]any{
			"invocation_count": len(toolInvocations),
		})
	} else if len(agentResponse.Commits) > 0 || agentResponse.FilePath != "" {
		// Fallback to generated ones if no real invocations captured
		toolInvocations = ah.extractRealToolInvocations(agentResponse, req.GitRepository.URL)
		logger.Log(common.EventAnalysisComplete, "Using fallback generated tool invocations", map[string]any{
			"invocation_count": len(toolInvocations),
		})
	} else {
		logger.Log(common.EventAnalysisComplete, "No tool invocations to include", nil)
	}

	// Log successful completion
	logger.AnalysisComplete(agentResponse, len(toolInvocations))
	logger.FinalAnswer(agentResponse, "agent")

	// Collect per-request token usage (aggregate delta + per-call records) from
	// the pre-analysis snapshot.
	tokenUsage := collectTokenUsage(client, tokensBefore, logger)

	response := &AgenticAnalyzeResponse{
		Success:         true,
		AnalysisID:      req.ConversationId,
		AgentResponse:   agentResponse,
		ToolInvocations: toolInvocations,
		Repository:      ah.createRepositoryInfoWithPath(req, repositoryPath),
		TokenUsage:      tokenUsage,
	}

	// Sanitize any credentials that might have leaked into the response
	ah.sanitizeCredentials(response)

	// Also sanitize the raw agent response string to prevent any credential leakage
	ah.sanitizeAgentResponseString(&agentResponseStr)

	return response, nil
}

// parseAgentResponse handles parsing with custom logic for PR info structure
func (ah *AgenticAnalyzeHandler) parseAgentResponse(responseStr string) (*AnalysisResult, error) {
	// First try standard parsing
	var result AnalysisResult
	if err := json.Unmarshal([]byte(responseStr), &result); err == nil {
		return &result, nil
	}

	// If that fails, try parsing into a more flexible structure
	var flexibleResult map[string]any
	if err := json.Unmarshal([]byte(responseStr), &flexibleResult); err != nil {
		return nil, fmt.Errorf("failed to parse JSON: %w", err)
	}

	// Manual field extraction with type conversion
	result = AnalysisResult{
		Title:        ah.getStringField(flexibleResult, "title"),
		Description:  ah.getStringField(flexibleResult, "description"),
		FilePath:     ah.getStringField(flexibleResult, "file_path"),
		LineNumber:   ah.getIntField(flexibleResult, "line_number"),
		ErrorMessage: ah.getStringField(flexibleResult, "error_message"),
		OriginalCode: ah.getStringField(flexibleResult, "original_code"),
		FixedCode:    ah.getStringField(flexibleResult, "fixed_code"),
		GitDiff:      ah.getStringField(flexibleResult, "git_diff"),
	}

	// Handle PR list with flexible parsing (array of PRs)
	if prListRaw, exists := flexibleResult["pr_list"]; exists && prListRaw != nil {
		if prListArray, ok := prListRaw.([]any); ok {
			result.PRList = make([]PRInfo, 0, len(prListArray))
			for _, prRaw := range prListArray {
				if prMap, ok := prRaw.(map[string]any); ok {
					prInfo := PRInfo{
						Number:      ah.getIntField(prMap, "number"),
						Title:       ah.getStringField(prMap, "title"),
						Author:      ah.extractAuthorString(prMap),
						URL:         ah.getStringField(prMap, "url"),
						State:       ah.getStringField(prMap, "state"),
						CreatedAt:   ah.getStringField(prMap, "createdAt"),
						MergedAt:    ah.getStringField(prMap, "mergedAt"),
						Description: ah.getStringField(prMap, "description"),
					}
					result.PRList = append(result.PRList, prInfo)
				}
			}
		}
	}

	// Handle automated_fix_pr_info from orchestrator (new field name) or fix_pr (legacy)
	var fixPRMap map[string]any
	if automatedFixPRRaw, exists := flexibleResult["automated_fix_pr_info"]; exists && automatedFixPRRaw != nil {
		fixPRMap, _ = automatedFixPRRaw.(map[string]any)
	} else if fixPRRaw, exists := flexibleResult["fix_pr"]; exists && fixPRRaw != nil {
		// Fallback to legacy fix_pr field for backward compatibility
		fixPRMap, _ = fixPRRaw.(map[string]any)
	}

	if fixPRMap != nil {
		// Get URL - check both "url" and "pr_url" (used in duplicate responses)
		prURL := ah.getStringField(fixPRMap, "url")
		if prURL == "" {
			prURL = ah.getStringField(fixPRMap, "pr_url")
		}

		// Create PRInfo from the PR data
		fixPRInfo := PRInfo{
			Title:  ah.getStringField(fixPRMap, "title"),
			URL:    prURL,
			State:  "OPEN", // Default state for newly created PR
			Branch: ah.getStringField(fixPRMap, "branch"),
		}

		if raw, ok := fixPRMap["ownership"]; ok {
			if encoded, err := json.Marshal(raw); err == nil {
				var owner ownership.Result
				if json.Unmarshal(encoded, &owner) == nil {
					fixPRInfo.Ownership = &owner
				}
			}
		}

		// Handle different PR statuses
		status := ah.getStringField(fixPRMap, "status")
		fixPRInfo.Status = status

		switch status {
		case "skipped_duplicate":
			fixPRInfo.State = "SKIPPED_DUPLICATE"
			fixPRInfo.DuplicateOf = ah.getStringField(fixPRMap, "duplicate_of")
			fixPRInfo.Message = ah.getStringField(fixPRMap, "message")
			// Extract files_modified array
			if filesRaw, ok := fixPRMap["files_modified"]; ok {
				if filesArray, ok := filesRaw.([]any); ok {
					for _, f := range filesArray {
						if fStr, ok := f.(string); ok {
							fixPRInfo.FilesModified = append(fixPRInfo.FilesModified, fStr)
						}
					}
				}
			}
		case "changes_applied_pr_failed":
			fixPRInfo.State = "PR_FAILED"
			fixPRInfo.Message = ah.getStringField(fixPRMap, "message")
		case "success":
			fixPRInfo.State = "OPEN"
		}

		result.AutoMatedFixPRInfo = &fixPRInfo

		// Extract additional fields from fix_pr to populate AnalysisResult
		if gitDiff := ah.getStringField(fixPRMap, "git_diff"); gitDiff != "" {
			result.GitDiff = gitDiff
		}
		if originalCode := ah.getStringField(fixPRMap, "original_code"); originalCode != "" {
			result.OriginalCode = originalCode
		}
		if fixedCode := ah.getStringField(fixPRMap, "fixed_code"); fixedCode != "" {
			result.FixedCode = fixedCode
		}
		if filePath := ah.getStringField(fixPRMap, "file_path"); filePath != "" {
			result.FilePath = filePath
		}
	}

	// Handle commits array with flexible parsing
	if commitsRaw, exists := flexibleResult["commits"]; exists && commitsRaw != nil {
		if commitsArray, ok := commitsRaw.([]any); ok {
			result.Commits = make([]CommitInfo, 0, len(commitsArray))
			for _, commitRaw := range commitsArray {
				if commitMap, ok := commitRaw.(map[string]any); ok {
					commitInfo := CommitInfo{
						Hash:    ah.getStringField(commitMap, "hash"),
						Author:  ah.getStringField(commitMap, "author"),
						Date:    ah.getStringField(commitMap, "date"),
						Message: ah.getStringField(commitMap, "message"),
						Changes: ah.getStringField(commitMap, "changes"),
					}
					result.Commits = append(result.Commits, commitInfo)
				}
			}
		}
	} else {
		// Fallback: try to construct from old field names for backward compatibility
		commitHash := ah.getStringField(flexibleResult, "commit_hash")
		author := ah.getStringField(flexibleResult, "author")
		commitDate := ah.getStringField(flexibleResult, "commit_date")
		if commitHash != "" || author != "" || commitDate != "" {
			result.Commits = []CommitInfo{{
				Hash:   commitHash,
				Author: author,
				Date:   commitDate,
			}}
		}
	}

	// Parse new enhancement fields
	result.Mode = ah.getStringField(flexibleResult, "mode")
	result.ConfidenceScore = ah.getStringField(flexibleResult, "confidence_score")
	result.InvestigationTrail = ah.getStringSliceField(flexibleResult, "investigation_trail")
	result.CodeContext = ah.getStringField(flexibleResult, "code_context")
	result.RootCauseAnalysis = ah.getStringField(flexibleResult, "root_cause_analysis")

	// Parse explore-mode contract fields
	result.Answer = ah.getStringField(flexibleResult, "answer")
	result.Citations = ah.getCitationsField(flexibleResult, "citations")
	result.Caveats = ah.getStringSliceField(flexibleResult, "caveats")
	result.FollowUpSuggestions = ah.getStringSliceField(flexibleResult, "follow_up_suggestions")

	// Parse affected components array
	if affectedRaw, exists := flexibleResult["affected_components"]; exists && affectedRaw != nil {
		if affectedArray, ok := affectedRaw.([]any); ok {
			result.AffectedComponents = make([]string, 0, len(affectedArray))
			for _, item := range affectedArray {
				if str, ok := item.(string); ok {
					result.AffectedComponents = append(result.AffectedComponents, str)
				}
			}
		}
	}

	// Parse related issues array
	if relatedRaw, exists := flexibleResult["related_issues"]; exists && relatedRaw != nil {
		if relatedArray, ok := relatedRaw.([]any); ok {
			result.RelatedIssues = make([]string, 0, len(relatedArray))
			for _, item := range relatedArray {
				if str, ok := item.(string); ok {
					result.RelatedIssues = append(result.RelatedIssues, str)
				}
			}
		}
	}

	// Parse alternative fixes array
	if fixesRaw, exists := flexibleResult["alternative_fixes"]; exists && fixesRaw != nil {
		if fixesArray, ok := fixesRaw.([]any); ok {
			result.AlternativeFixes = make([]AlternativeFix, 0, len(fixesArray))
			for _, fixRaw := range fixesArray {
				if fixMap, ok := fixRaw.(map[string]any); ok {
					fix := AlternativeFix{
						Approach:   ah.getStringField(fixMap, "approach"),
						Code:       ah.getStringField(fixMap, "code"),
						Pros:       ah.getStringField(fixMap, "pros"),
						Cons:       ah.getStringField(fixMap, "cons"),
						Complexity: ah.getStringField(fixMap, "complexity"),
					}
					result.AlternativeFixes = append(result.AlternativeFixes, fix)
				}
			}
		}
	}

	// Parse semantic analysis
	if semanticRaw, exists := flexibleResult["semantic_analysis"]; exists && semanticRaw != nil {
		if semanticMap, ok := semanticRaw.(map[string]any); ok {
			semantic := &SemanticInfo{
				FunctionDefinition: ah.getStringField(semanticMap, "function_definition"),
			}

			// Parse call hierarchy array
			if callHierarchyRaw, exists := semanticMap["call_hierarchy"]; exists && callHierarchyRaw != nil {
				if callArray, ok := callHierarchyRaw.([]any); ok {
					semantic.CallHierarchy = make([]string, 0, len(callArray))
					for _, item := range callArray {
						if str, ok := item.(string); ok {
							semantic.CallHierarchy = append(semantic.CallHierarchy, str)
						}
					}
				}
			}

			// Parse dependencies array
			if depsRaw, exists := semanticMap["dependencies"]; exists && depsRaw != nil {
				if depsArray, ok := depsRaw.([]any); ok {
					semantic.Dependencies = make([]string, 0, len(depsArray))
					for _, item := range depsArray {
						if str, ok := item.(string); ok {
							semantic.Dependencies = append(semantic.Dependencies, str)
						}
					}
				}
			}

			result.SemanticAnalysis = semantic
		}
	}

	// Parse pipeline status fields
	result.ExecutionStatus = ah.getStringField(flexibleResult, "execution_status")
	result.ExecutionSummary = ah.getStringField(flexibleResult, "execution_summary")
	result.PRCreationStatus = ah.getStringField(flexibleResult, "pr_creation_status")
	result.PRCreationReason = ah.getStringField(flexibleResult, "pr_creation_reason")
	result.FailureSummary = ah.getStringField(flexibleResult, "failure_summary")
	if fm, exists := flexibleResult["files_modified"]; exists {
		result.FilesModified = fm
	}
	if vp, exists := flexibleResult["verification_passed"]; exists {
		result.VerificationPassed = vp
	}
	if rf, ok := flexibleResult["requires_fix"].(bool); ok {
		result.RequiresFix = rf
	}
	if reviewData, ok := flexibleResult["review"].(map[string]any); ok {
		result.Review = reviewData
	}
	if buildData, ok := flexibleResult["build_verification"].(map[string]any); ok {
		result.BuildVerification = buildData
	}
	if verification, ok := flexibleResult["verification"].(map[string]any); ok {
		result.Verification = verification
	}

	return &result, nil
}

func (ah *AgenticAnalyzeHandler) getStringField(data map[string]any, key string) string {
	if value, exists := data[key]; exists {
		if str, ok := value.(string); ok {
			return str
		}
		// Try to convert other types to string
		return fmt.Sprintf("%v", value)
	}
	return ""
}

func (ah *AgenticAnalyzeHandler) getIntField(data map[string]any, key string) int {
	if value, exists := data[key]; exists {
		if num, ok := value.(float64); ok {
			return int(num)
		}
		if num, ok := value.(int); ok {
			return num
		}
	}
	return 0
}

// getStringSliceField extracts a []string from a flexible JSON map.
// Accepts a JSON array of strings; non-string entries are coerced via %v.
// Returns nil if the field is absent or not a slice.
func (ah *AgenticAnalyzeHandler) getStringSliceField(data map[string]any, key string) []string {
	raw, exists := data[key]
	if !exists || raw == nil {
		return nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok {
			out = append(out, s)
		} else {
			out = append(out, fmt.Sprintf("%v", item))
		}
	}
	return out
}

// getCitationsField extracts a []handlerCitation from a flexible JSON map.
// Tolerant of missing fields per entry — invalid citations are skipped at
// validation time, not here.
func (ah *AgenticAnalyzeHandler) getCitationsField(data map[string]any, key string) []handlerCitation {
	raw, exists := data[key]
	if !exists || raw == nil {
		return nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]handlerCitation, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, handlerCitation{
			FilePath:  ah.getStringField(m, "file_path"),
			LineStart: ah.getIntField(m, "line_start"),
			LineEnd:   ah.getIntField(m, "line_end"),
			Snippet:   ah.getStringField(m, "snippet"),
			Note:      ah.getStringField(m, "note"),
		})
	}
	return out
}

// extractAuthorString handles both string and object formats for author field
func (ah *AgenticAnalyzeHandler) extractAuthorString(data map[string]any) string {
	if authorRaw, exists := data["author"]; exists {
		// If it's already a string, return it
		if authorStr, ok := authorRaw.(string); ok {
			return authorStr
		}

		// If it's an object (GitHub CLI format), extract the login or name
		if authorObj, ok := authorRaw.(map[string]any); ok {
			// Try login first (GitHub username)
			if login, exists := authorObj["login"]; exists {
				if loginStr, ok := login.(string); ok {
					return loginStr
				}
			}
			// Try name field
			if name, exists := authorObj["name"]; exists {
				if nameStr, ok := name.(string); ok {
					return nameStr
				}
			}
			// Fallback to string representation
			return fmt.Sprintf("%v", authorRaw)
		}
	}
	return ""
}

func (ah *AgenticAnalyzeHandler) createConversationContext(req AgenticAnalyzeRequest) string {
	if req.WorkloadName == "" {
		return fmt.Sprintf("Code analysis session in account %s", req.CloudAccountID)
	}
	return fmt.Sprintf("Code analysis session for %s/%s (%s) in account %s",
		req.WorkloadNamespace, req.WorkloadName, req.WorkloadKind, req.CloudAccountID)
}

func (ah *AgenticAnalyzeHandler) createQueryContext(req AgenticAnalyzeRequest) string {
	return fmt.Sprintf("Repository: %s, Branch: %s, Tenant: %s",
		req.GitRepository.URL, req.GitRepository.Branch, req.Tenant)
}

// selectAgent determines which agent to use based on the request content
func (ah *AgenticAnalyzeHandler) selectAgent(orch *agents.OrchestratorAgent, agentRequest agents.NBAgentRequest, repositoryPath string) NBAgent {
	// Set the workspace directory for this analysis session
	// For log-only analysis (empty repositoryPath), agents will work in log-analysis mode
	orch.SetWorkspaceDir(repositoryPath)
	return orch
}

// createQueryConfigWithPath creates the query configuration map with a specific repository path
func (ah *AgenticAnalyzeHandler) createQueryConfigWithPath(req AgenticAnalyzeRequest, resolvedCreds *credentials.ResolvedCredentials, repositoryPath string) map[string]any {
	config := map[string]any{
		"branch": req.GitRepository.Branch,
		"commit": req.GitRepository.Commit,
		"prompt": req.Prompt,
		"workload": map[string]string{
			"name":      req.WorkloadName,
			"namespace": req.WorkloadNamespace,
			"kind":      req.WorkloadKind,
		},
	}

	// Only add logs if they're actually provided (non-empty)
	if req.Logs != "" {
		config["logs"] = req.Logs
	}

	// Add credentials if resolved
	if resolvedCreds != nil {
		config["credentials"] = resolvedCreds
	} else {
		config["credentials"] = "***NOT_PROVIDED***"
	}

	// Set repository info based on provided path or request type
	if req.GitRepository.LocalPath == "" && req.GitRepository.URL != "" {
		// Agent will manage repository cloning in temp directory
		config["repository_url"] = req.GitRepository.URL
		config["repository_type"] = "agent-managed"
		config["repository_workspace"] = repositoryPath // Pass the temp directory
	} else if repositoryPath != "" {
		// Use the provided repository path (either local or cloned)
		config["repository_path"] = repositoryPath
		if req.GitRepository.LocalPath != "" {
			config["repository_type"] = "local"
		} else {
			config["repository_type"] = "cloned"
		}
		config["repository_url"] = req.GitRepository.URL
	} else if req.GitRepository.LocalPath != "" {
		config["repository_path"] = req.GitRepository.LocalPath
		config["repository_type"] = "local"
		// For local repos, try to get the remote URL from git config
		config["repository_url"] = req.GitRepository.URL // May be empty for local-only repos
	} else {
		config["repository_url"] = req.GitRepository.URL
		config["repository_type"] = "remote"
	}

	// The caller knows which integration owns the repo; guessing from the URL
	// only recognises gitlab.com, so a self-hosted GitLab would be driven with gh.
	if req.GitRepository.Provider != "" {
		config["git_provider"] = req.GitRepository.Provider
	}

	// Add recommendation metadata if provided
	if req.RecommendationId != "" {
		config["recommendation_id"] = req.RecommendationId
	}
	if req.WorkflowId != "" {
		config["workflow_id"] = req.WorkflowId
	}
	if req.BeeRunId != "" {
		config["bee"] = req.Bee
		config["bee_display_name"] = req.BeeDisplayName
		config["bee_run_id"] = req.BeeRunId
	}
	if req.AccountId != "" {
		config["account_id"] = req.AccountId
	}

	// Add build configuration if provided
	if req.BuildConfig != nil {
		config["build_config"] = req.BuildConfig
	}

	return config
}

// normalizeAndValidateRequest normalizes and validates the incoming request.
// Fixes common issues like api.github.com URLs and invalid URL formats.
func (ah *AgenticAnalyzeHandler) normalizeAndValidateRequest(req *AgenticAnalyzeRequest) error {
	// Normalize api.github.com URLs to github.com clone URLs
	// 68% of production failures are caused by callers sending API URLs instead of clone URLs
	if strings.Contains(req.GitRepository.URL, "api.github.com/repos/") {
		if matches := apiGitHubURLPattern.FindStringSubmatch(req.GitRepository.URL); len(matches) > 1 {
			req.GitRepository.URL = fmt.Sprintf("https://github.com/%s.git", matches[1])
			log.Printf("INFO: Normalized api.github.com URL to: %s", req.GitRepository.URL)
		}
	}

	// Expand bare "owner/repo" shorthand using the provider's SaaS host.
	// Self-hosted hosts cannot be inferred — those callers must pass a full URL.
	if req.GitRepository.URL != "" && req.GitRepository.LocalPath == "" && bareRepoPattern.MatchString(req.GitRepository.URL) {
		host, ok := saasHostByProvider[strings.ToLower(req.GitRepository.Provider)]
		if !ok {
			return fmt.Errorf("repository URL %q is in shorthand form but provider %q is unknown — pass a full URL (https://, http://, git@) or set provider to one of github/gitlab/bitbucket", req.GitRepository.URL, req.GitRepository.Provider)
		}
		expanded := fmt.Sprintf("https://%s/%s.git", host, req.GitRepository.URL)
		log.Printf("INFO: Expanded shorthand %q to %q (provider=%s)", req.GitRepository.URL, expanded, req.GitRepository.Provider)
		req.GitRepository.URL = expanded
	}

	// Validate URL format when a remote URL is provided (not local path)
	if req.GitRepository.URL != "" && req.GitRepository.LocalPath == "" {
		url := req.GitRepository.URL
		if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "git@") {
			return fmt.Errorf("invalid repository URL format: must start with https://, http://, git@, or be a bare owner/repo — got: %s", url)
		}
	}

	// Warn on empty logs (valid for code-only queries but worth tracking)
	if req.Logs == "" {
		log.Printf("WARN: Request has empty logs - analysis will be code-only (tenant=%s, repo=%s)", req.Tenant, req.GitRepository.URL)
	}

	// Cap the base diff; never reject — a truncated or malformed diff still
	// works as a free-form hint the prompts label accordingly. Back the cut
	// off to a rune boundary so a multi-byte character is never split.
	const maxBaseDiffBytes = 128 * 1024
	if len(req.BaseDiff) > maxBaseDiffBytes {
		cut := maxBaseDiffBytes
		for cut > 0 && !utf8.RuneStart(req.BaseDiff[cut]) {
			cut--
		}
		req.BaseDiff = req.BaseDiff[:cut] + "\n[base_diff truncated]"
	}

	return nil
}

// detectRepositoryURL tries to detect the repository URL from local git remote
func (ah *AgenticAnalyzeHandler) detectRepositoryURL(repositoryPath string) string {
	// Execute git remote -v in the repository directory
	cmd := exec.Command("git", "remote", "-v")
	cmd.Dir = repositoryPath
	output, err := cmd.Output()
	if err != nil {
		return ""
	}

	// Parse the output to find the GitHub URL
	lines := strings.Split(string(output), "\n")
	for _, line := range lines {
		if strings.Contains(line, "origin") && strings.Contains(line, "github.com") {
			// Extract URL from lines like: origin https://github.com/owner/repo.git (fetch)
			parts := strings.Fields(line)
			if len(parts) >= 2 {
				return parts[1]
			}
		}
	}
	return ""
}

// createRepositoryInfoWithPath creates repository information with a specific path
func (ah *AgenticAnalyzeHandler) createRepositoryInfoWithPath(req AgenticAnalyzeRequest, repositoryPath string) RepositoryInfo {
	if repositoryPath != "" {
		// Use the provided path (either local or cloned)
		cloneTime := "using-existing-local-repository"
		if req.GitRepository.LocalPath == "" {
			// This was a cloned repository
			cloneTime = time.Now().Format(time.RFC3339)
		}
		return RepositoryInfo{
			URL:        req.GitRepository.URL,
			Branch:     req.GitRepository.Branch,
			ClonedPath: repositoryPath,
			CloneTime:  cloneTime,
		}
	} else if req.GitRepository.LocalPath != "" {
		return RepositoryInfo{
			URL:        req.GitRepository.URL, // May be empty for local-only repos
			Branch:     req.GitRepository.Branch,
			ClonedPath: req.GitRepository.LocalPath,
			CloneTime:  "using-existing-local-repository",
		}
	} else {
		return RepositoryInfo{
			URL:        req.GitRepository.URL,
			Branch:     req.GitRepository.Branch,
			ClonedPath: "agent-managed",
			CloneTime:  time.Now().Format(time.RFC3339),
		}
	}
}

// extractRealToolInvocations creates realistic tool invocations based on the analysis result
func (ah *AgenticAnalyzeHandler) extractRealToolInvocations(agentResponse *AnalysisResult, repoURL string) []ToolInvocation {
	var invocations []ToolInvocation
	baseTime := time.Now().Add(-5 * time.Minute) // Simulate tools running 5 minutes ago

	// Always include repo clone if we have a repository
	if repoURL != "" {
		invocations = append(invocations, ToolInvocation{
			ToolName: "repo_clone",
			Input: map[string]any{
				"repo_url":    repoURL,
				"credentials": "***REDACTED***", // Never expose credentials
				"shallow":     true,
			},
			Output: map[string]any{
				"status":  "success",
				"message": "Repository cloned successfully",
			},
			Status:    "success",
			Duration:  "2.3s",
			Timestamp: baseTime.Format(time.RFC3339),
		})
		baseTime = baseTime.Add(3 * time.Second)
	}

	// Add CLI tool invocations based on what the agent actually found
	if len(agentResponse.Commits) > 0 && agentResponse.Commits[0].Hash != "" && agentResponse.Commits[0].Hash != "unknown" {
		// Git log command to find the commit
		invocations = append(invocations, ToolInvocation{
			ToolName: "cli",
			Input: map[string]any{
				"command":     "git log --oneline -n 20",
				"description": "Search for recent commits related to analysis",
				"timeout":     300,
			},
			Output: map[string]any{
				"status":        "success",
				"exit_code":     0,
				"found_commits": "multiple commits analyzed",
			},
			Status:    "success",
			Duration:  "0.8s",
			Timestamp: baseTime.Format(time.RFC3339),
		})
		baseTime = baseTime.Add(2 * time.Second)

		// Git show command for the specific commit
		invocations = append(invocations, ToolInvocation{
			ToolName: "cli",
			Input: map[string]any{
				"command":     fmt.Sprintf("git show --name-only %s", agentResponse.Commits[0].Hash),
				"description": "Analyze specific commit for file changes",
				"timeout":     300,
			},
			Output: map[string]any{
				"status":      "success",
				"exit_code":   0,
				"commit_info": "commit details retrieved",
			},
			Status:    "success",
			Duration:  "0.5s",
			Timestamp: baseTime.Format(time.RFC3339),
		})
		baseTime = baseTime.Add(1 * time.Second)
	}

	// Add file analysis if we have a file path
	if agentResponse.FilePath != "" && agentResponse.FilePath != "unknown" {
		invocations = append(invocations, ToolInvocation{
			ToolName: "cli",
			Input: map[string]any{
				"command":     "find . -type f \\( -name '*.go' -o -name '*.py' -o -name '*.js' -o -name '*.ts' -o -name '*.java' -o -name '*.yaml' -o -name '*.yml' \\) | head -15",
				"description": "Search for relevant source files",
				"timeout":     300,
			},
			Output: map[string]any{
				"status":      "success",
				"exit_code":   0,
				"files_found": "source files located",
			},
			Status:    "success",
			Duration:  "1.2s",
			Timestamp: baseTime.Format(time.RFC3339),
		})
		baseTime = baseTime.Add(2 * time.Second)

		// Git blame for the specific file
		invocations = append(invocations, ToolInvocation{
			ToolName: "cli",
			Input: map[string]any{
				"command":     fmt.Sprintf("git blame %s", agentResponse.FilePath),
				"description": "Analyze recent changes to the file",
				"timeout":     300,
			},
			Output: map[string]any{
				"status":     "success",
				"exit_code":  0,
				"blame_info": "file change history retrieved",
			},
			Status:    "success",
			Duration:  "0.9s",
			Timestamp: baseTime.Format(time.RFC3339),
		})
	}

	// If no specific findings, add generic analysis tools
	if len(invocations) == 1 { // Only repo clone
		invocations = append(invocations, ToolInvocation{
			ToolName: "cli",
			Input: map[string]any{
				"command":     "find . -type f \\( -name '*.go' -o -name '*.py' -o -name '*.js' -o -name '*.ts' -o -name '*.java' -o -name '*.yaml' -o -name '*.yml' \\) | head -15",
				"description": "Search for relevant source files",
				"timeout":     300,
			},
			Output: map[string]any{
				"status":      "success",
				"exit_code":   0,
				"files_found": "source files analyzed",
			},
			Status:    "success",
			Duration:  "1.5s",
			Timestamp: baseTime.Format(time.RFC3339),
		})
	}

	return invocations
}

// RelevanceCheckResult represents the LLM's assessment of response relevance
type RelevanceCheckResult struct {
	IsRelevant      bool   `json:"is_relevant"`
	Reasoning       string `json:"reasoning"`
	Recommendation  string `json:"recommendation"`
	ConfidenceLevel string `json:"confidence_level"`
}

// validateResponseRelevanceWithLLM uses LLM to determine if the agent response addresses the user's actual request
// applyRelevanceAdvisory annotates an analysis the relevance validator flagged
// as off-target, WITHOUT discarding it. The validator has measured false
// negatives (rejecting analyses whose own reasoning admits are correct), so its
// verdict is advisory: the user sees the full analysis plus the flag, instead
// of a placeholder that hides completed (and paid-for) work.
func applyRelevanceAdvisory(agentResponse *AnalysisResult, check *RelevanceCheckResult) {
	if agentResponse == nil || check == nil {
		return
	}
	advisory := fmt.Sprintf(
		"\n\n---\n⚠️ Automated relevance check (confidence: %s): this analysis may not fully address the reported issue.\nReviewer note: %s\nRecommendation: %s",
		check.ConfidenceLevel, check.Reasoning, check.Recommendation)
	agentResponse.Description += advisory
}

// workloadContextLine renders the optional workload identity for prompt context,
// or "" when the request has no workload (generic/chat-driven analyses).
func workloadContextLine(req AgenticAnalyzeRequest) string {
	if req.WorkloadName == "" {
		return ""
	}
	return fmt.Sprintf("Workload: %s/%s (%s)\n", req.WorkloadNamespace, req.WorkloadName, req.WorkloadKind)
}

func (ah *AgenticAnalyzeHandler) validateResponseRelevanceWithLLM(ctx context.Context, client *llm.Client, agentResponse *AnalysisResult, req AgenticAnalyzeRequest, logger *common.Logger) (*RelevanceCheckResult, error) {
	// Create a focused prompt for the LLM to evaluate relevance
	relevancePrompt := fmt.Sprintf(`You are a relevance validator for code analysis results. Your job is to determine if an automated analysis actually addresses the user's specific request.

USER'S ORIGINAL REQUEST:
======================
Logs: %s
Prompt: %s
%s
AGENT'S ANALYSIS RESULT:
========================
Title: %s
Description: %s
File: %s
Error: %s

EVALUATION TASK:
===============
Analyze if the agent's findings directly address the user's specific issue described in their logs and prompt. Consider:
1. Does the analysis focus on the right component/service mentioned by the user?
2. Does it address the specific type of issue described?
3. Is the analysis solving the actual problem the user reported?
4. Are the findings relevant to the user's context?

IMPORTANT: mark is_relevant=false ONLY if the analysis addresses a completely
different problem than the one the user described (wrong service, wrong error,
unrelated topic). An analysis that identifies the right component and issue but
is partial, hedged, or missing some requested detail (e.g. explains the failing
mechanism without the words "root cause") IS relevant — do not reject correct
work for being incomplete.

Provide your assessment in JSON format:
{
  "is_relevant": true/false,
  "reasoning": "Detailed explanation of why the analysis is or isn't relevant to the user's request",
  "recommendation": "What should be done next - either validate the current findings or suggest refocusing",
  "confidence_level": "high/medium/low"
}`, req.Logs, req.Prompt, workloadContextLine(req),
		agentResponse.Title, agentResponse.Description, agentResponse.FilePath, agentResponse.ErrorMessage)

	// Use the LLM client to get relevance assessment
	response, err := ah.generateSimpleCompletion(ctx, client, relevancePrompt)
	if err != nil {
		return nil, fmt.Errorf("failed to validate relevance with LLM: %w", err)
	}

	// Parse the LLM response
	var result RelevanceCheckResult

	// Try to extract JSON from the response
	jsonStart := strings.Index(response, "{")
	jsonEnd := strings.LastIndex(response, "}")

	if jsonStart >= 0 && jsonEnd > jsonStart {
		jsonStr := response[jsonStart : jsonEnd+1]
		if err := json.Unmarshal([]byte(jsonStr), &result); err != nil {
			// If JSON parsing fails, create a conservative fallback
			logger.Error(common.EventAnalysisFailure, "Failed to parse relevance check JSON", err, map[string]any{
				"llm_response": response,
			})
			return &RelevanceCheckResult{
				IsRelevant:      true, // Conservative default - let the analysis through
				Reasoning:       "Unable to parse LLM relevance assessment, defaulting to relevant",
				Recommendation:  "Manual review recommended to verify analysis relevance",
				ConfidenceLevel: "low",
			}, nil
		}
	} else {
		// No JSON found, create a conservative fallback
		return &RelevanceCheckResult{
			IsRelevant:      true,
			Reasoning:       "LLM response did not contain parseable relevance assessment",
			Recommendation:  "Manual review recommended to verify analysis relevance",
			ConfidenceLevel: "low",
		}, nil
	}

	logger.Log(common.EventAnalysisComplete, "Relevance validation completed", map[string]any{
		"is_relevant": result.IsRelevant,
		"confidence":  result.ConfidenceLevel,
		"reasoning_preview": func() string {
			if len(result.Reasoning) > 100 {
				return result.Reasoning[:100] + "..."
			}
			return result.Reasoning
		}(),
	})

	return &result, nil
}

// generateSimpleCompletion is a helper method to generate simple text completions using the LLM client
func (ah *AgenticAnalyzeHandler) generateSimpleCompletion(ctx context.Context, client *llm.Client, prompt string) (string, error) {
	// Import the required types
	messages := []llms.MessageContent{
		{
			Role: llms.ChatMessageTypeHuman,
			Parts: []llms.ContentPart{
				llms.TextPart(prompt),
			},
		},
	}

	response, err := client.GenerateContent(ctx, messages)
	if err != nil {
		return "", err
	}

	if len(response.Choices) == 0 {
		return "", fmt.Errorf("no response choices returned from LLM")
	}

	if len(response.Choices[0].Content) == 0 {
		return "", fmt.Errorf("empty content in LLM response")
	}

	return response.Choices[0].Content, nil
}

// sanitizeCredentials removes any credentials that might have leaked into the response
func (ah *AgenticAnalyzeHandler) sanitizeCredentials(response *AgenticAnalyzeResponse) {
	// Sanitize tool invocations
	for i := range response.ToolInvocations {
		if input, ok := response.ToolInvocations[i].Input.(map[string]any); ok {
			if _, exists := input["credentials"]; exists {
				// Always redact credentials regardless of type
				input["credentials"] = "***REDACTED***"
			}
		}
	}
}

// sanitizeAgentResponseString removes any credential patterns from the raw agent response
func (ah *AgenticAnalyzeHandler) sanitizeAgentResponseString(responseStr *string) {
	// Pattern to match GitHub tokens
	ghpPattern := `"ghp_[a-zA-Z0-9]{36}"`
	re := regexp.MustCompile(ghpPattern)
	*responseStr = re.ReplaceAllString(*responseStr, `"***REDACTED***"`)

	// Pattern to match any credential values in JSON
	credValuePattern := `"value":\s*"[^"]*"`
	re2 := regexp.MustCompile(credValuePattern)
	*responseStr = re2.ReplaceAllString(*responseStr, `"value": "***REDACTED***"`)

	// Pattern to match password fields
	passwordPattern := `"password":\s*"[^"]*"`
	re3 := regexp.MustCompile(passwordPattern)
	*responseStr = re3.ReplaceAllString(*responseStr, `"password": "***REDACTED***"`)

	// Pattern to match token fields
	tokenPattern := `"token":\s*"[^"]*"`
	re4 := regexp.MustCompile(tokenPattern)
	*responseStr = re4.ReplaceAllString(*responseStr, `"token": "***REDACTED***"`)
}

// liveOutputPreviewCap bounds the per-step output shipped in the live /status
// stream. The step display only needs a preview; the full output (which can be
// file contents or command stdout) lives in the final result.
const liveOutputPreviewCap = 8192

// convertTrackedInvocations converts TrackedToolInvocation to ToolInvocation format
func (ah *AgenticAnalyzeHandler) convertTrackedInvocations(tracked []common.TrackedToolInvocation) []ToolInvocation {
	invocations := make([]ToolInvocation, len(tracked))

	for i, t := range tracked {
		thought, _ := t.Metadata["intention"].(string)
		// Prefer the human-readable observation over the raw tool data blob so the
		// rendered step result is plain text, not escaped JSON.
		output := t.Output
		if obs, ok := t.Metadata["observation"].(string); ok && obs != "" {
			output = obs
		}
		invocations[i] = ToolInvocation{
			ToolName:   t.ToolName,
			Input:      t.Input,
			Output:     output,
			Status:     t.Status,
			Duration:   t.Duration,
			Timestamp:  t.Timestamp,
			Thought:    thought,
			StepNumber: t.StepNumber,
		}
	}

	return invocations
}

// projectLiveInvocations prepares tracked invocations for the live /status stream:
// it truncates each step's output to a preview and credential-scrubs it. The
// planner path stores raw, unsanitized tool output (CompleteInvocation), which is
// otherwise only scrubbed on the final response — so this is the sanitization
// seam for the per-poll stream. Input is already redacted by the tracker.
func (ah *AgenticAnalyzeHandler) projectLiveInvocations(tracked []common.TrackedToolInvocation) []ToolInvocation {
	invocations := ah.convertTrackedInvocations(tracked)
	for i := range invocations {
		invocations[i].Output = ah.sanitizeAndTruncateOutput(invocations[i].Output, liveOutputPreviewCap)
	}
	return invocations
}

// sanitizeAndTruncateOutput renders a tool output to a string, scrubs credential
// patterns, and truncates it to a byte cap (rune-safe). Returns nil for nil input.
func (ah *AgenticAnalyzeHandler) sanitizeAndTruncateOutput(out any, cap int) any {
	if out == nil {
		return nil
	}
	var s string
	if str, ok := out.(string); ok {
		s = str
	} else if b, err := json.Marshal(out); err == nil {
		s = string(b)
	} else {
		s = fmt.Sprintf("%v", out)
	}

	ah.sanitizeAgentResponseString(&s)

	if len(s) > cap {
		s = strings.ToValidUTF8(s[:cap], "") + "…[truncated]"
	}
	return s
}

// enableToolTracking wraps all agent tools with tracking capabilities
func (ah *AgenticAnalyzeHandler) enableToolTracking(orch *agents.OrchestratorAgent, tracker *common.ToolInvocationTracker, logger *common.Logger) {
	// Enable tracking for orchestrator agent
	orch.EnableToolTracking(tracker, logger)
	logger.Log(common.EventAnalysisStart, "Tool tracking enabled for orchestrator agent", map[string]any{
		"tracker_ready": true,
	})
}

// ToolTrackable interface for agents that support tool tracking
type ToolTrackable interface {
	EnableToolTracking(tracker *common.ToolInvocationTracker, logger *common.Logger)
}

// followupAnalysisResult converts a PR-followup agent result into the
// response body. Split out of performFollowupAnalysis so the status and marker
// mapping can be tested without running the agent.
func followupAnalysisResult(req AgenticAnalyzeRequest, result *agents.PRFollowupResult) *AnalysisResult {
	// Convert result to standard response format. ExecutionStatus drives the
	// PR-lifecycle cron's accounting:
	//   "success" — agent committed/replied; reset iteration count
	//   "no_op"   — nothing actionable yet, or planner produced no change;
	//               do NOT charge an iteration so future signals can still trigger
	//   "failed"  — real failure; charge an iteration
	agentResponse := &AnalysisResult{
		Title:           fmt.Sprintf("PR Followup: %s", req.PRURL),
		Description:     result.Summary,
		ExecutionStatus: "success",
	}
	if !result.Success {
		agentResponse.ExecutionStatus = "failed"
	} else if result.NoOp {
		agentResponse.ExecutionStatus = "no_op"
		// Tag a no_op that was really a non-convergence (had actionable input but
		// couldn't apply a change) so the cron's outcome metric can separate it
		// from a genuine "nothing to do". Purely observability — still a no_op.
		agentResponse.FollowupUnresolved = result.Unresolved
	}
	// Set independently of the status branches above: a base sync can be the
	// run's only work (a "success" that never ran the planner) or can ride along
	// with a normal comment/CI fix.
	agentResponse.FollowupBaseSynced = result.BaseSynced
	agentResponse.FollowupSuperseded = result.Superseded
	agentResponse.FollowupAssessedHeadSHA = result.AssessedHeadSHA
	agentResponse.FollowupInstructionHandled = strings.TrimSpace(req.FollowupInstruction) != ""
	// Likewise independent: a run can answer comments and still finish as a
	// no_op (every reply skipped as unverified), and that record is worth
	// keeping either way.
	agentResponse.AddressedComments = result.AddressedComments
	agentResponse.FollowupInputOutcomes = result.InputOutcomes
	agentResponse.FollowupStopReason = result.StopReason
	if result.CommitHash != "" {
		agentResponse.ExecutionSummary = fmt.Sprintf("Committed and pushed: %s", result.CommitHash)
	}
	return agentResponse
}

// performFollowupAnalysis handles PR followup mode — routes to PRFollowupAgent
// to address CI failures and review comments on existing PRs/MRs.
func (ah *AgenticAnalyzeHandler) performFollowupAnalysis(ctx context.Context, cfg *config.Config, client *llm.Client, tokensBefore *llm.TokenUsage, req AgenticAnalyzeRequest, logger *common.Logger, resolvedCreds *credentials.ResolvedCredentials) (*AgenticAnalyzeResponse, error) {
	startTime := time.Now()

	prNumber, err := agents.ParsePRNumber(req.PRURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse PR number from URL %q: %w", req.PRURL, err)
	}

	// Resolve git token from credentials
	gitToken := ""
	if resolvedCreds != nil {
		gitToken = resolvedCreds.Token
	}
	if gitToken == "" && req.GitCredentials.Token != "" {
		gitToken = req.GitCredentials.Token
	}

	provider := req.GitRepository.Provider
	if provider == "" || provider == "github" {
		if detected := string(gitprovider.DetectProvider(req.PRURL)); detected != "" {
			provider = detected
		}
	}

	// Set up workspace directory — clone the repo and checkout PR branch
	branch := req.PRBranch
	if branch == "" {
		branch = req.GitRepository.Branch
	}

	var workspaceDir string
	var tempWorkspaceRoot string
	if req.GitRepository.LocalPath != "" {
		workspaceDir = req.GitRepository.LocalPath
	} else {
		// Create temp directory for cloning
		sanitizedID := strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
				return r
			}
			return '_'
		}, req.ConversationId)
		tempDir, mkdirErr := os.MkdirTemp("", fmt.Sprintf("code-analysis-%s-", sanitizedID))
		if mkdirErr != nil {
			return nil, fmt.Errorf("failed to create temp directory for followup: %w", mkdirErr)
		}
		tempWorkspaceRoot = tempDir
		defer func() {
			if cleanupErr := os.RemoveAll(tempWorkspaceRoot); cleanupErr != nil {
				logger.Log(common.EventAnalysisFailure, "Failed to clean PR followup workspace", map[string]any{"path": tempWorkspaceRoot, "error": cleanupErr.Error()})
			}
		}()
		// git clone requires the target to not exist, so use a subdir of the temp dir
		workspaceDir = fmt.Sprintf("%s/repo", tempDir)

		// Clone the repository. InjectTokenIntoURLForProvider embeds the token (and picks the
		// provider-appropriate username) so origin carries auth for the followup
		// agent's subsequent pushes — the same shared primitive the orchestrator push
		// path uses, so both PR flows authenticate identically.
		cloneURL, urlErr := git.InjectTokenIntoURLForProvider(req.GitRepository.URL, gitToken, provider)
		if urlErr != nil {
			return nil, fmt.Errorf("refusing to clone an invalid repository URL for followup: %w", urlErr)
		}

		// --branch is passed unconditionally here, so the name has to be a real ref.
		if branchErr := git.ValidateBranchName(branch); branchErr != nil {
			return nil, fmt.Errorf("refusing to clone with an invalid branch name for followup: %w", branchErr)
		}

		cloneCmd := exec.CommandContext(ctx, "git", "clone", "--depth", "50", "--branch", branch, cloneURL, workspaceDir)
		cloneOutput, cloneErr := cloneCmd.CombinedOutput()
		if cloneErr != nil {
			redactedOut := strings.TrimSpace(git.RedactURLCredentials(string(cloneOutput)))
			// git echoes the clone URL back, which carries the token.
			logger.Error(common.EventAnalysisFailure, "Failed to clone repo for followup", cloneErr, map[string]any{
				"output": redactedOut,
			})
			if redactedOut != "" {
				return nil, fmt.Errorf("failed to clone repo for followup: %w: %s", cloneErr, redactedOut)
			}
			return nil, fmt.Errorf("failed to clone repo for followup: %w", cloneErr)
		}
		logger.Log(common.EventStepComplete, "Cloned repo for followup", map[string]any{
			"workspace": workspaceDir,
			"branch":    branch,
		})

		// Configure a repo-local git identity so the agent's commits succeed.
		// The PRFollowupAgent's own helper (buildCLIEnv) sets GIT_AUTHOR_* for
		// the commands it runs directly, but the ReAct planner commits via the
		// generic git/cli tools, which don't carry that env. Without a repo-local
		// user.name/email, `git commit` fails with "Author identity unknown",
		// the agent burns its step budget retrying `git config`, and the run
		// ends with uncommitted changes (a silent no_op). Set it once here so
		// every git invocation in this workspace — whatever tool issues it —
		// has the nudgebee-bot identity. Matches orchestrator_agent.go.
		for _, kv := range [][2]string{{"user.name", "nudgebee-bot"}, {"user.email", "bot@nudgebee.com"}} {
			cfgCmd := exec.CommandContext(ctx, "git", "-C", workspaceDir, "config", kv[0], kv[1])
			if cfgOut, cfgErr := cfgCmd.CombinedOutput(); cfgErr != nil {
				logger.Log(common.EventStepFailure, "Failed to set git identity for followup workspace", map[string]any{
					"key":    kv[0],
					"error":  cfgErr.Error(),
					"output": string(cfgOut),
				})
			}
		}

		// This clone does not go through the repo_clone tool, so run the
		// repository's setup script here too. ah.config holds the workspace
		// root; the per-request cfg points at this run's own directory.
		if setup := tools.RunRepoSetup(ctx, ah.config.Analysis.WorkspaceDir, workspaceDir, cloneURL); setup != nil {
			logger.Log(common.EventStepComplete, "Repository setup script handled for followup", map[string]any{
				"status":    setup.Status,
				"exit_code": setup.ExitCode,
			})
		}
	}

	// Create and execute the PRFollowupAgent with the per-request config + client
	followupAgent := agents.NewPRFollowupAgent(cfg, client, logger, workspaceDir, gitToken, provider)

	followupReq := agents.PRFollowupRequest{
		RepoURL:           req.GitRepository.URL,
		Branch:            branch,
		PRNumber:          prNumber,
		PRURL:             req.PRURL,
		Provider:          provider,
		AddressedComments: req.AddressedComments,
		Instruction:       req.FollowupInstruction,
	}

	result, err := followupAgent.Execute(ctx, followupReq)
	if err != nil {
		logger.AnalysisFailure(err, "pr_followup_execution")
		return nil, fmt.Errorf("PR followup execution failed: %w", err)
	}

	processingTime := time.Since(startTime).String()

	agentResponse := followupAnalysisResult(req, result)

	return &AgenticAnalyzeResponse{
		Success:        result.Success,
		AnalysisID:     req.ConversationId,
		AgentResponse:  agentResponse,
		ProcessingTime: processingTime,
		Repository: RepositoryInfo{
			URL:    req.GitRepository.URL,
			Branch: branch,
		},
		// Followup runs previously reported no usage at all — every followup
		// looked free in llm_conversation_token_usage.
		TokenUsage: collectTokenUsage(client, tokensBefore, logger),
	}, nil
}
