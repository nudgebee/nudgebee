package optimizer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"nudgebee/runbook/common"
	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/workflow"
	"nudgebee/runbook/services/security"

	"github.com/google/uuid"
	"github.com/robfig/cron"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
)

type Service interface {
	GetRecommendations(ctx context.Context, sc *security.RequestContext, accountID uuid.UUID, ruleName *string, status []string, categories []string) (map[string][]string, error)
	GetWorkload(ctx context.Context, sc *security.RequestContext, accountID uuid.UUID, status *string, resourceFilters []model.AutoOptimizeResourceFilter) ([]string, error)
	SkipExecution(ctx context.Context, sc *security.RequestContext, accountID uuid.UUID, autoOptimizeID uuid.UUID, byMinutes int) (string, error)
	UpdateAutoOptimize(ctx context.Context, sc *security.RequestContext, accountID uuid.UUID, req model.AutoOptimizeRequestModel) (*string, error)
	CreateAutoOptimize(ctx context.Context, sc *security.RequestContext, accountID uuid.UUID, req model.AutoOptimizeRequestModel) (*string, error)
	DecideApproval(ctx context.Context, sc *security.RequestContext, accountID, approvalID uuid.UUID, decision ApprovalDecision, comments string) (string, error)
	ChangeStatus(ctx context.Context, sc *security.RequestContext, accountID uuid.UUID, autoOptimizeID uuid.UUID, status model.AutoOptimizeStatus, goLive bool) error
	GetActiveAutoOptimizes(ctx context.Context) ([]model.AutoOptimize, error)
	GenerateTasks(ctx context.Context, autoOptimizeID uuid.UUID) ([]model.AutoOptimizeTask, error)
	CompleteAutoOptimize(ctx context.Context, autoOptimizeID uuid.UUID, taskIDs []uuid.UUID) error
	CollectPRResults(ctx context.Context, autoOptimizeID uuid.UUID, taskIDs []uuid.UUID) (hasPRTasks bool, allSettled bool, err error)
	NotifyPRsReady(ctx context.Context, autoOptimizeID uuid.UUID, taskIDs []uuid.UUID) error
	ExecuteAutoOptimize(ctx context.Context, autoOptimizeID uuid.UUID) error
	SyncSchedules(ctx context.Context) error
}

type optimizerService struct {
	dao            OptimizerRepository
	factory        *ExecutorFactory
	temporalClient client.Client
}

func NewService(dao OptimizerRepository, temporalClient client.Client) Service {
	factory := NewExecutorFactory()
	factory.Register("vertical_rightsize", &VerticalRightsizeGenerator{})
	factory.Register("horizontal_rightsize", &HorizontalRightsizeGenerator{})
	factory.Register("pvc_rightsize", &PVCRightsizeGenerator{})
	factory.Register("continuous_rightsize", &ContinuousRightsizeGenerator{})

	return &optimizerService{
		dao:            dao,
		factory:        factory,
		temporalClient: temporalClient,
	}
}

func (s *optimizerService) SyncSchedules(ctx context.Context) error {
	aos, err := s.dao.GetActiveAutoOptimizes(ctx)
	if err != nil {
		return err
	}

	success := 0
	failed := 0
	skipped := 0
	expired := 0

	now := time.Now().UTC()
	for _, ao := range aos {
		if ao.EndAt != nil && ao.EndAt.Before(now) {
			expired++
			continue
		}

		err := s.createSchedule(ctx, ao)
		if err != nil {
			if errors.Is(err, temporal.ErrScheduleAlreadyRunning) {
				skipped++
			} else {
				failed++
				slog.Error("failed to sync schedule", "auto_optimize_id", ao.ID, "error", err)
			}
		} else {
			success++
			if ao.NextScheduleTime == nil {
				ao.NextScheduleTime = s.calculateNextScheduleTime(ao.ScheduleTime, time.Now().UTC())
				if err := s.dao.SaveAutoOptimize(ctx, ao); err != nil {
					slog.Error("failed to update next_schedule_time during sync", "auto_optimize_id", ao.ID, "error", err)
				}
			}
		}
	}

	if success > 0 || failed > 0 || skipped > 0 || expired > 0 {
		slog.Info("Optimizer Sync Completed", "created", success, "skipped", skipped, "failed", failed, "expired", expired)
	}
	return nil
}

