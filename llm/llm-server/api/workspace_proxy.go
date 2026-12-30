package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	agentcore "nudgebee/llm/agents/core"
	"nudgebee/llm/audit"
	"nudgebee/llm/cloud"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/security/egressfilter"
	"nudgebee/llm/tools"
	"nudgebee/llm/tools/core"
	"nudgebee/llm/workspace"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// newWorkspaceManager is the constructor used by workspace file handlers.
// It's a package-level var so tests can swap in a fake WorkspaceManager.
var newWorkspaceManager = workspace.NewWorkspaceManager

type WorkspaceExecuteRequest struct {
	AccountId  string         `json:"account_id" binding:"required"`
	Tool       string         `json:"tool" binding:"required"`
	Command    string         `json:"command"`
	Arguments  map[string]any `json:"arguments"`
	ConfigName string         `json:"config_name"`
	TargetName string         `json:"target_name"`
}

type WorkspaceListFilesRequest struct {
	AccountId      string `json:"account_id" binding:"required"`
	Path           string `json:"path"`
	ConversationId string `json:"conversation_id"`
}

type WorkspaceGetFileRequest struct {
	AccountId      string `json:"account_id" binding:"required"`
	Path           string `json:"path" binding:"required"`
	ConversationId string `json:"conversation_id"`
}

type WorkspaceDeleteFileRequest struct {
	AccountId      string `json:"account_id" binding:"required"`
	Path           string `json:"path" binding:"required"`
	ConversationId string `json:"conversation_id"`
}

type WorkspaceBatchReadFileRequest struct {
	AccountId      string   `json:"account_id" binding:"required"`
	Paths          []string `json:"paths" binding:"required"`
	ConversationId string   `json:"conversation_id"`
}

type WorkspaceSaveFileRequest struct {
	AccountId      string `json:"account_id" binding:"required"`
	Path           string `json:"path" binding:"required"`
	Content        string `json:"content"`
	ConversationId string `json:"conversation_id"`
}

func handleWorkspaceApis(r *gin.Engine, tracer trace.Tracer, meter metric.Meter) {
	group := r.Group("/api/v1/workspace")

	// Unified Files API (Handles all RPC Actions: list, get, save, delete, batch-read)
	group.POST("/files", func(c *gin.Context) { handleWorkspaceFiles(c, tracer, meter) })

	// Tool Execution
	group.POST("/execute", func(c *gin.Context) { handleWorkspaceExecute(c, tracer, meter) })

	// nbctl in the workspace (NUDGEBEE_ENDPOINT=<llm-server>/api/v1/workspace/nbctl)
	group.POST("/nbctl/api/graphql", func(c *gin.Context) { handleWorkspaceNbctlGraphQL(c, tracer, meter) })
}

func handleWorkspaceFiles(c *gin.Context, tracer trace.Tracer, meter metric.Meter) {
	payload, ctx, actionName, err := extractWorkspacePayloadAndContext(c, tracer, meter)
	if err != nil {
		c.JSON(http.StatusUnauthorized, common.ErrorActionBadRequest(err.Error()))
		return
	}

	// A workspace token's own conversation is the run that holds the token. A
	// gateway action already runs as the person (extractWorkspacePayloadAndContext).
	if conversationId, _ := payload["conversation_id"].(string); conversationId != "" && conversationId != c.GetString("workspace_conversation_id") {
		if err := agentcore.RequireConversationVisible(ctx.GetSecurityContext(), conversationId); err != nil {
			if errors.Is(err, agentcore.ErrConversationNotFound) {
				c.JSON(http.StatusNotFound, common.ErrorActionBadRequest(err.Error()))
			} else {
				c.JSON(http.StatusInternalServerError, common.ErrorActionInternal(err.Error()))
			}
			return
		}
	}

	switch actionName {
	case "ai_list_workspace_files":
		handleWorkspaceListFilesWithPayload(c, payload, ctx)
	case "ai_get_workspace_file":
		handleWorkspaceGetFileWithPayload(c, payload, ctx)
	case "ai_save_workspace_file":
		handleWorkspaceSaveFileWithPayload(c, payload, ctx)
	case "ai_delete_workspace_file":
		handleWorkspaceDeleteFileWithPayload(c, payload, ctx)
	case "ai_batch_read_workspace_files":
		handleWorkspaceBatchReadFileWithPayload(c, payload, ctx)
	default:
		c.JSON(http.StatusBadRequest, common.ErrorActionBadRequest(fmt.Sprintf("unsupported action: %s", actionName)))
	}
}

// workspaceServiceToken reports whether the request carries the service token
// (LLM_SERVER_TOKEN) and whether it matches. The middleware lets every
// /api/v1/workspace/ request through and workspace pods can reach this port,
// so this is the only service-token check these routes get. With no token
// configured nothing matches: fail closed.
func workspaceServiceToken(c *gin.Context) (presented, valid bool) {
	header := c.Request.Header.Get(config.Config.LlmServerTokenHeader)
	if header == "" {
		return false, false
	}
	return true, ServiceTokenMatches(header)
}

