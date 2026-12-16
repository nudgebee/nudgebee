package db

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

func expectAgentRow(t *testing.T, mock sqlmock.Sqlmock, accessKey, secret string) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(secret), bcrypt.MinCost)
	require.NoError(t, err)
	mock.ExpectQuery(`FROM agent`).
		WithArgs(accessKey).
		WillReturnRows(sqlmock.NewRows([]string{"id", "cloud_account_id", "type", "access_secret_v2"}).
			AddRow("agent-1", "acct-1", "k8s", string(hash)))
}

// A cached success must not vouch for a different secret sent with the same
// access key.
func TestValidateAgent_CachedSuccessNeedsSameSecret(t *testing.T) {
	store, mock := newMockStore(t)
	ctx := context.Background()
	expectAgentRow(t, mock, "key-1", "real-secret")
	expectAgentRow(t, mock, "key-1", "real-secret")

	ok, accountID, _, _, err := store.ValidateAgent(ctx, "key-1", "real-secret")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "acct-1", accountID)

	ok, accountID, _, _, err = store.ValidateAgent(ctx, "key-1", "guessed-secret")
	require.NoError(t, err)
	require.False(t, ok)
	require.Empty(t, accountID)
	require.NoError(t, mock.ExpectationsWereMet())
}

// A wrong-secret attempt must not lock the real agent out, and the real
// agent's repeat logins are still served from the cache.
func TestValidateAgent_WrongSecretDoesNotLockOutRealAgent(t *testing.T) {
	store, mock := newMockStore(t)
	ctx := context.Background()
	expectAgentRow(t, mock, "key-1", "real-secret")
	expectAgentRow(t, mock, "key-1", "real-secret")

	ok, _, _, _, err := store.ValidateAgent(ctx, "key-1", "guessed-secret")
	require.NoError(t, err)
	require.False(t, ok)

	ok, _, _, _, err = store.ValidateAgent(ctx, "key-1", "real-secret")
	require.NoError(t, err)
	require.True(t, ok)

	ok, _, _, _, err = store.ValidateAgent(ctx, "key-1", "real-secret")
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, mock.ExpectationsWereMet())
}

// A wrong-secret attempt after the real agent logged in must not evict its
// cached success: the real agent's next login still skips the database.
func TestValidateAgent_WrongSecretDoesNotEvictCachedSuccess(t *testing.T) {
	store, mock := newMockStore(t)
	ctx := context.Background()
	expectAgentRow(t, mock, "key-1", "real-secret")
	expectAgentRow(t, mock, "key-1", "real-secret")

	ok, _, _, _, err := store.ValidateAgent(ctx, "key-1", "real-secret")
	require.NoError(t, err)
	require.True(t, ok)

	ok, _, _, _, err = store.ValidateAgent(ctx, "key-1", "guessed-secret")
	require.NoError(t, err)
	require.False(t, ok)

	ok, _, _, _, err = store.ValidateAgent(ctx, "key-1", "real-secret")
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, mock.ExpectationsWereMet())
}

// Repeating the same wrong secret, or an unknown access key, is answered from
// the cache without another bcrypt or DB round-trip.
func TestValidateAgent_RepeatedFailureServedFromCache(t *testing.T) {
	store, mock := newMockStore(t)
	ctx := context.Background()
	expectAgentRow(t, mock, "key-1", "real-secret")
	mock.ExpectQuery(`FROM agent`).
		WithArgs("unknown-key").
		WillReturnRows(sqlmock.NewRows([]string{"id", "cloud_account_id", "type", "access_secret_v2"}))

	for range 2 {
		ok, _, _, _, err := store.ValidateAgent(ctx, "key-1", "guessed-secret")
		require.NoError(t, err)
		require.False(t, ok)
		ok, _, _, _, err = store.ValidateAgent(ctx, "unknown-key", "any")
		require.NoError(t, err)
		require.False(t, ok)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}
