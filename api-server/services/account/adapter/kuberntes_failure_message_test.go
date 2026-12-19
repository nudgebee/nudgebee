package adapter

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAgentFailureMessage(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			"agent failure response",
			`{"msg": "rightsizing_resource: StatefulSet rightsizing is not supported", "success": false, "task_processing_duration": 0}`,
			"rightsizing_resource: StatefulSet rightsizing is not supported",
		},
		{"plain text is kept", "task timed out", "task timed out"},
		{"json without a msg is kept", `{"success": false}`, `{"success": false}`},
		{"blank msg is kept", `{"msg": "  ", "success": false}`, `{"msg": "  ", "success": false}`},
		{"non-string msg is kept", `{"msg": {"code": 1}}`, `{"msg": {"code": 1}}`},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, agentFailureMessage(tt.in))
		})
	}
}

// A task CleanUpAgentTask marked TIMEOUT must end the resolution as Failed; before,
// it fell through to InProgress and the recommendation stayed "In progress" forever.
func TestAgentTaskResolution(t *testing.T) {
	for _, tt := range []struct {
		status, response string
		want             RecommendationResolutionStatus
		wantMessage      string
	}{
		{"COMPLETED", "", RecommendationResolutionStatusSuccess, "Recommendation applied successfully"},
		{"FAILED", `{"msg": "deployment not found", "success": false}`, RecommendationResolutionStatusFailed, "deployment not found"},
		{"TIMEOUT", "", RecommendationResolutionStatusFailed, agentTaskNotPickedUpMessage},
		{"TIMEOUT", `{"timed_out_after_pickup": true}`, RecommendationResolutionStatusFailed, agentTaskNoReportMessage},
		{"TODO", "queued", RecommendationResolutionStatusInProgress, "queued"},
		{"PROCESSING", "applying", RecommendationResolutionStatusInProgress, "applying"},
	} {
		t.Run(tt.status, func(t *testing.T) {
			got, msg := agentTaskResolution(tt.status, tt.response)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantMessage, msg)
		})
	}
}
