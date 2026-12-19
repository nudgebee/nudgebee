package api

import (
	"errors"
	"github.com/google/uuid"
	"strings"
	"testing"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/events"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"

	"github.com/stretchr/testify/assert"
)

// runbookRefDao embeds IConversationDao so it satisfies the interface while
// overriding only SaveAgentReferences. Any other method would nil-panic —
// intentional: saveEventRunbookReference must not touch anything else.
type runbookRefDao struct {
	core.IConversationDao
	saved                          []core.AgentReference
	accountID, convID, msgID, agID string
}

func (d *runbookRefDao) SaveAgentReferences(accountId, conversationId, messageId, agentId string, references []core.AgentReference) error {
	d.accountID, d.convID, d.msgID, d.agID = accountId, conversationId, messageId, agentId
	d.saved = append(d.saved, references...)
	return nil
}

func TestSaveEventRunbookReference(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()

	setDao := func(t *testing.T) *runbookRefDao {
		t.Helper()
		dao := &runbookRefDao{}
		core.SetConversationDao(dao)
		// nil resets the singleton; the next GetConversationDao rebuilds the
		// real one, so other tests are unaffected.
		t.Cleanup(func() { core.SetConversationDao(nil) })
		return dao
	}

	resp := core.NBAgentResponse{ConversationId: "conv-1", MessageId: "msg-1", AgentId: "agent-1"}
	ref := &tools.RunbookRef{
		Title:  "NBLLM Agent Latency P95 High — Runbook",
		URL:    "https://example.atlassian.net/wiki/pages/113836034",
		Source: "confluence",
		Text:   "Step 1 — Rule out the histogram artifact.",
	}

	t.Run("resolved runbook is saved as a knowledge_base reference", func(t *testing.T) {
		dao := setDao(t)
		saveEventRunbookReference(ctx, "acct-1", resp, ref)
		assert.Len(t, dao.saved, 1)
		got := dao.saved[0]
		assert.Equal(t, core.AgentReferenceTypeKB, got.Type)
		assert.True(t, strings.HasPrefix(got.ReferenceID, "runbook:"))
		assert.Equal(t, ref.URL, got.Metadata["url"])
		assert.Equal(t, ref.Title, got.Metadata["subject"])
		assert.Equal(t, ref.Title, got.Metadata["name"])
		assert.Equal(t, "confluence", got.Metadata["source"])
		assert.Equal(t, "event_runbook", got.Metadata["via"])
		assert.Equal(t, "Step 1 — Rule out the histogram artifact.", got.Metadata["content"])
		assert.Equal(t, "acct-1", dao.accountID)
		assert.Equal(t, "conv-1", dao.convID)
		assert.Equal(t, "msg-1", dao.msgID)
		assert.Equal(t, "agent-1", dao.agID)
	})

	t.Run("same url produces the same reference id across saves", func(t *testing.T) {
		dao := setDao(t)
		saveEventRunbookReference(ctx, "acct-1", resp, ref)
		saveEventRunbookReference(ctx, "acct-1", resp, ref)
		assert.Len(t, dao.saved, 2)
		assert.Equal(t, dao.saved[0].ReferenceID, dao.saved[1].ReferenceID)
	})

	t.Run("title falls back to the url when empty", func(t *testing.T) {
		dao := setDao(t)
		saveEventRunbookReference(ctx, "acct-1", resp, &tools.RunbookRef{URL: "https://runbooks.example.com/x", Source: "public"})
		assert.Len(t, dao.saved, 1)
		assert.Equal(t, "https://runbooks.example.com/x", dao.saved[0].Metadata["name"])
	})

	t.Run("nil ref, empty url, and missing conversation are all no-ops", func(t *testing.T) {
		dao := setDao(t)
		saveEventRunbookReference(ctx, "acct-1", resp, nil)
		saveEventRunbookReference(ctx, "acct-1", resp, &tools.RunbookRef{Title: "t", URL: "  "})
		saveEventRunbookReference(ctx, "acct-1", core.NBAgentResponse{}, ref)
		assert.Empty(t, dao.saved)
	})
}

