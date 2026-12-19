package api

import (
	"context"
	"strconv"
	"strings"
	"time"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/events"
	"nudgebee/llm/security"
)

// alertPlaybookRun is one investigation's part in the trial: its arm, and — in the inject arm — the playbook it was
// given. Resolved where the agent runs, so re-polls and recovered investigations neither read the playbook nor add
// to it.
type alertPlaybookRun struct {
	arm        string
	key        string
	workload   string
	docVersion int
	block      string
}

// alertPlaybookRecord is what the investigation row's analysis JSON keeps about the trial.
type alertPlaybookRecord struct {
	Arm        string `json:"arm"`
	Key        string `json:"key"`
	Workload   string `json:"workload"`
	DocVersion int    `json:"doc_version,omitempty"`
	Injected   bool   `json:"injected"`
}

// isAlertPlaybookEnabled reports the account's flag. A var so tests can stub it.
var isAlertPlaybookEnabled = func(accountID string) bool {
	tenantID, err := security.GetTenantIdFromAccountId(accountID)
	if err != nil || tenantID == "" {
		return false
	}
	on, err := common.IsFeatureEnabledForAccount(alertPlaybookFeature, tenantID, accountID)
	return err == nil && on
}

// playbookKeyExcluded reports a key the configuration leaves out of the trial (detector names that are not one
// alert, such as an anomaly detector's).
func playbookKeyExcluded(key string) bool {
	for _, k := range strings.Split(config.Config.LlmServerAlertPlaybookExcludedKeys, ",") {
		if k = events.PlaybookKey(k); k != "" && k == key {
			return true
		}
	}
	return false
}

// playbookWorkloadExcluded reports a workload key (<namespace>/<workload>, or subject:<type>/<namespace>/<name>) whose
// namespace the configuration leaves out of playbook learning, such as a test namespace with deliberate faults.
func playbookWorkloadExcluded(workload string) bool {
	rest := strings.TrimPrefix(workload, "subject:")
	parts := strings.Split(rest, "/")
	namespace := parts[0]
	if rest != workload { // subject:<type>/<namespace>/<name>: the namespace is the second part
		if len(parts) < 3 {
			return false
		}
		namespace = parts[1]
	} else if len(parts) < 2 {
		return false
	}
	for _, ns := range strings.Split(config.Config.LlmServerAlertPlaybookExcludedNamespaces, ",") {
		if ns = strings.TrimSpace(ns); ns != "" && ns == namespace {
			return true
		}
	}
	return false
}

// resolveAlertPlaybook decides the event's arm and, in the inject arm, reads the alert's playbook. nil when the
// account's flag is off or the alert has no key. Failures leave the investigation exactly as without the feature.
func resolveAlertPlaybook(ctx *security.RequestContext, dbManager *common.DatabaseManager, accountID, eventID, aggregationKey, workload string) *alertPlaybookRun {
	key := events.PlaybookKey(aggregationKey)
	if key == "" || dbManager == nil || !isAlertPlaybookEnabled(accountID) || playbookKeyExcluded(key) {
		common.MetricsEventAnalysisOperationsTotal("alert_playbook", "none", accountID)
		return nil
	}
	run := &alertPlaybookRun{arm: playbookArm(eventID), key: key, workload: workload}
	if run.arm == playbookArmInject {
		readCtx, cancel := context.WithTimeout(ctx.GetContext(), 5*time.Second)
		defer cancel()
		row, err := events.GetPlaybookDoc(readCtx, dbManager.Db, accountID, key)
		if err != nil {
			ctx.GetLogger().Warn("alert playbook: unable to read playbook", "error", err, "key", key)
		} else if row != nil {
			if doc, err := decodePlaybookDoc(row.Data); err != nil {
				ctx.GetLogger().Warn("alert playbook: unreadable playbook", "error", err, "key", key)
			} else {
				run.docVersion, run.block = row.Version, renderPlaybookBlock(doc, workload)
			}
		}
	}
	common.MetricsEventAnalysisOperationsTotal("alert_playbook", run.arm, accountID)
	ctx.GetLogger().Info("alert playbook: resolved", "arm", run.arm, "key", key, "workload", workload,
		"doc_version", run.docVersion, "block_bytes", len(run.block))
	return run
}

func (r *alertPlaybookRun) promptBlock() string {
	if r == nil {
		return ""
	}
	return r.block
}

func (r *alertPlaybookRun) armName() string {
	if r == nil {
		return ""
	}
	return r.arm
}

func (r *alertPlaybookRun) record() *alertPlaybookRecord {
	if r == nil {
		return nil
	}
	return &alertPlaybookRecord{Arm: r.arm, Key: r.key, Workload: r.workload, DocVersion: r.docVersion, Injected: r.block != ""}
}

// saveReference keeps the block the investigation was given as a context reference of its message, so the
// Additional Contexts panel shows exactly what the run was told. The id names the playbook version; it is not the
// knowledge-base row (whose JSON is not for people) and is never resolved against it.
func (r *alertPlaybookRun) saveReference(ctx *security.RequestContext, accountID string, resp core.NBAgentResponse) {
	if r == nil || r.block == "" || resp.ConversationId == "" || resp.MessageId == "" {
		return
	}
	err := core.GetConversationDao().SaveAgentReferences(accountID, resp.ConversationId, resp.MessageId, resp.AgentId, []core.AgentReference{{
		Type:        core.AgentReferenceTypeKB,
		ReferenceID: "alert-playbook:" + r.key + "@v" + strconv.Itoa(r.docVersion),
		Metadata: map[string]any{
			"subject": "Alert playbook (learned from earlier investigations)",
			"content": r.block,
			"purpose": "alert_playbook",
		},
	}})
	if err != nil {
		ctx.GetLogger().Warn("alert playbook: unable to save reference", "error", err, "conversation_id", resp.ConversationId)
	}
}

// enqueueRunFold asks for this investigation to be merged into the alert's playbook (both arms). Best effort: a
// failure costs only this run's learning.
func (r *alertPlaybookRun) enqueueRunFold(ctx *security.RequestContext, dbManager *common.DatabaseManager, accountID, eventID, investigationMessageID, conversationID string) {
	if r == nil || dbManager == nil || investigationMessageID == "" || playbookWorkloadExcluded(r.workload) {
		return
	}
	// The run counts for the arm it actually ran as: an inject-arm run whose playbook was still empty saw nothing.
	arm := r.arm
	if arm == playbookArmInject && r.block == "" {
		arm = playbookArmControl
	}
	writeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	queued, err := events.EnqueuePlaybookFold(writeCtx, dbManager.Db, accountID, eventID, events.PlaybookFold{
		Source: events.FoldSourceRun, SourceId: investigationMessageID, ConversationId: conversationID,
		Key: r.key, Workload: r.workload, Arm: arm,
	})
	if err != nil {
		ctx.GetLogger().Warn("alert playbook: unable to queue the run's fold", "error", err, "event_id", eventID)
		return
	}
	ctx.GetLogger().Info("alert playbook: run fold queued", "event_id", eventID, "queued", queued, "key", r.key)
}
