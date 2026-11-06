// Knowledge Graph API wrappers.
//
// Phase 2 (NB-30989) introduces this dedicated module so all kg_* actions
// live in one place. Existing kg_* wrappers that previously lived in
// `apiKubernetes1` are re-exported here verbatim — apiKubernetes1 keeps a
// thin shim so existing call sites continue to work.
//
// The new Manual Dependencies wrappers (last block) are gated on the
// Phase 1 backend (PR #31253). Three are wired up by the Phase 2 UI; the
// remaining six are scaffolded so Phase 2.5 can wire edit / delete /
// reresolve / panic without another API-layer churn.

import { gqlStringify, queryGraphQL } from '@lib/HttpService';

// -- Types ------------------------------------------------------------------

export type ManualDependencyResolutionStatus =
  | 'pending'
  | 'resolved'
  | 'source_unmatched'
  | 'dest_unmatched'
  | 'source_ambiguous'
  | 'dest_ambiguous'
  | 'source_too_many_matches'
  | 'dest_too_many_matches'
  | 'invalid_payload'
  | 'node_inactive';

export type ManualDependencyRelationshipType = 'CALLS' | 'PUBLISHES_TO' | 'SUBSCRIBES_TO';

export interface ManualMatchCandidate {
  node_id: string;
  node_type: string;
  namespace?: string;
  cluster?: string;
  arn?: string;
  display_name: string;
}

export interface ManualDependency {
  id: number;
  tenant_id: string;
  source_node_type: string;
  source_name: string;
  source_namespace?: string;
  source_cluster?: string;
  source_arn?: string;
  source_account_id?: string;
  source_region?: string;
  dest_node_type: string;
  dest_name: string;
  dest_namespace?: string;
  dest_cluster?: string;
  dest_arn?: string;
  dest_account_id?: string;
  dest_region?: string;
  relationship_type: ManualDependencyRelationshipType;
  notes?: string;
  declared_by_user_id?: string;
  resolved_source_node_id?: string;
  resolved_dest_node_id?: string;
  resolution_status: ManualDependencyResolutionStatus;
  resolution_error?: string;
  source_match_count?: number;
  dest_match_count?: number;
  source_match_candidates?: ManualMatchCandidate[];
  dest_match_candidates?: ManualMatchCandidate[];
  last_resolved_at?: string;
  is_active: boolean;
  created_at: string;
  updated_at: string;
}

// Manually declared nodes. A node in a connected account carries the id the
// collector writes for the same resource, so the two merge when it is
// collected (status becomes 'adopted').
export type ManualNodeStatus = 'active' | 'adopted' | 'possible_duplicate';

export interface ManualNodeKeyField {
  name: 'name' | 'region' | 'network' | 'namespace';
  label: string;
  hint?: string;
  required: boolean;
  // When set, the value is picked from the account's existing nodes of this type.
  pick_node_type?: string;
}

// The shape a property's value is stored in — the collector's shape: a
// key/value map (annotations), a list (subnet ids), or a single value (omitted).
export type ManualNodePropertyShape = 'map' | 'list';

export interface ManualNodeProperty {
  name: string;
  shape?: ManualNodePropertyShape;
}

export interface ManualNodeKind {
  specific_type: string;
  node_type: string;
  key_fields: ManualNodeKeyField[];
  properties: ManualNodeProperty[];
  // A tenant's own kind outside any account (specific_type is its name,
  // node_type its category): any keys, no schema.
  free_properties?: boolean;
}

export type ManualNodePropertyValue = string | number | boolean | string[] | Record<string, string>;

// cloud_provider 'external' with no cloud_account_id = outside any connected account.
export interface ManualNodeSchemaAccount {
  cloud_account_id?: string;
  account_name?: string;
  account_number?: string;
  cloud_provider: string;
  kinds: ManualNodeKind[];
  // Outside any account: the caller may introduce a kind the tenant does not use yet.
  can_define_kinds?: boolean;
}

