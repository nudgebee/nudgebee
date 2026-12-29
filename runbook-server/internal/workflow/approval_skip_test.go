package workflow

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"

	"nudgebee/runbook/internal/model"
)

const gateIf = "{{ Tasks['approve'].output.status == 'approve' }}"

// skipDefinition is the shape the SOP builder writes: a read, an approval, the
// one scale it gates (with a limit), and a read-only follow-up.
func skipDefinition() model.WorkflowDefinition {
	return model.WorkflowDefinition{
		Triggers: []model.Trigger{{Type: model.WorkflowTriggerManual, Params: map[string]any{}, Layout: &model.WorkflowTaskLayout{X: 10, Y: 20}}},
		Tasks: []model.Task{
			{ID: "check", Type: "observability.metrics", Params: map[string]any{"query": "kube_deployment_status_replicas{deployment=\"checkout\"}"}},
			{ID: "approve", Type: "core.approval", DependsOn: []string{"check"}, Params: map[string]any{"message": "Scale checkout to 5?"}},
			{ID: "scale", Type: "k8s.horizontal_rightsize", DependsOn: []string{"approve"}, If: gateIf, Params: map[string]any{
				"namespace": "shop", "kind": "Deployment", "name": "checkout", "direction": "up", "change_to": float64(5), "max": float64(10),
			}},
			{ID: "report", Type: "core.print", DependsOn: []string{"scale"}, Params: map[string]any{"message": "{{ Tasks['scale'].output.description }}"}},
		},
	}
}

func taskByID(def *model.WorkflowDefinition, id string) *model.Task {
	for i := range def.Tasks {
		if def.Tasks[i].ID == id {
			return &def.Tasks[i]
		}
	}
	return nil
}

func TestApprovalSkipTargetEligible(t *testing.T) {
	target, reasons := approvalSkipTarget(skipDefinition(), "acct-a", "approve")
	require.Empty(t, reasons)
	assert.Equal(t, "scale", target.GatedTaskID)
	assert.Equal(t, "approve", target.Answer)
	assert.NotEmpty(t, target.Hash)

	down := skipDefinition()
	taskByID(&down, "scale").Params = map[string]any{"namespace": "shop", "kind": "Deployment", "name": "checkout", "direction": "down", "change_by": float64(1), "min": float64(2)}
	_, reasons = approvalSkipTarget(down, "acct-a", "approve")
	assert.Empty(t, reasons, "a scale down with a min")

	own := skipDefinition()
	taskByID(&own, "scale").Params["account_id"] = "acct-a"
	_, reasons = approvalSkipTarget(own, "acct-a", "approve")
	assert.Empty(t, reasons, "the automation's own account, named")
}

// The admin confirms the change the step really makes: what it scales, by or
// to how much, and the limit that holds it.
func TestApprovalSkipChangeDescribesTheGatedStep(t *testing.T) {
	five, one := int64(5), int64(1)
	assert.Equal(t, &model.ApprovalSkipChange{
		StepID: "scale", Kind: "Deployment", Namespace: "shop", Name: "checkout", Direction: "up", ChangeTo: &five, Limit: 10,
	}, approvalSkipChange(skipDefinition(), "scale"))

	down := skipDefinition()
	taskByID(&down, "scale").Params = map[string]any{
		"namespace": "shop", "kind": "Deployment", "name": "checkout", "scale_up": false, "change_by": float64(1), "min": float64(2), "max": float64(9),
		"gitops_config": map[string]any{"enabled": true},
	}
	assert.Equal(t, &model.ApprovalSkipChange{
		StepID: "scale", Kind: "Deployment", Namespace: "shop", Name: "checkout", Direction: "down", ChangeBy: &one, Limit: 2, PullRequest: true,
	}, approvalSkipChange(down, "scale"), "a scale down is held by its min, and a GitOps step opens a pull request")

	assert.Nil(t, approvalSkipChange(skipDefinition(), "missing"))
}

