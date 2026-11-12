package optimizer

import (
	"context"
	"testing"

	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/services/security"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// The autopilot routes check the caller's grant on the account the request
// names; the autopilot or approval is then loaded by id. It must be that
// account's, or nothing changes: otherwise a grant on one account would reach
// another account's autopilot by its id.
func TestAutoOptimizeOfAnotherAccountIsRefused(t *testing.T) {
	ctx := context.Background()
	ao := gatedAutoOptimize()
	checked := uuid.New() // the account the route authorized, not the row's
	sc := security.NewRequestContextForTenantAccountAdmin(ao.TenantID.String(), uuid.NewString(), []string{checked.String()})

	t.Run("autooptimize_update", func(t *testing.T) {
		repo := new(MockOptimizerRepository)
		repo.On("GetAutoOptimize", mock.Anything, ao.ID).Return(ao, nil)
		svc := &optimizerService{dao: repo}

		_, err := svc.UpdateAutoOptimize(ctx, sc, checked, model.AutoOptimizeRequestModel{ID: &ao.ID, Category: ao.Category})

		assert.ErrorContains(t, err, "does not belong to this account")
		assert.Equal(t, []string{"GetAutoOptimize"}, calledMethods(repo), "nothing written")
	})

	t.Run("autooptimize_update_status", func(t *testing.T) {
		repo := new(MockOptimizerRepository)
		repo.On("GetAutoOptimize", mock.Anything, ao.ID).Return(ao, nil)
		svc := &optimizerService{dao: repo}

		err := svc.ChangeStatus(ctx, sc, checked, ao.ID, model.AutoOptimizeStatusDisabled, false)

		assert.ErrorContains(t, err, "account mismatch")
		assert.Equal(t, []string{"GetAutoOptimize"}, calledMethods(repo), "nothing written")
	})

	t.Run("autooptimize_update_approval", func(t *testing.T) {
		// The approval lookup is scoped to the checked account in SQL; its
		// autopilot is re-checked in case the two ever disagree.
		approval := &model.AutoOptimizeApproval{ID: uuid.New(), AutoPilotID: ao.ID, Status: model.AutoOptimizeApprovalStatusPending}
		repo := new(MockOptimizerRepository)
		repo.On("GetAutoOptimizeApproval", mock.Anything, approval.ID, ao.TenantID, checked).Return(approval, nil)
		repo.On("GetAutoOptimize", mock.Anything, ao.ID).Return(ao, nil)
		svc := &optimizerService{dao: repo}

		_, err := svc.DecideApproval(ctx, sc, checked, approval.ID, ApprovalDecisionApprove, "")

		assert.Equal(t, 404, approvalErrCode(t, err))
		assert.Equal(t, []string{"GetAutoOptimizeApproval", "GetAutoOptimize"}, calledMethods(repo), "nothing decided")
	})
}

func calledMethods(repo *MockOptimizerRepository) []string {
	var out []string
	for _, c := range repo.Calls {
		out = append(out, c.Method)
	}
	return out
}
