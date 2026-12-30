package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"context"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"strings"

	"nudgebee/runbook/common"
	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/workflow"
	"nudgebee/runbook/services/config"
	"nudgebee/runbook/services/optimizer"
	"nudgebee/runbook/services/security"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/testsuite"
)

// MockWorkflowService is a mock of workflow.Service
type MockWorkflowService struct {
	mock.Mock
}

func (m *MockWorkflowService) CreateWorkflow(ctx *security.RequestContext, accountId string, wf model.Workflow) (string, string, error) {
	args := m.Called(ctx, accountId, wf)
	return args.String(0), args.String(1), args.Error(2)
}

func (m *MockWorkflowService) SearchAIInvocableWorkflows(ctx *security.RequestContext, accountId, query string, limit int) (model.AIWorkflowSearchResponse, error) {
	args := m.Called(ctx, accountId, query, limit)
	return args.Get(0).(model.AIWorkflowSearchResponse), args.Error(1)
}

func (m *MockWorkflowService) SearchAIInvocableWorkflowsInOtherAccounts(ctx *security.RequestContext, excludeAccountId, query string, limit int) (model.AIWorkflowSearchResponse, error) {
	args := m.Called(ctx, excludeAccountId, query, limit)
	return args.Get(0).(model.AIWorkflowSearchResponse), args.Error(1)
}

func (m *MockWorkflowService) ListAIToolSettings(ctx *security.RequestContext, accountIds []string) (model.ListAIToolSettingsResponse, error) {
	args := m.Called(ctx, accountIds)
	return args.Get(0).(model.ListAIToolSettingsResponse), args.Error(1)
}

func (m *MockWorkflowService) UpdateAISettings(ctx *security.RequestContext, accountId, id string, aiInvocable, aiAutoApprove bool) (model.AIToolSetting, error) {
	args := m.Called(ctx, accountId, id, aiInvocable, aiAutoApprove)
	return args.Get(0).(model.AIToolSetting), args.Error(1)
}

func (m *MockWorkflowService) CheckApprovalSkip(ctx *security.RequestContext, accountId, id, taskId string) (model.ApprovalSkipCheck, error) {
	args := m.Called(ctx, accountId, id, taskId)
	return args.Get(0).(model.ApprovalSkipCheck), args.Error(1)
}

func (m *MockWorkflowService) UpdateApprovalSkip(ctx *security.RequestContext, accountId, id, taskId string, enabled bool, undo string) (*model.ApprovalSkip, error) {
	args := m.Called(ctx, accountId, id, taskId, enabled, undo)
	res, _ := args.Get(0).(*model.ApprovalSkip)
	return res, args.Error(1)
}

func (m *MockWorkflowService) ListWorkflows(ctx *security.RequestContext, accountIds []string, request model.ListWorkflowRequest) (model.ListWorkflowResponse, error) {
	args := m.Called(ctx, accountIds, request)
	return args.Get(0).(model.ListWorkflowResponse), args.Error(1)
}

func (m *MockWorkflowService) GetWorkflow(ctx *security.RequestContext, accountId, id string) (*model.Workflow, error) {
	args := m.Called(ctx, accountId, id)
	return args.Get(0).(*model.Workflow), args.Error(1)
}

func (m *MockWorkflowService) GetWorkflowAccount(ctx *security.RequestContext, id string) (string, error) {
	args := m.Called(ctx, id)
	return args.String(0), args.Error(1)
}

func (m *MockWorkflowService) GetWorkflowState(ctx *security.RequestContext, accountId, id string) ([]model.WorkflowStateItem, error) {
	args := m.Called(ctx, accountId, id)
	return args.Get(0).([]model.WorkflowStateItem), args.Error(1)
}

func (m *MockWorkflowService) UpdateWorkflow(ctx *security.RequestContext, accountId, id string, wf model.Workflow) (model.Workflow, error) {
	args := m.Called(ctx, accountId, id, wf)
	return args.Get(0).(model.Workflow), args.Error(1)
}

func (m *MockWorkflowService) ExecuteWorkflow(ctx *security.RequestContext, accountId, id string, triggerType model.WorkflowTrigger, inputs map[string]any) (string, error) {
	args := m.Called(ctx, accountId, id, triggerType, inputs)
	return args.String(0), args.Error(1)
}

func (m *MockWorkflowService) TriggerWorkflowFromDraft(ctx *security.RequestContext, accountId, id string, inputs map[string]any) (string, error) {
	args := m.Called(ctx, accountId, id, inputs)
	return args.String(0), args.Error(1)
}

func (m *MockWorkflowService) RetriggerWorkflowExecution(ctx *security.RequestContext, accountId, workflowId, executionId string, inputs map[string]any) (string, error) {
	args := m.Called(ctx, accountId, workflowId, executionId, inputs)
	return args.String(0), args.Error(1)
}

func (m *MockWorkflowService) ListWorkflowExecutions(ctx *security.RequestContext, accountId, workflowId string, request model.ListWorkflowExecutionRequest) (model.ListWorkflowExecutionResponse, error) {
	args := m.Called(ctx, accountId, workflowId, request)
	return args.Get(0).(model.ListWorkflowExecutionResponse), args.Error(1)
}

