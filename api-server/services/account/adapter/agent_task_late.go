package adapter

import (
	"time"

	"nudgebee/services/internal/database"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// LateAgentReportWindow is how long a Failed agent-task resolution keeps being
// re-checked for a late report. The cleanup job times a picked-up task out after
// an hour; an agent that comes back days later is rare, and the window keeps the
// sweep small.
const LateAgentReportWindow = 7 * 24 * time.Hour

// LateAgentReportMessage is the status message of a resolution settled by a late
// agent report.
const LateAgentReportMessage = "Applied: the cluster agent reported success after this attempt had timed out."

// CompletedAgentTaskIds returns which of taskIds are agent tasks the agent has
// reported COMPLETED. A resolution settled Failed whose task is COMPLETED was
// applied: a FAILED task never turns COMPLETED, and a task the agent never picked
// up never runs. Ids that are not UUIDs are skipped (they are not agent tasks).
func CompletedAgentTaskIds(dbms *database.DatabaseManager, taskIds []string) (map[string]bool, error) {
	ids := make([]string, 0, len(taskIds))
	for _, id := range taskIds {
		if _, err := uuid.Parse(id); err == nil {
			ids = append(ids, id)
		}
	}
	completed := map[string]bool{}
	if len(ids) == 0 {
		return completed, nil
	}
	var found []string
	if err := dbms.Db.Select(&found, `SELECT id::text FROM agent_task WHERE id = ANY($1::uuid[]) AND status = 'COMPLETED'`, pq.Array(ids)); err != nil {
		return nil, err
	}
	for _, id := range found {
		completed[id] = true
	}
	return completed, nil
}
