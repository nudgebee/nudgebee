import React from 'react';
import { render, screen } from '@testing-library/react';
import ToolApprovalsAdminTab, { conditionDraft, parseCondition, wildcardBeforeVerb } from './ToolApprovalsAdminTab';
import { listToolApprovalAccounts, listToolApprovalRules, type ToolApprovalCondition } from '@api1/tool-approval';
import { getUserSession, isTenantAdmin } from '@lib/auth';

jest.mock('@api1/tool-approval', () => ({
  ...jest.requireActual('@api1/tool-approval'),
  listToolApprovalRules: jest.fn(),
  listToolApprovalAccounts: jest.fn(),
}));
jest.mock('@lib/auth', () => ({ isTenantAdmin: jest.fn(), getUserSession: jest.fn() }));

const mocked = <T,>(fn: T) => fn as unknown as jest.Mock;
const READ_ONLY_REASON = 'Only a tenant admin can add or change rules.';

describe('tool approvals read-only reason', () => {
  beforeEach(() => {
    mocked(listToolApprovalRules).mockResolvedValue({ rules: [], integration_names: {}, enabled: true });
    mocked(listToolApprovalAccounts).mockResolvedValue([]);
    mocked(getUserSession).mockReturnValue({ isSuperAdmin: false });
  });

  it('tells a non-tenant-admin why Add rule is disabled', async () => {
    mocked(isTenantAdmin).mockReturnValue(false);
    render(<ToolApprovalsAdminTab />);
    expect(await screen.findByText('No automatic approval rules')).toBeInTheDocument();
    expect(screen.getByText(READ_ONLY_REASON)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Add rule' })).toBeDisabled();
  });

  it('shows no read-only reason to a tenant admin', async () => {
    mocked(isTenantAdmin).mockReturnValue(true);
    render(<ToolApprovalsAdminTab />);
    expect(await screen.findByText('No automatic approval rules')).toBeInTheDocument();
    expect(screen.queryByText(READ_ONLY_REASON)).not.toBeInTheDocument();
  });
});

describe('tool approval argument condition editor', () => {
  it.each<ToolApprovalCondition>([
    { path: 'metadata.namespace', operator: 'equals', value: 'production' },
    { path: 'replicas', operator: 'equals', value: 3 },
    { path: 'dry_run', operator: 'equals', value: false },
    { path: 'selector', operator: 'equals', value: { app: 'api' } },
    { path: 'nullable', operator: 'equals', value: null },
    { path: 'resource.name', operator: 'regex', value: 'prod-.*' },
  ])('preserves typed condition %#', (condition) => {
    expect(parseCondition(conditionDraft(condition))).toEqual(condition);
  });

  it('rejects an invalid numeric value before saving', () => {
    expect(() => parseCondition({ path: 'replicas', operator: 'equals', valueType: 'number', value: 'three' })).toThrow(
      '"replicas" needs a valid number.'
    );
  });

  it('requires a field path', () => {
    expect(() => parseCondition({ path: '  ', operator: 'equals', valueType: 'text', value: 'value' })).toThrow(
      'Every argument condition needs a field path.'
    );
  });
});

describe('regex patterns with a wildcard before the verb', () => {
  it.each(['kubectl.*rollout restart.*', 'kubectl .* rollout restart .*', 'kubectl.+delete'])('warns for %s', (pattern) => {
    expect(wildcardBeforeVerb(pattern)).toBe(true);
  });

  it.each(['kubectl rollout restart .*', 'kubectl get pods -n (staging|dev)', 'kubectl (-n \\S+ )?rollout restart .*'])('accepts %s', (pattern) => {
    expect(wildcardBeforeVerb(pattern)).toBe(false);
  });
});
