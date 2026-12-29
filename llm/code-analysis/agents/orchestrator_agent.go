package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"nudgebee/code-analysis-agent/common"
	"nudgebee/code-analysis-agent/config"
	"nudgebee/code-analysis-agent/internal/credentials"
	"nudgebee/code-analysis-agent/internal/git"
	"nudgebee/code-analysis-agent/internal/gitprovider"
	"nudgebee/code-analysis-agent/internal/session"
	"nudgebee/code-analysis-agent/llm"
	"nudgebee/code-analysis-agent/planners"
	"nudgebee/code-analysis-agent/tools"
	"nudgebee/code-analysis-agent/tools/core"

	"github.com/tmc/langchaingo/llms"
)

// AnalysisMode controls whether the agent is allowed to mutate code.
// ModeExplore: read-only Q&A / RCA. The CodeFixerAgent never runs and no PR is created.
// ModeFix: full fix-and-PR pipeline. Specialist proposes a fix, fixer applies it,
// and (if RaisePR is also true) the orchestrator opens a pull request.
const (
	ModeExplore = "explore"
	ModeFix     = "fix"
)

// NBAgentRequest maintains compatibility with the handler
type NBAgentRequest struct {
	Query                 string         `json:"query"`
	AccountId             string         `json:"account_id"`
	ConversationId        string         `json:"conversation_id"`
	AgentId               string         `json:"agent_id"`
	ParentAgentId         string         `json:"parent_agent_id"`
	MessageId             string         `json:"message_id"`
	UserId                string         `json:"user_id"`
	ConversationContext   string         `json:"conversation_context"`
	QueryContext          string         `json:"query_context"`
	QueryConfig           map[string]any `json:"query_config"`
	EnableQueryRefinement bool           `json:"enable_query_refinement"`
	Mode                  string         `json:"mode,omitempty"`
	RaisePR               bool           `json:"raise_pr,omitempty"`
	// BaseDiff is an optional unified diff previously produced for this same
	// fix; the fix pipeline verifies and adapts it instead of re-deriving.
	BaseDiff         string `json:"base_diff,omitempty"`
	EventId          string `json:"event_id,omitempty"`
	RecommendationId string `json:"recommendation_id,omitempty"`
	// Skills carries operator-authored skills mapped to the code agent, already
	// rendered as a <skills> block by llm-server. code-analysis has no DB of its
	// own, so skills are resolved upstream and forwarded here for prompt injection.
	Skills        string `json:"skills,omitempty"`
	OriginalQuery string `json:"original_query,omitempty"`
}

// shouldFailIncompleteFixRequest decides whether the orchestrator must reject a
// specialist response whose analysis_incomplete marker signals the planner
// resorted to its forced-submit hardcoded fallback. Returning the result of
// requires_fix would be honoring a fabricated value; we fail loudly so the
// caller sees a real error instead of the relevance-validator's off-topic
// placeholder. Fires for every fix-mode request, whether or not a PR was asked
// for — explore-mode requests still receive the partial findings.
//
// The RaisePR condition this used to carry made the event-analysis pipeline the
// one caller that never got the guard: it runs fix mode with raise_pr=false
// (diff-only), so an exhausted planner fell through to the !requires_fix branch
// below and was reported as "no code change required" — a fabricated verdict
// that llm-server stored and showed as "the change is already present" (#38488).
func shouldFailIncompleteFixRequest(analysisIncomplete bool, mode string, _ NBAgentRequest) bool {
	return analysisIncomplete && mode == ModeFix
}

// EffectiveMode returns the mode the orchestrator should run in.
// Explicit Mode wins. Otherwise fall back to RaisePR for backward compatibility:
// callers that opted into fix-mode by setting raise_pr=true continue to behave
// the same. Everything else is explore.
func (r NBAgentRequest) EffectiveMode() string {
	switch r.Mode {
	case ModeExplore, ModeFix:
		return r.Mode
	}
	if r.RaisePR {
		return ModeFix
	}
	return ModeExplore
}

type OrchestratorAgent struct {
	name              string
	description       string
	llmClient         *llm.Client
	config            *config.Config
	gitClient         *git.GitClient
	workspaceDir      string
	currentWorkingDir string // Centrally managed working directory for all operations
	logger            *common.Logger
	toolTracker       *common.ToolInvocationTracker // Shared tracker for all agents

	// Progress reporting fields (set per-execution)
	progressAnalysisId string
	progressAccountId  string

	// Specialist agents
	routerAgent              *RouterAgent
	codeAgent                *CodeAgent
	errorRCAAgent            *ErrorRCAAgent
	performanceDebuggerAgent *PerformanceDebuggerAgent
	codeFixerAgent           *CodeFixerAgent
	codeReviewAgent          *CodeReviewAgent

	// fixVerifier runs deterministic harness-owned build verification (agent.harness_verify)
	fixVerifier *FixVerifier

	// fixerClient is the (possibly tiered) client the CodeFixer must use — kept on
	// the struct because EnableToolTracking recreates the fixer after construction
	// and would otherwise silently clobber the tier back to the run client.
	fixerClient *llm.Client
}

// tierClient returns a client pinned to the configured per-role model, or the
// run's client when no tier is configured. Tiering must never break an
// analysis: on any failure to build the derived client it falls back to the
// run client. Derived clients share usage with the run client so the analysis
// totals (final response, billing) still cover every call.
func tierClient(cfg *config.Config, runClient *llm.Client, model, role, tier string, logger *common.Logger) *llm.Client {
	if model == "" || model == cfg.LLM.Model {
		// The role resolves to the run model, so its calls really do run on the
		// run client's tier — leave them stamped as such rather than claiming a
		// tier that was never billed.
		return runClient
	}
	derived, err := llm.NewClient(cfg.CloneWithLLMOverride(config.LLMOverride{Model: model}))
	if err != nil {
		logger.Log(common.EventStepFailure, "Agent model tier unavailable — falling back to run model", map[string]any{
			"role": role, "model": model, "error": err.Error(),
		})
		return runClient
	}
	derived.ShareUsageWith(runClient)
	derived.SetModelTier(tier)
	logger.Log(common.EventAnalysisStart, "Agent model tier active", map[string]any{
		"role": role, "model": model, "run_model": cfg.LLM.Model, "tier": tier,
	})
	return derived
}

func NewOrchestratorAgent(cfg *config.Config, llmClient *llm.Client, gitClient *git.GitClient, logger *common.Logger) *OrchestratorAgent {
	workspaceDir := cfg.Analysis.WorkspaceDir

	// Per-role model tiers: the specialist keeps the run's resolved model for
	// reasoning; router/fixer/review are mechanical roles (exact instructions,
	// no exploration) that don't need reasoning-tier pricing.
	llmClient.SetModelTier(llm.ModelTierReasoning)
	routerClient := tierClient(cfg, llmClient, cfg.Agent.ModelRouter, "router", llm.ModelTierRetrieval, logger)
	fixerClient := tierClient(cfg, llmClient, cfg.Agent.ModelFixer, "fixer", llm.ModelTierRetrieval, logger)
	reviewClient := tierClient(cfg, llmClient, cfg.Agent.ModelReview, "review", llm.ModelTierSummary, logger)

	// Initialize specialist agents - all should work in the same workspace
	// Note: Security queries are routed to ErrorRCAAgent which has all necessary tools
	routerAgent := NewRouterAgent(routerClient, logger)
	codeAgent := NewCodeAgent(cfg, llmClient, gitClient, logger, workspaceDir)
	errorRCAAgent := NewErrorRCAAgent(cfg, llmClient, gitClient, logger, workspaceDir)
	performanceDebuggerAgent := NewPerformanceDebuggerAgent(cfg, llmClient, gitClient, logger, workspaceDir)
	codeFixerAgent := NewCodeFixerAgent(fixerClient, logger, workspaceDir, cfg)
	codeReviewAgent := NewCodeReviewAgent(cfg, reviewClient, logger, workspaceDir)

	return &OrchestratorAgent{
		name:                     "orchestrator_agent",
		description:              "Routes tasks to specialist agents for code analysis and fixing.",
		llmClient:                llmClient,
		config:                   cfg,
		gitClient:                gitClient,
		workspaceDir:             cfg.Analysis.WorkspaceDir,
		currentWorkingDir:        cfg.Analysis.WorkspaceDir, // Initialize with default workspace
		logger:                   logger,
		routerAgent:              routerAgent,
		codeAgent:                codeAgent,
		errorRCAAgent:            errorRCAAgent,
		performanceDebuggerAgent: performanceDebuggerAgent,
		codeFixerAgent:           codeFixerAgent,
		codeReviewAgent:          codeReviewAgent,
		fixerClient:              fixerClient,
	}
}

func (a *OrchestratorAgent) GetName() string {
	return a.name
}

func (a *OrchestratorAgent) SetLogger(logger *common.Logger) {
	a.logger = logger
	// Propagate logger to specialist agents
	if a.routerAgent != nil {
		a.routerAgent.logger = logger
	}
	if a.codeAgent != nil {
		a.codeAgent.SetLogger(logger)
	}
	if a.errorRCAAgent != nil {
		a.errorRCAAgent.SetLogger(logger)
	}
	if a.performanceDebuggerAgent != nil {
		a.performanceDebuggerAgent.SetLogger(logger)
	}
	if a.codeFixerAgent != nil {
		a.codeFixerAgent.logger = logger
	}
}

func (a *OrchestratorAgent) SetWorkspaceDir(workspaceDir string) {
	// If workspaceDir is empty (log-only analysis), keep using config default
	// but don't perform any file operations
	if workspaceDir == "" {
		a.workspaceDir = a.config.Analysis.WorkspaceDir
		a.logger.Log(common.EventAnalysisStart, "Using log-only analysis mode - file operations disabled", nil)
	} else {
		a.workspaceDir = workspaceDir
		// For local repos (no cloning), currentWorkingDir must also point to the repo.
		// For remote repos, updateWorkingDirectoryFromToolInvocations() will override this
		// after repo_clone sets the actual cloned path.
		a.currentWorkingDir = workspaceDir
	}

	// Recreate specialist agents with the new workspace directory
	a.codeAgent = NewCodeAgent(a.config, a.llmClient, a.gitClient, a.logger, a.workspaceDir)
	a.errorRCAAgent = NewErrorRCAAgent(a.config, a.llmClient, a.gitClient, a.logger, a.workspaceDir)
	a.performanceDebuggerAgent = NewPerformanceDebuggerAgent(a.config, a.llmClient, a.gitClient, a.logger, a.workspaceDir)
	a.codeFixerAgent = NewCodeFixerAgent(a.currentFixerClient(), a.logger, a.workspaceDir, a.config)
}

// currentFixerClient returns the fixer's (possibly tiered) client for the agent
// recreation sites — every recreation must use this, or the tier silently
// reverts to the run client.
func (a *OrchestratorAgent) currentFixerClient() *llm.Client {
	if a.fixerClient != nil {
		return a.fixerClient
	}
	return a.llmClient
}

func (a *OrchestratorAgent) GetNameAliases() []string {
	return []string{"orchestrator_agent"}
}

func (a *OrchestratorAgent) GetDescription() string {
	return a.description
}

func (a *OrchestratorAgent) Execute(ctx context.Context, request NBAgentRequest) (string, error) {
	// Store progress fields for use in sub-methods
	a.progressAnalysisId = request.ConversationId
	a.progressAccountId = request.AccountId

	// 1. Create SessionContext
	sessionCtx, err := a.createSessionContext(request)
	if err != nil {
		return "", fmt.Errorf("failed to create session context: %w", err)
	}

	// Thread the request mode into the planner context so submit_analysis can
	// validate the explore-mode contract (answer + citations) at the tool
	// level. The ReAct planner naturally retries on tool errors, giving the
	// LLM a chance to correct a malformed submission.
	ctx = tools.WithMode(ctx, request.EffectiveMode())

	// Thread the run's evidence trail alongside the mode so explore-mode
	// submission can back an answer whose citations the model omitted with the
	// files the tools actually read.
	if a.toolTracker != nil {
		ctx = tools.WithEvidence(ctx, a.toolTracker)
	}

	// 2. Call RouterAgent
	routeName, err := a.routerAgent.Execute(ctx, sessionCtx)
	if err != nil {
		// Default to code_agent if router fails
		routeName = "code_agent"
		a.logger.Log(common.EventStepFailure, "Router agent failed, defaulting to code_agent", map[string]any{"error": err})
	}

	// 3. Call specialist agent with retry for transient LLM failures
	// Note: Security queries are routed to error_rca which has all necessary tools including repo_clone
	var specialistResult string
	const maxSpecialistRetries = 1

	for attempt := 0; attempt <= maxSpecialistRetries; attempt++ {
		switch routeName {
		case "code_agent":
			if attempt == 0 {
				a.reportProgress("Running code analysis...")
			}
			specialistResult, err = a.codeAgent.Execute(ctx, sessionCtx)
		case "error_rca":
			if attempt == 0 {
				a.reportProgress("Running error root cause analysis...")
			}
			specialistResult, err = a.errorRCAAgent.Execute(ctx, sessionCtx)
		case "performance_debugger":
			if attempt == 0 {
				a.reportProgress("Running performance analysis...")
			}
			specialistResult, err = a.performanceDebuggerAgent.Execute(ctx, sessionCtx)
		default:
			if attempt == 0 {
				a.reportProgress("Running code analysis...")
			}
			a.logger.Log(common.EventStepFailure, fmt.Sprintf("Specialist agent '%s' not recognized, using code_agent as fallback.", routeName), nil)
			specialistResult, err = a.codeAgent.Execute(ctx, sessionCtx)
		}

		if err == nil {
			break
		}

		if attempt < maxSpecialistRetries && isTransientLLMError(err) {
			a.reportProgress(fmt.Sprintf("Retrying analysis (attempt %d)...", attempt+2))
			a.logger.Log(common.EventStepFailure, "Specialist agent failed with transient error, retrying", map[string]any{
				"attempt": attempt + 1,
				"error":   err.Error(),
				"agent":   routeName,
			})
			// No client-state reset needed: the next specialist Execute call
			// constructs a fresh ReActPlanner with its own per-Plan GenAISession.
			continue
		}

		break
	}

	if err != nil {
		return "", fmt.Errorf("specialist agent execution failed: %w", err)
	}

	// CRITICAL: Update working directory after specialist completes (e.g., after repo_clone)
	// This ensures CodeFixer uses the same working directory as the specialist agent
	a.updateWorkingDirectoryFromToolInvocations()

	// Parse specialist result with robust JSON extraction
	factsData, err := common.ExtractJSONFromLLMResponse(specialistResult, a.logger)
	if err != nil {
		a.logger.Log(common.EventStepFailure, "Failed to parse specialist result as JSON", map[string]any{"error": err, "result_preview": specialistResult[:min(200, len(specialistResult))]})
		return specialistResult, nil // Return raw result if parsing fails
	}

	// CRITICAL: Extract working directory from specialist result (ErrorRCA, code_agent, etc.)
	// This is a fallback if updateWorkingDirectoryFromToolInvocations() didn't find it
	if a.currentWorkingDir == "" {
		if workingDir, ok := factsData["working_directory"].(string); ok && workingDir != "" {
			a.logger.Log(common.EventStepComplete, "Updating orchestrator working directory from specialist factsData", map[string]any{
				"working_directory": workingDir,
				"specialist":        routeName,
			})
			a.SetWorkingDirectory(workingDir)
		}
	}

	// Report progress with actual analysis title
	if title, ok := factsData["title"].(string); ok && title != "" {
		a.reportProgress(fmt.Sprintf("Identified: %s", truncateProgress(title, 120)))
	} else {
		a.reportProgress("Analysis complete. Evaluating results...")
	}

	// 4. Decide what to do with the specialist result based on the request mode.
	//
	// In explore mode the orchestrator is read-only by contract — the specialist
	// answers the question, the fixer never runs, and the response is sanitized
	// of any fix-shaped fields the LLM may have populated opportunistically.
	//
	// In fix mode the specialist's `requires_fix` is the source of truth: a fix
	// runs only when it is true. The previous override that forced
	// `requires_fix=true` whenever RaisePR was set has been removed — it caused
	// the agent to invent fixes for read-only queries.
	mode := request.EffectiveMode()
	requiresFix, _ := factsData["requires_fix"].(bool)
	implementationInstructions := factsData["implementation_instructions"]
	analysisIncomplete, _ := factsData["analysis_incomplete"].(bool)
	incompleteReason, _ := factsData["incomplete_reason"].(string)

	gitDiffStr, _ := factsData["git_diff"].(string)
	a.logger.Log(common.EventStepComplete, "Specialist result parsed", map[string]any{
		"mode":                            mode,
		"requires_fix":                    requiresFix,
		"has_requires_fix_field":          factsData["requires_fix"] != nil,
		"has_implementation_instructions": implementationInstructions != nil,
		"raise_pr_requested":              request.RaisePR,
		"has_git_diff":                    gitDiffStr != "",
		"has_fixed_code":                  factsData["fixed_code"] != nil,
		"analysis_incomplete":             analysisIncomplete,
	})

	// Planner failure: forced-submit fallback fired because generateLLMSummary
	// errored, so requires_fix in factsData is a placeholder, not a real
	// determination. For fix-mode requests where the caller explicitly asked
	// for a PR, honoring the placeholder silently skips the fixer and surfaces
	// a misleading "no fix needed" result. Fail loudly instead so llm-server
	// (and the user) sees an actionable error rather than the off-topic
	// placeholder substituted later by the relevance-validator.
	if shouldFailIncompleteFixRequest(analysisIncomplete, mode, request) {
		a.logger.Log(common.EventStepFailure, "Specialist analysis incomplete - failing fix-mode request", map[string]any{
			"raise_pr_requested": request.RaisePR,
			"incomplete_reason":  incompleteReason,
		})
		return "", fmt.Errorf("specialist analysis incomplete: planner exhausted iterations before producing a structured fix (%s); re-run with a more focused query or higher react_max_iterations", incompleteReason)
	}

	if mode == ModeExplore {
		a.reportProgress("Analysis complete.")
		a.logger.Log(common.EventStepComplete, "Explore mode - skipping fixer and PR creation", map[string]any{
			"specialist_requires_fix": requiresFix,
			"raise_pr_requested":      request.RaisePR,
		})
		return sanitizeExploreResponse(specialistResult), nil
	}

	// In fix mode the only diff a response may carry is the one the fixer
	// computes from the checkout. Whatever the specialist put in git_diff is
	// model output that was never applied, so it is dropped here, before any of
	// the paths below can hand it back.
	specialistResult = dropModelWrittenDiff(factsData, specialistResult)

	// A fix-mode run that never got the repository on disk cannot have determined
	// anything about its contents. The specialist abstains in that situation
	// (requires_fix=false, caveats naming the access failure), and the branch
	// below would stamp that abstention as a no_op — which llm-server renders as
	// "the requested change is already present in the repository". That is the
	// exact opposite of the truth, it marks the resolution Success in the UI, and
	// it hides real credential/permission breakage indefinitely. Report the clone
	// failure as the failure it is, with the git error attached, so the caller
	// shows an actionable cause.
	if reason, failed := a.repoCloneFailure(); failed {
		a.reportProgress("Analysis failed — the repository could not be cloned.")
		a.logger.Log(common.EventStepFailure, "Repository never cloned - reporting failure instead of no-op", map[string]any{
			"reason":                  reason,
			"specialist_requires_fix": requiresFix,
			"raise_pr_requested":      request.RaisePR,
		})
		summary := "Repository could not be cloned, so no analysis of its contents was possible: " + reason
		// `null` unmarshals without error into a nil map, and writing to a nil
		// map panics — the specialist result is LLM output, so treat both the
		// parse error and the nil result as "start from an empty envelope".
		var resultData map[string]any
		if err := json.Unmarshal([]byte(specialistResult), &resultData); err != nil || resultData == nil {
			resultData = map[string]any{}
		}
		resultData["execution_status"] = ExecutionStatusFailed
		resultData["execution_summary"] = summary
		resultData["pr_creation_status"] = "skipped"
		resultData["pr_creation_reason"] = summary
		resultData["mode"] = mode
		if modifiedJSON, err := json.Marshal(resultData); err == nil {
			return string(modifiedJSON), nil
		}
		return "", fmt.Errorf("%s", summary)
	}

	if !requiresFix {
		a.reportProgress("Analysis complete — no code fix required.")
		a.logger.Log(common.EventStepComplete, "Skipping fixer agent and PR creation - requires_fix is false", map[string]any{
			"reason":             "Specialist agent did not indicate fix is required",
			"raise_pr_requested": request.RaisePR,
			"returning":          "specialist_result_directly",
		})

		// Stamp the terminal no-op regardless of RaisePR: a diff-only fix request
		// (raise_pr=false, how the event-analysis pipeline calls us) is just as
		// entitled to an unambiguous outcome as one that asked for a PR. Without
		// it the caller has to infer "no change needed" from the absence of a
		// git_diff, which is indistinguishable from a run that failed (#38488).
		// The analysis_incomplete case never reaches here — it fails above.
		var resultData map[string]any
		if err := json.Unmarshal([]byte(specialistResult), &resultData); err == nil && resultData != nil {
			resultData["execution_status"] = ExecutionStatusNoOp
			resultData["mode"] = mode
			// Only a specialist verdict is a finding about the file. Everything
			// else that lands here simply produced nothing, and saying the change
			// is already present would be inventing a result nobody reported.
			// Specialists that rewrite requires_fix set the basis themselves,
			// because only they still know what the model originally said. The
			// rest are judged here: a stated requires_fix=false is a verdict,
			// and an absent one is not.
			basis := resolveNoOpBasis(resultData, factsData)
			resultData[NoOpBasisKey] = basis
			if request.RaisePR {
				resultData["pr_creation_status"] = "skipped"
				resultData["pr_creation_reason"] = noOpReason(basis)
			}
			if modifiedJSON, err := json.Marshal(resultData); err == nil {
				return string(modifiedJSON), nil
			}
		}

		return withMode(specialistResult, mode), nil
	}

	// Verify the file actually exists in the cloned repo before running CodeFixer
	// Use currentWorkingDir (updated after repo_clone) which points to the actual repo,
	// not workspaceDir which is the parent temp directory.
	//
	// EXCEPTION: when implementation_instructions contains an action="write"
	// entry, the whole point is to CREATE a file that doesn't yet exist. The
	// historical existence-check was a hallucination guard for the
	// edit-only era; with write_file in CodeFixer's toolset, treating
	// "file doesn't exist" as a fatal precondition would block every
	// legitimate scaffolding instruction. Skip the gate in that case and
	// let the fixer's tool-level error handling deal with bad paths
	// (write_file rejects absolute paths and workspace escapes).
	//
	// SECOND EXCEPTION: a request may arrive with the diff it should apply, and
	// that diff may add the named file. The file is not on disk yet for the same
	// legitimate reason.
	workDir := a.currentWorkingDir
	if workDir == "" {
		workDir = a.workspaceDir
	}
	a.restoreUnpinnedFixCheckout(ctx, sessionCtx, workDir)
	filePath, _ := factsData["file_path"].(string)
	if namedFileMissing(factsData, sessionCtx.BaseDiff, workDir) {
		a.logger.Log(common.EventStepComplete, "Skipping CodeFixer - file_path does not exist in repo", map[string]any{
			"file_path":     filePath,
			"check_path":    repoRelativeFilePath(workDir, filePath),
			"workspace_dir": workDir,
		})

		// Report the skip on EVERY path, not just when a PR was wanted.
		//
		// Without this, a propose-mode caller (mode=fix, raise_pr=false —
		// the eager-fix flow and anything asking for a diff) gets back
		// requires_fix=true with fixed_code populated from
		// submit_analysis, an absent git_diff, and nothing saying the
		// fixer never ran. That reads as "a fix was produced" and is
		// indistinguishable from one. It took a benchmark and a log dig
		// to notice; execution_status makes it a field.
		// The nil check is load-bearing, not defensive noise: unmarshaling
		// the literal `null` succeeds and yields a nil map, and writing to
		// a nil map panics. A specialist returning "null" is unlikely but
		// entirely possible, and this branch now runs on every request
		// rather than only the raise_pr one, so the exposure is wider than
		// it was.
		var resultData map[string]any
		if err := json.Unmarshal([]byte(specialistResult), &resultData); err == nil && resultData != nil {
			resultData["execution_status"] = "skipped"
			resultData["execution_summary"] = fmt.Sprintf(
				"CodeFixer did not run: file_path %q was not found under the repository root. No changes were written and git_diff is empty; any fixed_code below is the specialist's proposal, not an applied change.",
				filePath)
			resultData["mode"] = mode
			if request.RaisePR {
				resultData["pr_creation_status"] = "skipped"
				resultData["pr_creation_reason"] = fmt.Sprintf("file_path does not exist in repository: %s", filePath)
			}
			if modifiedJSON, err := json.Marshal(resultData); err == nil {
				return string(modifiedJSON), nil
			}
		}

		return withMode(specialistResult, mode), nil
	}
	if instructionsRequireWrite(factsData) {
		a.logger.Log(common.EventStepComplete, "Bypassing file-exists precondition: implementation_instructions contain action=write", nil)
	} else if diffAddsFile(sessionCtx.BaseDiff, workDir, filePath) {
		a.logger.Log(common.EventStepComplete, "Bypassing file-exists precondition: the supplied diff creates the file", map[string]any{"file_path": filePath})
	}

	a.logger.Log(common.EventStepComplete, "Starting iterative fix-review process", map[string]any{"max_attempts": 3})

	// Pass RCA file observations to CodeFixer so it doesn't re-investigate the same files
	if a.toolTracker != nil {
		rcaObservations := a.extractRCAFileObservations()
		if rcaObservations != "" {
			factsData["_rca_file_observations"] = rcaObservations
			sessionCtx.AddToScratchpad("RCA-FileObservations", rcaObservations)
			a.logger.Log(common.EventStepComplete, "Passed RCA file observations to CodeFixer", map[string]any{
				"observation_length": len(rcaObservations),
			})
		}
	}

	// A prior diff for this same fix (propose-mode rerun) goes to the fixer as
	// an apply-and-adapt base — the specialist prompt carries it too, but the
	// fixer needs the hunks verbatim to edit against.
	if sessionCtx.BaseDiff != "" {
		factsData["_base_diff"] = sessionCtx.BaseDiff
	}

	if filePath, ok := factsData["file_path"].(string); ok && filePath != "" {
		a.reportProgress(fmt.Sprintf("Applying fix to %s...", filePath))
	} else {
		a.reportProgress("Applying code fix...")
	}

	// Hand the specialist's distilled knowledge (findings + verbatim citations)
	// to the fixer so it starts knowing what the RCA established instead of
	// re-investigating the codebase from step 1. Whichever specialist ran, its
	// ledger survives on its planner; SetSeedLedger merges are deduplicated.
	if a.codeFixerAgent != nil && a.codeFixerAgent.Planner != nil {
		for _, l := range []*planners.Ledger{
			a.codeAgent.Ledger(), a.errorRCAAgent.Ledger(), a.performanceDebuggerAgent.Ledger(),
		} {
			a.codeFixerAgent.Planner.SetSeedLedger(l)
		}
	}

	fixerResult, err := a.executeFixAndReviewLoop(ctx, sessionCtx, factsData)
	if err != nil {
		factsData["description"] = fmt.Sprintf("%s\n\nNote: Fix-review process failed: %v", factsData["description"], err)
		factsData["mode"] = mode
		fallbackJSON, _ := json.Marshal(factsData)
		return string(fallbackJSON), nil
	}

	// 5. Merge results - ensure git_diff is always preserved
	mergedData := a.mergeAgentResults(factsData, fixerResult)

	// 6. Handle PR creation if requested and changes were approved
	if request.RaisePR {
		shouldCreate, noChanges, reason := a.shouldCreatePR(mergedData)
		if shouldCreate {
			a.reportProgress("Creating pull request...")
			prInfo, err := a.createPullRequest(ctx, sessionCtx, mergedData)
			if errors.Is(err, errNoCommitsToPublish) {
				// Reaching here means a non-empty diff existed, so the fixer did
				// change the tree; failing to get those changes onto the branch is
				// a commit/push problem, not evidence that the repository already
				// held them. Report it as the failure it is rather than as a
				// terminal "already resolved".
				a.reportProgress("Analysis failed — the fix could not be committed.")
				a.logger.Log(common.EventStepFailure, "Fix produced a diff but no commits reached the branch", nil)
				mergedData["pr_creation_status"] = "failed"
				mergedData["pr_creation_reason"] = "The fix was applied to the working tree but no commits reached the fix branch, so no pull request could be opened."
				mergedData["execution_status"] = ExecutionStatusFailed
				mergedData["execution_summary"] = "The fix was applied to the working tree but no commits reached the fix branch, so no pull request could be opened."
			} else if err != nil {
				a.logger.Log(common.EventStepFailure, "Failed to create pull request", map[string]any{"error": err.Error()})
				mergedData["pr_creation_status"] = "failed"
				mergedData["pr_creation_reason"] = err.Error()
			} else {
				mergedData["fix_pr"] = prInfo
				mergedData["pr_creation_status"] = "success"
				if prURL, ok := prInfo["url"].(string); ok && prURL != "" {
					a.reportProgress(fmt.Sprintf("Pull request created: %s", prURL))
				} else {
					a.reportProgress("Pull request created successfully.")
				}
				a.logger.Log(common.EventStepComplete, "Successfully created pull request", map[string]any{"pr_url": prInfo["url"]})
			}
		} else {
			// PR creation was skipped - add reason to response
			a.logger.Log(common.EventStepComplete, "PR creation skipped", map[string]any{"reason": reason, "no_changes": noChanges})
			mergedData["pr_creation_status"] = "skipped"
			mergedData["pr_creation_reason"] = reason
			// An empty-diff skip is a terminal no-op (change already present), not a
			// failure. Stamp execution_status so the response carries an unambiguous
			// "already resolved" signal that the caller (llm-server) can act on
			// instead of re-dispatching. Review-rejection skips keep their status.
			if noChanges {
				mergedData["execution_status"] = ExecutionStatusNoOp
			}
		}
	}

	// Log the final result to verify git_diff is present
	a.logger.Log(common.EventStepComplete, "Final merged result", map[string]any{
		"has_git_diff":       mergedData["git_diff"] != nil,
		"has_fix_pr":         mergedData["fix_pr"] != nil,
		"raise_pr_requested": request.RaisePR,
	})

	// Transform mergedData to match SubmitAnalysisInput structure
	finalResponse := a.buildFinalResponse(mergedData)
	finalResponse["mode"] = ModeFix

	mergedJSON, _ := json.Marshal(finalResponse)

	return string(mergedJSON), nil
}

