package api

import (
	"fmt"
	"log/slog"
	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/integrations/core"
	"nudgebee/services/internal/database"
	"nudgebee/services/secretrotation"
	"nudgebee/services/security"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

func handleIntegrationApis(r *gin.Engine, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) {
	groupV2 := r.Group("/v1/integration")

	groupV2.POST("/list_integration_config", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "integration_list_config")
		payload := map[string]string{}
		err := c.ShouldBindJSON(&payload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "integration_list_config", "invalid_json")
			logger.Error("integration: error binding request", "error", err)
			RespondError(c, err)
			return
		}
		tenantId := c.Request.Header.Get("x-tenant-id")
		if tenantId == "" {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "integration_list_config", "missing_tenant_id")
			c.JSON(400, common.ErrorActionBadRequest("tenant id is required"))
			return
		}
		resp, err := core.ListIntegrationConfigs(security.NewRequestContextForTenantAdmin(tenantId, logger, tracer, meter), payload["account_id"], payload["integration_name"])
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "integration_list_config", "list_config_failed")
			logger.Error("integration: error creating access", "error", err)
			RespondError(c, err)
			return
		}

		c.JSON(200, map[string]any{
			"data": resp,
		})
	})

	// Internal: notifications-server calls this when the bot is removed from a
	// space (REMOVED_FROM_SPACE) to drop the now-dead binding. X-ACTION-TOKEN is
	// enforced by the global middleware.
	groupV2.POST("/google-chat/unbind", func(c *gin.Context) {
		var body struct {
			SpaceId string `json:"space_id"`
		}
		if err := c.ShouldBindJSON(&body); err != nil || body.SpaceId == "" {
			c.JSON(400, common.ErrorActionBadRequest("space_id is required"))
			return
		}
		deleted, err := core.DeleteGoogleChatSpaceBinding(body.SpaceId)
		if err != nil {
			logger.Error("integration: failed to delete google chat binding", "error", err, "space_id", body.SpaceId)
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"deleted": deleted})
	})

	// Internal: one-off, operator-triggered backfill of legacy messaging_platforms
	// (Slack) into the encrypted integrations table. Idempotent and
	// cross-tenant; X-ACTION-TOKEN is enforced by the global middleware. Operators
	// POST here once after deploying the storage migration.
	groupV2.POST("/messaging/backfill", func(c *gin.Context) {
		result, err := core.BackfillMessagingIntegrations(logger, tracer, meter)
		if err != nil {
			logger.Error("integration: messaging backfill failed", "error", err)
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, result)
	})

	// Internal: one-off, operator-triggered backfill that encrypts Confluence
	// integration tokens stored as plaintext before the token field was marked
	// encrypted (issue #31697). Idempotent — only rewrites is_encrypted=false
	// rows. X-ACTION-TOKEN is enforced by the global middleware. Operators POST
	// here once after deploying the encryption change.
	groupV2.POST("/confluence/backfill_token_encryption", func(c *gin.Context) {
		result, err := core.BackfillConfluenceTokenEncryption(c.Request.Context(), logger)
		if err != nil {
			logger.Error("integration: confluence token backfill failed", "error", err)
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, result)
	})

	// Internal: operator-triggered re-encryption of every stored secret under the
	// current NUDGEBEE_ENCRYPTION_KEY, for a key rotation (see package
	// secretrotation). Body {"census_only": true} counts and writes nothing.
	// Idempotent and resumable: rerun until previous_only is zero. Cross-tenant;
	// X-ACTION-TOKEN is enforced by the global middleware.
	groupV2.POST("/encryption/reencrypt", func(c *gin.Context) {
		// The global token check passes every request when the token is unset;
		// a cross-tenant bulk write must not run on such an install.
		if config.Config.ServiceApiServerToken == "" {
			c.JSON(403, gin.H{"error": "ACTION_API_SERVER_TOKEN is not set; refusing to run"})
			return
		}
		var body struct {
			CensusOnly  bool   `json:"census_only"`
			ExpectKeyFp string `json:"expect_key_fp"`
		}
		if c.Request.ContentLength != 0 {
			if err := c.ShouldBindJSON(&body); err != nil {
				c.JSON(400, common.ErrorActionBadRequest("invalid body: "+err.Error()))
				return
			}
		}
		dbms, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		opts := secretrotation.DefaultOptions()
		opts.CensusOnly = body.CensusOnly
		opts.ExpectKeyFp = body.ExpectKeyFp
		result, err := secretrotation.Run(c.Request.Context(), dbms.Db, logger, opts)
		if err != nil {
			logger.Error("integration: secret re-encryption failed", "error", err)
			c.JSON(500, gin.H{"error": err.Error(), "partial": result})
			return
		}
		c.JSON(200, result)
	})

	groupV2.POST("/webhook_request", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "integration_webhook_request")
		payload := map[string]any{}
		err := c.ShouldBindJSON(&payload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "integration_webhook_request", "invalid_json")
			logger.Error("integration: error binding request", "error", err)
			RespondError(c, err)
			return
		}

		// JSON decodes headers as map[string]any, never map[string]string, so each
		// field is checked rather than asserted: a wrong type is the caller's
		// mistake, not a panic.
		requestURL, urlOk := payload["url"].(string)
		webhookPayload, payloadOk := payload["payload"].(string)
		rawHeaders, headersOk := payload["headers"].(map[string]any)
		if !urlOk || !payloadOk || !headersOk {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "integration_webhook_request", "invalid_payload")
			c.JSON(400, common.ErrorActionBadRequest("invalid request payload: url and payload must be strings, headers an object"))
			return
		}
		headers := make(map[string]string, len(rawHeaders))
		for k, v := range rawHeaders {
			switch val := v.(type) {
			case nil:
			case string:
				headers[k] = val
			default:
				headers[k] = fmt.Sprint(val)
			}
		}

		err = core.ProcessEventWebook(security.NewRequestContextForSuperAdmin(logger, tracer, meter), requestURL, headers, webhookPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "integration_webhook_request", "process_webhook_failed")
			logger.Error("integration: error creating access", "error", err)
			RespondError(c, err)
			return
		}

		c.JSON(200, map[string]string{"message": "success"})
	})

	groupV2.POST("/replay_webhook", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "integration_replay_webhook")
		payload := map[string]string{}
		err := c.ShouldBindJSON(&payload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "integration_replay_webhook", "invalid_json")
			logger.Error("integration: error binding request", "error", err)
			RespondError(c, err)
			return
		}

		if payload["webhook_event_id"] == "" {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "integration_replay_webhook", "missing_webhook_event_id")
			logger.Error("integration: webhook_event_id is required")
			c.JSON(400, common.ErrorActionBadRequest("webhook_event_id is required"))
			return
		}

		err = core.ReplayWebhookEvent(security.NewRequestContextForSuperAdmin(logger, tracer, meter), payload["webhook_event_id"])
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "integration_replay_webhook", "replay_webhook_failed")
			logger.Error("integration: error replaying webhook event", "error", err)
			RespondError(c, err)
			return
		}

		c.JSON(200, map[string]string{"message": "webhook event replayed successfully"})
	})

}
