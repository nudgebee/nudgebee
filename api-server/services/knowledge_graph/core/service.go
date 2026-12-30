package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/security"
	"nudgebee/services/tenant"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"golang.org/x/sync/errgroup"
)

const (
	// errRowsAffected is the wrap format for sql.Result.RowsAffected failures.
	errRowsAffected = "failed to get rows affected: %w"
)

// emptyJSONObject is a pre-allocated []byte for empty JSON objects to avoid
// per-iteration json.Marshal calls for nil/empty maps in hot loops.
var emptyJSONObject = []byte("{}")

// marshalMapOrEmpty marshals a map to JSON, returning a pre-allocated empty
// JSON object literal for empty maps to skip encoding overhead.
// Nil maps serialize as JSON null to preserve nil-detection in downstream code.
func marshalMapOrEmpty(m map[string]interface{}) ([]byte, error) {
	if m == nil {
		return json.Marshal(m)
	}
	if len(m) == 0 {
		return emptyJSONObject, nil
	}
	return json.Marshal(m)
}

// emptyJSONArray is the canonical empty jsonb array literal used for
// contributing_sources when an edge has no recorded contributors yet.
var emptyJSONArray = []byte("[]")

// marshalContributingSources marshals an EdgeContributingSource slice to a
// jsonb-compatible byte slice. When the slice is empty, the edge's current
// Source is used as the single seed entry so dedup-time merges always see at
// least one contributor (matches the in-memory invariant produced by
// DeduplicateEdgesWithPriority).
func marshalContributingSources(srcs []EdgeContributingSource, fallbackSource string) ([]byte, error) {
	if len(srcs) > 0 {
		return json.Marshal(srcs)
	}
	if fallbackSource == "" {
		return emptyJSONArray, nil
	}
	return json.Marshal([]EdgeContributingSource{
		{Source: fallbackSource, LastSeenAt: time.Now()},
	})
}

// marshalStringMapOrEmpty is the string-valued variant of marshalMapOrEmpty.
func marshalStringMapOrEmpty(m map[string]string) ([]byte, error) {
	if m == nil {
		return json.Marshal(m)
	}
	if len(m) == 0 {
		return emptyJSONObject, nil
	}
	return json.Marshal(m)
}

// marshalSingleKeyValue builds a JSON object string for a single key-value pair
// without invoking the full JSON encoder, e.g. `{"key":"value"}`.
// Keys and values are escaped via json.Marshal on the string values only.
func marshalSingleKeyValue(key, value string) (string, error) {
	k, err := json.Marshal(key)
	if err != nil {
		return "", err
	}
	v, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.Grow(1 + len(k) + 1 + len(v) + 1)
	b.WriteByte('{')
	b.Write(k)
	b.WriteByte(':')
	b.Write(v)
	b.WriteByte('}')
	return b.String(), nil
}

// SourceInterface defines the interface that all sources must implement
type SourceInterface interface {
	GetName() string
	BuildGraph(ctx *security.RequestContext, req *SourceBuildRequest) (*Graph, error)
	IsEnabled() bool
	Validate() error
}

// SourceBuildRequest contains parameters for building a graph from a source
type SourceBuildRequest struct {
	TenantID       string
	CloudAccountID string
	TimeRange      *TimeRange
	Filters        map[string]string
	Region         string // Filter by AWS region
}

// TenantScopedSource is an additive interface for SourceCategoryIntegration sources
// (e.g. github) that have no cloud_account_id of their own — the integration is
// configured once per tenant, not per cloud account. BuildGraphs' Phase 1b calls
// ListInstances to discover the tenant's configured instances of the integration,
// then calls the embedded SourceInterface.BuildGraph once per instance, passing
// the instance's ID as SourceBuildRequest.CloudAccountID (a dispatch/partition key
// only — knowledge_graph_node/_edge.cloud_account_id has no FK to cloud_accounts).
type TenantScopedSource interface {
	SourceInterface
	ListInstances(ctx *security.RequestContext, tenantID string) ([]IntegrationInstance, error)
}

// IntegrationInstance is one configured instance of a tenant-scoped integration
// source (e.g. one connected GitHub org/account).
type IntegrationInstance struct {
	ID   string // the integrations.id row — used as CloudAccountID for KG rows
	Name string // integration_config_name, for logging/metadata
}

// ExternalServiceEnricherInterface defines the interface for enriching external services
// with cloud resources. This is called after all flow sources complete, allowing
// cross-source node matching.
type ExternalServiceEnricherInterface interface {
	// EnrichExternalServices matches external services with cloud resources
	// Parameters:
	//   - reqCtx: Request context for authentication
	//   - externalServices: External service nodes to enrich
	//   - allNodes: All nodes from all flow sources (for node matching)
	//   - allEdges: All edges from all flow sources
	//   - tenantID: Tenant identifier
	// Returns:
	//   - enrichedNodes: All nodes including enriched external services
	//   - enrichedEdges: All edges including new cloud resource edges
	EnrichExternalServices(
		reqCtx *security.RequestContext,
		externalServices []*DbNode,
		allNodes []*DbNode,
		allEdges []*DbEdge,
		tenantID string,
	) ([]*DbNode, []*DbEdge, error)
}

// CrossSourceEnricherInterface defines the interface for enriching nodes
// with cross-source relationships. Called after all infrastructure sources complete
// but before flow sources, enabling cross-account matching (e.g., AWS LoadBalancer -> K8s).
type CrossSourceEnricherInterface interface {
	GetName() string
	EnrichCrossSources(
		reqCtx *security.RequestContext,
		allNodes []*DbNode,
		allEdges []*DbEdge,
		tenantID string,
	) ([]*DbNode, []*DbEdge, error)
}

const (
	// Account renames show up within this window on every replica (#40807).
	accountMappingsCacheTTL    = 5 * time.Minute
	msgAccountMappingsFallback = "failed to get account mappings, proceeding without name conversion"
)

type accountMappingsCacheEntry struct {
	mu        sync.RWMutex
	data      map[string]map[string]string // tenantID -> accountID -> accountName
	expiresAt map[string]time.Time         // tenantID -> expiry time
}

// Service is the main knowledge graph service
type Service struct {
	logger                    *slog.Logger
	sources                   map[string]SourceInterface
	flowSources               map[string]FlowSourceInterface
	externalServiceEnricher   ExternalServiceEnricherInterface
	crossSourceEnrichers      []CrossSourceEnricherInterface
	dbManager                 *database.DatabaseManager
	defaultRelationshipsPath  string
	defaultRelationshipsCache []CrossAccountRelationship
	ctx                       *security.RequestContext
	accountMappingsCache      accountMappingsCacheEntry
	// podSynth synthesizes Pod entities + Pod→Node RUNS_ON and
	// Workload→Pod MANAGES edges on read. Pods are never persisted;
	// see pod_synthesizer.go.
	podSynth *PodSynthesizer
}

// FlowSourceInterface defines the interface for flow sources
// Flow sources enrich the graph with flow relationships (CALLS, PUBLISHES_TO, etc.)
type FlowSourceInterface interface {
	GetName() string
	BuildFlowRelationships(ctx *security.RequestContext, req *FlowSourceBuildRequest) ([]*DbEdge, []*DbNode, error)
	IsEnabled() bool
	Validate() error
	GetSourceCategory() FlowSourceCategory
}

// FlowSourceBuildRequest contains parameters for building flow relationships
type FlowSourceBuildRequest struct {
	TenantID        string
	CloudAccountID  string
	CloudAccountIDs []string
	TimeRange       *TimeRange
	Filters         map[string]string
	ExistingNodes   []*DbNode
	// Build is shared by every flow source of this build (see FlowBuildState).
	// Nil when a source is invoked outside buildFlowRelationships.
	Build *FlowBuildState
}

// FlowSourceCategory defines the category of flow source
type FlowSourceCategory string

const (
	FlowSourceCategoryTracing    FlowSourceCategory = "tracing"
	FlowSourceCategoryNetworking FlowSourceCategory = "networking"
	FlowSourceCategoryLogs       FlowSourceCategory = "logs"
	FlowSourceCategoryMetrics    FlowSourceCategory = "metrics"
	FlowSourceCategoryCustom     FlowSourceCategory = "custom"
	FlowSourceCategoryManual     FlowSourceCategory = "manual"
)

// Batch sizes for database inserts to avoid PostgreSQL parameter limit (65535).
// PostgreSQL caps bind parameters at uint16 max (65535); each row consumes one
// parameter per column in the upsert, so batch_size * len(cols) must stay below it.
// When you add a column to nodeUpsertCols/edgeUpsertCols, recompute these — the
// regression test in service_test.go pins the math.
const (
	EdgeBatchSize = 4500 // × len(edgeUpsertCols)=14 → 63,000 params
	NodeBatchSize = 4000 // × len(nodeUpsertCols)=14 → 56,000 params
)

// nodeUpsertCols are the columns written by SaveNodes. Order must match the
// values slice built per row in SaveNodes.
var nodeUpsertCols = []string{
	"id", "created_at", "updated_at",
	"properties", "labels", "query_attributes", "ontology_attributes",
	"cloud_account_id", "tenant_id",
	"unique_key", "node_type", "specific_type", "level",
	"last_sync_version", "is_active", "source",
}

// edgeUpsertCols are the columns written by SaveEdges. Order must match the
// values slice built per row in SaveEdges.
var edgeUpsertCols = []string{
	"id", "created_at", "updated_at",
	"source_node_id", "destination_node_id", "relationship_type",
	"properties", "cloud_account_id", "tenant_id",
	"level", "is_active", "last_sync_version",
	"source", "contributing_sources",
}

// edgeConflictCols is the unique constraint SaveEdges arbitrates on (migration
// V578) — the natural key of an edge.
//
// EdgeIDFor hashes exactly these columns, which is what keeps the primary key
// and this arbiter in agreement. Adding a column here without adding it to
// EdgeIDFor reopens #38046: a row would then be able to miss the DO UPDATE arm
// and still collide on knowledge_graph_edge_pkey. TestEdgeConflictColsMatchEdgeIDFor
// pins the two together.
var edgeConflictCols = []string{
	"source_node_id", "destination_node_id", "relationship_type",
	"cloud_account_id", "tenant_id",
}

// NewService creates a new knowledge graph service
func NewService(ctx *security.RequestContext, logger *slog.Logger, dbManager *database.DatabaseManager) *Service {
	if logger == nil {
		logger = slog.Default()
	}

	return &Service{
		sources:     make(map[string]SourceInterface),
		flowSources: make(map[string]FlowSourceInterface),
		logger:      logger,
		dbManager:   dbManager,
		ctx:         ctx,
		accountMappingsCache: accountMappingsCacheEntry{
			data:      make(map[string]map[string]string),
			expiresAt: make(map[string]time.Time),
		},
		podSynth: NewPodSynthesizer(dbManager, logger),
	}
}

// RegisterSource registers a new source with the service
func (s *Service) RegisterSource(source SourceInterface) error {
	if source == nil {
		return fmt.Errorf("source cannot be nil")
	}

	name := source.GetName()
	if name == "" {
		return fmt.Errorf("source name cannot be empty")
	}

	if err := source.Validate(); err != nil {
		return fmt.Errorf("source validation failed: %w", err)
	}

	s.sources[name] = source
	s.logger.Info("registered knowledge graph source", "source", name, "enabled", source.IsEnabled())
	return nil
}

// RegisterFlowSource registers a new flow source with the service
func (s *Service) RegisterFlowSource(flowSource FlowSourceInterface) error {
	if flowSource == nil {
		return fmt.Errorf("flow source cannot be nil")
	}

	name := flowSource.GetName()
	if name == "" {
		return fmt.Errorf("flow source name cannot be empty")
	}

	if err := flowSource.Validate(); err != nil {
		return fmt.Errorf("flow source validation failed: %w", err)
	}

	s.flowSources[name] = flowSource
	s.logger.Info("registered knowledge graph flow source",
		"flow_source", name,
		"category", flowSource.GetSourceCategory(),
		"enabled", flowSource.IsEnabled())
	return nil
}

// alwaysOnFlowSources lists flow sources that must run on every build cycle
// regardless of the tenant filter. These are flow sources whose work is
// gated by the *presence of tenant-owned rows* (e.g. the `manual` source
// reads from kg_manual_dependencies), so the act of populating the source's
// backing data IS the opt-in — operators shouldn't have to also toggle a
// flag in the tenant filter and wonder why their declared edges never
// appeared. The flow source itself is a no-op when its backing table holds
// zero rows for the tenant, so the overhead is one bounded SELECT per
// tenant per build cycle.
//
// The rest are switched on and off by server config, not by the tenant: they
// have no Coverage checkbox, so a saved selection must not silently drop them
// (#43285). Each is skipped at build time while its config leaves it disabled.
// Every registered flow source is in exactly one of this list,
// toggleableFlowSources (filter_repository.go) and switchableFlowSources (the
// flow-log sources each tenant switches); a test in flow_sources holds that.
// Keep this list alphabetically sorted.
var alwaysOnFlowSources = []string{
	"gcp-cloud-traces",
	"manual",
	VMServiceMapSourceName,
}

// AlwaysOnFlowSources returns a copy of the always-on flow source names.
func AlwaysOnFlowSources() []string {
	return append([]string(nil), alwaysOnFlowSources...)
}

// applyAlwaysOnFlowSources returns `requested` augmented with every entry in
// `alwaysOnFlowSources` that wasn't already present. Order is preserved and
// duplicates are skipped. Called at every entry point that materializes
// req.FlowSources so the always-on guarantee holds regardless of how the
// caller assembled the list (cron / queue / direct RPC).
func applyAlwaysOnFlowSources(requested []string) []string {
	seen := make(map[string]bool, len(requested)+len(alwaysOnFlowSources))
	for _, name := range requested {
		seen[name] = true
	}
	result := requested
	for _, name := range alwaysOnFlowSources {
		if !seen[name] {
			result = append(result, name)
			seen[name] = true
		}
	}
	return result
}

// switchableFlowSources are flow sources each tenant switches on or off (KG
// settings → Coverage → "Network flow logs"), with the value a tenant gets until
// it saves one. They query flow logs in the customer's own cloud account, which
// the provider may bill. They are never part of the "all enabled sources"
// default; the build request's SwitchedOnFlowSources names the ones that run.
var switchableFlowSources = map[string]bool{
	"aws-vpc-flow":    true,
	"azure-vnet-flow": false,
}

// IsSwitchableFlowSource reports whether name is switched per tenant.
func IsSwitchableFlowSource(name string) bool {
	_, ok := switchableFlowSources[name]
	return ok
}

// SwitchableFlowSourceDefault is the value a tenant has for name until it saves one.
func SwitchableFlowSourceDefault(name string) bool {
	return switchableFlowSources[name]
}

