package api

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"nudgebee/runbook/common"
	"nudgebee/runbook/config"
	"nudgebee/runbook/internal/templatesource"
	"nudgebee/runbook/internal/workflow"
	configSvc "nudgebee/runbook/services/config"
	"nudgebee/runbook/services/optimizer"

	"github.com/Cyprinus12138/otelgin"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	sloggin "github.com/samber/slog-gin"
)

type Server struct {
	router                 *gin.Engine
	workflowService        workflow.WorkflowService
	configService          configSvc.ConfigService
	optimizerService       optimizer.Service
	httpServer             *http.Server
	tracer                 *trace.Tracer
	meter                  *metric.Meter
	logger                 *slog.Logger
	securityContextBuilder SecurityContextBuilder
	templateSyncer         *templatesource.Syncer
	scheduleResealer       *workflow.ScheduleResealer
}

// SetScheduleResealer wires the tenant-schedule reseal used after an encryption
// key rotation. Nil when Temporal payload encryption is off.
func (s *Server) SetScheduleResealer(r *workflow.ScheduleResealer) {
	s.scheduleResealer = r
}

// SetTemplateSyncer wires the system-template syncer used by the admin force-sync RPC.
func (s *Server) SetTemplateSyncer(syncer *templatesource.Syncer) {
	s.templateSyncer = syncer
}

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

func NewServer(workflowService workflow.WorkflowService, configService configSvc.ConfigService) *Server {
	var logger = slog.New(
		slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
			Level: getLogLevel(),
		}),
	)
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(gin.Recovery())
	router.Use(sloggin.NewWithFilters(logger, sloggin.IgnorePath("/health")))
	router.Use(otelgin.Middleware(config.SERVICE_NAME))
	router.Use(serviceTokenMiddleware())
	router.Use(AccountTenantFloor())
	s := &Server{
		router:          router,
		workflowService: workflowService,
		configService:   configService,
		httpServer: &http.Server{
			Addr:    ":8080",
			Handler: router,
		},
		logger:                 logger,
		securityContextBuilder: &DefaultSecurityContextBuilder{},
	}
	return s
}

func NewServerWithObservability(workflowService workflow.WorkflowService, configService configSvc.ConfigService, tracer *trace.Tracer, meter *metric.Meter) *Server {
	var logger = slog.New(
		slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
			Level: getLogLevel(),
		}),
	)
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	gin.SetMode(gin.ReleaseMode)
	router.Use(gin.Recovery())
	router.Use(sloggin.NewWithFilters(logger, sloggin.IgnorePath("/health")))
	router.Use(otelgin.Middleware(config.SERVICE_NAME))
	router.Use(serviceTokenMiddleware())
	router.Use(AccountTenantFloor())
	s := &Server{
		router:          router,
		workflowService: workflowService,
		configService:   configService,
		httpServer: &http.Server{
			Addr:    ":8080",
			Handler: router,
		},
		meter:                  meter,
		tracer:                 tracer,
		logger:                 logger,
		securityContextBuilder: &DefaultSecurityContextBuilder{},
	}
	return s
}

func (s *Server) SetWorkflowService(ws workflow.WorkflowService) {
	s.workflowService = ws
	s.setupRoutes() // Re-setup routes to use the now-available workflowService
}