func (s *optimizerService) ExecuteAutoOptimize(ctx context.Context, autoOptimizeID uuid.UUID) error {
	ao, err := s.dao.GetAutoOptimize(ctx, autoOptimizeID)
	if err != nil {
		return err
	}

	if ao.Status != model.AutoOptimizeStatusActive && ao.Status != model.AutoOptimizeStatusDryrun {
		return fmt.Errorf("auto optimize must be in Active or Dryrun status to execute, current status: %s", ao.Status)
	}

	pending, err := s.dao.GetPendingAutoOptimizeApprovals(ctx, ao.ID)
	if err != nil {
		return err
	}
	now := approvalNow()
	for _, a := range pending {
		if a.Attributes.ExpiresAt.After(now) {
			return common.Error{Code: 409, Message: "This automation has a run waiting for approval. Approve or reject it in the Approvals tab first."}
		}
	}

	workflowOptions := client.StartWorkflowOptions{
		ID:                       "manual_trigger_" + s.scheduleID(ao.ID) + "_" + uuid.New().String(),
		TaskQueue:                workflow.OptimizerTaskQueue,
		WorkflowExecutionTimeout: workflow.OptimizerWorkflowExecutionTimeout,
	}

	workflowInput := workflow.OptimizerWorkflowInput{
		AutoOptimizeID: ao.ID.String(),
	}

	_, err = s.temporalClient.ExecuteWorkflow(ctx, workflowOptions, workflow.OptimizerWorkflow, workflowInput)
	if err != nil {
		return fmt.Errorf("failed to trigger auto optimize workflow: %w", err)
	}

	return nil
}

func (s *optimizerService) CompleteAutoOptimize(ctx context.Context, autoOptimizeID uuid.UUID, taskIDs []uuid.UUID) error {
	ao, err := s.dao.GetAutoOptimize(ctx, autoOptimizeID)
	if err != nil {
		return err
	}
	ao.ExecutionStatus = string(model.AutopilotExecutionStatusIdle)
	now := time.Now().UTC()
	ao.LastExecutedTime = &now
	saveErr := s.dao.SaveAutoOptimize(ctx, *ao)

	// Change-gated completion summary (best-effort; never fails the activity).
	s.sendCompletionSummary(ctx, ao, taskIDs)

	return saveErr
}

// CollectPRResults reports whether the run produced GitOps PR tasks and whether
// their asynchronously-created PRs have all settled (URL populated, or creation
// failed). Used by the workflow's PR-ready poll loop.
func (s *optimizerService) CollectPRResults(ctx context.Context, autoOptimizeID uuid.UUID, taskIDs []uuid.UUID) (bool, bool, error) {
	tasks, err := s.dao.GetAutoOptimizeTasksByIDs(ctx, taskIDs)
	if err != nil {
		return false, false, err
	}

	recIDs := prTaskRecommendationIDs(tasks)
	if len(recIDs) == 0 {
		return false, true, nil
	}

	resolutions, err := s.dao.GetResolutionsForRecommendations(ctx, recIDs)
	if err != nil {
		return true, false, err
	}

	for _, rid := range recIDs {
		if !resolutionSettled(resolutions[rid]) {
			return true, false, nil
		}
	}
	return true, true, nil
}

// NotifyPRsReady sends the aggregated "PRs ready" follow-up with the real PR
// URLs (and any PR-creation failures) for the run. Best-effort.
func (s *optimizerService) NotifyPRsReady(ctx context.Context, autoOptimizeID uuid.UUID, taskIDs []uuid.UUID) error {
	ao, err := s.dao.GetAutoOptimize(ctx, autoOptimizeID)
	if err != nil {
		return err
	}

	tasks, err := s.dao.GetAutoOptimizeTasksByIDs(ctx, taskIDs)
	if err != nil {
		return err
	}

	recIDs := prTaskRecommendationIDs(tasks)
	if len(recIDs) == 0 {
		return nil
	}

	resolutions, err := s.dao.GetResolutionsForRecommendations(ctx, recIDs)
	if err != nil {
		return err
	}

	if buildPRsReadySummary(ao, tasks, resolutions, "") == "" {
		return nil
	}
	s.sendToConfiguredChannels(ao, prsReadyEventType(tasks, resolutions), func(platform string) string {
		return buildPRsReadySummary(ao, tasks, resolutions, platform)
	})
	return nil
}

