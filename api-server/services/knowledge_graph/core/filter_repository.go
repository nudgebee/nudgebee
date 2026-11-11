package core

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"nudgebee/services/internal/database"
	kgmodels "nudgebee/services/knowledge_graph/models"
	"nudgebee/services/security"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// FilterRepository handles knowledge graph filter operations
type FilterRepository struct {
	dbManager *database.DatabaseManager
	logger    *slog.Logger
}

// NewFilterRepository creates a new filter repository
func NewFilterRepository(dbManager *database.DatabaseManager, logger *slog.Logger) *FilterRepository {
	if logger == nil {
		logger = slog.Default()
	}
	return &FilterRepository{
		dbManager: dbManager,
		logger:    logger,
	}
}

// GetFilterForTenant retrieves the filter configuration for a tenant
// If filterName is provided, it returns that specific filter
// Otherwise, it returns the default filter or the first enabled filter
func (r *FilterRepository) GetFilterForTenant(ctx *security.RequestContext, tenantID string, filterName string) (*kgmodels.KnowledgeGraphTenantFilter, error) {
	var query string
	var args []interface{}

	if filterName != "" {
		// Get specific filter by name
		query = `
			SELECT id, tenant_id, filter_name, account_ids, sources, flow_sources,
				   filters, is_default, enabled, created_at, last_sync_version, last_sync_time
			FROM knowledge_graph_tenant_filters
			WHERE tenant_id = $1 AND filter_name = $2 AND enabled = true
		`
		args = []interface{}{tenantID, filterName}
	} else {
		// Get default filter or first enabled filter
		query = `
			SELECT id, tenant_id, filter_name, account_ids, sources, flow_sources,
				   filters, is_default, enabled, created_at, last_sync_version, last_sync_time
			FROM knowledge_graph_tenant_filters
			WHERE tenant_id = $1 AND enabled = true
			ORDER BY is_default DESC, created_at ASC
			LIMIT 1
		`
		args = []interface{}{tenantID}
	}

	row, err := r.dbManager.QueryRow(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to execute query: %w", err)
	}

	var filter kgmodels.KnowledgeGraphTenantFilter
	var accountIDsJSON, sourcesJSON, flowSourcesJSON, filtersJSON []byte

	err = row.Scan(
		&filter.ID,
		&filter.TenantID,
		&filter.FilterName,
		&accountIDsJSON,
		&sourcesJSON,
		&flowSourcesJSON,
		&filtersJSON,
		&filter.IsDefault,
		&filter.Enabled,
		&filter.CreatedAt,
		&filter.LastSyncVersion,
		&filter.LastSyncTimestamp,
	)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("no filter found for tenant %s: %w", tenantID, sql.ErrNoRows)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query filter: %w", err)
	}

	// Parse account_ids JSONB
	if accountIDsJSON != nil {
		if err := json.Unmarshal(accountIDsJSON, &filter.AccountIDs); err != nil {
			r.logger.Warn("failed to unmarshal account_ids JSON", "error", err)
			filter.AccountIDs = []string{}
		}
	} else {
		filter.AccountIDs = []string{}
	}

	// Parse sources JSONB
	if sourcesJSON != nil {
		if err := json.Unmarshal(sourcesJSON, &filter.Sources); err != nil {
			r.logger.Warn("failed to unmarshal sources JSON", "error", err)
			filter.Sources = []string{}
		}
	} else {
		filter.Sources = []string{}
	}

	// Parse flow_sources JSONB
	if flowSourcesJSON != nil {
		if err := json.Unmarshal(flowSourcesJSON, &filter.FlowSources); err != nil {
			r.logger.Warn("failed to unmarshal flow_sources JSON", "error", err)
			filter.FlowSources = []string{}
		}
	} else {
		filter.FlowSources = []string{}
	}

	// Parse filters JSONB
	if filtersJSON != nil {
		if err := json.Unmarshal(filtersJSON, &filter.Filters); err != nil {
			r.logger.Warn("failed to unmarshal filters JSON", "error", err)
			filter.Filters = make(map[string]interface{})
		}
	} else {
		filter.Filters = make(map[string]interface{})
	}

	r.logger.Info("retrieved filter for tenant",
		"tenant_id", tenantID,
		"filter_name", filter.FilterName,
		"account_count", len(filter.AccountIDs),
		"sources", filter.Sources,
		"flow_sources", filter.FlowSources)

	return &filter, nil
}

