package workflow

import (
	"testing"

	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/tasks"
	"nudgebee/runbook/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/converter"
)

// Saving a workflow refuses a step parameter outside the options its task's
// schema declares, wherever the definition came from (JSON editor, import, AI).
func TestValidateTaskTypesRejectsValuesOutsideOptions(t *testing.T) {
	testCtx := security.NewRequestContextForTenantAccountAdmin("test_tenant_id", "test_user_id", []string{"test_account_id"})
	mockTemporalClient := &MockTemporalClient{}
	mockStore := new(MockWorkflowStore)
	service := NewService(mockTemporalClient, mockStore, converter.GetDefaultDataConverter(), tasks.NewInitializedTaskRegistry(),
		&WorkflowExecutor{temporalClient: mockTemporalClient, workflowStore: mockStore}, new(MockConfigService))

	script := func(executor any) model.Task {
		return model.Task{ID: "run", Type: "scripting.run_script", Params: map[string]any{"script": "echo hi", "executor_type": executor}}
	}

	cases := []struct {
		name    string
		tasks   []model.Task
		hooks   *model.Hooks
		wantErr []string // substrings; nil means the save is accepted
	}{
		{name: "allowed option", tasks: []model.Task{script("kubernetes")}},
		{name: "allowed option, other case", tasks: []model.Task{script("AWS_SSM")}},
		{name: "templated value resolves at run time", tasks: []model.Task{script("{{ inputs.executor }}")}},
		{
			name:    "value outside options",
			tasks:   []model.Task{script("local")},
			wantErr: []string{"task 'run'", "'executor_type'", `"local"`, "kubernetes, agent, aws_ssm"},
		},
		{
			name: "value outside options in a nested group",
			tasks: []model.Task{{ID: "grp", Type: "core.group", Params: map[string]any{"tasks": []any{
				map[string]any{"id": "run", "type": "scripting.run_script", "params": map[string]any{"script": "echo hi", "executor_type": "local"}},
			}}}},
			wantErr: []string{"task 'run'", "'executor_type'"},
		},
		{
			name:    "value outside options in a hook",
			tasks:   []model.Task{script("kubernetes")},
			hooks:   &model.Hooks{Failure: []model.Action{{Type: "scripting.run_script", Params: map[string]any{"script": "echo hi", "executor_type": "local"}}}},
			wantErr: []string{"hook 'failure[0]'", "'executor_type'"},
		},
		{
			name:    "unknown task type",
			tasks:   []model.Task{{ID: "x", Type: "scripting.no_such_task", Params: map[string]any{"executor_type": "local"}}},
			wantErr: []string{"unknown type 'scripting.no_such_task'"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wf := model.Workflow{Definition: model.WorkflowDefinition{Tasks: tc.tasks, Hooks: tc.hooks}}
			err := service.validateTaskTypes(testCtx, "test_account_id", wf)
			if tc.wantErr == nil {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, s := range tc.wantErr {
				assert.Contains(t, err.Error(), s)
			}
		})
	}
}
