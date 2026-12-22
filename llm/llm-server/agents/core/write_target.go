package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"nudgebee/llm/common"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
)

// writeTarget is where a write lands when that is not the conversation's own
// account: the cluster or account the call names or was handed, and for an
// integration tool the integration picked there.
type writeTarget struct {
	Target      toolcore.ExecutionTarget
	Integration string
}

// writeTargetOf resolves, with the rules the call itself runs by, where a
// write lands. Nil means the conversation's own account, or a target that
// does not resolve (the call is then refused on its own path). Every place
// that approves or authorizes a write uses it, so the account the user
// approves is the account the key, the card and the access check name.
func (e *plannerExecutor) writeTargetOf(tool toolcore.NBTool, action NBAgentPlannerToolAction) *writeTarget {
	if tool == nil {
		return nil
	}
	origin := e.agentRequest.AccountId
	fromConfig := func(owner string, selected toolcore.ToolConfig) *writeTarget {
		account := tools.TargetAccountID(selected)
		if account == "" || account == origin {
			return nil
		}
		return &writeTarget{Target: toolcore.ExecutionTarget{Provider: tools.ProviderOfTool(owner), Name: selected.Name, AccountID: account}}
	}

	// A shell command lands where its CLI's --context/--profile/account says.
	if strings.EqualFold(tool.Name(), toolcore.ToolExecuteShellCommand) {
		owner := configOwnerForAction(tool, origin, action.ToolInput)
		if owner == nil || owner.Name() == tool.Name() {
			return nil
		}
		selected, err := e.shellWriteTarget(owner, action)
		if err != nil {
			return nil
		}
		return fromConfig(owner.Name(), selected)
	}

	// kubectl, helm and the cloud CLIs name their cluster or account.
	if scoped, ok := tool.(toolcore.PerCallTargetTool); ok {
		selected, found, err := e.perCallWriteTarget(tool, scoped, action)
		if err != nil || !found {
			return nil
		}
		return fromConfig(tool.Name(), selected)
	}

	// Tools that name an account by id (automations run on theirs). One that
	// is not the conversation's own is always the write's destination, even
	// when it cannot be described: answering "origin" would approve and
	// authorize the write on an account it does not land on.
	if scoped, ok := tool.(toolcore.AccountArgTool); ok {
		account := scoped.RequestedAccountID(action.ToolInput)
		if account == "" || account == origin {
			return nil
		}
		target := toolcore.ExecutionTarget{Name: account, AccountID: account}
		if described := tools.AccountTarget(account); described != nil {
			target = *described
		}
		return &writeTarget{Target: target}
	}

	// Tools that follow a target (databases, VMs, …): the call's `target`,
	// else the one handed to this agent.
	if decl, _ := toolcore.AccountScopeOf(tool.Name()); decl.Scope != toolcore.AccountScopeFollowsTarget {
		return nil
	}
	request := toolcore.ParseNBToolCallRequestFromInput(action.ToolInput)
	callCtx := toolcore.NbToolContext{Ctx: e.ctx, AccountId: origin, UserId: e.agentRequest.UserId, QueryConfig: e.agentRequest.QueryConfig}
	resolved, err := tools.ResolveCallTarget(callCtx, request)
	if err != nil || resolved.ExecutedTarget == nil {
		return nil
	}
	target := &writeTarget{Target: *resolved.ExecutedTarget}
	if tools.IsTargetedIntegrationTool(e.ctx, tool) {
		// The integration is part of where the write lands. It may still
		// need the user's pick; the account alone then scopes the approval.
		if picked, pickErr := tools.ResolveToolCallTarget(callCtx, tool, request); pickErr == nil {
			target.Integration = picked.ToolConfig.Name
		}
	}
	return target
}

