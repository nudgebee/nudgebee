package workflow

import (
	"testing"

	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/tasks"
	"nudgebee/runbook/internal/tasks/types"
	"nudgebee/runbook/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// paramCaptureTask records the params it was rendered with; it takes the name
// of a step that needs no permission so the Task Runner's step check passes.
type paramCaptureTask struct{ got map[string]any }

func (t *paramCaptureTask) GetName() string             { return "core.print" }
func (t *paramCaptureTask) GetDescription() string      { return "captures params" }
func (t *paramCaptureTask) GetDisplayName() string      { return "capture" }
func (t *paramCaptureTask) InputSchema() *types.Schema  { return nil }
func (t *paramCaptureTask) OutputSchema() *types.Schema { return nil }
func (t *paramCaptureTask) Execute(_ types.TaskContext, params map[string]any) (any, error) {
	t.got = params
	return map[string]any{"data": "ok"}, nil
}

// #43933: an account admin must not use organisation-level secrets through the
// Task Runner; a caller with tenant read still can.
func TestExecuteTask_TenantScopedSecretsNeedTenantRead(t *testing.T) {
	const orgSecret, acctSecret = "org-canary-81Zq", "acct-canary-27Kp"
	acct := scopeAcctA

	run := func(t *testing.T, rc *security.RequestContext, ref string) (map[string]any, error) {
		t.Helper()
		capture := &paramCaptureTask{}
		registry := tasks.NewInitializedTaskRegistry()
		registry.RegisterTask(capture)
		configs := new(MockConfigServiceDryRun)
		configs.On("ListConfigsDecrypted", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return([]model.Config{
			{Key: "org_token", Value: orgSecret, Type: model.ConfigTypeSecret},
			{Key: "acct_token", Value: acctSecret, Type: model.ConfigTypeSecret, AccountID: &acct},
		}, nil)
		s := NewService(nil, new(MockWorkflowStore), nil, registry, nil, configs)
		_, err := s.ExecuteTask(rc, acct, "core.print", map[string]any{"message": "{{ Secrets.get('" + ref + "', '') }}"})
		return capture.got, err
	}

	t.Run("account admin without tenant read", func(t *testing.T) {
		rc := accountAdminContext(t, []string{acct}, []string{acct})
		require.False(t, rc.GetSecurityContext().HasTenantAccess(security.SecurityAccessTypeRead))

		got, err := run(t, rc, "org_token")
		require.NoError(t, err)
		assert.NotContains(t, got["message"], orgSecret, "organisation-level secret reached the task")

		got, err = run(t, rc, "acct_token")
		require.NoError(t, err)
		assert.Equal(t, acctSecret, got["message"], "account-level secret still resolves")
	})

	t.Run("tenant admin with tenant read", func(t *testing.T) {
		rc := security.NewRequestContextForTenantAccountAdmin("t1", "u1", []string{acct})
		got, err := run(t, rc, "org_token")
		require.NoError(t, err)
		assert.Equal(t, orgSecret, got["message"])
	})
}
