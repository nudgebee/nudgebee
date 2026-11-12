package workflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"nudgebee/runbook/common"
	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/tasks"
	"nudgebee/runbook/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/converter"
)

// errPastCheck is what every store and Temporal fake answers: a caller the
// access check admitted gets it (or some other non-403 error), a refused one
// gets the 403 before the fake is reached.
var errPastCheck = errors.New("past the access check")

const (
	grantAccount = "00000000-0000-0000-0000-0000000000a1" // the account every request names
	grantOther   = "00000000-0000-0000-0000-0000000000b2"
	grantWF      = "wf-1"
	grantRun     = "run-1"
)

// grantTemporal adds the visibility count the dashboard and count actions use.
type grantTemporal struct{ *MockTemporalClient }

func (g grantTemporal) CountWorkflow(ctx context.Context, req *workflowservice.CountWorkflowExecutionsRequest) (*workflowservice.CountWorkflowExecutionsResponse, error) {
	g.MethodCalled("CountWorkflow", ctx, req)
	return nil, errPastCheck
}

type grantFixture struct {
	s        *Service
	store    *MockWorkflowStore
	temporal *MockTemporalClient
}

func newGrantFixture() grantFixture {
	temporal := &MockTemporalClient{}
	store := new(MockWorkflowStore)
	templates := new(MockWorkflowTemplateStore)
	any4 := []any{mock.Anything, mock.Anything, mock.Anything, mock.Anything}
	store.On("Find", any4...).Return(nil, errPastCheck).Maybe()
	store.On("FindAccountID", mock.Anything, "t1", grantWF).Return(grantAccount, nil).Maybe()
	store.On("List", any4...).Return([]model.Workflow(nil), 0, errPastCheck).Maybe()
	store.On("CountWorkflows", append(any4, mock.Anything)...).Return(int64(0), errPastCheck).Maybe()
	store.On("ListAIToolCandidates", mock.Anything, mock.Anything, mock.Anything).Return(nil, errPastCheck).Maybe()
	store.On("GetWorkflowVersion", mock.Anything, mock.Anything, mock.Anything).Return(nil, errPastCheck).Maybe()
	temporal.On("ListWorkflow", mock.Anything, mock.Anything).Return(nil, errPastCheck).Maybe()
	temporal.On("DescribeWorkflowExecution", mock.Anything, mock.Anything, mock.Anything).Return(nil, errPastCheck).Maybe()
	temporal.On("CountWorkflow", mock.Anything, mock.Anything).Return(nil, errPastCheck).Maybe()
	templates.On("ListGlobal", mock.Anything, mock.Anything).Return([]model.WorkflowTemplate{{ID: "tpl-1"}}, 1, nil).Maybe()
	templates.On("FindGlobal", mock.Anything, "tpl-1").Return(&model.WorkflowTemplate{ID: "tpl-1"}, nil).Maybe()
	s := NewService(grantTemporal{temporal}, store, converter.GetDefaultDataConverter(), tasks.NewInitializedTaskRegistry(), &WorkflowExecutor{}, nil, templates)
	return grantFixture{s: s, store: store, temporal: temporal}
}

// workflowGrantCase is one account_enforced workflow action: run calls its
// service method on grantAccount, which the caller may or may not hold.
type workflowGrantCase struct {
	action string
	run    func(f grantFixture, rc *security.RequestContext) error
	// alsoNeeds is a grant the action needs on the account besides its own key
	// (the caller holds it wherever it holds the key).
	alsoNeeds string
	// refused, when set, replaces the default "403" test for a handler that
	// refuses another way (a 404).
	refused func(err error) bool
	// readsBeforeCheck: the handler reads the store before its access check
	// (the result is not returned), so a refused caller may leave store calls.
	readsBeforeCheck bool
}

// overLimit fails the dashboard filter after the account scope is resolved, so
// an admitted caller stops before the visibility queries.
var overLimit = model.ExecutionDashboardFilter{
	AccountIDs:  []string{grantAccount},
	WorkflowIDs: make([]string, model.MaxExecutionFilterValues+1),
}