func TestApprovalSkipTargetRefuses(t *testing.T) {
	restart := func(deps []string, cond string) model.Task {
		return model.Task{ID: "restart", Type: "k8s.workload_restart", DependsOn: deps, If: cond, Params: map[string]any{"name": "checkout"}}
	}
	cases := []struct {
		name   string
		edit   func(d *model.WorkflowDefinition)
		id     string
		reason string
	}{
		{name: "not an approval step", id: "scale", reason: skipNotApprovalStep},
		{name: "the engine's gate", id: model.ApprovalGateTaskID, reason: skipNotApprovalStep},
		{name: "an approval nested in a group", id: "approve", reason: skipNotApprovalStep, edit: func(d *model.WorkflowDefinition) {
			a := *taskByID(d, "approve")
			d.Tasks[1] = model.Task{ID: "g", Type: "core.group", Tasks: []model.Task{a}}
		}},
		{name: "an id an inline step is renamed to", id: "g-approve", reason: skipNestedStep, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "approve").ID = "g-approve"
			taskByID(d, "scale").DependsOn = []string{"g-approve"}
			taskByID(d, "scale").If = "{{ Tasks['g-approve'].output.status == 'approve' }}"
			d.Tasks = append(d.Tasks, model.Task{ID: "g", Type: "core.group", Params: map[string]any{"tasks": []any{map[string]any{"id": "approve", "type": "core.print"}}}})
		}},
		{name: "templated options", id: "approve", reason: skipOptionsNotFixed, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "approve").Params["approval_options"] = "{{ Tasks['check'].output.data }}"
		}},
		{name: "a templated option", id: "approve", reason: skipOptionsNotFixed, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "approve").Params["approval_options"] = []any{"approve", "{{ Inputs.option }}"}
		}},
		{name: "nothing changes", id: "approve", reason: skipNoChangeStep, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "scale").Type = "core.print"
		}},
		{name: "two change steps gated", id: "approve", reason: skipSeveralChangeSteps, edit: func(d *model.WorkflowDefinition) {
			d.Tasks = append(d.Tasks, restart([]string{"approve"}, gateIf))
		}},
		{name: "a change after the gated step, with no condition", id: "approve", reason: skipSeveralChangeSteps, edit: func(d *model.WorkflowDefinition) {
			d.Tasks = append(d.Tasks, restart([]string{"report"}, ""))
		}},
		{name: "a change before the approval", id: "approve", reason: skipSeveralChangeSteps, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "check").Type = "k8s.cli"
		}},
		{name: "a change that nothing links to the approval", id: "approve", reason: skipSeveralChangeSteps, edit: func(d *model.WorkflowDefinition) {
			d.Tasks = append(d.Tasks, restart(nil, ""))
		}},
		{name: "a step of an unknown type", id: "approve", reason: skipSeveralChangeSteps, edit: func(d *model.WorkflowDefinition) {
			d.Tasks = append(d.Tasks, model.Task{ID: "x", Type: "k8s.not_a_task"})
		}},
		{name: "a call to another automation", id: "approve", reason: skipSeveralChangeSteps, edit: func(d *model.WorkflowDefinition) {
			d.Tasks = append(d.Tasks, model.Task{ID: "call", Type: "core.call-workflow", Params: map[string]any{"workflow_name": "other"}})
		}},
		{name: "a change in a group behind the approval", id: "approve", reason: skipOtherChange, edit: func(d *model.WorkflowDefinition) {
			d.Tasks = append(d.Tasks, model.Task{ID: "g", Type: "core.group", DependsOn: []string{"approve"}, If: gateIf,
				Params: map[string]any{"tasks": []any{map[string]any{"id": "r", "type": "k8s.workload_restart"}}}})
		}},
		{name: "a change in a nested task list", id: "approve", reason: skipOtherChange, edit: func(d *model.WorkflowDefinition) {
			d.Tasks = append(d.Tasks, model.Task{ID: "g", Type: "core.group", Tasks: []model.Task{{ID: "inner", Type: "core.group", Tasks: []model.Task{restart(nil, "")}}}})
		}},
		{name: "a change in a switch case body", id: "approve", reason: skipOtherChange, edit: func(d *model.WorkflowDefinition) {
			d.Tasks = append(d.Tasks, model.Task{ID: "sw", Type: "core.switch", Params: map[string]any{
				"expression": "{{ Inputs.mode }}",
				"cases":      []any{map[string]any{"value": "ok", "tasks": []any{map[string]any{"id": "r", "type": "k8s.cli"}}}},
			}})
		}},
		{name: "a change in a foreach body", id: "approve", reason: skipOtherChange, edit: func(d *model.WorkflowDefinition) {
			d.Tasks = append(d.Tasks, model.Task{ID: "fe", Type: "core.foreach", Params: map[string]any{
				"items": []any{"a"}, "tasks": []any{map[string]any{"id": "x", "type": "k8s.cli"}},
			}})
		}},
		{name: "steps from a template", id: "approve", reason: skipTemplatedSteps, edit: func(d *model.WorkflowDefinition) {
			d.Tasks = append(d.Tasks, model.Task{ID: "g", Type: "core.group", Params: map[string]any{"tasks": "{{ Inputs.steps }}"}})
		}},
		{name: "a step type from a template", id: "approve", reason: skipTemplatedSteps, edit: func(d *model.WorkflowDefinition) {
			d.Tasks = append(d.Tasks, model.Task{ID: "g", Type: "core.group", Params: map[string]any{"tasks": []any{map[string]any{"id": "x", "type": "{{ Inputs.type }}"}}}})
		}},
		{name: "a change in a hook of a step before the approval", id: "approve", reason: skipOtherChange, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "check").Hooks = &model.Hooks{Failure: []model.Action{{Type: "k8s.workload_restart"}}}
		}},
		{name: "a change in a follow-up's hook", id: "approve", reason: skipOtherChange, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "report").Hooks = &model.Hooks{Failure: []model.Action{{Type: "k8s.workload_restart"}}}
		}},
		{name: "a change in the approval's hook", id: "approve", reason: skipOtherChange, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "approve").Hooks = &model.Hooks{Success: []model.Action{{Type: "k8s.workload_restart"}}}
		}},
		{name: "a change in the gated step's hook", id: "approve", reason: skipOtherChange, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "scale").Hooks = &model.Hooks{Success: []model.Action{{Type: "k8s.cli", Params: map[string]any{"command": "kubectl delete pod x"}}}}
		}},
		{name: "an unknown type in a group behind the approval", id: "approve", reason: skipOtherChange, edit: func(d *model.WorkflowDefinition) {
			d.Tasks = append(d.Tasks, model.Task{ID: "g", Type: "core.group", DependsOn: []string{"approve"}, If: gateIf,
				Params: map[string]any{"tasks": []any{map[string]any{"id": "u", "type": "foo.bar"}}}})
		}},
		{name: "an unknown type in a step's hook", id: "approve", reason: skipOtherChange, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "check").Hooks = &model.Hooks{Success: []model.Action{{Type: "foo.bar"}}}
		}},
		{name: "an unknown type in the definition's hooks", id: "approve", reason: skipOtherChange, edit: func(d *model.WorkflowDefinition) {
			d.Hooks = &model.Hooks{Always: []model.Action{{Type: "foo.bar"}}}
		}},
		{name: "a change in the definition's hooks", id: "approve", reason: skipOtherChange, edit: func(d *model.WorkflowDefinition) {
			d.Hooks = &model.Hooks{Always: []model.Action{{Type: "k8s.cli"}}}
		}},
		{name: "a condition with more than the answer", id: "approve", reason: skipConditionNotSimple, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "scale").If = "{{ Tasks['approve'].output.status == 'approve' and Inputs.go }}"
		}},
		{name: "an answer that is not an option", id: "approve", reason: skipConditionNotSimple, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "scale").If = "{{ Tasks['approve'].output.status == 'approved' }}"
		}},
		{name: "not after the approval", id: "approve", reason: skipConditionNotSimple, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "scale").DependsOn = []string{"check"}
		}},
		{name: "a delete", id: "approve", reason: skipDeleteStep, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "scale").Type = "k8s.pod_delete"
		}},
		{name: "a change with no limit of its own", id: "approve", reason: skipNotLimitedStep, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "scale").Type = "k8s.workload_restart"
		}},
		{name: "a fan-out", id: "approve", reason: skipMatrix, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "scale").Matrix = map[string]any{"name": []any{"a", "b"}}
		}},
		{name: "a templated name", id: "approve", reason: skipTemplatedTarget, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "scale").Params["name"] = "{{ Inputs.deployment }}"
		}},
		{name: "a templated size", id: "approve", reason: skipTemplatedTarget, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "scale").Params["change_to"] = "{{ Inputs.replicas }}"
		}},
		{name: "a templated account", id: "approve", reason: skipTemplatedTarget, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "scale").Params["account_id"] = "{{ Inputs.account }}"
		}},
		{name: "a templated limit", id: "approve", reason: skipTemplatedTarget, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "scale").Params["max"] = "{{ Inputs.max }}"
		}},
		{name: "another account", id: "approve", reason: skipOtherAccount, edit: func(d *model.WorkflowDefinition) {
			taskByID(d, "scale").Params["account_id"] = "acct-b"
		}},
		{name: "no max on a scale up", id: "approve", reason: skipNoLimit, edit: func(d *model.WorkflowDefinition) {
			delete(taskByID(d, "scale").Params, "max")
			taskByID(d, "scale").Params["min"] = float64(1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			def := skipDefinition()
			if tc.edit != nil {
				tc.edit(&def)
			}
			_, reasons := approvalSkipTarget(def, "acct-a", tc.id)
			assert.Contains(t, reasons, tc.reason)
		})
	}
}