export interface ManualNode {
  id: number;
  tenant_id: string;
  cloud_account_id?: string;
  cloud_provider?: string;
  node_type: string;
  specific_type: string;
  name: string;
  region?: string;
  namespace?: string;
  network_node_id?: string;
  description?: string;
  properties?: Record<string, ManualNodePropertyValue>;
  labels?: Record<string, string>;
  kg_node_id: string;
  unique_key: string;
  status: ManualNodeStatus;
  duplicate_node_id?: string;
  declared_by_user_id?: string;
  created_at: string;
  updated_at: string;
  // The node's user-set role (kg_node_roles); changed through setNodeRole.
  role?: string;
  engine?: string;
}

export interface ManualNodeCreateRequest {
  cloud_account_id?: string;
  node_type?: string;
  specific_type?: string;
  name: string;
  region?: string;
  namespace?: string;
  // An Azure resource's resource group: part of its key.
  resource_group?: string;
  network_node_id?: string;
  description?: string;
  properties?: Record<string, ManualNodePropertyValue>;
  labels?: Record<string, string>;
  // The role the node acts as from its first write (kg_node_roles).
  role?: string;
  engine?: string;
}

// What a node can act as (kg_list_node_roles).
export interface NodeRoleDef {
  value: string;
  label: string;
}

export interface NodeRoleVocabulary {
  roles: NodeRoleDef[];
  target_node_types: string[];
}

// The answer to setting or removing a role: the node as kg_get_node returns
// it, the linked cloud instances that took the same change and those the
// caller may not change, and whether a running build may overwrite it.
export interface NodeRoleResult {
  node: Record<string, unknown> & { id: string; properties?: Record<string, unknown>; logo_id?: string };
  applied: string[];
  skipped: string[];
  build_in_progress: boolean;
}

export interface ManualNodeDetailsPatch {
  description?: string;
  properties?: Record<string, ManualNodePropertyValue>;
  labels?: Record<string, string>;
}

// A declarations document: nodes to declare, then the dependencies between
// them and the rest of the graph (kg_create_manual_declarations).
export interface ManualDeclarationEndpoint {
  node_type: string;
  name: string;
  namespace?: string;
  cluster?: string;
  arn?: string;
  account_id?: string;
  region?: string;
}

export interface ManualNodeDeclaration extends ManualNodeCreateRequest {
  // Names the node for the dependencies of the same document; defaults to name.
  ref?: string;
  // An account by its id or provider account number, and a network by its
  // resource id or name, where the form sends ids.
  cloud_account?: string;
  network?: string;
}

export interface ManualDependencyDeclaration {
  // A string is the ref of a node in the document; an object names a node
  // already in the graph.
  source: string | ManualDeclarationEndpoint;
  dest: string | ManualDeclarationEndpoint;
  relationship_type?: string;
  notes?: string;
}

export interface ManualDeclarationsDocument {
  nodes?: ManualNodeDeclaration[];
  dependencies?: ManualDependencyDeclaration[];
}

export interface ManualNodeDeclarationResult {
  index: number;
  ref?: string;
  id?: number;
  node_id?: string;
  error?: string;
  node?: ManualNode;
  declaration: ManualNodeDeclaration;
}

export interface ManualDependencyDeclarationResult {
  index: number;
  id?: number;
  status?: ManualDependencyResolutionStatus;
  error?: string;
  dependency?: ManualDependency;
  declaration: ManualDependencyDeclaration;
}

export interface ManualDeclarationsResult {
  nodes: { created: ManualNodeDeclarationResult[]; existing: ManualNodeDeclarationResult[]; rejected: ManualNodeDeclarationResult[] };
  dependencies: {
    created: ManualDependencyDeclarationResult[];
    existing: ManualDependencyDeclarationResult[];
    rejected: ManualDependencyDeclarationResult[];
  };
}

// -- GraphQL queries / mutations -------------------------------------------

const KG_GET_COMPLETE_GRAPH = `
mutation KnowledgeGraph($request: kg_get_complete_graph_input!) {
  kg_get_complete_graph(request: $request) {
    data {
      edges
      generated_at
      nodes
      tenant_id
    }
  }
}`;