var workflowGrantCases = []workflowGrantCase{
	{action: "workflow_list", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.ListWorkflows(rc, []string{grantAccount}, model.ListWorkflowRequest{})
		return err
	}},
	{action: "workflows_count", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.CountWorkflows(rc, model.WorkflowCountRequest{AccountIDs: []string{grantAccount}})
		return err
	}},
	{action: "workflows_list_ai_settings", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.ListAIToolSettings(rc, []string{grantAccount})
		return err
	}},
	{action: "executions_list", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.ListAccountExecutions(rc, model.ListAccountExecutionsRequest{ExecutionDashboardFilter: overLimit})
		return err
	}},
	{action: "executions_aggregate", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.AggregateExecutions(rc, model.AggregateExecutionsRequest{ExecutionDashboardFilter: overLimit})
		return err
	}},
	{action: "workflows_count_executions", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.CountWorkflowExecutions(rc, model.WorkflowExecutionCountRequest{AccountID: grantAccount})
		return err
	}},
	{
		// Resolved from the workflow id: an account the caller cannot read is a 404.
		action: "workflow_get_account",
		run: func(f grantFixture, rc *security.RequestContext) error {
			account, err := f.s.GetWorkflowAccount(rc, grantWF)
			if err == nil && account != grantAccount {
				return fmt.Errorf("resolved %q", account)
			}
			return err
		},
		refused:          func(err error) bool { return errors.Is(err, sql.ErrNoRows) },
		readsBeforeCheck: true,
	},
	{action: "workflow_get", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.GetWorkflow(rc, grantAccount, grantWF)
		return err
	}},
	{action: "workflow_list_callers", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.ListWorkflowCallers(rc, grantAccount, grantWF)
		return err
	}},
	{action: "workflow_list_versions", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.ListWorkflowVersions(rc, grantAccount, grantWF)
		return err
	}},
	{action: "workflow_get_version", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.GetWorkflowVersion(rc, grantAccount, grantWF, 1)
		return err
	}},
	{action: "workflow_list_executions", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.ListWorkflowExecutions(rc, grantAccount, grantWF, model.ListWorkflowExecutionRequest{})
		return err
	}},
	{action: "workflow_list_executions_for_event", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.ListWorkflowExecutionsForEvent(rc, grantAccount, "ev-1")
		return err
	}},
	{action: "workflow_get_execution", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.GetDetailedWorkflowExecution(rc, grantAccount, grantWF, grantRun)
		return err
	}},
	{action: "workflow_list_mcp_tools", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.ListMCPTools(rc, grantAccount, nil)
		return err
	}},
	{action: "workflow_check_trigger_match", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.CheckTriggerMatch(rc, grantAccount, model.CheckTriggerMatchRequest{TriggerType: model.WorkflowTriggerManual})
		return err
	}},
	{action: "workflow_check", run: func(f grantFixture, rc *security.RequestContext) error {
		return f.s.ValidateWorkflow(rc, grantAccount, model.Workflow{})
	}},
	{action: "workflow_validate", run: func(f grantFixture, rc *security.RequestContext) error {
		return f.s.ValidateWorkflow(rc, grantAccount, model.Workflow{})
	}},
	{action: "workflow_create", run: func(f grantFixture, rc *security.RequestContext) error {
		_, _, err := f.s.CreateWorkflow(rc, grantAccount, model.Workflow{})
		return err
	}},
	{
		// Find for the audit snapshot runs first; its result is never returned.
		action: "workflow_update",
		run: func(f grantFixture, rc *security.RequestContext) error {
			_, err := f.s.UpdateWorkflow(rc, grantAccount, grantWF, model.Workflow{})
			return err
		},
		readsBeforeCheck: true,
	},
	{action: "workflow_delete", run: func(f grantFixture, rc *security.RequestContext) error {
		return f.s.DeleteWorkflow(rc, grantAccount, grantWF)
	}},
	{action: "workflows_update_ai_settings", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.UpdateAISettings(rc, grantAccount, grantWF, false, false)
		return err
	}},
	{action: "workflows_update_definition", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.RestoreWorkflowVersion(rc, grantAccount, grantWF, 1)
		return err
	}},
	{action: "workflows_create_version", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.PublishWorkflow(rc, grantAccount, grantWF, nil, nil, false, "")
		return err
	}},
	{action: "workflows_update_live_version", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.SetLiveWorkflowVersion(rc, grantAccount, grantWF, 1)
		return err
	}},
	{action: "workflows_update_version_metadata", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.UpdateWorkflowVersionMetadata(rc, grantAccount, grantWF, 1, nil, nil)
		return err
	}},
	{action: "workflows_update_version_status", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.UpdateWorkflowVersionStatus(rc, grantAccount, grantWF, 1, model.WorkflowStatusPaused)
		return err
	}},
	{action: "workflows_delete_version", run: func(f grantFixture, rc *security.RequestContext) error {
		return f.s.DeleteWorkflowVersion(rc, grantAccount, grantWF, 1)
	}},
	{action: "workflow_execute", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.ExecuteWorkflow(rc, grantAccount, grantWF, model.WorkflowTriggerManual, nil)
		return err
	}},
	{action: "workflow_execute", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.TriggerWorkflowFromDraft(rc, grantAccount, grantWF, nil)
		return err
	}},
	{
		// Replays read the original run first, which is workflows:Read.
		action: "workflow_replay_execution",
		run: func(f grantFixture, rc *security.RequestContext) error {
			_, err := f.s.RetriggerWorkflowExecution(rc, grantAccount, grantWF, grantRun, nil)
			return err
		},
		alsoNeeds: "workflows:Read",
	},
	{action: "workflow_dryrun_execute", run: func(f grantFixture, rc *security.RequestContext) error {
		_, _, err := f.s.DryRunWorkflowAsync(rc, grantAccount, model.DryRunWorkflowRequest{
			Definition: model.WorkflowDefinition{Tasks: []model.Task{{ID: "t", Type: "no.such.task"}}},
		})
		return err
	}},
	{action: "workflow_execute_task", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.ExecuteTask(rc, grantAccount, "no.such.task", nil)
		return err
	}},
	{action: "workflow_cancel_execution", run: func(f grantFixture, rc *security.RequestContext) error {
		return f.s.CancelWorkflowExecution(rc, grantAccount, grantWF, grantRun)
	}},
	{action: "workflow_complete_approval", run: func(f grantFixture, rc *security.RequestContext) error {
		return f.s.CompleteApprovalTaskFromUI(rc, grantAccount, grantWF, grantRun, "approve-1", "approved", "")
	}},
	{
		// A chat card's token carries the account; the run's own attributes are
		// then compared with it.
		action: "workflow_complete_approval",
		run: func(f grantFixture, rc *security.RequestContext) error {
			return f.s.CompleteApprovalTaskByToken(rc, "tok:"+grantAccount+":temporal-1:"+grantRun+":approve-1", "approved")
		},
	},
	{action: "workflow_pause", run: func(f grantFixture, rc *security.RequestContext) error {
		return f.s.PauseWorkflow(rc, grantAccount, grantWF)
	}},
	{action: "workflow_resume", run: func(f grantFixture, rc *security.RequestContext) error {
		return f.s.ResumeWorkflow(rc, grantAccount, grantWF)
	}},
}

