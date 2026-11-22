package main

import (
	"context"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"nudgebee/llm/knowledge"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/tools"

	"github.com/gin-gonic/gin"

	"nudgebee/llm/agents"
	"nudgebee/llm/agents/core"
	"nudgebee/llm/api"
	"nudgebee/llm/budget"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/historyscrub"
	"nudgebee/llm/identity"
	"nudgebee/llm/memory"
	"nudgebee/llm/prompts"
	"nudgebee/llm/security"
	"nudgebee/llm/security/egressfilter"
	toolscore "nudgebee/llm/tools/core"
	"nudgebee/llm/watch/bootstrap"
	"nudgebee/llm/workqueue"
	"nudgebee/llm/workspace"

	"github.com/Cyprinus12138/otelgin"
	"github.com/gin-contrib/pprof"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	sloggin "github.com/samber/slog-gin"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const CTX_IS_PUBLIC = "isPublic"

func getLogLevel() slog.Level {
	switch strings.ToLower(os.Getenv("LOG_LEVEL")) {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo // default
	}
}

var logger = slog.New(
	common.NewDedupeHandler(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: getLogLevel(),
	})),
)

func authHandlerMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {

		// pprof (heap dumps, goroutine stacks) can expose secrets held in memory,
		// and workspace pods can reach this port, so /debug always needs the
		// service token — as the token header or "Authorization: Bearer", which
		// profiling scrapers can send — and is refused when no token is set (#33912).
		if c.Request.URL.Path == "/debug" || strings.HasPrefix(c.Request.URL.Path, "/debug/") {
			if !debugRequestAuthorized(c.Request) {
				if config.Config.LlmServerToken == "" {
					c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"message": "debug endpoints are disabled until LLM_SERVER_TOKEN is configured"})
				} else {
					c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"message": "invalid " + config.Config.LlmServerTokenHeader})
				}
				return
			}
			c.Set(CTX_IS_PUBLIC, false)
			c.Next()
			return
		}

		if c.Request.URL.Path == "/health" || strings.HasPrefix(c.Request.URL.Path, "/swagger") || c.Request.URL.Path == "/openapi.json" {
			c.Set(CTX_IS_PUBLIC, true)
			c.Next()
			return
		}

		// Workspace endpoints authenticate themselves: an RPC action must carry
		// the service token (checked in extractWorkspacePayloadAndContext, which
		// fails closed when none is set), anything else a workspace execution JWT.
		if strings.HasPrefix(c.Request.URL.Path, "/api/v1/workspace/") {
			c.Set(CTX_IS_PUBLIC, true)
			c.Next()
			return
		}

		// Single auth contract: if LLM_SERVER_TOKEN is configured, every
		// request must carry a matching header; if it's unset, the gate is a
		// no-op. Actual user authentication happens at the api-server layer
		// — this token only authenticates service-to-service callers
		// (frontend gateway, notifications-server, etc.) when the operator
		// chose to enforce it.
		if config.Config.LlmServerToken != "" {
			authHeader := c.Request.Header.Get(config.Config.LlmServerTokenHeader)
			if !api.ServiceTokenMatches(authHeader) {
				logger.Error("main: invalid service token", "path", c.Request.URL.Path, "method", c.Request.Method)
				c.AbortWithStatusJSON(401, gin.H{"message": "invalid " + config.Config.LlmServerTokenHeader})
				return
			}
		}
		c.Set(CTX_IS_PUBLIC, false)
		c.Next()
	}
}

// debugRequestAuthorized reports whether a /debug request carries the
// service token, as the configured token header or as a bearer token.
// Always false when no token is configured.
func debugRequestAuthorized(req *http.Request) bool {
	token := config.Config.LlmServerToken
	if token == "" {
		return false
	}
	// Length check first so an oversized header is never copied for comparison.
	headerToken := req.Header.Get(config.Config.LlmServerTokenHeader)
	if len(headerToken) == len(token) && subtle.ConstantTimeCompare([]byte(headerToken), []byte(token)) == 1 {
		return true
	}
	bearer, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	return ok && len(bearer) == len(token) && subtle.ConstantTimeCompare([]byte(bearer), []byte(token)) == 1
}

// newRouter builds the engine with every global middleware attached. Gin only
// applies middleware to routes registered after r.Use, so pprof is registered
// last: registered first, it bypassed auth entirely (#33912).
func newRouter() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())
	// otelgin must run before sloggin so the server span is on the request
	// context when the access log line is emitted with trace_id/span_id.
	r.Use(otelgin.Middleware(config.SERVICE_NAME))
	slogginConfig := sloggin.DefaultConfig()
	slogginConfig.WithTraceID = true
	slogginConfig.WithSpanID = true
	slogginConfig.Filters = []sloggin.Filter{sloggin.IgnorePath("/health")}
	r.Use(sloggin.NewWithConfig(logger, slogginConfig))
	r.Use(traceResponseHeaderMiddleware())
	r.Use(authHandlerMiddleware())
	// After auth, which marks the public routes the floor skips.
	r.Use(api.AccountTenantFloor())
	pprof.Register(r)
	return r
}

func traceResponseHeaderMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		prop := propagation.TraceContext{}
		prop.Inject(c.Request.Context(), propagation.HeaderCarrier(c.Writer.Header()))
		c.Next()
	}
}

// @title           Nudgebee LLM Server API
// @version         1.0
// @description     LLM orchestration service — manages conversations, agents, tools, RAG, knowledgebases, memory, and workspace operations for Nudgebee. Docs are auto-merged: handlers with godoc annotations get rich entries; everything else is stubbed from the gin route table.
// @BasePath        /
// @securityDefinitions.apikey ActionToken
// @in              header
// @name            X-ACTION-TOKEN
// @description     Internal service-to-service auth token. Default header name (configurable via `llm_server_token_header`); value is the `llm_server_token` config value.
func main() {
	// Boot marker: written directly to stderr so it survives even if slog
	// is misconfigured. Pairs with the "listener about to start" marker
	// below — if a crash happens between these two lines, the next
	// kubectl logs --previous tells us we died inside main() rather than
	// in a package init().
	fmt.Fprintln(os.Stderr, "BOOT: entered main()")

	// Top-level panic guard for the main goroutine's synchronous startup
	// path. Panics in other goroutines tear down the process directly and
	// are NOT caught here; they must recover locally. Panics in package
	// init() also run before main and are not covered. What this does
	// catch is anything that goes wrong between here and ListenAndServe.
	defer func() {
		if r := recover(); r != nil {
			stack := debug.Stack()
			// Use the local logger directly rather than slog.Error so we
			// don't depend on slog.SetDefault having already run on this
			// codepath (it's the very next statement).
			logger.Error("main: fatal panic", "panic", r, "stack", string(stack))
			// Mirror to stderr in case slog's writer is broken.
			fmt.Fprintf(os.Stderr, "BOOT: fatal panic: %v\n%s\n", r, stack)
			os.Exit(2)
		}
	}()

	slog.SetDefault(logger)
	if err := config.CheckSecuritySecrets(); err != nil {
		logger.Error("main: refusing to start", "error", err)
		fmt.Fprintf(os.Stderr, "BOOT: refusing to start: %v\n", err)
		os.Exit(1)
	}
	if err := common.CheckEncryptionKeys(); err != nil {
		slog.Error("main: invalid encryption key configuration", "error", err)
		os.Exit(1)
	}
	tp, mp, err := initOtel()
	if err != nil {
		slog.Error(err.Error())
		return
	}
	common.InitMetrics()
	core.InitMetrics()
	// Every replica holds per-pod caches, so every replica must hear about changes.
	_ = common.StartReplicaBroadcastSubscriber()
	egressfilter.PlatformEntropyEnabled = config.Config.LlmServerEgressFilterEntropyEnabled
	prompts.InitializeGlobalLoader()
	// Every registered prompt must resolve against the embedded FS. Prompts ship
	// inside the binary, so a miss is a build defect, not a runtime condition —
	// failing here is what lets callers use the prompt loader with no fallback to
	// an older copy. The previous versioning attempt kept such a fallback and
	// silently served stale prompts for months.
	//
	// Exits non-zero rather than returning: a bare return from main is exit status 0,
	// which Kubernetes reads as a successful completion, so a broken catalog would go
	// green through the deployment gates instead of triggering a restart or rollback.
	// A gate that fails silently is the thing this package exists to remove.
	if err := prompts.MustResolveAll(); err != nil {
		slog.Error("main: prompt catalog is incomplete", "error", err)
		os.Exit(1)
	}
	if err := llmruntime.InitTokenizers(); err != nil {
		slog.Error("main: failed to init tokenizers", "error", err)
		return
	}
	defer func() {
		tpSdk, ok := tp.(*sdktrace.TracerProvider)
		if ok {
			if err := tpSdk.Shutdown(context.Background()); err != nil {
				slog.Error(fmt.Sprintf("main: error shutting down tracer provider: %v", err))
			}
		}
		mpSdk, ok := mp.(*sdkmetric.MeterProvider)
		if ok {
			if err := mpSdk.Shutdown(context.Background()); err != nil {
				slog.Error(fmt.Sprintf("main: error shutting down meter provider: %v", err))
			}
		}
	}()

	// Setting AWS region for bedrock model
	if config.Config.LlmProviderRegion != "" {
		err = os.Setenv("AWS_REGION", config.Config.LlmProviderRegion)
		if err != nil {
			slog.Error("main: failed to set AWS_REGION environment variable", "error", err)
			return
		}
	}

	// Bootstrap the egressfilter allowlist from env. Loaded once at startup;
	// the registry has no runtime change path. No-op when the env is empty.
	egressfilter.LoadAllowlistFromCSV(config.Config.LlmServerEgressFilterAllowlist)

	// Wire the per-tenant config loader so the wrapper's Resolve() can fetch
	// overrides from the public.llm_egressfilter_tenant_config table. Without
	// this, Resolve returns nil for every tenant and env defaults apply
	// universally — which is the safe fallback when the table is empty.
	egressfilter.InitTenantConfigLoader()

	gin.SetMode(gin.ReleaseMode)
	r := newRouter()

	var tracer = otel.Tracer(config.SERVICE_NAME)
	var meter = otel.Meter(config.SERVICE_NAME)

	api.ConfigureRoutes(r, tracer, meter)

	srv := &http.Server{
		Addr:    "0.0.0.0:" + config.Config.Port,
		Handler: r,
	}

	// Start background integration KB sync
	syncCtx, syncCancel := context.WithCancel(context.Background())
	workspaceProxySrv := api.StartWorkspaceProxyTLS(syncCtx)
	// Periodic cleanup of the in-memory egressfilter tenant-config cache.
	// Without this, the map grows by one entry per tenant ever resolved
	// and never shrinks. The cleanup walks the map once a minute and
	// drops expired entries.
	egressfilter.StartTenantConfigCacheCleanup(syncCtx)
	// EE: name the assistant after this deployment's branding row. No-op on OSS.
	identity.StartBrandingRefreshFn(syncCtx)
	go knowledge.StartIntegrationKBSync(syncCtx)
	slog.Info("main: started integration KB sync background thread")

	// One-time sync of the capability catalog (agent tools + runbook-server
	// workflow tasks, classified narrow/pass_through) into the shared table
	// rag-server reads directly. Startup-only: the underlying catalog only
	// changes on deploy, not per-request. See tools/core/capability_catalog.go.
	// Backgrounded with a bounded timeout so a slow/unreachable runbook-server
	// cannot block this process's own startup past its readiness probe;
	// deliberately single-attempt (no retry loop) per the "not on a timer"
	// design above — a failed sync is logged and picked up by the next deploy.
	//
	// This and the memory TTL cleanup and RAG projectors below write shared
	// rows, so a process that may not claim scheduler leadership (a laptop
	// pointed at a shared database, possibly on another build) skips them:
	// the catalog sync deletes every row its own registry doesn't know.
	sharedDBJobsEligible := config.IsSchedulerLeaderEligible()
	if !sharedDBJobsEligible {
		slog.Info("main: not leader-eligible, skipping capability catalog sync, memory TTL cleanup and memory RAG projectors")
	} else {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("main: recovered from panic in capability catalog sync", "panic", r)
				}
			}()
			syncTimeoutCtx, cancel := context.WithTimeout(syncCtx, 30*time.Second)
			defer cancel()
			reqCtx := security.NewRequestContextForSuperAdmin()
			reqCtx.SetContext(syncTimeoutCtx)
			if err := toolscore.SyncCapabilityCatalog(reqCtx); err != nil {
				slog.Error("main: failed to sync capability catalog", "error", err)
			}
		}()
	}

	// Clean up stale workspace pods on startup, and keep sweeping periodically:
	// the lazy-create path never re-checks a healthy pod's image, so without
	// this a long-lived workspace pod serves a stale code-agent image
	// indefinitely (no failure ever routes it through CreateWorkspace).
	go workspace.CleanupStaleWorkspaces(syncCtx)
	if err := common.NewLeaderIntervalJob("workspace_stale_sweep", func() error {
		workspace.CleanupStaleWorkspaces(syncCtx)
		return nil
	}, 5*time.Minute); err != nil {
		slog.Warn("main: failed to register workspace stale sweep job", "error", err)
	}

	// Skill sources (#41514): download from GitHub with the tenant's GitHub
	// integration token, and re-sync each source once per KB sync interval.
	knowledge.GitHubTokenResolver = tools.ResolveTenantGithubToken
	knowledge.FetchSkillSource = knowledge.FetchGitHubSkillSource
	knowledge.ResolveSkillSourceCommit = knowledge.ResolveGitHubSkillSourceCommit
	if err := common.NewLeaderIntervalJob("skill_source_sync", knowledge.SyncDueSkillSources, 10*time.Minute); err != nil {
		slog.Warn("main: failed to register skill source sync job", "error", err)
	}

	// Fair work queue (#37948): lane slots and maintenance on every pod that runs a lane.
	// An invalid setting leaves the queue off and every source on its old path.
	if err := workqueue.Start(); err != nil {
		slog.Warn("main: work queue not started", "error", err)
	}

	// Weekly event-analysis digest. Convergent + leader-elected: the job fills
	// whichever (account, week) slots have no row, so a missed tick self-heals.
	if err := api.RegisterEventAnalysisDigestJob(); err != nil {
		slog.Warn("main: failed to register event analysis digest job", "error", err)
	}

	// Marks Unknown any remediation run whose result was never recorded (#40734).
	if err := api.RegisterRemediationRunReaper(); err != nil {
		slog.Warn("main: failed to register remediation run reaper", "error", err)
	}
	// Follows up each settled run read-only for tenants with the remediation loop on (#40734).
	if err := api.RegisterRemediationFollowups(); err != nil {
		slog.Warn("main: failed to register remediation follow-ups", "error", err)
	}
	// Starts the background planning turns that write each alert's plan, for the same tenants (#40734).
	if err := api.RegisterRemediationPlanning(); err != nil {
		slog.Warn("main: failed to register remediation planning", "error", err)
	}
	// Merges finished investigations and people's follow-ups into each alert's playbook, for accounts with
	// alert playbooks on.
	if err := api.RegisterAlertPlaybookFolds(); err != nil {
		slog.Warn("main: failed to register alert playbook folds", "error", err)
	}

	// Daily LLM usage rollup that budget checks read (#40241). Convergent +
	// leader-elected: rebuilds yesterday, today and any day not yet built.
	if err := budget.RegisterUsageRollupJob(); err != nil {
		slog.Warn("main: failed to register usage rollup job", "error", err)
	}
	// Fills conversation_account_id on older usage rows, which the AI Cost
	// Analyser filters on (#40241).
	if err := budget.RegisterUsageAccountBackfillJob(); err != nil {
		slog.Warn("main: failed to register usage account backfill job", "error", err)
	}

	// Masks credentials in chat history stored before tool output was masked
	// (#43660). Dry run by default; see historyscrub.
	if err := historyscrub.Register(); err != nil {
		slog.Warn("main: failed to register chat history scrub job", "error", err)
	}

	// Periodically delete never-used and stale long-term memories.
	if sharedDBJobsEligible {
		go memory.StartMemoryTTLCleanup(syncCtx)
	}

	// Expire stale WAITING conversations so the Waiting list stays an inbox.
	if err := core.RegisterWaitingConversationExpiry(syncCtx); err != nil {
		slog.Warn("main: failed to register waiting conversation expiry job", "error", err)
	}

	if err := llmruntime.RegisterLLMHookLinkCleanup(); err != nil {
		slog.Warn("main: failed to register LLM hook link cleanup job", "error", err)
	}

	// Memory-v2 scheduled maintenance jobs (both the SQL-only bundle in
	// memory/maintenance and the LLM-driven bundle in agents/core) are
	// registered through a hook so this call is safe on OSS binaries too:
	// the OSS-shape build has memory_v2.go stripped, so the hook stays at
	// its no-op default and this line does nothing. The prod (EE-shape)
	// build has memory_v2.go present; its init installs a real impl and
	// this call registers the jobs — same timing as before the seam.
	core.RegisterMemoryMaintenanceJobsFn()

	// Memory-v2 RAG projector: write-side outbox workers drain rag_projected_at
	// IS NULL rows into rag-server per layer. Gated internally on the module
	// master + RAG flag. Same OSS/EE seam as the maintenance hook above —
	// no-op on OSS builds where memory_v2.go is stripped.
	if sharedDBJobsEligible {
		core.StartMemoryRagProjectorsFn(syncCtx)
	}

	// Wire the watch package against the LLM + security stack and register
	// the leader-elected dispatcher. No-op when LLM_SERVER_WATCH_ENABLED=false.
	if err := bootstrap.BootstrapWatch(); err != nil {
		slog.Error("main: failed to bootstrap watch", "error", err)
	}

	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-c
		slog.Info("main: got SIGTERM, shutting down")
		workqueue.Stop() // no new claims; running rows are handed on if the pod dies first
		agents.CancelActiveCodeAnalyses()
		syncCancel() // Stop the KB sync goroutine
		slog.Info("main: connections closed, shutting down server")
		if workspaceProxySrv != nil {
			_ = workspaceProxySrv.Shutdown(context.Background())
		}
		err := srv.Shutdown(context.Background())
		if err != nil {
			slog.Error("main: server shutdown failed:", "error", err)
		}
		// Clean up API resources
		api.CleanupResources()
		common.StopScheduler()
		common.MqClose()
		common.Close()
		os.Exit(1)
	}()

	fmt.Fprintln(os.Stderr, "BOOT: listener about to start on", srv.Addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("main: server listen failed:", "error", err)
	}

}