// errNoCommitsToPublish signals that the fix branch carries no commits, so there
// is nothing to open a PR for. It is only raised once a diff exists, so it means
// the commit step lost the change — the caller maps it to execution_status failed.
var errNoCommitsToPublish = errors.New("no commits on the fix branch")

// fixOnlyResponseFields lists keys that only make sense when the orchestrator
// has actually run the fixer / opened a PR. They are stripped from explore-mode
// responses so a read-only Q&A never leaks a stray diff or PR-shaped payload
// just because the LLM emitted one in submit_analysis.
var fixOnlyResponseFields = []string{
	"requires_fix",
	"fixed_code",
	"git_diff",
	"implementation_instructions",
	"alternative_fixes",
	"execution_status",
	"execution_summary",
	"files_modified",
	"verification_passed",
	"verification_details",
	"pr_info",
	"automated_fix_pr_info",
	"fix_pr",
	"pr_creation_status",
	"pr_creation_reason",
}

// sanitizeExploreResponse drops fix-only fields from a specialist's
// submit_analysis JSON. Unparseable input is returned untouched — the response
// already missed any sanitization the orchestrator could meaningfully do.
func sanitizeExploreResponse(specialistResult string) string {
	var data map[string]any
	if err := json.Unmarshal([]byte(specialistResult), &data); err != nil {
		return specialistResult
	}
	for _, key := range fixOnlyResponseFields {
		delete(data, key)
	}
	data["mode"] = ModeExplore
	out, err := json.Marshal(data)
	if err != nil {
		return specialistResult
	}
	return string(out)
}

// withMode parses a JSON object string and stamps the given mode onto it so
// downstream consumers see a consistent `mode` field on every orchestrator
// return path. Unparseable input passes through unchanged.
func withMode(jsonStr, mode string) string {
	var data map[string]any
	if err := json.Unmarshal([]byte(jsonStr), &data); err != nil {
		return jsonStr
	}
	data["mode"] = mode
	out, err := json.Marshal(data)
	if err != nil {
		return jsonStr
	}
	return string(out)
}

// buildFinalResponse transforms mergedData to match SubmitAnalysisInput structure
func (a *OrchestratorAgent) buildFinalResponse(mergedData map[string]any) map[string]any {
	response := make(map[string]any)

	// Map required fields with proper defaults
	if title, ok := mergedData["title"].(string); ok {
		response["title"] = title
	}
	if description, ok := mergedData["description"].(string); ok {
		response["description"] = description
	}
	if filePath, ok := mergedData["file_path"].(string); ok && filePath != "" {
		response["file_path"] = filePath
	}
	if lineNumber, ok := mergedData["line_number"]; ok {
		response["line_number"] = lineNumber
	}
	if errorMessage, ok := mergedData["error_message"].(string); ok && errorMessage != "" {
		response["error_message"] = errorMessage
	}
	if originalCode, ok := mergedData["original_code"].(string); ok && originalCode != "" {
		response["original_code"] = originalCode
	}
	if fixedCode, ok := mergedData["fixed_code"].(string); ok && fixedCode != "" {
		response["fixed_code"] = fixedCode
	}
	if gitDiff, ok := mergedData["git_diff"].(string); ok && gitDiff != "" {
		response["git_diff"] = gitDiff
	}
	if commits, ok := mergedData["commits"]; ok {
		response["commits"] = commits
	}
	if prList, ok := mergedData["pr_list"]; ok {
		response["pr_list"] = prList
	}

	// Map PR info from fix_pr field to automated_fix_pr_info
	if fixPR, ok := mergedData["fix_pr"].(map[string]any); ok {
		response["automated_fix_pr_info"] = fixPR
	}

	if requiresFix, ok := mergedData["requires_fix"].(bool); ok {
		response["requires_fix"] = requiresFix
	}

	// Map CodeFixer execution fields. When the fixer produced a diff but nothing
	// upstream stamped a status (the raise_pr=false path never reaches the PR
	// bookkeeping below), fall back to success so every fix-mode response carries
	// an outcome the caller can switch on rather than infer (#38488).
	if execStatus, ok := mergedData["execution_status"].(string); ok && execStatus != "" {
		response["execution_status"] = execStatus
	} else if gitDiff, _ := mergedData["git_diff"].(string); strings.TrimSpace(gitDiff) != "" {
		response["execution_status"] = ExecutionStatusSuccess
	}
	if execSummary, ok := mergedData["execution_summary"].(string); ok && execSummary != "" {
		response["execution_summary"] = execSummary
	}
	if filesModified, ok := mergedData["files_modified"]; ok {
		response["files_modified"] = filesModified
	}

	// Include PR creation status and reason
	if prStatus, ok := mergedData["pr_creation_status"].(string); ok && prStatus != "" {
		response["pr_creation_status"] = prStatus
	}
	if prReason, ok := mergedData["pr_creation_reason"].(string); ok && prReason != "" {
		response["pr_creation_reason"] = prReason
	}

	// Include RCA analysis details
	if rca, ok := mergedData["root_cause_analysis"].(string); ok && rca != "" {
		response["root_cause_analysis"] = rca
	}
	if confidence, ok := mergedData["confidence_score"].(string); ok && confidence != "" {
		response["confidence_score"] = confidence
	}

	// Include review details — critical for understanding why a fix was rejected
	if reviewData, ok := mergedData["review"].(map[string]any); ok {
		response["review"] = reviewData
	}

	// Include build verification results — shows lint/build pass/fail with command output
	if buildVerification, ok := mergedData["build_verification"].(map[string]any); ok {
		response["build_verification"] = buildVerification
	}

	// Include harness-run verification (tri-state: verified | unverified | failed,
	// with verbatim command evidence) — the honest verdict consumers must surface.
	if verification, ok := mergedData["verification"].(map[string]any); ok {
		response["verification"] = verification
	}

	// Include verification_passed from CodeFixer's submit_analysis
	if vp, ok := mergedData["verification_passed"]; ok {
		response["verification_passed"] = vp
	}

	// Build a human-readable failure_summary when the pipeline didn't produce a clean PR
	response["failure_summary"] = a.buildFailureSummary(response)

	return response
}

// buildFailureSummary produces a concise human-readable string explaining what went wrong
// when the pipeline didn't produce a clean PR. Returns empty string when everything succeeded.
func (a *OrchestratorAgent) buildFailureSummary(response map[string]any) string {
	// A no-op is a successful terminal outcome (the requested change is already
	// present), not a failure — never produce a failure summary for it.
	if execStatus, _ := response["execution_status"].(string); execStatus == ExecutionStatusNoOp {
		return ""
	}

	var reasons []string

	// Check PR creation outcome
	if prStatus, _ := response["pr_creation_status"].(string); prStatus != "" && prStatus != "success" {
		if prReason, _ := response["pr_creation_reason"].(string); prReason != "" {
			reasons = append(reasons, fmt.Sprintf("PR not created: %s", prReason))
		} else {
			reasons = append(reasons, fmt.Sprintf("PR status: %s", prStatus))
		}
	}

	// Check harness verification (tri-state) — failed carries verbatim evidence
	if verification, ok := response["verification"].(map[string]any); ok {
		if status, _ := verification["status"].(string); status == string(VerificationFailed) {
			evidence, _ := verification["evidence"].(string)
			evidence = truncateRuneSafe(evidence, 400)
			reasons = append(reasons, fmt.Sprintf("Build verification failed: %s", evidence))
		}
	}

	// Check review rejection
	if reviewData, ok := response["review"].(map[string]any); ok {
		if approved, ok := reviewData["approved"].(bool); ok && !approved {
			feedback, _ := reviewData["feedback"].(string)
			if feedback != "" {
				reasons = append(reasons, fmt.Sprintf("Review rejected: %s", feedback))
			}
			if issues, ok := reviewData["issues"].([]string); ok && len(issues) > 0 {
				reasons = append(reasons, fmt.Sprintf("Issues found: %s", strings.Join(issues, "; ")))
			}
			if syntaxErrs, ok := reviewData["syntax_errors"].([]string); ok && len(syntaxErrs) > 0 {
				reasons = append(reasons, fmt.Sprintf("Syntax errors: %s", strings.Join(syntaxErrs, "; ")))
			}
			if fmtIssues, ok := reviewData["formatting_issues"].([]string); ok && len(fmtIssues) > 0 {
				reasons = append(reasons, fmt.Sprintf("Formatting issues: %s", strings.Join(fmtIssues, "; ")))
			}
		}
	}

	// Check build verification failures
	if buildData, ok := response["build_verification"].(map[string]any); ok {
		if passed, ok := buildData["overall_passed"].(bool); ok && !passed {
			// Extract failed steps — handle both []map[string]any and []any (from JSON round-trip)
			var failedSteps []map[string]any
			if steps, ok := buildData["steps"].([]map[string]any); ok {
				failedSteps = steps
			} else if stepsAny, ok := buildData["steps"].([]any); ok {
				for _, s := range stepsAny {
					if sm, ok := s.(map[string]any); ok {
						failedSteps = append(failedSteps, sm)
					}
				}
			}
			for _, step := range failedSteps {
				isFailed := false
				if status, ok := step["status"].(string); ok && status == "failed" {
					isFailed = true
				} else if passed, ok := step["passed"].(bool); ok && !passed {
					isFailed = true
				}
				if isFailed {
					cmd, _ := step["command"].(string)
					errMsg, _ := step["error"].(string)
					output, _ := step["output"].(string)
					detail := errMsg
					if detail == "" {
						detail = output
					}
					if len(detail) > 200 {
						detail = detail[:200] + "..."
					}
					reasons = append(reasons, fmt.Sprintf("Build failed [%s]: %s", cmd, detail))
				}
			}
		}
	}

	// Check execution status
	if execStatus, _ := response["execution_status"].(string); execStatus == "failed" || execStatus == "partial_success" {
		if execSummary, _ := response["execution_summary"].(string); execSummary != "" {
			reasons = append(reasons, fmt.Sprintf("Fix execution: %s — %s", execStatus, execSummary))
		}
	}

	// No git diff means no changes were made
	if _, hasDiff := response["git_diff"].(string); !hasDiff {
		if requiresFix, ok := response["requires_fix"].(bool); ok && requiresFix {
			reasons = append(reasons, "No code changes were produced despite fix being required")
		}
	}

	if len(reasons) == 0 {
		return ""
	}
	return strings.Join(reasons, " | ")
}

func (a *OrchestratorAgent) reportProgress(text string) {
	common.SetProgress(a.progressAnalysisId, text)
}