// workflowAgnosticCases read no account's data (bundled templates, the task
// catalog), so a grant bound to any account reaches them.
var workflowAgnosticCases = []workflowGrantCase{
	{action: "workflow_list_template", run: func(f grantFixture, rc *security.RequestContext) error {
		resp, err := f.s.ListTemplates(rc, model.ListWorkflowTemplateRequest{})
		if err == nil && len(resp.Templates) != 1 {
			return fmt.Errorf("%d templates", len(resp.Templates))
		}
		return err
	}},
	{action: "workflow_get_template", run: func(f grantFixture, rc *security.RequestContext) error {
		_, err := f.s.GetTemplate(rc, "tpl-1")
		return err
	}},
	{action: "workflow_list_taskdefinitions", run: func(f grantFixture, rc *security.RequestContext) error {
		if len(f.s.ListAllTasks(rc).Tasks) == 0 {
			return errors.New("no task definitions")
		}
		return nil
	}},
}

type workflowGrantCaller struct {
	name    string
	context string // KEY is replaced by the action's key, NEEDS by alsoNeeds
	allowed bool
}

func grantWire(extra string) string {
	return `{"TenantId":"t1","UserId":"u1","AccountIds":["` + grantAccount + `","` + grantOther + `"],` + extra + `}`
}