// ServiceTokenMatches compares a presented token to LLM_SERVER_TOKEN in
// constant time. SHA-256 digests keep both sides 32 bytes so the compare
// can't reveal the token's length. False when no token is configured.
func ServiceTokenMatches(presented string) bool {
	token := config.Config.LlmServerToken
	if token == "" {
		return false
	}
	got, want := sha256.Sum256([]byte(presented)), sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

// extractWorkspacePayloadAndContext authenticates a workspace request:
//   - An RPC action (body has action.name, sent by the app gateway) must carry
//     the service token; its identity then comes from the gateway's headers
//     and session_variables. Those are caller-supplied, so they are trusted
//     only after the token check.
//   - The service token without an action is refused: it used to run as the
//     server with no tenant, so the relay could not check which tenant the
//     tool acted for, and nothing calls it.
//   - Everything else must carry a workspace execution JWT.
func extractWorkspacePayloadAndContext(c *gin.Context, tracer trace.Tracer, meter metric.Meter) (map[string]any, *security.RequestContext, string, error) {
	presented, valid := workspaceServiceToken(c)
	if presented && !valid {
		return nil, nil, "", errors.New("invalid " + config.Config.LlmServerTokenHeader)
	}

	requestMap := make(map[string]any)
	if err := c.ShouldBindJSON(&requestMap); err != nil {
		return nil, nil, "", err
	}

	var actionRequest ActionRequest
	_ = common.DecodeMapToStruct(requestMap, &actionRequest)

	var ctx *security.RequestContext
	var err error
	payload := requestMap
	actionName := actionRequest.Action.Name

	switch {
	case actionName != "":
		if !valid {
			slog.Warn("workspace: refused an RPC action without the service token", "route", c.FullPath(), "action", actionName)
			if config.Config.LlmServerToken == "" {
				return nil, nil, "", errors.New("workspace actions are disabled until LLM_SERVER_TOKEN is configured")
			}
			return nil, nil, "", errors.New("missing " + config.Config.LlmServerTokenHeader)
		}
		ctx, err = BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		payload = actionRequest.Input
		if rawRequest, ok := payload["request"]; ok {
			if castedRequest, castOk := rawRequest.(map[string]any); castOk {
				payload = castedRequest
			}
		}
	case valid:
		slog.Warn("workspace: refused a service-token request without an action", "route", c.FullPath())
		return nil, nil, "", errors.New("a service-token request must name an action")
	default:
		accountId, _ := requestMap["account_id"].(string)
		ctx, err = authorizeWorkspaceRequest(c, accountId, tracer, meter)
	}

	if err != nil {
		return nil, nil, "", err
	}

	accountId, _ := payload["account_id"].(string)
	if accountId != "" && !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeRead) &&
		!granted(ctx.GetSecurityContext(), accountId, moduleAiMisc, "Read", "Write") {
		return nil, nil, "", errors.New(errorUserAccessMessage)
	}

	return payload, ctx, actionName, nil
}

func authorizeWorkspaceRequest(c *gin.Context, requestedAccountId string, tracer trace.Tracer, meter metric.Meter) (*security.RequestContext, error) {
	tokenString := c.GetHeader("X-Workspace-Token")
	if tokenString == "" {
		return nil, fmt.Errorf("missing authentication token")
	}

	token, err := jwt.ParseWithClaims(tokenString, &workspace.WorkspaceTokenClaims{}, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return []byte(config.Config.LlmServerJwtSecret), nil
	})

	if err != nil {
		return nil, fmt.Errorf("invalid or expired token: %w", err)
	}

	tenantId, err := security.GetTenantIdFromAccountId(requestedAccountId)
	if err != nil {
		return nil, fmt.Errorf("invalid account id")
	}

	claims, ok := token.Claims.(*workspace.WorkspaceTokenClaims)
	if !ok || !token.Valid {
		return nil, fmt.Errorf("invalid token claims")
	}
	if !slices.Contains(claims.Audience, workspace.AudienceWorkspaceExecute) {
		// A pod's own token (a JWT on pods created before it became random
		// bytes). It never authorizes anything here: requests must carry the
		// execution token issued for the user's command or analysis. Checked
		// before the account match so every use of it is counted.
		recordWorkspaceAuth(c.Request.Context(), c.FullPath(), workspace.AudienceWorkspacePod)
		slog.Warn("workspace: refused the pod token", "route", c.FullPath(), "account_id", requestedAccountId)
		return nil, fmt.Errorf("workspace pod tokens are not accepted; use the execution token issued for this command")
	}
	if claims.AccountId != requestedAccountId {
		return nil, fmt.Errorf("token does not match account")
	}
	if claims.TenantId != "" && claims.TenantId != tenantId {
		return nil, fmt.Errorf("token does not match tenant")
	}

	if claims.Grants == nil {
		return nil, fmt.Errorf("invalid token claims")
	}
	recordWorkspaceAuth(c.Request.Context(), c.FullPath(), workspace.AudienceWorkspaceExecute)
	if claims.TenantId == "" {
		return nil, fmt.Errorf("token does not match tenant")
	}
	sc, err := security.NewSecurityContextFromWorkspaceGrants(tenantId, *claims.Grants)
	if err != nil {
		return nil, fmt.Errorf("invalid token grants: %w", err)
	}
	ctx := security.NewRequestContext(c.Request.Context(), sc, slog.Default(), tracer, meter)
	if claims.Grants.GrantScoped {
		ctx = security.WithGrantScopedRun(ctx)
	}
	if claims.ReadOnly {
		ctx = security.WithReadOnlyRun(ctx)
	}
	if claims.TargetAccountId != "" && !security.ToolPathTargetReadable(ctx, claims.TargetAccountId) {
		return nil, fmt.Errorf("token does not permit its target")
	}
	if claims.TargetAccountId != "" {
		c.Set("workspace_allowed_target", claims.TargetAccountId)
	}
	if claims.ConversationId != "" {
		c.Set("workspace_conversation_id", claims.ConversationId)
	}
	return ctx, nil
}

func handleWorkspaceListFilesWithPayload(c *gin.Context, payload map[string]any, ctx *security.RequestContext) {
	var req WorkspaceListFilesRequest
	_ = common.DecodeMapToStruct(payload, &req)

	files, err := newWorkspaceManager().ListFiles(ctx, req.AccountId, req.ConversationId, req.Path)
	if err != nil {
		c.JSON(http.StatusInternalServerError, common.ErrorActionInternal(err.Error()))
		return
	}
	c.JSON(http.StatusOK, gin.H{"files": files})
}

