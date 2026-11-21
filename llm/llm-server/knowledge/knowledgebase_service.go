package knowledge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"nudgebee/llm/audit"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// Worker pool for async KB embedding generation
var kbEmbeddingWorkerPool *common.WorkerPool

// CacheNamespaceLlmKbMapping caches ListAgentKBs results as marshalled
// []Knowledgebase.
//
// The `_v4` suffix refreshes context tags while preserving the production
// `_v3` integration collection identity change. The `_v2` suffix retired
// the pre-`enabled` cache shape. Entries written
// before this change carry no "enabled" key, so unmarshalling one into the
// current struct yields Enabled=false on every row — under Redis (the
// CacheProvider on deployed envs) those entries outlive the rollout and would
// have made every KB look switched off for up to the 30-minute TTL. Bump this
// suffix again if the cached value shape ever changes in a way old entries
// cannot satisfy. v5: #40605 folded integration KBs into organisation rows, so
// cached menus can name deleted per-account KB ids. v6: #40899 added the link's
// always_load flag, which v5 entries lack.
const CacheNamespaceLlmKbMapping = "llm_kb_mapping_v6"

// CacheNamespaceLlmSkillContent caches individual skill content fetched by load_skills.
// Declared here (in tools/core) so KB update/delete paths can invalidate it.
// v2: see CacheNamespaceLlmKbMapping (#40605).
const CacheNamespaceLlmSkillContent = "llm_skill_content_v2"

// KBAgentWildcard is the agent_id a knowledge base is mapped to when the user
// picks "All agents" in the KB form. It is stored as an ordinary row in
// llm_kb_agent_mappings, so every mapping read in this file — and the
// mapping-existence INNER JOINs behind load_skills — picks it up with no query
// special-casing: callers just append the sentinel to the agent-name list they
// look up (see WithKBAgentWildcard). Map/unmap invalidate the per-agent cache
// key for "*" exactly as they do for a real agent.
//
// The sentinel deliberately stays out of the agents-tab per-agent mapping modal:
// "all agents" is a KB-level setting, and letting one agent's modal unmap it
// would silently strip the KB from every other agent.
const KBAgentWildcard = "*"

// WithKBAgentWildcard returns names plus the all-agents sentinel.
//
// The result is always a fresh slice: callers pass a slice whose backing array
// is shared (the executor re-slices ownSkillNames into skillAgentNames), and an
// in-place append would clobber the neighbouring element.
func WithKBAgentWildcard(names []string) []string {
	out := make([]string, 0, len(names)+1)
	out = append(out, names...)
	return append(out, KBAgentWildcard)
}

// KB cache entries carry no TTL under the redis cache provider: common.CacheSet
// only attaches an expiration when the caller passes one, and the
// CacheNamespaceWithExpiration options in init() configure the in-memory store
// only. A missed invalidation is therefore permanent, not a 15/30-minute
// window — every create, update and delete must clear both the per-name skill
// bodies and the per-agent skill menus.

// invalidateSkillContentCache drops the cached body of each supplied name.
// Callers must pass every name the KB has been known by: load_skills keys on
// the name the model asks for, not the KB id, so after a rename it is the OLD
// name's entry that keeps serving stale content.
func invalidateSkillContentCache(accountId string, names ...string) {
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		key := fmt.Sprintf("skill:%s:%s", accountId, name)
		if err := common.CacheDelete(CacheNamespaceLlmSkillContent, key); err != nil {
			slog.Warn("kb: failed to invalidate skill content cache", "error", err, "key", key)
		}
	}
}

// invalidateKBMappingCache drops the cached per-agent skill menu (the
// `<skill-lists>` block built from ListAgentKBs) for each supplied agent.
func invalidateKBMappingCache(accountId string, agentIds ...string) {
	invalidateAlwaysLoadCache(accountId)
	for _, agentId := range agentIds {
		if agentId == "" {
			continue
		}
		key := fmt.Sprintf("kb_mapping:%s:%s", accountId, agentId)
		if err := common.CacheDelete(CacheNamespaceLlmKbMapping, key); err != nil {
			slog.Warn("kb: failed to invalidate KB mapping cache", "error", err, "key", key)
		}
	}
}

// kbMappedAgentIds returns the agents a KB is mapped to. ok is false when the
// lookup fails, so callers can fall back to a namespace-wide clear instead of
// leaving a menu pinned to a name that no longer exists. Read it before
// deleting the KB — the mapping rows go with it.
func kbMappedAgentIds(dbms *common.DatabaseManager, accountId, kbId string) ([]string, bool) {
	var agentIds []string
	if err := dbms.Db.Select(&agentIds,
		`SELECT agent_id FROM llm_kb_agent_mappings WHERE kb_id = $1 AND account_id = $2`,
		kbId, accountId); err != nil {
		slog.Error("kb: failed to list mapped agents for cache invalidation", "error", err, "kb_id", kbId)
		return nil, false
	}
	return agentIds, true
}

// invalidateKBCaches clears every cached view of one KB: the skill bodies under
// each supplied name, and the skill menu of every agent it is mapped to.
func invalidateKBCaches(dbms *common.DatabaseManager, accountId, kbId string, names ...string) {
	invalidateSkillContentCache(accountId, names...)
	invalidateIfOrgKBNameClash(dbms, accountId, names...)
	if kbId == "" {
		return
	}
	agentIds, ok := kbMappedAgentIds(dbms, accountId, kbId)
	if !ok {
		if err := common.CacheClear(CacheNamespaceLlmKbMapping); err != nil {
			slog.Error("kb: failed to clear KB mapping cache", "error", err)
		}
		return
	}
	invalidateKBMappingCache(accountId, agentIds...)
}

func init() {
	workerCount := 3 // Default worker count for KB embeddings
	if config.Config.AsyncApiWorkerCount > 0 {
		workerCount = config.Config.AsyncApiWorkerCount
	}
	kbEmbeddingWorkerPool = common.NewWorkerPool("kb_embedding", workerCount, workerCount*10)
	common.CacheCreateNamespace(CacheNamespaceLlmKbMapping, common.CacheNamespaceWithExpiration(30*time.Minute))
	common.CacheCreateNamespace(CacheNamespaceLlmSkillContent, common.CacheNamespaceWithExpiration(15*time.Minute))
}

