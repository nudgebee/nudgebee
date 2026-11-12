import { ACCOUNT_BOUND_MODULES } from '@lib/auth';
import { moduleScope } from '@lib/permissionCatalog';
import { loadRpcRoutes } from '@lib/rpcRoutes';

// A module's UI surfaces honour a grant bound to an account (hasGrantOnAccount)
// only when a bound grant reaches every action of the module an account role may
// call: a /rpc/query read, or a custom handler flagged account_enforced /
// account_agnostic. These actions are held back for a product decision and stay
// refused for a bound grant; the module's pages work without them.
const ACCOUNT_BOUND_HELD_ACTIONS: Record<string, string[]> = {
  // Impact walks the knowledge graph, whose reads have no account check yet.
  events: ['event_get_impact'],
  // Writes credentials shared by every account on the same identity.
  cloud: ['cloud_update_credentials'],
  // The caller's own bookmarks and conversations: no account to refuse, and
  // whether an owner keeps them on an account they lost is a product call.
  ai_conversations: ['ai_create_saved_conversation', 'ai_delete_llm_conversation_by_id', 'ai_delete_saved_conversation'],
  // Per-account overrides of a tenant knowledge base: a test pins them refused.
  // Reviewing a document as an automation plan needs ai_kbs Read as well as
  // Execute (its document read checks Read), which a one-key pin cannot express.
  ai_kbs: ['ai_generate_kb_document_plan', 'ai_update_kb_account_override'],
  // Running a stored remediation skips the k8s/cloud Execute checks; the shared
  // workspace holds other people's conversation files.
  ai_misc: ['ai_get_workspace_file', 'ai_remediation_execute'],
  // Similar past incidents (#44241, new on main): the gateway classifies both
  // as ai_generation:Read, but the handler checks an ai_rca grant, so neither
  // key alone reaches them; reconcile the two before flagging.
  ai_generation: ['events_generate_similar_incidents', 'events_get_similar_incidents'],
};

const ACCOUNT_ROLES = /account|namespace/;

function unreachable(module: string): string[] {
  const routes = loadRpcRoutes();
  return Object.entries(routes)
    .filter(([, r]) => r.permission?.split(':')[0] === module)
    .filter(([, r]) => [...r.allowedRoles].some((role) => ACCOUNT_ROLES.test(role)))
    .filter(([, r]) => !r.handler.endsWith('/rpc/query') && !r.accountEnforced && !r.accountAgnostic)
    .map(([name]) => name)
    .sort();
}

describe('ACCOUNT_BOUND_MODULES', () => {
  it.each([...ACCOUNT_BOUND_MODULES])('%s: a bound grant reaches every action an account role may call', (module) => {
    expect(moduleScope(module)).toBe('account');
    expect(unreachable(module)).toEqual([...(ACCOUNT_BOUND_HELD_ACTIONS[module] ?? [])].sort());
  });

  it('holds back only actions of listed modules', () => {
    for (const module of Object.keys(ACCOUNT_BOUND_HELD_ACTIONS)) expect(ACCOUNT_BOUND_MODULES.has(module)).toBe(true);
  });
});
