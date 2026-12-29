package db

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

// A capability write from an older session than the stored one is ignored,
// so a half-open old session cannot rewrite a reconnected agent's record.
func TestUpdateAgentCapabilities_SessionGuard(t *testing.T) {
	store, mock := newMockStore(t)
	connected := true
	mock.ExpectExec(`UPDATE agent.*WHERE id::text = \$1.*capabilities'->>'session', ''\) <= \$3`).
		WithArgs("agent-1", sqlmock.AnyArg(), "2026-11-17T10:00:00.000000000Z").
		WillReturnResult(sqlmock.NewResult(0, 0))

	err := store.UpdateAgentCapabilities(context.Background(), "acct-1", "proxy", "agent-1",
		AgentCapabilities{Connected: &connected, Session: "2026-11-17T10:00:00.000000000Z"})
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

// A disconnect removes the ending session's liveness entry, and clears the
// legacy connected flag only while the stored session is the one ending.
func TestMarkAgentDisconnected_OnlyForItsOwnSession(t *testing.T) {
	store, mock := newMockStore(t)
	mock.ExpectExec(`UPDATE agent.*capabilities'->>'session', ''\) = \$2.*ARRAY\['capabilities', 'sessions', \$2::text\].*'\{capabilities,connected\}'`).
		WithArgs("agent-1", "2026-11-17T10:00:00.000000000Z").
		WillReturnResult(sqlmock.NewResult(0, 0))

	require.NoError(t, store.MarkAgentDisconnected(context.Background(), "acct-1", "proxy", "agent-1", "2026-11-17T10:00:00.000000000Z"))
	require.NoError(t, mock.ExpectationsWereMet())
}

// Each session touches its own liveness entry with no ordering guard, and
// entries past the TTL are dropped.
func TestTouchAgentSession(t *testing.T) {
	store, mock := newMockStore(t)
	mock.ExpectExec(`UPDATE agent.*jsonb_each.*capabilities'->'sessions'.*now\(\) - interval '1 hour'.*WHERE id::text = \$1`).
		WithArgs("agent-1", "2026-11-17T10:00:00.000000000Z").
		WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, store.TouchAgentSession(context.Background(), "acct-1", "proxy", "agent-1", "2026-11-17T10:00:00.000000000Z"))
	require.NoError(t, mock.ExpectationsWereMet())

	require.NoError(t, store.TouchAgentSession(context.Background(), "acct-1", "proxy", "", "s"), "no agent id: nothing to write")
}

// A fanned-out config sync expects an answer from each live session of the
// account's agents: entries inside the live window, across the agent rows.
func TestCountLiveAgentSessions(t *testing.T) {
	store, mock := newMockStore(t)
	mock.ExpectQuery(`SELECT count\(\*\).*FROM agent a.*jsonb_each_text\(.*capabilities'->'sessions'.*cloud_account_id = \$1 AND a."type" = \$2.*now\(\) - interval '25 minutes'`).
		WithArgs("acct-1", "proxy").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))

	n, err := store.CountLiveAgentSessions(context.Background(), "acct-1", "proxy")
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.NoError(t, mock.ExpectationsWereMet())
}
