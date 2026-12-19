package api

import (
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// workflow_execute links the run to the event_id the request names. The event
// must be the caller's tenant's and in the account the run was authorized on
// (or in none: a tenant-level event), or no row is written: an id from another
// account or tenant links nothing.
func TestWorkflowEventResolutionNeedsTheEventInTheRunsAccount(t *testing.T) {
	gated := regexp.QuoteMeta(`FROM events e
		WHERE e.id = $1 AND e.tenant = $4 AND (e.cloud_account_id = $5 OR e.cloud_account_id IS NULL)`)
	for name, tc := range map[string]struct {
		rows   int64
		linked bool
	}{
		"event in the run's account":           {1, true},
		"event of another account or a tenant": {0, false},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			mock.ExpectExec(`INSERT INTO event_resolution .*SELECT .* `+gated).
				WithArgs("ev-1", "wf-1:run-1", "user-1", "tenant-1", "acct-a").
				WillReturnResult(sqlmock.NewResult(0, tc.rows))

			linked, err := insertWorkflowEventResolution(db, "tenant-1", "acct-a", "ev-1", "wf-1:run-1", "user-1")

			require.NoError(t, err)
			assert.Equal(t, tc.linked, linked)
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
