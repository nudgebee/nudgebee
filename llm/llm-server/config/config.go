package config

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/spf13/viper"
)

func (c *appConfig) GetString(key string, defaultValue string) string {
	val := viper.GetString(key)
	if val == "" {
		return defaultValue
	}
	return val
}

func (c *appConfig) GetInt(key string, defaultValue int) int {
	if !viper.IsSet(key) {
		return defaultValue
	}
	return viper.GetInt(key)
}

func (c *appConfig) GetBool(key string, defaultValue bool) bool {
	if !viper.IsSet(key) {
		return defaultValue
	}
	return viper.GetBool(key)
}

func (c *appConfig) GetFloat64(key string, defaultValue float64) float64 {
	if !viper.IsSet(key) {
		return defaultValue
	}
	return viper.GetFloat64(key)
}

var Config appConfig

// SERVICE_NAME is the worker_type used in the leader-election table (nb_workers).
// Defaults to "llm-server" so production behavior is unchanged.
//
// To run leader jobs locally, a developer needs BOTH knobs:
// LLM_SERVER_SCHEDULER_LEADER_ELIGIBLE=true to be electable at all (see
// IsSchedulerLeaderEligible), and LLM_SERVER_SERVICE_NAME=llm-server-<dev> to be
// elected in a private pool. The second without the first is silent — the process
// heartbeats and never wins. The first without the second used to make the
// laptop leader of the shared fleet; IsSchedulerLeaderEligible now refuses it.
var SERVICE_NAME = func() string {
	if v := os.Getenv("LLM_SERVER_SERVICE_NAME"); v != "" {
		return v
	}
	return DefaultServiceName
}()

// DefaultServiceName is the shared worker pool every cluster replica joins.
const DefaultServiceName = "llm-server"

// WorkspaceHTTPClientTimeout is the HTTP client timeout every tool uses when
// calling into a workspace pod (workspace.NewWorkspaceManager). Defined here
// rather than in the workspace package so both that client timeout and the
// LlmServerWorkspaceCommandTimeout default below derive from one number,
// instead of two independently-hardcoded values that would otherwise have to
// be kept in sync by hand.
const WorkspaceHTTPClientTimeout = 60 * time.Second

// workspaceCommandTimeoutBuffer is the safety margin left under
// WorkspaceHTTPClientTimeout for LlmServerWorkspaceCommandTimeout's default,
// so the workspace pod's failure response has time to travel back before the
// caller's own HTTP timeout also fires.
const workspaceCommandTimeoutBuffer = 2 * time.Second

