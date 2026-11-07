package event

import (
	"time"

	"nudgebee/services/account/adapter"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/security"
)

// settleLateAgentReports settles as Success the agent-task event resolutions that
// were settled Failed (the task timed out) but whose task the agent has since
// reported COMPLETED, and records their undo state as a Success settle does. The
// poll only reads InProgress rows, so without this the late report was lost.
func settleLateAgentReports(ctx *security.RequestContext, dbms *database.DatabaseManager) error {
	var candidates []models.EventResolution
	if err := dbms.Db.Select(&candidates, `SELECT id, type_reference_id FROM event_resolution
		WHERE status = $1 AND type = $2 AND updated_at > $3`,
		models.RecommendationResolutionStatusFailed, models.RecommendationResolutionTypeDeploymentChange,
		time.Now().UTC().Add(-adapter.LateAgentReportWindow)); err != nil {
		return err
	}
	taskIds := make([]string, len(candidates))
	for i, c := range candidates {
		taskIds[i] = c.TypeReferenceId
	}
	completed, err := adapter.CompletedAgentTaskIds(dbms, taskIds)
	if err != nil {
		return err
	}
	for _, c := range candidates {
		if !completed[c.TypeReferenceId] {
			continue
		}
		// Guarded on the row still being Failed, so a concurrent settle is not overwritten.
		result, err := dbms.Db.Exec(`UPDATE event_resolution SET status = $2, status_message = $3, updated_at = $4 WHERE id = $1 AND status = $5`,
			c.Id, models.RecommendationResolutionStatusSuccess, adapter.LateAgentReportMessage,
			time.Now().UTC().Format(time.RFC3339), models.RecommendationResolutionStatusFailed)
		if err != nil {
			ctx.GetLogger().Error("late agent report: settle failed", "resolution_id", c.Id, "error", err)
			continue
		}
		if n, _ := result.RowsAffected(); n == 1 {
			ctx.GetLogger().Info("late agent report: event resolution settled Success", "resolution_id", c.Id)
			storeUndoStateFromTask(ctx, dbms, c)
		}
	}
	return nil
}
