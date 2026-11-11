//go:build e2e

package api

import (
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTools_List(t *testing.T) {
	sc := security.NewRequestContextForTenantAccountAdmin(os.Getenv("TEST_TENANT"), os.Getenv("TEST_USER"), []string{})

	tools := core.ListTools(sc, os.Getenv("TEST_ACCOUNT"))
	assert.NotEmpty(t, tools)
}