// confirmationKeyWithTarget scopes a write approval to the account it lands
// on, by id, so a replaced connection is asked again. As on the conversation's
// own account, one approval covers the tool's writes there; the integration
// is not part of the key, because it may be picked only after the approval.
// A write on the conversation's own account keeps its key unchanged.
func confirmationKeyWithTarget(key string, target *writeTarget) string {
	if target == nil {
		return key
	}
	return key + "@" + target.Target.AccountID
}

// where names a write's destination for the approval card.
func (t *writeTarget) where() string {
	where := fmt.Sprintf("%s **%s**", t.Target.Kind(), t.Target.Name)
	if t.Integration != "" {
		where += " · " + t.Integration
	}
	return where
}

// confirmationQuestionWithTarget makes the approval card say where a write
// lands. Without a destination it keeps the generic text.
func confirmationQuestionWithTarget(question string, action NBAgentPlannerToolAction, requestType toolcore.ToolRequestType, target *writeTarget) string {
	if target == nil {
		return question
	}
	if question != "" {
		return fmt.Sprintf("On %s:\n%s", target.where(), question)
	}
	return writeCardQuestion(action, requestType, target.where())
}

// destinationOf is where a write lands, for the approval card: the other
// account when it lands elsewhere, else the conversation's own account and
// the integration the call runs with there (the one it names, else the one
// already chosen: picked, or the only one); for an MCP tool, its integration. Nil when
// the conversation's account cannot be named; the card then keeps its old text.
func (e *plannerExecutor) destinationOf(tool toolcore.NBTool, action NBAgentPlannerToolAction, target *writeTarget) *writeTarget {
	if target != nil {
		return target
	}
	// An MCP tool's call goes to its integration, not to the account's cluster.
	if named, ok := tool.(toolcore.MCPIntegrationNamer); ok && named.MCPIntegrationName() != "" {
		return &writeTarget{Target: toolcore.ExecutionTarget{Provider: "mcp", Name: named.MCPIntegrationName(), AccountID: e.agentRequest.AccountId}}
	}
	own := tools.AccountTarget(e.agentRequest.AccountId)
	if own == nil || own.Name == "" {
		return nil
	}
	destination := &writeTarget{Target: *own}
	if _, configurable := tool.(toolcore.NBToolConfig); configurable {
		name := e.resolvedToolConfig(tool.Name())
		if name == "" {
			if configs, err := toolcore.ListToolConfigs(e.ctx, e.agentRequest.AccountId, tool); err == nil && len(configs) == 1 {
				name = configs[0].Name
			}
		}
		// A call that names another of the account's integrations runs there.
		if tools.IsTargetedIntegrationTool(e.ctx, tool) {
			callCtx := toolcore.NbToolContext{Ctx: e.ctx, AccountId: e.agentRequest.AccountId, ToolConfig: toolcore.ToolConfig{Name: name}}
			if named, ok := tools.IntegrationNamedByCall(callCtx, tool, toolcore.ParseNBToolCallRequestFromInput(action.ToolInput)); ok {
				name = named.Name
			}
		}
		// A cluster's kubectl config is named after the cluster; placeholders
		// name no integration.
		if name != "" && !strings.EqualFold(name, own.Name) && name != toolcore.ToolConfigNameNone && name != toolcore.ToolConfigNameAccountAgent {
			destination.Integration = name
		}
	}
	return destination
}

// followupTarget is the destination as the approval card's data, for the UI.
func (t *writeTarget) followupTarget() *FollowupTarget {
	if t == nil {
		return nil
	}
	return &FollowupTarget{Provider: t.Target.Provider, Kind: t.Target.Kind(), Name: t.Target.Name, Integration: t.Integration}
}

// confirmationKeyOf is the key the gate records an approval under, for a
// resume that must look it up under the same key.
func (e *plannerExecutor) confirmationKeyOf(nameToTool map[string]toolcore.NBTool, action NBAgentPlannerToolAction) string {
	tool, ok := lookupToolForPlanner(nameToTool, e.agentRequest.AccountId, action.Tool)
	if !ok || tool == nil {
		return action.Tool
	}
	return e.approvalKey(tool, action, e.writeTargetOf(tool, action))
}

