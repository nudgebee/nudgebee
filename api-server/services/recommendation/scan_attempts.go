package recommendation

import (
	"fmt"

	"nudgebee/services/internal/database"

	"github.com/jmoiron/sqlx"
)

// A running attempt beats at least every few minutes while it works (ml-k8s-server
// throttles the beat to once a minute), so this much silence means its pod is gone:
// a rollout kills the consumer thread with no exception, and nothing else would end
// the row.
const rightsizingScanStaleAfter = "15 minutes"

// Attempts older than this go, except the latest of each account, kind and scope,
// which is kept however old so every scope that ever ran still has a status.
const rightsizingScanRetention = "30 days"

// SweepRightsizingScanAttempts marks running rightsizing scan attempts that stopped
// reporting progress as lost, and deletes old attempts. ml-k8s-server writes the rows;
// a lost attempt that later reports progress or ends overwrites this.
func SweepRightsizingScanAttempts() (lost int64, deleted int64, err error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return 0, 0, fmt.Errorf("rightsizing scan attempts: db: %w", err)
	}
	return sweepRightsizingScanAttempts(dbms.Db)
}

func sweepRightsizingScanAttempts(db *sqlx.DB) (int64, int64, error) {
	result, err := db.Exec(`UPDATE rightsizing_scan_attempts
		SET outcome = 'lost', reason_kind = 'lost', reason = 'the scan stopped reporting progress'
		WHERE outcome = 'running' AND progress_at < now() - interval '` + rightsizingScanStaleAfter + `'`)
	if err != nil {
		return 0, 0, fmt.Errorf("rightsizing scan attempts: mark lost: %w", err)
	}
	lost, err := result.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("rightsizing scan attempts: mark lost: %w", err)
	}

	result, err = db.Exec(`DELETE FROM rightsizing_scan_attempts a
		WHERE a.started_at < now() - interval '` + rightsizingScanRetention + `'
		AND EXISTS (
			SELECT 1 FROM rightsizing_scan_attempts b
			WHERE b.account_id = a.account_id AND b.kind = a.kind AND b.scope = a.scope
			AND (b.started_at, b.attempt_id) > (a.started_at, a.attempt_id)
		)`)
	if err != nil {
		return lost, 0, fmt.Errorf("rightsizing scan attempts: delete old: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return lost, 0, fmt.Errorf("rightsizing scan attempts: delete old: %w", err)
	}
	return lost, deleted, nil
}
