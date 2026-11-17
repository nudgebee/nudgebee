package nb

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/services/internal/testenv"
	"nudgebee/services/security"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGetVersions(t *testing.T) {
	testenv.RequireEnv(t, "GITHUB_TOKEN")
	resp, err := GetVersions(&security.RequestContext{})
	assert.Nil(t, err)
	assert.NotNil(t, resp)
	assert.NotNil(t, resp["agent_version_latest"])
}

func TestJobCleanup(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
	CleanupData(ctx, "events_normal")
	CleanupData(ctx, "event_resolutions_orphaned")
	CleanupData(ctx, "cloud_resource_metrics")
	CleanupData(ctx, "cloud_resources_inactive")
	CleanupData(ctx, "application_profile")
	CleanupData(ctx, "anomaly")
	CleanupData(ctx, "slo_report")
}

// An Alert Tuning PR has no event, so the sweep must keep any resolution a suggestion still links to.
func TestOrphanedEventResolutionsQuery_KeepsLinkedSuggestionResolutions(t *testing.T) {
	query := orphanedEventResolutionsQuery(10)
	assert.Contains(t, query, "NOT EXISTS (SELECT 1 FROM events e WHERE e.id = er.event_id)")
	assert.Contains(t, query, "NOT EXISTS (SELECT 1 FROM event_threshold_suggestions s WHERE s.resolution_id = er.id)")
	assert.Contains(t, query, "LIMIT 10")
}

// Installs without the legacy relationships table drop its guard rather than fail
// the whole inactive-resources sweep with "relation does not exist".
func TestRelationshipGuards(t *testing.T) {
	assert.Empty(t, relationshipGuards(false))
	guard := relationshipGuards(true)
	assert.Contains(t, guard, "crr.source_id = cr.id")
	assert.Contains(t, guard, "crr.destination_id = cr.id")
}

// Each batch must start after the previous batch's last id, and the run must stop at
// the end of the table instead of restarting from the first id.
func TestRunInactiveCloudResourcesBatches_AdvancesCursorAndStopsAtEnd(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
	batches := []inactiveBatchResult{
		{scanned: 3, lastID: sql.NullString{String: "00000000-0000-0000-0000-000000000003", Valid: true}, deleted: 1},
		{scanned: 3, lastID: sql.NullString{String: "00000000-0000-0000-0000-000000000006", Valid: true}, deleted: 0},
		{scanned: 2, lastID: sql.NullString{String: "00000000-0000-0000-0000-000000000008", Valid: true}, deleted: 2},
	}
	var cursors []string
	err := runInactiveCloudResourcesBatches(ctx, "test", 3, 100, func(cursor string) (inactiveBatchResult, error) {
		cursors = append(cursors, cursor)
		return batches[len(cursors)-1], nil
	})
	assert.NoError(t, err)
	assert.Equal(t, []string{
		"00000000-0000-0000-0000-000000000000",
		"00000000-0000-0000-0000-000000000003",
		"00000000-0000-0000-0000-000000000006",
	}, cursors)
}

// A batch that deletes nothing must not end the run: the next window can still hold
// deletable rows. The run ends on an empty window.
func TestRunInactiveCloudResourcesBatches_EmptyWindowEndsRun(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
	calls := 0
	err := runInactiveCloudResourcesBatches(ctx, "test", 3, 100, func(cursor string) (inactiveBatchResult, error) {
		calls++
		if calls == 1 {
			return inactiveBatchResult{scanned: 3, lastID: sql.NullString{String: "00000000-0000-0000-0000-000000000003", Valid: true}}, nil
		}
		return inactiveBatchResult{}, nil
	})
	assert.NoError(t, err)
	assert.Equal(t, 2, calls)
}

func TestRunInactiveCloudResourcesBatches_StopsAtDeleteCap(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
	calls := 0
	err := runInactiveCloudResourcesBatches(ctx, "test", 3, 5, func(cursor string) (inactiveBatchResult, error) {
		calls++
		return inactiveBatchResult{scanned: 3, lastID: sql.NullString{String: fmt.Sprintf("00000000-0000-0000-0000-%012d", calls), Valid: true}, deleted: 3}, nil
	})
	assert.NoError(t, err)
	assert.Equal(t, 2, calls)
}

func TestRunInactiveCloudResourcesBatches_ReturnsBatchError(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
	boom := errors.New("statement timeout")
	err := runInactiveCloudResourcesBatches(ctx, "test", 3, 100, func(cursor string) (inactiveBatchResult, error) {
		return inactiveBatchResult{}, boom
	})
	assert.ErrorIs(t, err, boom)
}

func TestInactiveCloudResourcesQuery_KeysetWindow(t *testing.T) {
	q := inactiveCloudResourcesQuery(30, false, 20000)
	assert.Contains(t, q, "WHERE id > $1::uuid ORDER BY id LIMIT 20000")
	assert.Contains(t, q, "interval '30 days'")
	assert.Contains(t, q, "NOT EXISTS (SELECT 1 FROM recommendation r WHERE r.resource_id = cr.id)")
	assert.NotContains(t, q, "cloud_resource_relationships")
	assert.Contains(t, inactiveCloudResourcesQuery(30, true, 20000), "crr.destination_id = cr.id")
}