const KG_GET_FILTER_OPTIONS = `
query KgFilterOptions {
  kg_get_filter_options(request: __WHERE__) {
    data {
      account_ids
      attribute_keys
      label_keys
      node_types
      last_sync_time
      node_keys
      node_ids
      node_count
    }
  }
}`;

const KG_GET_FILTER_VALUES = `
query KgFilterOptionLabelValues($request: kg_get_filter_values_input!) {
  kg_get_filter_values(request: $request) {
    data {
      filter_key
      filter_type
      values
      value_providers
    }
  }
}`;

const KG_GET_NODE = `
query KgGetNode {
  kg_get_node(request: __WHERE__) {
    data
  }
}`;

const KG_GET_EDGE = `
query KgGetEdge {
  kg_get_edge(request: __WHERE__) {
    edge
  }
}`;

const KG_GET_CLOUD_ACCOUNTS = `
query KgGetCloudAccounts {
  cloud_accounts: accounts_list(where: {status: {_eq: "active"}}) {
    rows {
      id
      account_name
      account_number
      cloud_provider
      created_at
    }
  }
}`;

const KG_GET_TENANT_FILTER = `
query KgGetTenantFilter {
  kg_get_tenant_filter {
    exists
    id
    account_ids
    flow_sources
    switched_on_flow_sources
    enabled
  }
}`;

const KG_UPSERT_TENANT_FILTER = `
mutation KgUpsertTenantFilter {
  kg_upsert_tenant_filter(request: __WHERE__) {
    id
    removed_accounts
    removed_flow_sources
    message
  }
}`;

// Manual Dependencies (Phase 2)

const KG_LIST_MANUAL_DEPENDENCIES = `
query KgListManualDependencies {
  kg_list_manual_dependencies(request: __WHERE__) {
    data
    count
  }
}`;

const KG_CREATE_MANUAL_DEPENDENCY = `
mutation KgCreateManualDependency {
  kg_create_manual_dependency(request: __WHERE__) {
    data
  }
}`;

const KG_UPDATE_MANUAL_DEPENDENCY = `
mutation KgUpdateManualDependency {
  kg_update_manual_dependency(request: __WHERE__) {
    data
  }
}`;

const KG_DELETE_MANUAL_DEPENDENCY = `
mutation KgDeleteManualDependency {
  kg_delete_manual_dependency(request: __WHERE__) {
    data
  }
}`;

const KG_RESOLVE_MANUAL_DEPENDENCY = `
mutation KgResolveManualDependency {
  kg_resolve_manual_dependency(request: __WHERE__) {
    data
  }
}`;

const KG_RERESOLVE_MANUAL_DEPENDENCY = `
mutation KgReresolveManualDependency {
  kg_reresolve_manual_dependency(request: __WHERE__) {
    data
  }
}`;

const KG_RERESOLVE_MANUAL_DEPENDENCIES = `
mutation KgReresolveManualDependencies {
  kg_reresolve_manual_dependencies(request: __WHERE__) {
    data
    count
  }
}`;

const KG_DELETE_ALL_MANUAL_DEPENDENCIES = `
mutation KgDeleteAllManualDependencies {
  kg_delete_all_manual_dependencies(request: __WHERE__) {
    data
  }
}`;

// Manual Nodes

const KG_GET_MANUAL_NODE_SCHEMA = `
query KgGetManualNodeSchema {
  kg_get_manual_node_schema(request: __WHERE__) {
    data
  }
}`;

const KG_LIST_MANUAL_NODES = `
query KgListManualNodes {
  kg_list_manual_nodes(request: __WHERE__) {
    data
    count
  }
}`;

const KG_CREATE_MANUAL_NODE = `
mutation KgCreateManualNode {
  kg_create_manual_node(request: __WHERE__) {
    data
  }
}`;

const KG_UPDATE_MANUAL_NODE = `
mutation KgUpdateManualNode {
  kg_update_manual_node(request: __WHERE__) {
    data
  }
}`;