func (m *MockWorkflowService) ListWorkflowExecutionsForEvent(ctx *security.RequestContext, accountId, eventId string) (model.ListWorkflowExecutionResponse, error) {
	args := m.Called(ctx, accountId, eventId)
	res, _ := args.Get(0).(model.ListWorkflowExecutionResponse)
	return res, args.Error(1)
}

func (m *MockWorkflowService) GetWorkflowExecution(ctx *security.RequestContext, accountId, workflowId, executionId string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
	args := m.Called(ctx, accountId, workflowId, executionId)
	return args.Get(0).(*workflowservice.DescribeWorkflowExecutionResponse), args.Error(1)
}

func (m *MockWorkflowService) GetDetailedWorkflowExecution(ctx *security.RequestContext, accountId, workflowId, executionId string) (*model.WorkflowExecutionDetails, error) {
	args := m.Called(ctx, accountId, workflowId, executionId)
	return args.Get(0).(*model.WorkflowExecutionDetails), args.Error(1)
}

func (m *MockWorkflowService) UpdateWorkflowExecution(ctx *security.RequestContext, accountId, workflowId, executionId string, inputs map[string]any) error {
	args := m.Called(ctx, accountId, workflowId, executionId, inputs)
	return args.Error(0)
}

func (m *MockWorkflowService) UpdateWorkflowStatus(ctx *security.RequestContext, accountId, id string, status model.WorkflowStatus) error {
	args := m.Called(ctx, accountId, id, status)
	return args.Error(0)
}

func (m *MockWorkflowService) DeleteWorkflow(ctx *security.RequestContext, accountId, id string) error {
	args := m.Called(ctx, accountId, id)
	return args.Error(0)
}

func (m *MockWorkflowService) ListWorkflowCallers(ctx *security.RequestContext, accountId, id string) (model.ListWorkflowCallersResponse, error) {
	args := m.Called(ctx, accountId, id)
	if args.Get(0) == nil {
		return model.ListWorkflowCallersResponse{}, args.Error(1)
	}
	return args.Get(0).(model.ListWorkflowCallersResponse), args.Error(1)
}

func (m *MockWorkflowService) CompleteApprovalTask(ctx *security.RequestContext, token, status string, result any) error {
	args := m.Called(ctx, token, status, result)
	return args.Error(0)
}

func (m *MockWorkflowService) CompleteApprovalTaskFromLink(ctx *security.RequestContext, token, status, approverEmail string, result any) error {
	args := m.Called(ctx, token, status, approverEmail, result)
	return args.Error(0)
}

func (m *MockWorkflowService) CompleteApprovalTaskFromUI(ctx *security.RequestContext, accountID, workflowID, executionID, taskID, status, comments string) error {
	args := m.Called(ctx, accountID, workflowID, executionID, taskID, status, comments)
	return args.Error(0)
}

func (m *MockWorkflowService) CompleteApprovalTaskByToken(ctx *security.RequestContext, token, status string) error {
	args := m.Called(ctx, token, status)
	return args.Error(0)
}

func (m *MockWorkflowService) CancelWorkflowExecution(ctx *security.RequestContext, accountId, workflowId, executionId string) error {
	args := m.Called(ctx, accountId, workflowId, executionId)
	return args.Error(0)
}

func (m *MockWorkflowService) PauseWorkflow(ctx *security.RequestContext, accountId, id string) error {
	args := m.Called(ctx, accountId, id)
	return args.Error(0)
}

func (m *MockWorkflowService) ResumeWorkflow(ctx *security.RequestContext, accountId, id string) error {
	args := m.Called(ctx, accountId, id)
	return args.Error(0)
}

func (m *MockWorkflowService) ListAllTasks(ctx *security.RequestContext) model.ListTaskDefinitionResponse {
	args := m.Called()
	return args.Get(0).(model.ListTaskDefinitionResponse)
}

func (m *MockWorkflowService) ExecuteTask(ctx *security.RequestContext, accountId, taskType string, params map[string]any) (any, error) {
	args := m.Called(ctx, accountId, taskType, params)
	return args.Get(0), args.Error(1)
}

func (m *MockWorkflowService) ListMCPTools(ctx *security.RequestContext, accountId string, params map[string]any) (any, error) {
	args := m.Called(ctx, accountId, params)
	return args.Get(0), args.Error(1)
}

func (m *MockWorkflowService) ValidateWorkflow(ctx *security.RequestContext, accountId string, wf model.Workflow) error {
	args := m.Called(ctx, accountId, wf)
	return args.Error(0)
}

func (m *MockWorkflowService) DryRunWorkflow(ctx *security.RequestContext, accountId string, request model.DryRunWorkflowRequest) (model.DryRunWorkflowResponse, error) {
	args := m.Called(ctx, accountId, request)
	return args.Get(0).(model.DryRunWorkflowResponse), args.Error(1)
}

