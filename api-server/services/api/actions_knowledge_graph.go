package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"nudgebee/services/audit"
	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/flow_sources"
	kgmodels "nudgebee/services/knowledge_graph/models"
	kgqueue "nudgebee/services/knowledge_graph/queue"
	"nudgebee/services/knowledge_graph/sources"
	_ "nudgebee/services/knowledge_graph/sources/aws"        // register AWS source factory (init side-effect)
	_ "nudgebee/services/knowledge_graph/sources/azure"      // register Azure source factory (init side-effect)
	_ "nudgebee/services/knowledge_graph/sources/gcp"        // register GCP source factory (init side-effect)
	_ "nudgebee/services/knowledge_graph/sources/github"     // register GitHub source factory (init side-effect)
	_ "nudgebee/services/knowledge_graph/sources/gitlab"     // register GitLab source factory (init side-effect)
	_ "nudgebee/services/knowledge_graph/sources/k8s"        // register K8s source factory (init side-effect)
	_ "nudgebee/services/knowledge_graph/sources/pagerduty"  // register PagerDuty source factory (init side-effect)
	_ "nudgebee/services/knowledge_graph/sources/selfhosted" // register self-hosted VM source factory (init side-effect)
	"nudgebee/services/security"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

func handleKnowledgeGraphAction(actionPayload *ActionRequest, c *gin.Context, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) {
	kgRequest, ok := actionPayload.Input["request"].(map[string]interface{})
	if !ok {
		if actionPayload.Action.Name == "build_knowledge_graph" || actionPayload.Action.Name == "kg_get_filter_options" || actionPayload.Action.Name == "kg_list_nodes" || actionPayload.Action.Name == "kg_get_tenant_filter" {
			kgRequest = make(map[string]interface{})
		} else {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "invalid_request_format")
			c.JSON(400, common.ErrorActionBadRequest("Invalid request format: input must contain a 'request' object"))
			return
		}
	}

	switch actionPayload.Action.Name {
	case "kg_get_complete_graph":
		// Parse filter request
		var filterRequest struct {
			AccountIDs            []string          `json:"account_ids,omitempty"`
			NodeTypes             []string          `json:"node_types,omitempty"`
			SpecificTypes         []string          `json:"specific_types,omitempty"`
			Labels                map[string]string `json:"labels,omitempty"`
			LabelKeys             []string          `json:"label_keys,omitempty"`
			Attributes            map[string]string `json:"attributes,omitempty"`
			AttributeKeys         []string          `json:"attribute_keys,omitempty"`
			OntologyAttributes    map[string]string `json:"ontology_attributes,omitempty"`
			OntologyAttributeKeys []string          `json:"ontology_attribute_keys,omitempty"`
			NodeIDs               []string          `json:"node_ids,omitempty"`
			Levels                int               `json:"levels,omitempty"` // 1, 2, or 3 - depth of neighbor traversal
			// Subgraph controls neighbor-mode edge shape. false (default when omitted) → BFS
			// spanning forest (only edges that connect consecutive depth layers, rooted at
			// NodeIDs); true → induced subgraph (every edge whose both endpoints are in the
			// discovered set). Pointer so we can distinguish "absent" from explicit "false".
			// Ignored when NodeIDs is empty.
			Subgraph *bool `json:"subgraph,omitempty"`
		}
		err := common.UnmarshalMapToStruct(kgRequest, &filterRequest)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "unmarshal_error")
			c.JSON(400, common.ErrorActionBadRequest("Invalid request format: "+err.Error()))
			return
		}

		// Build security context
		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "context_error")
			RespondError(c, err)
			return
		}

		tenant_id := ctx.GetSecurityContext().GetTenantId()

		dbManager, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "database_init_error")
			ctx.GetLogger().Error("failed to get database manager", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to initialize database: "+err.Error()))
			return
		}

		// Initialize knowledge graph service
		kgService := core.NewService(ctx, ctx.GetLogger(), dbManager)

		var kg core.KnowledgeGraph
		maxNodes := core.ReadMaxNodes()

		// If NodeIDs are present, get neighbors for those specific nodes only
		if len(filterRequest.NodeIDs) > 0 {
			// Validate and default levels parameter
			levels := filterRequest.Levels
			if levels == 0 {
				levels = 1 // Default to 1 level (direct neighbors)
			}
			if levels < 1 || levels > 3 {
				common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "invalid_levels")
				c.JSON(400, common.ErrorActionBadRequest("levels must be 1, 2, or 3"))
				return
			}

			// Default to spanning-tree mode when the flag is omitted. Callers that want
			// the dense induced subgraph (e.g. graph-density inspection) must opt in by
			// passing subgraph=true explicitly.
			subgraph := false
			if filterRequest.Subgraph != nil {
				subgraph = *filterRequest.Subgraph
			}

			ctx.GetLogger().Info("retrieving neighbors for specific nodes",
				"tenant_id", tenant_id,
				"node_ids", filterRequest.NodeIDs,
				"node_count", len(filterRequest.NodeIDs),
				"levels", levels,
				"node_types_filter", filterRequest.NodeTypes,
				"subgraph", subgraph)

			// Convert string node types to NodeType for filtering neighbors
			nodeTypes := make([]core.NodeType, len(filterRequest.NodeTypes))
			for i, nt := range filterRequest.NodeTypes {
				nodeTypes[i] = core.NodeType(nt)
			}

			kg, err = kgService.GetMultipleNodeNeighborsCapped(ctx, filterRequest.NodeIDs, levels, nodeTypes, subgraph, maxNodes)
			if errors.Is(err, core.ErrNodeLimitExceeded) {
				respondKGNodeLimitExceeded(c, ctx, maxNodes, err)
				return
			}
			if err != nil {
				common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "get_node_neighbors_error")
				ctx.GetLogger().Error("failed to get node neighbors from database", "error", err)
				c.JSON(400, common.ErrorActionBadRequest("Failed to retrieve node neighbors: "+err.Error()))
				return
			}

			ctx.GetLogger().Info("successfully retrieved node neighbors",
				"tenant_id", tenant_id,
				"requested_nodes", len(filterRequest.NodeIDs),
				"nodes_count", len(kg.Nodes),
				"edges_count", len(kg.Edges))
		} else {
			// No NodeIDs specified, get complete graph with optional filters
			// Build filters object
			var filters *core.GraphFilters
			if len(filterRequest.AccountIDs) > 0 || len(filterRequest.NodeTypes) > 0 || len(filterRequest.SpecificTypes) > 0 || len(filterRequest.Labels) > 0 || len(filterRequest.LabelKeys) > 0 || len(filterRequest.Attributes) > 0 || len(filterRequest.AttributeKeys) > 0 || len(filterRequest.OntologyAttributes) > 0 || len(filterRequest.OntologyAttributeKeys) > 0 {
				// Convert string node types to NodeType
				nodeTypes := make([]core.NodeType, len(filterRequest.NodeTypes))
				for i, nt := range filterRequest.NodeTypes {
					nodeTypes[i] = core.NodeType(nt)
				}

				filters = &core.GraphFilters{
					AccountIDs:            filterRequest.AccountIDs,
					NodeTypes:             nodeTypes,
					SpecificTypes:         filterRequest.SpecificTypes,
					Labels:                filterRequest.Labels,
					LabelKeys:             filterRequest.LabelKeys,
					Attributes:            filterRequest.Attributes,
					AttributeKeys:         filterRequest.AttributeKeys,
					OntologyAttributes:    filterRequest.OntologyAttributes,
					OntologyAttributeKeys: filterRequest.OntologyAttributeKeys,
				}

				ctx.GetLogger().Info("applying filters to knowledge graph query",
					"account_ids", filterRequest.AccountIDs,
					"node_types", filterRequest.NodeTypes,
					"labels", filterRequest.Labels,
					"label_keys", filterRequest.LabelKeys,
					"attributes", filterRequest.Attributes,
					"attribute_keys", filterRequest.AttributeKeys)
			}

			// Retrieve complete graph from database using the core service layer with filters
			kg, err = kgService.GetCompleteGraphFromDatabaseWithFilters(ctx, tenant_id, filters, maxNodes)
			if errors.Is(err, core.ErrNodeLimitExceeded) {
				respondKGNodeLimitExceeded(c, ctx, maxNodes, err)
				return
			}
			if err != nil {
				common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "get_graph_error")
				ctx.GetLogger().Error("failed to get complete knowledge graph from database", "error", err)
				c.JSON(400, common.ErrorActionBadRequest("Failed to retrieve knowledge graph: "+err.Error()))
				return
			}

			ctx.GetLogger().Info("successfully retrieved complete knowledge graph",
				"tenant_id", tenant_id,
				"nodes_count", len(kg.Nodes),
				"edges_count", len(kg.Edges),
				"filters_applied", filters != nil)
		}

		c.JSON(200, map[string]any{
			"data": newKGAccountScope(ctx).filterSlimGraph(core.ConvertKnowledgeGraphToSlim(kg), filterRequest.NodeIDs),
		})
		return

	case "build_knowledge_graph":
		// Build security context (for logging/auth only)
		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "context_error")
			RespondError(c, err)
			return
		}

		// Check if a specific tenant_id was provided in the request
		specificTenantID := ""
		if tid, ok := kgRequest["tenant_id"].(string); ok && tid != "" {
			specificTenantID = tid
			ctx.GetLogger().Info("specific tenant_id provided for knowledge graph build", "tenant_id", specificTenantID)
		}

		// Optional scope: rebuild only these cloud accounts / sources. Naming an
		// account implies a single tenant, so fall back to the caller's own tenant
		// rather than fanning an account-scoped request out across every tenant.
		scopeAccountIDs := stringSliceFromPayload(kgRequest["account_ids"])
		scopeSources := stringSliceFromPayload(kgRequest["sources"])
		scopeFlowSources := stringSliceFromPayload(kgRequest["flow_sources"])
		if specificTenantID == "" && len(scopeAccountIDs) > 0 {
			specificTenantID = ctx.GetSecurityContext().GetTenantId()
		}

		// If a specific tenant is requested, queue only that tenant
		if specificTenantID != "" {
			if err := kgqueue.PublishKGUpdateMessage(ctx.GetContext(), kgqueue.KGUpdateMessage{
				TenantID:    specificTenantID,
				Source:      core.BuildRequestTriggerManual,
				AccountIDs:  scopeAccountIDs,
				Sources:     scopeSources,
				FlowSources: scopeFlowSources,
			}); err != nil {
				ctx.GetLogger().Error("failed to publish KG update message for specific tenant",
					"tenant_id", specificTenantID,
					"error", err)
				c.JSON(400, common.ErrorActionBadRequest("Failed to queue KG update for tenant: "+err.Error()))
				return
			}

			ctx.GetLogger().Info("queued KG update for specific tenant",
				"tenant_id", specificTenantID,
				"account_ids", scopeAccountIDs)

			message := fmt.Sprintf("Queued KG update for tenant %s", specificTenantID)
			if len(scopeAccountIDs) > 0 {
				message = fmt.Sprintf("Queued KG update for tenant %s, accounts %v", specificTenantID, scopeAccountIDs)
			}

			c.JSON(200, map[string]any{
				"data": map[string]any{
					"status":       "queued",
					"queued_count": 1,
					"failed_count": 0,
					"tenant_count": 1,
					"account_ids":  scopeAccountIDs,
					"message":      message,
				},
			})
			return
		}

		// Get database manager
		dbManager, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "database_init_error")
			ctx.GetLogger().Error("failed to get database manager", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to initialize database: "+err.Error()))
			return
		}

		// Get all enabled filters to find unique tenant IDs
		filterRepo := core.NewFilterRepository(dbManager, ctx.GetLogger())
		ctx.GetLogger().Info("starting knowledge graph build - fetching all enabled filters")
		filters, err := filterRepo.GetAllEnabledFilters(ctx)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "get_filters_error")
			ctx.GetLogger().Error("failed to get filters", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to retrieve filters: "+err.Error()))
			return
		}

		if len(filters) == 0 {
			c.JSON(200, map[string]any{
				"data": map[string]any{
					"status":       "no_tenants",
					"message":      "No enabled filters found in the system",
					"queued_count": 0,
				},
			})
			return
		}

		// Collect unique tenant IDs
		tenantIDSet := make(map[string]struct{})
		for _, f := range filters {
			tenantIDSet[f.TenantID.String()] = struct{}{}
		}

		// Publish message for each unique tenant
		queuedCount := 0
		failedCount := 0
		for tenantID := range tenantIDSet {
			if err := kgqueue.PublishKGUpdate(ctx.GetContext(), tenantID, "cron"); err != nil {
				ctx.GetLogger().Error("failed to publish KG update message",
					"tenant_id", tenantID,
					"error", err)
				failedCount++
			} else {
				queuedCount++
			}
		}

		ctx.GetLogger().Info("queued KG update messages",
			"total_tenants", len(tenantIDSet),
			"queued", queuedCount,
			"failed", failedCount)

		c.JSON(200, map[string]any{
			"data": map[string]any{
				"status":       "queued",
				"queued_count": queuedCount,
				"failed_count": failedCount,
				"tenant_count": len(tenantIDSet),
				"message":      fmt.Sprintf("Queued KG updates for %d tenants", queuedCount),
			},
		})
		return

	case "kg_get_filter_options":
		// Build security context
		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "context_error")
			RespondError(c, err)
			return
		}

		tenantID := ctx.GetSecurityContext().GetTenantId()

		// Get database manager
		dbManager, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "database_init_error")
			ctx.GetLogger().Error("failed to get database manager", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to initialize database: "+err.Error()))
			return
		}

		// Initialize knowledge graph service
		kgService := core.NewService(ctx, ctx.GetLogger(), dbManager)

		// Parse optional graph filters
		var filterRequest struct {
			AccountIDs    []string          `json:"account_ids,omitempty"`
			NodeTypes     []string          `json:"node_types,omitempty"`
			Labels        map[string]string `json:"labels,omitempty"`
			LabelKeys     []string          `json:"label_keys,omitempty"`
			Attributes    map[string]string `json:"attributes,omitempty"`
			AttributeKeys []string          `json:"attribute_keys,omitempty"`
			NodeIDs       []string          `json:"node_ids,omitempty"`
			Levels        int               `json:"levels,omitempty"` // TODO: implement graph-depth scoping in GetFilterOptions
		}
		if err := common.UnmarshalMapToStruct(kgRequest, &filterRequest); err != nil {
			c.JSON(400, common.ErrorActionBadRequest("Invalid request format: "+err.Error()))
			return
		}

		var graphFilters *core.GraphFilters
		if len(filterRequest.AccountIDs) > 0 || len(filterRequest.NodeTypes) > 0 ||
			len(filterRequest.Labels) > 0 || len(filterRequest.LabelKeys) > 0 ||
			len(filterRequest.Attributes) > 0 || len(filterRequest.AttributeKeys) > 0 {
			nodeTypes := make([]core.NodeType, len(filterRequest.NodeTypes))
			for i, nt := range filterRequest.NodeTypes {
				nodeTypes[i] = core.NodeType(nt)
			}
			graphFilters = &core.GraphFilters{
				AccountIDs:    filterRequest.AccountIDs,
				NodeTypes:     nodeTypes,
				Labels:        filterRequest.Labels,
				LabelKeys:     filterRequest.LabelKeys,
				Attributes:    filterRequest.Attributes,
				AttributeKeys: filterRequest.AttributeKeys,
			}
		}

		// Get filter options
		filterOptions, err := kgService.GetFilterOptions(tenantID, graphFilters, filterRequest.NodeIDs)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "get_filter_options_error")
			ctx.GetLogger().Error("failed to get filter options", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to retrieve filter options: "+err.Error()))
			return
		}

		ctx.GetLogger().Info("successfully retrieved filter options",
			"tenant_id", tenantID,
			"account_ids_count", len(filterOptions.AccountIDs),
			"node_types_count", len(filterOptions.NodeTypes),
			"label_keys_count", len(filterOptions.LabelKeys),
			"attribute_keys_count", len(filterOptions.AttributeKeys))

		c.JSON(200, map[string]any{
			"data": filterOptions,
		})
		return

	case "kg_get_filter_values":
		// Build security context
		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "context_error")
			RespondError(c, err)
			return
		}

		tenantID := ctx.GetSecurityContext().GetTenantId()

		// Parse input from request
		requestData, ok := actionPayload.Input["request"].(map[string]interface{})
		if !ok {
			c.JSON(400, common.ErrorActionBadRequest("Invalid request format: input must contain a 'request' object"))
			return
		}

		// Extract filter_type and filter_key, plus the currently-applied filters
		// used to scope the returned values (same shape as kg_get_filter_options).
		var input struct {
			FilterType    string            `json:"filter_type"`
			FilterKey     string            `json:"filter_key"`
			AccountIDs    []string          `json:"account_ids,omitempty"`
			NodeTypes     []string          `json:"node_types,omitempty"`
			Labels        map[string]string `json:"labels,omitempty"`
			LabelKeys     []string          `json:"label_keys,omitempty"`
			Attributes    map[string]string `json:"attributes,omitempty"`
			AttributeKeys []string          `json:"attribute_keys,omitempty"`
			NodeIDs       []string          `json:"node_ids,omitempty"`
		}

		err = common.UnmarshalMapToStruct(requestData, &input)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest("Invalid request format: "+err.Error()))
			return
		}

		// Validate input
		if input.FilterType == "" || input.FilterKey == "" {
			c.JSON(400, common.ErrorActionBadRequest("filter_type and filter_key are required"))
			return
		}

		var graphFilters *core.GraphFilters
		if len(input.AccountIDs) > 0 || len(input.NodeTypes) > 0 ||
			len(input.Labels) > 0 || len(input.LabelKeys) > 0 ||
			len(input.Attributes) > 0 || len(input.AttributeKeys) > 0 {
			nodeTypes := make([]core.NodeType, len(input.NodeTypes))
			for i, nt := range input.NodeTypes {
				nodeTypes[i] = core.NodeType(nt)
			}
			graphFilters = &core.GraphFilters{
				AccountIDs:    input.AccountIDs,
				NodeTypes:     nodeTypes,
				Labels:        input.Labels,
				LabelKeys:     input.LabelKeys,
				Attributes:    input.Attributes,
				AttributeKeys: input.AttributeKeys,
			}
		}

		// Get database manager
		dbManager, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "database_init_error")
			ctx.GetLogger().Error("failed to get database manager", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to initialize database: "+err.Error()))
			return
		}

		// Initialize knowledge graph service
		kgService := core.NewService(ctx, ctx.GetLogger(), dbManager)

		// Get filter values
		filterValues, err := kgService.GetFilterValues(tenantID, input.FilterType, input.FilterKey, graphFilters, input.NodeIDs)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "get_filter_values_error")
			ctx.GetLogger().Error("failed to get filter values",
				"filter_type", input.FilterType,
				"filter_key", input.FilterKey,
				"error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to retrieve filter values: "+err.Error()))
			return
		}

		ctx.GetLogger().Info("successfully retrieved filter values",
			"tenant_id", tenantID,
			"filter_type", input.FilterType,
			"filter_key", input.FilterKey,
			"values_count", len(filterValues.Values))

		c.JSON(200, map[string]any{
			"data": filterValues,
		})
		return

	case "kg_get_node":
		var req struct {
			NodeID string `json:"node_id"`
		}
		err := common.UnmarshalMapToStruct(kgRequest, &req)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "unmarshal_error")
			c.JSON(400, common.ErrorActionBadRequest("Invalid request format: "+err.Error()))
			return
		}
		if req.NodeID == "" {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "missing_id")
			c.JSON(400, common.ErrorActionBadRequest("node_id is required"))
			return
		}
		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "context_error")
			RespondError(c, err)
			return
		}
		dbManager, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "database_init_error")
			ctx.GetLogger().Error("failed to get database manager", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to initialize database: "+err.Error()))
			return
		}
		kgService := core.NewService(ctx, ctx.GetLogger(), dbManager)
		node, err := kgService.GetNodeByID(req.NodeID)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "get_node_error")
			ctx.GetLogger().Error("failed to get node by id", "error", err, "id", req.NodeID)
			c.JSON(400, common.ErrorActionBadRequest("Failed to retrieve node: "+err.Error()))
			return
		}
		if node == nil {
			c.JSON(404, common.ErrorActionBadRequest("node not found"))
			return
		}
		c.JSON(200, map[string]any{"data": node})
		return

	case "kg_get_edge":
		var req struct {
			EdgeID string `json:"edge_id"`
			// Optional endpoints of the edge being asked for. Read only when
			// edge_id matches no stored row, to resolve the read-time-synthesized
			// Pod edges, whose uuid5 ID can't be reversed to its pod (#41504).
			SourceNodeID string `json:"source_node_id"`
			DestNodeID   string `json:"dest_node_id"`
		}
		err := common.UnmarshalMapToStruct(kgRequest, &req)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "unmarshal_error")
			c.JSON(400, common.ErrorActionBadRequest("Invalid request format: "+err.Error()))
			return
		}
		if req.EdgeID == "" {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "missing_id")
			c.JSON(400, common.ErrorActionBadRequest("edge_id is required"))
			return
		}
		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "context_error")
			RespondError(c, err)
			return
		}
		dbManager, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "database_init_error")
			ctx.GetLogger().Error("failed to get database manager", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to initialize database: "+err.Error()))
			return
		}
		kgService := core.NewService(ctx, ctx.GetLogger(), dbManager)
		edge, err := kgService.GetEdgeByIDWithEndpoints(req.EdgeID, req.SourceNodeID, req.DestNodeID)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "get_edge_error")
			ctx.GetLogger().Error("failed to get edge by id", "error", err, "id", req.EdgeID)
			c.JSON(400, common.ErrorActionBadRequest("Failed to retrieve edge: "+err.Error()))
			return
		}
		if edge == nil {
			c.JSON(404, common.ErrorActionBadRequest("edge not found"))
			return
		}
		c.JSON(200, map[string]any{"data": edge})
		return

	case "kg_search_nodes", "kg_list_nodes":
		var request core.SearchNodesParams
		if err := common.UnmarshalMapToStruct(kgRequest, &request); err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "unmarshal_error")
			c.JSON(400, common.ErrorActionBadRequest("Invalid request format: "+err.Error()))
			return
		}

		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "context_error")
			RespondError(c, err)
			return
		}

		dbManager, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "database_init_error")
			ctx.GetLogger().Error("failed to get database manager", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to initialize database: "+err.Error()))
			return
		}

		kgService := core.NewService(ctx, ctx.GetLogger(), dbManager)
		tenantID := ctx.GetSecurityContext().GetTenantId()

		result, err := kgService.SearchNodes(tenantID, request)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "search_nodes_error")
			ctx.GetLogger().Error("failed to search nodes", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to search nodes: "+err.Error()))
			return
		}
		newKGAccountScope(ctx).filterSearchNodes(result)

		ctx.GetLogger().Info("successfully searched nodes",
			"tenant_id", tenantID,
			"result_count", len(result.Nodes),
			"total_count", result.TotalCount)

		c.JSON(200, map[string]any{"data": result})
		return

	case "kg_traverse", "kg_list_path":
		var request core.TraverseParams
		if err := common.UnmarshalMapToStruct(kgRequest, &request); err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "unmarshal_error")
			c.JSON(400, common.ErrorActionBadRequest("Invalid request format: "+err.Error()))
			return
		}

		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "context_error")
			RespondError(c, err)
			return
		}

		dbManager, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "database_init_error")
			ctx.GetLogger().Error("failed to get database manager", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to initialize database: "+err.Error()))
			return
		}

		kgService := core.NewService(ctx, ctx.GetLogger(), dbManager)
		tenantID := ctx.GetSecurityContext().GetTenantId()

		result, err := kgService.TraverseDirectional(tenantID, request)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "traverse_error")
			ctx.GetLogger().Error("failed to traverse graph", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to traverse graph: "+err.Error()))
			return
		}
		result.Graph = newKGAccountScope(ctx).filterSlimGraph(result.Graph, result.SeedNodeIDs)

		ctx.GetLogger().Info("successfully traversed graph",
			"tenant_id", tenantID,
			"seed_nodes", len(result.SeedNodeIDs),
			"result_nodes", len(result.Graph.Nodes),
			"result_edges", len(result.Graph.Edges),
			"truncated", result.Truncated)

		c.JSON(200, map[string]any{"data": result})
		return

	case "kg_get_tenant_filter":
		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "context_error")
			RespondError(c, err)
			return
		}
		tenantID := ctx.GetSecurityContext().GetTenantId()

		dbManager, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "database_init_error")
			ctx.GetLogger().Error("failed to get database manager", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to initialize database: "+err.Error()))
			return
		}

		filterRepo := core.NewFilterRepository(dbManager, ctx.GetLogger())
		filter, err := filterRepo.GetFilterForTenant(ctx, tenantID, "")
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			// A failed read is not "no filter": answering exists=false here would
			// show the "all selected" defaults over the tenant's real filter.
			ctx.GetLogger().Error("failed to read default filter for tenant", "tenant_id", tenantID, "error", err)
			c.JSON(500, common.ErrorActionInternal("failed to read the knowledge graph filter"))
			return
		}
		if err != nil {
			// No row yet — return exists=false so the UI shows "all selected" defaults.
			ctx.GetLogger().Info("no default filter for tenant, returning empty", "tenant_id", tenantID)
			c.JSON(200, map[string]any{
				"exists":                   false,
				"id":                       nil,
				"account_ids":              []string{},
				"flow_sources":             []string{},
				"switched_on_flow_sources": core.FilterSwitchedOnFlowSources(nil),
				"enabled":                  true,
			})
			return
		}

		c.JSON(200, map[string]any{
			"exists":                   true,
			"id":                       filter.ID.String(),
			"account_ids":              filter.AccountIDs,
			"flow_sources":             filter.FlowSources,
			"switched_on_flow_sources": core.FilterSwitchedOnFlowSources(filter),
			"enabled":                  filter.Enabled,
		})
		return

	case "kg_upsert_tenant_filter":
		var req struct {
			AccountIDs  []string `json:"account_ids"`
			FlowSources []string `json:"flow_sources"`
			// nil (absent) keeps the stored switches, for clients that don't send them.
			SwitchedOnFlowSources []string `json:"switched_on_flow_sources"`
		}
		if err := common.UnmarshalMapToStruct(kgRequest, &req); err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "unmarshal_error")
			c.JSON(400, common.ErrorActionBadRequest("Invalid request format: "+err.Error()))
			return
		}

		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "context_error")
			RespondError(c, err)
			return
		}
		tenantID := ctx.GetSecurityContext().GetTenantId()

		dbManager, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "database_init_error")
			ctx.GetLogger().Error("failed to get database manager", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to initialize database: "+err.Error()))
			return
		}

		filterRepo := core.NewFilterRepository(dbManager, ctx.GetLogger())
		result, err := filterRepo.UpsertDefaultFilterForTenant(ctx, tenantID, req.AccountIDs, req.FlowSources, req.SwitchedOnFlowSources)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "upsert_filter_error")
			ctx.GetLogger().Error("failed to upsert tenant filter", "error", err)
			c.JSON(400, common.ErrorActionBadRequest("Failed to save knowledge graph settings: "+err.Error()))
			return
		}

		ctx.GetLogger().Info("upserted tenant filter",
			"tenant_id", tenantID,
			"filter_id", result.FilterID,
			"removed_accounts", result.RemovedAccounts,
			"removed_flow_sources", result.RemovedFlowSources)

		removedAccounts := result.RemovedAccounts
		if removedAccounts == nil {
			removedAccounts = []string{}
		}
		removedFlowSources := result.RemovedFlowSources
		if removedFlowSources == nil {
			removedFlowSources = []string{}
		}

		// Coverage edits deactivate nodes/edges on write and only reverse on the
		// next rebuild, so record who narrowed it and to what. Stored as-is:
		// an empty list is the "all" sentinel, and expanding it here would make
		// a tenant-wide default look like an explicit per-account pin.
		audit.LogChange(ctx, audit.ChangeInput{
			EventCategory: audit.EventCategoryKnowledgeGraph,
			EventType:     audit.EventTypeKGCoverageUpdate,
			EventAction:   audit.EventActionUpdate,
			TargetID:      result.FilterID.String(),
			TableName:     "knowledge_graph_tenant_filters",
			OldData: map[string]any{
				"account_ids":              result.PreviousAccountIDs,
				"flow_sources":             result.PreviousFlowSources,
				"switched_on_flow_sources": result.PreviousSwitchedOnFlowSources,
			},
			NewData: map[string]any{
				"account_ids":              req.AccountIDs,
				"flow_sources":             req.FlowSources,
				"switched_on_flow_sources": result.SwitchedOnFlowSources,
				"removed_accounts":         removedAccounts,
				"removed_flow_sources":     removedFlowSources,
			},
		})

		c.JSON(200, map[string]any{
			"id":                   result.FilterID.String(),
			"removed_accounts":     removedAccounts,
			"removed_flow_sources": removedFlowSources,
			"message":              "Knowledge graph settings saved.",
		})
		return

	case "kg_list_manual_dependencies":
		handleKgListManualDependencies(actionPayload, c, tracer, meter, logger)
		return
	case "kg_create_manual_dependency":
		handleKgCreateManualDependency(actionPayload, c, tracer, meter, logger)
		return
	case "kg_update_manual_dependency":
		handleKgUpdateManualDependency(actionPayload, c, tracer, meter, logger)
		return
	case "kg_delete_manual_dependency":
		handleKgDeleteManualDependency(actionPayload, c, tracer, meter, logger)
		return
	case "kg_resolve_manual_dependency":
		handleKgResolveManualDependency(actionPayload, c, tracer, meter, logger)
		return
	case "kg_reresolve_manual_dependency":
		handleKgReresolveManualDependency(actionPayload, c, tracer, meter, logger)
		return
	case "kg_reresolve_manual_dependencies":
		handleKgReresolveManualDependencies(actionPayload, c, tracer, meter, logger)
		return
	case "kg_delete_all_manual_dependencies":
		handleKgDeleteAllManualDependencies(actionPayload, c, tracer, meter, logger)
		return

	case "kg_get_manual_node_schema":
		handleKgGetManualNodeSchema(actionPayload, c, tracer, meter, logger)
		return
	case "kg_list_manual_nodes":
		handleKgListManualNodes(actionPayload, c, tracer, meter, logger)
		return
	case "kg_create_manual_node":
		handleKgCreateManualNode(actionPayload, c, tracer, meter, logger)
		return
	case "kg_update_manual_node":
		handleKgUpdateManualNode(actionPayload, c, tracer, meter, logger)
		return
	case "kg_delete_manual_node":
		handleKgDeleteManualNode(actionPayload, c, tracer, meter, logger)
		return
	case "kg_apply_manual_node_merge":
		handleKgApplyManualNodeMerge(actionPayload, c, tracer, meter, logger)
		return
	case "kg_create_manual_declarations":
		handleKgCreateManualDeclarations(actionPayload, c, tracer, meter, logger)
		return
	case "kg_delete_all_manual_nodes":
		handleKgDeleteAllManualNodes(actionPayload, c, tracer, meter, logger)
		return

	case "kg_list_node_roles":
		handleKgListNodeRoles(actionPayload, c, tracer, meter, logger)
		return
	case "kg_upsert_node_role":
		handleKgWriteNodeRole(actionPayload, c, tracer, meter, logger, true)
		return
	case "kg_delete_node_role":
		handleKgWriteNodeRole(actionPayload, c, tracer, meter, logger, false)
		return

	default:
		common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "unknown_action")
		c.JSON(400, common.ErrorActionBadRequest("Unknown action: "+actionPayload.Action.Name))
		return
	}
}

