package tools

import (
	"errors"
	"testing"

	"nudgebee/llm/common"
	"nudgebee/llm/events"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const enricherEvidence = `[{"type":"markdown","additional_info":{"type":"nubi_enricher"},"llm_response":{"session_id":"enricher-session"}}]`

// enrichedRow enriches one event whose evidence names a conversation, and
// returns what the row shows of it and how many visibility checks ran.
func enrichedRow(t *testing.T, source string, rule func(*security.SecurityContext, string) (bool, error)) (string, int) {
	t.Helper()
	raw, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	db := sqlx.NewDb(raw, "sqlmock")
	common.RegisterDatabaseManagerHook(common.Metastore, func() (*common.DatabaseManager, error) { return &common.DatabaseManager{Db: db}, nil })
	t.Cleanup(func() { common.RegisterDatabaseManagerHook(common.Metastore, nil) })
	mock.ExpectQuery("from llm_conversation_messages").WillReturnRows(
		sqlmock.NewRows([]string{"id", "session_id", "message", "response"}).AddRow("conv-1", "enricher-session", "why?", "another conversation's answer"))

	checks := 0
	prev := ConversationVisibleTo
	ConversationVisibleTo = func(sc *security.SecurityContext, id string) (bool, error) {
		checks++
		assert.Equal(t, "conv-1", id)
		return rule(sc, id)
	}
	t.Cleanup(func() { ConversationVisibleTo = prev })

	row := map[string]any{"id": "event-1", "evidences": enricherEvidence}
	EventsExecuteTool{}.enrichData(core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), Source: source}, []map[string]any{row})

	investigate, ok := row["evidences"].(events.InvestigateData)
	require.True(t, ok)
	if len(investigate.Markdowns) == 0 {
		return "", checks
	}
	return investigate.Markdowns[0].Insight[0].Message, checks
}

func TestEnrichData_APersonsRunReadsAsThatPerson(t *testing.T) {
	const answer = "another conversation's answer"
	visible := func(*security.SecurityContext, string) (bool, error) { return true, nil }
	hidden := func(*security.SecurityContext, string) (bool, error) { return false, nil }

	got, _ := enrichedRow(t, "UserInvestigation", visible)
	assert.Equal(t, answer, got)

	got, _ = enrichedRow(t, "UserInvestigation", hidden)
	assert.Empty(t, got, "a hidden conversation reads like a session with no messages")

	got, _ = enrichedRow(t, "UserInvestigation", func(*security.SecurityContext, string) (bool, error) {
		return true, errors.New("database down")
	})
	assert.Empty(t, got, "a failed check shows nothing")
}

func TestEnrichData_ASlackChatOrUnknownSourceIsChecked(t *testing.T) {
	for _, source := range []string{"InstantNotification", ""} {
		got, checks := enrichedRow(t, source, func(*security.SecurityContext, string) (bool, error) { return false, nil })
		assert.Empty(t, got, source)
		assert.Equal(t, 1, checks, source)
	}
}

func TestEnrichData_AnEventRunIsNotChecked(t *testing.T) {
	for _, source := range []string{"Investigation", "Automation"} {
		got, checks := enrichedRow(t, source, func(*security.SecurityContext, string) (bool, error) { return false, nil })
		assert.Equal(t, "another conversation's answer", got, source)
		assert.Zero(t, checks, source)
	}
}