func (m *MockWorkflowService) DryRunWorkflowAsync(ctx *security.RequestContext, accountId string, request model.DryRunWorkflowRequest) (string, string, error) {
	args := m.Called(ctx, accountId, request)
	return args.String(0), args.String(1), args.Error(2)
}

func (m *MockWorkflowService) CheckTriggerMatch(ctx *security.RequestContext, accountId string, request model.CheckTriggerMatchRequest) (model.CheckTriggerMatchResponse, error) {
	args := m.Called(ctx, accountId, request)
	return args.Get(0).(model.CheckTriggerMatchResponse), args.Error(1)
}

func (m *MockWorkflowService) CountWorkflowExecutions(ctx *security.RequestContext, req model.WorkflowExecutionCountRequest) (model.WorkflowExecutionCountResponse, error) {
	args := m.Called(ctx, req)
	return args.Get(0).(model.WorkflowExecutionCountResponse), args.Error(1)
}

func (m *MockWorkflowService) ListAccountExecutions(ctx *security.RequestContext, req model.ListAccountExecutionsRequest) (model.ListAccountExecutionsResponse, error) {
	args := m.Called(ctx, req)
	res, _ := args.Get(0).(model.ListAccountExecutionsResponse)
	return res, args.Error(1)
}

func (m *MockWorkflowService) AggregateExecutions(ctx *security.RequestContext, req model.AggregateExecutionsRequest) (model.AggregateExecutionsResponse, error) {
	args := m.Called(ctx, req)
	res, _ := args.Get(0).(model.AggregateExecutionsResponse)
	return res, args.Error(1)
}

func (m *MockWorkflowService) CountWorkflows(ctx *security.RequestContext, req model.WorkflowCountRequest) (model.WorkflowCountResponse, error) {
	args := m.Called(ctx, req)
	return args.Get(0).(model.WorkflowCountResponse), args.Error(1)
}

func (m *MockWorkflowService) ListTemplates(ctx *security.RequestContext, request model.ListWorkflowTemplateRequest) (model.ListWorkflowTemplateResponse, error) {
	args := m.Called(ctx, request)
	return args.Get(0).(model.ListWorkflowTemplateResponse), args.Error(1)
}

func (m *MockWorkflowService) GetTemplate(ctx *security.RequestContext, id string) (*model.WorkflowTemplate, error) {
	args := m.Called(ctx, id)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*model.WorkflowTemplate), args.Error(1)
}

func (m *MockWorkflowService) FanOutWebhookEvent(ctx *security.RequestContext, integrationName string, payload []byte) (workflow.FanOutResult, error) {
	args := m.Called(ctx, integrationName, payload)
	return args.Get(0).(workflow.FanOutResult), args.Error(1)
}

func (m *MockWorkflowService) ListWorkflowVersions(ctx *security.RequestContext, accountId, id string) ([]model.WorkflowVersion, error) {
	args := m.Called(ctx, accountId, id)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).([]model.WorkflowVersion), args.Error(1)
}

func (m *MockWorkflowService) GetWorkflowVersion(ctx *security.RequestContext, accountId, id string, versionNumber int) (*model.WorkflowVersion, error) {
	args := m.Called(ctx, accountId, id, versionNumber)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*model.WorkflowVersion), args.Error(1)
}

func (m *MockWorkflowService) RestoreWorkflowVersion(ctx *security.RequestContext, accountId, id string, versionNumber int) (model.Workflow, error) {
	args := m.Called(ctx, accountId, id, versionNumber)
	return args.Get(0).(model.Workflow), args.Error(1)
}

func (m *MockWorkflowService) PublishWorkflow(ctx *security.RequestContext, accountId, id string, name, description *string, setLive bool, status model.WorkflowStatus) (*model.WorkflowVersion, error) {
	args := m.Called(ctx, accountId, id, name, description, setLive, status)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*model.WorkflowVersion), args.Error(1)
}

func (m *MockWorkflowService) SetLiveWorkflowVersion(ctx *security.RequestContext, accountId, id string, versionNumber int) (*model.Workflow, error) {
	args := m.Called(ctx, accountId, id, versionNumber)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*model.Workflow), args.Error(1)
}

func (m *MockWorkflowService) UpdateWorkflowVersionMetadata(ctx *security.RequestContext, accountId, id string, versionNumber int, name, description *string) (*model.WorkflowVersion, error) {
	args := m.Called(ctx, accountId, id, versionNumber, name, description)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*model.WorkflowVersion), args.Error(1)
}

func (m *MockWorkflowService) UpdateWorkflowVersionStatus(ctx *security.RequestContext, accountId, id string, versionNumber int, status model.WorkflowStatus) (*model.WorkflowVersion, error) {
	args := m.Called(ctx, accountId, id, versionNumber, status)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*model.WorkflowVersion), args.Error(1)
}

func (m *MockWorkflowService) DeleteWorkflowVersion(ctx *security.RequestContext, accountId, id string, versionNumber int) error {
	args := m.Called(ctx, accountId, id, versionNumber)
	return args.Error(0)
}

