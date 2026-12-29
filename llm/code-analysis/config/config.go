package config

import (
	"os"
	"strings"
	"time"

	"github.com/spf13/viper"
)

type Config struct {
	Server      ServerConfig      `mapstructure:"server"`
	Analysis    AnalysisConfig    `mapstructure:"analysis"`
	Git         GitConfig         `mapstructure:"git"`
	GitHub      GitHubConfig      `mapstructure:"github"`
	GitLab      GitLabConfig      `mapstructure:"gitlab"`
	Credentials CredentialsConfig `mapstructure:"credentials"`
	LLM         LLMConfig         `mapstructure:",squash"`
	Agent       AgentConfig       `mapstructure:"agent"`
	NudgeBee    NudgeBeeConfig    `mapstructure:"nudgebee"`
	Execution   ExecutionConfig   `mapstructure:"execution"`
}

type ServerConfig struct {
	Port            int           `mapstructure:"port"`
	ReadTimeout     time.Duration `mapstructure:"read_timeout"`
	WriteTimeout    time.Duration `mapstructure:"write_timeout"`
	MaxRequestSize  int64         `mapstructure:"max_request_size"`
	ShutdownTimeout time.Duration `mapstructure:"shutdown_timeout"`
}

type ExecutionConfig struct {
	WorkspaceDir string `mapstructure:"workspace_dir"`
}

type AnalysisConfig struct {
	MaxProcessingTime time.Duration `mapstructure:"max_processing_time"`
	CheckInTimeout    time.Duration `mapstructure:"check_in_timeout"`
	// MaxConcurrentRuns and MaxConcurrentFixRuns cap the analyses running at
	// once in this workspace pod, all of them and those that may change code; a
	// run over the cap waits for a slot. Zero or less means no cap.
	MaxConcurrentRuns    int     `mapstructure:"max_concurrent_runs"`
	MaxConcurrentFixRuns int     `mapstructure:"max_concurrent_fix_runs"`
	WorkspaceDir         string  `mapstructure:"workspace_dir"`
	FuzzyThreshold       float64 `mapstructure:"fuzzy_threshold"`
	MaxResults           int     `mapstructure:"max_results"`
}

type GitConfig struct {
	CloneTimeout  time.Duration `mapstructure:"clone_timeout"`
	MaxRepoSize   int64         `mapstructure:"max_repo_size"`
	DefaultBranch string        `mapstructure:"default_branch"`
	UserName      string        `mapstructure:"user_name"`
	UserEmail     string        `mapstructure:"user_email"`
}

type GitHubConfig struct {
	BaseURL       string        `mapstructure:"base_url"`
	Timeout       time.Duration `mapstructure:"timeout"`
	RetryAttempts int           `mapstructure:"retry_attempts"`
}

type GitLabConfig struct {
	BaseURL       string        `mapstructure:"base_url"`
	Timeout       time.Duration `mapstructure:"timeout"`
	RetryAttempts int           `mapstructure:"retry_attempts"`
}

type CredentialsConfig struct {
	AllowedTypes []string `mapstructure:"allowed_types"`
}

type NudgeBeeConfig struct {
	BaseURL string `mapstructure:"base_url"`
}

