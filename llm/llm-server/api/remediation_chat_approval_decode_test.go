package api

import (
	"testing"

	"nudgebee/llm/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ChatApproval is set only by the chat path (remediation_tools.go); its comment
// says it is never read from a request body. Before the decoder honoured
// json:"-", a remediation_execute body {"-": {"ApprovalKey": …, "ApprovedBy": …}}
// filled it, and stepDecision recorded the decision under that key with that
// approved_by.
func TestRemediationExecuteChatApprovalIsNotReadFromTheBody(t *testing.T) {
	var req RemediationExecuteRequest
	require.NoError(t, common.DecodeMapToStruct(map[string]any{
		"event_id": "e1",
		"-":        map[string]any{"ApprovalKey": "k:msg", "ApprovedBy": "someone-else"},
	}, &req))
	assert.Equal(t, "e1", req.EventId)
	assert.Nil(t, req.ChatApproval)
}
