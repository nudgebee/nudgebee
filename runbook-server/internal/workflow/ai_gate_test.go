package workflow

import (
	"errors"
	"testing"

	"nudgebee/runbook/common"
	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// stubDryRunFlag sets the tenant's AI_WORKFLOW_DRY_RUN; every other feature is on.
func stubDryRunFlag(t *testing.T, on bool) {
	t.Helper()
	original := featureEnabledForAccount
	featureEnabledForAccount = func(feature, _, _ string) (bool, error) {
		return feature != common.FeatureAIWorkflowDryRun || on, nil
	}
	t.Cleanup(func() { featureEnabledForAccount = original })
}

// stubFeatureFlag swaps the gate's feature-flag lookup for the duration of a
// test and restores it afterwards.
func stubFeatureFlag(t *testing.T, enabled bool, err error) {
	t.Helper()
	original := featureEnabledForAccount
	featureEnabledForAccount = func(_, _, _ string) (bool, error) { return enabled, err }
	t.Cleanup(func() { featureEnabledForAccount = original })
}

func aiRequestContext(aiTriggered bool) *security.RequestContext {
	ctx := security.NewRequestContextForTenantAccountAdmin("test-tenant", "test-user", []string{"test-account"})
	ctx.SetAITriggered(aiTriggered)
	return ctx
}

// invocableWorkflow is a workflow that passes every gate condition, so each
// subtest can knock out exactly one.
func invocableWorkflow() *model.Workflow {
	return &model.Workflow{
		ID:          "wf-1",
		Name:        "restart-payment-consumers",
		Status:      model.WorkflowStatusActive,
		AIInvocable: true,
		Definition: model.WorkflowDefinition{
			LLMDescription: "Restarts the payment consumers.",
			Triggers:       []model.Trigger{{Type: model.WorkflowTriggerManual}},
			Tasks:          []model.Task{{ID: "restart", Type: "run_script"}},
		},
	}
}

func TestAssertAIInvocationAllowed(t *testing.T) {
	s := &Service{}

	t.Run("allows a fully opted-in active workflow", func(t *testing.T) {
		stubFeatureFlag(t, true, nil)
		assert.NoError(t, s.assertAIInvocationAllowed(aiRequestContext(true), "test-account", invocableWorkflow()))
	})

	t.Run("denies when the feature flag is off", func(t *testing.T) {
		stubFeatureFlag(t, false, nil)
		err := s.assertAIInvocationAllowed(aiRequestContext(true), "test-account", invocableWorkflow())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not available to the AI assistant")
	})

	t.Run("denies when the flag lookup fails", func(t *testing.T) {
		// Fail closed: an unreachable metastore must not open the gate.
		stubFeatureFlag(t, true, errors.New("metastore unreachable"))
		assert.Error(t, s.assertAIInvocationAllowed(aiRequestContext(true), "test-account", invocableWorkflow()))
	})

	t.Run("denies a workflow that is not opted in", func(t *testing.T) {
		stubFeatureFlag(t, true, nil)
		wf := invocableWorkflow()
		wf.AIInvocable = false
		assert.Error(t, s.assertAIInvocationAllowed(aiRequestContext(true), "test-account", wf))
	})

	t.Run("denies a paused workflow even though humans may run it manually", func(t *testing.T) {
		stubFeatureFlag(t, true, nil)
		wf := invocableWorkflow()
		wf.Status = model.WorkflowStatusPaused
		assert.Error(t, s.assertAIInvocationAllowed(aiRequestContext(true), "test-account", wf))
	})

	t.Run("denies an inactive workflow", func(t *testing.T) {
		stubFeatureFlag(t, true, nil)
		wf := invocableWorkflow()
		wf.Status = model.WorkflowStatusInactive
		assert.Error(t, s.assertAIInvocationAllowed(aiRequestContext(true), "test-account", wf))
	})

	t.Run("denies when the live definition has no manual trigger", func(t *testing.T) {
		// The workflow row is opted in, but the version that would actually run
		// lost its manual trigger on a later publish.
		stubFeatureFlag(t, true, nil)
		wf := invocableWorkflow()
		wf.Definition.Triggers = []model.Trigger{{Type: model.WorkflowTriggerSchedule}}
		assert.Error(t, s.assertAIInvocationAllowed(aiRequestContext(true), "test-account", wf))
	})

	t.Run("denial carries a coarse reason a human can act on", func(t *testing.T) {
		// Originally every denial returned one opaque message. End-to-end testing
		// showed the cost landing on a human: told only "not available", the
		// assistant confidently advised enabling a toggle that was already on,
		// for an automation whose real problem was that it was PAUSED. These
		// codes distinguish nothing an AI caller could not learn from
		// workflow_list, and they save the user a dead end.
		stubFeatureFlag(t, true, nil)
		notOptedIn := invocableWorkflow()
		notOptedIn.AIInvocable = false
		paused := invocableWorkflow()
		paused.Status = model.WorkflowStatusPaused

		errNotOptedIn := s.assertAIInvocationAllowed(aiRequestContext(true), "test-account", notOptedIn)
		errPaused := s.assertAIInvocationAllowed(aiRequestContext(true), "test-account", paused)
		require.Error(t, errNotOptedIn)
		require.Error(t, errPaused)
		assert.Contains(t, errNotOptedIn.Error(), "not_opted_in")
		assert.Contains(t, errPaused.Error(), "not_active")

		// Still no free text: the specific status, name or definition never
		// reaches the caller.
		assert.NotContains(t, errPaused.Error(), string(model.WorkflowStatusPaused))
		assert.NotContains(t, errPaused.Error(), paused.Name)
	})

	t.Run("denies an AI run with no identified user", func(t *testing.T) {
		// A missing user id makes runbook-server grant tenant-account-admin, so an
		// unidentified run would carry more authority than whoever asked for it.
		// llm-server refuses these too, but a client-side check is exactly what a
		// future caller can silently miss.
		stubFeatureFlag(t, true, nil)
		ctx := security.NewRequestContextForTenantAccountAdmin("test-tenant", security.GetSystemUserId(), []string{"test-account"})
		ctx.SetAITriggered(true)

		err := s.assertAIInvocationAllowed(ctx, "test-account", invocableWorkflow())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no_user")
	})
}

func TestTriggerWorkflowFromDraftRejectsAI(t *testing.T) {
	// The draft path deliberately skips the live-version pointer, so allowing an
	// AI caller here would sidestep every published-definition check in the gate.
	// The refusal must come before the store is touched — hence the nil store.
	s := &Service{}

	_, err := s.TriggerWorkflowFromDraft(aiRequestContext(true), "test-account", "wf-1", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot run draft workflows")
}

// dryRunGateService is a Service whose store holds wf as the saved workflow
// "wf-1" and live as its live version. Its temporal client has no
// expectations, so starting any run fails the test.
func dryRunGateService(t *testing.T, wf *model.Workflow, live model.WorkflowDefinition) (*Service, *MockWorkflowStore) {
	t.Helper()
	store := new(MockWorkflowStore)
	store.On("Find", mock.Anything, "test-tenant", "test-account", "wf-1").Return(wf, nil).Maybe()
	store.On("GetLiveWorkflowVersion", mock.Anything, "wf-1").
		Return(&model.WorkflowVersion{ID: "v-1", WorkflowID: "wf-1", Definition: live}, nil).Maybe()
	return &Service{store: store, temporalClient: &MockTemporalClient{}}, store
}

func TestAssertAIDryRunAllowed(t *testing.T) {
	t.Run("allows an AI dry run of an opted-in workflow", func(t *testing.T) {
		stubFeatureFlag(t, true, nil)
		wf := invocableWorkflow()
		s, _ := dryRunGateService(t, wf, wf.Definition)
		assert.NoError(t, s.assertAIDryRunAllowed(aiRequestContext(true), "test-account", "wf-1"))
	})

	t.Run("denies an AI dry run of a workflow that is not opted in", func(t *testing.T) {
		stubFeatureFlag(t, true, nil)
		wf := invocableWorkflow()
		wf.AIInvocable = false
		s, _ := dryRunGateService(t, wf, wf.Definition)
		err := s.assertAIDryRunAllowed(aiRequestContext(true), "test-account", "wf-1")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not_opted_in")
	})

	t.Run("checks the live version, not the draft", func(t *testing.T) {
		stubFeatureFlag(t, true, nil)
		wf := invocableWorkflow()
		live := wf.Definition
		live.Triggers = []model.Trigger{{Type: model.WorkflowTriggerSchedule}}
		s, _ := dryRunGateService(t, wf, live)
		err := s.assertAIDryRunAllowed(aiRequestContext(true), "test-account", "wf-1")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no_manual_trigger")
	})

	t.Run("denies an AI dry run of a bound automation", func(t *testing.T) {
		// Only its agent starts it, through a run gate a dry run never reaches.
		stubFeatureFlag(t, true, nil)
		wf := invocableWorkflow()
		wf.Binding = &model.WorkflowBinding{Bee: "k8s-upgrade", Role: model.BindingRoleAutomation}
		s, _ := dryRunGateService(t, wf, wf.Definition)
		assert.Error(t, s.assertAIDryRunAllowed(aiRequestContext(true), "test-account", "wf-1"))
	})

	t.Run("does not gate a person's dry run", func(t *testing.T) {
		stubFeatureFlag(t, false, nil)
		wf := invocableWorkflow()
		wf.AIInvocable = false
		s, store := dryRunGateService(t, wf, wf.Definition)
		assert.NoError(t, s.assertAIDryRunAllowed(aiRequestContext(false), "test-account", "wf-1"))
		store.AssertNotCalled(t, "Find", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("an AI dry run of a composed definition needs only the dry-run flag", func(t *testing.T) {
		stubDryRunFlag(t, true)
		s, store := dryRunGateService(t, invocableWorkflow(), invocableWorkflow().Definition)
		assert.NoError(t, s.assertAIDryRunAllowed(aiRequestContext(true), "test-account", ""))
		store.AssertNotCalled(t, "Find", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	// #42752: with the tenant's AI_WORKFLOW_DRY_RUN off, no AI dry run passes,
	// whether it names a workflow or carries a composed definition.
	t.Run("denies every AI dry run when the tenant's dry-run flag is off", func(t *testing.T) {
		for name, flag := range map[string]func(*testing.T){
			"off":          func(t *testing.T) { stubDryRunFlag(t, false) },
			"lookup fails": func(t *testing.T) { stubFeatureFlag(t, false, errors.New("db down")) },
		} {
			t.Run(name, func(t *testing.T) {
				flag(t)
				s, store := dryRunGateService(t, invocableWorkflow(), invocableWorkflow().Definition)
				for _, id := range []string{"wf-1", ""} {
					err := s.assertAIDryRunAllowed(aiRequestContext(true), "test-account", id)
					require.Error(t, err)
					assert.Contains(t, err.Error(), "(dry_run_off)")
				}
				store.AssertNotCalled(t, "Find", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			})
		}
	})

	t.Run("refused dry runs start nothing", func(t *testing.T) {
		stubFeatureFlag(t, true, nil)
		wf := invocableWorkflow()
		wf.AIInvocable = false
		s, _ := dryRunGateService(t, wf, wf.Definition)
		req := model.DryRunWorkflowRequest{Definition: wf.Definition, WorkflowID: "wf-1"}

		_, err := s.DryRunWorkflow(aiRequestContext(true), "test-account", req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not_opted_in")

		_, _, err = s.DryRunWorkflowAsync(aiRequestContext(true), "test-account", req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not_opted_in")
	})
}