type appConfig struct {
	Port string `mapstructure:"port"`

	// AI Assistant identity (white-labeling)
	AIAssistantName    string `mapstructure:"llm_server_ai_assistant_name"`
	AIAssistantCompany string `mapstructure:"llm_server_ai_assistant_company"`

	NudgebeeEncryptionKey string `mapstructure:"nudgebee_encryption_key"`

	ServiceApiServerToken       string `mapstructure:"action_api_server_token"`
	ServiceApiServerTokenHeader string `mapstructure:"action_api_server_token_header"`
	ServiceEndpoint             string `mapstructure:"service_api_server_url"`
	// ServiceApiServerTimeoutSeconds caps the time allowed for calls to the main services-server API.
	ServiceApiServerTimeoutSeconds int `mapstructure:"service_api_server_timeout_seconds"`

	WorkflowServerEndpoint string `mapstructure:"workflow_server_url"`
	// WorkflowServerToken is sent as X-ACTION-TOKEN on every call to the workflow server.
	WorkflowServerToken string `mapstructure:"workflow_server_token"`

	LlmServerTokenHeader     string `mapstructure:"llm_server_token_header"`
	LlmServerToken           string `mapstructure:"llm_server_token"`
	LlmServerUrl             string `mapstructure:"llm_server_url"`
	LlmServerDBUrl           string `mapstructure:"llm_server_db_url"`
	LlmServerDBMaxConnection int    `mapstructure:"llm_server_db_max_connection"`
	LlmServerDBMinConnection int    `mapstructure:"llm_server_db_min_connection"`
	// LlmServerDBIdleMinutes defines how long a database connection can remain idle before being closed.
	LlmServerDBIdleMinutes int `mapstructure:"llm_server_db_idle_minutes"`

	Env string `mapstructure:"env"`

	BaseUrl string `mapstructure:"base_url"`

	RelayServerEndpoint  string `mapstructure:"relay_server_endpoint"`
	RelayServerSecretKey string `mapstructure:"relay_server_secret_key"`
	LlmServerJwtSecret   string `mapstructure:"llm_server_jwt_secret"`

	OtelServiceName          string `mapstructure:"otel_service_name"`
	OtelExporterOtlpEndpoint string `mapstructure:"otel_exporter_otlp_endpoint"`

	OtelExporter                   string `mapstructure:"otel_exporter"`
	OtelTracesExporter             string `mapstructure:"otel_traces_exporter"`
	OtelExporterOtlpTracesEndpoint string `mapstructure:"otel_exporter_otlp_traces_endpoint"`

	OtelMetricsExporter             string `mapstructure:"otel_metrics_exporter"`
	OtelExporterOtlpMetricsEndpoint string `mapstructure:"otel_exporter_otlp_metrics_endpoint"`
	OtelLogsExporter                string `mapstructure:"otel_logs_exporter"`

	// OtelGrpcTimeoutSeconds caps the duration of any individual gRPC call to the OTEL collector.
	OtelGrpcTimeoutSeconds int `mapstructure:"otel_grpc_timeout_seconds"`
	OtelGrpcMaxMsgSize     int `mapstructure:"otel_grpc_max_msg_size"`

	LogsStreamToFetch int    `mapstructure:"logs_stream_to_fetch"`
	RAGServerUrl      string `mapstructure:"rag_server_url"`
	RAGServerToken    string `mapstructure:"rag_server_token"`

	// PII detector within the egressfilter family. When the master
	// LlmServerEgressFilterEnabled is on, the wrapper is installed for every
	// LLM call — but PII scrubbing itself is a per-tenant opt-in (see the
	// tenant_config `pii_enabled` column and EffectivePIIEnabled). Env-level
	// PII enable/disable was removed 2026-07-30 in favor of tenant control;
	// operators toggle the whole subsystem via the master switch.
	//
	// NER default and timeout below are the platform-wide baseline shown to
	// tenants as "Use platform default (X)" — a tenant admin can override on
	// their own config row. Secrets stay owned by the egressfilter secrets
	// detector, so the PII scrub request never sets scrub_secrets.
	LlmServerEgressFilterPIINerEnabled     bool `mapstructure:"llm_server_egressfilter_pii_ner_enabled"`
	LlmServerEgressFilterPIITimeoutSeconds int  `mapstructure:"llm_server_egressfilter_pii_timeout_seconds"`
	// Outage policy for the PII scrubber. Same vocabulary as the secrets
	// detector's mode (which owns "detect" / "enforce" / future "redact"),
	// so ops reason about one word across the family:
	//   - "detect"  (default) — scrubber up: scrub-and-forward; scrubber down:
	//                forward RAW to the LLM (fail-OPEN, availability wins).
	//   - "enforce" — scrubber up: scrub-and-forward; scrubber down:
	//                return an error (fail-CLOSED, no raw PII to the LLM
	//                under any circumstance). For regulated tenants
	//                (HIPAA / GDPR) where a bypass is unacceptable.
	// Any unrecognized value is treated as "detect" so a typo can never
	// silently escalate a tenant to fail-closed and break traffic.
	LlmServerEgressFilterPIIMode string `mapstructure:"llm_server_egressfilter_pii_mode"`
	// Detection backend for the PII scrub wrapper:
	//   - "inprocess" (default, 2026-08-04) — Go in-process regex only
	//                  (EMAIL, PHONE). No HTTP hop, sub-ms per call, no
	//                  remote dependency. Loses NER coverage — PERSON /
	//                  LOCATION not detected. Right choice for the SRE
	//                  workloads this platform runs, where spaCy NER on
	//                  ops content produced ~0% precision (see 3-round
	//                  allowlist arc: #35439/#35440/#35446) and free-
	//                  text names/places are rare. Secrets are always
	//                  handled in-process by the egressfilter secret
	//                  rules; this knob only affects PII detection.
	//   - "http"      — batch POST to ml-k8s-server /scrub. Runs Python
	//                  Tier-1 regex + Tier-2 NER + infra allowlist.
	//                  Higher recall (catches PERSON/LOCATION), higher
	//                  latency (~50-200ms round-trip), depends on Python
	//                  service availability. Set this if you have a
	//                  regulated tenant that needs NER; a better NER
	//                  backend is on the roadmap so both modes should
	//                  eventually converge.
	// Case-insensitive; leading/trailing whitespace trimmed. Any
	// unrecognized value falls through to the old default "http" so a
	// typo cannot silently disable coverage (asserted by
	// TestScrubbedLLM_InProcessBackend_ConfigValueTolerance).
	LlmServerEgressFilterPIIBackend string `mapstructure:"llm_server_egressfilter_pii_backend"`
	MLK8sServerURL                  string `mapstructure:"ml_k8s_server_url"`

	// LLM specific configs
	LlmProvider               string `mapstructure:"llm_provider"`
	LlmModel                  string `mapstructure:"llm_model_name"`
	LlmModelFallbacks         string `mapstructure:"llm_model_fallbacks"`
	LlmProviderApiEndpoint    string `mapstructure:"llm_provider_api_endpoint"`
	LlmProviderApiKey         string `mapstructure:"llm_provider_api_key"`
	LlmProviderApiVersion     string `mapstructure:"llm_provider_api_version"`
	LlmProviderApiType        string `mapstructure:"llm_provider_api_type"`
	LlmProviderRegion         string `mapstructure:"llm_provider_region"`
	LlmProviderAccessKey      string `mapstructure:"llm_provider_access_key"`
	LlmProviderSecretKey      string `mapstructure:"llm_provider_secret_key"`
	LlmProviderSessionToken   string `mapstructure:"llm_provider_session_token"`
	LlmProviderEnbeddingModel string `mapstructure:"llm_provider_embedding_model"`
	LlmProviderMaxRetries     int    `mapstructure:"llm_provider_max_retries"`
	LlmProviderThinkingLevel  string `mapstructure:"llm_provider_thinking_level"` // empty (default): use per-model default; "minimal"/"low"/"medium"/"high": explicit level

	// ENV counterparts of the LLM-integration keys that, until now, only a DB
	// integration could supply. Every other credential/endpoint key already has
	// one; these did not, so an env-configured deployment (on-prem, test, local)
	// had no way to set them at all — see resolveLLMAuthSettings and
	// getLLMDisableThinking. Each sits BELOW its DB counterpart, matching the
	// package rule that DB always beats ENV, so leaving them unset reproduces
	// the previous behaviour exactly.
	//
	// LlmDisableThinking opts an OpenAI-compatible server out of chat-template
	// thinking (chat_template_kwargs {"enable_thinking": false}) — the vLLM/Qwen3
	// switch. Distinct from LlmProviderThinkingBudget, which only the Gemini and
	// Bedrock-Anthropic clients translate.
	LlmDisableThinking        bool   `mapstructure:"llm_disable_thinking"`
	LlmAuthType               string `mapstructure:"llm_auth_type"` // "api_key" (default) or "oauth_client_credentials"
	LlmOAuthTokenURL          string `mapstructure:"llm_oauth_token_url"`
	LlmOAuthClientID          string `mapstructure:"llm_oauth_client_id"`
	LlmOAuthClientSecret      string `mapstructure:"llm_oauth_client_secret"`
	LlmOAuthScope             string `mapstructure:"llm_oauth_scope"`
	LlmExtraHeaders           string `mapstructure:"llm_extra_headers"`
	LlmProviderDeploymentName string `mapstructure:"llm_provider_deployment_name"` // Azure deployment when it differs from the model name
	LlmProviderApiStyle       string `mapstructure:"llm_provider_api_style"`       // Azure OpenAI wire style: v1 (default) or classic
	// Configured fallback, reference form only: name a slot ENV or DB already
	// defines (e.g. "env:tier:summary") rather than restating a whole provider
	// config in environment variables. The owned-slot form stays DB-only.
	LlmFallbackRefSource string `mapstructure:"llm_fallback_ref_source"`
	LlmFallbackRefModel  string `mapstructure:"llm_fallback_ref_model"`

	// LlmThinkingLevelNativeEnabled sends a model's NATIVE thinking control instead of
	// the legacy numeric budget, for models whose documented control is a level.
	//
	// Gemini 3 documents thinking_level as the current parameter and thinking_budget as
	// back-compat only, and treats both as "relative allowances for thinking rather than
	// strict token guarantees". Because googleai suppresses the level whenever a budget
	// is also present (Gemini rejects both on the wire), attaching a budget is what has
	// kept every Gemini 3 call on the legacy parameter. When true, no budget is attached
	// for level-native models so the level actually reaches the API.
	//
	// Flag-gated because it changes the parameter sent on the majority of production
	// calls; rollback is a config flip, not a revert.
	//
	// Defaults ON. The budget it replaces provably does not bind: auto-path agents
	// (logs, recommendations, prometheus, events, cost_optimizer, gcp) always attached
	// a tier budget, and still produced 62,915 thinking tokens against an 8,000 budget
	// — including twice on 2026-08-13, the day after #36172 shipped. That matches
	// Google's own wording: "relative allowances for thinking rather than strict token
	// guarantees". The level is at least the parameter Google recommends and documents
	// as more predictable, and it measurably moves thinking (791 -> 505 at "low";
	// minimal -> 0 on flash-lite). Flip to false to restore the legacy budget.
	LlmThinkingLevelNativeEnabled bool `mapstructure:"llm_thinking_level_native_enabled"`
	LlmAnthropicThinkingEnabled   bool `mapstructure:"llm_anthropic_thinking_enabled"`
	LlmProviderThinkingBudget     int  `mapstructure:"llm_provider_thinking_budget"` // -1 (default): use per-model default; 0: disable thinking; >0: explicit token budget — global override, wins over the per-tier budgets below
	// Per-tier thinking-token ceilings (ModelTier), applied when LlmProviderThinkingBudget is unset (-1). 0 leaves a tier uncapped.
	LlmThinkingBudgetReasoning int `mapstructure:"llm_thinking_budget_reasoning"`
	LlmThinkingBudgetRetrieval int `mapstructure:"llm_thinking_budget_retrieval"`
	LlmThinkingBudgetSummary   int `mapstructure:"llm_thinking_budget_summary"`
	// LlmCacheTTLMinutes defines the lifespan of LLM request/response pairs in the cache.
	LlmCacheTTLMinutes int  `mapstructure:"llm_cache_ttl_minutes"`
	LlmEnableCaching   bool `mapstructure:"llm_enable_caching"`
	// LlmServerAsyncCacheCreation enables non-blocking background cache creation on Google AI cache misses.
	LlmServerAsyncCacheCreation bool `mapstructure:"llm_server_async_cache_creation"`
	// LlmServerCacheFlashTTLMinutes defines TTL for Flash models under Conversation scope (default 30m).
	LlmServerCacheFlashTTLMinutes int `mapstructure:"llm_server_cache_flash_ttl_minutes"`
	// LlmServerCacheProTTLMinutes defines TTL for Pro models under Conversation scope (default 10m).
	LlmServerCacheProTTLMinutes int `mapstructure:"llm_server_cache_pro_ttl_minutes"`
	// LlmServerGeminiCacheStrategy selects how Global/Account-scope Gemini caches are used (#39633):
	//   "explicit"           - reference the CachedContent whenever it applies (rollback value).
	//   "hybrid" (default)   - in a tool loop, reference it only while it covers at least
	//                          LlmServerGeminiCacheHybridMinCoverage of the prompt (first calls, short
	//                          loops); otherwise send the full prompt so Gemini's implicit prefix caching
	//                          can cover the growing tool history. A request that references a
	//                          CachedContent gets no implicit caching on the rest of the prompt.
	LlmServerGeminiCacheStrategy string `mapstructure:"llm_server_gemini_cache_strategy"`
	// LlmServerAnthropicSystemCacheTTL is the TTL of the Anthropic system-prompt cache
	// marker for Global/Account-scope agents (#39633): "1h" (default) keeps the shared
	// system prompt + tools cached across runs up to an hour apart, at 2x write cost;
	// "5m" is the rollback value. Conversation scope and tool-loop markers stay at 5m.
	LlmServerAnthropicSystemCacheTTL string `mapstructure:"llm_server_anthropic_system_cache_ttl"`
	// LlmServerGeminiCacheHybridMinCoverage is the share of the prompt's tokens the CachedContent must
	// cover for "hybrid" to reference it. Default 0.65.
	LlmServerGeminiCacheHybridMinCoverage float64 `mapstructure:"llm_server_gemini_cache_hybrid_min_coverage"`

	// Observability log provider override escape hatch
	LLMServerLogProviderOverride string `mapstructure:"llm_server_log_provider_override"`

	// LlmServerLogValidateRequestEnabled opts the canonical (where-clause) log fetch
	// into services-server's label validation: an empty or failed query returns a
	// message naming the mistyped label instead of a silent empty result. Default
	// true; false restores the plain behavior.
	LlmServerLogValidateRequestEnabled bool `mapstructure:"llm_server_log_validate_request_enabled"`

	// LlmServerTraceValidateRequestEnabled opts the canonical (where-clause) trace fetch into
	// services-server's field/value validation: an empty or failed query returns a message naming
	// the mistyped field or value instead of a silent empty result. Default true; false restores
	// the plain behavior. Mirrors LlmServerLogValidateRequestEnabled.
	LlmServerTraceValidateRequestEnabled bool `mapstructure:"llm_server_trace_validate_request_enabled"`

	// Outbound egressfilter master switch. When false, the LLM factory does NOT
	// install the egressfilter decorator at all — GetLLMModel returns the raw
	// provider unchanged, no payload serialization, no metric emission. Per-
	// detector flags below only take effect when this is true.
	//
	// This umbrella flag exists so the entire egressfilter subsystem can be
	// disabled with a single env, independent of which detectors are wired in.
	// Default false (off).
	LlmServerEgressFilterEnabled bool `mapstructure:"llm_server_egressfilter_enabled"`
	// LlmServerTargetWriteAccess: a write that lands on another cluster or
	// account needs write access there instead of on the conversation's
	// account. Off restores requiring write on the conversation's account too.
	LlmServerTargetWriteAccess bool `mapstructure:"llm_server_target_write_access"`

	// Per-detector knobs. These only apply when LlmServerEgressFilterEnabled is true.
	//
	// Secrets detector — scans every outbound LLM payload for high-confidence
	// credential patterns. Mode controls action on a hit:
	//   "audit"   — detect + emit metrics/logs, do NOT block (safe rollout)
	//   "enforce" — block the call and return a EgressFilterError to the caller
	// Any other value is treated as "audit".
	LlmServerEgressFilterSecretsEnabled bool   `mapstructure:"llm_server_egressfilter_secrets_enabled"`
	LlmServerEgressFilterSecretsMode    string `mapstructure:"llm_server_egressfilter_secrets_mode"`

	// LlmServerEgressFilterToolOutputRedactEnabled redacts credential values
	// in tool output before it is stored or shown to the model, whenever the
	// secrets detector is on (the mode above governs the outbound request
	// only). See egressfilter.RedactToolOutput.
	LlmServerEgressFilterToolOutputRedactEnabled bool `mapstructure:"llm_server_egressfilter_tool_output_redact_enabled"`

	// LlmServerToolApprovalPolicyEnabled enables tenant-admin managed rules
	// that waive interactive confirmation for matching invocations. Existing
	// authorization, validation and execution safeguards remain in force.
	// Default false for staged rollout.
	LlmServerToolApprovalPolicyEnabled bool `mapstructure:"llm_server_tool_approval_policy_enabled"`

	// LlmServerEgressFilterAllowlist is a comma-separated list of values that
	// will be excluded from detection even when they match a rule. Typical
	// use is canonical docs samples (AWS's AKIAIOSFODNN7EXAMPLE, a GCP
	// "AIzaSyExampleKey…" snippet, etc.) that legitimately appear in prompts.
	// Without entries here, enforce mode would block any prompt quoting
	// vendor docs.
	//
	// Loaded once at startup; runtime changes require a process restart.
	// Whitespace around each value is trimmed; empty entries are skipped.
	LlmServerEgressFilterAllowlist string `mapstructure:"llm_server_egressfilter_allowlist"`

	// LlmServerEgressFilterEntropyEnabled sets the platform fallback for statistical
	// high-entropy secret detection. Defaults to false (disabled) so entropy detection is opt-in.
	LlmServerEgressFilterEntropyEnabled bool `mapstructure:"llm_server_egress_filter_entropy_enabled"`

	// LlmServerMaxIndividualCallTimeoutMinutes caps the duration of a single LLM request.
	// Prevents the system from hanging indefinitely if a provider (like Google AI) stalls.
	LlmServerMaxIndividualCallTimeoutMinutes int `mapstructure:"llm_server_max_individual_call_timeout_minutes"`

	// Global default TTFT (time-to-first-token) timeout in seconds. Applies only
	// when a provider is explicitly enabled via LLM_PROVIDER_TTFT_TIMEOUT_ENABLED_<PROVIDER>=true
	// and does NOT have its own LLM_PROVIDER_TTFT_TIMEOUT_SECONDS_<PROVIDER> override.
	// See getLLMTTFTTimeout in llms/runtime/llm_config.go. The watchdog cancels and
	// retries the same model if no first streamed token arrives within this deadline.
	LlmProviderTTFTTimeoutSeconds int `mapstructure:"llm_provider_ttft_timeout_seconds"`

	// A thinking model emits nothing on the wire while it reasons, so time-to-first-token
	// scales with the thinking budget: measured p95 TTFT is ~6s under 1k thinking tokens
	// but ~264s at 8k+. A flat TTFT deadline would therefore abandon deep-reasoning calls
	// that were working normally. The watchdog adds budget/LlmProviderTTFTThinkingTokensPerSec
	// seconds on top of the flat deadline, clamped to LlmProviderTTFTTimeoutMaxSeconds.
	//
	// Observed thinking throughput is 250-400 tok/s; the default of 100 is deliberately
	// conservative, leaving >2.4x headroom over measured p95 at every tier. Set to 0 to
	// disable the adjustment entirely and use the flat deadline for every call.
	LlmProviderTTFTThinkingTokensPerSec int `mapstructure:"llm_provider_ttft_thinking_tokens_per_sec"`

	// Upper bound on the thinking-adjusted TTFT deadline. Also used when a call requests
	// uncapped thinking (budget -1), where there is no budget to derive a deadline from.
	LlmProviderTTFTTimeoutMaxSeconds int `mapstructure:"llm_provider_ttft_timeout_max_seconds"`

	// Global default sustained-generation timeout in seconds. Applies only when a
	// provider is explicitly enabled via
	// LLM_PROVIDER_SUSTAINED_GEN_TIMEOUT_ENABLED_<PROVIDER>=true and does NOT have
	// its own LLM_PROVIDER_SUSTAINED_GEN_TIMEOUT_SECONDS_<PROVIDER> override. See
	// getLLMSustainedGenTimeout in llms/runtime/llm_config.go. Unlike the TTFT
	// watchdog above (which only guards the gap before the first streamed token),
	// this watchdog cancels and retries the same model if TOTAL call duration
	// exceeds this deadline regardless of whether streaming already started —
	// guards against a call that starts streaming normally and then keeps
	// generating far longer than a ReAct decision step ever should.
	//
	// This is a FLOOR, not the literal deadline used at runtime: a thinking-aware
	// TTFT deadline can exceed this flat value on higher thinking levels, which
	// would silently make TTFT unreachable for those calls. sustainedGenDeadlineSeconds
	// (llms/runtime/llm_common.go) layers the actual deadline on top of both this
	// floor and the TTFT deadline — see LlmProviderSustainedGenHeadroomSeconds below.
	LlmProviderSustainedGenTimeoutSeconds int `mapstructure:"llm_provider_sustained_gen_timeout_seconds"`

	// Fixed safety margin added on top of max(TTFT deadline, LlmProviderSustainedGenTimeoutSeconds)
	// when computing the actual sustained-gen deadline for a call (see
	// sustainedGenDeadlineSeconds in llms/runtime/llm_common.go). Guarantees the TTFT
	// watchdog always gets its full configured chance to fire before sustained-gen
	// can, so the two watchdogs are explicitly layered rather than racing on two
	// independently-configured values (PR #36332 review).
	LlmProviderSustainedGenHeadroomSeconds int `mapstructure:"llm_provider_sustained_gen_headroom_seconds"`

	// LlmServerGlobalRetryBudgetMinutes caps the total time spent on a single agent step,
	// including the initial call and all subsequent retries/continuations.
	// This ensures a single step doesn't consume the entire request budget.
	LlmServerGlobalRetryBudgetMinutes int `mapstructure:"llm_server_global_retry_budget_minutes"`

	// Lite model for summarization/fast tasks
	LlmModelLite string `mapstructure:"llm_model_lite_name"`

	// Agent specific configs
	LLMServerAgentMaxParallel                int `mapstructure:"llm_server_agent_max_parallel"`
	LLMServerAgentReActMaxIterations         int `mapstructure:"llm_server_agent_react_max_iterations"`
	LLMServerAgentReActSubAgentMaxIterations int `mapstructure:"llm_server_agent_react_sub_agent_max_iterations"`

	// LlmServerToolReportedFailureMode is "log" or "off". "log" judges an OK reply
	// from an opted-in tool by its fields and only logs and counts a "would fail";
	// it never changes the recorded status. "off" also stops the per-reply shape
	// log in the api-server RPC helper. That log is a temporary baseline for the
	// enforce-list rollout (#40545); drop it, with this coupling, once the first
	// tools are enforced.
	LlmServerToolReportedFailureMode string `mapstructure:"llm_server_tool_reported_failure_mode"`
	// LlmServerToolReportedFailureEnforceTools is a comma-separated list of tool
	// names whose reply that says it failed is recorded as failed. Rollback for
	// one tool is removing it from the list. Before listing a tool that WRITES
	// (recommendation_apply), check what the planner does after the failure: a
	// recorded approval for the same input is honoured again, so it may retry.
	LlmServerToolReportedFailureEnforceTools string `mapstructure:"llm_server_tool_reported_failure_enforce_tools"`

	// LlmServerCliPipelineStatusEnabled makes a gh/glab pipeline whose first stage
	// failed exit non-zero (a shell reports only the last stage, so a failed gh
	// piped into grep or head looked like success). Turn off to send commands as
	// the model wrote them.
	LlmServerCliPipelineStatusEnabled bool `mapstructure:"llm_server_cli_pipeline_status_enabled"`

	// LlmServerNoProgressBrakeEnabled gates the stats-based no-progress convergence
	// brake: when N consecutive planner iterations produce only no-progress steps
	// (empty/no-match results, failures, or duplicate cache-hits — i.e. no new
	// information), break the loop and synthesize with what's gathered instead of
	// continuing to fish. Command-agnostic (keys on outcomes, not command sameness).
	// Default false — feature-flagged for A/B. See INVESTIGATION_WASTE_ANALYSIS.md.
	LlmServerNoProgressBrakeEnabled           bool `mapstructure:"llm_server_no_progress_brake_enabled"`
	LlmServerNoProgressBrakeThreshold         int  `mapstructure:"llm_server_no_progress_brake_threshold"`
	LLMServerAgentPromqlMaxIterations         int  `mapstructure:"llm_server_agent_promql_max_iterations"`
	LLMServerAgentObservabilityMaxIterations  int  `mapstructure:"llm_server_agent_observability_max_iterations"`
	LLMServerAgentObservabilityTimeoutSeconds int  `mapstructure:"llm_server_agent_observability_timeout_seconds"`
	// LlmServerFetchLogsWallClockTimeoutSeconds caps the entire FetchLogsAgent.Execute
	// pipeline (services-server RPC + kubectl_execute + datadog + workspace pod) at
	// this wall-clock budget. Any stall (see conv 8832d8f4 — 6520s hang on a single
	// fetch_logs call, 2026-08-05) surfaces to the planner as a clean error envelope
	// instead of stalling the whole conversation until TTL reap. 0 or unset falls
	// back to the 300s default in agents/agent_logs_fetch.go. Observed post-deploy p100
	// for legitimate calls is ~116s, so 300s is ~2.5× headroom.
	LlmServerFetchLogsWallClockTimeoutSeconds int `mapstructure:"llm_server_fetch_logs_wall_clock_timeout_seconds"`
	// LlmServerAgentPromqlCacheTTLMinutes defines the lifespan of PromQL query results in the cache.
	LlmServerAgentPromqlCacheTTLMinutes int `mapstructure:"llm_server_agent_promql_metrics_cache_ttl_minutes"`
	// LlmServerLlmConfigCacheTTLMinutes defines the lifespan of the cached LLM
	// integration configs (per-account, per-tenant, and the per-integration
	// list). Saving a config through the API publishes an invalidation, so this
	// TTL only bounds staleness when rows change underneath the server — which
	// is exactly what editing the DB directly does. Set to 0 to disable the
	// caches and read through on every call.
	LlmServerLlmConfigCacheTTLMinutes int `mapstructure:"llm_server_llm_config_cache_ttl_minutes"`
	// LlmServerAgentSeriesMatchCacheTTLMinutes defines the lifespan of metrics_series_match
	// (workload family discovery) results in the cache. Defaults to 30m — series for a workload
	// change far slower than metric values, so a long TTL is cheap and cuts repeat lookups.
	LlmServerAgentSeriesMatchCacheTTLMinutes    int `mapstructure:"llm_server_agent_series_match_cache_ttl_minutes"`
	LlmServerAgentPromqlMaxToolRespChars        int `mapstructure:"llm_server_agent_promql_max_tool_response_chars"`
	LlmServerAgentPrometheusMaxInlineDataPoints int `mapstructure:"llm_server_agent_prometheus_max_inline_data_points"`
	LLMServerAgentMaxLogLines                   int `mapstructure:"llm_server_agent_max_loglines"`
	// Dev-only. Set to "jaeger" / "chronosphere" / etc. to bypass per-account trace
	// provider routing on the canonical (v2) path. Empty (default) lets services-server
	// resolve the account's default trace provider.
	LLMServerTraceProviderOverride   string `mapstructure:"llm_server_trace_provider_override"`
	LlmServerAgentMaxSqlRows         int    `mapstructure:"llm_server_agent_max_sqlrows"`
	LlmServerAgentSqlTimeoutSec      int    `mapstructure:"llm_server_agent_sql_timeout_sec"`
	LlmServerAgentSqlWorkMemMB       int    `mapstructure:"llm_server_agent_sql_work_mem_mb"`
	LlmServerAgentMaxTracesRows      int    `mapstructure:"llm_server_agent_max_tracesrows"`
	LlmServerAgentMaxScratchpadChars int    `mapstructure:"llm_server_agent_max_scratchpad_chars"`
	LlmServerMaxGCBytes              int    `mapstructure:"llm_server_max_gc_bytes"`
	// LlmServerAgentSqlScopedRole runs the metastore SQL tools as role
	// nb_llm_sql_tools over the account-scoped nb_llm_tools views (V1112). On
	// with the role missing, they refuse; only off runs them as llm-server's own user.
	LlmServerAgentSqlScopedRole bool `mapstructure:"llm_server_agent_sql_scoped_role"`
	// LlmServerAgentAccountPromptMaxBytes caps the account GlobalContext
	// fragment attached to custom-planner agent LLM calls (log/trace/kubectl
	// intent generators, resource search). Distinct from
	// llm_server_max_gc_bytes, which limits the stored GC size at upload.
	LlmServerAgentAccountPromptMaxBytes int `mapstructure:"llm_server_agent_account_prompt_max_bytes"`
	LlmServerMaxSkillContentLength      int `mapstructure:"llm_server_max_skill_content_length"`
	// LlmServerKBPrestepTimeoutSeconds bounds the pre-step's RAG call. The
	// automatic discovery budget is deliberately short; completed results survive
	// timeout and ReAct agents retain search/load tools. Custom planners have no
	// dynamic fallback. Values <= 0 fall back to the default.
	LlmServerKBPrestepTimeoutSeconds int `mapstructure:"llm_server_kb_prestep_timeout_seconds"`
	// LlmServerToolSchemaValidationTools is a comma-separated allowlist of tool
	// names for which the framework treats the InputSchema as authoritative.
	// A tool on this list has BOTH of the following applied by the framework:
	//
	//   1. Its InputSchema is rendered into the AVAILABLE TOOLS block for the
	//      LLM as a compact "Input: object with fields:" line-list (via
	//      agents/core/utils.go:renderInputSchema) — the LLM sees required
	//      fields, types, and enum values at plan-time instead of having to
	//      infer them from prose.
	//   2. Its input is validated pre-execution against the schema (types,
	//      required, enums, RequiredOneOf) — handled by the coordinated
	//      schema-validation PR (piyushbhavsarr/nudgebee-enterprise#31271).
	//
	// The same allowlist gates BOTH intentionally. A tool whose schema is
	// authoritative enough to render is also authoritative enough to enforce.
	// Splitting the two would create tools where the LLM sees a schema the
	// framework won't hold it to — confusing feedback loop.
	//
	// Empty (default) = both features OFF for every tool. Special value "*"
	// = both ON for every registered tool.
	//
	// Per-tool gating is used here rather than a global on/off because most
	// existing tools have InputSchema declarations that don't match how their
	// Call() actually accepts input (schema says one required "command",
	// Call() unpacks a bunch of top-level fields — legacy pattern documented
	// in tool_postgres.go's Call() and elsewhere). Making those schemas
	// visible + enforced would push the LLM toward a different tool_input
	// shape than the agent prompt teaches, drifting the DB `parameters`
	// column and downstream consumers. The right sequence is: reconcile each
	// tool's schema with its Call() reality, then add the tool to this list,
	// then watch `parameters` shape stability, then flip the next tool.
	// Bootstrap default: "think", which is the tool that motivated the whole
	// feature (88% error rate in PR #33748 investigation) and has a schema
	// that already matches its Call() behaviour.
	LlmServerToolSchemaValidationTools string `mapstructure:"llm_server_tool_schema_validation_tools"`
	// LlmServerMaxToolOutputLen caps a successful tool response at the source,
	// before it enters cache, DB, or scratchpad. 0 disables truncation.
	LlmServerMaxToolOutputLen int `mapstructure:"llm_server_max_tool_output_len"`
	// LlmServerMaxToolErrorOutputLen caps a failed tool response at the source.
	// Errors use a lower cap since stack traces tend to be repetitive. 0 disables.
	LlmServerMaxToolErrorOutputLen int `mapstructure:"llm_server_max_tool_error_output_len"`
	// LlmServerSaveTruncatedToolOutput saves a successful tool response that
	// LlmServerMaxToolOutputLen cuts to a file in the conversation's workspace,
	// and names that file in the response, so the cut-out data can still be
	// read. Default true; false restores the plain cut.
	LlmServerSaveTruncatedToolOutput bool `mapstructure:"llm_server_save_truncated_tool_output"`
	// LlmServerWorkspaceNbctlEnabled lets nbctl in Nubi's workspace fetch raw
	// metrics and logs through llm-server (#40463): it enables
	// the proxy route, the per-command nbctl env and the prompt hints. Off by
	// default (experimental).
	LlmServerWorkspaceNbctlEnabled bool `mapstructure:"llm_server_workspace_nbctl_enabled"`
	// LlmServerWorkspaceScmEnabled keeps GitHub/GitLab tokens out of the
	// workspace (#41852): gh and glab commands get a per-command token for the
	// workspace proxy's TLS port instead of the integration's token, and the
	// proxy adds the real one. It also starts that TLS listener. Off by default
	// until verified on dev.
	LlmServerWorkspaceScmEnabled bool `mapstructure:"llm_server_workspace_scm_enabled"`
	// LlmServerWorkspaceProxyTLSPort is the workspace proxy's TLS port, for clients
	// (gh, glab) that need an https host of their own.
	LlmServerWorkspaceProxyTLSPort int `mapstructure:"llm_server_workspace_proxy_tls_port"`
	// LlmServerWorkspaceProxyTLSHost is the host[:port] gh and glab are pointed at. Empty
	// means LlmServerUrl's host with LlmServerWorkspaceProxyTLSPort.
	LlmServerWorkspaceProxyTLSHost string `mapstructure:"llm_server_workspace_proxy_tls_host"`
	// LlmServerWorkspaceNbctlMaxRequests caps proxied nbctl requests per shell
	// command (per execution token, per replica).
	LlmServerWorkspaceNbctlMaxRequests int `mapstructure:"llm_server_workspace_nbctl_max_requests"`

	// Image attachment support
	LlmServerImageMaxPerMessage int     `mapstructure:"llm_server_image_max_per_message"`
	LlmServerImageMaxSizeMB     float64 `mapstructure:"llm_server_image_max_size_mb"`

	ServerName string `mapstructure:"llm_server_name"`
	// SchedulerLeaderEligible controls whether this process may win the scheduler
	// leader election. "auto" (default) grants eligibility to in-cluster replicas
	// only; "true"/"false" force it. Developer machines run against the shared
	// metastore, and the election is first-come with no preemption — an unguarded
	// laptop wins it and silently disables every leader job in the cluster for as
	// long as it keeps heartbeating.
	SchedulerLeaderEligible string `mapstructure:"llm_server_scheduler_leader_eligible"`
	// ServerHeartBeatFrequncySecond defines how often the server sends a heartbeat to indicate it is alive.
	ServerHeartBeatFrequncySecond int `mapstructure:"server_heartbeat_frequency_second"`
	// ServerHeartBeatTimeoutSecond defines the time after which a server is considered dead if no heartbeat is received.
	ServerHeartBeatTimeoutSecond int `mapstructure:"server_heartbeat_timeout_second"`

	CloudCollectorServerUrl   string `mapstructure:"cloud_collector_server_url"`
	CloudCollectorServerToken string `mapstructure:"cloud_collector_server_token"`

	RabbitMqUsername string `mapstructure:"rabbit_mq_username"`
	RabbitMqPassword string `mapstructure:"rabbit_mq_password"`
	RabbitMqHost     string `mapstructure:"rabbit_mq_host"`
	RabbitMqPort     int    `mapstructure:"rabbit_mq_port"`

	RabbitMqTroubleshootExchange    string `mapstructure:"rabbit_mq_troubleshoot_exchange"`
	RabbitMqTroubleshootQueue       string `mapstructure:"rabbit_mq_troubleshoot_queue"`
	LlmServerMqTroubleshootExchange string `mapstructure:"llm_server_mq_troubleshoot_exchange"`
	LlmServerMqTroubleshootQueue    string `mapstructure:"llm_server_mq_troubleshoot_queue"`

	// Investigation completion fan-out — published when a troubleshoot
	// request carries a task_token (i.e. originated from a runbook-server
	// workflow activity that is suspended waiting for the result).
	RabbitMqEventInvestigateCompletedExchange   string `mapstructure:"rabbit_mq_event_investigate_completed_exchange"`
	RabbitMqEventInvestigateCompletedRoutingKey string `mapstructure:"rabbit_mq_event_investigate_completed_routing_key"`
	// llm-server's task queue: work other services ask one llm-server replica
	// to do once ({type, keys, sender}). Values must match services-server's
	// defaults for the same keys.
	RabbitMqLlmServerTasksExchange string `mapstructure:"rabbit_mq_llm_server_tasks_exchange"`
	RabbitMqLlmServerTasksQueue    string `mapstructure:"rabbit_mq_llm_server_tasks_queue"`

	// notifications-server's inbound exchange, shared with api-server and
	// cloud-collector. Values must match api-server's defaults for the same keys
	// — the three services publish to one exchange, and a divergent default here
	// would silently route the weekly digest nowhere.
	RabbitMqNotificationsExchange string `mapstructure:"rabbit_mq_notifications_exchange"`
	RabbitMqNotificationsQueue    string `mapstructure:"rabbit_mq_notifications_queue"`

	LlmServerShellImage             string `mapstructure:"llm_server_tool_shell_image"`
	LlmToolCrawlDevtoolWebsocketUrl string `mapstructure:"llm_server_tool_crawl_devtool_websocket_url"`

	ConversationTaskWorkerCount    int `mapstructure:"llm_server_conversation_task_worker_count"`
	AsyncApiWorkerCount            int `mapstructure:"llm_server_async_api_worker_count"`
	AsyncApiQueueSize              int `mapstructure:"llm_server_async_api_queue_size"`
	EventAnalysisWorkerCount       int `mapstructure:"llm_server_event_analysis_worker_count"`
	EventAnalysisQueueSize         int `mapstructure:"llm_server_event_analysis_queue_size"`
	EventAnalysisRecoveryBatchSize int `mapstructure:"llm_server_event_analysis_recovery_batch_size"`
	EventMqConcurrency             int `mapstructure:"llm_server_event_mq_concurrency"` // queued (automatic) analyses one pod runs at once; clicks use EventAnalysisWorkerCount
	// EventAnalysisFreshnessHours bounds how long a COMPLETED analysis may be
	// reused for a *different* event that shares its fingerprint. Past this age
	// every reuse gate treats the stage as needing regeneration, so the new event
	// gets its own run against current telemetry instead of being handed findings
	// from days ago.
	//
	// 0 disables the bound and restores the previous behaviour: a completed
	// analysis is reused forever regardless of age.
	//
	// The default is 24h. It shipped as 0 in #35786 because the bound then lived
	// only inside ClaimEventAnalysis, which is reached only when log_analysis is
	// not already COMPLETED — so it never saw the case it was written for, and
	// enabling it would have changed nothing on the mainline. With the bound now
	// applied at the reuse gates themselves, the setting does what its name says,
	// and a day-old analysis is the longest anyone should be shown as current.
	//
	// Enabling it moves a fingerprint from one analysis ever to one per window.
	// That is LLM spend (charged to the investigation budget) plus growth in
	// event_log_analysis and the llm_conversation_* tree. Measured against a live
	// database: ~97 analysed event identities active in a 7-day window, each
	// fanning out to ~4 stages, so the ceiling is a few hundred additional runs
	// per day rather than the tens-of-thousands a naive reading of event volume
	// suggests. Set to 0 to opt an environment back out.
	EventAnalysisFreshnessHours int `mapstructure:"llm_server_event_analysis_freshness_hours"`
	SyncDeadWorkerCount         int `mapstructure:"llm_server_sync_dead_worker_count"`
	SyncDeadQueueSize           int `mapstructure:"llm_server_sync_dead_queue_size"`
	// AsyncApiTimeoutSeconds caps the time allowed for asynchronous API requests.
	AsyncApiTimeoutSeconds int `mapstructure:"llm_server_async_api_timeout_seconds"`
	// AsyncOperationTimeoutSeconds caps the time allowed for individual asynchronous background operations.
	AsyncOperationTimeoutSeconds int `mapstructure:"llm_server_async_operation_timeout_seconds"`
	// AnswerConfidenceTaskTimeoutSeconds bounds the answer-confidence grading
	// task body (manifest read, grading LLM call, metadata write). Separate from
	// AsyncOperationTimeoutSeconds, which stays the worker-pool admission budget
	// and is far too short for a task containing an LLM call. Values <= 0 fall
	// back to the default.
	AnswerConfidenceTaskTimeoutSeconds int  `mapstructure:"llm_server_answer_confidence_task_timeout_seconds"`
	AsyncPlanExecutionWorkerCount      int  `mapstructure:"llm_server_async_plan_execution_worker_count"`
	AsyncRefWorkerCount                int  `mapstructure:"llm_server_async_ref_worker_count"`
	PlannerParallelExecEnabled         bool `mapstructure:"llm_server_planner_parallel_exec_enabled"`
	// PlannerWorkerPoolSubmitTimeoutSeconds bounds how long a parallel action
	// waits to be accepted onto ExecutePlannerWorkerPool's queue (#36378).
	PlannerWorkerPoolSubmitTimeoutSeconds int `mapstructure:"llm_server_planner_worker_pool_submit_timeout_seconds"`

	// DropExtraAgentMentions controls what happens to a repeated leading mention
	// run ("@a @b q") in the query handed to the agent. false (default) keeps the
	// extras -> "@b q"; true drops them -> "q". Routing always uses the first mention.
	DropExtraAgentMentions bool `mapstructure:"llm_server_drop_extra_agent_mentions"`

	LlmServerCodeAgentImage           string `mapstructure:"llm_server_agent_codeagent_image"`
	LlmServerCodeAgentNamespace       string `mapstructure:"llm_server_agent_codeagent_namespace"`
	LlmServerCodeAgentSecret          string `mapstructure:"llm_server_agent_codeagent_secret"`
	LlmServerCodeAgentImagePullSecret string `mapstructure:"llm_server_agent_codeagent_image_pull_secret"`
	// LlmServerCodeAgentExtraEnv is a comma-separated KEY=VALUE list appended to
	// workspace pod env — the operator-facing knob for code-analysis flags (e.g.
	// "AGENT_HARNESS_VERIFY=true,AGENT_INLOOP_VERIFY=true") without an image or
	// code change. Workspace pods only pick it up when (re)created.
	LlmServerCodeAgentExtraEnv   string `mapstructure:"llm_server_agent_codeagent_extra_env"`
	LlmServerSearchAgentProvider string `mapstructure:"llm_server_agent_search_provider"`
	LlmServerSerperApiKey        string `mapstructure:"serper_api_key"`
	LlmServerJinaApiKey          string `mapstructure:"jina_api_key"`

	// LlmServerWorkspaceKubeconfigPath optionally overrides the kubeconfig file used
	// when llm-server creates/manages the workspace pod. If empty, falls back to
	// in-cluster config, then $KUBECONFIG, then ~/.kube/config. Useful for local dev
	// where llm-server runs locally but the workspace pod should be on a remote cluster.
	LlmServerWorkspaceKubeconfigPath string `mapstructure:"llm_server_workspace_kubeconfig_path"`
	// LlmServerWorkspaceKubeContext optionally selects a specific context within the
	// kubeconfig (only applied when a kubeconfig file is loaded, not in-cluster).
	LlmServerWorkspaceKubeContext string `mapstructure:"llm_server_workspace_kube_context"`
	// LlmServerWorkspaceRuntime selects the workspace lifecycle backend. Supported
	// values are "kubernetes" (the default) and "docker" (for Compose installs).
	LlmServerWorkspaceRuntime string `mapstructure:"llm_server_workspace_runtime"`
	// LlmServerWorkspaceDockerHost is the local Docker Engine unix socket used in
	// docker mode. Remote Engines are unsupported because workspace HTTP traffic
	// is routed over the Engine-local Docker network.
	LlmServerWorkspaceDockerHost            string `mapstructure:"llm_server_workspace_docker_host"`
	LlmServerWorkspaceDockerNetwork         string `mapstructure:"llm_server_workspace_docker_network"`
	LlmServerWorkspaceResourceLimitCpu      string `mapstructure:"llm_server_workspace_resource_limit_cpu"`
	LlmServerWorkspaceResourceLimitMemory   string `mapstructure:"llm_server_workspace_resource_limit_memory"`
	LlmServerWorkspaceResourceLimitStorage  string `mapstructure:"llm_server_workspace_resource_limit_storage"`
	LlmServerWorkspaceResourceRequestCpu    string `mapstructure:"llm_server_workspace_resource_request_cpu"`
	LlmServerWorkspaceResourceRequestMemory string `mapstructure:"llm_server_workspace_resource_request_memory"`
	// LlmServerWorkspaceCommandTimeout sets SERVER_WRITE_TIMEOUT on the workspace
	// pod, which the in-pod execution handler uses (minus its own 2s safety
	// margin) as the per-command exec.CommandContext deadline. Default is
	// derived from WorkspaceHTTPClientTimeout minus workspaceCommandTimeoutBuffer
	// (60s - 2s = 58s) — must stay under that ~60s HTTP client timeout every
	// tool uses to call into the pod (workspace.NewWorkspaceManager); raising
	// this past that ceiling buys nothing, since the caller would already have
	// given up and the result would never reach the LLM.
	LlmServerWorkspaceCommandTimeout string `mapstructure:"llm_server_workspace_command_timeout"`

	// LlmServerKnowledgeWorkspaceEnabled enables exact document materialization and selective reads.
	LlmServerKnowledgeWorkspaceEnabled bool `mapstructure:"llm_server_knowledge_workspace_enabled"`

	// LlmServerKnowledgeReadBytes caps the text one load_skills read returns; longer documents continue with start_byte.
	LlmServerKnowledgeReadBytes int `mapstructure:"llm_server_knowledge_read_bytes"`
	// LlmServerMaxKBSizeBytes caps a saved PDF knowledge base (base64); the UI reads it through ai_get_kb_limits.
	LlmServerMaxKBSizeBytes int `mapstructure:"llm_server_max_kb_size_bytes"`
	// LlmServerMaxSkillSizeBytes caps a saved text, JSON, CSV or XML knowledge base; the UI reads it through ai_get_kb_limits.
	LlmServerMaxSkillSizeBytes int `mapstructure:"llm_server_max_skill_size_bytes"`
	// LlmServerFsEvidenceRecallEnabled gates the FS evidence-recall layer: when a
	// large observation is compressed in the scratchpad, replace the dead-end
	// truncation marker with a live handle to the workspace file the tool already
	// saved (its Type:"file" reference), so the model can grep it back instead of
	// re-running the tool; the same file refs are also surfaced cross-message via
	// the evidence index. Default true — graduated from A/B after prod validation
	// (the model reliably greps offloaded files, ~95% bounded); set false to
	// disable. Both consumers are render-only and bounded; the write side (tools
	// persisting Type:"file" refs) is always-on, so flipping this needs no backfill.
	// See llm/llm-server/WORKSPACE_FS_EVIDENCE_RECALL_SPEC.md.
	LlmServerFsEvidenceRecallEnabled bool `mapstructure:"llm_server_fs_evidence_recall_enabled"`
	// LlmServerEventEvidenceOverflowThreshold is the byte threshold above which
	// get_event_evidence (tools/tool_event_evidence.go) offloads a response to
	// a workspace file instead of returning it inline, mirroring the
	// overflow-trigger convention agent_traces.go uses. Configurable rather
	// than a literal so the extra workspace round-trip it adds can be tuned or
	// effectively disabled in prod without a revert — unlike the FS
	// evidence-recall layer it feeds into (LlmServerFsEvidenceRecallEnabled),
	// this save path had no independent on/off switch. Default 2000.
	LlmServerEventEvidenceOverflowThreshold int `mapstructure:"llm_server_event_evidence_overflow_threshold"`
	// K8sOrchestratorMode selects which K8s orchestrator implementation the
	// router-selected k8s_orchestrator runs. Boot-time, per-deploy (rollback =
	// change + redeploy). Post-#32503 Phase 1 only two modes remain:
	//   "lean" (default) — reduced tool core + minimal principle-level prompt
	//   "native"         — K8s-native: kubectl-first, no cloud/NL-wrapper sub-agents
	// Unknown/empty falls back to "lean". The AWS/GCP/Azure orchestrators are
	// lean-only after the collapse and no longer read a per-cloud mode setting.
	K8sOrchestratorMode string `mapstructure:"llm_server_k8s_orchestrator_mode"`
	// OrchestratorGroundingEnabled adds a soft grounding discipline to top-level
	// orchestrators: establish the subject/scope/symptom from existing context,
	// clarify genuinely ambiguous requests, prefer bounded discovery, and treat an
	// asserted symptom as a claim rather than a fact. Each orchestrator keeps its
	// own provider-specific evidence recipe. Enabled by default; deployments may opt out.
	OrchestratorGroundingEnabled bool `mapstructure:"llm_orchestrator_grounding_enabled"`
	// ClaimCritiqueFeedbackEnabled lets captured claim gaps use the existing refinement budget.
	// Derived from CritiqueMode (not off); not set directly.
	ClaimCritiqueFeedbackEnabled bool `mapstructure:"-"`
	// ClaimCritiqueActionableFeedbackEnabled adds a second step to the claim critique: when the
	// audit rejects an answer, a guidance call writes why each flagged claim is weak, a competing
	// explanation and one discriminating check, replacing the "label hypotheses" template. The
	// audit and its accept/refine verdict are unchanged (#39803). Derived from CritiqueMode
	// (guided or continuation); not set directly.
	ClaimCritiqueActionableFeedbackEnabled bool `mapstructure:"-"`
	// CritiqueMode selects how answers are critiqued (llm_critique_mode):
	//   off          — answer critique only, no claim audit
	//   audit        — plus the claim audit, with its plain feedback
	//   guided       — plus the guidance step (why each claim is weak, an alternative, a check)
	//   continuation — guided, with the answer critique, audit and guidance sent as
	//                  continuations of the ReAct4 planner's own request, so they reuse its
	//                  prompt cache and see earlier refinement rounds. Any failure falls back to
	//                  the standalone critique; ReAct3 always uses the standalone path.
	// Default continuation.
	// ClaimCritiqueFeedbackEnabled, ClaimCritiqueActionableFeedbackEnabled and
	// CritiqueContinuationEnabled are set from it at load time; the code reads those.
	CritiqueMode string `mapstructure:"llm_critique_mode"`
	// ClaimCritiqueTimeoutSeconds is the budget for each claim-review model call
	// (audit and guidance). 0 means the default, 60s; values are kept within
	// 10–120s so a slow model cannot hold an answer back indefinitely.
	ClaimCritiqueTimeoutSeconds int `mapstructure:"llm_claim_critique_timeout_seconds"`
	// CritiqueContinuationEnabled is derived from CritiqueMode (continuation); not set directly.
	CritiqueContinuationEnabled bool `mapstructure:"-"`
	// PremiseVerificationEnabled gates the "confirm the symptom before diagnosing it"
	// discipline in the answer critiquer. When on, the top-level investigation must
	// treat a user-asserted symptom ("X is down",
	// "there's a surge") as a claim to VERIFY; if behavioural evidence disproves it, the
	// honest "not occurring" answer is accepted (not forced into a root cause), and if the
	// confirming tool FAILS/returns nothing the agent must say "cannot confirm" rather than
	// fabricate an RCA on an unconfirmed symptom. Enabled by default; deployments may opt out.

	PremiseVerificationEnabled bool `mapstructure:"llm_premise_verification_enabled"`
	// TraceAgentV2Enabled gates the canonical, provider-independent traces agent
	// (TracesDefaultAgentV2). Global per-deploy toggle; default false.
	TraceAgentV2Enabled                    bool   `mapstructure:"llm_server_trace_agent_v2_enabled"`
	LlmServerWorkspacePort                 int    `mapstructure:"llm_server_workspace_port"`
	LlmServerWorkspaceLocalUrl             string `mapstructure:"llm_server_workspace_local_url"`
	LlmServerWorkspaceLocalToken           string `mapstructure:"llm_server_workspace_local_token"`
	LlmServerWorkspaceFileMaxDownloadBytes int    `mapstructure:"llm_server_workspace_file_max_download_bytes"`

	NotificationServerUrl   string `mapstructure:"notification_service_url"`
	NotificationServerToken string `mapstructure:"notification_server_token"`
	TicketServerUrl         string `mapstructure:"ticket_server_url"`

	LlmServerSecurityMode string `mapstructure:"llm_server_security_mode"`

	// LlmServerRelayCommandExecutionTimeoutSeconds caps the time allowed for a single command to execute on a relay.
	LlmServerRelayCommandExecutionTimeoutSeconds int `mapstructure:"llm_server_relay_command_execution_timeout_seconds"`
	// LlmServerRelayPodExecutionTimeoutSeconds caps the time allowed for a pod-based operation to complete on a relay.
	LlmServerRelayPodExecutionTimeoutSeconds int `mapstructure:"llm_server_relay_pod_execution_timeout_seconds"`
	// LlmServerRelayMaxOutputBytes caps a relayed command's uncompressed output.
	// A larger reply is discarded with an error that tells the model to narrow
	// the command (#42521). 0 disables the cap.
	LlmServerRelayMaxOutputBytes int64 `mapstructure:"llm_server_relay_max_output_bytes"`
	// LlmServerMCPDiscoveryTimeoutSeconds caps the time allowed for MCP tools/list discovery calls.
	LlmServerMCPDiscoveryTimeoutSeconds int `mapstructure:"llm_server_mcp_discovery_timeout_seconds"`
	// LlmServerMCPExecutionTimeoutSeconds caps the time allowed for MCP tools/call execution.
	LlmServerMCPExecutionTimeoutSeconds int `mapstructure:"llm_server_mcp_execution_timeout_seconds"`
	// LlmServerToolCircuitBreakerEnabled controls whether the per-tool
	// circuit breaker is active. When false, IsHealthy always returns
	// true and RecordFailure/RecordSuccess are no-ops. Default false
	// (ship dark; enable per-env after validating metrics).
	LlmServerToolCircuitBreakerEnabled bool `mapstructure:"llm_server_tool_circuit_breaker_enabled"`
	// LlmServerToolCircuitBreakerFailureThreshold is the consecutive
	// infrastructure-failure count after which a participating tool's
	// circuit opens and Calls fast-fail until the cooldown elapses. 0 or
	// negative values fall back to the hardcoded default (3). Applies to
	// every tool that opts in via CircuitBreakerKeyer — currently MCP
	// integrations and custom container tools.
	LlmServerToolCircuitBreakerFailureThreshold int `mapstructure:"llm_server_tool_circuit_breaker_failure_threshold"`
	// LlmServerToolCircuitBreakerCooldownSeconds is the duration the
	// circuit stays open before a probe call is allowed again. 0 falls
	// back to the hardcoded default (60s).
	LlmServerToolCircuitBreakerCooldownSeconds int `mapstructure:"llm_server_tool_circuit_breaker_cooldown_seconds"`

	LlmServerLlmRetryAttempts int `mapstructure:"llm_server_llm_retry_attempts"`
	// LlmServerLlmInitialBackoffSeconds defines the starting delay for exponential backoff during LLM retries.
	LlmServerLlmInitialBackoffSeconds int `mapstructure:"llm_server_llm_initial_backoff_seconds"`

	// LlmHFEnableThinking controls whether HF/vLLM OpenAI-compat requests opt out of chat-template
	// thinking mode. Default false (we send chat_template_kwargs.enable_thinking=false). Set true
	// only when a vLLM-served thinking model is intentionally used for reasoning-tier work.
	LlmHFEnableThinking bool `mapstructure:"llm_hf_enable_thinking"`

	LlmServerMaxConcurrentLlmCalls int `mapstructure:"llm_server_max_concurrent_llm_calls"`

	SecurityContextRetryAttempts int `mapstructure:"security_context_retry_attempts"`
	// SecurityContextInitialBackoffSeconds defines the starting delay for exponential backoff during security context retries.
	SecurityContextInitialBackoffSeconds int `mapstructure:"security_context_initial_backoff_seconds"`

	SummarizationWorkers   int `mapstructure:"llm_server_summarization_workers"`
	SummarizationQueueSize int `mapstructure:"llm_server_summarization_queue_size"`
	// KBSyncIntervalMinutes defines how often the knowledge base is synchronized.
	KBSyncIntervalMinutes int `mapstructure:"kb_sync_interval_minutes"`
	// KBProcessingStaleMinutes is how long an integration KB may sit in
	// 'processing' before the reconcile treats it as a failed load and resets
	// it to 'error'. Must be well above the longest real scrape to avoid
	// flipping a healthy in-progress scrape.
	KBProcessingStaleMinutes int `mapstructure:"kb_processing_stale_minutes"`

	CacheProvider string `mapstructure:"cache_provider"`
	// CacheExpirationMinutes defines the default lifespan of items in the general purpose cache.
	CacheExpirationMinutes int `mapstructure:"cache_expiration_minutes"`
	// CacheToolConfigExpirationMin defines the lifespan of tool configurations in the cache.
	CacheToolConfigExpirationMin int    `mapstructure:"cache_tool_config_expiration_minutes"`
	CacheInMemorySizeMb          int    `mapstructure:"cache_inmemory_size_mb"`
	CacheInMemoryMaxEntries      int    `mapstructure:"cache_inmemory_max_entries"`
	CacheRedisUserName           string `mapstructure:"redis_user_name"`
	CacheRedisUserPassword       string `mapstructure:"redis_user_password"`
	CacheRedisServerHost         string `mapstructure:"redis_server_host"`
	CacheRedisServerPort         int    `mapstructure:"redis_server_port"`

	// Feature flags
	RemediationAgentEnabled bool `mapstructure:"remediation_agent_enabled"`
	// RemediationFollowupMaxRuns caps the plans of one alert in 24 hours whose runs get a follow-up and a new
	// proposal (api/remediation_followup.go); every step of a counted plan is checked. Past it the follow-up
	// only reports that a person must decide.
	// 0 or less is no cap.
	RemediationFollowupMaxRuns      int  `mapstructure:"llm_server_remediation_followup_max_runs"`
	LlmSummarizationParallelEnabled bool `mapstructure:"llm_server_summarization_parallel_enabled"`
	// LlmServerPreflightMaxMessageBytes is the per-message byte cap applied before every LLM call.
	// Messages exceeding this are hard-truncated to prevent token-limit errors from large payloads.
	// Default 0 means use the built-in default (1.5 MB). Set to -1 to disable.
	LlmServerPreflightMaxMessageBytes       int  `mapstructure:"llm_server_preflight_max_message_bytes"`
	ConversationContextEnabled              bool `mapstructure:"conversation_context_enabled"`
	EnableLLMReferenceTitleGeneration       bool `mapstructure:"enable_llm_reference_title_generation"`
	SlackCompactResponse                    bool `mapstructure:"llm_server_slack_compact_response"`
	LlmConfigAutoSelectionEnabled           bool `mapstructure:"llm_config_auto_selection_enabled"`
	LlmConfigAutoSelectionContextSteps      int  `mapstructure:"llm_config_auto_selection_context_steps"`
	LlmConfigAutoSelectionMaxObservationLen int  `mapstructure:"llm_config_auto_selection_max_observation_length"`
	ConversationHistoryWindowSize           int  `mapstructure:"conversation_history_window_size"`
	EnableLLMMetricsFiltering               bool `mapstructure:"enable_llm_metrics_filtering"`
	// DistillationRedistillInterval defines how many conversation turns occur between redistillation of context.
	DistillationRedistillInterval int `mapstructure:"distillation_redistill_interval"`
	// LlmServerSDGGroundingContractEnabled gates the critiquer's Rule 8
	// dependency-claim grounding contract. When on, the critiquer rejects
	// inter-service relationship claims ("X calls Y", "Y depends on Z") that
	// cite no evidence of any kind (SDG, ConfigMap value, log line, or kubectl
	// endpoint). Non-SDG evidence is accepted with a soft advisory — the rule
	// enforces grounding, not tool choice. Default off; enable per env after
	// monitoring `SDG_no_data_rate` on dev to confirm no over-firing.
	LlmServerSDGGroundingContractEnabled bool `mapstructure:"llm_server_sdg_grounding_contract_enabled"`
	// LlmServerPlannerEngine selects the planner engine: "auto" (default: uses
	// ReAct4 native tool calling if supported by the provider/model, else falls back
	// to ReAct3 prompt-based tool calling), "react3" (forces ReAct3 XML tool calling),
	// or "react4" (forces ReAct4 native tool calling).
	LlmServerPlannerEngine string `mapstructure:"llm_server_planner_engine"`
	// NotebookV2Enabled swaps ReAct4's free-text update_notebook for the
	// structured update_notebook_v2 plan (steps + hypotheses with status) on
	// top-level runs of built-in agents, with a finish check that sends an
	// answer back while plan steps are still open. Off: unchanged. Spec: #41443.
	NotebookV2Enabled bool `mapstructure:"llm_server_notebook_v2_enabled"`
	// LlmServerThinkToolEnabled gates injection of the `think` tool into the
	// six orchestrator agents (k8s / aws / azure / gcp / datadog / finops).
	// Default flipped to false 2026-07-12 after 30d prod data showed the
	// tool has never produced actionable reasoning:
	//   - 88% of think calls were rejected by the in-Call narration guard
	//     (#33080) as "not reasoning, just narration"
	//   - Of the ~12% that passed, every sampled case was still narration
	//     that the guard's regex happened to miss ("I have enough info,
	//     will now provide final answer" x N)
	//   - Zero observed cases where think meaningfully changed the model's
	//     next action; the ReAct3 <thought> block already carries any
	//     genuine reasoning inline
	// Kept as a flag (not deleted) so ops can re-enable per-env for a
	// week-long observation window; if signal remains flat, follow-up
	// PR deletes the tool + all injection sites entirely.
	// Rollback: set LLM_SERVER_THINK_TOOL_ENABLED=true in the env.
	LlmServerThinkToolEnabled bool `mapstructure:"llm_server_think_tool_enabled"`
	// LlmServerMCPToolsOnDemandEnabled stops the k8s/aws/gcp/azure and datadog
	// orchestrators declaring every MCP tool on every round (#41585): their
	// prompt names the integrations and the model finds tools with search_tools.
	// On in dev, off elsewhere. Rollback: LLM_SERVER_MCP_TOOLS_ON_DEMAND_ENABLED=false.
	LlmServerMCPToolsOnDemandEnabled bool `mapstructure:"llm_server_mcp_tools_on_demand_enabled"`
	// LlmServerOrchestratorQueryModelDownshiftEnabled applies in the shared executor before
	// ReAct3/ReAct4 engine selection. It downshifts the MODEL TIER for a TOP-LEVEL
	// plain-retrieval turn ("list pods") on a Reasoning-tier orchestrator from
	// Reasoning (pro) to Summary (a cheaper/faster model): a query doesn't need
	// deep causal reasoning, only tool orchestration + formatting. It keys off the
	// SAME signal as the lean-prompt variant (promptVariantForRequest → non-investigation
	// top-level), so tier, prompt variant, and cache slot stay consistent — and the
	// LLM cache already keys on model, so it is cache-correct. Investigations and
	// sub-agents are unaffected. Off (default) = no-op, tier byte-identical to today.
	// Ship dark; enable after cheap-vs-pro validation on query answers.
	LlmServerOrchestratorQueryModelDownshiftEnabled bool `mapstructure:"llm_server_orchestrator_query_model_downshift_enabled"`
	// LlmServerOrchestratorThinkingLevel is the thinking level applied to ReAct3
	// and ReAct4 direction-setting calls (first plan call of a turn and
	// post-critique refinement passes). Elevate-only: thinking level is
	// otherwise resolved dynamically per model/tier, and this override applies
	// only when it is above that baseline — it never lowers thinking. Executor
	// sub-agents and mid-loop iterations keep the dynamic resolution.
	// Empty disables the override.
	LlmServerOrchestratorThinkingLevel string `mapstructure:"llm_server_orchestrator_thinking_level"`
	// KGGetNodeEnabled gates the kg_get_node drill-down tool on the
	// service_dependency_graph agent. Defaults to false.
	KGGetNodeEnabled bool `mapstructure:"llm_server_kg_get_node_enabled"`
	// LlmServerSkillSelectionTopK, when > 0, enables question-aware skill selection.
	// At top-level entry the executor scores every active KB mapped to the agent
	// (or any inherited ancestor) against the user's question and keeps only the top
	// K. Both the eager-inline path used by custom-planner agents and the lazy
	// <skill-lists> + load_skills path used by ReAct planners are narrowed to
	// the same selection, which propagates unchanged through delegated sub-agents.
	// 0 (default) preserves the legacy "show every mapped skill" behaviour.
	LlmServerSkillSelectionTopK int `mapstructure:"llm_server_skill_selection_top_k"`

	// Scratchpad summarization: when enabled, older observations are summarized by an LLM
	// instead of blindly truncated to 100 bytes. This preserves analytical value (error
	// patterns, metric values, causal relationships) across long multi-step investigations.
	LlmServerScratchpadSummarizationEnabled bool `mapstructure:"llm_server_scratchpad_summarization_enabled"`
	// LlmServerScratchpadSummaryMaxLen is the target character budget for each LLM-generated
	// observation summary. The resulting summary is capped to this length.
	LlmServerScratchpadSummaryMaxLen int `mapstructure:"llm_server_scratchpad_summary_max_len"`
	// LlmServerScratchpadSummaryMinBytes is the minimum observation size that triggers
	// LLM summarization. Smaller observations fall through to byte truncation — LLM
	// summarization is not worth the latency and cost for small payloads.
	LlmServerScratchpadSummaryMinBytes int `mapstructure:"llm_server_scratchpad_summary_min_bytes"`
	// LlmServerScratchpadSummaryTimeoutMs caps the time allowed for a single observation
	// summarization call. On timeout, falls back to byte truncation.
	LlmServerScratchpadSummaryTimeoutMs int `mapstructure:"llm_server_scratchpad_summary_timeout_ms"`
	// LlmServerScratchpadMaxObservationChars is the per-observation byte cap applied in the
	// scratchpad as a hard safety net (single huge tool outputs are middle-truncated to this).
	// This is intentionally separate from llm_config_auto_selection_max_observation_length,
	// which governs the lightweight config auto-selection heuristic (default 500) and must not
	// double as the scratchpad cap. Default 65536; clamped to a 4096 minimum.
	LlmServerScratchpadMaxObservationChars int `mapstructure:"llm_server_scratchpad_max_observation_chars"`
	// LlmServerToolCallResponsePersistMaxChars caps how much of a tool's response
	// core.CallTool writes to llm_conversation_tool_calls.response, so oversized
	// outputs (e.g. logs_execute_v2's full log payload) don't need persisting at
	// full size. 0 disables it. Default 65536.
	//
	// NOT telemetry-only: the answer-confidence grader reads this column back as
	// the evidence it grades an answer against (agents/core/answer_confidence.go).
	// This setting governs the CallTool path only (custom_agent_tool_tracking.go
	// is its single reader); the planner's own tool calls persist their response
	// uncapped via AfterToolCallResponse. So lowering it to save DB space narrows
	// what a grade can rest on for custom-agent tools — below the grader's
	// per-call slice (1600 chars) it starts costing confidence levels there, with
	// no signal that it did.
	LlmServerToolCallResponsePersistMaxChars int `mapstructure:"llm_server_tool_call_response_persist_max_chars"`
	// LlmServerScratchpadCompressionActivationFraction is the fraction of the resolved model
	// context window at which scratchpad compression activates. Below this the scratchpad is
	// left uncompressed (subject only to the per-observation hard cap); compression of older
	// observations only kicks in as the scratchpad approaches the window. Gating on the real
	// window — instead of a flat step count — stops compression from firing on small
	// conversations. Default 0.75; values <=0 or >=1 fall back to the default.
	//
	// Same gate governs the refinement-focus compression path (#33897): when the critiquer
	// rejects an answer, pre-refinement observations are prioritized (compressed FIRST
	// under pressure) but no compression fires unless this activation threshold is crossed.
	LlmServerScratchpadCompressionActivationFraction float64 `mapstructure:"llm_server_scratchpad_compression_activation_fraction"`
	// LlmServerSubAgentEvidenceEnabled attaches a small, budget-bounded manifest of the
	// concrete tool calls a sub-agent actually ran (tool + input + short output digest) to
	// the observation the parent orchestrator ingests — carried as a SEPARATE field, not
	// concatenated into the observation text, so it is exempt from scratchpad compression
	// (the raw observation may be summarized as it ages; this distilled manifest survives
	// verbatim). Without it the parent sees only the sub-agent's prose conclusion and cannot
	// verify or reconcile the real artifacts (the query EXPLAIN'd, the grep that produced a
	// count, etc.). Default false (opt-in).
	LlmServerSubAgentEvidenceEnabled bool `mapstructure:"llm_server_sub_agent_evidence_enabled"`
	// LlmServerSubAgentEvidenceMaxChars is the HARD total byte budget for that manifest. The
	// whole block is capped here regardless of how many steps a sub-agent ran or how large
	// their raw outputs were — a multi-MB fetch_logs step cannot inflate the parent context
	// because the manifest is assembled newest-first (most-distilled steps win) and truncated
	// to this budget. Default 2048; clamped to a 256 minimum.
	LlmServerSubAgentEvidenceMaxChars int  `mapstructure:"llm_server_sub_agent_evidence_max_chars"`
	EvaluationEnabled                 bool `mapstructure:"llm_server_evaluation_enabled"`

	// Termination cache configs
	LlmServerMessageTerminationCacheTTLSeconds int `mapstructure:"llm_server_message_termination_cache_ttl_seconds"`
	LlmServerMessageTerminatedCacheTTLMinutes  int `mapstructure:"llm_server_message_terminated_cache_ttl_minutes"`

	// Budget limits - monthly cost defaults
	TenantLlmDefaultBudgetLimitUserInvestigation  float64 `mapstructure:"llm_default_budget_limit_tenant_user_investigation"`
	TenantLlmDefaultBudgetLimitInvestigation      float64 `mapstructure:"llm_default_budget_limit_tenant_investigation"`
	AccountLlmDefaultBudgetLimitUserInvestigation float64 `mapstructure:"llm_default_budget_limit_account_user_investigation"`
	AccountLlmDefaultBudgetLimitInvestigation     float64 `mapstructure:"llm_default_budget_limit_account_investigation"`

	// Budget limits - daily cost defaults
	DailyDefaultCostLimitTenant  float64 `mapstructure:"llm_default_daily_cost_limit_tenant"`
	DailyDefaultCostLimitAccount float64 `mapstructure:"llm_default_daily_cost_limit_account"`

	// Count limits - monthly defaults (0 = block all, for unlimited set enabled=false)
	TenantLlmDefaultCountLimitUserInvestigation int `mapstructure:"llm_default_count_limit_tenant_user_investigation"`
	TenantLlmDefaultCountLimitInvestigation     int `mapstructure:"llm_default_count_limit_tenant_investigation"`

	// Count limits - daily default
	DailyDefaultCountLimitTenant int `mapstructure:"llm_default_daily_count_limit_tenant"`

	// Budget max caps - admins cannot exceed these values
	MaxMonthlyCostLimitTenant        float64 `mapstructure:"llm_max_monthly_cost_limit_tenant"`
	MaxMonthlyCostLimitAccount       float64 `mapstructure:"llm_max_monthly_cost_limit_account"`
	MaxDailyCostLimitTenant          float64 `mapstructure:"llm_max_daily_cost_limit_tenant"`
	MaxDailyCostLimitAccount         float64 `mapstructure:"llm_max_daily_cost_limit_account"`
	MaxMonthlyCountLimit             int     `mapstructure:"llm_max_monthly_count_limit"`
	MaxDailyCountLimit               int     `mapstructure:"llm_max_daily_count_limit"`
	MaxMemoryFactsPerConversation    int     `mapstructure:"max_memory_facts_per_conversation"`
	QueuedMessagesEnabled            bool    `mapstructure:"llm_server_queued_messages_enabled"`
	MaxQueuedMessagesPerConversation int     `mapstructure:"llm_server_max_queued_messages_per_conversation"`
	ProductivityMetricsEnabled       bool    `mapstructure:"llm_server_productivity_metrics_enabled"`
	// FollowupResumeV2Enabled routes followup submissions through the clean
	// single-entry resume path (#28141) that uses conv-level locking and
	// looks up the agent's correct message_id from DB instead of trusting
	// the request's message_id. Falls back to legacy path when disabled.
	FollowupResumeV2Enabled bool `mapstructure:"llm_server_followup_resume_v2_enabled"`
	// BudgetUsageRollupEnabled makes budget checks read token spend from the
	// llm_usage_daily rollup (V990), kept current by a leader-elected job, and
	// runs that job. Off, budgets read llm_conversation_token_usage directly.
	BudgetUsageRollupEnabled bool `mapstructure:"llm_server_budget_usage_rollup_enabled"`

	// AgentIntegrationPrecheckEnabled gates a fail-fast check that runs only
	// when a user invokes an agent via @<name>. If every tool the agent
	// declares requires an integration config and zero configs exist for the
	// account, the API short-circuits with a structured "missing integration"
	// response instead of letting the planner pick a tool that will fail.
	AgentIntegrationPrecheckEnabled bool `mapstructure:"llm_server_agent_integration_precheck_enabled"`

	// Long-term memory TTL settings.
	// MemoryTTLNeverUsedDays: delete memories that have never been retrieved after this many days.
	// MemoryTTLStaleDays: delete memories not retrieved in this many days (use_count > 0 but stale).
	// MemoryTTLCleanupIntervalHours: how often the cleanup job runs (0 = disabled).
	MemoryTTLNeverUsedDays        int `mapstructure:"llm_memory_ttl_never_used_days"`
	MemoryTTLStaleDays            int `mapstructure:"llm_memory_ttl_stale_days"`
	MemoryTTLCleanupIntervalHours int `mapstructure:"llm_memory_ttl_cleanup_interval_hours"`

	// WaitingExpireDays: WAITING conversations idle longer than this are marked
	// TERMINATED so the Waiting list stays an inbox instead of accumulating dead
	// approvals forever (0 = disabled).
	WaitingExpireDays int `mapstructure:"llm_server_waiting_expire_days"`
	// WaitingExpireUnattendedHours: alert and automation conversations
	// (Investigation, InstantNotification, Automation sources) expire after this
	// many hours instead, since nobody answers their approvals and a WAITING one
	// blocks re-analysis of the alert (0 = use WaitingExpireDays only).
	WaitingExpireUnattendedHours int `mapstructure:"llm_server_waiting_expire_unattended_hours"`

	// LlmCircuitBreakerCooldownSeconds defines how long a model is placed in cooldown after hitting rate limits.
	LlmCircuitBreakerCooldownSeconds int `mapstructure:"llm_server_circuit_breaker_cooldown_seconds"`

	SyncDeadWorkerMessages bool `mapstructure:"llm_server_sync_dead_worker_messages"`

	// LLM Trace - logs full prompt messages and LLM responses for debugging
	LlmTraceEnabled bool `mapstructure:"llm_trace_enabled"`

	// Memory Module — layered memory architecture (Phase 1+)
	MemoryModuleEnabled     bool   `mapstructure:"llm_memory_module_enabled"`
	MemoryLayerSoulEnabled  bool   `mapstructure:"llm_memory_layer_soul_enabled"`
	MemoryLayerPrefsEnabled bool   `mapstructure:"llm_memory_layer_preferences_enabled"`
	MemoryComposeEnabled    bool   `mapstructure:"llm_memory_compose_enabled"`
	MemoryTenantAllowlist   string `mapstructure:"llm_memory_tenant_allowlist"`
	MemorySoulMaxTokens     int    `mapstructure:"llm_memory_soul_max_tokens"`
	MemoryPrefsMaxTokens    int    `mapstructure:"llm_memory_prefs_max_tokens"`
	MemoryCacheTTLSeconds   int    `mapstructure:"llm_memory_cache_ttl_seconds"`
	MemoryProjectionWorkers int    `mapstructure:"llm_memory_projection_workers"`

	// RAG projection for memory. When enabled, the memory module writes each
	// row into rag-server (in addition to Postgres) via an async outbox
	// worker, and Compose queries rag-server for query-relevance ranking
	// before falling back to the static ranker. Default off — flag OFF means
	// pre-flag behaviour is preserved everywhere. See docs/memory-rag-integration.md.
	MemoryRagEnabled             bool `mapstructure:"llm_memory_rag_enabled"`
	MemoryRagTimeoutMs           int  `mapstructure:"llm_memory_rag_timeout_ms"`
	MemoryRagOverfetchMultiplier int  `mapstructure:"llm_memory_rag_overfetch_multiplier"`
	// MemoryRerankEnabled turns on the llm-server-side LLM rerank of memory RAG
	// candidates. When on, each hybrid layer's cosine candidates are reordered/
	// filtered by a fast, non-thinking retrieval-tier LLM call (cacheable static
	// prompt) before hydration — collapsing topically-similar-but-irrelevant hits
	// that cosine alone can't separate. Default off (pre-flag behaviour: cosine
	// order only). Fail-open: any rerank miss keeps the cosine order.
	MemoryRerankEnabled bool `mapstructure:"llm_memory_rerank_enabled"`
	// KBRerankEnabled turns on the llm-server-side LLM rerank of knowledge-base
	// candidates. It pairs with rag-server's RAG_RANKED_MODE: that side stops
	// filtering and returns its best ten documents ranked, and this side decides
	// which — if any — is worth putting in the prompt.
	//
	// Both are needed together. With rag-server ranking but this off, unfiltered
	// candidates reach the prompt; with this on but rag-server still filtering at
	// its threshold, there is little left to judge. Default off.
	//
	// Fail-open: any rerank miss keeps the order rag-server gave. A deliberate
	// empty verdict is distinct from a miss and does suppress the results.
	KBRerankEnabled bool `mapstructure:"llm_kb_rerank_enabled"`
	// KBTitleSOPRuleEnabled lets a Confluence or ServiceNow page whose title names it a
	// runbook count as a must-follow procedure when nobody has marked or classified it.
	// It decides at read time and writes no label. Off switch for the rule.
	KBTitleSOPRuleEnabled bool `mapstructure:"llm_kb_title_sop_rule_enabled"`
	// KBTitleSOPWords and KBTitleSOPExclusions are comma-separated. A title matches when it
	// contains one of the words as a whole word and none of the exclusion phrases.
	KBTitleSOPWords      string `mapstructure:"llm_kb_title_sop_words"`
	KBTitleSOPExclusions string `mapstructure:"llm_kb_title_sop_exclusions"`
	// KBRerankMinScore is the cutoff on the LLM's own 0-1 score for the best
	// candidate. Below it nothing is inserted and the search is treated as having
	// found nothing, which on real traffic is the correct answer more often than
	// not: of 300 production questions, 177 had no answer anywhere in the corpus.
	//
	// Deliberately not yet tuned — it is set from measurement against traced
	// traffic, not guessed. 0 inserts the best candidate whenever the reranker
	// returns one at all.
	KBRerankMinScore float64 `mapstructure:"llm_kb_rerank_min_score"`
	// MemoryRerankMinScore is an optional COARSE cosine pre-filter applied before
	// the LLM rerank: candidates whose normalized similarity (0..1) is below it
	// are dropped cheaply, shrinking the LLM rerank's input and cutting obvious
	// low-cosine tail without an LLM call. Default 0.8. It is blunt — cosine can't
	// separate same-domain candidates (which cluster high, ~0.85; that's the
	// reranker's job), so this removes only clearly-lower-scoring hits; the LLM
	// rerank still does the fine relevance filtering on the survivors. 0 disables
	// it. Fail-open: if the floor would leave fewer than 2 candidates it is skipped
	// and the full set reranked, so it can't starve the reranker. Composes ahead
	// of a future rag-side cross-encoder stage.
	MemoryRerankMinScore float64 `mapstructure:"llm_memory_rerank_min_score"`
	// MemoryRerank{WSimilarity,WRelevancy,WDecay} weight the three signals blended
	// into a pattern's final combined score after the LLM rerank: RAG cosine
	// similarity, the LLM-emitted relevancy (0..1), and the decayed pattern score.
	// Only the signals present for a row are used and their weights are
	// renormalized to sum to 1 (e.g. the static path has no similarity), so the
	// combined score stays on a 0..1 scale regardless of which signals exist.
	MemoryRerankWSimilarity float64 `mapstructure:"llm_memory_rerank_w_similarity"`
	MemoryRerankWRelevancy  float64 `mapstructure:"llm_memory_rerank_w_relevancy"`
	MemoryRerankWDecay      float64 `mapstructure:"llm_memory_rerank_w_decay"`
	// MemoryRerankThreshold drops patterns whose final combined score is below it,
	// after the rerank and before the top-N cap. Only applied when
	// MemoryRerankEnabled is on (it's part of the rerank feature; with rerank off
	// the combined score has no relevancy term, so filtering is skipped). Default
	// 0.6 — trims the low-relevance tail while keeping decay/similarity-strong
	// rows. 0 disables it even when rerank is on. Fail-open: never blanks a layer
	// that had candidates (keeps the single best row if all would be filtered).
	MemoryRerankThreshold float64 `mapstructure:"llm_memory_rerank_threshold"`
	// MemoryInjectEnabled is path A: when on, the query-dependent layers
	// (patterns/decisions/collective/inferred-prefs) are fetched (RAG-hybrid) +
	// reranked and injected into the prompt at assembly time, before the
	// orchestrator runs. When off, only the always-on ambient core (soul,
	// explicit prefs, session) is injected. Default false — the ambient core is
	// the baseline; the heavier query-dependent layers are opt-in per env.
	MemoryInjectEnabled bool `mapstructure:"llm_memory_inject_enabled"`
	// MemoryToolsEnabled turns on the filter-based memory_read and typed
	// memory_write NBTools. When on, orchestrators expose them via
	// appendMemoryToolName. On a turn where memory_write saved something, the
	// post-turn extractor skips that turn so the row is not saved twice.
	// It also turns on the saver: after each chat answer it keeps preferences
	// and team knowledge, which the extractor then leaves to it.
	// See llm/llm-server/ee/memory/docs/memory-tools-plan.md.
	MemoryToolsEnabled bool `mapstructure:"llm_memory_tools_enabled"`
	// MemoryRefsInAnswer moves memory attribution out of the tool definitions:
	// the final answer ends with one <memory_used> line instead of every tool
	// carrying a required _memory_refs argument. Off: the per-call argument, as before.
	MemoryRefsInAnswer bool `mapstructure:"llm_memory_refs_in_answer"`
	// MemorySaverSources is a comma-separated list of conversation sources the
	// saver runs for. A run with no person in it (an alert, an automation)
	// saves only team knowledge Nubi found.
	MemorySaverSources string `mapstructure:"llm_memory_saver_sources"`
	// MemoryPrestepEnabled makes the chat path inject memory only when a small
	// pre-step model says the question needs it (style and session notes stay
	// always-on). Off: every consented layer is injected on every turn, as
	// before. Spec: issue #41234.
	MemoryPrestepEnabled         bool `mapstructure:"llm_memory_prestep_enabled"`
	MemoryPrestepTimeoutSeconds  int  `mapstructure:"llm_memory_prestep_timeout_seconds"`
	MemoryRagProjectorBatchSize  int  `mapstructure:"llm_memory_rag_projector_batch_size"`
	MemoryRagProjectorIntervalMs int  `mapstructure:"llm_memory_rag_projector_interval_ms"`
	MemoryRagProjectorWorkers    int  `mapstructure:"llm_memory_rag_projector_workers"`

	// Phase 2 layer toggles
	MemoryLayerPatternsEnabled   bool `mapstructure:"llm_memory_layer_patterns_enabled"`
	MemoryLayerDecisionsEnabled  bool `mapstructure:"llm_memory_layer_decisions_enabled"`
	MemoryLayerCollectiveEnabled bool `mapstructure:"llm_memory_layer_collective_enabled"`
	MemoryPatternsMaxTokens      int  `mapstructure:"llm_memory_patterns_max_tokens"`
	// MemoryPatternsPerKindLimit caps how many rows of a single pattern_kind
	// reach Compose. Without it one chatty kind (e.g. lots of
	// frequent_service rows) can crowd out frequent_namespace /
	// diagnostic_playbook / etc. Within each kind the rows are
	// ordered by last_seen_at DESC (most recent first); pinned rows still
	// bypass this cap because pinning is an explicit "always show me this"
	// signal. Set to 0 to disable.
	MemoryPatternsPerKindLimit int `mapstructure:"llm_memory_patterns_per_kind_limit"`
	MemoryDecisionsMaxTokens   int `mapstructure:"llm_memory_decisions_max_tokens"`
	MemoryCollectiveMaxTokens  int `mapstructure:"llm_memory_collective_max_tokens"`

	// Phase 4 layer toggles
	MemoryLayerSessionEnabled bool `mapstructure:"llm_memory_layer_session_enabled"`
	MemorySessionMaxTokens    int  `mapstructure:"llm_memory_session_max_tokens"`
	MemorySessionIdleMinutes  int  `mapstructure:"llm_memory_session_idle_minutes"`

	// Phase 8 — scheduled maintenance jobs (per-layer distill / consolidate /
	// summarise). Each schedule is a standard 5-field cron string. The master
	// switch must be on for any of the per-job schedules to register.
	MemoryMaintenanceEnabled               bool   `mapstructure:"llm_memory_maintenance_enabled"`
	MemoryMaintenanceSessionExpireSchedule string `mapstructure:"llm_memory_maintenance_session_expire_schedule"`
	MemoryMaintenancePreferencesSchedule   string `mapstructure:"llm_memory_maintenance_preferences_schedule"`
	MemoryMaintenancePatternsSchedule      string `mapstructure:"llm_memory_maintenance_patterns_schedule"`
	MemoryMaintenanceEventsRotateSchedule  string `mapstructure:"llm_memory_maintenance_events_rotate_schedule"`
	// MemoryMaintenancePartitionSchedule drives memory_partition_maint, which
	// creates llm_memory_events partitions ahead of month rollover. Runs
	// regardless of MemoryMaintenanceEnabled — see maintenance.Register.
	MemoryMaintenancePartitionSchedule string `mapstructure:"llm_memory_maintenance_partition_schedule"`
	// MemoryEventsPartitionMonthsAhead is how many months beyond the current
	// one memory_partition_maint provisions. Doubles as the outage budget:
	// the job can fail for this many months before a write is rejected.
	MemoryEventsPartitionMonthsAhead   int    `mapstructure:"llm_memory_events_partition_months_ahead"`
	MemoryMaintenanceSoulSchedule      string `mapstructure:"llm_memory_maintenance_soul_schedule"`
	MemoryMaintenanceDecisionsSchedule string `mapstructure:"llm_memory_maintenance_decisions_schedule"`
	// MemoryMaintenancePatternsExtractSchedule drives the cross-conversation
	// pattern-extract job. Daily cadence
	// keeps the LLM bill bounded while still catching new recurrences within
	// a day of the second observation.
	MemoryMaintenancePatternsExtractSchedule string `mapstructure:"llm_memory_maintenance_patterns_extract_schedule"`
	// MemoryMaintenanceRagSweepSchedule drives the memory-v2 RAG
	// tombstone sweeper — hourly by default. See
	// memory/maintenance/patterns_rag_ttl_sweeper.go.
	MemoryMaintenanceRagSweepSchedule string `mapstructure:"llm_memory_maintenance_rag_sweep_schedule"`
	MemoryMaintenanceRagSweepBatch    int    `mapstructure:"llm_memory_maintenance_rag_sweep_batch"`
	// MemoryMaintenancePreferencesDecayDays retires a guessed preference no
	// answer has used for this many days; each use resets the clock.
	MemoryMaintenancePreferencesDecayDays int `mapstructure:"llm_memory_maintenance_preferences_decay_days"`
	MemoryMaintenancePatternsRetireDays   int `mapstructure:"llm_memory_maintenance_patterns_retire_days"`
	// MemoryMaintenancePatternsFadingDays / StaleDays drive the
	// active → fading → stale lifecycle that RunPatternsConsolidate writes
	// onto llm_memory_patterns.decay_state. The UI's filter chips read this
	// column; without the consolidator update they stay 'active' forever.
	// Defaults: 14 / 60.
	MemoryMaintenancePatternsFadingDays  int `mapstructure:"llm_memory_maintenance_patterns_fading_days"`
	MemoryMaintenancePatternsStaleDays   int `mapstructure:"llm_memory_maintenance_patterns_stale_days"`
	MemoryMaintenanceEventsRetentionDays int `mapstructure:"llm_memory_maintenance_events_retention_days"`

	// Productivity dashboard tunables. The "Time Saved" widget compares each
	// completed investigation's AI runtime against a flat per-task manual
	// baseline; the "Savings" widget multiplies the resulting hours by an
	// engineer hourly rate. Both values are crude single-tier approximations
	// kept here so they can be tuned without a frontend redeploy. A per-task
	// complexity tier replaces the flat baseline in a later phase.
	ProductivityManualBaselineMinutes int     `mapstructure:"llm_productivity_manual_baseline_minutes"`
	ProductivityEngineerHourlyRateUsd float64 `mapstructure:"llm_productivity_engineer_hourly_rate_usd"`

	// Watch (background-poll-and-notify) feature.
	// When enabled, agents can register a "watch" via the watch_resource tool;
	// a leader-elected dispatcher polls each watch's source on a fixed cadence,
	// evaluates a predicate, and notifies the user's conversation on termination.
	WatchEnabled               bool `mapstructure:"llm_server_watch_enabled"`
	WatchDispatcherIntervalSec int  `mapstructure:"llm_server_watch_dispatcher_interval_sec"`
	WatchWorkerCount           int  `mapstructure:"llm_server_watch_worker_count"`
	WatchWorkerQueueSize       int  `mapstructure:"llm_server_watch_worker_queue_size"`
	WatchMinIntervalSec        int  `mapstructure:"llm_server_watch_min_interval_sec"`
	WatchMaxDurationSec        int  `mapstructure:"llm_server_watch_max_duration_sec"`
	WatchMaxPerTenant          int  `mapstructure:"llm_server_watch_max_per_tenant"`
	WatchMaxOriginPerTenant    int  `mapstructure:"llm_server_watch_max_origin_per_tenant"`
	WatchMaxOriginDurationSec  int  `mapstructure:"llm_server_watch_max_origin_duration_sec"`
	WatchMaxFailures           int  `mapstructure:"llm_server_watch_max_failures"`
	WatchPrimingPollTimeoutSec int  `mapstructure:"llm_server_watch_priming_poll_timeout_sec"`
	WatchSubmitTimeoutSec      int  `mapstructure:"llm_server_watch_submit_timeout_sec"`
	WatchPollTimeoutSec        int  `mapstructure:"llm_server_watch_poll_timeout_sec"`
	WatchSummarizerTimeoutSec  int  `mapstructure:"llm_server_watch_summarizer_timeout_sec"`
	WatchDispatchBatchSize     int  `mapstructure:"llm_server_watch_dispatch_batch_size"`
	// WatchSqlSourceEnabled gates the sql watch source kind separately from
	// the overall feature flag. The sql source executes agent-authored
	// SELECTs against the metastore in a READ ONLY tx — the predicate stays
	// safe but the query has no per-tenant row filter (a SELECT on a
	// shared table will see all tenants). Default false until that path
	// runs under a tenant-scoped role / RLS.
	WatchSqlSourceEnabled bool `mapstructure:"llm_server_watch_sql_source_enabled"`
	// WatchBypassLeaderElection skips the leader-elected scheduler and runs
	// the dispatcher tick in a plain goroutine on every replica. Intended
	// for local demos where a shared dev DB has cluster pods holding the
	// lease. Never set this in a multi-replica production deployment.
	WatchBypassLeaderElection bool `mapstructure:"llm_server_watch_bypass_leader_election"`

	// PromptsVersion forces the prompt loader (prompts/loader.go resolveConfig)
	// to resolve every prompt to this exact version (e.g. "v3") when no DB
	// experiment/config applies, for iterating on a new prompt version
	// locally without a DB round-trip. Overridable per-prompt via
	// PROMPTS_VERSION_<PROMPT_NAME> (e.g. PROMPTS_VERSION_K8S_LEAN=v1),
	// read dynamically since prompt names aren't enumerable here -- see
	// prompts/loader.go's forcedVersionFor. Mirrors the LLM_PROVIDER_<AGENT>
	// per-agent-then-global env convention (llms/runtime/llm_config.go).
	// Never set in a deployed environment; production rollout stays
	// DB-experiment/DB-config gated.
	PromptsVersion string `mapstructure:"prompts_version"`
}