func handleWorkspaceGetFileWithPayload(c *gin.Context, payload map[string]any, ctx *security.RequestContext) {
	var req WorkspaceGetFileRequest
	_ = common.DecodeMapToStruct(payload, &req)

	reader, err := newWorkspaceManager().ReadFileStream(ctx, req.AccountId, req.ConversationId, req.Path)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not found") || strings.Contains(err.Error(), "404") {
			c.JSON(http.StatusNotFound, common.ErrorActionBadRequest("File not found"))
		} else {
			c.JSON(http.StatusInternalServerError, common.ErrorActionInternal(err.Error()))
		}
		return
	}
	defer func() { _ = reader.Close() }()

	content, status, errMsg := readWorkspaceFileForDownload(reader, workspaceFileMaxDownloadBytes())
	if status != http.StatusOK {
		ctx.GetLogger().Warn("workspace: get file rejected",
			"status", status, "path", req.Path, "error", errMsg)
		if status >= http.StatusInternalServerError {
			c.JSON(status, common.ErrorActionInternal("failed to read workspace file"))
		} else {
			c.JSON(status, common.ErrorActionBadRequest(errMsg))
		}
		return
	}

	// The RPC action `ai_get_workspace_file` returns `jsonb`, so the webhook
	// response MUST be a valid JSON value. Return the file content as a JSON
	// string — the frontend handles the string case and builds the download
	// blob itself (see ReferencesModal.handleDownloadFile).
	//
	// NOTE: this endpoint is text-only. Binary content is rejected upstream by
	// readWorkspaceFileForDownload because json.Marshal coerces strings to
	// valid UTF-8 and would silently corrupt non-UTF-8 bytes.
	c.JSON(http.StatusOK, content)
}

// workspaceFileMaxDownloadBytes returns the configured cap for the
// ai_get_workspace_file handler, falling back to 5 MiB if the config value is
// missing or non-positive. Isolated so tests can reason about it.
func workspaceFileMaxDownloadBytes() int64 {
	const fallback int64 = 5 * 1024 * 1024
	if v := config.Config.LlmServerWorkspaceFileMaxDownloadBytes; v > 0 {
		return int64(v)
	}
	return fallback
}

// readWorkspaceFileForDownload drains a workspace file reader into a string
// suitable for returning from the ai_get_workspace_file RPC action. It
// enforces two invariants that the RPC path requires:
//
//  1. Peak memory is bounded: the reader is wrapped in io.LimitReader with
//     maxBytes+1 so an overrun is detectable instead of silently truncating.
//     Files larger than maxBytes are rejected with 413.
//  2. The content is valid UTF-8: json.Marshal would otherwise replace
//     invalid bytes with U+FFFD and silently corrupt the file. Binary
//     content is rejected with 415.
//
// On success the returned status is http.StatusOK, content holds the file
// bytes as a string, and errMsg is empty. On failure content is empty and
// errMsg is a human-readable reason safe to surface to the caller.
func readWorkspaceFileForDownload(reader io.Reader, maxBytes int64) (content string, status int, errMsg string) {
	limited := io.LimitReader(reader, maxBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return "", http.StatusInternalServerError, fmt.Sprintf("failed to read file: %v", err)
	}
	if int64(len(raw)) > maxBytes {
		return "", http.StatusRequestEntityTooLarge, fmt.Sprintf("file exceeds %d-byte download limit", maxBytes)
	}
	if !utf8.Valid(raw) {
		return "", http.StatusUnsupportedMediaType, "file is not valid UTF-8; this endpoint only supports text files"
	}
	return string(raw), http.StatusOK, ""
}

func handleWorkspaceBatchReadFileWithPayload(c *gin.Context, payload map[string]any, ctx *security.RequestContext) {
	var req WorkspaceBatchReadFileRequest
	_ = common.DecodeMapToStruct(payload, &req)

	files, err := newWorkspaceManager().BatchReadFile(ctx, req.AccountId, req.ConversationId, req.Paths)
	if err != nil {
		c.JSON(http.StatusInternalServerError, common.ErrorActionInternal(err.Error()))
		return
	}
	c.JSON(http.StatusOK, gin.H{"files": files})
}

func handleWorkspaceSaveFileWithPayload(c *gin.Context, payload map[string]any, ctx *security.RequestContext) {
	var req WorkspaceSaveFileRequest
	_ = common.DecodeMapToStruct(payload, &req)

	err := newWorkspaceManager().SaveFile(ctx, req.AccountId, req.ConversationId, req.Path, req.Content)
	if err != nil {
		c.JSON(http.StatusInternalServerError, common.ErrorActionInternal(err.Error()))
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "success", "path": req.Path})
}

func handleWorkspaceDeleteFileWithPayload(c *gin.Context, payload map[string]any, ctx *security.RequestContext) {
	var req WorkspaceDeleteFileRequest
	_ = common.DecodeMapToStruct(payload, &req)

	err := newWorkspaceManager().DeleteFile(ctx, req.AccountId, req.ConversationId, req.Path)
	if err != nil {
		c.JSON(http.StatusInternalServerError, common.ErrorActionInternal(err.Error()))
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "success", "path": req.Path})
}