// GetAllFiltersForTenant retrieves all filter configurations for a tenant
func (r *FilterRepository) GetAllFiltersForTenant(ctx *security.RequestContext, tenantID string) ([]*kgmodels.KnowledgeGraphTenantFilter, error) {
	query := `
		SELECT id, tenant_id, filter_name, account_ids, sources, flow_sources,
			   filters, is_default, enabled, created_at, last_sync_version, last_sync_time
		FROM knowledge_graph_tenant_filters
		WHERE tenant_id = $1
		ORDER BY is_default DESC, filter_name ASC
	`

	rows, err := r.dbManager.Query(query, tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to query filters: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			r.logger.Warn("failed to close rows", "error", closeErr)
		}
	}()

	var filters []*kgmodels.KnowledgeGraphTenantFilter
	for rows.Next() {
		var filter kgmodels.KnowledgeGraphTenantFilter
		var accountIDsJSON, sourcesJSON, flowSourcesJSON, filtersJSON []byte

		err := rows.Scan(
			&filter.ID,
			&filter.TenantID,
			&filter.FilterName,
			&accountIDsJSON,
			&sourcesJSON,
			&flowSourcesJSON,
			&filtersJSON,
			&filter.IsDefault,
			&filter.Enabled,
			&filter.CreatedAt,
			&filter.LastSyncVersion,
			&filter.LastSyncTimestamp,
		)
		if err != nil {
			r.logger.Warn("failed to scan filter row", "error", err)
			continue
		}

		// Parse account_ids JSONB
		if accountIDsJSON != nil {
			if err := json.Unmarshal(accountIDsJSON, &filter.AccountIDs); err != nil {
				r.logger.Warn("failed to unmarshal account_ids JSON", "error", err)
				filter.AccountIDs = []string{}
			}
		} else {
			filter.AccountIDs = []string{}
		}

		// Parse sources JSONB
		if sourcesJSON != nil {
			if err := json.Unmarshal(sourcesJSON, &filter.Sources); err != nil {
				r.logger.Warn("failed to unmarshal sources JSON", "error", err)
				filter.Sources = []string{}
			}
		} else {
			filter.Sources = []string{}
		}

		// Parse flow_sources JSONB
		if flowSourcesJSON != nil {
			if err := json.Unmarshal(flowSourcesJSON, &filter.FlowSources); err != nil {
				r.logger.Warn("failed to unmarshal flow_sources JSON", "error", err)
				filter.FlowSources = []string{}
			}
		} else {
			filter.FlowSources = []string{}
		}

		// Parse filters JSONB
		if filtersJSON != nil {
			if err := json.Unmarshal(filtersJSON, &filter.Filters); err != nil {
				r.logger.Warn("failed to unmarshal filters JSON", "error", err)
				filter.Filters = make(map[string]interface{})
			}
		} else {
			filter.Filters = make(map[string]interface{})
		}

		filters = append(filters, &filter)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate filters: %w", err)
	}

	return filters, nil
}

// CreateFilter creates a new filter configuration for a tenant
func (r *FilterRepository) CreateFilter(ctx *security.RequestContext, filter *kgmodels.KnowledgeGraphTenantFilter) error {
	// Marshal all JSONB fields
	accountIDsJSON, err := json.Marshal(filter.AccountIDs)
	if err != nil {
		return fmt.Errorf("failed to marshal account_ids: %w", err)
	}

	sourcesJSON, err := json.Marshal(filter.Sources)
	if err != nil {
		return fmt.Errorf("failed to marshal sources: %w", err)
	}

	flowSourcesJSON, err := json.Marshal(filter.FlowSources)
	if err != nil {
		return fmt.Errorf("failed to marshal flow_sources: %w", err)
	}

	filtersJSON, err := json.Marshal(filter.Filters)
	if err != nil {
		return fmt.Errorf("failed to marshal filters: %w", err)
	}

	query := `
		INSERT INTO knowledge_graph_tenant_filters (
			tenant_id, filter_name, account_ids, sources, flow_sources,
			filters, is_default, enabled, last_sync_version
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING id, created_at
	`

	row, err := r.dbManager.QueryRow(
		query,
		filter.TenantID,
		filter.FilterName,
		accountIDsJSON,
		sourcesJSON,
		flowSourcesJSON,
		filtersJSON,
		filter.IsDefault,
		filter.Enabled,
		0, // Initialize last_sync_version to 0
	)
	if err != nil {
		return fmt.Errorf("failed to execute insert query: %w", err)
	}

	err = row.Scan(&filter.ID, &filter.CreatedAt)

	if err != nil {
		return fmt.Errorf("failed to create filter: %w", err)
	}

	r.logger.Info("created filter for tenant",
		"tenant_id", filter.TenantID,
		"filter_name", filter.FilterName,
		"filter_id", filter.ID)

	return nil
}

