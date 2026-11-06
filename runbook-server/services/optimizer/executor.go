package optimizer

import (
	"context"
	"fmt"
	"log/slog"
	"nudgebee/runbook/internal/model"
	"strings"
	"time"

	"nudgebee/runbook/services/notification"
	"nudgebee/runbook/services/security"

	"github.com/google/uuid"
	"github.com/robfig/cron"
	"go.temporal.io/sdk/client"
)

// GenerateTasks generates tasks based on recommendations and rules.
func (s *optimizerService) GenerateTasks(ctx context.Context, autoOptimizeID uuid.UUID) (resultTasks []model.AutoOptimizeTask, retErr error) {
	ao, err := s.dao.GetAutoOptimize(ctx, autoOptimizeID)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch auto optimize %s: %w", autoOptimizeID, err)
	}

	// 1. Pre-flight Checks
	skip, err := s.checkPreFlight(ctx, ao)
	if err != nil {
		return nil, err
	}
	if skip {
		return nil, nil
	}

	ao.ExecutionStatus = string(model.AutopilotExecutionStatusInProgress)
	if err := s.dao.SaveAutoOptimize(ctx, *ao); err != nil {
		return nil, fmt.Errorf("failed to set execution status to InProgress: %w", err)
	}

	// A failure anywhere past this point would otherwise leave the run with no
	// task record and the config stuck in InProgress — the audit gap in #33483.
	// Record the failure as a visible task row, reset the execution state, and
	// finish the run cleanly. The schedule is the retry, so we don't fail the
	// Temporal activity (which would re-run and duplicate the record).
	defer func() {
		if retErr != nil {
			s.recordRunFailure(ctx, ao, retErr)
			retErr = nil
		}
	}()

	recommendations, err := s.dao.GetFullRecommendationsForOptimizerCategory(ctx, ao.AccountID, ao.Category)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch recommendations: %w", err)
	}

	// Filter recommendations based on ResourceFilters
	var filteredRecs []model.RecommendationWithResource
	if len(ao.ResourceFilters) > 0 {
		for i := range recommendations {
			rec := &recommendations[i]
			parts := strings.Split(rec.ResourceIdentifier, "/")
			if len(parts) < 3 {
				continue
			}
			namespace, kind, name := parts[0], parts[1], parts[2]

			match := false
			for _, f := range ao.ResourceFilters {
				if f.Matches(namespace, kind, name) {
					match = true
					break
				}

				// Check match via AccountObjectID (the parent workload)
				if rec.AccountObjectID != nil && *rec.AccountObjectID != "" {
					aoParts := strings.Split(*rec.AccountObjectID, "/")
					if len(aoParts) >= 3 {
						if f.Matches(aoParts[0], aoParts[1], aoParts[2]) {
							// Promote to Workload identifier so Generator targets the controller
							rec.ResourceIdentifier = *rec.AccountObjectID
							match = true
							break
						}
					}
				}

				// Special case: If recommendation is for a Pod, but filter is for a controller (Deployment, etc.),
				if strings.EqualFold(kind, "Pod") && f.Type != nil && isControllerType(*f.Type) {
					// Check if namespace matches
					if f.Namespace != nil && *f.Namespace != "" && *f.Namespace != namespace {
						continue
					}
					// If filter has NO name (namespace wide), we should definitely match.
					if f.Name == nil || *f.Name == "" {
						match = true
						break
					}

					if rec.ResourceMetadata != nil {
						if val, ok := rec.ResourceMetadata["controller"].(string); ok && val == *f.Name {
							match = true
							break
						}
					}

					// Fallback: Prefix matching (Pod name starts with Controller name)
					if strings.HasPrefix(name, *f.Name) {
						// Update the recommendation identifier to point to the controller
						// so the Generator treats it as a controller task.
						rec.ResourceIdentifier = fmt.Sprintf("%s/%s/%s", namespace, *f.Type, *f.Name)
						match = true
						break
					}
				}
			}
			if match {
				filteredRecs = append(filteredRecs, *rec)
			}
		}
	} else {
		filteredRecs = recommendations
	}

	if len(filteredRecs) > 0 {
		recIDs := make([]uuid.UUID, len(filteredRecs))
		for i, r := range filteredRecs {
			recIDs[i] = r.ID
		}

		activeTasks, err := s.dao.GetActiveTasksForRecommendations(ctx, recIDs)
		if err != nil {
			slog.Error("Failed to fetch active tasks for recommendations", "error", err)
			return nil, fmt.Errorf("failed to check for active tasks: %w", err)
		}

		if len(activeTasks) > 0 {
			var uniqueRecs []model.RecommendationWithResource
			skippedCount := 0
			for _, r := range filteredRecs {
				if _, exists := activeTasks[r.ID]; !exists {
					uniqueRecs = append(uniqueRecs, r)
				} else {
					skippedCount++
				}
			}
			if skippedCount > 0 {
				slog.Info("Skipped recommendations as active tasks already exist", "count", skippedCount)
			}
			filteredRecs = uniqueRecs
		}
	}

	filteredRecs = s.dropSettledInPlace(ctx, ao, filteredRecs)

	generator, err := s.factory.GetGenerator(ao.Category)
	if err != nil {
		return nil, fmt.Errorf("no generator for category %s: %w", ao.Category, err)
	}

	tasks, err := generator.GenerateTasks(ctx, *ao, filteredRecs)
	if err != nil {
		return nil, fmt.Errorf("failed to generate tasks: %w", err)
	}

	// Mark tasks as skipped if there is an active resolution (PR/Ticket)
	if len(tasks) > 0 {
		var recIDs []uuid.UUID
		for _, t := range tasks {
			if t.RecommendationID != nil {
				recIDs = append(recIDs, *t.RecommendationID)
			}
		}

		if len(recIDs) > 0 {
			activeResolutions, err := s.dao.GetActiveResolutionsForRecommendations(ctx, recIDs)
			if err != nil {
				slog.Error("Failed to fetch active resolutions for recommendations", "error", err)
				return nil, fmt.Errorf("failed to fetch active resolutions: %w", err)
			}

			if len(activeResolutions) > 0 {
				for i := range tasks {
					task := &tasks[i]
					if task.RecommendationID != nil {
						if resolutions, exists := activeResolutions[*task.RecommendationID]; exists && len(resolutions) > 0 {
							task.Status = string(model.AutopilotTaskStatusSkipped)
							var details []string
							for _, res := range resolutions {
								details = append(details, fmt.Sprintf("%s: %s", res.Type, res.TypeReferenceID))
							}
							reason := fmt.Sprintf("Recommendation already has active resolutions: %s", strings.Join(details, ", "))
							task.Reason = &reason
						}
					}
				}
			}
		}
	}

	tasks, err = s.prioritizeTasks(ctx, ao, tasks)
	if err != nil {
		return nil, fmt.Errorf("failed to prioritize tasks: %w", err)
	}

	if ao.RequiresApproval() {
		recContent := make(map[uuid.UUID]map[string]any, len(filteredRecs))
		for _, r := range filteredRecs {
			recContent[r.ID] = r.Recommendation.Recommendation
		}
		parked, err := s.parkForApproval(ctx, ao, tasks, recContent)
		if err != nil {
			return nil, err
		}
		if parked {
			// Nothing was applied, so the run hands back no tasks to execute and
			// does not count as an execution.
			ao.ExecutionStatus = string(model.AutopilotExecutionStatusIdle)
			if err := s.updateExecutionState(ctx, ao, false); err != nil {
				return nil, fmt.Errorf("failed to update execution state: %w", err)
			}
			return nil, nil
		}
	}

	if len(tasks) > 0 {
		slog.Info("Generated tasks", "count", len(tasks), "auto_optimize_id", ao.ID)
		if err := s.dao.SaveAutoOptimizeTasks(ctx, tasks); err != nil {
			return nil, fmt.Errorf("failed to save tasks: %w", err)
		}
		// No notification here: scheduling a run is not a change. The
		// change-gated summary is sent from CompleteAutoOptimize once the
		// run's tasks have executed (see sendCompletionSummary).
	} else {
		slog.Info("No tasks generated", "auto_optimize_id", ao.ID)
		ao.ExecutionStatus = string(model.AutopilotExecutionStatusIdle)
	}

	if err := s.updateExecutionState(ctx, ao, len(tasks) > 0); err != nil {
		return nil, fmt.Errorf("failed to update execution state: %w", err)
	}

	return tasks, nil
}

