package core

import (
	"errors"
	"testing"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
)

const (
	selectedHome  = "11111111-1111-1111-1111-111111111111"
	selectedOther = "22222222-2222-2222-2222-222222222222"
)

func stubSelectedAccounts(t *testing.T, visibility bool, enabled func(string) (bool, error)) {
	t.Helper()
	prevFlag, prevEnabled := config.Config.FeatureConversationTargetVisibilityEnabled, tenantConversationsEnabled
	config.Config.FeatureConversationTargetVisibilityEnabled, tenantConversationsEnabled = visibility, enabled
	t.Cleanup(func() {
		config.Config.FeatureConversationTargetVisibilityEnabled, tenantConversationsEnabled = prevFlag, prevEnabled
	})
}

func selectionRequest(picked ...string) NBAgentRequest {
	return NBAgentRequest{AccountId: selectedHome, QueryConfig: toolcore.NBQueryConfig{SelectedAccounts: picked}}
}

func TestSelectedAccountsFor(t *testing.T) {
	on := func(string) (bool, error) { return true, nil }
	ctx := security.NewRequestContextForTenantAccountAdmin("tenant", "user", []string{selectedHome, selectedOther})

	t.Run("the conversation's account comes first, whatever the order picked", func(t *testing.T) {
		stubSelectedAccounts(t, true, on)
		assert.Equal(t, []string{selectedHome, selectedOther}, selectedAccountsFor(ctx, "tenant", selectionRequest(selectedOther, selectedHome, selectedOther)))
	})
	t.Run("one account is an ordinary conversation", func(t *testing.T) {
		stubSelectedAccounts(t, true, on)
		assert.Nil(t, selectedAccountsFor(ctx, "tenant", selectionRequest(selectedHome)))
	})
	t.Run("something that is not an account is dropped", func(t *testing.T) {
		stubSelectedAccounts(t, true, on)
		assert.Nil(t, selectedAccountsFor(ctx, "tenant", selectionRequest("k8s-prod")))
	})
	t.Run("an account the caller can't read is dropped", func(t *testing.T) {
		stubSelectedAccounts(t, true, on)
		assert.Nil(t, selectedAccountsFor(security.NewRequestContextForTenantAccountAdmin("tenant", "user", []string{selectedHome}), "tenant", selectionRequest(selectedOther)))
	})
	t.Run("the tenant flag off stores nothing", func(t *testing.T) {
		stubSelectedAccounts(t, true, func(string) (bool, error) { return false, nil })
		assert.Nil(t, selectedAccountsFor(ctx, "tenant", selectionRequest(selectedOther)))
	})
	t.Run("a failed flag read stores nothing", func(t *testing.T) {
		stubSelectedAccounts(t, true, func(string) (bool, error) { return false, errors.New("down") })
		assert.Nil(t, selectedAccountsFor(ctx, "tenant", selectionRequest(selectedOther)))
	})
	t.Run("the visibility rule off stores nothing", func(t *testing.T) {
		stubSelectedAccounts(t, false, on)
		assert.Nil(t, selectedAccountsFor(ctx, "tenant", selectionRequest(selectedOther)))
	})
}

func stubConversationAccounts(t *testing.T, ids []string, err error) *int {
	t.Helper()
	reads := 0
	prev := conversationAccountTargets
	conversationAccountTargets = func(string) ([]string, error) {
		reads++
		return ids, err
	}
	t.Cleanup(func() { conversationAccountTargets = prev })
	return &reads
}

func TestConversationAccounts(t *testing.T) {
	ctx := security.NewRequestContextForTenantAccountAdmin("tenant", "user", []string{selectedHome})
	on := func(string) (bool, error) { return true, nil }

	t.Run("the rule off never reads the targets", func(t *testing.T) {
		stubSelectedAccounts(t, false, on)
		reads := stubConversationAccounts(t, []string{selectedHome, selectedOther}, nil)
		assert.Nil(t, conversationAccounts(ctx, ConversationSourceUserInvestigation, "conversation"))
		assert.Zero(t, *reads)
	})
	t.Run("several accounts are returned", func(t *testing.T) {
		stubSelectedAccounts(t, true, on)
		stubConversationAccounts(t, []string{selectedHome, selectedOther}, nil)
		assert.Equal(t, []string{selectedHome, selectedOther}, conversationAccounts(ctx, ConversationSourceUserInvestigation, "conversation"))
	})
	t.Run("its own account alone is an ordinary conversation", func(t *testing.T) {
		stubSelectedAccounts(t, true, func(string) (bool, error) { t.Fatal("flag read for one account"); return false, nil })
		stubConversationAccounts(t, []string{selectedHome}, nil)
		assert.Nil(t, conversationAccounts(ctx, ConversationSourceUserInvestigation, "conversation"))
	})
	t.Run("the tenant flag off gives no hint", func(t *testing.T) {
		stubSelectedAccounts(t, true, func(string) (bool, error) { return false, nil })
		stubConversationAccounts(t, []string{selectedHome, selectedOther}, nil)
		assert.Nil(t, conversationAccounts(ctx, ConversationSourceUserInvestigation, "conversation"))
	})
	t.Run("an alert or automation run gets no hint and reads nothing", func(t *testing.T) {
		stubSelectedAccounts(t, true, on)
		reads := stubConversationAccounts(t, []string{selectedHome, selectedOther}, nil)
		for _, source := range []ConversationSource{ConversationSourceInvestigation, ConversationSourceAutomation, ConversationSourceInstantNotification, ""} {
			assert.Nil(t, conversationAccounts(ctx, source, "conversation"), source)
		}
		assert.Zero(t, *reads)
	})
	t.Run("a failed read keeps the turn going", func(t *testing.T) {
		stubSelectedAccounts(t, true, on)
		stubConversationAccounts(t, nil, errors.New("down"))
		assert.Nil(t, conversationAccounts(ctx, ConversationSourceUserInvestigation, "conversation"))
	})
}