func (a appConfig) SetString(key string, value string) {
	viper.Set(key, value)
}

// initialize based on environment variables using viper
func init() {
	viper.SetDefault("port", "8000")
	viper.SetConfigName("config")
	viper.SetConfigFile(".env")
	viper.SetConfigType("dotenv")
	viper.AddConfigPath(".")
	viper.AddConfigPath("./..")

	viper.SetDefault("llm_server_ai_assistant_name", "Nubi")
	viper.SetDefault("llm_server_ai_assistant_company", "Nudgebee")

	viper.SetDefault("nudgebee_encryption_key", "")

	viper.SetDefault("action_api_server_token_header", "X-ACTION-TOKEN")
	viper.SetDefault("llm_server_token_header", "X-ACTION-TOKEN")
	viper.SetDefault("llm_server_url", "http://llm-server:8000")

	viper.SetDefault("env", "")
	viper.SetDefault("service_api_server_url", "http://services-server:8000")
	viper.SetDefault("service_api_server_timeout_seconds", "10")

	// viper requires default values or bind.. else Unmarshal skips fields with no default values
	viper.SetDefault("action_api_server_token", "")
	viper.SetDefault("llm_server_token", "")
	viper.SetDefault("notification_server_token", "")
	viper.SetDefault("base_url", "http://nudgebee")

	viper.SetDefault("relay_server_endpoint", "http://127.0.0.1:52832")
	viper.SetDefault("relay_server_secret_key", "default")
	viper.SetDefault("llm_server_jwt_secret", "default-jwt-secret")

	viper.SetDefault("otel_service_name", SERVICE_NAME)
	viper.SetDefault("otel_provider", "noop")

	viper.SetDefault("llm_server_db_url", "")
	viper.SetDefault("logs_stream_to_fetch", 5)
	viper.SetDefault("rag_server_url", "http://127.0.0.1:9999")
	viper.SetDefault("rag_server_token", "")
	viper.SetDefault("llm_server_egressfilter_pii_ner_enabled", false)
	viper.SetDefault("llm_server_egressfilter_pii_timeout_seconds", 10)
	viper.SetDefault("llm_server_egressfilter_pii_mode", "detect")
	// PII scrub backend defaults to "inprocess" (Go regex, no HTTP hop) as
	// of 2026-08-04. Dev verification (session 2956e870, 5 real secrets +
	// 7 real PII, zero false-fires) proved parity for the categories we
	// actually use. Tenants that need NER (PERSON/LOCATION) set
	// LLM_SERVER_EGRESSFILTER_PII_BACKEND=http to route through
	// ml-k8s-server /scrub. See LlmServerEgressFilterPIIBackend field doc.
	viper.SetDefault("llm_server_egressfilter_pii_backend", "inprocess")
	viper.SetDefault("ml_k8s_server_url", "http://ml-k8s-server:9999")
	viper.SetDefault("llm_server_db_max_connection", 150)
	viper.SetDefault("llm_server_db_min_connection", 1)
	viper.SetDefault("llm_server_db_idle_minutes", 10)
	// 50 (up from 10) is the value the deleted ReWoo→ReAct3 upgrade used to set;
	// baking it in preserves that behavior now that orchestrating agents always run as ReAct3.
	viper.SetDefault("llm_server_agent_react_max_iterations", 50)
	viper.SetDefault("llm_server_no_progress_brake_enabled", false)
	viper.SetDefault("llm_server_tool_reported_failure_mode", "log")
	viper.SetDefault("llm_server_tool_reported_failure_enforce_tools", "")
	viper.SetDefault("llm_server_cli_pipeline_status_enabled", true)
	viper.SetDefault("llm_server_no_progress_brake_threshold", 3)
	viper.SetDefault("llm_server_agent_react_sub_agent_max_iterations", 10)
	viper.SetDefault("llm_server_agent_max_parallel", 4)
	viper.SetDefault("llm_server_agent_promql_max_iterations", 4)
	viper.SetDefault("llm_server_agent_observability_max_iterations", 7)
	viper.SetDefault("llm_server_agent_observability_timeout_seconds", 180)
	viper.SetDefault("llm_server_agent_promql_metrics_cache_ttl_minutes", 5)
	viper.SetDefault("llm_server_llm_config_cache_ttl_minutes", 30)
	viper.SetDefault("llm_server_agent_series_match_cache_ttl_minutes", 30)
	viper.SetDefault("llm_server_agent_promql_max_tool_response_chars", 4000)
	viper.SetDefault("llm_server_agent_prometheus_max_inline_data_points", 5) // reduced from 10; above this threshold raw values are replaced with a stats summary to avoid context bloat

	viper.SetDefault("llm_server_agent_max_loglines", 100)
	viper.SetDefault("llm_server_trace_provider_override", "")
	viper.SetDefault("llm_server_agent_max_sqlrows", 10)
	viper.SetDefault("llm_server_agent_sql_timeout_sec", 120)
	viper.SetDefault("llm_server_agent_sql_work_mem_mb", 32)
	viper.SetDefault("llm_server_agent_sql_scoped_role", true)
	viper.SetDefault("llm_server_agent_max_tracesrows", 100)
	viper.SetDefault("llm_server_agent_max_scratchpad_chars", 200000)
	viper.SetDefault("llm_server_max_skill_content_length", 5000)
	viper.SetDefault("llm_server_kb_prestep_timeout_seconds", 5)
	// Bootstrap: only `think` gets schema-authoritative treatment (renderer +
	// validator). Other tools stay text-description-only until their schema
	// is reconciled with their Call() acceptance shape. See
	// LlmServerToolSchemaValidationTools docstring.
	viper.SetDefault("llm_server_tool_schema_validation_tools", "think")
	viper.SetDefault("llm_server_max_tool_output_len", 65536)
	viper.SetDefault("llm_server_max_tool_error_output_len", 16384)
	viper.SetDefault("llm_server_save_truncated_tool_output", true)
	viper.SetDefault("llm_server_workspace_nbctl_enabled", false)
	viper.SetDefault("llm_server_workspace_scm_enabled", false)
	viper.SetDefault("llm_server_workspace_proxy_tls_port", 8443)
	viper.SetDefault("llm_server_workspace_proxy_tls_host", "")
	viper.SetDefault("llm_server_workspace_nbctl_max_requests", 30)

	viper.SetDefault("llm_provider", "bedrock")
	// openai | aws_bedrock | sagemaker | azure | ollama | huggingface
	// Examples:
	//   bedrock:        "arn:aws:bedrock:<region>:<aws-account-id>:inference-profile/<profile-id>"
	//   bedrock import: "arn:aws:bedrock:<region>:<aws-account-id>:imported-model/<model-id>"
	//   openai:         "gpt-4o", "gpt-4-turbo"
	//   azure:          deployment name configured in the Azure resource
	//   googleai:       "gemini-2.0-flash", "gemini-1.5-pro"
	//   huggingface:    "meta-llama/Llama-3.3-70B-Instruct"
	viper.SetDefault("llm_model_name", "")
	viper.SetDefault("llm_model_fallbacks", "")
	// These must be registered, not merely tagged. viper.AutomaticEnv only
	// exposes a key to Unmarshal once viper knows it exists, so a mapstructure
	// tag alone leaves the field at its zero value however the environment is
	// set — the variable is read by Get* but never reaches the struct.
	viper.SetDefault("llm_disable_thinking", false)
	viper.SetDefault("llm_auth_type", "")
	viper.SetDefault("llm_oauth_token_url", "")
	viper.SetDefault("llm_oauth_client_id", "")
	viper.SetDefault("llm_oauth_client_secret", "")
	viper.SetDefault("llm_oauth_scope", "")
	viper.SetDefault("llm_extra_headers", "")
	viper.SetDefault("llm_provider_deployment_name", "")
	viper.SetDefault("llm_provider_api_style", "")
	viper.SetDefault("llm_fallback_ref_source", "")
	viper.SetDefault("llm_fallback_ref_model", "")
	viper.SetDefault("llm_provider_api_endpoint", "") // https://api.openai.com/v1 | https://nudgebee-slm.services.ai.azure.com | https://api-inference.huggingface.co
	viper.SetDefault("llm_provider_api_key", "")
	viper.SetDefault("llm_provider_api_version", "") // 2024-05-01-preview | 2024-05-01-preview | 2024-05-01-preview
	viper.SetDefault("llm_provider_api_type", "")    // openai | azure
	viper.SetDefault("llm_provider_region", "us-west-2")
	viper.SetDefault("llm_provider_access_key", "")
	viper.SetDefault("llm_provider_secret_key", "")
	viper.SetDefault("llm_provider_session_token", "")
	viper.SetDefault("llm_provider_embedding_model", "text-embedding-ada-002")
	viper.SetDefault("llm_provider_max_retries", 5)
	viper.SetDefault("llm_anthropic_thinking_enabled", false)
	viper.SetDefault("llm_provider_thinking_level", "")  // empty = not configured (use per-model default); "minimal"/"low"/"medium"/"high" = explicit level
	viper.SetDefault("llm_provider_thinking_budget", -1) // -1: model default, 0: disable, >0: token budget (global override, wins over the per-tier budgets below)
	viper.SetDefault("llm_thinking_budget_reasoning", 16000)
	viper.SetDefault("llm_thinking_budget_retrieval", 8000)
	viper.SetDefault("llm_thinking_budget_summary", 4000)
	viper.SetDefault("llm_cache_ttl_minutes", 10)
	viper.SetDefault("llm_enable_caching", true)
	viper.SetDefault("llm_server_async_cache_creation", true)
	viper.SetDefault("llm_server_gemini_cache_strategy", "hybrid")
	viper.SetDefault("llm_server_anthropic_system_cache_ttl", "1h")
	viper.SetDefault("llm_server_gemini_cache_hybrid_min_coverage", 0.65)
	viper.SetDefault("llm_server_cache_flash_ttl_minutes", 30)
	viper.SetDefault("llm_server_cache_pro_ttl_minutes", 10)

	// Outbound egressfilter — wrapper installed and secrets detector on by
	// default, so `metadata.egressfilter` is populated, the UI chip appears,
	// and metrics fire out of the box. Mode defaults to "detect" so nothing
	// is ever blocked; operators flip mode to "enforce" once their audit
	// metrics show a clean FP baseline. When no ActionGate is registered,
	// "enforce" silently degrades to "detect" (see
	// security/egressfilter/action_gate.go). Master switch can still be
	// flipped off explicitly if an operator doesn't want the wrapper
	// installed at all.
	viper.SetDefault("llm_server_egressfilter_enabled", true)
	viper.SetDefault("llm_server_target_write_access", true)
	viper.SetDefault("llm_server_egressfilter_secrets_enabled", true)
	viper.SetDefault("llm_server_egressfilter_secrets_mode", "detect")
	viper.SetDefault("llm_server_egressfilter_tool_output_redact_enabled", true)
	// Required even though "" is the natural zero — viper.Unmarshal skips
	// fields with no default set, so without this line the env var
	// LLM_SERVER_EGRESSFILTER_ALLOWLIST is silently ignored in any
	// deployment that doesn't read a `.env` file (i.e. prod k8s).
	viper.SetDefault("llm_server_egressfilter_allowlist", "")
	viper.SetDefault("llm_server_egress_filter_entropy_enabled", false)
	viper.SetDefault("llm_server_max_individual_call_timeout_minutes", 5)
	viper.SetDefault("llm_server_global_retry_budget_minutes", 10)
	viper.SetDefault("llm_thinking_level_native_enabled", true) // ON: the budget provably does not bind (62.9k thinking against an 8k budget, after #36172 shipped)
	viper.SetDefault("llm_provider_ttft_timeout_seconds", 30)
	viper.SetDefault("llm_provider_ttft_thinking_tokens_per_sec", 100) // 0 disables the thinking adjustment
	viper.SetDefault("llm_provider_ttft_timeout_max_seconds", 240)
	viper.SetDefault("llm_provider_sustained_gen_timeout_seconds", 60)
	viper.SetDefault("llm_provider_sustained_gen_headroom_seconds", 30)

	// SLM specific configs for agents
	viper.SetDefault("llm_provider_promql_query", "")
	viper.SetDefault("llm_model_name_promql_query", "")
	viper.SetDefault("llm_tool_support_promql_query", "false") // Whether promql SLM supports tool calls or not
	viper.SetDefault("llm_provider_api_endpoint_promql_query", "")
	viper.SetDefault("llm_provider_api_key_promql_query", "")
	viper.SetDefault("llm_provider_api_version_promql_query", "")
	viper.SetDefault("llm_provider_api_type_promql_query", "")
	viper.SetDefault("llm_provider_region_promql_query", "")
	viper.SetDefault("llm_provider_require_adapter_id_promql_query", "false") // whether promql SLM supports adapter or not
	viper.SetDefault("llm_provider_adapter_id_promql_query", "")              // adapter repo id

	viper.SetDefault("llm_provider_logql_query", "")
	viper.SetDefault("llm_model_name_logql_query", "")
	viper.SetDefault("llm_tool_support_logql_query", "false")     // Whether logql SLM supports tool calls or not
	viper.SetDefault("llm_provider_api_endpoint_logql_query", "") // slm emdpoint
	viper.SetDefault("llm_provider_api_key_logql_query", "")
	viper.SetDefault("llm_provider_api_version_logql_query", "")
	viper.SetDefault("llm_provider_api_type_logql_query", "")
	viper.SetDefault("llm_provider_region_logql_query", "")
	viper.SetDefault("llm_provider_require_adapter_id_logql_query", "false") // whether logql SLM supports adapter or not
	viper.SetDefault("llm_provider_adapter_id_logql_query", "")              // adapter repo id

	viper.SetDefault("otel_service_name", SERVICE_NAME)
	viper.SetDefault("otel_exporter", "noop")
	viper.SetDefault("otel_exporter_otlp_endpoint", "127.0.0.1:4317")
	viper.SetDefault("otel_grpc_timeout_seconds", 5)
	viper.SetDefault("otel_grpc_max_msg_size", 8*1024*1024)
	viper.SetDefault("llm_server_max_gc_bytes", 10240)
	viper.SetDefault("llm_server_agent_account_prompt_max_bytes", 8192)

	viper.SetDefault("server_heartbeat_frequency_second", 15)
	viper.SetDefault("server_heartbeat_timeout_second", 30)
	viper.SetDefault("llm_server_async_plan_execution_worker_count", 10)
	viper.SetDefault("llm_server_planner_worker_pool_submit_timeout_seconds", 30)
	viper.SetDefault("llm_server_async_ref_worker_count", 10)
	viper.SetDefault("llm_server_async_api_worker_count", 100)
	viper.SetDefault("llm_server_async_api_queue_size", 1000)
	viper.SetDefault("llm_server_conversation_task_worker_count", 20)
	viper.SetDefault("llm_server_event_analysis_worker_count", 5)
	viper.SetDefault("llm_server_event_analysis_queue_size", 100)
	viper.SetDefault("llm_server_event_mq_concurrency", 2)
	viper.SetDefault("llm_server_event_analysis_recovery_batch_size", 5)
	// 0 = disabled; see EventAnalysisFreshnessHours for what this bounds and what
	// enabling it costs.
	viper.SetDefault("llm_server_event_analysis_freshness_hours", 24)
	viper.SetDefault("llm_server_sync_dead_worker_count", 3)
	viper.SetDefault("llm_server_sync_dead_queue_size", 50)

	viper.SetDefault("llm_server_planner_parallel_exec_enabled", true)

	viper.SetDefault("CLOUD_COLLECTOR_SERVER_URL", "http://127.0.0.1:8000")
	viper.SetDefault("CLOUD_COLLECTOR_SERVER_TOKEN", "")

	viper.SetDefault("WORKFLOW_SERVER_URL", "http://workflow-server:8000")
	viper.SetDefault("WORKFLOW_SERVER_TOKEN", "")

	viper.SetDefault("rabbit_mq_username", "user")
	viper.SetDefault("rabbit_mq_password", "password")
	viper.SetDefault("rabbit_mq_host", "127.0.0.1")
	viper.SetDefault("rabbit_mq_port", 5672)

	viper.SetDefault("rabbit_mq_troubleshoot_exchange", "llm_server_event_investigate")
	viper.SetDefault("rabbit_mq_troubleshoot_queue", "llm_server_event_investigate")
	viper.SetDefault("llm_server_mq_troubleshoot_exchange", "llm_server_event_investigate")
	viper.SetDefault("llm_server_mq_troubleshoot_queue", "llm_server_event_investigate")
	viper.SetDefault("rabbit_mq_llm_server_tasks_exchange", "llm_server_tasks")
	viper.SetDefault("rabbit_mq_llm_server_tasks_queue", "llm_server_tasks")

	viper.SetDefault("rabbit_mq_event_investigate_completed_exchange", "llm_server_event_investigate_completed")
	viper.SetDefault("rabbit_mq_event_investigate_completed_routing_key", "llm_server_event_investigate_completed")

	// Must stay identical to api-server's defaults for these keys.
	viper.SetDefault("rabbit_mq_notifications_exchange", "notifications_exchange")
	viper.SetDefault("rabbit_mq_notifications_queue", "notifications")

	viper.SetDefault("LLM_SERVER_TOOL_CRAWL_DEVTOOL_WEBSOCKET_URL", "")

	viper.SetDefault("LLM_SERVER_TOOL_SHELL_IMAGE", "ghcr.io/nudgebee/nudgebee-debug:0.3.12")

	viper.SetDefault("llm_server_async_api_timeout_seconds", 15)
	viper.SetDefault("llm_server_async_operation_timeout_seconds", 5)
	viper.SetDefault("llm_server_answer_confidence_task_timeout_seconds", 120)
	viper.SetDefault("llm_server_agent_codeagent_namespace", "nudgebee")
	viper.SetDefault("llm_server_agent_codeagent_secret", "nudgebee")
	viper.SetDefault("llm_server_agent_codeagent_image", "ghcr.io/nudgebee/code-analysis-agent:latest")
	viper.SetDefault("llm_server_agent_codeagent_extra_env", "")
	viper.SetDefault("llm_server_agent_codeagent_image_pull_secret", "")
	viper.SetDefault("llm_server_agent_search_provider", "")
	viper.SetDefault("serper_api_key", "")
	viper.SetDefault("jina_api_key", "")

	// Workspace pods are per-tenant AI sandboxes: they run agent-issued CLI work
	// (kubectl, cloud CLIs, repo clones, scans) and their footprint depends
	// entirely on what the agent is doing, not on the size of the estate.
	// Measured on production: most sandboxes sit at 10-40Mi, but individual pods
	// reached 6.9Gi and 10.4Gi while doing real work.
	//
	// The memory limit was previously empty, which meant NO limit: a single
	// tenant's agent session could grow until it evicted its neighbours or took
	// the node down. That is the wrong failure mode — a workspace that exceeds
	// its budget should lose its own session, not the control plane. 4Gi covers
	// every sandbox measured except the extreme outliers above, which are the
	// cases we deliberately want terminated.
	//
	// A re-measurement over 15 days (dev) and 8 days (prod) put a number on how
	// often that termination fires: 3 of 25 dev sandboxes and 1 of 19 prod
	// sandboxes peaked above 4Gi (7615Mi, 5079Mi, 4358Mi and 6951Mi). So roughly
	// one session in ten on a busy install will be OOM-killed by this ceiling.
	// That is the accepted trade — a runaway sandbox must not be able to take the
	// node — but it is a real behaviour change from "no limit", so expect agent
	// sessions doing heavy repo/scan work to start failing and alert on it rather
	// than reading the kill as normal. Raise
	// llm_server_workspace_resource_limit_memory per install if that rate hurts.
	//
	// Note this value is tier-blind: it is not scaled by the Small/Medium/Large
	// profiles, because sandbox footprint tracks agent activity, not estate size.
	//
	// CPU is deliberately left unlimited. Agent work is bursty (measured to 4.2
	// cores) and short; a CPU limit only stretches the command out past the ~60s
	// HTTP client timeout every tool uses to call into the pod, turning a slow
	// command into a failed one. Operators who must cap CPU can still set
	// llm_server_workspace_resource_limit_cpu.
	viper.SetDefault("llm_server_workspace_resource_limit_cpu", "")
	viper.SetDefault("llm_server_workspace_resource_limit_memory", "4Gi")
	viper.SetDefault("llm_server_workspace_resource_limit_storage", "5Gi")
	viper.SetDefault("llm_server_workspace_resource_request_cpu", "250m")
	viper.SetDefault("llm_server_workspace_resource_request_memory", "256Mi")
	// Empty means in-cluster config, then $KUBECONFIG / ~/.kube/config with its
	// current context. Registered so local runs can pin the workspace cluster.
	viper.SetDefault("llm_server_workspace_kubeconfig_path", "")
	viper.SetDefault("llm_server_workspace_kube_context", "")
	// 58s: see WorkspaceHTTPClientTimeout / workspaceCommandTimeoutBuffer doc
	// comments above — this default is computed, not hand-picked, so it can't
	// silently drift out of sync with the HTTP client timeout it must stay under.
	viper.SetDefault("llm_server_workspace_command_timeout", (WorkspaceHTTPClientTimeout - workspaceCommandTimeoutBuffer).String())
	viper.SetDefault("llm_server_knowledge_workspace_enabled", true)
	viper.SetDefault("llm_server_knowledge_read_bytes", 16384)
	viper.SetDefault("llm_server_max_kb_size_bytes", 10*1024*1024)
	viper.SetDefault("llm_server_max_skill_size_bytes", 64*1024)
	viper.SetDefault("llm_server_fs_evidence_recall_enabled", true)
	viper.SetDefault("llm_server_event_evidence_overflow_threshold", 2000)
	viper.SetDefault("llm_server_log_validate_request_enabled", true)
	viper.SetDefault("llm_server_trace_validate_request_enabled", true)
	viper.SetDefault("llm_server_drop_extra_agent_mentions", false)
	viper.SetDefault("llm_server_trace_agent_v2_enabled", false)
	// k8s_orchestrator mode: lean (default) | native. Cloud orchestrators are
	// lean-only after the #32503 Phase 1 collapse — no per-cloud mode setting.
	viper.SetDefault("llm_server_k8s_orchestrator_mode", "lean")
	viper.SetDefault("llm_orchestrator_grounding_enabled", true)
	viper.SetDefault("llm_premise_verification_enabled", true)
	// The default also registers the key: viper.Unmarshal ignores env vars for keys it does not know.
	viper.SetDefault("llm_critique_mode", CritiqueModeContinuation)
	viper.SetDefault("llm_claim_critique_timeout_seconds", 60)
	viper.SetDefault("llm_server_workspace_port", 8080)
	viper.SetDefault("llm_server_workspace_local_url", "")   // e.g. http://localhost:8080 for local dev
	viper.SetDefault("llm_server_workspace_local_token", "") // must match NB_WORKSPACE_TOKEN on the local code-analysis process
	viper.SetDefault("llm_server_workspace_runtime", "kubernetes")
	viper.SetDefault("llm_server_workspace_docker_host", "unix:///var/run/docker.sock")
	viper.SetDefault("llm_server_workspace_docker_network", "nudgebee-workspace")
	viper.SetDefault("llm_server_workspace_file_max_download_bytes", 5*1024*1024)

	viper.SetDefault("notification_service_url", "http://notifications:8080")
	viper.SetDefault("ticket_server_url", "http://ticket-server:8080")

	viper.SetDefault("llm_server_llm_retry_attempts", 5)
	viper.SetDefault("llm_server_max_concurrent_llm_calls", 20)
	viper.SetDefault("llm_server_llm_initial_backoff_seconds", 1)
	viper.SetDefault("llm_hf_enable_thinking", false)
	viper.SetDefault("llm_server_relay_command_execution_timeout_seconds", 120)
	viper.SetDefault("llm_server_relay_pod_execution_timeout_seconds", 120)
	viper.SetDefault("llm_server_relay_max_output_bytes", 8<<20)
	viper.SetDefault("llm_server_mcp_discovery_timeout_seconds", 15)
	viper.SetDefault("llm_server_mcp_execution_timeout_seconds", 120)
	viper.SetDefault("llm_server_tool_circuit_breaker_enabled", false)
	viper.SetDefault("llm_server_tool_approval_policy_enabled", false)
	viper.SetDefault("llm_server_tool_circuit_breaker_failure_threshold", 3)
	viper.SetDefault("llm_server_tool_circuit_breaker_cooldown_seconds", 60)

	viper.SetDefault("security_context_retry_attempts", 3)
	viper.SetDefault("security_context_initial_backoff_seconds", 1)

	viper.SetDefault("llm_server_summarization_workers", 2)
	viper.SetDefault("llm_server_summarization_queue_size", 100)
	viper.SetDefault("remediation_agent_enabled", false)
	viper.SetDefault("llm_server_remediation_followup_max_runs", 3)

	viper.SetDefault("kb_sync_interval_minutes", 30)
	viper.SetDefault("kb_processing_stale_minutes", 30)

	viper.SetDefault("cache_provider", "in_memory")
	viper.SetDefault("cache_expiration_minutes", 30)
	viper.SetDefault("cache_tool_config_expiration_minutes", 30) // Tool configs change rarely, cache for 30 min
	viper.SetDefault("cache_inmemory_size_mb", 20)
	viper.SetDefault("cache_inmemory_max_entries", 1000)
	viper.SetDefault("redis_server_host", "")
	viper.SetDefault("redis_server_port", 6379)
	viper.SetDefault("redis_user_name", "")
	viper.SetDefault("redis_user_password", "")

	// Feature flags - default to false to use old implementation
	viper.SetDefault("llm_server_summarization_parallel_enabled", true)
	viper.SetDefault("conversation_context_enabled", true)
	viper.SetDefault("conversation_history_window_size", 6)
	viper.SetDefault("distillation_redistill_interval", 6)
	viper.SetDefault("enable_llm_reference_title_generation", false)
	viper.SetDefault("llm_server_slack_compact_response", false)
	viper.SetDefault("llm_server_sdg_grounding_contract_enabled", false)
	// Planner engine: "auto" (default) routes native-capable providers to ReAct4, others to ReAct3.
	// Can be set to "react3" or "react4" to force an engine.
	viper.SetDefault("llm_server_planner_engine", "auto")
	viper.SetDefault("llm_server_orchestrator_query_model_downshift_enabled", false)
	viper.SetDefault("llm_server_orchestrator_thinking_level", "")
	// Flipped false 2026-07-12 — see LlmServerThinkToolEnabled docstring.
	// Any env that wants the tool back sets LLM_SERVER_THINK_TOOL_ENABLED=true
	// (env override still wins over SetDefault).
	viper.SetDefault("llm_server_think_tool_enabled", false)
	viper.SetDefault("llm_server_mcp_tools_on_demand_enabled", false)
	viper.SetDefault("llm_server_kg_get_node_enabled", false)
	viper.SetDefault("llm_server_evaluation_enabled", false)

	viper.SetDefault("llm_server_message_termination_cache_ttl_seconds", 15)
	viper.SetDefault("llm_server_message_terminated_cache_ttl_minutes", 10)

	viper.SetDefault("llm_config_auto_selection_enabled", false)
	viper.SetDefault("llm_config_auto_selection_context_steps", 15)
	viper.SetDefault("llm_config_auto_selection_max_observation_length", 500)
	viper.SetDefault("enable_llm_metrics_filtering", true)
	// Budget limits - module-specific defaults applied when no tenant/account specific limit is set
	viper.SetDefault("llm_default_budget_limit_tenant_user_investigation", 1000.0)
	viper.SetDefault("llm_default_budget_limit_tenant_investigation", 1000.0)
	viper.SetDefault("llm_default_budget_limit_account_user_investigation", 400.0)
	viper.SetDefault("llm_default_budget_limit_account_investigation", 600.0)

	// Count limits - module-specific defaults (0 = block all, for unlimited set enabled=false, only tenant-level)
	viper.SetDefault("llm_default_count_limit_tenant_user_investigation", 500)
	viper.SetDefault("llm_default_count_limit_tenant_investigation", 500)

	// Daily cost defaults
	viper.SetDefault("llm_default_daily_cost_limit_tenant", 50.0)
	viper.SetDefault("llm_default_daily_cost_limit_account", 30.0)

	// Daily count default
	viper.SetDefault("llm_default_daily_count_limit_tenant", 50)

	// Max caps - admins cannot exceed these values
	viper.SetDefault("llm_max_monthly_cost_limit_tenant", 10000.0)
	viper.SetDefault("llm_max_monthly_cost_limit_account", 5000.0)
	viper.SetDefault("llm_max_daily_cost_limit_tenant", 500.0)
	viper.SetDefault("llm_max_daily_cost_limit_account", 250.0)
	viper.SetDefault("llm_max_monthly_count_limit", 5000)
	viper.SetDefault("llm_max_daily_count_limit", 500)
	viper.SetDefault("max_memory_facts_per_conversation", 30)
	viper.SetDefault("llm_server_queued_messages_enabled", true)
	viper.SetDefault("llm_server_budget_usage_rollup_enabled", true)
	viper.SetDefault("llm_server_max_queued_messages_per_conversation", 5)
	viper.SetDefault("llm_memory_ttl_never_used_days", 90)
	viper.SetDefault("llm_memory_ttl_stale_days", 180)
	viper.SetDefault("llm_memory_ttl_cleanup_interval_hours", 24)
	viper.SetDefault("llm_server_waiting_expire_days", 14)
	viper.SetDefault("llm_server_waiting_expire_unattended_hours", 12)

	viper.SetDefault("llm_server_productivity_metrics_enabled", false)

	viper.SetDefault("llm_server_followup_resume_v2_enabled", true)

	viper.SetDefault("llm_server_agent_integration_precheck_enabled", true)

	viper.SetDefault("llm_server_circuit_breaker_cooldown_seconds", 60)

	viper.SetDefault("llm_server_sync_dead_worker_messages", true)

	viper.SetDefault("llm_trace_enabled", false)

	// Memory Module defaults. LLM_MEMORY_MODULE_ENABLED is the single master
	// switch — when false the entire subsystem (writes, reads, event log) is
	// off, so an unchanged deployment sees zero memory behaviour. The
	// LLM_MEMORY_COMPOSE_ENABLED flag stays as a sub-master under the master
	// (only checked when MODULE is on) and defaults to true so flipping the
	// master alone is enough to turn the whole feature on; set it to false
	// to run shadow mode (write but don't inject). The per-layer flags
	// default to true and act as emergency kill-switches: once the master
	// is flipped on, every layer is active unless explicitly opted out.
	// Avoids the prior trap where turning the module on yielded no
	// observable effect because each per-layer write/read gate still
	// required its own opt-in.
	viper.SetDefault("llm_memory_module_enabled", true)
	viper.SetDefault("llm_memory_compose_enabled", true)
	// RAG projection defaults — flag OFF preserves pre-flag behaviour. The
	// timeout is per Compose read (Slice 2); the overfetch multiplier is how
	// many candidates the RAG query asks for relative to the target per-kind
	// cap (Slice 2). The projector-worker knobs govern the outbox drain loop
	// added in Slice 1: batch size = SKIP LOCKED LIMIT, interval = idle-tick
	// between drains, worker count = hash-shard fanout for per-row ordering.
	viper.SetDefault("llm_memory_rag_enabled", true)
	viper.SetDefault("llm_memory_rerank_enabled", false)
	viper.SetDefault("llm_memory_rerank_min_score", 0.8)
	viper.SetDefault("llm_kb_rerank_enabled", false)
	viper.SetDefault("llm_kb_title_sop_rule_enabled", true)
	viper.SetDefault("llm_kb_title_sop_words", DefaultKBTitleSOPWords)
	viper.SetDefault("llm_kb_title_sop_exclusions", DefaultKBTitleSOPExclusions)
	viper.SetDefault("llm_kb_rerank_min_score", 0.0)
	// Combined-score weights (similarity / relevancy / decay) and the post-rerank
	// filter threshold. Threshold defaults to 0 (off) so an unchanged deployment
	// filters nothing; weights emphasise query-match (similarity+relevancy) over
	// freshness (decay) and are renormalized per-row over whichever signals exist.
	viper.SetDefault("llm_memory_rerank_w_similarity", 0.35)
	viper.SetDefault("llm_memory_rerank_w_relevancy", 0.45)
	viper.SetDefault("llm_memory_rerank_w_decay", 0.20)
	viper.SetDefault("llm_memory_rerank_threshold", 0.6)
	viper.SetDefault("llm_memory_inject_enabled", false)
	viper.SetDefault("llm_memory_tools_enabled", false)
	viper.SetDefault("llm_memory_refs_in_answer", true)
	viper.SetDefault("llm_memory_saver_sources", "UserInvestigation,UserInvestigationCli,Investigation,InstantNotification")
	viper.SetDefault("llm_memory_prestep_enabled", false)
	viper.SetDefault("llm_server_notebook_v2_enabled", false)
	viper.SetDefault("llm_memory_prestep_timeout_seconds", 5)
	viper.SetDefault("llm_memory_rag_timeout_ms", 800)
	viper.SetDefault("llm_memory_rag_overfetch_multiplier", 3)
	viper.SetDefault("llm_memory_rag_projector_batch_size", 50)
	viper.SetDefault("llm_memory_rag_projector_interval_ms", 1000)
	viper.SetDefault("llm_memory_rag_projector_workers", 4)
	viper.SetDefault("llm_memory_layer_soul_enabled", true)
	viper.SetDefault("llm_memory_layer_preferences_enabled", true)
	viper.SetDefault("llm_memory_tenant_allowlist", "")
	viper.SetDefault("llm_memory_soul_max_tokens", 100)
	viper.SetDefault("llm_memory_prefs_max_tokens", 400)
	viper.SetDefault("llm_memory_cache_ttl_seconds", 300)
	viper.SetDefault("llm_memory_projection_workers", 4)

	viper.SetDefault("llm_memory_layer_patterns_enabled", true)
	viper.SetDefault("llm_memory_layer_decisions_enabled", true)
	viper.SetDefault("llm_memory_layer_collective_enabled", true)
	viper.SetDefault("llm_memory_patterns_max_tokens", 300)
	viper.SetDefault("llm_memory_patterns_per_kind_limit", 2)
	viper.SetDefault("llm_memory_decisions_max_tokens", 200)
	viper.SetDefault("llm_memory_collective_max_tokens", 300)

	viper.SetDefault("llm_memory_layer_session_enabled", true)
	viper.SetDefault("llm_memory_session_max_tokens", 400)
	viper.SetDefault("llm_memory_session_idle_minutes", 30)

	viper.SetDefault("llm_memory_maintenance_enabled", true)
	viper.SetDefault("llm_memory_maintenance_session_expire_schedule", "*/30 * * * *")
	viper.SetDefault("llm_memory_maintenance_preferences_schedule", "0 3 * * *")
	viper.SetDefault("llm_memory_maintenance_patterns_schedule", "0 4 * * *")
	viper.SetDefault("llm_memory_maintenance_events_rotate_schedule", "0 2 * * *")
	// 01:00 — ahead of the 02:00 rotate, so a partition is never created and
	// dropped within the same cycle.
	viper.SetDefault("llm_memory_maintenance_partition_schedule", "0 1 * * *")
	viper.SetDefault("llm_memory_events_partition_months_ahead", 3)
	viper.SetDefault("llm_memory_maintenance_soul_schedule", "0 6 * * 0")
	viper.SetDefault("llm_memory_maintenance_decisions_schedule", "0 7 * * 0")
	viper.SetDefault("llm_memory_maintenance_patterns_extract_schedule", "0 5 * * *")
	// RAG tombstone sweep — hourly on the hour. Small batches so a single
	// pass never floods rag-server; the partial index keeps the scan cheap.
	viper.SetDefault("llm_memory_maintenance_rag_sweep_schedule", "0 * * * *")
	viper.SetDefault("llm_memory_maintenance_rag_sweep_batch", 100)
	viper.SetDefault("llm_memory_maintenance_preferences_decay_days", 30)
	// Decay ladder: active -> fading (14d) -> stale (30d) -> retired (60d).
	// Must be strictly increasing; a shorter retire than stale would retire a
	// pattern before it can go stale.
	viper.SetDefault("llm_memory_maintenance_patterns_fading_days", 14)
	viper.SetDefault("llm_memory_maintenance_patterns_stale_days", 30)
	viper.SetDefault("llm_memory_maintenance_patterns_retire_days", 60)
	viper.SetDefault("llm_memory_maintenance_events_retention_days", 90)

	viper.SetDefault("llm_productivity_manual_baseline_minutes", 25)
	viper.SetDefault("llm_productivity_engineer_hourly_rate_usd", 30.0)

	// Watch (background-poll-and-notify) defaults. On by default (#42461): remediation waits run on watches, and polls
	// run as the person who set the watch up and only read. Turn off with LLM_SERVER_WATCH_ENABLED=false.
	viper.SetDefault("llm_server_watch_enabled", true)
	viper.SetDefault("llm_server_watch_dispatcher_interval_sec", 10)
	viper.SetDefault("llm_server_watch_worker_count", 10)
	viper.SetDefault("llm_server_watch_worker_queue_size", 50)
	viper.SetDefault("llm_server_watch_min_interval_sec", 30)
	// Default cap is 1h, lowered from 86400 (24h) to shrink the blast
	// radius of the static-admin context the watch poll runs under: an
	// off-boarded user / disabled account would otherwise keep driving
	// admin-scoped tool calls for a full day before the watch expires.
	// Ops can raise per-environment via LLM_SERVER_WATCH_MAX_DURATION_SEC
	// once the per-poll re-validation hook lands. Real watches today cap
	// at 600s (rollouts) / 1800s (jobs) / 3600s (stack ops) per the
	// shared async-completion prompt, so this is a generous ceiling.
	viper.SetDefault("llm_server_watch_max_duration_sec", 3600)
	viper.SetDefault("llm_server_watch_max_per_tenant", 20)
	// NudgeBee's own live watches per tenant (remediation waits), capped apart from a person's: about one per open
	// remediation follow-up.
	viper.SetDefault("llm_server_watch_max_origin_per_tenant", 500)
	// NudgeBee's own waits may run longer than a person's watch: a remediation hold lasts up to its rule's for: plus
	// a settling window, at most 2 hours.
	viper.SetDefault("llm_server_watch_max_origin_duration_sec", 7800)
	viper.SetDefault("llm_server_watch_max_failures", 3)
	// Matches WatchPollTimeoutSec deliberately: priming runs the SAME command a
	// real poll runs, so a budget below the poll budget means a command the
	// dispatcher considers healthy is classified "too slow to judge" at
	// registration. At the old 5s default that is what happened to
	// github_execute — a `gh` call against a bad repo blew the deadline, was
	// read as slow rather than broken, and the watch was registered anyway with
	// the agent telling the user it would report back. Verified live on
	// gke_nudgebee-dev before this was raised.
	viper.SetDefault("llm_server_watch_priming_poll_timeout_sec", 15)
	viper.SetDefault("llm_server_watch_submit_timeout_sec", 5)
	// Lowered from 60s — 60 was the LLM-judge worst case, not the typical
	// case. A bounded worker pool of 10 was being pinned for the full 60s
	// by a handful of slow kubectl / github / llm_judge polls, so other
	// tenants' watches got cascade-starved. Slow predicates needing more
	// budget should raise this per-tenant via env override rather than
	// inflict the worst case on everyone.
	viper.SetDefault("llm_server_watch_poll_timeout_sec", 15)
	// Bounds the terminal-state LLM summarizer. The summarize call runs
	// after MarkTerminal commits, so it is OK for it to fail (responder
	// falls back to the raw predicate summary); the timeout is here only
	// to prevent a stuck Gemini/Bedrock call from pinning a watch worker.
	viper.SetDefault("llm_server_watch_summarizer_timeout_sec", 30)
	viper.SetDefault("llm_server_watch_dispatch_batch_size", 100)
	viper.SetDefault("llm_server_watch_sql_source_enabled", false)
	viper.SetDefault("llm_server_watch_bypass_leader_election", false)

	// Local-dev prompt iteration. Unset by default — opt in via env.
	// PROMPTS_VERSION_<PROMPT_NAME> has no static default: it's read
	// dynamically per prompt name (see prompts/loader.go's forcedVersionFor).
	viper.SetDefault("prompts_version", "")

	viper.SetDefault("llm_server_scratchpad_summarization_enabled", true)
	viper.SetDefault("llm_server_scratchpad_max_observation_chars", 65536)
	viper.SetDefault("llm_server_scratchpad_summary_timeout_ms", 10000)
	viper.SetDefault("llm_server_preflight_max_message_bytes", 512*1024)
	viper.SetDefault("llm_server_tool_call_response_persist_max_chars", 65536)
	viper.SetDefault("llm_server_sub_agent_evidence_enabled", true)
	viper.SetDefault("llm_server_sub_agent_evidence_max_chars", 2048)
	viper.SetDefault("llm_server_scratchpad_compression_activation_fraction", 0.75)

	hostName, err := os.Hostname()
	if err != nil {
		slog.Error("Unable to get hostname", "error", err)
		hostName = "127.0.0.1"
	}

	viper.SetDefault("llm_server_name", hostName)
	viper.SetDefault("llm_server_scheduler_leader_eligible", "auto")

	err = viper.ReadInConfig()
	if err != nil {
		fmt.Println("Unable to read config file:", err)
		wd, _ := os.Getwd()
		fmt.Println("Current Workdir:", wd)
	}

	viper.AutomaticEnv()
	orchestratorThinkingLevelSet := configKeyExplicitlySet("llm_server_orchestrator_thinking_level")
	plannerEngineSet := configKeyExplicitlySet("llm_server_planner_engine")
	err = viper.Unmarshal(&Config)
	if err != nil {
		fmt.Println("Error unmarshalling config:", err)
	}
	Config.LlmServerOrchestratorThinkingLevel = resolveOrchestratorThinkingLevelConfig(
		Config.LlmServerOrchestratorThinkingLevel,
		orchestratorThinkingLevelSet,
	)

	Config.LlmServerPlannerEngine, err = resolvePlannerEngineConfig(
		Config.LlmServerPlannerEngine,
		plannerEngineSet,
	)
	if err != nil {
		panic(err.Error())
	}

	if err := Config.deriveCritiqueFlags(); err != nil {
		panic(err.Error())
	}

	if Config.OtelExporterOtlpEndpoint == "" {
		Config.OtelExporterOtlpEndpoint = "127.0.0.1:4317"
	}

	if Config.OtelExporterOtlpTracesEndpoint == "" {
		Config.OtelExporterOtlpTracesEndpoint = Config.OtelExporterOtlpEndpoint
	}

	if Config.OtelExporterOtlpMetricsEndpoint == "" {
		Config.OtelExporterOtlpMetricsEndpoint = Config.OtelExporterOtlpEndpoint
	}

	if Config.OtelExporter == "" {
		Config.OtelExporter = "noop"
	}
	if Config.OtelTracesExporter == "" {
		Config.OtelTracesExporter = Config.OtelExporter
	}
	if Config.OtelMetricsExporter == "" {
		Config.OtelMetricsExporter = Config.OtelExporter
	}

	// Tag workers running outside the cluster. Locality has to be part of the name:
	// a worker's nb_workers row is deleted once it stops, so by the time its
	// conversation messages look orphaned there is nothing left to join against —
	// this prefix is the only durable record of who owned them.
	if !IsInCluster() && !strings.HasPrefix(Config.ServerName, LocalWorkerNamePrefix) {
		Config.ServerName = LocalWorkerNamePrefix + Config.ServerName
	}

	if data, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
		namespace := strings.TrimSpace(string(data))
		if namespace != "" {
			Config.LlmServerCodeAgentNamespace = namespace
		}
	}
}

