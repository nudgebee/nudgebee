import { buildDrawerTasks } from '@hooks/useLLMInvestigationControl';
import { uniqueReferences, withStepRowIds, withoutOwnStepReference } from '../stepReferences';

const step = (query, extra = {}) => ({ type: 'step', text: 'Query step', url: '', query, ...extra });
const link = { type: '', text: 'Query Prometheus', url: 'https://x/kubernetes/details/a?query=up' };

describe('step sources', () => {
  it('stamps the row a step source was read from, and leaves other sources alone', () => {
    const out = withStepRowIds([step('up'), link], 'row-1');
    expect(out[0].rowId).toBe('row-1');
    expect(out[1]).toBe(link);
    expect(withStepRowIds([step('up', { rowId: 'kept' })], 'row-2')[0].rowId).toBe('kept');
  });

  it('counts one source per URL and one per query, keeping the last run of a repeated query', () => {
    const refs = [step('up', { rowId: 'r1' }), link, step('rate(x[5m])', { rowId: 'r2' }), step('up', { rowId: 'r3' }), link];
    const unique = uniqueReferences(refs);
    expect(unique).toHaveLength(3);
    expect(unique.find((r) => r.query === 'up').rowId).toBe('r3');
  });

  it("drops only a row's own step source from that row's popover", () => {
    const own = step('up', { rowId: 'row-1' });
    const child = step('sum(up)', { rowId: 'row-2' });
    expect(withoutOwnStepReference([own, child, link], 'row-1')).toEqual([child, link]);
    expect(withoutOwnStepReference([own, link], undefined)).toEqual([own, link]);
  });

  it('treats stored references that are not a list as no sources', () => {
    expect(withStepRowIds(null, 'row-1')).toEqual([]);
    expect(withStepRowIds({ type: 'step' }, 'row-1')).toEqual([]);
    expect(uniqueReferences('not a list')).toEqual([]);
    expect(withoutOwnStepReference(undefined, 'row-1')).toEqual([]);
  });

  it("gives every query step in an answer's drawer tasks its own row id", () => {
    const agents = [
      {
        id: 'orch',
        agent_name: 'vm_orchestrator',
        parent_agent_id: '00000000-0000-0000-0000-000000000000',
        status: 'success',
        llm_conversation_tool_calls: [
          { id: 'row-a', tool_id: 'call_1', tool_name: 'prometheus_execute', status: 'success', references: JSON.stringify([step('up')]) },
          { id: 'row-b', tool_id: 'call_1', tool_name: 'prometheus_execute', status: 'success', references: [step('sum(up)')] },
        ],
      },
    ];
    const tasks = buildDrawerTasks(agents, {});
    expect(tasks.find((t) => t.id === 'row-a').references[0].rowId).toBe('row-a');
    expect(tasks.find((t) => t.id === 'row-b').references[0].rowId).toBe('row-b');
    expect(tasks.find((t) => t.id === 'orch').references.map((r) => r.rowId)).toEqual(['row-a', 'row-b']);
  });
});
