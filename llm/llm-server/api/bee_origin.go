package api

import (
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"

	"nudgebee/llm/config"
	toolcore "nudgebee/llm/tools/core"
)

// The Worker Bee whose run asked for a request (a pull request the code agent opens names it) comes only
// from these headers, which runbook-server sets on its own calls. The app gateway never forwards a
// client's headers, so a chat or API caller cannot set them, and a bee named in a request's body is
// dropped. Like a run claim, they are trusted only as far as the service token: with no token
// configured, nobody can name a bee.
const (
	beeHeader            = "X-NB-Bee"
	beeDisplayNameHeader = "X-NB-Bee-Display-Name"
	beeRunIdHeader       = "X-NB-Bee-Run-Id"
)

// trustBeeOrigin replaces the bee in a request's config with the one its headers carry, if any.
func trustBeeOrigin(c *gin.Context, cfg *toolcore.NBQueryConfig) {
	cfg.Bee, cfg.BeeDisplayName, cfg.BeeRunId = "", "", ""
	runId := strings.TrimSpace(c.GetHeader(beeRunIdHeader))
	if runId == "" || config.Config.LlmServerToken == "" {
		return
	}
	name, err := url.QueryUnescape(c.GetHeader(beeDisplayNameHeader))
	if err != nil {
		name = ""
	}
	cfg.Bee = strings.TrimSpace(c.GetHeader(beeHeader))
	cfg.BeeDisplayName = name
	cfg.BeeRunId = runId
}
