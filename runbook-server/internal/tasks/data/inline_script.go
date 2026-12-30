package data

import (
	"context"
	"time"

	"nudgebee/runbook/internal/tasks/types"
)

// inlineScriptTimeout caps a JSONata or JavaScript evaluation even when the
// step's own timeout is longer (10 minutes unless the workflow sets one).
// These scripts work on data already in memory, so running longer than this
// means runaway work, such as an endless loop or recursion growing the heap.
// A var so tests can shorten it.
var inlineScriptTimeout = 30 * time.Second

// maxJavaScriptCallDepth bounds how many JavaScript function calls may be
// nested at once (a recursive function's depth). goja keeps its call stack on
// the heap, so without a bound endless recursion grows memory until the
// timeout; with one it ends in a catchable stack-overflow error.
const maxJavaScriptCallDepth = 10000

// inlineScriptContext returns the step's context limited to inlineScriptTimeout.
// The earlier of the two deadlines applies.
func inlineScriptContext(taskCtx types.TaskContext) (context.Context, context.CancelFunc) {
	ctx := taskCtx.GetContext()
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, inlineScriptTimeout)
}