func TestAppendFollowedProcedures(t *testing.T) {
	assert.Equal(t, "report", appendFollowedProcedures("report", nil), "no procedure loaded, report unchanged")
	got := appendFollowedProcedures("report\n", []string{"Disk full runbook", "Escalation SOP"})
	assert.Equal(t, "report\n\n**📖 Runbook followed:** Disk full runbook, Escalation SOP\n", got)
}

// The runbook footer needs the whole message: its id names the run to ask which procedures it loaded.
func TestLatestAgentGenerationMessage_ReturnsTheFinishedMessageNotJustItsText(t *testing.T) {
	agentName := "event_investigation"
	id := uuid.New()
	messages := []core.ConversationMessage{
		{ID: id, AgentName: &agentName, MessageType: string(core.MessageTypeGeneration), Response: "report", Status: core.ConversationStatusCompleted},
		{ID: uuid.New(), AgentName: &agentName, MessageType: string(core.MessageTypeGeneration), Response: "", Status: core.ConversationStatusInProgress},
	}

	// The newest generation is unfinished, so nothing is returned rather than an older report.
	_, found := latestAgentGenerationMessage(messages, agentName)
	assert.False(t, found)

	msg, found := latestAgentGenerationMessage(messages[:1], agentName)
	assert.True(t, found)
	assert.Equal(t, id, msg.ID)
	assert.Equal(t, "report", msg.Response)
}

// A reused investigation can come from an earlier firing of the fingerprint; its footer is read
// from that firing's messages and run, not this event's.
func TestReusedInvestigationSource(t *testing.T) {
	thisRun := events.EventRun{Id: "run-this"}
	earlierRun := events.EventRun{Id: "run-earlier"}
	runOf := func(eventId string) (events.EventRun, error) {
		assert.Equal(t, "evt-earlier", eventId)
		return earlierRun, nil
	}
	noLookup := func(string) (events.EventRun, error) {
		t.Fatal("must not look up a run")
		return events.EventRun{}, nil
	}

	t.Run("report from this event keeps this event and run", func(t *testing.T) {
		id, run, ok := reusedInvestigationSource("evt-this", thisRun, "evt-this", noLookup)
		assert.True(t, ok)
		assert.Equal(t, "evt-this", id)
		assert.Equal(t, thisRun, run)
	})
	t.Run("report without an event id keeps this event and run", func(t *testing.T) {
		id, run, ok := reusedInvestigationSource("evt-this", thisRun, "", noLookup)
		assert.True(t, ok)
		assert.Equal(t, "evt-this", id)
		assert.Equal(t, thisRun, run)
	})
	t.Run("earlier firing, loop on: that firing and its run", func(t *testing.T) {
		id, run, ok := reusedInvestigationSource("evt-this", thisRun, "evt-earlier", runOf)
		assert.True(t, ok)
		assert.Equal(t, "evt-earlier", id)
		assert.Equal(t, earlierRun, run)
	})
	t.Run("earlier firing, loop off: that firing, no run", func(t *testing.T) {
		id, run, ok := reusedInvestigationSource("evt-this", events.EventRun{}, "evt-earlier", noLookup)
		assert.True(t, ok)
		assert.Equal(t, "evt-earlier", id)
		assert.Equal(t, events.EventRun{}, run)
	})
	t.Run("earlier firing whose run cannot be read: no footer", func(t *testing.T) {
		_, _, ok := reusedInvestigationSource("evt-this", thisRun, "evt-earlier", func(string) (events.EventRun, error) {
			return events.EventRun{}, errors.New("db down")
		})
		assert.False(t, ok)
	})
	t.Run("earlier firing with no run of its own, loop on: no footer", func(t *testing.T) {
		_, _, ok := reusedInvestigationSource("evt-this", thisRun, "evt-earlier", func(string) (events.EventRun, error) {
			return events.EventRun{}, nil
		})
		assert.False(t, ok)
	})
}
