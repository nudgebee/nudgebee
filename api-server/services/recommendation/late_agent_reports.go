package recommendation

import (
	"time"

	"nudgebee/services/account/adapter"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/recommendation/coordinator"
	"nudgebee/services/security"
)

// settleLateAgentReports settles as Success the agent-task resolutions that were
// settled Failed (the task timed out) but whose task the agent has since reported
// COMPLETED. The poll only reads InProgress rows, so without this the late report
// was lost and an applied change stayed Failed with its recommendation reopened.
func settleLateAgentReports(ctx *security.RequestContext, dbms *database.DatabaseManager) error {
	var candidates []struct {
		Id              string `db:"id"`
		TypeReferenceId string `db:"type_reference_id"`
	}
	if err := dbms.Db.Select(&candidates, `SELECT id, type_reference_id FROM recommendation_resolution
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
		res, err := coordinator.SettleResolution(ctx, c.Id, models.RecommendationResolutionStatusSuccess, adapter.LateAgentReportMessage, coordinator.SourceAgentLateReport)
		if err != nil {
			ctx.GetLogger().Error("late agent report: settle failed", "resolution_id", c.Id, "error", err)
			continue
		}
		if res.Applied {
			ctx.GetLogger().Info("late agent report: resolution settled Success", "resolution_id", c.Id, "recommendation_status", res.RecommendationStatus)
		}
	}
	return nil
}
