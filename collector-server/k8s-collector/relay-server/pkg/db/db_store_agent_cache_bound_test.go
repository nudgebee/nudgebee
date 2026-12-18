package db

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func fillAgentCache(store *pgStore, n int, expires time.Time) {
	for i := 0; i < n; i++ {
		store.storeAgentCache(fmt.Sprintf("filler-%d", i), agentCacheEntry{Expires: expires})
	}
}

// Unknown access keys must not grow the login cache past its cap.
func TestValidateAgent_FailuresNotCachedPastCap(t *testing.T) {
	store, mock := newMockStore(t)
	fillAgentCache(store, agentCacheMaxEntries, time.Now().Add(time.Hour))
	store.agentCacheSweptAt.Store(time.Now().UnixNano())
	mock.ExpectQuery(`FROM agent`).WithArgs("unknown-key").WillReturnError(sql.ErrNoRows)

	ok, _, _, _, err := store.ValidateAgent(context.Background(), "unknown-key", "x")
	require.NoError(t, err)
	require.False(t, ok)
	_, cached := store.agentCache.Load("unknown-key")
	require.False(t, cached)
	require.EqualValues(t, agentCacheMaxEntries, store.agentCacheLen.Load())
	require.NoError(t, mock.ExpectationsWereMet())
}

// A real agent's login is still cached when the cache is full of failures.
func TestValidateAgent_SuccessCachedPastCap(t *testing.T) {
	store, mock := newMockStore(t)
	fillAgentCache(store, agentCacheMaxEntries, time.Now().Add(time.Hour))
	expectAgentRow(t, mock, "key-1", "real-secret")

	for i := 0; i < 2; i++ { // the second login is served from the cache
		ok, _, _, _, err := store.ValidateAgent(context.Background(), "key-1", "real-secret")
		require.NoError(t, err)
		require.True(t, ok)
	}
	require.EqualValues(t, agentCacheMaxEntries+1, store.agentCacheLen.Load())
	require.NoError(t, mock.ExpectationsWereMet())
}

// Expired entries for keys never sent again are swept once the cache is full,
// and the count follows.
func TestValidateAgent_FullCacheSweepsExpired(t *testing.T) {
	store, mock := newMockStore(t)
	fillAgentCache(store, agentCacheMaxEntries, time.Now().Add(-time.Second))
	mock.ExpectQuery(`FROM agent`).WithArgs("unknown-key").WillReturnError(sql.ErrNoRows)

	ok, _, _, _, err := store.ValidateAgent(context.Background(), "unknown-key", "x")
	require.NoError(t, err)
	require.False(t, ok)
	_, cached := store.agentCache.Load("unknown-key")
	require.True(t, cached)
	require.EqualValues(t, 1, store.agentCacheLen.Load())
	n := 0
	store.agentCache.Range(func(_, _ any) bool { n++; return true })
	require.Equal(t, 1, n)
	require.NoError(t, mock.ExpectationsWereMet())
}
