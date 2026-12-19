package event

import (
	"errors"
	"log/slog"
	"testing"

	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func stubGroupLeaderDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	raw, mock, err := sqlmock.New()
	require.NoError(t, err)
	orig := groupLeaderDB
	groupLeaderDB = func() (sqlx.QueryerContext, error) { return sqlx.NewDb(raw, "postgres"), nil }
	t.Cleanup(func() { groupLeaderDB = orig; _ = raw.Close() })
	return mock
}

func groupLeaderTestCtx() *security.RequestContext {
	return security.NewRequestContextForTenantAdmin("t1", slog.Default(), nil, nil)
}

func TestAddGroupLeaderSetsLeaderOfChild(t *testing.T) {
	mock := stubGroupLeaderDB(t)
	mock.ExpectQuery("FROM event_correlations").
		WillReturnRows(sqlmock.NewRows([]string{"event_id", "related_event_id", "correlation_reason"}).AddRow("e1", "l1", ""))
	mock.ExpectQuery("FROM event_correlations").
		WillReturnRows(sqlmock.NewRows([]string{"event_id", "related_event_id", "correlation_reason"}))

	payload := map[string]any{"id": "e1", "cloud_account_id": "a1"}
	addGroupLeader(groupLeaderTestCtx(), payload)

	assert.Equal(t, "l1", payload["group_leader_event_id"])
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestAddGroupLeaderLeavesFieldsOutOnLookupError(t *testing.T) {
	mock := stubGroupLeaderDB(t)
	mock.ExpectQuery("FROM event_correlations").WillReturnError(errors.New("db down"))

	payload := map[string]any{"id": "e1", "cloud_account_id": "a1"}
	addGroupLeader(groupLeaderTestCtx(), payload)

	assert.NotContains(t, payload, "group_leader_event_id")
}

func TestAddGroupLeaderSkipsPayloadWithoutIDs(t *testing.T) {
	called := false
	orig := groupLeaderDB
	groupLeaderDB = func() (sqlx.QueryerContext, error) { called = true; return nil, errors.New("unused") }
	t.Cleanup(func() { groupLeaderDB = orig })

	payload := map[string]any{"id": "e1"}
	addGroupLeader(groupLeaderTestCtx(), payload)

	assert.False(t, called)
	assert.NotContains(t, payload, "group_leader_event_id")
}
