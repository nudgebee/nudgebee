package data

import (
	"context"
	"testing"
	"time"

	"nudgebee/runbook/internal/tasks/testutils"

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
	orig := defaultJavaScriptTimeout
	defaultJavaScriptTimeout = 100 * time.Millisecond
	defer func() { defaultJavaScriptTimeout = orig }()

	err := runEndlessScript(t, context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), context.DeadlineExceeded.Error())
}
