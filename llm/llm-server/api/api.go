package api

import (
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	llmruntime "nudgebee/llm/llms/runtime"

	"github.com/gin-gonic/gin"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

var (
	asyncOperationWorkerPool     *common.WorkerPool
	asyncUserOperationWorkerPool *common.WorkerPool
	metricsWorkerPool            *common.WorkerPool
)

// HandleMemoryV2ApisFn registers the memory-v2 HTTP routes. Defaults to a
// no-op so OSS builds (which strip ee/, including ee/memory/httpapi)
// compile without a reference to handleMemoryV2Apis. Prod / EE builds
// override this via ee/memory/httpapi's init() and register the real
// routes.
var HandleMemoryV2ApisFn = func(r *gin.Engine, tracer trace.Tracer, meter metric.Meter) {}

func init() {
	asyncOperationWorkerPool = common.NewWorkerPool("async_api_operations", config.Config.AsyncApiWorkerCount, config.Config.AsyncApiQueueSize)
	asyncUserOperationWorkerPool = common.NewWorkerPool("async_api_user_operations", config.Config.AsyncApiWorkerCount, config.Config.AsyncApiQueueSize)
	metricsWorkerPool = common.NewWorkerPool("metrics_tracking", 10, 5000)
	llmruntime.SetMetricsWorkerPool(metricsWorkerPool)
}

func GetMetricsWorkerPool() *common.WorkerPool {
	return metricsWorkerPool
}

func ConfigureRoutes(r *gin.Engine, tracer trace.Tracer, meter metric.Meter) {
	handleHeathCheckApis(r, tracer, meter)
	handleCompletionApis(r, tracer, meter)
	handleAgentsApis(r, tracer, meter)
	handleToolsApis(r, tracer, meter)
	handleMCPIntegrationApis(r, tracer, meter)
	handleAnalysisApis(r, tracer, meter)
	handleAlertPlaybookApis(r, tracer, meter)
	handleSyncConversationStatusApi(r)
	handleAiCostDailyReportApi(r)
	handleRagApis(r, tracer, meter)
	handleCapabilityCatalogApi(r, tracer, meter)
	handleBudgetStatusApi(r, tracer, meter)
	if config.Config.WatchEnabled {
		handleWatchesApi(r, tracer, meter)
	}
	handleConversationApis(r, tracer, meter)
	handleKnowledgebaseApis(r, tracer, meter)
	handleMemoryApis(r, tracer, meter)
	HandleMemoryV2ApisFn(r, tracer, meter)
	handleGlobalContextApis(r, tracer, meter)
	handleWorkspaceApis(r, tracer, meter)
	handleWorkspaceLLM(r, tracer, meter)
	handleLLMConfigTestApis(r, tracer, meter)
	handleEgressfilterTenantApis(r)
	handleEgressfilterConfigApis(r, tracer, meter)
	handleToolApprovalConfigApis(r, tracer, meter)
	handleSwagger(r)
}

// CleanupResources cleans up all API resources that need graceful shutdown
func CleanupResources() {
	// Clean up event analysis resources
	CleanupEventAnalysisResources()
	// Clean up all background worker pools
	common.StopAllWorkerPools()
}