// The hash's serialisation is pinned: changing it voids every mark.
func TestApprovalSkipHashGolden(t *testing.T) {
	target, _ := approvalSkipTarget(skipDefinition(), "acct-a", "approve")
	assert.Equal(t, "v1:9cf11c851e8eb2466f484fb950c2a9a4161aeee456611fdf917f23505364e5ba", target.Hash)
}

func TestApprovalSkipHashIgnoresLayoutAndResave(t *testing.T) {
	base, _ := approvalSkipTarget(skipDefinition(), "acct-a", "approve")

	moved := skipDefinition()
	for i := range moved.Tasks {
		moved.Tasks[i].Layout = &model.WorkflowTaskLayout{X: float64(100 * i), Y: 7}
		moved.Tasks[i].PrevEdges = []any{"x"}
	}
	moved.Triggers[0].Layout = &model.WorkflowTaskLayout{X: 999, Y: 999}
	moved.Layout = &model.WorkflowDefinitionLayout{Viewport: &model.WorkflowViewport{Zoom: 2}}
	got, _ := approvalSkipTarget(moved, "acct-a", "approve")
	assert.Equal(t, base.Hash, got.Hash, "moving nodes, the trigger included")

	// A webhook automation re-saved unchanged: the builder drops the system
	// secret and the internal name, and the save puts both back.
	stored := &model.Workflow{Definition: skipDefinition()}
	stored.Definition.Triggers = []model.Trigger{{Type: model.WorkflowTriggerWebhook,
		Params: map[string]any{"integration_name": "hook-1", "secret": "s3cret"}, Internal: &model.TriggerInternal{Name: "hook-1"}}}
	before, _ := approvalSkipTarget(stored.Definition, "acct-a", "approve")
	resaved := &model.Workflow{Definition: skipDefinition()}
	resaved.Definition.Triggers = []model.Trigger{{Type: model.WorkflowTriggerWebhook, Params: map[string]any{"integration_name": "hook-1"}}}
	normalizeWebhookTriggers("wf-1", resaved)
	require.NoError(t, enforceWebhookSecrets(resaved, stored, "wf-1"))
	after, _ := approvalSkipTarget(resaved.Definition, "acct-a", "approve")
	assert.Equal(t, before.Hash, after.Hash, "re-saving an unchanged definition")
}

