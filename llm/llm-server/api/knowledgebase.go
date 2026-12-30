package api

import (
	"errors"
	"log/slog"
	"strings"

	"nudgebee/llm/knowledge"

	agentcore "nudgebee/llm/agents/core"
	"nudgebee/llm/budget"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// Request DTOs for Knowledgebase operations
type kbCreateRequest struct {
	AccountId     string `json:"account_id"`
	Knowledgebase struct {
		Name         string   `json:"name"`
		Description  string   `json:"description"`
		Data         string   `json:"data"`
		Format       string   `json:"format"`
		FileName     string   `json:"file_name"`
		NoteCategory string   `json:"note_category"`
		ContextTags  []string `json:"context_tags"`
		// Visibility "organisation" or "selected_accounts" creates an
		// organisation KB (tenant admins only; account_id may then be empty);
		// AccountIds lists the accounts for selected_accounts.
		Visibility string   `json:"visibility"`
		AccountIds []string `json:"account_ids"`
	} `json:"knowledgebase"`
}

type kbUpdateVisibilityRequest struct {
	KbId            string   `json:"kb_id"`
	Visibility      string   `json:"visibility"`
	AccountIds      []string `json:"account_ids"`
	TargetAccountId string   `json:"target_account_id"`
}

type kbAccountOverrideRequest struct {
	AccountId string `json:"account_id"`
	KbId      string `json:"kb_id"`
	Enabled   *bool  `json:"enabled"`
}

type kbListAccountOverridesRequest struct {
	KbId string `json:"kb_id"`
}

// orgKBWriter reports whether the caller may write organisation knowledge
// bases without naming an account. The service still checks the KB belongs
// to the caller's organisation.
func orgKBWriter(context *security.RequestContext) bool {
	return context.GetSecurityContext().HasTenantAccess(security.SecurityAccessTypeUpdate)
}

type kbGetRequest struct {
	AccountId string `json:"account_id"`
	Id        string `json:"id"`
}

type kbListRequest struct {
	AccountId string `json:"account_id"`
}

type kbUpdateRequest struct {
	AccountId     string `json:"account_id"`
	Knowledgebase struct {
		Id           string   `json:"id"`
		Name         string   `json:"name"`
		Description  string   `json:"description"`
		Data         string   `json:"data"`
		Format       string   `json:"format"`
		FileName     string   `json:"file_name"`
		NoteCategory string   `json:"note_category"`
		ContextTags  []string `json:"context_tags"`
	} `json:"knowledgebase"`
}

type kbUpdateEnabledRequest struct {
	AccountId string `json:"account_id"`
	KbId      string `json:"kb_id"`
	// Pointer so an omitted field is a 400 rather than silently disabling the
	// KB: `false` is the zero value and would otherwise be indistinguishable
	// from "the caller forgot to send it".
	Enabled *bool `json:"enabled"`
}

type kbDeleteRequest struct {
	AccountId string `json:"account_id"`
	Id        string `json:"id"`
}

type kbListAgentKBsRequest struct {
	AccountId string `json:"account_id"`
	AgentId   string `json:"agent_id"`
}

type kbMapToAgentRequest struct {
	AccountId string `json:"account_id"`
	KbId      string `json:"kb_id"`
	AgentId   string `json:"agent_id"`
	// AlwaysLoad nil keeps the link's current flag; see knowledge.MapKBToAgent.
	AlwaysLoad *bool `json:"always_load,omitempty"`
}

// kbAlwaysLoadStatus is 400 for a refused always-load request (#40899) or a
// refused triage-policy change (#44040), and 500 for anything else.
func kbAlwaysLoadStatus(err error) int {
	if knowledge.IsAlwaysLoadRuleError(err) || knowledge.IsTriagePolicyRuleError(err) {
		return 400
	}
	return 500
}

type kbUnmapFromAgentRequest struct {
	AccountId string `json:"account_id"`
	KbId      string `json:"kb_id"`
	AgentId   string `json:"agent_id"`
}

type kbListAgentsWithCountsRequest struct {
	AccountId string `json:"account_id"`
}

type kbListMappingsRequest struct {
	AccountId string `json:"account_id"`
}

type kbListKBAgentsRequest struct {
	AccountId string `json:"account_id"`
	KbId      string `json:"kb_id"`
}

type kbLoadHistoryRequest struct {
	AccountId string `json:"account_id"`
	KbId      string `json:"kb_id"`
}

type kbDocumentsRequest struct {
	AccountId  string `json:"account_id"`
	KbId       string `json:"kb_id"`
	DocumentId string `json:"document_id"`
	Limit      int    `json:"limit"`
	Offset     string `json:"offset"`
	// Addresses a stored source version, and the load that produced it.
	ContentHash string `json:"content_hash"`
	RunId       string `json:"run_id"`
}

// kbSetDocumentCategoryRequest marks one document of a knowledge base as a
// procedure or reference material. DocumentKey, not DocumentId: a document id
// is a content hash that a re-sync replaces.
type kbSetDocumentCategoryRequest struct {
	AccountId   string `json:"account_id"`
	KbId        string `json:"kb_id"`
	DocumentKey string `json:"document_key"`
	// NoteCategory is "sop", "fact", "excluded", or "" to clear the mark.
	NoteCategory string `json:"note_category"`
}

type kbRetriggerRequest struct {
	AccountId string `json:"account_id"`
	KbId      string `json:"kb_id"`
}

type kbTestRetrievalRequest struct {
	AccountId string `json:"account_id"`
	// KbId and AgentId are both optional and narrow the probe, KbId first:
	// KbId searches only that knowledge base's own collection, AgentId scopes
	// to an agent's mapped KBs, and neither covers every KB in the account —
	// wider than any single agent sees.
	KbId    string `json:"kb_id"`
	AgentId string `json:"agent_id"`
	Query   string `json:"query"`
}

const errorKBUserAccessMessage = "kb: user doesn't have access to this account"

// Handler functions

func kbCreate(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbCreateRequest
	err := common.DecodeMapToStruct(payload, &request)
	if err != nil {
		slog.Error("kb: error binding request", "error", err)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	visibility := request.Knowledgebase.Visibility
	orgKB := visibility == knowledge.KBVisibilityOrganisation || visibility == knowledge.KBVisibilitySelectedAccounts
	if visibility != "" && !knowledge.ValidKBVisibility(visibility) {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: invalid visibility")}))
		return
	}

	if request.AccountId == "" && !orgKB {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id is required")}))
		return
	}

	// Check if user has access to account (organisation KBs are checked by the service)
	if !orgKB && !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeCreate) &&
		!grantedWrite(context.GetSecurityContext(), request.AccountId, moduleAiKbs) {
		c.JSON(403, BuildApiResponse(nil, []error{
			common.Error{Message: errorKBUserAccessMessage},
		}))
		return
	}

	kb := knowledge.Knowledgebase{
		NoteCategory: request.Knowledgebase.NoteCategory,
		ContextTags:  pq.StringArray(request.Knowledgebase.ContextTags),
		Name:         request.Knowledgebase.Name,
		Description:  request.Knowledgebase.Description,
		Data:         request.Knowledgebase.Data,
		DataFormat:   request.Knowledgebase.Format,
		DataFilename: request.Knowledgebase.FileName,
	}

	var resp knowledge.Knowledgebase
	if orgKB {
		resp, err = knowledge.CreateOrganisationKnowledgebase(context, kb, visibility, request.Knowledgebase.AccountIds)
	} else {
		resp, err = knowledge.CreateKnowledgebase(context, request.AccountId, kb)
	}
	if err != nil {
		slog.Error("kb: failed to create", "error", err, "account_id", request.AccountId)
		c.JSON(500, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	c.JSON(200, BuildApiResponse(resp, nil))
}

type kbLimitsResponse struct {
	MaxSizeBytes      int `json:"max_size_bytes"`
	MaxSkillSizeBytes int `json:"max_skill_size_bytes"`
	ReadBytes         int `json:"read_bytes"`
}

// kbLimits tells the UI the PDF and text save caps and how much one load_skills read returns.
func kbLimits() kbLimitsResponse {
	return kbLimitsResponse{
		MaxSizeBytes:      config.Config.LlmServerMaxKBSizeBytes,
		MaxSkillSizeBytes: config.Config.LlmServerMaxSkillSizeBytes,
		ReadBytes:         config.Config.LlmServerKnowledgeReadBytes,
	}
}

func kbGet(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbGetRequest
	err := common.DecodeMapToStruct(payload, &request)
	if err != nil {
		slog.Error("kb: error binding request", "error", err)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	if request.Id == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: id is required")}))
		return
	}

	// A tenant admin reads an organisation KB without an account.
	if request.AccountId == "" && context.GetSecurityContext().HasTenantAccess(security.SecurityAccessTypeRead) {
		resp, err := knowledge.GetOrganisationKnowledgebase(context, request.Id)
		if err != nil {
			slog.Error("kb: failed to get organisation knowledge base", "error", err, "kb_id", request.Id)
			c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		c.JSON(200, BuildApiResponse(resp, nil))
		return
	}

	if request.AccountId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id is required")}))
		return
	}

	// Check if user has access to account
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiKbs, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{
			common.Error{Message: errorKBUserAccessMessage},
		}))
		return
	}

	resp, err := knowledge.GetKnowledgebase(context, request.AccountId, request.Id)
	if err != nil {
		slog.Error("kb: failed to get", "error", err, "kb_id", request.Id)
		c.JSON(500, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	c.JSON(200, BuildApiResponse(resp, nil))
}

func kbList(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbListRequest
	err := common.DecodeMapToStruct(payload, &request)
	if err != nil {
		slog.Error("kb: error binding request", "error", err)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	// Empty account_id means the caller is on a surface with no account
	// context (the global b-Cortex sidebar). Fall back to a tenant-wide
	// read; the service layer row-filters by HasAccountAccess so each
	// caller only sees KBs they're allowed to read.
	if request.AccountId == "" {
		resp, err := knowledge.ListKnowledgebasesForTenant(context)
		if err != nil {
			slog.Error("kb: failed to list tenant-wide", "error", err,
				"tenant_id", context.GetSecurityContext().GetTenantId())
			c.JSON(500, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(200, BuildApiResponse(resp, nil))
		return
	}

	// Check if user has access to account
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiKbs, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{
			common.Error{Message: errorKBUserAccessMessage},
		}))
		return
	}

	resp, err := knowledge.ListKnowledgebases(context, request.AccountId)
	if err != nil {
		slog.Error("kb: failed to list", "error", err, "account_id", request.AccountId)
		c.JSON(500, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	c.JSON(200, BuildApiResponse(resp, nil))
}

func kbUpdate(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbUpdateRequest
	err := common.DecodeMapToStruct(payload, &request)
	if err != nil {
		slog.Error("kb: error binding request", "error", err)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	if request.AccountId == "" && !orgKBWriter(context) {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id is required")}))
		return
	}

	if request.Knowledgebase.Id == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: id is required")}))
		return
	}

	// Check if user has access to account
	if request.AccountId != "" && !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeUpdate) &&
		!grantedWrite(context.GetSecurityContext(), request.AccountId, moduleAiKbs) {
		c.JSON(403, BuildApiResponse(nil, []error{
			common.Error{Message: errorKBUserAccessMessage},
		}))
		return
	}

	updates := knowledge.Knowledgebase{
		NoteCategory: request.Knowledgebase.NoteCategory,
		ContextTags:  pq.StringArray(request.Knowledgebase.ContextTags),
		Name:         request.Knowledgebase.Name,
		Description:  request.Knowledgebase.Description,
		Data:         request.Knowledgebase.Data,
		DataFormat:   request.Knowledgebase.Format,
		DataFilename: request.Knowledgebase.FileName,
	}

	err = knowledge.UpdateKnowledgebase(context, request.AccountId, request.Knowledgebase.Id, updates)
	if err != nil {
		slog.Error("kb: failed to update", "error", err, "kb_id", request.Knowledgebase.Id)
		c.JSON(kbAlwaysLoadStatus(err), BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	c.JSON(200, BuildApiResponse(map[string]string{"status": "ok", "id": request.Knowledgebase.Id}, nil))
}

// kbUpdateEnabled flips a knowledge base's on/off switch. Separate from
// ai_update_kb because that action rewrites the KB's content fields, which are
// sync-owned for integration KBs — the switch has to work for both kinds.
func kbUpdateEnabled(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbUpdateEnabledRequest
	err := common.DecodeMapToStruct(payload, &request)
	if err != nil {
		slog.Error("kb: error binding request", "error", err)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	if request.AccountId == "" && !orgKBWriter(context) {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id is required")}))
		return
	}

	if request.KbId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: kb_id is required")}))
		return
	}

	if request.Enabled == nil {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: enabled is required")}))
		return
	}

	// Check if user has access to account
	if request.AccountId != "" && !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeUpdate) &&
		!grantedWrite(context.GetSecurityContext(), request.AccountId, moduleAiKbs) {
		c.JSON(403, BuildApiResponse(nil, []error{
			common.Error{Message: errorKBUserAccessMessage},
		}))
		return
	}

	err = knowledge.SetKnowledgebaseEnabled(context, request.AccountId, request.KbId, *request.Enabled)
	if err != nil {
		slog.Error("kb: failed to set enabled", "error", err, "kb_id", request.KbId)
		c.JSON(500, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	c.JSON(200, BuildApiResponse(map[string]any{"status": "ok", "id": request.KbId, "enabled": *request.Enabled}, nil))
}

func kbDelete(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbDeleteRequest
	err := common.DecodeMapToStruct(payload, &request)
	if err != nil {
		slog.Error("kb: error binding request", "error", err)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	if request.AccountId == "" && !orgKBWriter(context) {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id is required")}))
		return
	}

	if request.Id == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: id is required")}))
		return
	}

	// Check if user has access to account
	if request.AccountId != "" && !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeDelete) &&
		!grantedWrite(context.GetSecurityContext(), request.AccountId, moduleAiKbs) {
		c.JSON(403, BuildApiResponse(nil, []error{
			common.Error{Message: errorKBUserAccessMessage},
		}))
		return
	}

	err = knowledge.DeleteKnowledgebase(context, request.AccountId, request.Id)
	if err != nil {
		slog.Error("kb: failed to delete", "error", err, "kb_id", request.Id)
		c.JSON(500, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	c.JSON(200, BuildApiResponse(map[string]string{"status": "ok"}, nil))
}

func kbListAgentKBs(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbListAgentKBsRequest
	err := common.DecodeMapToStruct(payload, &request)
	if err != nil {
		slog.Error("kb: error binding request", "error", err)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	if request.AccountId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id is required")}))
		return
	}

	if request.AgentId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: agent_id is required")}))
		return
	}

	// Check if user has access to account
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiAgents, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{
			common.Error{Message: errorKBUserAccessMessage},
		}))
		return
	}

	resp, err := knowledge.ListAgentKBs(context, request.AccountId, request.AgentId, moduleAiAgents)
	if err != nil {
		slog.Error("kb: failed to list agent KBs", "error", err, "agent_id", request.AgentId)
		c.JSON(500, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	c.JSON(200, BuildApiResponse(resp, nil))
}

func kbMapToAgent(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbMapToAgentRequest
	err := common.DecodeMapToStruct(payload, &request)
	if err != nil {
		slog.Error("kb: error binding request", "error", err)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	if request.AccountId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id is required")}))
		return
	}

	if request.KbId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: kb_id is required")}))
		return
	}

	if request.AgentId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: agent_id is required")}))
		return
	}

	// Check if user has access to account
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeCreate) &&
		!grantedWrite(context.GetSecurityContext(), request.AccountId, moduleAiKbs) {
		c.JSON(403, BuildApiResponse(nil, []error{
			common.Error{Message: errorKBUserAccessMessage},
		}))
		return
	}

	resp, err := knowledge.MapKBToAgent(context, request.AccountId, request.KbId, request.AgentId, request.AlwaysLoad)
	if err != nil {
		slog.Error("kb: failed to map KB to agent", "error", err, "kb_id", request.KbId, "agent_id", request.AgentId)
		c.JSON(kbAlwaysLoadStatus(err), BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	c.JSON(200, BuildApiResponse(resp, nil))
}

func kbUnmapFromAgent(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbUnmapFromAgentRequest
	err := common.DecodeMapToStruct(payload, &request)
	if err != nil {
		slog.Error("kb: error binding request", "error", err)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	if request.AccountId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id is required")}))
		return
	}

	if request.KbId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: kb_id is required")}))
		return
	}

	if request.AgentId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: agent_id is required")}))
		return
	}

	// Check if user has access to account
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeCreate) &&
		!grantedWrite(context.GetSecurityContext(), request.AccountId, moduleAiKbs) {
		c.JSON(403, BuildApiResponse(nil, []error{
			common.Error{Message: errorKBUserAccessMessage},
		}))
		return
	}

	err = knowledge.UnmapKBFromAgent(context, request.AccountId, request.KbId, request.AgentId)
	if err != nil {
		slog.Error("kb: failed to unmap KB from agent", "error", err, "kb_id", request.KbId, "agent_id", request.AgentId)
		c.JSON(500, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	c.JSON(200, BuildApiResponse(map[string]string{"status": "ok"}, nil))
}

func kbListAgentsWithCounts(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbListAgentsWithCountsRequest
	err := common.DecodeMapToStruct(payload, &request)
	if err != nil {
		slog.Error("kb: error binding request", "error", err)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	if request.AccountId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id is required")}))
		return
	}

	// Check if user has access to account
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiAgents, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{
			common.Error{Message: errorKBUserAccessMessage},
		}))
		return
	}

	resp, err := knowledge.ListAgentsWithKBCounts(context, request.AccountId)
	if err != nil {
		slog.Error("kb: failed to list agents with KB counts", "error", err)
		c.JSON(500, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	c.JSON(200, BuildApiResponse(resp, nil))
}

func kbListMappings(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbListMappingsRequest
	err := common.DecodeMapToStruct(payload, &request)
	if err != nil {
		slog.Error("kb: error binding request", "error", err)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	if request.AccountId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id is required")}))
		return
	}

	// Check if user has access to account
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiKbs, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{
			common.Error{Message: errorKBUserAccessMessage},
		}))
		return
	}

	resp, err := knowledge.ListKBAgentMappings(context, request.AccountId, moduleAiKbs)
	if err != nil {
		slog.Error("kb: failed to list KB-agent mappings", "error", err)
		c.JSON(500, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	c.JSON(200, BuildApiResponse(resp, nil))
}

func kbListKBAgents(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbListKBAgentsRequest
	err := common.DecodeMapToStruct(payload, &request)
	if err != nil {
		slog.Error("kb: error binding request", "error", err)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	if request.AccountId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id is required")}))
		return
	}

	if request.KbId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: kb_id is required")}))
		return
	}

	// Check if user has access to account
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiAgents, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{
			common.Error{Message: errorKBUserAccessMessage},
		}))
		return
	}

	resp, err := knowledge.ListKBAgents(context, request.AccountId, request.KbId)
	if err != nil {
		slog.Error("kb: failed to list KB agents", "error", err, "kb_id", request.KbId)
		c.JSON(500, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	c.JSON(200, BuildApiResponse(resp, nil))
}

// Route handler registration
func kbGetLoadHistory(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbLoadHistoryRequest
	if err := common.DecodeMapToStruct(payload, &request); err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if request.AccountId == "" || request.KbId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id and kb_id are required")}))
		return
	}
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiKbs, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{common.Error{Message: errorKBUserAccessMessage}}))
		return
	}
	resp, err := knowledge.GetKBLoadHistory(context, request.AccountId, request.KbId)
	if err != nil {
		c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	c.JSON(200, BuildApiResponse(resp, nil))
}