const KG_DELETE_MANUAL_NODE = `
mutation KgDeleteManualNode {
  kg_delete_manual_node(request: __WHERE__) {
    data
  }
}`;

const KG_APPLY_MANUAL_NODE_MERGE = `
mutation KgApplyManualNodeMerge {
  kg_apply_manual_node_merge(request: __WHERE__) {
    data
  }
}`;

const KG_CREATE_MANUAL_DECLARATIONS = `
mutation KgCreateManualDeclarations {
  kg_create_manual_declarations(request: __WHERE__) {
    data
  }
}`;

const KG_DELETE_ALL_MANUAL_NODES = `
mutation KgDeleteAllManualNodes {
  kg_delete_all_manual_nodes(request: __WHERE__) {
    data
  }
}`;

const KG_LIST_NODE_ROLES = `
query KgListNodeRoles {
  kg_list_node_roles(request: __WHERE__) {
    data
  }
}`;

const KG_UPSERT_NODE_ROLE = `
mutation KgUpsertNodeRole {
  kg_upsert_node_role(request: __WHERE__) {
    data
  }
}`;

const KG_DELETE_NODE_ROLE = `
mutation KgDeleteNodeRole {
  kg_delete_node_role(request: __WHERE__) {
    data
  }
}`;

// -- API object ------------------------------------------------------------