// validateFrequency keeps the cron parser's own wording out of a message users read.
func validateFrequency(freq string) error {
	if _, err := cron.ParseStandard(freq); err != nil {
		return common.ErrorBadRequest(fmt.Sprintf("Invalid cron expression %q: expected five valid fields (minute hour day-of-month month day-of-week)", freq))
	}
	return nil
}

func (s *optimizerService) calculateNextScheduleTime(cronExpr string, from time.Time) *time.Time {
	sched, err := cron.ParseStandard(cronExpr)
	if err != nil {
		return nil
	}
	next := sched.Next(from)
	return &next
}

func (s *optimizerService) GetActiveAutoOptimizes(ctx context.Context) ([]model.AutoOptimize, error) {
	return s.dao.GetActiveAutoOptimizes(ctx)
}

var restrictionMap = map[string][]string{
	"vertical_rightsize":   {"continuous_rightsize"},
	"continuous_rightsize": {"vertical_rightsize"},
}

var categoryFrequencyMap = map[string]string{
	"horizontal_rightsize": "50 * * * *",
	"pvc_rightsize":        "0 * * * *",
	"continuous_rightsize": "*/15 * * * *",
}

func getFrequency(category, frequency string) string {
	if frequency != "" {
		return frequency
	}
	if f, ok := categoryFrequencyMap[category]; ok {
		return f
	}
	return frequency
}

func (s *optimizerService) checkRestrictions(ctx context.Context, accountID, tenantID uuid.UUID, category string, resourceFilters []model.AutoOptimizeResourceFilter, currentID *uuid.UUID) error {
	ids, err := s.dao.GetAutoOptimizeIdsByFilter(ctx, accountID, tenantID, nil, resourceFilters)
	if err != nil {
		return err
	}

	for _, id := range ids {
		if currentID != nil && id == *currentID {
			continue
		}
		ao, err := s.dao.GetAutoOptimize(ctx, id)
		if err != nil {
			continue
		}
		if ao.Status == model.AutoOptimizeStatusActive {
			// Check 1: Same Category Conflict
			if ao.Category == category {
				return common.ErrorBadRequest(fmt.Sprintf("%s is already live on this workload. Disable it first.", conflictingRule(ao)))
			}

			// Check 2: Explicit Restriction Map
			conflicts := restrictionMap[category]
			for _, conflict := range conflicts {
				if ao.Category == conflict {
					return common.ErrorBadRequest(fmt.Sprintf("%s is live on this workload and conflicts with this rule. Disable it first.", conflictingRule(ao)))
				}
			}
		}
	}

	return nil
}

// conflictingRule names a rule in a conflict error. Default names repeat per
// workload, so the date is what tells two rules apart.
func conflictingRule(ao *model.AutoOptimize) string {
	name := "Unnamed rule"
	if ao.Name != nil {
		name = *ao.Name
	}
	return fmt.Sprintf("%q (created %s)", name, ao.CreationDate.UTC().Format("2 Jan 2006"))
}

func (s *optimizerService) GetRecommendations(ctx context.Context, sc *security.RequestContext, accountID uuid.UUID, ruleName *string, status []string, categories []string) (map[string][]string, error) {
	tenantID, err := uuid.Parse(sc.GetSecurityContext().GetTenantId())
	if err != nil {
		return nil, fmt.Errorf("invalid tenant id: %w", err)
	}

	likeFilter, inFilter, err := s.dao.GetResourceFilters(ctx, accountID, tenantID, categories)
	if err != nil {
		return nil, err
	}

	if len(likeFilter) == 0 && len(inFilter) == 0 {
		return map[string][]string{"recommendation": {}}, nil
	}

	ids, err := s.dao.GetRecommendations(ctx, accountID, tenantID, ruleName, status, inFilter, likeFilter)
	if err != nil {
		return nil, err
	}

	strIDs := make([]string, len(ids))
	for i, id := range ids {
		strIDs[i] = id.String()
	}

	return map[string][]string{"recommendation": strIDs}, nil
}

func (s *optimizerService) GetWorkload(ctx context.Context, sc *security.RequestContext, accountID uuid.UUID, status *string, resourceFilters []model.AutoOptimizeResourceFilter) ([]string, error) {
	tenantID, err := uuid.Parse(sc.GetSecurityContext().GetTenantId())
	if err != nil {
		return nil, fmt.Errorf("invalid tenant id: %w", err)
	}

	ids, err := s.dao.GetAutoOptimizeIdsByFilter(ctx, accountID, tenantID, status, resourceFilters)
	if err != nil {
		return nil, err
	}

	strIDs := make([]string, len(ids))
	for i, id := range ids {
		strIDs[i] = id.String()
	}
	return strIDs, nil
}