// approvalKey = tool key + target account + digest of the exact call -> a "yes" runs only what its card showed (#42191).
// Digest, not the raw input: the key is stored under a unique index & logged.
// A bare tool name sent with the request (approved_tools, no card) still covers that tool where it runs anyway.
func (e *plannerExecutor) approvalKey(tool toolcore.NBTool, action NBAgentPlannerToolAction, target *writeTarget) string {
	if _, named := e.agentRequest.QueryConfig.ToolConfirmations[action.Tool]; named && target == nil &&
		e.agentRequest.QueryConfig.ToolConfirmationRefs[action.Tool].MessageId == "" && e.runsWhereItWouldAnyway(tool, action) {
		return action.Tool
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(action.ToolInput)))
	key := confirmationKeyWithTarget(confirmationKeyForAction(tool, action), target) + "#" + hex.EncodeToString(sum[:])[:12]
	if runs := e.shellChangeRuns(action); runs > 0 {
		key += fmt.Sprintf("~%d", runs+1) // a repeat of a shell change is a new change
	}
	return key
}

// runsWhereItWouldAnyway: main keyed this call by the bare tool name, so a caller's approval for the tool
// covered it: no skill code or per-action key, and the chosen (or only) integration or cluster.
func (e *plannerExecutor) runsWhereItWouldAnyway(tool toolcore.NBTool, action NBAgentPlannerToolAction) bool {
	if runsSkillCode(e.agentRequest.AccountId, e.agentRequest.ConversationId, action.Tool, action.ToolInput) {
		return false
	}
	if key := confirmationKeyForAction(tool, action); key != action.Tool {
		// Only a named cluster that is the default one kept the bare key.
		scoped, ok := tool.(toolcore.PerCallTargetTool)
		if !ok {
			return false
		}
		requested, err := scoped.RequestedTarget(action.ToolInput)
		if err != nil || requested == "" || !strings.EqualFold(key, tool.Name()+"@"+requested) {
			return false
		}
		selected, found, err := e.perCallWriteTarget(tool, scoped, action)
		if err != nil || !found || selected.Name == "" {
			return false
		}
		unnamed := e.resolvedToolConfig(tool.Name())
		if unnamed == "" {
			if configs, err := toolcore.ListToolConfigs(e.ctx, e.agentRequest.AccountId, tool); err == nil && len(configs) == 1 {
				unnamed = configs[0].Name
			}
		}
		return strings.EqualFold(selected.Name, unnamed)
	}
	if tools.IsTargetedIntegrationTool(e.ctx, tool) {
		callCtx := toolcore.NbToolContext{Ctx: e.ctx, AccountId: e.agentRequest.AccountId, ToolConfig: toolcore.ToolConfig{Name: e.resolvedToolConfig(tool.Name())}}
		if _, switched := tools.IntegrationNamedByCall(callCtx, tool, toolcore.ParseNBToolCallRequestFromInput(action.ToolInput)); switched {
			return false
		}
	}
	return true
}

// writeAccountOf is the account a write must be allowed on: where it lands
// when that is another account and the target-write rule is on, else the
// conversation's.
func writeAccountOf(origin string, target *writeTarget, targetRule bool) []string {
	if target == nil {
		return []string{origin}
	}
	if targetRule {
		return []string{target.Target.AccountID}
	}
	return []string{origin, target.Target.AccountID}
}

// maxReplicasAttr is the cloud_account_attrs key of an account's replica limit:
// a positive whole number, or blank/absent for no limit. api-server's
// validateMaxReplicasAttribute lets only an account admin set it.
const maxReplicasAttr = "max_replicas"

// AccountReplicaLimit reads an account's replica limit; 0 means none. Tests replace it.
var AccountReplicaLimit = readAccountReplicaLimit

