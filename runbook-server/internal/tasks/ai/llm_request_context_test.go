package ai

import (
	"context"
	"testing"
	"time"

	"nudgebee/runbook/internal/tasks/testutils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The step's timeout must reach the wait on the agent (#40968).
func TestLLMRequestContext_CarriesTheStepDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	want, _ := ctx.Deadline()

	reqCtx := llmRequestContext(&testutils.MockTaskContext{Ctx: ctx, Tenant: "t", User: "u", Account: "a"})

	got, ok := reqCtx.GetContext().Deadline()
	require.True(t, ok, "the request context must carry the activity's deadline")
	assert.Equal(t, want, got)
	assert.Equal(t, "t", reqCtx.GetSecurityContext().GetTenantId())
}

func TestLLMRequestContext_WithoutTaskContext(t *testing.T) {
	reqCtx := llmRequestContext(&testutils.MockTaskContext{Tenant: "t", User: "u", Account: "a"})
	require.NotNil(t, reqCtx.GetContext())
	_, ok := reqCtx.GetContext().Deadline()
	assert.False(t, ok)
}