// dropSettledInPlace removes recommendations this rule already resized in place
// while no newer pod has appeared. They stay Open so a recreated pod can be
// resized again, and without this each run would plan a no-op and ask for its
// approval. A Dry Run keeps them, to report on every workload. On a lookup
// failure every recommendation stays: the task still skips pods at target.
func (s *optimizerService) dropSettledInPlace(ctx context.Context, ao *model.AutoOptimize, recs []model.RecommendationWithResource) []model.RecommendationWithResource {
	if ao.Category != "vertical_rightsize" || ao.IsDryRun() || len(recs) == 0 {
		return recs
	}
	recIDs := make([]uuid.UUID, len(recs))
	for i, r := range recs {
		recIDs[i] = r.ID
	}
	settled, err := s.dao.GetRecommendationsSettledInPlace(ctx, ao.ID, ao.PlanFingerprint(), recIDs)
	if err != nil {
		slog.Error("Failed to check for in-place resizes, keeping every recommendation", "auto_optimize_id", ao.ID, "error", err)
		return recs
	}
	remaining := make([]model.RecommendationWithResource, 0, len(recs))
	for _, r := range recs {
		if _, ok := settled[r.ID]; !ok {
			remaining = append(remaining, r)
		}
	}
	if dropped := len(recs) - len(remaining); dropped > 0 {
		slog.Info("Skipped recommendations already resized in place", "count", dropped, "auto_optimize_id", ao.ID)
	}
	return remaining
}

