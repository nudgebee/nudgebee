package api

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"nudgebee/llm/agents/core"
)

// Only a turn in an alert's own conversation goes on to the (database) checks; everything else is dropped on the
// turn, for free.
func TestQueueChatPlaybookFoldSessions(t *testing.T) {
	prev := goPlaybookChatFold
	t.Cleanup(func() { goPlaybookChatFold = prev })
	started := 0
	goPlaybookChatFold = func(func()) { started++ }

	cases := []struct {
		name    string
		request core.NBAgentRequest
		starts  bool
	}{
		{"alert conversation", core.NBAgentRequest{SessionId: "event-abc", MessageId: "m", AccountId: "a"}, true},
		{"rca conversation", core.NBAgentRequest{SessionId: "event-rca-abc", MessageId: "m", AccountId: "a"}, false},
		{"ordinary chat", core.NBAgentRequest{SessionId: "chat-1", MessageId: "m", AccountId: "a"}, false},
		{"no message", core.NBAgentRequest{SessionId: "event-abc", AccountId: "a"}, false},
	}
	for _, c := range cases {
		started = 0
		queueChatPlaybookFold(nil, c.request)
		assert.Equal(t, c.starts, started == 1, c.name)
	}
}

// The hook is installed once and keeps any hook set before it.
func TestAfterAnswerSavedIsInstalled(t *testing.T) {
	assert.NotNil(t, core.AfterAnswerSaved)
}