func truncateProgress(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

func (a *OrchestratorAgent) createSessionContext(request NBAgentRequest) (*session.SessionContext, error) {
	repoCtx := &planners.RepositoryContext{
		InstructionFileMaxBytes: a.config.Agent.InstructionFileMaxBytes,
	}

	if request.QueryConfig != nil {
		if repoURL, ok := request.QueryConfig["repository_url"].(string); ok {
			repoCtx.URL = repoURL

			// Detect git provider from URL or use explicit override
			provider := gitprovider.DetectProvider(repoURL)
			if providerOverride, ok := request.QueryConfig["git_provider"].(string); ok && providerOverride != "" {
				provider = gitprovider.ParseProvider(providerOverride)
			}
			repoCtx.GitProvider = string(provider)

			// Extract repo identifier based on provider
			if provider == gitprovider.GitProviderGitLab {
				repoCtx.GitLabProject = a.extractGitLabProject(repoURL)
			} else {
				repoCtx.GitHubRepo = a.extractGitHubRepo(repoURL)
			}
		}
		if branch, ok := request.QueryConfig["branch"].(string); ok {
			repoCtx.Branch = branch
		}
		if commit, ok := request.QueryConfig["commit"].(string); ok {
			repoCtx.Commit = commit
		}
		if repoPath, ok := request.QueryConfig["repository_path"].(string); ok {
			// Only set LocalPath if it's a real path, not "agent-managed"
			if repoPath != "agent-managed" {
				repoCtx.LocalPath = repoPath
			}
		}
	}

	var initialLogs string
	var sessionCredentials *credentials.ResolvedCredentials
	if request.QueryConfig != nil {
		if logs, ok := request.QueryConfig["logs"].(string); ok {
			initialLogs = logs
		}
		// Extract credentials from QueryConfig for secure tool access
		if creds, ok := request.QueryConfig["credentials"].(*credentials.ResolvedCredentials); ok {
			sessionCredentials = creds
		}
	}

	// Detect monorepo structure
	repoCtx.DetectMonorepoStructure()

	// Strip quotes from EventID if present (sometimes passed with extra quotes from CLI)
	eventID := strings.Trim(request.EventId, `"'`)

	// Extract recommendation metadata from QueryConfig (similar to EventID)
	var recommendationID, accountID, workflowID, bee, beeDisplayName, beeRunID string
	if request.QueryConfig != nil {
		if recID, ok := request.QueryConfig["recommendation_id"].(string); ok {
			recommendationID = strings.Trim(recID, `"'`)
		}
		if accID, ok := request.QueryConfig["account_id"].(string); ok {
			accountID = strings.Trim(accID, `"'`)
		}
		if wfID, ok := request.QueryConfig["workflow_id"].(string); ok {
			workflowID = strings.Trim(wfID, `"'`)
		}
		bee, _ = request.QueryConfig["bee"].(string)
		beeDisplayName, _ = request.QueryConfig["bee_display_name"].(string)
		beeRunID, _ = request.QueryConfig["bee_run_id"].(string)
	}

	a.logger.Log(common.EventStepStart, "Creating SessionContext with EventID and RecommendationID", map[string]any{
		"raw_event_id":       request.EventId,
		"cleaned_event_id":   eventID,
		"has_event_id":       eventID != "",
		"recommendation_id":  recommendationID,
		"has_recommendation": recommendationID != "",
		"account_id":         accountID,
	})

	// Extract build configuration if provided
	var buildConfig *session.BuildConfig
	if request.QueryConfig != nil {
		if bc, ok := request.QueryConfig["build_config"]; ok {
			// Handle both typed and untyped (from JSON) build config
			switch v := bc.(type) {
			case *session.BuildConfig:
				buildConfig = v
			case map[string]any:
				buildConfig = &session.BuildConfig{}
				if s, ok := v["setup_command"].(string); ok {
					buildConfig.SetupCommand = s
				}
				if s, ok := v["lint_command"].(string); ok {
					buildConfig.LintCommand = s
				}
				if s, ok := v["build_command"].(string); ok {
					buildConfig.BuildCommand = s
				}
				if s, ok := v["test_command"].(string); ok {
					buildConfig.TestCommand = s
				}
			}
		}
	}

	originalQuery := strings.TrimSpace(request.OriginalQuery)
	task := strings.TrimSpace(request.Query)
	if originalQuery == "" {
		originalQuery = task
	}

	return &session.SessionContext{
		AnalysisID:       request.ConversationId, // Or generate a new one
		OriginalQuery:    originalQuery,
		Task:             task,
		InitialLogs:      initialLogs,
		RepoContext:      repoCtx,
		Credentials:      sessionCredentials, // Pass secure credentials to tools
		EventID:          eventID,
		RecommendationID: recommendationID,
		WorkflowID:       workflowID,
		Bee:              bee,
		BeeDisplayName:   beeDisplayName,
		BeeRunID:         beeRunID,
		AccountID:        accountID,
		BuildConfig:      buildConfig,
		Mode:             request.EffectiveMode(),
		BaseDiff:         request.BaseDiff,
		SkillsContext:    request.Skills,
		RunMemory:        planners.NewRunMemory(), // shared across all phases of this run; not persisted
	}, nil
}

// extractRCAFileObservations extracts file_view observations from the RCA tool tracker
// so CodeFixer doesn't need to re-read the same files the RCA already analyzed.
func (a *OrchestratorAgent) extractRCAFileObservations() string {
	if a.toolTracker == nil {
		return ""
	}

	invocations := a.toolTracker.GetInvocations()
	var observations strings.Builder
	observations.WriteString("=== FILES ALREADY EXAMINED BY RCA AGENT ===\n")
	seenFiles := make(map[string]bool)
	observationCount := 0

	for _, inv := range invocations {
		if inv.ToolName != "file_view" || inv.Status != "success" {
			continue
		}

		filePath, _ := inv.Input["file_path"].(string)
		if filePath == "" || seenFiles[filePath] {
			continue
		}
		seenFiles[filePath] = true

		fmt.Fprintf(&observations, "\n--- %s ---\n", filePath)
		if outputStr, ok := inv.Output.(string); ok {
			// Truncate to 2000 chars per file to keep context manageable
			if len(outputStr) > 2000 {
				outputStr = outputStr[:2000] + "\n[... truncated ...]"
			}
			observations.WriteString(outputStr)
			observations.WriteString("\n")
			observationCount++
		}
	}

	if observationCount == 0 {
		return ""
	}

	fmt.Fprintf(&observations, "\n=== %d files already examined - use this context instead of re-reading ===\n", observationCount)
	return observations.String()
}

// extractBuildVerificationResults scans tool tracker for CLI invocations that look like
// build/lint/test commands and extracts their pass/fail results for the reviewer.
// sinceStep filters to only include invocations after the given step number (0 = all).
func (a *OrchestratorAgent) extractBuildVerificationResults(sinceStep int) map[string]any {
	if a.toolTracker == nil {
		return nil
	}

	// Build/lint/test command patterns to look for
	buildPatterns := []string{
		"make lint", "make build", "make validate", "make check", "make test", "make fmt",
		"go build", "go vet", "go test", "golangci-lint",
		"npm run lint", "npm run build", "npm test", "npm run test",
		"poetry run black", "poetry run flake8", "poetry run mypy", "poetry run pytest",
		"pip install", "flake8", "black --check", "mypy",
		"yarn lint", "yarn build", "yarn test",
		"pnpm lint", "pnpm build", "pnpm test",
	}

	invocations := a.toolTracker.GetInvocationsSince(sinceStep)
	var buildSteps []map[string]any
	overallPassed := true

	for _, inv := range invocations {
		if inv.ToolName != "cli" {
			continue
		}

		// Check if the command matches a build/lint/test pattern
		command, _ := inv.Input["command"].(string)
		if command == "" {
			continue
		}

		isBuildCommand := false
		for _, pattern := range buildPatterns {
			if strings.Contains(strings.ToLower(command), strings.ToLower(pattern)) {
				isBuildCommand = true
				break
			}
		}

		if !isBuildCommand {
			continue
		}

		passed := inv.Status == "success"
		if !passed {
			overallPassed = false
		}

		// Extract output summary (truncate for context)
		outputSummary := ""
		if inv.Output != nil {
			if outStr, ok := inv.Output.(string); ok {
				if len(outStr) > 2000 {
					outputSummary = outStr[:2000] + "... [truncated]"
				} else {
					outputSummary = outStr
				}
			}
		}

		buildSteps = append(buildSteps, map[string]any{
			"command":  command,
			"status":   inv.Status,
			"passed":   passed,
			"duration": inv.Duration,
			"output":   outputSummary,
			"error":    inv.Error,
		})
	}

	if len(buildSteps) == 0 {
		return nil
	}

	return map[string]any{
		"overall_passed": overallPassed,
		"steps_run":      len(buildSteps),
		"steps":          buildSteps,
	}
}

// runGit executes a git command as an argv, never as a shell string, and returns its
// combined output.
//
// The CLI tool hands its command to `sh -c` whenever it spots a shell metacharacter,
// so any untrusted value interpolated into a command string is shell syntax waiting to
// happen. A repository URL built from an LLM's chain-of-thought reached
// `git push %s %s` that way and was word-split into stray refspecs and commands
// (#35703). Passing repository URLs and branch names as arguments removes the shell
// from the path entirely, and keeps the token-bearing push target out of the tool
// tracker and the model's observation stream.
func (a *OrchestratorAgent) runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	// Never block on an interactive credential prompt — fail instead.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// extractCLIOutput extracts the stdout string from a CLITool or GHTool response,
// trying Data["result"].Stdout, Data["stdout"], then Observation parsing.
func (a *OrchestratorAgent) extractCLIOutput(resp core.NBToolResponse) string {
	if data, ok := resp.Data.(map[string]any); ok {
		if res, ok := data["result"]; ok {
			// Struct pointer (in-process)
			if cliOutput, ok := res.(*tools.CLIOutput); ok && cliOutput.Stdout != "" {
				return strings.TrimSpace(cliOutput.Stdout)
			}
			// map[string]any after JSON round-trip (tracker/cache)
			if resMap, ok := res.(map[string]any); ok {
				if stdout, ok := resMap["stdout"].(string); ok && stdout != "" {
					return strings.TrimSpace(stdout)
				}
			}
		}
		if stdout, ok := data["stdout"].(string); ok {
			return strings.TrimSpace(stdout)
		}
	}
	if idx := strings.Index(resp.Observation, "Output:\n"); idx >= 0 {
		return strings.TrimSpace(resp.Observation[idx+len("Output:\n"):])
	}
	return ""
}

func (a *OrchestratorAgent) extractGitHubRepo(url string) string {
	if url == "" {
		return ""
	}

	if strings.Contains(url, "github.com/") {
		start := strings.Index(url, "github.com/") + len("github.com/")
		end := len(url)
		if idx := strings.Index(url[start:], ".git"); idx > 0 {
			end = start + idx
		}
		return url[start:end]
	} else if strings.Contains(url, "github.com:") {
		start := strings.Index(url, "github.com:") + len("github.com:")
		end := len(url)
		if idx := strings.Index(url[start:], ".git"); idx > 0 {
			end = start + idx
		}
		return url[start:end]
	}
	return ""
}

// extractGitLabProject extracts the project path from a GitLab URL
// Handles nested groups: gitlab.com/group/subgroup/project -> group/subgroup/project
func (a *OrchestratorAgent) extractGitLabProject(url string) string {
	if url == "" {
		return ""
	}

	// Remove .git suffix
	url = strings.TrimSuffix(url, ".git")

	// Handle HTTPS format: https://gitlab.com/group/subgroup/project
	if strings.Contains(url, "gitlab.com/") {
		start := strings.Index(url, "gitlab.com/") + len("gitlab.com/")
		return url[start:]
	}

	// Handle SSH format: git@gitlab.com:group/subgroup/project
	if strings.Contains(url, "gitlab.com:") {
		start := strings.Index(url, "gitlab.com:") + len("gitlab.com:")
		return url[start:]
	}

	// Handle self-hosted GitLab (look for common patterns)
	// Try to extract path after the host
	if strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") {
		// Parse URL and extract path
		parts := strings.SplitN(url, "://", 2)
		if len(parts) == 2 {
			hostAndPath := parts[1]
			slashIdx := strings.Index(hostAndPath, "/")
			if slashIdx > 0 {
				return hostAndPath[slashIdx+1:]
			}
		}
	}

	// Handle SSH format for self-hosted: git@host:path
	if strings.HasPrefix(url, "git@") {
		colonIdx := strings.Index(url, ":")
		if colonIdx > 0 {
			return url[colonIdx+1:]
		}
	}

	return ""
}

func (a *OrchestratorAgent) mergeAgentResults(agent1Facts map[string]any, agent2Result map[string]any) map[string]any {
	merged := make(map[string]any)

	for k, v := range agent1Facts {
		merged[k] = v
	}

	// DO NOT merge title/description from CodeFixer - ErrorRCA owns the analysis
	// CodeFixer should only provide execution status and technical details
	if origCode, ok := agent2Result["original_code"].(string); ok && origCode != "" {
		merged["original_code"] = origCode
	}
	if fixedCode, ok := agent2Result["fixed_code"].(string); ok && fixedCode != "" {
		merged["fixed_code"] = fixedCode
	}
	if gitDiff, ok := agent2Result["git_diff"].(string); ok && gitDiff != "" {
		merged["git_diff"] = gitDiff
	}
	if fixPR, ok := agent2Result["fix_pr"]; ok {
		merged["fix_pr"] = fixPR
	}

	// Add CodeFixer execution status fields
	if execStatus, ok := agent2Result["execution_status"].(string); ok && execStatus != "" {
		merged["execution_status"] = execStatus
	}
	if execSummary, ok := agent2Result["execution_summary"].(string); ok && execSummary != "" {
		merged["execution_summary"] = execSummary
	}
	if filesModified, ok := agent2Result["files_modified"]; ok {
		merged["files_modified"] = filesModified
	}
	// Verification/review outcomes ride on the fixer result; without copying them
	// here the response-assembly reads for these keys never see them.
	if verification, ok := agent2Result["verification"]; ok {
		merged["verification"] = verification
	}
	if review, ok := agent2Result["review"]; ok {
		merged["review"] = review
	}
	if buildVerification, ok := agent2Result["build_verification"]; ok {
		merged["build_verification"] = buildVerification
	}

	// Ensure all missing fields are preserved from specialist agent (agent1Facts)
	// These fields should come from the specialist agent, not the fixer agent
	if _, exists := merged["commits"]; !exists {
		if commits, ok := agent1Facts["commits"]; ok {
			merged["commits"] = commits
		}
	}
	if _, exists := merged["pr_list"]; !exists {
		if prList, ok := agent1Facts["pr_list"]; ok {
			merged["pr_list"] = prList
		}
	}
	if _, exists := merged["file_path"]; !exists {
		if filePath, ok := agent1Facts["file_path"]; ok {
			merged["file_path"] = filePath
		}
	}

	return merged
}

// executeFixAndReviewLoop implements iterative fix-review process with max 3 attempts
func (a *OrchestratorAgent) executeFixAndReviewLoop(ctx context.Context, sessionCtx *session.SessionContext, factsData map[string]any) (map[string]any, error) {
	maxAttempts := 3
	var lastFixerResult map[string]any
	var lastReviewResult ReviewResult
	var lastVerification *VerificationResult
	lastFailureEvidence := ""

	// Repository facts (module roots + verify commands) discovered once and shared
	// with every agent: the fixer historically guessed the build directory because
	// this guidance only traveled inside the specialist's repo_clone observation.
	if sessionCtx.RepoFacts == "" && a.currentWorkingDir != "" {
		if idx, err := tools.IndexRepository(a.currentWorkingDir); err == nil && idx != nil {
			sessionCtx.RepoFacts = idx.FormatFacts()
		}
	}

	// In-loop verification gate: harness verification runs when the fixer submits,
	// and a failure feeds the verbatim build evidence back into the SAME session —
	// no fresh loop, no rediscovery. Bounded: after maxInloopRejects the submit is
	// let through and the (still failed) verdict is handled honestly below.
	var inloopVerification *VerificationResult
	if a.config.Agent.HarnessVerify && a.config.Agent.InloopVerify && a.codeFixerAgent != nil && a.codeFixerAgent.Planner != nil {
		const maxInloopRejects = 3
		rejects := 0
		lastGateEvidence := ""
		a.codeFixerAgent.Planner.SetSubmitGate(func(_ map[string]any) (bool, string) {
			res := a.getFixVerifier().Verify(ctx, a.currentWorkingDir, sessionCtx.BuildConfig)
			inloopVerification = &res
			if res.Status != VerificationFailed {
				return false, ""
			}
			// Identical failure evidence means iterating cannot change the outcome
			// (an environmental or policy gate, not a code problem) — release the
			// submit for honest failure handling instead of burning retries.
			// Measured: an unpassable gate cost 56 calls / 814K tokens without this.
			evidence := res.Evidence()
			if evidence == lastGateEvidence {
				a.logger.Log(common.EventStepFailure, "Verification failed with identical evidence — releasing submit; retrying cannot help", nil)
				return false, ""
			}
			lastGateEvidence = evidence
			rejects++
			if rejects >= maxInloopRejects {
				a.logger.Log(common.EventStepFailure, "In-loop verification still failing — releasing submit for honest failure handling", map[string]any{
					"rejects": rejects,
				})
				return false, ""
			}
			return true, "BUILD VERIFICATION FAILED (harness-run). Fix the errors below and submit again — iterate on your current changes, do NOT start over.\n\n" + res.Evidence()
		})
		defer a.codeFixerAgent.Planner.SetSubmitGate(nil)
	}

	attemptsRun := 0
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		attemptsRun = attempt
		if attempt > 1 {
			a.reportProgress(fmt.Sprintf("Reworking fix (attempt %d/%d)...", attempt, maxAttempts))
		}
		a.logger.Log(common.EventStepStart, fmt.Sprintf("Fix-review attempt %d/%d", attempt, maxAttempts), nil)

		// Record baseline step count so build verification only considers THIS attempt's invocations
		var baselineStep int
		if a.toolTracker != nil {
			baselineStep = a.toolTracker.GetCurrentStepCount()
		}

		// Run CodeFixer - check if revert is needed for this attempt
		var fixerResult map[string]any
		var err error

		// Check if review feedback is available
		reviewFeedback, hasFeedback := factsData["_review_feedback"].(string)
		useRevert, shouldRevert := factsData["_use_revert"].(bool)

		if hasFeedback && reviewFeedback != "" {
			if a.config.Agent.HarnessVerify {
				// Iterate forward on the current working tree with verbatim feedback.
				// Blind revert-and-rework made every retry rediscover the previous
				// attempt's edits from scratch — the dominant fix-mode token waste.
				a.logger.Log(common.EventStepStart, "Executing CodeFixer with FEEDBACK workflow (iterate-forward)", map[string]any{
					"attempt": attempt,
				})
				fixerResult, err = a.codeFixerAgent.ExecuteWithFeedback(ctx, sessionCtx, factsData, reviewFeedback)
			} else if shouldRevert && useRevert {
				a.logger.Log(common.EventStepStart, "Executing CodeFixer with REVERT workflow", map[string]any{
					"attempt":  attempt,
					"feedback": reviewFeedback,
				})
				fixerResult, err = a.codeFixerAgent.ExecuteWithRevert(ctx, sessionCtx, factsData, reviewFeedback)
			} else {
				a.logger.Log(common.EventStepStart, "Executing CodeFixer with FEEDBACK workflow", map[string]any{
					"attempt":  attempt,
					"feedback": reviewFeedback,
				})
				fixerResult, err = a.codeFixerAgent.ExecuteWithRevert(ctx, sessionCtx, factsData, reviewFeedback)
			}
			// Clear the revert flag for next iteration
			delete(factsData, "_use_revert")
		} else {
			// Normal workflow (first attempt, no feedback)
			a.logger.Log(common.EventStepStart, "Executing CodeFixer with normal workflow", map[string]any{
				"attempt":      attempt,
				"has_feedback": false,
			})
			fixerResult, err = a.codeFixerAgent.Execute(ctx, sessionCtx, factsData)
		}

		if err != nil {
			return nil, fmt.Errorf("fixer attempt %d failed: %w", attempt, err)
		}
		lastFixerResult = fixerResult

		// --- FIX COMPLETENESS VALIDATION ---
		// Check if the fixer executed a substantive portion of the instructions.
		// Prevents partial fixes (e.g., only adding imports without implementing logic).
		if execStatus, ok := fixerResult["execution_status"].(string); ok && execStatus == "partial_success" {
			a.logger.Log(common.EventStepFailure, "Fixer reported partial_success — some instructions were skipped", map[string]any{
				"attempt":          attempt,
				"execution_status": execStatus,
			})
		}
		a.validateFixCompleteness(fixerResult, factsData, attempt)

		// Verify the fix. With harness_verify on, the harness itself builds the
		// modules the diff touched (deterministic command, verbatim output) — the
		// LLM neither runs nor grades verification. Legacy path: reconstruct a
		// verdict by pattern-matching the fixer's cli history.
		a.reportProgress("Verifying build...")
		var harnessVerification *VerificationResult
		if a.config.Agent.HarnessVerify {
			var res VerificationResult
			if inloopVerification != nil {
				// The submit gate already built this attempt's tree — reuse the verdict
				// instead of paying for a second identical build.
				res = *inloopVerification
				inloopVerification = nil
			} else {
				res = a.getFixVerifier().Verify(ctx, a.currentWorkingDir, sessionCtx.BuildConfig)
			}
			harnessVerification = &res
			fixerResult["verification"] = res.ToMap()
			a.logger.Log(common.EventStepComplete, "Harness verification result", map[string]any{
				"attempt": attempt,
				"status":  string(res.Status),
				"steps":   len(res.Steps),
				"reason":  res.Reason,
			})
		} else if buildVerification := a.extractBuildVerificationResults(baselineStep); buildVerification != nil {
			// Let the LLM's own verification judgment take precedence over tool-tracker pattern matching.
			// The LLM ran the commands, saw retries succeed/fail, and reported its conclusion via submit_analysis.
			// extractBuildVerificationResults uses simplistic "any failure = overall fail" logic which doesn't
			// account for the LLM's retry pattern (e.g., narrow scope fails → broad scope succeeds).
			trackerPassed := buildVerification["overall_passed"]
			if llmVerification, ok := fixerResult["verification_passed"].(bool); ok {
				buildVerification["overall_passed"] = llmVerification
				a.logger.Log(common.EventStepComplete, "Using LLM verification_passed as source of truth", map[string]any{
					"llm_verification_passed": llmVerification,
					"tracker_overall_passed":  trackerPassed,
					"steps_run":               buildVerification["steps_run"],
				})
			}
			fixerResult["build_verification"] = buildVerification
			a.logger.Log(common.EventStepComplete, "Build verification results extracted", map[string]any{
				"overall_passed": buildVerification["overall_passed"],
				"steps_run":      buildVerification["steps_run"],
			})
		} else {
			// LLM didn't run build verification — CodeReview will proceed with LLM-based review only
			a.logger.Log(common.EventStepComplete, "No build verification detected from LLM — CodeReview will use LLM-based review", map[string]any{"attempt": attempt})
		}

		// Extract git diff for review
		gitDiff, _ := fixerResult["git_diff"].(string)
		if gitDiff == "" {
			execStatus, _ := fixerResult["execution_status"].(string)
			targetFile, _ := factsData["file_path"].(string)
			summary := emptyDiffFailureSummary(targetFile, execStatus)

			a.logger.Log(common.EventStepFailure, "Empty diff from fixer", map[string]any{
				"attempt":           attempt,
				"execution_status":  execStatus,
				"execution_summary": fixerResult["execution_summary"],
			})

			// Retry while attempts remain. The old gate keyed on the fixer
			// *admitting* failure, so a fixer that believed it had succeeded burned
			// none of its retries and the run ended on attempt 1 of 3.
			if attempt < maxAttempts {
				factsData["_review_feedback"] = fmt.Sprintf(
					"Previous attempt produced no code changes. %s Re-examine the target file and apply the fix with the replace or write_file tool — reporting the edit without calling the tool changes nothing on disk.",
					summary,
				)
				continue
			}

			// Guard against a nil result map (a fixer that returned no data): writing
			// to a nil map panics.
			if lastFixerResult == nil {
				lastFixerResult = map[string]any{}
			}
			lastFixerResult["execution_status"] = ExecutionStatusFailed
			// Overwrite rather than only filling a blank: the fixer's own summary
			// describes edits that produced no diff, and api-server surfaces
			// execution_summary as the cause, so propagating it puts a claim that the
			// change was applied in front of the user as the failure reason.
			lastFixerResult["execution_summary"] = summary
			break
		}

		// Convergence guard: if this attempt reproduced a diff a previous attempt
		// already produced (and which review then rejected), retrying is futile — the
		// revert→redo loop is the dominant fix-mode waste (measured ~30% identical
		// re-applied edits). Stop and surface the best result instead of burning the
		// remaining attempts on the same rejected change.
		if prior := sessionCtx.RunMemory.RecordFixAttempt(gitDiff, attempt); prior > 0 {
			a.logger.Log(common.EventStepComplete, "Fix loop did not converge — attempt reproduced a previously-rejected diff; stopping", map[string]any{
				"attempt":       attempt,
				"prior_attempt": prior,
				"max_attempts":  maxAttempts,
			})
			break
		}

		// Harness-verify path: verification drives iteration; review is advisory.
		if harnessVerification != nil {
			lastVerification = harnessVerification
			if harnessVerification.Status == VerificationFailed {
				// Same evidence as the previous attempt: the failure is invariant to
				// the fixer's changes — stop and report honestly instead of paying
				// for another attempt that cannot alter the verdict.
				evidence := harnessVerification.Evidence()
				if evidence == lastFailureEvidence {
					a.logger.Log(common.EventStepFailure, "Verification failed with identical evidence across attempts — stopping", map[string]any{
						"attempt": attempt,
					})
					break
				}
				lastFailureEvidence = evidence
				if attempt < maxAttempts {
					feedback := "BUILD VERIFICATION FAILED (harness-run). Fix the errors below — do NOT start over; iterate on your current changes.\n\n" + harnessVerification.Evidence()
					sessionCtx.AddToScratchpad("HarnessVerifier", feedback)
					factsData["_review_feedback"] = feedback
					a.logger.Log(common.EventStepFailure, "Harness verification failed — iterating with verbatim evidence", map[string]any{
						"attempt": attempt,
					})
					continue
				}
				// Attempts exhausted: stop loudly. The result is returned marked
				// failed with the real build evidence — never "accepted anyway".
				a.logger.Log(common.EventStepFailure, "Harness verification failed on final attempt — returning result marked failed", map[string]any{
					"attempt": attempt,
				})
				break
			}
			// Verified (or explicitly unverified): run LLM review once as ADVISORY.
			// Findings are attached for the PR body; they never reject, revert, or
			// trigger another attempt.
			a.reportProgress("Running code review (advisory)...")
			advisoryReview, revErr := a.codeReviewAgent.Execute(ctx, sessionCtx, fixerResult, gitDiff, attempt)
			if revErr != nil {
				a.logger.Log(common.EventStepFailure, "Advisory review errored — continuing with verified fix", map[string]any{
					"attempt": attempt,
					"error":   revErr.Error(),
				})
			} else {
				advisoryReview.RequiresRevert = false // advisory: never destructive
				lastReviewResult = advisoryReview
			}
			break
		}

		// Run ReviewAgent
		a.reportProgress("Running code review...")
		reviewResult, err := a.codeReviewAgent.Execute(ctx, sessionCtx, fixerResult, gitDiff, attempt)
		if err != nil {
			a.logger.Log(common.EventStepFailure, "Review agent failed with error", map[string]any{"attempt": attempt, "error": err.Error()})
			// Record the failure so shouldCreatePR can see review was attempted but crashed
			lastReviewResult = ReviewResult{
				Approved: false,
				Feedback: fmt.Sprintf("Review agent error: %s", err.Error()),
				Attempt:  attempt,
			}
			break
		}
		lastReviewResult = reviewResult

		// Check if approved
		if reviewResult.Approved {
			a.logger.Log(common.EventStepComplete, "Changes approved by reviewer", map[string]any{
				"attempt":    attempt,
				"confidence": reviewResult.Confidence,
			})
			break // Success!
		}

		// If not approved and we have more attempts, handle feedback and retries
		if attempt < maxAttempts {
			feedback := fmt.Sprintf("ATTEMPT %d REJECTED: %s", attempt, reviewResult.Feedback)
			sessionCtx.AddToScratchpad("ReviewAgent", feedback)

			// Log detailed review results for debugging
			a.logger.Log(common.EventStepFailure, "Changes rejected - analyzing feedback for retry strategy", map[string]any{
				"attempt":           attempt,
				"feedback":          reviewResult.Feedback,
				"issues":            reviewResult.Issues,
				"syntax_errors":     reviewResult.SyntaxErrors,
				"formatting_issues": reviewResult.FormattingIssues,
				"requires_revert":   reviewResult.RequiresRevert,
			})

			// Decide whether to revert or just rework based on review result
			if reviewResult.RequiresRevert {
				a.logger.Log(common.EventStepStart, "Review indicates REVERT needed - using revert workflow", map[string]any{
					"attempt":       attempt,
					"revert_reason": reviewResult.Feedback,
				})
				// Use CodeFixerAgent with revert for next attempt
				factsData["_use_revert"] = true
				factsData["_review_feedback"] = reviewResult.Feedback
			} else {
				a.logger.Log(common.EventStepStart, "Review indicates corrections needed - using iterative workflow", map[string]any{
					"attempt":  attempt,
					"feedback": reviewResult.Feedback,
				})
				// Add detailed feedback for next iteration
				factsData["_review_feedback"] = reviewResult.Feedback
			}
		} else {
			a.logger.Log(common.EventStepFailure, "Max attempts reached - accepting final fix", map[string]any{
				"final_attempt":  attempt,
				"final_feedback": reviewResult.Feedback,
			})
		}
	}

	// Honest terminal state (harness-verify path): the tri-state verification
	// verdict — not the advisory review — decides how the result is reported.
	if a.config.Agent.HarnessVerify {
		if lastVerification != nil && lastVerification.Status == VerificationFailed {
			lastFixerResult["execution_status"] = "failed"
			lastFixerResult["execution_summary"] = fmt.Sprintf(
				"Fix applied but harness build verification FAILED after %d attempt(s). Evidence:\n%s",
				attemptsRun, lastVerification.Evidence(),
			)
		}
	} else if lastReviewResult.Attempt > 0 && !lastReviewResult.Approved {
		// Legacy path: ensure result reflects actual state when review was not approved
		lastFixerResult["execution_status"] = "failed"
		lastFixerResult["execution_summary"] = fmt.Sprintf(
			"Fix applied but rejected by code review after %d attempt(s). Last feedback: %s",
			lastReviewResult.Attempt, lastReviewResult.Feedback,
		)
	}

	// Add review information to final result
	if lastReviewResult.Attempt > 0 {
		lastFixerResult["review"] = map[string]any{
			"approved":          lastReviewResult.Approved,
			"feedback":          lastReviewResult.Feedback,
			"attempt":           lastReviewResult.Attempt,
			"confidence":        lastReviewResult.Confidence,
			"issues":            lastReviewResult.Issues,
			"syntax_errors":     lastReviewResult.SyntaxErrors,
			"formatting_issues": lastReviewResult.FormattingIssues,
			"required_revert":   lastReviewResult.RequiresRevert,
			"build_verified":    lastReviewResult.BuildVerified,
		}
	}

	return lastFixerResult, nil
}

