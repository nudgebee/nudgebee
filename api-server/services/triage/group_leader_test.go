package triage

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func linkRows(pairs ...[2]string) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"event_id", "related_event_id", "correlation_reason"})
	for _, p := range pairs {
		rows.AddRow(p[0], p[1], "")
	}
	return rows
}

func TestGroupLeader(t *testing.T) {
	const account = "acc-1"
	tests := []struct {
		name       string
		first      *sqlmock.Rows   // links where the event is child or leader
		follow     []*sqlmock.Rows // links of each leader followed, in order
		wantLeader string
	}{
		{
			name:       "alert in no group is its own leader and leads nothing",
			first:      linkRows(),
			wantLeader: "e5",
		},
		{
			name:       "leader of a group",
			first:      linkRows([2]string{"c1", "e5"}, [2]string{"c2", "e5"}),
			wantLeader: "e5",
		},
		{
			name:       "child resolves to its leader",
			first:      linkRows([2]string{"e5", "l1"}),
			follow:     []*sqlmock.Rows{linkRows()},
			wantLeader: "l1",
		},
		{
			name:       "child with two parents takes the lower id",
			first:      linkRows([2]string{"e5", "l9"}, [2]string{"e5", "l2"}),
			follow:     []*sqlmock.Rows{linkRows()},
			wantLeader: "l2",
		},
		{
			name:       "leader that is itself a child resolves to its root",
			first:      linkRows([2]string{"c1", "e5"}, [2]string{"e5", "l1"}),
			follow:     []*sqlmock.Rows{linkRows()},
			wantLeader: "l1",
		},
		{
			name:       "chain written before the lock resolves to its root",
			first:      linkRows([2]string{"e5", "l1"}),
			follow:     []*sqlmock.Rows{linkRows([2]string{"l1", "r0"}), linkRows()},
			wantLeader: "r0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = raw.Close() }()
			mock.ExpectQuery("FROM event_correlations").
				WithArgs(SameIncidentCorrelationType, account, sqlmock.AnyArg()).
				WillReturnRows(tt.first)
			for _, f := range tt.follow {
				mock.ExpectQuery("FROM event_correlations").
					WithArgs(SameIncidentCorrelationType, account, sqlmock.AnyArg()).
					WillReturnRows(f)
			}

			leader, err := GroupLeader(context.Background(), sqlx.NewDb(raw, "postgres"), account, "e5")
			require.NoError(t, err)
			assert.Equal(t, tt.wantLeader, leader)
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
