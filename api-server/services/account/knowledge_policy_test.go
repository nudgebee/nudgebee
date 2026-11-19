package account

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"nudgebee/services/security"
	"testing"
)

func TestKnowledgePolicyAttribute(t *testing.T) {
	admin := security.NewSecurityContextForSuperAdmin()
	denied := security.NewSecurityContextForAuditRelay("tenant", "user")
	for _, value := range []string{"auto", "always", "llm_only", "disabled"} {
		attr := AccountAttr{CloudAccountId: "account", Name: "knowledge_policy", Value: value}
		require.NoError(t, validateKnowledgePolicyAttribute(admin, attr))
		require.Error(t, validateKnowledgePolicyAttribute(denied, attr))
	}
	for _, value := range []string{"", "unknown", "AUTO", " auto "} {
		require.ErrorContains(t, validateKnowledgePolicyAttribute(admin, AccountAttr{CloudAccountId: "account", Name: "knowledge_policy", Value: value}), "invalid knowledge_policy")
	}
	require.NoError(t, validateKnowledgePolicyAttribute(denied, AccountAttr{Name: "unrelated", Value: "anything"}))
}

func TestKnowledgePolicyAccountAdminScope(t *testing.T) {
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"tenant", "AccountIds":["a","b","c"], "Roles":["account_admin","k8s_namespace_admin","account_admin_readonly"], "ScopedEntityIds":{"account_admin":["a"],"k8s_namespace_admin":["b"],"account_admin_readonly":["c"]}}`), &sc))
	require.NoError(t, validateKnowledgePolicyAttribute(&sc, AccountAttr{CloudAccountId: "a", Name: "knowledge_policy", Value: "disabled"}))
	for _, id := range []string{"b", "c", "outside"} {
		require.Error(t, validateKnowledgePolicyAttribute(&sc, AccountAttr{CloudAccountId: id, Name: "knowledge_policy", Value: "disabled"}))
	}
}

func TestMaxReplicasAttribute(t *testing.T) {
	admin := security.NewSecurityContextForSuperAdmin()
	denied := security.NewSecurityContextForAuditRelay("tenant", "user")
	for _, value := range []string{"", "1", "10", "10000"} {
		attr := AccountAttr{CloudAccountId: "account", Name: "max_replicas", Value: value}
		require.NoError(t, validateMaxReplicasAttribute(admin, attr))
		require.Error(t, validateMaxReplicasAttribute(denied, attr), "only an admin sets or clears the limit")
	}
	for _, value := range []string{"0", "-1", "2.5", "ten", " 10", "10001"} {
		require.ErrorContains(t, validateMaxReplicasAttribute(admin, AccountAttr{CloudAccountId: "account", Name: "max_replicas", Value: value}), "invalid max_replicas")
	}
	require.NoError(t, validateMaxReplicasAttribute(denied, AccountAttr{Name: "unrelated", Value: "anything"}))

	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"tenant", "AccountIds":["a","c"], "Roles":["account_admin","account_admin_readonly"], "ScopedEntityIds":{"account_admin":["a"],"account_admin_readonly":["c"]}}`), &sc))
	require.NoError(t, validateMaxReplicasAttribute(&sc, AccountAttr{CloudAccountId: "a", Name: "max_replicas", Value: "10"}))
	require.Error(t, validateMaxReplicasAttribute(&sc, AccountAttr{CloudAccountId: "c", Name: "max_replicas", Value: "10"}))
}
