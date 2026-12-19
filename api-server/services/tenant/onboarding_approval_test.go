package tenant

import (
	"log/slog"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/security"
)

// Self-signup approval (#43871) — the Go half: the compare-and-set status
// update, the lookup by email or approval token, and the re-signup delete that
// leaves an approver's pending request alone. The SQL semantics themselves are
// exercised against Postgres in the PR; these pin what the handlers send.

func onboardingCtx() *security.RequestContext {
	return security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
}

func TestUpdateTenantOnboardingStatus_CompareAndSetReportsWhetherItMoved(t *testing.T) {
	ffMockDB.ExpectExec(updateTenantOnboardingStatusSQL).
		WithArgs("approved", "2026-11-11T00:00:00Z", "row-1", "", "awaiting_approval").
		WillReturnResult(sqlmock.NewResult(0, 0))

	resp, err := UpdateTenantOnboardingStatus(onboardingCtx(), TenantOnboardingUpdateStatusRequest{
		Id: "row-1", Status: "approved", UpdatedAt: "2026-11-11T00:00:00Z", ExpectedStatus: "awaiting_approval",
	})

	require.NoError(t, err)
	// Another request already decided: the caller must not act on the transition.
	assert.Equal(t, 0, resp.AffectedRows)
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}

func TestUpdateTenantOnboardingStatus_StoresTheApprovalToken(t *testing.T) {
	ffMockDB.ExpectExec(updateTenantOnboardingStatusSQL).
		WithArgs("awaiting_approval", "2026-11-11T00:00:00Z", "row-1", "tok", "pending").
		WillReturnResult(sqlmock.NewResult(0, 1))

	resp, err := UpdateTenantOnboardingStatus(onboardingCtx(), TenantOnboardingUpdateStatusRequest{
		Id: "row-1", Status: "awaiting_approval", UpdatedAt: "2026-11-11T00:00:00Z", ExpectedStatus: "pending", ApprovalToken: "tok",
	})

	require.NoError(t, err)
	assert.Equal(t, TenantOnboardingUpdateStatusResponse{Id: "row-1", AffectedRows: 1}, resp)
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}

func TestUpdateTenantOnboardingStatus_UnconditionalCallersStillWork(t *testing.T) {
	// The pre-approval callers send neither new field: same update as before.
	ffMockDB.ExpectExec(updateTenantOnboardingStatusSQL).
		WithArgs("expired", "2026-11-11T00:00:00Z", "row-1", "", "").
		WillReturnResult(sqlmock.NewResult(0, 1))

	resp, err := UpdateTenantOnboardingStatus(onboardingCtx(), TenantOnboardingUpdateStatusRequest{
		Id: "row-1", Status: "expired", UpdatedAt: "2026-11-11T00:00:00Z",
	})

	require.NoError(t, err)
	assert.Equal(t, 1, resp.AffectedRows)
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}

func TestGetTenantOnboarding_ByEmailOrApprovalToken(t *testing.T) {
	cols := []string{"id", "verification_status", "verification_token_expiration", "username", "tenant_name", "user_displayname", "created_at", "updated_at"}

	ffMockDB.ExpectQuery(getTenantOnboardingByUsernameSQL).
		WithArgs("Jane@Acme.example").
		WillReturnRows(sqlmock.NewRows(cols).AddRow("row-1", "awaiting_approval", "2026-11-11T00:15:00Z", "jane@acme.example", "Acme", "Jane", "2026-11-11T00:00:00Z", "2026-11-11T00:05:00Z"))
	byEmail, err := GetTenantOnboarding(onboardingCtx(), TenantOnboardingGetRequest{Username: "Jane@Acme.example"})
	require.NoError(t, err)
	require.Len(t, byEmail, 1)
	assert.Equal(t, "awaiting_approval", *byEmail[0].VerificationStatus)
	// The approval link's 7-day expiry counts from the status change.
	assert.Equal(t, "2026-11-11T00:05:00Z", *byEmail[0].UpdatedAt)

	ffMockDB.ExpectQuery(getTenantOnboardingByApprovalTokenSQL).
		WithArgs("tok").
		WillReturnRows(sqlmock.NewRows(cols))
	byToken, err := GetTenantOnboarding(onboardingCtx(), TenantOnboardingGetRequest{ApprovalToken: "tok"})
	require.NoError(t, err)
	assert.Empty(t, byToken)

	require.NoError(t, ffMockDB.ExpectationsWereMet())
}

func TestGetTenantOnboarding_NeedsExactlyOneKey(t *testing.T) {
	for _, request := range []TenantOnboardingGetRequest{{}, {Username: "a@b.c", ApprovalToken: "tok"}} {
		_, err := GetTenantOnboarding(onboardingCtx(), request)
		assert.Error(t, err, "%+v", request)
	}
	// Refused before any query.
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}

func TestDeleteTenantOnboardingByUsername_LeavesApprovalRequestsAlone(t *testing.T) {
	ffMockDB.ExpectExec(deleteTenantOnboardingSQL).
		WithArgs("Jane@Acme.example").
		WillReturnResult(sqlmock.NewResult(0, 0))

	resp, err := DeleteTenantOnboardingByUsername(onboardingCtx(), TenantOnboardingDeleteByUsernameRequest{Username: "Jane@Acme.example"})

	require.NoError(t, err)
	assert.Equal(t, 0, resp.AffectedRows)
	assert.Contains(t, deleteTenantOnboardingSQL, "NOT IN ('awaiting_approval', 'approved', 'rejected')")
	// A differently-cased re-signup must replace the earlier attempt, not add a second row.
	assert.Contains(t, deleteTenantOnboardingSQL, "lower(username) = lower($1)")
	require.NoError(t, ffMockDB.ExpectationsWereMet())
}
