package handlers

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"nudgebee/relay-server/pkg/config"
	"nudgebee/relay-server/pkg/db"
	"nudgebee/relay-server/pkg/server/metrics"
	"nudgebee/relay-server/pkg/utils"
)

// Caller-scope headers. Every client request should carry exactly one scope:
//
//	X-TENANT-ID           the tenant the caller acts for; it must own the account.
//	X-NB-PLATFORM-CALLER  "<service>/<purpose>" for background work with no tenant.
//
// X-USER-ID, when sent, is asserted by the caller and only logged.
const (
	headerTenantID       = "X-TENANT-ID"
	headerPlatformCaller = "X-NB-PLATFORM-CALLER"
	headerUserID         = "X-USER-ID"
)

// requireCallerScope checks the caller scope of a client request for
// accountID. It writes the error response and returns false on rejection.
//
//   - tenant scope: the tenant must own the account, else 403.
//   - platform scope: allowed, counted per caller.
//   - no scope: allowed and counted while cfg.Security.RequireCallerScope is
//     off, 403 when it is on.
//
// The shared secret is the only proof of who is calling, so the headers can be
// forged by anyone holding it. This stops a caller that names the wrong
// tenant's account by mistake, not a malicious one.
func requireCallerScope(c *gin.Context, store db.AgentStore, logger *slog.Logger, cfg *config.Config, accountID, agentType string) bool {
	route := c.FullPath()
	tenantID := strings.TrimSpace(c.GetHeader(headerTenantID))
	if tenantID == "" {
		caller := strings.TrimSpace(c.GetHeader(headerPlatformCaller))
		if len(caller) > 64 { // a metric label; keep a forged value from blowing up cardinality
			caller = strings.ToValidUTF8(caller[:64], "")
		}
		if caller != "" {
			countScope(c, route, "platform", caller)
			return true
		}
		countScope(c, route, "missing", "")
		logger.Warn("relay: missing caller scope",
			"route", route, "account_id", accountID, "remote_addr", c.ClientIP(),
			"asserted_user_id", c.GetHeader(headerUserID))
		if cfg != nil && cfg.Security.RequireCallerScope {
			c.AbortWithStatusJSON(http.StatusForbidden,
				utils.BuildError(http.StatusForbidden, "missing caller scope: send X-TENANT-ID or X-NB-PLATFORM-CALLER"))
			return false
		}
		return true
	}
	countScope(c, route, "tenant", "")
	// account ids are uuids; anything else would only fail in Postgres as a 500.
	if _, err := uuid.Parse(accountID); err != nil {
		c.AbortWithStatusJSON(http.StatusBadRequest, utils.BuildError(http.StatusBadRequest, "invalid account_id"))
		return false
	}
	owner, err := store.AccountTenant(c.Request.Context(), accountID, agentType)
	if err != nil {
		logger.Error("failed to look up account tenant", "account_id", accountID, "err", err)
		c.AbortWithStatusJSON(http.StatusInternalServerError, utils.BuildError(http.StatusInternalServerError, "internal server error"))
		return false
	}
	if !strings.EqualFold(owner, tenantID) {
		logger.Warn("account does not belong to tenant", "route", route, "account_id", accountID,
			"tenant_id", tenantID, "asserted_user_id", c.GetHeader(headerUserID))
		c.AbortWithStatusJSON(http.StatusForbidden, utils.BuildError(http.StatusForbidden, "account does not belong to tenant"))
		return false
	}
	return true
}

func countScope(c *gin.Context, route, scope, caller string) {
	metrics.ClientRequestsByScope.Add(c.Request.Context(), 1, metric.WithAttributes(
		attribute.String("route", route),
		attribute.String("scope", scope),
		attribute.String("caller", caller),
	))
}
