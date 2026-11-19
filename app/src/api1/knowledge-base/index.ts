import { queryGraphQL } from '@lib/HttpService';

interface CapabilityDetail {
  name: string;
  description?: string;
  surface?: string;
  scope?: string;
}

interface KnowledgeBaseOutput {
  id: string;
  tenant_id: string;
  // Empty for an organisation KB (owned by the tenant).
  account_id: string;
  account_name?: string;
  // account | organisation | selected_accounts
  visibility?: string;
  // An organisation KB the listed account switched off for itself.
  switched_off?: boolean;
  name: string;
  description?: string;
  data: string;
  data_format: string;
  data_filename: string;
  data_size_bytes?: number;
  status: string;
  enabled: boolean;
  kb_type: string;
  kb_source?: string;
  integration_id?: string;
  created_by?: string;
  updated_by?: string;
  created_at?: string;
  updated_at?: string;
  document_count?: number;
  last_loaded_at?: string;
  error_message?: string;
  note_category?: string;
  context_tags?: string[];
  kinds?: string[];
  shapes?: string[];
  capabilities?: string[];
  capability_details?: CapabilityDetail[];
  // Set on a skill synced from a skill source; the source owns its content and
  // who can use it.
  source_id?: string | null;
  skill_meta?: SkillMeta | null;
}

export interface SkillRequirement {
  kind: 'cli' | 'mcp' | 'runtime' | 'note' | string;
  name: string;
  provided: boolean;
}

export interface SkillFileInfo {
  path: string;
  size: number;
  skipped?: string;
}

// An Agent Skills folder's details, as synced from its skill source.
export interface SkillMeta {
  source_path?: string;
  commit?: string;
  license?: string;
  compatibility?: string;
  metadata?: Record<string, string>;
  allowed_tools?: string;
  requirements?: SkillRequirement[];
  warnings?: string[];
  files?: SkillFileInfo[];
  body_sha?: string;
}

export interface SkillSourceSyncReport {
  commit?: string;
  found?: number;
  added?: number;
  updated?: number;
  archived?: number;
  skipped?: { source_path: string; reason: string }[];
}

// A GitHub repository (optionally one folder / branch of it) whose Agent Skills
// folders become organisation skills.
export interface SkillSource {
  id: string;
  tenant_id: string;
  provider: string;
  repo: string;
  folder?: string;
  branch?: string;
  visibility: string;
  account_ids?: string[];
  last_commit?: string;
  // Off: the schedule only records a newer commit in available_commit, which
  // an admin reviews and applies with Sync now.
  auto_sync?: boolean;
  available_commit?: string | null;
  last_synced_at?: string;
  status: 'pending' | 'syncing' | 'active' | 'error' | string;
  error_message?: string;
  sync_report?: SkillSourceSyncReport | null;
  skill_count?: number;
  created_at?: string;
  updated_at?: string;
}

export interface CreateSkillSourcePayload {
  repo: string;
  folder?: string;
  branch?: string;
  visibility?: string;
  accountIds?: string[];
}

/**
 * Sentinel agent_id for a knowledge base mapped to every agent. Mirrors
 * toolcore.KBAgentWildcard in llm-server: it is stored as an ordinary row in
 * llm_kb_agent_mappings, and every agent resolves it alongside its own name.
 */
export const KB_AGENT_WILDCARD = '*';
export const KB_DOCUMENTS_PAGE_SIZE = 50;
/**
 * Longest skill text that can be marked "Always load" on an agent link. The
 * llm-server enforces the same cap when marking and on every later edit of a
 * marked skill (#40899); the UI uses it only to disable the switch and explain.
 */
export const ALWAYS_LOAD_MAX_CHARS = 4000;

interface CreateKnowledgeBasePayload {
  name: string;
  description?: string;
  content: string;
  format?: string;
  fileName?: string;
  noteCategory?: string;
  contextTags?: string[];
  // Tenant admins only: 'organisation' or 'selected_accounts' creates an
  // organisation KB; accountIds lists the accounts for 'selected_accounts'.
  visibility?: string;
  accountIds?: string[];
}

interface UpdateKnowledgeBasePayload {
  name?: string;
  description?: string;
  content?: string;
  format?: string;
  fileName?: string;
  noteCategory?: string;
  contextTags?: string[];
}

// Helper function to extract error message from nested GraphQL error response
const extractErrorMessage = (response: any, fallbackMessage: string): string => {
  try {
    if (response?.data?.errors && response.data.errors.length > 0) {
      const error = response.data.errors[0];
      const internalError = error?.extensions?.internal?.response?.body?.errors?.[0]?.message;
      if (internalError) {
        return internalError;
      }
      if (error.message && error.message !== 'internal error') {
        return error.message;
      }
    }
    return fallbackMessage;
  } catch {
    return fallbackMessage;
  }
};

const SKILL_SOURCE_FIELDS = `
  id
  tenant_id
  provider
  repo
  folder
  branch
  visibility
  account_ids
  last_commit
  auto_sync
  available_commit
  last_synced_at
  status
  error_message
  sync_report
  skill_count
  created_at
  updated_at
`;

// Runs one skill-source action and unwraps `{ data, errors }` the way the other
// calls in this module do: transport errors, the action's own errors, or data.
const runSkillSourceAction = async <T>(
  query: string,
  operationName: string,
  field: string,
  variables: Record<string, unknown> | undefined,
  fallbackMessage: string
): Promise<{ data: T | null; errors: { message: string }[] }> => {
  try {
    const response = await queryGraphQL(query, operationName, variables);
    if (response?.data?.errors && response.data.errors.length > 0) {
      return { data: null, errors: [{ message: extractErrorMessage(response, fallbackMessage) }] };
    }
    const result = response?.data?.data?.[field];
    if (result) {
      if (result.errors && result.errors.length > 0) {
        return { data: null, errors: result.errors };
      }
      return { data: result.data ?? null, errors: [] };
    }
    return { data: null, errors: [{ message: fallbackMessage }] };
  } catch (error) {
    console.error(`Error in ${operationName}:`, error);
    return { data: null, errors: [{ message: fallbackMessage }] };
  }
};

