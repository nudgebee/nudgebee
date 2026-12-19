import { queryGraphQL } from '@lib/HttpService';

export const DIAGNOSTICS_SECTIONS = ['pods', 'logs', 'broker', 'agents', 'agent_logs', 'database'] as const;
export type DiagnosticsSection = (typeof DIAGNOSTICS_SECTIONS)[number];

export interface DiagnosticsSectionResult {
  status: 'ok' | 'error';
  error?: string;
  duration_ms: number;
  data?: unknown;
}

export interface DiagnosticsManifest {
  format: string;
  generated_at: string;
  generated_by: string;
  case_id?: string;
  sections: DiagnosticsSection[];
  log_window: string;
  note: string;
}

export interface DiagnosticsBundle {
  manifest: DiagnosticsManifest;
  sections: Partial<Record<DiagnosticsSection, DiagnosticsSectionResult>>;
  support_public_key: string;
}

export type AgentVersionStatus = 'ok' | 'below_minimum' | 'not_reported' | 'unknown' | 'no_minimum';

export interface DiagnosticsAgent {
  id: string;
  type: string;
  account_name: string;
  status: string;
  version: string;
  minimum_version?: string;
  version_status: AgentVersionStatus;
  last_connected_at?: string;
}

export interface DiagnosticsAgentsResponse {
  minimum_versions: Record<string, string>;
  agents: DiagnosticsAgent[];
}

// Section payloads are free-form JSON, selected as leaves so the gateway
// passes them through whole.
const GENERATE_BUNDLE = `
mutation DiagnosticsGenerateBundle($sections: [String!], $caseId: String) {
  diagnostics_generate_bundle(sections: $sections, case_id: $caseId) {
    manifest
    sections
    support_public_key
  }
}`;

const LIST_AGENTS = `
query DiagnosticsListAgents {
  diagnostics_list_agents {
    minimum_versions
    agents
  }
}`;

function firstError(response: any): string | undefined {
  return response?.data?.errors?.[0]?.message;
}

export async function generateDiagnosticsBundle(sections: DiagnosticsSection[], caseId: string): Promise<DiagnosticsBundle> {
  const response = await queryGraphQL(GENERATE_BUNDLE, 'DiagnosticsGenerateBundle', { sections, caseId: caseId || null });
  const bundle = response?.data?.data?.diagnostics_generate_bundle;
  if (!bundle) throw new Error(firstError(response) || 'Could not generate the diagnostics bundle.');
  return bundle;
}

export async function listDiagnosticsAgents(): Promise<DiagnosticsAgentsResponse> {
  const response = await queryGraphQL(LIST_AGENTS, 'DiagnosticsListAgents', {});
  const result = response?.data?.data?.diagnostics_list_agents;
  if (!result) throw new Error(firstError(response) || 'Could not load agents.');
  return { minimum_versions: result.minimum_versions ?? {}, agents: result.agents ?? [] };
}