// processFiltersAsync processes all filters asynchronously
// Each filter may belong to different tenants
//
//nolint:unused // kept for reference, queue-based processing now used instead
func processFiltersAsync(ctx *security.RequestContext, kgService *core.Service, filters []*kgmodels.KnowledgeGraphTenantFilter, jobID string, cancel context.CancelFunc) {
	defer cancel() // Clean up context when goroutine completes
	logger := ctx.GetLogger()

	logger.Info("starting async filter processing",
		"job_id", jobID,
		"filter_count", len(filters))

	totalFilters := len(filters)
	successCount := 0
	failureCount := 0

	// Process each filter one by one
	for i, filter := range filters {
		if !filter.Enabled {
			logger.Info("skipping disabled filter",
				"job_id", jobID,
				"tenant_id", filter.TenantID.String(),
				"filter_name", filter.FilterName,
				"index", i+1,
				"total", totalFilters)
			continue
		}

		logger.Info("processing filter",
			"job_id", jobID,
			"tenant_id", filter.TenantID.String(),
			"filter_name", filter.FilterName,
			"index", i+1,
			"total", totalFilters)

		// Convert filter to build request
		accountIDs, sourcesFromFilter, flowSourcesFromFilter := filter.ToSlices()

		// Set time range for last 24 hours
		now := time.Now()
		timeRange := &core.TimeRange{
			StartTime: now.Add(-24 * time.Hour),
			EndTime:   now,
		}

		buildRequest := &core.BuildRequest{
			TenantID:    filter.TenantID.String(), // Use tenant_id from the filter
			AccountIDs:  accountIDs,
			Sources:     sourcesFromFilter,
			FlowSources: flowSourcesFromFilter,
			Filters:     make(map[string]string),
			SaveToDB:    true,      // Save to database
			TimeRange:   timeRange, // Last 24 hours
			// An object in the filters JSONB, so the string copy below skips it.
			SwitchedOnFlowSources: core.FilterSwitchedOnFlowSources(filter),
		}

		// Copy additional filters from JSONB
		if filter.Filters != nil {
			for key, value := range filter.Filters {
				if strVal, ok := value.(string); ok {
					buildRequest.Filters[key] = strVal
				}
			}
		}

		logger.Info("building knowledge graph for filter",
			"job_id", jobID,
			"tenant_id", filter.TenantID.String(),
			"filter_name", filter.FilterName,
			"account_ids", accountIDs,
			"sources", sourcesFromFilter,
			"flow_sources", flowSourcesFromFilter)

		// Register all sources for this specific request
		if err := sources.RegisterAllSourcesToService(kgService, "", "", ctx); err != nil {
			logger.Warn("failed to register sources",
				"job_id", jobID,
				"tenant_id", filter.TenantID.String(),
				"filter_name", filter.FilterName,
				"error", err)
		}

		// Register all flow sources
		if err := flow_sources.RegisterAllFlowSourcesToService(kgService, ctx); err != nil {
			logger.Warn("failed to register flow sources",
				"job_id", jobID,
				"tenant_id", filter.TenantID.String(),
				"filter_name", filter.FilterName,
				"error", err)
		}

		// Register all cross-source enrichers
		if err := sources.RegisterAllEnrichersToService(kgService, ctx); err != nil {
			logger.Warn("failed to register cross-source enrichers",
				"job_id", jobID,
				"tenant_id", filter.TenantID.String(),
				"filter_name", filter.FilterName,
				"error", err)
		}

		// Build the graph
		response, err := kgService.BuildGraphs(ctx, buildRequest)
		if err != nil {
			failureCount++
			logger.Error("failed to build graph for filter",
				"job_id", jobID,
				"tenant_id", filter.TenantID.String(),
				"filter_name", filter.FilterName,
				"error", err,
				"index", i+1,
				"total", totalFilters)
			continue
		}

		successCount++
		logger.Info("successfully built graph for filter",
			"job_id", jobID,
			"tenant_id", filter.TenantID.String(),
			"filter_name", filter.FilterName,
			"nodes_saved", response.NodesSaved,
			"edges_saved", response.EdgesSaved,
			"accounts_processed", response.AccountsProcessed,
			"index", i+1,
			"total", totalFilters)
	}

	logger.Info("completed async filter processing",
		"job_id", jobID,
		"total_filters", totalFilters,
		"success_count", successCount,
		"failure_count", failureCount)
}

