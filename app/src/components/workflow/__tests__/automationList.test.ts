import {
  buildAutomationListExportJson,
  calledAutomationNames,
  orderCalleesFirst,
  parseAutomationsFromCode,
  topLevelAutomations,
} from '../workflowExport';

const call = (name: string, extra: Record<string, unknown> = {}) => ({
  id: `call-${name}`,
  type: 'core.call-workflow',
  params: { workflow_name: name, ...extra },
});
const automation = (name: string, ...tasks: unknown[]) => ({ name, definition: { version: 'v1', tasks } });

describe('calledAutomationNames', () => {
  it('finds call steps at any depth, once each', () => {
    const definition = {
      tasks: [
        call('child-a'),
        { id: 'loop', type: 'core.foreach', params: { tasks: [call('child-b'), call('child-a')] } },
        { id: 'p', type: 'core.print' },
      ],
    };
    expect(calledAutomationNames(definition)).toEqual(['child-a', 'child-b']);
  });

  it('leaves out a templated name and a call into another account', () => {
    const definition = { tasks: [call('{{ inputs.target }}'), call('elsewhere', { account_id: 'acc-2' }), call('here', { account_id: '' })] };
    expect(calledAutomationNames(definition)).toEqual(['here']);
  });

  it("keeps a call that names the caller's own account", () => {
    const definition = { tasks: [call('sibling', { account_id: 'ACC-1' })] };
    expect(calledAutomationNames(definition, 'acc-1')).toEqual(['sibling']);
    expect(calledAutomationNames(definition, '')).toEqual([]);
  });

  it('finds nothing in a definition without call steps', () => {
    expect(calledAutomationNames({ tasks: [{ id: 'p', type: 'core.print' }] })).toEqual([]);
    expect(calledAutomationNames(undefined)).toEqual([]);
  });
});

describe('orderCalleesFirst', () => {
  it('puts each automation after the ones it calls, however deep', () => {
    const parent = automation('parent', call('child'));
    const child = automation('child', call('grandchild'));
    const grandchild = automation('grandchild');
    const result = orderCalleesFirst([parent, child, grandchild]);
    expect('ordered' in result && result.ordered.map((item) => item.name)).toEqual(['grandchild', 'child', 'parent']);
  });

  it('keeps an automation called by two others once', () => {
    const result = orderCalleesFirst([automation('a', call('shared')), automation('b', call('shared')), automation('shared')]);
    expect('ordered' in result && result.ordered.map((item) => item.name)).toEqual(['shared', 'a', 'b']);
  });

  it('ignores a call to an automation that is not in the list', () => {
    const result = orderCalleesFirst([automation('parent', call('already-there'))]);
    expect('ordered' in result && result.ordered.map((item) => item.name)).toEqual(['parent']);
  });

  it('refuses a name that is in the list twice', () => {
    expect(orderCalleesFirst([automation('a'), automation('a')])).toEqual({ error: '"a" is in the list more than once' });
  });

  it('refuses automations that call each other in a loop', () => {
    const result = orderCalleesFirst([automation('a', call('b')), automation('b', call('a'))]);
    expect(result).toEqual({ error: 'These automations call each other in a loop, so none of them can be created first: "a" → "b" → "a"' });
    expect(orderCalleesFirst([automation('self', call('self'))])).toEqual({
      error: 'These automations call each other in a loop, so none of them can be created first: "self" → "self"',
    });
  });
});

describe('topLevelAutomations', () => {
  it('is the automation the list was copied for', () => {
    const list = [automation('child'), automation('parent', call('child'))];
    expect(topLevelAutomations(list).map((item) => item.name)).toEqual(['parent']);
  });
});

describe('buildAutomationListExportJson', () => {
  it('lists each automation in the single-automation shape, without run artifacts', () => {
    const json = buildAutomationListExportJson([
      {
        id: 'wf-1',
        name: 'parent',
        description: 'calls child',
        definition: { tasks: [{ ...call('child'), outputs: { x: 1 } }] },
        tags: { team: 'sre' },
        status: 'ACTIVE',
      },
      { id: 'wf-2', name: 'child', definition: { tasks: [] }, status: 'PAUSED' },
    ]);
    expect(JSON.parse(json)).toEqual([
      { name: 'parent', description: 'calls child', definition: { tasks: [call('child')] }, tags: { team: 'sre' }, status: 'ACTIVE' },
      { name: 'child', definition: { tasks: [] }, tags: {}, status: 'PAUSED' },
    ]);
  });
});

describe('parseAutomationsFromCode', () => {
  it('takes one automation', () => {
    const result = parseAutomationsFromCode({ name: 'one', definition: { tasks: [] } }, 'json');
    expect('requests' in result && result.requests.map((request) => request.name)).toEqual(['one']);
  });

  it('takes a list of automations', () => {
    const result = parseAutomationsFromCode([automation('child'), automation('parent', call('child'))], 'yaml');
    expect('requests' in result && result.requests.map((request) => request.name)).toEqual(['child', 'parent']);
  });

  it('says which automation of a list is wrong', () => {
    expect(parseAutomationsFromCode([automation('ok'), { name: 'bad' }], 'json')).toEqual({
      error: 'Automation 2 in the list must include a "definition" object',
    });
    expect(parseAutomationsFromCode([automation('ok'), { ...automation('tagged'), tags: [1] }], 'yaml')).toEqual({
      error: 'Automation 2 in the list ("tagged"): "tags" must be a mapping or a list of "key:value" strings',
    });
  });

  it('keeps the single-automation messages', () => {
    expect(parseAutomationsFromCode('text', 'json')).toEqual({ error: 'JSON must be an object with "name" and "definition", or a list of them' });
    expect(parseAutomationsFromCode({ definition: {} }, 'json')).toEqual({ error: 'JSON must include a string "name" field' });
    expect(parseAutomationsFromCode({ ...automation('x'), status: 1 }, 'json')).toEqual({ error: '"status" must be a string' });
  });

  it('refuses an empty list', () => {
    expect(parseAutomationsFromCode([], 'json')).toEqual({ error: 'The JSON list holds no automations' });
  });
});
