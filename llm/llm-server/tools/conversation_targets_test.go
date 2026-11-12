package tools

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// A target is written once per conversation; a failed write is retried on the
// next call rather than remembered.
func TestRecordConversationTarget(t *testing.T) {
	restore := insertConversationTarget
	t.Cleanup(func() { insertConversationTarget = restore })
	recordedConversationTargets.Purge()
	writes := 0
	fail := true
	insertConversationTarget = func(conversationID, kind, targetID, via string) error {
		writes++
		if fail {
			return errors.New("down")
		}
		return nil
	}

	require.Error(t, RecordConversationTarget("11111111-1111-1111-1111-111111111111", ConversationTargetAccount, "22222222-2222-2222-2222-222222222222", ConversationTargetViaTool),
		"a failed write is returned, so the caller withholds the result")
	fail = false
	require.NoError(t, RecordConversationTarget("11111111-1111-1111-1111-111111111111", ConversationTargetAccount, "22222222-2222-2222-2222-222222222222", ConversationTargetViaTool))
	require.NoError(t, RecordConversationTarget("11111111-1111-1111-1111-111111111111", ConversationTargetAccount, "22222222-2222-2222-2222-222222222222", ConversationTargetViaWorkspace))
	require.Equal(t, 2, writes, "the failed write is retried, then the target is not written again")

	require.NoError(t, RecordConversationTarget("", ConversationTargetAccount, "22222222-2222-2222-2222-222222222222", ConversationTargetViaTool))
	require.NoError(t, RecordConversationTarget("11111111-1111-1111-1111-111111111111", ConversationTargetIntegration, "", ConversationTargetViaTool))
	require.NoError(t, RecordConversationTarget("11111111-1111-1111-1111-111111111111", ConversationTargetIntegration, "legacy-config", ConversationTargetViaTool))
	require.Equal(t, 2, writes, "no conversation, no target or a non-uuid id: nothing to record")
}

// A selected target is written without being remembered, so its first use
// still reaches the database and turns the row into the way it was used.
func TestRecordConversationTarget_SelectedIsUpgradedByUse(t *testing.T) {
	restore := insertConversationTarget
	t.Cleanup(func() { insertConversationTarget = restore })
	recordedConversationTargets.Purge()
	var vias []string
	insertConversationTarget = func(_, _, _, via string) error {
		vias = append(vias, via)
		return nil
	}

	const conversation, account = "11111111-1111-1111-1111-111111111111", "33333333-3333-3333-3333-333333333333"
	require.NoError(t, RecordConversationTarget(conversation, ConversationTargetAccount, account, ConversationTargetViaSelected))
	require.NoError(t, RecordConversationTarget(conversation, ConversationTargetAccount, account, ConversationTargetViaTool))
	require.NoError(t, RecordConversationTarget(conversation, ConversationTargetAccount, account, ConversationTargetViaWorkspace))
	require.Equal(t, []string{ConversationTargetViaSelected, ConversationTargetViaTool}, vias)
}
