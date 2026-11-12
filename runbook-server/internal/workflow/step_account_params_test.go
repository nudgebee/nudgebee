package workflow

import (
	"testing"

	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/tasks"
	"nudgebee/runbook/services/security"

	"github.com/stretchr/testify/assert"
	"go.temporal.io/sdk/converter"
)

// Saving a step whose account parameter names an account other than the
// workflow's needs the caller's read access there — a built-in role, or a
// workflows grant tenant-wide or bound to that account — checked before the
// account is looked up. This is the save-time check of workflow_create,
// workflow_update, workflow_check / workflow_validate, workflow_dryrun_execute
// and workflows_update_definition, which all validate through validateTaskTypes.
func TestStepAccountParamsNeedTheCallersGrant(t *testing.T) {
	const (
		own  = "00000000-0000-0000-0000-00000000000a"
		peer = "00000000-0000-0000-0000-00000000000b"
	)
	var looked []string
	origValidate, origProvider := validateAccount, accountProvider
	validateAccount = func(_ *security.RequestContext, id string) error { looked = append(looked, id); return nil }
	accountProvider = func(_ *security.RequestContext, id string) (string, error) {
		looked = append(looked, id)
		return "AWS", nil
	}
	t.Cleanup(func() { validateAccount, accountProvider = origValidate, origProvider })

	wire := func(extra string) string {
		return `{"TenantId":"t1","UserId":"u1","AccountIds":["` + own + `","` + peer + `"],` + extra + `}`
	}
	callers := []struct {
		name    string
		wire    string
		allowed bool
	}{
		{"workflows:Write bound to the workflow's account only", wire(`"Roles":[],"ScopedCustomPermissions":{"` + own + `":{"workflows:Write":true}}`), false},
		{"workflows:Read bound to the step's account as well", wire(`"Roles":[],"ScopedCustomPermissions":{"` + own + `":{"workflows:Write":true},"` + peer + `":{"workflows:Read":true}}`), true},
		{"workflows:Execute bound to the step's account is not Read", wire(`"Roles":[],"ScopedCustomPermissions":{"` + own + `":{"workflows:Write":true},"` + peer + `":{"workflows:Execute":true}}`), false},
		{"tenant-wide workflows:Write", wire(`"Roles":[],"CustomPermissions":{"workflows:Write":true}`), true},
		{"built-in account admin of the workflow's account only", wire(`"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + own + `"]}`), false},
		{"built-in tenant admin", wire(`"Roles":["tenant_admin"]`), true},
	}
	steps := map[string]model.Task{
		"script step on another account": {ID: "s", Type: "scripting.run_script",
			Params: map[string]any{"script": "true", "account_id": peer, "executor_type": "kubernetes"}},
		"step in a group": {ID: "g", Type: "core.group", Params: map[string]any{"tasks": []any{
			map[string]any{"id": "s", "type": "scripting.run_script", "params": map[string]any{"script": "true", "account_id": peer}},
		}}},
	}
	s := NewService(&MockTemporalClient{}, new(MockWorkflowStore), converter.GetDefaultDataConverter(), tasks.NewInitializedTaskRegistry(), &WorkflowExecutor{}, nil)

	for stepName, step := range steps {
		for _, caller := range callers {
			t.Run(stepName+"/"+caller.name, func(t *testing.T) {
				looked = nil
				wf := model.Workflow{Definition: model.WorkflowDefinition{Tasks: []model.Task{step}}}

				err := s.validateTaskTypes(grantContext(t, caller.wire, "workflows:Write"), own, wf)

				if caller.allowed {
					assert.NoError(t, err)
					assert.Contains(t, looked, peer)
					return
				}
				assert.ErrorContains(t, err, "names account '"+peer+"', which is not accessible")
				assert.Empty(t, looked, "the account is not looked up")
			})
		}
	}

	// The workflow's own account was authorized by the action, and a template
	// resolves at run time, where the step is authorized again.
	for name, account := range map[string]string{"the workflow's own account": own, "a templated account": "{{ Inputs.account }}"} {
		t.Run(name, func(t *testing.T) {
			wf := model.Workflow{Definition: model.WorkflowDefinition{Tasks: []model.Task{{ID: "s", Type: "scripting.run_script",
				Params: map[string]any{"script": "true", "account_id": account}}}}}
			assert.NoError(t, s.validateTaskTypes(grantContext(t, callers[0].wire, "workflows:Write"), own, wf))
		})
	}
}