// readAccountReplicaLimit reads the limit on every call, like the knowledge
// policy, so an admin's change applies to the next scale. It is read only for a
// call that sets a replica count.
func readAccountReplicaLimit(ctx *security.RequestContext, accountID string) (int64, error) {
	db, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return 0, fmt.Errorf("replica limit: database: %w", err)
	}
	readCtx, cancel := context.WithTimeout(ctx.GetContext(), time.Second)
	defer cancel()
	var value sql.NullString
	err = db.Db.GetContext(readCtx, &value, `SELECT value FROM cloud_account_attrs WHERE cloud_account_id = $1 AND name = $2`, accountID, maxReplicasAttr)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("replica limit: reading it: %w", err)
	}
	text := strings.TrimSpace(value.String)
	if text == "" {
		return 0, nil
	}
	limit, err := strconv.ParseInt(text, 10, 64)
	if err != nil || limit < 1 {
		return 0, fmt.Errorf("replica limit: stored value %q is not a positive whole number", text)
	}
	return limit, nil
}

// replicaChangeOf reads the replica counts a call sets, for the tools that can
// scale a workload from chat, and the account a workflow task names. change is
// false for a call that sets no replica count; err is set when it does but the
// count cannot be read.
func replicaChangeOf(toolName, input string) (counts []int64, change bool, account string, err error) {
	request := toolcore.ParseNBToolCallRequestFromInput(input)
	switch strings.ToLower(toolName) {
	case tools.ToolExecuteKubectlCommand, toolcore.ToolExecuteShellCommand, tools.ToolExecuteHelmCommand:
		counts, change, err = tools.ReplicaChanges(request.Command)
		return counts, change, "", err
	case tools.ToolWorkflowTaskExecute:
	default:
		return nil, false, "", nil
	}
	params, _ := request.Arguments["params"].(map[string]any)
	if text, ok := request.Arguments["params"].(string); ok {
		_ = json.Unmarshal([]byte(text), &params)
	}
	account, _ = params["account_id"].(string)
	switch taskType, _ := request.Arguments["task_type"].(string); taskType {
	case "k8s.cli":
		// The task adds the kubectl the model is told to leave out.
		command, _ := params["command"].(string)
		command = strings.TrimSpace(command)
		if command != "kubectl" && !strings.HasPrefix(command, "kubectl ") {
			command = "kubectl " + command
		}
		counts, change, err = tools.ReplicaChanges(command)
	case "k8s.horizontal_rightsize":
		counts, change, err = rightsizeReplicas(params)
	}
	return counts, change, account, err
}

// rightsizeReplicas is the count a k8s.horizontal_rightsize call ends at. A
// change_by scale-up ends at a count that depends on the cluster, which is not
// read before the approval card; a change_by scale-down never raises it.
func rightsizeReplicas(params map[string]any) ([]int64, bool, error) {
	if value, ok := params["change_to"]; ok && value != nil {
		n, err := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(value)), 64)
		if err != nil || n < 0 || n != float64(int64(n)) {
			return nil, true, fmt.Errorf("change_to %v is not a whole number", value)
		}
		return []int64{int64(n)}, true, nil
	}
	direction, _ := params["direction"].(string)
	if scaleUp, ok := params["scale_up"].(bool); direction == "" && ok && !scaleUp {
		direction = "down"
	}
	if strings.EqualFold(direction, "down") {
		return nil, false, nil
	}
	return nil, true, errors.New("change_by gives no final count")
}

