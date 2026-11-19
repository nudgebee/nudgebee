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

// SERVICE_NAME is the nb_workers worker_type. Local leader jobs need BOTH LLM_SERVER_SCHEDULER_LEADER_ELIGIBLE=true
// and LLM_SERVER_SERVICE_NAME=llm-server-<dev> (private pool); eligible alone is refused, name alone never wins.
var SERVICE_NAME = func() string {
	if v := os.Getenv("LLM_SERVER_SERVICE_NAME"); v != "" {
		return v
	}
	return DefaultServiceName
}()

// DefaultServiceName is the shared worker pool every cluster replica joins.
const DefaultServiceName = "llm-server"

// WorkspaceHTTPClientTimeout is every tool's HTTP timeout into a workspace pod; LlmServerWorkspaceCommandTimeout
// derives from it, so the two can't drift.
const WorkspaceHTTPClientTimeout = 60 * time.Second

// workspaceCommandTimeoutBuffer leaves room under the HTTP timeout for the pod's failure reply to arrive.
const workspaceCommandTimeoutBuffer = 2 * time.Second

type appConfig struct {
	Port string `mapstructure:"port"`

	// AI Assistant identity (white-labeling)
	AIAssistantName    string `mapstructure:"llm_server_ai_assistant_name"`
	AIAssistantCompany string `mapstructure:"llm_server_ai_assistant_company"`

	NudgebeeEncryptionKey string `mapstructure:"nudgebee_encryption_key"`
	// NudgebeeEncryptionKeyPrevious: optional second key Decrypt tries during key
	// rotation. Encrypt never uses it.
	NudgebeeEncryptionKeyPrevious string `mapstructure:"nudgebee_encryption_key_previous"`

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

	// PII detector: wrapper installs under LlmServerEgressFilterEnabled, but scrubbing is per-tenant opt-in
	// (tenant_config.pii_enabled, EffectivePIIEnabled). NER & timeout are the platform default tenants can override;
	// secrets stay with the secrets detector, so the PII scrub never sets scrub_secrets.
	LlmServerEgressFilterPIINerEnabled     bool `mapstructure:"llm_server_egressfilter_pii_ner_enabled"`
	LlmServerEgressFilterPIITimeoutSeconds int  `mapstructure:"llm_server_egressfilter_pii_timeout_seconds"`
	// PII scrubber outage policy: "detect" (default) -> scrubber down forwards RAW (fail-open); "enforce" -> error
	// (fail-closed, HIPAA/GDPR tenants). Unknown -> "detect", so a typo can't escalate a tenant to fail-closed.
	LlmServerEgressFilterPIIMode string `mapstructure:"llm_server_egressfilter_pii_mode"`
	// PII backend: "inprocess" (default) -> Go regex for EMAIL/PHONE, sub-ms, no NER (spaCy NER was ~0% precision on
	// ops text, #35439/#35440/#35446); "http" -> ml-k8s-server /scrub, adds PERSON/LOCATION at ~50-200ms.
	// Case-insensitive; unknown -> "http" so a typo can't drop coverage (TestScrubbedLLM_InProcessBackend_ConfigValueTolerance).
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

	// ENV counterparts of keys only a DB integration could set (resolveLLMAuthSettings, getLLMDisableThinking); DB still
	// beats ENV, so unset = old behaviour. LlmDisableThinking -> chat_template_kwargs enable_thinking=false (vLLM/Qwen3);
	// LlmProviderThinkingBudget is Gemini/Bedrock-Anthropic only.
	LlmDisableThinking        bool   `mapstructure:"llm_disable_thinking"`
	LlmAuthType               string `mapstructure:"llm_auth_type"` // "api_key" (default) or "oauth_client_credentials"
	LlmOAuthTokenURL          string `mapstructure:"llm_oauth_token_url"`
	LlmOAuthClientID          string `mapstructure:"llm_oauth_client_id"`
	LlmOAuthClientSecret      string `mapstructure:"llm_oauth_client_secret"`
	LlmOAuthScope             string `mapstructure:"llm_oauth_scope"`
	LlmExtraHeaders           string `mapstructure:"llm_extra_headers"`
	LlmProviderDeploymentName string `mapstructure:"llm_provider_deployment_name"` // Azure deployment when it differs from the model name
	LlmProviderApiStyle       string `mapstructure:"llm_provider_api_style"`       // Azure OpenAI wire style: v1 (default) or classic
	// Configured fallback, reference form only (e.g. "env:tier:summary"); the owned-slot form stays DB-only.
	LlmFallbackRefSource string `mapstructure:"llm_fallback_ref_source"`
	LlmFallbackRefModel  string `mapstructure:"llm_fallback_ref_model"`

	// LlmBedrockConverseEnabled sends Bedrock chat models through the Converse API (any model family, native tools,
	// cachePoint caching). Off: the per-family InvokeModel bodies. Imported nudgebee.* models keep their own path.
	LlmBedrockConverseEnabled bool `mapstructure:"llm_bedrock_converse_enabled"`

	// LlmThinkingLevelNativeEnabled sends the native thinking level, not a budget, for level-native models (Gemini 3):
	// googleai drops the level when a budget is set. Default ON: the budget doesn't bind (62.9k thinking vs 8k budget,
	// after #36172). false -> legacy budget.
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
	// LlmServerGeminiCacheStrategy for Global/Account-scope Gemini caches (#39633): "explicit" (rollback) always references
	// the CachedContent; "hybrid" (default) only while it covers >= LlmServerGeminiCacheHybridMinCoverage of the prompt,
	// else sends the full prompt so implicit prefix caching covers tool history.
	LlmServerGeminiCacheStrategy string `mapstructure:"llm_server_gemini_cache_strategy"`
	// LlmServerAnthropicSystemCacheTTL for Global/Account-scope system-prompt markers (#39633): "1h" (default, 2x write
	// cost) or "5m" (rollback). Conversation scope & tool-loop markers stay 5m.
	LlmServerAnthropicSystemCacheTTL string `mapstructure:"llm_server_anthropic_system_cache_ttl"`
	// LlmServerGeminiCacheHybridMinCoverage: min prompt-token share the CachedContent must cover under "hybrid". Default 0.65.
	LlmServerGeminiCacheHybridMinCoverage float64 `mapstructure:"llm_server_gemini_cache_hybrid_min_coverage"`

	// Observability log provider override escape hatch
	LLMServerLogProviderOverride string `mapstructure:"llm_server_log_provider_override"`

	// LlmServerLogValidateRequestEnabled: canonical log fetch names the mistyped label instead of returning empty. Default true.
	LlmServerLogValidateRequestEnabled bool `mapstructure:"llm_server_log_validate_request_enabled"`

	// LlmServerFetchLogsCountModeEnabled: a canonical log query may ask a backend with supports_log_count to count lines
	// instead of returning them. Default true; off takes the form out of the prompts and drops a well-formed `count` the model emits (a malformed one is an error either way).
	LlmServerFetchLogsCountModeEnabled bool `mapstructure:"llm_server_fetch_logs_count_mode_enabled"`

	// LlmServerTraceValidateRequestEnabled: trace counterpart of LlmServerLogValidateRequestEnabled. Default true.
	LlmServerTraceValidateRequestEnabled bool `mapstructure:"llm_server_trace_validate_request_enabled"`

	// Egressfilter master switch: false -> GetLLMModel returns the raw provider (no decorator, no metrics) and every
	// per-detector flag below is ignored.
	LlmServerEgressFilterEnabled bool `mapstructure:"llm_server_egressfilter_enabled"`
	// LlmServerTargetWriteAccess: a cross-account write needs write access on the target, not the conversation's account.
	// Off -> the conversation's account needs it too.
	LlmServerTargetWriteAccess bool `mapstructure:"llm_server_target_write_access"`

	// Secrets detector (needs LlmServerEgressFilterEnabled): mode "audit" logs & counts hits; "enforce" returns
	// EgressFilterError. Unknown -> "audit".
	LlmServerEgressFilterSecretsEnabled bool   `mapstructure:"llm_server_egressfilter_secrets_enabled"`
	LlmServerEgressFilterSecretsMode    string `mapstructure:"llm_server_egressfilter_secrets_mode"`

	// LlmServerEgressFilterToolOutputRedactEnabled redacts credentials in tool output while the secrets detector is on,
	// regardless of mode. See egressfilter.RedactToolOutput.
	LlmServerEgressFilterToolOutputRedactEnabled bool `mapstructure:"llm_server_egressfilter_tool_output_redact_enabled"`

	// LlmServerHistoryScrubMode runs the chat-history secret scrub (#43660, historyscrub package):
	// "off", "dry_run" (count what would be masked, change nothing) or "apply" (the default: dry run
	// first, then rewrite).
	LlmServerHistoryScrubMode string `mapstructure:"llm_server_history_scrub_mode"`

	// LlmServerToolApprovalPolicyEnabled (default true): tenant-admin rules can waive interactive confirmation; other safeguards stay.
	// With no rules for a tenant, behaviour is unchanged: every write still asks.
	LlmServerToolApprovalPolicyEnabled bool `mapstructure:"llm_server_tool_approval_policy_enabled"`

	// LlmServerEgressFilterAllowlist: comma-separated values never flagged (vendor doc samples like AKIAIOSFODNN7EXAMPLE),
	// else enforce blocks prompts quoting docs. Read once at startup.
	LlmServerEgressFilterAllowlist string `mapstructure:"llm_server_egressfilter_allowlist"`

	// LlmServerEgressFilterEntropyEnabled: platform fallback for high-entropy secret detection. Opt-in.
	LlmServerEgressFilterEntropyEnabled bool `mapstructure:"llm_server_egress_filter_entropy_enabled"`

	// LlmServerMaxIndividualCallTimeoutMinutes caps one LLM request so a stalled provider can't hang it.
	LlmServerMaxIndividualCallTimeoutMinutes int `mapstructure:"llm_server_max_individual_call_timeout_minutes"`

	// Default TTFT timeout, only for providers with LLM_PROVIDER_TTFT_TIMEOUT_ENABLED_<PROVIDER>=true and no per-provider
	// override (getLLMTTFTTimeout). No first token in time -> cancel & retry the same model.
	LlmProviderTTFTTimeoutSeconds int `mapstructure:"llm_provider_ttft_timeout_seconds"`

	// Thinking delays the first token (p95 ~6s at <1k thinking tokens, ~264s at 8k+), so the TTFT deadline adds
	// budget/this many seconds, capped at LlmProviderTTFTTimeoutMaxSeconds. 100 is >2.4x under the observed 250-400 tok/s;
	// 0 -> flat deadline.
	LlmProviderTTFTThinkingTokensPerSec int `mapstructure:"llm_provider_ttft_thinking_tokens_per_sec"`

	// Cap on the thinking-adjusted TTFT deadline; also used for uncapped thinking (budget -1).
	LlmProviderTTFTTimeoutMaxSeconds int `mapstructure:"llm_provider_ttft_timeout_max_seconds"`

	// Sustained-gen floor: cancels & retries a call whose TOTAL duration exceeds it, even mid-stream. Gated like TTFT
	// (LLM_PROVIDER_SUSTAINED_GEN_TIMEOUT_ENABLED_<PROVIDER>). Real deadline = sustainedGenDeadlineSeconds, layered over TTFT.
	LlmProviderSustainedGenTimeoutSeconds int `mapstructure:"llm_provider_sustained_gen_timeout_seconds"`

	// Headroom over max(TTFT deadline, sustained-gen floor) so TTFT always fires first (PR #36332).
	LlmProviderSustainedGenHeadroomSeconds int `mapstructure:"llm_provider_sustained_gen_headroom_seconds"`

	// LlmServerGlobalRetryBudgetMinutes caps one agent step incl. retries, so a step can't eat the request budget.
	LlmServerGlobalRetryBudgetMinutes int `mapstructure:"llm_server_global_retry_budget_minutes"`

	// Lite model for summarization/fast tasks
	LlmModelLite string `mapstructure:"llm_model_lite_name"`

	// Agent specific configs
	LLMServerAgentMaxParallel                int `mapstructure:"llm_server_agent_max_parallel"`
	LLMServerAgentReActMaxIterations         int `mapstructure:"llm_server_agent_react_max_iterations"`
	LLMServerAgentReActSubAgentMaxIterations int `mapstructure:"llm_server_agent_react_sub_agent_max_iterations"`

	// LlmServerToolReportedFailureMode: "log" only logs/counts an opted-in tool's "would fail" (status unchanged); "off"
	// also stops the api-server RPC shape log. That log is a temporary baseline for #40545; drop both once tools enforce.
	LlmServerToolReportedFailureMode string `mapstructure:"llm_server_tool_reported_failure_mode"`
	// LlmServerToolReportedFailureEnforceTools: tools whose self-reported failure is recorded as failed (remove to roll back).
	// Before listing a WRITE tool: a recorded approval for the same input is honoured again -> the planner may retry it.
	LlmServerToolReportedFailureEnforceTools string `mapstructure:"llm_server_tool_reported_failure_enforce_tools"`

	// LlmServerCliPipelineStatusEnabled: a gh/glab pipeline exits non-zero if its first stage failed (a shell reports only
	// the last, so `gh … | grep` looked successful). Off -> commands sent as written.
	LlmServerCliPipelineStatusEnabled bool `mapstructure:"llm_server_cli_pipeline_status_enabled"`

	// LlmServerNoProgressBrakeEnabled: after N iterations with no new information (empty, failed, duplicate), stop and
	// answer with what's gathered. Off by default (A/B). See INVESTIGATION_WASTE_ANALYSIS.md.
	LlmServerNoProgressBrakeEnabled           bool `mapstructure:"llm_server_no_progress_brake_enabled"`
	LlmServerNoProgressBrakeThreshold         int  `mapstructure:"llm_server_no_progress_brake_threshold"`
	LLMServerAgentPromqlMaxIterations         int  `mapstructure:"llm_server_agent_promql_max_iterations"`
	LLMServerAgentObservabilityMaxIterations  int  `mapstructure:"llm_server_agent_observability_max_iterations"`
	LLMServerAgentObservabilityTimeoutSeconds int  `mapstructure:"llm_server_agent_observability_timeout_seconds"`
	// LlmServerFetchLogsWallClockTimeoutSeconds caps FetchLogsAgent.Execute end to end, so a stall (one hung 6520s,
	// 2026-08-05) returns an error. 0 -> 300s (~2.5x the ~116s p100).
	LlmServerFetchLogsWallClockTimeoutSeconds int `mapstructure:"llm_server_fetch_logs_wall_clock_timeout_seconds"`
	// LlmServerAgentPromqlCacheTTLMinutes: PromQL result cache TTL.
	LlmServerAgentPromqlCacheTTLMinutes int `mapstructure:"llm_server_agent_promql_metrics_cache_ttl_minutes"`
	// LlmServerLlmConfigCacheTTLMinutes: LLM integration config cache TTL. API saves invalidate it, so this only bounds
	// staleness from direct DB edits. 0 disables the caches.
	LlmServerLlmConfigCacheTTLMinutes int `mapstructure:"llm_server_llm_config_cache_ttl_minutes"`
	// LlmServerAgentSeriesMatchCacheTTLMinutes: metrics_series_match cache TTL (30m; series change far slower than values).
	LlmServerAgentSeriesMatchCacheTTLMinutes    int `mapstructure:"llm_server_agent_series_match_cache_ttl_minutes"`
	LlmServerAgentPromqlMaxToolRespChars        int `mapstructure:"llm_server_agent_promql_max_tool_response_chars"`
	LlmServerAgentPrometheusMaxInlineDataPoints int `mapstructure:"llm_server_agent_prometheus_max_inline_data_points"`
	LLMServerAgentMaxLogLines                   int `mapstructure:"llm_server_agent_max_loglines"`
	// Dev-only: "jaeger", "chronosphere", … bypasses per-account trace provider routing on v2. Empty -> account default.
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
	// LlmServerAgentAccountPromptMaxBytes caps the account GlobalContext sent to custom-planner LLM calls;
	// llm_server_max_gc_bytes caps what's stored at upload.
	LlmServerAgentAccountPromptMaxBytes int `mapstructure:"llm_server_agent_account_prompt_max_bytes"`
	LlmServerMaxSkillContentLength      int `mapstructure:"llm_server_max_skill_content_length"`
	// LlmServerKBPrestepTimeoutSeconds bounds the pre-step RAG call (short on purpose: ReAct agents can still search;
	// custom planners can't). <= 0 -> default.
	LlmServerKBPrestepTimeoutSeconds int `mapstructure:"llm_server_kb_prestep_timeout_seconds"`
	// LlmServerToolSchemaValidationTools: tools whose InputSchema is authoritative -> rendered into AVAILABLE TOOLS
	// (renderInputSchema) AND enforced pre-execution (#31271). One list for both: a shown schema must be enforced.
	// Per-tool because most schemas don't match their Call() yet; reconcile first, then add. Empty = none, "*" = all.
	LlmServerToolSchemaValidationTools string `mapstructure:"llm_server_tool_schema_validation_tools"`
	// LlmServerMaxToolOutputLen caps a successful tool response before cache/DB/scratchpad. 0 disables.
	LlmServerMaxToolOutputLen int `mapstructure:"llm_server_max_tool_output_len"`
	// LlmServerMaxToolErrorOutputLen: lower cap for failed responses (repetitive stack traces). 0 disables.
	LlmServerMaxToolErrorOutputLen int `mapstructure:"llm_server_max_tool_error_output_len"`
	// LlmServerSaveTruncatedToolOutput saves the full cut response to a workspace file & names it in the reply.
	// Default true.
	LlmServerSaveTruncatedToolOutput bool `mapstructure:"llm_server_save_truncated_tool_output"`
	// LlmServerWorkspaceNbctlEnabled: nbctl in the workspace fetches metrics & logs via llm-server (#40463): proxy route,
	// per-command env & prompt hints. Off (experimental).
	LlmServerWorkspaceNbctlEnabled bool `mapstructure:"llm_server_workspace_nbctl_enabled"`
	// LlmServerWorkspaceScmEnabled keeps GitHub/GitLab tokens out of the workspace (#41852): gh/glab get a per-command
	// token for the proxy's TLS port, which adds the real one. Also starts that listener. Off until verified on dev.
	LlmServerWorkspaceScmEnabled bool `mapstructure:"llm_server_workspace_scm_enabled"`
	// LlmServerWorkspaceProxyTLSPort: workspace proxy TLS port for gh/glab, which need their own https host.
	LlmServerWorkspaceProxyTLSPort int `mapstructure:"llm_server_workspace_proxy_tls_port"`
	// LlmServerWorkspaceProxyTLSHost: host[:port] for gh/glab. Empty -> LlmServerUrl's host + the TLS port.
	LlmServerWorkspaceProxyTLSHost string `mapstructure:"llm_server_workspace_proxy_tls_host"`
	// LlmServerWorkspaceNbctlMaxRequests caps proxied nbctl requests per shell command (per token, per replica).
	LlmServerWorkspaceNbctlMaxRequests int `mapstructure:"llm_server_workspace_nbctl_max_requests"`

	// Image attachment support
	LlmServerImageMaxPerMessage int     `mapstructure:"llm_server_image_max_per_message"`
	LlmServerImageMaxSizeMB     float64 `mapstructure:"llm_server_image_max_size_mb"`

	ServerName string `mapstructure:"llm_server_name"`
	// SchedulerLeaderEligible: "auto" (default) = in-cluster only; "true"/"false" force it. The election has no
	// preemption, so a laptop that wins it silently stops every leader job in the cluster.
	SchedulerLeaderEligible string `mapstructure:"llm_server_scheduler_leader_eligible"`
	// ServerHeartBeatFrequncySecond: heartbeat interval.
	ServerHeartBeatFrequncySecond int `mapstructure:"server_heartbeat_frequency_second"`
	// ServerHeartBeatTimeoutSecond: no heartbeat for this long -> worker is dead.
	ServerHeartBeatTimeoutSecond int `mapstructure:"server_heartbeat_timeout_second"`

	CloudCollectorServerUrl   string `mapstructure:"cloud_collector_server_url"`
	CloudCollectorServerToken string `mapstructure:"cloud_collector_server_token"`
	// CloudCollectorRequestTimeoutSeconds caps one cloud CLI call to cloud-collector (#43421).
	// Above cloud-collector's own 130s request limit, below the workspace shim's 150s wait. 0 disables.
	CloudCollectorRequestTimeoutSeconds int `mapstructure:"llm_server_cloud_collector_request_timeout_seconds"`

	RabbitMqUsername string `mapstructure:"rabbit_mq_username"`
	RabbitMqPassword string `mapstructure:"rabbit_mq_password"`
	RabbitMqHost     string `mapstructure:"rabbit_mq_host"`
	RabbitMqPort     int    `mapstructure:"rabbit_mq_port"`

	RabbitMqTroubleshootExchange    string `mapstructure:"rabbit_mq_troubleshoot_exchange"`
	RabbitMqTroubleshootQueue       string `mapstructure:"rabbit_mq_troubleshoot_queue"`
	LlmServerMqTroubleshootExchange string `mapstructure:"llm_server_mq_troubleshoot_exchange"`
	LlmServerMqTroubleshootQueue    string `mapstructure:"llm_server_mq_troubleshoot_queue"`

	// Investigation completion, published when a troubleshoot request carries a task_token (suspended runbook activity).
	RabbitMqEventInvestigateCompletedExchange   string `mapstructure:"rabbit_mq_event_investigate_completed_exchange"`
	RabbitMqEventInvestigateCompletedRoutingKey string `mapstructure:"rabbit_mq_event_investigate_completed_routing_key"`
	// Task queue for one-replica work from other services ({type, keys, sender}). Must match services-server's defaults.
	RabbitMqLlmServerTasksExchange string `mapstructure:"rabbit_mq_llm_server_tasks_exchange"`
	RabbitMqLlmServerTasksQueue    string `mapstructure:"rabbit_mq_llm_server_tasks_queue"`
	// Memory maintenance: the leader publishes one task per user; every replica takes tasks from this queue.
	RabbitMqMemoryMaintenanceQueue string `mapstructure:"rabbit_mq_memory_maintenance_queue"`
	// MemoryMaintenanceConcurrency is how many memory-maintenance users each replica works on at once.
	MemoryMaintenanceConcurrency int `mapstructure:"llm_memory_maintenance_concurrency"`

	// notifications-server's exchange, shared with api-server & cloud-collector. Must match api-server's defaults, else
	// the weekly digest silently goes nowhere.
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
	// EventAnalysisFreshnessHours: max age at which a COMPLETED analysis is reused for another event with its fingerprint;
	// older -> fresh run on current telemetry. Default 24h (was 0 in #35786, where the check never ran); 0 = reuse forever.
	// Cost: one run per fingerprint per window, ~a few hundred extra runs/day measured.
	EventAnalysisFreshnessHours int `mapstructure:"llm_server_event_analysis_freshness_hours"`
	SyncDeadWorkerCount         int `mapstructure:"llm_server_sync_dead_worker_count"`
	SyncDeadQueueSize           int `mapstructure:"llm_server_sync_dead_queue_size"`
	// AsyncApiTimeoutSeconds caps an async API request.
	AsyncApiTimeoutSeconds int `mapstructure:"llm_server_async_api_timeout_seconds"`
	// AsyncOperationTimeoutSeconds caps one async background operation.
	AsyncOperationTimeoutSeconds int `mapstructure:"llm_server_async_operation_timeout_seconds"`
	// AnswerConfidenceTaskTimeoutSeconds bounds the grading task (incl. its LLM call); AsyncOperationTimeoutSeconds is
	// only pool admission and too short. <= 0 -> default.
	AnswerConfidenceTaskTimeoutSeconds int  `mapstructure:"llm_server_answer_confidence_task_timeout_seconds"`
	AsyncPlanExecutionWorkerCount      int  `mapstructure:"llm_server_async_plan_execution_worker_count"`
	AsyncRefWorkerCount                int  `mapstructure:"llm_server_async_ref_worker_count"`
	PlannerParallelExecEnabled         bool `mapstructure:"llm_server_planner_parallel_exec_enabled"`

	// WriteCardReviewEnabled turns on the assistant's assessment on a write's approval card (what
	// the change affects and how to undo it): one extra LLM call per card raised.
	WriteCardReviewEnabled bool `mapstructure:"llm_server_write_card_review_enabled"`
	// WriteCardReviewTimeoutSeconds bounds that call; past it the card is raised without the
	// assessment. <= 0 -> default.
	WriteCardReviewTimeoutSeconds int `mapstructure:"llm_server_write_card_review_timeout_seconds"`

	// DropExtraAgentMentions: "@a @b q" -> "@b q" (false, default) or "q" (true). Routing always uses the first mention.
	DropExtraAgentMentions bool `mapstructure:"llm_server_drop_extra_agent_mentions"`

	LlmServerCodeAgentImage           string `mapstructure:"llm_server_agent_codeagent_image"`
	LlmServerCodeAgentNamespace       string `mapstructure:"llm_server_agent_codeagent_namespace"`
	LlmServerCodeAgentSecret          string `mapstructure:"llm_server_agent_codeagent_secret"`
	LlmServerCodeAgentImagePullSecret string `mapstructure:"llm_server_agent_codeagent_image_pull_secret"`
	// LlmServerCodeAgentExtraEnv: comma-separated KEY=VALUE added to workspace pod env (code-analysis flags, e.g.
	// AGENT_HARNESS_VERIFY=true) without a rebuild. Applies when a pod is (re)created.
	LlmServerCodeAgentExtraEnv   string `mapstructure:"llm_server_agent_codeagent_extra_env"`
	LlmServerSearchAgentProvider string `mapstructure:"llm_server_agent_search_provider"`
	LlmServerSerperApiKey        string `mapstructure:"serper_api_key"`
	LlmServerJinaApiKey          string `mapstructure:"jina_api_key"`

	// LlmServerWorkspaceKubeconfigPath: kubeconfig for the workspace pod (local dev, remote cluster). Empty -> in-cluster,
	// $KUBECONFIG, ~/.kube/config.
	LlmServerWorkspaceKubeconfigPath string `mapstructure:"llm_server_workspace_kubeconfig_path"`
	// LlmServerWorkspaceKubeContext: context in that kubeconfig (ignored in-cluster).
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
	// LlmServerWorkspaceCommandTimeout -> pod SERVER_WRITE_TIMEOUT, the per-command deadline (minus 2s). Default 58s =
	// WorkspaceHTTPClientTimeout - workspaceCommandTimeoutBuffer; above ~60s the caller has already given up.
	LlmServerWorkspaceCommandTimeout string `mapstructure:"llm_server_workspace_command_timeout"`

	// LlmServerKnowledgeWorkspaceEnabled enables exact document materialization and selective reads.
	LlmServerKnowledgeWorkspaceEnabled bool `mapstructure:"llm_server_knowledge_workspace_enabled"`

	// LlmServerKnowledgeReadBytes caps the text one load_skills read returns; longer documents continue with start_byte.
	LlmServerKnowledgeReadBytes int `mapstructure:"llm_server_knowledge_read_bytes"`
	// LlmServerMaxKBSizeBytes caps a saved PDF knowledge base (base64); the UI reads it through ai_get_kb_limits.
	LlmServerMaxKBSizeBytes int `mapstructure:"llm_server_max_kb_size_bytes"`
	// LlmServerMaxSkillSizeBytes caps a saved text, JSON, CSV or XML knowledge base; the UI reads it through ai_get_kb_limits.
	LlmServerMaxSkillSizeBytes int `mapstructure:"llm_server_max_skill_size_bytes"`
	// LlmServerFsEvidenceRecallEnabled: a compressed observation points at the workspace file the tool saved, so the model
	// greps it instead of re-running the tool; also feeds the evidence index. Default true (~95% bounded). Render-only, no
	// backfill to flip. See WORKSPACE_FS_EVIDENCE_RECALL_SPEC.md.
	LlmServerFsEvidenceRecallEnabled bool `mapstructure:"llm_server_fs_evidence_recall_enabled"`
	// LlmServerEventEvidenceOverflowThreshold: get_event_evidence offloads responses above this many bytes to a workspace
	// file. Configurable so prod can tune or disable the extra round-trip without a revert. Default 2000.
	LlmServerEventEvidenceOverflowThreshold int `mapstructure:"llm_server_event_evidence_overflow_threshold"`
	// K8sOrchestratorMode: "lean" (default) | "native" (kubectl-first, no cloud sub-agents); unknown -> lean.
	// Boot-time. Cloud orchestrators are lean-only since #32503.
	K8sOrchestratorMode string `mapstructure:"llm_server_k8s_orchestrator_mode"`
	// OrchestratorGroundingEnabled: top-level orchestrators establish scope from context, clarify real ambiguity, and treat
	// an asserted symptom as a claim. Default on.
	OrchestratorGroundingEnabled bool `mapstructure:"llm_orchestrator_grounding_enabled"`
	// ClaimCritiqueFeedbackEnabled lets captured claim gaps use the existing refinement budget.
	// Derived from CritiqueMode (not off); not set directly.
	ClaimCritiqueFeedbackEnabled bool `mapstructure:"-"`
	// ClaimCritiqueActionableFeedbackEnabled: on rejection, a guidance call explains each weak claim, an alternative & one
	// check (#39803). Derived from CritiqueMode (guided|continuation).
	ClaimCritiqueActionableFeedbackEnabled bool `mapstructure:"-"`
	// CritiqueMode (llm_critique_mode): off | audit (+claim audit) | guided (+guidance) | continuation (default; guided, sent
	// as continuations of the ReAct4 request for cache reuse, standalone on failure & ReAct3). Sets the three derived flags.
	CritiqueMode string `mapstructure:"llm_critique_mode"`
	// ClaimCritiqueTimeoutSeconds: per claim-review call. 0 -> 60s; clamped to 10-120s.
	ClaimCritiqueTimeoutSeconds int `mapstructure:"llm_claim_critique_timeout_seconds"`
	// CritiqueContinuationEnabled is derived from CritiqueMode (continuation); not set directly.
	CritiqueContinuationEnabled bool `mapstructure:"-"`
	// PremiseVerificationEnabled: the critiquer makes the agent verify a user-asserted symptom; disproved -> "not
	// occurring" is accepted, unconfirmable -> "cannot confirm", never an RCA on it. Default on.

	PremiseVerificationEnabled bool `mapstructure:"llm_premise_verification_enabled"`
	// TraceAgentV2Enabled: provider-independent traces agent (TracesDefaultAgentV2). Default false.
	TraceAgentV2Enabled                    bool   `mapstructure:"llm_server_trace_agent_v2_enabled"`
	LlmServerWorkspacePort                 int    `mapstructure:"llm_server_workspace_port"`
	LlmServerWorkspaceLocalUrl             string `mapstructure:"llm_server_workspace_local_url"`
	LlmServerWorkspaceLocalToken           string `mapstructure:"llm_server_workspace_local_token"`
	LlmServerWorkspaceFileMaxDownloadBytes int    `mapstructure:"llm_server_workspace_file_max_download_bytes"`

	NotificationServerUrl   string `mapstructure:"notification_service_url"`
	NotificationServerToken string `mapstructure:"notification_server_token"`
	TicketServerUrl         string `mapstructure:"ticket_server_url"`

	LlmServerSecurityMode string `mapstructure:"llm_server_security_mode"`

	// LlmServerRelayCommandExecutionTimeoutSeconds caps one relay command.
	LlmServerRelayCommandExecutionTimeoutSeconds int `mapstructure:"llm_server_relay_command_execution_timeout_seconds"`
	// LlmServerRelayPodExecutionTimeoutSeconds caps one relay pod operation.
	LlmServerRelayPodExecutionTimeoutSeconds int `mapstructure:"llm_server_relay_pod_execution_timeout_seconds"`
	// LlmServerRelayMaxOutputBytes caps relayed output; larger -> error telling the model to narrow (#42521). 0 disables.
	LlmServerRelayMaxOutputBytes int64 `mapstructure:"llm_server_relay_max_output_bytes"`
	// LlmServerMCPDiscoveryTimeoutSeconds caps MCP tools/list.
	LlmServerMCPDiscoveryTimeoutSeconds int `mapstructure:"llm_server_mcp_discovery_timeout_seconds"`
	// LlmServerMCPExecutionTimeoutSeconds caps MCP tools/call.
	LlmServerMCPExecutionTimeoutSeconds int `mapstructure:"llm_server_mcp_execution_timeout_seconds"`
	// LlmServerToolCircuitBreakerEnabled: per-tool circuit breaker; off -> IsHealthy always true. Default off.
	LlmServerToolCircuitBreakerEnabled bool `mapstructure:"llm_server_tool_circuit_breaker_enabled"`
	// LlmServerToolCircuitBreakerFailureThreshold: consecutive infra failures before the circuit opens for tools with
	// CircuitBreakerKeyer (MCP, custom containers). <= 0 -> 3.
	LlmServerToolCircuitBreakerFailureThreshold int `mapstructure:"llm_server_tool_circuit_breaker_failure_threshold"`
	// LlmServerToolCircuitBreakerCooldownSeconds: open time before a probe. 0 -> 60s.
	LlmServerToolCircuitBreakerCooldownSeconds int `mapstructure:"llm_server_tool_circuit_breaker_cooldown_seconds"`

	LlmServerLlmRetryAttempts int `mapstructure:"llm_server_llm_retry_attempts"`
	// LlmServerLlmInitialBackoffSeconds: first LLM retry backoff.
	LlmServerLlmInitialBackoffSeconds int `mapstructure:"llm_server_llm_initial_backoff_seconds"`

	// LlmHFEnableThinking: false (default) sends chat_template_kwargs.enable_thinking=false to HF/vLLM; true only for a
	// vLLM thinking model used on reasoning-tier work.
	LlmHFEnableThinking bool `mapstructure:"llm_hf_enable_thinking"`

	LlmServerMaxConcurrentLlmCalls int `mapstructure:"llm_server_max_concurrent_llm_calls"`

	SecurityContextRetryAttempts int `mapstructure:"security_context_retry_attempts"`
	// SecurityContextInitialBackoffSeconds: first security-context retry backoff.
	SecurityContextInitialBackoffSeconds int `mapstructure:"security_context_initial_backoff_seconds"`

	SummarizationWorkers   int `mapstructure:"llm_server_summarization_workers"`
	SummarizationQueueSize int `mapstructure:"llm_server_summarization_queue_size"`
	// KBSyncIntervalMinutes: knowledge base sync interval.
	KBSyncIntervalMinutes int `mapstructure:"kb_sync_interval_minutes"`
	// KBProcessingStaleMinutes: an integration KB 'processing' longer than this -> 'error'. Keep well above the longest scrape.
	KBProcessingStaleMinutes int `mapstructure:"kb_processing_stale_minutes"`

	CacheProvider string `mapstructure:"cache_provider"`
	// CacheExpirationMinutes: general cache TTL.
	CacheExpirationMinutes int `mapstructure:"cache_expiration_minutes"`
	// CacheToolConfigExpirationMin: tool config cache TTL.
	CacheToolConfigExpirationMin int    `mapstructure:"cache_tool_config_expiration_minutes"`
	CacheInMemorySizeMb          int    `mapstructure:"cache_inmemory_size_mb"`
	CacheInMemoryMaxEntries      int    `mapstructure:"cache_inmemory_max_entries"`
	CacheRedisUserName           string `mapstructure:"redis_user_name"`
	CacheRedisUserPassword       string `mapstructure:"redis_user_password"`
	CacheRedisServerHost         string `mapstructure:"redis_server_host"`
	CacheRedisServerPort         int    `mapstructure:"redis_server_port"`

	// Feature flags
	// FeatureConversationTargetVisibilityEnabled hides a Nubi conversation from
	// an account-scoped reader (not its owner) when it touched an account or
	// integration that reader cannot read (llm_conversation_targets). Same flag as
	// api-server's. Tenant-wide readers are unaffected. Default off.
	FeatureConversationTargetVisibilityEnabled bool `mapstructure:"feature_conversation_target_visibility_enabled"`
	RemediationAgentEnabled                    bool `mapstructure:"remediation_agent_enabled"`
	// RemediationFollowupMaxRuns: plans per alert per 24h whose runs get a follow-up & new proposal
	// (api/remediation_followup.go); past it the follow-up only says a person must decide. <= 0 = no cap.
	RemediationFollowupMaxRuns      int  `mapstructure:"llm_server_remediation_followup_max_runs"`
	LlmSummarizationParallelEnabled bool `mapstructure:"llm_server_summarization_parallel_enabled"`
	// LlmServerPreflightMaxMessageBytes: per-message hard truncation before every LLM call. 0 -> 1.5 MB; -1 disables.
	LlmServerPreflightMaxMessageBytes       int  `mapstructure:"llm_server_preflight_max_message_bytes"`
	ConversationContextEnabled              bool `mapstructure:"conversation_context_enabled"`
	EnableLLMReferenceTitleGeneration       bool `mapstructure:"enable_llm_reference_title_generation"`
	SlackCompactResponse                    bool `mapstructure:"llm_server_slack_compact_response"`
	LlmConfigAutoSelectionEnabled           bool `mapstructure:"llm_config_auto_selection_enabled"`
	LlmConfigAutoSelectionContextSteps      int  `mapstructure:"llm_config_auto_selection_context_steps"`
	LlmConfigAutoSelectionMaxObservationLen int  `mapstructure:"llm_config_auto_selection_max_observation_length"`
	ConversationHistoryWindowSize           int  `mapstructure:"conversation_history_window_size"`
	EnableLLMMetricsFiltering               bool `mapstructure:"enable_llm_metrics_filtering"`
	// DistillationRedistillInterval: turns between context redistillations.
	DistillationRedistillInterval int `mapstructure:"distillation_redistill_interval"`
	// LlmServerSDGGroundingContractEnabled: critiquer Rule 8 rejects service-dependency claims with no evidence of any
	// kind (SDG, ConfigMap, log, endpoint). Off; enable per env after watching SDG_no_data_rate.
	LlmServerSDGGroundingContractEnabled bool `mapstructure:"llm_server_sdg_grounding_contract_enabled"`
	// LlmServerPlannerEngine: "auto" (default; ReAct4 if native tool calling is supported, else ReAct3) | react3 | react4.
	LlmServerPlannerEngine string `mapstructure:"llm_server_planner_engine"`
	// NotebookV2Enabled: ReAct4 top-level built-in agents use the structured update_notebook_v2 plan, and finishing with
	// open steps sends the answer back. On by default since 2026-11-19 (on in dev/test since 2026-10-21). Spec: #41443.
	NotebookV2Enabled bool `mapstructure:"llm_server_notebook_v2_enabled"`
	// LlmServerThinkToolEnabled: `think` tool for the six orchestrators. Off since 2026-07-12: 88% of calls were
	// narration (#33080) and none changed the next action. Delete the tool if signal stays flat.
	LlmServerThinkToolEnabled bool `mapstructure:"llm_server_think_tool_enabled"`
	// LlmServerMCPToolsOnDemandEnabled: orchestrators and FinOps list MCP integrations and find tools via search_tools
	// instead of declaring all every round (#41585, #43424). Rollback LLM_SERVER_MCP_TOOLS_ON_DEMAND_ENABLED=false.
	LlmServerMCPToolsOnDemandEnabled bool `mapstructure:"llm_server_mcp_tools_on_demand_enabled"`
	// LlmServerOrchestratorQueryModelDownshiftEnabled: top-level plain-retrieval turns on Reasoning-tier orchestrators run
	// on Summary tier. Same signal as the lean prompt (promptVariantForRequest), so tier, prompt & cache slot agree;
	// investigations & sub-agents unaffected. Off (dark) until validated.
	LlmServerOrchestratorQueryModelDownshiftEnabled bool `mapstructure:"llm_server_orchestrator_query_model_downshift_enabled"`
	// LlmServerOrchestratorThinkingLevel: thinking level for ReAct3/4 direction-setting calls (first plan, post-critique).
	// Elevate-only, never lowers the dynamic level. Empty disables.
	LlmServerOrchestratorThinkingLevel string `mapstructure:"llm_server_orchestrator_thinking_level"`
	// KGGetNodeEnabled: kg_get_node tool on service_dependency_graph. Default off.
	KGGetNodeEnabled bool `mapstructure:"llm_server_kg_get_node_enabled"`
	// LlmServerSkillSelectionTopK > 0: at top level keep only the K KBs (incl. inherited) that best match the question,
	// for both eager-inline and <skill-lists>/load_skills; carried to sub-agents. 0 = show all.
	LlmServerSkillSelectionTopK int `mapstructure:"llm_server_skill_selection_top_k"`

	// Scratchpad summarization: LLM-summarize older observations instead of cutting them to 100 bytes.
	LlmServerScratchpadSummarizationEnabled bool `mapstructure:"llm_server_scratchpad_summarization_enabled"`
	// LlmServerScratchpadSummaryMaxLen: char cap per observation summary.
	LlmServerScratchpadSummaryMaxLen int `mapstructure:"llm_server_scratchpad_summary_max_len"`
	// LlmServerScratchpadSummaryMinBytes: smaller observations are truncated, not summarized (not worth the call).
	LlmServerScratchpadSummaryMinBytes int `mapstructure:"llm_server_scratchpad_summary_min_bytes"`
	// LlmServerScratchpadSummaryTimeoutMs: per-summary timeout; on timeout -> truncation.
	LlmServerScratchpadSummaryTimeoutMs int `mapstructure:"llm_server_scratchpad_summary_timeout_ms"`
	// LlmServerScratchpadMaxObservationChars: hard per-observation cap (middle-truncated). Separate from
	// llm_config_auto_selection_max_observation_length (500, auto-selection only). Default 65536, min 4096.
	LlmServerScratchpadMaxObservationChars int `mapstructure:"llm_server_scratchpad_max_observation_chars"`
	// LlmServerToolCallResponsePersistMaxChars caps what core.CallTool persists to llm_conversation_tool_calls.response
	// (planner calls persist uncapped). 0 disables, default 65536. Not telemetry-only: answer_confidence grades from it,
	// so below its 1600-char slice it silently costs custom-agent confidence.
	LlmServerToolCallResponsePersistMaxChars int `mapstructure:"llm_server_tool_call_response_persist_max_chars"`
	// LlmServerScratchpadCompressionActivationFraction: compress older observations only past this share of the model's
	// context window (not a step count). Also gates refinement-focus compression (#33897). Default 0.75; <=0 or >=1 -> default.
	LlmServerScratchpadCompressionActivationFraction float64 `mapstructure:"llm_server_scratchpad_compression_activation_fraction"`
	// LlmServerSubAgentEvidenceEnabled: attach a manifest of a sub-agent's tool calls (tool, input, short digest) as a
	// separate field the parent sees uncompressed, so it can verify the artifacts, not just the prose. Opt-in.
	LlmServerSubAgentEvidenceEnabled bool `mapstructure:"llm_server_sub_agent_evidence_enabled"`
	// LlmServerSubAgentEvidenceMaxChars: hard manifest budget, filled newest-first. Default 2048, min 256.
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
	// FollowupResumeV2Enabled: followups use the single-entry resume (#28141) with conv-level locking & the agent's
	// message_id from DB, not the request. Off -> legacy path.
	FollowupResumeV2Enabled bool `mapstructure:"llm_server_followup_resume_v2_enabled"`
	// BudgetUsageRollupEnabled: budgets read llm_usage_daily (V990), kept by a leader job it also runs. Off ->
	// llm_conversation_token_usage directly.
	BudgetUsageRollupEnabled bool `mapstructure:"llm_server_budget_usage_rollup_enabled"`

	// AgentIntegrationPrecheckEnabled: on @<name>, if every tool needs an integration and the account has none, return
	// "missing integration" instead of letting the planner fail.
	AgentIntegrationPrecheckEnabled bool `mapstructure:"llm_server_agent_integration_precheck_enabled"`

	// Long-term memory TTL: delete never-retrieved after NeverUsedDays, unretrieved after StaleDays; cleanup every
	// CleanupIntervalHours (0 = off).
	MemoryTTLNeverUsedDays        int `mapstructure:"llm_memory_ttl_never_used_days"`
	MemoryTTLStaleDays            int `mapstructure:"llm_memory_ttl_stale_days"`
	MemoryTTLCleanupIntervalHours int `mapstructure:"llm_memory_ttl_cleanup_interval_hours"`

	// WaitingExpireDays: idle WAITING conversations -> TERMINATED so Waiting stays an inbox (0 = off).
	WaitingExpireDays int `mapstructure:"llm_server_waiting_expire_days"`
	// WaitingExpireUnattendedHours: alert & automation conversations expire after this instead, since nobody answers and
	// a WAITING one blocks re-analysis (0 = WaitingExpireDays only).
	WaitingExpireUnattendedHours int `mapstructure:"llm_server_waiting_expire_unattended_hours"`

	// LlmCircuitBreakerCooldownSeconds: model cooldown after rate limits.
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

	// Memory RAG projection: rows also go to rag-server via an outbox, and Compose ranks by query relevance before the
	// static ranker. Off = pre-flag behaviour. See docs/memory-rag-integration.md.
	MemoryRagEnabled             bool `mapstructure:"llm_memory_rag_enabled"`
	MemoryRagTimeoutMs           int  `mapstructure:"llm_memory_rag_timeout_ms"`
	MemoryRagOverfetchMultiplier int  `mapstructure:"llm_memory_rag_overfetch_multiplier"`
	// MemoryRerankEnabled: a fast retrieval-tier LLM reorders/filters cosine candidates before hydration (cosine can't
	// separate similar-but-irrelevant). Default on; fail-open to cosine order.
	MemoryRerankEnabled bool `mapstructure:"llm_memory_rerank_enabled"`
	// KBRerankEnabled: LLM picks which (if any) of rag-server's top 10 goes in the prompt. Pair with rag-server's
	// RAG_RANKED_MODE; either alone is useless. Off; a miss keeps rag order, a deliberate empty verdict suppresses.
	KBRerankEnabled bool `mapstructure:"llm_kb_rerank_enabled"`
	// KBTitleSOPRuleEnabled lets a Confluence or ServiceNow page whose title names it a
	// runbook count as a must-follow procedure when nobody has marked or classified it.
	// It decides at read time and writes no label. Off switch for the rule.
	KBTitleSOPRuleEnabled bool `mapstructure:"llm_kb_title_sop_rule_enabled"`
	// KBTitleSOPWords and KBTitleSOPExclusions are comma-separated. A title matches when it
	// contains one of the words as a whole word and none of the exclusion phrases.
	KBTitleSOPWords      string `mapstructure:"llm_kb_title_sop_words"`
	KBTitleSOPExclusions string `mapstructure:"llm_kb_title_sop_exclusions"`
	// KBRerankMinScore: below this best-candidate score insert nothing (177/300 prod questions had no answer in the
	// corpus). Not tuned yet, set from traced traffic. 0 = insert any candidate.
	KBRerankMinScore float64 `mapstructure:"llm_kb_rerank_min_score"`
	// KBRerankMaxKept: most KB results the judge may keep for one question, best first — more than one when
	// several each answer it, e.g. two runbooks for one alert (#42824). 1 = the single-document judge. Default 3.
	KBRerankMaxKept int `mapstructure:"llm_kb_rerank_max_kept"`
	// MemoryRerankMinScore: coarse cosine floor (0..1) before the LLM rerank; only cuts the obvious tail since same-domain
	// hits cluster ~0.85. Default 0.8, 0 disables; skipped if it would leave < 2 candidates.
	MemoryRerankMinScore float64 `mapstructure:"llm_memory_rerank_min_score"`
	// MemoryRerank{WSimilarity,WRelevancy,WDecay}: weights for cosine, LLM relevancy & decayed score, renormalized over
	// the signals a row has, so the combined score stays 0..1.
	MemoryRerankWSimilarity float64 `mapstructure:"llm_memory_rerank_w_similarity"`
	MemoryRerankWRelevancy  float64 `mapstructure:"llm_memory_rerank_w_relevancy"`
	MemoryRerankWDecay      float64 `mapstructure:"llm_memory_rerank_w_decay"`
	// MemoryRerankThreshold: drop rows below this combined score before the top-N cap; rerank-only (no relevancy term
	// otherwise). Default 0.6, 0 disables; never empties a layer that had candidates.
	MemoryRerankThreshold float64 `mapstructure:"llm_memory_rerank_threshold"`
	// MemoryInjectEnabled is path A: when on, the query-dependent layers
	// (patterns/decisions/collective/inferred-prefs) are fetched (RAG-hybrid) +
	// reranked and injected into the prompt at assembly time, before the
	// orchestrator runs. When off, only the always-on ambient core (soul,
	// explicit prefs, session) is injected. Default false — the ambient core is
	// the baseline; the heavier query-dependent layers are opt-in per env.
	MemoryInjectEnabled bool `mapstructure:"llm_memory_inject_enabled"`
	// MemoryRerankTimeoutMs: deadline for one rerank call. Past it the call is abandoned and the layer keeps its
	// candidates in the order retrieval gave them (fail-open), so a slow reranker cannot stall the turn.
	// 0 or less falls back to the built-in default; the deadline cannot be switched off.
	MemoryRerankTimeoutMs int `mapstructure:"llm_memory_rerank_timeout_ms"`
	// MemoryComposeTimeoutMs: how long a turn waits for the memory block before answering without it. Kept clear of
	// MemoryRerankTimeoutMs times the layers that each get a rerank, so this is a backstop for a hang rather than a
	// cap that fires while reranking is still working. 0 or less falls back to the built-in default; it cannot be off.
	MemoryComposeTimeoutMs int `mapstructure:"llm_memory_compose_timeout_ms"`
	// MemoryToolsEnabled: memory_read & memory_write tools (appendMemoryToolName) plus the post-answer saver; the
	// extractor skips turns those already saved. See ee/memory/docs/memory-tools-plan.md.
	MemoryToolsEnabled bool `mapstructure:"llm_memory_tools_enabled"`
	// MemoryRefsInAnswer: one <memory_used> line ends the answer instead of a required _memory_refs arg on every tool.
	MemoryRefsInAnswer bool `mapstructure:"llm_memory_refs_in_answer"`
	// MemorySaverSources: conversation sources the saver runs for; unattended runs save team knowledge only.
	MemorySaverSources string `mapstructure:"llm_memory_saver_sources"`
	// LlmServerAlertPlaybookExcludedKeys: comma-separated alert keys (aggregation keys) left out of alert playbooks,
	// such as detector names that cover many unrelated alerts.
	LlmServerAlertPlaybookExcludedKeys string `mapstructure:"llm_server_alert_playbook_excluded_keys"`
	MemoryRagProjectorBatchSize        int    `mapstructure:"llm_memory_rag_projector_batch_size"`
	MemoryRagProjectorIntervalMs       int    `mapstructure:"llm_memory_rag_projector_interval_ms"`
	MemoryRagProjectorWorkers          int    `mapstructure:"llm_memory_rag_projector_workers"`

	// Phase 2 layer toggles
	MemoryLayerPatternsEnabled   bool `mapstructure:"llm_memory_layer_patterns_enabled"`
	MemoryLayerDecisionsEnabled  bool `mapstructure:"llm_memory_layer_decisions_enabled"`
	MemoryLayerCollectiveEnabled bool `mapstructure:"llm_memory_layer_collective_enabled"`
	MemoryPatternsMaxTokens      int  `mapstructure:"llm_memory_patterns_max_tokens"`
	// MemoryPatternsPerKindLimit: max rows per pattern_kind reaching Compose (newest first) so one kind can't crowd out
	// the rest; pinned rows bypass. 0 disables.
	MemoryPatternsPerKindLimit int `mapstructure:"llm_memory_patterns_per_kind_limit"`
	MemoryDecisionsMaxTokens   int `mapstructure:"llm_memory_decisions_max_tokens"`
	MemoryCollectiveMaxTokens  int `mapstructure:"llm_memory_collective_max_tokens"`

	// Phase 4 layer toggles
	MemoryLayerSessionEnabled bool `mapstructure:"llm_memory_layer_session_enabled"`
	MemorySessionMaxTokens    int  `mapstructure:"llm_memory_session_max_tokens"`
	MemorySessionIdleMinutes  int  `mapstructure:"llm_memory_session_idle_minutes"`

	// Phase 8 maintenance jobs: 5-field cron each; the master switch must be on for them to register.
	MemoryMaintenanceEnabled               bool   `mapstructure:"llm_memory_maintenance_enabled"`
	MemoryMaintenanceSessionExpireSchedule string `mapstructure:"llm_memory_maintenance_session_expire_schedule"`
	MemoryMaintenancePreferencesSchedule   string `mapstructure:"llm_memory_maintenance_preferences_schedule"`
	MemoryMaintenancePatternsSchedule      string `mapstructure:"llm_memory_maintenance_patterns_schedule"`
	MemoryMaintenanceEventsRotateSchedule  string `mapstructure:"llm_memory_maintenance_events_rotate_schedule"`
	// MemoryMaintenancePartitionSchedule: memory_partition_maint pre-creates llm_memory_events partitions; runs even with
	// the module off (maintenance.Register).
	MemoryMaintenancePartitionSchedule string `mapstructure:"llm_memory_maintenance_partition_schedule"`
	// MemoryEventsPartitionMonthsAhead: months provisioned ahead = how long the job may fail before writes are rejected.
	MemoryEventsPartitionMonthsAhead   int    `mapstructure:"llm_memory_events_partition_months_ahead"`
	MemoryMaintenanceSoulSchedule      string `mapstructure:"llm_memory_maintenance_soul_schedule"`
	MemoryMaintenanceDecisionsSchedule string `mapstructure:"llm_memory_maintenance_decisions_schedule"`
	// MemoryMaintenancePatternsExtractSchedule: cross-conversation pattern extract; daily bounds LLM cost.
	MemoryMaintenancePatternsExtractSchedule string `mapstructure:"llm_memory_maintenance_patterns_extract_schedule"`
	// MemoryMaintenanceRagSweepSchedule: memory-v2 RAG tombstone sweep (patterns_rag_ttl_sweeper.go), hourly.
	MemoryMaintenanceRagSweepSchedule string `mapstructure:"llm_memory_maintenance_rag_sweep_schedule"`
	MemoryMaintenanceRagSweepBatch    int    `mapstructure:"llm_memory_maintenance_rag_sweep_batch"`
	// MemoryMaintenancePreferencesDecayDays: retire a guessed preference unused this long; each use resets it.
	MemoryMaintenancePreferencesDecayDays int `mapstructure:"llm_memory_maintenance_preferences_decay_days"`
	MemoryMaintenancePatternsRetireDays   int `mapstructure:"llm_memory_maintenance_patterns_retire_days"`
	// MemoryMaintenancePatternsFadingDays / StaleDays: active -> fading -> stale on llm_memory_patterns.decay_state
	// (RunPatternsConsolidate), read by the UI chips. Defaults 14 / 30 (retire 60).
	MemoryMaintenancePatternsFadingDays  int `mapstructure:"llm_memory_maintenance_patterns_fading_days"`
	MemoryMaintenancePatternsStaleDays   int `mapstructure:"llm_memory_maintenance_patterns_stale_days"`
	MemoryMaintenanceEventsRetentionDays int `mapstructure:"llm_memory_maintenance_events_retention_days"`

	// Productivity dashboard: "Time Saved" = flat manual baseline minus AI runtime; "Savings" = hours x hourly rate.
	// Crude, here so they're tunable without a frontend redeploy.
	ProductivityManualBaselineMinutes int     `mapstructure:"llm_productivity_manual_baseline_minutes"`
	ProductivityEngineerHourlyRateUsd float64 `mapstructure:"llm_productivity_engineer_hourly_rate_usd"`

	// Watch: agents register via watch_resource; a leader-elected dispatcher polls, checks a predicate and notifies the
	// conversation on termination.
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
	// WatchSqlSourceEnabled: sql watch source runs agent SELECTs READ ONLY but with no tenant row filter. Off until it
	// runs under a tenant-scoped role / RLS.
	WatchSqlSourceEnabled bool `mapstructure:"llm_server_watch_sql_source_enabled"`
	// WatchBypassLeaderElection: run the dispatcher on every replica, for local demos where cluster pods hold the lease.
	// Never in multi-replica prod.
	WatchBypassLeaderElection bool `mapstructure:"llm_server_watch_bypass_leader_election"`

	// PromptsVersion: local-only; forces every prompt to this version (e.g. "v3") when no DB experiment applies.
	// Per prompt: PROMPTS_VERSION_<PROMPT_NAME> (forcedVersionFor). Never set when deployed.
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
	viper.SetDefault("nudgebee_encryption_key_previous", "")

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
	viper.SetDefault("llm_server_platform_aware_answers_enabled", false)
	viper.SetDefault("llm_server_egressfilter_pii_timeout_seconds", 10)
	viper.SetDefault("llm_server_egressfilter_pii_mode", "detect")
	// inprocess since 2026-08-04 (parity on dev: 5 secrets + 7 PII, zero false-fires). NER tenants: set it to http.
	viper.SetDefault("llm_server_egressfilter_pii_backend", "inprocess")
	viper.SetDefault("ml_k8s_server_url", "http://ml-k8s-server:9999")
	// Per pod. Counts against Postgres max_connections with every other pool
	// (docs/sizing-and-tiers.md, "Postgres connection budget"). Each event-analysis
	// run pins one connection for its lock (api/event_analysis_lock.go), up to 7 a
	// pod, so this must stay well above that.
	viper.SetDefault("llm_server_db_max_connection", 30)
	viper.SetDefault("llm_server_db_min_connection", 1)
	viper.SetDefault("llm_server_db_idle_minutes", 10)
	// 50: what the deleted ReWoo->ReAct3 upgrade set; orchestrating agents always run ReAct3 now.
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
	// Only `think` until other tools' schemas match their Call(). See LlmServerToolSchemaValidationTools.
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
	// openai | aws_bedrock | sagemaker | azure | ollama | huggingface. Model examples:
	//   bedrock: arn:aws:bedrock:<region>:<acct>:inference-profile/<id> (or imported-model/<id>); openai: gpt-4o;
	//   azure: deployment name; googleai: gemini-2.0-flash; huggingface: meta-llama/Llama-3.3-70B-Instruct
	viper.SetDefault("llm_model_name", "")
	viper.SetDefault("llm_model_fallbacks", "")
	// Registered, not just tagged: viper.AutomaticEnv only feeds Unmarshal keys it knows.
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
	viper.SetDefault("llm_bedrock_converse_enabled", false)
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

	// Egressfilter on by default in "detect" so metadata, UI chip & metrics work; flip to "enforce" after a clean FP
	// baseline. No ActionGate -> "enforce" degrades to "detect" (action_gate.go).
	viper.SetDefault("llm_server_egressfilter_enabled", true)
	viper.SetDefault("llm_server_target_write_access", true)
	viper.SetDefault("llm_server_egressfilter_secrets_enabled", true)
	viper.SetDefault("llm_server_egressfilter_secrets_mode", "detect")
	viper.SetDefault("llm_server_egressfilter_tool_output_redact_enabled", true)
	viper.SetDefault("llm_server_history_scrub_mode", "apply")
	// Required: Unmarshal skips keys with no default, so the env var is ignored without a .env (prod k8s).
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
	viper.SetDefault("llm_server_async_ref_worker_count", 10)
	viper.SetDefault("llm_server_async_api_worker_count", 100)
	viper.SetDefault("llm_server_async_api_queue_size", 1000)
	viper.SetDefault("llm_server_conversation_task_worker_count", 20)
	viper.SetDefault("llm_server_event_analysis_worker_count", 5)
	viper.SetDefault("llm_server_event_analysis_queue_size", 100)
	viper.SetDefault("llm_server_event_mq_concurrency", 2)
	viper.SetDefault("llm_server_event_analysis_recovery_batch_size", 5)
	// 0 = disabled; see EventAnalysisFreshnessHours.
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
	viper.SetDefault("rabbit_mq_memory_maintenance_queue", "llm_server_memory_maintenance")
	viper.SetDefault("llm_memory_maintenance_concurrency", 2)

	viper.SetDefault("rabbit_mq_event_investigate_completed_exchange", "llm_server_event_investigate_completed")
	viper.SetDefault("rabbit_mq_event_investigate_completed_routing_key", "llm_server_event_investigate_completed")

	// Must stay identical to api-server's defaults for these keys.
	viper.SetDefault("rabbit_mq_notifications_exchange", "notifications_exchange")
	viper.SetDefault("rabbit_mq_notifications_queue", "notifications")

	viper.SetDefault("LLM_SERVER_TOOL_CRAWL_DEVTOOL_WEBSOCKET_URL", "")

	viper.SetDefault("LLM_SERVER_TOOL_SHELL_IMAGE", "ghcr.io/nudgebee/nudgebee-debug:0.5.2")

	viper.SetDefault("llm_server_async_api_timeout_seconds", 15)
	viper.SetDefault("llm_server_async_operation_timeout_seconds", 5)
	viper.SetDefault("llm_server_answer_confidence_task_timeout_seconds", 120)
	viper.SetDefault("llm_server_write_card_review_enabled", false)
	viper.SetDefault("llm_server_write_card_review_timeout_seconds", 20)
	viper.SetDefault("llm_server_agent_codeagent_namespace", "nudgebee")
	viper.SetDefault("llm_server_agent_codeagent_secret", "nudgebee")
	viper.SetDefault("llm_server_agent_codeagent_image", "ghcr.io/nudgebee/code-analysis-agent:latest")
	viper.SetDefault("llm_server_agent_codeagent_extra_env", "")
	viper.SetDefault("llm_server_agent_codeagent_image_pull_secret", "")
	viper.SetDefault("llm_server_agent_search_provider", "")
	viper.SetDefault("serper_api_key", "")
	viper.SetDefault("jina_api_key", "")

	// Workspace memory limit 4Gi (was unlimited): a runaway sandbox must lose its own session, not the node. ~1 in 10
	// busy sessions peaked above it (dev 3/25, prod 1/19) and will be OOM-killed; raise per install if that hurts.
	// Tier-blind. CPU unlimited on purpose: a limit stretches bursty commands past the ~60s HTTP timeout.
	viper.SetDefault("llm_server_workspace_resource_limit_cpu", "")
	viper.SetDefault("llm_server_workspace_resource_limit_memory", "4Gi")
	viper.SetDefault("llm_server_workspace_resource_limit_storage", "5Gi")
	viper.SetDefault("llm_server_workspace_resource_request_cpu", "250m")
	viper.SetDefault("llm_server_workspace_resource_request_memory", "256Mi")
	// Empty -> in-cluster, then $KUBECONFIG / ~/.kube/config current context. Registered so local runs can pin it.
	viper.SetDefault("llm_server_workspace_kubeconfig_path", "")
	viper.SetDefault("llm_server_workspace_kube_context", "")
	// 58s, computed from WorkspaceHTTPClientTimeout so it can't drift.
	viper.SetDefault("llm_server_workspace_command_timeout", (WorkspaceHTTPClientTimeout - workspaceCommandTimeoutBuffer).String())
	viper.SetDefault("llm_server_knowledge_workspace_enabled", true)
	viper.SetDefault("llm_server_knowledge_read_bytes", 16384)
	viper.SetDefault("llm_server_max_kb_size_bytes", 10*1024*1024)
	viper.SetDefault("llm_server_max_skill_size_bytes", 64*1024)
	viper.SetDefault("llm_server_fs_evidence_recall_enabled", true)
	viper.SetDefault("llm_server_event_evidence_overflow_threshold", 2000)
	viper.SetDefault("llm_server_log_validate_request_enabled", true)
	// Off by default: each environment turns it on once its counts are checked.
	viper.SetDefault("llm_server_fetch_logs_count_mode_enabled", false)
	viper.SetDefault("llm_server_trace_validate_request_enabled", true)
	viper.SetDefault("llm_server_drop_extra_agent_mentions", false)
	viper.SetDefault("llm_server_trace_agent_v2_enabled", false)
	// lean (default) | native. Cloud orchestrators are lean-only since #32503.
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
	viper.SetDefault("llm_server_cloud_collector_request_timeout_seconds", 140)
	viper.SetDefault("llm_server_mcp_discovery_timeout_seconds", 15)
	viper.SetDefault("llm_server_mcp_execution_timeout_seconds", 120)
	viper.SetDefault("llm_server_tool_circuit_breaker_enabled", false)
	viper.SetDefault("llm_server_tool_approval_policy_enabled", true)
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
	viper.SetDefault("feature_conversation_target_visibility_enabled", false)
	viper.SetDefault("llm_server_summarization_parallel_enabled", true)
	viper.SetDefault("conversation_context_enabled", true)
	viper.SetDefault("conversation_history_window_size", 6)
	viper.SetDefault("distillation_redistill_interval", 6)
	viper.SetDefault("enable_llm_reference_title_generation", false)
	viper.SetDefault("llm_server_slack_compact_response", false)
	viper.SetDefault("llm_server_sdg_grounding_contract_enabled", false)
	// auto: native-capable -> ReAct4, else ReAct3. react3 / react4 force one.
	viper.SetDefault("llm_server_planner_engine", "auto")
	viper.SetDefault("llm_server_orchestrator_query_model_downshift_enabled", false)
	viper.SetDefault("llm_server_orchestrator_thinking_level", "")
	// Off since 2026-07-12, see LlmServerThinkToolEnabled. LLM_SERVER_THINK_TOOL_ENABLED=true restores it.
	viper.SetDefault("llm_server_think_tool_enabled", false)
	viper.SetDefault("llm_server_mcp_tools_on_demand_enabled", true)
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

	// Memory module: legacy notebook is the floor. MODULE_ENABLED=false -> legacy for all; true -> on per tenant unless its
	// MEMORY_MODULE flag is disabled. Default true (OSS never ships ee/). Layers come from consent rows; RAG_ENABLED picks
	// RAG vs Postgres reads; RERANK_ENABLED applies on RAG only.
	viper.SetDefault("llm_memory_module_enabled", true)
	viper.SetDefault("llm_memory_compose_enabled", true)
	// RAG projection on by default (off = pre-flag behaviour). Timeout: per Compose read; overfetch: candidates per per-kind cap; projector:
	// batch = SKIP LOCKED LIMIT, interval = idle tick, workers = hash shards for per-row ordering.
	viper.SetDefault("llm_memory_rag_enabled", true)
	viper.SetDefault("llm_memory_rerank_enabled", false)
	viper.SetDefault("llm_memory_rerank_min_score", 0.8)
	viper.SetDefault("llm_kb_rerank_enabled", false)
	viper.SetDefault("llm_kb_title_sop_rule_enabled", true)
	viper.SetDefault("llm_kb_title_sop_words", DefaultKBTitleSOPWords)
	viper.SetDefault("llm_kb_title_sop_exclusions", DefaultKBTitleSOPExclusions)
	viper.SetDefault("llm_kb_rerank_min_score", 0.0)
	viper.SetDefault("llm_kb_rerank_max_kept", 3)
	// Weights favour query match (similarity+relevancy) over decay, renormalized per row.
	viper.SetDefault("llm_memory_rerank_w_similarity", 0.35)
	viper.SetDefault("llm_memory_rerank_w_relevancy", 0.45)
	viper.SetDefault("llm_memory_rerank_w_decay", 0.20)
	viper.SetDefault("llm_memory_rerank_threshold", 0.6)
	viper.SetDefault("llm_memory_inject_enabled", false)
	viper.SetDefault("llm_memory_rerank_timeout_ms", 8000)
	viper.SetDefault("llm_memory_compose_timeout_ms", 30000)
	viper.SetDefault("llm_memory_tools_enabled", false)
	viper.SetDefault("llm_memory_refs_in_answer", true)
	viper.SetDefault("llm_memory_saver_sources", "UserInvestigation,UserInvestigationCli,Investigation,InstantNotification")
	viper.SetDefault("llm_server_alert_playbook_excluded_keys", "")
	viper.SetDefault("llm_server_notebook_v2_enabled", true)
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
	// 01:00, before the 02:00 rotate, so a partition is never created & dropped in one cycle.
	viper.SetDefault("llm_memory_maintenance_partition_schedule", "0 1 * * *")
	viper.SetDefault("llm_memory_events_partition_months_ahead", 3)
	viper.SetDefault("llm_memory_maintenance_soul_schedule", "0 6 * * 0")
	viper.SetDefault("llm_memory_maintenance_decisions_schedule", "0 7 * * 0")
	viper.SetDefault("llm_memory_maintenance_patterns_extract_schedule", "0 5 * * *")
	// Hourly, small batches so rag-server is never flooded.
	viper.SetDefault("llm_memory_maintenance_rag_sweep_schedule", "0 * * * *")
	viper.SetDefault("llm_memory_maintenance_rag_sweep_batch", 100)
	viper.SetDefault("llm_memory_maintenance_preferences_decay_days", 30)
	// active -> fading (14d) -> stale (30d) -> retired (60d); must strictly increase.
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
	// 1h (was 24h): limits how long an off-boarded user's watch keeps running admin-scoped polls. Real watches cap at
	// 600s / 1800s / 3600s.
	viper.SetDefault("llm_server_watch_max_duration_sec", 3600)
	viper.SetDefault("llm_server_watch_max_per_tenant", 20)
	// NudgeBee's own live watches per tenant (remediation waits), capped apart from a person's: about one per open
	// remediation follow-up.
	viper.SetDefault("llm_server_watch_max_origin_per_tenant", 500)
	// NudgeBee's own waits may run longer than a person's watch: a remediation hold lasts up to its rule's for: plus
	// a settling window, at most 2 hours.
	viper.SetDefault("llm_server_watch_max_origin_duration_sec", 7800)
	viper.SetDefault("llm_server_watch_max_failures", 3)
	// = WatchPollTimeoutSec: priming runs the same command, and at 5s a broken `gh` call read as "slow" and was
	// registered anyway (verified on gke_nudgebee-dev).
	viper.SetDefault("llm_server_watch_priming_poll_timeout_sec", 15)
	viper.SetDefault("llm_server_watch_submit_timeout_sec", 5)
	// 15s (was 60s, the LLM-judge worst case): slow polls pinned the 10-worker pool and starved other tenants.
	viper.SetDefault("llm_server_watch_poll_timeout_sec", 15)
	// Only stops a stuck summarizer pinning a worker; failure falls back to the raw predicate summary.
	viper.SetDefault("llm_server_watch_summarizer_timeout_sec", 30)
	viper.SetDefault("llm_server_watch_dispatch_batch_size", 100)
	viper.SetDefault("llm_server_watch_sql_source_enabled", false)
	viper.SetDefault("llm_server_watch_bypass_leader_election", false)

	// Local-dev only; PROMPTS_VERSION_<PROMPT_NAME> is read dynamically (forcedVersionFor).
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

	// Local workers carry the prefix in their name: their nb_workers row is gone once they stop, so it's the only
	// durable record of who owned orphaned messages.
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

// OrphanRecoveryHorizon: max age of an abandoned conversation that's still restarted, shared by both recovery paths.
// Past it nobody is waiting and resuming only spends budget.
const OrphanRecoveryHorizon = 48 * time.Hour

// LocalWorkerNamePrefix marks out-of-cluster workers; ':' can't appear in a hostname or pod name.
const LocalWorkerNamePrefix = "local:"

// IsInCluster: KUBERNETES_SERVICE_HOST is set in every pod and never on a dev machine.
func IsInCluster() bool {
	return os.Getenv("KUBERNETES_SERVICE_HOST") != ""
}

// IsSchedulerLeaderEligible is policy, separate from IsInCluster: a forced laptop can run leader jobs without the
// cluster treating its conversations as in-cluster.
func IsSchedulerLeaderEligible() bool {
	// Never lead the shared pool locally: that stops every cluster leader job. Use a private LLM_SERVER_SERVICE_NAME.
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

// IsLocalWorkerName; the trailing checks cover pre-prefix rows (bare hostname / loopback).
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

// EffectivePIIBackend: shared by routing & settings; unknown -> http (historical), default stays inprocess.
func EffectivePIIBackend() string {
	if strings.EqualFold(strings.TrimSpace(Config.LlmServerEgressFilterPIIBackend), "inprocess") {
		return "inprocess"
	}
	return "http"
}

// Defaults for the runbook title rule. Exclusions are phrases, not words, so "Helm Template Rendering Runbook"
// stays a runbook while "Runbook template" doesn't.
const (
	DefaultKBTitleSOPWords      = "runbook,run book,sop,playbook,standard operating procedure"
	DefaultKBTitleSOPExclusions = "runbook template,runbook templates,sop template,sop templates,playbook template,playbook templates," +
		"template runbook,template sop,template playbook,runbook index,runbooks index,sop index,playbook index,index of,table of contents," +
		"how to write,what is a runbook,what is an sop,what is sop,what is a playbook,postmortem,post-mortem,escalation policy," +
		"runbook home,runbook guidelines,runbook review process,sop review process,authoring standards"
)