// stringSliceFromPayload reads an optional list-of-strings field out of a raw
// JSON action payload, tolerating both a real []string and the []any that
// encoding/json produces. Unknown element types are skipped rather than
// rejected: a malformed scope entry should not fail an otherwise valid build
// request.
func stringSliceFromPayload(raw any) []string {
	switch v := raw.(type) {
	case nil:
		return nil
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// kgNodeLimitExceededCode is the `code` of a kg_get_complete_graph refusal. The app
// gateway forwards the body as errors[].extensions.upstream.body, and the knowledge
// graph page matches on this code to show its "too many nodes" state.
const kgNodeLimitExceededCode = "kg_node_limit_exceeded"

// respondKGNodeLimitExceeded refuses a kg_get_complete_graph answer that would hold
// more than maxNodes nodes (#44642). 413 rather than 400: the request is well formed,
// its answer is too large. Never a partial graph: half the selection, drawn or
// downloaded as if it were all of it, is worse than a refusal that says to narrow it.
func respondKGNodeLimitExceeded(c *gin.Context, ctx *security.RequestContext, maxNodes int, err error) {
	common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "node_limit_exceeded")
	ctx.GetLogger().Info("knowledge graph answer over the node limit", "max_nodes", maxNodes, "detail", err.Error())
	c.JSON(http.StatusRequestEntityTooLarge, gin.H{
		"message":   fmt.Sprintf("More than %d nodes match. Narrow the filters to load or download the graph.", maxNodes),
		"code":      kgNodeLimitExceededCode,
		"max_nodes": maxNodes,
	})
}