func isControllerType(kind string) bool {
	k := strings.ToLower(kind)
	return k == "deployment" || k == "statefulset" || k == "replicaset" || k == "daemonset" || k == "rollout"
}

// sendToConfiguredChannels sends to every messaging platform the AutoOptimize is
// configured to notify (the per-AO channel the user picked in the notification
// form). buildBody is called per platform so the body can use platform-specific
// link syntax (Slack/Google Chat use <url|label>, MS Teams uses [label](url));
// an empty body skips that platform. Best-effort: per-platform failures are
// logged, not returned. Reused by the completion summary and PR-ready follow-up.
// eventType is the notification-rule event the message represents.
func (s *optimizerService) sendToConfiguredChannels(ao *model.AutoOptimize, eventType string, buildBody func(platform string) string) {
	s.sendToConfiguredChannelsWithParams(ao, eventType, buildBody, nil)
}

// sendToConfiguredChannelsWithParams is sendToConfiguredChannels with extra
// template parameters per platform; buildParams may be nil or return nil.
func (s *optimizerService) sendToConfiguredChannelsWithParams(ao *model.AutoOptimize, eventType string, buildBody func(platform string) string, buildParams func(platform string) map[string]any) {
	sc := security.NewRequestContextForTenantAdmin(ao.TenantID.String())

	for platform, config := range ao.Notification {
		cfgMap, ok := config.(map[string]interface{})
		if !ok {
			continue
		}

		enabled, _ := cfgMap["enabled"].(bool)
		if !enabled {
			continue
		}

		channelID, _ := cfgMap["channel_id"].(string)
		teamID, _ := cfgMap["team_id"].(string)

		if channelID == "" {
			continue
		}

		body := buildBody(platform)
		if body == "" {
			continue
		}

		req := notification.SendImNotificationRequest{
			Platform:  platform,
			Channel:   channelID,
			TeamId:    teamID,
			Body:      body,
			AccountID: ao.AccountID.String(),
			EventType: eventType,
		}
		if buildParams != nil {
			req.Parameters = buildParams(platform)
		}

		resp, err := notification.SendNotification(sc, req)
		if err != nil {
			slog.Error("Failed to send notification", "platform", platform, "error", err)
		} else if resp.Status == notification.StatusSuppressed {
			slog.Info("Notification suppressed by a notification rule", "platform", platform, "event_type", eventType, "auto_optimize_id", ao.ID)
		}
	}
}

