package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mergeAccountIds feeds invalidateIntegrationCaches. The case that matters is the
// third one: an update that shrinks an integration's account list must invalidate
// the accounts it dropped, which are exactly the ones NOT in the request.
func TestMergeAccountIds(t *testing.T) {
	cases := []struct {
		name      string
		requested []string
		affected  []string
		want      []string
	}{
		{
			name: "both empty yields empty, not nil",
			want: []string{},
		},
		{
			name:      "nothing unlinked passes the request through",
			requested: []string{"acc-1", "acc-2"},
			want:      []string{"acc-1", "acc-2"},
		},
		{
			// The bug this function exists for: the save keeps acc-1 and drops acc-2,
			// so acc-2 is absent from the request and must still be invalidated.
			name:      "unlinked account absent from the request is included",
			requested: []string{"acc-1"},
			affected:  []string{"acc-1", "acc-2"},
			want:      []string{"acc-1", "acc-2"},
		},
		{
			name:      "duplicates collapse, first-seen order wins",
			requested: []string{"acc-2", "acc-1"},
			affected:  []string{"acc-1", "acc-2", "acc-1"},
			want:      []string{"acc-2", "acc-1"},
		},
		{
			name:      "empty strings are dropped",
			requested: []string{"", "acc-1"},
			affected:  []string{""},
			want:      []string{"acc-1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Never nil: the result is ranged over by the caller.
			assert.Equal(t, tc.want, mergeAccountIds(tc.requested, tc.affected))
		})
	}
}

// With no tenant and no accounts there is nothing to clear, and ctx is never
// touched.
func TestInvalidateIntegrationCachesEmptyIsNoOp(t *testing.T) {
	assert.NotPanics(t, func() {
		invalidateIntegrationCaches(nil, nil)
		invalidateIntegrationCaches(nil, []string{})
		onIntegrationConfigChanged(nil, nil)
	}, "no tenant and no accounts must return before touching ctx or any publisher")
}

// captureIntegrationChanged records the keys of every integration_changed
// broadcast for the rest of the test, and stubs the tenant's active accounts.
func captureIntegrationChanged(t *testing.T, tenantAccounts []string, lookupErr error) *[][]string {
	t.Helper()
	orig := activeTenantAccountIds
	activeTenantAccountIds = func(_ *security.RequestContext, _ string) ([]string, error) {
		return tenantAccounts, lookupErr
	}
	t.Cleanup(func() { activeTenantAccountIds = orig })
	var got [][]string
	t.Cleanup(common.OnReplicaBroadcast(common.ChangeIntegration, common.ReplicaHandler{
		OnKeys: func(keys []string) { got = append(got, append([]string(nil), keys...)) },
		OnAll:  func() {},
	}))
	return &got
}

// tenantRequestContext is a tenant-scoped request context that needs no database.
func tenantRequestContext(tenantId string) *security.RequestContext {
	return security.NewRequestContext(context.Background(), security.NewSecurityContextForAuditRelay(tenantId, ""), slog.Default(), nil, nil)
}

// #44033: disabling GitHub (linked to no account, like nearly every ticketing
// and SCM integration) must still clear every account's cached tool configs,
// because llm-server resolves it for the whole tenant and caches it per account.
func TestInvalidateIntegrationCaches_UnlinkedIntegrationReachesTenantAccounts(t *testing.T) {
	got := captureIntegrationChanged(t, []string{"acc-1", "acc-2"}, nil)

	invalidateIntegrationCaches(tenantRequestContext("tenant-1"), nil)

	require.Len(t, *got, 1, "one broadcast per change")
	assert.Equal(t, []string{"acc-1", "acc-2"}, (*got)[0])
}

// Linked accounts are kept even when the tenant list misses them (an inactive
// account, or a failed lookup), and nothing is sent twice.
func TestInvalidateIntegrationCaches_MergesLinkedAndTenantAccounts(t *testing.T) {
	ctx := tenantRequestContext("tenant-1")

	got := captureIntegrationChanged(t, []string{"acc-1", "acc-2"}, nil)
	invalidateIntegrationCaches(ctx, []string{"acc-2", "acc-inactive"})
	require.Len(t, *got, 1)
	assert.Equal(t, []string{"acc-2", "acc-inactive", "acc-1"}, (*got)[0])

	failed := captureIntegrationChanged(t, nil, errors.New("db down"))
	invalidateIntegrationCaches(ctx, []string{"acc-linked"})
	require.Len(t, *failed, 1)
	assert.Equal(t, []string{"acc-linked"}, (*failed)[0])
}

// llm-server's task consumer (api/llm_server_tasks_mq.go) decodes this JSON,
// and both services default the exchange and queue to the same name.
func TestLlmServerTask_WireFormat(t *testing.T) {
	b, err := json.Marshal(llmServerTask{Type: llmTaskSyncIntegrationKBs, Keys: []string{"tenant-1"}, Sender: "services-server/pod-a"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"sync_integration_kbs","keys":["tenant-1"],"sender":"services-server/pod-a"}`, string(b))
	assert.Equal(t, "llm_server_tasks", config.Config.RabbitMqLlmServerTasksExchange)
	assert.Equal(t, "llm_server_tasks", config.Config.RabbitMqLlmServerTasksQueue)
}
