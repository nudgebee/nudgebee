import { SOURCE_DOES_NOT_PROVIDE, utilisationEmptyReason } from '@components/k8s/common/utilisationEmptyReason';

const empty = (key, note) => ({ query_key: key, payload: [], ...(note && { note }) });
const filled = (key) => ({ query_key: key, payload: [{ timestamps: [1], values: [2] }] });

describe('utilisationEmptyReason', () => {
  it('turns the internal "does not answer" note into a plain sentence', () => {
    const results = [
      empty('disk_used', 'sciencelogic does not answer utilisation key "disk_used" at node scope'),
      empty('disk_total', 'sciencelogic does not answer utilisation key "disk_total" at node scope'),
    ];
    expect(utilisationEmptyReason(results, ['disk_used', 'disk_total'])).toBe(SOURCE_DOES_NOT_PROVIDE);
  });

  it("shows a provider's own note as written", () => {
    const note = 'ScienceLogic SL1 has no per-pod or per-container metrics';
    const results = [empty('pvc_usage', 'sciencelogic does not answer utilisation key "pvc_usage" at node scope'), empty('pvc_requests', note)];
    expect(utilisationEmptyReason(results, ['pvc_usage', 'pvc_requests'])).toBe(note);
  });

  it('says nothing when any key has data, or when the empty result carries no note', () => {
    expect(utilisationEmptyReason([filled('disk_used'), empty('disk_total', 'x does not answer utilisation key')], ['disk_used', 'disk_total'])).toBe(
      ''
    );
    expect(utilisationEmptyReason([empty('disk_used'), empty('disk_total')], ['disk_used', 'disk_total'])).toBe('');
  });

  it('copes with a missing or malformed response', () => {
    expect(utilisationEmptyReason(undefined, ['disk_used'])).toBe('');
    expect(utilisationEmptyReason([], ['disk_used'])).toBe('');
    expect(utilisationEmptyReason([empty('disk_used', 'unknown utilisation key "disk_used"')], ['disk_used'])).toBe(SOURCE_DOES_NOT_PROVIDE);
  });

  it('shows the readable "no metrics provider" note as written', () => {
    const note = 'no metrics provider resolved for this account';
    expect(utilisationEmptyReason([empty('disk_used', note)], ['disk_used'])).toBe(note);
  });
});