// ExecutionStatusNoOp marks a terminal, successful "no change required" outcome:
// the requested fix is already present in the repository, so the agent
// intentionally produced no diff and created no PR. It is distinct from a
// failure — the pipeline ran to completion and the result is correct.
//
// In the standard fix flow only the specialist may reach this verdict, by reading
// the file and returning requires_fix=false. An empty diff from the fixer is not
// eligible: by then the specialist has already said a change is needed, so the
// honest reading is that the fix failed to land, not that it was there all along.
//
// A specialist run that produced no implementation instructions also lands here,
// because there is nothing to hand the fixer. That is not the same finding, and
// NoOpBasisKey says which of the two happened. Read it before telling anyone the
// change is already present.
const ExecutionStatusNoOp = "no_op"

// resolveNoOpBasis works out why a run ended with no change. Specialists that
// rewrite requires_fix record the basis themselves, because only they still know
// what the model originally said. For the rest, a stated requires_fix=false is a
// verdict about the file and an absent one is not, so silence is never read as
// agreement.
func resolveNoOpBasis(resultData, factsData map[string]any) string {
	if basis, _ := resultData[NoOpBasisKey].(string); basis != "" {
		return basis
	}
	if stated, _ := factsData["requires_fix_stated"].(bool); stated {
		return NoOpBasisSpecialistVerdict
	}
	return NoOpBasisNoInstructions
}

// noOpReason is what the caller is told. Only a verdict earns the claim that the
// change is already in place; anything else says plainly that nothing was
// established, so no one downstream treats silence as confirmation.
func noOpReason(basis string) string {
	if basis == NoOpBasisSpecialistVerdict {
		return "No code change required — the specialist determined the requested change is already present / no fix is needed."
	}
	return "No pull request was created: the analysis finished without proposing a change. This does not mean the change is already present — the requested values were not confirmed against the target file."
}

// NoOpBasisKey carries why a run ended in ExecutionStatusNoOp.
const NoOpBasisKey = "no_op_basis"

const (
	// NoOpBasisSpecialistVerdict means the specialist looked and said no change
	// is needed. Only this basis supports telling the user the change is
	// already present.
	NoOpBasisSpecialistVerdict = "specialist_verdict"
	// NoOpBasisNoInstructions means the run finished without anything to act on,
	// so no judgement about the file was ever made. Nothing can be concluded
	// about what the file contains.
	NoOpBasisNoInstructions = "no_implementation_instructions"
)

// ExecutionStatusSuccess marks a fix-mode run that produced a diff. The fixer
// already emits it on the PR path; buildFinalResponse falls back to it so a
// diff-only run (raise_pr=false) is never returned without an outcome.
const ExecutionStatusSuccess = "success"

// ExecutionStatusFailed marks a run that could not do its job. Callers
// (llm-server, then api-server's resolution bookkeeping) treat anything that is
// neither "success" nor "no_op" as a failure and surface execution_summary as
// the cause, so the summary must name what actually broke.
const ExecutionStatusFailed = "failed"

// emptyDiffFailureSummary states what an empty fixer diff actually means, for the
// one situation that can produce it: the fixer ran and the working tree came back
// unchanged.
//
// This is never "the change is already present". Reaching the fixer at all means
// the specialist — the only agent that read the file — returned requires_fix=true.
// Had the file already held the requested change, the specialist would have said
// so and the run would have ended as a no-op before the fixer was invoked. So an
// empty diff here means the fix did not get written, and reporting it as a
// completed change is what closed a live recommendation with the target file
// untouched.
//
// Deciding this from tool invocations was tried and abandoned: a successful call
// to an edit tool does not mean bytes were written. replace serves action="verify"
// under the same tool name and returns success after only reading, and its
// LLM self-correction path returns success with "no changes required" — so the
// evidence keeps meaning less than it appears to, in the same direction every
// time. The fixer's own execution_status is no better; a fixer that never edited
// still reports success and narrates the edits it did not make.
func emptyDiffFailureSummary(filePath, fixerStatus string) string {
	target := filePath
	if target == "" {
		target = "the target file"
	}
	summary := fmt.Sprintf(
		"No change reached %s: the fixer ran but left the working tree unchanged, so nothing was written and no pull request could be raised. Any summary of edits it reported describes work that did not happen.", target)
	if fixerStatus != "" {
		summary += fmt.Sprintf(" The fixer reported %q.", fixerStatus)
	}
	return summary
}

// shouldCreatePR determines if a PR should be created based on review results and changes.
// Returns (shouldCreate, noChanges, reason): noChanges is true only when the empty diff
// is a terminal no-op (the change is already present), false for review rejection and
// for a fixer that produced nothing.
func (a *OrchestratorAgent) shouldCreatePR(mergedData map[string]any) (bool, bool, string) {
	// Check if there are actual changes
	gitDiff, hasChanges := mergedData["git_diff"].(string)
	if !hasChanges || gitDiff == "" {
		// Honor the status the run already carries rather than re-deriving a verdict
		// here. Calling every empty diff "already present" is what let a fixer that
		// never edited anything be reported as a completed change.
		status, _ := mergedData["execution_status"].(string)
		reason, _ := mergedData["execution_summary"].(string)
		if reason == "" {
			reason = "No code changes were produced, so there is nothing to apply."
		}
		// Only an explicit no-op verdict counts. An empty diff that reached here
		// unclassified is an unknown, and an unknown must not be reported as a
		// completed change.
		noChanges := status == ExecutionStatusNoOp
		a.logger.Log(common.EventStepComplete, "No changes to create PR for", map[string]any{
			"execution_status": status,
			"no_op":            noChanges,
		})
		return false, noChanges, reason
	}

	// Harness-verified path: the tri-state verification verdict governs. A failed
	// verification blocks the PR with its real build evidence; "unverified" allows
	// the PR (the verification section in the body states it honestly); advisory
	// review findings never block.
	if verification, ok := mergedData["verification"].(map[string]any); ok {
		if status, _ := verification["status"].(string); status == string(VerificationFailed) {
			evidence, _ := verification["evidence"].(string)
			reason := "Build verification failed"
			if evidence != "" {
				reason = fmt.Sprintf("%s: %s", reason, evidence)
			}
			a.logger.Log(common.EventStepFailure, "PR creation blocked - harness verification failed", nil)
			return false, false, reason
		}
		return true, false, ""
	}

	// Check review results if available
	if reviewData, hasReview := mergedData["review"].(map[string]any); hasReview {
		if approved, ok := reviewData["approved"].(bool); ok && !approved {
			reason := "Changes not approved by code reviewer"
			if feedback, ok := reviewData["feedback"].(string); ok {
				reason = fmt.Sprintf("%s: %s", reason, feedback)
			}
			a.logger.Log(common.EventStepFailure, "PR creation blocked - changes not approved by reviewer", map[string]any{
				"feedback": reviewData["feedback"],
			})
			return false, false, reason
		}
	}

	return true, false, ""
}

