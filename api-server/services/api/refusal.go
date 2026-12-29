package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// Codes of the refusals below. A client branches on the code, not on the status or
// the message: the app gateway forwards the body as errors[].extensions.upstream.body.
const (
	refusalKGNodeLimitExceeded   = "kg_node_limit_exceeded"
	refusalQueryResponseTooLarge = "query_response_too_large"
	refusalExportTooManyRows     = "export_too_many_rows"
)

// respondRefusedTooBroad answers a request whose whole answer is too large to send
// (#44642): 400, a message that says how to narrow it, and a code. Never part of the
// answer instead: half a graph, page or export taken for all of it is worse than a
// refusal.
//
// 400, not 413: RFC 9110 defines 413 for request content that is too large, and
// proxies and clients read it as "your upload was too big". Here the request is
// small and what it asks for is too broad — the same family as a limit above the
// maximum, which the query engine already answers with 400 (query.ValidatePageBounds).
func respondRefusedTooBroad(c *gin.Context, code, message string, extra gin.H) {
	body := gin.H{"message": message, "code": code}
	for k, v := range extra {
		body[k] = v
	}
	c.JSON(http.StatusBadRequest, body)
}
