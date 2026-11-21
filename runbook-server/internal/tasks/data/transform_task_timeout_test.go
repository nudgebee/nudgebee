package data

import (
	"context"
	"testing"
	"time"

	"nudgebee/runbook/internal/tasks/testutils"

	"github.com/dop251/goja"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runEndlessScript(t *testing.T, ctx context.Context) error {
	t.Helper()
	taskCtx := testutils.NewTestTaskContextWithContext(ctx, "test-tenant", "test-account", "test-user", &MockLogger{})
	done := make(chan error, 1)
	go func() {
		_, err := (&TransformTask{}).Execute(taskCtx, map[string]any{
			"scriptType": "javascript",
			"expression": "while (true) {}",
			"input":      "{}",
		})
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("javascript transform kept running after its context ended")
		return nil
	}
}

func TestTransformTask_JavaScriptStopsAtDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	err := runEndlessScript(t, ctx)

	require.Error(t, err)
	assert.Contains(t, err.Error(), context.DeadlineExceeded.Error())
}

func TestTransformTask_JavaScriptStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)

	err := runEndlessScript(t, ctx)

	require.Error(t, err)
	assert.Contains(t, err.Error(), context.Canceled.Error())
}

func TestTransformTask_JavaScriptStopsAfterDefaultCap(t *testing.T) {
	orig := inlineScriptTimeout
	inlineScriptTimeout = 100 * time.Millisecond
	defer func() { inlineScriptTimeout = orig }()

	err := runEndlessScript(t, context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), context.DeadlineExceeded.Error())
}

// The cap applies even when the step's own timeout is longer.
func TestTransformTask_JavaScriptCapAppliesUnderLongerStepTimeout(t *testing.T) {
	orig := inlineScriptTimeout
	inlineScriptTimeout = 100 * time.Millisecond
	defer func() { inlineScriptTimeout = orig }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	err := runEndlessScript(t, ctx)

	require.Error(t, err)
	assert.Contains(t, err.Error(), context.DeadlineExceeded.Error())
}

// Endless recursion ends in a stack-overflow error instead of growing the
// heap until the timeout.
func TestTransformTask_JavaScriptRecursionIsBounded(t *testing.T) {
	start := time.Now()
	_, err := (&TransformTask{}).Execute(GetTestTaskContext(), map[string]any{
		"scriptType": "javascript",
		"expression": "function f(x) { return f(x) + 1 } f(1)",
		"input":      "{}",
	})

	var overflow *goja.StackOverflowError
	require.ErrorAs(t, err, &overflow)
	assert.Contains(t, err.Error(), "nested deeper than")
	assert.Less(t, time.Since(start), 5*time.Second)
}