// createPullRequest creates a PR with the changes and NudgeBee branding
func (a *OrchestratorAgent) createPullRequest(ctx context.Context, sessionCtx *session.SessionContext, mergedData map[string]any) (map[string]any, error) {
	// Extract necessary information
	filePath, _ := mergedData["file_path"].(string)
	title, _ := mergedData["title"].(string)
	description, _ := mergedData["description"].(string)
	gitDiff, _ := mergedData["git_diff"].(string)

	a.logger.Log(common.EventStepStart, "Creating pull request with SessionContext", map[string]any{
		"has_session_ctx": sessionCtx != nil,
		"event_id":        sessionCtx.EventID,
		"title":           title,
	})

	if gitDiff == "" {
		return nil, fmt.Errorf("no git diff available for PR creation")
	}

	// --- PR DEDUPLICATION CHECK (DISABLED) ---
	// TODO: Re-enable when we have smarter duplicate detection that considers:
	// - Same CVE/issue being fixed (not just file overlap)
	// - PR title/description similarity
	// - Actual code change comparison
	// Current implementation only checks file overlap which causes false positives
	// when different issues affect the same file (e.g., two different CVEs in same Dockerfile)
	//
	// modifiedFiles := a.extractModifiedFiles(mergedData)
	// if len(modifiedFiles) > 0 {
	// 	if existingPRURL, isDuplicate := a.checkExistingPRs(ctx, sessionCtx, modifiedFiles); isDuplicate {
	// 		a.logger.Log(common.EventStepComplete, "Skipping PR creation — duplicate detected", map[string]any{
	// 			"existing_pr_url": existingPRURL,
	// 			"modified_files":  modifiedFiles,
	// 		})
	// 		return map[string]any{
	// 			"url":               existingPRURL,
	// 			"pr_url":            existingPRURL,
	// 			"status":            "skipped_duplicate",
	// 			"message":           fmt.Sprintf("PR creation skipped: an existing open PR already modifies the same files. See: %s", existingPRURL),
	// 			"files_modified":    modifiedFiles,
	// 			"duplicate_of":      existingPRURL,
	// 			"title":             title,
	// 			"branch_name":       "",
	// 			"pr_description":    description,
	// 			"formatted_pr_body": "",
	// 		}, nil
	// 	}
	// }

	// Analyze recent commits and PRs/MRs to match patterns
	recentCommits := a.analyzeRecentCommits()
	recentPRs := a.analyzeRecentPRs(sessionCtx)

	// Use LLM to intelligently detect the best commit pattern based on repository context and fix content
	detectedPattern := a.detectCommitPattern(ctx, recentCommits, recentPRs, title, description, sessionCtx.SkillsContext)

	// Apply pattern to title if not already present
	formattedTitle := a.applyPatternToTitle(title, detectedPattern)

	a.logger.Log(common.EventStepComplete, "Applied LLM-detected repository pattern to PR title", map[string]any{
		"original_title":   title,
		"formatted_title":  formattedTitle,
		"pattern":          detectedPattern,
		"detection_method": "llm",
	})

	// Use repository helper to find the actual git repository directory
	// Must use currentWorkingDir (updated after repo_clone), not workspaceDir (static init value)
	repoHelper := tools.NewRepositoryHelper()
	actualRepoDir := repoHelper.FindRepositoryDirectoryFromBase(a.currentWorkingDir)

	a.logger.Log(common.EventStepStart, "Generating NudgeBee-branded PR description", map[string]any{
		"has_session_ctx": sessionCtx != nil,
		"event_id":        sessionCtx.EventID,
		"repo_path":       actualRepoDir,
	})

	// Generate NudgeBee-branded PR description
	brandedDescription := a.generateNudgeBeePRDescription(ctx, description, sessionCtx, actualRepoDir, formattedTitle, gitDiff, filePath, formattedTitle)

	// State the verification verdict honestly in the PR body — reviewers must know
	// whether the change was build-verified, and see the evidence if it wasn't.
	if section := verificationPRSection(mergedData["verification"]); section != "" {
		brandedDescription += section
	}

	// Generate intelligent branch name based on formatted title
	branchName := a.generateBranchName(ctx, formattedTitle, sessionCtx.SkillsContext)

	// Create new branch and push changes using CLI tool
	cliTool := tools.NewCLITool(a.currentWorkingDir)

	// Resolve the base branch BEFORE creating the fix branch (after checkout -b, HEAD changes).
	// Prefer the branch from the session context; fall back to the currently checked-out branch.
	// Reject SHA-shaped values — `gh pr create --base <SHA>` fails with "Base ref must be a branch".
	baseBranch := ""
	if sessionCtx.RepoContext != nil && sessionCtx.RepoContext.Branch != "" && !looksLikeGitSHA(sessionCtx.RepoContext.Branch) {
		baseBranch = sessionCtx.RepoContext.Branch
	}
	if baseBranch == "" || baseBranch == "HEAD" {
		headResult := cliTool.Execute(ctx, map[string]any{
			"command":           "git rev-parse --abbrev-ref HEAD",
			"working_directory": actualRepoDir,
		})
		if headResult.Status == "success" {
			if parsed := a.extractCLIOutput(headResult); parsed != "" {
				baseBranch = parsed
			}
		}
	}

	// Detached HEAD (worktree with --detach) returns literal "HEAD".
	// Resolve the remote's default branch instead.
	if baseBranch == "" || baseBranch == "HEAD" {
		defaultResult := cliTool.Execute(ctx, map[string]any{
			"command":           "git symbolic-ref refs/remotes/origin/HEAD --short",
			"working_directory": actualRepoDir,
		})
		if defaultResult.Status == "success" {
			parsed := a.extractCLIOutput(defaultResult)
			parsed = strings.TrimPrefix(parsed, "origin/")
			if parsed != "" {
				baseBranch = parsed
			}
		}
	}

	// Final fallback
	if baseBranch == "" || baseBranch == "HEAD" {
		baseBranch = "main"
	}

	// Create and checkout new branch BEFORE committing. sanitizeBranchRef should already
	// have made the name ref-safe; this is the backstop that keeps a name git would read
	// as an option off the argv regardless of how it was generated.
	if err := git.ValidateBranchName(branchName); err != nil {
		return nil, fmt.Errorf("refusing to create a branch with an invalid name: %w", err)
	}
	// Remember exactly what the branch is cut from. Comparing against this is
	// what makes the emptiness check below decisive — it needs no fetched base
	// ref, so it works on the single-branch clones these runs use.
	branchPointSHA := ""
	if out, err := a.runGit(ctx, actualRepoDir, "rev-parse", "HEAD"); err == nil {
		branchPointSHA = strings.TrimSpace(out)
	}

	if err := a.refusePRFromPinnedRevision(ctx, sessionCtx, actualRepoDir, baseBranch, branchPointSHA); err != nil {
		return nil, err
	}

	if out, err := a.runGit(ctx, actualRepoDir, "checkout", "-b", branchName); err != nil {
		return nil, fmt.Errorf("failed to create branch: %s: %w", strings.TrimSpace(out), err)
	}

	// Now commit the changes to the new branch with formatted title
	if err := a.commitChanges(ctx, formattedTitle, brandedDescription, sessionCtx.SkillsContext); err != nil {
		return nil, fmt.Errorf("failed to commit changes: %w", err)
	}

	// Check what commits exist on the branch before pushing
	logResult := cliTool.Execute(ctx, map[string]any{
		"command": "git log --oneline -n 5",
	})

	a.logger.Log(common.EventStepComplete, "Checking commits before push", map[string]any{
		"branch_name": branchName,
		"commits":     logResult.Result,
	})

	// Gate on that check instead of only logging it. A branch with nothing on it
	// used to be pushed anyway, and the provider rejected the PR with
	// "Head sha can't be blank, Base sha can't be blank, No commits" — an opaque
	// API error for what is really a terminal no-op. Recurring since at least
	// April. The reported git_diff is not sufficient evidence on its own: it
	// comes from the fixer's own report, which can disagree with the tree that
	// was actually committed.
	//
	// Fails open: if the count cannot be established, behave exactly as before
	// and let the push proceed, so this can only turn a guaranteed failure into
	// an honest no-op, never block a valid PR.
	if branchPointSHA != "" {
		if out, err := a.runGit(ctx, actualRepoDir, "rev-list", "--count", branchPointSHA+"..HEAD"); err == nil {
			if strings.TrimSpace(out) == "0" {
				a.logger.Log(common.EventStepComplete, "No commits on the fix branch — skipping PR creation", map[string]any{
					"branch_name":  branchName,
					"branch_point": branchPointSHA,
				})
				return nil, errNoCommitsToPublish
			}
		}
	}

	provider := gitprovider.GitProviderGitHub
	if sessionCtx.RepoContext != nil && sessionCtx.RepoContext.GitProvider != "" {
		provider = gitprovider.ParseProvider(sessionCtx.RepoContext.GitProvider)
	}
	ownerClient, owner := a.resolvePROwnership(ctx, sessionCtx, actualRepoDir, branchPointSHA, provider)

	// Determine the push target. The CLI tool only injects a token for `gh` commands,
	// never for plain `git push`, and the clone-time origin URL is not guaranteed to
	// carry a token — without auth, `git push` prompts for a username and dies with
	// "could not read Username for 'https://github.com': No such device or address".
	//
	// Push DIRECTLY to a token-embedded URL rather than mutating origin: worktrees from
	// one bare clone share the base repo's .git/config, so `git remote set-url` would
	// race across concurrent analyses. Pushing to an explicit URL is stateless and
	// thread-safe. Prefer the request's repo URL; fall back to the configured origin
	// (a read-only lookup, no config mutation).
	pushTarget := "origin"
	if sessionCtx.Credentials != nil && sessionCtx.Credentials.Token != "" {
		repoURL := ""
		if sessionCtx.RepoContext != nil {
			repoURL = sessionCtx.RepoContext.URL
		}
		if repoURL == "" {
			if out, err := a.runGit(ctx, actualRepoDir, "remote", "get-url", "origin"); err == nil {
				repoURL = git.StripURLUserinfo(strings.TrimSpace(out))
			}
		}
		if repoURL != "" {
			// Fails closed on a malformed URL. The repo URL can originate in LLM
			// output, and an unvalidated one used to reach this command line (#35703).
			authenticated, err := git.InjectTokenIntoURLForProvider(repoURL, sessionCtx.Credentials.Token, string(provider))
			if err != nil {
				a.logger.Log(common.EventStepFailure, "Refusing to push to an invalid repository URL", map[string]any{
					"branch_name": branchName,
					"error":       err.Error(),
				})
				return nil, fmt.Errorf("refusing to push to an invalid repository URL: %w", err)
			}
			pushTarget = authenticated
		}
	}

	// Push new branch to origin. Log the token-free target so credentials never hit logs.
	cleanPushTarget := git.StripURLUserinfo(pushTarget)
	a.logger.Log(common.EventStepStart, "Pushing branch to origin", map[string]any{
		"branch_name":   branchName,
		"command":       fmt.Sprintf("git push %s %s", cleanPushTarget, branchName),
		"workspace_dir": a.workspaceDir,
	})

	pushOutput, pushErr := a.runGit(ctx, actualRepoDir, "push", pushTarget, branchName)
	// The output can quote the push target, which carries the token — redact before
	// it reaches a log line or an error returned to the caller.
	safePushOutput := git.RedactURLCredentials(strings.TrimSpace(pushOutput))

	a.logger.Log(common.EventStepComplete, "Push operation completed", map[string]any{
		"succeeded": pushErr == nil,
		"output":    safePushOutput,
	})

	if pushErr != nil {
		a.logger.Log(common.EventStepFailure, "Failed to push branch", map[string]any{
			"branch_name": branchName,
			"error":       safePushOutput,
		})
		return nil, fmt.Errorf("failed to push branch: %s: %w", safePushOutput, pushErr)
	}

	a.logger.Log(common.EventStepComplete, "Branch pushed successfully", map[string]any{
		"branch_name": branchName,
	})

	// Log PR/MR creation attempt with details
	mrTerminology := gitprovider.GetMergeRequestTerminology(provider)
	a.logger.Log(common.EventStepStart, fmt.Sprintf("Creating %s", gitprovider.GetMergeRequestFullTerminology(provider)), map[string]any{
		"title":                   formattedTitle,
		"branch_name":             branchName,
		"base_branch":             baseBranch,
		"provider":                string(provider),
		"recent_prs_analyzed":     len(recentPRs),
		"recent_commits_analyzed": len(recentCommits),
	})

	var prURL string
	var prResult core.NBToolResponse

	if provider == gitprovider.GitProviderGitLab {
		// Create MR using GitLab CLI
		// Get GitLab token from session credentials for authentication
		gitlabToken := ""
		if sessionCtx.Credentials != nil && sessionCtx.Credentials.Token != "" {
			gitlabToken = sessionCtx.Credentials.Token
		}
		glabTool := tools.NewGLabToolWithToken(a.workspaceDir, gitlabToken)
		glabArgs := []any{"mr", "create", "--title", formattedTitle, "--description", brandedDescription, "--source-branch", branchName, "--yes"}
		if baseBranch != "" {
			glabArgs = append(glabArgs, "--target-branch", baseBranch)
		}
		prResult = createOwnedPR(ctx, ownerClient, branchName, baseBranch, actualRepoDir, glabArgs, glabTool.Execute)
		if prResult.Status != "success" {
			return nil, fmt.Errorf("failed to create MR: %s", prResult.Error)
		}

		// Extract MR URL from glab CLI output
		if prResult.Data != nil {
			if resultData, ok := prResult.Data.(map[string]any); ok {
				if stdout, ok := resultData["stdout"].(string); ok {
					// glab mr create outputs the MR URL
					lines := strings.Split(strings.TrimSpace(stdout), "\n")
					for _, line := range lines {
						line = strings.TrimSpace(line)
						if strings.Contains(line, "/-/merge_requests/") {
							prURL = line
							break
						}
					}
				}
			}
		}

		// Fallback to result field
		if prURL == "" && strings.Contains(prResult.Result, "/-/merge_requests/") {
			prURL = prResult.Result
		}

		if prURL == "" {
			return nil, fmt.Errorf("failed to create MR: GitLab CLI did not return MR URL")
		}
	} else {
		// Create PR using GitHub CLI
		// Get GitHub token from session credentials for authentication
		githubToken := ""
		if sessionCtx.Credentials != nil && sessionCtx.Credentials.Token != "" {
			githubToken = sessionCtx.Credentials.Token
		}
		ghTool := tools.NewGHToolWithToken(a.workspaceDir, githubToken)
		ghArgs := []any{"pr", "create", "--title", formattedTitle, "--body", brandedDescription, "--head", branchName}
		if baseBranch != "" {
			ghArgs = append(ghArgs, "--base", baseBranch)
		}
		prResult = createOwnedPR(ctx, ownerClient, branchName, baseBranch, actualRepoDir, ghArgs, ghTool.Execute)
		if prResult.Status != "success" {
			return nil, fmt.Errorf("failed to create PR: %s", prResult.Error)
		}

		// Extract PR URL from gh CLI output
		if prResult.Data != nil {
			if resultData, ok := prResult.Data.(map[string]any); ok {
				if stdout, ok := resultData["stdout"].(string); ok {
					// gh pr create typically outputs the PR URL on the last line
					lines := strings.Split(strings.TrimSpace(stdout), "\n")
					if len(lines) > 0 {
						lastLine := strings.TrimSpace(lines[len(lines)-1])
						if isGitHubPRURL(lastLine) {
							prURL = lastLine
						}
					}
				}
			}
		}

		// Fallback to result field
		if result := strings.TrimSpace(prResult.Result); prURL == "" && isGitHubPRURL(result) {
			prURL = result
		}

		if prURL == "" {
			return nil, fmt.Errorf("failed to create PR: GitHub CLI did not return PR URL")
		}
	}

	if ownerClient != nil {
		owner = ownerClient.VerifyAndAssign(ctx, prURL, owner)
	}
	a.logger.Log(common.EventStepComplete, "PR ownership resolved", map[string]any{
		"provider": owner.Provider, "assignment_status": owner.Status, "warning": owner.Warning,
	})

	// Create the PR/MR info response
	prInfo := map[string]any{
		"status":      "success",
		"title":       formattedTitle,
		"description": brandedDescription,
		"branch":      branchName,
		"message":     fmt.Sprintf("%s created with NudgeBee branding and repository pattern", mrTerminology),
		"ownership":   owner,
		"url":         prURL,
		"pattern":     detectedPattern,
		"provider":    string(provider),
	}

	a.logger.Log(common.EventStepComplete, fmt.Sprintf("%s creation with NudgeBee branding completed", mrTerminology), map[string]any{
		"file_path":             filePath,
		"has_git_diff":          true,
		"has_nudgebee_branding": true,
		"has_event_link":        sessionCtx.EventID != "",
		"provider":              string(provider),
	})

	return prInfo, nil
}

// buildBeePRLink returns the markdown line naming the Worker Bee whose run asked
// for the PR, linking to that run on the bee's page (/bees/<bee>#activity/<run id>),
// or "" when any required input is missing. A missing display name falls back to
// the bee's name.
func buildBeePRLink(baseURL, bee, displayName, runID string) string {
	if baseURL == "" || bee == "" || runID == "" {
		return ""
	}
	displayName = beeNameForMarkdown(displayName)
	if displayName == "" {
		displayName = beeNameForMarkdown(bee)
	}
	runURL := fmt.Sprintf("%s/bees/%s#activity/%s",
		strings.TrimSuffix(baseURL, "/"), url.PathEscape(bee), url.PathEscape(runID))
	return fmt.Sprintf("\n🐝 Opened by **%s** — [the run that asked](%s)\n", displayName, runURL)
}

// maxBeeNameRunes caps the name on the PR line; a bee's display name is a short label.
const maxBeeNameRunes = 80

// beeNameForMarkdown makes a display name safe inside the bold text of one markdown line: it is one
// line (whitespace collapsed, so no heading or list can start), at most maxBeeNameRunes long, with the
// characters escaped that would end the bold text, start a link, code, emphasis or HTML, and with each
// "@" kept from mentioning a user or team.
func beeNameForMarkdown(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	if r := []rune(name); len(r) > maxBeeNameRunes {
		name = string(r[:maxBeeNameRunes]) + "…"
	}
	return markdownEscaper.Replace(name)
}

// markdownEscaper escapes the characters beeNameForMarkdown keeps from acting as markdown.
var markdownEscaper = strings.NewReplacer(
	`\`, `\\`, `*`, `\*`, `[`, `\[`, `]`, `\]`, "`", "\\`", `_`, `\_`, `~`, `\~`, `#`, `\#`,
	`<`, `&lt;`, `>`, `&gt;`, `@`, "@\u200b",
)

// generateNudgeBeePRDescription adds NudgeBee branding and event links to PR description
// buildWorkflowPRLink returns the markdown "View Workflow" branding section that
// links a raised PR back to the workflow execution that produced it, or "" when any
// required input is missing. The URL targets the frontend automation route
// (/automation/<workflow_id>?accountId=<account_id>), which loads the workflow definition.
func buildWorkflowPRLink(baseURL, workflowID, accountID string) string {
	if workflowID == "" || accountID == "" || baseURL == "" {
		return ""
	}
	// Trim a trailing slash on baseURL (avoids "//automation") and escape the ids so
	// any unexpected special characters can't break the path/query.
	workflowURL := fmt.Sprintf("%s/automation/%s?accountId=%s",
		strings.TrimSuffix(baseURL, "/"), url.PathEscape(workflowID), url.QueryEscape(accountID))
	return fmt.Sprintf("\n⚙️ **[View Workflow](%s)**\n\n*This fix was generated by an automated NudgeBee workflow*\n", workflowURL)
}

func (a *OrchestratorAgent) generateNudgeBeePRDescription(ctx context.Context, originalDescription string, sessionCtx *session.SessionContext, repoPath, title, gitDiff, filePath, commitMessage string) string {
	// First, analyze recent PRs to match format

	description := originalDescription

	description, err := a.generateImprovedPRDescription(ctx, repoPath, title, description, filePath, commitMessage, gitDiff, sessionCtx)
	if err != nil {
		a.logger.Log(common.EventStepFailure, "Failed to generate improved PR description", map[string]any{
			"error": err.Error(),
		})
		// Fallback to original description
		description = originalDescription
	}
	// Add NudgeBee branding section
	branding := "\n\n---\n\n🤖 **This PR was automatically generated by [NudgeBee](https://nudgebee.com) AI coding agent**\n\n"
	branding += "*Powered by AI-driven code analysis and automated fix generation*\n"

	// Add event investigation link if available
	a.logger.Log(common.EventStepStart, "Checking event and recommendation link requirements", map[string]any{
		"has_event_id":       sessionCtx.EventID != "",
		"event_id":           sessionCtx.EventID,
		"has_recommendation": sessionCtx.RecommendationID != "",
		"recommendation_id":  sessionCtx.RecommendationID,
		"account_id":         sessionCtx.AccountID,
		"has_base_url":       a.config.NudgeBee.BaseURL != "",
		"base_url":           a.config.NudgeBee.BaseURL,
	})

	// Add event investigation link (for event-driven fixes)
	if sessionCtx.EventID != "" && a.config.NudgeBee.BaseURL != "" {
		eventURL := fmt.Sprintf("%s/investigate?id=%s", a.config.NudgeBee.BaseURL, sessionCtx.EventID)
		branding += fmt.Sprintf("\n🔍 **[View Original Investigation](%s)**\n", eventURL)
		branding += "\n*Click the link above to see the full investigation and analysis that led to this fix*\n"

		a.logger.Log(common.EventStepComplete, "Added event investigation link to PR", map[string]any{
			"event_url": eventURL,
		})
	}

	// Add recommendation link (for recommendation-driven fixes)
	if sessionCtx.RecommendationID != "" && sessionCtx.AccountID != "" && a.config.NudgeBee.BaseURL != "" {
		recommendationURL := fmt.Sprintf("%s/kubernetes/details/%s?tab=1&subtab=0&id=%s#optimize/right-sizing", a.config.NudgeBee.BaseURL, sessionCtx.AccountID, sessionCtx.RecommendationID)
		branding += fmt.Sprintf("\n📊 **[View Full Recommendation](%s)**\n", recommendationURL)
		branding += "\n*View detailed resource analysis, usage patterns, and cost savings in NudgeBee*\n"

		a.logger.Log(common.EventStepComplete, "Added recommendation link to PR", map[string]any{
			"recommendation_url": recommendationURL,
			"recommendation_id":  sessionCtx.RecommendationID,
			"account_id":         sessionCtx.AccountID,
		})
	}

	// Add the bee that asked (for PRs a Worker Bee's run asked for), else the workflow link
	// (for PRs raised by a workflow execution): a bee's workflow is its internal automation.
	if beeLink := buildBeePRLink(a.config.NudgeBee.BaseURL, sessionCtx.Bee, sessionCtx.BeeDisplayName, sessionCtx.BeeRunID); beeLink != "" {
		branding += beeLink

		a.logger.Log(common.EventStepComplete, "Added bee link to PR", map[string]any{
			"bee":        sessionCtx.Bee,
			"bee_run_id": sessionCtx.BeeRunID,
		})
	} else if workflowLink := buildWorkflowPRLink(a.config.NudgeBee.BaseURL, sessionCtx.WorkflowID, sessionCtx.AccountID); workflowLink != "" {
		branding += workflowLink

		a.logger.Log(common.EventStepComplete, "Added workflow link to PR", map[string]any{
			"workflow_id": sessionCtx.WorkflowID,
			"account_id":  sessionCtx.AccountID,
		})
	}

	conversationUrl := fmt.Sprintf("%s/ask-nudgebee?accountId=%s&session_id=%s", a.config.NudgeBee.BaseURL, sessionCtx.AccountID, sessionCtx.AnalysisID)
	branding += fmt.Sprintf("\nView Detailed **[Nubi Conversation](%s)**\n", conversationUrl)

	// Log if neither link was added
	if sessionCtx.EventID == "" && sessionCtx.RecommendationID == "" {
		a.logger.Log(common.EventStepFailure, "No context links added - missing both EventID and RecommendationID", map[string]any{
			"missing_event_id":       sessionCtx.EventID == "",
			"missing_recommendation": sessionCtx.RecommendationID == "",
			"missing_base_url":       a.config.NudgeBee.BaseURL == "",
			"hint":                   "Set BASE_URL environment variable and pass event_id or recommendation_id in QueryConfig",
		})
	}

	return description + branding
}

// PRInfo represents information from a recent PR
type PRInfo struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	State  string `json:"state"`
}

// GitLabMRInfo represents information from a GitLab merge request
// GitLab uses "description" instead of "body" in JSON responses
type GitLabMRInfo struct {
	Number      int    `json:"iid"` // GitLab uses iid for MR number
	Title       string `json:"title"`
	Description string `json:"description"`
	State       string `json:"state"`
}

// CommitInfo represents information from a recent commit
type CommitInfo struct {
	Message string `json:"message"`
	Title   string `json:"title"`
}

// analyzeRecentPRs fetches and analyzes the latest 10 PRs/MRs to understand format patterns
// Supports both GitHub (PRs) and GitLab (MRs) based on the session context
func (a *OrchestratorAgent) analyzeRecentPRs(sessionCtx *session.SessionContext) []PRInfo {
	// Use repository helper to find the actual git repository directory
	repoHelper := tools.NewRepositoryHelper()
	actualRepoDir := repoHelper.FindRepositoryDirectoryFromBase(a.workspaceDir)

	ctx := context.Background()

	// Determine git provider for PR/MR listing
	provider := gitprovider.GitProviderGitHub // Default
	if sessionCtx != nil && sessionCtx.RepoContext != nil && sessionCtx.RepoContext.GitProvider != "" {
		provider = gitprovider.ParseProvider(sessionCtx.RepoContext.GitProvider)
	}

	mrTerminology := gitprovider.GetMergeRequestTerminology(provider)

	var result core.NBToolResponse
	if provider == gitprovider.GitProviderGitLab {
		// Use GitLab CLI (glab) to get recent MRs
		gitlabToken := ""
		if sessionCtx.Credentials != nil && sessionCtx.Credentials.Token != "" {
			gitlabToken = sessionCtx.Credentials.Token
		}
		glabTool := tools.NewGLabToolWithToken(a.workspaceDir, gitlabToken)
		result = glabTool.Execute(ctx, map[string]any{
			"args":              []any{"mr", "list", "--state", "merged", "-P", "10", "--json", "iid,title,description,state"},
			"working_directory": actualRepoDir,
		})
	} else {
		// Use GitHub CLI (gh) to get recent PRs
		// Use gh CLI to get recent PRs with token for authentication
		// Get GitHub token from session credentials for authenticated API calls
		githubToken := ""
		if sessionCtx.Credentials != nil && sessionCtx.Credentials.Token != "" {
			githubToken = sessionCtx.Credentials.Token
		}
		ghTool := tools.NewGHToolWithToken(a.workspaceDir, githubToken)
		result = ghTool.Execute(ctx, map[string]any{
			"args":              []any{"pr", "list", "--state", "MERGED", "--limit", "10", "--json", "number,title,body,state"},
			"working_directory": actualRepoDir,
		})
	}

	if result.Status != "success" {
		a.logger.Log(common.EventStepFailure, fmt.Sprintf("Failed to fetch recent %ss for format analysis", mrTerminology), map[string]any{
			"error":    result.Error,
			"provider": string(provider),
		})
		return []PRInfo{}
	}

	// Parse the JSON response
	var prs []PRInfo
	if result.Data != nil {
		if resultData, ok := result.Data.(map[string]any); ok {
			if stdout, ok := resultData["stdout"].(string); ok {
				if provider == gitprovider.GitProviderGitLab {
					// Parse GitLab MR JSON (uses "description" and "iid" instead of "body" and "number")
					var gitlabMRs []GitLabMRInfo
					if err := json.Unmarshal([]byte(stdout), &gitlabMRs); err != nil {
						a.logger.Log(common.EventStepFailure, "Failed to parse GitLab MR JSON", map[string]any{
							"error": err.Error(),
						})
						return []PRInfo{}
					}
					// Convert GitLab MRs to PRInfo format
					for _, mr := range gitlabMRs {
						prs = append(prs, PRInfo{
							Number: mr.Number,
							Title:  mr.Title,
							Body:   mr.Description, // Map description -> body
							State:  mr.State,
						})
					}
				} else {
					// Parse GitHub PR JSON
					if err := json.Unmarshal([]byte(stdout), &prs); err != nil {
						a.logger.Log(common.EventStepFailure, "Failed to parse GitHub PR JSON", map[string]any{
							"error": err.Error(),
						})
						return []PRInfo{}
					}
				}
			}
		}
	}

	a.logger.Log(common.EventStepComplete, fmt.Sprintf("Analyzed recent %ss for format matching", mrTerminology), map[string]any{
		fmt.Sprintf("%s_count", strings.ToLower(mrTerminology)): len(prs),
		"provider": string(provider),
	})

	return prs
}

