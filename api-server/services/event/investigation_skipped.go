package event

import (
	"context"
	"fmt"

	eventtypes "nudgebee/services/event/types"
	"nudgebee/services/internal/database"
)

// markInvestigationSkippedSQL merges the label into the row as it is now, so a
// label another writer set meanwhile is kept. updated_at is left alone: the alert
// itself did not change.
const markInvestigationSkippedSQL = `UPDATE events
	SET labels = (CASE WHEN jsonb_typeof(labels) = 'object' THEN labels ELSE '{}'::jsonb END) || jsonb_build_object($1::text, $2::text)
	WHERE id = $3::uuid AND cloud_account_id = $4::uuid`

// MarkInvestigationSkipped records on the event why its automatic investigation
// ended without running (eventtypes.InvestigationSkipped*). Writing it again is
// harmless.
func MarkInvestigationSkipped(ctx context.Context, accountID, eventID, reason string) error {
	if reason != eventtypes.InvestigationSkippedTooLate && reason != eventtypes.InvestigationSkippedGaveUp {
		return fmt.Errorf("event: unknown investigation skip reason %q", reason)
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return fmt.Errorf("event: failed to get database manager: %w", err)
	}
	if _, err := dbms.Db.ExecContext(ctx, markInvestigationSkippedSQL,
		eventtypes.InvestigationSkippedLabel, reason, eventID, accountID); err != nil {
		return fmt.Errorf("event: mark investigation skipped: %w", err)
	}
	return nil
}