// replicaLimitRefusal is the observation for a call refused by the replica limit
// of the account it lands on, or "" when it goes on. Checked before any
// approval is asked or used, whatever the call's request type. Repeated
// refusals in a turn tell the model to stop, like readOnlyRefusal.
func (e *plannerExecutor) replicaLimitRefusal(tool toolcore.NBTool, action NBAgentPlannerToolAction) string {
	counts, change, account, parseErr := replicaChangeOf(tool.Name(), action.ToolInput)
	if !change {
		return ""
	}
	refusal := ""
	if account == "" {
		account = e.agentRequest.AccountId
		if target := e.writeTargetOf(tool, action); target != nil {
			account = target.Target.AccountID
		} else if e.namedTargetUnresolved(tool, action) {
			refusal = "Refused: this call changes a workload's replica count on a cluster or account that could not be resolved, so its replica limit cannot be checked and nothing ran. " +
				"Call it again naming a cluster you can use, or without one to use the conversation's own."
		}
	}
	if refusal == "" {
		refusal = replicaLimitCheck(e.ctx, account, counts, parseErr)
	}
	if refusal == "" {
		return ""
	}
	e.readOnlyMu.Lock()
	e.replicaLimitRefusals++
	refusals := e.replicaLimitRefusals
	e.readOnlyMu.Unlock()
	if refusals > 1 {
		refusal += fmt.Sprintf(" %d scales have already been refused by this limit in this turn: stop trying to scale, tell the user the limit and finish.", refusals-1)
	}
	return refusal
}

// namedTargetUnresolved reports whether the call names a cluster or account
// that does not resolve. writeTargetOf answers nil for it, as for a call that
// names none, so the conversation's own limit would be checked for a write
// that may land elsewhere.
func (e *plannerExecutor) namedTargetUnresolved(tool toolcore.NBTool, action NBAgentPlannerToolAction) bool {
	if strings.EqualFold(tool.Name(), toolcore.ToolExecuteShellCommand) {
		owner := configOwnerForAction(tool, e.agentRequest.AccountId, action.ToolInput)
		if owner == nil || owner.Name() == tool.Name() {
			return false
		}
		_, requested, err := tools.RequestedShellTargetFromInput(action.ToolInput)
		if err != nil || requested == "" {
			return err != nil
		}
		_, err = e.shellWriteTarget(owner, action)
		return err != nil
	}
	if scoped, ok := tool.(toolcore.PerCallTargetTool); ok {
		_, _, err := e.perCallWriteTarget(tool, scoped, action)
		return err != nil
	}
	return false
}

// ReplicaLimitRefusal is replicaLimitRefusal for a command run outside a chat
// turn (a remediation step), on accountID.
func ReplicaLimitRefusal(ctx *security.RequestContext, accountID, command string) string {
	counts, change, parseErr := tools.ReplicaChanges(command)
	if !change {
		return ""
	}
	return replicaLimitCheck(ctx, accountID, counts, parseErr)
}

func replicaLimitCheck(ctx *security.RequestContext, accountID string, counts []int64, parseErr error) string {
	limit, err := AccountReplicaLimit(ctx, accountID)
	if err != nil {
		ctx.GetLogger().Warn("plannerexecutor: replica limit could not be read, scale refused", "account_id", accountID, "error", err)
		return "Refused: this call changes a workload's replica count, and this account's replica limit could not be read, so nothing ran. Try again shortly; if it fails again, tell the user."
	}
	if limit == 0 {
		return ""
	}
	if parseErr != nil {
		return fmt.Sprintf("Refused: this account has a replica limit of %d, and this call does not state the replica count it ends at (%v), so nothing ran and no approval was asked. "+
			"Call it again with an explicit count: --replicas=N, or change_to instead of change_by.", limit, parseErr)
	}
	for _, n := range counts {
		if n > limit {
			return fmt.Sprintf("Refused: scaling to %d replicas is above this account's replica limit of %d, so nothing ran and no approval was asked. "+
				"Tell the user the limit is %d. Do not reach %d replicas, or any count above %d, with another command, tool or a series of smaller changes. "+
				"An account admin can change the limit in the cluster's Settings.", n, limit, limit, n, limit)
		}
	}
	return ""
}