const apiKnowledgeGraph = {
  // ---- Relocated kg_* wrappers (verbatim from apiKubernetes1) ------------

  getCompleteGraph: async function (
    data: {
      accountIds?: string[];
      nodeIds?: string[];
      nodeTypes?: string[];
      attributes?: Record<string, any>;
      labels?: Record<string, any>;
      levels?: number;
    },
    signal?: AbortSignal
  ) {
    const request: Record<string, any> = {};
    if (data?.accountIds?.length) {
      request.account_ids = data.accountIds;
    }
    if (data?.nodeIds?.length) {
      request.node_ids = data.nodeIds;
    }
    if (data?.nodeTypes?.length) {
      request.node_types = data.nodeTypes;
    }
    if (data?.attributes) {
      request.attributes = data.attributes;
    }
    if (data?.labels) {
      request.labels = data.labels;
    }
    if (data?.levels) {
      request.levels = data.levels;
    }
    return queryGraphQL(KG_GET_COMPLETE_GRAPH, 'KnowledgeGraph', { request }, undefined, signal);
  },

  getFilterOptions: async function (data?: { accountIds?: string[]; nodeTypes?: string[]; specificTypes?: string[] }) {
    const request: { account_ids?: string[]; node_types?: string[]; specific_types?: string[] } = {};
    if (data?.accountIds?.length) {
      request.account_ids = data.accountIds;
    }
    if (data?.nodeTypes?.length) {
      request.node_types = data.nodeTypes;
    }
    if (data?.specificTypes?.length) {
      request.specific_types = data.specificTypes;
    }
    return await queryGraphQL(KG_GET_FILTER_OPTIONS.replace('__WHERE__', gqlStringify(request)), 'KgFilterOptions', {});
  },

  // Label keys of an account's graph nodes; for cloud resources these are their tags.
  getLabelKeys: async function (accountIds: string[]): Promise<string[]> {
    const request = accountIds.length ? { account_ids: accountIds } : {};
    const response = await queryGraphQL(
      `query KgLabelKeys { kg_get_filter_options(request: ${gqlStringify(request)}) { data { label_keys } } }`,
      'KgLabelKeys',
      {}
    );
    return response?.data?.data?.kg_get_filter_options?.data?.label_keys ?? [];
  },

  getFilterOptionLabelValues: async function (data: {
    filterType: string;
    filterKey: string;
    accountIds?: string[];
    nodeTypes?: string[];
    nodeIds?: string[];
    labels?: Record<string, string>;
    attributes?: Record<string, string>;
    labelKeys?: string[];
    attributeKeys?: string[];
  }) {
    const request: any = { filter_type: data.filterType, filter_key: data.filterKey };
    // Scope the returned values to the user's currently-applied filters.
    if (data.accountIds?.length) request.account_ids = data.accountIds;
    if (data.nodeTypes?.length) request.node_types = data.nodeTypes;
    if (data.nodeIds?.length) request.node_ids = data.nodeIds;
    if (data.labels && Object.keys(data.labels).length) request.labels = data.labels;
    if (data.attributes && Object.keys(data.attributes).length) request.attributes = data.attributes;
    if (data.labelKeys?.length) request.label_keys = data.labelKeys;
    if (data.attributeKeys?.length) request.attribute_keys = data.attributeKeys;
    return queryGraphQL(KG_GET_FILTER_VALUES, 'KgFilterOptionLabelValues', { request });
  },

  getNode: async function (nodeId: string) {
    return await queryGraphQL(KG_GET_NODE.replace('__WHERE__', gqlStringify({ node_id: nodeId })), 'KgGetNode', {});
  },

  getEdge: async function (edgeId: string) {
    return await queryGraphQL(KG_GET_EDGE.replace('__WHERE__', gqlStringify({ edge_id: edgeId })), 'KgGetEdge', {});
  },

  getCloudAccounts: async function () {
    return await queryGraphQL(KG_GET_CLOUD_ACCOUNTS, 'KgGetCloudAccounts', {});
  },

  getTenantFilter: async function () {
    return await queryGraphQL(KG_GET_TENANT_FILTER, 'KgGetTenantFilter', {});
  },

  upsertTenantFilter: async function (data: { accountIds: string[]; flowSources: string[]; switchedOnFlowSources: string[] }) {
    const request = { account_ids: data.accountIds, flow_sources: data.flowSources, switched_on_flow_sources: data.switchedOnFlowSources };
    return await queryGraphQL(KG_UPSERT_TENANT_FILTER.replace('__WHERE__', gqlStringify(request)), 'KgUpsertTenantFilter', {});
  },

  // ---- Manual Dependencies (Phase 2 MVP — wired by UI) ------------------

  listManualDependencies: async function (data?: { statusFilter?: ManualDependencyResolutionStatus[] }) {
    const request: { status_filter?: ManualDependencyResolutionStatus[] } = {};
    if (data?.statusFilter?.length) {
      request.status_filter = data.statusFilter;
    }
    return await queryGraphQL(KG_LIST_MANUAL_DEPENDENCIES.replace('__WHERE__', gqlStringify(request)), 'KgListManualDependencies', {});
  },

  resolveManualDependency: async function (data: { id: number; sourceNodeId?: string; destinationNodeId?: string }) {
    const request: { id: number; source_node_id?: string; destination_node_id?: string } = { id: data.id };
    if (data.sourceNodeId) {
      request.source_node_id = data.sourceNodeId;
    }
    if (data.destinationNodeId) {
      request.destination_node_id = data.destinationNodeId;
    }
    return await queryGraphQL(KG_RESOLVE_MANUAL_DEPENDENCY.replace('__WHERE__', gqlStringify(request)), 'KgResolveManualDependency', {});
  },

  // ---- Manual Dependencies (Phase 2.5 — wrappers scaffolded, not yet wired) ----

  createManualDependency: async function (data: Partial<ManualDependency>) {
    return await queryGraphQL(KG_CREATE_MANUAL_DEPENDENCY.replace('__WHERE__', gqlStringify(data)), 'KgCreateManualDependency', {});
  },

  updateManualDependency: async function (data: { id: number; dependency: Partial<ManualDependency> }) {
    return await queryGraphQL(KG_UPDATE_MANUAL_DEPENDENCY.replace('__WHERE__', gqlStringify(data)), 'KgUpdateManualDependency', {});
  },

  deleteManualDependency: async function (data: { id: number }) {
    return await queryGraphQL(KG_DELETE_MANUAL_DEPENDENCY.replace('__WHERE__', gqlStringify(data)), 'KgDeleteManualDependency', {});
  },

  reresolveManualDependency: async function (data: { id: number }) {
    return await queryGraphQL(KG_RERESOLVE_MANUAL_DEPENDENCY.replace('__WHERE__', gqlStringify(data)), 'KgReresolveManualDependency', {});
  },

  reresolveManualDependencies: async function (data?: { statusFilter?: ManualDependencyResolutionStatus[]; allRows?: boolean }) {
    const request: { status_filter?: ManualDependencyResolutionStatus[]; all_rows?: boolean } = {};
    if (data?.statusFilter?.length) {
      request.status_filter = data.statusFilter;
    }
    if (data?.allRows) {
      request.all_rows = true;
    }
    return await queryGraphQL(KG_RERESOLVE_MANUAL_DEPENDENCIES.replace('__WHERE__', gqlStringify(request)), 'KgReresolveManualDependencies', {});
  },

  deleteAllManualDependencies: async function () {
    return await queryGraphQL(KG_DELETE_ALL_MANUAL_DEPENDENCIES.replace('__WHERE__', gqlStringify({})), 'KgDeleteAllManualDependencies', {});
  },

  // ---- Manual Nodes -------------------------------------------------------

  getManualNodeSchema: async function () {
    return await queryGraphQL(KG_GET_MANUAL_NODE_SCHEMA.replace('__WHERE__', gqlStringify({})), 'KgGetManualNodeSchema', {});
  },

  listManualNodes: async function () {
    return await queryGraphQL(KG_LIST_MANUAL_NODES.replace('__WHERE__', gqlStringify({})), 'KgListManualNodes', {});
  },

  createManualNode: async function (data: ManualNodeCreateRequest) {
    return await queryGraphQL(KG_CREATE_MANUAL_NODE.replace('__WHERE__', gqlStringify(data)), 'KgCreateManualNode', {});
  },

  updateManualNode: async function (data: { id: number; node: ManualNodeDetailsPatch }) {
    return await queryGraphQL(KG_UPDATE_MANUAL_NODE.replace('__WHERE__', gqlStringify(data)), 'KgUpdateManualNode', {});
  },

  deleteManualNode: async function (data: { id: number }) {
    return await queryGraphQL(KG_DELETE_MANUAL_NODE.replace('__WHERE__', gqlStringify(data)), 'KgDeleteManualNode', {});
  },

  mergeManualNode: async function (data: { id: number }) {
    return await queryGraphQL(KG_APPLY_MANUAL_NODE_MERGE.replace('__WHERE__', gqlStringify(data)), 'KgApplyManualNodeMerge', {});
  },

  // The document travels as its JSON text: a dependency side is a ref string
  // or an endpoint object, which only the server's JSON parser tells apart.
  createManualDeclarations: async function (data: { document: ManualDeclarationsDocument }) {
    return await queryGraphQL(
      KG_CREATE_MANUAL_DECLARATIONS.replace('__WHERE__', gqlStringify({ document: JSON.stringify(data.document) })),
      'KgCreateManualDeclarations',
      {}
    );
  },

  deleteAllManualNodes: async function () {
    return await queryGraphQL(KG_DELETE_ALL_MANUAL_NODES.replace('__WHERE__', gqlStringify({})), 'KgDeleteAllManualNodes', {});
  },

  // ---- Node roles ----------------------------------------------------------

  listNodeRoles: async function (): Promise<NodeRoleVocabulary | undefined> {
    const res = await queryGraphQL(KG_LIST_NODE_ROLES.replace('__WHERE__', gqlStringify({})), 'KgListNodeRoles', {});
    return res?.data?.data?.kg_list_node_roles?.data;
  },

  setNodeRole: async function (data: { node_id: string; role: string; engine?: string }) {
    return await queryGraphQL(KG_UPSERT_NODE_ROLE.replace('__WHERE__', gqlStringify(data)), 'KgUpsertNodeRole', {});
  },

  removeNodeRole: async function (data: { node_id: string }) {
    return await queryGraphQL(KG_DELETE_NODE_ROLE.replace('__WHERE__', gqlStringify(data)), 'KgDeleteNodeRole', {});
  },
};

export default apiKnowledgeGraph;
