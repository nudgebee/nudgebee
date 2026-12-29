package ratelimit

import (
	"fmt"
	"net/http"
	"strconv"
	"time"

	"nudgebee/llm-gateway/auth"
	"nudgebee/llm-gateway/common"

	"github.com/gin-gonic/gin"
)

// Middleware rejects requests that exceed a configured quota (429). It runs after
// auth (needs identity) and before the provider call. Requests/tokens/cost limits
// with no configured value are simply absent, so this is a no-op for unlimited
// callers. Token/cost usage is reconciled post-response by the handler.
func Middleware(l *Limiter) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !l.Enabled() {
			c.Next()
			return
		}
		id := auth.FromContext(c)
		if ex := l.Check(c.Request.Context(), Scope{TenantID: id.TenantID, UserID: id.UserID}); ex != nil {
			if ex.Unavailable {
				c.Header("Retry-After", "5")
				c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{"type": "quota_unavailable",
					"message": fmt.Sprintf("%s limit for %s can't be checked right now; retry shortly", ex.Metric, ex.Scope)}})
				return
			}
			reset := ResetAt(ex.Period, time.Now())
			if secs := int(time.Until(reset).Seconds()) + 1; secs > 0 {
				c.Header("Retry-After", strconv.Itoa(secs))
			}
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
				"error": gin.H{
					"type": "rate_limit_exceeded",
					"message": fmt.Sprintf("%s limit exceeded for %s (%s window); resets at %s",
						ex.Metric, ex.Scope, ex.Period, common.PresentationTime(reset)),
				},
			})
			return
		}
		c.Next()
	}
}