func handleWorkspaceExecute(c *gin.Context, tracer trace.Tracer, meter metric.Meter) {
	payload, ctx, _, err := extractWorkspacePayloadAndContext(c, tracer, meter)
	if err != nil {
		c.JSON(http.StatusUnauthorized, common.ErrorActionBadRequest(err.Error()))
		return
	}

	var req WorkspaceExecuteRequest
	_ = common.DecodeMapToStruct(payload, &req)

	var relayJob tools.RelayJob
	var registeredToolName string
	toolName := strings.ToLower(req.Tool)
	handler, specialized := workspaceCommandHandlers[toolName]
	if specialized {
		registeredToolName = handler.RegisteredToolName()
	} else {
		switch toolName {
		case "helm":
			relayJob = tools.RelayJobHelm
			registeredToolName = tools.ToolExecuteHelmCommand
		case "psql", "postgres":
			relayJob = tools.RelayJobPostgres
			registeredToolName = tools.ToolExecutePostgresQuery
		case "mysql":
			relayJob = tools.RelayJobMysql
			registeredToolName = tools.ToolExecuteMySQLQuery
		case "redis", "redis-cli":
			relayJob = tools.RelayJobRedis
			registeredToolName = tools.ToolExecuteRedisCommand
		case "argocd":
			relayJob = tools.RelayJobArgoCD
			registeredToolName = tools.ToolExecuteArgoCDCommand
		case "clickhouse", "clickhouse-client":
			relayJob = tools.RelayJobClickhouse
			registeredToolName = tools.ToolExecuteClickhouseQuery
		case "rabbitmq", "rabbitmqadmin", "rabbitmq-api":
			relayJob = tools.RelayJobRabbitmq
			registeredToolName = tools.ToolExecuteRabbitCommand
		case "mssql", "sqlcmd":
			relayJob = tools.RelayJobMssql
			registeredToolName = tools.ToolExecuteMSSQLQuery
		case "oracle", "sqlplus":
			relayJob = tools.RelayJobOracle
			registeredToolName = tools.ToolExecuteOracleQuery
		case "ssh":
			relayJob = tools.RelayJobSSH
			registeredToolName = tools.ToolExecuteServerCommand
		default:
			c.JSON(http.StatusBadRequest, common.ErrorActionBadRequest(fmt.Sprintf("unsupported tool: %s", req.Tool)))
			return
		}
	}

	var nbTool core.NBTool
	if registeredToolName != "" {
		var found bool
		nbTool, found = core.GetNBTool(req.AccountId, registeredToolName)
		if !found {
			nbTool, found = core.GetNBTool(req.AccountId, toolName)
			if !found {
				c.JSON(http.StatusNotFound, common.ErrorActionBadRequest(fmt.Sprintf("tool not found: %s", req.Tool)))
				return
			}
		}
	} else {
		c.JSON(http.StatusBadRequest, common.ErrorActionBadRequest(fmt.Sprintf("tool %s is not fully supported via proxy yet", req.Tool)))
		return
	}

	var queryConfig core.NBQueryConfig
	if req.ConfigName != "" {
		queryConfig = core.NBQueryConfig{
			ToolConfigs: map[string]string{nbTool.Name(): req.ConfigName},
		}
	}

	toolCtx := core.NewNbToolContext(ctx, nbTool, req.AccountId, "system", "", "", "", req.Command, nil, "", queryConfig, "")
	if allowed, bound := c.Get("workspace_allowed_target"); bound {
		target, _ := allowed.(string)
		retargeted, retargetErr := workspaceBoundIntegration(toolCtx, nbTool, relayJob, target, req.ConfigName)
		if retargetErr != nil {
			writeWorkspaceExecuteAudit(ctx, req, toolName, target, false)
			c.JSON(http.StatusForbidden, gin.H{"error": retargetErr.Error()})
			return
		}
		toolCtx = retargeted
	}
	if specialized {
		plan, prepareErr := handler.Prepare(ctx, toolCtx, req)
		if prepareErr != nil {
			writeWorkspaceHandlerAudit(ctx, req, toolName, req.AccountId, false)
			c.JSON(http.StatusBadRequest, gin.H{"error": prepareErr.Error()})
			return
		}
		if plan.Virtual {
			writeWorkspaceHandlerAudit(ctx, plan.Request, toolName, plan.TargetAccountID, true)
			c.JSON(http.StatusOK, gin.H{"result": plan.VirtualResult})
			return
		}
		if status, refusal := admitWorkspaceInvocation(c, ctx, req.AccountId, toolName, plan.Request.Command, plan.TargetAccountID); refusal != "" {
			writeWorkspaceHandlerAudit(ctx, plan.Request, toolName, plan.TargetAccountID, false)
			c.JSON(status, gin.H{"error": refusal})
			return
		}
		result, executeErr := handler.Execute(ctx, toolCtx, plan)
		writeWorkspaceHandlerAudit(ctx, plan.Request, toolName, plan.TargetAccountID, executeErr == nil)
		c.JSON(workspaceExecuteReply(result, executeErr))
		return
	}

	// The pod/token remains bound to req.AccountId; Kubernetes execution uses
	// the selected cluster account, not the workspace's account.
	if toolName == "helm" {
		if normalizeErr := normalizeHelmProxyRequest(&req); normalizeErr != nil {
			writeWorkspaceExecuteAudit(ctx, req, toolName, req.AccountId, false)
			c.JSON(http.StatusBadRequest, gin.H{"error": normalizeErr.Error()})
			return
		}
	}
	requestedTarget := req.TargetName
	if requestedTarget == "" {
		requestedTarget = req.ConfigName
	}
	targetAccountId, targetErr := workspaceRelayTarget(toolCtx, relayJob, requestedTarget, req.Command)
	if targetErr != nil {
		writeWorkspaceExecuteAudit(ctx, req, toolName, req.AccountId, false)
		c.JSON(http.StatusForbidden, gin.H{"error": targetErr.Error()})
		return
	}
	if status, refusal := admitWorkspaceInvocation(c, ctx, req.AccountId, toolName, req.Command, targetAccountId); refusal != "" {
		writeWorkspaceExecuteAudit(ctx, req, toolName, targetAccountId, false)
		c.JSON(status, gin.H{"error": refusal})
		return
	}
	if workspaceIntegrationJobs[relayJob] {
		if recordErr := recordWorkspaceTarget(c, tools.ConversationTargetIntegration, toolCtx.ToolConfig.Id); recordErr != nil {
			writeWorkspaceExecuteAudit(ctx, req, toolName, targetAccountId, false)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": errWorkspaceTargetNotRecorded})
			return
		}
	}
	result, err := tools.ExecuteContainerJob(toolCtx, relayJob, req.Command, targetAccountId, req.Arguments, true)
	writeWorkspaceExecuteAudit(ctx, req, toolName, targetAccountId, err == nil)
	c.JSON(workspaceExecuteReply(result, err))
}

// errWorkspaceTargetNotRecorded is returned instead of running a command whose
// target could not be recorded on its conversation.
const errWorkspaceTargetNotRecorded = "Nudgebee could not record which account or integration this command uses, so it was not run; try again"