func configKeyExplicitlySet(key string) bool {
	if viper.InConfig(key) {
		return true
	}
	_, exists := os.LookupEnv(strings.ToUpper(key))
	return exists
}

func resolveOrchestratorThinkingLevelConfig(canonical string, canonicalSet bool) string {
	if canonicalSet {
		return canonical
	}
	return "medium"
}

// Critique modes for llm_critique_mode (see Config.CritiqueMode).
const (
	CritiqueModeOff          = "off"
	CritiqueModeAudit        = "audit"
	CritiqueModeGuided       = "guided"
	CritiqueModeContinuation = "continuation"
)

// deriveCritiqueFlags resolves CritiqueMode and sets the flags the critique code reads.
func (c *appConfig) deriveCritiqueFlags() error {
	mode, err := resolveCritiqueMode(c.CritiqueMode)
	if err != nil {
		return err
	}
	c.CritiqueMode = mode
	c.ClaimCritiqueFeedbackEnabled = mode != CritiqueModeOff
	c.ClaimCritiqueActionableFeedbackEnabled = mode == CritiqueModeGuided || mode == CritiqueModeContinuation
	c.CritiqueContinuationEnabled = mode == CritiqueModeContinuation
	return nil
}

// resolveCritiqueMode validates llm_critique_mode; empty means the default, continuation.
func resolveCritiqueMode(rawMode string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(rawMode))
	switch mode {
	case "":
		return CritiqueModeContinuation, nil
	case CritiqueModeOff, CritiqueModeAudit, CritiqueModeGuided, CritiqueModeContinuation:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid llm_critique_mode %q: supported values are %q, %q, %q, %q",
			rawMode, CritiqueModeOff, CritiqueModeAudit, CritiqueModeGuided, CritiqueModeContinuation)
	}
}