// MockConfigService is a mock of config.ConfigService interface
type MockConfigService struct {
	mock.Mock
}

func (m *MockConfigService) SaveConfig(ctx context.Context, cfg model.Config) (string, error) {
	args := m.Called(ctx, cfg)
	return args.String(0), args.Error(1)
}

func (m *MockConfigService) GetConfig(ctx context.Context, tenantID string, accountID *string, key string, decrypt bool) (*model.Config, error) {
	args := m.Called(ctx, tenantID, accountID, key, decrypt)
	return args.Get(0).(*model.Config), args.Error(1)
}

func (m *MockConfigService) ListConfigs(ctx context.Context, tenantID string, accountID *string, labels map[string]string) ([]model.Config, error) {
	args := m.Called(ctx, tenantID, accountID, labels)
	return args.Get(0).([]model.Config), args.Error(1)
}

func (m *MockConfigService) ListConfigsDecrypted(ctx context.Context, tenantID string, accountID *string, labels map[string]string) ([]model.Config, error) {
	args := m.Called(ctx, tenantID, accountID, labels)
	return args.Get(0).([]model.Config), args.Error(1)
}

func (m *MockConfigService) DeleteConfig(ctx context.Context, tenantID string, accountID *string, key string) error {
	args := m.Called(ctx, tenantID, accountID, key)
	return args.Error(0)
}

// Ensure MockConfigService implements config.ConfigService interface
var _ config.ConfigService = (*MockConfigService)(nil)

// MockSecurityContextBuilder is a mock implementation of SecurityContextBuilder.
type MockSecurityContextBuilder struct {
	mock.Mock
}

// BuildContextFromRequestPayload implements SecurityContextBuilder.
func (m *MockSecurityContextBuilder) BuildContextFromRequestPayload(ctx context.Context, c *gin.Context, request map[string]string, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) (*security.RequestContext, error) {
	args := m.Called(ctx, c, request, tracer, meter, logger)
	return args.Get(0).(*security.RequestContext), args.Error(1)
}

// BuildContextFromPayload implements SecurityContextBuilder.
func (m *MockSecurityContextBuilder) BuildContextFromPayload(ctx context.Context, c *gin.Context, h *ActionRequest, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) (*security.RequestContext, error) {
	args := m.Called(ctx, c, h, tracer, meter, logger)
	return args.Get(0).(*security.RequestContext), args.Error(1)
}

type APITestSuite struct {
	suite.Suite
	testsuite.WorkflowTestSuite
	env                    *testsuite.TestWorkflowEnvironment
	server                 *Server
	workflowService        *MockWorkflowService // Use the mock service
	configService          config.ConfigService // Use the interface type
	optimizerService       *optimizer.MockOptimizerService
	securityContextBuilder *MockSecurityContextBuilder
}