func (s *optimizerService) SkipExecution(ctx context.Context, sc *security.RequestContext, accountID uuid.UUID, autoOptimizeID uuid.UUID, byMinutes int) (string, error) {
	ao, err := s.dao.GetAutoOptimize(ctx, autoOptimizeID)
	if err != nil {
		return "", err
	}

	if ao.AccountID != accountID {
		return "", fmt.Errorf("auto optimize not found in account")
	}

	now := time.Now().UTC()
	var baseTime time.Time
	if ao.NextScheduleTime != nil && ao.NextScheduleTime.After(now) {
		baseTime = *ao.NextScheduleTime
	} else {
		baseTime = now
	}

	newTime := baseTime.Add(time.Duration(byMinutes) * time.Minute)
	ao.NextScheduleTime = &newTime

	err = s.dao.SaveAutoOptimize(ctx, *ao)
	if err != nil {
		return "", err
	}

	return fmt.Sprintf("The execution is successfully skipped by %d min, The new time for execution is %s", byMinutes, newTime.Format(time.RFC3339)), nil
}

// validateEndDate refuses an end date that would leave the rule with nothing to run.
// Every form resends the saved end date on each save, so an unchanged one always
// passes: a rule past its end date must stay editable.
func validateEndDate(end, saved *time.Time, start, now time.Time) error {
	if end == nil {
		return nil
	}
	if saved != nil && end.Truncate(time.Second).Equal(saved.Truncate(time.Second)) {
		return nil
	}
	if !end.After(now) {
		return common.ErrorBadRequest("End Date must be in the future")
	}
	if !end.After(start) {
		return common.ErrorBadRequest("End Date must be after the Start Date")
	}
	return nil
}