// The hash is the whole definition: an edit anywhere changes it.
func TestApprovalSkipHashCoversTheWholeDefinition(t *testing.T) {
	base, _ := approvalSkipTarget(skipDefinition(), "acct-a", "approve")
	for name, edit := range map[string]func(d *model.WorkflowDefinition){
		"the size":                   func(d *model.WorkflowDefinition) { taskByID(d, "scale").Params["change_to"] = float64(6) },
		"the approval's prompt":      func(d *model.WorkflowDefinition) { taskByID(d, "approve").Params["message"] = "Scale?" },
		"a step before the approval": func(d *model.WorkflowDefinition) { taskByID(d, "check").Params["query"] = "up" },
		"a follow-up":                func(d *model.WorkflowDefinition) { taskByID(d, "report").Params["message"] = "done" },
		"a new read-only step":       func(d *model.WorkflowDefinition) { d.Tasks = append(d.Tasks, model.Task{ID: "p", Type: "core.print"}) },
		"a step's timeout":           func(d *model.WorkflowDefinition) { taskByID(d, "check").Timeout = "5m" },
		"the triggers":               func(d *model.WorkflowDefinition) { d.Triggers[0].Params["note"] = "x" },
		"a webhook's integration": func(d *model.WorkflowDefinition) {
			d.Triggers[0] = model.Trigger{Type: model.WorkflowTriggerWebhook, Params: map[string]any{"integration_name": "hook-2"}}
		},
		"the inputs":                  func(d *model.WorkflowDefinition) { d.Inputs = []model.Input{{ID: "replicas"}} },
		"the automation's tier limit": func(d *model.WorkflowDefinition) { d.MaxTier = 2 },
		"the definition hooks": func(d *model.WorkflowDefinition) {
			d.Hooks = &model.Hooks{Failure: []model.Action{{Type: "core.print"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			def := skipDefinition()
			edit(&def)
			got, _ := approvalSkipTarget(def, "acct-a", "approve")
			assert.NotEqual(t, base.Hash, got.Hash)
		})
	}
}

// Always asks: a dry run, a called inline definition, an approval nested in
// a group, switch or foreach (run renamed, never top-level), and a fan-out.
func TestApprovalSkipTargetsOfARun(t *testing.T) {
	wf := &model.Workflow{ID: "wf-1", AccountID: "acct-a", Definition: skipDefinition()}
	wf.ApprovalSkipTargets = approvalSkipTargets(wf)
	require.Contains(t, wf.ApprovalSkipTargets, "approve")
	param := approvalSkipParam(wf, *taskByID(&wf.Definition, "approve"))
	require.NotNil(t, param)
	assert.Equal(t, "scale", param["gated_task_id"])

	dry := &model.Workflow{ID: "dryrun-1", DryRun: true, Definition: skipDefinition()}
	assert.Empty(t, approvalSkipTargets(dry))
	inline := &model.Workflow{ID: "inline-abc", Definition: skipDefinition()}
	assert.Empty(t, approvalSkipTargets(inline))

	hydrated := *taskByID(&wf.Definition, "approve")
	hydrated.ID, hydrated.OriginalID = "approve", "approve"
	assert.Nil(t, approvalSkipParam(wf, hydrated), "a step run from a container's body")
	assert.Nil(t, approvalSkipParam(wf, model.Task{ID: "approve-x", Type: "core.approval"}))

	for name, container := range map[string]model.Task{
		"group":   {ID: "g", Type: "core.group", Params: map[string]any{"tasks": []any{map[string]any{"id": "approve", "type": "core.approval"}}}},
		"switch":  {ID: "sw", Type: "core.switch", Params: map[string]any{"cases": []any{map[string]any{"value": "a", "tasks": []any{map[string]any{"id": "approve", "type": "core.approval"}}}}}},
		"foreach": {ID: "fe", Type: "core.foreach", Params: map[string]any{"items": []any{"a"}, "tasks": []any{map[string]any{"id": "approve", "type": "core.approval"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			def := skipDefinition()
			def.Tasks = []model.Task{def.Tasks[0], container, *taskByID(&def, "scale")}
			assert.Empty(t, approvalSkipTargets(&model.Workflow{ID: "wf-1", Definition: def}))
		})
	}

	bound := &model.Workflow{ID: "wf-1", Definition: skipDefinition(), Binding: &model.WorkflowBinding{Role: model.BindingRoleAutomation}}
	assert.Empty(t, approvalSkipTargets(bound), "an agent's automation, even one bound after it was marked")
	other := &model.Workflow{ID: "wf-1", AccountID: "acct-b", Definition: skipDefinition()}
	taskByID(&other.Definition, "scale").Params["account_id"] = "acct-a"
	assert.Empty(t, approvalSkipTargets(other), "a change on another account than the run's")

	fanOut := skipDefinition()
	taskByID(&fanOut, "scale").Matrix = map[string]any{"name": []any{"a", "b"}}
	assert.Empty(t, approvalSkipTargets(&model.Workflow{ID: "wf-1", Definition: fanOut}))
}

func skipRun(id string, status model.WorkflowExecutionStatus, approval map[string]any, gated model.TaskStatus) *model.WorkflowExecutionDetails {
	def := skipDefinition()
	return &model.WorkflowExecutionDetails{
		Id: id, Status: status, Definition: &def, DefinitionSource: "version",
		Tasks: []model.TaskExecutionDetails{
			{ID: "approve", Status: model.TaskStatusCompleted, Output: approval},
			{ID: "scale", Status: gated},
		},
	}
}

const (
	alice = "11111111-1111-1111-1111-111111111111"
	bob   = "22222222-2222-2222-2222-222222222222"
)

func approved(by string) map[string]any { return map[string]any{"status": "approve", "approver": by} }

func TestCleanApprovedRuns(t *testing.T) {
	target, _ := approvalSkipTarget(skipDefinition(), "acct-a", "approve")
	done, failed := model.WorkflowExecutionStatusCompleted, model.WorkflowExecutionStatusFailed
	ok := model.TaskStatusCompleted

	draft := skipRun("draft", done, approved(alice), ok)
	draft.Memo = map[string]any{model.MemoWorkflowIsDraftRun: true}
	dry := skipRun("dry", done, approved(alice), ok)
	dry.DefinitionSource = "history"
	other := skipRun("other", done, approved(alice), ok)
	taskByID(other.Definition, "check").Params["query"] = "up"

	runs := []*model.WorkflowExecutionDetails{
		skipRun("r1", done, approved(alice), ok),
		skipRun("rejected", done, map[string]any{"status": "reject", "approver": alice}, model.TaskStatusSkipped),
		skipRun("email", done, approved("email:ops@example.com"), ok),
		skipRun("system", done, approved("00000000-0000-0000-0000-000000000000"), ok),
		skipRun("auto", done, map[string]any{"status": "approve", "approver": "", "ran_without_approval": true}, ok),
		draft, dry, other,
		skipRun("r2", done, approved(bob), ok),
		skipRun("r3", done, approved(alice), ok),
		skipRun("r4", done, approved(alice), ok),
	}
	got := cleanApprovedRuns(runs, "approve", target)
	assert.Equal(t, []model.ApprovalSkipRun{{ExecutionID: "r1", Approver: alice}, {ExecutionID: "r2", Approver: bob}, {ExecutionID: "r3", Approver: alice}}, got)

	// A failure after an answer ends the count: only runs since then count.
	runs = []*model.WorkflowExecutionDetails{
		skipRun("r1", done, approved(alice), ok),
		skipRun("broke", failed, approved(alice), model.TaskStatusFailed),
		skipRun("r2", done, approved(alice), ok),
		skipRun("r3", done, approved(alice), ok),
	}
	assert.Len(t, cleanApprovedRuns(runs, "approve", target), 1)
	runs[1] = skipRun("auto-broke", failed, map[string]any{"status": "approve", "ran_without_approval": true}, model.TaskStatusFailed)
	assert.Len(t, cleanApprovedRuns(runs, "approve", target), 1, "a failure after an answer from a mark too")
}

// A run that cannot be read may be the failure that resets the count, so the
// read fails instead of passing over it.
func TestReadRunsFailsClosed(t *testing.T) {
	list := []model.WorkflowExecutionSummary{
		{ID: "running", Status: model.WorkflowExecutionStatusRunning},
		{ID: "r1", Status: model.WorkflowExecutionStatusCompleted},
		{ID: "unreadable", Status: model.WorkflowExecutionStatusFailed},
		{ID: "r2", Status: model.WorkflowExecutionStatusCompleted},
	}
	var read []string
	runs, err := readRuns(list, func(id string) (*model.WorkflowExecutionDetails, error) {
		read = append(read, id)
		if id == "unreadable" {
			return nil, errors.New("history gone")
		}
		return skipRun(id, model.WorkflowExecutionStatusCompleted, approved(alice), model.TaskStatusCompleted), nil
	})
	require.ErrorContains(t, err, "unreadable")
	require.ErrorContains(t, err, "history gone")
	assert.Nil(t, runs)
	assert.Equal(t, []string{"r1", "unreadable"}, read, "a running run is not read")

	runs, err = readRuns(list[:2], func(id string) (*model.WorkflowExecutionDetails, error) {
		return skipRun(id, model.WorkflowExecutionStatusCompleted, approved(alice), model.TaskStatusCompleted), nil
	})
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, "r1", runs[0].Id)
}

func TestApprovalSkipDemotions(t *testing.T) {
	wf := &model.Workflow{ID: "wf-1", AccountID: "acct-a", Definition: skipDefinition()}
	wf.ApprovalSkipTargets = approvalSkipTargets(wf)
	ctxWith := func(approval map[string]any, gated any) *TemplateContext {
		tc := NewTemplateContext(nil, nil)
		tc.Tasks["approve"] = map[string]any{"status": "COMPLETED", "output": approval}
		tc.Tasks["scale"] = map[string]any{"status": gated}
		return tc
	}
	skipped := map[string]any{"status": "approve", "ran_without_approval": true}
	assert.Equal(t, []string{"approve"}, approvalSkipDemotions(wf, ctxWith(skipped, model.TaskStatusFailed), nil), "the gated step failed and the run went on")
	assert.Equal(t, []string{"approve"}, approvalSkipDemotions(wf, ctxWith(skipped, string(model.TaskStatusTimedOut)), nil), "a timeout is a failure")
	assert.Empty(t, approvalSkipDemotions(wf, ctxWith(skipped, model.TaskStatusCanceled), nil), "a cancelled step is not a failure")
	assert.Equal(t, []string{"approve"}, approvalSkipDemotions(wf, ctxWith(skipped, "COMPLETED"), errors.New("a later step failed")))
	assert.Empty(t, approvalSkipDemotions(wf, ctxWith(skipped, "COMPLETED"), temporal.NewCanceledError()), "a cancel is not a failure")
	assert.Empty(t, approvalSkipDemotions(wf, ctxWith(skipped, "COMPLETED"), nil))
	assert.Empty(t, approvalSkipDemotions(wf, ctxWith(approved(alice), model.TaskStatusFailed), errors.New("x")), "a person answered")
}

// With several change steps the reasons must describe the step the approval
// gates, not whichever change step sorts first.
func TestApprovalSkipTargetJudgesTheGatedStepAmongSeveral(t *testing.T) {
	d := skipDefinition()
	d.Tasks = append(d.Tasks, model.Task{ID: "a-notify", Type: "notifications.im", Params: map[string]any{"message": "scaling"}})
	target, reasons := approvalSkipTarget(d, "acct-a", "approve")
	assert.Contains(t, reasons, skipSeveralChangeSteps)
	assert.NotContains(t, reasons, skipNotLimitedStep)
	assert.NotContains(t, reasons, skipConditionNotSimple)
	assert.Equal(t, "scale", target.GatedTaskID)
}
