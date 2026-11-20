package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/security"

	"github.com/gin-gonic/gin"
)

// A kg_get_complete_graph answer over the node limit is refused with 413 and a body
// the knowledge graph page recognises by its code (#44642). The app gateway forwards
// this body as errors[].extensions.upstream.body.
func TestKGNodeLimitRefusalIsA413WithACode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/rpc/knowledge-graph", nil)
	ctx := security.NewRequestContext(context.Background(), security.NewSecurityContextForTenantAdmin("t1"),
		slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)

	respondKGNodeLimitExceeded(c, ctx, 10000, fmt.Errorf("tenant has more than 10000 nodes: %w", core.ErrNodeLimitExceeded))

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", w.Code)
	}
	var body struct {
		Message  string `json:"message"`
		Code     string `json:"code"`
		MaxNodes int    `json:"max_nodes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, w.Body.String())
	}
	if body.Code != "kg_node_limit_exceeded" || body.MaxNodes != 10000 || body.Message == "" {
		t.Fatalf("body = %+v, want code kg_node_limit_exceeded, max_nodes 10000 and a message", body)
	}
}
