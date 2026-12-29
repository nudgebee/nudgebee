package account

import (
	"fmt"
	"nudgebee/services/common"
	"nudgebee/services/security"
	"strconv"
)

// Reuse the existing account attribute action while validating the runtime enum.
// Other attributes retain their existing contract.
func validateKnowledgePolicyAttribute(sc *security.SecurityContext, attr AccountAttr) error {
	if attr.Name != "knowledge_policy" {
		return nil
	}
	if !sc.HasAccountAccess(attr.CloudAccountId, security.SecurityAccessTypeUpdate) ||
		(!sc.IsSuperAdmin() && !sc.IsTenantAdmin() && !sc.HasScopedRole(security.AUTH_ACCOUNT_ADMIN_ROLE, attr.CloudAccountId)) {
		return common.ErrorUnauthorized("Not Allowed")
	}
	switch attr.Value {
	case "auto", "always", "llm_only", "disabled":
		return nil
	default:
		return fmt.Errorf("invalid knowledge_policy: expected auto, always, llm_only, or disabled")
	}
}

// maxReplicasAttr is the account's replica limit: llm-server refuses a scale
// above it before asking for approval (agents/core write_target.go). Blank
// clears it. Only an admin may set it, so the person asking for a scale cannot
// lift their own limit.
const maxReplicasAttr = "max_replicas"

func validateMaxReplicasAttribute(sc *security.SecurityContext, attr AccountAttr) error {
	if attr.Name != maxReplicasAttr {
		return nil
	}
	if !sc.HasAccountAccess(attr.CloudAccountId, security.SecurityAccessTypeUpdate) ||
		(!sc.IsSuperAdmin() && !sc.IsTenantAdmin() && !sc.HasScopedRole(security.AUTH_ACCOUNT_ADMIN_ROLE, attr.CloudAccountId)) {
		return common.ErrorUnauthorized("Not Allowed")
	}
	if attr.Value == "" {
		return nil
	}
	if n, err := strconv.Atoi(attr.Value); err != nil || n < 1 || n > 10000 || strconv.Itoa(n) != attr.Value {
		return fmt.Errorf("invalid max_replicas: expected a whole number from 1 to 10000, or blank for no limit")
	}
	return nil
}