const apiKnowledgeBase = {
  getKnowledgeBases: async (accountId: string) => {
    if (accountId === 'demo') {
      return {
        data: [],
      };
    }
    const LIST_KNOWLEDGE_BASES = `
      query ListKnowledgeBases($request: ListKBRequest!) {
        ai_list_kb(request: $request) {
          data {
            id
            tenant_id
            account_id
            account_name
            visibility
            switched_off
            name
            description
            data
            data_format
            data_filename
            data_size_bytes
            status
            enabled
            kb_type
            kb_source
            integration_id
            created_by
            updated_by
            created_at
            updated_at
            document_count
            last_loaded_at
            error_message
            note_category
            context_tags
            kinds
            shapes
            capabilities
            capability_details {
              name
              description
              surface
              scope
            }
            source_id
            skill_meta
          }
          errors {
            message
          }
        }
      }
    `;

    try {
      const response = await queryGraphQL(LIST_KNOWLEDGE_BASES, 'ListKnowledgeBases', {
        request: {
          account_id: accountId,
        },
      });

      if (response?.data?.data?.ai_list_kb) {
        const result = response.data.data.ai_list_kb;
        const transformedData = (result.data || []).map((kb: KnowledgeBaseOutput) => ({
          id: kb.id,
          name: kb.name,
          description: kb.description,
          content: kb.data,
          format: kb.data_format,
          fileName: kb.data_filename,
          status: kb.status,
          enabled: kb.enabled,
          kb_type: kb.kb_type,
          kb_source: kb.kb_source,
          integration_id: kb.integration_id,
          account_id: kb.account_id,
          account_name: kb.account_name,
          visibility: kb.visibility,
          switched_off: kb.switched_off,
          created_at: kb.created_at,
          updated_at: kb.updated_at,
          created_by: kb.created_by ? { display_name: kb.created_by } : null,
          updated_by: kb.updated_by ? { display_name: kb.updated_by } : null,
          document_count: kb.document_count,
          last_loaded_at: kb.last_loaded_at,
          error_message: kb.error_message,
          note_category: kb.note_category,
          context_tags: kb.context_tags,
          kinds: kb.kinds,
          shapes: kb.shapes,
          capabilities: kb.capabilities,
          capability_details: kb.capability_details,
          source_id: kb.source_id || null,
          skill_meta: kb.skill_meta || null,
        }));
        return { data: transformedData, errors: result.errors || [] };
      }
      return { data: [], errors: [{ message: 'Failed to fetch knowledge bases' }] };
    } catch (error) {
      console.error('Error fetching knowledge bases:', error);
      return { data: [], errors: [{ message: 'An error occurred while fetching knowledge bases' }] };
    }
  },

  /**
   * Skills a user can load from chat with `/skill-name`: active, enabled,
   * user-defined (manual) text KBs. Selects only the fields needed for the
   * slash-command suggestion list.
   */
  listSkillCommands: async (accountId: string): Promise<{ name: string; description: string }[]> => {
    if (accountId === 'demo') {
      return [];
    }
    const LIST_SKILL_COMMANDS = `
      query ListSkillCommands($request: ListKBRequest!) {
        ai_list_kb(request: $request) {
          data {
            id
            name
            description
            kb_type
            enabled
            status
            switched_off
            data_format
          }
        }
      }
    `;
    const response = await queryGraphQL(LIST_SKILL_COMMANDS, 'ListSkillCommands', {
      request: {
        account_id: accountId,
      },
    });
    const rows: KnowledgeBaseOutput[] = response?.data?.data?.ai_list_kb?.data || [];
    return rows
      .filter((kb) => kb.kb_type === 'manual' && kb.enabled && kb.status === 'active' && !kb.switched_off && kb.data_format !== 'pdf')
      .map((kb) => ({ name: kb.name, description: kb.description || '' }));
  },

  /**
   * The server's knowledge base save limits (PDF and text) and the size of one knowledge read; null when unavailable.
   */
  getKbLimits: async (): Promise<{ maxSizeBytes: number; maxSkillSizeBytes: number; readBytes: number } | null> => {
    const GET_KB_LIMITS = `
      query GetKBLimits {
        ai_get_kb_limits {
          data {
            max_size_bytes
            max_skill_size_bytes
            read_bytes
          }
          errors {
            message
          }
        }
      }
    `;
    try {
      const response = await queryGraphQL(GET_KB_LIMITS, 'GetKBLimits', {});
      const limits = response?.data?.data?.ai_get_kb_limits?.data;
      if (!limits?.max_size_bytes || !limits?.max_skill_size_bytes || !limits?.read_bytes) return null;
      return { maxSizeBytes: limits.max_size_bytes, maxSkillSizeBytes: limits.max_skill_size_bytes, readBytes: limits.read_bytes };
    } catch {
      return null;
    }
  },

  /**
   * Get a single knowledge base by ID
   */
  getKnowledgeBase: async (accountId: string, kbId: string) => {
    if (accountId === 'demo') {
      return {
        data: null,
        errors: [],
      };
    }
    const GET_KNOWLEDGE_BASE = `
      query GetKnowledgeBase($request: GetKBRequest!) {
        ai_get_kb(request: $request) {
          data {
            id
            tenant_id
            account_id
            visibility
            name
            description
            data
            data_format
            data_filename
            data_size_bytes
            status
            created_by
            updated_by
            created_at
            updated_at
            error_message
            note_category
            context_tags
            source_id
            skill_meta
          }
          errors {
            message
          }
        }
      }
    `;

    try {
      const response = await queryGraphQL(GET_KNOWLEDGE_BASE, 'GetKnowledgeBase', {
        request: {
          account_id: accountId,
          id: kbId,
        },
      });

      if (response?.data?.data?.ai_get_kb) {
        const result = response.data.data.ai_get_kb;
        if (result.data) {
          const kb = result.data;
          const transformedData = {
            id: kb.id,
            name: kb.name,
            description: kb.description,
            content: kb.data,
            format: kb.data_format,
            fileName: kb.data_filename,
            status: kb.status,
            account_id: kb.account_id,
            visibility: kb.visibility,
            created_at: kb.created_at,
            updated_at: kb.updated_at,
            created_by: kb.created_by ? { display_name: kb.created_by } : null,
            updated_by: kb.updated_by ? { display_name: kb.updated_by } : null,
            error_message: kb.error_message,
            note_category: kb.note_category,
            context_tags: kb.context_tags,
            source_id: kb.source_id || null,
            skill_meta: kb.skill_meta || null,
          };
          return { data: transformedData, errors: result.errors || [] };
        }
        return { data: null, errors: result.errors || [] };
      }
      return { data: null, errors: [{ message: 'Failed to fetch knowledge base' }] };
    } catch (error) {
      console.error('Error fetching knowledge base:', error);
      return { data: null, errors: [{ message: 'An error occurred while fetching knowledge base' }] };
    }
  },

  /**
   * Create a new knowledge base
   */
  createKnowledgeBase: async (accountId: string, payload: CreateKnowledgeBasePayload) => {
    if (accountId === 'demo') {
      return {
        data: null,
        errors: [{ message: 'Demo account does not have access.' }],
      };
    }
    const CREATE_KNOWLEDGE_BASE = `
      mutation CreateKnowledgeBase($request: CreateKBRequest!) {
        ai_create_kb(request: $request) {
          data {
            id
            tenant_id
            account_id
            name
            description
            data
            data_format
            data_filename
            data_size_bytes
            status
            created_by
            updated_by
            created_at
            updated_at
          }
          errors {
            message
          }
        }
      }
    `;

    try {
      const response = await queryGraphQL(CREATE_KNOWLEDGE_BASE, 'CreateKnowledgeBase', {
        request: {
          account_id: accountId,
          knowledgebase: {
            name: payload.name,
            description: payload.description || '',
            data: payload.content,
            format: payload.format || 'text',
            file_name: payload.fileName || `${payload.name}.txt`,
            note_category: payload.noteCategory || '',
            context_tags: payload.contextTags || [],
            ...(payload.visibility ? { visibility: payload.visibility } : {}),
            ...(payload.accountIds?.length ? { account_ids: payload.accountIds } : {}),
          },
        },
      });

      // Check for errors in response
      if (response?.data?.errors && response.data.errors.length > 0) {
        const errorMessage = extractErrorMessage(response, 'Failed to create knowledge base');
        return { data: null, errors: [{ message: errorMessage }] };
      }

      if (response?.data?.data?.ai_create_kb) {
        const result = response.data.data.ai_create_kb;
        if (result.errors && result.errors.length > 0) {
          return { data: null, errors: result.errors };
        }
        if (result.data) {
          const kb = result.data;
          const transformedData = {
            id: kb.id,
            name: kb.name,
            description: kb.description,
            content: kb.data,
            format: kb.data_format,
            fileName: kb.data_filename,
            status: kb.status,
            created_at: kb.created_at,
            updated_at: kb.updated_at,
            created_by: kb.created_by ? { display_name: kb.created_by } : null,
            updated_by: kb.updated_by ? { display_name: kb.updated_by } : null,
          };
          return { data: transformedData, errors: result.errors || [] };
        }
        return { data: null, errors: result.errors || [] };
      }
      return { data: null, errors: [{ message: 'Failed to create knowledge base' }] };
    } catch (error) {
      console.error('Error creating knowledge base:', error);
      return { data: null, errors: [{ message: 'An error occurred while creating knowledge base' }] };
    }
  },

  /**
   * Update an existing knowledge base
   */
  updateKnowledgeBase: async (accountId: string, kbId: string, payload: UpdateKnowledgeBasePayload) => {
    const UPDATE_KNOWLEDGE_BASE = `
      mutation UpdateKnowledgeBase($request: UpdateKBRequest!) {
        ai_update_kb(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;

    try {
      if (accountId === 'demo') {
        return { data: null, errors: [{ message: 'Demo account does not have access.' }] };
      }
      const response = await queryGraphQL(UPDATE_KNOWLEDGE_BASE, 'UpdateKnowledgeBase', {
        request: {
          account_id: accountId,
          knowledgebase: {
            id: kbId,
            name: payload.name,
            description: payload.description,
            data: payload.content,
            format: payload.format || 'text',
            file_name: payload.fileName,
            note_category: payload.noteCategory,
            context_tags: payload.contextTags,
          },
        },
      });

      if (response?.data?.errors && response.data.errors.length > 0) {
        const errorMessage = extractErrorMessage(response, 'Failed to update knowledge base');
        return { data: null, errors: [{ message: errorMessage }] };
      }

      if (response?.data?.data?.ai_update_kb) {
        const result = response.data.data.ai_update_kb;
        if (result.errors && result.errors.length > 0) {
          return { data: null, errors: result.errors };
        }
        return { data: result.data, errors: [] };
      }
      return { data: null, errors: [{ message: 'Failed to update knowledge base' }] };
    } catch (error) {
      console.error('Error updating knowledge base:', error);
      return { data: null, errors: [{ message: 'An error occurred while updating knowledge base' }] };
    }
  },

  /**
   * Delete a knowledge base
   */
  deleteKnowledgeBase: async (accountId: string, kbId: string) => {
    const DELETE_KNOWLEDGE_BASE = `
      mutation DeleteKnowledgeBase($request: DeleteKBRequest!) {
        ai_delete_kb(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;

    try {
      if (accountId === 'demo') {
        return { data: null, errors: [{ message: 'Demo account does not have access.' }] };
      }
      const response = await queryGraphQL(DELETE_KNOWLEDGE_BASE, 'DeleteKnowledgeBase', {
        request: {
          account_id: accountId,
          id: kbId,
        },
      });

      if (response?.data?.errors && response.data.errors.length > 0) {
        const errorMessage = extractErrorMessage(response, 'Failed to delete knowledge base');
        return { data: null, errors: [{ message: errorMessage }] };
      }

      if (response?.data?.data?.ai_delete_kb) {
        const result = response.data.data.ai_delete_kb;
        if (result.errors && result.errors.length > 0) {
          return { data: null, errors: result.errors };
        }
        return { data: result.data, errors: [] };
      }
      return { data: null, errors: [{ message: 'Failed to delete knowledge base' }] };
    } catch (error) {
      console.error('Error deleting knowledge base:', error);
      return { data: null, errors: [{ message: 'An error occurred while deleting knowledge base' }] };
    }
  },

  /**
   * Get all knowledge bases mapped to an agent
   */
  getAgentKnowledgeBases: async (accountId: string, agentId: string) => {
    if (accountId == 'demo') {
      return {
        data: [],
      };
    }
    const LIST_AGENT_KBS = `
      query ListAgentKBs($request: ListAgentKBsRequest!) {
        ai_list_agent_kbs(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;

    try {
      const response = await queryGraphQL(LIST_AGENT_KBS, 'ListAgentKBs', {
        request: {
          account_id: accountId,
          agent_id: agentId,
        },
      });

      if (response?.data?.errors && response.data.errors.length > 0) {
        const errorMessage = extractErrorMessage(response, 'Failed to fetch agent knowledge bases');
        return { data: [], errors: [{ message: errorMessage }] };
      }

      if (response?.data?.data?.ai_list_agent_kbs) {
        const result = response.data.data.ai_list_agent_kbs;
        if (result.errors && result.errors.length > 0) {
          return { data: [], errors: result.errors };
        }
        return { data: result.data || [], errors: [] };
      }
      return { data: [], errors: [{ message: 'Failed to fetch agent knowledge bases' }] };
    } catch (error) {
      console.error('Error fetching agent knowledge bases:', error);
      return { data: [], errors: [{ message: 'An error occurred while fetching agent knowledge bases' }] };
    }
  },

  /**
   * Get the agent ids a knowledge base is mapped to. Returns [KB_AGENT_WILDCARD]
   * when the KB is mapped to all agents.
   */
  getKBAgents: async (accountId: string, kbId: string) => {
    if (accountId === 'demo') {
      return { data: [], errors: [] };
    }
    const LIST_KB_AGENTS = `
      query ListKBAgents($request: ListKBAgentsRequest!) {
        ai_list_kb_agents(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;

    try {
      const response = await queryGraphQL(LIST_KB_AGENTS, 'ListKBAgents', {
        request: {
          account_id: accountId,
          kb_id: kbId,
        },
      });

      if (response?.data?.errors && response.data.errors.length > 0) {
        const errorMessage = extractErrorMessage(response, 'Failed to fetch knowledge base agents');
        return { data: [], errors: [{ message: errorMessage }] };
      }

      if (response?.data?.data?.ai_list_kb_agents) {
        const result = response.data.data.ai_list_kb_agents;
        if (result.errors && result.errors.length > 0) {
          return { data: [], errors: result.errors };
        }
        return { data: result.data || [], errors: [] };
      }
      return { data: [], errors: [{ message: 'Failed to fetch knowledge base agents' }] };
    } catch (error) {
      console.error('Error fetching knowledge base agents:', error);
      return { data: [], errors: [{ message: 'An error occurred while fetching knowledge base agents' }] };
    }
  },

  /**
   * Map a knowledge base to an agent. It is an upsert: `alwaysLoad` set to
   * true/false marks or unmarks the link (the agent then gets the full text on
   * every run); left out, an existing link keeps its flag and a new one starts
   * unmarked.
   */
  mapKnowledgeBaseToAgent: async (accountId: string, kbId: string, agentId: string, alwaysLoad?: boolean) => {
    const MAP_KB_TO_AGENT = `
      mutation MapKBToAgent($request: MapKBToAgentRequest!) {
        ai_create_kb_mapping(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;

    try {
      if (accountId === 'demo') {
        return {
          data: null,
          errors: [{ message: 'Demo account does not have access.' }],
        };
      }
      const response = await queryGraphQL(MAP_KB_TO_AGENT, 'MapKBToAgent', {
        request: {
          account_id: accountId,
          kb_id: kbId,
          agent_id: agentId,
          ...(alwaysLoad === undefined ? {} : { always_load: alwaysLoad }),
        },
      });

      if (response?.data?.errors && response.data.errors.length > 0) {
        const errorMessage = extractErrorMessage(response, 'Failed to map knowledge base to agent');
        return { data: null, errors: [{ message: errorMessage }] };
      }

      if (response?.data?.data?.ai_create_kb_mapping) {
        const result = response.data.data.ai_create_kb_mapping;
        if (result.errors && result.errors.length > 0) {
          return { data: null, errors: result.errors };
        }
        return { data: result.data, errors: [] };
      }
      return { data: null, errors: [{ message: 'Failed to map knowledge base to agent' }] };
    } catch (error) {
      console.error('Error mapping knowledge base to agent:', error);
      return { data: null, errors: [{ message: 'An error occurred while mapping knowledge base to agent' }] };
    }
  },

  /**
   * Unmap a knowledge base from an agent
   */
  unmapKnowledgeBaseFromAgent: async (accountId: string, kbId: string, agentId: string) => {
    const UNMAP_KB_FROM_AGENT = `
      mutation UnmapKBFromAgent($request: UnmapKBFromAgentRequest!) {
        ai_delete_kb_mapping(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;

    try {
      if (accountId === 'demo') {
        return {
          data: null,
          errors: [{ message: 'Demo account does not have access.' }],
        };
      }
      const response = await queryGraphQL(UNMAP_KB_FROM_AGENT, 'UnmapKBFromAgent', {
        request: {
          account_id: accountId,
          kb_id: kbId,
          agent_id: agentId,
        },
      });

      if (response?.data?.errors && response.data.errors.length > 0) {
        const errorMessage = extractErrorMessage(response, 'Failed to unmap knowledge base from agent');
        return { data: null, errors: [{ message: errorMessage }] };
      }

      if (response?.data?.data?.ai_delete_kb_mapping) {
        const result = response.data.data.ai_delete_kb_mapping;
        if (result.errors && result.errors.length > 0) {
          return { data: null, errors: result.errors };
        }
        return { data: result.data, errors: [] };
      }
      return { data: null, errors: [{ message: 'Failed to unmap knowledge base from agent' }] };
    } catch (error) {
      console.error('Error unmapping knowledge base from agent:', error);
      return { data: null, errors: [{ message: 'An error occurred while unmapping knowledge base from agent' }] };
    }
  },

  /**
   * Get all agents with their KB mapping counts
   * Returns [{agent_id, kb_count}]
   */
  getAgentsWithKbCounts: async (accountId: string) => {
    if (accountId == 'demo') {
      return {
        data: [],
        errors: [],
      };
    }
    const LIST_AGENTS_WITH_KB_COUNTS = `
      query ListAgentsWithKBCounts($request: ListAgentsWithKBCountsRequest!) {
        ai_list_agents_with_kb_counts(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;

    try {
      const response = await queryGraphQL(LIST_AGENTS_WITH_KB_COUNTS, 'ListAgentsWithKBCounts', {
        request: {
          account_id: accountId,
        },
      });

      if (response?.data?.data?.ai_list_agents_with_kb_counts) {
        const result = response.data.data.ai_list_agents_with_kb_counts;
        if (result.errors && result.errors.length > 0) {
          return { data: [], errors: result.errors };
        }
        // Data might be returned as a JSON string or array
        let parsedData = result.data;
        if (typeof result.data === 'string') {
          try {
            parsedData = JSON.parse(result.data);
          } catch {
            parsedData = [];
          }
        }
        return { data: parsedData || [], errors: [] };
      }
      return { data: [], errors: [{ message: 'Failed to fetch agents with KB counts' }] };
    } catch (error) {
      console.error('Error fetching agents with KB counts:', error);
      return { data: [], errors: [{ message: 'An error occurred while fetching agents with KB counts' }] };
    }
  },

  getKBLoadHistory: async (accountId: string, kbId: string) => {
    const GET_KB_LOAD_HISTORY = `
      query GetKBLoadHistory($request: GetKBLoadHistoryRequest!) {
        ai_get_kb_load_history(request: $request) {
          data {
            id
            document_count
            expected_document_count
            total_tokens
            embedding_provider
            embedding_model
            request_status
            error_message
            trigger_type
            triggered_by
            load_duration_seconds
            created_at
          }
          errors {
            message
          }
        }
      }
    `;
    try {
      if (accountId === 'demo') {
        return { data: [], errors: [] };
      }
      const response = await queryGraphQL(GET_KB_LOAD_HISTORY, 'GetKBLoadHistory', {
        request: { account_id: accountId, kb_id: kbId },
      });
      if (response?.data?.data?.ai_get_kb_load_history) {
        const result = response.data.data.ai_get_kb_load_history;
        return { data: result.data || [], errors: result.errors || [] };
      }
      return { data: [], errors: [{ message: 'Failed to fetch load history' }] };
    } catch (error) {
      console.error('Error fetching KB load history:', error);
      return { data: [], errors: [{ message: 'An error occurred while fetching load history' }] };
    }
  },

  /**
   * List one page of a knowledge base's stored documents (title and link, no
   * content). Pass the returned nextOffset back to fetch the next page.
   */
  getKBDocuments: async (accountId: string, kbId: string, offset?: string | null) => {
    const LIST_KB_DOCUMENTS = `
      query ListKBDocuments($request: ListKBDocumentsRequest!) {
        ai_list_kb_documents(request: $request) {
          data {
            items {
              id
              title
              url
              document_key
              note_category
              account_marks
              kind
              shape
              capabilities
            }
            next_offset
            indexed
          }
          errors {
            message
          }
        }
      }
    `;
    try {
      if (accountId === 'demo') {
        return { data: { items: [], nextOffset: null }, errors: [] };
      }
      const response = await queryGraphQL(LIST_KB_DOCUMENTS, 'ListKBDocuments', {
        request: { account_id: accountId, kb_id: kbId, limit: KB_DOCUMENTS_PAGE_SIZE, offset: offset || '' },
      });
      const result = response?.data?.data?.ai_list_kb_documents;
      if (result?.errors?.length) {
        return { data: null, errors: result.errors };
      }
      if (result?.data) {
        return {
          data: { items: result.data.items || [], nextOffset: result.data.next_offset || null, indexed: result.data.indexed ?? null },
          errors: [],
        };
      }
      return { data: null, errors: [{ message: extractErrorMessage(response, 'Failed to fetch documents') }] };
    } catch (error) {
      console.error('Error fetching KB documents:', error);
      return { data: null, errors: [{ message: 'An error occurred while fetching documents' }] };
    }
  },

  /**
   * Fetch one stored document of a knowledge base with its full content.
   */
  getKBDocument: async (accountId: string, kbId: string, documentId: string) => {
    const GET_KB_DOCUMENT = `
      query GetKBDocument($request: GetKBDocumentRequest!) {
        ai_get_kb_document(request: $request) {
          data {
            id
            title
            url
            content
            content_source
            content_type
          }
          errors {
            message
          }
        }
      }
    `;
    try {
      if (accountId === 'demo') {
        return { data: null, errors: [{ message: 'Demo account does not have access.' }] };
      }
      const response = await queryGraphQL(GET_KB_DOCUMENT, 'GetKBDocument', {
        request: { account_id: accountId, kb_id: kbId, document_id: documentId },
      });
      const result = response?.data?.data?.ai_get_kb_document;
      if (result?.errors?.length) {
        return { data: null, errors: result.errors };
      }
      if (result?.data) {
        return { data: result.data, errors: [] };
      }
      return { data: null, errors: [{ message: extractErrorMessage(response, 'Failed to fetch document') }] };
    } catch (error) {
      console.error('Error fetching KB document:', error);
      return { data: null, errors: [{ message: 'An error occurred while fetching document' }] };
    }
  },

  /**
   * Mark one document of a knowledge base as a procedure ('sop') or reference
   * material ('fact'). An empty category clears the mark.
   *
   * Keyed on documentKey, not the document id: ids are content hashes the next
   * sync replaces, so a mark stored against one would quietly detach.
   */
  setKBDocumentCategory: async (accountId: string, kbId: string, documentKey: string, noteCategory: string) => {
    const SET_KB_DOCUMENT_CATEGORY = `
      mutation UpsertKBDocumentCategory($request: UpsertKBDocumentCategoryRequest!) {
        ai_upsert_kb_document_category(request: $request) {
          data {
            status
            document_key
            note_category
          }
          errors {
            message
          }
        }
      }
    `;
    try {
      if (accountId === 'demo') {
        return { data: null, errors: [{ message: 'Demo account does not have access.' }] };
      }
      const response = await queryGraphQL(SET_KB_DOCUMENT_CATEGORY, 'UpsertKBDocumentCategory', {
        request: { account_id: accountId, kb_id: kbId, document_key: documentKey, note_category: noteCategory },
      });
      const result = response?.data?.data?.ai_upsert_kb_document_category;
      if (result?.errors?.length) {
        return { data: null, errors: result.errors };
      }
      if (result?.data) {
        return { data: result.data, errors: [] };
      }
      return { data: null, errors: [{ message: extractErrorMessage(response, 'Failed to update document category') }] };
    } catch (error) {
      console.error('Error setting KB document category:', error);
      return { data: null, errors: [{ message: 'An error occurred while updating the document category' }] };
    }
  },

  /**
   * Start reviewing one document as an SOP. The review is one model call that can
   * take minutes, so it runs in the background: this returns its state at once
   * ({ status: 'running' }), and getKBDocumentPlan returns the automation plan
   * (the steps, the capability for each, who has to act, coverage) when it is done.
   */
  generateKBDocumentPlan: async (accountId: string, kbId: string, documentId: string) => {
    const GENERATE_KB_DOCUMENT_PLAN = `
      mutation GenerateKBDocumentPlan($request: GetKBDocumentRequest!) {
        ai_generate_kb_document_plan(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;
    try {
      if (accountId === 'demo') {
        return { data: null, errors: [{ message: 'Demo account does not have access.' }] };
      }
      const response = await queryGraphQL(GENERATE_KB_DOCUMENT_PLAN, 'GenerateKBDocumentPlan', {
        request: { account_id: accountId, kb_id: kbId, document_id: documentId },
      });
      const result = response?.data?.data?.ai_generate_kb_document_plan;
      if (result?.errors?.length) {
        return { data: null, errors: result.errors };
      }
      if (result?.data) {
        return { data: result.data, errors: [] };
      }
      return { data: null, errors: [{ message: extractErrorMessage(response, 'Failed to review the document') }] };
    } catch (error) {
      console.error('Error reviewing KB document:', error);
      return { data: null, errors: [{ message: 'An error occurred while reviewing the document' }] };
    }
  },

  /**
   * Read the state of a document's latest review, which runs in the background after
   * generateKBDocumentPlan starts it: { status: 'running' | 'done' | 'failed' | 'none', plan?, error?,
   * reviewed_by?, reviewed_at?, version? }. A finished review is stored, so a reviewed document reads
   * as done with who reviewed it, when, and the version of the document the plan was made from; a
   * failed one carries the last stored plan.
   */
  getKBDocumentPlan: async (accountId: string, kbId: string, documentId: string) => {
    const GET_KB_DOCUMENT_PLAN = `
      query GetKBDocumentPlan($request: GetKBDocumentRequest!) {
        ai_get_kb_document_plan(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;
    try {
      const response = await queryGraphQL(GET_KB_DOCUMENT_PLAN, 'GetKBDocumentPlan', {
        request: { account_id: accountId, kb_id: kbId, document_id: documentId },
      });
      const result = response?.data?.data?.ai_get_kb_document_plan;
      if (result?.errors?.length) {
        return { data: null, errors: result.errors };
      }
      if (result?.data) {
        return { data: result.data, errors: [] };
      }
      return { data: null, errors: [{ message: extractErrorMessage(response, 'Failed to check the review') }] };
    } catch (error) {
      console.error('Error checking KB document review:', error);
      return { data: null, errors: [{ message: 'An error occurred while checking the review' }] };
    }
  },

  /**
   * List every SOP in the account's knowledge bases with its coverage from the latest stored review:
   * { summary: { sops, reviewed, average_coverage, no_capability_steps }, items: [...], truncated }.
   * The summary is counted from stored reviews alone; an item's document_id is empty when the search
   * index could not say what the page's current id is.
   */
  listSOPReviews: async (accountId: string) => {
    const LIST_SOP_REVIEWS = `
      query ListSOPReviews($request: ListKBRequest!) {
        ai_list_sop_reviews(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;
    try {
      const response = await queryGraphQL(LIST_SOP_REVIEWS, 'ListSOPReviews', { request: { account_id: accountId } });
      const result = response?.data?.data?.ai_list_sop_reviews;
      if (result?.errors?.length) {
        return { data: null, errors: result.errors };
      }
      if (result?.data) {
        return { data: result.data, errors: [] };
      }
      return { data: null, errors: [{ message: extractErrorMessage(response, 'Failed to list the SOPs') }] };
    } catch (error) {
      console.error('Error listing SOP reviews:', error);
      return { data: null, errors: [{ message: 'An error occurred while listing the SOPs' }] };
    }
  },

  /**
   * Run the real KB pre-step retrieval for a question without asking an agent
   * anything. Returns each retrieved document ranked, with whether it would
   * actually reach the prompt.
   *
   * kbId is optional — supplying it searches ONLY that knowledge base's own
   * collection, answering "does this KB answer the question?". Omitting it
   * probes every KB in the account, which is what the pre-step does.
   */
  testRetrieval: async (accountId: string, query: string, kbId?: string) => {
    const TEST_RETRIEVAL = `
      query TestKBRetrieval($request: TestKBRetrievalRequest!) {
        ai_list_kb_retrieval(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;
    try {
      if (accountId === 'demo') {
        return { data: null, errors: [{ message: 'Demo account does not have access.' }] };
      }
      const response = await queryGraphQL(TEST_RETRIEVAL, 'TestKBRetrieval', {
        request: { account_id: accountId, query, kb_id: kbId || '' },
      });
      if (response?.data?.data?.ai_list_kb_retrieval) {
        const result = response.data.data.ai_list_kb_retrieval;
        if (result.errors && result.errors.length > 0) {
          return { data: null, errors: result.errors };
        }
        return { data: result.data, errors: [] };
      }
      return { data: null, errors: [{ message: extractErrorMessage(response, 'Failed to test retrieval') }] };
    } catch (error) {
      console.error('Error testing KB retrieval:', error);
      return { data: null, errors: [{ message: 'An error occurred while testing retrieval' }] };
    }
  },

  /**
   * Turn a knowledge base on or off. A disabled KB keeps its content, its
   * indexed vectors and its agent mappings, but is excluded from RAG search
   * and from every agent prompt until it is re-enabled.
   */
  setKnowledgeBaseEnabled: async (accountId: string, kbId: string, enabled: boolean) => {
    const SET_KB_ENABLED = `
      mutation SetKBEnabled($request: UpdateKBEnabledRequest!) {
        ai_update_kb_enabled(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;
    try {
      if (accountId === 'demo') {
        return { data: null, errors: [{ message: 'Demo account does not have access.' }] };
      }
      const response = await queryGraphQL(SET_KB_ENABLED, 'SetKBEnabled', {
        request: { account_id: accountId, kb_id: kbId, enabled },
      });

      if (response?.data?.errors && response.data.errors.length > 0) {
        const errorMessage = extractErrorMessage(response, 'Failed to update knowledge base');
        return { data: null, errors: [{ message: errorMessage }] };
      }

      if (response?.data?.data?.ai_update_kb_enabled) {
        const result = response.data.data.ai_update_kb_enabled;
        if (result.errors && result.errors.length > 0) {
          return { data: null, errors: result.errors };
        }
        return { data: result.data, errors: [] };
      }
      return { data: null, errors: [{ message: 'Failed to update knowledge base' }] };
    } catch (error) {
      console.error('Error updating knowledge base enabled flag:', error);
      return { data: null, errors: [{ message: 'An error occurred while updating the knowledge base' }] };
    }
  },

  retriggerKB: async (accountId: string, kbId: string) => {
    const RETRIGGER_KB = `
      mutation RetriggerKB($request: RetriggerKBRequest!) {
        ai_sync_kb(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;
    try {
      if (accountId === 'demo') {
        return { data: null, errors: [{ message: 'Demo account does not have access.' }] };
      }
      const response = await queryGraphQL(RETRIGGER_KB, 'RetriggerKB', {
        request: { account_id: accountId, kb_id: kbId },
      });
      if (response?.data?.data?.ai_sync_kb) {
        const result = response.data.data.ai_sync_kb;
        if (result.errors && result.errors.length > 0) {
          return { data: null, errors: result.errors };
        }
        return { data: result.data, errors: [] };
      }
      return { data: null, errors: [{ message: extractErrorMessage(response, 'Failed to retrigger knowledge base') }] };
    } catch (error) {
      console.error('Error retriggering KB:', error);
      return { data: null, errors: [{ message: 'An error occurred while retriggering' }] };
    }
  },

  /**
   * Change the scope of a knowledge base (tenant admins only): widen it to the
   * organisation, restrict it to selected accounts, or move it back to one
   * account (visibility 'account' with targetAccountId).
   */
  updateKnowledgeBaseVisibility: async (kbId: string, visibility: string, accountIds: string[] = [], targetAccountId = '') => {
    const UPDATE_KB_VISIBILITY = `
      mutation UpdateKBVisibility($request: UpdateKBVisibilityRequest!) {
        ai_update_kb_visibility(request: $request) {
          data {
            id
            account_id
            visibility
          }
          errors {
            message
          }
        }
      }
    `;
    try {
      const response = await queryGraphQL(UPDATE_KB_VISIBILITY, 'UpdateKBVisibility', {
        request: { kb_id: kbId, visibility, account_ids: accountIds, target_account_id: targetAccountId },
      });
      if (response?.data?.errors && response.data.errors.length > 0) {
        return { data: null, errors: [{ message: extractErrorMessage(response, 'Failed to change who can use it') }] };
      }
      const result = response?.data?.data?.ai_update_kb_visibility;
      if (result) {
        if (result.errors && result.errors.length > 0) {
          return { data: null, errors: result.errors };
        }
        return { data: result.data, errors: [] };
      }
      return { data: null, errors: [{ message: 'Failed to change who can use it' }] };
    } catch (error) {
      console.error('Error updating knowledge base visibility:', error);
      return { data: null, errors: [{ message: 'An error occurred while changing who can use it' }] };
    }
  },

  /**
   * Switch an organisation knowledge base off or on for one account only.
   */
  setKnowledgeBaseAccountOverride: async (accountId: string, kbId: string, enabled: boolean) => {
    const SET_KB_ACCOUNT_OVERRIDE = `
      mutation SetKBAccountOverride($request: UpdateKBAccountOverrideRequest!) {
        ai_update_kb_account_override(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;
    try {
      if (accountId === 'demo') {
        return { data: null, errors: [{ message: 'Demo account does not have access.' }] };
      }
      const response = await queryGraphQL(SET_KB_ACCOUNT_OVERRIDE, 'SetKBAccountOverride', {
        request: { account_id: accountId, kb_id: kbId, enabled },
      });
      if (response?.data?.errors && response.data.errors.length > 0) {
        return { data: null, errors: [{ message: extractErrorMessage(response, 'Failed to update knowledge base') }] };
      }
      const result = response?.data?.data?.ai_update_kb_account_override;
      if (result) {
        if (result.errors && result.errors.length > 0) {
          return { data: null, errors: result.errors };
        }
        return { data: result.data, errors: [] };
      }
      return { data: null, errors: [{ message: 'Failed to update knowledge base' }] };
    } catch (error) {
      console.error('Error updating knowledge base account switch:', error);
      return { data: null, errors: [{ message: 'An error occurred while updating the knowledge base' }] };
    }
  },

  /**
   * The per-account switches of an organisation knowledge base (tenant admins).
   * For a selected-accounts KB, the accounts switched on are the selection.
   */
  listKnowledgeBaseAccountOverrides: async (kbId: string) => {
    const LIST_KB_ACCOUNT_OVERRIDES = `
      query ListKBAccountOverrides($request: ListKBAccountOverridesRequest!) {
        ai_list_kb_account_overrides(request: $request) {
          data {
            account_id
            account_name
            enabled
          }
          errors {
            message
          }
        }
      }
    `;
    try {
      const response = await queryGraphQL(LIST_KB_ACCOUNT_OVERRIDES, 'ListKBAccountOverrides', {
        request: { kb_id: kbId },
      });
      const result = response?.data?.data?.ai_list_kb_account_overrides;
      if (result) {
        return { data: result.data || [], errors: result.errors || [] };
      }
      return { data: [], errors: [{ message: extractErrorMessage(response, 'Failed to load account switches') }] };
    } catch (error) {
      console.error('Error listing knowledge base account switches:', error);
      return { data: [], errors: [{ message: 'An error occurred while loading account switches' }] };
    }
  },
  /**
   * Skill sources (tenant admins): GitHub repositories whose Agent Skills
   * folders (a SKILL.md each) become read-only organisation skills.
   */
  listSkillSources: async () => {
    const LIST_SKILL_SOURCES = `
      query ListKBSkillSources {
        ai_list_kb_skill_sources {
          data {${SKILL_SOURCE_FIELDS}}
          errors {
            message
          }
        }
      }
    `;
    const result = await runSkillSourceAction<SkillSource[]>(
      LIST_SKILL_SOURCES,
      'ListKBSkillSources',
      'ai_list_kb_skill_sources',
      undefined,
      'Failed to load skill sources'
    );
    return { data: result.data || [], errors: result.errors };
  },

  createSkillSource: async ({ repo, folder, branch, visibility, accountIds }: CreateSkillSourcePayload) => {
    const CREATE_SKILL_SOURCE = `
      mutation CreateKBSkillSource($request: CreateKBSkillSourceRequest!) {
        ai_create_kb_skill_source(request: $request) {
          data {${SKILL_SOURCE_FIELDS}}
          errors {
            message
          }
        }
      }
    `;
    return runSkillSourceAction<SkillSource>(
      CREATE_SKILL_SOURCE,
      'CreateKBSkillSource',
      'ai_create_kb_skill_source',
      {
        request: {
          repo,
          folder: folder || '',
          branch: branch || '',
          visibility: visibility || 'organisation',
          account_ids: visibility === 'selected_accounts' ? accountIds || [] : [],
        },
      },
      'Failed to add the skill source'
    );
  },

  updateSkillSource: async (id: string, visibility: string, accountIds: string[] = []) => {
    const UPDATE_SKILL_SOURCE = `
      mutation UpdateKBSkillSource($request: UpdateKBSkillSourceRequest!) {
        ai_update_kb_skill_source(request: $request) {
          data {${SKILL_SOURCE_FIELDS}}
          errors {
            message
          }
        }
      }
    `;
    return runSkillSourceAction<SkillSource>(
      UPDATE_SKILL_SOURCE,
      'UpdateKBSkillSource',
      'ai_update_kb_skill_source',
      { request: { id, visibility, account_ids: visibility === 'selected_accounts' ? accountIds : [] } },
      'Failed to change who can use the skill source'
    );
  },

  setSkillSourceAutoSync: async (id: string, autoSync: boolean) => {
    const UPDATE_SKILL_SOURCE = `
      mutation UpdateKBSkillSource($request: UpdateKBSkillSourceRequest!) {
        ai_update_kb_skill_source(request: $request) {
          data {${SKILL_SOURCE_FIELDS}}
          errors {
            message
          }
        }
      }
    `;
    return runSkillSourceAction<SkillSource>(
      UPDATE_SKILL_SOURCE,
      'UpdateKBSkillSource',
      'ai_update_kb_skill_source',
      { request: { id, auto_sync: autoSync } },
      'Failed to change Auto sync'
    );
  },

  // commit: the update the admin was shown (available_commit); the server
  // refuses a sync to anything newer than what was reviewed.
  syncSkillSource: async (id: string, commit?: string | null) => {
    const SYNC_SKILL_SOURCE = `
      mutation SyncKBSkillSource($request: KBSkillSourceIdRequest!) {
        ai_sync_kb_skill_source(request: $request) {
          data {
            commit
            found
            added
            updated
            archived
            skipped {
              source_path
              reason
            }
          }
          errors {
            message
          }
        }
      }
    `;
    return runSkillSourceAction<SkillSourceSyncReport>(
      SYNC_SKILL_SOURCE,
      'SyncKBSkillSource',
      'ai_sync_kb_skill_source',
      { request: commit ? { id, commit } : { id } },
      'Failed to sync the skill source'
    );
  },

  deleteSkillSource: async (id: string) => {
    const DELETE_SKILL_SOURCE = `
      mutation DeleteKBSkillSource($request: KBSkillSourceIdRequest!) {
        ai_delete_kb_skill_source(request: $request) {
          data
          errors {
            message
          }
        }
      }
    `;
    return runSkillSourceAction<{ status: string; id: string }>(
      DELETE_SKILL_SOURCE,
      'DeleteKBSkillSource',
      'ai_delete_kb_skill_source',
      { request: { id } },
      'Failed to remove the skill source'
    );
  },
};

export default apiKnowledgeBase;