func (s *APITestSuite) SetupTest() {
	s.env = s.NewTestWorkflowEnvironment()
	mockWorkflowService := new(MockWorkflowService)
	s.workflowService = mockWorkflowService // Assign the mock service
	mockConfigService := new(MockConfigService)
	s.configService = mockConfigService
	mockOptimizerService := new(optimizer.MockOptimizerService)
	s.optimizerService = mockOptimizerService
	mockSecurityBuilder := new(MockSecurityContextBuilder)
	s.securityContextBuilder = mockSecurityBuilder
	s.server = NewServer(mockWorkflowService, mockConfigService) // Pass the mock services to NewServer
	s.server.SetOptimizerService(s.optimizerService)             // Inject the mock optimizer service
	s.server.securityContextBuilder = s.securityContextBuilder   // Inject the mock security builder
	s.server.SetWorkflowService(s.workflowService)               // Set the workflow service to ensure routes are set up
	gin.SetMode(gin.TestMode)

	// Default mock for security context builder
	dummySecurityContext := security.NewRequestContext(
		context.Background(),
		security.NewSecurityContextForTenantAccountAdmin("test-tenant", "test-user", []string{"test-account"}), // Provide accountIds
		slog.Default(),
		nil, // tracer
		nil, // meter
	)
	s.securityContextBuilder.On("BuildContextFromRequestPayload", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(dummySecurityContext, nil).Maybe()
	s.securityContextBuilder.On("BuildContextFromPayload", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(dummySecurityContext, nil).Maybe()
}

func (s *APITestSuite) AfterTest(suiteName, testName string) {
	s.env.AssertExpectations(s.T())
	s.workflowService.AssertExpectations(s.T()) // Assert expectations on the mock service
	s.configService.(*MockConfigService).AssertExpectations(s.T())
	s.securityContextBuilder.AssertExpectations(s.T())
}

func TestAPISuite(t *testing.T) {
	suite.Run(t, new(APITestSuite))
}

func (s *APITestSuite) TestGetWorkflowHistory() {
	mockService := s.workflowService
	mockService.On("ListWorkflowExecutions", mock.Anything, "test-account", "test", mock.AnythingOfType("model.ListWorkflowExecutionRequest")).Return(model.ListWorkflowExecutionResponse{}, nil)

	req, _ := http.NewRequest(http.MethodGet, "/workflows/test/runs", http.NoBody)
	req.Header.Set(serviceTokenHeader, testServiceToken)
	req.Header.Set("X-Tenant-ID", "test-tenant")
	req.Header.Set("X-Account-ID", "test-account")
	w := httptest.NewRecorder()
	s.server.router.ServeHTTP(w, req)

	s.Equal(http.StatusOK, w.Code)
}

func (s *APITestSuite) TestListTasks() {
	mockService := s.workflowService
	expectedTasks := []model.TaskDefinition{
		{Name: "task1", InputSchema: map[string]any{"param1": "string"}},
		{Name: "task2", InputSchema: map[string]any{"param2": "int"}},
	}
	mockService.On("ListAllTasks", mock.Anything).Return(model.ListTaskDefinitionResponse{Tasks: expectedTasks})

	req, _ := http.NewRequest(http.MethodGet, "/tasks", http.NoBody)
	req.Header.Set(serviceTokenHeader, testServiceToken)
	req.Header.Set("X-Tenant-ID", "test-tenant")
	req.Header.Set("X-Account-ID", "test-account")
	w := httptest.NewRecorder()
	s.server.router.ServeHTTP(w, req)

	s.Equal(http.StatusOK, w.Code)
	// Further assertions to check the response body can be added here
}

func (s *APITestSuite) TestValidateWorkflow() {
	mockService := s.workflowService

	// Test case for a valid workflow
	s.T().Run("Valid Workflow", func(t *testing.T) {
		validWorkflow := model.Workflow{
			Name: "valid-workflow",
			Definition: model.WorkflowDefinition{
				Version:  "v1",
				Triggers: []model.Trigger{{Type: model.WorkflowTriggerManual}},
				Tasks:    []model.Task{{ID: "task-1", Type: "scripting.run_script", Params: map[string]any{"script": "echo 'hello'"}}},
			},
		}
		mockService.On("ValidateWorkflow", mock.Anything, "test-account", validWorkflow).Return(nil).Once()

		body, _ := json.Marshal(model.Workflow{
			Name: "valid-workflow",
			Definition: model.WorkflowDefinition{
				Triggers: []model.Trigger{{Type: model.WorkflowTriggerManual}},
				Tasks:    []model.Task{{ID: "task-1", Type: "scripting.run_script", Params: map[string]any{"script": "echo 'hello'"}}},
			},
		})
		req, _ := http.NewRequest(http.MethodPost, "/workflows/validate", bytes.NewReader(body))
		req.Header.Set(serviceTokenHeader, testServiceToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Account-ID", "test-account")
		w := httptest.NewRecorder()
		s.server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		mockService.AssertExpectations(t)
	})

	// Test case for an invalid workflow
	s.T().Run("Invalid Workflow", func(t *testing.T) {
		invalidWorkflow := model.Workflow{
			Name: "invalid-workflow",
			Definition: model.WorkflowDefinition{
				Version:  "v1",
				Triggers: []model.Trigger{{Type: model.WorkflowTriggerManual}},
				Tasks:    []model.Task{{ID: "task-1", Type: "unknown-task"}},
			},
		}
		mockService.On("ValidateWorkflow", mock.Anything, "test-account", invalidWorkflow).Return(fmt.Errorf("unknown task type")).Once()

		body, _ := json.Marshal(model.Workflow{
			Name: "invalid-workflow",
			Definition: model.WorkflowDefinition{
				Triggers: []model.Trigger{{Type: model.WorkflowTriggerManual}},
				Tasks:    []model.Task{{ID: "task-1", Type: "unknown-task"}},
			},
		})
		req, _ := http.NewRequest(http.MethodPost, "/workflows/validate", bytes.NewReader(body))
		req.Header.Set(serviceTokenHeader, testServiceToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Account-ID", "test-account")
		w := httptest.NewRecorder()
		s.server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		mockService.AssertExpectations(t)
	})

	// The AI automation builder calls this endpoint between building and saving and
	// feeds the response back to the model, so the body has to name the offending
	// parameter rather than echo the raw go-playground tag (#35384).
	s.T().Run("Trigger param error is human-readable", func(t *testing.T) {
		invalidWorkflow := model.Workflow{
			Name: "flat-webhook-workflow",
			Definition: model.WorkflowDefinition{
				Version:  "v1",
				Triggers: []model.Trigger{{Type: model.WorkflowTriggerWebhook}}, // no params
				Tasks:    []model.Task{{ID: "task-1", Type: "scripting.run_script", Params: map[string]any{"script": "echo 'hello'"}}},
			},
		}
		// Return the real validator error the service would produce, so this asserts the
		// handler's formatting rather than a hand-written string.
		realErr := model.ValidateWorkflow(invalidWorkflow)
		assert.Error(t, realErr, "a webhook trigger without params must fail validation")
		mockService.On("ValidateWorkflow", mock.Anything, "test-account", invalidWorkflow).Return(realErr).Once()

		body, _ := json.Marshal(invalidWorkflow)
		req, _ := http.NewRequest(http.MethodPost, "/workflows/validate", bytes.NewReader(body))
		req.Header.Set(serviceTokenHeader, testServiceToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Account-ID", "test-account")
		w := httptest.NewRecorder()
		s.server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "webhook trigger requires params.integration_name")
		assert.NotContains(t, w.Body.String(), "integration_name_missing", "raw validator tag must not leak to the caller")
		mockService.AssertExpectations(t)
	})
}

func (s *APITestSuite) TestCreateWorkflow() {
	mockService := s.workflowService

	s.T().Run("Successful Creation", func(t *testing.T) {
		workflow := model.Workflow{
			Name: "test-workflow",
			Definition: model.WorkflowDefinition{
				Triggers: []model.Trigger{{Type: model.WorkflowTriggerManual}},
				Tasks:    []model.Task{{ID: "task-1", Type: "scripting.run_script", Params: map[string]any{"script": "echo 'hello'"}}},
			},
		}
		mockService.On("CreateWorkflow", mock.Anything, "test-account", mock.AnythingOfType("model.Workflow")).Return("new-workflow-id", "new-webhook-token", nil).Once()

		body, _ := json.Marshal(workflow)
		req, _ := http.NewRequest(http.MethodPost, "/workflows", bytes.NewReader(body))
		req.Header.Set(serviceTokenHeader, testServiceToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tenant-ID", "test-tenant")
		req.Header.Set("X-Account-ID", "test-account")
		req.Header.Set("X-User-ID", "test-user")
		w := httptest.NewRecorder()
		s.server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusCreated, w.Code)
		// Add assertions for the token
		var response map[string]any
		err := json.Unmarshal(w.Body.Bytes(), &response)
		assert.NoError(t, err)
		assert.Equal(t, "new-workflow-id", response["id"])
		assert.Equal(t, "new-webhook-token", response["token"])

		mockService.AssertExpectations(t)
	})

	// A common.Error wrapped by fmt.Errorf("...: %w", err) — as CreateWorkflow does for
	// schedule-trigger input validation — must still surface its real 400 code and message,
	// not collapse into a generic 500 "failed to create workflow". Regression guard for #34098.
	s.T().Run("Wrapped common.Error surfaces real status and message", func(t *testing.T) {
		workflow := model.Workflow{
			Name: "test-workflow",
			Definition: model.WorkflowDefinition{
				Triggers: []model.Trigger{{Type: model.WorkflowTriggerManual}},
				Tasks:    []model.Task{{ID: "task-1", Type: "scripting.run_script", Params: map[string]any{"script": "echo 'hello'"}}},
			},
		}
		wrapped := fmt.Errorf("invalid inputs for schedule trigger index 0: %w",
			common.ErrorBadRequest("required input 'recipients' is missing"))
		mockService.On("CreateWorkflow", mock.Anything, "test-account", mock.AnythingOfType("model.Workflow")).Return("", "", wrapped).Once()

		body, _ := json.Marshal(workflow)
		req, _ := http.NewRequest(http.MethodPost, "/workflows", bytes.NewReader(body))
		req.Header.Set(serviceTokenHeader, testServiceToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tenant-ID", "test-tenant")
		req.Header.Set("X-Account-ID", "test-account")
		req.Header.Set("X-User-ID", "test-user")
		w := httptest.NewRecorder()
		s.server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var response map[string]any
		err := json.Unmarshal(w.Body.Bytes(), &response)
		assert.NoError(t, err)
		assert.Contains(t, response["error"], "required input 'recipients' is missing")

		mockService.AssertExpectations(t)
	})
}

func (s *APITestSuite) TestUpdateWorkflow() {
	mockService := s.workflowService

	s.T().Run("Successful Update", func(t *testing.T) {
		workflow := model.Workflow{
			Name: "test-workflow",
			Definition: model.WorkflowDefinition{
				Version:  "v1",
				Triggers: []model.Trigger{{Type: model.WorkflowTriggerManual}},
				Tasks:    []model.Task{{ID: "task-1", Type: "scripting.run_script", Params: map[string]any{"script": "echo 'hello world'"}}},
			},
		}
		mockService.On("UpdateWorkflow", mock.Anything, "test-account", "existing-workflow-id", workflow).Return(workflow, nil).Once()

		body, _ := json.Marshal(workflow)
		req, _ := http.NewRequest(http.MethodPut, "/workflows/existing-workflow-id", bytes.NewReader(body))
		req.Header.Set(serviceTokenHeader, testServiceToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tenant-ID", "test-tenant")
		req.Header.Set("X-Account-ID", "test-account")
		req.Header.Set("X-User-ID", "test-user")
		w := httptest.NewRecorder()
		s.server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		mockService.AssertExpectations(t)
	})
}

func (s *APITestSuite) TestTriggerWorkflow() {
	mockService := s.workflowService

	s.T().Run("Successful Trigger", func(t *testing.T) {
		inputs := map[string]any{"param1": "value1"}
		mockService.On("ExecuteWorkflow", mock.Anything, "test-account", "existing-workflow-id", model.WorkflowTriggerManual, inputs).Return("new-run-id", nil).Once()

		body, _ := json.Marshal(inputs)
		req, _ := http.NewRequest(http.MethodPost, "/workflows/existing-workflow-id/trigger", bytes.NewReader(body))
		req.Header.Set(serviceTokenHeader, testServiceToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tenant-ID", "test-tenant")
		req.Header.Set("X-Account-ID", "test-account")
		req.Header.Set("X-User-ID", "test-user")
		w := httptest.NewRecorder()
		s.server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		mockService.AssertExpectations(t)
	})

	s.T().Run("A refusal with a reason returns it as code", func(t *testing.T) {
		refusal := common.ErrorUnauthorized("restart_workload is off in this environment")
		refusal.Reason = "mode_off"
		mockService.On("ExecuteWorkflow", mock.Anything, "test-account", "bee-automation-id", model.WorkflowTriggerManual, map[string]any{}).
			Return("", refusal).Once()

		req, _ := http.NewRequest(http.MethodPost, "/workflows/bee-automation-id/trigger", bytes.NewReader([]byte(`{}`)))
		req.Header.Set(serviceTokenHeader, testServiceToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tenant-ID", "test-tenant")
		req.Header.Set("X-Account-ID", "test-account")
		req.Header.Set("X-User-ID", "test-user")
		w := httptest.NewRecorder()
		s.server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusForbidden, w.Code)
		var body map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, "mode_off", body["code"])
		assert.Equal(t, "restart_workload is off in this environment", body["error"])
	})
}

func (s *APITestSuite) TestGetWorkflowExecution() {
	mockService := s.workflowService

	s.T().Run("common.Error maps to its Code", func(t *testing.T) {
		mockService.On("GetDetailedWorkflowExecution", mock.Anything, "test-account", "wf-id", "run-id").
			Return((*model.WorkflowExecutionDetails)(nil), common.ErrorNotFound("workflow execution not found")).Once()

		req, _ := http.NewRequest(http.MethodGet, "/workflows/wf-id/executions/run-id", http.NoBody)
		req.Header.Set(serviceTokenHeader, testServiceToken)
		req.Header.Set("X-Tenant-ID", "test-tenant")
		req.Header.Set("X-Account-ID", "test-account")
		w := httptest.NewRecorder()
		s.server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusNotFound, w.Code)
		mockService.AssertExpectations(t)
	})

	s.T().Run("unknown error falls through to 500", func(t *testing.T) {
		mockService.On("GetDetailedWorkflowExecution", mock.Anything, "test-account", "wf-2", "run-2").
			Return((*model.WorkflowExecutionDetails)(nil), fmt.Errorf("temporal unreachable")).Once()

		req, _ := http.NewRequest(http.MethodGet, "/workflows/wf-2/executions/run-2", http.NoBody)
		req.Header.Set(serviceTokenHeader, testServiceToken)
		req.Header.Set("X-Tenant-ID", "test-tenant")
		req.Header.Set("X-Account-ID", "test-account")
		w := httptest.NewRecorder()
		s.server.router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusInternalServerError, w.Code)
		mockService.AssertExpectations(t)
	})
}

func (s *APITestSuite) TestExecuteTask() {
	mockService := s.workflowService
	taskType := "test-task"
	params := map[string]any{"input": "value"}
	expectedResult := map[string]any{"output": "result"}
	mockService.On("ExecuteTask", mock.Anything, "test-account", taskType, params).Return(expectedResult, nil)

	reqBody := `{"input": "value"}`
	req, _ := http.NewRequest(http.MethodPost, "/tasks/"+taskType+"/execute", strings.NewReader(reqBody))
	req.Header.Set(serviceTokenHeader, testServiceToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Account-ID", "test-account")
	w := httptest.NewRecorder()
	s.server.router.ServeHTTP(w, req)

	s.Equal(http.StatusOK, w.Code)
	// Further assertions to check the response body can be added here
}

// TestWebhookFanOutSucceedsWithoutAccountID is the regression test for the
// auth-path fix: /webhook/by-integration/:integrationName is tenant-scoped
// and must accept a request that only carries an x-tenant-id header (no
// account_id query param, no X-Account-ID header). Before the fix, the
// handler reused getRequestDetails and 401'd with "unable to get account_id".
func (s *APITestSuite) TestWebhookFanOutSucceedsWithoutAccountID() {
	mockService := s.workflowService
	mockService.On("FanOutWebhookEvent", mock.Anything, "my-integration", mock.AnythingOfType("[]uint8")).
		Return(workflow.FanOutResult{Fired: 1, Subscribers: []workflow.FanOutSubscriberResult{}}, nil).Once()

	req, _ := http.NewRequest(http.MethodPost, "/webhook/by-integration/my-integration", strings.NewReader(`{"event":"ping"}`))
	req.Header.Set(serviceTokenHeader, testServiceToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-ID", "test-tenant")
	// Deliberately no X-Account-ID — fan-out is tenant-scoped.
	w := httptest.NewRecorder()
	s.server.router.ServeHTTP(w, req)

	s.Equal(http.StatusOK, w.Code)
}

// TestWebhookFanOutNameWithSlash: api-server path-escapes the name, but Gin routes on the
// decoded path, so "a/b" used to miss the route (404) and no run started (#42404).
func (s *APITestSuite) TestWebhookFanOutNameWithSlash() {
	for _, name := range []string{"QA-189-1106 a/b", "a//b/", "plain"} {
		s.workflowService.On("FanOutWebhookEvent", mock.Anything, name, mock.AnythingOfType("[]uint8")).
			Return(workflow.FanOutResult{Fired: 1, Subscribers: []workflow.FanOutSubscriberResult{}}, nil).Once()

		req, _ := http.NewRequest(http.MethodPost, "/webhook/by-integration/"+url.PathEscape(name), strings.NewReader(`{}`))
		req.Header.Set(serviceTokenHeader, testServiceToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tenant-ID", "test-tenant")
		w := httptest.NewRecorder()
		s.server.router.ServeHTTP(w, req)

		s.Equal(http.StatusOK, w.Code, name)
		s.Contains(w.Body.String(), `"fired":1`, name)
	}
}

// TestWebhookFanOutRejectsMissingTenant verifies the new tenant-only auth
// helper still rejects requests that can't produce a tenant. We simulate
// "no tenant" by overriding the security context builder to return a context
// with an empty tenant id.
func (s *APITestSuite) TestWebhookFanOutRejectsMissingTenant() {
	// Reset builder expectations and return a context with no tenant id.
	s.securityContextBuilder.ExpectedCalls = nil
	noTenantCtx := security.NewRequestContext(
		context.Background(),
		security.NewSecurityContextForTenantAccountAdmin("", "test-user", []string{"test-account"}),
		slog.Default(),
		nil,
		nil,
	)
	s.securityContextBuilder.On("BuildContextFromRequestPayload", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(noTenantCtx, nil).Once()

	req, _ := http.NewRequest(http.MethodPost, "/webhook/by-integration/my-integration", strings.NewReader(`{}`))
	req.Header.Set(serviceTokenHeader, testServiceToken)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.server.router.ServeHTTP(w, req)

	s.Equal(http.StatusUnauthorized, w.Code)
	s.Contains(w.Body.String(), "unable to identify tenant")
}

// postGenericWebhook posts body to a webhook workflow filtered on action == "go"
// and returns the response plus the inputs the run was started with.
func (s *APITestSuite) postGenericWebhook(body string, expectRun bool) (*httptest.ResponseRecorder, map[string]any) {
	wf := &model.Workflow{
		ID:     "wf-hook",
		Status: model.WorkflowStatusActive,
		Definition: model.WorkflowDefinition{
			Inputs: []model.Input{{ID: "webhook_payload", Type: "string"}},
			Triggers: []model.Trigger{{Type: model.WorkflowTriggerWebhook, Params: map[string]any{
				"filter": `{{ webhook_payload.action == "go" }}`,
			}}},
		},
	}
	s.workflowService.On("GetWorkflow", mock.Anything, "test-account", "wf-hook").Return(wf, nil).Once()
	var captured map[string]any
	if expectRun {
		s.workflowService.On("ExecuteWorkflow", mock.Anything, "test-account", "wf-hook", model.WorkflowTrigger("webhook"), mock.Anything).
			Run(func(args mock.Arguments) { captured = args.Get(4).(map[string]any) }).
			Return("run-1", nil).Once()
	}
	req, _ := http.NewRequest(http.MethodPost, "/webhook/wf-hook", strings.NewReader(body))
	req.Header.Set(serviceTokenHeader, testServiceToken)
	req.Header.Set("X-Tenant-ID", "test-tenant")
	req.Header.Set("X-Account-ID", "test-account")
	w := httptest.NewRecorder()
	s.server.router.ServeHTTP(w, req)
	return w, captured
}

// TestGenericWebhookPassesParsedJSONToRun covers #40458: steps read parsed fields
// via Inputs.webhook_json while Inputs.webhook_payload stays the raw body.
func (s *APITestSuite) TestGenericWebhookPassesParsedJSONToRun() {
	raw := `{"action":"go","nested":{"k":"v"}}`
	w, inputs := s.postGenericWebhook(raw, true)
	s.Equal(http.StatusAccepted, w.Code)
	s.Equal(raw, inputs["webhook_payload"])
	s.Equal(map[string]any{"action": "go", "nested": map[string]any{"k": "v"}}, inputs["webhook_json"])

	out, err := workflow.Render("{{ Inputs.webhook_json.nested.k }}", workflow.NewTemplateContextWithEngine(nil, inputs, "jinja"))
	s.NoError(err)
	s.Equal("v", out)
}

func (s *APITestSuite) TestGenericWebhookFilterStillRejects() {
	w, _ := s.postGenericWebhook(`{"action":"stop"}`, false)
	s.Equal(http.StatusOK, w.Code)
	s.Contains(w.Body.String(), "webhook ignored by filter")
}