// admitWorkspaceInvocation runs the checks every proxied command passes once
// its target is resolved and before it is sent: a read-only run sends only
// reads, whatever its grants (workspaceReadOnlyRefusal); a token bound to a
// target reaches only that target; and the target is recorded on the
// conversation. It returns the refusal's HTTP status and message, or "".
func admitWorkspaceInvocation(c *gin.Context, ctx *security.RequestContext, accountID, toolName, command, targetAccountID string) (int, string) {
	if refusal := workspaceReadOnlyRefusal(ctx, accountID, toolName, command); refusal != "" {
		return http.StatusForbidden, refusal
	}
	if allowed, bound := c.Get("workspace_allowed_target"); bound && targetAccountID != allowed {
		return http.StatusForbidden, "workspace token does not permit the selected target"
	}
	if err := recordWorkspaceTarget(c, tools.ConversationTargetAccount, targetAccountID); err != nil {
		return http.StatusServiceUnavailable, errWorkspaceTargetNotRecorded
	}
	return 0, ""
}

// Values of LLM_SERVER_WORKSPACE_READ_ONLY_TOKEN: off skips the check, shadow
// logs and counts what enforce would refuse, enforce refuses it.
const (
	workspaceReadOnlyOff     = "off"
	workspaceReadOnlyShadow  = "shadow"
	workspaceReadOnlyEnforce = "enforce"
)

// workspaceTenantReadOnly is replaced in tests, which have no feature flags.
var workspaceTenantReadOnly = agentcore.TenantReadOnly

// kubectlProxyRefusedVerbs are kubectl verbs a read-only run may not send
// although the planner's classifier calls them reads: they open a channel into
// the cluster (port-forward, proxy, attach) or copy files (cp).
var kubectlProxyRefusedVerbs = map[string]bool{"port-forward": true, "proxy": true, "attach": true, "cp": true}

// workspaceReadOnlyRefusal returns why a read-only run (its token's read_only
// claim, or a tenant with AI set to read-only) may not send this invocation,
// or "". The command is one concrete invocation, already split by the pod's
// shell, so a script's pipes and chains never reach it. A kubectl or helm
// command must be a read by the static classifiers, failing closed on an
// unknown verb; ssh and argocd have no read classifier and are refused. Cloud
// CLIs and database tools are not checked here yet (#42987).
func workspaceReadOnlyRefusal(ctx *security.RequestContext, accountID, toolName, command string) string {
	mode := config.Config.LlmServerWorkspaceReadOnlyToken
	if mode == workspaceReadOnlyOff {
		return ""
	}
	verb := ""
	switch toolName {
	case "kubectl":
		verb = tools.KubectlVerb(command)
		if !kubectlProxyRefusedVerbs[verb] && tools.InferKubectlVerbType(command) == core.ToolRequestTypeRead {
			return ""
		}
	case "helm":
		if tools.InferHelmRequestType(command) == core.ToolRequestTypeRead {
			return ""
		}
	case "ssh", "argocd":
	default:
		return ""
	}
	if !security.IsReadOnlyRun(ctx) && !workspaceTenantReadOnly(ctx, accountID) {
		return ""
	}
	decision := "refused"
	if mode != workspaceReadOnlyEnforce {
		decision = "would_refuse"
	}
	recordWorkspaceReadOnly(ctx.GetContext(), toolName, decision)
	ctx.GetLogger().Warn("workspace: a read-only run or tenant sent a command that is not a known read", "tool", toolName, "verb", verb, "decision", decision)
	if decision != "refused" {
		return ""
	}
	return fmt.Sprintf("This run is read-only, so Nudgebee sends only %s commands it knows are reads, and this one was not sent. Use a read such as get, describe, logs or list; a change needs a person to approve it in a chat.", toolName)
}

// recordWorkspaceTarget records that the conversation running this command
// used a target, before the command is sent; the command must not run when it
// fails. Tokens issued without a conversation (code analysis) record nothing.
func recordWorkspaceTarget(c *gin.Context, kind, targetID string) error {
	return recordConversationTarget(c.GetString("workspace_conversation_id"), kind, targetID, tools.ConversationTargetViaWorkspace)
}

// recordConversationTarget is replaced in tests, which have no database.
var recordConversationTarget = tools.RecordConversationTarget

func writeWorkspaceHandlerAudit(ctx *security.RequestContext, req WorkspaceExecuteRequest, toolName, targetAccountId string, success bool) {
	// Cloud-collector owns cloud-command outcome auditing. Retain the existing
	// Kubernetes audit exactly once and avoid duplicate records when more cloud
	// handlers are added.
	if toolName == "kubectl" {
		writeWorkspaceExecuteAudit(ctx, req, toolName, targetAccountId, success)
	}
}

func writeWorkspaceExecuteAudit(ctx *security.RequestContext, req WorkspaceExecuteRequest, toolName, targetAccountId string, success bool) {
	auditReq := workspaceExecuteAudit(ctx, req, toolName, targetAccountId, success)
	go func() { _ = audit.CreateAudit(ctx, auditReq) }()
}

func workspaceExecuteAudit(ctx *security.RequestContext, req WorkspaceExecuteRequest, toolName, targetAccountId string, success bool) *audit.AuditRequest {
	var tenantId, userId string
	if sc := ctx.GetSecurityContext(); sc != nil {
		tenantId = sc.GetTenantId()
		userId = sc.GetUserId()
	}
	status := audit.EventStatusSuccess
	if !success {
		status = audit.EventStatusFailure
	}
	// The audit keeps the command, not the credentials in it: a connection
	// string, PGPASSWORD=..., --token x, mysql -px or token="..." is masked.
	// The relay still runs the command as given.
	command := redactAuditCommand(req.Command)
	return &audit.AuditRequest{Audits: []audit.Audit{{
		AccountId:     targetAccountId,
		TenantId:      tenantId,
		UserId:        userId,
		EventTime:     time.Now(),
		EventCategory: audit.EventCategoryK8sRelay,
		EventType:     audit.EventTypeK8sRelayTask,
		EventActor:    audit.EventActorK8sAgent,
		EventAction:   audit.EventActionCreate,
		EventTarget:   toolName,
		EventStatus:   status,
		EventState:    map[string]any{"command": command},
		EventAttr: map[string]any{
			"command":              command,
			"tool":                 req.Tool,
			"arguments":            redactAuditArguments(req.Arguments),
			"source":               "workspace-shim",
			"workspace_account_id": req.AccountId,
			"target_context":       req.TargetName,
		},
	}}}
}

