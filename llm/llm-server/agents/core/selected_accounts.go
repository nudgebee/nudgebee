package core

import (
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"

	"github.com/google/uuid"
)

// tenantConversationsFeature lets a tenant's users pick several accounts for
// one conversation.
const tenantConversationsFeature = "llm_tenant_conversations"

// tenantConversationsEnabled is a variable so tests can replace the database lookup.
var tenantConversationsEnabled = func(tenantId string) (bool, error) {
	return common.IsFeatureEnabled(tenantConversationsFeature, tenantId)
}

// selectedAccountsFor is what a new conversation stores as its selection: the
// conversation's own account first, then the other picked accounts the caller
// can read. Nil when that leaves one account, or when the feature is off. The
// selection needs the visibility rule on, or a conversation across accounts is
// shown to anyone on its first one.
func selectedAccountsFor(ctx *security.RequestContext, tenantId string, request NBAgentRequest) []string {
	picked := request.QueryConfig.SelectedAccounts
	if len(picked) == 0 || !config.Config.FeatureConversationTargetVisibilityEnabled {
		return nil
	}
	enabled, err := tenantConversationsEnabled(tenantId)
	if err != nil {
		ctx.GetLogger().Warn("conversation: unable to read the selected accounts flag", "error", err)
		return nil
	}
	if !enabled {
		return nil
	}
	selected := []string{request.AccountId}
	seen := map[string]bool{request.AccountId: true}
	for _, id := range picked {
		if seen[id] || uuid.Validate(id) != nil ||
			!security.ToolPathAccountAccess(ctx, id, conversationVisibilityModule, security.SecurityAccessTypeRead) {
			continue
		}
		seen[id] = true
		selected = append(selected, id)
	}
	if len(selected) < 2 {
		return nil
	}
	return selected
}

// recordSelectedAccounts writes a new conversation's picked accounts as its
// targets. They count for who may read it from the start, like any account it
// uses. Its own account was already written when it was saved.
func recordSelectedAccounts(ctx *security.RequestContext, conversationId string, selected []string) {
	for _, id := range selected[min(1, len(selected)):] {
		if err := tools.RecordConversationTarget(conversationId, tools.ConversationTargetAccount, id, tools.ConversationTargetViaSelected); err != nil {
			ctx.GetLogger().Warn("conversation: unable to record a selected account", "error", err, "account_id", id)
		}
	}
}

// conversationAccountTargets is a variable so tests can replace the database lookup.
var conversationAccountTargets = func(conversationId string) ([]string, error) {
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return nil, err
	}
	var ids []string
	err = dbms.Db.Select(&ids, `SELECT target_id::text FROM llm_conversation_targets
		WHERE conversation_id = $1 AND kind = 'account' ORDER BY first_used_at`, conversationId)
	return ids, err
}

// conversationAccounts are the accounts a person's chat works on, picked by the
// user or already used, read on each turn so a request can't change them. Nil
// unless there are several and the tenant has the feature. Alert, automation
// and other runs get nothing: nobody is there to answer the hint's question.
// With the visibility rule off nothing is read. A failed read loses the hint,
// not the turn.
func conversationAccounts(ctx *security.RequestContext, source ConversationSource, conversationId string) []string {
	if !config.Config.FeatureConversationTargetVisibilityEnabled || !IsUserConversationSource(source) {
		return nil
	}
	ids, err := conversationAccountTargets(conversationId)
	if err != nil {
		ctx.GetLogger().Warn("conversation: unable to read the conversation's accounts", "error", err)
		return nil
	}
	if len(ids) < 2 {
		return nil
	}
	if enabled, err := tenantConversationsEnabled(ctx.GetSecurityContext().GetTenantId()); err != nil || !enabled {
		return nil
	}
	return ids
}