func (s *optimizerService) UpdateAutoOptimize(ctx context.Context, sc *security.RequestContext, accountID uuid.UUID, req model.AutoOptimizeRequestModel) (*string, error) {
	tenantID, err := uuid.Parse(sc.GetSecurityContext().GetTenantId())
	if err != nil {
		return nil, fmt.Errorf("invalid tenant id: %w", err)
	}
	userID, err := uuid.Parse(sc.GetSecurityContext().GetUserId())
	if err != nil {
		return nil, fmt.Errorf("invalid user id: %w", err)
	}

	if req.ID == nil {
		return nil, fmt.Errorf("id is required for update")
	}

	oldAO, err := s.dao.GetAutoOptimize(ctx, *req.ID)
	if err != nil {
		return nil, err
	}

	if oldAO.TenantID != tenantID {
		return nil, fmt.Errorf("unauthorized: auto optimize does not belong to this tenant")
	}
	if oldAO.AccountID != accountID {
		return nil, fmt.Errorf("unauthorized: auto optimize does not belong to this account")
	}

	if oldAO.Category != req.Category {
		return nil, fmt.Errorf("cannot change category of auto optimize")
	}

	// Preserve existing frequency if the request omits one. Without this, an empty
	// frequency falls through to the category default and silently resets the cron.
	freq := oldAO.ScheduleTime
	if req.Schedule.Frequency != "" {
		freq = getFrequency(req.Category, req.Schedule.Frequency)
		if err := validateFrequency(freq); err != nil {
			return nil, err
		}
	}

	if err := validateEndDate(req.Schedule.EndDate, oldAO.EndAt, oldAO.StartAt, time.Now().UTC()); err != nil {
		return nil, err
	}

	nextStatus := statusAfterEdit(oldAO.Status, req.DryRun)
	if nextStatus == model.AutoOptimizeStatusActive {
		if err := s.checkRestrictions(ctx, accountID, tenantID, req.Category, req.ResourceFilter, req.ID); err != nil {
			return nil, err
		}
	}

	ao := *oldAO
	// Only the request can carry approval out of Dry Run: a value kept through it was never shown.
	ao.ClearDryRunApproval()
	// Preserve existing rule if the request omits one, so a client that ships an
	// empty auto_optimize_config cannot silently wipe the saved configuration.
	if len(req.AutoOptimizeConfig) > 0 {
		ao.Rule = req.AutoOptimizeConfig
	}
	ao.ScheduleTime = freq
	ao.EndAt = req.Schedule.EndDate

	notifBytes, _ := json.Marshal(req.Notification)
	var notifMap map[string]interface{}
	if err := json.Unmarshal(notifBytes, &notifMap); err != nil {
		return nil, fmt.Errorf("failed to unmarshal notification: %w", err)
	}
	ao.Notification = notifMap

	aoName := req.Name
	if strings.TrimSpace(aoName) == "" {
		aoName = req.GetAutoOptimizeName()
	}
	ao.Name = &aoName
	ao.UpdatedBy = &userID
	ao.UpdateDate = time.Now().UTC()
	ao.NextScheduleTime = s.calculateNextScheduleTime(ao.ScheduleTime, time.Now().UTC())

	ao.Status = nextStatus
	if ao.Status == model.AutoOptimizeStatusDisabled {
		ao.Attributes.DryRun = req.DryRun
	}
	ao.Attributes.GitOpsConfig = req.GitOps
	ao.Attributes.TicketConfig = req.Ticket
	if req.RequireApproval != nil {
		ao.Attributes.RequireApproval = *req.RequireApproval
	}
	ao.ClearDryRunApproval()
	ao.ResourceFilters = req.ResourceFilter

	err = s.dao.SaveAutoOptimize(ctx, ao)
	if err != nil {
		return nil, err
	}

	// A parked plan was made under the old settings. Keep it only if this edit
	// left the plan-affecting settings alone (a new notification channel, say).
	if !ao.RequiresApproval() || ao.PlanFingerprint() != oldAO.PlanFingerprint() {
		reason, actorID := editCancelReason(&ao)
		s.cancelPendingApprovals(ctx, &ao, actorID, reason)
	}

	err = s.dao.DeleteResourceFilters(ctx, ao.ID)
	if err != nil {
		return nil, err
	}

	var filters []model.AutoOptimizeResourceMap
	for _, rf := range req.ResourceFilter {
		filters = append(filters, model.AutoOptimizeResourceMap{
			ID:                 uuid.New(),
			ResourceIdentifier: rf,
			AutoOptimizeID:     ao.ID,
			TenantID:           tenantID,
			AccountID:          accountID,
			AutoOptimizeType:   ao.Category,
		})
	}
	err = s.dao.SaveResourceFilters(ctx, filters)
	if err != nil {
		return nil, err
	}

	if err := s.updateSchedule(ctx, ao); err != nil {
		return nil, fmt.Errorf("failed to update temporal schedule: %w", err)
	}
	// Earlier edits could turn a Disabled rule on and leave its schedule paused.
	if ao.Status == model.AutoOptimizeStatusActive || ao.Status == model.AutoOptimizeStatusDryrun {
		if err := s.temporalClient.ScheduleClient().GetHandle(ctx, s.scheduleID(ao.ID)).Unpause(ctx, client.ScheduleUnpauseOptions{}); err != nil {
			return nil, fmt.Errorf("failed to unpause temporal schedule: %w", err)
		}
	}

	idStr := ao.ID.String()
	return &idStr, nil
}

