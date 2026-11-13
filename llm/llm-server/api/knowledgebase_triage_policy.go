package api

import (
	"errors"
	"log/slog"

	"nudgebee/llm/common"
	"nudgebee/llm/knowledge"
	"nudgebee/llm/security"

	"github.com/gin-gonic/gin"
)

// The alert triage severity policy (#44040): knowledge bases mapped to the
// event_triage agent. api-server's triage reads the policy state here; the
// decision for each new alert is a chat turn of event_triage itself.

type kbTriagePolicyStateRequest struct {
	AccountId string `json:"account_id"`
}

// kbTriagePolicyState is what triage needs to decide whether to call at all, and
// whether a stored decision is still current.
type kbTriagePolicyState struct {
	HasPolicy      bool     `json:"has_policy"`
	PolicyVersion  string   `json:"policy_version,omitempty"`
	Chars          int      `json:"chars"`
	MaxChars       int      `json:"max_chars"`
	KnowledgeBases []string `json:"knowledge_bases"`
}

// kbReadTriagePolicyAllowed is read access to the account's knowledge, which is
// what api-server's tenant-admin context and an account reader both have.
func kbReadTriagePolicyAllowed(context *security.RequestContext, accountId string) bool {
	if context == nil || context.GetSecurityContext() == nil {
		return false
	}
	return context.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeRead) ||
		granted(context.GetSecurityContext(), accountId, moduleAiKbs, "Read", "Write")
}

func kbGetTriagePolicyState(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbTriagePolicyStateRequest
	if err := common.DecodeMapToStruct(payload, &request); err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if request.AccountId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id is required")}))
		return
	}
	if !kbReadTriagePolicyAllowed(context, request.AccountId) {
		c.JSON(403, BuildApiResponse(nil, []error{common.Error{Message: errorKBUserAccessMessage}}))
		return
	}
	policy, err := knowledge.LoadTriagePolicy(context.GetContext(), request.AccountId)
	if err != nil {
		slog.Error("kb: failed to read triage policy", "error", err, "account_id", request.AccountId)
		c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	names := make([]string, 0, len(policy.Docs))
	for _, d := range policy.Docs {
		names = append(names, d.Name)
	}
	c.JSON(200, BuildApiResponse(kbTriagePolicyState{
		HasPolicy:      !policy.Empty(),
		PolicyVersion:  policy.Version,
		Chars:          policy.Chars(),
		MaxChars:       knowledge.TriagePolicyMaxChars,
		KnowledgeBases: names,
	}, nil))
}