func (s *Server) setupRoutes() {
	workflows := s.router.Group("/workflows")
	{
		workflows.POST("", s.createWorkflow)
		workflows.GET("", s.listWorkflows)
		// Static segment registered before /:id — gin matches static routes first,
		// so "ai-search" is never mistaken for a workflow id.
		workflows.GET("/ai-search", s.searchAIInvocableWorkflows)
		workflows.GET("/:id", s.getWorkflow)
		workflows.GET("/:id/state", s.getWorkflowState)
		workflows.PUT("/:id", s.updateWorkflow)
		workflows.DELETE("/:id", s.deleteWorkflow)
		workflows.POST("/:id/trigger", s.triggerWorkflow)
		workflows.GET("/:id/runs", s.listWorkflowExecutions)
		workflows.GET("/:id/runs/:execution_id", s.getWorkflowExecution)
		workflows.PUT("/:id/runs/:execution_id", s.updateWorkflowExecution)
		workflows.POST("/:id/runs/:execution_id/cancel", s.cancelWorkflowExecution)
		workflows.POST("/:id/runs/:execution_id/retrigger", s.retriggerWorkflowExecution)
		workflows.GET("/:id/executions", s.listWorkflowExecutions)
		workflows.GET("/:id/executions/:execution_id", s.getWorkflowExecution)
		workflows.PUT("/:id/executions/:execution_id", s.updateWorkflowExecution)
		workflows.POST("/:id/executions/:execution_id/cancel", s.cancelWorkflowExecution)
		workflows.POST("/:id/executions/:execution_id/retrigger", s.retriggerWorkflowExecution)
		workflows.POST("/:id/pause", s.pauseWorkflow)
		workflows.POST("/:id/resume", s.resumeWorkflow)
		workflows.POST("/validate", s.validateWorkflow)
		workflows.POST("/dry-run", s.dryRunWorkflow)
		workflows.GET("/:id/versions", s.listWorkflowVersions)
		workflows.GET("/:id/versions/:version_number", s.getWorkflowVersion)
		workflows.POST("/:id/versions/:version_number/restore", s.restoreWorkflowVersion)
		workflows.POST("/:id/publish", s.publishWorkflowVersion)
		workflows.POST("/:id/versions/:version_number/make-live", s.makeWorkflowVersionLive)
		workflows.PATCH("/:id/versions/:version_number", s.updateWorkflowVersionMetadata)
		workflows.DELETE("/:id/versions/:version_number", s.deleteWorkflowVersion)
	}

	configs := s.router.Group("/configs")
	{
		configs.POST("", s.saveConfig)
		configs.GET("", s.listConfigs)
		configs.GET("/:key", s.getConfig)
		configs.DELETE("/:key", s.deleteConfig)
	}

	// Simplified webhook endpoint
	s.router.POST("/webhook/:workflowId", s.handleGenericWebhook)
	// Tenant-wide fan-out: dispatches a single webhook payload to every active
	// workflow whose webhook trigger subscribes to this integration. The path
	// identifier is the integration name (== trigger.params.integration_name).
	// Catch-all: Gin routes on the decoded path, so a name with "/" spans segments.
	s.router.POST("/webhook/by-integration/*integrationName", s.handleWebhookFanOut)

	approvals := s.router.Group("/approvals")
	{
		approvals.POST("/:token", s.handleApproval)
	}

	// Action endpoint
	s.router.POST("/rpc", s.handleAction)

	// Health check endpoint
	s.router.GET("/health", s.healthCheck)

	// Platform operation, not tenant-scoped: callers hold the service token.
	s.router.POST("/internal/schedules/reseal", s.resealSchedules)

	tasks := s.router.Group("/tasks")
	{
		tasks.GET("", s.listTasks)
		tasks.POST("/:task_type/execute", s.executeTask)
	}

	templating := s.router.Group("/templating")
	{
		templating.GET("/functions", s.listTemplatingFunctions)
	}

	s.setupSwagger()

	for _, hook := range routeHooks {
		hook(s.router, s.getRequestDetails)
	}
	for _, hook := range tenantRouteHooks {
		hook(s.router, s.getTenantRequestDetails)
	}
	for _, hook := range identifiedRouteHooks {
		hook(s.router, s.getIdentifiedRequestDetails)
	}
}

// HealthResponse is the body returned by the liveness endpoint.
type HealthResponse struct {
	Status string `json:"status" example:"ok"`
}

// healthCheck godoc
// @Summary      Liveness probe
// @Description  Returns 200 OK when the runbook-server process is up. Does not verify Temporal/Postgres/RabbitMQ.
// @Tags         system
// @Produce      json
// @Success      200  {object}  HealthResponse
// @Router       /health [get]
func (s *Server) healthCheck(c *gin.Context) {
	c.JSON(http.StatusOK, HealthResponse{Status: "ok"})
}

// resealSchedules re-encrypts every schedule's stored workflow
// arguments under the current primary Temporal encryption key, and returns
// the counts. Idempotent: run it after promoting a new primary key, and again
// until it reports nothing resealed and nothing failed.
func (s *Server) resealSchedules(c *gin.Context) {
	if s.scheduleResealer == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Temporal payload encryption is not configured"})
		return
	}
	// A pod that has not restarted onto the new key would reseal schedules
	// under the old one, so the caller names the sealing key it expects.
	var body struct {
		ExpectKeyFp string `json:"expect_key_fp"`
	}
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
			return
		}
	}
	fp := common.KeyFingerprint(temporalPrimaryKey())
	if body.ExpectKeyFp != fp {
		c.JSON(http.StatusConflict, gin.H{
			"error":          "expect_key_fp does not match this pod's Temporal sealing key; it may not have restarted onto the new key yet",
			"sealing_key_fp": fp,
			"primary_key_id": config.Config.NudgebeeEncryptionPrimaryKeyID,
		})
		return
	}
	res, err := s.scheduleResealer.Run(c.Request.Context())
	if err != nil {
		s.logger.Error("schedule reseal stopped early", "error", err, "resealed", res.Resealed, "failed", res.Failed)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "schedule reseal stopped early; run it again", "result": res})
		return
	}
	s.logger.Info("schedule reseal finished", "scanned", res.Scanned, "resealed", res.Resealed,
		"unchanged", res.Unchanged, "failed", res.Failed)
	c.JSON(http.StatusOK, gin.H{"sealing_key_fp": fp, "primary_key_id": config.Config.NudgebeeEncryptionPrimaryKeyID, "result": res})
}

// temporalPrimaryKey is the hex key the Temporal codec seals with: the named
// primary when one is configured, otherwise NUDGEBEE_ENCRYPTION_KEY.
func temporalPrimaryKey() string {
	if id := config.Config.NudgebeeEncryptionPrimaryKeyID; id != "" {
		return config.Config.NudgebeeEncryptionKeys[id]
	}
	return config.Config.NudgebeeEncryptionKey
}

func (s *Server) GetRouter() *gin.Engine {
	s.setupRoutes()
	return s.router
}

func (s *Server) Start(address string) error {
	s.httpServer.Addr = address
	return s.httpServer.ListenAndServe()
}

func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpServer.Shutdown(ctx)
}

func (s *Server) GetHandler() http.Handler {
	return s.router
}
