package db

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fallbackConnStatus = `{"agentWSEnabled":false,"agentUrl":"http://agent.invalid"}`

func expectFallbackRow(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(q(wsEntryQuery)).
		WithArgs("acct-1", "k8s").
		WillReturnRows(sqlmock.NewRows([]string{"connection_status", "status", "tenant"}).
			AddRow(fallbackConnStatus, "CONNECTED", "tenant-1"))
}

// agentWSEnabled and agentUrl come from the agent's own telemetry. Unless the
// install turns the HTTP fallback on, they must not route a request (#43927).
func TestWSRouting_FallbackOffIgnoresAgentKeys(t *testing.T) {
	store, mock := newMockStore(t)
	store.wsCache = &mapCache{m: map[string][]byte{}}
	expectFallbackRow(mock)

	allowed, fallback, err := store.IsWSEnabled(context.Background(), "acct-1", "k8s")
	require.NoError(t, err)
	assert.True(t, allowed)
	assert.Empty(t, fallback)

	// Second read is a cache hit and must obey the flag too.
	_, wsEnabled, fallbackURL, _, err := store.GetAgentStatus(context.Background(), "acct-1", "k8s")
	require.NoError(t, err)
	assert.True(t, wsEnabled)
	assert.Empty(t, fallbackURL)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestWSRouting_FallbackOnHonoursAgentKeys(t *testing.T) {
	store, mock := newMockStore(t)
	store.wsCache = &mapCache{m: map[string][]byte{}}
	store.agentHTTPFallback = true
	expectFallbackRow(mock)

	allowed, fallback, err := store.IsWSEnabled(context.Background(), "acct-1", "k8s")
	require.NoError(t, err)
	assert.False(t, allowed)
	assert.Equal(t, "http://agent.invalid", fallback)
	require.NoError(t, mock.ExpectationsWereMet())
}

// Entries cached before the flag existed (up to 30 minutes) already hold the
// agent's fallback URL. The flag is applied on read, so they are ignored too.
func TestWSRouting_FallbackOffIgnoresCachedEntry(t *testing.T) {
	store, mock := newMockStore(t)
	store.wsCache = &mapCache{m: map[string][]byte{
		wsCacheKey("acct-1", "k8s"): []byte(`{"allowed":false,"fallback":"http://agent.invalid","status":"CONNECTED","connection_status":{},"tenant_id":"tenant-1"}`),
	}}

	connected, wsEnabled, fallbackURL, _, err := store.GetAgentStatus(context.Background(), "acct-1", "k8s")
	require.NoError(t, err)
	assert.True(t, connected)
	assert.True(t, wsEnabled)
	assert.Empty(t, fallbackURL)
	require.NoError(t, mock.ExpectationsWereMet(), "a cached entry must be served without a DB query")
}