func resolvePlannerEngineConfig(rawEngine string, explicitlySet bool) (string, error) {
	if !explicitlySet || strings.TrimSpace(rawEngine) == "" {
		return "auto", nil
	}
	normalized := strings.ToLower(strings.TrimSpace(rawEngine))
	switch normalized {
	case "auto", "react3", "react4":
		return normalized, nil
	default:
		return "", fmt.Errorf("invalid llm_server_planner_engine %q: supported values are %q, %q, %q", rawEngine, "auto", "react3", "react4")
	}
}

// OrphanRecoveryHorizon bounds how stale an abandoned conversation may be and still
// be restarted. Shared by both recovery paths — the cluster's dead-worker query and
// the boot-time own-orphan sweep — so they cannot drift into disagreeing about what
// counts as abandoned. Past this point nobody is waiting for the answer, and
// resuming only spends LLM budget.
const OrphanRecoveryHorizon = 48 * time.Hour

// LocalWorkerNamePrefix marks a worker — and every conversation message it owns —
// as running outside the cluster. ':' is not legal in a hostname or a pod name, so
// the prefix can never collide with a real in-cluster worker.
const LocalWorkerNamePrefix = "local:"

// IsInCluster reports whether this process runs as a Kubernetes pod. The kubelet
// injects KUBERNETES_SERVICE_HOST into every container and it is never set on a
// developer machine.
func IsInCluster() bool {
	return os.Getenv("KUBERNETES_SERVICE_HOST") != ""
}