// UpdateFilter updates an existing filter configuration
func (r *FilterRepository) UpdateFilter(ctx *security.RequestContext, filter *kgmodels.KnowledgeGraphTenantFilter) error {
	// Marshal all JSONB fields
	accountIDsJSON, err := json.Marshal(filter.AccountIDs)
	if err != nil {
		return fmt.Errorf("failed to marshal account_ids: %w", err)
	}

	sourcesJSON, err := json.Marshal(filter.Sources)
	if err != nil {
		return fmt.Errorf("failed to marshal sources: %w", err)
	}

	flowSourcesJSON, err := json.Marshal(filter.FlowSources)
	if err != nil {
		return fmt.Errorf("failed to marshal flow_sources: %w", err)
	}

	filtersJSON, err := json.Marshal(filter.Filters)
	if err != nil {
		return fmt.Errorf("failed to marshal filters: %w", err)
	}

	query := `
		UPDATE knowledge_graph_tenant_filters
		SET account_ids = $1,
			sources = $2,
			flow_sources = $3,
			filters = $4,
			is_default = $5,
			enabled = $6
		WHERE id = $7 AND tenant_id = $8
	`

	result, err := r.dbManager.Exec(
		query,
		accountIDsJSON,
		sourcesJSON,
		flowSourcesJSON,
		filtersJSON,
		filter.IsDefault,
		filter.Enabled,
		filter.ID,
		filter.TenantID,
	)

	if err != nil {
		return fmt.Errorf("failed to update filter: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("filter not found")
	}

	r.logger.Info("updated filter for tenant",
		"tenant_id", filter.TenantID,
		"filter_id", filter.ID)

	return nil
}

// DeleteFilter deletes a filter configuration
func (r *FilterRepository) DeleteFilter(ctx *security.RequestContext, tenantID string, filterID uuid.UUID) error {
	query := `
		DELETE FROM knowledge_graph_tenant_filters
		WHERE id = $1 AND tenant_id = $2
	`

	result, err := r.dbManager.Exec(query, filterID, tenantID)
	if err != nil {
		return fmt.Errorf("failed to delete filter: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("filter not found")
	}

	r.logger.Info("deleted filter", "filter_id", filterID, "tenant_id", tenantID)
	return nil
}

// GetAllEnabledFilters retrieves all enabled filter configurations across all tenants
// This is used when no specific tenant_id is provided
func (r *FilterRepository) GetAllEnabledFilters(ctx *security.RequestContext) ([]*kgmodels.KnowledgeGraphTenantFilter, error) {
	query := `
		SELECT id, tenant_id, filter_name, account_ids, sources, flow_sources,
		       filters, is_default, enabled, created_at, last_sync_version, last_sync_time
		FROM knowledge_graph_tenant_filters
		WHERE enabled = true
		ORDER BY tenant_id ASC, is_default DESC, filter_name ASC
	`

	rows, err := r.dbManager.Query(query)
	if err != nil {
		return nil, fmt.Errorf("failed to query all enabled filters: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			r.logger.Warn("failed to close rows", "error", closeErr)
		}
	}()

	var filters []*kgmodels.KnowledgeGraphTenantFilter
	for rows.Next() {
		var filter kgmodels.KnowledgeGraphTenantFilter
		var accountIDsJSON, sourcesJSON, flowSourcesJSON, filtersJSON []byte

		err := rows.Scan(
			&filter.ID,
			&filter.TenantID,
			&filter.FilterName,
			&accountIDsJSON,
			&sourcesJSON,
			&flowSourcesJSON,
			&filtersJSON,
			&filter.IsDefault,
			&filter.Enabled,
			&filter.CreatedAt,
			&filter.LastSyncVersion,
			&filter.LastSyncTimestamp,
		)
		if err != nil {
			r.logger.Warn("failed to scan filter row", "error", err)
			continue
		}

		// Parse account_ids JSONB
		if accountIDsJSON != nil {
			if err := json.Unmarshal(accountIDsJSON, &filter.AccountIDs); err != nil {
				r.logger.Warn("failed to unmarshal account_ids JSON", "error", err)
				filter.AccountIDs = []string{}
			}
		} else {
			filter.AccountIDs = []string{}
		}

		// Parse sources JSONB
		if sourcesJSON != nil {
			if err := json.Unmarshal(sourcesJSON, &filter.Sources); err != nil {
				r.logger.Warn("failed to unmarshal sources JSON", "error", err)
				filter.Sources = []string{}
			}
		} else {
			filter.Sources = []string{}
		}

		// Parse flow_sources JSONB
		if flowSourcesJSON != nil {
			if err := json.Unmarshal(flowSourcesJSON, &filter.FlowSources); err != nil {
				r.logger.Warn("failed to unmarshal flow_sources JSON", "error", err)
				filter.FlowSources = []string{}
			}
		} else {
			filter.FlowSources = []string{}
		}

		// Parse filters JSONB
		if filtersJSON != nil {
			if err := json.Unmarshal(filtersJSON, &filter.Filters); err != nil {
				r.logger.Warn("failed to unmarshal filters JSON", "error", err)
				filter.Filters = make(map[string]interface{})
			}
		} else {
			filter.Filters = make(map[string]interface{})
		}

		filters = append(filters, &filter)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate enabled filters: %w", err)
	}

	r.logger.Info("retrieved all enabled filters",
		"filter_count", len(filters))

	return filters, nil
}

// UpdateSyncVersion updates the sync version for a tenant filter
func (r *FilterRepository) UpdateSyncVersion(ctx *security.RequestContext, filterID uuid.UUID, newVersion int64) error {
	query := `
		UPDATE knowledge_graph_tenant_filters
		SET last_sync_version = $1,
			last_sync_time = NOW()
		WHERE id = $2
	`

	result, err := r.dbManager.Exec(query, newVersion, filterID)
	if err != nil {
		return fmt.Errorf("failed to update sync version: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("filter not found with id %s", filterID)
	}

	r.logger.Info("updated sync version for filter",
		"filter_id", filterID,
		"new_version", newVersion)

	return nil
}

func (r *FilterRepository) UpdateSyncTimeOnly(ctx *security.RequestContext, filterID uuid.UUID, newVersion int64) error {
	query := `
		UPDATE knowledge_graph_tenant_filters
		SET last_sync_time = NOW()
		WHERE id = $2
	`
	result, err := r.dbManager.Exec(query, newVersion, filterID)
	if err != nil {
		return fmt.Errorf("failed to update sync version: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("filter not found with id %s", filterID)
	}

	r.logger.Info("updated sync version for filter",
		"filter_id", filterID,
		"new_version", newVersion)

	return nil
}

// GetAllEnabledFiltersForTenant retrieves all enabled filter configurations for a specific tenant
func (r *FilterRepository) GetAllEnabledFiltersForTenant(ctx *security.RequestContext, tenantID string) ([]*kgmodels.KnowledgeGraphTenantFilter, error) {
	query := `
		SELECT id, tenant_id, filter_name, account_ids, sources, flow_sources,
		       filters, is_default, enabled, created_at, last_sync_version, last_sync_time
		FROM knowledge_graph_tenant_filters
		WHERE tenant_id = $1 AND enabled = true
		ORDER BY is_default DESC, filter_name ASC
	`

	rows, err := r.dbManager.Query(query, tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to query enabled filters for tenant: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			r.logger.Warn("failed to close rows", "error", closeErr)
		}
	}()

	var filters []*kgmodels.KnowledgeGraphTenantFilter
	for rows.Next() {
		var filter kgmodels.KnowledgeGraphTenantFilter
		var accountIDsJSON, sourcesJSON, flowSourcesJSON, filtersJSON []byte

		err := rows.Scan(
			&filter.ID,
			&filter.TenantID,
			&filter.FilterName,
			&accountIDsJSON,
			&sourcesJSON,
			&flowSourcesJSON,
			&filtersJSON,
			&filter.IsDefault,
			&filter.Enabled,
			&filter.CreatedAt,
			&filter.LastSyncVersion,
			&filter.LastSyncTimestamp,
		)
		if err != nil {
			r.logger.Warn("failed to scan filter row", "error", err)
			continue
		}

		// Parse account_ids JSONB
		if accountIDsJSON != nil {
			if err := json.Unmarshal(accountIDsJSON, &filter.AccountIDs); err != nil {
				r.logger.Warn("failed to unmarshal account_ids JSON", "error", err)
				filter.AccountIDs = []string{}
			}
		} else {
			filter.AccountIDs = []string{}
		}

		// Parse sources JSONB
		if sourcesJSON != nil {
			if err := json.Unmarshal(sourcesJSON, &filter.Sources); err != nil {
				r.logger.Warn("failed to unmarshal sources JSON", "error", err)
				filter.Sources = []string{}
			}
		} else {
			filter.Sources = []string{}
		}

		// Parse flow_sources JSONB
		if flowSourcesJSON != nil {
			if err := json.Unmarshal(flowSourcesJSON, &filter.FlowSources); err != nil {
				r.logger.Warn("failed to unmarshal flow_sources JSON", "error", err)
				filter.FlowSources = []string{}
			}
		} else {
			filter.FlowSources = []string{}
		}

		// Parse filters JSONB
		if filtersJSON != nil {
			if err := json.Unmarshal(filtersJSON, &filter.Filters); err != nil {
				r.logger.Warn("failed to unmarshal filters JSON", "error", err)
				filter.Filters = make(map[string]interface{})
			}
		} else {
			filter.Filters = make(map[string]interface{})
		}

		filters = append(filters, &filter)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate enabled filters for tenant: %w", err)
	}

	r.logger.Info("retrieved enabled filters for tenant",
		"tenant_id", tenantID,
		"filter_count", len(filters))

	return filters, nil
}

// UpsertResult is returned from UpsertDefaultFilterForTenant so the caller (and UI)
// can show what was deactivated by the save.
type UpsertResult struct {
	FilterID           uuid.UUID
	RemovedAccounts    []string
	RemovedFlowSources []string // includes switchable sources switched off
	// Filter contents before this save, as stored (the "empty == all" sentinel
	// is NOT expanded). Carried out so the caller can audit prev -> new without
	// re-reading the row it just overwrote.
	PreviousAccountIDs            []string
	PreviousFlowSources           []string
	PreviousSwitchedOnFlowSources []string
	SwitchedOnFlowSources         []string // after the save
}

// FilterKeyFlowSourceSwitches is the key in a tenant filter's `filters` JSONB
// holding the tenant's saved switches for the switchable flow sources (see
// switchableFlowSources in service.go), as {"<source>": true|false}; a source
// with no saved switch has its default. It lives in the existing JSONB, not a
// new column, because every filter query names its columns and pods start
// before the migration hook runs: a new column would fail every filter read in
// that window.
const FilterKeyFlowSourceSwitches = "flow_source_switches"

// FilterSwitchedOnFlowSources returns the switchable flow sources switched on
// for a filter (its saved switches, else each source's default), sorted. A nil
// filter has the defaults.
func FilterSwitchedOnFlowSources(f *kgmodels.KnowledgeGraphTenantFilter) []string {
	var saved map[string]interface{}
	if f != nil {
		saved, _ = f.Filters[FilterKeyFlowSourceSwitches].(map[string]interface{})
	}
	out := []string{}
	for _, name := range SwitchableFlowSourceNames() {
		on := SwitchableFlowSourceDefault(name)
		if v, ok := saved[name].(bool); ok {
			on = v
		}
		if on {
			out = append(out, name)
		}
	}
	return out
}

// toggleableFlowSources is the set of flow sources a tenant can turn on/off from the
// KG Coverage UI. It mirrors FLOW_SOURCES in
// app/src/components/knowledge-graph/KGCoverageTab.jsx and deliberately excludes the
// always-on sources (see alwaysOnFlowSources in service.go, e.g. "manual"), which
// can't be toggled and must never be soft-deleted by a save. Used to expand an empty
// (= "all") flow_sources filter into its concrete members when computing what a save
// removed. Keep in sync with the UI list and the registered flow sources in
// knowledge_graph/flow_sources/.
var toggleableFlowSources = []string{"azure-cosmos-dataplane", "azure-mysql-dataplane", "azure-postgres-dataplane", "azure-sql-dataplane", "azure-storage-dataplane", "datadog-apm", "ebpf", "elastic-apm", "newrelic-apm", "traces"}

// ToggleableFlowSources returns a copy of the flow source names the Coverage tab
// offers as checkboxes.
func ToggleableFlowSources() []string {
	return append([]string(nil), toggleableFlowSources...)
}

// expandIfEmpty returns universe when sel is empty, otherwise sel. An empty
// account_ids / flow_sources list means "all" everywhere the filter is consumed, so
// this collapses that sentinel into the concrete set before a set-difference.
func expandIfEmpty(sel, universe []string) []string {
	if len(sel) == 0 {
		return universe
	}
	return sel
}

// UpsertDefaultFilterForTenant updates (or creates) the tenant's default knowledge
// graph filter row and cascade-soft-deletes any nodes/edges belonging to removed
// account_ids or removed flow_sources.
//
// Save semantics:
//   - Removed account_id   → UPDATE knowledge_graph_node  SET is_active=false WHERE cloud_account_id=...
//     UPDATE knowledge_graph_edge  SET is_active=false WHERE cloud_account_id=...
//   - Removed flow_source  → UPDATE knowledge_graph_edge  SET is_active=false WHERE properties->>'created_by_flow_source'=...
//     (flow sources tag edges via base_flow_source.CreateEdge)
//   - Added account_id / flow_source → no-op here. The next BuildGraphs cron run
//     re-emits matching nodes/edges and the existing UPSERT path flips is_active=true.
//
// Switchable flow sources (switchableFlowSources) are not part of flowSources,
// whose empty list means "all default sources"; switchedOn lists the ones to
// switch on, every other one is switched off, and nil keeps the stored switches
// (a client that doesn't send them). Switching one off soft-deletes its edges
// like a removed flow source.
//
// We deliberately DO NOT bump last_sync_version — this is a user-driven removal,
// not a sync. The `enabled` field is always written as true; tenant-level on/off
// is governed by an existing feature flag, not this UI.
func (r *FilterRepository) UpsertDefaultFilterForTenant(
	ctx *security.RequestContext,
	tenantID string,
	accountIDs []string,
	flowSources []string,
	switchedOn []string,
) (*UpsertResult, error) {
	tenantUUID, err := uuid.Parse(tenantID)
	if err != nil {
		return nil, fmt.Errorf("invalid tenant_id %q: %w", tenantID, err)
	}
	for _, name := range flowSources {
		if IsSwitchableFlowSource(name) {
			return nil, fmt.Errorf("flow source %q is switched through switched_on_flow_sources, not flow_sources", name)
		}
	}
	for _, name := range switchedOn {
		if !IsSwitchableFlowSource(name) {
			return nil, fmt.Errorf("%q is not a switchable flow source", name)
		}
	}

	existing, getErr := r.GetFilterForTenant(ctx, tenantID, "")
	if getErr != nil && !isNoRowsError(getErr) {
		return nil, fmt.Errorf("failed to load existing filter: %w", getErr)
	}

	var removedAccounts, removedFlowSources []string
	var previousAccountIDs, previousFlowSources []string
	previousSwitchedOn := FilterSwitchedOnFlowSources(existing)

	if existing != nil {
		previousAccountIDs = existing.AccountIDs
		previousFlowSources = existing.FlowSources
		// An empty account_ids / flow_sources list means "all" (that's how the
		// build path resolves it), so a plain set-difference is wrong here: the
		// nightly cron pre-creates the default row with empty arrays, so for almost
		// every tenant `existing` is empty(=all). Diffing []→[subset] would compute
		// "nothing removed" and the deselected items would never be deactivated.
		// Expand both sides to their concrete universe before diffing so a removal
		// from the default "all" state correctly cascade-soft-deletes.
		allAccountIDs, accErr := r.getActiveAccountIDsForTenant(tenantID)
		if accErr != nil {
			return nil, fmt.Errorf("failed to load active accounts for filter diff: %w", accErr)
		}
		removedAccounts = stringSliceDiff(
			expandIfEmpty(existing.AccountIDs, allAccountIDs),
			expandIfEmpty(accountIDs, allAccountIDs),
		)
		removedFlowSources = stringSliceDiff(
			expandIfEmpty(existing.FlowSources, toggleableFlowSources),
			expandIfEmpty(flowSources, toggleableFlowSources),
		)

		if switchedOn != nil {
			removedFlowSources = append(removedFlowSources, stringSliceDiff(previousSwitchedOn, switchedOn)...)
			if existing.Filters == nil {
				existing.Filters = map[string]interface{}{}
			}
			existing.Filters[FilterKeyFlowSourceSwitches] = flowSourceSwitches(switchedOn)
		}

		existing.AccountIDs = accountIDs
		existing.FlowSources = flowSources
		existing.Enabled = true
		if err := r.UpdateFilter(ctx, existing); err != nil {
			return nil, fmt.Errorf("failed to update filter: %w", err)
		}
	} else {
		newFilter := &kgmodels.KnowledgeGraphTenantFilter{
			TenantID:    tenantUUID,
			FilterName:  "default",
			AccountIDs:  accountIDs,
			Sources:     []string{"aws", "k8s", "azure", "gcp", "selfhosted"},
			FlowSources: flowSources,
			Filters:     map[string]interface{}{},
			IsDefault:   true,
			Enabled:     true,
		}
		if switchedOn != nil {
			// With no row the tenant built with the defaults (previousSwitchedOn),
			// so switching a default-on source off still removes its edges.
			removedFlowSources = stringSliceDiff(previousSwitchedOn, switchedOn)
			newFilter.Filters[FilterKeyFlowSourceSwitches] = flowSourceSwitches(switchedOn)
		}
		if err := r.CreateFilter(ctx, newFilter); err != nil {
			return nil, fmt.Errorf("failed to create default filter: %w", err)
		}
		existing = newFilter
	}

	if err := r.softDeleteRemovedAccounts(tenantID, removedAccounts); err != nil {
		return nil, err
	}
	if err := r.softDeleteRemovedFlowSources(tenantID, removedFlowSources); err != nil {
		return nil, err
	}

	return &UpsertResult{
		FilterID:                      existing.ID,
		RemovedAccounts:               removedAccounts,
		RemovedFlowSources:            removedFlowSources,
		PreviousAccountIDs:            previousAccountIDs,
		PreviousFlowSources:           previousFlowSources,
		PreviousSwitchedOnFlowSources: previousSwitchedOn,
		SwitchedOnFlowSources:         FilterSwitchedOnFlowSources(existing),
	}, nil
}

// flowSourceSwitches is the stored form of a save: every switchable source,
// on when listed. Saved in full, so a later change to a default doesn't flip a
// tenant's explicit choice. Values are interface{} so the in-memory form reads
// back like JSONB does.
func flowSourceSwitches(switchedOn []string) map[string]interface{} {
	out := make(map[string]interface{}, len(switchableFlowSources))
	for _, name := range SwitchableFlowSourceNames() {
		out[name] = slices.Contains(switchedOn, name)
	}
	return out
}

// softDeleteRemovedAccounts flips is_active=false on every node and edge whose
// cloud_account_id matches one of the removed accounts, scoped to this tenant.
// Uses batch UPDATE with ANY() to avoid N+1 round-trips (2 queries instead of 2*N).
func (r *FilterRepository) softDeleteRemovedAccounts(tenantID string, removedAccounts []string) error {
	if tenantID == "" {
		return fmt.Errorf("softDeleteRemovedAccounts: tenantID cannot be empty")
	}
	if len(removedAccounts) == 0 {
		return nil
	}

	nodeRes, err := r.dbManager.Exec(`
		UPDATE knowledge_graph_node
		SET is_active = false
		WHERE tenant_id = $1 AND cloud_account_id = ANY($2::uuid[]) AND is_active = true
	`, tenantID, pq.Array(removedAccounts))
	if err != nil {
		return fmt.Errorf("failed to deactivate nodes for accounts %v: %w", removedAccounts, err)
	}

	edgeRes, err := r.dbManager.Exec(`
		UPDATE knowledge_graph_edge
		SET is_active = false
		WHERE tenant_id = $1 AND cloud_account_id = ANY($2::uuid[]) AND is_active = true
	`, tenantID, pq.Array(removedAccounts))
	if err != nil {
		return fmt.Errorf("failed to deactivate edges for accounts %v: %w", removedAccounts, err)
	}

	nodeRows, _ := nodeRes.RowsAffected()
	edgeRows, _ := edgeRes.RowsAffected()
	r.logger.Info("kg: deactivated nodes/edges for removed accounts",
		"tenant_id", tenantID,
		"accounts", removedAccounts,
		"nodes", nodeRows,
		"edges", edgeRows)
	return nil
}

// softDeleteRemovedFlowSources flips is_active=false on every edge tagged with the
// removed flow_source. Flow sources tag edges in properties.created_by_flow_source
// (see base_flow_source.go CreateEdge), since the edge table has no top-level
// `source` column.
// Uses batch UPDATE with ANY() to avoid N round-trips (1 query instead of N).
func (r *FilterRepository) softDeleteRemovedFlowSources(tenantID string, removedFlowSources []string) error {
	if tenantID == "" {
		return fmt.Errorf("softDeleteRemovedFlowSources: tenantID cannot be empty")
	}
	if len(removedFlowSources) == 0 {
		return nil
	}

	res, err := r.dbManager.Exec(`
		UPDATE knowledge_graph_edge
		SET is_active = false
		WHERE tenant_id = $1
		  AND properties->>'created_by_flow_source' = ANY($2::text[])
		  AND is_active = true
	`, tenantID, pq.Array(removedFlowSources))
	if err != nil {
		return fmt.Errorf("failed to deactivate edges for flow_sources %v: %w", removedFlowSources, err)
	}
	rows, _ := res.RowsAffected()
	r.logger.Info("kg: deactivated edges for removed flow_sources",
		"tenant_id", tenantID,
		"flow_sources", removedFlowSources,
		"edges", rows)
	return nil
}

// getActiveAccountIDsForTenant returns the ids of every active cloud account for the
// tenant — the concrete universe an empty (= "all") account_ids filter expands to.
// Sourced from the same cloud_accounts table the Coverage UI lists from, so a
// computed "removed" set can never contain an account outside that universe.
func (r *FilterRepository) getActiveAccountIDsForTenant(tenantID string) ([]string, error) {
	if tenantID == "" {
		return nil, fmt.Errorf("getActiveAccountIDsForTenant: tenantID cannot be empty")
	}
	rows, err := r.dbManager.Query(
		`SELECT id::text FROM cloud_accounts WHERE tenant = $1 AND status = 'active'`,
		tenantID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query active accounts for tenant %s: %w", tenantID, err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			r.logger.Warn("failed to close rows", "error", closeErr)
		}
	}()

	var ids []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			return nil, fmt.Errorf("failed to scan account id: %w", scanErr)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// stringSliceDiff returns elements of `from` that are not present in `to`.
func stringSliceDiff(from, to []string) []string {
	keep := make(map[string]struct{}, len(to))
	for _, s := range to {
		keep[s] = struct{}{}
	}
	var removed []string
	for _, s := range from {
		if _, ok := keep[s]; !ok {
			removed = append(removed, s)
		}
	}
	return removed
}

// isNoRowsError returns true when the underlying error is sql.ErrNoRows or the
// "no filter found" error returned by GetFilterForTenant. We treat both as
// "tenant has no default filter yet — go create one".
func isNoRowsError(err error) bool {
	if err == nil {
		return false
	}
	if err == sql.ErrNoRows {
		return true
	}
	// GetFilterForTenant wraps ErrNoRows in fmt.Errorf with "no filter found"
	return strings.Contains(err.Error(), "no filter found")
}