// redactAuditArguments masks credential values in a command's arguments as
// its command line is masked. Each string value is masked as a command line
// first (an argument can be one: "--token abc"), then the whole set as JSON
// text so a value under a secret-named key ("password": "...") is caught too.
// If the masked text no longer parses, the arguments are left out rather than
// stored unmasked. args is not modified.
func redactAuditArguments(args map[string]any) map[string]any {
	if len(args) == 0 {
		return args
	}
	raw, err := json.Marshal(redactCommandLineStrings(args))
	if err != nil {
		return nil
	}
	var masked map[string]any
	if err := json.Unmarshal([]byte(egressfilter.RedactSecrets(string(raw))), &masked); err != nil {
		return nil
	}
	return masked
}

// redactCommandLineStrings returns a copy of v with every string in it masked
// by egressfilter.RedactCommandLine.
func redactCommandLineStrings(v any) any {
	switch t := v.(type) {
	case string:
		return egressfilter.RedactCommandLine(t)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, child := range t {
			out[k] = redactCommandLineStrings(child)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, child := range t {
			out[i] = redactCommandLineStrings(child)
		}
		return out
	case []string:
		out := make([]string, len(t))
		for i, child := range t {
			out[i] = egressfilter.RedactCommandLine(child)
		}
		return out
	default:
		return v
	}
}

func virtualKubectlConfig(ctx *security.RequestContext, req WorkspaceExecuteRequest, defaultContext string) (string, bool, error) {
	argv, err := kubectlCommandArgs(req.Command)
	if err != nil {
		return "", true, err
	}
	configIndex := kubectlConfigIndex(argv)
	if configIndex < 0 {
		return "", false, nil
	}
	if configIndex+1 >= len(argv) {
		return "", true, fmt.Errorf("kubectl config requires a subcommand")
	}
	subcommand := argv[configIndex+1]
	if subcommand != "current-context" && subcommand != "get-contexts" && subcommand != "get-clusters" && subcommand != "view" {
		return "", true, fmt.Errorf("kubectl config %s is unavailable: workspace kubeconfig is virtual and read-only. To run a command on another cluster, add --context <name> to it", subcommand)
	}
	contexts, err := tools.ListKubernetesTargets(ctx, req.AccountId)
	if err != nil {
		return "", true, fmt.Errorf("unable to list Kubernetes contexts: %w", err)
	}
	aliases := tools.KubernetesTargetAliases(contexts)
	current := req.TargetName
	if current == "" {
		current = req.ConfigName
	}
	if current == "" {
		current = defaultContext
	}
	if current != "" {
		found := false
		for _, target := range aliases {
			if strings.EqualFold(target.Config.Name, current) {
				current = target.Name
				found = true
				break
			}
		}
		if !found {
			for _, target := range aliases {
				if strings.EqualFold(target.Name, current) {
					current = target.Name
					found = true
					break
				}
			}
		}
		if !found {
			return "", true, fmt.Errorf("kubernetes context %q is not connected or you do not have access", current)
		}
	}
	if subcommand == "current-context" {
		if current == "" {
			return "", true, fmt.Errorf("current-context is not set")
		}
		return current + "\n", true, nil
	}
	if subcommand == "get-contexts" {
		if outputFlag(argv) == "name" {
			var names []string
			for _, target := range aliases {
				names = append(names, target.Name)
			}
			return strings.Join(names, "\n") + trailingNewline(names), true, nil
		}
		// STATUS and LAST-SEEN are not kubectl columns: they say whether the
		// cluster's Nudgebee agent is connected, so commands are not sent to
		// clusters that cannot answer.
		connections := tools.ClusterConnectionsFor(contexts)
		var b strings.Builder
		b.WriteString("CURRENT   NAME   CLUSTER   AUTHINFO   STATUS   LAST-SEEN\n")
		for _, target := range aliases {
			marker := " "
			if strings.EqualFold(target.Name, current) {
				marker = "*"
			}
			connection, known := connections[tools.KubernetesTargetAccountID(target.Config)]
			status, lastSeen := tools.ClusterStatusColumns(connection, known)
			fmt.Fprintf(&b, "%s         %s   %s   nubi-user   %s   %s\n", marker, target.Name, target.Name, status, lastSeen)
		}
		return b.String(), true, nil
	}
	if subcommand == "get-clusters" {
		var names []string
		for _, target := range aliases {
			names = append(names, target.Name)
		}
		return "NAME\n" + strings.Join(names, "\n") + trailingNewline(names), true, nil
	}

	config := map[string]any{"apiVersion": "v1", "kind": "Config", "current-context": current}
	var entries []map[string]any
	var clusters []map[string]any
	for _, target := range aliases {
		entries = append(entries, map[string]any{"name": target.Name, "context": map[string]string{"cluster": target.Name, "user": "nubi-user"}})
		clusters = append(clusters, map[string]any{"name": target.Name, "cluster": map[string]string{"server": "nubi://" + target.Name}})
	}
	config["contexts"] = entries
	config["clusters"] = clusters
	config["users"] = []map[string]any{{"name": "nubi-user", "user": map[string]any{}}}
	if outputFlag(argv) == "json" {
		encoded, marshalErr := json.MarshalIndent(config, "", "  ")
		return string(encoded) + "\n", true, marshalErr
	}
	encoded, marshalErr := common.EncodeYaml(config)
	return string(encoded), true, marshalErr
}

func resolveKubectlContext(ctx *security.RequestContext, accountID, requested string) (core.ToolConfig, error) {
	return tools.KubernetesTargetByName(ctx, accountID, requested)
}

// normalizeKubectlProxyRequest parses the concrete kubectl command forwarded
// by the shim, removes the context selector used for server-side target
// resolution, and safely reconstructs the single command sent to relay.
func normalizeKubectlProxyRequest(req *WorkspaceExecuteRequest) error {
	argv, err := kubectlCommandArgs(req.Command)
	if err != nil {
		return err
	}
	stripped, target, err := extractKubectlContextArgs(argv)
	if err != nil {
		return err
	}
	req.TargetName = target
	req.Command = buildProxyCommand("kubectl", stripped)
	return nil
}

// Helm's --kube-context selects a Nudgebee cluster, not a kubeconfig entry in
// the relay pod. Resolve it server-side and remove it before relay execution.
func normalizeHelmProxyRequest(req *WorkspaceExecuteRequest) error {
	argv, err := commandArgs("helm", req.Command)
	if err != nil {
		return err
	}
	stripped := make([]string, 0, len(argv))
	requested := ""
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		for _, forbidden := range []string{"--kubeconfig", "--kube-apiserver", "--kube-token", "--kube-ca-file", "--kube-as-user", "--kube-as-group", "--kube-insecure-skip-tls-verify"} {
			if arg == forbidden || strings.HasPrefix(arg, forbidden+"=") {
				return fmt.Errorf("helm %s is not allowed via workspace proxy", forbidden)
			}
		}
		var value string
		switch {
		case arg == "--kube-context":
			if i+1 >= len(argv) || argv[i+1] == "" || strings.HasPrefix(argv[i+1], "-") {
				return fmt.Errorf("helm --kube-context requires a value")
			}
			value = argv[i+1]
			i++
		case strings.HasPrefix(arg, "--kube-context="):
			value = strings.TrimPrefix(arg, "--kube-context=")
			if value == "" || strings.HasPrefix(value, "-") {
				return fmt.Errorf("helm --kube-context requires a value")
			}
		default:
			stripped = append(stripped, arg)
			continue
		}
		if requested != "" && !strings.EqualFold(requested, value) {
			return fmt.Errorf("helm command names more than one cluster")
		}
		requested = value
	}
	if requested != "" {
		req.TargetName = requested
	}
	req.Command = buildProxyCommand("helm", stripped)
	return nil
}

