import { authoredGroupKey, planAuthoredGroups, MAX_GROUP_VARIANTS } from '../authoredEvidenceGroups';

const authored = (group, workflowId = 'wf-1', key = 'workflow_evidence') => ({
  type: 'markdown',
  additional_info: { actual_action_name: key, group, source_workflow: { workflow_id: workflowId } },
});
const enricher = { type: 'json', additional_info: { action_name: 'metrics', group: 'g' } };

describe('authoredGroupKey', () => {
  it('keys a grouped card by its automation and group', () => {
    expect(authoredGroupKey(authored('alert-email-1'))).toBe('wf-1|alert-email-1');
    expect(authoredGroupKey(authored('alert-email-1', 'wf-1', 'workflow_evidence_html'))).toBe('wf-1|alert-email-1');
  });

  it('leaves out cards with no group and cards no automation wrote', () => {
    expect(authoredGroupKey(authored(undefined))).toBeNull();
    expect(authoredGroupKey(authored('  '))).toBeNull();
    expect(authoredGroupKey(enricher)).toBeNull();
  });
});

describe('planAuthoredGroups', () => {
  it('puts the views of one email in one card at its first position', () => {
    const evidences = [
      authored('alert-email-1'),
      authored('alert-email-1', 'wf-1', 'workflow_evidence_html'),
      enricher,
      authored('recovery-email-1'),
      authored('recovery-email-1', 'wf-1', 'workflow_evidence_html'),
    ];
    const { firstOf, laterMember } = planAuthoredGroups(evidences);
    expect([...firstOf.entries()]).toEqual([
      [0, [0, 1]],
      [3, [3, 4]],
    ]);
    expect([...laterMember].sort()).toEqual([1, 4]);
  });

  it('never merges two automations that reuse a group name', () => {
    const { firstOf } = planAuthoredGroups([authored('summary', 'wf-1'), authored('summary', 'wf-2')]);
    expect(firstOf.size).toBe(0);
  });

  it('keeps a lone card, and a group too big for the switch, as separate cards', () => {
    expect(planAuthoredGroups([authored('only')]).firstOf.size).toBe(0);
    const tooMany = Array.from({ length: MAX_GROUP_VARIANTS + 1 }, () => authored('big'));
    const { firstOf, laterMember } = planAuthoredGroups(tooMany);
    expect(firstOf.size).toBe(0);
    expect(laterMember.size).toBe(0);
  });

  it('copes with no evidence', () => {
    expect(planAuthoredGroups(undefined).firstOf.size).toBe(0);
  });
});