var workflowGrantCallers = []workflowGrantCaller{
	{"tenant-wide grant for the action's key", grantWire(`"Roles":[],"CustomPermissions":{"KEY":true,"NEEDS":true}`), true},
	{"grant for the action's key bound to the account", grantWire(`"Roles":[],"ScopedCustomPermissions":{"` + grantAccount + `":{"KEY":true,"NEEDS":true}}`), true},
	{"grant bound to another account", grantWire(`"Roles":[],"ScopedCustomPermissions":{"` + grantOther + `":{"KEY":true,"NEEDS":true}}`), false},
	{"another module's grant", grantWire(`"Roles":[],"CustomPermissions":{"autooptimize:Write":true,"autooptimize:Execute":true}`), false},
	{"no grant", grantWire(`"Roles":[]`), false},
	{"built-in account admin of the account", grantWire(`"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + grantAccount + `"]}`), true},
	{"built-in account admin of another account", grantWire(`"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + grantOther + `"]}`), false},
}

var workflowAgnosticCallers = []workflowGrantCaller{
	{"tenant-wide grant for the action's key", grantWire(`"Roles":[],"CustomPermissions":{"KEY":true}`), true},
	{"grant for the action's key bound to some account", grantWire(`"Roles":[],"ScopedCustomPermissions":{"` + grantOther + `":{"KEY":true}}`), true},
	{"built-in account admin", grantWire(`"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + grantOther + `"]}`), true},
}

func isForbidden(err error) bool {
	var ce common.Error
	return errors.As(err, &ce) && ce.Code == 403
}

func runWorkflowGrantCases(t *testing.T, cases []workflowGrantCase, callers []workflowGrantCaller) {
	for i, tc := range cases {
		key := security.ActionKey(tc.action, "")
		require.True(t, strings.HasPrefix(key, workflowsModule+":"), "grant key of %s is %q", tc.action, key)
		needs := tc.alsoNeeds
		if needs == "" {
			needs = key
		}
		for _, caller := range callers {
			t.Run(fmt.Sprintf("%s#%d/%s", tc.action, i, caller.name), func(t *testing.T) {
				f := newGrantFixture()
				wire := strings.NewReplacer("KEY", key, "NEEDS", needs).Replace(caller.context)

				err := tc.run(f, grantContext(t, wire, key))

				refused := isForbidden(err)
				if tc.refused != nil {
					refused = tc.refused(err)
				}
				require.Equal(t, !caller.allowed, refused, "err: %v", err)
				if refused {
					assert.Empty(t, f.temporal.Calls, "refused before Temporal is called")
					if !tc.readsBeforeCheck {
						assert.Empty(t, f.store.Calls, "refused before the store is called")
					}
				}
			})
		}
	}
}

// Each account_enforced workflow action admits a grant for its key tenant-wide
// or bound to the account it names, refuses the same grant bound to another
// account (and no grant, or another module's), and keeps the built-in roles.
func TestWorkflowActionsRefuseAGrantBoundToAnotherAccount(t *testing.T) {
	runWorkflowGrantCases(t, workflowGrantCases, workflowGrantCallers)
}

// With no account filter, the listings (workflow_list, workflows_count,
// executions_list, executions_aggregate, workflows_list_ai_settings) read the
// accounts a bound grant names, never the tenant.
func TestBoundGrantListingsDefaultToTheBoundAccounts(t *testing.T) {
	rc := grantContext(t, grantWire(`"Roles":[],"ScopedCustomPermissions":{"`+grantAccount+`":{"workflows:Read":true}}`), "workflows:Read")

	scope, err := ResolveAccountScope(rc, nil)
	require.NoError(t, err)
	assert.Equal(t, AccountScope{AccountIDs: []string{grantAccount}}, scope)

	f := newGrantFixture()
	_, err = f.s.ListWorkflows(rc, nil, model.ListWorkflowRequest{})
	assert.ErrorIs(t, err, errPastCheck)
	f.store.AssertCalled(t, "List", mock.Anything, "t1", []string{grantAccount}, mock.Anything)
}

// A replay needs workflows:Read on the account besides Execute: it reads the
// run it replays. The same holds tenant-wide, so a bound grant is no different.
func TestReplayNeedsReadBesidesExecute(t *testing.T) {
	for name, wire := range map[string]string{
		"tenant-wide":          grantWire(`"Roles":[],"CustomPermissions":{"workflows:Execute":true}`),
		"bound to the account": grantWire(`"Roles":[],"ScopedCustomPermissions":{"` + grantAccount + `":{"workflows:Execute":true}}`),
	} {
		t.Run(name, func(t *testing.T) {
			f := newGrantFixture()
			_, err := f.s.RetriggerWorkflowExecution(grantContext(t, wire, "workflows:Execute"), grantAccount, grantWF, grantRun, nil)
			assert.ErrorContains(t, err, "account not accessible")
		})
	}
}

// The account_agnostic workflow actions admit a grant for their key bound to
// any account.
func TestWorkflowAgnosticActionsAdmitAGrantBoundToAnyAccount(t *testing.T) {
	runWorkflowGrantCases(t, workflowAgnosticCases, workflowAgnosticCallers)
}

// workflowActionPrefixes are the runbook-server actions whose handlers live in
// this package; the bees_ and autooptimize_ actions are pinned by their own
// packages (internal/ee/bee, api).
var workflowActionPrefixes = []string{"workflow_", "workflows_", "executions_"}

func isWorkflowAction(action string) bool {
	for _, p := range workflowActionPrefixes {
		if strings.HasPrefix(action, p) {
			return true
		}
	}
	return false
}

// The gateway admits a grant bound to an account for a custom-handler action
// only when actions.yaml flags it `account_enforced` (the handler checks every
// account it touches) or `account_agnostic` (it touches none) —
// app/src/lib/rpcGateway.ts. Every flagged workflow action must be a case of
// the matching table above, and every case must be flagged: a case for an
// unflagged action proves a refusal the gateway never lets the handler make.
// The lists are exported by app/src/lib/__tests__/actionKeysExport.test.ts.
func TestWorkflowFlaggedActionsHaveABoundGrantCase(t *testing.T) {
	for _, ledger := range []struct {
		file  string
		cases []workflowGrantCase
	}{
		{"../../services/security/account_enforced_actions.json", workflowGrantCases},
		{"../../services/security/account_agnostic_actions.json", workflowAgnosticCases},
	} {
		raw, err := os.ReadFile(ledger.file)
		require.NoError(t, err)
		var flagged map[string]string
		require.NoError(t, json.Unmarshal(raw, &flagged))
		covered := map[string]bool{}
		for _, tc := range ledger.cases {
			covered[tc.action] = true
		}
		for action, service := range flagged {
			if service == "runbook-server" && isWorkflowAction(action) {
				assert.True(t, covered[action], "%s is flagged in %s but has no case", action, ledger.file)
			}
		}
		for action := range covered {
			assert.Equal(t, "runbook-server", flagged[action], "%s has a case but is not flagged in %s", action, ledger.file)
		}
	}
}