func kubectlCommandArgs(command string) ([]string, error) {
	return commandArgs("kubectl", command)
}

func extractKubectlContextArgs(argv []string) ([]string, string, error) {
	stripped := make([]string, 0, len(argv))
	target := ""
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		switch {
		case arg == "--context":
			if i+1 >= len(argv) || argv[i+1] == "" {
				return nil, "", fmt.Errorf("kubectl --context requires a value")
			}
			if target != "" && !strings.EqualFold(target, argv[i+1]) {
				return nil, "", fmt.Errorf("kubectl command names more than one context")
			}
			target = argv[i+1]
			i++
		case strings.HasPrefix(arg, "--context="):
			value := strings.TrimPrefix(arg, "--context=")
			if value == "" {
				return nil, "", fmt.Errorf("kubectl --context requires a value")
			}
			if target != "" && !strings.EqualFold(target, value) {
				return nil, "", fmt.Errorf("kubectl command names more than one context")
			}
			target = value
		default:
			stripped = append(stripped, arg)
		}
	}
	return stripped, target, nil
}

func buildProxyCommand(tool string, argv []string) string {
	parts := make([]string, 0, len(argv)+1)
	parts = append(parts, tool)
	for _, arg := range argv {
		parts = append(parts, common.ShellEscape(arg))
	}
	return strings.Join(parts, " ")
}

var kubectlConfigGlobalFlagsWithValue = map[string]bool{
	"--as": true, "--as-group": true, "--as-uid": true, "--cache-dir": true,
	"--certificate-authority": true, "--client-certificate": true, "--client-key": true,
	"--cluster": true, "--context": true, "--kubeconfig": true, "--namespace": true,
	"--password": true, "--profile": true, "--profile-output": true, "--request-timeout": true,
	"--server": true, "--tls-server-name": true, "--token": true, "--user": true,
	"-n": true, "-v": true, "--v": true, "--vmodule": true,
}

func kubectlConfigIndex(argv []string) int {
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if !strings.HasPrefix(arg, "-") {
			if arg == "config" {
				return i
			}
			return -1
		}
		if strings.Contains(arg, "=") || arg == "--help" || arg == "-h" || arg == "--version" {
			continue
		}
		if kubectlConfigGlobalFlagsWithValue[arg] && i+1 < len(argv) {
			i++
		}
	}
	return -1
}

