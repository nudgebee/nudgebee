import { policyNoteFor } from '@components/common/widgets/TriageScore';

describe('policyNoteFor', () => {
  it('says nothing for an account without a policy', () => {
    expect(policyNoteFor({})).toBeNull();
  });

  it('names the level the policy set', () => {
    expect(policyNoteFor({ policy_status: 'ok', policy_applies: true, policy_level: 'P0' })).toMatch(/^Set by your triage policy · P0/);
  });

  it('says when no line applies', () => {
    expect(policyNoteFor({ policy_status: 'ok', policy_applies: false })).toBe('No line in your triage policy applies to this alert');
  });

  it('says why the policy was not checked', () => {
    expect(policyNoteFor({ policy_status: 'failed', policy_reason: 'budget_exceeded' })).toBe(
      'Your triage policy was not checked: the AI budget is used up'
    );
    expect(policyNoteFor({ policy_status: 'failed', policy_reason: 'paused_after_timeout' })).toMatch(/checks pause for a minute/);
    expect(policyNoteFor({ policy_status: 'failed', policy_reason: 'model_unavailable' })).toBe(
      'Your triage policy could not be checked for this alert'
    );
  });
});