// SwitchableFlowSourceNames returns the switchable flow sources, sorted.
func SwitchableFlowSourceNames() []string {
	names := make([]string, 0, len(switchableFlowSources))
	for name := range switchableFlowSources {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// applySwitchedFlowSources is the one place that decides switchable flow
// sources: every one not switched on is dropped from requested, whatever put
// it there (a default, a coverage list, a build claim), and when add is set the
// switched-on ones are appended.
func applySwitchedFlowSources(requested, switchedOn []string, add bool) []string {
	result := make([]string, 0, len(requested)+len(switchedOn))
	for _, name := range requested {
		if !IsSwitchableFlowSource(name) || slices.Contains(switchedOn, name) {
			result = append(result, name)
		}
	}
	if add {
		for _, name := range switchedOn {
			if IsSwitchableFlowSource(name) && !slices.Contains(result, name) {
				result = append(result, name)
			}
		}
	}
	return result
}

// selectFlowSources returns the flow sources a build runs. This is the canonical
// injection point — every downstream check (the Phase 2.5 gate,
// buildFlowRelationships, the "did flow sources successfully run?" tracking)
// sees the final list.
func (s *Service) selectFlowSources(req *BuildRequest) []string {
	if !req.Partial {
		flowSources := req.FlowSources
		if len(flowSources) == 0 {
			flowSources = s.defaultEnabledFlowSources()
		}
		// Always-on flow sources (e.g. `manual`) get appended regardless of what
		// the tenant filter said; switchable ones only when switched on.
		flowSources = applyAlwaysOnFlowSources(flowSources)
		return applySwitchedFlowSources(flowSources, req.SwitchedOnFlowSources, true)
	}
	if len(req.FlowSources) > 0 {
		// Partial build with flow sources explicitly requested: honour them, and
		// still inject the always-on ones so the list means the same thing here as
		// it does for a tenant-wide build. Switchable sources only when switched on.
		flowSources := applyAlwaysOnFlowSources(req.FlowSources)
		return applySwitchedFlowSources(flowSources, req.SwitchedOnFlowSources, false)
	}
	return req.FlowSources
}

// defaultEnabledFlowSources returns the names of all registered flow sources
// that are currently enabled, sorted alphabetically for deterministic ordering.
// Used as the default when a BuildRequest does not specify FlowSources.
// Switchable sources are never part of it (see switchableFlowSources).
func (s *Service) defaultEnabledFlowSources() []string {
	names := make([]string, 0, len(s.flowSources))
	for name, flowSource := range s.flowSources {
		if flowSource.IsEnabled() && !IsSwitchableFlowSource(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// RegisterExternalServiceEnricher registers the external service enricher
// This enricher is called after all flow sources complete to match external services
// with cloud resources across all flow sources
func (s *Service) RegisterExternalServiceEnricher(enricher ExternalServiceEnricherInterface) error {
	if enricher == nil {
		return fmt.Errorf("external service enricher cannot be nil")
	}

	s.externalServiceEnricher = enricher
	s.logger.Info("registered external service enricher")
	return nil
}

// RegisterCrossSourceEnricher registers a cross-source enricher
// Cross-source enrichers are called after all infrastructure sources complete (Phase 2.1)
// but before flow sources, enabling cross-account matching (e.g., AWS LoadBalancer -> K8s)
func (s *Service) RegisterCrossSourceEnricher(enricher CrossSourceEnricherInterface) error {
	if enricher == nil {
		return fmt.Errorf("cross-source enricher cannot be nil")
	}

	// Check for duplicate registration
	enricherName := enricher.GetName()
	for _, existing := range s.crossSourceEnrichers {
		if existing.GetName() == enricherName {
			s.logger.Debug("cross-source enricher already registered, skipping", "name", enricherName)
			return nil // Skip duplicate, not an error
		}
	}

	s.crossSourceEnrichers = append(s.crossSourceEnrichers, enricher)
	s.logger.Info("registered cross-source enricher", "name", enricherName)
	return nil
}

// ListFlowSources returns information about all registered flow sources
func (s *Service) ListFlowSources() []FlowSourceInfo {
	flowSources := make([]FlowSourceInfo, 0, len(s.flowSources))
	for name, flowSource := range s.flowSources {
		flowSources = append(flowSources, FlowSourceInfo{
			Name:     name,
			Category: flowSource.GetSourceCategory(),
			Enabled:  flowSource.IsEnabled(),
		})
	}
	return flowSources
}

// FlowSourceInfo contains information about a flow source
type FlowSourceInfo struct {
	Name     string             `json:"name"`
	Category FlowSourceCategory `json:"category"`
	Enabled  bool               `json:"enabled"`
}

// SetDefaultRelationshipsPath sets the path to the default relationships JSON file
func (s *Service) SetDefaultRelationshipsPath(path string) error {
	s.logger.Info("loading default relationships from file", "path", path)

	relationships, err := LoadDefaultRelationships(path)
	if err != nil {
		return fmt.Errorf("failed to load default relationships: %w", err)
	}

	s.defaultRelationshipsPath = path
	s.defaultRelationshipsCache = relationships
	s.logger.Info("successfully loaded default relationships", "count", len(relationships))
	return nil
}

// GetDefaultRelationships returns the cached default relationships
// If no cache is set (via SetDefaultRelationshipsPath), falls back to embedded defaults
func (s *Service) GetDefaultRelationships() []CrossAccountRelationship {
	if s.defaultRelationshipsCache == nil {
		// Fall back to embedded default relationships
		defaults, err := loadDefaultRelationships()
		if err != nil {
			s.logger.Warn("failed to load embedded default relationships", "error", err)
			return []CrossAccountRelationship{}
		}
		s.logger.Info("using embedded default relationships", "count", len(defaults))
		return defaults
	}
	return s.defaultRelationshipsCache
}

// getActiveAccountsForTenant retrieves all active accounts for a given tenant
func (s *Service) getActiveAccountsForTenant(ctx *security.RequestContext, tenantID string, accountIDs []string) ([]models.Account, error) {
	query := `
		SELECT
			ca.id,
			ca.cloud_provider,
			ca.account_number,
			ca.account_name,
			ca.created_at,
			ca.created_by,
			ca.updated_at,
			ca.updated_by,
			ca.billing_source,
			ca.start_date,
			ca.tenant,
			ca.assume_role,
			ca.region,
			ca.status,
			ca.account_url,
			ca.budget,
			ca.synced_at,
			ca.sync_status,
			ca.account_access,
			ca.account_purpose,
			ca.data,
			ca.access_key,
			ca.access_secret,
			ca.account_type,
			ca.agent_access_key,
			ca.agent_access_secret,
			ca.agent_synced_at,
			ca.sync_status_message,
			ca.external_id,
			ca.etl_attempt,
			ca.parent_account_id,
			ca.access_secret_v2,
			ca.account_env
		FROM cloud_accounts ca
		WHERE ca.tenant = $1
			AND ca.status = 'active'
	`
	args := []interface{}{tenantID}

	// Add account_id filter if provided
	if len(accountIDs) > 0 {
		placeholders := make([]string, len(accountIDs))
		for i, accountID := range accountIDs {
			placeholders[i] = fmt.Sprintf("$%d", i+2)
			args = append(args, accountID)
		}
		query += fmt.Sprintf(" AND ca.id IN (%s)", strings.Join(placeholders, ","))
	}

	query += " ORDER BY ca.cloud_provider, ca.account_name"

	rows, err := s.dbManager.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query active accounts: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			s.logger.Warn("failed to close rows", "error", closeErr)
		}
	}()

	var accounts []models.Account
	for rows.Next() {
		var account models.Account
		err := rows.Scan(
			&account.Id,
			&account.CloudProvider,
			&account.AccountNumber,
			&account.AccountName,
			&account.CreatedAt,
			&account.CreatedBy,
			&account.UpdatedAt,
			&account.UpdatedBy,
			&account.BillingSource,
			&account.StartDate,
			&account.Tenant,
			&account.AssumeRole,
			&account.Region,
			&account.Status,
			&account.AccountUrl,
			&account.Budget,
			&account.SyncedAt,
			&account.SyncStatus,
			&account.AccountAccess,
			&account.AccountPurpose,
			&account.Data,
			&account.AccessKey,
			&account.AccessSecret,
			&account.AccountType,
			&account.AgentAccessKey,
			&account.AgentAccessSecret,
			&account.AgentSyncedAt,
			&account.SyncStatusMessage,
			&account.ExternalId,
			&account.EtlAttempt,
			&account.ParentAccountId,
			&account.AccessSecretV2,
			&account.AccountEnv,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan account: %w", err)
		}
		accounts = append(accounts, account)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating account rows: %w", err)
	}

	return accounts, nil
}

// AccountRef is the minimal description of a cloud account that callers outside
// the build need: its id and which provider it belongs to.
type AccountRef struct {
	ID            string
	CloudProvider string
}

// ListActiveAccounts returns the tenant's active cloud accounts, optionally
// restricted to accountIDs. It shares getActiveAccountsForTenant with the build,
// so "active account" means the same thing to both.
func (s *Service) ListActiveAccounts(ctx *security.RequestContext, tenantID string, accountIDs []string) ([]AccountRef, error) {
	accounts, err := s.getActiveAccountsForTenant(ctx, tenantID, accountIDs)
	if err != nil {
		return nil, err
	}
	refs := make([]AccountRef, 0, len(accounts))
	for _, a := range accounts {
		refs = append(refs, AccountRef{ID: a.Id, CloudProvider: a.CloudProvider})
	}
	return refs, nil
}

// SourceCategory defines whether a source is account-specific or integration-specific
type SourceCategory string

const (
	SourceCategoryAccount     SourceCategory = "account"     // Account-specific sources (aws, k8s)
	SourceCategoryIntegration SourceCategory = "integration" // Integration-specific sources
)

// getSourceCategory returns the category of a source
func (s *Service) getSourceCategory(sourceName string) SourceCategory {
	integrationSources := map[string]bool{
		"github":    true,
		"gitlab":    true,
		"pagerduty": true,
		// Add other integration sources here as they are implemented
	}

	if integrationSources[sourceName] {
		return SourceCategoryIntegration
	}
	return SourceCategoryAccount
}

// shouldIncrementSyncVersion determines if sync version should be incremented based on sources
// Returns true if any static source (aws, k8s) is present, or if no sources are defined (meaning all sources apply)
// Returns false if only flow sources (ebpf, datadog, traces) are present
func (s *Service) shouldIncrementSyncVersion(sources []string, flowSources []string) bool {
	// If no sources are defined, all sources are applicable (including static ones)
	if len(sources) == 0 {
		return true
	}

	// Define static sources that should increment version
	staticSources := map[string]bool{
		"aws":        true,
		"k8s":        true,
		"azure":      true,
		"gcp":        true,
		"github":     true,
		"gitlab":     true,
		"pagerduty":  true,
		"selfhosted": true,
	}

	// Check if any static source is present in sources list
	for _, source := range sources {
		if staticSources[source] {
			return true
		}
	}

	// If no static sources found, don't increment version
	// (flow sources alone don't mark nodes inactive)
	return false
}

// getApplicableSourcesForAccount returns the list of sources that should be used for a given account type
// Returns two lists: account-specific sources and integration-specific sources
func (s *Service) getApplicableSourcesForAccount(cloudProvider string, requestedSources []string) ([]string, []string) {
	// Define mapping of cloud providers to applicable sources
	sourceMapping := map[string][]string{
		"K8s":   {"k8s"},   // K8s accounts can use K8s sources
		"AWS":   {"aws"},   // AWS accounts can use AWS sources
		"Azure": {"azure"}, // Azure accounts can use Azure sources
		"GCP":   {"gcp"},   // GCP accounts can use GCP sources
		// Self-hosted VM accounts (account_type 'vm') read the hosts their
		// forager scanned; see sources/selfhosted.
		"SelfHosted": {"selfhosted"},
	}

	applicableSources, exists := sourceMapping[cloudProvider]
	if !exists {
		// Default to empty for unknown providers
		applicableSources = []string{}
	}

	// If specific sources are requested, filter to only applicable ones
	if len(requestedSources) > 0 {
		filtered := make([]string, 0)
		for _, requested := range requestedSources {
			for _, applicable := range applicableSources {
				if requested == applicable {
					filtered = append(filtered, requested)
					break
				}
			}
		}
		applicableSources = filtered
	}

	// Separate into account-specific and integration-specific sources
	accountSources := make([]string, 0)
	integrationSources := make([]string, 0)

	for _, source := range applicableSources {
		if s.getSourceCategory(source) == SourceCategoryAccount {
			accountSources = append(accountSources, source)
		} else {
			integrationSources = append(integrationSources, source)
		}
	}

	return accountSources, integrationSources
}

// BuildGraphs builds knowledge graphs from all specified sources and merges them into a single unified graph
// Architecture:
// Phase 1: Build account-specific graphs (AWS, K8s) for each account
// Phase 2: Build integration-specific graphs (Datadog) once per unique integration
// Phase 3: Merge all graphs and create cross-account relationships
func (s *Service) BuildGraphs(ctx *security.RequestContext, req *BuildRequest) (*BuildResponse, error) {
	response := &BuildResponse{
		Success:         true,
		AccountMetadata: make([]AccountGraphMetadata, 0),
	}

	if req.Partial && len(req.AccountIDs) == 0 {
		return nil, fmt.Errorf("partial build requires at least one account id")
	}

	// If no flow sources requested, default to all enabled registered flow sources.
	// Done up-front so shouldIncrementSyncVersion and any logging below see the
	// final set rather than an empty slice.
	//
	// A partial build skips flow sources unless they were explicitly requested:
	// flow sources observe traffic tenant-wide, so re-running them for one account
	// costs a full tenant sweep for edges the hourly build refreshes anyway. Leaving
	// the list empty also keeps successfulFlowSources empty, which makes the node
	// sweep protect every flow-sourced row.
	req.FlowSources = s.selectFlowSources(req)

	// Fetch all active accounts for tenant
	s.logger.Info("building knowledge graphs for all active accounts",
		"tenant_id", req.TenantID)
	ctx = security.NewRequestContextForTenantAdmin(req.TenantID, s.logger, ctx.GetTracer(), ctx.GetMeter())
	accounts, err := s.getActiveAccountsForTenant(ctx, req.TenantID, req.AccountIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch active accounts for tenant: %w", err)
	}

	if len(accounts) == 0 {
		s.logger.Warn("no active accounts found for tenant", "tenant_id", req.TenantID)
		// Nothing to build, but the graph may still hold accounts disabled since the
		// last build. Retire them, and refresh the filter options they fed.
		if req.SaveToDB && s.logRetiredInactiveAccounts(req.TenantID) > 0 {
			s.refreshFilterOptionsCache(req.TenantID)
		}
		return &BuildResponse{
			Success: false,
			Error:   "no active accounts found for tenant",
		}, nil
	}

	s.logger.Info("found active accounts for tenant",
		"tenant_id", req.TenantID,
		"account_count", len(accounts))

	// Get filter for sync version tracking
	filterRepo := NewFilterRepository(s.dbManager, s.logger)
	filter, err := filterRepo.GetFilterForTenant(ctx, req.TenantID, "")
	if err != nil {
		s.logger.Warn("failed to get filter for tenant, will use sync version 0",
			"tenant_id", req.TenantID,
			"error", err)
		return nil, fmt.Errorf("failed to get filter for tenant: %w", err)
	}

	// Determine if sync version should be incremented
	shouldIncrement := s.shouldIncrementSyncVersion(req.Sources, req.FlowSources)
	var currentSyncVersion int64 = 0
	var filterID uuid.UUID

	if filter != nil {
		filterID = filter.ID
		if shouldIncrement {
			currentSyncVersion = filter.LastSyncVersion + 1
			s.logger.Info("incrementing sync version",
				"tenant_id", req.TenantID,
				"previous_version", filter.LastSyncVersion,
				"new_version", currentSyncVersion,
				"sources", req.Sources)
		} else {
			currentSyncVersion = filter.LastSyncVersion
			s.logger.Info("keeping sync version unchanged (flow sources only)",
				"tenant_id", req.TenantID,
				"sync_version", currentSyncVersion,
				"sources", req.Sources,
				"flow_sources", req.FlowSources)
		}
	} else {
		s.logger.Warn("no filter found for tenant, using sync version 0",
			"tenant_id", req.TenantID)
	}

	// Flow sources that completed this sync without error. Populated in Phase 2.5
	// below; consumed by markInactiveNodes to decide which flow-sourced rows are
	// eligible for the infra-authoritative sweep branch. A flow source absent
	// from this list (because it errored or wasn't run) protects its rows from
	// being tombstoned this cycle.
	successfulFlowSources := make([]string, 0, len(req.FlowSources))

	// Context nodes are the other accounts' active nodes, loaded from the database
	// for a partial build so the cross-source enrichers and cross-account rules can
	// still match against them. contextIDs is what keeps them out of SaveNodes.
	var contextIDs map[string]struct{}

	// Cross-source enrichers that ran to completion this build. Feeds the scoped
	// edge sweep's ran-set: an enricher that did not run must not have its edges
	// tombstoned.
	ranEnrichers := make([]string, 0, len(s.crossSourceEnrichers))

	// Unified graph to hold all nodes and edges from all accounts and sources
	unifiedGraph := &Graph{
		Nodes:       make([]*DbNode, 0),
		Edges:       make([]*DbEdge, 0),
		TenantID:    req.TenantID,
		GeneratedAt: time.Now(),
	}

	// What each source added to unifiedGraph, so a build stopped by the size fuse
	// can say which account and source to look at (see build_size_guard.go).
	var contributions []sourceContribution

	// ========================================================================
	// PHASE 1: Build account-specific graphs (AWS, K8s)
	// ========================================================================
	s.logger.Info("Phase 1: Building account-specific graphs")

	for _, account := range accounts {
		accountMetadata := AccountGraphMetadata{
			AccountID:      account.Id,
			AccountName:    account.AccountName,
			CloudProvider:  account.CloudProvider,
			SourcesBuilt:   make([]string, 0),
			BuildSucceeded: true,
		}

		s.logger.Info("processing account",
			"account_id", account.Id,
			"account_name", account.AccountName,
			"cloud_provider", account.CloudProvider)

		// Get applicable sources for this account (separated by category)
		accountSources, integrationSources := s.getApplicableSourcesForAccount(account.CloudProvider, req.Sources)

		if len(accountSources) == 0 && len(integrationSources) == 0 {
			s.logger.Warn("no applicable sources for account",
				"account_id", account.Id,
				"cloud_provider", account.CloudProvider)
			accountMetadata.BuildSucceeded = false
			accountMetadata.Error = "no applicable sources for account type"
			response.AccountMetadata = append(response.AccountMetadata, accountMetadata)
			continue
		}

		accountNodeCount := 0
		accountEdgeCount := 0

		// Build graph from account-specific sources only
		for _, sourceName := range accountSources {
			source, exists := s.sources[sourceName]
			if !exists {
				s.logger.Warn("source not found", "source", sourceName, "account_id", account.Id)
				continue
			}

			if !source.IsEnabled() {
				s.logger.Warn("source not enabled", "source", sourceName, "account_id", account.Id)
				continue
			}

			sourceReq := &SourceBuildRequest{
				TenantID:       account.Tenant,
				CloudAccountID: account.Id,
				TimeRange:      req.TimeRange,
				Filters:        req.Filters,
			}

			s.logger.Info("building graph from account source",
				"source", sourceName,
				"account_id", account.Id,
				"account_name", account.AccountName)
			startTime := time.Now()

			graph, err := source.BuildGraph(ctx, sourceReq)
			if err != nil {
				s.logger.Error("failed to build graph from source",
					"source", sourceName,
					"account_id", account.Id,
					"error", err,
					"duration", time.Since(startTime).Seconds())

				if accountMetadata.Error == "" {
					accountMetadata.Error = fmt.Sprintf("source '%s': %v", sourceName, err)
				} else {
					accountMetadata.Error += fmt.Sprintf("; source '%s': %v", sourceName, err)
				}
				accountMetadata.BuildSucceeded = false
				continue
			}

			// Merge nodes and edges from this source into unified graph
			unifiedGraph.Nodes = append(unifiedGraph.Nodes, graph.Nodes...)
			unifiedGraph.Edges = append(unifiedGraph.Edges, graph.Edges...)

			accountNodeCount += len(graph.Nodes)
			accountEdgeCount += len(graph.Edges)
			accountMetadata.SourcesBuilt = append(accountMetadata.SourcesBuilt, sourceName)

			for _, node := range graph.Nodes {
				node.CloudAccountID = account.Id
				node.TenantID = req.TenantID
			}
			for _, edge := range graph.Edges {
				edge.CloudAccountID = account.Id
				edge.TenantID = req.TenantID
			}

			s.logger.Info("successfully built graph from account source",
				"source", sourceName,
				"account_id", account.Id,
				"nodes", len(graph.Nodes),
				"edges", len(graph.Edges),
				"duration", time.Since(startTime).Seconds())

			contributions = append(contributions, sourceContribution{
				AccountID: account.Id, AccountName: account.AccountName, Source: sourceName,
				Nodes: len(graph.Nodes), Edges: len(graph.Edges),
			})
			if err := s.enforceBuildSize(ctx, req.TenantID, "phase 1 source "+sourceName,
				len(unifiedGraph.Nodes), len(unifiedGraph.Edges), contributions); err != nil {
				return nil, err
			}
		}

		accountMetadata.NodeCount = accountNodeCount
		accountMetadata.EdgeCount = accountEdgeCount
		response.AccountMetadata = append(response.AccountMetadata, accountMetadata)

		s.logger.Info("completed processing account",
			"account_id", account.Id,
			"account_sources_built", len(accountSources),
			"integration_sources_needed", len(integrationSources),
			"nodes", accountNodeCount,
			"edges", accountEdgeCount)
	}

	response.AccountsProcessed = len(accounts)

	// ========================================================================
	// PHASE 1b: Build tenant-scoped integration graphs (GitHub)
	// Unlike Phase 1 (per-cloud_account), these sources are configured once per
	// tenant and have no cloud_account_id of their own. ListInstances discovers
	// however many instances (e.g. connected GitHub orgs) the tenant has
	// configured, and BuildGraph runs once per instance, keyed by the
	// integration's own ID (used purely as a dispatch/partition key — see
	// TenantScopedSource).
	// ========================================================================
	if req.Partial {
		s.logger.Info("Phase 1b: skipped for partial build", "tenant_id", req.TenantID)
	} else {
		s.logger.Info("Phase 1b: Building tenant-scoped integration graphs")
	}

	for sourceName, source := range s.sources {
		// Tenant-scoped integrations are configured per tenant, not per cloud
		// account, so an account-scoped rebuild has nothing to say about them.
		// They are skipped here and excluded from both sweeps below.
		if req.Partial {
			break
		}
		if s.getSourceCategory(sourceName) != SourceCategoryIntegration {
			continue
		}
		if len(req.Sources) > 0 && !slices.Contains(req.Sources, sourceName) {
			continue
		}
		if !source.IsEnabled() {
			s.logger.Warn("integration source not enabled", "source", sourceName)
			continue
		}
		tenantScoped, ok := source.(TenantScopedSource)
		if !ok {
			s.logger.Warn("integration source does not implement TenantScopedSource, skipping", "source", sourceName)
			continue
		}

		instances, err := tenantScoped.ListInstances(ctx, req.TenantID)
		if err != nil {
			s.logger.Error("failed to list integration instances", "source", sourceName, "error", err)
			continue
		}

		for _, instance := range instances {
			instanceMetadata := AccountGraphMetadata{
				AccountID:      instance.ID,
				AccountName:    instance.Name,
				CloudProvider:  sourceName, // e.g. "github" — tenant-scoped integrations have no cloud_provider
				SourcesBuilt:   make([]string, 0),
				BuildSucceeded: true,
			}

			sourceReq := &SourceBuildRequest{
				TenantID:       req.TenantID,
				CloudAccountID: instance.ID,
				TimeRange:      req.TimeRange,
				Filters:        req.Filters,
			}

			s.logger.Info("building graph from integration source",
				"source", sourceName,
				"instance_id", instance.ID,
				"instance_name", instance.Name)
			startTime := time.Now()

			graph, err := source.BuildGraph(ctx, sourceReq)
			if err != nil {
				s.logger.Error("failed to build graph from integration source",
					"source", sourceName,
					"instance_id", instance.ID,
					"error", err,
					"duration", time.Since(startTime).Seconds())
				instanceMetadata.BuildSucceeded = false
				instanceMetadata.Error = fmt.Sprintf("source '%s': %v", sourceName, err)
				response.AccountMetadata = append(response.AccountMetadata, instanceMetadata)
				continue
			}

			unifiedGraph.Nodes = append(unifiedGraph.Nodes, graph.Nodes...)
			unifiedGraph.Edges = append(unifiedGraph.Edges, graph.Edges...)

			for _, node := range graph.Nodes {
				node.CloudAccountID = instance.ID
				node.TenantID = req.TenantID
			}
			for _, edge := range graph.Edges {
				edge.CloudAccountID = instance.ID
				edge.TenantID = req.TenantID
			}

			instanceMetadata.SourcesBuilt = append(instanceMetadata.SourcesBuilt, sourceName)
			instanceMetadata.NodeCount = len(graph.Nodes)
			instanceMetadata.EdgeCount = len(graph.Edges)
			response.AccountMetadata = append(response.AccountMetadata, instanceMetadata)
			response.AccountsProcessed++

			s.logger.Info("successfully built graph from integration source",
				"source", sourceName,
				"instance_id", instance.ID,
				"nodes", len(graph.Nodes),
				"edges", len(graph.Edges),
				"duration", time.Since(startTime).Seconds())

			contributions = append(contributions, sourceContribution{
				AccountID: instance.ID, AccountName: instance.Name, Source: sourceName,
				Nodes: len(graph.Nodes), Edges: len(graph.Edges),
			})
			if err := s.enforceBuildSize(ctx, req.TenantID, "phase 1b source "+sourceName,
				len(unifiedGraph.Nodes), len(unifiedGraph.Edges), contributions); err != nil {
				return nil, err
			}
		}
	}

	// ========================================================================
	// PHASE 2.0: Load the rest of the tenant as read-only context (partial builds)
	// The enrichers and cross-account rules below only ever look at the in-memory
	// node slice, so without this a partial build would silently drop every edge
	// that crosses out of the rebuilt accounts.
	// ========================================================================
	// Which other accounts' nodes are loaded is only known after the load, so this asks the tenant-wide switch.
	if req.Partial && tenant.CrossAccountAllowedOrLog(ctx, req.TenantID) {
		contextNodes, ids, err := s.loadContextNodes(req.TenantID, req.AccountIDs)
		if err != nil {
			// Fatal for a partial build: continuing would compute an edge set that
			// looks complete but is missing every cross-account relationship, and the
			// scoped sweep would then tombstone the real ones as stale.
			return nil, fmt.Errorf("failed to load context nodes for partial build: %w", err)
		}
		contextIDs = ids
		unifiedGraph.Nodes = append(unifiedGraph.Nodes, contextNodes...)
		s.logger.Info("Phase 2.0: loaded context nodes for partial build",
			"tenant_id", req.TenantID,
			"scope_account_ids", req.AccountIDs,
			"context_nodes", len(contextNodes),
			"total_nodes", len(unifiedGraph.Nodes))

		contributions = append(contributions, sourceContribution{
			Source: "context nodes from other accounts", Nodes: len(contextNodes),
		})
		if err := s.enforceBuildSize(ctx, req.TenantID, "phase 2.0 context load",
			len(unifiedGraph.Nodes), len(unifiedGraph.Edges), contributions); err != nil {
			return nil, err
		}
	}

	// ========================================================================
	// PHASE 2.1: Cross-source enrichment (AWS LoadBalancer -> K8s)
	// Runs after all infrastructure sources complete, before flow sources
	// Enables cross-account matching between different source types
	// ========================================================================
	if len(s.crossSourceEnrichers) > 0 {
		s.logger.Info("Phase 2.1: Running cross-source enrichers",
			"enricher_count", len(s.crossSourceEnrichers),
			"total_nodes", len(unifiedGraph.Nodes))

		for _, enricher := range s.crossSourceEnrichers {
			if req.Partial && tenantScopedEnricherNames[enricher.GetName()] {
				s.logger.Info("skipping tenant-scoped enricher for partial build",
					"enricher", enricher.GetName())
				continue
			}

			startTime := time.Now()
			enrichedNodes, enrichedEdges, err := enricher.EnrichCrossSources(
				ctx,
				unifiedGraph.Nodes,
				unifiedGraph.Edges,
				req.TenantID,
			)
			if err != nil {
				s.logger.Warn("cross-source enricher failed",
					"enricher", enricher.GetName(),
					"error", err)
				continue
			}

			newNodeCount := len(enrichedNodes) - len(unifiedGraph.Nodes)
			newEdgeCount := len(enrichedEdges) - len(unifiedGraph.Edges)
			unifiedGraph.Nodes = enrichedNodes
			unifiedGraph.Edges = enrichedEdges
			ranEnrichers = append(ranEnrichers, enricher.GetName())

			s.logger.Info("cross-source enricher completed",
				"enricher", enricher.GetName(),
				"new_edges", newEdgeCount,
				"duration", time.Since(startTime).Seconds())

			if newNodeCount > 0 || newEdgeCount > 0 {
				contributions = append(contributions, sourceContribution{
					Source: "enricher " + enricher.GetName(), Nodes: newNodeCount, Edges: newEdgeCount,
				})
			}
			// Phase 2.5 is not checked directly: buildFlowRelationships hands the whole
			// node set back inside its result, so a length taken right after it counts
			// most nodes twice. The next check is after the final dedup, before save.
			if err := s.enforceBuildSize(ctx, req.TenantID, "phase 2.1 enricher "+enricher.GetName(),
				len(unifiedGraph.Nodes), len(unifiedGraph.Edges), contributions); err != nil {
				return nil, err
			}
		}
	}
	nodesBeforeFlow, edgesBeforeFlow := len(unifiedGraph.Nodes), len(unifiedGraph.Edges)

	// ========================================================================
	// PHASE 2.5: Build flow relationships from flow sources
	// Flow sources read the existing graph and enrich it with flow edges
	// ========================================================================
	if len(req.FlowSources) > 0 && len(s.flowSources) > 0 {
		s.logger.Info("Phase 2.5: Building flow relationships from flow sources",
			"requested_flow_sources", len(req.FlowSources),
			"registered_flow_sources", len(s.flowSources))

		flowEdges, flowNodes, flowErrors := s.buildFlowRelationships(ctx, req, unifiedGraph.Nodes)

		// Capture which flow sources ran to completion without error. Done right
		// after buildFlowRelationships so the set mirrors exactly what flowErrors
		// observed this cycle; a later error path must not flip success → failure.
		for _, fs := range req.FlowSources {
			if _, errored := flowErrors[fs]; !errored {
				successfulFlowSources = append(successfulFlowSources, fs)
			}
		}

		if len(flowEdges) > 0 {
			// Add flow edges to unified graph
			unifiedGraph.Edges = append(unifiedGraph.Edges, flowEdges...)

			s.logger.Info("added flow relationships to unified graph",
				"flow_edges", len(flowEdges),
				"total_edges", len(unifiedGraph.Edges))
		}

		if len(flowNodes) > 0 {
			// Add flow edges to unified graph
			unifiedGraph.Nodes = append(unifiedGraph.Nodes, flowNodes...)

			s.logger.Info("added flow Nodes to unified graph",
				"flow_edges", len(flowNodes),
				"total_edges", len(unifiedGraph.Nodes))
		}

		// Log any flow source errors
		if len(flowErrors) > 0 {
			s.logger.Warn("encountered errors in flow sources",
				"error_count", len(flowErrors))
			for flowSourceName, err := range flowErrors {
				s.logger.Error("flow source error",
					"flow_source", flowSourceName,
					"error", err)
			}
		}
	}

	// Deduplicate nodes and edges across all sources and accounts
	// Use priority-aware deduplication for edges to handle overlaps from multiple flow sources
	// (e.g., eBPF, Traces, Datadog APM all creating CALLS edges between same nodes)
	//
	// Use DeduplicateNodesWithIDMapping to get a mapping of old node IDs to surviving node IDs.
	// This is necessary because flow sources (like eBPF) may create new nodes that have the same
	// UniqueKey as existing nodes. When deduplicated, the original node's ID is kept, but edges
	// created by flow sources still reference the new node's ID which no longer exists.
	var nodeIDMapping map[string]string
	unifiedGraph.Nodes, nodeIDMapping = DeduplicateNodesWithIDMapping(unifiedGraph.Nodes)

	// Update edge node references to use surviving node IDs after deduplication.
	// Repointing an endpoint invalidates the edge's derived ID, so regenerate it
	// here too — SaveEdges derives the persisted PK itself, but the in-memory ID
	// is what DeduplicateEdges keys on downstream, and a stale one merges the
	// wrong edges.
	for _, edge := range unifiedGraph.Edges {
		repointed := false
		if newID, exists := nodeIDMapping[edge.SourceNodeID]; exists {
			edge.SourceNodeID = newID
			repointed = true
		}
		if newID, exists := nodeIDMapping[edge.DestinationNodeID]; exists {
			edge.DestinationNodeID = newID
			repointed = true
		}
		if repointed {
			edge.ID = EdgeIDFor(edge.SourceNodeID, edge.DestinationNodeID, edge.RelationshipType, edge.CloudAccountID, edge.TenantID)
		}
	}

	unifiedGraph.Edges = DeduplicateEdgesWithPriority(unifiedGraph.Edges)

	// Merge default relationships (from file) with API-provided relationships
	defaultRelationships := s.GetDefaultRelationships()
	mergedRelationships := MergeRelationships(defaultRelationships, req.CrossAccountRelationships)

	// Build cross-account relationships using merged relationships
	if len(mergedRelationships) > 0 {
		s.logger.Info("building cross-account relationships",
			"tenant_id", req.TenantID,
			"default_rules_count", len(defaultRelationships),
			"api_rules_count", len(req.CrossAccountRelationships),
			"merged_rules_count", len(mergedRelationships))

		crossAccountEdges, err := s.BuildCrossAccountRelationships(unifiedGraph, mergedRelationships)
		if err != nil {
			s.logger.Error("failed to build cross-account relationships", "error", err)
			response.Success = false
			if response.Error == "" {
				response.Error = fmt.Sprintf("failed to build cross-account relationships: %v", err)
			} else {
				response.Error += fmt.Sprintf("; failed to build cross-account relationships: %v", err)
			}
		} else if len(crossAccountEdges) > 0 {
			// Add cross-account edges to unified graph
			unifiedGraph.Edges = append(unifiedGraph.Edges, crossAccountEdges...)

			// Deduplicate edges again after adding cross-account relationships
			unifiedGraph.Edges = DeduplicateEdges(unifiedGraph.Edges)

			s.logger.Info("added cross-account relationships to unified graph",
				"cross_account_edges", len(crossAccountEdges),
				"total_edges", len(unifiedGraph.Edges))
		}
	}

	// Phase 3.5: Collapse ExternalService → CloudResource bridges into direct edges.
	// Runs on the fully merged, deduped graph so it absorbs every flow source and
	// any future cross-account rule that emits ROUTES_THROUGH/RESOLVES_TO from ES.
	// Rewriting a CALLS edge can collide with a directly-observed CALLS edge from
	// another source; the priority-aware dedup pass that follows resolves the winner.
	unifiedGraph.Nodes, unifiedGraph.Edges, _ = CollapseEnrichedExternalServices(
		unifiedGraph.Nodes, unifiedGraph.Edges, s.logger,
	)

	// Phase 3.6: Resolve GCP managed-service ExternalService leaves the DNS
	// enricher can't match ("GCP Datastore", "Redis", …) by repointing each CALLS
	// edge to the collected node of that service type in the *caller's* GCP
	// account. Runs after collapse so it only handles the leaves that survived it.
	unifiedGraph.Nodes, unifiedGraph.Edges, _ = ResolveGCPManagedServiceCalls(
		unifiedGraph.Nodes, unifiedGraph.Edges, s.logger,
	)
	// Phase 3.7: Drop AWS regional control-plane ExternalService leaves (e.g.
	// elasticache.sa-east-1.amazonaws.com) whose only caller is Nudgebee's own
	// cloud-collector-server. Runs after 3.5/3.6 so it only sees the ES nodes
	// that survived real-resource matching (#40703).
	unifiedGraph.Nodes, unifiedGraph.Edges, _ = DropCollectorOnlyAWSEndpoints(
		unifiedGraph.Nodes, unifiedGraph.Edges, s.logger,
	)
	// Phase 3.8: Drop CALLS edges that point back along a routing edge. Last of
	// the rewriting passes on purpose — both 3.5 and 3.6 repoint CALLS edges, so
	// running earlier would miss the ones they create. Once a load balancer's own
	// addresses resolve onto the balancer, the backend's reply traffic becomes
	// `backend --CALLS--> balancer` opposite the balancer's own ROUTES_TO, and a
	// graph that says two things need each other cannot answer which way a
	// failure travels.
	unifiedGraph.Nodes, unifiedGraph.Edges, _ = DropResponseTrafficCalls(
		unifiedGraph.Nodes, unifiedGraph.Edges, s.logger,
	)
	unifiedGraph.Edges = DeduplicateEdgesWithPriority(unifiedGraph.Edges)

	// Last fuse check, before the two largest allocations of the build: the
	// KnowledgeGraph copy below and the save. Counts are exact again here — the
	// Phase 2.5 double-count is gone after dedup — and this is the only check that
	// sees what flow sources and the cross-account rules added, which is where an
	// edge fan-out from a bad rule would show up.
	if addedNodes, addedEdges := len(unifiedGraph.Nodes)-nodesBeforeFlow, len(unifiedGraph.Edges)-edgesBeforeFlow; addedNodes > 0 || addedEdges > 0 {
		contributions = append(contributions, sourceContribution{
			Source: "flow sources and cross-account rules", Nodes: max(addedNodes, 0), Edges: max(addedEdges, 0),
		})
	}
	if err := s.enforceBuildSize(ctx, req.TenantID, "before save",
		len(unifiedGraph.Nodes), len(unifiedGraph.Edges), contributions); err != nil {
		return nil, err
	}

	// Calculate metadata for unified graph
	unifiedGraph.Metadata = s.calculateMetadata(unifiedGraph)

	response.KnowledgeGraph = ConvertGraphToKnowledgeGraph(unifiedGraph)

	s.logger.Info("successfully built unified knowledge graph",
		"tenant_id", req.TenantID,
		"accounts_processed", response.AccountsProcessed,
		"total_nodes", len(unifiedGraph.Nodes),
		"total_edges", len(unifiedGraph.Edges))

	// TEST ONLY: Dump unified graph to JSON file for inspection
	// if graphJSON, err := json.MarshalIndent(unifiedGraph, "", "  "); err == nil {
	// 	_ = os.WriteFile("nudgebee_graph.json", graphJSON, 0644)
	// }

	// Split out the nodes this build is allowed to persist. For a tenant-wide build
	// contextIDs is empty and ownNodes is the whole slice; for a partial build the
	// other accounts' context rows are withheld from SaveNodes (but still handed to
	// SaveEdges as the endpoint universe — see saveGraphToDB).
	crossPairs := map[[2]string]bool{}
	unifiedGraph.Edges = dropCrossAccountEdges(unifiedGraph.Edges, unifiedGraph.Nodes, func(from, to string) bool {
		pair := [2]string{from, to}
		allowed, ok := crossPairs[pair]
		if !ok {
			allowed = tenant.MayCrossOrLog(ctx, req.TenantID, from, to)
			crossPairs[pair] = allowed
		}
		return allowed
	})
	ownNodes := splitOwnNodes(unifiedGraph.Nodes, contextIDs)
	unifiedGraph.Edges = dropContextOnlyEdges(unifiedGraph.Edges, contextIDs)

	// Save to database if requested
	if req.SaveToDB {
		nodesSaved, edgesSaved, err := s.saveGraphToDB(unifiedGraph, ownNodes, currentSyncVersion, s.logger)
		if err != nil {
			s.logger.Error("failed to save unified graph to database", "error", err)
			response.Success = false
			if response.Error == "" {
				response.Error = fmt.Sprintf("failed to save graph to database: %v", err)
			} else {
				response.Error += fmt.Sprintf("; failed to save graph to database: %v", err)
			}
		} else {
			response.SavedToDB = true
			response.NodesSaved = nodesSaved
			response.EdgesSaved = edgesSaved
			s.logger.Info("successfully saved unified graph to database",
				"nodes_saved", nodesSaved,
				"edges_saved", edgesSaved)

			// Mark all nodes and edges belonging to inactive accounts as inactive
			s.logRetiredInactiveAccounts(req.TenantID)

			// Mark inactive nodes and update sync version if applicable
			if shouldIncrement && filter != nil {
				// Mark nodes that weren't updated in this sync as inactive
				inactiveCount, err := s.markInactiveNodes(ctx, req.TenantID, req.AccountIDs, currentSyncVersion, req.Sources, successfulFlowSources, !req.Partial)
				if err != nil {
					s.logger.Error("failed to mark inactive nodes", "error", err)
					// Don't fail the entire operation, just log the error
				} else {
					s.logger.Info("marked inactive nodes",
						"inactive_count", inactiveCount,
						"sync_version", currentSyncVersion)
				}

				// Mark infra edges that weren't re-stamped this sync as inactive.
				// Behavioural edges (CALLS, PUBLISHES_TO, …) are excluded — they go
				// through the time-based MarkStaleEdgesInactive sweep instead.
				//
				// A partial build sweeps only edges that (a) were stamped by a
				// producer that actually ran and (b) belong to, or touch a node in,
				// one of the rebuilt accounts. Anything else is left for the hourly
				// tenant-wide build to reconcile.
				var inactiveEdgeCount int64
				if req.Partial {
					ranSources := collectRanEdgeSources(response, ranEnrichers)
					inactiveEdgeCount, err = s.markInactiveInfraEdgesScoped(req.TenantID, currentSyncVersion, req.AccountIDs, ranSources)
				} else {
					inactiveEdgeCount, err = s.markInactiveInfraEdges(req.TenantID, currentSyncVersion)
				}
				if err != nil {
					s.logger.Error("failed to mark inactive infra edges", "error", err)
				} else {
					s.logger.Info("marked inactive infra edges",
						"inactive_count", inactiveEdgeCount,
						"partial", req.Partial,
						"sync_version", currentSyncVersion)
				}

				// Update the filter's sync version
				err = filterRepo.UpdateSyncVersion(ctx, filterID, currentSyncVersion)
				if err != nil {
					s.logger.Error("failed to update sync version in filter", "error", err)
					// Don't fail the entire operation, just log the error
				} else {
					s.logger.Info("updated sync version in filter",
						"filter_id", filterID,
						"new_sync_version", currentSyncVersion)
				}
			} else {
				if err = filterRepo.UpdateSyncTimeOnly(ctx, filterID, currentSyncVersion); err != nil {
					s.logger.Error("failed to update sync time in filter", "error", err)
					// Don't fail the entire operation, just log the error
				}
			}
		}
	}

	// The graph for this tenant is now rebuilt — refresh the filter-options cache so
	// the dropdown's unfiltered load stays fast. Best-effort; never fails the build.
	s.refreshFilterOptionsCache(req.TenantID)

	// Surface a failed build to the caller. Returning nil here let a graph that
	// never reached the database be counted and logged as a success by both
	// callers, which is why #38046 ran for 23 days without anyone noticing.
	// Only the save and cross-account steps set Success=false; per-source and
	// per-flow-source errors are only logged and stay non-fatal.
	if !response.Success {
		return response, fmt.Errorf("knowledge graph build failed: %s", response.Error)
	}

	return response, nil
}

// groupAccountsByIntegration groups accounts by their unique integration credentials
// Returns a map of integration_key -> []accountIDs
func (s *Service) groupAccountsByIntegration(
	ctx context.Context,
	sourceName string,
	accountIDs []string,
	tenantID string,
) map[string][]string {

	integrationGroups := make(map[string][]string)

	// For now, we'll use a simple approach based on the source name
	// In the future, this could fetch actual credentials and group by them
	// For unknown integration types, build separately for each account
	for _, accountID := range accountIDs {
		integrationKey := fmt.Sprintf("%s_%s", sourceName, accountID)
		integrationGroups[integrationKey] = []string{accountID}
	}

	return integrationGroups
}

// buildFlowRelationships builds flow relationships from all enabled flow sources
// Returns: (edges, errors)
func (s *Service) buildFlowRelationships(
	ctx *security.RequestContext,
	req *BuildRequest,
	existingNodes []*DbNode,
) ([]*DbEdge, []*DbNode, map[string]error) {
	allEdges := make([]*DbEdge, 0)
	allNodes := make([]*DbNode, 0)
	errors := make(map[string]error)

	// Determine which flow sources to use. If caller didn't pick, fall back to
	// all enabled sources (same helper BuildGraphs uses, so the two entry points
	// stay consistent). Then apply always-on injection so callers that bypass
	// BuildGraphs (direct buildFlowRelationships invocations) still get the
	// always-on guarantee.
	requestedFlowSources := req.FlowSources
	if len(requestedFlowSources) == 0 {
		requestedFlowSources = s.defaultEnabledFlowSources()
	}
	requestedFlowSources = applyAlwaysOnFlowSources(requestedFlowSources)
	requestedFlowSources = applySwitchedFlowSources(requestedFlowSources, req.SwitchedOnFlowSources, false)

	if len(requestedFlowSources) == 0 {
		s.logger.Info("no flow sources to process")
		return allEdges, allNodes, errors
	}

	s.logger.Info("processing flow sources",
		"flow_sources_count", len(requestedFlowSources),
		"existing_nodes_count", len(existingNodes))

	// Set default time range if not provided (last 24 hours)
	timeRange := req.TimeRange
	if timeRange == nil {
		now := time.Now()
		timeRange = &TimeRange{
			StartTime: now.Add(-24 * time.Hour),
			EndTime:   now,
		}
		s.logger.Info("using default 24-hour time range for flow relationships",
			"start_time", timeRange.StartTime,
			"end_time", timeRange.EndTime)
	}

	// Which sources will run, decided with the loop's own predicate before it
	// starts, so sources sharing a per-build budget can split it up front.
	var participating []string
	for _, name := range requestedFlowSources {
		if fs, ok := s.flowSources[name]; ok && fs.IsEnabled() {
			participating = append(participating, name)
		}
	}
	buildState := NewFlowBuildState(participating)

	// Process each requested flow source
	for _, flowSourceName := range requestedFlowSources {
		flowSource, exists := s.flowSources[flowSourceName]
		if !exists {
			s.logger.Warn("flow source not found", "flow_source", flowSourceName)
			errors[flowSourceName] = fmt.Errorf("flow source '%s' not registered", flowSourceName)
			continue
		}

		if !flowSource.IsEnabled() {
			s.logger.Warn("flow source not enabled", "flow_source", flowSourceName)
			continue
		}

		s.logger.Info("building flow relationships from flow source",
			"flow_source", flowSourceName,
			"category", flowSource.GetSourceCategory())

		startTime := time.Now()

		// Build flow source request
		flowReq := &FlowSourceBuildRequest{
			TenantID:        req.TenantID,
			CloudAccountID:  "", // Flow sources work across all accounts
			TimeRange:       timeRange,
			Filters:         req.Filters,
			ExistingNodes:   existingNodes,
			CloudAccountIDs: req.AccountIDs,
			Build:           buildState,
		}

		// Build flow relationships
		edges, newNodes, err := flowSource.BuildFlowRelationships(ctx, flowReq)
		if err != nil {
			s.logger.Error("failed to build flow relationships",
				"flow_source", flowSourceName,
				"error", err,
				"duration", time.Since(startTime).Seconds())
			errors[flowSourceName] = err
			continue
		}

		s.logger.Info("successfully built flow relationships",
			"flow_source", flowSourceName,
			"edges_created", len(edges),
			"duration", time.Since(startTime).Seconds())

		// Add edges to the collection
		allEdges = append(allEdges, edges...)
		allNodes = append(allNodes, newNodes...)
	}

	s.logger.Info("completed building flow relationships from all sources",
		"total_edges", len(allEdges),
		"total_nodes", len(allNodes),
		"flow_sources_processed", len(requestedFlowSources),
		"errors", len(errors))

	// ========================================================================
	// POST-PROCESSING: Enrich external services with cloud resources
	// This runs AFTER all flow sources complete, allowing cross-source matching
	// ========================================================================
	if s.externalServiceEnricher != nil {
		// Extract all external service nodes from all flow sources. A declared
		// ExternalService is what the user said it is, not an observed stub to
		// be matched to (and folded into) a cloud resource.
		externalServices := make([]*DbNode, 0)
		for _, node := range allNodes {
			if node.NodeType == NodeTypeExternalService && node.Source != ManualNodeSource {
				externalServices = append(externalServices, node)
			}
		}

		if len(externalServices) > 0 {
			s.logger.Info("enriching external services with cloud resources (centralized)",
				"external_services_count", len(externalServices),
				"total_nodes", len(allNodes),
				"total_edges", len(allEdges))

			// Combine existing nodes with new flow nodes for matching
			combinedNodes := append(existingNodes, allNodes...)

			enrichedNodes, enrichedEdges, err := s.externalServiceEnricher.EnrichExternalServices(
				ctx,
				externalServices,
				combinedNodes,
				allEdges,
				req.TenantID,
			)
			if err != nil {
				s.logger.Warn("failed to enrich external services with cloud resources",
					"error", err)
				// Continue with original nodes/edges if enrichment fails
			} else {
				// Replace with enriched nodes and edges
				allNodes = enrichedNodes
				allEdges = enrichedEdges

				s.logger.Info("completed centralized external service enrichment",
					"enriched_nodes_count", len(allNodes),
					"enriched_edges_count", len(allEdges))
			}
		} else {
			s.logger.Debug("no external services to enrich")
		}
	} else {
		s.logger.Debug("no external service enricher registered, skipping enrichment")
	}

	s.logger.Info("completed building flow relationships",
		"total_edges", len(allEdges),
		"total_nodes", len(allNodes),
		"flow_sources_processed", len(requestedFlowSources),
		"errors", len(errors))

	return allEdges, allNodes, errors
}

func (s *Service) SaveEdges(edges []*DbEdge, nodes []*DbNode, syncVersion int64) error {
	if len(edges) == 0 {
		return nil
	}
	if s.dbManager == nil {
		return errors.New("knowledge graph: db manager is not configured")
	}

	// Build node ID mapping from nodes
	nodeIDMap := make(map[string]string)
	for _, node := range nodes {
		nodeIDMap[node.ID] = node.ID
	}

	// Filter edges to only include those with valid node mappings and deduplicate
	edgeMap := make(map[string]*DbEdge)
	for _, edge := range edges {
		sourceID, sourceExists := nodeIDMap[edge.SourceNodeID]
		destID, destExists := nodeIDMap[edge.DestinationNodeID]

		if !sourceExists {
			slog.Warn("Source node not found for edge",
				"source", edge.SourceNodeID,
				"edge_source", edge.Source,
				"edge_relationship", edge.RelationshipType,
				"total_nodes_in_map", len(nodeIDMap))
			continue
		}
		if !destExists {
			slog.Warn("Destination node not found for edge",
				"destination", edge.DestinationNodeID,
				"edge_source", edge.Source,
				"edge_relationship", edge.RelationshipType,
				"total_nodes_in_map", len(nodeIDMap))
			continue
		}

		// Store resolved IDs temporarily
		edge.SourceNodeID = sourceID
		edge.DestinationNodeID = destID

		// Create composite key for deduplication. RelationshipType must be part
		// of the key — the canonical edge dedup constraint is
		// (source, destination, relationship_type, account, tenant). Two edges
		// between the same nodes with different relationship types are distinct;
		// omitting the type here merged them and silently dropped one before the
		// upsert. (account is already encoded in the source/dest node UUIDs.)
		//
		// This key must stay a SUBSET of edgeConflictCols. Being a subset is what
		// guarantees no two surviving rows share an ON CONFLICT arbiter row —
		// otherwise Postgres raises "ON CONFLICT DO UPDATE command cannot affect
		// row a second time" (21000). Since EdgeIDFor hashes a superset of this
		// key, it also guarantees distinct survivors get distinct primary keys.
		// Omitting cloud_account_id is therefore safe and deliberate: adding it
		// would stop collapsing two accounts' variants of one edge and double
		// those rows.
		compositeKey := edge.SourceNodeID + ":" + edge.DestinationNodeID + ":" + string(edge.RelationshipType) + ":" + edge.TenantID

		if existing, exists := edgeMap[compositeKey]; exists {
			// Merge properties if the edge already exists
			for k, v := range edge.Properties {
				existing.Properties[k] = v
			}
			existing.UpdatedAt = time.Now()
		} else {
			edgeMap[compositeKey] = edge
		}
	}

	// Convert map back to slice
	validEdges := make([]*DbEdge, 0, len(edgeMap))
	for _, edge := range edgeMap {
		validEdges = append(validEdges, edge)
	}

	if len(validEdges) == 0 {
		slog.Info("No valid edges to save after node resolution")
		return nil
	}

	// Prepare data for bulk insert
	cols := edgeUpsertCols
	values := make([][]any, len(validEdges))

	now := time.Now().UTC()
	for i, edge := range validEdges {
		// Derive the primary key from the full natural key, unconditionally —
		// never trust the ID a caller arrived with. `onConflict` below arbitrates
		// on all five identity columns while the id most callers set hashes only
		// three of them, so a caller-supplied id can collide on
		// knowledge_graph_edge_pkey without ever reaching the DO UPDATE arm. That
		// aborts the one transaction covering every edge and freezes the tenant's
		// graph permanently (#38046). Deriving it here puts the invariant at the
		// write boundary, where no source, enricher or rewrite pass can break it.
		//
		// Safe to place here: endpoints are final (resolved at the top of this
		// loop's parent), dedup has already picked a survivor, and the row values
		// below have not been assembled yet.
		edge.ID = EdgeIDFor(edge.SourceNodeID, edge.DestinationNodeID, edge.RelationshipType, edge.CloudAccountID, edge.TenantID)

		// Set timestamps if not present; normalize any upstream-supplied
		// CreatedAt to UTC so a local-time value from a source doesn't get
		// stored as local wall-clock in the no-tz timestamp column.
		if edge.CreatedAt.IsZero() {
			edge.CreatedAt = now
		} else {
			edge.CreatedAt = edge.CreatedAt.UTC()
		}
		edge.UpdatedAt = now

		// Convert properties to JSON (skip encoding for empty maps)
		propertiesJSON, err := marshalMapOrEmpty(edge.Properties)
		if err != nil {
			return fmt.Errorf("failed to marshal edge properties: %w", err)
		}

		// Marshal contributing_sources (jsonb). Empty array when nil so dedup-time
		// merges always see an array shape rather than NULL.
		contribJSON, err := marshalContributingSources(edge.ContributingSources, edge.Source)
		if err != nil {
			return fmt.Errorf("failed to marshal edge contributing_sources: %w", err)
		}

		// Set level to "Tenant" for all edges
		if edge.Level == "" {
			edge.Level = "Tenant"
		}

		values[i] = []any{
			edge.ID,
			edge.CreatedAt,
			edge.UpdatedAt,
			edge.SourceNodeID,      // Now contains actual database ID
			edge.DestinationNodeID, // Now contains actual database ID
			string(edge.RelationshipType),
			propertiesJSON,
			edge.CloudAccountID,
			edge.TenantID,
			edge.Level,
			true, // re-touched edges flip back to active; the per-sync sweep (infra) and the time-based sweep (behavioral) mark unseen ones false.
			syncVersion,
			edge.Source,
			contribJSON,
		}
	}

	// Sort values by (source_node_id, destination_node_id, relationship_type) — the conflict key columns
	// at indices 3, 4, 5 — to ensure consistent lock acquisition order across concurrent transactions.
	// cols: {"id", "created_at", "updated_at", "source_node_id", "destination_node_id", "relationship_type", ...}
	sort.Slice(values, func(i, j int) bool {
		si, sj := values[i][3].(string), values[j][3].(string)
		if si != sj {
			return si < sj
		}
		di, dj := values[i][4].(string), values[j][4].(string)
		if di != dj {
			return di < dj
		}
		return values[i][5].(string) < values[j][5].(string)
	})

	// Use database manager's bulk insert with conflict resolution
	onConflict := edgeConflictCols
	onConflictUpdate := []string{"updated_at", "properties", "is_active", "last_sync_version", "source", "contributing_sources"}

	// `contributing_sources` must UNION the existing column with the incoming
	// row, not overwrite. Without the override, `col = excluded.col` replaces
	// `[{k8s},{traces}]` with `[{manual}]` on every dedup rewrite — silently
	// erasing the corroboration history that downstream code (correlation
	// weighting, UI diff view) relies on.
	//
	// Merge rule (per-source dedupe, keep the latest last_seen_at): unnest
	// both arrays, group by `source`, take MAX(last_seen_at), reassemble.
	// Fallback to `excluded.contributing_sources` for the rare case the merge
	// produces an empty array (e.g., both sides empty or all entries missing
	// a `source` key) so we never write NULL.
	conflictUpdateExpr := map[string]string{
		"contributing_sources": `COALESCE((
			SELECT jsonb_agg(jsonb_build_object('source', source_name, 'last_seen_at', max_seen))
			FROM (
				SELECT
					elem->>'source' AS source_name,
					MAX(elem->>'last_seen_at') AS max_seen
				FROM jsonb_array_elements(
					COALESCE(knowledge_graph_edge.contributing_sources, '[]'::jsonb)
					|| COALESCE(excluded.contributing_sources, '[]'::jsonb)
				) elem
				WHERE elem->>'source' IS NOT NULL
				GROUP BY elem->>'source'
			) merged
		), excluded.contributing_sources)`,
	}

	// Insert in batches to avoid PostgreSQL parameter limit (65535)
	tx, err := s.dbManager.BeginTx()
	if err != nil {
		return fmt.Errorf("failed to begin transaction for edge save: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	totalBatches := (len(values) + EdgeBatchSize - 1) / EdgeBatchSize
	for i := 0; i < len(values); i += EdgeBatchSize {
		end := i + EdgeBatchSize
		if end > len(values) {
			end = len(values)
		}

		batch := values[i:end]
		_, err := s.dbManager.InsertWithUpsertExpressions(tx, "knowledge_graph_edge", onConflict, onConflictUpdate, conflictUpdateExpr, nil, cols, batch...)
		if err != nil {
			return fmt.Errorf("failed to upsert edges (batch %d-%d): %w", i, end, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit edge transaction: %w", err)
	}

	slog.Info("Successfully saved edges to knowledge graph", "count", len(validEdges), "batches", totalBatches)
	return nil
}

func (s *Service) SaveNodes(nodes []*DbNode, syncVersion int64) error {
	if len(nodes) == 0 {
		return nil
	}
	if s.dbManager == nil {
		return errors.New("knowledge graph: db manager is not configured")
	}

	// Deduplicate nodes by unique key to avoid constraint violations
	nodeMap := make(map[string]*DbNode)
	for _, node := range nodes {
		// Use a composite key to ensure uniqueness
		compositeKey := fmt.Sprintf("%s:%s:%s", node.UniqueKey, node.CloudAccountID, node.TenantID)
		if existing, exists := nodeMap[compositeKey]; exists {
			// Merge properties if the node already exists
			for k, v := range node.Properties {
				existing.Properties[k] = v
			}
			existing.UpdatedAt = time.Now()
		} else {
			nodeMap[compositeKey] = node
		}
	}

	// Convert map back to slice
	deduplicatedNodes := make([]*DbNode, 0, len(nodeMap))
	for _, node := range nodeMap {
		deduplicatedNodes = append(deduplicatedNodes, node)
	}

	now := time.Now().UTC()
	for _, node := range deduplicatedNodes {
		// Generate ID if not present. Must go through NodeIDFor: this used to
		// hash its own "key:account:tenant" variant, which no NodeIDFor caller
		// could ever reproduce, so an id-less node got an id that looked
		// deterministic but matched nothing.
		if node.ID == "" {
			node.ID = NodeIDFor(node.UniqueKey, node.TenantID, node.CloudAccountID)
		}

		// Set timestamps if not present; normalize any upstream-supplied
		// CreatedAt to UTC so a local-time value from a source doesn't get
		// stored as local wall-clock in the no-tz timestamp column.
		if node.CreatedAt.IsZero() {
			node.CreatedAt = now
		} else {
			node.CreatedAt = node.CreatedAt.UTC()
		}
		node.UpdatedAt = now

		// NewNode already did this; flow sources build some nodes without it,
		// and every node is saved here.
		normalizeNodeAttributes(node)
	}

	// User-set node roles (kg_node_roles) are layered on here because this is
	// the one write every path goes through: account builds, resource patches
	// and manual-node writes. A node arrives with whatever its source built, so
	// without this a rebuild would drop the role a user set. Read before the
	// transaction: under read committed, reading inside it would not keep a role
	// set meanwhile from being overwritten, and would only hold the connection
	// open through the encoding below.
	if err := ApplyStoredUserRoles(s.dbManager.Db, deduplicatedNodes); err != nil {
		return fmt.Errorf("failed to apply node roles: %w", err)
	}

	// Prepare data for bulk insert
	cols := nodeUpsertCols
	values := make([][]any, len(deduplicatedNodes))

	for i, node := range deduplicatedNodes {
		// Convert properties, labels, query_attributes to JSON
		// (skip encoding for nil/empty maps to reduce allocations)
		propertiesJSON, err := marshalMapOrEmpty(node.Properties)
		if err != nil {
			return fmt.Errorf("failed to marshal node properties: %w", err)
		}

		labelsJSON, err := marshalStringMapOrEmpty(node.Labels)
		if err != nil {
			return fmt.Errorf("failed to marshal node labels: %w", err)
		}

		queryAttributesJSON, err := marshalMapOrEmpty(node.QueryAttributes)
		if err != nil {
			return fmt.Errorf("failed to marshal node query_attributes: %w", err)
		}

		ontologyAttributesJSON, err := marshalMapOrEmpty(node.OntologyAttributes)
		if err != nil {
			return fmt.Errorf("failed to marshal node ontology_attributes: %w", err)
		}

		// Set level to "Tenant" for all nodes
		if node.Level == "" {
			node.Level = "Tenant"
		}

		values[i] = []any{
			node.ID,
			node.CreatedAt,
			node.UpdatedAt,
			propertiesJSON,
			labelsJSON,
			queryAttributesJSON,
			ontologyAttributesJSON,
			node.CloudAccountID,
			node.TenantID,
			node.UniqueKey,
			node.NodeType,
			node.SpecificType,
			node.Level,
			syncVersion,
			true,
			node.Source,
		}
	}

	// Sort values by node ID to ensure consistent lock acquisition order across concurrent
	// transactions — prevents PostgreSQL deadlocks when multiple workers process the same tenant.
	sort.Slice(values, func(i, j int) bool {
		return values[i][0].(string) < values[j][0].(string)
	})

	// Use database manager's bulk insert with conflict resolution
	onConflict := []string{"id"}
	onConflictUpdate := []string{"updated_at", "properties", "labels", "query_attributes", "ontology_attributes", "specific_type", "last_sync_version", "is_active", "source"}

	// Insert in batches to avoid PostgreSQL parameter limit (65535)
	tx, err := s.dbManager.BeginTx()
	if err != nil {
		return fmt.Errorf("failed to begin transaction for node save: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	totalBatches := (len(values) + NodeBatchSize - 1) / NodeBatchSize
	for i := 0; i < len(values); i += NodeBatchSize {
		end := i + NodeBatchSize
		if end > len(values) {
			end = len(values)
		}

		batch := values[i:end]
		// Pass the transaction object to Insert
		_, err := s.dbManager.Insert(tx, "knowledge_graph_node", onConflict, onConflictUpdate, nil, cols, batch...)
		if err != nil {
			return fmt.Errorf("failed to upsert nodes (batch %d-%d): %w", i, end, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit node transaction: %w", err)
	}

	slog.Info("Successfully saved nodes to knowledge graph", "count", len(deduplicatedNodes), "batches", totalBatches)
	return nil
}

// saveGraphToDB persists a built graph.
//
// ownNodes is the subset of graph.Nodes this build has authority to write. For a
// tenant-wide build it is graph.Nodes itself; for a partial build it excludes the
// context nodes loaded from other accounts. The distinction matters twice over:
// SaveNodes must not rewrite another account's rows, while SaveEdges must still
// SEE those rows, because it drops any edge whose endpoints are not in the slice
// it is given — passing only ownNodes there would silently discard every
// cross-account edge this build just computed.
func (s *Service) saveGraphToDB(graph *Graph, ownNodes []*DbNode, syncVersion int64, logger *slog.Logger) (int, int, error) {
	logger.Info("Saving knowledge graph to database",
		"nodes_count", len(ownNodes),
		"context_nodes_count", len(graph.Nodes)-len(ownNodes),
		"edges_count", len(graph.Edges),
		"tenant_id", graph.TenantID,
		"cloud_account_id", graph.CloudAccountID,
		"sync_version", syncVersion)

	// Save nodes first (now using DbNode directly)
	if err := s.SaveNodes(ownNodes, syncVersion); err != nil {
		logger.Error("Failed to save nodes to database", "error", err)
		return 0, 0, err
	}

	// Save edges (now using DbEdge directly). graph.Nodes — own + context — is the
	// endpoint universe SaveEdges validates against.
	if err := s.SaveEdges(graph.Edges, graph.Nodes, syncVersion); err != nil {
		logger.Error("Failed to save edges to database", "error", err)
		return len(ownNodes), 0, err
	}

	logger.Info("Successfully saved knowledge graph to database",
		"nodes_saved", len(ownNodes),
		"edges_saved", len(graph.Edges))

	return len(ownNodes), len(graph.Edges), nil
}

// markInactiveNodes flips nodes to is_active = false when they weren't re-stamped
// with the current sync version. The predicate has two branches:
//
//  1. Targeted sync (sources != nil): scope the sweep to those sources only.
//  2. All-sources sync with registered flow sources: admit flow-sourced rows of
//     infra-authoritative types (CronJob, Job, Pod, K8sService, Ingress, Namespace,
//     Node, Workload) IFF the flow source that stamped them ran successfully this
//     cycle. Non-infra flow-sourced rows (Service, ExternalService, etc.) are still
//     protected. Rows from a flow source that errored this cycle are protected to
//     avoid mass-tombstoning on transient failure.
//
// sweepTenantScoped controls whether the account filter also admits rows stamped
// by tenant-scoped producers (identity/ownership/github/gitlab/pagerduty). A
// tenant-wide build passes true: those producers ran, so their stale rows must be
// swept even though their cloud_account_id is never a member of accountIDs
// (#35519). A partial build passes false: it never ran them, so admitting their
// rows would tombstone the entire integration and ownership layer.
func (s *Service) markInactiveNodes(
	ctx *security.RequestContext,
	tenantID string,
	accountIDs []string,
	syncVersion int64,
	sources []string,
	successfulFlowSources []string,
	sweepTenantScoped bool,
) (int64, error) {
	// Declared nodes (source = ManualNodeSource) are never swept here: a
	// declaration, not a build's view of inventory, keeps them alive, and the
	// manual flow source retires the ones no declaration owns. Without this a
	// declared Kubernetes workload (an infra-authoritative type) would be
	// retired by any build in which it was not re-emitted.
	query := `
	UPDATE knowledge_graph_node
	SET is_active = false,
		updated_at = NOW()
	WHERE tenant_id = $1
		AND last_sync_version < $2
		AND level = 'Tenant'
		AND is_active = true
		AND (properties->>'source') IS DISTINCT FROM '` + ManualNodeSource + `'
	`
	args := []interface{}{tenantID, syncVersion}

	// The flow-sourced infra rows this build is allowed to retire: a row of an
	// infra-authoritative type stamped by a flow source that ran to completion.
	// Both branches below need it, because a flow source can synthesise one of
	// these rows whether or not the caller named its static sources.
	//
	// Gated on the k8s static source having run. Every infra-authoritative type
	// a flow source can synthesise is K8s-shaped (see ebpfKindMap and the
	// traces kind map — both key their unique keys on cloud_provider "k8s"), so
	// k8s_source is the oracle that decides whether such a row is stale.
	// Without this guard a build narrowed to, say, `sources = ["gcp"]` — which
	// buildRequestForFilter can produce by intersecting a claim with a filter —
	// would tombstone every flow-sourced Workload while the source that proves
	// those workloads exist never ran.
	sweepableFlowInfra := ""
	if len(successfulFlowSources) > 0 && (len(sources) == 0 || slices.Contains(sources, "k8s")) {
		infraTypes := make([]string, 0, len(InfraAuthoritativeNodeTypes))
		for nt := range InfraAuthoritativeNodeTypes {
			infraTypes = append(infraTypes, string(nt))
		}
		successSources := append([]string(nil), successfulFlowSources...)
		// Stable ordering for deterministic query plans and test assertions.
		sort.Strings(infraTypes)
		sort.Strings(successSources)

		infraIdx := len(args) + 1
		successIdx := len(args) + 2
		// flow_authoritative rows are exempt: a flow source created them
		// because the account has no K8s inventory, so nothing can tell a
		// deleted workload from a merely quiet one. #41003 measured what
		// sweeping them would cost — 78 of 87 legitimate kind=Service nodes
		// on dev were stale beyond 7 days, because the agent only reports
		// what carried traffic in the window.
		sweepableFlowInfra = fmt.Sprintf(`
			node_type = ANY($%d::text[])
			AND (properties->>'source') = ANY($%d::text[])
			AND (properties->>'`+FlowAuthoritativeProperty+`') IS DISTINCT FROM 'true'`, infraIdx, successIdx)
		args = append(args, pq.Array(infraTypes), pq.Array(successSources))
	}

	if len(sources) > 0 {
		// A caller-named source list scopes the sweep to those producers. Flow
		// sources are never in it (the list names static sources), so before
		// #41619 this branch could not retire a flow-sourced row at all — an
		// eBPF-created Workload for a deleted workload survived every build
		// forever on any tenant whose filter names its sources.
		sourcesIdx := len(args) + 1
		if sweepableFlowInfra != "" {
			query += fmt.Sprintf(`
		AND (
			(properties->>'source') = ANY($%d::text[])
			OR (%s
			)
		)`, sourcesIdx, sweepableFlowInfra)
		} else {
			query += fmt.Sprintf(" AND (properties->>'source') = ANY($%d::text[])", sourcesIdx)
		}
		args = append(args, pq.Array(sources))
	} else if len(s.flowSources) > 0 {
		flowSourceNames := make([]string, 0, len(s.flowSources))
		for name := range s.flowSources {
			flowSourceNames = append(flowSourceNames, name)
		}
		sort.Strings(flowSourceNames)

		flowIdx := len(args) + 1
		if sweepableFlowInfra != "" {
			query += fmt.Sprintf(`
		AND (
			(properties->>'source') != ALL($%d::text[])
			OR (%s
			)
		)`, flowIdx, sweepableFlowInfra)
		} else {
			query += fmt.Sprintf(" AND (properties->>'source') != ALL($%d::text[])", flowIdx)
		}
		args = append(args, pq.Array(flowSourceNames))
	}

	if len(accountIDs) > 0 {
		// cloud_account_id scoping only applies to per-cloud-account sources
		// (aws/gcp/azure/k8s). Tenant/integration sources stamp cloud_account_id to
		// the tenant ID or integration ID — never a member of accountIDs — so without
		// this exception their stale rows could never be tombstoned (#35519).
		tenantScopedSources := []string{"identity", "ownership", "github", "gitlab", "pagerduty"}
		accountIdx := len(args) + 1
		if sweepTenantScoped {
			tenantSourceIdx := len(args) + 2
			query += fmt.Sprintf(` AND (
			cloud_account_id = ANY($%d::uuid[])
			OR (properties->>'source') = ANY($%d::text[])
		)`, accountIdx, tenantSourceIdx)
			args = append(args, pq.Array(accountIDs), pq.Array(tenantScopedSources))
		} else {
			// Partial build: the tenant-scoped producers did not run, so their rows
			// are protected rather than swept.
			query += fmt.Sprintf(" AND cloud_account_id = ANY($%d::uuid[])", accountIdx)
			args = append(args, pq.Array(accountIDs))
		}
	}

	s.logger.Info("marking inactive nodes",
		"tenant_id", tenantID,
		"sync_version", syncVersion,
		"sources", sources,
		"account_ids", accountIDs,
		"successful_flow_sources", successfulFlowSources,
		"sweep_tenant_scoped", sweepTenantScoped)

	result, err := s.dbManager.Exec(query, args...)
	if err != nil {
		return 0, fmt.Errorf("failed to mark inactive nodes: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf(errRowsAffected, err)
	}

	s.logger.Info("flow-infra sweep summary",
		"tenant_id", tenantID,
		"sync_version", syncVersion,
		"affected", rowsAffected)

	return rowsAffected, nil
}

// retireInactiveAccounts marks every node and edge of the tenant's accounts that
// are no longer active (status != 'active' in cloud_accounts) as inactive.
//
// No build covers a disabled account, so the per-account sweeps never reach its
// rows; this is the only thing that retires them. It must also run when a build
// finds no active account at all, or a tenant whose accounts are all disabled
// keeps their last graph forever (#42854). Re-enabling an account needs nothing
// here: the next build's upserts set its rows active again.
func (s *Service) retireInactiveAccounts(tenantID string) (nodes int64, edges int64, err error) {
	// Listing the accounts first keeps this to one indexed lookup for the common
	// tenant with nothing disabled, instead of scanning its edges every build.
	var accountIDs []string
	if err := s.dbManager.QueryAndScan(&accountIDs, `
		SELECT id::text FROM cloud_accounts
		WHERE tenant = $1 AND status != 'active'
	`, tenantID); err != nil {
		return 0, 0, fmt.Errorf("failed to list inactive accounts: %w", err)
	}
	if len(accountIDs) == 0 {
		return 0, 0, nil
	}

	result, err := s.dbManager.Exec(`
		UPDATE knowledge_graph_node
		SET is_active = false,
			updated_at = NOW()
		WHERE tenant_id = $1
			AND is_active = true
			AND cloud_account_id = ANY($2::uuid[])
	`, tenantID, pq.Array(accountIDs))
	if err != nil {
		return 0, 0, fmt.Errorf("failed to mark nodes for inactive accounts: %w", err)
	}
	if nodes, err = result.RowsAffected(); err != nil {
		return 0, 0, fmt.Errorf(errRowsAffected, err)
	}

	result, err = s.dbManager.Exec(`
		UPDATE knowledge_graph_edge
		SET is_active = false,
			updated_at = NOW()
		WHERE tenant_id = $1
			AND is_active = true
			AND cloud_account_id = ANY($2::uuid[])
	`, tenantID, pq.Array(accountIDs))
	if err != nil {
		return nodes, 0, fmt.Errorf("failed to mark edges for inactive accounts: %w", err)
	}
	if edges, err = result.RowsAffected(); err != nil {
		return nodes, 0, fmt.Errorf(errRowsAffected, err)
	}

	return nodes, edges, nil
}

// logRetiredInactiveAccounts runs retireInactiveAccounts and returns how many
// nodes it retired. A failure is logged, never returned: the build goes on.
func (s *Service) logRetiredInactiveAccounts(tenantID string) int64 {
	nodes, edges, err := s.retireInactiveAccounts(tenantID)
	if err != nil {
		s.logger.Error("failed to retire inactive accounts", "tenant_id", tenantID, "error", err)
		return nodes
	}
	s.logger.Info("retired inactive accounts",
		"tenant_id", tenantID,
		"inactive_account_node_count", nodes,
		"inactive_account_edge_count", edges)
	return nodes
}

// behavioralEdgeTypes returns the set of relationship types treated as observed
// behaviour (rather than declared infrastructure). These edges get a time-based
// staleness grace period; everything else is marked inactive immediately when not
// re-stamped during a sync. Falls back to DefaultBehavioralEdgeTypes when the env
// override is empty or unset.
func behavioralEdgeTypes() map[RelationshipType]bool {
	raw := strings.TrimSpace(config.Config.KGBehavioralEdgeTypes)
	if raw == "" {
		return DefaultBehavioralEdgeTypes
	}
	out := make(map[RelationshipType]bool)
	for _, part := range strings.Split(raw, ",") {
		if t := strings.TrimSpace(part); t != "" {
			out[RelationshipType(t)] = true
		}
	}
	if len(out) == 0 {
		return DefaultBehavioralEdgeTypes
	}
	return out
}

// behavioralEdgeTypesSlice returns the configured behavioural relationship types
// as a sorted []string for use as a SQL ANY($n::text[]) parameter. Sorted for
// deterministic query plans / test assertions.
func behavioralEdgeTypesSlice() []string {
	set := behavioralEdgeTypes()
	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, string(t))
	}
	sort.Strings(out)
	return out
}

// markInactiveInfraEdges flips is_active=false on infra edges (every relationship
// type NOT in the behavioural allowlist) that weren't re-stamped with the current
// sync version. Mirrors markInactiveNodes — runs after each successful sync that
// incremented sync_version. Behavioural edges are excluded; they go through the
// time-based MarkStaleEdgesInactive sweep instead. Manual edges are excluded
// too, like manual nodes in markInactiveNodes: the manual flow source retires
// its own edges from the declarations' state, and a build in which it failed
// must not retire every declared RUNS_ON / CONNECTED_TO link.
func (s *Service) markInactiveInfraEdges(tenantID string, syncVersion int64) (int64, error) {
	query := `
		UPDATE knowledge_graph_edge
		SET is_active = false
		WHERE tenant_id = $1
		  AND last_sync_version < $2
		  AND level = 'Tenant'
		  AND is_active = true
		  AND relationship_type != ALL($3::text[])
		  AND COALESCE(source, '') <> $4
	`
	behavioralTypes := behavioralEdgeTypesSlice()

	result, err := s.dbManager.Exec(query, tenantID, syncVersion, pq.Array(behavioralTypes), ManualNodeSource)
	if err != nil {
		return 0, fmt.Errorf("failed to mark inactive infra edges: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf(errRowsAffected, err)
	}
	s.logger.Info("kg: marked inactive infra edges",
		"tenant_id", tenantID,
		"sync_version", syncVersion,
		"behavioral_types_excluded", behavioralTypes,
		"rows", rowsAffected)
	return rowsAffected, nil
}

// MarkStaleEdgesInactive flips is_active=false on behavioural edges (CALLS,
// PUBLISHES_TO, etc.) whose updated_at is older than KGEdgeStaleAfterDays. Infra
// edges are handled by markInactiveInfraEdges inside the sync cycle and are
// excluded here. updated_at is intentionally left untouched so the deletion job
// in nb.CleanupData uses true last-seen time as its retention anchor.
// Tenant-agnostic — same shape as the cleanup queries in nb/service.go.
func (s *Service) MarkStaleEdgesInactive() (int64, error) {
	staleDays := config.Config.KGEdgeStaleAfterDays
	if staleDays <= 0 {
		staleDays = 7
	}
	query := `
		UPDATE knowledge_graph_edge
		SET is_active = false
		WHERE is_active = true
		  AND level = 'Tenant'
		  AND updated_at < NOW() - ($1 * interval '1 day')
		  AND relationship_type = ANY($2::text[])
	`
	behavioralTypes := behavioralEdgeTypesSlice()

	result, err := s.dbManager.Exec(query, staleDays, pq.Array(behavioralTypes))
	if err != nil {
		return 0, fmt.Errorf("failed to mark stale behavioural edges inactive: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf(errRowsAffected, err)
	}
	s.logger.Info("kg: marked stale behavioural edges inactive",
		"rows", rowsAffected,
		"stale_days", staleDays,
		"behavioral_types", behavioralTypes)
	return rowsAffected, nil
}

// MarkStaleExternalServiceNodesInactive flips is_active=false on ExternalService
// nodes whose updated_at is older than KGEdgeStaleAfterDays. These are
// flow-source leaves: a peer name a caller stopped calling, or a pod-name
// ExternalService that has since been superseded once the caller resolves to
// its real workload. markInactiveNodes only tombstones InfraAuthoritativeNodeTypes
// (ExternalService is non-infra), and nb.CleanupData never deletes nodes, so
// without this sweep these leaves accumulate as orphans indefinitely.
//
// Mirrors MarkStaleEdgesInactive: it shares the same "not re-stamped for N days"
// threshold (SaveNodes bumps updated_at on every re-observation), leaves
// updated_at untouched as the retention anchor, and is tenant-agnostic. A node
// that starts being observed again is re-activated by SaveNodes' upsert.
func (s *Service) MarkStaleExternalServiceNodesInactive() (int64, error) {
	staleDays := config.Config.KGEdgeStaleAfterDays
	if staleDays <= 0 {
		staleDays = 7
	}
	query := `
		UPDATE knowledge_graph_node
		SET is_active = false
		WHERE is_active = true
		  AND level = 'Tenant'
		  AND node_type = $2
		  AND updated_at < NOW() - ($1 * interval '1 day')
	`
	result, err := s.dbManager.Exec(query, staleDays, string(NodeTypeExternalService))
	if err != nil {
		return 0, fmt.Errorf("failed to mark stale external service nodes inactive: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf(errRowsAffected, err)
	}
	s.logger.Info("kg: marked stale external service nodes inactive",
		"rows", rowsAffected,
		"stale_days", staleDays)
	return rowsAffected, nil
}

// MarkStaleVMServiceNodesInactive flips is_active=false on Service nodes the
// VM service-map flow source created (source = VMServiceMapSourceName) whose
// updated_at is older than KGEdgeStaleAfterDays.
//
// Unlike K8s workloads (which k8s_source pre-creates and markInactiveNodes
// tombstones on its own sync), a VM systemd unit or container has no other,
// authoritative source to merge with — this flow source's node for it is the
// only record of it existing, so nothing else ever retires it. A decommissioned
// VM or a removed unit simply stops being emitted by the forager and would
// accumulate here forever without this sweep.
//
// Scoped to source = VMServiceMapSourceName (not every NodeTypeService node)
// deliberately: a node this flow source *matched* rather than created keeps
// whichever source created it (createOrGetServiceNode never calls this flow
// source's matcher for Service nodes — see its doc comment — so in practice
// every NodeTypeService node this flow source touches is its own), and other
// flow sources' orphan Service nodes (e.g. ebpf's) are a separate, pre-existing
// gap this does not fix.
func (s *Service) MarkStaleVMServiceNodesInactive() (int64, error) {
	staleDays := config.Config.KGEdgeStaleAfterDays
	if staleDays <= 0 {
		staleDays = 7
	}
	query := `
		UPDATE knowledge_graph_node
		SET is_active = false
		WHERE is_active = true
		  AND level = 'Tenant'
		  AND node_type = $2
		  AND source = $3
		  AND updated_at < NOW() - ($1 * interval '1 day')
	`
	result, err := s.dbManager.Exec(query, staleDays, string(NodeTypeService), VMServiceMapSourceName)
	if err != nil {
		return 0, fmt.Errorf("failed to mark stale VM service nodes inactive: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf(errRowsAffected, err)
	}
	s.logger.Info("kg: marked stale VM service nodes inactive",
		"rows", rowsAffected,
		"stale_days", staleDays)
	return rowsAffected, nil
}

// GetGraph retrieves a knowledge graph from a specific source
func (s *Service) GetGraph(reqCtx *security.RequestContext, req *QueryRequest) (*QueryResponse, error) {
	if req.Source == "" {
		return nil, fmt.Errorf("source must be specified")
	}

	source, exists := s.sources[req.Source]
	if !exists {
		return nil, fmt.Errorf("source '%s' not found", req.Source)
	}

	if !source.IsEnabled() {
		return nil, fmt.Errorf("source '%s' not enabled", req.Source)
	}

	buildReq := &SourceBuildRequest{
		TenantID:       req.TenantID,
		CloudAccountID: req.CloudAccountID,
		Filters:        req.Filters,
	}

	graph, err := source.BuildGraph(reqCtx, buildReq)
	if err != nil {
		return &QueryResponse{
			Error: fmt.Sprintf("failed to build graph: %v", err),
		}, err
	}
	// Apply node type filter if specified
	if req.NodeType != "" {
		graph = s.filterGraphByNodeType(graph, req.NodeType)
	}

	graph.GeneratedAt = time.Now()
	graph.Metadata = s.calculateMetadata(graph)
	return &QueryResponse{
		Graph:          graph,
		KnowledgeGraph: ConvertGraphToKnowledgeGraph(graph),
	}, nil
}

// ListSources returns information about all registered sources
func (s *Service) ListSources() []SourceInfo {
	sources := make([]SourceInfo, 0, len(s.sources))
	for name, source := range s.sources {
		sources = append(sources, SourceInfo{
			Name:    name,
			Enabled: source.IsEnabled(),
		})
	}
	return sources
}

// SourceInfo contains information about a source
type SourceInfo struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

// calculateMetadata calculates metadata for a graph by collecting sources from nodes
func (s *Service) calculateMetadata(graph *Graph) Metadata {
	nodeTypeBreakdown := make(map[NodeType]int)
	sourcesMap := make(map[string]bool)

	for _, node := range graph.Nodes {
		nodeTypeBreakdown[node.NodeType]++
		if node.Source != "" {
			sourcesMap[node.Source] = true
		}
	}

	// Convert sources map to slice
	sources := make([]string, 0, len(sourcesMap))
	for source := range sourcesMap {
		sources = append(sources, source)
	}

	return Metadata{
		NodeCount:         len(graph.Nodes),
		EdgeCount:         len(graph.Edges),
		NodeTypeBreakdown: nodeTypeBreakdown,
		Sources:           sources,
	}
}

// queryAccountMappingsFromDB queries account ID -> account name mappings from the DB.
// It does not touch the cache; callers are responsible for cache updates.
//
// UNIONs in the `integrations` rows of tenant-scoped integration sources (currently
// github, gitlab, and pagerduty) so their pseudo-account IDs (see TenantScopedSource)
// resolve to a readable name — e.g. the connected org's config name — instead of a raw
// UUID in the frontend's account filter dropdown.
func (s *Service) queryAccountMappingsFromDB(tenantID string) (map[string]string, error) {
	query := `
		SELECT id::text, account_name
		FROM cloud_accounts
		WHERE tenant = $1
		UNION ALL
		SELECT id::text, name
		FROM integrations
		WHERE tenant_id = $1 AND type IN ('github', 'gitlab', 'pagerduty') AND status != 'disabled'
	`

	rows, err := s.dbManager.Query(query, tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to query account mappings: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			s.logger.Warn("failed to close rows", "error", closeErr)
		}
	}()

	accountMappings := make(map[string]string)
	for rows.Next() {
		var accountID, accountName string
		if err := rows.Scan(&accountID, &accountName); err != nil {
			return nil, fmt.Errorf("failed to scan account mapping: %w", err)
		}
		accountMappings[accountID] = accountName
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating account mapping rows: %w", err)
	}

	return accountMappings, nil
}

// getAccountMappings returns cached account mappings, fetching from DB on cache miss or expiry.
// Uses double-checked locking to prevent thundering herd under concurrent requests.
func (s *Service) getAccountMappings(tenantID string) (map[string]string, error) {
	// Fast path: return from cache if valid.
	s.accountMappingsCache.mu.RLock()
	if exp, ok := s.accountMappingsCache.expiresAt[tenantID]; ok && time.Now().Before(exp) {
		cached := s.accountMappingsCache.data[tenantID]
		s.accountMappingsCache.mu.RUnlock()
		return cached, nil
	}
	s.accountMappingsCache.mu.RUnlock()

	// Slow path: acquire write lock and double-check before fetching from DB.
	s.accountMappingsCache.mu.Lock()
	defer s.accountMappingsCache.mu.Unlock()

	// Another goroutine may have already populated the cache while we waited.
	if exp, ok := s.accountMappingsCache.expiresAt[tenantID]; ok && time.Now().Before(exp) {
		return s.accountMappingsCache.data[tenantID], nil
	}

	accountMappings, err := s.queryAccountMappingsFromDB(tenantID)
	if err != nil {
		return nil, err
	}
	s.accountMappingsCache.data[tenantID] = accountMappings
	s.accountMappingsCache.expiresAt[tenantID] = time.Now().Add(accountMappingsCacheTTL)
	return accountMappings, nil
}

// refreshAccountMappings forces a DB fetch and updates the cache, bypassing TTL.
// Use when a known account_id is missing from the cached result.
func (s *Service) refreshAccountMappings(tenantID string) (map[string]string, error) {
	s.logger.Debug("refreshing account mappings cache", "tenant_id", tenantID)
	s.accountMappingsCache.mu.Lock()
	defer s.accountMappingsCache.mu.Unlock()

	accountMappings, err := s.queryAccountMappingsFromDB(tenantID)
	if err != nil {
		return nil, err
	}
	s.accountMappingsCache.data[tenantID] = accountMappings
	s.accountMappingsCache.expiresAt[tenantID] = time.Now().Add(accountMappingsCacheTTL)
	return accountMappings, nil
}

// GetCompleteGraphFromDatabase retrieves the complete knowledge graph from the database
// This retrieves all previously saved nodes and edges for a given tenant and cloud account.
// With maxNodes > 0, a tenant with more nodes than that returns ErrNodeLimitExceeded
// before any edge is read; maxNodes <= 0 reads every node.
func (s *Service) GetCompleteGraphFromDatabase(reqCtx *security.RequestContext, tenantID string, maxNodes int) (KnowledgeGraph, error) {
	if tenantID == "" {
		return KnowledgeGraph{}, fmt.Errorf("tenant_id is required")
	}
	s.logger.Info("retrieving complete knowledge graph from database",
		"tenant_id", tenantID)

	// Get account mappings (account_id -> account_name) for UI display
	accountMappings, err := s.getAccountMappings(tenantID)
	if err != nil {
		s.logger.Warn(msgAccountMappingsFallback, "error", err)
		accountMappings = make(map[string]string)
	}

	// Get all nodes for this tenant using local method
	dbNodes, err := s.GetNodesByTenant(tenantID, maxNodes)
	if err != nil {
		if !errors.Is(err, ErrNodeLimitExceeded) {
			s.logger.Error("failed to get nodes from database", "error", err)
		}
		return KnowledgeGraph{}, fmt.Errorf("failed to retrieve nodes: %w", err)
	}

	// Only the edges between the returned nodes: an edge to a node that is not in
	// the answer (inferred, inactive) cannot be drawn or listed.
	dbEdges, err := s.fetchEdgesBetweenNodes(nodeIDsOf(dbNodes))
	if err != nil {
		s.logger.Error("failed to get edges from database", "error", err)
		return KnowledgeGraph{}, fmt.Errorf("failed to retrieve edges: %w", err)
	}

	s.logger.Info("successfully retrieved complete knowledge graph from database",
		"tenant_id", tenantID,
		"nodes_count", len(dbNodes),
		"edges_count", len(dbEdges))

	// Convert to KnowledgeGraph format with account name conversion for UI
	return KnowledgeGraph{
		Nodes:       ConvertDbNodesToKgNodesWithAccountNames(dbNodes, accountMappings),
		Edges:       ConvertDbEdgesToKgEdges(dbEdges),
		TenantID:    tenantID,
		GeneratedAt: time.Now(),
	}, nil
}

// GetCompleteGraphFromDatabaseWithFilters retrieves the knowledge graph with optional filters
// Filters are applied with AND logic: account_id AND type AND labels AND label_keys, where type
// is node_type OR specific_type (see nodeTypeFilterSQL). maxNodes is as for
// GetCompleteGraphFromDatabase and counts the nodes that pass every filter.
func (s *Service) GetCompleteGraphFromDatabaseWithFilters(reqCtx *security.RequestContext, tenantID string, filters *GraphFilters, maxNodes int) (KnowledgeGraph, error) {
	if tenantID == "" {
		return KnowledgeGraph{}, fmt.Errorf("tenant_id is required")
	}

	// If no filters provided, use the regular method
	if filters == nil || (len(filters.AccountIDs) == 0 && len(filters.NodeTypes) == 0 && len(filters.SpecificTypes) == 0 && len(filters.Labels) == 0 && len(filters.LabelKeys) == 0 && len(filters.Attributes) == 0 && len(filters.AttributeKeys) == 0 && len(filters.OntologyAttributes) == 0 && len(filters.OntologyAttributeKeys) == 0) {
		return s.GetCompleteGraphFromDatabase(reqCtx, tenantID, maxNodes)
	}

	s.logger.Info("retrieving filtered knowledge graph from database",
		"tenant_id", tenantID,
		"account_ids", filters.AccountIDs,
		"node_types", filters.NodeTypes,
		"label_filters", len(filters.Labels),
		"label_key_filters", len(filters.LabelKeys),
		"attribute_filters", len(filters.Attributes),
		"attribute_key_filters", len(filters.AttributeKeys))

	// Get account mappings (account_id -> account_name) for UI display
	accountMappings, err := s.getAccountMappings(tenantID)
	if err != nil {
		s.logger.Warn(msgAccountMappingsFallback, "error", err)
		accountMappings = make(map[string]string)
	}

	// Get nodes with SQL-level filtering for account_id and node_type
	dbNodes, err := s.GetNodesByTenantWithFilters(tenantID, filters, maxNodes)
	if err != nil {
		if !errors.Is(err, ErrNodeLimitExceeded) {
			s.logger.Error("failed to get filtered nodes from database", "error", err)
		}
		return KnowledgeGraph{}, fmt.Errorf("failed to retrieve filtered nodes: %w", err)
	}

	// Only edges where both source and destination nodes are in the filtered set,
	// selected in SQL rather than by reading every edge of the tenant.
	filteredEdges, err := s.fetchEdgesBetweenNodes(nodeIDsOf(dbNodes))
	if err != nil {
		s.logger.Error("failed to get edges from database", "error", err)
		return KnowledgeGraph{}, fmt.Errorf("failed to retrieve edges: %w", err)
	}

	s.logger.Info("successfully retrieved filtered knowledge graph from database",
		"tenant_id", tenantID,
		"nodes_count", len(dbNodes),
		"edges_count", len(filteredEdges))

	// Convert to KnowledgeGraph format with account name conversion for UI
	return KnowledgeGraph{
		Nodes:       ConvertDbNodesToKgNodesWithAccountNames(dbNodes, accountMappings),
		Edges:       ConvertDbEdgesToKgEdges(filteredEdges),
		TenantID:    tenantID,
		GeneratedAt: time.Now(),
	}, nil
}

// filterGraphByNodeType filters a graph to only include nodes of a specific type
func (s *Service) filterGraphByNodeType(graph *Graph, nodeType NodeType) *Graph {
	filtered := &Graph{
		Nodes:          make([]*DbNode, 0),
		Edges:          make([]*DbEdge, 0),
		TenantID:       graph.TenantID,
		CloudAccountID: graph.CloudAccountID,
		GeneratedAt:    graph.GeneratedAt,
	}

	// Create a map of node IDs that match the filter
	nodeIDs := make(map[string]bool)
	for _, node := range graph.Nodes {
		if node.NodeType == nodeType {
			filtered.Nodes = append(filtered.Nodes, node)
			nodeIDs[node.ID] = true
		}
	}

	// Include edges where both nodes match the filter
	for _, edge := range graph.Edges {
		if nodeIDs[edge.SourceNodeID] && nodeIDs[edge.DestinationNodeID] {
			filtered.Edges = append(filtered.Edges, edge)
		}
	}
	return filtered
}

// GetNodesByTenant retrieves all nodes for a specific tenant and cloud account from the database.
// With maxNodes > 0 it reads at most maxNodes+1 rows and returns ErrNodeLimitExceeded when the
// tenant has more than maxNodes; maxNodes <= 0 reads every node.
func (s *Service) GetNodesByTenant(tenantID string, maxNodes int) ([]*DbNode, error) {
	if s.dbManager == nil {
		return nil, fmt.Errorf("database manager not initialized")
	}

	query := `
		SELECT id, created_at, updated_at, properties, labels, query_attributes, cloud_account_id, tenant_id, unique_key, node_type, level, COALESCE(source, ''), COALESCE(specific_type, ''), ontology_attributes
		FROM knowledge_graph_node
		WHERE tenant_id = $1 AND level = 'Tenant' AND (NOT jsonb_exists(properties, 'inferred') OR properties->>'inferred' = 'false') AND is_active = true
		ORDER BY created_at DESC
	`
	args := []interface{}{tenantID}
	if maxNodes > 0 {
		query += " LIMIT $2"
		args = append(args, maxNodes+1)
	}

	rows, err := s.dbManager.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query nodes: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	var nodes []*DbNode
	for rows.Next() {
		node := &DbNode{}
		var propertiesJSON []byte
		var labelsJSON []byte
		var queryAttributesJSON []byte
		var ontologyAttributesJSON []byte

		err := rows.Scan(
			&node.ID,
			&node.CreatedAt,
			&node.UpdatedAt,
			&propertiesJSON,
			&labelsJSON,
			&queryAttributesJSON,
			&node.CloudAccountID,
			&node.TenantID,
			&node.UniqueKey,
			&node.NodeType,
			&node.Level,
			&node.Source,
			&node.SpecificType,
			&ontologyAttributesJSON,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan node: %w", err)
		}

		// Parse properties JSON
		if err := json.Unmarshal(propertiesJSON, &node.Properties); err != nil {
			return nil, fmt.Errorf("failed to unmarshal node properties: %w", err)
		}

		// Parse labels JSON
		if err := json.Unmarshal(labelsJSON, &node.Labels); err != nil {
			return nil, fmt.Errorf("failed to unmarshal node labels: %w", err)
		}

		// Parse query_attributes JSON
		if err := json.Unmarshal(queryAttributesJSON, &node.QueryAttributes); err != nil {
			return nil, fmt.Errorf("failed to unmarshal node query_attributes: %w", err)
		}

		// Parse ontology_attributes JSON
		if err := json.Unmarshal(ontologyAttributesJSON, &node.OntologyAttributes); err != nil {
			return nil, fmt.Errorf("failed to unmarshal node ontology_attributes: %w", err)
		}

		nodes = append(nodes, node)
		if maxNodes > 0 && len(nodes) > maxNodes {
			return nil, fmt.Errorf("tenant has more than %d nodes: %w", maxNodes, ErrNodeLimitExceeded)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating node rows: %w", err)
	}

	return nodes, nil
}

// GetNodesByTenantWithFilters retrieves nodes for a tenant with optional filtering
// Filters are applied with AND logic for account_id, type, labels, and label_keys; the type
// filter itself ORs node_types with specific_types (see nodeTypeFilterSQL). With maxNodes > 0
// it stops once more than maxNodes nodes have passed every filter and returns
// ErrNodeLimitExceeded; maxNodes <= 0 reads every match.
func (s *Service) GetNodesByTenantWithFilters(tenantID string, filters *GraphFilters, maxNodes int) ([]*DbNode, error) {
	if s.dbManager == nil {
		return nil, fmt.Errorf("database manager not initialized")
	}

	// Build dynamic query with filters
	query := `
		SELECT id, created_at, updated_at, properties, labels, query_attributes, cloud_account_id, tenant_id, unique_key, node_type, level, COALESCE(source, ''), COALESCE(specific_type, ''), ontology_attributes
		FROM knowledge_graph_node
		WHERE tenant_id = $1 AND level = 'Tenant' AND is_active = true AND (NOT jsonb_exists(properties, 'inferred') OR properties->>'inferred' = 'false')
	`
	args := []interface{}{tenantID}
	argCounter := 2

	// Add account_id filter if provided
	if len(filters.AccountIDs) > 0 {
		placeholders := make([]string, len(filters.AccountIDs))
		for i, accountID := range filters.AccountIDs {
			placeholders[i] = fmt.Sprintf("$%d", argCounter)
			args = append(args, accountID)
			argCounter++
		}
		query += fmt.Sprintf(" AND cloud_account_id IN (%s)", strings.Join(placeholders, ","))
	}

	if typeSQL, typeArgs, _ := nodeTypeFilterSQL(filters.NodeTypes, filters.SpecificTypes, argCounter); typeSQL != "" {
		query += " AND " + typeSQL
		args = append(args, typeArgs...)
	}

	query += " ORDER BY created_at DESC"
	// A SQL LIMIT is exact only when SQL applies every filter. Label, attribute and
	// ontology filters are matched in Go below, so with any of them the scan stops
	// on the matched count instead.
	if maxNodes > 0 && !filters.hasInMemoryFilters() {
		query += fmt.Sprintf(" LIMIT $%d", len(args)+1)
		args = append(args, maxNodes+1)
	}

	rows, err := s.dbManager.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query nodes with filters: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	var nodes []*DbNode
	for rows.Next() {
		node := &DbNode{}
		var propertiesJSON []byte
		var labelsJSON []byte
		var queryAttributesJSON []byte
		var ontologyAttributesJSON []byte

		err := rows.Scan(
			&node.ID,
			&node.CreatedAt,
			&node.UpdatedAt,
			&propertiesJSON,
			&labelsJSON,
			&queryAttributesJSON,
			&node.CloudAccountID,
			&node.TenantID,
			&node.UniqueKey,
			&node.NodeType,
			&node.Level,
			&node.Source,
			&node.SpecificType,
			&ontologyAttributesJSON,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan node: %w", err)
		}

		// Parse properties JSON
		if err := json.Unmarshal(propertiesJSON, &node.Properties); err != nil {
			return nil, fmt.Errorf("failed to unmarshal node properties: %w", err)
		}

		// Parse labels JSON
		if err := json.Unmarshal(labelsJSON, &node.Labels); err != nil {
			return nil, fmt.Errorf("failed to unmarshal node labels: %w", err)
		}

		// Parse query_attributes JSON
		if err := json.Unmarshal(queryAttributesJSON, &node.QueryAttributes); err != nil {
			return nil, fmt.Errorf("failed to unmarshal node query_attributes: %w", err)
		}

		// Parse ontology_attributes JSON
		if err := json.Unmarshal(ontologyAttributesJSON, &node.OntologyAttributes); err != nil {
			return nil, fmt.Errorf("failed to unmarshal node ontology_attributes: %w", err)
		}

		// Apply label and attribute filters (in-memory filtering since labels and attributes are in JSON properties)
		if !s.matchesFilters(node, filters) {
			continue
		}

		nodes = append(nodes, node)
		if maxNodes > 0 && len(nodes) > maxNodes {
			return nil, fmt.Errorf("filters match more than %d nodes: %w", maxNodes, ErrNodeLimitExceeded)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating node rows: %w", err)
	}

	return nodes, nil
}

// matchesFilters checks if a node matches the label, label_key, attribute, and attribute_key filters
// Returns true if the node matches all filters (AND logic)
func (s *Service) matchesFilters(node *DbNode, filters *GraphFilters) bool {
	// Use labels from dedicated Labels field
	labels := node.Labels
	if labels == nil {
		labels = make(map[string]string)
	}

	// Check label key-value filters (all must match)
	for key, expectedValue := range filters.Labels {
		actualValue, exists := labels[key]
		if !exists || actualValue != expectedValue {
			return false
		}
	}

	// Check label key existence filters (all keys must exist)
	for _, key := range filters.LabelKeys {
		if _, exists := labels[key]; !exists {
			return false
		}
	}

	// Use query_attributes from dedicated QueryAttributes field
	queryAttributes := node.QueryAttributes
	if queryAttributes == nil {
		queryAttributes = make(map[string]interface{})
	}

	// Check attribute key-value filters (all must match)
	for key, expectedValue := range filters.Attributes {
		actualValue, exists := queryAttributes[key]
		if !exists {
			return false
		}
		// Convert actual value to string for comparison
		actualValueStr, ok := actualValue.(string)
		if !ok {
			// Try to convert to string if not already a string
			actualValueStr = fmt.Sprintf("%v", actualValue)
		}
		if !filterValueMatches(key, actualValueStr, expectedValue) {
			return false
		}
	}

	// Check attribute key existence filters (all keys must exist)
	for _, key := range filters.AttributeKeys {
		if _, exists := queryAttributes[key]; !exists {
			return false
		}
	}

	if !matchesTypeFilter(node, filters.NodeTypes, filters.SpecificTypes) {
		return false
	}

	// Check normalized ontology_attributes filters.
	ontologyAttributes := node.OntologyAttributes
	if ontologyAttributes == nil {
		ontologyAttributes = make(map[string]interface{})
	}
	for key, expectedValue := range filters.OntologyAttributes {
		actualValue, exists := ontologyAttributes[key]
		if !exists || !filterValueMatches(key, fmt.Sprintf("%v", actualValue), expectedValue) {
			return false
		}
	}
	for _, key := range filters.OntologyAttributeKeys {
		if _, exists := ontologyAttributes[key]; !exists {
			return false
		}
	}

	return true
}

// GetNodeNeighbors retrieves a node and all its neighboring nodes with their connecting edges
func (s *Service) GetNodeNeighbors(reqCtx *security.RequestContext, nodeID string) (KnowledgeGraph, error) {
	if nodeID == "" {
		return KnowledgeGraph{}, fmt.Errorf("node_id is required")
	}

	if s.dbManager == nil {
		return KnowledgeGraph{}, fmt.Errorf("database manager not initialized")
	}

	s.logger.Info("retrieving node and its neighbors from database", "node_id", nodeID)

	// Synth-Pod-as-seed: synth Pods are not in knowledge_graph_node,
	// so the SQL path below would return "node not found". Route here
	// instead. NeighborsForPod returns the Pod + its parent Node and
	// (where the parent kind is supported) its parent Workload, plus
	// the corresponding RUNS_ON / MANAGES edges.
	if s.podSynth != nil {
		tenantID := ""
		if reqCtx != nil {
			tenantID = reqCtx.GetSecurityContext().GetTenantId()
		}
		if tenantID != "" && s.podSynth.IsPodSeed(tenantID, nodeID) {
			return s.getSynthPodNeighbors(tenantID, nodeID)
		}
	}

	// Step 1: Get the target node
	nodeQuery := `
		SELECT id, created_at, updated_at, properties, labels, query_attributes, cloud_account_id, tenant_id, unique_key, node_type, level, COALESCE(source, ''), COALESCE(specific_type, ''), ontology_attributes
		FROM knowledge_graph_node
		WHERE id = $1 AND level = 'Tenant'
	`

	rows, err := s.dbManager.Query(nodeQuery, nodeID)
	if err != nil {
		return KnowledgeGraph{}, fmt.Errorf("failed to query node: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	var targetNode *DbNode
	if rows.Next() {
		targetNode = &DbNode{}
		var propertiesJSON []byte
		var labelsJSON []byte
		var queryAttributesJSON []byte
		var ontologyAttributesJSON []byte

		err := rows.Scan(
			&targetNode.ID,
			&targetNode.CreatedAt,
			&targetNode.UpdatedAt,
			&propertiesJSON,
			&labelsJSON,
			&queryAttributesJSON,
			&targetNode.CloudAccountID,
			&targetNode.TenantID,
			&targetNode.UniqueKey,
			&targetNode.NodeType,
			&targetNode.Level,
			&targetNode.Source,
			&targetNode.SpecificType,
			&ontologyAttributesJSON,
		)
		if err != nil {
			return KnowledgeGraph{}, fmt.Errorf("failed to scan node: %w", err)
		}

		// Parse properties JSON
		if err := json.Unmarshal(propertiesJSON, &targetNode.Properties); err != nil {
			return KnowledgeGraph{}, fmt.Errorf("failed to unmarshal node properties: %w", err)
		}

		// Parse labels JSON
		if err := json.Unmarshal(labelsJSON, &targetNode.Labels); err != nil {
			return KnowledgeGraph{}, fmt.Errorf("failed to unmarshal node labels: %w", err)
		}

		// Parse query_attributes JSON
		if err := json.Unmarshal(queryAttributesJSON, &targetNode.QueryAttributes); err != nil {
			return KnowledgeGraph{}, fmt.Errorf("failed to unmarshal node query_attributes: %w", err)
		}

		// Parse ontology_attributes JSON
		if err := json.Unmarshal(ontologyAttributesJSON, &targetNode.OntologyAttributes); err != nil {
			return KnowledgeGraph{}, fmt.Errorf("failed to unmarshal node ontology_attributes: %w", err)
		}
	}

	if err := rows.Err(); err != nil {
		return KnowledgeGraph{}, fmt.Errorf("error iterating node rows: %w", err)
	}

	if targetNode == nil {
		return KnowledgeGraph{}, fmt.Errorf("node not found with id: %s", nodeID)
	}

	// Step 2: Get all edges connected to this node (both incoming and outgoing)
	edgesQuery := `
		SELECT
			e.id, e.created_at, e.updated_at, e.relationship_type, e.properties,
			e.cloud_account_id, e.tenant_id, e.source_node_id, e.destination_node_id, e.level
		FROM knowledge_graph_edge e
		WHERE (e.source_node_id = $1 OR e.destination_node_id = $1) AND e.level = 'Tenant' AND e.is_active = true
		ORDER BY e.created_at DESC
	`

	edgeRows, err := s.dbManager.Query(edgesQuery, nodeID)
	if err != nil {
		return KnowledgeGraph{}, fmt.Errorf("failed to query edges: %w", err)
	}
	defer func() {
		if closeErr := edgeRows.Close(); closeErr != nil {
			slog.Warn("Failed to close edge rows", "error", closeErr)
		}
	}()

	var edges []*DbEdge
	neighborNodeIDs := make(map[string]bool)

	for edgeRows.Next() {
		edge := &DbEdge{}
		var propertiesJSON []byte
		var relationshipType string

		err := edgeRows.Scan(
			&edge.ID,
			&edge.CreatedAt,
			&edge.UpdatedAt,
			&relationshipType,
			&propertiesJSON,
			&edge.CloudAccountID,
			&edge.TenantID,
			&edge.SourceNodeID,
			&edge.DestinationNodeID,
			&edge.Level,
		)
		if err != nil {
			return KnowledgeGraph{}, fmt.Errorf("failed to scan edge: %w", err)
		}

		// Parse properties JSON
		if err := json.Unmarshal(propertiesJSON, &edge.Properties); err != nil {
			return KnowledgeGraph{}, fmt.Errorf("failed to unmarshal edge properties: %w", err)
		}

		edge.RelationshipType = RelationshipType(relationshipType)
		edges = append(edges, edge)

		// Collect neighbor node IDs
		if edge.SourceNodeID == nodeID {
			neighborNodeIDs[edge.DestinationNodeID] = true
		} else {
			neighborNodeIDs[edge.SourceNodeID] = true
		}
	}

	if err := edgeRows.Err(); err != nil {
		return KnowledgeGraph{}, fmt.Errorf("error iterating edge rows: %w", err)
	}

	// Step 3: Get all neighbor nodes
	var neighborNodes []*DbNode

	if len(neighborNodeIDs) > 0 {
		// Build query with IN clause
		neighborIDs := make([]string, 0, len(neighborNodeIDs))
		for id := range neighborNodeIDs {
			neighborIDs = append(neighborIDs, id)
		}

		// Create placeholders for IN clause
		placeholders := make([]string, len(neighborIDs))
		args := make([]interface{}, len(neighborIDs))
		for i, id := range neighborIDs {
			placeholders[i] = fmt.Sprintf("$%d", i+1)
			args[i] = id
		}

		neighborsQuery := fmt.Sprintf(`
			SELECT id, created_at, updated_at, properties, labels, query_attributes, cloud_account_id, tenant_id, unique_key, node_type, level, COALESCE(source, ''), COALESCE(specific_type, ''), ontology_attributes
			FROM knowledge_graph_node
			WHERE id IN (%s) AND level = 'Tenant'
		`, strings.Join(placeholders, ","))

		neighborRows, err := s.dbManager.Query(neighborsQuery, args...)
		if err != nil {
			return KnowledgeGraph{}, fmt.Errorf("failed to query neighbor nodes: %w", err)
		}
		defer func() {
			if closeErr := neighborRows.Close(); closeErr != nil {
				slog.Warn("Failed to close neighbor rows", "error", closeErr)
			}
		}()

		for neighborRows.Next() {
			node := &DbNode{}
			var propertiesJSON []byte
			var labelsJSON []byte
			var queryAttributesJSON []byte
			var ontologyAttributesJSON []byte

			err := neighborRows.Scan(
				&node.ID,
				&node.CreatedAt,
				&node.UpdatedAt,
				&propertiesJSON,
				&labelsJSON,
				&queryAttributesJSON,
				&node.CloudAccountID,
				&node.TenantID,
				&node.UniqueKey,
				&node.NodeType,
				&node.Level,
				&node.Source,
				&node.SpecificType,
				&ontologyAttributesJSON,
			)
			if err != nil {
				return KnowledgeGraph{}, fmt.Errorf("failed to scan neighbor node: %w", err)
			}

			// Parse properties JSON
			if err := json.Unmarshal(propertiesJSON, &node.Properties); err != nil {
				return KnowledgeGraph{}, fmt.Errorf("failed to unmarshal neighbor node properties: %w", err)
			}

			// Parse labels JSON
			if err := json.Unmarshal(labelsJSON, &node.Labels); err != nil {
				return KnowledgeGraph{}, fmt.Errorf("failed to unmarshal neighbor node labels: %w", err)
			}

			// Parse query_attributes JSON
			if err := json.Unmarshal(queryAttributesJSON, &node.QueryAttributes); err != nil {
				return KnowledgeGraph{}, fmt.Errorf("failed to unmarshal neighbor node query_attributes: %w", err)
			}

			// Parse ontology_attributes JSON
			if err := json.Unmarshal(ontologyAttributesJSON, &node.OntologyAttributes); err != nil {
				return KnowledgeGraph{}, fmt.Errorf("failed to unmarshal neighbor node ontology_attributes: %w", err)
			}

			neighborNodes = append(neighborNodes, node)
		}

		if err := neighborRows.Err(); err != nil {
			return KnowledgeGraph{}, fmt.Errorf("error iterating neighbor node rows: %w", err)
		}
	}

	// Step 4: Combine target node with neighbor nodes
	allNodes := append([]*DbNode{targetNode}, neighborNodes...)

	// Step 5: Synth fan-out. Pod entities are not persisted; for K8s
	// Node and Workload targets we read public.k8s_pods directly to
	// give callers the same Pod-on-Node / Pod-in-Workload view the
	// UI Pods tab serves from k8s_pods. See pod_synthesizer.go.
	if s.podSynth != nil {
		switch targetNode.NodeType {
		case NodeTypeNode:
			if pods, podEdges, fanErr := s.podSynth.PodsForNode(targetNode, 0); fanErr != nil {
				s.logger.Warn("pod synth fan-out (Node) failed", "node_id", nodeID, "error", fanErr)
			} else {
				allNodes = append(allNodes, pods...)
				edges = append(edges, podEdges...)
			}
		case NodeTypeWorkload:
			if pods, podEdges, fanErr := s.podSynth.PodsForWorkload(targetNode, 0); fanErr != nil {
				s.logger.Warn("pod synth fan-out (Workload) failed", "node_id", nodeID, "error", fanErr)
			} else {
				allNodes = append(allNodes, pods...)
				edges = append(edges, podEdges...)
			}
		}
	}

	s.logger.Info("successfully retrieved node neighbors",
		"node_id", nodeID,
		"total_nodes", len(allNodes),
		"neighbor_count", len(allNodes)-1,
		"edges_count", len(edges))

	// Get account mappings for UI display
	accountMappings, err := s.getAccountMappings(targetNode.TenantID)
	if err != nil {
		s.logger.Warn(msgAccountMappingsFallback, "error", err)
		accountMappings = make(map[string]string)
	}

	// Convert to KnowledgeGraph format with account name conversion for UI
	return KnowledgeGraph{
		Nodes:       ConvertDbNodesToKgNodesWithAccountNames(allNodes, accountMappings),
		Edges:       ConvertDbEdgesToKgEdges(edges),
		TenantID:    targetNode.TenantID,
		AccountID:   targetNode.CloudAccountID,
		GeneratedAt: time.Now(),
	}, nil
}

// includesPod reports whether a node-type filter slice should pass Pod
// entities through. Empty filter ⇒ no restriction ⇒ Pods allowed.
func includesPod(nodeTypes []NodeType) bool {
	if len(nodeTypes) == 0 {
		return true
	}
	for _, nt := range nodeTypes {
		if nt == NodeTypePod {
			return true
		}
	}
	return false
}

// fanOutPodsForNodesAndWorkloads materialises Pod neighbors (and the
// corresponding RUNS_ON / MANAGES edges) for the k8s_source Node and
// Workload entities the caller explicitly seeded.
//
// Pods are attached only to nodes whose ID is in seedIDs — i.e. nodes the
// user expanded directly — NOT to every Node/Workload the BFS happened to
// reach. Without this restriction, seeding a Namespace pulls in every
// Workload under it at depth 1 and then every Pod of every Workload,
// swamping the graph. Restricting to seeds keeps the multi-node and
// directional-traverse paths consistent with the single-node
// GetNodeNeighbors path, which only ever fans out from its target node.
// An empty/nil seedIDs therefore yields no pods.
//
// Errors per parent are logged and skipped — one bad parent shouldn't
// drop the rest of the result.
//
// Dedups both nodes and edges by ID: a Deployment-owned Pod whose
// parent Node AND parent Workload are both seeded would otherwise be
// emitted twice (once from each parent's fan-out). Synth IDs are
// deterministic (cloud_resource_id / GenerateEdgeID) so a map keyed on
// ID is sufficient.
func (s *Service) fanOutPodsForNodesAndWorkloads(allNodes []*DbNode, seedIDs map[string]struct{}) ([]*DbNode, []*DbEdge) {
	if s.podSynth == nil || len(seedIDs) == 0 {
		return nil, nil
	}
	var synthPods []*DbNode
	var synthEdges []*DbEdge
	seenPodIDs := make(map[string]struct{})
	seenEdgeIDs := make(map[string]struct{})
	appendPods := func(pods []*DbNode, edges []*DbEdge) {
		for _, p := range pods {
			if _, ok := seenPodIDs[p.ID]; ok {
				continue
			}
			seenPodIDs[p.ID] = struct{}{}
			synthPods = append(synthPods, p)
		}
		for _, e := range edges {
			if _, ok := seenEdgeIDs[e.ID]; ok {
				continue
			}
			seenEdgeIDs[e.ID] = struct{}{}
			synthEdges = append(synthEdges, e)
		}
	}
	for _, n := range allNodes {
		// Only fan out pods for explicitly-seeded nodes — see doc comment.
		if _, ok := seedIDs[n.ID]; !ok {
			continue
		}
		switch n.NodeType {
		case NodeTypeNode:
			pods, podEdges, err := s.podSynth.PodsForNode(n, 0)
			if err != nil {
				s.logger.Warn("pod synth fan-out (Node) failed", "node_id", n.ID, "error", err)
				continue
			}
			appendPods(pods, podEdges)
		case NodeTypeWorkload:
			pods, podEdges, err := s.podSynth.PodsForWorkload(n, 0)
			if err != nil {
				s.logger.Warn("pod synth fan-out (Workload) failed", "node_id", n.ID, "error", err)
				continue
			}
			appendPods(pods, podEdges)
		}
	}
	return synthPods, synthEdges
}

// getSynthPodNeighbors handles the branch of GetNodeNeighbors where the
// requested nodeID is a synth Pod (resolved via cloud_resource_id in
// public.k8s_pods). It returns the Pod itself, its parent Node, and —
// for supported parent kinds — its parent Workload, plus the
// corresponding RUNS_ON / MANAGES edges.
func (s *Service) getSynthPodNeighbors(tenantID, nodeID string) (KnowledgeGraph, error) {
	pod, neighbors, edges, err := s.podSynth.NeighborsForPod(tenantID, nodeID)
	if err != nil {
		return KnowledgeGraph{}, fmt.Errorf("pod synth neighbors: %w", err)
	}
	if pod == nil {
		return KnowledgeGraph{}, fmt.Errorf("node not found with id: %s", nodeID)
	}

	allNodes := append([]*DbNode{pod}, neighbors...)

	accountMappings, err := s.getAccountMappings(pod.TenantID)
	if err != nil {
		s.logger.Warn(msgAccountMappingsFallback, "error", err)
		accountMappings = make(map[string]string)
	}

	return KnowledgeGraph{
		Nodes:       ConvertDbNodesToKgNodesWithAccountNames(allNodes, accountMappings),
		Edges:       ConvertDbEdgesToKgEdges(edges),
		TenantID:    pod.TenantID,
		AccountID:   pod.CloudAccountID,
		GeneratedAt: time.Now(),
	}, nil
}

// GetMultipleNodeNeighbors retrieves multiple nodes and their neighbors from the database.
// The levels parameter controls how deep to traverse: 1 = direct neighbors, 2 = neighbors of neighbors, 3 = 3 hops.
// The nodeTypes parameter filters neighbor nodes by type (original nodes are always included regardless of type).
//
// When subgraph is true (default), every edge whose both endpoints are in the discovered set is
// returned (induced subgraph: includes back-edges, sibling-to-sibling, cycles). When subgraph is
// false, only edges that connect consecutive BFS layers are returned — i.e. a spanning forest
// rooted at nodeIDs, suitable for tree-style rendering.
func (s *Service) GetMultipleNodeNeighbors(reqCtx *security.RequestContext, nodeIDs []string, levels int, nodeTypes []NodeType, subgraph bool) (KnowledgeGraph, error) {
	return s.GetMultipleNodeNeighborsCapped(reqCtx, nodeIDs, levels, nodeTypes, subgraph, 0)
}

// GetMultipleNodeNeighborsCapped is GetMultipleNodeNeighbors with a node limit. With
// maxNodes > 0 it returns ErrNodeLimitExceeded when the answer would hold more than
// maxNodes nodes: checked on the walk's node ids before any node row is read, and
// again on the final count once synthesized pods are added. maxNodes <= 0 is no limit.
func (s *Service) GetMultipleNodeNeighborsCapped(reqCtx *security.RequestContext, nodeIDs []string, levels int, nodeTypes []NodeType, subgraph bool, maxNodes int) (KnowledgeGraph, error) {
	if len(nodeIDs) == 0 {
		return KnowledgeGraph{}, fmt.Errorf("at least one node_id is required")
	}
	if maxNodes > 0 && len(nodeIDs) > maxNodes {
		return KnowledgeGraph{}, fmt.Errorf("%d node ids requested, more than %d: %w", len(nodeIDs), maxNodes, ErrNodeLimitExceeded)
	}

	if s.dbManager == nil {
		return KnowledgeGraph{}, fmt.Errorf("database manager not initialized")
	}

	// Validate and default levels
	if levels < 1 {
		levels = 1
	}
	if levels > 3 {
		levels = 3
	}

	// Defense in depth: scope the recursive CTE to the caller's tenant so a caller
	// cannot retrieve nodes from another tenant by guessing UUIDs. Required even
	// though node ids are UUIDs — globally unique does not imply authorized.
	tenantID := reqCtx.GetSecurityContext().GetTenantId()
	if tenantID == "" {
		return KnowledgeGraph{}, fmt.Errorf("tenant_id is required")
	}

	// Synth-Pod-as-seed: synth Pods are not in knowledge_graph_node or
	// knowledge_graph_edge, so the CTE can't walk from them. Split the
	// input seeds into (real KG IDs, synth Pod IDs). For each synth
	// Pod, resolve its parent Node + parent Workload upfront, and feed
	// the parents to the CTE as additional seeds — that way the
	// persisted graph around each Pod's parents still expands at full
	// depth. The Pod itself + its Pod→Node / Workload→Pod edges are
	// merged into the result at the end, deduped by ID.
	var realSeeds []string
	var seedSynthPods []*DbNode
	var seedSynthEdges []*DbEdge
	if s.podSynth != nil {
		for _, id := range nodeIDs {
			if !s.podSynth.IsPodSeed(tenantID, id) {
				realSeeds = append(realSeeds, id)
				continue
			}
			pod, parents, synthEdges, synthErr := s.podSynth.NeighborsForPod(tenantID, id)
			if synthErr != nil {
				s.logger.Warn("pod synth seed resolution failed", "node_id", id, "error", synthErr)
				continue
			}
			if pod == nil {
				continue
			}
			seedSynthPods = append(seedSynthPods, pod)
			seedSynthEdges = append(seedSynthEdges, synthEdges...)
			for _, parent := range parents {
				realSeeds = append(realSeeds, parent.ID)
			}
		}
	} else {
		realSeeds = nodeIDs
	}

	s.logger.Info("retrieving multiple nodes and their neighbors from database",
		"tenant_id", tenantID,
		"node_count", len(nodeIDs),
		"real_seed_count", len(realSeeds),
		"synth_seed_count", len(seedSynthPods),
		"levels", levels,
		"node_types_filter", nodeTypes,
		"subgraph", subgraph)

	// If every input seed was a synth Pod with no persisted parent, the
	// CTE has nothing to walk — return just the synth Pods + their
	// edges. Without this short-circuit the CTE would error on an
	// empty seed array.
	if len(realSeeds) == 0 {
		if len(seedSynthPods) == 0 {
			return KnowledgeGraph{}, fmt.Errorf("no nodes found with provided ids")
		}
		accountMappings, mapErr := s.getAccountMappings(tenantID)
		if mapErr != nil {
			s.logger.Warn(msgAccountMappingsFallback, "error", mapErr)
			accountMappings = make(map[string]string)
		}
		return KnowledgeGraph{
			Nodes:       ConvertDbNodesToKgNodesWithAccountNames(seedSynthPods, accountMappings),
			Edges:       ConvertDbEdgesToKgEdges(seedSynthEdges),
			TenantID:    tenantID,
			AccountID:   seedSynthPods[0].CloudAccountID,
			GeneratedAt: time.Now(),
		}, nil
	}

	// Step 1: BFS to discover all node IDs up to N levels (both directions,
	// tenant-scoped, neighbour type filter). Also returns the edges the BFS walked
	// and each node's minimum BFS depth, used by the spanning-tree edge filter when
	// subgraph is false.
	// A seed's SAME_AS twins (self-hosted VM ↔ cloud instance) are the same
	// machine: start from all of them, or a walk from a VM node would stop at its
	// twin and never reach what runs on the machine.
	realSeeds = s.withSameAsTwins(tenantID, realSeeds)
	discoveredNodeIDs, traversedEdgeIDs, nodeMinDepth, err := s.discoverBFS(realSeeds, traverseOptions{
		Direction:        TraverseDirectionBoth,
		Levels:           levels,
		IncludeNodeTypes: nodeTypes,
		TenantID:         tenantID,
	})
	if err != nil {
		return KnowledgeGraph{}, fmt.Errorf("failed to discover neighbor nodes: %w", err)
	}

	if len(discoveredNodeIDs) == 0 && len(seedSynthPods) == 0 {
		return KnowledgeGraph{}, fmt.Errorf("no nodes found with provided ids")
	}
	if maxNodes > 0 && len(discoveredNodeIDs)+len(seedSynthPods) > maxNodes {
		return KnowledgeGraph{}, fmt.Errorf("walk reached %d nodes, more than %d: %w", len(discoveredNodeIDs)+len(seedSynthPods), maxNodes, ErrNodeLimitExceeded)
	}

	// Step 2: Fetch all discovered nodes
	allNodes, err := s.fetchNodesByIDs(tenantID, discoveredNodeIDs)
	if err != nil {
		return KnowledgeGraph{}, fmt.Errorf("failed to fetch nodes: %w", err)
	}

	if len(allNodes) == 0 && len(seedSynthPods) == 0 {
		return KnowledgeGraph{}, fmt.Errorf("no nodes found with provided ids")
	}

	// Step 3: Fetch edges in the requested mode.
	var edges []*DbEdge
	if subgraph {
		// Induced-subgraph mode: every edge whose both endpoints lie in the discovered set.
		edges, err = s.fetchEdgesBetweenNodes(discoveredNodeIDs)
	} else {
		// Spanning-tree mode: only edges the BFS actually walked, then drop edges between
		// nodes at the same BFS depth (siblings) so the result is a layered DAG / forest
		// rooted at the input nodeIDs. Direction is "Both" because the CTE traverses edges
		// regardless of source/destination orientation.
		edges, err = s.fetchEdgesByIDs(traversedEdgeIDs, discoveredNodeIDs, nil)
		if err == nil {
			edges = filterLayeredEdges(edges, nodeMinDepth, TraverseDirectionBoth)
			// With multiple seeds the layered filter yields one tree per seed and drops
			// the edges that connect them (they sit between equal-depth nodes, Δdepth≠1,
			// and at the default depth aren't even walked). Re-add the minimal set of
			// such edges so the selected seeds render as one connected graph instead of
			// disconnected trees. Single-seed selections stay a connected tree → no-op.
			if len(realSeeds) > 1 {
				induced, indErr := s.fetchEdgesBetweenNodes(discoveredNodeIDs)
				if indErr != nil {
					return KnowledgeGraph{}, fmt.Errorf("failed to fetch edges for bridge reconnection: %w", indErr)
				}
				edges = addBridgeEdges(edges, induced)
			}
		}
	}
	if err != nil {
		return KnowledgeGraph{}, fmt.Errorf("failed to fetch edges: %w", err)
	}

	// Synth Pod fan-out. Pod entities are not in knowledge_graph_node, so
	// the recursive CTE cannot reach them — they are leaves. For every
	// discovered Node / Workload, read public.k8s_pods and append Pod
	// nodes + RUNS_ON / MANAGES edges. Honoured only when the caller's
	// nodeTypes filter is empty or explicitly includes Pod.
	if s.podSynth != nil && includesPod(nodeTypes) {
		// Only the explicitly-requested nodeIDs seed the pod fan-out, so
		// expanding a Namespace shows its Workloads/Nodes but not every pod
		// beneath them; the user expands a Workload/Node to see its pods.
		seedSet := make(map[string]struct{}, len(nodeIDs))
		for _, id := range nodeIDs {
			seedSet[id] = struct{}{}
		}
		synthPods, synthEdges := s.fanOutPodsForNodesAndWorkloads(allNodes, seedSet)
		allNodes = append(allNodes, synthPods...)
		edges = append(edges, synthEdges...)
	}

	// Merge synth-Pod-as-seed results. The synth Pod itself never
	// appears in CTE/fanOut output for its own seed lookup (the CTE
	// starts from the parent, fanOut emits the seed Pod alongside its
	// siblings, but only if includesPod(nodeTypes) is true and the
	// parent Node/Workload was reached). Dedup by ID so the seed Pod
	// shows up exactly once regardless of which path discovered it.
	if len(seedSynthPods) > 0 {
		seenNodes := make(map[string]struct{}, len(allNodes))
		for _, n := range allNodes {
			seenNodes[n.ID] = struct{}{}
		}
		for _, pod := range seedSynthPods {
			if _, ok := seenNodes[pod.ID]; !ok {
				allNodes = append(allNodes, pod)
				seenNodes[pod.ID] = struct{}{}
			}
		}
		seenEdges := make(map[string]struct{}, len(edges))
		for _, e := range edges {
			seenEdges[e.ID] = struct{}{}
		}
		for _, e := range seedSynthEdges {
			if _, ok := seenEdges[e.ID]; !ok {
				edges = append(edges, e)
				seenEdges[e.ID] = struct{}{}
			}
		}
	}

	if len(allNodes) == 0 {
		return KnowledgeGraph{}, fmt.Errorf("no nodes found with provided ids")
	}
	if maxNodes > 0 && len(allNodes) > maxNodes {
		return KnowledgeGraph{}, fmt.Errorf("%d nodes with synthesized pods, more than %d: %w", len(allNodes), maxNodes, ErrNodeLimitExceeded)
	}

	// Use first node's cloud_account_id for graph metadata. tenantID is already
	// resolved from the security context above.
	cloudAccountID := allNodes[0].CloudAccountID

	s.logger.Info("successfully retrieved multi-level node neighbors",
		"requested_node_count", len(nodeIDs),
		"levels", levels,
		"subgraph", subgraph,
		"total_nodes", len(allNodes),
		"edges_count", len(edges))

	// Get account mappings for UI display
	accountMappings, err := s.getAccountMappings(tenantID)
	if err != nil {
		s.logger.Warn(msgAccountMappingsFallback, "error", err)
		accountMappings = make(map[string]string)
	}

	// Convert to KnowledgeGraph format with account name conversion for UI
	return KnowledgeGraph{
		Nodes:       ConvertDbNodesToKgNodesWithAccountNames(allNodes, accountMappings),
		Edges:       ConvertDbEdgesToKgEdges(edges),
		TenantID:    tenantID,
		AccountID:   cloudAccountID,
		GeneratedAt: time.Now(),
	}, nil
}

// traverseOptions configures discoverBFS. Empty slice / zero fields disable the
// corresponding filter: no RelationshipTypes ⇒ follow every link; no
// IncludeNodeTypes ⇒ keep every neighbour type; no ExcludeNodeTypes ⇒ skip none;
// empty TenantID ⇒ do not scope hops to a tenant. Direction picks which edges to
// follow (downstream = source→dest, upstream = dest→source, both = either). No
// caller sets both IncludeNodeTypes and ExcludeNodeTypes; the engine supports both.
type traverseOptions struct {
	Direction         TraverseDirection
	Levels            int
	RelationshipTypes []string
	IncludeNodeTypes  []NodeType
	ExcludeNodeTypes  []NodeType
	TenantID          string
	// ExpandSameAsTwins walks on past a host's SAME_AS twin. By default a
	// ComputeInstance reached from another ComputeInstance over SAME_AS (a
	// self-hosted VM and its cloud instance, sources/selfhosted) is shown but
	// not expanded: the twin is the same machine, so its own neighbourhood is
	// not one hop further away, and expanding it would double every host's
	// fan-out. Only sameAsClosure, which collects the twins themselves, sets it.
	ExpandSameAsTwins bool
}

// discoverBFS is the single traversal engine behind every persisted-graph walk:
// GetMultipleNodeNeighbors (direction=Both, include filter, tenant-scoped),
// TraverseDirectional / kg_traverse, and impact analysis (directional, exclude +
// relationship filters). It runs a level-by-level BFS with one global visited set
// (nodeMinDepth): each node is expanded exactly once, so cost is O(edges in the
// k-hop neighbourhood) rather than the O(paths) of a visited-path recursive CTE
// (which re-expands a node once per route that reaches it). Behaviour is entirely
// determined by opts.
//
// Returns:
//   - discoveredIDs: the set of node IDs reached from any seed (seeds + neighbours) —
//     exactly the keys of nodeMinDepth.
//   - traversedEdgeIDs: edge IDs the BFS walked (incl. cross/back edges; the
//     layered-tree filter prunes them to consecutive layers downstream).
//   - nodeMinDepth: minimum hop count from any seed to each discovered node.
func (s *Service) discoverBFS(seeds []string, opts traverseOptions) (discoveredIDs []string, traversedEdgeIDs []string, nodeMinDepth map[string]int, err error) {
	nodeMinDepth = make(map[string]int)
	edgeIDSet := make(map[string]struct{})

	// Depth 0: validate seeds against level/is_active (and tenant when scoped) —
	// the base case. Seeds are never type-filtered; an isolated seed (no edges)
	// still appears. The seed cursor is closed inside the helper before the BFS
	// opens its own per-level queries.
	validSeeds, err := s.fetchTraversalSeeds(seeds, opts.TenantID)
	if err != nil {
		return nil, nil, nil, err
	}
	var frontier []string
	for _, id := range validSeeds {
		if _, ok := nodeMinDepth[id]; !ok {
			nodeMinDepth[id] = 0
			frontier = append(frontier, id)
		}
	}

	// Expand one level at a time (levels <= 3), each a single indexed edge query
	// over the whole current frontier. A node already in nodeMinDepth is never
	// re-expanded — that is what removes the recursive CTE's path explosion.
	// viaUndirected holds the nodes first reached over an undirected edge
	// (CONNECTED_TO): their own undirected edges are not followed, so two
	// servers on one switch do not reach each other through it.
	viaUndirected := map[string]bool{}
	for depth := 0; depth < opts.Levels && len(frontier) > 0; depth++ {
		frontier, err = s.expandFrontier(frontier, depth, opts, nodeMinDepth, edgeIDSet, viaUndirected)
		if err != nil {
			return nil, nil, nil, err
		}
	}

	discoveredIDs = make([]string, 0, len(nodeMinDepth))
	for id := range nodeMinDepth {
		discoveredIDs = append(discoveredIDs, id)
	}
	traversedEdgeIDs = make([]string, 0, len(edgeIDSet))
	for id := range edgeIDSet {
		traversedEdgeIDs = append(traversedEdgeIDs, id)
	}
	return discoveredIDs, traversedEdgeIDs, nodeMinDepth, nil
}

// fetchTraversalSeeds returns the subset of ids that are active Tenant-level nodes —
// the BFS base case. When tenantID is non-empty the seeds are also scoped to that
// tenant (defense in depth against cross-tenant UUID guessing on the neighbours
// path). Closes its cursor via defer before returning, so the seed connection is
// released before the BFS loop opens its own per-level queries.
func (s *Service) fetchTraversalSeeds(ids []string, tenantID string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	query := `
		SELECT id::text FROM knowledge_graph_node
		WHERE id = ANY($1::uuid[]) AND level = 'Tenant' AND is_active = true`
	args := []interface{}{pq.Array(ids)}
	if tenantID != "" {
		query += " AND tenant_id = $2"
		args = append(args, tenantID)
	}
	rows, err := s.dbManager.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("seed validation query failed: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	var seeds []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("failed to scan seed row: %w", err)
		}
		seeds = append(seeds, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating seed rows: %w", err)
	}
	return seeds, nil
}

// expandFrontier runs one BFS level for discoverBFS: it fetches every active
// Tenant-level edge incident to a frontier node in the requested direction, records
// each walked edge, and returns the neighbours newly discovered at depth+1
// (registering them in nodeMinDepth). The endpoint node is joined and status-checked
// (active Tenant-level): an active edge can point at a tombstoned node, so this
// filter is load-bearing. Optional per-hop filters: tenant (when opts.TenantID set),
// relationship type, and include/exclude node type — the far endpoint is filtered,
// seeds are not. The walked edge is recorded even when the far endpoint was already
// visited (cross/back edges), matching the previous CTE's walked-edge set;
// filterLayeredEdges prunes it to consecutive layers downstream.
func (s *Service) expandFrontier(frontier []string, depth int, opts traverseOptions, nodeMinDepth map[string]int, edgeIDSet map[string]struct{}, viaUndirected map[string]bool) ([]string, error) {
	// Direction-specific incidence predicate + projection of the far endpoint.
	// $1 is always the frontier array. A directional walk also follows an
	// undirected edge (CONNECTED_TO) from its other end; $2 lists those types.
	var incidence, otherEnd, nearEnd string
	args := []interface{}{pq.Array(frontier)}
	argIdx := 2
	switch opts.Direction {
	case TraverseDirectionDownstream:
		incidence = "(e.source_node_id = ANY($1::uuid[]) OR (e.relationship_type = ANY($2::text[]) AND e.destination_node_id = ANY($1::uuid[])))"
		otherEnd = "CASE WHEN e.source_node_id = ANY($1::uuid[]) THEN e.destination_node_id ELSE e.source_node_id END"
		nearEnd = "CASE WHEN e.source_node_id = ANY($1::uuid[]) THEN e.source_node_id ELSE e.destination_node_id END"
		args = append(args, pq.Array(undirectedRelationshipTypes))
		argIdx++
	case TraverseDirectionUpstream:
		incidence = "(e.destination_node_id = ANY($1::uuid[]) OR (e.relationship_type = ANY($2::text[]) AND e.source_node_id = ANY($1::uuid[])))"
		otherEnd = "CASE WHEN e.destination_node_id = ANY($1::uuid[]) THEN e.source_node_id ELSE e.destination_node_id END"
		nearEnd = "CASE WHEN e.destination_node_id = ANY($1::uuid[]) THEN e.destination_node_id ELSE e.source_node_id END"
		args = append(args, pq.Array(undirectedRelationshipTypes))
		argIdx++
	default: // TraverseDirectionBoth
		incidence = "(e.source_node_id = ANY($1::uuid[]) OR e.destination_node_id = ANY($1::uuid[]))"
		otherEnd = "CASE WHEN e.source_node_id = ANY($1::uuid[]) THEN e.destination_node_id ELSE e.source_node_id END"
		nearEnd = "CASE WHEN e.source_node_id = ANY($1::uuid[]) THEN e.source_node_id ELSE e.destination_node_id END"
	}

	// twin_leaf marks a far endpoint reached over a host-twin SAME_AS: both ends
	// are ComputeInstance. Identity SAME_AS (GitHubUser -> NudgebeeUser) joins
	// user nodes, so it never matches and keeps expanding.
	twinLeaf := "false"
	if !opts.ExpandSameAsTwins {
		twinLeaf = fmt.Sprintf(`(e.relationship_type = '%s' AND n.node_type = '%s'
			AND EXISTS (SELECT 1 FROM knowledge_graph_node nn WHERE nn.id = %s AND nn.node_type = '%s'))`,
			RelationshipSameAs, NodeTypeComputeInstance, nearEnd, NodeTypeComputeInstance)
	}

	var clauses []string
	// One hop of an undirected link: a frontier node reached over one does not
	// follow another, in either stored direction.
	var blocked []string
	for _, id := range frontier {
		if viaUndirected[id] {
			blocked = append(blocked, id)
		}
	}
	if len(blocked) > 0 {
		clauses = append(clauses, fmt.Sprintf("NOT (e.relationship_type = ANY($%d::text[]) AND (%s) = ANY($%d::uuid[]))", argIdx, nearEnd, argIdx+1))
		args = append(args, pq.Array(undirectedRelationshipTypes), pq.Array(blocked))
		argIdx += 2
	}
	if opts.TenantID != "" {
		clauses = append(clauses, fmt.Sprintf("e.tenant_id = $%d AND n.tenant_id = $%d", argIdx, argIdx))
		args = append(args, opts.TenantID)
		argIdx++
	}
	if len(opts.RelationshipTypes) > 0 {
		clauses = append(clauses, fmt.Sprintf("e.relationship_type = ANY($%d::text[])", argIdx))
		args = append(args, pq.Array(opts.RelationshipTypes))
		argIdx++
	}
	if len(opts.IncludeNodeTypes) > 0 {
		clauses = append(clauses, fmt.Sprintf("n.node_type = ANY($%d::text[])", argIdx))
		args = append(args, pq.Array(nodeTypesToStrings(opts.IncludeNodeTypes)))
		argIdx++
	}
	if len(opts.ExcludeNodeTypes) > 0 {
		clauses = append(clauses, fmt.Sprintf("NOT n.node_type = ANY($%d::text[])", argIdx))
		args = append(args, pq.Array(nodeTypesToStrings(opts.ExcludeNodeTypes)))
		argIdx++
	}
	_ = argIdx // keep the counter advanced for whatever clause is appended next
	extra := ""
	if len(clauses) > 0 {
		extra = " AND " + strings.Join(clauses, " AND ")
	}

	query := fmt.Sprintf(`
		SELECT e.id::text, (%s)::text AS other_id, %s AS twin_leaf, e.relationship_type
		FROM knowledge_graph_edge e
		JOIN knowledge_graph_node n ON n.id = %s
		WHERE %s
		  AND e.level = 'Tenant' AND e.is_active = true
		  AND n.level = 'Tenant' AND n.is_active = true%s`, otherEnd, twinLeaf, otherEnd, incidence, extra)

	rows, err := s.dbManager.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("frontier expansion query failed at depth %d: %w", depth, err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	type frontierRow struct {
		edgeID, otherID string
		twinLeaf        bool
		undirected      bool
	}
	var buffered []frontierRow
	for rows.Next() {
		var r frontierRow
		var relationship string
		if scanErr := rows.Scan(&r.edgeID, &r.otherID, &r.twinLeaf, &relationship); scanErr != nil {
			return nil, fmt.Errorf("failed to scan frontier row at depth %d: %w", depth, scanErr)
		}
		r.undirected = IsUndirectedRelationship(RelationshipType(relationship))
		buffered = append(buffered, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating frontier rows at depth %d: %w", depth, err)
	}

	// Passes so row order cannot decide how a node is expanded: a node
	// reachable at this level over a real edge is registered by it first —
	// before an undirected edge (which would stop it following undirected
	// edges) and before a twin SAME_AS (which would stop it expanding at all).
	// Twins are registered (and their edge recorded) but never queued.
	var next []string
	passes := []struct{ twinLeaf, undirected bool }{{false, false}, {false, true}, {true, false}, {true, true}}
	for _, pass := range passes {
		for _, r := range buffered {
			if r.twinLeaf != pass.twinLeaf || r.undirected != pass.undirected {
				continue
			}
			edgeIDSet[r.edgeID] = struct{}{}
			if _, seen := nodeMinDepth[r.otherID]; !seen {
				nodeMinDepth[r.otherID] = depth + 1
				if r.undirected {
					viaUndirected[r.otherID] = true
				}
				if !pass.twinLeaf {
					next = append(next, r.otherID)
				}
			}
		}
	}
	return next, nil
}

// nodeTypesToStrings converts a NodeType slice to the []string form pq.Array needs.
func nodeTypesToStrings(types []NodeType) []string {
	out := make([]string, len(types))
	for i, nt := range types {
		out[i] = string(nt)
	}
	return out
}

// fetchNodesByIDs retrieves node details for a list of node IDs of tenantID.
// Node ids are global, so an id from another tenant is simply not found; an
// empty tenantID finds nothing.
func (s *Service) fetchNodesByIDs(tenantID string, nodeIDs []string) ([]*DbNode, error) {
	if len(nodeIDs) == 0 || tenantID == "" {
		return []*DbNode{}, nil
	}

	query := `
		SELECT id, created_at, updated_at, properties, labels, query_attributes,
			   cloud_account_id, tenant_id, unique_key, node_type, level, COALESCE(source, ''),
			   COALESCE(specific_type, ''), ontology_attributes
		FROM knowledge_graph_node
		WHERE id = ANY($1::uuid[])
		  AND tenant_id = $2::uuid
		  AND level = 'Tenant'
		  AND is_active = true
	`

	rows, err := s.dbManager.Query(query, pq.Array(nodeIDs), tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to query nodes: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	var nodes []*DbNode
	for rows.Next() {
		node := &DbNode{}
		var propertiesJSON, labelsJSON, queryAttributesJSON, ontologyAttributesJSON []byte

		err := rows.Scan(
			&node.ID,
			&node.CreatedAt,
			&node.UpdatedAt,
			&propertiesJSON,
			&labelsJSON,
			&queryAttributesJSON,
			&node.CloudAccountID,
			&node.TenantID,
			&node.UniqueKey,
			&node.NodeType,
			&node.Level,
			&node.Source,
			&node.SpecificType,
			&ontologyAttributesJSON,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan node: %w", err)
		}

		// Parse JSON fields
		if err := json.Unmarshal(propertiesJSON, &node.Properties); err != nil {
			return nil, fmt.Errorf("failed to unmarshal properties: %w", err)
		}
		if err := json.Unmarshal(labelsJSON, &node.Labels); err != nil {
			return nil, fmt.Errorf("failed to unmarshal labels: %w", err)
		}
		if err := json.Unmarshal(queryAttributesJSON, &node.QueryAttributes); err != nil {
			return nil, fmt.Errorf("failed to unmarshal query_attributes: %w", err)
		}
		if err := json.Unmarshal(ontologyAttributesJSON, &node.OntologyAttributes); err != nil {
			return nil, fmt.Errorf("failed to unmarshal ontology_attributes: %w", err)
		}

		nodes = append(nodes, node)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating node rows: %w", err)
	}

	return nodes, nil
}

// fetchEdgesBetweenNodes retrieves all edges where both source and destination are in the node set
func (s *Service) fetchEdgesBetweenNodes(nodeIDs []string) ([]*DbEdge, error) {
	if len(nodeIDs) == 0 {
		return []*DbEdge{}, nil
	}

	query := `
		SELECT id, created_at, updated_at, relationship_type, properties,
			   cloud_account_id, tenant_id, source_node_id, destination_node_id, level
		FROM knowledge_graph_edge
		WHERE source_node_id = ANY($1::uuid[])
		  AND destination_node_id = ANY($1::uuid[])
		  AND level = 'Tenant'
		  AND is_active = true
		ORDER BY created_at DESC
	`

	rows, err := s.dbManager.Query(query, pq.Array(nodeIDs))
	if err != nil {
		return nil, fmt.Errorf("failed to query edges: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	var edges []*DbEdge
	for rows.Next() {
		edge := &DbEdge{}
		var propertiesJSON []byte
		var relationshipType string

		err := rows.Scan(
			&edge.ID,
			&edge.CreatedAt,
			&edge.UpdatedAt,
			&relationshipType,
			&propertiesJSON,
			&edge.CloudAccountID,
			&edge.TenantID,
			&edge.SourceNodeID,
			&edge.DestinationNodeID,
			&edge.Level,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan edge: %w", err)
		}

		if err := json.Unmarshal(propertiesJSON, &edge.Properties); err != nil {
			return nil, fmt.Errorf("failed to unmarshal edge properties: %w", err)
		}

		edge.RelationshipType = RelationshipType(relationshipType)
		edges = append(edges, edge)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating edge rows: %w", err)
	}

	return edges, nil
}

// fetchEdgeByID retrieves a single edge of tenantID by its ID; an empty
// tenantID finds nothing.
func (s *Service) fetchEdgeByID(tenantID, edgeID string) (*DbEdge, error) {
	if tenantID == "" {
		return nil, nil
	}
	query := `
		SELECT id, created_at, updated_at, relationship_type, properties,
			   cloud_account_id, tenant_id, source_node_id, destination_node_id, level,
			   COALESCE(source, '')
		FROM knowledge_graph_edge
		WHERE id = $1 AND tenant_id = $2::uuid AND level = 'Tenant' AND is_active = true
	`
	rows, err := s.dbManager.Query(query, edgeID, tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to query edge: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	if rows.Next() {
		edge := &DbEdge{}
		var propertiesJSON []byte
		var relationshipType string
		err := rows.Scan(
			&edge.ID, &edge.CreatedAt, &edge.UpdatedAt,
			&relationshipType, &propertiesJSON,
			&edge.CloudAccountID, &edge.TenantID,
			&edge.SourceNodeID, &edge.DestinationNodeID, &edge.Level,
			&edge.Source,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan edge: %w", err)
		}
		if err := json.Unmarshal(propertiesJSON, &edge.Properties); err != nil {
			return nil, fmt.Errorf("failed to unmarshal edge properties: %w", err)
		}
		edge.RelationshipType = RelationshipType(relationshipType)
		return edge, nil
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating edge rows: %w", err)
	}
	return nil, nil
}

// GetNodeByID retrieves a single KgNode by its ID with account name applied to unique_key
func (s *Service) GetNodeByID(nodeID string) (*KgNode, error) {
	if s.ctx == nil || s.ctx.GetSecurityContext() == nil {
		return nil, nil
	}
	nodes, err := s.fetchNodesByIDs(s.ctx.GetSecurityContext().GetTenantId(), []string{nodeID})
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		// Fall through to synthesizer: synth Pod IDs are not in
		// knowledge_graph_node. Scope to the caller's tenant for the
		// same reason GetMultipleNodeNeighbors does — globally-unique
		// UUIDs don't imply authorisation.
		if s.podSynth != nil && s.ctx != nil {
			tenantID := s.ctx.GetSecurityContext().GetTenantId()
			if tenantID != "" {
				pod, synthErr := s.podSynth.PodByID(tenantID, nodeID)
				if synthErr != nil {
					return nil, synthErr
				}
				if pod != nil {
					accountMappings, mapErr := s.getAccountMappings(pod.TenantID)
					if mapErr != nil {
						s.logger.Warn("failed to get account mappings", "error", mapErr)
						accountMappings = make(map[string]string)
					}
					kgNodes := ConvertDbNodesToKgNodesWithAccountNames([]*DbNode{pod}, accountMappings)
					return &kgNodes[0], nil
				}
			}
		}
		return nil, nil
	}
	accountMappings, err := s.getAccountMappings(nodes[0].TenantID)
	if err != nil {
		s.logger.Warn("failed to get account mappings", "error", err)
		accountMappings = make(map[string]string)
	}
	kgNodes := ConvertDbNodesToKgNodesWithAccountNames(nodes, accountMappings)
	return &kgNodes[0], nil
}

// GetEdgeByID retrieves a single KgEdge by its ID
func (s *Service) GetEdgeByID(edgeID string) (*KgEdge, error) {
	return s.GetEdgeByIDWithEndpoints(edgeID, "", "")
}

// GetEdgeByIDWithEndpoints retrieves a single KgEdge by its ID, falling back to
// the pod synthesizer when the ID names an edge that is built at read time
// rather than stored (#41504).
//
// Why the endpoints: a synth edge's ID is GenerateEdgeID(src, dst, rel) — a
// uuid5 — so unlike a synth Pod's ID (which *is* its k8s_pods.cloud_resource_id,
// hence GetNodeByID's fallback needs nothing extra) it carries no way back to
// the pod it was built from. The endpoint IDs the caller already holds supply
// that. They are hints only: the edge returned is one the synthesizer itself
// produced with this ID, so endpoints that don't belong together yield the same
// nil as before rather than a fabricated edge.
func (s *Service) GetEdgeByIDWithEndpoints(edgeID, sourceNodeID, destNodeID string) (*KgEdge, error) {
	if s.ctx == nil || s.ctx.GetSecurityContext() == nil {
		return nil, nil
	}
	dbEdge, err := s.fetchEdgeByID(s.ctx.GetSecurityContext().GetTenantId(), edgeID)
	if err != nil {
		return nil, err
	}
	if dbEdge == nil {
		return s.synthEdgeByID(edgeID, sourceNodeID, destNodeID)
	}
	kgEdge := ConvertDbEdgeToKgEdge(dbEdge)
	// Edge Details shows this as the edge's origin; an edge rewritten by a resource
	// patch carries it only here, not in properties.contributing_sources (#40706).
	kgEdge.Source = dbEdge.Source
	return &kgEdge, nil
}

// synthEdgeByID resolves an edge the pod synthesizer builds at read time:
// Workload→Pod MANAGES and Pod→Node RUNS_ON. Scoped to the caller's tenant for
// the same reason GetNodeByID's fallback is — a globally unique UUID doesn't
// imply authorisation.
func (s *Service) synthEdgeByID(edgeID, sourceNodeID, destNodeID string) (*KgEdge, error) {
	if s.podSynth == nil || s.ctx == nil || edgeID == "" {
		return nil, nil
	}
	secCtx := s.ctx.GetSecurityContext()
	if secCtx == nil {
		return nil, nil
	}
	tenantID := secCtx.GetTenantId()
	if tenantID == "" {
		return nil, nil
	}
	// A synth edge has the Pod at exactly one end — the destination for MANAGES,
	// the source for RUNS_ON — so both are tried and the non-pod end resolves to
	// nothing. NeighborsForPod returns both of a pod's edges, so matching on ID
	// is enough to pick the one asked for.
	for _, podID := range []string{destNodeID, sourceNodeID} {
		if podID == "" {
			continue
		}
		_, _, edges, err := s.podSynth.NeighborsForPod(tenantID, podID)
		if err != nil {
			return nil, err
		}
		for _, edge := range edges {
			if edge.ID != edgeID {
				continue
			}
			kgEdge := ConvertDbEdgeToKgEdge(edge)
			kgEdge.Source = edge.Source
			return &kgEdge, nil
		}
	}
	return nil, nil
}

// FilterOptions represents available filter options for the UI
// This includes account IDs, node types, and available label/attribute keys (but not their values)
// FilterOptions is the columnar ("v2") filter-options payload. It replaced the
// earlier four per-node maps (node_id_map / node_cluster_map / node_specific_type_map /
// node_account_map) and the flat node_types list to shrink the wire + JSONB-cache size
// ~60%: each unique_key is shipped once (was 3x) and low-cardinality values
// (account/specific_type/cluster) are dictionary-encoded to small integer indices. The
// frontend decodes the columns back into the maps it already uses in one O(N) pass.
type FilterOptions struct {
	AccountIDs    []string `json:"account_ids"`    // Distinct cloud account IDs (the account dictionary)
	LabelKeys     []string `json:"label_keys"`     // Available label keys
	AttributeKeys []string `json:"attribute_keys"` // Available attribute keys

	// NodeTypes maps each node_type to its distinct specific_types (empty list => no
	// breakdown). Its keys are the full node-type list (replaces the former flat
	// node_types array + specific_types_by_node_type map).
	NodeTypes map[string][]string `json:"node_types"`

	// Per-node columns, index-aligned, length = NodeCount.
	NodeKeys            []string `json:"node_keys"`              // unique_key (account-name rewritten for display)
	NodeIDs             []string `json:"node_ids"`               // node id
	NodeAccountIdx      []int    `json:"node_account_idx"`       // index into AccountIDs (-1 = none)
	NodeSpecificTypeIdx []int    `json:"node_specific_type_idx"` // index into SpecificTypeDict (-1 = none)
	NodeClusterIdx      []int    `json:"node_cluster_idx"`       // index into ClusterDict (-1 = none)
	NodeBucketIdx       []int    `json:"node_bucket_idx"`        // index into FilterBuckets (each node's own bucket; for Option-B scoping)
	SpecificTypeDict    []string `json:"specific_type_dict"`     // dictionary for NodeSpecificTypeIdx
	ClusterDict         []string `json:"cluster_dict"`           // dictionary for NodeClusterIdx

	// Sparse human label for nodes whose unique key is a stable identifier rather
	// than a readable name — UserAccount nodes, keyed on the login / external user
	// id (see sources.BaseSource.GenerateUniqueKey). Without it the Node dropdown,
	// whose label is the key's name segment, would show "mangglesh1653", or a
	// PagerDuty id like "PA1B2C3", with no human name anywhere on the row.
	//
	// Sparse (index + value) rather than a full per-node column, and deliberately
	// not dictionary-encoded: display names are high-cardinality, so a dict would
	// not compress them, and only identity nodes carry one — the payload cost is
	// per user node, not per node. DisplayNameNodeIdx indexes into the per-node
	// columns above and DisplayNames is aligned to it; indices rather than unique
	// keys, so the column survives the account-name rewrite applied to NodeKeys.
	DisplayNameNodeIdx []int    `json:"display_name_node_idx"`
	DisplayNames       []string `json:"display_names"`

	// Option B — label/attribute key -> covered filterBuckets, for offline dropdown scoping.
	// FilterBuckets entries are [account_idx, node_type_idx, specific_type_idx] (indices into
	// AccountIDs / sorted(keys(NodeTypes)) / SpecificTypeDict; -1 = none). LabelKeyBuckets
	// and AttributeKeyBuckets are aligned to LabelKeys / AttributeKeys.
	FilterBuckets       [][3]int `json:"filter_buckets"`
	LabelKeyBuckets     [][]int  `json:"label_key_buckets"`
	AttributeKeyBuckets [][]int  `json:"attribute_key_buckets"`

	LastSyncTime *time.Time `json:"last_sync_time,omitempty"` // Last sync time from tenant filters
	NodeCount    int        `json:"node_count"`               // Total number of nodes
}

// FilterValuesRequest represents a request to get values for a specific filter key
type FilterValuesRequest struct {
	FilterType string `json:"filter_type"` // "label" or "attribute"
	FilterKey  string `json:"filter_key"`  // The key to get values for
}

// FilterValuesResponse represents the response with values for a specific filter key
type FilterValuesResponse struct {
	FilterType string   `json:"filter_type"` // "label" or "attribute"
	FilterKey  string   `json:"filter_key"`  // The key
	Values     []string `json:"values"`      // Available values for this key
	// ValueProviders maps each value to the providers (the unique_key's first
	// segment: aws, gcp, azure, k8s, ...) of the nodes holding it, so the UI can
	// tell apart values that differ by a character but not by meaning, e.g. GCP
	// us-east1 and AWS us-east-1.
	ValueProviders map[string][]string `json:"value_providers"`
}

// excludeFilterKey returns a shallow copy of filters with the given key removed
// from the maps/slices of the matching filter type. This is used when fetching
// the candidate values for a key the user is editing: keeping that key's own
// equality/existence filter would restrict the result to the already-selected
// value, hiding the alternatives the dropdown is meant to offer.
// The original filters value is left untouched.
func excludeFilterKey(filters *GraphFilters, filterType, filterKey string) *GraphFilters {
	if filters == nil {
		return nil
	}
	out := *filters // shallow copy; maps/slices replaced below where needed
	switch filterType {
	case "label":
		out.Labels = removeMapKey(out.Labels, filterKey)
		out.LabelKeys = removeStringValue(out.LabelKeys, filterKey)
	case "attribute":
		out.Attributes = removeMapKey(out.Attributes, filterKey)
		out.AttributeKeys = removeStringValue(out.AttributeKeys, filterKey)
	}
	return &out
}

// removeMapKey returns a copy of m without target. Returns the input unchanged
// when target is absent to avoid needless allocation.
func removeMapKey(m map[string]string, target string) map[string]string {
	if _, ok := m[target]; !ok {
		return m
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if k != target {
			out[k] = v
		}
	}
	return out
}

// removeStringValue returns a new slice with all occurrences of target removed.
// Returns the input unchanged when target is absent to avoid needless allocation.
func removeStringValue(in []string, target string) []string {
	found := false
	for _, v := range in {
		if v == target {
			found = true
			break
		}
	}
	if !found {
		return in
	}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v != target {
			out = append(out, v)
		}
	}
	return out
}

// nodeTypeFilterSQL builds the node-type predicate shared by every filtered node query.
// node_types and specific_types come from one multi-select in the UI: a fully-selected
// group is sent as its node_type, a partly-selected one as its specific_types. They are
// alternatives, so a node matches when it is in EITHER list. ANDing them returned nothing
// for any full group picked alongside a leaf of another group (#41502).
// Returns the parenthesised clause (no leading AND), its args, and the next placeholder index.
func nodeTypeFilterSQL(nodeTypes []NodeType, specificTypes []string, argCounter int) (string, []interface{}, int) {
	var conds []string
	var args []interface{}
	for _, nt := range nodeTypes {
		conds = append(conds, fmt.Sprintf("node_type = $%d", argCounter))
		args = append(args, string(nt))
		argCounter++
	}
	if len(specificTypes) > 0 {
		conds = append(conds, fmt.Sprintf("specific_type = ANY($%d::text[])", argCounter))
		args = append(args, pq.Array(specificTypes))
		argCounter++
	}
	if len(conds) == 0 {
		return "", nil, argCounter
	}
	return "(" + strings.Join(conds, " OR ") + ")", args, argCounter
}

// matchesTypeFilter is the in-memory twin of nodeTypeFilterSQL: true when no type filter is
// set, or the node's node_type or specific_type is in its list.
func matchesTypeFilter(node *DbNode, nodeTypes []NodeType, specificTypes []string) bool {
	if len(nodeTypes) == 0 && len(specificTypes) == 0 {
		return true
	}
	return slices.Contains(nodeTypes, node.NodeType) || slices.Contains(specificTypes, node.SpecificType)
}

// buildNodeFilterSQL builds SQL WHERE additions and args for graph filters.
// startArgCounter is the next $N placeholder index; the caller already has (startArgCounter-1) args.
// Returns ("", nil, nil) when no filters are active.
func buildNodeFilterSQL(filters *GraphFilters, nodeIDs []string, startArgCounter int) (string, []interface{}, error) {
	var sqlParts []string
	var args []interface{}
	argCounter := startArgCounter

	if len(nodeIDs) > 0 {
		sqlParts = append(sqlParts, fmt.Sprintf("id = ANY($%d::uuid[])", argCounter))
		args = append(args, pq.Array(nodeIDs))
		argCounter++
	}

	if filters != nil {
		if len(filters.AccountIDs) > 0 {
			placeholders := make([]string, len(filters.AccountIDs))
			for i, id := range filters.AccountIDs {
				placeholders[i] = fmt.Sprintf("$%d", argCounter)
				args = append(args, id)
				argCounter++
			}
			sqlParts = append(sqlParts, fmt.Sprintf("cloud_account_id IN (%s)", strings.Join(placeholders, ",")))
		}

		if typeSQL, typeArgs, next := nodeTypeFilterSQL(filters.NodeTypes, filters.SpecificTypes, argCounter); typeSQL != "" {
			sqlParts = append(sqlParts, typeSQL)
			args = append(args, typeArgs...)
			argCounter = next
		}

		for key, value := range filters.Labels {
			filterJSON, err := marshalSingleKeyValue(key, value)
			if err != nil {
				return "", nil, fmt.Errorf("failed to marshal label filter %q: %w", key, err)
			}
			sqlParts = append(sqlParts, fmt.Sprintf("labels @> $%d::jsonb", argCounter))
			args = append(args, filterJSON)
			argCounter++
		}
		for _, key := range filters.LabelKeys {
			sqlParts = append(sqlParts, fmt.Sprintf("jsonb_exists(labels, $%d)", argCounter))
			args = append(args, key)
			argCounter++
		}
		for key, value := range filters.Attributes {
			part, partArgs, err := jsonbContainsVariants("query_attributes", key, value, argCounter)
			if err != nil {
				return "", nil, fmt.Errorf("failed to marshal attribute filter %q: %w", key, err)
			}
			sqlParts = append(sqlParts, part)
			args = append(args, partArgs...)
			argCounter += len(partArgs)
		}
		for _, key := range filters.AttributeKeys {
			sqlParts = append(sqlParts, fmt.Sprintf("jsonb_exists(query_attributes, $%d)", argCounter))
			args = append(args, key)
			argCounter++
		}
		for key, value := range filters.OntologyAttributes {
			part, partArgs, err := jsonbContainsVariants("ontology_attributes", key, value, argCounter)
			if err != nil {
				return "", nil, fmt.Errorf("failed to marshal ontology attribute filter %q: %w", key, err)
			}
			sqlParts = append(sqlParts, part)
			args = append(args, partArgs...)
			argCounter += len(partArgs)
		}
		for _, key := range filters.OntologyAttributeKeys {
			sqlParts = append(sqlParts, fmt.Sprintf("jsonb_exists(ontology_attributes, $%d)", argCounter))
			args = append(args, key)
			argCounter++
		}
	}

	if len(sqlParts) == 0 {
		return "", nil, nil
	}
	return " AND " + strings.Join(sqlParts, " AND "), args, nil
}

// GetFilterOptions retrieves available filter options for a tenant: account IDs,
// node types, label/attribute keys, and the unique_key -> id map used by the node
// picker.
//
// The unfiltered call (the dropdown's initial load) is served from the per-tenant
// filter-options cache, which is refreshed at the end of each KG build — so it is
// never staler than the graph itself. Filtered calls, and unfiltered cache misses,
// fall through to a live computation.
func (s *Service) GetFilterOptions(tenantID string, filters *GraphFilters, nodeIDs []string) (*FilterOptions, error) {
	if s.dbManager == nil {
		return nil, fmt.Errorf("database manager not initialized")
	}

	unfiltered := filters == nil && len(nodeIDs) == 0
	if unfiltered {
		if cached, ok := s.readFilterOptionsCache(tenantID); ok {
			return cached, nil
		}
	}

	opts, err := s.computeFilterOptions(tenantID, filters, nodeIDs)
	if err != nil {
		return nil, err
	}

	// Populate the cache on an unfiltered miss (e.g. the first read after a deploy,
	// before the next build refreshes it) so subsequent reads are fast. Best-effort.
	if unfiltered {
		s.writeFilterOptionsCache(tenantID, opts)
	}
	return opts, nil
}

// filterOptionsConcurrency caps how many of computeFilterOptions' queries run at
// once, and so how much of the connection pool (20 per pod) one call can hold.
const filterOptionsConcurrency = 4

// filterKeyCovRow is one distinct (label|attribute key, node_type, specific_type, account)
// combination, collected to build Option-B per-key bucket coverage.
type filterKeyCovRow struct {
	key          string
	nodeType     string
	specificType sql.NullString
	account      sql.NullString
}

// scanFilterKeyCoverage runs a `SELECT DISTINCT jsonb_object_keys(col), node_type,
// specific_type, cloud_account_id` query and appends each row to dst.
func (s *Service) scanFilterKeyCoverage(query, tenantID string, filterArgs []interface{}, dst *[]filterKeyCovRow) error {
	rows, err := s.dbManager.Query(query, append([]interface{}{tenantID}, filterArgs...)...)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			s.logger.Error("failed to close filter-key coverage rows", "error", closeErr)
		}
	}()
	for rows.Next() {
		var r filterKeyCovRow
		if err := rows.Scan(&r.key, &r.nodeType, &r.specificType, &r.account); err != nil {
			return err
		}
		*dst = append(*dst, r)
	}
	return rows.Err()
}

// computeFilterOptions runs the live queries that assemble a FilterOptions payload.
// GetFilterOptions serves the unfiltered case from cache; this is the source of
// truth behind both that cache and every filtered call.
func (s *Service) computeFilterOptions(tenantID string, filters *GraphFilters, nodeIDs []string) (*FilterOptions, error) {
	s.logger.Info("computing filter options", "tenant_id", tenantID)

	filterSQL, filterArgs, err := buildNodeFilterSQL(filters, nodeIDs, 2)
	if err != nil {
		return nil, fmt.Errorf("failed to build node filter SQL: %w", err)
	}

	// The data sources below are independent, so fetch them concurrently and join
	// at g.Wait(). Each goroutine writes a distinct variable (no shared mutable
	// state), and the pool (MaxOpenConns=20) comfortably absorbs the ~6 connections.
	// getAccountMappings and last_sync are best-effort: they log and fall back rather
	// than failing the whole call, preserving the previous sequential behaviour.
	var (
		accountIDs              = make([]string, 0)
		nodeTypes               = make([]string, 0)
		specificTypesByNodeType = make(map[string][]string)
		labelKeys               = make([]string, 0)
		attributeKeys           = make([]string, 0)
		nodeIDMap               = make(map[string]string)
		nodeClusterMap          = make(map[string]string)
		nodeSpecificTypeMap     = make(map[string]string)
		nodeDisplayNameMap      = make(map[string]string)
		nodeAccountMap          = make(map[string]string)
		accountMappings         map[string]string
		lastSyncTime            *time.Time
		// Option B: raw (key, node_type, specific_type, account) rows for each label /
		// attribute key, mapped to bucket ids after columnarization below.
		labelCov []filterKeyCovRow
		attrCov  []filterKeyCovRow
	)

	// scanColumn runs a single-column DISTINCT query and appends each row to dst. A
	// fresh args slice is built per call, so concurrent callers share no mutable state.
	scanColumn := func(query string, dst *[]string) error {
		rows, err := s.dbManager.Query(query, append([]interface{}{tenantID}, filterArgs...)...)
		if err != nil {
			return err
		}
		defer func() {
			if closeErr := rows.Close(); closeErr != nil {
				s.logger.Error("failed to close filter-option rows", "error", closeErr)
			}
		}()
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				return err
			}
			*dst = append(*dst, v)
		}
		return rows.Err()
	}

	// Cap how much of the pool one call can take. The comment above puts this at
	// roughly 6 connections, which is fine on its own but not once several callers
	// overlap: the pool is 20 per pod, so four concurrent calls are enough to ask
	// for every connection at once (see #34973).
	var g errgroup.Group
	g.SetLimit(filterOptionsConcurrency)

	g.Go(func() error {
		q := `SELECT DISTINCT cloud_account_id FROM knowledge_graph_node
			WHERE tenant_id = $1 AND cloud_account_id IS NOT NULL AND level = 'Tenant' AND is_active = true` + filterSQL + ` ORDER BY cloud_account_id`
		if err := scanColumn(q, &accountIDs); err != nil {
			return fmt.Errorf("failed to query account IDs: %w", err)
		}
		return nil
	})

	g.Go(func() error {
		q := `SELECT DISTINCT node_type FROM knowledge_graph_node
			WHERE tenant_id = $1 AND level = 'Tenant' AND is_active = true
			AND (NOT jsonb_exists(properties, 'inferred') OR properties->>'inferred' = 'false')` + filterSQL + ` ORDER BY node_type`
		if err := scanColumn(q, &nodeTypes); err != nil {
			return fmt.Errorf("failed to query node types: %w", err)
		}
		return nil
	})

	// specificTypesByNodeType is exclusively written by this goroutine (no shared
	// mutable state with the others), matching the pattern the rest of this function
	// already relies on for concurrent safety.
	g.Go(func() error {
		q := `SELECT DISTINCT node_type, specific_type FROM knowledge_graph_node
			WHERE tenant_id = $1 AND level = 'Tenant' AND is_active = true AND specific_type IS NOT NULL
			AND (NOT jsonb_exists(properties, 'inferred') OR properties->>'inferred' = 'false')` + filterSQL + ` ORDER BY node_type, specific_type`
		rows, err := s.dbManager.Query(q, append([]interface{}{tenantID}, filterArgs...)...)
		if err != nil {
			return fmt.Errorf("failed to query specific types: %w", err)
		}
		defer func() {
			if closeErr := rows.Close(); closeErr != nil {
				s.logger.Error("failed to close specific-type rows", "error", closeErr)
			}
		}()
		for rows.Next() {
			var nodeType, specificType string
			if err := rows.Scan(&nodeType, &specificType); err != nil {
				return fmt.Errorf("failed to scan specific type row: %w", err)
			}
			specificTypesByNodeType[nodeType] = append(specificTypesByNodeType[nodeType], specificType)
		}
		return rows.Err()
	})

	// label_keys / attribute_keys exclude inferred nodes so the global lists share the
	// exact population behind the node columns and the Option-B bucket coverage — this
	// keeps the client-side label/attr scoping byte-for-byte identical to a live query.
	g.Go(func() error {
		q := `SELECT DISTINCT jsonb_object_keys(labels) AS label_key FROM knowledge_graph_node
			WHERE tenant_id = $1 AND labels != '{}'::jsonb AND level = 'Tenant' AND is_active = true
			AND (NOT jsonb_exists(properties, 'inferred') OR properties->>'inferred' = 'false')` + filterSQL + ` ORDER BY label_key`
		if err := scanColumn(q, &labelKeys); err != nil {
			return fmt.Errorf("failed to query label keys: %w", err)
		}
		return nil
	})

	g.Go(func() error {
		q := `SELECT DISTINCT jsonb_object_keys(query_attributes) AS attr_key FROM knowledge_graph_node
			WHERE tenant_id = $1 AND query_attributes != '{}'::jsonb AND level = 'Tenant' AND is_active = true
			AND (NOT jsonb_exists(properties, 'inferred') OR properties->>'inferred' = 'false')` + filterSQL + ` ORDER BY attr_key`
		if err := scanColumn(q, &attributeKeys); err != nil {
			return fmt.Errorf("failed to query attribute keys: %w", err)
		}
		return nil
	})

	// Option B — per label/attribute key, the distinct (node_type, specific_type, account)
	// combinations it appears on. Uses the same node population as the node columns
	// (inferred-excluded) so the combinations map onto the node filterBuckets built below.
	g.Go(func() error {
		q := `SELECT DISTINCT jsonb_object_keys(labels) AS k, node_type, specific_type, cloud_account_id FROM knowledge_graph_node
			WHERE tenant_id = $1 AND labels != '{}'::jsonb AND level = 'Tenant' AND is_active = true
			AND (NOT jsonb_exists(properties, 'inferred') OR properties->>'inferred' = 'false')` + filterSQL
		if err := s.scanFilterKeyCoverage(q, tenantID, filterArgs, &labelCov); err != nil {
			return fmt.Errorf("failed to query label key coverage: %w", err)
		}
		return nil
	})

	g.Go(func() error {
		q := `SELECT DISTINCT jsonb_object_keys(query_attributes) AS k, node_type, specific_type, cloud_account_id FROM knowledge_graph_node
			WHERE tenant_id = $1 AND query_attributes != '{}'::jsonb AND level = 'Tenant' AND is_active = true
			AND (NOT jsonb_exists(properties, 'inferred') OR properties->>'inferred' = 'false')` + filterSQL
		if err := s.scanFilterKeyCoverage(q, tenantID, filterArgs, &attrCov); err != nil {
			return fmt.Errorf("failed to query attribute key coverage: %w", err)
		}
		return nil
	})

	g.Go(func() error {
		// query_attributes->>'cluster' is hoisted (Indexed: true) on nearly every
		// k8s specific-type schema — surfacing it lets the Node dropdown disambiguate
		// same-named namespaces/resources across clusters (see buildNodeOption in
		// the frontend). NULL for non-k8s nodes and k8s node types that don't carry it.
		// specific_type lets the Node dropdown badge/icon identity nodes (GitHubUser,
		// PagerDutyUser, NudgebeeUser, ...) by their concrete source instead of the
		// generic NodeType, mirroring the Node Type filter's existing specific-type nesting.
		// cloud_account_id (raw UUID) is keyed by node id, not unique_key, so the client can
		// scope by account offline without the applyAccountNames key rewrite (the key's account
		// segment becomes the account NAME below, which no longer matches the account-id filter).
		// The display name is read only for UserAccount nodes — the one node type
		// whose key is a login rather than a readable name (see FilterOptions.
		// DisplayNames). Conditioned on node_type, the same predicate the key rule
		// in sources.BaseSource.GenerateUniqueKey uses, so the two cannot drift.
		q := `SELECT unique_key, id, query_attributes->>'cluster' AS cluster, specific_type, cloud_account_id,
			CASE WHEN node_type = 'UserAccount' THEN properties->>'name' END AS display_name FROM knowledge_graph_node
			WHERE tenant_id = $1 AND level = 'Tenant' AND unique_key IS NOT NULL AND is_active = true
			AND (NOT jsonb_exists(properties, 'inferred') OR properties->>'inferred' = 'false')` + filterSQL
		rows, err := s.dbManager.Query(q, append([]interface{}{tenantID}, filterArgs...)...)
		if err != nil {
			return fmt.Errorf("failed to query node ID map: %w", err)
		}
		defer func() {
			if closeErr := rows.Close(); closeErr != nil {
				s.logger.Error("failed to close node ID map rows", "error", closeErr)
			}
		}()
		for rows.Next() {
			var uniqueKey, nodeID string
			var cluster, specificType, cloudAccountID, displayName sql.NullString
			if err := rows.Scan(&uniqueKey, &nodeID, &cluster, &specificType, &cloudAccountID, &displayName); err != nil {
				return fmt.Errorf("failed to scan node ID map row: %w", err)
			}
			nodeIDMap[uniqueKey] = nodeID
			if cluster.Valid && cluster.String != "" {
				nodeClusterMap[uniqueKey] = cluster.String
			}
			// Only when it adds something: a display name equal to the key's name
			// segment (an identity whose login is its name, or a NudgebeeUser whose
			// display name is blank) would be a duplicate string on the wire.
			if displayName.Valid && displayName.String != "" && displayName.String != GetName(uniqueKey) {
				nodeDisplayNameMap[uniqueKey] = displayName.String
			}
			if specificType.Valid && specificType.String != "" {
				nodeSpecificTypeMap[uniqueKey] = specificType.String
			}
			if cloudAccountID.Valid && cloudAccountID.String != "" {
				nodeAccountMap[nodeID] = cloudAccountID.String
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("error iterating node ID map rows: %w", err)
		}
		return nil
	})

	// Best-effort: account name mappings (falls back to an empty map on error).
	g.Go(func() error {
		m, mErr := s.getAccountMappings(tenantID)
		if mErr != nil {
			s.logger.Warn(msgAccountMappingsFallback, "error", mErr)
			m = make(map[string]string)
		}
		accountMappings = m
		return nil
	})

	// Best-effort: last sync time from tenant filters (nil when none exist).
	g.Go(func() error {
		row, qErr := s.dbManager.QueryRow(`
			SELECT last_sync_time FROM knowledge_graph_tenant_filters
			WHERE tenant_id = $1 AND enabled = true
			ORDER BY last_sync_time DESC NULLS LAST
			LIMIT 1`, tenantID)
		if qErr != nil {
			s.logger.Debug("failed to query last sync time", "tenant_id", tenantID, "error", qErr)
			return nil
		}
		if scanErr := row.Scan(&lastSyncTime); scanErr != nil {
			// Expected when no filters exist.
			s.logger.Debug("no last sync time found", "tenant_id", tenantID, "error", scanErr)
		}
		return nil
	})

	if err := g.Wait(); err != nil {
		return nil, err
	}

	// Replace account_id with account_name in node_id_map keys.
	// applyAccountNames returns the transformed map and whether any account_id was not found
	// in the mapping (indicating the cache may be stale for a newly added account).
	// hasCloudAccountID returns true when parts[0] (cloud_provider) implies parts[1] is
	// a cloud account ID stored in the cloud_accounts table (aws/azure/gcp). For k8s
	// parts[1] is a cluster name and for external it is a tenant id — neither maps to
	// cloud_accounts, so they must not trigger a cache refresh.
	hasCloudAccountID := func(cloudProvider string) bool {
		switch cloudProvider {
		case CloudProviderAWS, CloudProviderAzure, CloudProviderGCP:
			return true
		}
		return false
	}

	applyAccountNames := func(src map[string]string, mappings map[string]string) (map[string]string, bool) {
		result := make(map[string]string, len(src))
		hasUnmapped := false
		for uniqueKey, nodeID := range src {
			parts := strings.SplitN(uniqueKey, ":", UniqueKeyPartCount)
			if len(parts) == UniqueKeyPartCount {
				accountID := parts[1]
				if accountID != "" {
					if accountName, exists := mappings[accountID]; exists && accountName != "" {
						parts[1] = accountName
						uniqueKey = strings.Join(parts, ":")
					} else if hasCloudAccountID(parts[0]) {
						hasUnmapped = true
					}
				}
			}
			result[uniqueKey] = nodeID
		}
		return result, hasUnmapped
	}

	effectiveMappings := accountMappings
	namedNodeIDMap, hasUnmapped := applyAccountNames(nodeIDMap, accountMappings)
	if hasUnmapped {
		// At least one account_id was not in the cache — refresh and retry once.
		if fresh, refreshErr := s.refreshAccountMappings(tenantID); refreshErr == nil {
			effectiveMappings = fresh
			namedNodeIDMap, _ = applyAccountNames(nodeIDMap, fresh)
		}
	}
	nodeIDMap = namedNodeIDMap
	// nodeClusterMap is keyed by the same raw unique_key as nodeIDMap, so it needs
	// the identical account_id -> account_name key rewrite to stay joinable with it.
	nodeClusterMap, _ = applyAccountNames(nodeClusterMap, effectiveMappings)
	nodeSpecificTypeMap, _ = applyAccountNames(nodeSpecificTypeMap, effectiveMappings)
	// nodeAccountMap is keyed by node id (not unique_key) and its value is the raw
	// cloud_account_id, so it deliberately skips the applyAccountNames key rewrite —
	// the client joins it as nodeAccountMap[nodeIdMap[uniqueKey]] and matches the value
	// against the account-id filter directly.

	// ---- Columnarize into the v2 payload ----
	// Merged node_types: every node_type is a key; value is its specific_types (empty
	// when the type has no breakdown). Replaces the flat list + specific_types map.
	mergedNodeTypes := make(map[string][]string, len(nodeTypes))
	for _, nt := range nodeTypes {
		if sts, ok := specificTypesByNodeType[nt]; ok {
			mergedNodeTypes[nt] = sts
		} else {
			mergedNodeTypes[nt] = []string{}
		}
	}

	// Encoding dictionaries. accountIDs is already the sorted distinct account list;
	// sortedNodeTypes gives node_type -> index for the filterBuckets.
	accountIndex := make(map[string]int, len(accountIDs))
	for i, a := range accountIDs {
		accountIndex[a] = i
	}
	sortedNodeTypes := make([]string, 0, len(mergedNodeTypes))
	for nt := range mergedNodeTypes {
		sortedNodeTypes = append(sortedNodeTypes, nt)
	}
	sort.Strings(sortedNodeTypes)
	nodeTypeIndex := make(map[string]int, len(sortedNodeTypes))
	for i, nt := range sortedNodeTypes {
		nodeTypeIndex[nt] = i
	}

	specificTypeDict := make([]string, 0)
	clusterDict := make([]string, 0)
	spIndex := make(map[string]int)
	clIndex := make(map[string]int)
	intern := func(dict *[]string, index map[string]int, v string) int {
		if v == "" {
			return -1
		}
		if i, ok := index[v]; ok {
			return i
		}
		i := len(*dict)
		*dict = append(*dict, v)
		index[v] = i
		return i
	}

	filterBuckets := make([][3]int, 0)
	bucketIndex := make(map[[3]int]int)
	internBucket := func(t [3]int) int {
		if i, ok := bucketIndex[t]; ok {
			return i
		}
		i := len(filterBuckets)
		filterBuckets = append(filterBuckets, t)
		bucketIndex[t] = i
		return i
	}

	// Deterministic column order (stable cache payload + tests).
	sortedKeys := make([]string, 0, len(nodeIDMap))
	for k := range nodeIDMap {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Strings(sortedKeys)

	nodeKeys := make([]string, 0, len(sortedKeys))
	nodeIDsCol := make([]string, 0, len(sortedKeys))
	nodeAccountIdx := make([]int, 0, len(sortedKeys))
	nodeSpecificTypeIdx := make([]int, 0, len(sortedKeys))
	nodeClusterIdx := make([]int, 0, len(sortedKeys))
	nodeBucketIdx := make([]int, 0, len(sortedKeys))
	displayNameNodeIdx := make([]int, 0, len(nodeDisplayNameMap))
	displayNames := make([]string, 0, len(nodeDisplayNameMap))
	for _, uk := range sortedKeys {
		id := nodeIDMap[uk]
		if dn, ok := nodeDisplayNameMap[uk]; ok {
			displayNameNodeIdx = append(displayNameNodeIdx, len(nodeKeys))
			displayNames = append(displayNames, dn)
		}
		nodeKeys = append(nodeKeys, uk)
		nodeIDsCol = append(nodeIDsCol, id)
		aIdx := -1
		if acc, ok := nodeAccountMap[id]; ok {
			if i, ok2 := accountIndex[acc]; ok2 {
				aIdx = i
			}
		}
		nodeAccountIdx = append(nodeAccountIdx, aIdx)
		spIdx := intern(&specificTypeDict, spIndex, nodeSpecificTypeMap[uk])
		nodeSpecificTypeIdx = append(nodeSpecificTypeIdx, spIdx)
		nodeClusterIdx = append(nodeClusterIdx, intern(&clusterDict, clIndex, nodeClusterMap[uk]))
		// bucket for this node (node_type is parts[3] of the unique_key). Ship the id per
		// node so the client never has to recompute it (no Go/JS sort-order dependency).
		ntIdx := -1
		if parts := strings.SplitN(uk, ":", UniqueKeyPartCount); len(parts) == UniqueKeyPartCount {
			if i, ok := nodeTypeIndex[parts[3]]; ok {
				ntIdx = i
			}
		}
		nodeBucketIdx = append(nodeBucketIdx, internBucket([3]int{aIdx, ntIdx, spIdx}))
	}

	// Option B: map each label/attribute key's coverage rows to bucket ids.
	buildKeyBuckets := func(keys []string, cov []filterKeyCovRow) [][]int {
		keyPos := make(map[string]int, len(keys))
		for i, k := range keys {
			keyPos[k] = i
		}
		sets := make([]map[int]bool, len(keys))
		for i := range sets {
			sets[i] = make(map[int]bool)
		}
		for _, r := range cov {
			pos, ok := keyPos[r.key]
			if !ok {
				continue
			}
			aIdx := -1
			if r.account.Valid {
				if i, ok := accountIndex[r.account.String]; ok {
					aIdx = i
				}
			}
			ntIdx := -1
			if i, ok := nodeTypeIndex[r.nodeType]; ok {
				ntIdx = i
			}
			spIdx := -1
			if r.specificType.Valid && r.specificType.String != "" {
				if i, ok := spIndex[r.specificType.String]; ok {
					spIdx = i
				}
			}
			sets[pos][internBucket([3]int{aIdx, ntIdx, spIdx})] = true
		}
		out := make([][]int, len(keys))
		for i := range keys {
			ids := make([]int, 0, len(sets[i]))
			for t := range sets[i] {
				ids = append(ids, t)
			}
			sort.Ints(ids)
			out[i] = ids
		}
		return out
	}
	labelKeyBuckets := buildKeyBuckets(labelKeys, labelCov)
	attributeKeyBuckets := buildKeyBuckets(attributeKeys, attrCov)

	s.logger.Info("successfully retrieved filter options",
		"tenant_id", tenantID,
		"account_ids_count", len(accountIDs),
		"node_types_count", len(mergedNodeTypes),
		"label_keys_count", len(labelKeys),
		"attribute_keys_count", len(attributeKeys),
		"node_count", len(nodeKeys),
		"specific_type_dict_count", len(specificTypeDict),
		"cluster_dict_count", len(clusterDict),
		"display_names_count", len(displayNames),
		"filter_buckets_count", len(filterBuckets),
		"last_sync_time", lastSyncTime)

	return &FilterOptions{
		AccountIDs:          accountIDs,
		LabelKeys:           labelKeys,
		AttributeKeys:       attributeKeys,
		NodeTypes:           mergedNodeTypes,
		NodeKeys:            nodeKeys,
		NodeIDs:             nodeIDsCol,
		NodeAccountIdx:      nodeAccountIdx,
		NodeSpecificTypeIdx: nodeSpecificTypeIdx,
		NodeClusterIdx:      nodeClusterIdx,
		NodeBucketIdx:       nodeBucketIdx,
		SpecificTypeDict:    specificTypeDict,
		ClusterDict:         clusterDict,
		DisplayNameNodeIdx:  displayNameNodeIdx,
		DisplayNames:        displayNames,
		FilterBuckets:       filterBuckets,
		LabelKeyBuckets:     labelKeyBuckets,
		AttributeKeyBuckets: attributeKeyBuckets,
		LastSyncTime:        lastSyncTime,
		NodeCount:           len(nodeKeys),
	}, nil
}

// --- Filter-options cache (one JSONB row per tenant, refreshed at each KG build) ---

// refreshFilterOptionsCache recomputes the unfiltered filter options and upserts them
// into knowledge_graph_filter_options. Called at the end of a successful KG build;
// best-effort — a failure is logged and never fails the build.
func (s *Service) refreshFilterOptionsCache(tenantID string) {
	if s.dbManager == nil || tenantID == "" {
		return
	}
	opts, err := s.computeFilterOptions(tenantID, nil, nil)
	if err != nil {
		s.logger.Warn("failed to compute filter options for cache", "tenant_id", tenantID, "error", err)
		return
	}
	s.writeFilterOptionsCache(tenantID, opts)
}

// readFilterOptionsCache returns the cached unfiltered filter options for a tenant,
// or ok=false on a miss / malformed payload (the caller then computes live).
// filterOptionsCacheSchemaVersion is bumped whenever the FilterOptions JSON shape
// changes (a new field, a renamed key, …). readFilterOptionsCache treats any other
// version — including a legacy row written before this envelope existed — as a miss,
// so a shape change can never serve a stale-shape payload past the next recompute.
// This prevents the transient post-deploy cascade break where an old cached payload
// lacked a field the current code/UI expects.
//
// v2: added FilterOptions.NodeAccountMap (node id -> cloud_account_id) so the client
// can scope the filter cascade by account offline. v1 rows lack it and are recomputed.
// v3: columnar payload (node_keys/node_ids/*_idx + dicts), merged node_types map, and
// Option-B label/attribute key bucket coverage. v2 rows deserialize into empty columns
// and are recomputed on the first unfiltered read.
// v4: renamed the coverage fields (filter_buckets / node_bucket_idx / label_key_buckets /
// attribute_key_buckets); v3 rows carry the old JSON keys, so bump to invalidate them.
// v5: added the sparse display-name column (display_name_node_idx / display_names) that
// the Node dropdown needs now that UserAccount keys hold the login, not the display name
// (#41505). A v4 row decodes with the column empty, which would silently leave identity
// rows showing a bare login for as long as the cache lived — so it must invalidate.
const filterOptionsCacheSchemaVersion = 5

// filterOptionsCacheEnvelope wraps the cached payload with its schema version.
type filterOptionsCacheEnvelope struct {
	SchemaVersion int            `json:"schema_version"`
	Options       *FilterOptions `json:"options"`
}

func (s *Service) readFilterOptionsCache(tenantID string) (*FilterOptions, bool) {
	row, err := s.dbManager.QueryRow(
		`SELECT payload FROM knowledge_graph_filter_options WHERE tenant_id = $1`, tenantID)
	if err != nil {
		s.logger.Debug("filter options cache query failed", "tenant_id", tenantID, "error", err)
		return nil, false
	}
	var payload []byte
	if err := row.Scan(&payload); err != nil {
		// sql.ErrNoRows (no cache row yet) is the expected miss; log anything else.
		if !errors.Is(err, sql.ErrNoRows) {
			s.logger.Debug("filter options cache read failed", "tenant_id", tenantID, "error", err)
		}
		return nil, false
	}
	var env filterOptionsCacheEnvelope
	if err := json.Unmarshal(payload, &env); err != nil {
		s.logger.Warn("failed to unmarshal cached filter options", "tenant_id", tenantID, "error", err)
		return nil, false
	}
	// A version mismatch — or a legacy row with no envelope (version 0, nil options) —
	// means the cached shape may not match the current code. Treat it as a miss so the
	// caller recomputes and repopulates with the current schema.
	if env.SchemaVersion != filterOptionsCacheSchemaVersion || env.Options == nil {
		return nil, false
	}
	return env.Options, true
}

// writeFilterOptionsCache upserts the tenant's filter-options payload. Best-effort.
func (s *Service) writeFilterOptionsCache(tenantID string, opts *FilterOptions) {
	payload, err := json.Marshal(filterOptionsCacheEnvelope{
		SchemaVersion: filterOptionsCacheSchemaVersion,
		Options:       opts,
	})
	if err != nil {
		s.logger.Warn("failed to marshal filter options for cache", "tenant_id", tenantID, "error", err)
		return
	}
	if _, err := s.dbManager.Exec(`
		INSERT INTO knowledge_graph_filter_options (tenant_id, payload, updated_at)
		VALUES ($1, $2, now())
		ON CONFLICT (tenant_id) DO UPDATE SET payload = EXCLUDED.payload, updated_at = now()`,
		tenantID, payload); err != nil {
		s.logger.Warn("failed to write filter options cache", "tenant_id", tenantID, "error", err)
	}
}

// GetFilterValues retrieves values for a specific filter key (label or attribute).
// When filters/nodeIDs are supplied, the value list is scoped to nodes matching
// those already-applied filters (same semantics as GetFilterOptions), so the UI
// dropdown only offers values that exist within the current filter context.
// The key being edited is stripped from the matching-type filters so the user
// always sees all alternative values for it, not just the currently selected one.
func (s *Service) GetFilterValues(tenantID, filterType, filterKey string, filters *GraphFilters, nodeIDs []string) (*FilterValuesResponse, error) {
	if s.dbManager == nil {
		return nil, fmt.Errorf("database manager not initialized")
	}

	// Fail fast on an empty tenant: every query is tenant-scoped, so an empty
	// tenantID would only ever scan for blank rows — reject it explicitly.
	if tenantID == "" {
		return nil, fmt.Errorf("tenant ID cannot be empty")
	}

	// Validate filter type
	if filterType != "label" && filterType != "attribute" {
		return nil, fmt.Errorf("invalid filter_type: must be 'label' or 'attribute'")
	}

	if filterKey == "" {
		return nil, fmt.Errorf("filter_key cannot be empty")
	}

	s.logger.Info("retrieving filter values",
		"tenant_id", tenantID,
		"filter_type", filterType,
		"filter_key", filterKey)

	// Strip the key under edit from the matching-type filters (on a copy) so the
	// dropdown surfaces every possible value for that key rather than only the
	// value the user may have already picked for it.
	filters = excludeFilterKey(filters, filterType, filterKey)

	// $1 = tenantID, $2 = filterKey, so scoping filter args start at $3.
	filterSQL, filterArgs, err := buildNodeFilterSQL(filters, nodeIDs, 3)
	if err != nil {
		return nil, fmt.Errorf("failed to build node filter SQL: %w", err)
	}

	var jsonbColumn string
	if filterType == "label" {
		jsonbColumn = "labels"
	} else { // attribute
		jsonbColumn = "query_attributes"
	}

	query := fmt.Sprintf(`
		SELECT %[1]s->>$2 as value,
		       array_agg(DISTINCT split_part(unique_key, ':', 1)) FILTER (WHERE unique_key <> '') AS providers
		FROM knowledge_graph_node
		WHERE tenant_id = $1
		  AND level = 'Tenant'
		  AND is_active = true
		  AND jsonb_exists(%[1]s, $2)
		  AND %[1]s->>$2 IS NOT NULL
		  AND %[1]s->>$2 != ''%[2]s
		GROUP BY 1
		ORDER BY 1
		LIMIT 1000
	`, jsonbColumn, filterSQL)

	args := append([]interface{}{tenantID, filterKey}, filterArgs...)
	rows, err := s.dbManager.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query filter values: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			s.logger.Error("failed to close filter value rows", "error", err)
		}
	}()

	// Initialize as empty array to return [] instead of null in JSON
	values := make([]string, 0)
	valueProviders := make(map[string][]string)
	for rows.Next() {
		var value string
		var providers pq.StringArray
		if err := rows.Scan(&value, &providers); err != nil {
			return nil, fmt.Errorf("failed to scan filter value: %w", err)
		}
		values = append(values, value)
		if len(providers) > 0 {
			valueProviders[value] = providers
		}
	}

	s.logger.Info("successfully retrieved filter values",
		"tenant_id", tenantID,
		"filter_type", filterType,
		"filter_key", filterKey,
		"values_count", len(values))

	return &FilterValuesResponse{
		FilterType:     filterType,
		FilterKey:      filterKey,
		Values:         values,
		ValueProviders: valueProviders,
	}, nil
}

// --- Agent Traversal API Methods ---

// SearchNodes finds nodes by human-readable attributes (name, namespace, cluster, type, source, labels).
func (s *Service) SearchNodes(tenantID string, params SearchNodesParams) (*SearchNodesResponse, error) {
	limit := params.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	// Build the filter predicate once and share it between the COUNT (true total,
	// pre-LIMIT) and the paged SELECT. Without the separate COUNT, total_count
	// could only ever equal the returned page size, so a capped "list all X"
	// result looked complete (e.g. 20 of 320 ExternalServices reported as 20).
	whereClause := "tenant_id = $1 AND is_active = true"
	args := []interface{}{tenantID}
	argIdx := 2

	if params.Name != "" {
		whereClause += fmt.Sprintf(" AND query_attributes->>'name' = $%d", argIdx)
		args = append(args, params.Name)
		argIdx++
	}
	if params.NamePattern != "" {
		whereClause += fmt.Sprintf(" AND query_attributes->>'name' ILIKE $%d", argIdx)
		args = append(args, params.NamePattern)
		argIdx++
	}
	if params.Namespace != "" {
		whereClause += fmt.Sprintf(" AND query_attributes->>'namespace' = $%d", argIdx)
		args = append(args, params.Namespace)
		argIdx++
	}
	if params.Cluster != "" {
		whereClause += fmt.Sprintf(" AND query_attributes->>'cluster' = $%d", argIdx)
		args = append(args, params.Cluster)
		argIdx++
	}
	if params.ResourceID != "" {
		// nb_resource_id is a stable identity key present in properties on every
		// node (it is not hoisted into query_attributes); filtering it here is no
		// less indexed than the name filter above and, unlike query_attributes,
		// needs no graph rebuild to take effect. Always paired with the indexed
		// tenant/account predicates, so the scan stays bounded.
		whereClause += fmt.Sprintf(" AND properties->>'nb_resource_id' = $%d", argIdx)
		args = append(args, params.ResourceID)
		argIdx++
	}
	if len(params.NodeTypes) > 0 {
		nodeTypeStrings := make([]string, len(params.NodeTypes))
		for i, nt := range params.NodeTypes {
			nodeTypeStrings[i] = string(nt)
		}
		whereClause += fmt.Sprintf(" AND node_type = ANY($%d::text[])", argIdx)
		args = append(args, pq.Array(nodeTypeStrings))
		argIdx++
	}
	if len(params.SpecificTypes) > 0 {
		whereClause += fmt.Sprintf(" AND specific_type = ANY($%d::text[])", argIdx)
		args = append(args, pq.Array(params.SpecificTypes))
		argIdx++
	}
	if roles := NormalizeNodeRoles(params.Roles); len(roles) > 0 {
		// A role is either carried (a tagged workload or VM) or implied by the
		// type (an RDS Database), so "find all databases" is one query. A
		// carried value counts only when it is a role (NodeRoleOf): a built-in,
		// or one a user set. A custom kind's or declared workload's own free
		// "role" property is hoisted into query_attributes too, and must not
		// answer a roles search.
		typeStrings := make([]string, 0)
		for _, nt := range NodeTypesForRoles(roles) {
			typeStrings = append(typeStrings, string(nt))
		}
		whereClause += fmt.Sprintf(" AND ((query_attributes->>'role' = ANY($%d::text[]) AND (properties->>'%s' = '%s' OR query_attributes->>'role' = ANY($%d::text[]))) OR node_type = ANY($%d::text[]))",
			argIdx, PropRoleSource, RoleSourceUser, argIdx+1, argIdx+2)
		args = append(args, pq.Array(roles), pq.Array(BuiltInNodeRoleValues()), pq.Array(typeStrings))
		argIdx += 3
	}
	if params.Source != "" {
		whereClause += fmt.Sprintf(" AND source = $%d", argIdx)
		args = append(args, params.Source)
		argIdx++
	}
	if len(params.AccountIDs) > 0 {
		whereClause += fmt.Sprintf(" AND cloud_account_id = ANY($%d::uuid[])", argIdx)
		args = append(args, pq.Array(params.AccountIDs))
		argIdx++
	}
	if len(params.Labels) > 0 {
		for key, value := range params.Labels {
			whereClause += fmt.Sprintf(" AND labels->>$%d = $%d", argIdx, argIdx+1)
			args = append(args, key, value)
			argIdx += 2
		}
	}

	// True total of matching graph nodes (pre-LIMIT). Lets callers tell a "Found N
	// (showing M)" page apart from a complete result instead of silently sampling.
	var totalCount int
	if err := s.dbManager.QueryRowAndScan(&totalCount,
		"SELECT COUNT(*) FROM knowledge_graph_node WHERE "+whereClause, args...); err != nil {
		return nil, fmt.Errorf("failed to count search nodes: %w", err)
	}

	query := "SELECT id, node_type, COALESCE(specific_type, '') AS specific_type, COALESCE(source, '') AS source, query_attributes, labels, properties, cloud_account_id" +
		" FROM knowledge_graph_node WHERE " + whereClause +
		" ORDER BY node_type, query_attributes->>'name'" +
		fmt.Sprintf(" LIMIT $%d", argIdx)
	args = append(args, limit)

	rows, err := s.dbManager.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to search nodes: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("failed to close rows", "error", closeErr)
		}
	}()

	var results []SearchNodeResult
	for rows.Next() {
		var id, nodeType, specificType, source, cloudAccountID string
		var queryAttributesJSON, labelsJSON, propertiesJSON []byte

		if err := rows.Scan(&id, &nodeType, &specificType, &source, &queryAttributesJSON, &labelsJSON, &propertiesJSON, &cloudAccountID); err != nil {
			return nil, fmt.Errorf("failed to scan search result: %w", err)
		}

		var queryAttrs map[string]interface{}
		if err := json.Unmarshal(queryAttributesJSON, &queryAttrs); err != nil {
			return nil, fmt.Errorf("failed to unmarshal query_attributes: %w", err)
		}
		var labels map[string]string
		if err := json.Unmarshal(labelsJSON, &labels); err != nil {
			return nil, fmt.Errorf("failed to unmarshal labels: %w", err)
		}
		var properties map[string]interface{}
		if err := json.Unmarshal(propertiesJSON, &properties); err != nil {
			return nil, fmt.Errorf("failed to unmarshal properties: %w", err)
		}

		name, _ := queryAttrs["name"].(string)
		namespace, _ := queryAttrs["namespace"].(string)
		cluster, _ := queryAttrs["cluster"].(string)

		results = append(results, SearchNodeResult{
			ID:             id,
			NodeType:       NodeType(nodeType),
			SpecificType:   specificType,
			Name:           name,
			Namespace:      namespace,
			Cluster:        cluster,
			Source:         source,
			CloudAccountID: cloudAccountID,
			Labels:         labels,
			Properties:     properties,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating search results: %w", err)
	}

	if results == nil {
		results = []SearchNodeResult{}
	}
	// Graph-node rows returned before any synth-Pod merge below, so we can add
	// the appended Pods onto the COUNT (Pods aren't in knowledge_graph_node).
	graphResultCount := len(results)

	// Synth Pod search. Pods are not in knowledge_graph_node, so the
	// SQL above never returns them. When the caller's filters permit Pods
	// (podSearchApplies), ask the synthesizer to query public.k8s_pods
	// directly and merge results, respecting Limit.
	if s.podSynth != nil && podSearchApplies(params) {
		remaining := limit - len(results)
		if remaining > 0 {
			podResults, podErr := s.podSynth.SearchPods(tenantID, params, remaining)
			if podErr != nil {
				s.logger.Warn("pod synth search failed", "error", podErr)
			} else {
				results = append(results, podResults...)
			}
		}
	}

	resp := &SearchNodesResponse{
		Nodes: results,
		// True graph-node total (pre-LIMIT) plus any synth Pods appended above.
		// When the graph result was capped, totalCount stays > len(results) so the
		// caller can surface "showing M of N"; otherwise it equals len(results).
		TotalCount: totalCount + (len(results) - graphResultCount),
	}
	if len(results) == 0 && len(params.Roles) > 0 {
		resp.CustomRolesInUse = s.customRolesInUse(tenantID)
	}
	return resp, nil
}

// customRolesInUse lists the tenant's custom role names for an empty roles
// search. Best effort: a failure only loses the hint, never the search.
func (s *Service) customRolesInUse(tenantID string) []string {
	custom, err := ListCustomNodeRoles(s.dbManager.Db, tenantID)
	if err != nil {
		s.logger.Warn("list custom node roles for an empty roles search", "error", err)
		return nil
	}
	out := make([]string, 0, len(custom))
	for _, c := range custom {
		out = append(out, c.Value)
	}
	return out
}

// TraverseDirectional performs directional graph traversal from seed nodes (or inline search).
func (s *Service) TraverseDirectional(tenantID string, params TraverseParams) (*TraverseResponse, error) {
	// Validate direction
	switch params.Direction {
	case TraverseDirectionDownstream, TraverseDirectionUpstream, TraverseDirectionBoth:
		// valid
	default:
		return nil, fmt.Errorf("invalid direction %q: must be 'downstream', 'upstream', or 'both'", params.Direction)
	}

	// Clamp parameters
	if params.MaxDepth <= 0 {
		params.MaxDepth = 1
	}
	if params.MaxDepth > 3 {
		params.MaxDepth = 3
	}
	if params.MaxNodes <= 0 {
		params.MaxNodes = 500
	}
	if params.MaxNodes > 500 {
		params.MaxNodes = 500
	}

	// Determine seed node IDs
	hasNodeIDs := len(params.NodeIDs) > 0
	hasSearchParams := params.Name != "" || params.NamePattern != "" ||
		params.Namespace != "" || params.Cluster != "" ||
		len(params.SearchNodeTypes) > 0

	if hasNodeIDs && hasSearchParams {
		return nil, fmt.Errorf("provide either node_ids or search parameters (name, name_pattern, namespace, cluster, search_node_types), not both")
	}
	if !hasNodeIDs && !hasSearchParams {
		return nil, fmt.Errorf("provide either node_ids or at least one search parameter (name, name_pattern, namespace, cluster, search_node_types)")
	}
	// search_node_types alone is too broad to seed a traversal — it would match
	// every node of that type in the tenant. Require at least one narrowing field.
	if !hasNodeIDs &&
		params.Name == "" && params.NamePattern == "" &&
		params.Namespace == "" && params.Cluster == "" &&
		len(params.SearchNodeTypes) > 0 {
		return nil, fmt.Errorf("search_node_types alone is too broad; combine it with name, name_pattern, namespace, or cluster")
	}

	var seedNodeIDs []string

	if hasNodeIDs {
		if len(params.NodeIDs) > 10 {
			return nil, fmt.Errorf("node_ids limited to 10 entries, got %d", len(params.NodeIDs))
		}
		seedNodeIDs = params.NodeIDs
	} else {
		// Inline search mode
		searchNodeTypes := make([]NodeType, len(params.SearchNodeTypes))
		for i, t := range params.SearchNodeTypes {
			searchNodeTypes[i] = NodeType(t)
		}
		searchResult, err := s.SearchNodes(tenantID, SearchNodesParams{
			Name:        params.Name,
			NamePattern: params.NamePattern,
			Namespace:   params.Namespace,
			Cluster:     params.Cluster,
			NodeTypes:   searchNodeTypes,
			Limit:       10, // cap inline search to 10 seed nodes
		})
		if err != nil {
			return nil, fmt.Errorf("inline search failed: %w", err)
		}
		if len(searchResult.Nodes) == 0 {
			return &TraverseResponse{
				Graph:           KnowledgeGraphSlim{Nodes: []KgNodeSlim{}, Edges: []KgEdgeSlim{}},
				SeedNodeIDs:     []string{},
				Truncated:       false,
				TotalDiscovered: 0,
			}, nil
		}
		for _, node := range searchResult.Nodes {
			seedNodeIDs = append(seedNodeIDs, node.ID)
		}
	}

	// Discover nodes via directional BFS. NodeTypes (include) is intentionally not
	// passed to the walk — it is applied as a post-traversal filter below so the BFS
	// can still reach targets through intermediate types.
	// Walk from each seed's SAME_AS twins as well (see GetMultipleNodeNeighbors);
	// the response still reports the seeds the caller asked for.
	// TenantID scopes the seeds and every hop: caller-supplied node ids are not
	// checked before this, and the edges below are fetched by the walk's ids, so
	// an unscoped walk returned another tenant's edges (#44303).
	discoveredIDs, traversedEdgeIDs, nodeMinDepth, err := s.discoverBFS(s.withSameAsTwins(tenantID, seedNodeIDs), traverseOptions{
		TenantID:          tenantID,
		Direction:         params.Direction,
		Levels:            params.MaxDepth,
		RelationshipTypes: params.RelationshipTypes,
		ExcludeNodeTypes:  params.ExcludeNodeTypes,
	})
	if err != nil {
		return nil, fmt.Errorf("directional traversal failed: %w", err)
	}

	totalDiscovered := len(discoveredIDs)
	truncated := false
	if totalDiscovered > params.MaxNodes {
		discoveredIDs = discoveredIDs[:params.MaxNodes]
		truncated = true
	}

	// Fetch full node and edge data
	dbNodes, err := s.fetchNodesByIDs(tenantID, discoveredIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch traversed nodes: %w", err)
	}

	// Capture the full discovered set before any post-filter — the synth
	// Pod fan-out below iterates over Node/Workload entries here. The
	// post-filter would wipe them when the caller restricts to ["Pod"],
	// and the fan-out (which only emits Pods) would then run on an empty
	// list and return nothing.
	preFilterNodes := dbNodes

	// Apply includeNodeTypes as a post-traversal filter. The CTE intentionally
	// traverses through all types (to reach targets via intermediate nodes),
	// then we restrict the returned result to the requested types only.
	if len(params.NodeTypes) > 0 {
		includeSet := make(map[NodeType]struct{}, len(params.NodeTypes))
		for _, nt := range params.NodeTypes {
			includeSet[NodeType(nt)] = struct{}{}
		}
		filtered := dbNodes[:0]
		for _, n := range dbNodes {
			if _, ok := includeSet[n.NodeType]; ok {
				filtered = append(filtered, n)
			}
		}
		dbNodes = filtered
		// Re-derive discoveredIDs from the filtered node set for edge fetching.
		discoveredIDs = make([]string, len(dbNodes))
		for i, n := range dbNodes {
			discoveredIDs[i] = n.ID
		}
	}

	// Apply includeSpecificTypes as a further post-traversal restriction on the
	// concrete cloud/native type (e.g. EC2Instance).
	if len(params.SpecificTypes) > 0 {
		includeSet := make(map[string]struct{}, len(params.SpecificTypes))
		for _, st := range params.SpecificTypes {
			includeSet[st] = struct{}{}
		}
		filtered := dbNodes[:0]
		for _, n := range dbNodes {
			if _, ok := includeSet[n.SpecificType]; ok {
				filtered = append(filtered, n)
			}
		}
		dbNodes = filtered
		discoveredIDs = make([]string, len(dbNodes))
		for i, n := range dbNodes {
			discoveredIDs[i] = n.ID
		}
	}

	var dbEdges []*DbEdge
	if params.InducedSubgraph {
		// Induced-subgraph mode: every edge whose both endpoints lie in the
		// discovered set (includes sibling-to-sibling edges).
		dbEdges, err = s.fetchEdgesBetweenNodesFiltered(discoveredIDs, params.RelationshipTypes)
	} else {
		// Strict-tree (default): only edges the BFS walked AND that connect
		// consecutive layers of the BFS (depth d -> depth d+1 in the traversal
		// direction). The CTE walks any edge along its path so sibling edges
		// at the same min-depth can leak in at depth>=2; filter them out by
		// each node's globally-minimum BFS depth.
		dbEdges, err = s.fetchEdgesByIDs(traversedEdgeIDs, discoveredIDs, params.RelationshipTypes)
		if err == nil {
			dbEdges = filterLayeredEdges(dbEdges, nodeMinDepth, params.Direction)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("failed to fetch traversed edges: %w", err)
	}

	// Synth Pod fan-out. Pods aren't reachable via the persisted-edge
	// CTE, so they are leaves: for every Node / Workload in the
	// *pre-filter* discovered set we read public.k8s_pods directly.
	// Using preFilterNodes (not dbNodes) is critical when the caller
	// restricts to ["Pod"] — the post-filter wipes the parents, but
	// we still want to fan out from them. Honour MaxNodes — if the
	// fan-out would push us past the cap, truncate and flag the
	// response accordingly.
	if s.podSynth != nil && includesPod(params.NodeTypes) {
		// Restrict the fan-out to the traversal's seed nodes (explicit
		// node_ids, or the inline-search matches). Workloads/Nodes merely
		// reached during BFS don't drag in their pods.
		seedSet := make(map[string]struct{}, len(seedNodeIDs))
		for _, id := range seedNodeIDs {
			seedSet[id] = struct{}{}
		}
		synthPods, synthEdges := s.fanOutPodsForNodesAndWorkloads(preFilterNodes, seedSet)
		if len(synthPods) > 0 {
			remaining := params.MaxNodes - len(dbNodes)
			if remaining < 0 {
				remaining = 0
			}
			if len(synthPods) > remaining {
				truncated = true
				totalDiscovered += len(synthPods)
				keepIDs := make(map[string]struct{}, remaining)
				for _, p := range synthPods[:remaining] {
					keepIDs[p.ID] = struct{}{}
				}
				kept := synthEdges[:0]
				for _, e := range synthEdges {
					if _, ok := keepIDs[e.SourceNodeID]; ok {
						kept = append(kept, e)
						continue
					}
					if _, ok := keepIDs[e.DestinationNodeID]; ok {
						kept = append(kept, e)
					}
				}
				synthPods = synthPods[:remaining]
				synthEdges = kept
			} else {
				totalDiscovered += len(synthPods)
			}
			dbNodes = append(dbNodes, synthPods...)
			dbEdges = append(dbEdges, synthEdges...)
		}
	}

	// Convert to slim response format
	accountMappings, err := s.getAccountMappings(tenantID)
	if err != nil {
		s.logger.Warn("failed to get account mappings for traverse", "error", err)
		accountMappings = make(map[string]string)
	}

	kgNodes := ConvertDbNodesToKgNodesWithAccountNames(dbNodes, accountMappings)
	kgEdges := ConvertDbEdgesToKgEdges(dbEdges)
	kg := KnowledgeGraph{
		Nodes:       kgNodes,
		Edges:       kgEdges,
		TenantID:    tenantID,
		GeneratedAt: time.Now(),
	}

	return &TraverseResponse{
		Graph:           ConvertKnowledgeGraphToSlim(kg),
		SeedNodeIDs:     seedNodeIDs,
		Truncated:       truncated,
		TotalDiscovered: totalDiscovered,
	}, nil
}

// filterLayeredEdges keeps only edges that connect consecutive BFS layers in
// the requested direction. For downstream traversal a tree edge has
// depth(dst) = depth(src)+1; for upstream the inverse; for both, |Δdepth|=1.
// Edges between two nodes at the same min-depth (siblings) and edges that
// point against the BFS frontier are dropped. This keeps the response a
// layered DAG of dependency relations rather than the induced subgraph.
func filterLayeredEdges(edges []*DbEdge, nodeMinDepth map[string]int, direction TraverseDirection) []*DbEdge {
	if len(edges) == 0 {
		return edges
	}
	keep := func(srcDepth, dstDepth int) bool {
		switch direction {
		case TraverseDirectionDownstream:
			return dstDepth == srcDepth+1
		case TraverseDirectionUpstream:
			return srcDepth == dstDepth+1
		case TraverseDirectionBoth:
			d := srcDepth - dstDepth
			return d == 1 || d == -1
		}
		return false
	}
	filtered := edges[:0]
	for _, e := range edges {
		sd, sok := nodeMinDepth[e.SourceNodeID]
		dd, dok := nodeMinDepth[e.DestinationNodeID]
		if !sok || !dok {
			continue
		}
		// Twins seeded together sit at depth 0; the SAME_AS link between them is
		// the one same-layer edge worth drawing. An undirected edge was walked
		// from whichever end the BFS reached first.
		if keep(sd, dd) || (sd == 0 && dd == 0 && e.RelationshipType == RelationshipSameAs) ||
			(IsUndirectedRelationship(e.RelationshipType) && keep(dd, sd)) {
			filtered = append(filtered, e)
		}
	}
	return filtered
}

// addBridgeEdges reconnects a layered forest produced by filterLayeredEdges.
//
// With multiple seed nodes the layered filter keeps one tree per seed and drops
// every edge that links them (those edges sit between equal-depth nodes, so
// |Δdepth| ≠ 1, and at shallow traversal depths are never even walked). The
// result is several disconnected trees even when the underlying graph connects
// the selected seeds.
//
// candidateEdges is the induced edge set over the discovered nodes (every edge
// whose endpoints are both in the result). Treating the layered edges as the
// spanning forest, we add the minimal set of remaining edges that join two
// otherwise-separate trees — a union-find spanning step. This keeps the layered
// tree shape intact while guaranteeing the selected seeds render as one
// connected component wherever the graph actually connects them. Candidates are
// processed in a stable edge-id order so the chosen bridge is deterministic.
func addBridgeEdges(layeredEdges, candidateEdges []*DbEdge) []*DbEdge {
	if len(candidateEdges) == 0 {
		return layeredEdges
	}

	parent := make(map[string]string)
	var find func(string) string
	find = func(x string) string {
		p, ok := parent[x]
		if !ok {
			parent[x] = x
			return x
		}
		if p != x {
			parent[x] = find(p)
		}
		return parent[x]
	}
	union := func(a, b string) bool {
		ra, rb := find(a), find(b)
		if ra == rb {
			return false
		}
		parent[ra] = rb
		return true
	}

	// Seed the forest with the layered edges so each seed's tree is one component.
	layeredIDs := make(map[string]struct{}, len(layeredEdges))
	for _, e := range layeredEdges {
		layeredIDs[e.ID] = struct{}{}
		union(e.SourceNodeID, e.DestinationNodeID)
	}

	// Consider only the dropped (non-layered) induced edges as bridge candidates,
	// in a deterministic order.
	bridgeCandidates := make([]*DbEdge, 0, len(candidateEdges))
	for _, e := range candidateEdges {
		if _, isLayered := layeredIDs[e.ID]; !isLayered {
			bridgeCandidates = append(bridgeCandidates, e)
		}
	}
	sort.Slice(bridgeCandidates, func(i, j int) bool {
		return bridgeCandidates[i].ID < bridgeCandidates[j].ID
	})

	result := layeredEdges
	for _, e := range bridgeCandidates {
		// Keep an edge only when it joins two currently-separate trees, so we add
		// the fewest edges needed to connect the selected seeds.
		if union(e.SourceNodeID, e.DestinationNodeID) {
			result = append(result, e)
		}
	}
	return result
}

// fetchEdgesByIDs retrieves a specific set of edges by ID, restricted to those
// whose source and destination both still belong to surviveNodeIDs (so trims
// from a post-traversal NodeTypes filter are honored). An optional relationship
// type filter narrows the result. Returns an empty slice when edgeIDs is empty.
func (s *Service) fetchEdgesByIDs(edgeIDs, surviveNodeIDs []string, relationshipTypes []string) ([]*DbEdge, error) {
	if len(edgeIDs) == 0 {
		return []*DbEdge{}, nil
	}

	query := `
		SELECT id, created_at, updated_at, relationship_type, properties,
			   cloud_account_id, tenant_id, source_node_id, destination_node_id, level
		FROM knowledge_graph_edge
		WHERE id = ANY($1::uuid[])
		  AND source_node_id = ANY($2::uuid[])
		  AND destination_node_id = ANY($2::uuid[])
		  AND level = 'Tenant'
		  AND is_active = true
	`
	args := []interface{}{pq.Array(edgeIDs), pq.Array(surviveNodeIDs)}

	if len(relationshipTypes) > 0 {
		query += " AND relationship_type = ANY($3::text[])"
		args = append(args, pq.Array(relationshipTypes))
	}

	query += " ORDER BY created_at DESC"

	rows, err := s.dbManager.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query edges by IDs: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	var edges []*DbEdge
	for rows.Next() {
		edge := &DbEdge{}
		var propertiesJSON []byte
		var relationshipType string

		err := rows.Scan(
			&edge.ID, &edge.CreatedAt, &edge.UpdatedAt,
			&relationshipType, &propertiesJSON,
			&edge.CloudAccountID, &edge.TenantID,
			&edge.SourceNodeID, &edge.DestinationNodeID, &edge.Level,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan edge: %w", err)
		}
		if err := json.Unmarshal(propertiesJSON, &edge.Properties); err != nil {
			return nil, fmt.Errorf("failed to unmarshal edge properties: %w", err)
		}
		edge.RelationshipType = RelationshipType(relationshipType)
		edges = append(edges, edge)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating edge rows: %w", err)
	}

	return edges, nil
}

// fetchEdgesBetweenNodesFiltered retrieves edges between a node set with optional relationship type filter.
func (s *Service) fetchEdgesBetweenNodesFiltered(nodeIDs []string, relationshipTypes []string) ([]*DbEdge, error) {
	if len(nodeIDs) == 0 {
		return []*DbEdge{}, nil
	}

	// source / contributing_sources feed the impact path's coverage grading and
	// per-dependent provenance — without them every edge reads as single-source.
	query := `
		SELECT id, created_at, updated_at, relationship_type, properties,
			   cloud_account_id, tenant_id, source_node_id, destination_node_id, level,
			   source, contributing_sources
		FROM knowledge_graph_edge
		WHERE source_node_id = ANY($1::uuid[])
		  AND destination_node_id = ANY($1::uuid[])
		  AND level = 'Tenant'
		  AND is_active = true
	`
	args := []interface{}{pq.Array(nodeIDs)}

	if len(relationshipTypes) > 0 {
		query += " AND relationship_type = ANY($2::text[])"
		args = append(args, pq.Array(relationshipTypes))
	}

	query += " ORDER BY created_at DESC"

	rows, err := s.dbManager.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query filtered edges: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	var edges []*DbEdge
	for rows.Next() {
		edge := &DbEdge{}
		var propertiesJSON, contributingJSON []byte
		var relationshipType string
		var source sql.NullString

		err := rows.Scan(
			&edge.ID, &edge.CreatedAt, &edge.UpdatedAt,
			&relationshipType, &propertiesJSON,
			&edge.CloudAccountID, &edge.TenantID,
			&edge.SourceNodeID, &edge.DestinationNodeID, &edge.Level,
			&source, &contributingJSON,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan edge: %w", err)
		}
		if err := json.Unmarshal(propertiesJSON, &edge.Properties); err != nil {
			return nil, fmt.Errorf("failed to unmarshal edge properties: %w", err)
		}
		edge.Source = source.String
		if len(contributingJSON) > 0 {
			if err := json.Unmarshal(contributingJSON, &edge.ContributingSources); err != nil {
				return nil, fmt.Errorf("failed to unmarshal edge contributing_sources: %w", err)
			}
		}
		edge.RelationshipType = RelationshipType(relationshipType)
		edges = append(edges, edge)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating filtered edge rows: %w", err)
	}

	return edges, nil
}
