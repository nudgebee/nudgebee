package workflow

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/tasks/testutils"
)

type stateStore struct {
	testutils.MockWorkflowStore
	items []model.WorkflowStateItem
}

func (s *stateStore) GetState(context.Context, string) ([]model.WorkflowStateItem, error) {
	return s.items, nil
}

// A value set with a ttl must stop being visible once the ttl passes, whether or
// not the cleanup job has deleted its row yet.
func TestFetchWorkflowStateSkipsExpiredEntries(t *testing.T) {
	past := time.Now().Add(-time.Minute)
	future := time.Now().Add(time.Hour)
	a := &WorkflowActivities{Store: &stateStore{items: []model.WorkflowStateItem{
		{Key: "kept", Value: "no ttl"},
		{Key: "live", Value: "ttl not reached", ExpiresAt: &future},
		{Key: "expired", Value: "ttl passed", ExpiresAt: &past},
	}}}

	state, err := a.FetchWorkflowStateActivity(context.Background(), "wf")
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"kept": "no ttl", "live": "ttl not reached"}, state)
}