func kbDocumentsStatus(err error) int {
	if strings.Contains(err.Error(), "permission") {
		return 403
	}
	if strings.Contains(err.Error(), "not found") {
		return 404
	}
	if strings.Contains(err.Error(), "cannot be marked") || strings.Contains(err.Error(), "does not belong") {
		return 400
	}
	return 500
}

func kbListDocuments(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbDocumentsRequest
	if err := common.DecodeMapToStruct(payload, &request); err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if request.AccountId == "" || request.KbId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id and kb_id are required")}))
		return
	}
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiKbs, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{common.Error{Message: errorKBUserAccessMessage}}))
		return
	}
	resp, err := knowledge.ListKBDocuments(context, request.AccountId, request.KbId, request.Limit, request.Offset)
	if err != nil {
		slog.Error("kb: failed to list documents", "error", err, "kb_id", request.KbId)
		c.JSON(kbDocumentsStatus(err), BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	c.JSON(200, BuildApiResponse(resp, nil))
}

func kbGetDocument(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbDocumentsRequest
	if err := common.DecodeMapToStruct(payload, &request); err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if request.AccountId == "" || request.KbId == "" || request.DocumentId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id, kb_id and document_id are required")}))
		return
	}
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiKbs, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{common.Error{Message: errorKBUserAccessMessage}}))
		return
	}
	resp, err := knowledge.GetKBDocument(context, request.AccountId, request.KbId, request.DocumentId)
	if err != nil {
		slog.Error("kb: failed to get document", "error", err, "kb_id", request.KbId)
		c.JSON(kbDocumentsStatus(err), BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	c.JSON(200, BuildApiResponse(resp, nil))
}

// kbGenerateDocumentPlan starts reviewing one document as an SOP (#38459) and
// returns at once with the review's state; ai_get_kb_document_plan reads the
// plan when it is done (#44600). It is a job that costs a model call, so it
// needs the same Execute access as syncing a knowledge base, not just read access.
func kbGenerateDocumentPlan(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbDocumentsRequest
	if err := common.DecodeMapToStruct(payload, &request); err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if request.AccountId == "" || request.KbId == "" || request.DocumentId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id, kb_id and document_id are required")}))
		return
	}
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeUpdate) &&
		!grantedRun(context.GetSecurityContext(), request.AccountId, moduleAiKbs) {
		c.JSON(403, BuildApiResponse(nil, []error{common.Error{Message: errorKBUserAccessMessage}}))
		return
	}
	if budget.CheckBudgetAndRespond(c, context.GetSecurityContext().GetTenantId(), request.AccountId, budget.ModuleUserInvestigation, context.GetLogger()) {
		return
	}
	state, err := knowledge.StartKBDocumentReview(context, request.AccountId, request.KbId, request.DocumentId, kbDocumentPlanMessage)
	if err != nil {
		context.GetLogger().Error("kb: failed to start document review", "error", err, "kb_id", request.KbId)
		if errors.Is(err, knowledge.ErrKBDocumentReviewBusy) || errors.Is(err, knowledge.ErrKBDocumentReviewFinishing) {
			c.JSON(503, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: "kb: the review could not be started; try again"}}))
		return
	}
	c.JSON(200, BuildApiResponse(state, nil))
}