func (s *optimizerService) CreateAutoOptimize(ctx context.Context, sc *security.RequestContext, accountID uuid.UUID, req model.AutoOptimizeRequestModel) (*string, error) {
	tenantID, err := uuid.Parse(sc.GetSecurityContext().GetTenantId())
	if err != nil {
		return nil, fmt.Errorf("invalid tenant id: %w", err)
	}
	userID, err := uuid.Parse(sc.GetSecurityContext().GetUserId())
	if err != nil {
		return nil, fmt.Errorf("invalid user id: %w", err)
	}

	if !req.DryRun {
		if err := s.checkRestrictions(ctx, accountID, tenantID, req.Category, req.ResourceFilter, nil); err != nil {
			return nil, err
		}
	}

	freq := getFrequency(req.Category, req.Schedule.Frequency)
	if err := validateFrequency(freq); err != nil {
		return nil, err
	}

	startAt := req.Schedule.StartDate
	if startAt.IsZero() {
		startAt = time.Now().UTC()
	}

	if err := validateEndDate(req.Schedule.EndDate, nil, startAt, time.Now().UTC()); err != nil {
		return nil, err
	}

	notifBytes, _ := json.Marshal(req.Notification)
	var notifMap map[string]interface{}
	if err := json.Unmarshal(notifBytes, &notifMap); err != nil {
		return nil, fmt.Errorf("failed to unmarshal notification: %w", err)
	}

	name := req.Name
	if strings.TrimSpace(name) == "" {
		name = req.GetAutoOptimizeName()
	}

	ao := model.AutoOptimize{
		ID:              uuid.New(),
		AccountID:       accountID,
		TenantID:        tenantID,
		Category:        req.Category,
		Name:            &name,
		Rule:            req.AutoOptimizeConfig,
		ScheduleTime:    freq,
		StartAt:         startAt,
		EndAt:           req.Schedule.EndDate,
		Notification:    notifMap,
		CreatedBy:       userID,
		CreationDate:    time.Now().UTC(),
		UpdateDate:      time.Now().UTC(),
		Status:          model.AutoOptimizeStatusActive,
		ExecutionStatus: string(model.AutopilotExecutionStatusIdle),
		Attributes:      model.AutoOptimizeAttributes{},
	}

	ao.NextScheduleTime = s.calculateNextScheduleTime(ao.ScheduleTime, time.Now().UTC())

	if req.DryRun {
		ao.Status = model.AutoOptimizeStatusDryrun
	}
	ao.Attributes.GitOpsConfig = req.GitOps
	ao.Attributes.TicketConfig = req.Ticket
	if req.RequireApproval != nil {
		ao.Attributes.RequireApproval = *req.RequireApproval
	}
	ao.ClearDryRunApproval()

	err = s.dao.SaveAutoOptimize(ctx, ao)
	if err != nil {
		return nil, err
	}

	var filters []model.AutoOptimizeResourceMap
	for _, rf := range req.ResourceFilter {
		filters = append(filters, model.AutoOptimizeResourceMap{
			ID:                 uuid.New(),
			ResourceIdentifier: rf,
			AutoOptimizeID:     ao.ID,
			TenantID:           tenantID,
			AccountID:          accountID,
			AutoOptimizeType:   ao.Category,
		})
	}
	err = s.dao.SaveResourceFilters(ctx, filters)
	if err != nil {
		return nil, err
	}

	if err := s.createSchedule(ctx, ao); err != nil {
		return nil, fmt.Errorf("failed to create temporal schedule: %w", err)
	}

	idStr := ao.ID.String()
	return &idStr, nil
}

func (s *optimizerService) ChangeStatus(ctx context.Context, sc *security.RequestContext, accountID uuid.UUID, autoOptimizeID uuid.UUID, status model.AutoOptimizeStatus, goLive bool) error {
	tenantID, err := uuid.Parse(sc.GetSecurityContext().GetTenantId())
	if err != nil {
		return err
	}

	ao, err := s.dao.GetAutoOptimize(ctx, autoOptimizeID)
	if err != nil {
		return err
	}

	if ao.TenantID != tenantID {
		return fmt.Errorf("unauthorized")
	}
	if ao.AccountID != accountID {
		return fmt.Errorf("account mismatch")
	}

	wasDryRun := ao.IsDryRun()
	if status == model.AutoOptimizeStatusActive && wasDryRun && !goLive {
		status = model.AutoOptimizeStatusDryrun
	}
	// Moving a live rule to Dry Run goes through Edit, which also cancels its waiting approvals.
	if status == model.AutoOptimizeStatusDryrun && ao.Status == model.AutoOptimizeStatusActive {
		return common.ErrorBadRequest("Only a disabled rule can be enabled in Dry Run.")
	}

	// Before the move as well as after it: going live must not revive a value kept through Dry Run.
	ao.ClearDryRunApproval()

	switch status {
	case model.AutoOptimizeStatusActive:
		filters, err := s.dao.GetFiltersForAutoOptimize(ctx, autoOptimizeID)
		if err != nil {
			return err
		}
		if err := s.checkRestrictions(ctx, accountID, tenantID, ao.Category, filters, &autoOptimizeID); err != nil {
			return err
		}

		if err := s.unpauseOrCreateSchedule(ctx, *ao); err != nil {
			return fmt.Errorf("failed to activate schedule: %w", err)
		}
		ao.Attributes.DryRun = false

	case model.AutoOptimizeStatusDryrun:
		if err := s.unpauseOrCreateSchedule(ctx, *ao); err != nil {
			return fmt.Errorf("failed to activate schedule: %w", err)
		}
		ao.Attributes.DryRun = false

	case model.AutoOptimizeStatusDisabled:
		if err := s.dao.DeleteScheduledTasks(ctx, autoOptimizeID); err != nil {
			return fmt.Errorf("failed to cleanup scheduled tasks: %w", err)
		}
		var actorID *uuid.UUID
		if id, err := uuid.Parse(sc.GetSecurityContext().GetUserId()); err == nil {
			actorID = &id
		}
		s.cancelPendingApprovals(ctx, ao, actorID, reasonCancelDisabled)

		err = s.temporalClient.ScheduleClient().GetHandle(ctx, s.scheduleID(ao.ID)).Pause(ctx, client.SchedulePauseOptions{
			Note: "Disabled by user",
		})
		if err != nil {
			return fmt.Errorf("failed to pause schedule: %w", err)
		}
		ao.Attributes.DryRun = wasDryRun
	}

	ao.Status = status
	ao.ClearDryRunApproval()
	ao.UpdateDate = time.Now().UTC()

	return s.dao.SaveAutoOptimize(ctx, *ao)
}