func outputFlag(argv []string) string {
	for i, arg := range argv {
		if strings.HasPrefix(arg, "--output=") {
			return strings.TrimPrefix(arg, "--output=")
		}
		if strings.HasPrefix(arg, "-o=") {
			return strings.TrimPrefix(arg, "-o=")
		}
		if (arg == "--output" || arg == "-o") && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

func trailingNewline(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return "\n"
}

// workspaceAgentNotConnectedReply serves every agent type the relay gates on
// (Kubernetes cluster, VM and database proxies), so it names the target, not a cluster.
const workspaceAgentNotConnectedReply = "agent not connected: the Nudgebee agent that serves this target is not connected, so no command can run on it. " +
	"Report that this target is unavailable for inspection. " +
	"Do not switch to another cluster, account, or integration unless the user asked about it.\n"

// workspaceExecuteReply maps a relay execution result to the shim's HTTP reply.
// The shim prints `result`, then exits 1 when `error` is set; a non-200 makes it
// print the raw body instead of the output.
//
// A command that ran and exited non-zero therefore gets 200 with both fields:
// the output still reaches the caller, and the workspace (and kubectl_execute's
// status) sees a failure instead of a success.
//
// A request the cluster agent refused is answered the same way. As a 500 it
// would reach the model inside the shim's "Server returned 500" wrapper, which
// reads as an infrastructure fault; the agent's own reason (a read-only
// allowlist, an unregistered action) is what it needs to see.
//
// So is output over the size limit (#42521), but with no result: the shim
// prints a result to stdout, into the command's pipe or file, and the error to
// stderr. Its message says how to get the answer with a command that prints less.
//
// A cluster whose agent is not connected is answered the same way. Read as an
// infrastructure fault, the bare relay error led investigations to retry on
// every other cluster the workspace could reach (#37223).
func workspaceExecuteReply(result any, err error) (int, gin.H) {
	var exitErr *tools.RelayCommandExitError
	if errors.As(err, &exitErr) {
		code := exitErr.ExitCode
		if code == 0 {
			code = 1
		}
		return http.StatusOK, gin.H{
			"status":    "failed",
			"exit_code": code,
			"error":     exitErr.Error(),
			"result":    result,
		}
	}
	var refusedErr *tools.RelayCommandRefusedError
	if errors.As(err, &refusedErr) {
		return http.StatusOK, gin.H{
			"status":    "failed",
			"exit_code": 1,
			"error":     refusedErr.Error(),
			"result":    result,
		}
	}
	// Commands llm-server's policy blocks and cloud commands cloud-collector
	// refuses (for example credentials it cannot assume) fail the command with
	// the reason as output, not the shim's "Server returned 500" wrapper. A
	// gateway status (502 and up) means cloud-collector was unreachable and
	// stays a server error. No result: the shim prints one to stdout, into
	// the command's pipe; it prints error to stderr and exits 1.
	var blockedErr *tools.CommandBlockedError
	var cloudRefusedErr *cloud.ExecutorRefusedError
	if errors.As(err, &blockedErr) || (errors.As(err, &cloudRefusedErr) && cloudRefusedErr.StatusCode < http.StatusBadGateway) {
		return http.StatusOK, gin.H{
			"status":    "failed",
			"exit_code": 1,
			"error":     err.Error(),
		}
	}
	var tooLargeErr *tools.RelayOutputTooLargeError
	if errors.As(err, &tooLargeErr) {
		return http.StatusOK, gin.H{"error": tooLargeErr.Error()}
	}
	if err != nil && strings.Contains(err.Error(), "agent not connected") {
		return http.StatusOK, gin.H{
			"status":    "failed",
			"exit_code": 1,
			"result":    workspaceAgentNotConnectedReply,
			"error":     err.Error(),
		}
	}
	if err != nil {
		return http.StatusInternalServerError, gin.H{"error": err.Error(), "result": result}
	}
	return http.StatusOK, gin.H{"result": result}
}

// workspaceIntegrationJobs run against an account's own integration and may
// be bound to another account by a per-call target.
var workspaceIntegrationJobs = map[tools.RelayJob]bool{
	tools.RelayJobPostgres:   true,
	tools.RelayJobRedis:      true,
	tools.RelayJobRabbitmq:   true,
	tools.RelayJobMysql:      true,
	tools.RelayJobMssql:      true,
	tools.RelayJobOracle:     true,
	tools.RelayJobClickhouse: true,
	tools.RelayJobArgoCD:     true,
}

// integrationConfigByName is replaced in tests, which have no integration store.
var integrationConfigByName = tools.IntegrationConfigByName

// workspaceBoundIntegration points an integration command whose token is bound
// to another account (a per-call target) at that account's own integration,
// so it is relayed there. The binding was read-checked when the token was
// minted and again by authorizeWorkspaceRequest. Other commands are unchanged.
func workspaceBoundIntegration(toolCtx core.NbToolContext, tool core.NBTool, job tools.RelayJob, target, configName string) (core.NbToolContext, error) {
	if target == "" || target == toolCtx.AccountId || !workspaceIntegrationJobs[job] {
		return toolCtx, nil
	}
	selected, err := integrationConfigByName(toolCtx.Ctx, target, tool, configName)
	if err != nil {
		return toolCtx, err
	}
	toolCtx.AccountId = target
	toolCtx.TargetAccountId = target
	toolCtx.ToolConfig = selected
	return toolCtx, nil
}

func workspaceRelayTarget(ctx core.NbToolContext, job tools.RelayJob, requestedConfig string, command string) (string, error) {
	if job != tools.RelayJobKubectl && job != tools.RelayJobHelm {
		return ctx.AccountId, nil
	}
	selected := ctx.ToolConfig
	if requestedConfig == "" {
		// The workspace's own cluster: still checked, so a read-only user's
		// write is refused here and not only by the planner's approval gate.
		selected = core.ToolConfig{Values: []core.ToolConfigValue{{Name: "id", Value: ctx.AccountId}}}
	} else if selected.Name != requestedConfig {
		// The per-account config list is narrowed to the workspace's own
		// cluster, so a per-call target on another cluster is looked up by name
		// across the tenant. The caller still checks the result against the
		// token's bound target.
		if ctx.Ctx == nil || ctx.Ctx.GetSecurityContext() == nil {
			return "", fmt.Errorf("target cluster access denied")
		}
		found, err := resolveKubectlContext(ctx.Ctx, ctx.AccountId, requestedConfig)
		if err != nil {
			return "", fmt.Errorf("selected cluster configuration is unavailable")
		}
		selected = found
	}
	requiredAccess := security.SecurityAccessTypeRead
	if command != "" {
		if job == tools.RelayJobKubectl && tools.InferKubectlVerbType(command) != core.ToolRequestTypeRead ||
			job == tools.RelayJobHelm && tools.InferHelmRequestType(command) != core.ToolRequestTypeRead {
			requiredAccess = security.SecurityAccessTypeCreate
		}
	}
	for _, value := range selected.Values {
		if value.Name == "id" && value.Value != "" {
			if ctx.Ctx == nil || ctx.Ctx.GetSecurityContext() == nil {
				return "", fmt.Errorf("target cluster access denied")
			}
			// Same union that admits the user to run Nubi (and remediation) on
			// the account: a built-in role, or a custom-role grant to run AI.
			sc := ctx.Ctx.GetSecurityContext()
			if !sc.HasAccountAccess(value.Value, requiredAccess) && !grantedRun(sc, value.Value, moduleAiMisc) {
				return "", fmt.Errorf("target cluster access denied")
			}
			return value.Value, nil
		}
	}
	return "", fmt.Errorf("selected cluster configuration has no account id")
}
