package event

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"testing"

	"nudgebee/services/hpa"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	limitFixCPUAlert    = "CPUThrottlingHigh"
	limitFixMemoryAlert = "PodMemoryReachingLimit"
	limitFixResourceID  = "7d3a9c51-2e84-4b06-9f1d-6c8e0b2a4f37"
	limitFixWorkloadRow = `[{"name": "app", "resources": {"requests": {"cpu": "500m", "memory": "1Gi"}, "limits": {"cpu": "1", "memory": "1Gi"}}}]`
)

func stubWorkloadRow(t *testing.T, containers string) {
	t.Helper()
	hold, err := hpa.NewHold(nil, []byte(containers))
	require.NoError(t, err)
	stubWorkloadHold(t, hold, nil)
}

func stubWorkloadHold(t *testing.T, hold hpa.Hold, err error) {
	t.Helper()
	previous := loadWorkloadHold
	loadWorkloadHold = func(_ context.Context, _, _, resourceId string) (hpa.Hold, error) {
		assert.Equal(t, limitFixResourceID, resourceId)
		return hold, err
	}
	t.Cleanup(func() { loadWorkloadHold = previous })
}

// agentPayload records the payload column of the agent_task insert.
type agentPayload struct{ value *string }

func (p agentPayload) Match(v driver.Value) bool {
	s, ok := v.(string)
	*p.value = s
	return ok
}

// expectLimitFixLoads is every read the apply makes before it reaches the fix. The
// event names its container in a label, and an empty resourceId leaves it unlinked.
func expectLimitFixLoads(mock sqlmock.Sqlmock, aggregationKey, resourceId string) {
	var linked any
	if resourceId != "" {
		linked = resourceId
	}
	mock.ExpectQuery("FROM cloud_accounts WHERE id = \\$1").
		WithArgs(applyTestEventAccount).
		WillReturnRows(sqlmock.NewRows([]string{"id", "account_type"}).AddRow(applyTestEventAccount, "kubernetes"))
	mock.ExpectQuery("FROM events WHERE id = \\$1").
		WithArgs(applyTestEventID, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"id", "title", "tenant", "cloud_account_id", "aggregation_key",
			"subject_namespace", "subject_owner", "subject_owner_kind", "labels", "evidences", "cloud_resource_id"}).
			AddRow(applyTestEventID, "Limit reached", applyTestTenant, applyTestEventAccount, aggregationKey,
				"shop", "web", "Deployment", []byte(`{"container": "app"}`), []byte(`[]`), linked))
	if resourceId != "" {
		mock.ExpectQuery("FROM cloud_resourses WHERE id = \\$1").
			WithArgs(resourceId).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(resourceId))
	}
	expectApplyResolutionProceeds(mock)
}

func applyLimitFix(t *testing.T, mock sqlmock.Sqlmock, size string) error {
	t.Helper()
	wire := `{"TenantId":"` + applyTestTenant + `","UserId":"u1","AccountIds":["` + applyTestEventAccount + `"],` +
		`"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + applyTestEventAccount + `"]}}`
	_, err := ApplyEventResolution(applyResolutionTestContext(t, wire), EventRecommendationApplyRequest{
		AccountId: applyTestEventAccount,
		EventId:   applyTestEventID,
		Data:      map[string]any{"size": size, "restart": false, "increase_replicas": ""},
	})
	return err
}

// sentContainer runs the fix and returns the one container entry queued for the agent.
func sentContainer(t *testing.T, aggregationKey, size string) map[string]any {
	t.Helper()
	mock := setupApplyResolutionTest(t)
	expectLimitFixLoads(mock, aggregationKey, limitFixResourceID)
	mock.ExpectExec("INSERT INTO event_resolution").WillReturnResult(sqlmock.NewResult(0, 1))
	var payload string
	mock.ExpectExec("INSERT INTO agent_task").
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), "rightsizing_resource", agentPayload{&payload},
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))

	require.NoError(t, applyLimitFix(t, mock, size))
	require.NoError(t, mock.ExpectationsWereMet())

	var task struct {
		ActionParams struct {
			Containers []map[string]any `json:"containers"`
		} `json:"action_params"`
	}
	require.NoError(t, json.Unmarshal([]byte(payload), &task))
	require.Len(t, task.ActionParams.Containers, 1)
	return task.ActionParams.Containers[0]
}

func TestLimitFixChangesOnlyItsOwnLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		alert, size string
		want        map[string]any
	}{
		"cpu": {limitFixCPUAlert, "2", map[string]any{
			"container_name": "app", "cpu_request": "500m", "cpu_limit": "2", "memory_request": "1Gi", "memory_limit": "1Gi",
		}},
		"memory": {limitFixMemoryAlert, "2048Mi", map[string]any{
			"container_name": "app", "cpu_request": "500m", "cpu_limit": "1", "memory_request": "1Gi", "memory_limit": "2048Mi",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			stubWorkloadRow(t, limitFixWorkloadRow)
			assert.Equal(t, tc.want, sentContainer(t, tc.alert, tc.size))
		})
	}
}

func TestLimitFixAddsNothingTheWorkloadDoesNotHave(t *testing.T) {
	stubWorkloadRow(t, `[{"name": "app", "resources": {"requests": {"cpu": "500m"}, "limits": {"cpu": "1"}}}]`)

	assert.Equal(t, map[string]any{
		"container_name": "app", "cpu_request": "500m", "cpu_limit": "2", "memory_request": nil, "memory_limit": nil,
	}, sentContainer(t, limitFixCPUAlert, "2"))
}

func TestLimitFixIsRefusedBeforeAnAttemptIsRecorded(t *testing.T) {
	for name, tc := range map[string]struct {
		row, alert, size, want string
	}{
		"container missing from the workload row": {`[{"name": "other"}]`, limitFixCPUAlert, "2", "not known yet"},
		"workload has no row":                     {"", limitFixMemoryAlert, "2Gi", "not known yet"},
		"cpu limit below the request":             {limitFixWorkloadRow, limitFixCPUAlert, "200m", "is above cpu_limit"},
		"memory limit below the request":          {limitFixWorkloadRow, limitFixMemoryAlert, "512Mi", "is above memory_limit"},
		"memory limit without a unit":             {limitFixWorkloadRow, limitFixMemoryAlert, "2", "below the 1Mi floor"},
	} {
		t.Run(name, func(t *testing.T) {
			stubWorkloadRow(t, tc.row)
			mock := setupApplyResolutionTest(t)
			expectLimitFixLoads(mock, tc.alert, limitFixResourceID)

			err := applyLimitFix(t, mock, tc.size)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// An empty id is not a valid cloud_resource_id, so this never reaches the workload row.
func TestLimitFixIsRefusedForAnEventWithoutAResource(t *testing.T) {
	mock := setupApplyResolutionTest(t)
	expectLimitFixLoads(mock, limitFixCPUAlert, "")

	err := applyLimitFix(t, mock, "2")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not linked to its workload")
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestLimitFixReportsAWorkloadRowItCannotRead(t *testing.T) {
	stubWorkloadHold(t, hpa.Hold{}, errors.New("read workload HPA: connection refused"))
	mock := setupApplyResolutionTest(t)
	expectLimitFixLoads(mock, limitFixCPUAlert, limitFixResourceID)

	assert.EqualError(t, applyLimitFix(t, mock, "2"), "read workload HPA: connection refused")
	assert.NoError(t, mock.ExpectationsWereMet())
}