// IsSchedulerLeaderEligible reports whether this process may claim scheduler
// leadership. Physical locality (IsInCluster) and this policy are deliberately
// separate: forcing eligibility on a laptop lets a developer exercise leader jobs
// without also making the cluster treat that laptop's conversations as its own.
func IsSchedulerLeaderEligible() bool {
	// A local worker never leads the shared pool, whatever the override: it would
	// stop every leader job in the cluster for as long as it heartbeats. Testing
	// leader jobs on a laptop needs a private pool (LLM_SERVER_SERVICE_NAME).
	if IsLocalWorkerName(Config.ServerName) && SERVICE_NAME == DefaultServiceName {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(Config.SchedulerLeaderEligible)) {
	case "true":
		return true
	case "false":
		return false
	default:
		return IsInCluster()
	}
}

// IsLocalWorkerName reports whether a worker name belongs to a process running
// outside the cluster. The trailing checks cover rows written before
// LocalWorkerNamePrefix existed, which carry a bare hostname or loopback address.
func IsLocalWorkerName(name string) bool {
	return strings.HasPrefix(name, LocalWorkerNamePrefix) ||
		name == "localhost" || name == "127.0.0.1" || name == "0.0.0.0" || name == "::" ||
		strings.Contains(name, ".local")
}

const insecureJWTSecret = "default-jwt-secret"
const insecureRelaySecret = "default"