// Knowledgebase represents an account-scoped knowledge base
type Knowledgebase struct {
	Id        string `json:"id" db:"id"`
	TenantId  string `json:"tenant_id" db:"tenant_id"`
	AccountId string `json:"account_id" db:"account_id"`
	// Visibility is account (owned by AccountId), organisation or
	// selected_accounts; the last two are organisation KBs with an empty
	// AccountId. Empty when the query did not select it.
	Visibility    string `json:"visibility,omitempty" db:"visibility"`
	Name          string `json:"name" db:"name"`
	Description   string `json:"description,omitempty" db:"description"`
	Data          string `json:"data,omitempty" db:"data"` // Omit in list responses
	DataFormat    string `json:"data_format" db:"data_format"`
	DataFilename  string `json:"data_filename" db:"data_filename"`
	DataSizeBytes int64  `json:"data_size_bytes" db:"data_size_bytes"`
	Status        string `json:"status" db:"status"`
	// Enabled is the user's on/off switch, independent of Status (the load
	// lifecycle). A disabled KB is never searched, listed as a loadable skill,
	// or injected into an agent prompt — see UsableForAgents. Every SELECT that
	// scans into this struct MUST project kb.enabled: a query that omits it
	// leaves the field false and silently hides a live KB.
	Enabled       bool    `json:"enabled" db:"enabled"`
	KBType        string  `json:"kb_type" db:"kb_type"`                         // Type: manual or integration
	KBSource      *string `json:"kb_source,omitempty" db:"kb_source"`           // Source: confluence, servicenow (null for manual)
	IntegrationId *string `json:"integration_id,omitempty" db:"integration_id"` // Link to integrations table (null for manual)
	// NoteCategory controls manual knowledge treatment: sop is procedural;
	// fact, empty and legacy categories are reference material.
	NoteCategory string `json:"note_category,omitempty" db:"note_category"`
	// ContextTags are scope labels (e.g. "Service: auth-svc") captured on a note.
	// pq.StringArray, not []string: the struct is sqlx-StructScan'd and
	// database/sql cannot scan a Postgres TEXT[] into a plain []string.
	ContextTags   pq.StringArray `json:"context_tags" db:"context_tags"`
	CreatedBy     string         `json:"created_by,omitempty" db:"created_by"` // Display name, not UUID
	UpdatedBy     string         `json:"updated_by,omitempty" db:"updated_by"` // Display name, not UUID
	CreatedAt     time.Time      `json:"created_at" db:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at" db:"updated_at"`
	DocumentCount *int           `json:"document_count,omitempty" db:"document_count"`
	// SourceId links a skill synced from a skill source (read-only here).
	SourceId *string `json:"source_id,omitempty" db:"source_id"`
	// SkillMeta holds an Agent Skills folder's details (source path, commit,
	// requirements, warnings, file list). Never the file contents.
	SkillMeta    *json.RawMessage `json:"skill_meta,omitempty" db:"skill_meta"`
	LastLoadedAt *time.Time       `json:"last_loaded_at,omitempty" db:"last_loaded_at"`
	// ErrorMessage carries the reason for the most recent failed load when
	// Status == "error", letting the card show *why* a KB failed. Persisted on
	// the KB row (set wherever status flips to error, cleared on
	// processing/active) rather than derived from rag_embedding_token_usage, so
	// it covers llm-server-side failures that never reach the rag-server and
	// thus leave no token-usage row. Nil for non-error KBs.
	ErrorMessage *string `json:"error_message,omitempty" db:"error_message"`
	// AccountName is the human-readable name of the owning cloud account,
	// joined from cloud_accounts at read time. Populated only by the
	// tenant-wide list path so the b-Cortex KB tab can render an Account
	// column when no single account is in scope; per-account list calls
	// leave it empty (the page already knows which account it's on).
	AccountName string `json:"account_name,omitempty" db:"account_name"`
	// SwitchedOff marks an organisation KB the queried account switched off.
	// Only ListKnowledgebases sets it; such a KB is listed so the account can
	// switch it back on, and no other read returns it.
	SwitchedOff bool `json:"switched_off,omitempty" db:"-"`
	// AlwaysLoad is the agent link's always-load flag. Only the per-agent read
	// (ListAgentKBs) selects it; other reads leave it false.
	AlwaysLoad bool `json:"always_load" db:"always_load"`
	// Merged in by attachCapabilitySummaries after the main query, not by
	// StructScan.
	Kinds        []string `json:"kinds,omitempty"`
	Shapes       []string `json:"shapes,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	// CapabilityDetails resolves each name in Capabilities against the
	// platform_capability rows of llm_kb_capability_entries.
	CapabilityDetails []CapabilityDetail `json:"capability_details,omitempty"`
}

type CapabilityDetail struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Surface     string `json:"surface,omitempty"`
	Scope       string `json:"scope,omitempty"`
}

// UsableForAgents reports whether this KB may supply content to an agent.
//
// Two independent gates, and both must hold:
//   - Status == "active" — indexing finished, so there is content to serve.
//   - Enabled            — the user has not switched the KB off.
//
// Single-sourced so a new consumer cannot honour one gate and forget the other.
// The SQL-side equivalent is `kb.status = 'active' AND kb.enabled`.
func (kb Knowledgebase) UsableForAgents() bool {
	return kb.Status == string(KBStatusActive) && kb.Enabled
}

// KBLoadHistoryEntry represents a single load history record from rag_embedding_token_usage.
type KBLoadHistoryEntry struct {
	Id                    string    `json:"id" db:"id"`
	DocumentCount         int       `json:"document_count" db:"document_count"`
	ExpectedDocumentCount *int      `json:"expected_document_count,omitempty" db:"expected_document_count"`
	TotalTokens           int64     `json:"total_tokens" db:"total_tokens"`
	EmbeddingProvider     *string   `json:"embedding_provider,omitempty" db:"embedding_provider"`
	EmbeddingModel        *string   `json:"embedding_model,omitempty" db:"embedding_model"`
	RequestStatus         string    `json:"request_status" db:"request_status"`
	ErrorMessage          *string   `json:"error_message,omitempty" db:"error_message"`
	TriggerType           *string   `json:"trigger_type,omitempty" db:"trigger_type"`
	TriggeredBy           *string   `json:"triggered_by,omitempty" db:"triggered_by"`
	LoadDurationSeconds   *float64  `json:"load_duration_seconds,omitempty" db:"load_duration_seconds"`
	CreatedAt             time.Time `json:"created_at" db:"created_at"`
}

// KBAgentMapping represents a many-to-many mapping between KB and agents
type KBAgentMapping struct {
	KbId      string `json:"kb_id" db:"kb_id"`
	AgentId   string `json:"agent_id" db:"agent_id"`
	AccountId string `json:"account_id" db:"account_id"`
	// AlwaysLoad puts the skill's full text into the agent's prompt on every
	// run instead of leaving it to search (#40899).
	AlwaysLoad bool      `json:"always_load" db:"always_load"`
	CreatedBy  string    `json:"created_by,omitempty" db:"created_by"` // Display name, not UUID
	UpdatedBy  string    `json:"updated_by,omitempty" db:"updated_by"` // Display name, not UUID
	CreatedAt  time.Time `json:"created_at" db:"created_at"`
	UpdatedAt  time.Time `json:"updated_at" db:"updated_at"`
}

// KnowledgebaseStatus represents the processing status
type KnowledgebaseStatus string

const (
	KBStatusActive     KnowledgebaseStatus = "active"
	KBStatusProcessing KnowledgebaseStatus = "processing"
	KBStatusError      KnowledgebaseStatus = "error"
	KBStatusArchived   KnowledgebaseStatus = "archived"
)

// Knowledgebase types — manual (user-created) vs integration (synced from an
// external system such as Confluence or ServiceNow). An alert playbook is
// internal per-alert state written by event analysis: it is never listed,
// embedded, mapped to an agent or changed through the knowledge base APIs.
const (
	KBTypeManual        = "manual"
	KBTypeIntegration   = "integration"
	KBTypeAlertPlaybook = "alert_playbook"
)

// KnowledgebaseFormat represents supported file formats
type KnowledgebaseFormat string

const (
	KBFormatJSON KnowledgebaseFormat = "json"
	KBFormatXML  KnowledgebaseFormat = "xml"
	KBFormatCSV  KnowledgebaseFormat = "csv"
	KBFormatText KnowledgebaseFormat = "text"
	KBFormatPDF  KnowledgebaseFormat = "pdf"
)

// Error constants
const (
	errKBAccountIDRequired = "account ID is required"
	errKBNameRequired      = "please provide a name for the knowledgebase"
	errKBNameInvalid       = "knowledgebase name must start with a letter and contain only letters, numbers, spaces, hyphens, underscores, or colons (3-100 characters)"
	errKBIDRequired        = "knowledgebase ID is required"
	errKBDataRequired      = "please provide content for the knowledgebase"
	errKBFormatRequired    = "file format is required"
	errKBFormatInvalid     = "unsupported file format. Please use JSON, XML, CSV, Text, or PDF"
	errKBFilenameRequired  = "filename is required"
	errKBAlreadyExists     = "a knowledgebase with this name already exists in your account"
	errKBNotFound          = "knowledgebase not found"
	errKBUnauthorized      = "you don't have permission to access this knowledgebase"
	errKBIntegrationDelete = "integration knowledge bases are managed by the integration; disable the integration to remove it"
	errKBDisabled          = "this knowledgebase is disabled; enable it before re-syncing"
)

// Log messages
const (
	logKBFailedDBManager = "kb: failed to get database manager"
	logKBFailedQuery     = "kb: failed to execute query"
	logKBFailedScan      = "kb: failed to scan row"
)

// ValidateFormat checks if the format is supported
func ValidateKBFormat(format string) error {
	validFormats := map[string]bool{
		string(KBFormatJSON): true,
		string(KBFormatXML):  true,
		string(KBFormatCSV):  true,
		string(KBFormatText): true,
		string(KBFormatPDF):  true,
	}

	if !validFormats[format] {
		return errors.New(errKBFormatInvalid)
	}
	return nil
}

// CreateKnowledgebase creates a new knowledge base with vector embeddings
func CreateKnowledgebase(sc *security.RequestContext, accountId string, kb Knowledgebase) (Knowledgebase, error) {
	if accountId == "" {
		return Knowledgebase{}, errors.New(errKBAccountIDRequired)
	}
	// Check access
	if !sc.GetSecurityContext().Can(accountId, kbModule, "Write") {
		slog.Error("kb: failed to get account access")
		return Knowledgebase{}, errors.New(errKBUnauthorized)
	}
	return createKnowledgebase(sc, kbOwner{AccountId: accountId}, kb, KBVisibilityAccount, nil)
}

// CreateOrganisationKnowledgebase creates a knowledge base owned by the
// caller's organisation: visible to every account (visibility organisation)
// or only to accountIds (selected_accounts). Tenant admins only.
func CreateOrganisationKnowledgebase(sc *security.RequestContext, kb Knowledgebase, visibility string, accountIds []string) (Knowledgebase, error) {
	if visibility != KBVisibilityOrganisation && visibility != KBVisibilitySelectedAccounts {
		return Knowledgebase{}, fmt.Errorf("invalid visibility %q", visibility)
	}
	tenantId := sc.GetSecurityContext().GetTenantId()
	if tenantId == "" {
		return Knowledgebase{}, errors.New("auth: tenantId is required")
	}
	if !canManageOrgKBs(sc, tenantId, security.SecurityAccessTypeCreate) {
		return Knowledgebase{}, errors.New(errKBOrgAdminOnly)
	}
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return Knowledgebase{}, fmt.Errorf("kb: failed to get database manager: %w", err)
	}
	selected, err := orgKBAccounts(dbms, tenantId, visibility, accountIds)
	if err != nil {
		return Knowledgebase{}, err
	}
	return createKnowledgebase(sc, kbOwner{TenantId: tenantId}, kb, visibility, selected)
}

func createKnowledgebase(sc *security.RequestContext, owner kbOwner, kb Knowledgebase, visibility string, selected []string) (Knowledgebase, error) {
	accountId := owner.AccountId
	kb.Name = strings.TrimSpace(kb.Name)
	if kb.Name == "" {
		return Knowledgebase{}, errors.New(errKBNameRequired)
	}

	if !common.IsValidKBName(kb.Name) {
		return Knowledgebase{}, errors.New(errKBNameInvalid)
	}

	if kb.Data == "" {
		return Knowledgebase{}, errors.New(errKBDataRequired)
	}

	if kb.DataFormat == "" {
		return Knowledgebase{}, errors.New(errKBFormatRequired)
	}

	if err := ValidateKBFormat(kb.DataFormat); err != nil {
		return Knowledgebase{}, err
	}

	if kb.DataFilename == "" {
		return Knowledgebase{}, errors.New(errKBFilenameRequired)
	}

	dataSize, err := resolveKBDataSize(kb.Data, kb.DataFormat)
	if err != nil {
		return Knowledgebase{}, err
	}
	kb.DataSizeBytes = dataSize

	tenantId := sc.GetSecurityContext().GetTenantId()
	if tenantId == "" {
		return Knowledgebase{}, errors.New("auth: tenantId is required")
	}
	owner.TenantId = tenantId

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error(logKBFailedDBManager, "error", err)
		return Knowledgebase{}, err
	}

	// Check if KB with same name already exists. Organisation names compare
	// trimmed and case-insensitively, as name lookups and the account-wins
	// rule do.
	var exists bool
	if owner.isOrg() {
		exists, err = kbNameTaken(dbms, owner, kb.Name, "")
	} else {
		err = dbms.Db.Get(&exists, "SELECT EXISTS(SELECT 1 FROM llm_knowledgebases WHERE account_id = $1 AND name = $2)", accountId, kb.Name)
	}
	if err != nil {
		slog.Error("kb: failed to check existence", "error", err)
		return Knowledgebase{}, err
	}
	if exists {
		return Knowledgebase{}, errors.New(errKBAlreadyExists)
	}

	// Set defaults
	kb.Id = uuid.NewString()
	kb.TenantId = tenantId
	kb.AccountId = accountId
	kb.Status = string(KBStatusProcessing) // Set to processing initially
	kb.CreatedBy = sc.GetSecurityContext().GetUserId()
	kb.UpdatedBy = sc.GetSecurityContext().GetUserId()

	kb.Description = strings.TrimSpace(kb.Description)
	if kb.Description == "" && kb.Data != "" {
		// A PDF's data is base64, so the first line of it is not a description
		// of anything — the filename is the only human-readable handle there is
		// until the document has been extracted.
		if kb.DataFormat == string(KBFormatPDF) {
			kb.Description = common.TruncateHead(kb.DataFilename, 200)
		} else {
			for _, line := range strings.Split(kb.Data, "\n") {
				line = strings.TrimSpace(line)
				if line != "" {
					kb.Description = common.TruncateHead(line, 200)
					break
				}
			}
		}
	}

	nullableCreatedBy := sql.NullString{String: kb.CreatedBy, Valid: kb.CreatedBy != ""}
	nullableUpdatedBy := sql.NullString{String: kb.UpdatedBy, Valid: kb.UpdatedBy != ""}
	nullableDescription := sql.NullString{String: kb.Description, Valid: kb.Description != ""}
	nullableNoteCategory := sql.NullString{String: kb.NoteCategory, Valid: kb.NoteCategory != ""}
	// context_tags is NOT NULL DEFAULT '{}' — a nil pq.StringArray binds SQL NULL
	// and violates the constraint, so fall back to an empty array when no tags.
	contextTags, err := NormalizeKnowledgeTags(kb.ContextTags)
	if err != nil {
		return Knowledgebase{}, err
	}
	if contextTags == nil {
		contextTags = pq.StringArray{}
	}

	// Insert into database
	kbAny, err := dbms.DoInTransaction(func(tx *sqlx.Tx) (any, error) {
		_, err = tx.Exec(`
			INSERT INTO llm_knowledgebases
			(id, tenant_id, account_id, name, description, data, data_format, data_filename, data_size_bytes, status, kb_type, kb_source, note_category, context_tags, created_by, updated_by, created_at, updated_at, visibility)
			VALUES ($1, $2, NULLIF($3, '')::uuid, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, NOW(), NOW(), $17)`,
			kb.Id, kb.TenantId, kb.AccountId, kb.Name, nullableDescription, kb.Data,
			kb.DataFormat, kb.DataFilename, kb.DataSizeBytes, kb.Status, "manual", nil, nullableNoteCategory, pq.StringArray(contextTags), nullableCreatedBy, nullableUpdatedBy, visibility)
		if err != nil {
			slog.Error("kb: failed to insert", "error", err)
			return Knowledgebase{}, err
		}
		if visibility == KBVisibilitySelectedAccounts {
			if err := replaceSelectedAccounts(tx, kb.Id, tenantId, kb.CreatedBy, selected); err != nil {
				return Knowledgebase{}, err
			}
		}

		// Fetch the created KB with usernames
		var createdKB Knowledgebase
		err = tx.Get(&createdKB, `
			SELECT kb.id, kb.tenant_id, COALESCE(kb.account_id::text, '') AS account_id, kb.visibility, kb.name,
			       COALESCE(kb.description, '') as description,
			       kb.data, kb.data_format, kb.data_filename,
			       COALESCE(kb.data_size_bytes, 0) as data_size_bytes,
			       kb.status, kb.enabled, kb.kb_type, kb.kb_source, kb.integration_id,
			       COALESCE(kb.note_category, '') as note_category, kb.context_tags,
			       COALESCE(cu.display_name, '') as created_by,
			       COALESCE(uu.display_name, '') as updated_by,
			       kb.created_at, kb.updated_at,
			       kb.document_count, kb.last_loaded_at
			FROM llm_knowledgebases kb
			LEFT JOIN users cu ON kb.created_by = cu.id
			LEFT JOIN users uu ON kb.updated_by = uu.id
			WHERE kb.id = $1`, kb.Id)
		if err != nil {
			slog.Error("kb: failed to fetch created KB", "error", err)
			return Knowledgebase{}, err
		}
		return createdKB, nil
	})

	if err != nil {
		return Knowledgebase{}, err
	}

	createdKB := kbAny.(Knowledgebase)

	// Submit async embedding generation to worker pool
	submissionCtx, cancel := context.WithTimeout(context.Background(), time.Duration(config.Config.AsyncOperationTimeoutSeconds)*time.Second)
	defer cancel()
	_ = kbEmbeddingWorkerPool.Submit(submissionCtx, func() {
		processKBEmbeddingsAsync(sc, owner, createdKB.Id, kb.Data, kb.DataFormat, contextTags)
	})

	// A KB recreated under a name that existed before would otherwise be served
	// from the previous KB's cached body.
	if owner.isOrg() {
		invalidateOrgKnowledgeCaches(tenantId)
	} else {
		invalidateKBCaches(dbms, accountId, createdKB.Id, createdKB.Name)
	}

	// Create audit entry
	auditReq := &audit.AuditRequest{
		Audits: []audit.Audit{
			{
				AccountId:     accountId,
				EventTime:     time.Now().UTC(),
				EventCategory: "knowledgebase",
				EventType:     "KB_CREATE",
				EventState:    createdKB,
				EventActor:    audit.EventActor(sc.GetSecurityContext().GetUserId()),
				EventTarget:   createdKB.Id,
				EventAction:   audit.EventActionCreate,
				EventStatus:   audit.EventStatusSuccess,
				TransactionId: sc.GetTraceId(),
				EventAttr:     map[string]any{"kb_id": createdKB.Id, "kb_name": createdKB.Name},
				TenantId:      tenantId,
				UserId:        sc.GetSecurityContext().GetUserId(),
			},
		},
	}
	auditErr := audit.CreateAudit(sc, auditReq)
	if auditErr != nil {
		slog.Error("kb: failed to create audit entry", "error", auditErr, "kb_id", createdKB.Id)
	}

	// Don't return data in response
	createdKB.Data = ""
	return createdKB, nil
}

// GetKnowledgebase retrieves a single knowledge base by ID
func GetKnowledgebase(sc *security.RequestContext, accountId, kbId string) (Knowledgebase, error) {
	return GetKnowledgebaseScoped(sc, accountId, kbId, VisibleOrgKnowledgebaseIDs(sc.GetContext(), accountId))
}

// GetKnowledgebaseScoped is GetKnowledgebase with the account's visible
// organisation KB ids already resolved, for callers that read several KBs.
func GetKnowledgebaseScoped(sc *security.RequestContext, accountId, kbId string, orgIDs []string) (Knowledgebase, error) {
	if accountId == "" {
		return Knowledgebase{}, errors.New(errKBAccountIDRequired)
	}
	if kbId == "" {
		return Knowledgebase{}, errors.New(errKBIDRequired)
	}

	// Check access
	if !sc.GetSecurityContext().CanReadAccountData(accountId, kbModule) {
		return Knowledgebase{}, errors.New(errKBUnauthorized)
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error(logKBFailedDBManager, "error", err)
		return Knowledgebase{}, err
	}

	scope, scopeArgs := KBAccountScope("kb", 2, 3, orgIDs)
	var kb Knowledgebase
	err = dbms.Db.Get(&kb, kbFullRowSelect+`
		WHERE kb.id = $1 AND `+scope, append([]any{kbId, accountId}, scopeArgs...)...)
	return finishKBGet(kb, kbId, err)
}

// kbFullRowSelect reads one knowledge base with its content and the names of
// the users who created and last updated it.
const kbFullRowSelect = `
		SELECT kb.id, kb.tenant_id, COALESCE(kb.account_id::text, '') AS account_id, kb.visibility, kb.name,
		       COALESCE(kb.description, '') as description,
		       kb.data, kb.data_format, kb.data_filename,
		       COALESCE(kb.data_size_bytes, 0) as data_size_bytes,
		       kb.status, kb.enabled, kb.kb_type, kb.kb_source, kb.integration_id,
		       COALESCE(kb.note_category, '') as note_category, kb.context_tags,
		       kb.created_at, kb.updated_at,
		       kb.document_count, kb.last_loaded_at, kb.source_id, kb.skill_meta,
		       COALESCE(cu.display_name, '') as created_by,
		       COALESCE(uu.display_name, '') as updated_by,
		       kb.error_message
		FROM llm_knowledgebases kb
		LEFT JOIN users cu ON kb.created_by = cu.id
		LEFT JOIN users uu ON kb.updated_by = uu.id`

func finishKBGet(kb Knowledgebase, kbId string, err error) (Knowledgebase, error) {
	if err != nil {
		if err == sql.ErrNoRows {
			return Knowledgebase{}, errors.New(errKBNotFound)
		}
		slog.Error(logKBFailedQuery, "error", err, "kb_id", kbId)
		return Knowledgebase{}, err
	}

	// A PDF's data column holds base64 of the original document — megabytes no
	// consumer can render or edit. The editor identifies the document by
	// data_filename and data_size_bytes instead, and re-indexing reads the
	// column straight from the database, so nothing needs it over the wire.
	if kb.DataFormat == string(KBFormatPDF) {
		kb.Data = ""
	}

	return kb, nil
}

// GetOrganisationKnowledgebase reads an organisation knowledge base of the
// caller's tenant without going through an account. Tenant admins (including
// read-only ones) only; account users read organisation KBs through
// GetKnowledgebase with their account.
func GetOrganisationKnowledgebase(sc *security.RequestContext, kbId string) (Knowledgebase, error) {
	if kbId == "" {
		return Knowledgebase{}, errors.New(errKBIDRequired)
	}
	tenantId := sc.GetSecurityContext().GetTenantId()
	if !canManageOrgKBs(sc, tenantId, security.SecurityAccessTypeRead) {
		return Knowledgebase{}, errors.New(errKBUnauthorized)
	}
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error(logKBFailedDBManager, "error", err)
		return Knowledgebase{}, err
	}
	var kb Knowledgebase
	err = dbms.Db.Get(&kb, kbFullRowSelect+`
		WHERE kb.id = $1 AND kb.account_id IS NULL AND kb.tenant_id = $2`, kbId, tenantId)
	return finishKBGet(kb, kbId, err)
}

// ListKnowledgebasesForTenant returns every KB the caller can read across
// the tenant. Used by the b-Cortex modal when launched from the global
// sidebar — that surface has no account context, so the page falls back to
// a tenant-wide read.
//
// Tenant-wide readers (super/tenant admins, read-only included, or a
// tenant-wide ai_kbs Read/Write grant) see every row; anyone else sees the KBs
// of the accounts where CanReadAccountData(account, "ai_kbs") holds (a built-in
// account role or an account-scoped grant); users with neither see nothing.
// Tenant is taken from the security context, never user-supplied, so there's
// no cross-tenant query path.
// notLegacyIntegrationRow leaves out per-account integration rows: an
// integration's knowledge base is its organisation row (#40605), and a
// per-account row only reappears, archived, when an older llm-server re-creates
// it during a rolling deploy.
const notLegacyIntegrationRow = `NOT (kb.kb_type = 'integration' AND kb.account_id IS NOT NULL)`

func ListKnowledgebasesForTenant(sc *security.RequestContext) ([]Knowledgebase, error) {
	secCtx := sc.GetSecurityContext()
	tenantID := secCtx.GetTenantId()
	if tenantID == "" {
		return nil, errors.New("kb: tenant_id missing from security context")
	}

	seesAllAccountsInTenant := secCtx.CanReadTenantModule("ai_kbs")

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error(logKBFailedDBManager, "error", err)
		return nil, err
	}

	// Joins cloud_accounts so the tenant-wide UI can render an "Account"
	// column without a second per-row lookup. AccountName is omitempty on
	// the struct, so the per-account path (which doesn't JOIN) stays
	// wire-compatible — clients that don't read account_name see nothing.
	// Alert playbook rows are internal state, never listed.
	baseSelect := `
		SELECT kb.id, kb.tenant_id, COALESCE(kb.account_id::text, '') AS account_id, kb.visibility, kb.name,
		       COALESCE(kb.description, '') as description,
		       kb.data_format, kb.data_filename,
		       COALESCE(kb.data_size_bytes, 0) as data_size_bytes, kb.status, kb.enabled,
		       kb.kb_type, kb.kb_source, kb.integration_id,
		       COALESCE(kb.note_category, '') as note_category, kb.context_tags,
		       kb.created_at, kb.updated_at,
		       kb.document_count, kb.last_loaded_at, kb.source_id, kb.skill_meta,
		       COALESCE(cu.display_name, '') as created_by,
		       COALESCE(uu.display_name, '') as updated_by,
		       kb.error_message,
		       COALESCE(ca.account_name, '') as account_name
		FROM llm_knowledgebases kb
		LEFT JOIN users cu ON kb.created_by = cu.id
		LEFT JOIN users uu ON kb.updated_by = uu.id
		LEFT JOIN cloud_accounts ca ON kb.account_id = ca.id
		WHERE kb.tenant_id = $1 AND kb.kb_type <> 'alert_playbook' AND ` + notLegacyIntegrationRow

	var (
		kbs   []Knowledgebase
		query string
		args  []any
	)
	if seesAllAccountsInTenant {
		query = baseSelect + ` ORDER BY kb.created_at DESC`
		args = []any{tenantID}
	} else {
		// GetAccountIds is every account of the tenant, whatever the caller's
		// role: keep the ones the caller may read.
		accountIDs := readableAccountIDs(secCtx, "ai_kbs")
		if len(accountIDs) == 0 {
			// User has no account-level access in this tenant; return empty
			// rather than running an unfiltered scan.
			return []Knowledgebase{}, nil
		}
		query = baseSelect + ` AND kb.account_id = ANY($2::uuid[]) ORDER BY kb.created_at DESC`
		args = []any{tenantID, pq.Array(accountIDs)}
	}
	if err := dbms.Db.Select(&kbs, query, args...); err != nil {
		slog.Error(logKBFailedQuery, "error", err, "tenant_id", tenantID, "sees_all", seesAllAccountsInTenant)
		return nil, err
	}
	attachCapabilitySummaries(sc.GetContext(), dbms, kbs)
	return kbs, nil
}

// readableAccountIDs returns the accounts of the caller's tenant whose module
// data the caller may read (CanReadAccountData: a built-in account role, or a
// tenant-wide or account-scoped Read/Write grant on module).
func readableAccountIDs(secCtx *security.SecurityContext, module string) []string {
	readable := make([]string, 0, len(secCtx.GetAccountIds()))
	for _, accountID := range secCtx.GetAccountIds() {
		if secCtx.CanReadAccountData(accountID, module) {
			readable = append(readable, accountID)
		}
	}
	return readable
}

// ListKnowledgebases retrieves all knowledge bases for an account (without data field)
func ListKnowledgebases(sc *security.RequestContext, accountId string) ([]Knowledgebase, error) {
	if accountId == "" {
		return nil, errors.New(errKBAccountIDRequired)
	}

	// Check access
	if !sc.GetSecurityContext().CanReadAccountData(accountId, kbModule) {
		return nil, errors.New(errKBUnauthorized)
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error(logKBFailedDBManager, "error", err)
		return nil, err
	}

	switchedOff := SwitchedOffOrgKnowledgebaseIDs(sc.GetContext(), accountId)
	listed := append(VisibleOrgKnowledgebaseIDs(sc.GetContext(), accountId), switchedOff...)
	scope, scopeArgs := KBAccountScope("kb", 1, 2, listed)
	var kbs []Knowledgebase
	err = dbms.Db.Select(&kbs, `
		SELECT kb.id, kb.tenant_id, COALESCE(kb.account_id::text, '') AS account_id, kb.visibility, kb.name,
		       COALESCE(kb.description, '') as description,
		       kb.data_format, kb.data_filename,
		       COALESCE(kb.data_size_bytes, 0) as data_size_bytes, kb.status, kb.enabled,
		       kb.kb_type, kb.kb_source, kb.integration_id,
		       COALESCE(kb.note_category, '') as note_category, kb.context_tags,
		       kb.created_at, kb.updated_at,
		       kb.document_count, kb.last_loaded_at, kb.source_id, kb.skill_meta,
		       COALESCE(cu.display_name, '') as created_by,
		       COALESCE(uu.display_name, '') as updated_by,
		       kb.error_message
		FROM llm_knowledgebases kb
		LEFT JOIN users cu ON kb.created_by = cu.id
		LEFT JOIN users uu ON kb.updated_by = uu.id
		WHERE `+scope+` AND `+notLegacyIntegrationRow+`
		ORDER BY kb.created_at DESC`, append([]any{accountId}, scopeArgs...)...)
	if err != nil {
		slog.Error(logKBFailedQuery, "error", err, "account_id", accountId)
		return nil, err
	}
	for i := range kbs {
		kbs[i].SwitchedOff = slices.Contains(switchedOff, kbs[i].Id)
	}

	attachCapabilitySummaries(sc.GetContext(), dbms, kbs)
	return kbs, nil
}

// UpdateKnowledgebase updates an existing knowledge base
func UpdateKnowledgebase(sc *security.RequestContext, accountId, kbId string, updates Knowledgebase) error {
	if kbId == "" {
		return errors.New(errKBIDRequired)
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error(logKBFailedDBManager, "error", err)
		return err
	}

	// An account KB is changed under its account; an organisation KB by a
	// tenant admin of its tenant (accountId may then be empty).
	owner, err := resolveKBForWrite(sc, dbms, accountId, kbId, security.SecurityAccessTypeUpdate, "Write")
	if err != nil {
		return err
	}
	accountId = owner.AccountId
	ownerPredicate, ownerArg := owner.predicate(2)

	// Check if KB exists
	var existingKB Knowledgebase
	err = dbms.Db.Get(&existingKB, `
		SELECT kb.id, kb.tenant_id, COALESCE(kb.account_id::text, '') AS account_id, kb.visibility, kb.name,
		       COALESCE(kb.description, '') as description,
		       kb.data, kb.data_format, kb.data_filename,
		       COALESCE(kb.data_size_bytes, 0) as data_size_bytes,
		       kb.status, kb.enabled, kb.context_tags,
		       COALESCE(kb.kb_type, 'manual') as kb_type,
		       kb.created_at, kb.updated_at,
		       kb.document_count, kb.last_loaded_at, kb.source_id,
		       COALESCE(cu.display_name, '') as created_by,
		       COALESCE(uu.display_name, '') as updated_by
		FROM llm_knowledgebases kb
		LEFT JOIN users cu ON kb.created_by = cu.id
		LEFT JOIN users uu ON kb.updated_by = uu.id
		WHERE kb.id = $1 AND kb.`+ownerPredicate, kbId, ownerArg)
	if err != nil {
		if err == sql.ErrNoRows {
			return errors.New(errKBNotFound)
		}
		return err
	}
	if existingKB.SourceId != nil {
		return ErrSyncedSkillReadOnly
	}

	// Check if name is being changed and conflicts with another KB
	if updates.Name != "" && updates.Name != existingKB.Name {
		updates.Name = strings.TrimSpace(updates.Name)
		if !common.IsValidKBName(updates.Name) {
			return errors.New(errKBNameInvalid)
		}

		var nameExists bool
		if owner.isOrg() {
			nameExists, err = kbNameTaken(dbms, owner, updates.Name, kbId)
		} else {
			err = dbms.Db.Get(&nameExists, "SELECT EXISTS(SELECT 1 FROM llm_knowledgebases WHERE account_id = $1 AND name = $2 AND id != $3)", accountId, updates.Name, kbId)
		}
		if err != nil {
			return err
		}
		if nameExists {
			return errors.New(errKBAlreadyExists)
		}
	} else {
		updates.Name = existingKB.Name // Keep existing name
	}

	// Determine if data is being updated
	dataChanged := updates.Data != "" && updates.Data != existingKB.Data

	if dataChanged {
		// Validate format if provided
		if updates.DataFormat != "" {
			if err := ValidateKBFormat(updates.DataFormat); err != nil {
				return err
			}
		} else {
			updates.DataFormat = existingKB.DataFormat
		}

		dataSize, sizeErr := resolveKBDataSize(updates.Data, updates.DataFormat)
		if sizeErr != nil {
			return sizeErr
		}
		updates.DataSizeBytes = dataSize

		if err := validateAlwaysLoadEdit(dbms, kbId, existingKB.KBType, updates.DataFormat, updates.Data); err != nil {
			return err
		}
		if err := validateTriagePolicyEdit(dbms, kbId, existingKB.KBType, updates.DataFormat, updates.Data); err != nil {
			return err
		}
	} else {
		// Keep existing data fields
		updates.Data = existingKB.Data
		updates.DataFormat = existingKB.DataFormat
		updates.DataFilename = existingKB.DataFilename
		updates.DataSizeBytes = existingKB.DataSizeBytes
	}

	if updates.Description == "" {
		updates.Description = existingKB.Description
	}

	updates.UpdatedBy = sc.GetSecurityContext().GetUserId()
	nullableUpdatedBy := sql.NullString{String: updates.UpdatedBy, Valid: updates.UpdatedBy != ""}
	nullableDescription := sql.NullString{String: updates.Description, Valid: updates.Description != ""}
	nullableNoteCategory := sql.NullString{String: updates.NoteCategory, Valid: updates.NoteCategory != ""}
	// Omitted tags preserve the stored values; an explicit empty list clears them.
	contextTags, err := NormalizeKnowledgeTags(updates.ContextTags)
	if err != nil {
		return err
	}
	if contextTags == nil {
		contextTags = existingKB.ContextTags
	}
	if contextTags == nil {
		contextTags = []string{}
	}
	tagsChanged := !slices.Equal([]string(existingKB.ContextTags), contextTags)
	// The indexed text opens with a "# <name>" + description heading
	// (skillIndexHeading) and each stored chunk carries kb_name, so a rename or
	// description edit must rebuild it too, or search keeps the old name.
	headingChanged := updates.Name != existingKB.Name || updates.Description != existingKB.Description
	reindex := dataChanged || tagsChanged || headingChanged

	// Content, tag or heading changes require a new searchable representation.
	if reindex {
		updates.Status = string(KBStatusProcessing)
	}

	nullableStatus := sql.NullString{String: updates.Status, Valid: updates.Status != ""}

	// Update database
	_, err = dbms.DoInTransaction(func(tx *sqlx.Tx) (any, error) {
		query := `
			UPDATE llm_knowledgebases
			SET name = $1, description = $2, data = $3, data_format = $4, data_filename = $5,
			    data_size_bytes = $6, updated_by = $7, note_category = COALESCE($8, note_category), context_tags = $9, updated_at = NOW()`
		args := []any{
			updates.Name, nullableDescription, updates.Data, updates.DataFormat, updates.DataFilename,
			updates.DataSizeBytes, nullableUpdatedBy, nullableNoteCategory, pq.StringArray(contextTags),
		}

		// Only update status when reindexing. Re-processing clears any prior
		// error_message so a recovered KB stops showing a stale reason.
		if reindex {
			pred, arg := owner.predicate(12)
			query += `, status = $10, error_message = NULL WHERE id = $11 AND ` + pred
			args = append(args, nullableStatus, kbId, arg)
		} else {
			pred, arg := owner.predicate(11)
			query += ` WHERE id = $10 AND ` + pred
			args = append(args, kbId, arg)
		}

		_, err = tx.Exec(query, args...)
		if err != nil {
			slog.Error("kb: failed to update", "error", err, "kb_id", kbId)
			return nil, err
		}
		return nil, nil
	})

	if err != nil {
		return err
	}

	// Refresh embeddings when content or search tags changed.
	if reindex {
		submissionCtx, cancel := context.WithTimeout(context.Background(), time.Duration(config.Config.AsyncOperationTimeoutSeconds)*time.Second)
		defer cancel()
		_ = kbEmbeddingWorkerPool.Submit(submissionCtx, func() {
			processKBUpdateEmbeddingsAsync(sc, owner, kbId, updates.Data, updates.DataFormat, "user_update", contextTags)
		})
	}

	// Invalidate on every update, not only when the data changed: a name-only
	// edit is exactly the case that left load_skills serving the previous body
	// under the previous name, and the agent's skill menu advertising it.
	if owner.isOrg() {
		invalidateOrgKnowledgeCaches(owner.TenantId)
	} else {
		invalidateKBCaches(dbms, accountId, kbId, existingKB.Name, updates.Name)
	}

	// Create audit entry
	auditReq := &audit.AuditRequest{
		Audits: []audit.Audit{
			{
				AccountId:     accountId,
				EventTime:     time.Now().UTC(),
				EventCategory: "knowledgebase",
				EventType:     "KB_UPDATE",
				EventState:    updates,
				EventActor:    audit.EventActor(sc.GetSecurityContext().GetUserId()),
				EventTarget:   kbId,
				EventAction:   audit.EventActionUpdate,
				EventStatus:   audit.EventStatusSuccess,
				TransactionId: sc.GetTraceId(),
				EventAttr:     map[string]any{"kb_id": kbId, "kb_name": updates.Name, "data_changed": dataChanged},
				TenantId:      sc.GetSecurityContext().GetTenantId(),
				UserId:        sc.GetSecurityContext().GetUserId(),
			},
		},
	}
	auditErr := audit.CreateAudit(sc, auditReq)
	if auditErr != nil {
		slog.Error("kb: failed to create audit entry", "error", auditErr, "kb_id", kbId)
	}

	return nil
}

// SetKnowledgebaseEnabled flips the user-facing on/off switch for a knowledge
// base. Disabling takes the KB out of every consumption path — RAG search
// (rag-server drops its vector collection from the searchable set), the
// load_skills catalogue, the `<skill-lists>` menu, and prompt injection —
// without touching its content, its agent mappings, or its indexing state.
// Re-enabling restores all of that with no re-embedding.
//
// Works for manual AND integration KBs. It deliberately does NOT go through
// UpdateKnowledgebase: that path rewrites name/description/data and would
// clobber an integration KB's sync-owned fields.
func SetKnowledgebaseEnabled(sc *security.RequestContext, accountId, kbId string, enabled bool) error {
	if kbId == "" {
		return errors.New(errKBIDRequired)
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error(logKBFailedDBManager, "error", err)
		return err
	}

	// Turning an organisation KB off is the tenant admin's switch for every
	// account; an account switches it off for itself with SetKBAccountOverride.
	owner, err := resolveKBForWrite(sc, dbms, accountId, kbId, security.SecurityAccessTypeUpdate, "Write")
	if err != nil {
		return err
	}
	accountId = owner.AccountId
	ownerPredicate, ownerArg := owner.predicate(2)

	// Name is needed to invalidate the skill-content cache, which is keyed by
	// lowercased KB name rather than id.
	var existing struct {
		Name    string `db:"name"`
		Enabled bool   `db:"enabled"`
	}
	err = dbms.Db.Get(&existing,
		"SELECT name, enabled FROM llm_knowledgebases WHERE id = $1 AND "+ownerPredicate, kbId, ownerArg)
	if err != nil {
		if err == sql.ErrNoRows {
			return errors.New(errKBNotFound)
		}
		slog.Error(logKBFailedQuery, "error", err, "kb_id", kbId)
		return err
	}

	updatedBy := sc.GetSecurityContext().GetUserId()
	nullableUpdatedBy := sql.NullString{String: updatedBy, Valid: updatedBy != ""}
	updatePredicate, _ := owner.predicate(4)
	_, err = dbms.Db.Exec(`
		UPDATE llm_knowledgebases
		SET enabled = $1, updated_by = $2, updated_at = NOW()
		WHERE id = $3 AND `+updatePredicate, enabled, nullableUpdatedBy, kbId, ownerArg)
	if err != nil {
		slog.Error("kb: failed to set enabled", "error", err, "kb_id", kbId, "enabled", enabled)
		return err
	}

	// Both caches can hold a view of a KB whose switch just moved, so both are
	// invalidated on every toggle — including a no-op re-set, which costs two
	// cheap operations and removes any chance of a stale entry surviving.
	//
	// The mapping cache goes through invalidateKBCaches (#37653): it is keyed
	// per (account, agent), and that helper reads the KB's mappings and drops
	// exactly those keys rather than emptying the namespace for every account.
	if owner.isOrg() {
		invalidateOrgKnowledgeCaches(owner.TenantId)
	} else {
		invalidateKBCaches(dbms, accountId, kbId, existing.Name)
	}

	// The skill-content cache, however, must go by NAMESPACE. It is keyed by the
	// name the CALLER asked for, not the KB's own name: load_skills' fuzzy path
	// resolves an alias to a KB and enrichIntegrationSkillsFromRAG then caches
	// the body under that alias (tools/skills.go). #37653 handles a rename by
	// passing both the old and new name, but an alias is neither — there is no
	// enumerable key set. fetchSkillsBatch reads this cache before it ever
	// reaches the `AND kb.enabled` SQL gate, so a name-keyed delete would let a
	// disabled integration KB keep answering an aliased load_skills call for a
	// further TTL. A toggle is a rare admin action; correctness wins over the
	// other accounts' cache warmth.
	if err := common.CacheClear(CacheNamespaceLlmSkillContent); err != nil {
		slog.Error("kb: failed to clear skill content cache", "error", err)
	}

	slog.Info("kb: enabled flag changed", "kb_id", kbId, "account_id", accountId,
		"from", existing.Enabled, "to", enabled)

	auditReq := &audit.AuditRequest{
		Audits: []audit.Audit{
			{
				AccountId:     accountId,
				EventTime:     time.Now().UTC(),
				EventCategory: "knowledgebase",
				EventType:     "KB_SET_ENABLED",
				EventActor:    audit.EventActor(updatedBy),
				EventTarget:   kbId,
				EventAction:   audit.EventActionUpdate,
				EventStatus:   audit.EventStatusSuccess,
				TransactionId: sc.GetTraceId(),
				EventState:    map[string]any{"enabled": enabled},
				EventAttr: map[string]any{
					"kb_id": kbId, "kb_name": existing.Name,
					"enabled": enabled, "previous_enabled": existing.Enabled,
				},
				TenantId: sc.GetSecurityContext().GetTenantId(),
				UserId:   updatedBy,
			},
		},
	}
	if auditErr := audit.CreateAudit(sc, auditReq); auditErr != nil {
		slog.Error("kb: failed to create audit entry", "error", auditErr, "kb_id", kbId)
	}

	return nil
}

// DeleteKnowledgebase deletes a knowledge base and its vector collection
func DeleteKnowledgebase(sc *security.RequestContext, accountId, kbId string) error {
	return deleteKnowledgebase(sc, accountId, kbId, false)
}

// deleteKnowledgebase deletes one knowledge base. A skill synced from a skill
// source can only be deleted by hand once archived (gone from its repo);
// removing the source itself passes allowSynced.
func deleteKnowledgebase(sc *security.RequestContext, accountId, kbId string, allowSynced bool) error {
	if kbId == "" {
		return errors.New(errKBIDRequired)
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error(logKBFailedDBManager, "error", err)
		return err
	}

	owner, err := resolveKBForWrite(sc, dbms, accountId, kbId, security.SecurityAccessTypeDelete, "Write")
	if err != nil {
		return err
	}
	accountId = owner.AccountId
	ownerPredicate, ownerArg := owner.predicate(2)

	// Get KB details for audit before deletion
	var kb Knowledgebase
	err = dbms.Db.Get(&kb, "SELECT id, name, COALESCE(account_id::text, '') AS account_id, tenant_id, kb_type, status, enabled, integration_id, source_id FROM llm_knowledgebases WHERE id = $1 AND "+ownerPredicate, kbId, ownerArg)
	if err != nil {
		if err == sql.ErrNoRows {
			return errors.New(errKBNotFound)
		}
		return err
	}

	// Integration KBs are managed by the integration sync — only an archived
	// one (its integration has been disabled) may be deleted, for cleanup.
	if kb.KBType == KBTypeIntegration && kb.Status != string(KBStatusArchived) {
		return errors.New(errKBIntegrationDelete)
	}
	if kb.SourceId != nil && !allowSynced && kb.Status != string(KBStatusArchived) {
		return ErrSyncedSkillReadOnly
	}

	// Read the mappings before the DELETE — the rows go with the KB, and the
	// per-agent skill menus keyed on them still have to be invalidated after.
	mappedAgentIds, mappedAgentsOk := kbMappedAgentIds(dbms, accountId, kbId)

	// Delete the vector collection first. Manual KBs own a kb_<id> collection;
	// an archived integration KB's documents live in the shared
	// <integration_id>_knowledge_base collection. Continue with DB deletion
	// even if vector deletion fails.
	if kb.KBType == KBTypeIntegration {
		// An integration's knowledge base is its organisation row (#40605), which
		// owns the <integration_id>_knowledge_base collection. A per-account row is
		// the old shape and owns nothing, so deleting one keeps the collection.
		if kb.AccountId == "" {
			if err := deleteRAGCollection(kbCollectionName(kb.KBType, kb.IntegrationId, kbId)); err != nil {
				slog.Error("kb: failed to delete integration vector collection", "error", err, "kb_id", kbId)
			}
		}
	} else if err := deleteKBVectorCollection(owner.label(), kbId); err != nil {
		slog.Error("kb: failed to delete vector collection", "error", err, "kb_id", kbId)
	}

	// Delete from database
	_, err = dbms.DoInTransaction(func(tx *sqlx.Tx) (any, error) {
		result, err := tx.Exec("DELETE FROM llm_knowledgebases WHERE id = $1 AND "+ownerPredicate, kbId, ownerArg)
		if err != nil {
			slog.Error("kb: failed to delete", "error", err, "kb_id", kbId)
			return nil, err
		}
		rowsAffected, _ := result.RowsAffected()
		if rowsAffected == 0 {
			return nil, errors.New(errKBNotFound)
		}
		return nil, nil
	})

	if err != nil {
		return err
	}

	// Invalidate caches
	if owner.isOrg() {
		invalidateOrgKnowledgeCaches(owner.TenantId)
	} else {
		invalidateIfOrgKBNameClash(dbms, accountId, kb.Name)
	}
	invalidateSkillContentCache(accountId, kb.Name)
	if mappedAgentsOk {
		invalidateKBMappingCache(accountId, mappedAgentIds...)
	} else if err := common.CacheClear(CacheNamespaceLlmKbMapping); err != nil {
		slog.Error("kb: failed to clear KB mapping cache", "error", err)
	}

	// Create audit entry
	auditReq := &audit.AuditRequest{
		Audits: []audit.Audit{
			{
				AccountId:     accountId,
				EventTime:     time.Now().UTC(),
				EventCategory: "knowledgebase",
				EventType:     "KB_DELETE",
				EventState:    kb,
				EventActor:    audit.EventActor(sc.GetSecurityContext().GetUserId()),
				EventTarget:   kbId,
				EventAction:   audit.EventActionDelete,
				EventStatus:   audit.EventStatusSuccess,
				TransactionId: sc.GetTraceId(),
				EventAttr:     map[string]any{"kb_id": kbId, "kb_name": kb.Name},
				TenantId:      sc.GetSecurityContext().GetTenantId(),
				UserId:        sc.GetSecurityContext().GetUserId(),
			},
		},
	}
	auditErr := audit.CreateAudit(sc, auditReq)
	if auditErr != nil {
		slog.Error("kb: failed to create audit entry", "error", auditErr, "kb_id", kbId)
	}

	return nil
}

// Helper function to update KB status
// updateKBStatus sets a non-error status and clears any stale error_message, so
// a KB that recovers (processing/active) or is archived stops showing an old
// reason. Use updateKBStatusError to move a KB into the error state with a
// reason attached.
func updateKBStatus(dbms *common.DatabaseManager, kbId string, status string) error {
	_, err := dbms.Db.Exec("UPDATE llm_knowledgebases SET status = $1, error_message = NULL, updated_at = NOW() WHERE id = $2", status, kbId)
	return err
}

// updateKBStatusError flips a KB to the error state and records why, so the UI
// can surface the reason. msg is best-effort; an empty msg still sets the
// status (the card falls back to the bare "error" label).
func updateKBStatusError(dbms *common.DatabaseManager, kbId string, msg string) error {
	nullableMsg := sql.NullString{String: msg, Valid: msg != ""}
	_, err := dbms.Db.Exec("UPDATE llm_knowledgebases SET status = $1, error_message = $2, updated_at = NOW() WHERE id = $3", string(KBStatusError), nullableMsg, kbId)
	return err
}

// kbCollectionName returns the rag-server vector collection name for a KB.
// Manual KBs are stored as kb_<id>; integration KBs share a per-integration
// collection named <integration_id>_knowledge_base.
func kbCollectionName(kbType string, integrationID *string, kbId string) string {
	if kbType == KBTypeIntegration && integrationID != nil && *integrationID != "" {
		return *integrationID + "_knowledge_base"
	}
	return "kb_" + kbId
}

// KnowledgebaseCollectionName returns the RAG collection backing a KB.
func KnowledgebaseCollectionName(kb Knowledgebase) string {
	return kbCollectionName(kb.KBType, kb.IntegrationId, kb.Id)
}

// kbCapabilitySummary is one collection's rollup row of
// llm_kb_capability_entries (entry_type = 'kb_collection'): every kind/shape a
// labelled chunk of the collection carries, and every capability tag it grants
// an agent. rag-server derives the row from the labels on the chunks' vector
// payload and refreshes it after ingest, prune and backfill.
type kbCapabilitySummary struct {
	Kinds             []string
	Shapes            []string
	Capabilities      []string
	CapabilityDetails []CapabilityDetail
}

// getKBCapabilitySummaries batches the rollup lookup for every collection in
// collectionNames into one query, keyed by collection name. A collection name is
// derived from a UUID (kb_<kb id>, <integration id>_knowledge_base), so it is
// unique across accounts and tenants; only the names of KBs the caller has
// already been allowed to list are ever asked for. An integration collection is
// shared by every KB row of its integration, so they all read the same row.
func getKBCapabilitySummaries(ctx context.Context, dbms *common.DatabaseManager, collectionNames []string) (map[string]kbCapabilitySummary, error) {
	if len(collectionNames) == 0 {
		return nil, nil
	}

	rows, err := dbms.Db.QueryContext(ctx, `
		SELECT e.collection_name, e.kinds, e.shapes, e.capabilities,
		       COALESCE(
		           jsonb_agg(DISTINCT jsonb_build_object(
		               'name', pc.name, 'description', pc.description, 'surface', pc.surface, 'scope', pc.scope
		           )) FILTER (WHERE pc.name IS NOT NULL),
		           jsonb_build_array()
		       ) AS capability_details
		FROM llm_kb_capability_entries e
		LEFT JOIN LATERAL unnest(e.capabilities) AS cap ON true
		LEFT JOIN llm_kb_capability_entries pc ON pc.entry_type = 'platform_capability' AND pc.name = cap
		WHERE e.entry_type = 'kb_collection' AND e.collection_name = ANY($1::text[])
		GROUP BY e.collection_name, e.kinds, e.shapes, e.capabilities`, pq.Array(collectionNames))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	summaries := make(map[string]kbCapabilitySummary)
	for rows.Next() {
		var collectionName string
		var kinds, shapes, capabilities pq.StringArray
		var detailsJSON []byte
		if err := rows.Scan(&collectionName, &kinds, &shapes, &capabilities, &detailsJSON); err != nil {
			return nil, err
		}
		var details []CapabilityDetail
		if err := json.Unmarshal(detailsJSON, &details); err != nil {
			return nil, err
		}
		summaries[collectionName] = kbCapabilitySummary{
			Kinds:             []string(kinds),
			Shapes:            []string(shapes),
			Capabilities:      []string(capabilities),
			CapabilityDetails: details,
		}
	}
	return summaries, rows.Err()
}

// attachCapabilitySummaries merges each KB's collection rollup onto it in
// place. Best-effort: a lookup failure logs and leaves every KB's
// Kinds/Shapes/Capabilities empty rather than failing the whole list.
func attachCapabilitySummaries(ctx context.Context, dbms *common.DatabaseManager, kbs []Knowledgebase) {
	if len(kbs) == 0 {
		return
	}

	collectionSet := make(map[string]struct{}, len(kbs))
	for _, kb := range kbs {
		collectionSet[KnowledgebaseCollectionName(kb)] = struct{}{}
	}
	collectionNames := make([]string, 0, len(collectionSet))
	for name := range collectionSet {
		collectionNames = append(collectionNames, name)
	}
	// Map iteration order is randomized per run; a stable order is what keeps
	// this function's own tests from flaking on argument order.
	slices.Sort(collectionNames)

	summaries, err := getKBCapabilitySummaries(ctx, dbms, collectionNames)
	if err != nil {
		slog.Error("kb: failed to load capability summaries", "error", err)
		return
	}
	for i := range kbs {
		if summary, ok := summaries[KnowledgebaseCollectionName(kbs[i])]; ok {
			kbs[i].Kinds = summary.Kinds
			kbs[i].Shapes = summary.Shapes
			kbs[i].Capabilities = summary.Capabilities
			kbs[i].CapabilityDetails = summary.CapabilityDetails
		}
	}
}

// GetKBLoadHistory returns the load history for a knowledge base by querying rag_embedding_token_usage.
func GetKBLoadHistory(sc *security.RequestContext, accountId, kbId string) ([]KBLoadHistoryEntry, error) {
	if accountId == "" || kbId == "" {
		return nil, errors.New(errKBAccountIDRequired)
	}
	if !sc.GetSecurityContext().CanReadAccountData(accountId, kbModule) {
		return nil, errors.New(errKBUnauthorized)
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return nil, fmt.Errorf("kb: failed to get database manager: %w", err)
	}

	// Resolve the rag-server collection name: manual KBs use kb_<id>, integration
	// KBs store their load events under <integration_id>_knowledge_base.
	var kbMeta struct {
		KBType        string  `db:"kb_type"`
		IntegrationID *string `db:"integration_id"`
	}
	scope, scopeArgs := KBAccountScope("", 2, 3, VisibleOrgKnowledgebaseIDs(sc.GetContext(), accountId))
	err = dbms.Db.Get(&kbMeta, "SELECT kb_type, integration_id FROM llm_knowledgebases WHERE id = $1 AND "+scope, append([]any{kbId, accountId}, scopeArgs...)...)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, errors.New(errKBNotFound)
		}
		return nil, fmt.Errorf("kb: failed to fetch knowledgebase: %w", err)
	}
	collectionName := kbCollectionName(kbMeta.KBType, kbMeta.IntegrationID, kbId)

	// Filter by collection_name only: it is globally unique for both kb_<id>
	// and <integration_id>_knowledge_base, and integration-scrape rows are
	// written with account_id='global' (tenant-scoped collections), so an
	// account_id filter would hide them. triggered_by stores a user ID (or
	// "system") — resolve it to a display name.
	var entries []KBLoadHistoryEntry
	err = dbms.Db.Select(&entries, `
		SELECT r.id::text, r.document_count, r.expected_document_count, r.total_tokens,
		       r.embedding_provider, r.embedding_model, r.request_status, r.error_message,
		       r.trigger_type, COALESCE(tu.display_name, r.triggered_by) AS triggered_by,
		       r.load_duration_seconds, r.created_at
		FROM rag_embedding_token_usage r
		LEFT JOIN users tu ON tu.id::text = r.triggered_by
		WHERE r.collection_name = $1
		  AND r.operation_type = 'batch_embedding'
		ORDER BY r.created_at DESC
		LIMIT 50`, collectionName)
	if err != nil {
		slog.Error("kb: failed to query load history", "error", err, "kb_id", kbId)
		return nil, fmt.Errorf("kb: failed to query load history: %w", err)
	}
	if entries == nil {
		entries = []KBLoadHistoryEntry{}
	}
	return entries, nil
}

// RetriggerKnowledgebase re-triggers embedding generation for a KB.
func RetriggerKnowledgebase(sc *security.RequestContext, accountId, kbId string) error {
	if kbId == "" {
		return errors.New(errKBIDRequired)
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return fmt.Errorf("kb: failed to get database manager: %w", err)
	}

	owner, err := resolveKBForWrite(sc, dbms, accountId, kbId, security.SecurityAccessTypeUpdate, "Execute")
	if err != nil {
		return err
	}
	accountId = owner.AccountId
	ownerPredicate, ownerArg := owner.predicate(2)

	// Fetch existing KB
	var existingKB struct {
		ContextTags   pq.StringArray `db:"context_tags"`
		Data          string         `db:"data"`
		DataFormat    string         `db:"data_format"`
		Status        string         `db:"status"`
		Enabled       bool           `db:"enabled"`
		KBType        string         `db:"kb_type"`
		KBSource      *string        `db:"kb_source"`
		IntegrationID *string        `db:"integration_id"`
	}
	err = dbms.Db.Get(&existingKB, "SELECT data, data_format, status, enabled, kb_type, kb_source, integration_id, context_tags FROM llm_knowledgebases WHERE id = $1 AND "+ownerPredicate, kbId, ownerArg)
	if err != nil {
		if err == sql.ErrNoRows {
			return errors.New(errKBNotFound)
		}
		return fmt.Errorf("kb: failed to fetch knowledgebase: %w", err)
	}

	if existingKB.Status == string(KBStatusProcessing) {
		return errors.New("knowledgebase is currently being processed")
	}

	// Re-indexing a disabled KB would burn embedding tokens on content nothing
	// can read. Enable it first.
	if !existingKB.Enabled {
		return errors.New(errKBDisabled)
	}

	// Set status to processing. The terminal active/error flip is owned by the
	// rag-server once embedding completes.
	if err := updateKBStatus(dbms, kbId, string(KBStatusProcessing)); err != nil {
		return fmt.Errorf("kb: failed to update status to processing: %w", err)
	}

	if existingKB.KBType == KBTypeIntegration {
		// Integration KB: re-scrape the source integration. The `data` column
		// is empty for integration KBs — their content lives in the
		// integration's own vector collection.
		if existingKB.IntegrationID == nil || existingKB.KBSource == nil {
			_ = updateKBStatusError(dbms, kbId, "integration knowledgebase is missing its integration reference")
			return errors.New("kb: integration knowledgebase is missing its integration reference")
		}
		retriggerCtx, cancel := context.WithTimeout(context.Background(), time.Duration(config.Config.AsyncOperationTimeoutSeconds)*time.Second)
		err := triggerIntegrationKBSync(retriggerCtx, accountId, *existingKB.IntegrationID, *existingKB.KBSource, sc.GetSecurityContext().GetUserId())
		cancel()
		if err != nil {
			_ = updateKBStatusError(dbms, kbId, fmt.Sprintf("failed to trigger integration sync: %v", err))
			return fmt.Errorf("kb: failed to trigger integration sync: %w", err)
		}
	} else {
		// Manual KB: re-embed the stored data (delete old → create new).
		submissionCtx, cancel := context.WithTimeout(context.Background(), time.Duration(config.Config.AsyncOperationTimeoutSeconds)*time.Second)
		defer cancel()
		if err := kbEmbeddingWorkerPool.Submit(submissionCtx, func() {
			processKBUpdateEmbeddingsAsync(sc, owner, kbId, existingKB.Data, existingKB.DataFormat, "user_retrigger", existingKB.ContextTags)
		}); err != nil {
			_ = updateKBStatusError(dbms, kbId, fmt.Sprintf("failed to submit retrigger task: %v", err))
			return fmt.Errorf("kb: failed to submit retrigger task: %w", err)
		}
	}

	// Audit
	auditReq := &audit.AuditRequest{
		Audits: []audit.Audit{
			{
				AccountId:     accountId,
				EventTime:     time.Now().UTC(),
				EventCategory: "knowledgebase",
				EventType:     "KB_RETRIGGER",
				EventActor:    audit.EventActor(sc.GetSecurityContext().GetUserId()),
				EventTarget:   kbId,
				EventAction:   audit.EventActionUpdate,
				EventStatus:   audit.EventStatusSuccess,
				TransactionId: sc.GetTraceId(),
				EventAttr:     map[string]any{"kb_id": kbId},
				TenantId:      sc.GetSecurityContext().GetTenantId(),
				UserId:        sc.GetSecurityContext().GetUserId(),
			},
		},
	}
	_ = audit.CreateAudit(sc, auditReq)

	return nil
}

// processKBEmbeddingsAsync handles embedding generation asynchronously
func processKBEmbeddingsAsync(sc *security.RequestContext, owner kbOwner, kbId, data, format string, contextTags []string) {
	accountId := owner.AccountId
	slog.Info("kb: starting async embedding generation", "kb_id", kbId, "account_id", accountId)

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error("kb: async - failed to get database manager", "error", err, "kb_id", kbId)
		return
	}

	// Convert the stored payload into what the rag-server should index. For a
	// PDF this is where the document is read and its figures are described;
	// every other format passes straight through.
	ragData, ragFormat, filename, err := resolveKBIngestPayload(sc, owner, kbId, data, format)
	if err != nil {
		slog.Error("kb: async - failed to prepare content for indexing", "error", err, "kb_id", kbId)
		recordKBIngestFailure(sc, dbms, accountId, kbId, "KB_EMBEDDING_ERROR", err)
		return
	}

	// Call RAG server to create vector embeddings
	triggeredBy := sc.GetSecurityContext().GetUserId()
	err = createKBVectorCollection(owner, kbId, ragData, ragFormat, filename, triggeredBy, "user_create", contextTags)
	if err != nil {
		slog.Error("kb: async - failed to create vector collection", "error", err, "kb_id", kbId)
		// Update status to error, capturing the reason for the UI.
		_ = updateKBStatusError(dbms, kbId, fmt.Sprintf("failed to create embeddings: %v", err))

		// Create audit entry for failure
		auditReq := &audit.AuditRequest{
			Audits: []audit.Audit{
				{
					AccountId:     accountId,
					EventTime:     time.Now().UTC(),
					EventCategory: "knowledgebase",
					EventType:     "KB_EMBEDDING_ERROR",
					EventActor:    audit.EventActor(sc.GetSecurityContext().GetUserId()),
					EventTarget:   kbId,
					EventAction:   audit.EventActionUpdate,
					EventStatus:   audit.EventStatusFailure,
					TransactionId: sc.GetTraceId(),
					EventAttr:     map[string]any{"kb_id": kbId, "error": err.Error()},
					TenantId:      sc.GetSecurityContext().GetTenantId(),
					UserId:        sc.GetSecurityContext().GetUserId(),
				},
			},
		}
		_ = audit.CreateAudit(sc, auditReq)
		return
	}

	// rag-server indexes in the background and owns the terminal status flip:
	// it sets the KB to active (or error) and updates document_count/last_loaded_at.
	// llm-server only sets error above when the request itself fails.
	slog.Info("kb: submitted for indexing", "kb_id", kbId)

	// Create audit entry for success
	auditReq := &audit.AuditRequest{
		Audits: []audit.Audit{
			{
				AccountId:     accountId,
				EventTime:     time.Now().UTC(),
				EventCategory: "knowledgebase",
				EventType:     "KB_EMBEDDING_SUBMITTED",
				EventActor:    audit.EventActor(sc.GetSecurityContext().GetUserId()),
				EventTarget:   kbId,
				EventAction:   audit.EventActionUpdate,
				EventStatus:   audit.EventStatusSuccess,
				TransactionId: sc.GetTraceId(),
				EventAttr:     map[string]any{"kb_id": kbId},
				TenantId:      sc.GetSecurityContext().GetTenantId(),
				UserId:        sc.GetSecurityContext().GetUserId(),
			},
		},
	}
	_ = audit.CreateAudit(sc, auditReq)
}

// processKBUpdateEmbeddingsAsync handles embedding update asynchronously
func processKBUpdateEmbeddingsAsync(sc *security.RequestContext, owner kbOwner, kbId, data, format, triggerType string, contextTags []string) {
	accountId := owner.AccountId
	slog.Info("kb: starting async embedding update", "kb_id", kbId, "account_id", accountId)

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error("kb: async update - failed to get database manager", "error", err, "kb_id", kbId)
		return
	}

	ragData, ragFormat, filename, err := resolveKBIngestPayload(sc, owner, kbId, data, format)
	if err != nil {
		slog.Error("kb: async update - failed to prepare content for indexing", "error", err, "kb_id", kbId)
		recordKBIngestFailure(sc, dbms, accountId, kbId, "KB_EMBEDDING_UPDATE_ERROR", err)
		return
	}

	// Delete old vector collection first
	err = deleteKBVectorCollection(owner.label(), kbId)
	if err != nil {
		slog.Error("kb: async update - failed to delete old vector collection", "error", err, "kb_id", kbId)
		// Continue with creation even if deletion fails
	}

	// Create new vector collection
	triggeredBy := sc.GetSecurityContext().GetUserId()
	err = createKBVectorCollection(owner, kbId, ragData, ragFormat, filename, triggeredBy, triggerType, contextTags)
	if err != nil {
		slog.Error("kb: async update - failed to create vector collection", "error", err, "kb_id", kbId)
		_ = updateKBStatusError(dbms, kbId, fmt.Sprintf("failed to create embeddings: %v", err))

		auditReq := &audit.AuditRequest{
			Audits: []audit.Audit{
				{
					AccountId:     accountId,
					EventTime:     time.Now().UTC(),
					EventCategory: "knowledgebase",
					EventType:     "KB_EMBEDDING_UPDATE_ERROR",
					EventActor:    audit.EventActor(sc.GetSecurityContext().GetUserId()),
					EventTarget:   kbId,
					EventAction:   audit.EventActionUpdate,
					EventStatus:   audit.EventStatusFailure,
					TransactionId: sc.GetTraceId(),
					EventAttr:     map[string]any{"kb_id": kbId, "error": err.Error()},
					TenantId:      sc.GetSecurityContext().GetTenantId(),
					UserId:        sc.GetSecurityContext().GetUserId(),
				},
			},
		}
		_ = audit.CreateAudit(sc, auditReq)
		return
	}

	// rag-server indexes in the background and owns the terminal status flip.
	slog.Info("kb: update submitted for indexing", "kb_id", kbId)

	// Create audit entry for success
	auditReq := &audit.AuditRequest{
		Audits: []audit.Audit{
			{
				AccountId:     accountId,
				EventTime:     time.Now().UTC(),
				EventCategory: "knowledgebase",
				EventType:     "KB_EMBEDDING_UPDATE_SUBMITTED",
				EventActor:    audit.EventActor(sc.GetSecurityContext().GetUserId()),
				EventTarget:   kbId,
				EventAction:   audit.EventActionUpdate,
				EventStatus:   audit.EventStatusSuccess,
				TransactionId: sc.GetTraceId(),
				EventAttr:     map[string]any{"kb_id": kbId},
				TenantId:      sc.GetSecurityContext().GetTenantId(),
				UserId:        sc.GetSecurityContext().GetUserId(),
			},
		},
	}
	_ = audit.CreateAudit(sc, auditReq)
}

// Helper function to create vector collection via RAG server
func createKBVectorCollection(owner kbOwner, kbId, data, format, filename, triggeredBy, triggerType string, contextTags []string) error {
	if contextTags == nil {
		contextTags = []string{}
	}
	ragServerURL := config.Config.RAGServerUrl
	if ragServerURL == "" {
		return errors.New("failed to process knowledgebase for semantic search. Service not configured")
	}

	if triggeredBy == "" {
		triggeredBy = "system"
	}
	if triggerType == "" {
		triggerType = "user_create"
	}

	// When the stored format is "text", wrap the content in a JSON array so the
	// RAG server indexes it as a single document instead of splitting every
	// newline into a separate Qdrant point. The JSONLoader on the RAG side
	// iterates ".[]" and keeps each element intact — a string element is
	// stored directly as page_content without further splitting.
	ragData := data
	ragFormat := format
	if format == "text" {
		wrapped, jsonErr := common.MarshalJson([]string{data})
		if jsonErr == nil {
			ragData = string(wrapped)
			ragFormat = "json"
		}
		// If marshalling somehow fails, fall through with original text format.
	}

	payload := map[string]any{
		"kb_id":        kbId,
		"data":         ragData,
		"format":       ragFormat,
		"filename":     filename,
		"triggered_by": triggeredBy,
		"trigger_type": triggerType,
		"context_tags": contextTags,
	}
	// An organisation KB is indexed for its tenant: its collection carries
	// tenant_id and no account.
	if owner.isOrg() {
		payload["tenant_id"] = owner.TenantId
	} else {
		payload["account_id"] = owner.AccountId
	}

	// A PDF's size is known only once rag-server has extracted its text, so the
	// skill text limit is checked there.
	if ragFormat == string(KBFormatPDF) {
		payload["max_text_bytes"] = config.Config.LlmServerMaxSkillSizeBytes
	}

	payloadBytes, err := common.MarshalJson(payload)
	if err != nil {
		return fmt.Errorf("failed to prepare knowledgebase data: %w", err)
	}

	req, err := http.NewRequest("POST", ragServerURL+"/api/v1/kb/create", bytes.NewBuffer(payloadBytes))
	if err != nil {
		return fmt.Errorf("failed to prepare search indexing request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	addRAGAuth(req)

	client := ragClient
	if ragFormat == string(KBFormatPDF) {
		// Reading a PDF and describing its figures legitimately takes minutes;
		// the shared client's 120s header budget is sized for JSON responses.
		client = kbPDFExtractClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to process knowledgebase for semantic search: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			slog.Warn("kb: failed to close response body", "error", closeErr)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return fmt.Errorf("failed to process knowledgebase for semantic search (status %d): %s", resp.StatusCode, string(body))
	}
	// Drain the short reply so the keep-alive connection can be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

// Helper function to delete vector collection via RAG server
func deleteKBVectorCollection(accountId, kbId string) error {
	ragServerURL := config.Config.RAGServerUrl
	if ragServerURL == "" {
		return errors.New("failed to remove knowledgebase from search index. Service not configured")
	}

	url := fmt.Sprintf("%s/api/v1/kb/%s/%s", ragServerURL, accountId, kbId)

	req, err := http.NewRequest("DELETE", url, nil)
	if err != nil {
		return fmt.Errorf("failed to prepare delete request: %w", err)
	}
	addRAGAuth(req)

	client := ragClient
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to remove knowledgebase from search index: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			slog.Warn("kb: failed to close response body", "error", closeErr)
		}
	}()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed to remove knowledgebase from search index (status %d): %s", resp.StatusCode, string(body))
	}

	return nil
}

// triggerIntegrationKBSync asks the rag-server to re-scrape a single
// integration's knowledge base. The rag-server runs the scrape asynchronously
// and owns the KB's terminal active/error status flip. A 200 response — which
// includes the "already syncing" case — is treated as success.
func triggerIntegrationKBSync(ctx context.Context, accountId, integrationID, kbSource, triggeredBy string) error {
	ragServerURL := config.Config.RAGServerUrl
	if ragServerURL == "" {
		return errors.New("kb: rag-server is not configured")
	}
	if triggeredBy == "" {
		triggeredBy = "system"
	}

	payload := map[string]any{
		"account_id":     accountId,
		"integration_id": integrationID,
		"kb_source":      kbSource,
		"triggered_by":   triggeredBy,
	}
	payloadBytes, err := common.MarshalJson(payload)
	if err != nil {
		return fmt.Errorf("kb: failed to prepare integration sync request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", ragServerURL+"/api/v1/kb/retrigger_integration", bytes.NewBuffer(payloadBytes))
	if err != nil {
		return fmt.Errorf("kb: failed to prepare integration sync request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	addRAGAuth(req)

	resp, err := ragClient.Do(req)
	if err != nil {
		return fmt.Errorf("kb: failed to reach rag-server for integration sync: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			slog.Warn("kb: failed to close response body", "error", closeErr)
		}
	}()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("kb: integration sync request failed (status %d): %s", resp.StatusCode, string(body))
	}
	return nil
}

// deleteRAGCollection removes a vector collection from the rag-server by name.
func deleteRAGCollection(collectionName string) error {
	ragServerURL := config.Config.RAGServerUrl
	if ragServerURL == "" {
		return errors.New("failed to remove knowledgebase from search index. Service not configured")
	}

	url := fmt.Sprintf("%s/collections/%s", ragServerURL, collectionName)
	req, err := http.NewRequest("DELETE", url, nil)
	if err != nil {
		return fmt.Errorf("failed to prepare delete request: %w", err)
	}
	addRAGAuth(req)

	resp, err := ragClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to remove collection from search index: %w", err)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			slog.Warn("kb: failed to close response body", "error", closeErr)
		}
	}()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed to remove collection from search index (status %d): %s", resp.StatusCode, string(body))
	}
	return nil
}

// ListAgentKBs returns all knowledge bases mapped to a specific agent. The
// caller needs read on the account: a built-in role, or a Read or Write grant
// on module there (ai_agents for the agent's list, ai_kbs for a retrieval
// probe). An empty module admits built-in readers only, as on the run path.
func ListAgentKBs(sc *security.RequestContext, accountId, agentId, module string) ([]Knowledgebase, error) {
	if accountId == "" {
		return nil, errors.New("account ID is required")
	}

	if agentId == "" {
		return nil, errors.New("agent ID is required")
	}

	// Validate user has read access to account
	if !sc.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeRead) &&
		(module == "" || !sc.GetSecurityContext().CanReadAccountData(accountId, module)) {
		slog.Error("kb: user does not have read access to account", "account_id", accountId)
		return nil, errors.New("you don't have permission to access this resource")
	}

	// Check cache
	cacheKey := fmt.Sprintf("kb_mapping:%s:%s", accountId, agentId)
	if data, ok := common.CacheGet(CacheNamespaceLlmKbMapping, cacheKey); ok {
		var cachedKbs []Knowledgebase
		if err := json.Unmarshal(data, &cachedKbs); err == nil {
			return cachedKbs, nil
		}
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error("kb: failed to get database manager", "error", err)
		return nil, err
	}

	var kbs []Knowledgebase
	// Join with mapping table to get KBs for this agent
	// Note: Excluding data field for performance
	orgIDs := VisibleOrgKnowledgebaseIDs(sc.GetContext(), accountId)
	mappedScope, mappedArgs := KBAccountScope("kb", 1, 3, orgIDs)
	err = dbms.Db.Select(&kbs, `
		SELECT kb.id, kb.tenant_id, COALESCE(kb.account_id::text, '') AS account_id, kb.visibility, kb.name,
		       COALESCE(kb.description, '') as description, kb.context_tags,
		       kb.data_format,
		       kb.data_filename, COALESCE(kb.data_size_bytes, 0) as data_size_bytes, kb.status, kb.enabled,
		       COALESCE(kb.kb_type, 'manual') as kb_type,
		       kb.kb_source, kb.integration_id,
		       kb.created_at, kb.updated_at,
		       kb.document_count, kb.last_loaded_at, kb.source_id, kb.skill_meta,
		       COALESCE(cu.display_name, '') as created_by,
		       COALESCE(uu.display_name, '') as updated_by,
		       m.always_load
		FROM llm_knowledgebases kb
		`+KBMappingsJoin(1, 3, orgIDs)+`
		LEFT JOIN users cu ON kb.created_by = cu.id
		LEFT JOIN users uu ON kb.updated_by = uu.id
		WHERE m.account_id = $1 AND m.agent_id = $2 AND `+mappedScope+`
		ORDER BY kb.created_at DESC`, append([]any{accountId, agentId}, mappedArgs...)...)

	if err != nil {
		slog.Error("kb: failed to list agent KBs", "error", err, "account_id", accountId, "agent_id", agentId)
		return nil, err
	}

	// Set cache
	if jsonData, err := json.Marshal(kbs); err == nil {
		if err := common.CacheSet(CacheNamespaceLlmKbMapping, cacheKey, jsonData); err != nil {
			slog.Error("kb: failed to set cache", "error", err, "key", cacheKey)
		}
	}

	return kbs, nil
}

// ListActiveAgentSkillCandidates returns lightweight (id, name, description) rows
// for every active KB mapped to any of the supplied agent names. The caller uses
// these for question-aware skill selection (see SelectRelevantSkills) without
// paying the cost of fetching the full skill bodies. The caller needs read on
// the account: a built-in role, or a Read or Write grant on module there
// (ai_kbs for a retrieval probe). An empty module admits built-in readers only.
func ListActiveAgentSkillCandidates(sc *security.RequestContext, accountId string, agentNames []string, module string) ([]SkillCandidate, error) {
	if accountId == "" || len(agentNames) == 0 {
		return nil, nil
	}
	if !sc.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeRead) &&
		(module == "" || !sc.GetSecurityContext().CanReadAccountData(accountId, module)) {
		return nil, errors.New("you don't have permission to access this resource")
	}
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return nil, fmt.Errorf("ListActiveAgentSkillCandidates: failed to get database manager: %w", err)
	}
	orgIDs := VisibleOrgKnowledgebaseIDs(sc.GetContext(), accountId)
	mappedScope, mappedArgs := KBAccountScope("kb", 1, 3, orgIDs)
	var out []SkillCandidate
	err = dbms.Db.Select(&out, `
		SELECT DISTINCT ON (kb.id)
		       kb.id,
		       kb.name,
		       concat_ws(' ', kb.description, array_to_string(kb.context_tags, ' ')) as description
		FROM llm_knowledgebases kb
		`+KBMappingsJoin(1, 3, orgIDs)+`
		WHERE m.account_id = $1
		  AND m.agent_id = ANY($2::text[])
		  AND kb.status = 'active'
		  AND kb.enabled
		  AND `+mappedScope+`
		ORDER BY kb.id, kb.name ASC`, append([]any{accountId, pq.Array(agentNames)}, mappedArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("ListActiveAgentSkillCandidates: query failed: %w", err)
	}
	return out, nil
}

// LoadActiveAgentSkillContents fetches the full content of every active knowledge
// base mapped to the supplied agent name chain and renders it as a single
// `<skills>...</skills>` block suitable for direct injection into an LLM prompt.
// It also returns one NBToolResponseReference per active skill so callers can
// surface "skills used by this agent" entries in the UI alongside other tool
// references.
//
// agentNames[0] is the agent's own name and is always loaded. agentNames[1:]
// are inherited ancestor names — set by custom-planner delegators (metrics,
// traces, logs, logs_default) so a delegated sub-agent can see KBs the user
// mapped to an upstream custom-planner parent.
//
// restrictToIds carries a caller-provided mapped-skill selection:
//
//   - nil            → selection disabled (legacy "every active mapped skill")
//   - non-nil (any)  → selection ran at top-level. Own-name KBs are ALWAYS
//     loaded regardless — a sub-agent's scoped expertise must
//     never be hidden by an upstream parent's filter. Only
//     *inherited* KBs are filtered to the restriction.
//
// This is retained for specialized callers such as code analysis. The main
// executor no longer uses it; custom agents should opt into bounded account-wide
// discovery through AgentKnowledgeAutoChunks. Returns "" / nil when no active
// mapped skills match.
// escapeCDATA makes a string safe to inline inside a `<![CDATA[...]]>` section
// by splitting any literal `]]>` across two CDATA sections. The sequence
// `]]>` is the only reserved marker inside CDATA — it's replaced with
// `]]]]><![CDATA[>` so the first `]]` stays inside the original section,
// the section closes, and a new CDATA section reopens to carry the trailing
// `>`. The concatenated visible text is identical to the input.
//
// Call this on user-authored content (skill bodies, tool outputs) before
// emitting it inside a CDATA wrapper — the LLM is not a strict XML parser
// but the repo convention is to keep our XML-like framing unambiguous.
func escapeCDATA(s string) string {
	if !strings.Contains(s, "]]>") {
		return s
	}
	return strings.ReplaceAll(s, "]]>", "]]]]><![CDATA[>")
}

// agentSkillRow is the full skill record (metadata + body) rendered into a
// `<skills>` block. Shared by every loader below so the framing stays identical.
type agentSkillRow struct {
	KBType       string `db:"kb_type"`
	NoteCategory string `db:"note_category"`
	ID           string `db:"id"`
	Name         string `db:"name"`
	Description  string `db:"description"`
	Data         string `db:"data"`
	DataFormat   string `db:"data_format"`
}

// renderSkillsBlock renders skill rows into the canonical `<skills>...</skills>`
// block and a parallel set of UI references. Returns "" / nil for no rows.
func renderSkillsBlock(rows []agentSkillRow) (string, []toolcore.NBToolResponseReference) {
	if len(rows) == 0 {
		return "", nil
	}
	var sb strings.Builder
	sb.WriteString("<skills>\n")
	sb.WriteString("The following skills contain expert guidance mapped to this agent. ")
	sb.WriteString("Apply them to the current task where relevant.\n\n")
	references := make([]toolcore.NBToolResponseReference, 0, len(rows))
	for _, r := range rows {
		fmt.Fprintf(&sb, "<skill name=%q>\n", r.Name)
		if r.Description != "" {
			fmt.Fprintf(&sb, "Description: %s\n", r.Description)
		}
		// Wrap the raw skill body in a CDATA section. Skill content is authored by
		// users and can contain characters that conflict with our XML-like wrapper
		// (including a literal `</skill>` in a skill that teaches XML). The LLM is
		// not a strict XML parser, but CDATA keeps the block structure unambiguous
		// and cheaply defends against malformed framing. The body itself may still
		// contain a literal `]]>` (e.g. a skill that teaches XML/XSD or embeds
		// CDATA examples) which would prematurely close the section — escapeCDATA
		// handles that via the standard split-the-marker trick.
		sb.WriteString("<guidance>" + KnowledgePurposeGuidance(KnowledgePurpose(r.KBType, r.NoteCategory)) + "</guidance>\n")
		body := r.Data
		if r.DataFormat == string(KBFormatPDF) {
			// The loaders never select a PDF's base64 data; point at retrieval instead.
			body = PDFKnowledgePointer
		}
		sb.WriteString("<![CDATA[\n")
		sb.WriteString(escapeCDATA(body))
		sb.WriteString("\n]]>\n</skill>\n")

		references = append(references, toolcore.NBToolResponseReference{
			Text:        r.Name,
			Url:         r.ID,
			Type:        "skill",
			Description: r.Description,
		})
	}
	sb.WriteString("</skills>")
	return sb.String(), references
}

// LoadAgentSkillContentsByIDs renders the `<skills>` block for an explicit set of
// active KB IDs (account-scoped), in id order. Unlike LoadActiveAgentSkillContents
// — which always loads an agent's own-name skills regardless of the question-aware
// selection — this loader honours the id set verbatim, narrowing own and inherited
// skills alike. It backs the code-analysis forward path: that service is stateless
// and receives skill bodies up front over HTTP, so (unlike the in-process ReAct
// planners, which can lazily load_skills mid-loop) the forwarded set must be
// pre-narrowed to exactly the query-relevant skills. An empty id set returns
// "" / nil — "nothing relevant to the question" forwards no skills. The caller
// needs read on the account: a built-in role, or a Read or Write grant on
// module there (ai_kbs for a retrieval probe). An empty module admits
// built-in readers only.
func LoadAgentSkillContentsByIDs(sc *security.RequestContext, accountId string, ids []string, module string) (string, []toolcore.NBToolResponseReference, error) {
	if accountId == "" || len(ids) == 0 {
		return "", nil, nil
	}
	if !sc.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeRead) &&
		(module == "" || !sc.GetSecurityContext().CanReadAccountData(accountId, module)) {
		return "", nil, errors.New("you don't have permission to access this resource")
	}
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return "", nil, fmt.Errorf("LoadAgentSkillContentsByIDs: failed to get database manager: %w", err)
	}
	scope, scopeArgs := KBAccountScope("kb", 1, 3, VisibleOrgKnowledgebaseIDs(sc.GetContext(), accountId))
	var rows []agentSkillRow
	// account_id scoping is defense-in-depth: ids already come from an
	// account+agent-mapping-scoped candidate query, but filtering here too means a
	// spoofed id can never pull another tenant's skill body.
	err = dbms.Db.Select(&rows, `
		SELECT DISTINCT ON (kb.id)
		       kb.id,
		       kb.name,
		       COALESCE(kb.description, '') as description,
		       CASE WHEN kb.data_format = 'pdf' THEN '' ELSE COALESCE(kb.data, '') END as data,
		       COALESCE(kb.data_format, '') as data_format,
		       COALESCE(kb.kb_type, 'manual') as kb_type, COALESCE(kb.note_category, '') as note_category
		FROM llm_knowledgebases kb
		WHERE `+scope+`
		  AND kb.id = ANY($2::uuid[])
		  AND kb.status = 'active'
		  AND kb.enabled
		ORDER BY kb.id, kb.name ASC`, append([]any{accountId, pq.Array(ids)}, scopeArgs...)...)
	if err != nil {
		return "", nil, fmt.Errorf("LoadAgentSkillContentsByIDs: query failed: %w", err)
	}
	block, refs := renderSkillsBlock(rows)
	return block, refs, nil
}

func LoadActiveAgentSkillContents(sc *security.RequestContext, accountId string, agentNames []string, restrictToIds []string) (string, []toolcore.NBToolResponseReference, error) {
	if accountId == "" || len(agentNames) == 0 {
		return "", nil, nil
	}

	if !sc.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeRead) {
		return "", nil, errors.New("you don't have permission to access this resource")
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return "", nil, fmt.Errorf("LoadActiveAgentSkillContents: failed to get database manager: %w", err)
	}

	// Own name (first entry) is ALWAYS loaded regardless of the top-level
	// selection — a sub-agent's scoped expertise must not be hidden by an upstream
	// parent's filter. Inherited ancestor names are only honoured when they pass
	// the caller-provided selection.
	ownName := agentNames[0]
	inheritedNames := agentNames[1:]

	selectionActive := restrictToIds != nil

	// Mapping rows are per account; organisation KBs visible to the account
	// count as mapped to all agents (KBMappingsJoin).
	orgIDs := VisibleOrgKnowledgebaseIDs(sc.GetContext(), accountId)
	mappedScope3, mappedArgs := KBAccountScope("kb", 1, 3, orgIDs)
	mappedScope5, _ := KBAccountScope("kb", 1, 5, orgIDs)
	var rows []agentSkillRow
	switch {
	case !selectionActive:
		// Legacy show-all: every KB mapped to the full name set is loaded.
		err = dbms.Db.Select(&rows, `
			SELECT DISTINCT ON (kb.id)
			       kb.id,
			       kb.name,
			       COALESCE(kb.description, '') as description,
			       CASE WHEN kb.data_format = 'pdf' THEN '' ELSE COALESCE(kb.data, '') END as data,
		       COALESCE(kb.data_format, '') as data_format,
			       COALESCE(kb.kb_type, 'manual') as kb_type, COALESCE(kb.note_category, '') as note_category
			FROM llm_knowledgebases kb
			`+KBMappingsJoin(1, 3, orgIDs)+`
			WHERE m.account_id = $1
			  AND m.agent_id = ANY($2::text[])
			  AND kb.status = 'active'
			  AND kb.enabled
			  AND `+mappedScope3+`
			ORDER BY kb.id, kb.name ASC`, append([]any{accountId, pq.Array(agentNames)}, mappedArgs...)...)

	case len(inheritedNames) == 0:
		// Selection active but no inheritance — own-name skills are always loaded.
		// The selection does not narrow own-name skills (they are the agent's own
		// scoped expertise). Callers that want selection to apply to a single-agent
		// case should set InheritSkillsFromAgents so that inheritance mode kicks in.
		err = dbms.Db.Select(&rows, `
			SELECT DISTINCT ON (kb.id)
			       kb.id,
			       kb.name,
			       COALESCE(kb.description, '') as description,
			       CASE WHEN kb.data_format = 'pdf' THEN '' ELSE COALESCE(kb.data, '') END as data,
		       COALESCE(kb.data_format, '') as data_format,
			       COALESCE(kb.kb_type, 'manual') as kb_type, COALESCE(kb.note_category, '') as note_category
			FROM llm_knowledgebases kb
			`+KBMappingsJoin(1, 3, orgIDs)+`
			WHERE m.account_id = $1
			  AND m.agent_id = $2
			  AND kb.status = 'active'
			  AND kb.enabled
			  AND `+mappedScope3+`
			ORDER BY kb.id, kb.name ASC`, append([]any{accountId, ownName}, mappedArgs...)...)

	case len(restrictToIds) == 0:
		// Selection ran but chose nothing. Sub-agent's own-name skills must still
		// load — inheritance is just hidden.
		err = dbms.Db.Select(&rows, `
			SELECT DISTINCT ON (kb.id)
			       kb.id,
			       kb.name,
			       COALESCE(kb.description, '') as description,
			       CASE WHEN kb.data_format = 'pdf' THEN '' ELSE COALESCE(kb.data, '') END as data,
		       COALESCE(kb.data_format, '') as data_format,
			       COALESCE(kb.kb_type, 'manual') as kb_type, COALESCE(kb.note_category, '') as note_category
			FROM llm_knowledgebases kb
			`+KBMappingsJoin(1, 3, orgIDs)+`
			WHERE m.account_id = $1
			  AND m.agent_id = $2
			  AND kb.status = 'active'
			  AND kb.enabled
			  AND `+mappedScope3+`
			ORDER BY kb.id, kb.name ASC`, append([]any{accountId, ownName}, mappedArgs...)...)

	default:
		// Selection active with both an own name and inherited names. Union via a
		// single SELECT: own-name KBs always, inherited-name KBs only when they
		// are in the selection set.
		err = dbms.Db.Select(&rows, `
			SELECT DISTINCT ON (kb.id)
			       kb.id,
			       kb.name,
			       COALESCE(kb.description, '') as description,
			       CASE WHEN kb.data_format = 'pdf' THEN '' ELSE COALESCE(kb.data, '') END as data,
		       COALESCE(kb.data_format, '') as data_format,
			       COALESCE(kb.kb_type, 'manual') as kb_type, COALESCE(kb.note_category, '') as note_category
			FROM llm_knowledgebases kb
			`+KBMappingsJoin(1, 5, orgIDs)+`
			WHERE m.account_id = $1
			  AND kb.status = 'active'
			  AND kb.enabled
			  AND `+mappedScope5+`
			  AND (
			      m.agent_id = $2
			      OR (m.agent_id = ANY($3::text[]) AND kb.id = ANY($4::text[]))
			  )
			ORDER BY kb.id, kb.name ASC`, append([]any{accountId, ownName, pq.Array(inheritedNames), pq.Array(restrictToIds)}, mappedArgs...)...)
	}
	if err != nil {
		return "", nil, fmt.Errorf("LoadActiveAgentSkillContents: query failed: %w", err)
	}

	if len(rows) == 0 {
		return "", nil, nil
	}

	block, references := renderSkillsBlock(rows)
	return block, references, nil
}

// MapKBToAgent maps a knowledge base to an agent (creates junction table entry).
// alwaysLoad nil keeps an existing link's flag (false for a new link); non-nil
// sets it. Marking is refused for links the always-load rules exclude — see
// validateAlwaysLoad.
func MapKBToAgent(sc *security.RequestContext, accountId, kbId, agentId string, alwaysLoad *bool) (*KBAgentMapping, error) {
	if accountId == "" {
		return nil, errors.New("account ID is required")
	}

	if kbId == "" {
		return nil, errors.New("knowledgebase ID is required")
	}

	if agentId == "" {
		return nil, errors.New("agent ID is required")
	}

	// Validate user has create/update access to account
	if !sc.GetSecurityContext().Can(accountId, kbModule, "Write") {
		slog.Error("kb: user does not have create access to account", "account_id", accountId)
		return nil, errors.New("you don't have permission to access this resource")
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error("kb: failed to get database manager", "error", err)
		return nil, err
	}

	// First verify the KB exists and belongs to this account
	var kbExists bool
	// An account may map its own KBs and the organisation KBs it can see.
	mapScope, mapScopeArgs := KBAccountScope("", 2, 3, VisibleOrgKnowledgebaseIDs(sc.GetContext(), accountId))
	err = dbms.Db.Get(&kbExists, `
		SELECT EXISTS(SELECT 1 FROM llm_knowledgebases WHERE id = $1 AND `+mapScope+`)`, append([]any{kbId, accountId}, mapScopeArgs...)...)
	if err != nil {
		slog.Error("kb: failed to check KB existence", "error", err)
		return nil, err
	}
	if !kbExists {
		return nil, errors.New("Knowledgebase not found or access denied")
	}

	if alwaysLoad != nil && *alwaysLoad {
		if err := validateAlwaysLoad(dbms, kbId, agentId); err != nil {
			return nil, err
		}
	}
	// A knowledge base mapped to the triage agent becomes part of the account's
	// severity policy, which is read whole: refuse a PDF, an integration KB, or
	// one that would push the policy past its cap.
	if strings.EqualFold(agentId, TriageAgentName) {
		if err := validateTriagePolicyAddition(sc.GetContext(), dbms, accountId, kbId); err != nil {
			return nil, err
		}
	}

	// Insert mapping (or update if already exists)
	result, err := dbms.DoInTransaction(func(tx *sqlx.Tx) (any, error) {
		userId := sc.GetSecurityContext().GetUserId()
		_, err := tx.Exec(`
			INSERT INTO llm_kb_agent_mappings (kb_id, agent_id, account_id, created_by, updated_by, created_at, updated_at, always_load)
			VALUES ($1, $2, $3, $4, $4, NOW(), NOW(), COALESCE($6, FALSE))
			ON CONFLICT (kb_id, agent_id, account_id) DO UPDATE
			SET updated_at = NOW(), updated_by = $5,
			    always_load = COALESCE($6, llm_kb_agent_mappings.always_load)`,
			kbId, agentId, accountId, userId, userId, alwaysLoad)

		if err != nil {
			slog.Error("kb: failed to create agent mapping", "error", err, "kb_id", kbId, "agent_id", agentId)
			return nil, err
		}

		// Fetch the mapping
		var mapping KBAgentMapping
		err = tx.Get(&mapping, `
			SELECT m.kb_id, m.agent_id, m.account_id, m.always_load, m.created_at, m.updated_at,
			       COALESCE(cu.display_name, '') as created_by,
			       COALESCE(uu.display_name, '') as updated_by
			FROM llm_kb_agent_mappings m
			LEFT JOIN users cu ON m.created_by = cu.id
			LEFT JOIN users uu ON m.updated_by = uu.id
			WHERE m.kb_id = $1 AND m.agent_id = $2 AND m.account_id = $3`, kbId, agentId, accountId)

		if err != nil {
			slog.Error("kb: failed to fetch mapping", "error", err, "kb_id", kbId, "agent_id", agentId)
			return nil, err
		}

		return mapping, nil
	})

	if err != nil {
		return nil, err
	}

	mapping := result.(KBAgentMapping)

	// Invalidate cache: the agent's skill menu and the account's always-load links.
	invalidateKBMappingCache(accountId, agentId)

	// Create audit log
	go func() {
		auditReq := &audit.AuditRequest{
			Audits: []audit.Audit{
				{
					AccountId:     accountId,
					EventTime:     time.Now().UTC(),
					EventCategory: "knowledgebase",
					EventType:     "KB_MAP_TO_AGENT",
					EventState:    mapping,
					EventActor:    audit.EventActor(sc.GetSecurityContext().GetUserId()),
					EventTarget:   kbId,
					EventAction:   audit.EventActionUpdate,
					EventStatus:   audit.EventStatusSuccess,
					TransactionId: sc.GetTraceId(),
					EventAttr:     map[string]any{"kb_id": kbId, "agent_id": agentId, "always_load": mapping.AlwaysLoad},
					TenantId:      sc.GetSecurityContext().GetTenantId(),
					UserId:        sc.GetSecurityContext().GetUserId(),
				},
			},
		}
		_ = audit.CreateAudit(sc, auditReq)
	}()

	slog.Info("kb: successfully mapped KB to agent", "kb_id", kbId, "agent_id", agentId, "account_id", accountId)

	return &mapping, nil
}

// UnmapKBFromAgent removes a specific agent mapping from a knowledge base
func UnmapKBFromAgent(sc *security.RequestContext, accountId, kbId, agentId string) error {
	if accountId == "" {
		return errors.New("account ID is required")
	}

	if kbId == "" {
		return errors.New("knowledgebase ID is required")
	}

	if agentId == "" {
		return errors.New("agent ID is required")
	}

	// Validate user has create/update access to account
	if !sc.GetSecurityContext().Can(accountId, kbModule, "Write") {
		slog.Error("kb: user does not have create access to account", "account_id", accountId)
		return errors.New("you don't have permission to access this resource")
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error("kb: failed to get database manager", "error", err)
		return err
	}

	// Delete the mapping
	_, err = dbms.DoInTransaction(func(tx *sqlx.Tx) (any, error) {
		result, err := tx.Exec(`
			DELETE FROM llm_kb_agent_mappings
			WHERE kb_id = $1 AND agent_id = $2 AND account_id = $3`,
			kbId, agentId, accountId)

		if err != nil {
			slog.Error("kb: failed to delete agent mapping", "error", err, "kb_id", kbId, "agent_id", agentId)
			return nil, err
		}

		rowsAffected, _ := result.RowsAffected()
		if rowsAffected == 0 {
			return nil, errors.New("Knowledgebase mapping not found")
		}

		return nil, nil
	})

	if err != nil {
		return err
	}

	// Invalidate cache: the agent's skill menu and the account's always-load links.
	invalidateKBMappingCache(accountId, agentId)

	// Create audit log
	go func() {
		auditReq := &audit.AuditRequest{
			Audits: []audit.Audit{
				{
					AccountId:     accountId,
					EventTime:     time.Now().UTC(),
					EventCategory: "knowledgebase",
					EventType:     "KB_UNMAP_FROM_AGENT",
					EventState:    map[string]any{"kb_id": kbId, "agent_id": agentId},
					EventActor:    audit.EventActor(sc.GetSecurityContext().GetUserId()),
					EventTarget:   kbId,
					EventAction:   audit.EventActionDelete,
					EventStatus:   audit.EventStatusSuccess,
					TransactionId: sc.GetTraceId(),
					EventAttr:     map[string]any{"kb_id": kbId, "agent_id": agentId},
					TenantId:      sc.GetSecurityContext().GetTenantId(),
					UserId:        sc.GetSecurityContext().GetUserId(),
				},
			},
		}
		_ = audit.CreateAudit(sc, auditReq)
	}()

	slog.Info("kb: successfully unmapped KB from agent", "kb_id", kbId, "agent_id", agentId, "account_id", accountId)

	return nil
}

// AgentKBSummary represents an agent with its KB mapping count
type AgentKBSummary struct {
	AgentId string `json:"agent_id" db:"agent_id"`
	KBCount int    `json:"kb_count" db:"kb_count"`
}

// ListAgentsWithKBCounts returns all agents and their KB mapping counts for an account
func ListAgentsWithKBCounts(sc *security.RequestContext, accountId string) ([]AgentKBSummary, error) {
	if accountId == "" {
		return nil, errors.New("account ID is required")
	}

	// Validate user has read access to account
	if !sc.GetSecurityContext().CanReadAccountData(accountId, "ai_agents") {
		slog.Error("kb: user does not have read access to account", "account_id", accountId)
		return nil, errors.New("you don't have permission to access this resource")
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error("kb: failed to get database manager", "error", err)
		return nil, err
	}

	var agentSummaries []AgentKBSummary
	err = dbms.Db.Select(&agentSummaries, `
		SELECT agent_id, COUNT(*) as kb_count
		FROM llm_kb_agent_mappings
		WHERE account_id = $1
		GROUP BY agent_id
		ORDER BY agent_id`, accountId)

	if err != nil {
		slog.Error("kb: failed to query agent KB counts", "error", err, "account_id", accountId)
		return nil, err
	}

	return agentSummaries, nil
}

// KBAgentMappingDetail represents a KB-agent mapping with full details
type KBAgentMappingDetail struct {
	KbId       string    `json:"kb_id" db:"kb_id"`
	KbName     string    `json:"kb_name" db:"kb_name"`
	AgentId    string    `json:"agent_id" db:"agent_id"`
	AccountId  string    `json:"account_id" db:"account_id"`
	AlwaysLoad bool      `json:"always_load" db:"always_load"`
	CreatedBy  string    `json:"created_by,omitempty" db:"created_by"` // Display name, not UUID
	UpdatedBy  string    `json:"updated_by,omitempty" db:"updated_by"` // Display name, not UUID
	CreatedAt  time.Time `json:"created_at" db:"created_at"`
	UpdatedAt  time.Time `json:"updated_at" db:"updated_at"`
}

// ListKBAgentMappings returns all KB-agent mappings for an account. The caller
// needs read on the account: a built-in role, or a Read/Write grant on module
// (same fallback as ListAgentKBs). An empty module admits built-in readers only.
func ListKBAgentMappings(sc *security.RequestContext, accountId, module string) ([]KBAgentMappingDetail, error) {
	if accountId == "" {
		return nil, errors.New("account ID is required")
	}

	// Validate user has read access to account
	if !sc.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeRead) &&
		(module == "" || !sc.GetSecurityContext().CanReadAccountData(accountId, module)) {
		slog.Error("kb: user does not have read access to account", "account_id", accountId)
		return nil, errors.New("you don't have permission to access this resource")
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error("kb: failed to get database manager", "error", err)
		return nil, err
	}

	var mappings []KBAgentMappingDetail
	err = dbms.Db.Select(&mappings, `
		SELECT m.kb_id, kb.name as kb_name, m.agent_id, m.account_id, m.always_load,
		       m.created_at, m.updated_at,
		       COALESCE(cu.display_name, '') as created_by,
		       COALESCE(uu.display_name, '') as updated_by
		FROM llm_kb_agent_mappings m
		INNER JOIN llm_knowledgebases kb ON m.kb_id = kb.id AND kb.kb_type <> 'alert_playbook'
		LEFT JOIN users cu ON m.created_by = cu.id
		LEFT JOIN users uu ON m.updated_by = uu.id
		WHERE m.account_id = $1
		ORDER BY kb.name, m.agent_id`, accountId)

	if err != nil {
		slog.Error("kb: failed to query KB-agent mappings", "error", err, "account_id", accountId)
		return nil, err
	}

	return mappings, nil
}

// ListKBAgents returns all agents that a specific KB is mapped to
func ListKBAgents(sc *security.RequestContext, accountId, kbId string) ([]string, error) {
	if accountId == "" {
		return nil, errors.New("account ID is required")
	}

	if kbId == "" {
		return nil, errors.New("knowledgebase ID is required")
	}

	// Validate user has read access to account
	if !sc.GetSecurityContext().CanReadAccountData(accountId, "ai_agents") {
		slog.Error("kb: user does not have read access to account", "account_id", accountId)
		return nil, errors.New("you don't have permission to access this resource")
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error("kb: failed to get database manager", "error", err)
		return nil, err
	}

	// First verify the KB exists and this account may read it
	scope, scopeArgs := KBAccountScope("", 2, 3, VisibleOrgKnowledgebaseIDs(sc.GetContext(), accountId))
	var kbExists bool
	err = dbms.Db.Get(&kbExists, `
		SELECT EXISTS(SELECT 1 FROM llm_knowledgebases WHERE id = $1 AND `+scope+`)`, append([]any{kbId, accountId}, scopeArgs...)...)
	if err != nil {
		slog.Error("kb: failed to check KB existence", "error", err)
		return nil, err
	}
	if !kbExists {
		return nil, errors.New("Knowledgebase not found or access denied")
	}

	var agentIds []string
	err = dbms.Db.Select(&agentIds, `
		SELECT agent_id
		FROM llm_kb_agent_mappings
		WHERE kb_id = $1 AND account_id = $2
		ORDER BY agent_id`, kbId, accountId)

	if err != nil {
		slog.Error("kb: failed to query KB agents", "error", err, "kb_id", kbId)
		return nil, err
	}

	return agentIds, nil
}