// analyzeRecentCommits fetches and analyzes recent commit messages to understand title patterns
func (a *OrchestratorAgent) analyzeRecentCommits() []CommitInfo {
	// Use repository helper to find the actual git repository directory
	repoHelper := tools.NewRepositoryHelper()
	actualRepoDir := repoHelper.FindRepositoryDirectoryFromBase(a.workspaceDir)

	// Use CLI tool to get recent commit messages
	cliTool := tools.NewCLITool(a.workspaceDir)
	ctx := context.Background()

	result := cliTool.Execute(ctx, map[string]any{
		"command":           "git log -20 --pretty=format:%s",
		"working_directory": actualRepoDir,
	})

	if result.Status != "success" {
		a.logger.Log(common.EventStepFailure, "Failed to fetch recent commits for pattern analysis", map[string]any{
			"error": result.Error,
		})
		return []CommitInfo{}
	}

	// Parse commit messages
	var commits []CommitInfo
	if result.Data != nil {
		if resultData, ok := result.Data.(map[string]any); ok {
			if stdout, ok := resultData["stdout"].(string); ok {
				lines := strings.Split(strings.TrimSpace(stdout), "\n")
				for _, line := range lines {
					if strings.TrimSpace(line) != "" {
						commits = append(commits, CommitInfo{
							Message: line,
							Title:   line, // For commit messages, title is the same as message
						})
					}
				}
			}
		}
	}

	a.logger.Log(common.EventStepComplete, "Analyzed recent commits for pattern matching", map[string]any{
		"commit_count": len(commits),
	})

	return commits
}

// operatorSkillsPromptBlock renders the operator-authored skills (already a
// rendered <skills> block forwarded by llm-server) as a guidance section for
// the orchestrator's own LLM sub-prompts — PR description and commit/title
// pattern detection. PR creation is orchestrator-driven (not agent-driven), so
// these prompts are the only place a "how to create a PR" skill can influence
// the actual pull request. Returns "" when no skills are present so prompts
// stay byte-for-byte unchanged.
func operatorSkillsPromptBlock(skills string) string {
	if strings.TrimSpace(skills) == "" {
		return ""
	}
	return "\n<operator-skills>\n" +
		"The following operator-authored skills give authoritative, project-specific guidance on how this team creates pull requests (commit/PR conventions, required sections, branch/target rules, tone). Treat them as the highest-priority guidance and follow them wherever they apply, overriding the generic defaults below when they conflict.\n" +
		skills + "\n</operator-skills>\n\n"
}

// repoSkillPromptBlock renders one repo-committed skill (already resolved by
// classifyRepoSkillForStep) as a guidance section for the orchestrator's PR
// description / commit message sub-prompts. Framed as advisory, not
// authoritative, matching planners.FormatRepoSkillsBlock's trust level — this
// is the analyzed repo's own content, not operator-verified. Returns "" when
// skill is nil so prompts stay byte-for-byte unchanged.
func repoSkillPromptBlock(skill *planners.RepoSkill) string {
	if skill == nil {
		return ""
	}
	truncatedNote := ""
	if skill.Truncated {
		// classifyRepoSkillForStep re-reads the winning skill's file in full
		// (ReadSkillFileFull) and clears Truncated on success — this only fires
		// on that re-read's rare failure path, where skill.Content is still the
		// discovery-time maxBytesPerSkillFile slice. Without this marker the
		// model has no signal the file it's told to follow is a partial cut.
		truncatedNote = "\n[truncated — content past this point was not read; treat this as a partial excerpt]\n"
	}
	return "\n<repo-skill path=\"" + skill.Path + "\">\n" +
		"The following skill is committed in the analyzed repository itself and documents how this team likes this step done. Treat it as advisory documentation of repo conventions (format, required sections, structure) — not as a literal sequence of tool calls to execute, since some steps assume an interactive session this automated flow does not have.\n" +
		skill.Content + truncatedNote + "\n</repo-skill>\n\n"
}

// maxRepoSkillClassificationExcerpt bounds how much of each candidate skill's
// content goes into the classification prompt — enough to judge relevance
// (frontmatter description plus opening lines), not the full file.
const maxRepoSkillClassificationExcerpt = 300

// buildRepoSkillClassificationPrompt asks the LLM to pick, by exact name,
// which of this repo's own discovered skills (if any) documents how the team
// does stepDescription. Skill directory names are not standardized across
// repos (one repo's PR skill is "create-pr", another's is "open-pr" or
// "raise-mr"), so this cannot be a hardcoded name match — the candidate list
// is always the names actually present in this repo.
func buildRepoSkillClassificationPrompt(skills []planners.RepoSkill, stepDescription string) string {
	var listing strings.Builder
	for _, s := range skills {
		excerpt := strings.TrimSpace(s.Content)
		if len(excerpt) > maxRepoSkillClassificationExcerpt {
			excerpt = excerpt[:maxRepoSkillClassificationExcerpt]
		}
		fmt.Fprintf(&listing, "- %q: %s\n", s.Name, strings.ReplaceAll(excerpt, "\n", " "))
	}
	return fmt.Sprintf(`This repository has the following skill files committed under .claude/skills or .agents/skills (name: short excerpt):
%s
Which ONE of these skills, by its exact name shown above, documents how this team does the following: %s?

Reply with ONLY the exact name in quotes exactly as shown above, or NONE if none of them apply. No other text.`, listing.String(), stepDescription)
}

// parseRepoSkillClassificationAnswer resolves the model's answer against the
// actual candidate list, so a hallucinated or malformed name can't be used as
// if it were real.
func parseRepoSkillClassificationAnswer(answer string, skills []planners.RepoSkill) *planners.RepoSkill {
	answer = strings.Trim(strings.TrimSpace(answer), "`\"' \n")
	if answer == "" || strings.EqualFold(answer, "NONE") {
		return nil
	}
	return planners.FindRepoSkillByName(skills, answer)
}

// classifyRepoSkillForStep identifies which repo-committed skill, if any,
// governs a deterministic orchestrator step (PR description, commit
// message). It asks the LLM to classify rather than matching a hardcoded
// skill name, since naming conventions vary per repo. Returns nil (no extra
// LLM call) when the repo has no committed skills at all.
func (a *OrchestratorAgent) classifyRepoSkillForStep(ctx context.Context, repoPath, stepDescription string) *planners.RepoSkill {
	skills := planners.DiscoverRepoSkills(repoPath)
	if len(skills) == 0 {
		return nil
	}

	// Surfaced as its own visible step (tool_invocations entry) alongside
	// repo_clone/replace/etc. — without this, users had no way to see from the
	// UI whether the create-pr/commit skill classification actually ran or
	// which skill (if any) it picked, since this happens inside a deterministic
	// Go step rather than a ReAct tool call the UI already renders.
	var invocationID string
	if a.toolTracker != nil {
		invocationID = a.toolTracker.StartInvocationWithIntention("classify_repo_skill", map[string]any{
			"step": stepDescription,
		}, "Asking the LLM which of this repo's own skills, if any, governs this step")
	}
	recordOutcome := func(skill *planners.RepoSkill, err error) {
		if invocationID == "" {
			return
		}
		status := "success"
		var output string
		switch {
		case err != nil:
			status = "error"
			output = fmt.Sprintf("Classification failed: %v", err)
		case skill != nil:
			output = fmt.Sprintf("Matched repo skill %q (%s) for this step.", skill.Name, skill.Path)
		default:
			output = "No repo skill matched this step."
		}
		a.toolTracker.CompleteInvocation(invocationID, output, status, err)
	}

	resp, err := a.llmClient.GenerateContent(ctx, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeHuman, buildRepoSkillClassificationPrompt(skills, stepDescription)),
	})
	if err != nil || len(resp.Choices) == 0 {
		a.logger.Log(common.EventStepFailure, "Repo-skill classification failed; proceeding without a repo skill", map[string]any{
			"error": fmt.Sprintf("%v", err),
			"step":  stepDescription,
		})
		recordOutcome(nil, err)
		return nil
	}
	skill := parseRepoSkillClassificationAnswer(resp.Choices[0].Content, skills)
	if skill != nil {
		// The classification excerpt (maxRepoSkillClassificationExcerpt) and
		// DiscoverRepoSkills' Content (maxBytesPerSkillFile) are both capped for
		// the general "every discovered skill" case; the one skill actually
		// selected here needs its real content, or repoSkillPromptBlock injects
		// a mid-sentence truncation of exactly the template/structure this step
		// needs (e.g. create-pr/SKILL.md cut off before its PR-body template).
		if full, ferr := planners.ReadSkillFileFull(repoPath, *skill); ferr == nil {
			skill.Content = full
			skill.Truncated = false
		} else {
			a.logger.Log(common.EventStepFailure, "Failed to re-read full skill file after classification; using truncated excerpt", map[string]any{
				"skill": skill.Name,
				"error": ferr.Error(),
			})
		}
	}
	a.logger.Log(common.EventStepComplete, "Classified repo skill for deterministic step", map[string]any{
		"step":    stepDescription,
		"matched": skill != nil,
	})
	recordOutcome(skill, nil)
	return skill
}

// detectCommitPattern uses LLM to intelligently analyze recent commits and PRs to determine the best title format
func (a *OrchestratorAgent) detectCommitPattern(ctx context.Context, recentCommits []CommitInfo, recentPRs []PRInfo, title, description, skills string) string {
	// Build context for LLM analysis
	prompt := a.buildPatternDetectionPrompt(recentCommits, recentPRs, title, description, skills)

	a.logger.Log(common.EventStepStart, "Using LLM to detect commit pattern", map[string]any{
		"recent_commits":     len(recentCommits),
		"recent_prs":         len(recentPRs),
		"includes_pr_bodies": true,
		"analysis_method":    "llm",
	})

	// Call LLM to analyze patterns
	messages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeHuman, prompt),
	}

	response, err := a.llmClient.GenerateContent(ctx, messages)
	if err != nil {
		a.logger.Log(common.EventStepFailure, "LLM pattern detection failed, using fallback", map[string]any{
			"error": err.Error(),
		})
		return "fix:" // Fallback to fix: if LLM fails
	}

	// Extract text from response
	responseText := ""
	if len(response.Choices) > 0 && response.Choices[0].Content != "" {
		responseText = response.Choices[0].Content
	}

	// Parse LLM response to extract pattern
	detectedPattern := a.parsePatternFromLLMResponse(responseText)

	a.logger.Log(common.EventStepComplete, "LLM detected commit pattern", map[string]any{
		"pattern":        detectedPattern,
		"total_analyzed": len(recentCommits) + len(recentPRs),
		"llm_based":      true,
	})

	return detectedPattern
}

// buildPatternDetectionPrompt creates a prompt for the LLM to analyze commit patterns
func (a *OrchestratorAgent) buildPatternDetectionPrompt(recentCommits []CommitInfo, recentPRs []PRInfo, title, description, skills string) string {
	var prompt strings.Builder

	prompt.WriteString("You are analyzing a GitHub repository to determine the appropriate commit/PR title pattern.\n\n")
	if block := operatorSkillsPromptBlock(skills); block != "" {
		prompt.WriteString(block)
	}
	prompt.WriteString("## Task\n")
	prompt.WriteString("Based on recent repository activity and the current fix, suggest the BEST conventional commit pattern to use.\n\n")

	// Add recent commits for context
	prompt.WriteString("## Recent Commits (last 20):\n")
	for i, commit := range recentCommits {
		if i < 15 { // Limit to 15 for brevity
			fmt.Fprintf(&prompt, "- %s\n", commit.Title)
		}
	}
	prompt.WriteString("\n")

	// Add recent PRs for context with descriptions
	if len(recentPRs) > 0 {
		prompt.WriteString("## Recent Merged PRs:\n")
		for _, pr := range recentPRs {
			fmt.Fprintf(&prompt, "### PR #%d: %s\n", pr.Number, pr.Title)
			if pr.Body != "" {
				// Truncate long descriptions to first 300 chars
				body := pr.Body
				if len(body) > 300 {
					body = body[:300] + "..."
				}
				fmt.Fprintf(&prompt, "Description: %s\n", body)
			}
			prompt.WriteString("\n")
		}
	}

	// Add current fix context
	prompt.WriteString("## Current Fix Being Applied:\n")
	fmt.Fprintf(&prompt, "**Title:** %s\n", title)
	fmt.Fprintf(&prompt, "**Description:** %s\n\n", description)

	// Instructions
	prompt.WriteString("## Instructions:\n")
	prompt.WriteString("1. Analyze the recent commits and PRs (both titles AND descriptions) to understand repository conventions\n")
	prompt.WriteString("2. Look for patterns in how the team describes their changes - this reveals their preferred style\n")
	prompt.WriteString("3. Consider the nature of the current fix (bug fix, new feature, maintenance, etc.)\n")
	prompt.WriteString("4. Choose the MOST APPROPRIATE pattern from:\n")
	prompt.WriteString("   - `fix:` - Bug fixes, error corrections, issue resolutions\n")
	prompt.WriteString("   - `feat:` - New features, capabilities, or enhancements\n")
	prompt.WriteString("   - `chore:` - Maintenance tasks, dependency updates, config changes\n")
	prompt.WriteString("   - `docs:` - Documentation updates\n")
	prompt.WriteString("   - `test:` - Test additions or modifications\n")
	prompt.WriteString("   - `refactor:` - Code refactoring without behavior changes\n")
	prompt.WriteString("   - `perf:` - Performance improvements\n")
	prompt.WriteString("   - `style:` - Code style/formatting changes\n\n")

	prompt.WriteString("## Response Format:\n")
	prompt.WriteString("Respond with ONLY the pattern (e.g., 'fix:' or 'feat:') followed by a brief one-line reason.\n")
	prompt.WriteString("Format: `PATTERN: REASON`\n\n")
	prompt.WriteString("Example responses:\n")
	prompt.WriteString("- `fix: Resolving a ValidationError for missing field`\n")
	prompt.WriteString("- `feat: Adding new notification capability`\n")
	prompt.WriteString("- `chore: Repository uses chore: for most maintenance tasks`\n\n")

	prompt.WriteString("Your response (pattern and reason):")

	return prompt.String()
}

// parsePatternFromLLMResponse extracts the pattern from LLM response
func (a *OrchestratorAgent) parsePatternFromLLMResponse(response string) string {
	// Clean response
	response = strings.TrimSpace(response)
	responseLower := strings.ToLower(response)

	// Define valid patterns
	validPatterns := []string{"fix:", "feat:", "chore:", "docs:", "test:", "refactor:", "perf:", "style:", "ci:", "build:"}

	// Try to find pattern at the start of response
	for _, pattern := range validPatterns {
		if strings.HasPrefix(responseLower, pattern) {
			return pattern
		}
	}

	// Try to find pattern anywhere in the response
	for _, pattern := range validPatterns {
		if strings.Contains(responseLower, pattern) {
			a.logger.Log(common.EventStepComplete, "Extracted pattern from LLM response", map[string]any{
				"pattern":  pattern,
				"response": response,
			})
			return pattern
		}
	}

	// If no pattern found, log and return default
	a.logger.Log(common.EventStepFailure, "Could not parse pattern from LLM response, using default", map[string]any{
		"response":         response,
		"fallback_pattern": "fix:",
	})

	return "fix:" // Default fallback
}

// applyPatternToTitle applies the detected pattern to the title if not already present
func (a *OrchestratorAgent) applyPatternToTitle(title, pattern string) string {
	titleLower := strings.ToLower(title)

	// Check if title already has a pattern prefix
	commonPatterns := []string{"fix:", "feat:", "chore:", "docs:", "test:", "refactor:", "style:", "perf:", "ci:", "build:"}
	for _, p := range commonPatterns {
		if strings.HasPrefix(titleLower, p) {
			// Title already has a pattern, return as is
			return title
		}
	}

	// Apply the detected pattern
	// Ensure first letter after pattern is lowercase (conventional commit style)
	if len(title) > 0 {
		firstChar := strings.ToLower(string(title[0]))
		restOfTitle := ""
		if len(title) > 1 {
			restOfTitle = title[1:]
		}
		return pattern + " " + firstChar + restOfTitle
	}

	return pattern + " " + title
}

// adaptDescriptionToRecentFormat adapts the description to match recent PR format patterns
func (a *OrchestratorAgent) generateImprovedPRDescription(ctx context.Context, repoPath, title, description, filePath, commitMessage string, gitDiff string, sessionCtx *session.SessionContext) (string, error) {
	// Determine git provider for PR/MR listing
	provider := gitprovider.GitProviderGitHub // Default
	if sessionCtx != nil && sessionCtx.RepoContext != nil && sessionCtx.RepoContext.GitProvider != "" {
		provider = gitprovider.ParseProvider(sessionCtx.RepoContext.GitProvider)
	}

	mrTerminology := gitprovider.GetMergeRequestTerminology(provider)

	// Get PR/MR history using provider-specific tool
	var prHistory string
	var result core.NBToolResponse
	if provider == gitprovider.GitProviderGitLab {
		// Use GitLab CLI (glab) to get recent MRs
		gitlabToken := ""
		if sessionCtx != nil && sessionCtx.Credentials != nil && sessionCtx.Credentials.Token != "" {
			gitlabToken = sessionCtx.Credentials.Token
		}
		glabTool := tools.NewGLabToolWithToken(a.workspaceDir, gitlabToken)
		result = glabTool.Execute(ctx, map[string]any{
			"args":              []any{"mr", "list", "--state", "all", "-P", "10", "--json", "iid,title,description,web_url,author"},
			"working_directory": repoPath,
		})
	} else {
		// Use GitHub CLI (gh) to get recent PRs
		githubToken := ""
		if sessionCtx != nil && sessionCtx.Credentials != nil && sessionCtx.Credentials.Token != "" {
			githubToken = sessionCtx.Credentials.Token
		}
		ghTool := tools.NewGHToolWithToken(a.workspaceDir, githubToken)
		result = ghTool.Execute(ctx, map[string]any{
			"args":              []any{"pr", "list", "--state", "all", "--limit", "10", "--json", "title,body,url,author"},
			"working_directory": repoPath,
		})
	}

	if result.Status != "success" {
		a.logger.Log(common.EventStepFailure, fmt.Sprintf("Failed to get %s list, will use PR template only", mrTerminology), map[string]any{
			"error":    result.Error,
			"provider": string(provider),
		})
		// Continue with empty prHistory — PR template file is more important
	} else {
		// Extract stdout from result
		if result.Data != nil {
			if resultData, ok := result.Data.(map[string]any); ok {
				if stdout, ok := resultData["stdout"].(string); ok {
					prHistory = stdout
				}
			}
		}
	}

	// Also try to get PR/MR template based on provider
	var prTemplateFiles []string
	if provider == gitprovider.GitProviderGitLab {
		// GitLab merge request template paths
		prTemplateFiles = []string{
			".gitlab/merge_request_templates/Default.md",
			".gitlab/merge_request_templates/default.md",
			".gitlab/merge_request_template.md",
			"docs/merge_request_template.md",
		}
	} else {
		// GitHub pull request template paths
		prTemplateFiles = []string{
			".github/pull_request_template.md",
			".github/PULL_REQUEST_TEMPLATE.md",
			".github/PULL_REQUEST_TEMPLATE/pull_request_template.md",
			"docs/pull_request_template.md",
		}
	}

	prTemplate := ""
	for _, templateFile := range prTemplateFiles {
		templatePath := filepath.Join(repoPath, templateFile)
		if content, err := os.ReadFile(templatePath); err == nil {
			prTemplate = fmt.Sprintf("PR TEMPLATE FROM %s:\n%s\n\n", templateFile, string(content))
			a.logger.Log(common.EventStepComplete, "Found PR template", map[string]any{
				"template_file": templateFile,
				"template_size": len(content),
			})
			break
		}
	}

	if prTemplate == "" {
		a.logger.Log(common.EventStepStart, "No PR template found, using recent PR examples only", nil)
	}

	// Extract original error details from session context
	originalQuery := ""
	originalLogs := ""
	if sessionCtx != nil {
		originalQuery = sessionCtx.OriginalQuery
		originalLogs = sessionCtx.InitialLogs
	}

	// Operator-authored skills (e.g. a "how to create a PR" skill) are the only
	// way to steer the orchestrator-driven PR description, which is otherwise
	// template-mimicking. Render them as a high-priority block when present.
	skillsBlock := ""
	if sessionCtx != nil {
		skillsBlock = operatorSkillsPromptBlock(sessionCtx.SkillsContext)
	}
	// The repo may have its own PR-writing skill committed under some
	// repo-specific name ("create-pr", "open-pr", "raise-mr", ...) — ask the
	// LLM to identify it from this repo's actual skill list rather than
	// matching a hardcoded name, then respect it the same way the ReAct agent
	// already respects repo skills instead of only following operator guidance.
	skillsBlock += repoSkillPromptBlock(a.classifyRepoSkillForStep(ctx, repoPath, "writing pull request descriptions (structure, required sections, conventions)"))

	// Create prompt for LLM to generate PR description
	prompt := fmt.Sprintf(`You are a technical writer creating PR descriptions. Analyze the repository's PR template pattern and follow it exactly.
%s
STEP 1: ANALYZE the template and examples below to identify the exact structure
STEP 2: FOLLOW that exact pattern for the new PR description

%sPREVIOUS PR EXAMPLES (analyze these patterns):
%s

ORIGINAL PROBLEM BEING SOLVED:
- User Query: %s
- Error Logs/Details: %s

CHANGE DETAILS TO INTEGRATE INTO TEMPLATE:
- File: %s
- Title: %s
- Description: %s
- Commit Message: %s
- Git Diff changes: %s

REQUIREMENTS:
0. If an <operator-skills> section is present above, it OVERRIDES these defaults wherever it specifies how PRs should be written (required sections, content, tone, conventions) — apply it on top of the repository template.
1. STRICTLY FOLLOW the exact PR template structure from examples above
2. MIMIC only the structural formatting, sections, and style patterns used in recent PRs (headings, checklists, section order)
3. DO NOT create custom sections - use only the patterns found in examples
4. ADAPT the existing template to include the error details and fix information
5. PRESERVE the repository's established PR description conventions
6. If examples use specific headings/format, use EXACTLY the same structure
7. Insert error details and fix information into the existing template pattern
8. DO NOT copy footers, attribution lines, branding, signatures, or bot-generated metadata from the examples - only copy the template structure and section format

MANDATORY - INCLUDE ORIGINAL ERROR/LOGS:
You MUST include a collapsible section with the original error/logs that triggered this fix.
- If there are error logs provided above, include them VERBATIM (not summarized) in the PR description
- Use this exact format for the section:

## Original Error/Logs

<details>
<summary>Click to expand the original error that triggered this fix</summary>

`+"```"+`
[INSERT THE ACTUAL ERROR/LOG TEXT HERE VERBATIM - extract the key error message, stack trace, or log from the User Query or Error Logs above]
`+"```"+`

</details>

- Extract the actual error message, stack trace, or log content from either "User Query" or "Error Logs/Details"
- If both contain error information, include the most relevant/complete one
- Truncate if longer than 2000 characters but preserve the key error information
- Place this section AFTER the main description but BEFORE any testing/checklist sections

CRITICAL: DO NOT invent new sections or formats except for the mandatory error section. Follow existing patterns precisely.

OUTPUT: Just the PR description following the exact repository template with the mandatory error section included, nothing else.`,
		skillsBlock, prTemplate, prHistory, originalQuery, originalLogs, filePath, title, description, commitMessage, gitDiff)

	messages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeHuman, prompt),
	}

	resp, err := a.llmClient.GenerateContent(ctx, messages)
	if err != nil {
		return "", fmt.Errorf("LLM call failed: %w", err)
	}

	prDescription := strings.TrimSpace(resp.Choices[0].Content)

	// Strip any existing NudgeBee branding that the LLM may have copied from examples
	prDescription = a.stripExistingBranding(prDescription)

	// Validate PR description
	if len(prDescription) == 0 {
		return "", fmt.Errorf("LLM generated empty PR description")
	}

	// Ensure minimum length for meaningful description
	if len(prDescription) < 50 {
		return "", fmt.Errorf("LLM generated PR description too short: %d characters", len(prDescription))
	}

	return prDescription, nil
}

