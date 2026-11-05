package api

import (
	"context"
	"fmt"
	"log/slog"
	"nudgebee/services/account"
	"nudgebee/services/anomoly"
	"nudgebee/services/application"
	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/crawl"
	"nudgebee/services/event"
	"nudgebee/services/eventrule"
	"nudgebee/services/hpa"
	"nudgebee/services/insight"
	"nudgebee/services/integrations"
	integrationscore "nudgebee/services/integrations/core"
	"nudgebee/services/internal/database"
	"nudgebee/services/knowledge_graph/changedetect"
	"nudgebee/services/knowledge_graph/core"
	kgmodels "nudgebee/services/knowledge_graph/models"
	kgqueue "nudgebee/services/knowledge_graph/queue"
	"nudgebee/services/ml"
	"nudgebee/services/nb"
	"nudgebee/services/observability"
	"nudgebee/services/pr_raise"
	"nudgebee/services/recommendation"
	"nudgebee/services/reports"
	"nudgebee/services/security"
	"nudgebee/services/slo"
	"nudgebee/services/spend"
	"nudgebee/services/tenant"
	"nudgebee/services/traces"
	"nudgebee/services/triage"
	"nudgebee/services/user"
	"nudgebee/services/vmpackage"
	vmqueue "nudgebee/services/vmpackage/queue"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

type CronRequest struct {
	Comment       string         `json:"comment"`
	Id            string         `json:"id"`
	Name          string         `json:"name"`
	Payload       map[string]any `json:"payload"`
	ScheduledTime string         `json:"scheduled_time"`
}

func buildContextFromCronPayload(c *gin.Context, h *CronRequest, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) *security.RequestContext {
	var ctx context.Context
	if c != nil && c.Request != nil && c.Request.Context() != nil {
		// Detach from HTTP request lifecycle — all cron handlers run in background
		// goroutines after returning 200, so the request context would be canceled.
		ctx = context.WithoutCancel(c.Request.Context())
	} else {
		ctx = context.Background()
	}
	// trace_id/span_id are stamped by NewRequestContext from ctx.
	childLogger := logger.With("cron_job", h.Name, "cron_id", h.Id)
	return security.NewRequestContext(ctx, security.NewSecurityContextForSuperAdmin(), childLogger, tracer, meter)
}

func handleCrons(r *gin.Engine, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) {
	r.POST("/rpc-cron", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "rpc_cron")
		var actionPayload CronRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "rpc_cron", "invalid_json")
			RespondError(c, err)
			return
		}
		ctx := buildContextFromCronPayload(c, &actionPayload, tracer, meter, logger)
		//TODO as this takes time, we should consider moving this to a go routine
		switch actionPayload.Name {
		case "finops-score-recompute":
			go func() {
				t0 := time.Now()
				ctx.GetLogger().Info("cron: recomputing finops scores")
				err := recommendation.RecomputeAllFinOpsScores(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: error recomputing finops scores", "error", err)
				}
				ctx.GetLogger().Info("cron: finops score recompute done", "duration", time.Since(t0))
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "finops-score-recompute-recent":
			go func() {
				t0 := time.Now()
				ctx.GetLogger().Info("cron: recomputing finops scores for recent recommendations")
				err := recommendation.RecomputeRecentFinOpsScores(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: error recomputing recent finops scores", "error", err)
				}
				ctx.GetLogger().Info("cron: recent finops score recompute done", "duration", time.Since(t0))
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "recommendation-nudge-digest":
			go func() {
				t0 := time.Now()
				ctx.GetLogger().Info("cron: sending recommendation nudge digest")
				err := reports.SendRecommendationNudgeDigest(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: error sending recommendation nudge digest", "error", err)
				}
				ctx.GetLogger().Info("cron: recommendation nudge digest done", "duration", time.Since(t0))
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "security-posture-alert":
			go func() {
				t0 := time.Now()
				ctx.GetLogger().Info("cron: sending security posture alert")
				err := reports.SendSecurityPostureAlert(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: error sending security posture alert", "error", err)
				}
				ctx.GetLogger().Info("cron: security posture alert done", "duration", time.Since(t0))
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "recommendation-proactive-nudge":
			go func() {
				t0 := time.Now()
				ctx.GetLogger().Info("cron: processing proactive nudges")
				err := recommendation.ProcessProactiveNudges(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: error processing proactive nudges", "error", err)
				}
				ctx.GetLogger().Info("cron: proactive nudges done", "duration", time.Since(t0))
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "daily-highlight-report":
			reportRequest := reports.TenantReportRequest{}
			err := common.UnmarshalMapToStruct(actionPayload.Payload, &reportRequest)
			if err != nil {
				common.MetricsApiRequestsFailedTotal(c.Request.Context(), "rpc_cron", "unmarshal_payload_failed")
				RespondError(c, err)
				return
			}

			go func() {
				t0 := time.Now()
				err = reports.SendDailyHighlightEmailReport(ctx, reportRequest)
				if err != nil {
					ctx.GetLogger().Info("cron: Daily highlight report failed", "error", err)
				}
				ctx.GetLogger().Info("cron: Daily highlight report sent", "duration", time.Since(t0))
				err = reports.SendDailyAgentStatusEmail(ctx, reportRequest)
				if err != nil {
					logger.Info("Daily agent status report failed", "error", err)
				}
				ctx.GetLogger().Info("cron: Daily agent status report sent", "duration", time.Since(t0))
				err = reports.SendDailyEventsSummaryReport(ctx, reportRequest)
				if err != nil {
					logger.Info("Daily event summary report failed", "error", err)
				}
				ctx.GetLogger().Info("cron: Daily event summary report sent", "duration", time.Since(t0))
			}()

			c.JSON(200, gin.H{"status": "ok"})
		case "Insight refresh":
			go func() {
				// log the start time
				startTime := time.Now()
				ctx.GetLogger().Info("cron: Generating insight As async")
				err = insight.Process(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: error generating insight", "error", err)
				}
				// log the end time
				endTime := time.Now()
				ctx.GetLogger().Info("cron: Insight analysis completed in", "duration", endTime.Sub(startTime))
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Identity Sync":
			// Optional payload {"tenant_id": "..."} restricts the sync to one tenant
			// (handy for testing / targeted re-syncs); empty syncs all tenants.
			tenantFilter, _ := actionPayload.Payload["tenant_id"].(string)
			go func() {
				t0 := time.Now()
				ctx.GetLogger().Info("cron: syncing integration user identities", "tenant_filter", tenantFilter)
				_, err := user.RunIdentitySync(ctx, tenantFilter)
				if err != nil {
					ctx.GetLogger().Error("cron: error syncing integration user identities", "error", err)
				}
				ctx.GetLogger().Info("cron: identity sync done", "duration", time.Since(t0))
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Resource Meta refresh":
			go func() {
				err = crawl.AWsResourceMeta(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: unable to crawl aws resource meta", "error", err)
				}

				err = crawl.AzureResourceMeta(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: unable to crawl azure resource meta", "error", err)
				}

				err = crawl.CivoResourceMeta(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: unable to crawl civo resource meta", "error", err)
				}

				err = crawl.GCPResourceMeta(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: unable to crawl gcp resource meta", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Agent Status Check":
			go func() {
				err = account.AgentCheckAndUpdateStatus(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: error checking agent status", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "K8s Recommendation refresh":
			accountId := []string{}
			if actionPayload.Payload != nil && actionPayload.Payload["account_id"] != nil {
				switch v := actionPayload.Payload["account_id"].(type) {
				case []any:
					for _, val := range v {
						accountId = append(accountId, val.(string))
					}
				case []string:
					accountId = v
				case string:
					accountId = []string{v}
				default:
					c.JSON(400, common.ErrorActionBadRequest("Invalid account_id type"))
					return
				}
			}

			// run as async, eventually move to rabbitmq
			go func() {
				ctx.GetLogger().Info("cron: generating recommendations As async")
				_, err := recommendation.GenerateRecommendation(ctx, recommendation.GenerateRecommendationRequest{
					AccountId: accountId,
				})
				if err != nil {
					ctx.GetLogger().Error("cron: error generating recommendations", "error", err)
				}
			}()

			c.JSON(200, gin.H{"status": "ok"})
		case "Security recommendation refresh":
			var accountId []string
			// run as async, eventually move to rabbitmq
			go func() {
				ctx.GetLogger().Info("cron: generating recommendations As async")
				_, err := recommendation.GenerateSecurityRecommendation(ctx, recommendation.GenerateRecommendationRequest{
					AccountId: accountId,
				})
				if err != nil {
					ctx.GetLogger().Error("cron: error generating recommendations", "error", err)
				}
			}()

			c.JSON(200, gin.H{"status": "ok"})
		case "RPC Event Data Cleanup", "NB Data Cleanup":
			go func() {
				defer func() {
					if r := recover(); r != nil {
						ctx.GetLogger().Error("cron: panic in event-data cleanup goroutine", "recovered", r)
					}
				}()
				// Mark stale KG edges before the deletion cleanup so freshly-tombstoned
				// rows still get the full retention window before nb.CleanupData purges them.
				if dbManager, err := database.GetDatabaseManager(database.Metastore); err != nil {
					ctx.GetLogger().Error("cron: failed to get db manager for kg edge sweep", "error", err)
				} else {
					kgService := core.NewService(ctx, ctx.GetLogger(), dbManager)
					if _, err := kgService.MarkStaleEdgesInactive(); err != nil {
						ctx.GetLogger().Error("cron: kg stale edge sweep failed", "error", err)
					}
					// Deactivate stale ExternalService leaves (non-infra
					// flow-source nodes markInactiveNodes can't tombstone) before
					// the deletion cleanup runs.
					if _, err := kgService.MarkStaleExternalServiceNodesInactive(); err != nil {
						ctx.GetLogger().Error("cron: kg stale external-service node sweep failed", "error", err)
					}
					// Deactivate stale VM service-map nodes the same way — see
					// MarkStaleVMServiceNodesInactive for why this flow source
					// needs its own sweep (no other source retires these).
					if _, err := kgService.MarkStaleVMServiceNodesInactive(); err != nil {
						ctx.GetLogger().Error("cron: kg stale VM service node sweep failed", "error", err)
					}
				}
				nb.CleanupData(ctx)
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Inactive Resource Event Sweep":
			go func() {
				defer func() {
					if r := recover(); r != nil {
						ctx.GetLogger().Error("cron: panic in inactive-resource event sweep", "recovered", r)
					}
				}()
				t0 := time.Now()
				// Detached cron context never cancels on its own; bound the run so a
				// hung DB statement can't leak this goroutine indefinitely. `events`
				// is a 200GB+ table, so a statement waiting on a lock is the realistic
				// hang here, not a slow scan.
				tctx, cancel := context.WithTimeout(ctx.GetContext(), 10*time.Minute)
				defer cancel()
				runCtx := security.NewRequestContext(tctx, ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
				closed, err := event.CloseEventsForInactiveResources(runCtx)
				if err != nil {
					ctx.GetLogger().Error("cron: inactive-resource event sweep failed", "error", err)
					return
				}
				ctx.GetLogger().Info("cron: inactive-resource event sweep done",
					"closed", closed, "duration", time.Since(t0))
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "LLM Token Usage Short Cleanup":
			go func() {
				defer func() {
					if r := recover(); r != nil {
						ctx.GetLogger().Error("cron: panic in llm token usage short cleanup goroutine", "recovered", r)
					}
				}()
				t0 := time.Now()
				ctx.GetLogger().Info("cron: cleaning up standard llm token usage prompt/response bodies (short term)")
				// Detached cron context never cancels on its own; bound the run so a
				// hung DB statement can't leak this goroutine indefinitely.
				tctx, cancel := context.WithTimeout(ctx.GetContext(), 10*time.Minute)
				defer cancel()
				runCtx := security.NewRequestContext(tctx, ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
				if err := nb.CleanupLLMTokenUsageShortTerm(runCtx); err != nil {
					ctx.GetLogger().Error("cron: error cleaning up llm token usage (short term)", "error", err)
				}
				ctx.GetLogger().Info("cron: llm token usage short cleanup done", "duration", time.Since(t0))
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "LLM Token Usage Daily Cleanup":
			go func() {
				defer func() {
					if r := recover(); r != nil {
						ctx.GetLogger().Error("cron: panic in llm token usage daily cleanup goroutine", "recovered", r)
					}
				}()
				t0 := time.Now()
				ctx.GetLogger().Info("cron: cleaning up all aged llm token usage prompt/response bodies (catch-all)")
				// Detached cron context never cancels on its own; bound the run so a
				// hung DB statement can't leak this goroutine indefinitely.
				tctx, cancel := context.WithTimeout(ctx.GetContext(), 15*time.Minute)
				defer cancel()
				runCtx := security.NewRequestContext(tctx, ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
				if err := nb.CleanupLLMTokenUsageCatchAll(runCtx); err != nil {
					ctx.GetLogger().Error("cron: error cleaning up llm token usage (catch-all)", "error", err)
				}
				ctx.GetLogger().Info("cron: llm token usage daily cleanup done", "duration", time.Since(t0))
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Recommendation Resolution Update":
			go func() {
				err = recommendation.UpdateResolutionStatus(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: error updating resolution status", "error", err)
				}
				err = event.UpdateResolutionStatus(ctx)
				err = pr_raise.UpdateResolutionStatus(ctx)
			}()

			c.JSON(200, gin.H{"status": "ok"})
		case "SLO Execute":
			go func() {
				ctx.GetLogger().Info("cron: calculating slo As async")
				err := slo.Execute()
				if err != nil {
					ctx.GetLogger().Error("cron: error calculating slo", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Agent Task Cleanup":
			go func() {
				ctx.GetLogger().Info("cron: cleaning up agent tasks As async")
				err := account.CleanUpAgentTask(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: error cleaning up agent tasks", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Bill Tenants":
			ctx.GetLogger().Info("cron: billing calculations are disabled")
			c.JSON(200, gin.H{"status": "ok"})
		case "Anomaly Execute":
			go func() {
				ctx.GetLogger().Info("cron: processing anomaly")
				err = anomoly.Execute(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: failed to process anomaly", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Spend Anomaly Execute":
			go func() {
				ctx.GetLogger().Info("cron: processing spend anomaly detection")
				err = anomoly.ExecuteSpendAnomaly(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: failed to process spend anomaly", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "OpenCost Spend Sync":
			accountId := parseAccountIdPayload(actionPayload.Payload)
			go func() {
				ctx.GetLogger().Info("cron: syncing opencost spends from central opencost")
				// Detached cron context never cancels on its own; bound the run so a
				// hung relay/opencost call can't leak this goroutine indefinitely.
				tctx, cancel := context.WithTimeout(ctx.GetContext(), spend.OpenCostSyncDeadline)
				defer cancel()
				runCtx := security.NewRequestContext(tctx, ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
				err := spend.SyncOpenCostSpends(runCtx, accountId)
				if err != nil {
					ctx.GetLogger().Error("cron: error syncing opencost spends", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "HPA Sync":
			accountId := parseAccountIdPayload(actionPayload.Payload)
			go func() {
				ctx.GetLogger().Info("cron: syncing workload HPAs")
				tctx, cancel := context.WithTimeout(ctx.GetContext(), hpa.SyncDeadline)
				defer cancel()
				runCtx := security.NewRequestContext(tctx, ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
				if err := hpa.Sync(runCtx, accountId); err != nil {
					ctx.GetLogger().Error("cron: error syncing workload HPAs", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Provider Status Check":
			accountId := parseAccountIdPayload(actionPayload.Payload)
			go func() {
				// Unlike the neighbouring cases this one runs external HTTP probes against
				// customer-controlled endpoints, so a panic here is a plausible way to take
				// the process down; contain it the way the post-save path does.
				defer func() {
					if r := recover(); r != nil {
						ctx.GetLogger().Error("cron: provider status check panicked", "panic", r)
					}
				}()
				ctx.GetLogger().Info("cron: checking observability provider status")
				// Detached cron context never cancels on its own; bound the run so a
				// hung probe can't leak this goroutine indefinitely.
				tctx, cancel := context.WithTimeout(ctx.GetContext(), 10*time.Minute)
				defer cancel()
				runCtx := security.NewRequestContext(tctx, ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
				err := observability.RefreshProviderStatus(runCtx, accountId)
				if err != nil {
					ctx.GetLogger().Error("cron: error checking observability provider status", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Provider Alert Rule Sync":
			go func() {
				t0 := time.Now()
				// Bounded: the cron context never cancels, and a provider that hangs
				// must not hold this goroutine past the next tick.
				tctx, cancel := context.WithTimeout(ctx.GetContext(), 25*time.Minute)
				defer cancel()
				runCtx := security.NewRequestContext(tctx, ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
				if err := eventrule.SyncAutoSyncedProviderRules(runCtx); err != nil {
					ctx.GetLogger().Error("cron: provider alert rule sync failed", "error", err)
				}
				ctx.GetLogger().Info("cron: provider alert rule sync done", "duration", time.Since(t0))
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Load Agent Playbook":
			go func() {
				ctx.GetLogger().Info("cron: Loading Agent Playbook")
				err = eventrule.LoadEventActions(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: failed to Load Agent Playbook", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Application Discovery Refresh":
			go func() {
				ctx.GetLogger().Info("cron: loading Discovery")
				application.Discover(ctx)
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Batched Notifications":
			go func() {
				ctx.GetLogger().Info("cron: processing hourly non-prod events batch")
				err := reports.ProcessHourlyEventsBatchNotification(ctx)
				if err != nil {
					ctx.GetLogger().Error("cron: error processing hourly non-prod events batch", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Knowledge Graph Refresh":
			go func() {
				ctx.GetLogger().Info("cron: refreshing knowledge graph")

				// Create knowledge graph service
				service, err := traces.NewKnowledgeGraphService()
				if err != nil {
					ctx.GetLogger().Error("cron: failed to create knowledge graph service", "error", err)
					return
				}

				// Refresh knowledge graph for all tenants/accounts
				// You can customize this to refresh specific tenants/accounts from the payload
				request := traces.RefreshKnowledgeGraphRequest{
					ForceRefresh: true,
				}

				// Get tenant and account info from payload if available
				if actionPayload.Payload != nil {
					if tenantID, exists := actionPayload.Payload["tenant_id"]; exists {
						if tenantStr, ok := tenantID.(string); ok {
							request.TenantID = tenantStr
						}
					}
					if accountID, exists := actionPayload.Payload["cloud_account_id"]; exists {
						if accountStr, ok := accountID.(string); ok {
							request.CloudAccountID = accountStr
						}
					}
				}

				_, err = service.RefreshKnowledgeGraph(ctx.GetContext(), request)
				if err != nil {
					ctx.GetLogger().Error("cron: error refreshing knowledge graph", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "kg_detect_inventory_changes":
			if !config.Config.KGInventoryChangeDetectionEnabled {
				c.JSON(200, gin.H{"status": "disabled"})
				return
			}
			dbManager, err := database.GetDatabaseManager(database.Metastore)
			if err != nil {
				ctx.GetLogger().Error("cron: failed to get database manager", "error", err)
				c.JSON(500, gin.H{"status": "error", "message": "Failed to initialize database"})
				return
			}
			detector, err := changedetect.NewDetector(dbManager, ctx.GetLogger())
			if err != nil {
				ctx.GetLogger().Error("cron: failed to create inventory change detector", "error", err)
				c.JSON(500, gin.H{"status": "error", "message": "Failed to create detector"})
				return
			}
			go detector.Run(ctx)
			c.JSON(200, gin.H{"status": "ok"})
		case "build_knowledge_graph":
			ctx.GetLogger().Info("cron: starting build_knowledge_graph - publishing to queue")

			// Get database manager
			dbManager, err := database.GetDatabaseManager(database.Metastore)
			if err != nil {
				ctx.GetLogger().Error("cron: failed to get database manager", "error", err)
				c.JSON(500, gin.H{"status": "error", "message": "Failed to initialize database"})
				return
			}

			// Get all enabled filters to find unique tenant IDs
			filterRepo := core.NewFilterRepository(dbManager, ctx.GetLogger())
			filters, err := filterRepo.GetAllEnabledFilters(ctx)
			if err != nil {
				ctx.GetLogger().Error("cron: failed to get filters", "error", err)
				c.JSON(500, gin.H{"status": "error", "message": "Failed to retrieve filters"})
				return
			}

			// Knowledge Graph is built for every tenant unconditionally — there is
			// no feature flag or opt-out. Ensure each tenant has a default filter
			// so the build below also covers tenants that have never been built.
			allTenants, tenantErr := tenant.ListTenants(ctx)
			if tenantErr != nil {
				ctx.GetLogger().Warn("cron: failed to list tenants for knowledge graph build", "error", tenantErr)
			} else if len(allTenants) > 0 {
				// Build set of existing tenant IDs from filters
				existingTenants := make(map[string]bool)
				for _, f := range filters {
					existingTenants[f.TenantID.String()] = true
				}

				// Create a default filter for any tenant that doesn't have one yet
				for _, t := range allTenants {
					if !existingTenants[t.Id] {
						newFilter := &kgmodels.KnowledgeGraphTenantFilter{
							TenantID:    uuid.MustParse(t.Id),
							FilterName:  "default",
							AccountIDs:  []string{},
							Sources:     []string{},
							FlowSources: []string{},
							Filters:     map[string]interface{}{},
							IsDefault:   true,
							Enabled:     true,
						}
						createErr := filterRepo.CreateFilter(ctx, newFilter)
						if createErr != nil {
							ctx.GetLogger().Warn("cron: failed to create default knowledge graph filter for tenant",
								"tenant_id", t.Id, "error", createErr)
							continue
						}
						filters = append(filters, newFilter)
						ctx.GetLogger().Info("cron: created default knowledge graph filter for tenant",
							"tenant_id", t.Id)
					}
				}
			}

			if len(filters) == 0 {
				ctx.GetLogger().Warn("cron: no filters found for build_knowledge_graph")
				c.JSON(200, gin.H{"status": "ok", "message": "no tenants"})
				return
			}

			// Collect unique tenant IDs
			tenantIDSet := make(map[string]struct{})
			for _, f := range filters {
				tenantIDSet[f.TenantID.String()] = struct{}{}
			}

			// Publish message for each unique tenant
			queuedCount := 0
			failedCount := 0
			for tenantID := range tenantIDSet {
				if err := kgqueue.PublishKGUpdate(ctx.GetContext(), tenantID, "cron"); err != nil {
					ctx.GetLogger().Error("cron: failed to publish KG update message", "tenant_id", tenantID, "error", err)
					failedCount++
				} else {
					queuedCount++
				}
			}

			ctx.GetLogger().Info("cron: queued KG update messages",
				"total_tenants", len(tenantIDSet),
				"queued", queuedCount,
				"failed", failedCount)

			c.JSON(200, gin.H{"status": "ok", "queued": queuedCount, "failed": failedCount})
		case "Vertical Rightsizing Refresh":
			// Parse optional payload parameters
			var accountIds []string
			var namespace string
			persistRecommendation := true // Default to true for cron jobs
			batchByNamespace := true      // Default to true
			var maxRecommendations *int

			if actionPayload.Payload != nil {
				// Parse account_id filter
				if actionPayload.Payload["account_id"] != nil {
					switch v := actionPayload.Payload["account_id"].(type) {
					case []any:
						for _, val := range v {
							accountIds = append(accountIds, val.(string))
						}
					case []string:
						accountIds = v
					case string:
						accountIds = []string{v}
					}
				}

				// Parse namespace filter
				if ns, ok := actionPayload.Payload["namespace"].(string); ok {
					namespace = ns
				}

				// Parse persist_recommendation flag
				if pr, ok := actionPayload.Payload["persist_recommendation"].(bool); ok {
					persistRecommendation = pr
				}

				// Parse batch_by_namespace flag
				if bbn, ok := actionPayload.Payload["batch_by_namespace"].(bool); ok {
					batchByNamespace = bbn
				}

				// Parse max_recommendations
				if mr, ok := actionPayload.Payload["max_recommendations"].(float64); ok {
					mrInt := int(mr)
					maxRecommendations = &mrInt
				}
			}

			go func() {
				ctx.GetLogger().Info("cron: triggering vertical rightsizing")
				err := triggerVerticalRightsizing(ctx, accountIds, namespace, persistRecommendation, batchByNamespace, maxRecommendations)
				if err != nil {
					ctx.GetLogger().Error("cron: error triggering vertical rightsizing", "error", err)
				}
			}()

			c.JSON(200, gin.H{"status": "ok"})
		case "Threshold Suggestion Refresh":
			go func() {
				defer func() {
					if r := recover(); r != nil {
						ctx.GetLogger().Error("cron: panic in threshold suggestion analysis", "panic", r)
					}
				}()
				ctx.GetLogger().Info("cron: analyzing noisy alerts for threshold suggestions")
				if err := triage.AnalyzeNoisyAlerts(ctx, promQLRangeSeries); err != nil {
					ctx.GetLogger().Error("cron: failed to analyze noisy alerts", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Snooze Expiry Check":
			go func() {
				defer func() {
					if r := recover(); r != nil {
						ctx.GetLogger().Error("cron: panic in snooze expiry check", "panic", r)
					}
				}()
				ctx.GetLogger().Info("cron: processing expired snoozes")
				if err := triage.ProcessExpiredSnoozes(ctx); err != nil {
					ctx.GetLogger().Error("cron: failed to process expired snoozes", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Incident Lifecycle Sweep":
			go func() {
				defer func() {
					if r := recover(); r != nil {
						ctx.GetLogger().Error("cron: panic in incident lifecycle sweep", "panic", r)
					}
				}()
				dbms, err := database.GetDatabaseManager(database.Metastore)
				if err != nil {
					ctx.GetLogger().Error("cron: failed to get database manager", "error", err)
					return
				}
				if err := triage.SweepIncidents(ctx.GetContext(), dbms.Db); err != nil {
					ctx.GetLogger().Error("cron: failed to sweep incidents", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Incident Analysis Pickup":
			go func() {
				defer func() {
					if r := recover(); r != nil {
						ctx.GetLogger().Error("cron: panic in incident analysis pickup", "panic", r)
					}
				}()
				dbms, err := database.GetDatabaseManager(database.Metastore)
				if err != nil {
					ctx.GetLogger().Error("cron: failed to get database manager", "error", err)
					return
				}
				if err := triage.PickupIncidentAnalyses(ctx.GetContext(), dbms.Db); err != nil {
					ctx.GetLogger().Error("cron: failed to pick up incident analyses", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Stuck Webhook Recovery":
			go func() {
				defer func() {
					if r := recover(); r != nil {
						ctx.GetLogger().Error("cron: panic in stuck webhook recovery", "panic", r)
					}
				}()
				if err := integrationscore.RecoverStuckWebhooks(ctx); err != nil {
					ctx.GetLogger().Error("cron: failed to recover stuck webhooks", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "pr-lifecycle-check":
			go func() {
				if err := account.CheckAndFollowupOpenPRs(ctx); err != nil {
					ctx.GetLogger().Error("cron: failed to check PR lifecycle", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "Workload Criticality Discovery":
			go func() {
				defer func() {
					if r := recover(); r != nil {
						ctx.GetLogger().Error("cron: panic in workload criticality discovery", "panic", r)
					}
				}()
				ctx.GetLogger().Info("cron: discovering workload criticality")
				if err := triage.DiscoverWorkloadCriticalityAllAccounts(ctx); err != nil {
					ctx.GetLogger().Error("cron: failed to discover workload criticality", "error", err)
				}
			}()
			c.JSON(200, gin.H{"status": "ok"})
		case "VM Vulnerability Scan":
			// Job management is RabbitMQ-based: this handler only lists
			// discovery-type integrations and publishes one message per
			// integration (fast, no relay calls) — the actual sweep ->
			// inventory -> vuln-match -> persist work happens in
			// vmpackage/queue's consumer, decoupled from this HTTP request.
			dbManager, err := database.GetDatabaseManager(database.Metastore)
			if err != nil {
				ctx.GetLogger().Error("cron: failed to get database manager", "error", err)
				c.JSON(500, gin.H{"status": "error", "message": "Failed to initialize database"})
				return
			}
			datasources, err := vmpackage.ListDiscoveryDatasources(dbManager)
			if err != nil {
				ctx.GetLogger().Error("cron: failed to list discovery datasources", "error", err)
				c.JSON(500, gin.H{"status": "error", "message": "Failed to list discovery datasources"})
				return
			}
			queued, failed := 0, 0
			for _, ds := range datasources {
				if err := vmqueue.PublishVMScan(ctx.GetContext(), ds.IntegrationID, ds.TenantID, ds.AccountID, "cron"); err != nil {
					ctx.GetLogger().Error("cron: failed to publish vm scan", "integration_id", ds.IntegrationID, "error", err)
					failed++
					continue
				}
				queued++
			}
			ctx.GetLogger().Info("cron: vm vulnerability scan queued", "queued", queued, "failed", failed)
			c.JSON(200, gin.H{"status": "ok", "queued": queued, "failed": failed})
		case "VM Scan Status Sweep":
			// Deliberately its own, independently-scheduled (every 5
			// minutes, see cron_triggers.yaml) job rather than riding on
			// "VM Vulnerability Scan" above (once daily): a scan stuck in
			// "started" — process evicted/restarted mid-scan, or a path
			// that somehow skipped a terminal write — must be caught
			// within the scan timeout, not up to a day later. See #38466
			// and the review that flagged the daily cadence as too slow.
			if err := vmpackage.SweepStaleScanStatuses(); err != nil {
				ctx.GetLogger().Error("cron: failed to sweep stale vm scan statuses", "error", err)
				c.JSON(500, gin.H{"status": "error", "message": "Failed to sweep stale vm scan statuses"})
				return
			}
			c.JSON(200, gin.H{"status": "ok"})
		default:
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "rpc_cron", "invalid_cron_job")
			c.JSON(400, common.ErrorActionBadRequest("Invalid cron job"))
			return
		}
	})
}

// parseAccountIdPayload extracts an optional account_id filter from a cron payload,
// tolerating the []any / []string / string shapes Hasura crons send. Returns an
// empty slice when absent (callers treat that as "all accounts").
func parseAccountIdPayload(payload map[string]any) []string {
	if payload == nil || payload["account_id"] == nil {
		return nil
	}
	switch v := payload["account_id"].(type) {
	case []any:
		ids := make([]string, 0, len(v))
		for _, val := range v {
			if s, ok := val.(string); ok {
				ids = append(ids, s)
			}
		}
		return ids
	case []string:
		return v
	case string:
		return []string{v}
	default:
		return nil
	}
}

const verticalRightsizingAccountsQuery = `
	SELECT ca.id::varchar as cloud_account_id, ca.tenant::varchar as tenant
	FROM cloud_accounts ca
	INNER JOIN agent a ON ca.id = a.cloud_account_id
	WHERE ca.cloud_provider = 'K8s'
	AND ca.status = 'active'
	AND a.status = 'CONNECTED'
	AND ` + database.AgentAliveWithinDay + `
	GROUP BY ca.id, ca.tenant`

const verticalRightsizingAccountsByIdQuery = `
	SELECT ca.id::varchar as cloud_account_id, ca.tenant::varchar as tenant
	FROM cloud_accounts ca
	INNER JOIN agent a ON ca.id = a.cloud_account_id
	WHERE ca.id = ANY($1::uuid[]) -- Cast the input array, not the column
	AND ca.cloud_provider = 'K8s'
	AND ca.status = 'active'
	AND a.status = 'CONNECTED'
	AND ` + database.AgentAliveWithinDay + `
	GROUP BY ca.id, ca.tenant`

// checkRightsizingProvider reports why an account whose metrics live in provider cannot
// be scanned. Its queries would all fail, and a scan with no metrics still writes rows.
func checkRightsizingProvider(ctx *security.RequestContext, accountId, provider string) error {
	switch provider {
	case "datadog":
		_, _, _, err := integrations.GetDatadogConfigs(ctx, accountId)
		return err
	case "ES":
		return observability.CheckElasticsearchRightsizing(ctx, accountId)
	}
	return nil
}

// Indirected so a test needs no integration rows behind them.
var (
	resolveMetricsProvider  = observability.GetLogsMetricsTracesProvider
	checkAccountRightsizing = checkRightsizingProvider
)

// executeVerticalRightsizing queues a rightsizing scan for one account on request, under
// the rules the daily run applies. It returns the reason instead of skipping: the
// caller asked for this account and has to learn that nothing was queued. A failed
// provider lookup is a refusal too, because ml-k8s-server reads a missing provider as
// Prometheus, which holds nothing for a Datadog or Elasticsearch account. An empty
// answer with no error is not a failure: only the agent can serve the account, and an
// agent with a working Prometheus and no linked integration row resolves that way.
func executeVerticalRightsizing(ctx *security.RequestContext, request recommendation.VerticalRightsizingExecuteRequest) error {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return err
	}
	var accounts []struct {
		AccountId string `db:"cloud_account_id"`
		TenantId  string `db:"tenant"`
	}
	if err := dbms.Db.Select(&accounts, verticalRightsizingAccountsByIdQuery, pq.Array([]string{request.AccountId})); err != nil {
		return err
	}
	if len(accounts) == 0 {
		return common.ErrorBadRequest("vertical rightsizing: account is not an active Kubernetes account with a connected agent")
	}
	acc := accounts[0]

	// The same tenant-scoped context as the daily run: the handler has settled the
	// caller's access, and these reads must not depend on what its role can see.
	tenantCtx := security.NewRequestContext(
		ctx.GetContext(),
		security.NewSecurityContextForTenantAdmin(acc.TenantId),
		ctx.GetLogger(),
		ctx.GetTracer(),
		ctx.GetMeter(),
	)

	metricsProvider, _, err := resolveMetricsProvider(tenantCtx, acc.AccountId, "", "metrics", "")
	if err != nil {
		return common.ErrorBadRequest(fmt.Sprintf("vertical rightsizing: cannot resolve the account's metrics provider: %v", err))
	}
	if err := checkAccountRightsizing(tenantCtx, acc.AccountId, metricsProvider); err != nil {
		return common.ErrorBadRequest(fmt.Sprintf("vertical rightsizing: account cannot be scanned: %v", err))
	}

	_, err = ml.TriggerVerticalRightsizing(tenantCtx, ml.VerticalRightsizingRequest{
		AccountId:             acc.AccountId,
		TenantId:              acc.TenantId,
		Namespace:             request.Namespace,
		ResourceNames:         request.ResourceNames,
		PersistRecommendation: request.PersistRecommendation,
		BatchByNamespace:      request.BatchByNamespace,
		MetricsProvider:       metricsProvider,
	})
	return err
}

// triggerVerticalRightsizing iterates over eligible K8s accounts and triggers vertical rightsizing
func triggerVerticalRightsizing(ctx *security.RequestContext, accountIds []string, namespace string, persistRecommendation bool, batchByNamespace bool, maxRecommendations *int) error {
	t0 := time.Now()
	defer func() {
		ctx.GetLogger().Info("triggerVerticalRightsizing completed", "duration", time.Since(t0))
	}()

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return err
	}

	// Get list of accounts to process
	var accounts []struct {
		AccountId string `db:"cloud_account_id"`
		TenantId  string `db:"tenant"`
	}

	if len(accountIds) == 0 {
		// Get all K8s accounts with active agents
		err = dbms.Db.Select(&accounts, verticalRightsizingAccountsQuery)
		if err != nil {
			ctx.GetLogger().Error("vertical rightsizing: error fetching accounts", "error", err)
			return err
		}
	} else {
		// Filter by provided account IDs
		// Use pq.Array or similar driver helper if your DB driver requires it
		err = dbms.Db.Select(&accounts, verticalRightsizingAccountsByIdQuery, pq.Array(accountIds))
		if err != nil {
			ctx.GetLogger().Error("vertical rightsizing: error fetching filtered accounts", "error", err)
			return err
		}
	}

	ctx.GetLogger().Info("vertical rightsizing: processing accounts", "count", len(accounts))

	// Process each account
	for _, acc := range accounts {
		// Create a tenant-scoped context for each account so that downstream
		// queries (e.g. GetIntegrationByConfigNameValues) have a valid tenant ID.
		tenantCtx := security.NewRequestContext(
			ctx.GetContext(),
			security.NewSecurityContextForTenantAdmin(acc.TenantId),
			ctx.GetLogger(),
			ctx.GetTracer(),
			ctx.GetMeter(),
		)

		tenantCtx.GetLogger().Info("vertical rightsizing: triggering for account",
			"account_id", acc.AccountId,
			"tenant_id", acc.TenantId,
			"namespace", namespace)

		// Determine metrics provider for this account
		metricsProvider, _, _ := observability.GetLogsMetricsTracesProvider(tenantCtx, acc.AccountId, "", "metrics", "")

		request := ml.VerticalRightsizingRequest{
			AccountId:             acc.AccountId,
			TenantId:              acc.TenantId,
			Namespace:             namespace,
			PersistRecommendation: persistRecommendation,
			BatchByNamespace:      batchByNamespace,
			MaxRecommendations:    maxRecommendations,
			MetricsProvider:       metricsProvider,
		}

		if err := checkRightsizingProvider(tenantCtx, acc.AccountId, metricsProvider); err != nil {
			tenantCtx.GetLogger().Error("vertical rightsizing: account cannot be scanned",
				"account_id", acc.AccountId,
				"tenant_id", acc.TenantId,
				"metrics_provider", metricsProvider,
				"error", err)
			continue
		}

		if refuseErr := observability.RightsizingUnsupported(metricsProvider); refuseErr != nil {
			tenantCtx.GetLogger().Info("vertical rightsizing skipped",
				"account_id", acc.AccountId, "tenant_id", acc.TenantId, "reason", refuseErr.Error())
			continue
		}

		_, err := ml.TriggerVerticalRightsizing(tenantCtx, request)
		if err != nil {
			tenantCtx.GetLogger().Error("vertical rightsizing: error triggering for account",
				"account_id", acc.AccountId,
				"tenant_id", acc.TenantId,
				"error", err)
		}
	}

	return nil
}
