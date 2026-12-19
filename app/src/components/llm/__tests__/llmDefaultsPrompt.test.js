import { decideLLMDefaultsPrompt } from '../llmDefaultsPrompt';

const clean = { env_configured: true, tenant_default: { id: 'x', name: 'x' }, affected: [], replaced_account_defaults: [], blocked: [] };

describe('decideLLMDefaultsPrompt', () => {
  it('returns null without a report or when nothing needs confirming', () => {
    expect(decideLLMDefaultsPrompt(null, { tenantDefault: false, accountDefault: false, hasAccounts: false })).toBeNull();
    expect(decideLLMDefaultsPrompt(clean, { tenantDefault: false, accountDefault: false, hasAccounts: true })).toBeNull();
  });

  it('blocked wins over everything', () => {
    const report = { ...clean, tenant_default: null, blocked: [{ account_id: 'a' }], replaces_tenant_default: { id: 'y', name: 'y' } };
    expect(decideLLMDefaultsPrompt(report, { tenantDefault: true, accountDefault: false, hasAccounts: true })).toMatchObject({ kind: 'blocked' });
  });

  it('offers the tenant default once when the tenant has none, pre-ticked without a platform LLM', () => {
    const none = { ...clean, tenant_default: null };
    expect(decideLLMDefaultsPrompt({ ...none, env_configured: false }, { tenantDefault: false, accountDefault: false, hasAccounts: true })).toEqual({
      kind: 'first',
      tenantDefault: true,
      accountDefault: false,
      askAccountDefault: true,
    });
    expect(decideLLMDefaultsPrompt(none, { tenantDefault: false, accountDefault: true, hasAccounts: true })).toMatchObject({
      kind: 'first',
      tenantDefault: false,
      askAccountDefault: false,
    });
    // Already ticked, or already asked: no first prompt.
    expect(decideLLMDefaultsPrompt(none, { tenantDefault: true, accountDefault: false, hasAccounts: false })).toBeNull();
    expect(decideLLMDefaultsPrompt(none, { tenantDefault: false, accountDefault: false, hasAccounts: false, skipFirstPrompt: true })).toBeNull();
  });

  it('asks to confirm a replaced default, a config going tenant-wide, or a move to the platform LLM', () => {
    const td = { tenantDefault: true, accountDefault: false, hasAccounts: false };
    expect(decideLLMDefaultsPrompt({ ...clean, replaces_tenant_default: { id: 'y', name: 'y' } }, td)).toMatchObject({ kind: 'confirm' });
    expect(decideLLMDefaultsPrompt({ ...clean, replaced_account_defaults: [{ account_id: 'a' }] }, td)).toMatchObject({ kind: 'confirm' });
    expect(decideLLMDefaultsPrompt({ ...clean, becomes_tenant_wide: true }, td)).toMatchObject({ kind: 'confirm' });
    expect(decideLLMDefaultsPrompt({ ...clean, affected: [{ account_id: 'a', after_source: 'platform' }] }, td)).toMatchObject({ kind: 'confirm' });
    // A move to the tenant default is not confirmed (classic rule, unchanged).
    expect(decideLLMDefaultsPrompt({ ...clean, affected: [{ account_id: 'a', after_source: 'tenant_default' }] }, td)).toBeNull();
  });
});
