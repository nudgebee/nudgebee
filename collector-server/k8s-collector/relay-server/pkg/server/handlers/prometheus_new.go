// pkg/server/handlers/prometheus_new.go
package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"nudgebee/relay-server/pkg/config"
	"nudgebee/relay-server/pkg/db"
	"nudgebee/relay-server/pkg/mq"
	"nudgebee/relay-server/pkg/signing"
	"nudgebee/relay-server/pkg/utils"
)

func NewPrometheusHandler(
	store db.AgentStore,
	rpcClient mq.RPCClient,
	topo *mq.Topology,
	cfg *config.Config,
	signer *signing.Signer,
	tracer *trace.Tracer,
	meter *metric.Meter,
	rootLogger *slog.Logger,
) gin.HandlerFunc {
	return func(c *gin.Context) {
		// 1) Extract account ID
		acct := c.GetHeader("X-NB-ACCOUNT-ID")
		if acct == "" {
			rootLogger.Error("missing X-NB-ACCOUNT-ID header")
			c.JSON(http.StatusBadRequest, utils.BuildError(400, "missing account_id"))
			return
		}
		c.Set("accountID", acct)

		logger, _, _ := utils.BuildContextFromPayload(c, tracer, meter, rootLogger)
		if !requireCallerScope(c, store, logger, cfg, acct, "k8s") {
			return
		}

		reqID := c.Request.Header.Get("X-NB-REQUEST-ID")
		if reqID == "" {
			reqID = uuid.NewString()
			c.Request.Header.Set("X-NB-REQUEST-ID", reqID)
		}
		// 2) Serialize the incoming HTTP request for Prometheus
		httpReq, err := utils.SerializePrometheusHTTPRequest(c.Request)
		if err != nil {
			logger.Error("failed to serialize HTTP request", "err", err)
			c.JSON(http.StatusBadRequest, utils.BuildError(400, "failed to read request body"))
			return
		}

		// Prometheus always goes through k8s agent
		agentType := c.GetHeader("X-NB-Agent-Type")
		if agentType == "" {
			agentType = "k8s"
		}

		// 3) WS vs HTTP fallback
		allowed, fallbackURL, err := store.IsWSEnabled(c.Request.Context(), acct, agentType)
		if err != nil {
			logger.Error("failed to check WS permission", "account_id", acct, "err", err)
			c.JSON(http.StatusInternalServerError, utils.BuildError(500, "internal server error"))
			return
		}
		if !allowed {
			logger.Info("WS disabled for prometheus proxy, falling back", "account", acct, "url", fallbackURL)
			utils.FallbackGrafana(c, logger, fallbackURL, *httpReq)
			return
		}

		// An account whose agent never registered has no request queue, so a
		// publish would be unroutable: the broker drops it and fires the
		// RabbitMQ unroutable-messages alert. Fail fast like the other relay
		// handlers instead of waiting out the RPC timeout.
		connected, err := store.IsAgentConnected(c.Request.Context(), acct, agentType)
		if err != nil {
			logger.Error("failed to check agent connection", "account_id", acct, "err", err)
			c.JSON(http.StatusInternalServerError, utils.BuildError(500, "internal server error"))
			return
		}
		if !connected {
			logger.Info("agent not connected", "account", acct)
			c.JSON(http.StatusServiceUnavailable, utils.BuildError(http.StatusServiceUnavailable, "agent not connected"))
			return
		}

		// topology should already exist from register call

		// 5) Build and publish RPC payload

		payload, err := json.Marshal(httpReq)
		if err != nil {
			logger.Error("failed to marshal HTTP request", "err", err)
			c.JSON(http.StatusInternalServerError, utils.BuildError(500, "failed to serialize request"))
			return
		}
		if agentType == "k8s" && cfg.Signing.SignK8sEnabled {
			payload = signK8sMessage(payload, signing.KindHTTP, signer, logger)
		}
		routingKey := mq.RelayQueueName(acct, agentType)

		// 6) RPC call with timeout
		ctx, cancel := context.WithTimeout(c.Request.Context(), cfg.HTTP.WriteTimeout)
		defer cancel()

		logger.Info("publishing Prometheus RPC", "account", acct, "request_id", reqID, "routing_key", routingKey)
		respBytes, err := rpcClient.Call(ctx, cfg.RabbitMQ.ExchangeName, routingKey, payload, reqID)
		if err != nil {
			if refuseDuplicateRequestID(c, logger, err, reqID) {
				return
			}
			if errors.Is(err, mq.ErrUnroutable) {
				logger.Info("agent not connected", "account", acct, "request_id", reqID, "err", err)
				c.JSON(http.StatusServiceUnavailable, utils.BuildError(http.StatusServiceUnavailable, "agent not connected"))
				return
			}
			logger.Error("Prometheus RPC call failed", "request_id", reqID, "err", err)
			c.JSON(http.StatusGatewayTimeout, utils.BuildError(504, "timeout waiting for agent"))
			return
		}

		// Unwrap AgentResponse → HTTPResponse and write it out.
		ar, err := writeProxiedReply(c, respBytes)
		switch {
		case errors.Is(err, errProxyBodyWrite):
			logger.Error("failed to write Prometheus proxy response", "request_id", reqID, "err", err)
		case err != nil:
			logger.Error("failed to unwrap Prometheus proxy reply", "request_id", reqID, "err", err)
		case ar.Action == "error":
			logger.Warn("relay error reply", "request_id", ar.RequestID, "status", ar.StatusCode, "reason", ar.Data)
		default:
			logger.Info("wrote Prometheus proxy response", "request_id", reqID, "status", c.Writer.Status(), "bytes", c.Writer.Size())
		}
	}
}
