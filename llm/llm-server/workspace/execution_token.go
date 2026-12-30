package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	// AudienceWorkspacePod labels a pod's own token when it is presented to
	// llm-server, which refuses it. Pods created before the token became
	// random bytes still carry a JWT with this audience.
	AudienceWorkspacePod = "workspace-pod"
	// AudienceWorkspaceExecute marks a per-command execution token. The shim
	// sends it to /api/v1/workspace/execute, which authorizes the call as the
	// user in its grants.
	AudienceWorkspaceExecute = "workspace-execute"

	// ENV_NB_TARGET_ACCOUNT_ID asks ExecuteCommand to bind the command's
	// execution token to another connected account (a per-call cluster). It is
	// consumed by ExecuteCommand and never reaches the pod.
	ENV_NB_TARGET_ACCOUNT_ID = "NB_TARGET_ACCOUNT_ID"

	// executionTokenGrace keeps a token valid a little past the HTTP timeout
	// of the call that carries its command, so the command's last shim call
	// is never rejected as expired.
	executionTokenGrace = 30 * time.Second
)

// ExecutionToken signs a short-lived token for one command in the workspace
// of workspaceAccount, carrying the caller's grants. A non-empty
// targetAccount binds the token to that account, which the caller must be
// able to read. A non-empty conversationId names the conversation the command
// runs for, so the proxy can record the targets it reaches.
func ExecutionToken(ctx *security.RequestContext, workspaceAccount, targetAccount, conversationId string, ttl time.Duration) (string, error) {
	return executionToken(ctx, workspaceAccount, targetAccount, conversationId, ttl, nil)
}

// executionToken is ExecutionToken, optionally bound to a GitHub/GitLab
// integration for the SCM proxy.
func executionToken(ctx *security.RequestContext, workspaceAccount, targetAccount, conversationId string, ttl time.Duration, scm *ScmClaims) (string, error) {
	tenantId, err := security.GetTenantIdFromAccountId(workspaceAccount)
	if err != nil {
		return "", fmt.Errorf("execution token: tenant lookup: %w", err)
	}
	var sc *security.SecurityContext
	if ctx != nil {
		sc = ctx.GetSecurityContext()
	}
	if targetAccount != "" && (sc == nil || !security.ToolPathTargetReadable(ctx, targetAccount)) {
		return "", fmt.Errorf("target cluster access denied")
	}
	grants, err := security.WorkspaceGrantsFor(sc, tenantId)
	if err != nil {
		return "", fmt.Errorf("execution token: %w", err)
	}
	grants.GrantScoped = security.IsGrantScopedRun(ctx)
	now := time.Now()
	claims := WorkspaceTokenClaims{
		AccountId:       workspaceAccount,
		TenantId:        tenantId,
		TargetAccountId: targetAccount,
		ConversationId:  conversationId,
		Grants:          &grants,
		ReadOnly:        security.IsReadOnlyRun(ctx),
		Scm:             scm,
		RegisteredClaims: jwt.RegisteredClaims{
			Audience:  jwt.ClaimStrings{AudienceWorkspaceExecute},
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			IssuedAt:  jwt.NewNumericDate(now),
			Issuer:    "llm-server",
		},
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(config.Config.LlmServerJwtSecret))
	if err != nil {
		return "", fmt.Errorf("execution token: sign: %w", err)
	}
	return token, nil
}

// commandEnv returns the env for one command attempt without changing the
// caller's map, so a retry after workspace recovery gets a fresh token. The
// execution token is always minted here: callers cannot supply their own.
func (w *workspaceManager) commandEnv(ctx *security.RequestContext, accountId, conversationId string, env map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(env)+3)
	maps.Copy(out, env)
	target := out[ENV_NB_TARGET_ACCOUNT_ID]
	delete(out, ENV_NB_TARGET_ACCOUNT_ID)
	delete(out, ENV_NB_NBCTL_REPORT)
	scm, err := takeScmClaims(out)
	if err != nil {
		return nil, err
	}
	out["nb_account_id"] = accountId
	if ctx != nil && ctx.GetSecurityContext() != nil {
		out["nb_tenant_id"] = ctx.GetSecurityContext().GetTenantId()
	}
	token, err := executionToken(ctx, accountId, target, conversationId, w.httpClient.Timeout+executionTokenGrace, scm)
	if err != nil {
		return nil, fmt.Errorf("workspace: %w", err)
	}
	out[ENV_NB_WORKSPACE_TOKEN] = token
	if scm != nil {
		addScmEnv(out, scm, token)
	}
	if config.Config.LlmServerWorkspaceNbctlEnabled {
		addNbctlEnv(out, token, accountId, target)
	}
	return out, nil
}

// addNbctlEnv points nbctl at llm-server's workspace proxy for this command,
// authenticated with the command's execution token, reading the bound target
// account if there is one, else the workspace account. Only the metrics and
// logs command groups are shown.
func addNbctlEnv(env map[string]string, token, accountId, target string) {
	dataAccount := accountId
	if target != "" {
		dataAccount = target
	}
	env["NUDGEBEE_ENDPOINT"] = strings.TrimRight(config.Config.LlmServerUrl, "/") + "/api/v1/workspace/nbctl"
	env["NUDGEBEE_API_KEY"] = token
	env["NUDGEBEE_ACCOUNT_ID"] = dataAccount
	env["NUDGEBEE_ENABLED_COMMANDS"] = "metrics,logs"
	// Wait just past the proxy's 50s request timeout, so a slow query ends in
	// the proxy's own message rather than nbctl's 30s default, whose error
	// shows the proxy URL; the command itself is killed at 58s.
	env["NUDGEBEE_HTTP_TIMEOUT"] = "52s"
}

// newPodToken returns the secret a workspace pod uses to check that calls
// come from llm-server: 32 random bytes, hex encoded.
func newPodToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("pod token: %w", err)
	}
	return hex.EncodeToString(b), nil
}