// recordRunFailure persists a terminal, visible task row for a scheduled run
// that failed before producing any tasks, and clears the InProgress execution
// status. Without it a failed run leaves no trace in the Tasks tab under any
// status filter and the config sticks in InProgress (#33483). Best-effort: it
// logs and returns rather than propagating, since the run has already failed.
func (s *optimizerService) recordRunFailure(ctx context.Context, ao *model.AutoOptimize, cause error) {
	// The run often fails *because* ctx was cancelled or timed out (a slow/hung
	// DB call, or the activity's StartToCloseTimeout). Detach from that
	// cancellation so the cleanup writes still land — otherwise the config
	// stays InProgress with no record, the exact gap this is meant to close.
	// Bounded by a timeout so a hung write can't leak the goroutine.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	if ao.ExecutionStatus != string(model.AutopilotExecutionStatusIdle) {
		ao.ExecutionStatus = string(model.AutopilotExecutionStatusIdle)
		if err := s.dao.SaveAutoOptimize(cleanupCtx, *ao); err != nil {
			slog.Error("Failed to reset execution status after run failure", "id", ao.ID, "error", err)
		}
	}

	now := time.Now().UTC()
	reason := cause.Error()
	failure := model.AutoOptimizeTask{
		ID:             uuid.New(),
		AutoPilotID:    ao.ID,
		TenantID:       ao.TenantID,
		AccountID:      ao.AccountID,
		Status:         string(model.AutopilotTaskStatusFailed),
		Name:           "Optimization run",
		Reason:         &reason,
		Error:          &reason,
		ScheduledTime:  now,
		CreatedAt:      now,
		UpdatedAt:      now,
		ResourceFilter: model.AutoOptimizeResourceFilter{},
		Meta:           map[string]any{},
		Attributes:     model.AutoOptimizeTaskAttributes{},
	}
	if err := s.dao.SaveAutoOptimizeTasks(cleanupCtx, []model.AutoOptimizeTask{failure}); err != nil {
		slog.Error("Failed to record run failure", "id", ao.ID, "error", err)
	}
}

