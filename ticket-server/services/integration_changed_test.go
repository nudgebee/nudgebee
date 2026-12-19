package services

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func stubIntegrationChanged(t *testing.T, ids []string, err error) (*[]string, *string, *int) {
	t.Helper()
	var published []string
	var queriedTenant string
	calls := 0
	origLoad, origPublish := tenantActiveAccountIDs, publishIntegrationChanged
	t.Cleanup(func() { tenantActiveAccountIDs, publishIntegrationChanged = origLoad, origPublish })
	tenantActiveAccountIDs = func(tenantID string) ([]string, error) {
		queriedTenant = tenantID
		return ids, err
	}
	publishIntegrationChanged = func(_ context.Context, accountIDs ...string) {
		calls++
		published = accountIDs
	}
	return &published, &queriedTenant, &calls
}

func TestNotifyIntegrationChanged_PublishesTenantAccounts(t *testing.T) {
	published, tenant, calls := stubIntegrationChanged(t, []string{"acc-1", "acc-2"}, nil)
	NotifyIntegrationChanged(context.Background(), "tenant-1")
	assert.Equal(t, "tenant-1", *tenant)
	assert.Equal(t, 1, *calls)
	assert.Equal(t, []string{"acc-1", "acc-2"}, *published)
}

func TestNotifyIntegrationChanged_SkipsWithoutAccountsOrOnError(t *testing.T) {
	_, _, calls := stubIntegrationChanged(t, nil, nil)
	NotifyIntegrationChanged(context.Background(), "tenant-1")
	assert.Equal(t, 0, *calls)

	_, _, calls = stubIntegrationChanged(t, []string{"acc-1"}, errors.New("db down"))
	NotifyIntegrationChanged(context.Background(), "tenant-1")
	assert.Equal(t, 0, *calls)

	_, tenant, calls := stubIntegrationChanged(t, []string{"acc-1"}, nil)
	NotifyIntegrationChanged(context.Background(), "")
	assert.Equal(t, 0, *calls)
	assert.Empty(t, *tenant)
}