// statusAfterEdit is the status a save leaves a rule in. A Disabled rule stays off.
func statusAfterEdit(current model.AutoOptimizeStatus, dryRun bool) model.AutoOptimizeStatus {
	switch {
	case current == model.AutoOptimizeStatusDisabled:
		return current
	case dryRun:
		return model.AutoOptimizeStatusDryrun
	case current == model.AutoOptimizeStatusDryrun:
		return model.AutoOptimizeStatusActive
	}
	return current
}

func (s *optimizerService) scheduleID(aoID uuid.UUID) string {
	return "auto_optimize_" + aoID.String()
}

func (s *optimizerService) unpauseOrCreateSchedule(ctx context.Context, ao model.AutoOptimize) error {
	handle := s.temporalClient.ScheduleClient().GetHandle(ctx, s.scheduleID(ao.ID))
	err := handle.Unpause(ctx, client.ScheduleUnpauseOptions{})
	if err != nil {
		// If unpause fails, attempt to create (covers deleted/missing schedules)
		return s.createSchedule(ctx, ao)
	}

	if ao.NextScheduleTime == nil {
		ao.NextScheduleTime = s.calculateNextScheduleTime(ao.ScheduleTime, time.Now().UTC())
		return s.dao.SaveAutoOptimize(ctx, ao)
	}
	return nil
}

func (s *optimizerService) createSchedule(ctx context.Context, ao model.AutoOptimize) error {
	spec := client.ScheduleSpec{
		CronExpressions: []string{ao.ScheduleTime},
	}
	action := &client.ScheduleWorkflowAction{
		ID:                       "workflow_" + s.scheduleID(ao.ID),
		Workflow:                 workflow.OptimizerWorkflow,
		Args:                     []interface{}{workflow.OptimizerWorkflowInput{AutoOptimizeID: ao.ID.String()}},
		TaskQueue:                workflow.OptimizerTaskQueue,
		WorkflowExecutionTimeout: workflow.OptimizerWorkflowExecutionTimeout,
	}

	_, err := s.temporalClient.ScheduleClient().Create(ctx, client.ScheduleOptions{
		ID:     s.scheduleID(ao.ID),
		Spec:   spec,
		Action: action,
	})
	return err
}

func (s *optimizerService) updateSchedule(ctx context.Context, ao model.AutoOptimize) error {
	handle := s.temporalClient.ScheduleClient().GetHandle(ctx, s.scheduleID(ao.ID))
	return handle.Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(schedule client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			// The server stores a cron as calendar or interval entries and adds to what it
			// is sent, so the read-back spec must be replaced rather than edited.
			schedule.Description.Schedule.Spec = &client.ScheduleSpec{CronExpressions: []string{ao.ScheduleTime}}
			action := schedule.Description.Schedule.Action.(*client.ScheduleWorkflowAction)
			action.Args = []interface{}{
				workflow.OptimizerWorkflowInput{AutoOptimizeID: ao.ID.String()},
			}
			action.WorkflowExecutionTimeout = workflow.OptimizerWorkflowExecutionTimeout
			return &client.ScheduleUpdate{
					Schedule: &schedule.Description.Schedule,
				},
				nil
		},
	})
}
