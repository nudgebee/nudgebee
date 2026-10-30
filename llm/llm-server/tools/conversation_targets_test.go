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