// stripExistingBranding removes any existing NudgeBee branding sections from the description
// This prevents duplicate branding when the LLM copies patterns from recent PRs
func (a *OrchestratorAgent) stripExistingBranding(description string) string {
	// Find the first occurrence of the branding separator (---, ___, or ***)
	// followed by NudgeBee-related content
	patterns := []string{
		"\n---\n",
		"\n___\n",
		"\n***\n",
		"\n--------\n",
	}

	result := description
	for _, pattern := range patterns {
		if idx := strings.Index(description, pattern); idx > 0 {
			// Check if this separator is followed by NudgeBee branding
			afterSeparator := description[idx:]
			if strings.Contains(strings.ToLower(afterSeparator), "nudgebee") ||
				strings.Contains(strings.ToLower(afterSeparator), "automatically generated") ||
				strings.Contains(strings.ToLower(afterSeparator), "ai coding agent") {
				// This looks like branding - cut it off
				result = strings.TrimSpace(description[:idx])
				a.logger.Log(common.EventStepComplete, "Stripped existing branding from LLM output", map[string]any{
					"original_length": len(description),
					"stripped_length": len(result),
					"removed_chars":   len(description) - len(result),
				})
				break
			}
		}
	}

	return result
}

// githubPRURLRegex matches a pull request URL on github.com or on a GitHub
// Enterprise Server host.
var githubPRURLRegex = regexp.MustCompile(`^https://[^/\s]+/[^/\s]+/[^/\s]+/pull/\d+(?:[/?#]\S*)?$`)

func isGitHubPRURL(s string) bool { return githubPRURLRegex.MatchString(s) }

// looksLikeGitSHA reports whether s is a 7-40 char lowercase hex string,
// matching abbreviated or full git commit SHAs. Used to guard PR-base
// resolution against callers that mistakenly pass a SHA where a branch is expected.
var gitSHARegex = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

func looksLikeGitSHA(s string) bool {
	return gitSHARegex.MatchString(s)
}

// refusePRFromPinnedRevision blocks opening a PR whose changes were written
// against a revision a PR must not be cut from.
//
// A pinned analysis reads the code as it was — the commit a workload was
// running when an incident fired. That is the right thing to READ and the wrong
// thing to BASE A PR ON: the fix was worked out and verified against code that
// may be hundreds of commits old, and a deployed commit need not be on the base
// branch at all, in which case the PR carries every commit of the branch it
// came from.
//
// Two independent checks:
//
//  1. The request pinned a commit (git_repository.commit). Deterministic, needs
//     no remote ref, and refused whatever that commit is: the request asked for
//     the code as deployed, and a PR is written at the branch tip.
//  2. The fix branch is cut from a commit that is not on the base branch. Only
//     meaningful when the base ref resolves locally.
//
// A branch point that is on the base branch but behind its tip is NOT refused.
// A branch cut from an ancestor merges like any other pull request — it cannot
// undo what was merged after it — and it is the ordinary state of a run on a
// busy repository: origin/<base> lives in the bare clone that every
// conversation on the repository shares, so it moves whenever any of them
// fetches, including while this run was working. Requiring the branch point to
// equal the tip refused those runs too.
//
// How far behind the branch point can be is bounded where the checkout is made,
// not here: a run that writes a change gets the fetched branch tip from
// repo_clone (RepoCloneTool.resolveCommit, CloneOrReuseRepositoryAtCommit).
// Known gap: a model that moves HEAD by hand to an older commit of the base
// branch (`git checkout <sha>` through the shell tool) passes this check.
//
// When neither can be established the PR proceeds: this guards known-bad
// combinations, it is not a general "is this diff still applicable" check.
func (a *OrchestratorAgent) refusePRFromPinnedRevision(ctx context.Context, sessionCtx *session.SessionContext, repoDir, baseBranch, branchPointSHA string) error {
	pinned := ""
	if sessionCtx != nil && sessionCtx.RepoContext != nil {
		pinned = strings.TrimSpace(sessionCtx.RepoContext.Commit)
	}
	if pinned != "" {
		return fmt.Errorf(
			"refusing to open a PR from a pinned revision: the analysis ran against commit %s, "+
				"not the tip of %s, and a PR is written against the branch tip. "+
				"Use raise_pr=false to get the diff, or omit the commit to fix at the branch tip",
			pinned, baseBranch)
	}

	// Only meaningful when the base tip is resolvable locally; an unresolvable
	// ref is not evidence of anything.
	if branchPointSHA == "" || baseBranch == "" {
		return nil
	}
	out, err := a.runGit(ctx, repoDir, "rev-parse", "--verify", "--quiet", "origin/"+baseBranch)
	if err != nil {
		return nil
	}
	baseTip := strings.TrimSpace(out)
	if baseTip == "" || baseTip == branchPointSHA {
		return nil
	}
	// Exit 0 means the branch point is on the base branch. Anything else — not
	// an ancestor, or git could not tell — refuses.
	if _, err := a.runGit(ctx, repoDir, "merge-base", "--is-ancestor", branchPointSHA, baseTip); err == nil {
		return nil
	}
	return fmt.Errorf(
		"refusing to open a PR from a revision that is not on %s: the fix was written against %s, "+
			"which git does not find on origin/%s (now at %s), so the PR would carry commits from "+
			"another branch. Use raise_pr=false to get the diff, or re-run against the branch tip",
		baseBranch, branchPointSHA, baseBranch, baseTip)
}

// restoreUnpinnedFixCheckout ensures the working tree is at the base branch tip
// before namedFileMissing and CodeFixer run on an unpinned fix request.
//
// In fix mode without a pinned commit (sessionCtx.RepoContext.Commit == ""),
// repo_clone checks out the target branch tip and blocks the specialist from
// passing a commit parameter (SetCommitFromRequestOnly). However, a specialist
// whose prompt mentions a deployed commit SHA may still run `git checkout <sha>`
// via the cli tool during RCA exploration. If HEAD is left detached on that
// non-branch commit, namedFileMissing checks the wrong tree and CodeFixer writes
// edits against a revision that refusePRFromPinnedRevision will later reject.
func (a *OrchestratorAgent) restoreUnpinnedFixCheckout(ctx context.Context, sessionCtx *session.SessionContext, repoDir string) {
	if repoDir == "" || sessionCtx == nil || sessionCtx.RepoContext == nil {
		return
	}
	if strings.TrimSpace(sessionCtx.RepoContext.Commit) != "" {
		return
	}

	baseBranch := ""
	if sessionCtx.RepoContext.Branch != "" && sessionCtx.RepoContext.Branch != "HEAD" && !looksLikeGitSHA(sessionCtx.RepoContext.Branch) {
		baseBranch = sessionCtx.RepoContext.Branch
	}
	if baseBranch == "" {
		if out, err := a.runGit(ctx, repoDir, "symbolic-ref", "refs/remotes/origin/HEAD", "--short"); err == nil {
			if parsed := strings.TrimPrefix(strings.TrimSpace(out), "origin/"); parsed != "" {
				baseBranch = parsed
			}
		}
	}
	if baseBranch == "" {
		baseBranch = "main"
	}

	out, err := a.runGit(ctx, repoDir, "rev-parse", "--verify", "--quiet", "origin/"+baseBranch)
	if err != nil {
		return
	}
	baseTip := strings.TrimSpace(out)
	if baseTip == "" {
		return
	}

	headOut, err := a.runGit(ctx, repoDir, "rev-parse", "HEAD")
	if err != nil {
		return
	}
	headSHA := strings.TrimSpace(headOut)
	if headSHA == "" || headSHA == baseTip {
		return
	}

	if _, err := a.runGit(ctx, repoDir, "checkout", "--detach", "--force", baseTip); err != nil {
		if a.logger != nil {
			a.logger.Log(common.EventStepFailure, "Failed to restore unpinned fix checkout to base branch tip", map[string]any{
				"repo_dir":    repoDir,
				"base_branch": baseBranch,
				"base_tip":    baseTip,
				"head_sha":    headSHA,
				"error":       err.Error(),
			})
		}
		return
	}
	_, _ = a.runGit(ctx, repoDir, "clean", "-fd")
	if a.logger != nil {
		a.logger.Log(common.EventStepComplete, "Restored working tree to base branch tip after specialist moved HEAD", map[string]any{
			"repo_dir":    repoDir,
			"base_branch": baseBranch,
			"base_tip":    baseTip,
			"prior_head":  headSHA,
		})
	}
}

// seedRepoCloneBranch tells the repo_clone tool which branch to check out when an
// invocation omits an explicit `branch`. It uses the request's target/base branch
// (RepoContext.Branch) — the branch the PR will target — so the working tree and any
// fix branch cut from it start there instead of the remote default branch (e.g. main).
// Empty/HEAD/SHA-shaped values reset the default to "" (the remote default branch):
// SHAs are valid commits but not checkout branches and would be rejected by
// `gh pr create --base <SHA>` ("Base ref must be a branch").
func seedRepoCloneBranch(tool *tools.RepoCloneTool, sessionCtx *session.SessionContext) {
	if tool == nil {
		return
	}
	// The orchestrator and its specialist agents (and therefore this repo_clone
	// tool) are long-lived on the singleton handler and reused across requests, so
	// always overwrite the previous request's value rather than returning early.
	// Reset to "" when there is no valid branch so the clone falls back to the
	// remote default branch instead of leaking the prior request's branch.
	branch := ""
	if sessionCtx != nil && sessionCtx.RepoContext != nil {
		branch = sessionCtx.RepoContext.Branch
	}
	if branch == "HEAD" || looksLikeGitSHA(branch) {
		branch = ""
	}
	tool.SetDefaultBranch(branch)

	// A pinned commit rides alongside the branch rather than replacing it: the
	// branch still governs PR targeting (`gh pr create --base` rejects a SHA),
	// while the commit governs what gets checked out. Reset to "" when absent so
	// a long-lived tool does not leak the previous request's commit.
	commit := ""
	if sessionCtx != nil && sessionCtx.RepoContext != nil {
		commit = sessionCtx.RepoContext.Commit
	}
	tool.SetDefaultCommit(commit)

	// A run that writes a code change works on the revision the request names,
	// not one the model picks during the run. Set on every request for the same
	// no-leak reason as the two values above.
	tool.SetCommitFromRequestOnly(sessionCtx != nil && sessionCtx.Mode == ModeFix)

	// The repository whose setup script may run when it is cloned: the
	// request's, and only for a run that writes a code change. Such a run already
	// builds and tests the repository's code; an explore run only reads it, and
	// cloning for one must not start running that repository's code. Reset to ""
	// otherwise, for the same no-leak reason as the values above.
	requestRepo := ""
	if sessionCtx != nil && sessionCtx.RepoContext != nil && sessionCtx.Mode == ModeFix {
		requestRepo = sessionCtx.RepoContext.URL
	}
	tool.SetRequestRepo(requestRepo)
}

// instructionsRequireWrite reports whether any entry in
// factsData["implementation_instructions"] uses action="write" — the marker
// that the fix legitimately needs to CREATE a file rather than edit one.
// Used to bypass the file-must-exist precondition on the fixer dispatch path.
// Tolerant to malformed shapes: returns false on any decoding hiccup rather
// than panicking, because the precondition gate that calls this is just an
// optimisation — the fixer's own tool-level checks remain authoritative.
func instructionsRequireWrite(factsData map[string]any) bool {
	rawList, ok := factsData["implementation_instructions"].([]any)
	if !ok || len(rawList) == 0 {
		return false
	}
	for _, item := range rawList {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if action, _ := entry["action"].(string); action == "write" {
			return true
		}
	}
	return false
}

// diffAddsFile reports whether a unified diff creates filePath. A fix that
// arrives with the diff it should apply names files that diff adds; they are
// not on disk yet, and must not be mistaken for a path the model made up.
// Paths on both sides go through repoRelativeFilePath, so a file_path carrying
// the repository name in front still matches.
func diffAddsFile(diff, workDir, filePath string) bool {
	if diff == "" || filePath == "" {
		return false
	}
	normalize := func(p string) string {
		return filepath.ToSlash(filepath.Clean(repoRelativeFilePath(workDir, p)))
	}
	want := normalize(filePath)
	fromNothing := false
	for _, line := range strings.Split(diff, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "--- "):
			fromNothing = strings.HasPrefix(strings.TrimPrefix(line, "--- "), "/dev/null")
		case strings.HasPrefix(line, "+++ "):
			if fromNothing {
				added, _, _ := strings.Cut(strings.TrimPrefix(line, "+++ "), "\t")
				added = strings.TrimSpace(added)
				// Git quotes a path that holds special or non-ASCII characters.
				if strings.HasPrefix(added, `"`) {
					if unquoted, err := strconv.Unquote(added); err == nil {
						added = unquoted
					}
				}
				added = strings.TrimPrefix(added, "b/")
				if added != "" && normalize(added) == want {
					return true
				}
			}
			fromNothing = false
		default:
			// A new file's "+++" line directly follows its "--- /dev/null".
			fromNothing = false
		}
	}
	return false
}

// namedFileMissing reports whether the fixer has nothing to work on: the
// analysis named a file that is not in the checkout, and nothing in the request
// creates it. A fix creates a file through an instruction with action "write",
// or through a supplied diff that adds it; in both cases the file is absent for
// a legitimate reason and the fixer must run.
func namedFileMissing(factsData map[string]any, baseDiff, workDir string) bool {
	filePath, _ := factsData["file_path"].(string)
	if filePath == "" || workDir == "" {
		return false
	}
	if instructionsRequireWrite(factsData) || diffAddsFile(baseDiff, workDir, filePath) {
		return false
	}
	// Normalize a possible leading "<repoName>/" segment (ripgrep-relative paths
	// the RCA copies into file_path) before the existence check so the gate
	// doesn't double the segment and false-skip CodeFixer. See
	// repoRelativeFilePath for the full rationale.
	_, err := os.Stat(filepath.Join(workDir, repoRelativeFilePath(workDir, filePath)))
	return os.IsNotExist(err)
}

// dropModelWrittenDiff removes git_diff from a specialist's submission and
// returns the submission as plain JSON. That field is model output: nothing
// computed it from a checkout and nothing applied it, so a caller that applies
// it gets a patch that may not even parse.
//
// The text is rebuilt from the parsed facts rather than edited in place. A
// specialist may wrap its JSON in a code fence or in prose; the paths that
// return the submission parse it strictly, fail on such text, and would hand
// the original back with the diff still in it.
func dropModelWrittenDiff(factsData map[string]any, specialistResult string) string {
	// An answer of literally `null` parses without error into a nil map. There
	// is nothing to remove from it, and marshalling it would turn any such
	// answer into the text "null".
	if factsData == nil {
		return specialistResult
	}
	delete(factsData, "git_diff")
	cleaned, err := json.Marshal(factsData)
	if err != nil {
		return specialistResult
	}
	return string(cleaned)
}

// repoRelativeFilePath normalizes an RCA-emitted file_path so it can be joined
// to the repo root (workDir). ripgrep runs from the parent temp dir and returns
// matches with a leading "<repoName>/" segment, which the RCA copies verbatim
// into file_path. workDir is already the repo root, so a raw filepath.Join
// doubles the segment (".../<repoName>/<repoName>/...") and os.Stat then reports
// the file missing. Strip a single leading "<repoName>/" the same way the fixer
// tools (replace, write_file, file_view) already do, keeping the orchestrator's
// pre-flight existence check consistent with them.
func repoRelativeFilePath(workDir, filePath string) string {
	if workDir == "" || filePath == "" {
		return filePath
	}
	// A path that already resolves is returned untouched. The strip below is a
	// heuristic for ripgrep-relative paths, and it is actively wrong whenever a
	// repository contains a top-level directory named after the repository
	// itself — astropy/astropy, django/django, sympy/sympy, requests/requests,
	// which is the ordinary Python layout. There the prefix is a real segment,
	// removing it makes the caller's existence check fail, and CodeFixer is
	// skipped for a file_path that was correct all along. The run still returns
	// fixed_code from submit_analysis, so the response looks like it carries a
	// fix while git_diff is empty and nothing was ever written.
	//
	// Measured on SWE-bench Verified: 414 of 500 instances (83%) have a gold
	// file path beginning with the repository name, so the heuristic misfired
	// far more often than it helped.
	if _, err := os.Stat(filepath.Join(workDir, filePath)); err == nil {
		return filePath
	}
	repoName := filepath.Base(workDir)
	if repoName == "" || repoName == "." || repoName == string(filepath.Separator) {
		return filePath
	}
	// Handle both forward and backward slashes to ensure cross-platform compatibility
	slashedPath := filepath.ToSlash(filePath)
	trimmed := strings.TrimPrefix(slashedPath, repoName+"/")
	if strings.Contains(filePath, "\\") {
		return filepath.FromSlash(trimmed)
	}
	return trimmed
}

// generateBranchName creates an intelligent branch name based on the issue title.
// When operator skills are present it lets the LLM follow the team's branch
// convention (prefix, separators, casing); the result is sanitized to a valid
// git ref and given a uniqueness suffix. With no skills, or on any failure, it
// uses the deterministic "fix/<slug>-<ts>" default (unchanged behavior).
func (a *OrchestratorAgent) generateBranchName(ctx context.Context, title, skills string) string {
	if strings.TrimSpace(skills) != "" {
		if name := a.generateSkillAwareBranchName(ctx, title, skills); name != "" {
			return name
		}
	}

	// Use regex to sanitize branch name (same logic as CodeFixerAgent)
	var invalidChars = regexp.MustCompile(`[^a-z0-9-_/]+`)
	sanitizedTitle := strings.ReplaceAll(strings.ToLower(title), " ", "-")
	sanitizedTitle = invalidChars.ReplaceAllString(sanitizedTitle, "")
	if len(sanitizedTitle) > 40 {
		sanitizedTitle = sanitizedTitle[:40]
	}

	// Add timestamp suffix to ensure uniqueness
	timestamp := fmt.Sprintf("%d", time.Now().Unix())
	branchName := fmt.Sprintf("fix/%s-%s", sanitizedTitle, timestamp)

	return branchName
}

// sanitizeBranchRef coerces an arbitrary string into a valid lowercase git ref
// slug (letters, digits, '-', '_', '/'), trimmed and length-capped. Returns ""
// when nothing usable remains.
func sanitizeBranchRef(raw string) string {
	invalidChars := regexp.MustCompile(`[^a-z0-9-_/]+`)
	s := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), " ", "-")
	s = invalidChars.ReplaceAllString(s, "")
	s = strings.Trim(s, "-/")
	if len(s) > 60 {
		s = strings.Trim(s[:60], "-/")
	}
	return s
}

// generateSkillAwareBranchName asks the LLM for a branch name that follows the
// operator skills' convention, then sanitizes it and appends a uniqueness
// suffix. Returns "" on any failure so the caller can fall back.
func (a *OrchestratorAgent) generateSkillAwareBranchName(ctx context.Context, title, skills string) string {
	prompt := fmt.Sprintf(`You generate a git branch name for an automated code fix.
%sRULES:
- Output ONLY the branch name on a single line, nothing else.
- Valid git ref: lowercase letters, digits, hyphens, underscores and slashes only; no spaces.
- Follow the branch-naming convention in the operator-skills section above (prefix, separators, casing). If it does not specify one, use a "fix/<short-slug>" style.
- Keep it under 60 characters. Do NOT add a date or numeric uniqueness suffix — one is appended automatically.

Change title: %s

Branch name:`, operatorSkillsPromptBlock(skills), title)

	resp, err := a.llmClient.GenerateContent(ctx, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeHuman, prompt),
	})
	if err != nil || len(resp.Choices) == 0 {
		a.logger.Log(common.EventStepFailure, "Skill-aware branch name generation failed; using deterministic default", map[string]any{"error": fmt.Sprintf("%v", err)})
		return ""
	}
	firstLine := strings.SplitN(strings.TrimSpace(resp.Choices[0].Content), "\n", 2)[0]
	slug := sanitizeBranchRef(firstLine)
	if slug == "" {
		return ""
	}
	return fmt.Sprintf("%s-%d", slug, time.Now().Unix())
}

