package optimizer

import (
	"errors"
	"fmt"
	"testing"

	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/tasks/k8s"

	"github.com/stretchr/testify/assert"
	"go.temporal.io/sdk/temporal"
)

// Only a task that applied the change itself resolves its recommendation.
// "resolved" is the status HandleGitOpsOrTicket returns when it hands the change
// to a recommendation resolution instead.
func TestClosesRecommendation(t *testing.T) {
	complete := string(model.AutopilotTaskStatusComplete)

	cases := []struct {
		name       string
		taskStatus string
		output     any
		want       bool
	}{
		{"direct apply", complete, map[string]any{"status": "success"}, true},
		{"ticket raised", complete, map[string]any{"status": "ticket_created"}, true},
		{"pvc issue raised", complete, map[string]any{"status": "issue_created"}, true},
		{"no status in output", complete, map[string]any{"patch": map[string]any{}}, true},
		{"output not a map", complete, "success", true},
		{"nil output", complete, nil, true},
		{"gitops pull request", complete, map[string]any{"status": "resolved"}, false},
		{"in-place resize keeps it open for recreated pods", complete, map[string]any{"status": "success", "mode": "in_place"}, false},
		{"dry run", string(model.AutoOptimizeStatusDryrun), map[string]any{"status": "dry_run"}, false},
		{"skipped", string(model.AutopilotTaskStatusSkipped), map[string]any{"status": "skipped"}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, closesRecommendation(tc.taskStatus, tc.output))
		})
	}
}

// A rule's own replica limit holding is a skip with its reason, not a failure;
// every other error is still a failure.
func TestLimitRefusal(t *testing.T) {
	refused := temporal.NewNonRetryableApplicationError("refused: scaling Deployment shop/checkout from 3 to 50 replicas is above this step's max of 10", k8s.ErrTypeReplicaLimitExceeded, nil)

	reason, ok := limitRefusal(refused)
	assert.True(t, ok)
	assert.Equal(t, "refused: scaling Deployment shop/checkout from 3 to 50 replicas is above this step's max of 10", reason)

	_, ok = limitRefusal(fmt.Errorf("wrapped: %w", refused))
	assert.True(t, ok, "a wrapped refusal is still a refusal")

	for _, err := range []error{nil, errors.New("failed to apply patch"), temporal.NewNonRetryableApplicationError("agent not connected", "AgentNotConnected", nil)} {
		_, ok := limitRefusal(err)
		assert.False(t, ok, "%v", err)
	}
}
