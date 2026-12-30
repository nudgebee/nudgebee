package ratelimit

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm-gateway/common"
)

// #44561: the refusal names the reset as a presentation time, the one shape the page shows in each reader's own zone.
func TestMiddleware_RefusalNamesTheResetAsAPresentationTime(t *testing.T) {
	gin.SetMode(gin.TestMode)
	l := New(NewMemStore(), fakeSource{[]Limit{
		{TenantID: "t", Metric: MetricRequests, Period: PeriodMonth, Value: 1, Enabled: true},
	}})
	call := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		Middleware(l)(c)
		return rec
	}
	require.Equal(t, http.StatusOK, call().Code, "the first request is under the cap")

	before := ResetAt(PeriodMonth, time.Now())
	rec := call()
	after := ResetAt(PeriodMonth, time.Now())
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	var body struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "rate_limit_exceeded", body.Error.Type)
	want := func(reset time.Time) string {
		return fmt.Sprintf("requests limit exceeded for tenant (month window); resets at %s", common.PresentationTime(reset))
	}
	// A month boundary between the two reads moves the reset; either side is right.
	assert.Contains(t, []string{want(before), want(after)}, body.Error.Message)
}
