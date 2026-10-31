package query

import (
	"fmt"
	"testing"

	"nudgebee/services/config"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
)

func setConversationTargetVisibility(t *testing.T, on bool) {
	t.Helper()
	prev := config.Config.FeatureConversationTargetVisibilityEnabled
	config.Config.FeatureConversationTargetVisibilityEnabled = on
	t.Cleanup(func() { config.Config.FeatureConversationTargetVisibilityEnabled = prev })
}

func quoteForTest(v any) string { return (&postgresDialect{}).QuoteLiteral(v) }

func TestConversationTargetScope_QuotesIdsAndExemptsOwner(t *testing.T) {
	scope := conversationTargetScope("x.id::uuid", "x.user_id")

	predicate := scope([]string{"acctA", "a' OR '1'='1"}, "u1", quoteForTest)

	assert.Contains(t, predicate, "(x.user_id::text = 'u1' OR NOT EXISTS (SELECT 1 FROM llm_conversation_targets lct WHERE lct.conversation_id = x.id::uuid")
	assert.Contains(t, predicate, "lct.target_id::text IN ('acctA', 'a'' OR ''1''=''1')")
	assert.Contains(t, predicate, "lca.id::text IN ('acctA', 'a'' OR ''1''=''1')")
	assert.Contains(t, predicate, "lca.status = 'active'")
}

func TestConversationTargetScope_NoOwnerClauseWithoutUserOrColumn(t *testing.T) {
	withoutUser := conversationTargetScope("x.id::uuid", "x.user_id")([]string{"acctA"}, "", quoteForTest)
	withoutColumn := conversationTargetScope("x.id::uuid", "")([]string{"acctA"}, "u1", quoteForTest)

	for _, p := range []string{withoutUser, withoutColumn} {
		assert.NotContains(t, p, "user_id")
		assert.Contains(t, p, "NOT EXISTS (SELECT 1 FROM llm_conversation_targets")
	}
}

func TestConversationTargetScope_NoAccountsSeesNothing(t *testing.T) {
	assert.Equal(t, "FALSE", conversationTargetScope("x.id::uuid", "x.user_id")(nil, "u1", quoteForTest))
	setConversationTargetVisibility(t, true)
	assert.Equal(t, "FALSE", withExtraAccountScope("", table_metadata["llm_conversation_list_v2"], nil, "u1"))
}

func conversationListRequest() QueryRequest {
	return QueryRequest{Table: "llm_conversation_list_v2", Columns: fromStringColsToQueryCols([]string{"id"}), Limit: 10}
}

func accountAdminCtx(t *testing.T) *security.RequestContext {
	return scopedCtx(t, fmt.Sprintf(`{"TenantId":"t1","UserId":"u1","Roles":[%[1]q],"AccountIds":["acctA","acctB"],"ScopedEntityIds":{%[1]q:["acctA"]}}`, security.AUTH_ACCOUNT_ADMIN_ROLE))
}

func TestConversationTargetScope_FlagOffLeavesQueryUnchanged(t *testing.T) {
	setConversationTargetVisibility(t, false)

	sql, resp := captureRulesSQL(t, accountAdminCtx(t), conversationListRequest())

	assert.Empty(t, resp.Errors)
	assert.Contains(t, sql, "account_id")
	assert.NotContains(t, sql, "llm_conversation_targets")
}

func TestConversationTargetScope_FlagOnAccountReaderGetsBothRestrictions(t *testing.T) {
	setConversationTargetVisibility(t, true)

	sql, resp := captureRulesSQL(t, accountAdminCtx(t), conversationListRequest())

	assert.Empty(t, resp.Errors)
	assert.Contains(t, sql, "account_id IN ('acctA')", "the home-account restriction stays")
	assert.Contains(t, sql, "(llm_list_conversations.user_id::text = 'u1' OR NOT EXISTS (SELECT 1 FROM llm_conversation_targets")
	assert.NotContains(t, sql, "'acctB'")
}

func TestConversationTargetScope_FlagOnScopedGrantUsesGrantedAccounts(t *testing.T) {
	setConversationTargetVisibility(t, true)
	ctx := scopedCtx(t, `{"TenantId":"t1","UserId":"u1","Roles":[],"AccountIds":["acctA","acctB"],
		"ScopedCustomPermissions":{"acctA":{"ai_conversations:Read":true}}}`)

	sql, resp := captureRulesSQL(t, ctx, conversationListRequest())

	assert.Empty(t, resp.Errors)
	assert.Contains(t, sql, "lct.target_id::text IN ('acctA')")
	assert.NotContains(t, sql, "'acctB'")
}

func TestConversationTargetScope_FlagOnGroupingsScopedInInnerQuery(t *testing.T) {
	setConversationTargetVisibility(t, true)

	sql, resp := captureRulesSQL(t, accountAdminCtx(t), QueryRequest{Table: "llm_conversation_groupings_v2", Limit: 10})

	assert.Empty(t, resp.Errors)
	assert.Contains(t, sql, "lct.conversation_id = llm_conversation_groupings_v2.id::uuid")
	assert.Contains(t, sql, "(SELECT lco.user_id FROM llm_conversations lco WHERE lco.id = llm_conversation_groupings_v2.id::uuid)::text = 'u1'")
}

func TestConversationTargetScope_FlagOnTenantAdminIsNotRestricted(t *testing.T) {
	setConversationTargetVisibility(t, true)
	ctx := scopedCtx(t, fmt.Sprintf(`{"TenantId":"t1","UserId":"u1","Roles":[%q]}`, security.AUTH_TENANT_ADMIN_ROLE))

	sql, resp := captureRulesSQL(t, ctx, conversationListRequest())

	assert.Empty(t, resp.Errors)
	assert.NotContains(t, sql, "llm_conversation_targets")
}
