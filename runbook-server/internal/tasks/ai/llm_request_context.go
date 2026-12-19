package ai

import (
	"nudgebee/runbook/internal/tasks/types"
	"nudgebee/runbook/services/security"
)

// llmRequestContext is the request context for a step that waits on an agent's
// answer. GetNewRequestContext starts from context.Background, so without the
// activity's context the wait never sees the step's timeout: it falls back to the
// attempt cap (about 15 minutes) and keeps polling, and the conversation keeps
// running, after Temporal has already failed the step (#40968).
func llmRequestContext(taskCtx types.TaskContext) *security.RequestContext {
	reqCtx := taskCtx.GetNewRequestContext()
	if ctx := taskCtx.GetContext(); ctx != nil {
		return reqCtx.WithContext(ctx)
	}
	return reqCtx
}