type LLMConfig struct {
	Provider       string `mapstructure:"llm_provider"`
	Model          string `mapstructure:"llm_model_name"`
	ApiEndpoint    string `mapstructure:"llm_provider_api_endpoint"`
	ApiKey         string `mapstructure:"llm_provider_api_key"`
	ApiVersion     string `mapstructure:"llm_provider_api_version"`
	ApiType        string `mapstructure:"llm_provider_api_type"`
	Region         string `mapstructure:"llm_provider_region"`
	ExtraHeaders   string `mapstructure:"llm_extra_headers"`
	MaxRetries     int    `mapstructure:"llm_provider_max_retries"`
	EmbeddingModel string `mapstructure:"llm_provider_embedding_model"`
	// AWS static credentials for Bedrock. Normally supplied per request by
	// llm-server (which resolves the tenant's integration); the mapstructure
	// tags also let a local/dev run set them from env. When unset the AWS
	// default credential chain applies, which is what serves EKS deployments
	// via the node role or IRSA.
	AccessKey    string `mapstructure:"llm_provider_access_key"`
	SecretKey    string `mapstructure:"llm_provider_secret_key"`
	SessionToken string `mapstructure:"llm_provider_session_token"`
	// MaxOutputTokens is the per-response token ceiling requested from the
	// provider. It exists so a model whose ceiling is lower than our default can
	// be corrected by configuration instead of a release; see
	// resolveMaxOutputTokens, which additionally clamps families known to reject
	// anything higher.
	MaxOutputTokens int `mapstructure:"llm_provider_max_output_tokens"`
}

// DefaultAutomationCommentMarkers is the shipped value of
// AgentConfig.AutomationCommentMarkers. It covers jimschubert/labeler, the one
// PAT-driven automation in this repo; everything else that comments on a PR in
// practice is a GitHub App and is excluded by author type instead.
const DefaultAutomationCommentMarkers = "<!-- Labeler (https://github.com/jimschubert/labeler) -->"

type AgentConfig struct {
	ReActMaxIterations int           `mapstructure:"react_max_iterations"`
	MaxLogLines        int           `mapstructure:"max_log_lines"`
	MaxSearchResults   int           `mapstructure:"max_search_results"`
	BuildVerifyTimeout time.Duration `mapstructure:"build_verify_timeout"`
	// HarnessVerify switches fix-mode verification from LLM-run builds (graded by
	// pattern-matching the fixer's command history) to a deterministic harness-run
	// build of the modules the diff touched, with verbatim output as feedback.
	// Review becomes advisory and rejected attempts iterate forward without revert.
	HarnessVerify bool `mapstructure:"harness_verify"`
	// InloopVerify (requires HarnessVerify) runs the harness verification as a
	// gate on the fixer's submit_analysis: a failure feeds the verbatim build
	// output back into the SAME ReAct session instead of starting a fresh fixer
	// attempt — preserving state, cache prefix, and everything already learned.
	InloopVerify bool `mapstructure:"inloop_verify"`
	// Per-role model tiers (empty = the run's resolved model, i.e. no tiering).
	// The specialist keeps the resolved model for reasoning; router, fixer and
	// review are mechanical roles that receive exact instructions and don't need
	// reasoning-tier pricing (the aider architect/editor split). Their spend is
	// still accumulated into the run's totals via usage sharing.
	ModelRouter string `mapstructure:"model_router"`
	ModelFixer  string `mapstructure:"model_fixer"`
	ModelReview string `mapstructure:"model_review"`
	// AutomationCommentMarkers is a comma-separated list of substrings that mark
	// a PR comment as written by repo automation rather than a human reviewer.
	//
	// Most automation (dependabot, renovate, codecov, sonarcloud, github-actions)
	// is a GitHub App and is already excluded by its "Bot" author type, which
	// needs no configuration. This list exists only for the residue: automation
	// driven by a workflow using a *human* personal access token, which GitHub
	// reports as that human. The default covers jimschubert/labeler, which this
	// repo runs that way; operators whose repos run something similar should add
	// its marker here.
	//
	// Prefer a marker the tool itself emits — typically a leading HTML comment —
	// over anything a human might plausibly type, so real review feedback is
	// never silenced. Override via AGENT_AUTOMATION_COMMENT_MARKERS. Markers
	// containing a comma cannot be expressed.
	AutomationCommentMarkers string `mapstructure:"automation_comment_markers"`
	// InstructionFileMaxBytes caps how much of a detected repo instruction file
	// (AGENTS.md/CLAUDE.md/...) is read into agent prompts. 0 disables content
	// injection and falls back to the pointer-only behavior. The file is
	// documentation about the analyzed repo, never a privileged instruction
	// channel — see GetRepositoryGuidance's framing.
	InstructionFileMaxBytes int `mapstructure:"instruction_file_max_bytes"`
}

