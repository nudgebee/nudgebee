import { needsLLMDefaultsConfirm } from './LLMDefaultsSummary';

/**
 * Which popup an LLM save needs, from the integrations_check_llm_defaults
 * report (spec: llm/llm-server/docs/llm-default-provider-spec.md, "Popups on
 * Save"). At most one: blocked (D) beats everything; then "no tenant default
 * yet" (A), offered once; then the confirmations (B, C, E, F); else save.
 *
 * Pure so the rule is unit-tested once and shared — the popup never decides
 * anything, api-server re-runs the same check inside the save.
 */
export const decideLLMDefaultsPrompt = (report, { tenantDefault, accountDefault, hasAccounts, skipFirstPrompt = false }) => {
  if (!report) {
    return null;
  }
  if ((report.blocked || []).length > 0) {
    return { kind: 'blocked', tenantDefault, accountDefault, askAccountDefault: false };
  }
  if (!skipFirstPrompt && !report.tenant_default && !tenantDefault) {
    // Pre-tick when there is no platform LLM to fall back to.
    return { kind: 'first', tenantDefault: !report.env_configured, accountDefault, askAccountDefault: hasAccounts && !accountDefault };
  }
  if (needsLLMDefaultsConfirm(report)) {
    return { kind: 'confirm', tenantDefault, accountDefault, askAccountDefault: false };
  }
  return null;
};
