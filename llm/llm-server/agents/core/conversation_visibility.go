package core

import (
	"errors"
	"fmt"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

func init() {
	tools.ConversationVisibleTo = ConversationVisibleTo
}

// conversationVisibilityModule is the custom-role module that governs reading
// conversations.
const conversationVisibilityModule = "ai_conversations"

// conversationUnreadableTargetSQL is true when the conversation convIdExpr (a
// uuid expression) touched a target outside the accounts in $accountsArg, per
// llm_conversation_targets:
//   - a live (status 'active') account outside them, or
//   - an integration mapped to at least one live account, none of them among
//     them. An integration with no live account is tenant-level and readable.
//
// Same predicate as api-server's query.ConversationUnreadableTargetSQL.
func conversationUnreadableTargetSQL(convIdExpr string, accountsArg int) string {
	return fmt.Sprintf(
		"EXISTS (SELECT 1 FROM llm_conversation_targets lct WHERE lct.conversation_id = %[1]s AND ("+
			"(lct.kind = 'account' AND NOT (lct.target_id::text = ANY($%[2]d::text[]))"+
			" AND EXISTS (SELECT 1 FROM cloud_accounts lca WHERE lca.id = lct.target_id AND lca.status = 'active'))"+
			" OR (lct.kind = 'integration'"+
			" AND EXISTS (SELECT 1 FROM integrations_cloud_accounts lia JOIN cloud_accounts lca ON lca.id = lia.cloud_account_id AND lca.status = 'active' WHERE lia.integration_id = lct.target_id)"+
			" AND NOT EXISTS (SELECT 1 FROM integrations_cloud_accounts lia JOIN cloud_accounts lca ON lca.id = lia.cloud_account_id AND lca.status = 'active' WHERE lia.integration_id = lct.target_id AND lca.id::text = ANY($%[2]d::text[])))"+
			"))",
		convIdExpr, accountsArg,
	)
}

// conversationVisibilityClause is true when the reader sees the conversation:
// they own it ($userArg) or it touched nothing outside their accounts
// ($accountsArg). It is never NULL, so negating it is safe on a conversation
// with no owner.
func conversationVisibilityClause(convIdExpr, ownerExpr string, accountsArg, userArg int) string {
	return fmt.Sprintf("(($%[1]d::text <> '' AND %[2]s::text IS NOT DISTINCT FROM $%[1]d::text) OR NOT %[3]s)",
		userArg, ownerExpr, conversationUnreadableTargetSQL(convIdExpr, accountsArg))
}

// ConversationVisibility is what limits one reader's conversations. nil means
// nothing does.
type ConversationVisibility struct {
	accountIds []string
	userId     string
}

// ConversationVisibilityFor returns the limits on sc, nil while
// feature_conversation_target_visibility_enabled is off and for a tenant-wide
// reader, which every server-internal and background context is.
func ConversationVisibilityFor(sc *security.SecurityContext) *ConversationVisibility {
	if !config.Config.FeatureConversationTargetVisibilityEnabled {
		return nil
	}
	vis := &ConversationVisibility{accountIds: []string{}}
	if sc == nil {
		return vis
	}
	if sc.IsTenantWideReader(conversationVisibilityModule) {
		return nil
	}
	vis.userId = sc.GetUserId()
	// Kept non-nil: a nil slice binds as NULL, and ANY(NULL) is never false, so
	// it would hide nothing instead of everything the reader does not own.
	if ids := sc.ReadableAccountIds(conversationVisibilityModule); ids != nil {
		vis.accountIds = ids
	}
	return vis
}

// Clause renders the predicate for a list query and its args, bound from
// $firstArg on. convIdExpr is the conversation id as a uuid expression and
// ownerExpr the conversation's user_id.
func (v *ConversationVisibility) Clause(convIdExpr, ownerExpr string, firstArg int) (string, []any) {
	return conversationVisibilityClause(convIdExpr, ownerExpr, firstArg, firstArg+1), []any{pq.Array(v.accountIds), v.userId}
}

// IsConversationVisible reports whether vis leaves conversationId readable. A
// conversation that does not exist hides nothing: its callers report that themselves.
func (chat *ConversationDao) IsConversationVisible(conversationId string, vis *ConversationVisibility) (bool, error) {
	clause, args := vis.Clause("c.id", "c.user_id", 2)
	query := "SELECT NOT EXISTS (SELECT 1 FROM llm_conversations c WHERE c.id = $1::uuid AND NOT " + clause + ")"
	var visible bool
	if err := chat.dbManager.Db.Get(&visible, query, append([]any{conversationId}, args...)...); err != nil {
		return false, fmt.Errorf("history: failed to check conversation visibility: %w", err)
	}
	return visible, nil
}

// ConversationVisibleTo reports whether sc may see conversationId, on top of the
// caller's existing account checks. An id that is not a uuid is not visible.
func ConversationVisibleTo(sc *security.SecurityContext, conversationId string) (bool, error) {
	vis := ConversationVisibilityFor(sc)
	if vis == nil {
		return true, nil
	}
	if _, err := uuid.Parse(conversationId); err != nil {
		return false, nil
	}
	dao := GetConversationDao()
	if dao == nil {
		return false, errors.New("history: conversation dao is not initialized")
	}
	return dao.IsConversationVisible(conversationId, vis)
}

// RequireConversationVisible returns ErrConversationNotFound when sc may not see
// conversationId, so a hidden conversation answers like a wrong id.
func RequireConversationVisible(sc *security.SecurityContext, conversationId string) error {
	visible, err := ConversationVisibleTo(sc, conversationId)
	if err != nil {
		return err
	}
	if !visible {
		return ErrConversationNotFound
	}
	return nil
}
