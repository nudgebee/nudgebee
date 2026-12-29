package api

import (
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"

	"nudgebee/llm/config"
	toolcore "nudgebee/llm/tools/core"
)

func beeOriginContext(headers map[string]string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/completions/chat", nil)
	for k, v := range headers {
		c.Request.Header.Set(k, v)
	}
	return c
}

func TestTrustBeeOrigin(t *testing.T) {
	old := config.Config.LlmServerToken
	defer func() { config.Config.LlmServerToken = old }()
	forged := toolcore.NBQueryConfig{Bee: "image_cve_fix", BeeDisplayName: "Anything", BeeRunId: "run-x"}

	t.Run("a bee in the request body is dropped", func(t *testing.T) {
		config.Config.LlmServerToken = "token"
		cfg := forged
		trustBeeOrigin(beeOriginContext(nil), &cfg)
		assert.Empty(t, cfg.Bee)
		assert.Empty(t, cfg.BeeDisplayName)
		assert.Empty(t, cfg.BeeRunId)
	})

	t.Run("the bee comes from the headers runbook-server sets", func(t *testing.T) {
		config.Config.LlmServerToken = "token"
		cfg := forged
		trustBeeOrigin(beeOriginContext(map[string]string{
			beeHeader:            "image_cve_fix",
			beeRunIdHeader:       "run-1",
			beeDisplayNameHeader: url.QueryEscape("Image CVE Fix Bee [prod]"),
		}), &cfg)
		assert.Equal(t, "image_cve_fix", cfg.Bee)
		assert.Equal(t, "Image CVE Fix Bee [prod]", cfg.BeeDisplayName)
		assert.Equal(t, "run-1", cfg.BeeRunId)
	})

	t.Run("no bee without a service token", func(t *testing.T) {
		config.Config.LlmServerToken = ""
		cfg := toolcore.NBQueryConfig{}
		trustBeeOrigin(beeOriginContext(map[string]string{beeHeader: "b", beeRunIdHeader: "run-1"}), &cfg)
		assert.Empty(t, cfg.BeeRunId)
	})
}