func (s *optimizerService) checkPreFlight(ctx context.Context, ao *model.AutoOptimize) (bool, error) {
	if ao.Status != model.AutoOptimizeStatusActive && ao.Status != model.AutoOptimizeStatusDryrun {
		slog.Info("Auto optimize is not active, skipping task generation", "id", ao.ID, "status", ao.Status)
		return true, nil
	}

	now := time.Now().UTC()
	if ao.EndAt != nil && ao.EndAt.Before(now) {
		slog.Info("Auto optimize expired, disabling", "id", ao.ID, "end_at", *ao.EndAt)
		ao.Attributes.DryRun = ao.IsDryRun()
		ao.Status = model.AutoOptimizeStatusDisabled
		if err := s.dao.SaveAutoOptimize(ctx, *ao); err != nil {
			return false, fmt.Errorf("failed to disable expired auto optimize %s: %w", ao.ID, err)
		}

		err := s.temporalClient.ScheduleClient().GetHandle(ctx, s.scheduleID(ao.ID)).Pause(ctx, client.SchedulePauseOptions{
			Note: "Expired and disabled by system",
		})
		if err != nil {
			slog.Error("failed to pause schedule for expired auto optimize", "id", ao.ID, "error", err)
		}
		s.cancelPendingApprovals(ctx, ao, nil, reasonCancelEnded)

		return true, nil
	}

	waiting, err := s.settleApprovalsBeforeRun(ctx, ao)
	if err != nil {
		return false, fmt.Errorf("failed to check pending approvals for %s: %w", ao.ID, err)
	}
	if waiting {
		// The parked run's changes go out when it is approved; planning again now
		// would only file a second approval for the same work. Still move the next
		// run time forward so the schedule never shows a time in the past.
		slog.Info("Auto optimize has a run waiting for approval, skipping", "id", ao.ID)
		if err := s.updateExecutionState(ctx, ao, false); err != nil {
			return false, fmt.Errorf("failed to update execution state: %w", err)
		}
		return true, nil
	}

	agent, err := s.dao.GetAgent(ctx, ao.AccountID)
	if err != nil {
		return false, fmt.Errorf("failed to fetch agent for account %s: %w", ao.AccountID, err)
	}

	if agent.Status == "NotConnected" {
		// Environmental, not a run failure: skip quietly like a disabled config
		// (mirrors #33393) so the activity completes instead of erroring and
		// retrying. The run resumes on its own once the agent reconnects.
		slog.Info("Agent not connected, skipping task generation", "id", ao.ID, "account_id", ao.AccountID)
		return true, nil
	}

	return false, nil
}

func (s *optimizerService) updateExecutionState(ctx context.Context, ao *model.AutoOptimize, tasksCreated bool) error {
	now := time.Now().UTC()

	if ao.NextScheduleTime != nil {
		ao.LastScheduleTime = ao.NextScheduleTime
	} else {
		ao.LastScheduleTime = &now
	}

	sched, err := cron.ParseStandard(ao.ScheduleTime)
	if err == nil {
		// Calculate next from now to ensure we don't get a past time if execution was delayed
		next := sched.Next(now)
		ao.NextScheduleTime = &next
	} else {
		slog.Error("Error parsing cron", "schedule_time", ao.ScheduleTime, "auto_optimize_id", ao.ID, "error", err)
	}

	// Only advance LastExecutedTime when the run actually produced execution rows.
	// A run that generates zero tasks would otherwise show "Last Executed just now"
	// with no matching execution in the history (phantom run, issue #34245).
	if tasksCreated {
		ao.LastExecutedTime = &now
	}

	return s.dao.SaveAutoOptimize(ctx, *ao)
}

func (s *optimizerService) prioritizeTasks(ctx context.Context, ao *model.AutoOptimize, tasks []model.AutoOptimizeTask) ([]model.AutoOptimizeTask, error) {
	var workloadFilters []model.AutoOptimizeResourceFilter

	for _, filter := range ao.ResourceFilters {
		if filter.OnlyNamespace() {
			ns := ""
			if filter.Namespace != nil {
				ns = *filter.Namespace
			}
			if ns == "" {
				continue
			}

			filters, err := s.dao.GetWorkloadFiltersForNamespace(ctx, ao.AccountID, ao.TenantID, ns, ao.Category)
			if err != nil {
				return nil, err
			}
			workloadFilters = append(workloadFilters, filters...)
		}
	}

	if len(workloadFilters) == 0 {
		return tasks, nil
	}

	for i := range tasks {
		task := &tasks[i]
		tNs := ""
		if task.ResourceFilter.Namespace != nil {
			tNs = *task.ResourceFilter.Namespace
		}
		tKind := ""
		if task.ResourceFilter.Type != nil {
			tKind = *task.ResourceFilter.Type
		}
		tName := ""
		if task.ResourceFilter.Name != nil {
			tName = *task.ResourceFilter.Name
		}

		for _, wf := range workloadFilters {
			if wf.Matches(tNs, tKind, tName) {
				task.Status = string(model.AutopilotTaskStatusSkipped)
				reason := "Will be handled by workload level auto optimize"
				task.Reason = &reason
				break
			}
		}
	}

	return tasks, nil
}
