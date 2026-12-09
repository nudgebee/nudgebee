package query

import (
	"fmt"
	"strings"
)

// ConversationUnreadableTargetSQL returns a predicate that is true when the
// conversation convIdExpr (a uuid expression) touched a target the reader
// cannot read, per llm_conversation_targets:
//   - a live (status 'active') account outside the reader's accounts, or
//   - an integration mapped to at least one live account, none of which is
//     the reader's. An integration with no live account is tenant-level and
//     readable.
//
// Deleted or inactive accounts are ignored. inA(col) must render "col (a uuid)
// is one of the reader's accounts" from server-built values only.
func ConversationUnreadableTargetSQL(convIdExpr string, inA func(col string) string) string {
	return fmt.Sprintf(
		"EXISTS (SELECT 1 FROM llm_conversation_targets lct WHERE lct.conversation_id = %[1]s AND ("+
			"(lct.kind = 'account' AND NOT (%[2]s)"+
			" AND EXISTS (SELECT 1 FROM cloud_accounts lca WHERE lca.id = lct.target_id AND lca.status = 'active'))"+
			" OR (lct.kind = 'integration'"+
			" AND EXISTS (SELECT 1 FROM integrations_cloud_accounts lia JOIN cloud_accounts lca ON lca.id = lia.cloud_account_id AND lca.status = 'active' WHERE lia.integration_id = lct.target_id)"+
			" AND NOT EXISTS (SELECT 1 FROM integrations_cloud_accounts lia JOIN cloud_accounts lca ON lca.id = lia.cloud_account_id AND lca.status = 'active' WHERE lia.integration_id = lct.target_id AND %[3]s))"+
			"))",
		convIdExpr, inA("lct.target_id"), inA("lca.id"),
	)
}

// conversationTargetScope returns the ExtraAccountScope for a conversation
// table. convIdExpr is the conversation id as a uuid expression; userIdExpr is
// the conversation owner's user id (compared as text), or "" when the table
// cannot reference it, in which case the owner exemption is omitted.
//
// A reader sees a conversation when they own it, or when it touched nothing
// they cannot read. No accounts means no rows.
func conversationTargetScope(convIdExpr, userIdExpr string) func(accountIds []string, userId string, quote func(any) string) string {
	return func(accountIds []string, userId string, quote func(any) string) string {
		if len(accountIds) == 0 {
			return "FALSE"
		}
		quoted := make([]string, 0, len(accountIds))
		for _, id := range accountIds {
			quoted = append(quoted, quote(id))
		}
		in := strings.Join(quoted, ", ")
		predicate := "NOT " + ConversationUnreadableTargetSQL(convIdExpr, func(col string) string {
			return col + "::text IN (" + in + ")"
		})
		if userId == "" || userIdExpr == "" {
			return predicate
		}
		return fmt.Sprintf("(%s::text = %s OR %s)", userIdExpr, quote(userId), predicate)
	}
}

// conversationOwnerOf is the owner user id of conversation convIdExpr, for
// tables whose row does not carry the conversation's user_id.
func conversationOwnerOf(convIdExpr string) string {
	return "(SELECT lco.user_id FROM llm_conversations lco WHERE lco.id = " + convIdExpr + ")"
}

// feedbackConversationId is llm_conversation_feedback.conversation_id (text) as
// a uuid, NULL when it is not one, so the cast cannot fail the query.
const feedbackConversationId = "(CASE WHEN llm_conversation_feedback.conversation_id ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN llm_conversation_feedback.conversation_id::uuid END)"
