package core

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
)

// A panic while composing memory must not take down the process (it runs on its
// own goroutine, out of reach of any caller's recover) or leave executeAgent
// waiting on the channel: the helper logs it and sends an empty value.
func TestComposeMemoryV2Into_RecoversPanic(t *testing.T) {
	original := ComposeMemoryV2BlockFn
	t.Cleanup(func() { ComposeMemoryV2BlockFn = original })
	ComposeMemoryV2BlockFn = func(*security.RequestContext, NBAgentRequest, NBAgent) MemoryPromptParts {
		panic("compose failed")
	}

	ch := make(chan MemoryPromptParts, 1)
	go composeMemoryV2Into(security.NewRequestContextForSuperAdmin(), ch, NBAgentRequest{}, nil)

	select {
	case got := <-ch:
		assert.Equal(t, MemoryPromptParts{}, got)
	case <-time.After(5 * time.Second):
		t.Fatal("no value sent after the panic; executeAgent would wait forever")
	}
}

func TestBuildMemoryNotebookInto_RecoversPanic(t *testing.T) {
	ch := make(chan string, 1)
	// A nil agent panics on its first method call.
	go buildMemoryNotebookInto(security.NewRequestContextForSuperAdmin(), ch, NBAgentRequest{}, nil, nil)

	select {
	case got := <-ch:
		assert.Empty(t, got)
	case <-time.After(5 * time.Second):
		t.Fatal("no value sent after the panic; executeAgent would wait forever")
	}
}

// Composing can also simply never finish, which the panic guard above cannot
// catch. The turn must then be answered without memory rather than waiting on
// it indefinitely (#41573).
func TestWaitForMemoryParts_GivesUpAtItsDeadline(t *testing.T) {
	prev := config.Config.MemoryComposeTimeoutMs
	t.Cleanup(func() { config.Config.MemoryComposeTimeoutMs = prev })
	config.Config.MemoryComposeTimeoutMs = 50

	ch := make(chan MemoryPromptParts, 1) // as executeAgent builds it: buffered
	started := time.Now()
	got := waitForMemoryParts(security.NewRequestContextForSuperAdmin(), ch)

	assert.Equal(t, MemoryPromptParts{}, got, "no memory rather than a stalled turn")
	assert.Less(t, time.Since(started), 5*time.Second, "the deadline did not apply")

	// A compose that finishes after we gave up has somewhere to land, so its
	// goroutine ends instead of leaking on a blocked send.
	done := make(chan struct{})
	go func() { ch <- MemoryPromptParts{Memory: "late"}; close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a late compose blocked on the send; the goroutine would leak")
	}
}

func TestWaitForMemoryParts_ReturnsWhatComposeProduced(t *testing.T) {
	prev := config.Config.MemoryComposeTimeoutMs
	t.Cleanup(func() { config.Config.MemoryComposeTimeoutMs = prev })
	config.Config.MemoryComposeTimeoutMs = 5000

	ch := make(chan MemoryPromptParts, 1)
	ch <- MemoryPromptParts{Memory: "<user_memory>…</user_memory>", Style: "terse"}
	got := waitForMemoryParts(security.NewRequestContextForSuperAdmin(), ch)

	assert.Equal(t, "<user_memory>…</user_memory>", got.Memory)
	assert.Equal(t, "terse", got.Style)
}

// The module-off path waited on its notebook goroutine with no deadline
// either, so it is bounded the same way.
func TestWaitForMemoryNotebook_GivesUpAtItsDeadline(t *testing.T) {
	prev := config.Config.MemoryComposeTimeoutMs
	t.Cleanup(func() { config.Config.MemoryComposeTimeoutMs = prev })
	config.Config.MemoryComposeTimeoutMs = 50

	ch := make(chan string, 1)
	started := time.Now()
	got := waitForMemoryNotebook(security.NewRequestContextForSuperAdmin(), ch)

	assert.Empty(t, got, "no notebook rather than a stalled turn")
	assert.Less(t, time.Since(started), 5*time.Second, "the deadline did not apply")

	done := make(chan struct{})
	go func() { ch <- "late"; close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a late notebook blocked on the send; the goroutine would leak")
	}
}

func TestWaitForMemoryNotebook_ReturnsTheNotebook(t *testing.T) {
	prev := config.Config.MemoryComposeTimeoutMs
	t.Cleanup(func() { config.Config.MemoryComposeTimeoutMs = prev })
	config.Config.MemoryComposeTimeoutMs = 5000

	ch := make(chan string, 1)
	ch <- "notebook contents"
	assert.Equal(t, "notebook contents", waitForMemoryNotebook(security.NewRequestContextForSuperAdmin(), ch))
}

// A turn whose caller has gone should not hold its goroutine for the rest of
// the deadline, so both waits also watch the request context.
func TestMemoryWaitsStopWhenTheRequestIsCancelled(t *testing.T) {
	prev := config.Config.MemoryComposeTimeoutMs
	t.Cleanup(func() { config.Config.MemoryComposeTimeoutMs = prev })
	config.Config.MemoryComposeTimeoutMs = 600000 // far beyond the test

	goCtx, cancel := context.WithCancel(context.Background())
	ctx := security.NewRequestContextForSuperAdmin()
	ctx.SetContext(goCtx)
	cancel()

	started := time.Now()
	assert.Equal(t, MemoryPromptParts{}, waitForMemoryParts(ctx, make(chan MemoryPromptParts, 1)))
	assert.Empty(t, waitForMemoryNotebook(ctx, make(chan string, 1)))
	assert.Less(t, time.Since(started), 5*time.Second, "cancellation should end both waits at once")
}