// CheckSecuritySecrets refuses an unset or publicly known default for the
// workspace JWT secret and the relay secret: a known default would let a
// caller mint valid workspace execution JWTs.
// LLM_SERVER_SECURITY_MODE=local (local dev) only warns.
//
// Call from main() at startup — not from init(), to avoid noise in test
// processes.
func CheckSecuritySecrets() error {
	var problems []string
	if Config.LlmServerJwtSecret == "" || Config.LlmServerJwtSecret == insecureJWTSecret {
		problems = append(problems, "LLM_SERVER_JWT_SECRET is unset or the public default")
	}
	if Config.RelayServerSecretKey == "" || Config.RelayServerSecretKey == insecureRelaySecret {
		problems = append(problems, "RELAY_SERVER_SECRET_KEY is unset or the public default")
	}
	if len(problems) == 0 {
		return nil
	}
	msg := strings.Join(problems, "; ")
	if Config.LlmServerSecurityMode == "local" {
		slog.Warn("config: insecure secrets — acceptable for local dev only", "problems", msg)
		return nil
	}
	return fmt.Errorf("config: %s; set them to strong random values (or LLM_SERVER_SECURITY_MODE=local for local dev)", msg)
}

// EffectivePIIBackend is shared by runtime routing and settings capabilities.
// Unknown values preserve the historical HTTP fallback; the configured default
// remains inprocess.
func EffectivePIIBackend() string {
	if strings.EqualFold(strings.TrimSpace(Config.LlmServerEgressFilterPIIBackend), "inprocess") {
		return "inprocess"
	}
	return "http"
}

// Defaults for the runbook title rule (llm_kb_title_sop_words, llm_kb_title_sop_exclusions). A
// title matches when it holds a word as a whole word and no exclusion phrase. The exclusions
// are phrases, not single words, so that "Helm Template Rendering Runbook" and "Elasticsearch
// Reindex Runbook" stay runbooks while "Runbook template" and "Runbook index" do not.
const (
	DefaultKBTitleSOPWords      = "runbook,run book,sop,playbook,standard operating procedure"
	DefaultKBTitleSOPExclusions = "runbook template,runbook templates,sop template,sop templates,playbook template,playbook templates," +
		"template runbook,template sop,template playbook,runbook index,runbooks index,sop index,playbook index,index of,table of contents," +
		"how to write,what is a runbook,what is an sop,what is sop,what is a playbook,postmortem,post-mortem,escalation policy," +
		"runbook home,runbook guidelines,runbook review process,sop review process,authoring standards"
)
