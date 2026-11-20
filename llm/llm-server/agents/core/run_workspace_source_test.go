package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A run nobody is watching gets its own workspace directory; a person's chat
// keeps the conversation's, so a later turn still finds what an earlier turn
// saved there.
func TestOnlyUnattendedSourcesGetTheirOwnWorkspace(t *testing.T) {
	for _, source := range []ConversationSource{
		ConversationSourceInvestigation,
		ConversationSourceAutomation,
		ConversationSourceInstantNotification,
	} {
		assert.True(t, isOwnRunWorkspaceSource(source), "%s reuses one conversation per alert or run", source)
	}

	for _, source := range []ConversationSource{
		ConversationSourceUserInvestigation,
		ConversationSourceUserInvestigationCLI,
		ConversationSourceLogQuery,
		ConversationSourcePrometheusQuery,
		ConversationSourceDashboardBuilder,
		ConversationSourceWorkflowBuilder,
		ConversationSourceOptimize,
		"",
	} {
		assert.False(t, isOwnRunWorkspaceSource(source), "%s is a person's session", source)
	}
}