func LoadConfig() (*Config, error) {
	viper.SetConfigName("config")
	viper.SetConfigType("yaml")
	viper.AddConfigPath(".")
	viper.AddConfigPath("./config")

	// Load main config file
	if err := viper.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return nil, err
		}
	}

	// Set defaults
	viper.SetDefault("server.port", 8080)
	viper.SetDefault("server.read_timeout", "5m")
	viper.SetDefault("server.write_timeout", "0s")        // disabled — handler uses context.WithTimeout(MaxProcessingTime) instead
	viper.SetDefault("server.max_request_size", 10485760) // 10MB
	viper.SetDefault("server.shutdown_timeout", "30s")

	viper.SetDefault("analysis.max_processing_time", "30m")
	viper.SetDefault("analysis.check_in_timeout", "2m")
	viper.SetDefault("analysis.max_concurrent_runs", 3)
	viper.SetDefault("analysis.max_concurrent_fix_runs", 1)
	viper.SetDefault("analysis.workspace_dir", "/tmp/code-analysis")
	viper.SetDefault("analysis.fuzzy_threshold", 0.8)
	viper.SetDefault("analysis.max_results", 100)

	viper.SetDefault("execution.workspace_dir", "/tmp/code-analysis/exec_workspaces")

	viper.SetDefault("git.clone_timeout", "5m")
	viper.SetDefault("git.max_repo_size", 536870912) // 512MB
	viper.SetDefault("git.default_branch", "main")
	viper.SetDefault("git.user_name", "nudgebee-bot")
	viper.SetDefault("git.user_email", "bot@nudgebee.com")

	viper.SetDefault("github.base_url", "https://api.github.com")
	viper.SetDefault("github.timeout", "30s")
	viper.SetDefault("github.retry_attempts", 3)

	viper.SetDefault("gitlab.base_url", "https://gitlab.com")
	viper.SetDefault("gitlab.timeout", "30s")
	viper.SetDefault("gitlab.retry_attempts", 3)

	viper.SetDefault("nudgebee.base_url", "https://app.nudgebee.com")

	viper.SetDefault("credentials.allowed_types", []string{"token", "ssh_key", "basic", "env_ref", "none"})

	// LLM specific configs (consistent with llm-server env var naming)
	viper.SetDefault("llm_provider", "googleai")
	viper.SetDefault("llm_model_name", "gemini-2.5-pro")
	viper.SetDefault("llm_provider_api_endpoint", "")
	viper.SetDefault("llm_provider_api_key", "")
	viper.SetDefault("llm_provider_api_version", "")
	viper.SetDefault("llm_provider_api_type", "")
	viper.SetDefault("llm_provider_region", "us-west-2")
	viper.SetDefault("llm_provider_max_retries", 3)
	viper.SetDefault("llm_provider_embedding_model", "text-embedding-ada-002")
	viper.SetDefault("llm_provider_max_output_tokens", 0) // 0 ⇒ use the built-in default
	// No default credentials: unset means "use the AWS default chain", which is
	// how EKS deployments authenticate through the node role or IRSA.
	viper.SetDefault("llm_provider_access_key", "")
	viper.SetDefault("llm_provider_secret_key", "")
	viper.SetDefault("llm_provider_session_token", "")

	// Agent specific configs
	viper.SetDefault("agent.react_max_iterations", 30)
	viper.SetDefault("agent.max_log_lines", 50)
	viper.SetDefault("agent.max_search_results", 20)
	viper.SetDefault("agent.build_verify_timeout", "5m")
	viper.SetDefault("agent.harness_verify", false)
	viper.SetDefault("agent.inloop_verify", false)
	viper.SetDefault("agent.model_router", "")
	viper.SetDefault("agent.model_fixer", "")
	viper.SetDefault("agent.model_review", "")
	viper.SetDefault("agent.automation_comment_markers", DefaultAutomationCommentMarkers)
	viper.SetDefault("agent.instruction_file_max_bytes", 8000)

	// Load secrets file if it exists (e.g., secrets.yaml or secrets.json)
	// This file should contain sensitive information and should not be committed to VCS.
	viper.SetConfigName("secrets") // Look for secrets.yaml or secrets.json
	viper.AddConfigPath(".")
	viper.AddConfigPath("./config")
	viper.AddConfigPath("/etc/nudgebee")   // Common path for system-wide secrets
	viper.AddConfigPath("$HOME/.nudgebee") // User-specific secrets

	if err := viper.MergeInConfig(); err != nil {
		// Ignore if secrets file is not found, but return other errors
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return nil, err
		}
	}

	// Reset config name to original for subsequent reads if any
	viper.SetConfigName("config")

	// NOTE: we deliberately do NOT mount or load the whole nudgebee secret here.
	// The pod runs untrusted customer build/agent commands; bulk-exporting every
	// secret key into the process env would leak app-infra secrets (DB URLs,
	// RabbitMQ, encryption key, OAuth/internal tokens) to those child processes.
	// llm-server injects only the minimal LLM_* keys via SecretKeyRef and, when
	// available, forwards a tenant-resolved llm_config per request.

	// Enable automatic environment variable binding
	viper.AutomaticEnv()

	// Bind NudgeBee environment variables
	_ = viper.BindEnv("nudgebee.base_url", "BASE_URL")

	_ = viper.BindEnv("analysis.max_concurrent_runs", "ANALYSIS_MAX_CONCURRENT_RUNS")
	_ = viper.BindEnv("analysis.max_concurrent_fix_runs", "ANALYSIS_MAX_CONCURRENT_FIX_RUNS")

	// Bind server environment variables
	_ = viper.BindEnv("server.port", "SERVER_PORT")
	_ = viper.BindEnv("server.write_timeout", "SERVER_WRITE_TIMEOUT")

	// Explicitly bind environment variables for LLM config (consistent with llm-server)
	_ = viper.BindEnv("agent.harness_verify", "AGENT_HARNESS_VERIFY")
	_ = viper.BindEnv("agent.inloop_verify", "AGENT_INLOOP_VERIFY")
	_ = viper.BindEnv("agent.model_router", "AGENT_MODEL_ROUTER")
	_ = viper.BindEnv("agent.model_fixer", "AGENT_MODEL_FIXER")
	_ = viper.BindEnv("agent.model_review", "AGENT_MODEL_REVIEW")
	_ = viper.BindEnv("agent.automation_comment_markers", "AGENT_AUTOMATION_COMMENT_MARKERS")
	_ = viper.BindEnv("llm_provider", "LLM_PROVIDER")
	_ = viper.BindEnv("llm_model_name", "LLM_MODEL_NAME")
	// Also support LLM_MODEL for backward compatibility
	if os.Getenv("LLM_MODEL") != "" && os.Getenv("LLM_MODEL_NAME") == "" {
		_ = os.Setenv("LLM_MODEL_NAME", os.Getenv("LLM_MODEL"))
	}
	_ = viper.BindEnv("llm_provider_api_endpoint", "LLM_PROVIDER_API_ENDPOINT")
	_ = viper.BindEnv("llm_provider_api_key", "LLM_PROVIDER_API_KEY")
	_ = viper.BindEnv("llm_provider_api_version", "LLM_PROVIDER_API_VERSION")
	_ = viper.BindEnv("llm_provider_api_type", "LLM_PROVIDER_API_TYPE")
	_ = viper.BindEnv("llm_provider_region", "LLM_PROVIDER_REGION")
	_ = viper.BindEnv("llm_provider_max_retries", "LLM_PROVIDER_MAX_RETRIES")
	_ = viper.BindEnv("llm_provider_embedding_model", "LLM_PROVIDER_EMBEDDING_MODEL")
	_ = viper.BindEnv("llm_provider_max_output_tokens", "LLM_PROVIDER_MAX_OUTPUT_TOKENS")
	_ = viper.BindEnv("llm_provider_access_key", "LLM_PROVIDER_ACCESS_KEY")
	_ = viper.BindEnv("llm_provider_secret_key", "LLM_PROVIDER_SECRET_KEY")
	_ = viper.BindEnv("llm_provider_session_token", "LLM_PROVIDER_SESSION_TOKEN")
	_ = viper.BindEnv("llm_extra_headers", "LLM_EXTRA_HEADERS")

	var config Config
	if err := viper.Unmarshal(&config); err != nil {
		return nil, err
	}

	return &config, nil
}