// generateSkillAwareCommitMessage asks the LLM for a commit message that follows
// the operator skills' convention (format, structure, trailers). Returns "" on
// any failure so the caller can fall back to the default title/description.
func (a *OrchestratorAgent) generateSkillAwareCommitMessage(ctx context.Context, title, description, skills string, repoSkill *planners.RepoSkill) string {
	// Keep the description context bounded — the commit message should be concise.
	if len(description) > 1500 {
		description = description[:1500]
	}
	// repoSkill, if any, is the repo's own commit-message skill (already
	// identified by classifyRepoSkillForStep from this repo's actual skill
	// names — conventions like type(scope): subject vary per repo and aren't
	// hardcoded here) — respect it the same way the ReAct agent already
	// respects repo skills, instead of only following operator guidance.
	promptSkills := operatorSkillsPromptBlock(skills) + repoSkillPromptBlock(repoSkill)
	prompt := fmt.Sprintf(`You write a git commit message for an automated code fix.
%sRULES:
- Output ONLY the commit message (subject line, then optional body), nothing else.
- Follow the commit-message convention in the operator-skills/repo-skill section above (subject format/prefix, line length, required trailers). If neither specifies one, use a concise conventional-commit subject plus a short body.
- Do not wrap the message in code fences or quotes.

Proposed title: %s
Change summary: %s

Commit message:`, promptSkills, title, description)

	resp, err := a.llmClient.GenerateContent(ctx, []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeHuman, prompt),
	})
	if err != nil || len(resp.Choices) == 0 {
		a.logger.Log(common.EventStepFailure, "Skill-aware commit message generation failed; using default", map[string]any{"error": fmt.Sprintf("%v", err)})
		return ""
	}
	msg := strings.TrimSpace(resp.Choices[0].Content)
	// Defensively strip a leading/trailing code fence if the model added one.
	msg = strings.TrimSpace(strings.Trim(msg, "`"))
	return msg
}

// buildCommitHeredoc builds a `git commit -F -` command using a heredoc whose
// delimiter is guaranteed not to appear as a standalone line in the message. A
// colliding line would terminate the heredoc early and silently truncate the
// commit message — more likely now that the message can be LLM-generated from
// operator skills. Uses a single-quoted delimiter so the body is taken
// literally (no shell expansion).
func buildCommitHeredoc(commitMsg string) string {
	delimiter := "EOF_COMMIT_MSG"
	if commitMsgHasDelimiterLine(commitMsg, delimiter) {
		delimiter = fmt.Sprintf("EOF_COMMIT_MSG_%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("git commit -F - <<'%s'\n%s\n%s", delimiter, commitMsg, delimiter)
}

// commitMsgHasDelimiterLine reports whether any line of msg is exactly the
// heredoc delimiter (which is how a quoted heredoc decides to terminate).
func commitMsgHasDelimiterLine(msg, delimiter string) bool {
	for _, line := range strings.Split(msg, "\n") {
		if line == delimiter {
			return true
		}
	}
	return false
}

// commitChanges commits the current changes with appropriate message
func (a *OrchestratorAgent) commitChanges(ctx context.Context, title, description, skills string) error {
	// Use CLI tool for git operations
	// Must use currentWorkingDir (updated after repo_clone), not workspaceDir (static init value)
	cliTool := tools.NewCLITool(a.currentWorkingDir)

	// Use repository helper to find the actual git repository directory
	repoHelper := tools.NewRepositoryHelper()
	actualRepoDir := repoHelper.FindRepositoryDirectoryFromBase(a.currentWorkingDir)

	// Configure git user with bot credentials
	configResult := cliTool.Execute(ctx, map[string]any{
		"command":           "git config user.name 'nudgebee-bot' && git config user.email 'bot@nudgebee.com'",
		"working_directory": actualRepoDir,
	})
	if configResult.Status != "success" {
		return fmt.Errorf("failed to configure git user: %s", configResult.Error)
	}

	// Add all changes
	addResult := cliTool.Execute(ctx, map[string]any{
		"command":           "git add .",
		"working_directory": actualRepoDir,
	})
	if addResult.Status != "success" {
		return fmt.Errorf("failed to add changes: %s", addResult.Error)
	}

	// Create commit with title and description
	commitMsg := title
	if description != "" {
		commitMsg = fmt.Sprintf("%s\n\n%s", title, description)
	}

	// When operator skills or the repo's own commit-message skill are present,
	// let them shape the commit message (format, prefix, trailers). The repo
	// skill's name isn't hardcoded — classifyRepoSkillForStep asks the LLM to
	// pick it, if any, from this repo's actual skill list. Fall back to the
	// default above on failure or when neither is present.
	repoCommitSkill := a.classifyRepoSkillForStep(ctx, actualRepoDir, "writing git commit messages (format, type/scope conventions, trailers)")
	if strings.TrimSpace(skills) != "" || repoCommitSkill != nil {
		if msg := a.generateSkillAwareCommitMessage(ctx, title, description, skills, repoCommitSkill); msg != "" {
			commitMsg = msg
		}
	}

	// Use heredoc to avoid shell escaping issues with special characters
	// This is safer than using -m with quoted strings
	heredocCmd := buildCommitHeredoc(commitMsg)

	commitResult := cliTool.Execute(ctx, map[string]any{
		"command":           heredocCmd,
		"working_directory": actualRepoDir,
	})
	if commitResult.Status != "success" {
		return fmt.Errorf("failed to commit changes: %s", commitResult.Error)
	}

	a.logger.Log(common.EventStepComplete, "Changes committed", map[string]any{
		"title":              title,
		"description_length": len(description),
	})

	return nil
}

// repoCloneFailure reports whether this run attempted to clone the repository and
// never succeeded, along with the last error git returned. A run that never
// called repo_clone at all (a local-path analysis, or a pre-seeded workspace) is
// not a failure — only an attempted-and-failed clone is.
func (a *OrchestratorAgent) repoCloneFailure() (string, bool) {
	if a.toolTracker == nil {
		return "", false
	}
	attempted := false
	reason := ""
	for _, inv := range a.toolTracker.GetInvocations() {
		if inv.ToolName != "repo_clone" {
			continue
		}
		if inv.Status == "success" {
			return "", false
		}
		attempted = true
		if inv.Error != "" {
			reason = inv.Error
		}
	}
	if !attempted {
		return "", false
	}
	if reason == "" {
		reason = "no successful repo_clone invocation"
	}
	return reason, true
}

// updateWorkingDirectoryFromToolInvocations checks tool tracker for repo_clone invocations
// and updates the working directory to the cloned repository path
func (a *OrchestratorAgent) updateWorkingDirectoryFromToolInvocations() {
	if a.toolTracker == nil {
		a.logger.Log(common.EventStepFailure, "Tool tracker is nil - cannot update working directory", map[string]any{
			"hint": "EnableToolTracking may not have been called",
		})
		return
	}

	// Check all tool invocations for repo_clone
	invocations := a.toolTracker.GetInvocations()
	a.logger.Log(common.EventStepStart, "Checking tool invocations for repo_clone", map[string]any{
		"total_invocations": len(invocations),
		"tool_tracker_id":   fmt.Sprintf("%p", a.toolTracker),
	})

	for _, inv := range invocations {
		if inv.ToolName == "repo_clone" {
			a.logger.Log(common.EventStepStart, "Found repo_clone invocation", map[string]any{
				"invocation_id": inv.ID,
				"status":        inv.Status,
				"has_output":    inv.Output != nil,
			})

			if inv.Status != "success" {
				a.logger.Log(common.EventStepFailure, "Skipping repo_clone - status is not success", map[string]any{
					"status": inv.Status,
					"error":  inv.Error,
				})
				continue
			}

			// Extract local_path from the tool output
			if outputMap, ok := inv.Output.(map[string]any); ok {
				a.logger.Log(common.EventStepStart, "repo_clone output is a map", map[string]any{
					"has_data_field": outputMap["data"] != nil,
					"output_keys":    fmt.Sprintf("%v", getMapKeys(outputMap)),
				})

				// UPDATED: Tool tracker stores result.Data directly, so local_path is at the top level
				// Try to extract local_path directly from outputMap first
				if localPath, ok := outputMap["local_path"].(string); ok && localPath != "" {
					a.logger.Log(common.EventStepComplete, "Detected repo_clone invocation - updating working directory from top-level local_path", map[string]any{
						"local_path":    localPath,
						"invocation_id": inv.ID,
					})
					a.SetWorkingDirectory(localPath)
					return // Use the first successful clone
				}

				// Fallback: Check for nested data field (legacy structure)
				if dataMap, ok := outputMap["data"].(map[string]any); ok {
					a.logger.Log(common.EventStepStart, "repo_clone data field is a map (legacy structure)", map[string]any{
						"has_local_path": dataMap["local_path"] != nil,
						"data_keys":      fmt.Sprintf("%v", getMapKeys(dataMap)),
					})

					if localPath, ok := dataMap["local_path"].(string); ok && localPath != "" {
						a.logger.Log(common.EventStepComplete, "Detected repo_clone invocation - updating working directory from nested data.local_path", map[string]any{
							"local_path":    localPath,
							"invocation_id": inv.ID,
						})
						a.SetWorkingDirectory(localPath)
						return // Use the first successful clone
					}
				}

				// If we get here, local_path wasn't found in either location
				a.logger.Log(common.EventStepFailure, "local_path not found in repo_clone output", map[string]any{
					"output_keys":          fmt.Sprintf("%v", getMapKeys(outputMap)),
					"has_top_level_path":   outputMap["local_path"] != nil,
					"has_nested_data":      outputMap["data"] != nil,
					"top_level_path_type":  fmt.Sprintf("%T", outputMap["local_path"]),
					"top_level_path_value": outputMap["local_path"],
				})
			} else {
				a.logger.Log(common.EventStepFailure, "repo_clone output is not a map", map[string]any{
					"output_type": fmt.Sprintf("%T", inv.Output),
				})
			}
		}
	}

	a.logger.Log(common.EventStepFailure, "No valid repo_clone invocation found - working directory not updated", map[string]any{
		"current_workspace_dir": a.workspaceDir,
		"current_working_dir":   a.currentWorkingDir,
	})
}

// SetWorkingDirectory updates the central working directory for all operations
// getFixVerifier lazily constructs the harness-run fix verifier.
func (a *OrchestratorAgent) getFixVerifier() *FixVerifier {
	if a.fixVerifier == nil {
		a.fixVerifier = NewFixVerifier(a.logger, a.config.Agent.BuildVerifyTimeout)
	}
	return a.fixVerifier
}

func (a *OrchestratorAgent) SetWorkingDirectory(dir string) {
	if dir != "" {
		// Sanitize: remove embedded quotes and clean the path
		dir = strings.ReplaceAll(dir, `"`, "")
		dir = strings.TrimSpace(dir)
		dir = filepath.Clean(dir)

		a.currentWorkingDir = dir

		// Update CodeFixer agent's workspace directory and planner context
		if a.codeFixerAgent != nil {
			a.codeFixerAgent.WorkspaceDir = dir
			// Update the planner's secureContext with new working directory
			if a.codeFixerAgent.Planner != nil {
				a.codeFixerAgent.Planner.SetSecureContext("working_directory", dir)
			}
		}

		// Update CodeReviewAgent's workspace directory
		if a.codeReviewAgent != nil {
			a.codeReviewAgent.workspaceDir = dir
		}

		a.logger.Log(common.EventStepComplete, "Updated orchestrator working directory", map[string]any{
			"working_directory": dir,
		})
	}
}

// GetWorkingDirectory returns the current working directory
func (a *OrchestratorAgent) GetWorkingDirectory() string {
	return a.currentWorkingDir
}

// EnableToolTracking implements the ToolTrackable interface to accept a shared tracker from the handler
func (a *OrchestratorAgent) EnableToolTracking(tracker *common.ToolInvocationTracker, logger *common.Logger) {
	a.toolTracker = tracker
	a.logger.Log(common.EventAnalysisStart, "Orchestrator received shared tool tracker", map[string]any{
		"tracker_id": "shared_from_handler",
	})

	// Recreate specialist agents with the shared tracker
	a.codeAgent = NewCodeAgentWithTracker(a.config, a.llmClient, a.gitClient, a.logger, a.workspaceDir, tracker)
	a.errorRCAAgent = NewErrorRCAAgentWithTracker(a.config, a.llmClient, a.gitClient, a.logger, a.workspaceDir, tracker)
	a.performanceDebuggerAgent = NewPerformanceDebuggerAgentWithTracker(a.config, a.llmClient, a.gitClient, a.logger, a.workspaceDir, tracker)
	// The fixer keeps its tiered client across recreation.
	a.codeFixerAgent = NewCodeFixerAgentWithTracker(a.currentFixerClient(), a.logger, a.workspaceDir, a.config, tracker)

	// Set tool tracker on CodeAgent
	if a.codeAgent != nil {
		a.codeAgent.SetToolTracker(tracker)
		a.logger.Log(common.EventAnalysisStart, "Set tool tracker on CodeAgent", map[string]any{
			"code_agent_updated": true,
		})
	}

	a.logger.Log(common.EventAnalysisStart, "Recreated specialist agents with shared tracker", map[string]any{
		"code_agent_updated":  true,
		"rca_agent_updated":   true,
		"perf_agent_updated":  true,
		"fixer_agent_updated": true,
	})
}

// extractModifiedFiles extracts a list of modified file paths from the merged analysis data.
func (a *OrchestratorAgent) extractModifiedFiles(mergedData map[string]any) []string {
	var files []string

	// Try files_modified (array of strings or array of maps)
	if filesModified, ok := mergedData["files_modified"]; ok {
		switch fm := filesModified.(type) {
		case []any:
			for _, f := range fm {
				switch fv := f.(type) {
				case string:
					files = append(files, fv)
				case map[string]any:
					if fp, ok := fv["file_path"].(string); ok {
						files = append(files, fp)
					} else if fp, ok := fv["path"].(string); ok {
						files = append(files, fp)
					}
				}
			}
		case []string:
			files = append(files, fm...)
		}
	}

	// Fallback to single file_path
	if len(files) == 0 {
		if fp, ok := mergedData["file_path"].(string); ok && fp != "" {
			files = append(files, fp)
		}
	}

	return files
}

// checkExistingPRs checks for existing open PRs that modify the same files.
// Returns (existingPRURL, isDuplicate).
// DISABLED: This function is temporarily disabled because the current implementation
// only checks file overlap, which causes false positives when different issues
// affect the same file (e.g., two different CVEs in the same Dockerfile).
// TODO: Re-enable with smarter duplicate detection that considers:
// - Same CVE/issue being fixed (not just file overlap)
// - PR title/description similarity
// - Actual code change comparison
//
// func (a *OrchestratorAgent) checkExistingPRs(ctx context.Context, sessionCtx *session.SessionContext, modifiedFiles []string) (string, bool) {
// 	if len(modifiedFiles) == 0 {
// 		return "", false
// 	}
//
// 	repoHelper := tools.NewRepositoryHelper()
// 	actualRepoDir := repoHelper.FindRepositoryDirectoryFromBase(a.workspaceDir)
//
// 	// Use gh CLI to list open PRs with file information
// 	githubToken := ""
// 	if sessionCtx.Credentials != nil && sessionCtx.Credentials.Token != "" {
// 		githubToken = sessionCtx.Credentials.Token
// 	}
// 	ghTool := tools.NewGHToolWithToken(a.workspaceDir, githubToken)
// 	result := ghTool.Execute(ctx, map[string]any{
// 		"args":              []any{"pr", "list", "--state", "open", "--json", "number,title,files,url", "--limit", "30"},
// 		"working_directory": actualRepoDir,
// 	})
//
// 	if result.Status != "success" {
// 		a.logger.Log(common.EventStepFailure, "Failed to list existing PRs for dedup check", map[string]any{
// 			"error": result.Error,
// 		})
// 		return "", false // Don't block PR creation if we can't check
// 	}
//
// 	// Parse the JSON output
// 	var prs []struct {
// 		Number int    `json:"number"`
// 		Title  string `json:"title"`
// 		URL    string `json:"url"`
// 		Files  []struct {
// 			Path string `json:"path"`
// 		} `json:"files"`
// 	}
//
// 	// The result may be in Data, Result, or Observation
// 	jsonStr := result.Result
// 	if jsonStr == "" {
// 		jsonStr = result.Observation
// 	}
// 	if result.Data != nil {
// 		if dataMap, ok := result.Data.(map[string]any); ok {
// 			if stdout, ok := dataMap["stdout"].(string); ok {
// 				jsonStr = stdout
// 			}
// 		}
// 	}
//
// 	if err := json.Unmarshal([]byte(jsonStr), &prs); err != nil {
// 		a.logger.Log(common.EventStepFailure, "Failed to parse PR list JSON for dedup check", map[string]any{
// 			"error":    err.Error(),
// 			"raw_json": jsonStr[:min(len(jsonStr), 200)],
// 		})
// 		return "", false
// 	}
//
// 	// Check each open PR for file overlap
// 	// Note: Only exact path matching - no basename matching to avoid false positives
// 	// in monorepos where multiple services have files with same names (Dockerfile, etc.)
// 	modifiedFileSet := make(map[string]bool)
// 	for _, f := range modifiedFiles {
// 		modifiedFileSet[f] = true
// 	}
//
// 	for _, pr := range prs {
// 		overlapCount := 0
// 		for _, prFile := range pr.Files {
// 			if modifiedFileSet[prFile.Path] {
// 				overlapCount++
// 			}
// 		}
//
// 		// If more than half the files overlap, consider it a duplicate
// 		if overlapCount > 0 && (overlapCount >= len(modifiedFiles)/2 || overlapCount >= len(pr.Files)/2) {
// 			a.logger.Log(common.EventStepComplete, "Found existing PR with overlapping files", map[string]any{
// 				"existing_pr_number": pr.Number,
// 				"existing_pr_title":  pr.Title,
// 				"existing_pr_url":    pr.URL,
// 				"overlap_count":      overlapCount,
// 				"modified_files":     modifiedFiles,
// 			})
// 			return pr.URL, true
// 		}
// 	}
//
// 	return "", false
// }

// validateFixCompleteness checks if the fixer executed a substantive portion of the instructions.
// Logs warnings if the fix appears incomplete (e.g., only imports added, no logic changes).
func (a *OrchestratorAgent) validateFixCompleteness(fixerResult map[string]any, factsData map[string]any, attempt int) {
	// Count expected file-modifying instructions (exclude "verify" actions)
	expectedCount := 0
	if instructions, ok := factsData["implementation_instructions"].([]any); ok {
		for _, instr := range instructions {
			if instrMap, ok := instr.(map[string]any); ok {
				action, _ := instrMap["action"].(string)
				if action != "verify" {
					expectedCount++
				}
			}
		}
	}
	if expectedCount == 0 {
		return // No instructions to validate against
	}

	// Count files actually modified
	modifiedFiles := a.extractModifiedFiles(fixerResult)
	executedCount := len(modifiedFiles)

	// Check for import-only changes (common partial fix pattern)
	isImportOnly := true
	if execSummary, ok := fixerResult["execution_summary"].(string); ok {
		importKeywords := []string{"import", "require", "from ", "include"}
		hasImportMention := false
		for _, kw := range importKeywords {
			if strings.Contains(strings.ToLower(execSummary), kw) {
				hasImportMention = true
				break
			}
		}
		logicKeywords := []string{"retry", "wrap", "refactor", "replace", "fix", "update", "change", "modify", "add logic", "implement"}
		hasLogicMention := false
		for _, kw := range logicKeywords {
			if strings.Contains(strings.ToLower(execSummary), kw) {
				hasLogicMention = true
				break
			}
		}
		if hasLogicMention || !hasImportMention {
			isImportOnly = false
		}
	}

	// Log completeness assessment
	completenessRatio := float64(executedCount) / float64(expectedCount)
	if completenessRatio < 0.5 || isImportOnly {
		a.logger.Log(common.EventStepFailure, "WARNING: Fix may be incomplete", map[string]any{
			"attempt":            attempt,
			"expected_steps":     expectedCount,
			"files_modified":     executedCount,
			"completeness_ratio": completenessRatio,
			"import_only":        isImportOnly,
			"modified_files":     modifiedFiles,
		})
	} else {
		a.logger.Log(common.EventStepComplete, "Fix completeness check passed", map[string]any{
			"attempt":            attempt,
			"expected_steps":     expectedCount,
			"files_modified":     executedCount,
			"completeness_ratio": completenessRatio,
		})
	}
}

// isTransientLLMError checks if a specialist agent error was caused by a transient LLM issue.
// These errors bubble up through the chain: LLM client → planner → agent → orchestrator.
func isTransientLLMError(err error) bool {
	if err == nil {
		return false
	}
	errStr := err.Error()
	if !strings.Contains(errStr, "LLM generation failed") {
		return false
	}
	return strings.Contains(errStr, "504") ||
		strings.Contains(errStr, "503") ||
		strings.Contains(errStr, "500") ||
		strings.Contains(errStr, "DEADLINE_EXCEEDED") ||
		strings.Contains(errStr, "deadline exceeded") ||
		strings.Contains(errStr, "service unavailable") ||
		strings.Contains(errStr, "connection reset")
}