// kbGetDocumentPlan returns the state of a document's latest review: running,
// done with the plan, failed with its message, or none (#44600). A finished
// review is stored, so it is still there when the document is reopened (#44657).
func kbGetDocumentPlan(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbDocumentsRequest
	if err := common.DecodeMapToStruct(payload, &request); err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if request.AccountId == "" || request.KbId == "" || request.DocumentId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id, kb_id and document_id are required")}))
		return
	}
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiKbs, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{common.Error{Message: errorKBUserAccessMessage}}))
		return
	}
	state, err := knowledge.GetKBDocumentReview(context, request.AccountId, request.KbId, request.DocumentId)
	if err != nil {
		// Not "none": that would offer a new, paid review of a document that has one.
		context.GetLogger().Error("kb: failed to read document review", "error", err, "kb_id", request.KbId)
		c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: "kb: the document's review could not be read; try again"}}))
		return
	}
	c.JSON(200, BuildApiResponse(state, nil))
}

// kbListSOPReviews lists every SOP in the account's knowledge bases with its
// coverage from the latest stored review, under a summary of them (#44658).
func kbListSOPReviews(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbDocumentsRequest
	if err := common.DecodeMapToStruct(payload, &request); err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if request.AccountId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id is required")}))
		return
	}
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiKbs, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{common.Error{Message: errorKBUserAccessMessage}}))
		return
	}
	list, err := knowledge.ListSOPReviews(context, request.AccountId)
	if err != nil {
		context.GetLogger().Error("kb: failed to list SOP reviews", "error", err)
		c.JSON(kbDocumentsStatus(err), BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	c.JSON(200, BuildApiResponse(list, nil))
}

// kbDocumentPlanMessage is the text a failed review shows the user. An
// unexpected failure (database, search index) keeps its detail in the log only.
func kbDocumentPlanMessage(err error) string {
	if kbDocumentPlanStatus(err) >= 500 && !errors.Is(err, knowledge.ErrSOPReviewNoCatalog) && !errors.Is(err, knowledge.ErrSOPReviewModel) {
		return "kb: the document could not be reviewed; try again"
	}
	return err.Error()
}

// kbDocumentPlanStatus maps the review's own errors to a status; anything else
// came from loading the document and keeps that mapping.
func kbDocumentPlanStatus(err error) int {
	switch {
	case errors.Is(err, knowledge.ErrSOPReviewNoText), errors.Is(err, knowledge.ErrSOPReviewUnsupported):
		return 422
	case errors.Is(err, knowledge.ErrSOPReviewNoCatalog):
		return 503
	case errors.Is(err, knowledge.ErrSOPReviewModel):
		return 502
	default:
		return kbDocumentsStatus(err)
	}
}

func kbGetDocumentSource(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbDocumentsRequest
	if err := common.DecodeMapToStruct(payload, &request); err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if request.AccountId == "" || request.KbId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id and kb_id are required")}))
		return
	}
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiKbs, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{common.Error{Message: errorKBUserAccessMessage}}))
		return
	}
	resp, err := knowledge.GetKBDocumentSource(context, request.AccountId, request.KbId, request.ContentHash)
	if err != nil {
		slog.Error("kb: failed to get document source", "error", err, "kb_id", request.KbId)
		c.JSON(kbDocumentsStatus(err), BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	c.JSON(200, BuildApiResponse(resp, nil))
}

func kbListRunDocuments(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbDocumentsRequest
	if err := common.DecodeMapToStruct(payload, &request); err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if request.AccountId == "" || request.KbId == "" || request.RunId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id, kb_id and run_id are required")}))
		return
	}
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiKbs, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{common.Error{Message: errorKBUserAccessMessage}}))
		return
	}
	resp, err := knowledge.ListKBRunDocuments(
		context, request.AccountId, request.KbId, request.RunId, request.Limit, request.Offset)
	if err != nil {
		slog.Error("kb: failed to list run documents", "error", err, "kb_id", request.KbId)
		c.JSON(kbDocumentsStatus(err), BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	c.JSON(200, BuildApiResponse(resp, nil))
}

// kbUpsertDocumentCategory marks a single document Fact or SOP, or clears the
// mark when note_category is empty. Write access, unlike the read-only document
// endpoints: a document marked as an SOP is one agents are told to follow.
func kbUpsertDocumentCategory(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbSetDocumentCategoryRequest
	if err := common.DecodeMapToStruct(payload, &request); err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if request.AccountId == "" || request.KbId == "" || request.DocumentKey == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id, kb_id and document_key are required")}))
		return
	}
	if !knowledge.ValidKBNoteCategory(request.NoteCategory) {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: note_category must be 'sop', 'fact', 'excluded', or empty to clear")}))
		return
	}
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeUpdate) &&
		!grantedWrite(context.GetSecurityContext(), request.AccountId, moduleAiKbs) {
		c.JSON(403, BuildApiResponse(nil, []error{common.Error{Message: errorKBUserAccessMessage}}))
		return
	}
	err := knowledge.SetKBDocumentCategory(context, request.AccountId, request.KbId, request.DocumentKey, request.NoteCategory)
	if err != nil {
		slog.Error("kb: failed to set document category", "error", err, "kb_id", request.KbId)
		c.JSON(kbDocumentsStatus(err), BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	c.JSON(200, BuildApiResponse(map[string]any{
		"status":        "ok",
		"kb_id":         request.KbId,
		"document_key":  request.DocumentKey,
		"note_category": request.NoteCategory,
	}, nil))
}

// kbUpdateVisibility moves a knowledge base between account and organisation
// scope, or changes which accounts an organisation KB reaches. Tenant admins,
// or a tenant-wide ai_kbs:Write grant (checked by the service against the KB's
// organisation).
func kbUpdateVisibility(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbUpdateVisibilityRequest
	if err := common.DecodeMapToStruct(payload, &request); err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if request.KbId == "" || !knowledge.ValidKBVisibility(request.Visibility) {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: kb_id and a valid visibility are required")}))
		return
	}
	// A tenant-wide ai_kbs:Write grant may also share a KB; the service pins it
	// to the KB's tenant.
	if !orgKBWriter(context) && !context.GetSecurityContext().HasTenantWideGrant(moduleAiKbs, "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{common.Error{Message: errorKBUserAccessMessage}}))
		return
	}
	resp, err := knowledge.SetKnowledgebaseVisibility(context, request.KbId, request.Visibility, request.AccountIds, request.TargetAccountId)
	if err != nil {
		slog.Error("kb: failed to change visibility", "error", err, "kb_id", request.KbId)
		c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	c.JSON(200, BuildApiResponse(resp, nil))
}

// kbUpdateAccountOverride switches an organisation knowledge base on or off
// for one account.
func kbUpdateAccountOverride(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbAccountOverrideRequest
	if err := common.DecodeMapToStruct(payload, &request); err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if request.AccountId == "" || request.KbId == "" || request.Enabled == nil {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id, kb_id and enabled are required")}))
		return
	}
	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeUpdate) &&
		!grantedWrite(context.GetSecurityContext(), request.AccountId, moduleAiKbs) {
		c.JSON(403, BuildApiResponse(nil, []error{common.Error{Message: errorKBUserAccessMessage}}))
		return
	}
	if err := knowledge.SetKBAccountOverride(context, request.AccountId, request.KbId, *request.Enabled); err != nil {
		slog.Error("kb: failed to set account override", "error", err, "kb_id", request.KbId)
		c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	c.JSON(200, BuildApiResponse(map[string]any{"status": "ok", "id": request.KbId, "enabled": *request.Enabled}, nil))
}

// kbListAccountOverrides lists the per-account switches of an organisation KB.
func kbListAccountOverrides(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbListAccountOverridesRequest
	if err := common.DecodeMapToStruct(payload, &request); err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if request.KbId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: kb_id is required")}))
		return
	}
	resp, err := knowledge.ListKBAccountOverrides(context, request.KbId)
	if err != nil {
		c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	c.JSON(200, BuildApiResponse(resp, nil))
}

func kbRetrigger(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbRetriggerRequest
	if err := common.DecodeMapToStruct(payload, &request); err != nil {
		c.JSON(400, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	if (request.AccountId == "" && !orgKBWriter(context)) || request.KbId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id and kb_id are required")}))
		return
	}
	if request.AccountId != "" && !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeUpdate) &&
		!grantedRun(context.GetSecurityContext(), request.AccountId, moduleAiKbs) {
		c.JSON(403, BuildApiResponse(nil, []error{common.Error{Message: errorKBUserAccessMessage}}))
		return
	}
	err := knowledge.RetriggerKnowledgebase(context, request.AccountId, request.KbId)
	if err != nil {
		c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
		return
	}
	c.JSON(200, BuildApiResponse(map[string]string{"status": "ok", "id": request.KbId}, nil))
}

// kbTestRetrieval answers "what would an agent actually retrieve for this
// question?" It runs the real KB pre-step retrieval path (same search, dedup
// and attribution) and reports each document with the reason it would or would
// not reach the prompt. Read-only: it writes nothing and is not billed to the
// account's token usage.
func kbTestRetrieval(c *gin.Context, context *security.RequestContext, payload map[string]any) {
	var request kbTestRetrievalRequest
	err := common.DecodeMapToStruct(payload, &request)
	if err != nil {
		slog.Error("kb: error binding request", "error", err)
		c.JSON(400, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	if request.AccountId == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: account_id is required")}))
		return
	}
	if strings.TrimSpace(request.Query) == "" {
		c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: query is required")}))
		return
	}

	if !context.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
		!granted(context.GetSecurityContext(), request.AccountId, moduleAiKbs, "Read", "Write") {
		c.JSON(403, BuildApiResponse(nil, []error{
			common.Error{Message: errorKBUserAccessMessage},
		}))
		return
	}

	result, err := agentcore.ProbeKBRetrieval(context, request.AccountId, request.AgentId, request.KbId, request.Query)
	if err != nil {
		slog.Error("kb: test retrieval failed", "error", err, "agent_id", request.AgentId, "kb_id", request.KbId)
		c.JSON(500, BuildApiResponse(nil, []error{
			common.Error{Message: err.Error()},
		}))
		return
	}

	c.JSON(200, BuildApiResponse(result, nil))
}

func handleKnowledgebaseApis(r *gin.Engine, tracer trace.Tracer, meter metric.Meter) {
	groupV2 := r.Group("/v1/knowledgebases")

	groupV2.POST("", func(c *gin.Context) {
		var actionRequest ActionRequest
		err := c.ShouldBindJSON(&actionRequest)
		if err != nil {
			slog.Error("kb: error binding rpc request", "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{Message: "kb: " + err.Error()},
			}))
			return
		}

		if actionRequest.Action.Name == "" {
			c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: invalid payload, action.name is required")}))
			return
		}

		context, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.With())
		if err != nil {
			c.JSON(401, BuildApiResponse(nil, []error{err}))
			return
		}

		payload := actionRequest.Input
		if rawRequest, ok := payload["request"]; ok {
			if castedRequest, castOk := rawRequest.(map[string]any); castOk {
				payload = castedRequest
			}
		}

		switch actionRequest.Action.Name {
		case "ai_create_kb":
			common.MetricsApiRequestsTotal("kb_create")
			kbCreate(c, context, payload)
		case "ai_get_kb":
			common.MetricsApiRequestsTotal("kb_get")
			kbGet(c, context, payload)
		case "ai_get_kb_limits":
			common.MetricsApiRequestsTotal("kb_get_limits")
			c.JSON(200, BuildApiResponse(kbLimits(), nil))
		case "ai_list_kb":
			common.MetricsApiRequestsTotal("kb_list")
			kbList(c, context, payload)
		case "ai_update_kb":
			common.MetricsApiRequestsTotal("kb_update")
			kbUpdate(c, context, payload)
		case "ai_update_kb_enabled":
			common.MetricsApiRequestsTotal("kb_update_enabled")
			kbUpdateEnabled(c, context, payload)
		case "ai_get_triage_policy_state":
			common.MetricsApiRequestsTotal("kb_get_triage_policy_state")
			kbGetTriagePolicyState(c, context, payload)
		case "ai_delete_kb":
			common.MetricsApiRequestsTotal("kb_delete")
			kbDelete(c, context, payload)
		case "ai_list_agent_kbs":
			common.MetricsApiRequestsTotal("kb_list_agent_kbs")
			kbListAgentKBs(c, context, payload)
		case "ai_map_kb_to_agent", "ai_create_kb_mapping":
			common.MetricsApiRequestsTotal("kb_map_to_agent")
			kbMapToAgent(c, context, payload)
		case "ai_unmap_kb_from_agent", "ai_delete_kb_mapping":
			common.MetricsApiRequestsTotal("kb_unmap_from_agent")
			kbUnmapFromAgent(c, context, payload)
		case "ai_list_agents_with_kb_counts":
			common.MetricsApiRequestsTotal("kb_list_agents_with_counts")
			kbListAgentsWithCounts(c, context, payload)
		case "ai_list_kb_agent_mappings":
			common.MetricsApiRequestsTotal("kb_list_mappings")
			kbListMappings(c, context, payload)
		case "ai_list_kb_agents":
			common.MetricsApiRequestsTotal("kb_list_kb_agents")
			kbListKBAgents(c, context, payload)
		case "ai_get_kb_load_history":
			common.MetricsApiRequestsTotal("kb_get_load_history")
			kbGetLoadHistory(c, context, payload)
		case "ai_list_kb_documents":
			common.MetricsApiRequestsTotal("kb_list_documents")
			kbListDocuments(c, context, payload)
		case "ai_get_kb_document":
			common.MetricsApiRequestsTotal("kb_get_document")
			kbGetDocument(c, context, payload)
		case "ai_upsert_kb_document_category":
			common.MetricsApiRequestsTotal("kb_upsert_document_category")
			kbUpsertDocumentCategory(c, context, payload)
		case "ai_get_kb_document_source":
			common.MetricsApiRequestsTotal("kb_get_document_source")
			kbGetDocumentSource(c, context, payload)
		case "ai_generate_kb_document_plan":
			common.MetricsApiRequestsTotal("kb_generate_document_plan")
			kbGenerateDocumentPlan(c, context, payload)
		case "ai_get_kb_document_plan":
			common.MetricsApiRequestsTotal("kb_get_document_plan")
			kbGetDocumentPlan(c, context, payload)
		case "ai_list_sop_reviews":
			common.MetricsApiRequestsTotal("kb_list_sop_reviews")
			kbListSOPReviews(c, context, payload)
		case "ai_list_kb_run_documents":
			common.MetricsApiRequestsTotal("kb_list_run_documents")
			kbListRunDocuments(c, context, payload)
		case "ai_list_kb_retrieval":
			common.MetricsApiRequestsTotal("kb_test_retrieval")
			kbTestRetrieval(c, context, payload)
		case "ai_retrigger_kb", "ai_sync_kb":
			common.MetricsApiRequestsTotal("kb_retrigger")
			kbRetrigger(c, context, payload)
		case "ai_update_kb_visibility":
			common.MetricsApiRequestsTotal("kb_update_visibility")
			kbUpdateVisibility(c, context, payload)
		case "ai_update_kb_account_override":
			common.MetricsApiRequestsTotal("kb_update_account_override")
			kbUpdateAccountOverride(c, context, payload)
		case "ai_list_kb_account_overrides":
			common.MetricsApiRequestsTotal("kb_list_account_overrides")
			kbListAccountOverrides(c, context, payload)
		case "ai_create_kb_skill_source":
			common.MetricsApiRequestsTotal("kb_create_skill_source")
			kbCreateSkillSource(c, context, payload)
		case "ai_list_kb_skill_sources":
			common.MetricsApiRequestsTotal("kb_list_skill_sources")
			kbListSkillSources(c, context, payload)
		case "ai_update_kb_skill_source":
			common.MetricsApiRequestsTotal("kb_update_skill_source")
			kbUpdateSkillSourceVisibility(c, context, payload)
		case "ai_sync_kb_skill_source":
			common.MetricsApiRequestsTotal("kb_sync_skill_source")
			kbSyncSkillSource(c, context, payload)
		case "ai_delete_kb_skill_source":
			common.MetricsApiRequestsTotal("kb_delete_skill_source")
			kbDeleteSkillSource(c, context, payload)
		default:
			c.JSON(400, BuildApiResponse(nil, []error{errors.New("kb: invalid payload, unsupported action")}))
		}
	})
}