// LLMOverride carries per-request LLM provider fields that override the startup
// defaults. Only non-empty fields take effect.
type LLMOverride struct {
	Provider     string
	Model        string
	ApiKey       string
	ApiEndpoint  string
	ApiVersion   string
	ApiType      string
	Region       string
	ExtraHeaders string
	// AWS static credentials for Bedrock, applied as a unit — see
	// CloneWithLLMOverride.
	AccessKey    string
	SecretKey    string
	SessionToken string
}

// CloneWithLLMOverride returns a copy of the config with the given LLM fields
// overlaid (non-empty values only). The receiver is not mutated. A shallow
// struct copy is a sufficient deep copy here because every LLMConfig field is a
// scalar — no maps/slices are aliased that this method writes to.
//
// When the override names a DIFFERENT provider than the startup config, the
// startup values for every provider-scoped field are dropped first. Model, key,
// endpoint, version, api-type and region all belong to one provider; overlaying
// only the non-empty ones would splice this pod's startup credentials onto
// someone else's provider — a forwarded keyless Bedrock config would inherit
// the pod's Google API key and model, and fail far from the cause. Overlaying
// within the same provider stays layered: a forwarded model on top of the pod's
// key for that provider is coherent.
func (c *Config) CloneWithLLMOverride(o LLMOverride) *Config {
	clone := *c
	if o.Provider != "" && !strings.EqualFold(o.Provider, c.LLM.Provider) {
		clone.LLM.Model = ""
		clone.LLM.ApiKey = ""
		clone.LLM.ApiEndpoint = ""
		clone.LLM.ApiVersion = ""
		clone.LLM.ApiType = ""
		clone.LLM.Region = ""
		clone.LLM.ExtraHeaders = ""
		clone.LLM.AccessKey = ""
		clone.LLM.SecretKey = ""
		clone.LLM.SessionToken = ""
	}
	if o.Provider != "" {
		clone.LLM.Provider = o.Provider
	}
	if o.Model != "" {
		clone.LLM.Model = o.Model
	}
	if o.ApiKey != "" {
		clone.LLM.ApiKey = o.ApiKey
	}
	if o.ApiEndpoint != "" {
		clone.LLM.ApiEndpoint = o.ApiEndpoint
	}
	if o.ApiVersion != "" {
		clone.LLM.ApiVersion = o.ApiVersion
	}
	if o.ApiType != "" {
		clone.LLM.ApiType = o.ApiType
	}
	if o.Region != "" {
		clone.LLM.Region = o.Region
	}
	if o.ExtraHeaders != "" {
		clone.LLM.ExtraHeaders = o.ExtraHeaders
	}
	// The AWS credential triple is overlaid as a unit rather than field by
	// field: mixing a forwarded access key with the startup secret key yields a
	// credential pair that belongs to neither, and the AWS SDK would reject the
	// half-set static provider outright instead of falling through to the
	// default chain. The session token rides with the pair it was issued for.
	if o.AccessKey != "" && o.SecretKey != "" {
		clone.LLM.AccessKey = o.AccessKey
		clone.LLM.SecretKey = o.SecretKey
		clone.LLM.SessionToken = o.SessionToken
	}
	return &clone
}
