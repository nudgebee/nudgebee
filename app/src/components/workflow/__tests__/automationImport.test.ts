import apiWorkflow from '@api1/workflow';
import { collectCalledAutomations, findAutomationByName, importAutomations } from '../automationImport';

jest.mock('@api1/workflow', () => ({
  __esModule: true,
  default: { listWorkflows: jest.fn(), getWorkflowById: jest.fn(), createWorkflow: jest.fn() },
}));

const api = apiWorkflow as jest.Mocked<typeof apiWorkflow>;
const call = (name: string) => ({ id: `call-${name}`, type: 'core.call-workflow', params: { workflow_name: name } });

// What runbook-server holds: rows carry account_id as the listing returns them.
type Row = { id: string; name: string; account_id?: string; definition?: any };
let stored: Row[];

const listing = (rows: Row[], next = '') => ({ data: { workflow_list: { workflows: rows, next_page_token: next } }, errors: undefined });

beforeEach(() => {
  jest.resetAllMocks();
  stored = [];
  // The name filter is a case-insensitive substring, as in runbook-server.
  api.listWorkflows.mockImplementation(async (accountIds?: string[], ...rest: any[]) => {
    const name: string = rest[5];
    const rows = stored.filter((row) => row.name.toLowerCase().includes(name.toLowerCase()) && accountIds?.includes(row.account_id as string));
    return listing(rows) as any;
  });
  api.getWorkflowById.mockImplementation(
    async (_target: any, id: string) => ({ data: { workflow_get: stored.find((row) => row.id === id) }, errors: undefined } as any)
  );
  let next = 0;
  api.createWorkflow.mockImplementation(async (request: any) => {
    const id = `new-${++next}`;
    stored.push({ id, name: request.workflow.name, account_id: request.account_id, definition: request.workflow.definition });
    return { data: { workflow_create: { id } }, errors: undefined } as any;
  });
});

describe('findAutomationByName', () => {
  it('matches the exact name, not a longer one or another case', async () => {
    stored = [
      { id: '1', name: 'restart pod (old)', account_id: 'acc-1' },
      { id: '2', name: 'Restart pod', account_id: 'acc-1' },
      { id: '3', name: 'restart pod', account_id: 'acc-1' },
    ];
    expect((await findAutomationByName('acc-1', 'restart pod'))?.id).toBe('3');
  });

  it('does not match a same-named automation of another account that the listing returns', async () => {
    api.listWorkflows.mockResolvedValueOnce(listing([{ id: 'other', name: 'cleanup', account_id: 'acc-9' }]) as any);
    expect(await findAutomationByName('acc-1', 'cleanup')).toBeNull();
  });

  it('reads further pages until it finds the name', async () => {
    api.listWorkflows
      .mockResolvedValueOnce(listing([{ id: 'a', name: 'cleanup old', account_id: 'acc-1' }], '100') as any)
      .mockResolvedValueOnce(listing([{ id: 'b', name: 'cleanup', account_id: 'acc-1' }]) as any);
    expect((await findAutomationByName('acc-1', 'cleanup'))?.id).toBe('b');
    expect(api.listWorkflows.mock.calls[1][5]).toBe('100');
  });

  it('throws when the listing fails, rather than reading it as not found', async () => {
    api.listWorkflows.mockResolvedValueOnce({ data: null, errors: [{ message: 'forbidden' }] } as any);
    await expect(findAutomationByName('acc-1', 'x')).rejects.toThrow('forbidden');
  });
});

describe('collectCalledAutomations', () => {
  it('reads every automation called, however deep, once each, and names a missing one', async () => {
    stored = [
      { id: 'c', name: 'child', account_id: 'acc-1', definition: { tasks: [call('grandchild'), call('gone')] } },
      { id: 'g', name: 'grandchild', account_id: 'acc-1', definition: { tasks: [call('child')] } },
    ];
    const root = { name: 'parent', definition: { tasks: [call('child'), call('grandchild')] } };
    const { called, missing } = await collectCalledAutomations('acc-1', root);
    expect(called.map((wf) => wf.name)).toEqual(['child', 'grandchild']);
    expect(missing).toEqual(['gone']);
  });
});

describe('importAutomations', () => {
  const parent = { name: 'parent', definition: { tasks: [call('child')] } } as any;
  const child = { name: 'child', definition: { tasks: [] } } as any;

  it('creates the called automation before the one that calls it', async () => {
    const result = await importAutomations('acc-1', [parent, child]);
    expect(result).toEqual({
      created: [
        { name: 'child', id: 'new-1' },
        { name: 'parent', id: 'new-2' },
      ],
      skipped: [],
      notTried: [],
    });
    expect(api.createWorkflow.mock.calls.map(([request]) => request.workflow.name)).toEqual(['child', 'parent']);
    expect(api.createWorkflow.mock.calls[0][0]).toMatchObject({ account_id: 'acc-1' });
  });

  it('skips an automation whose name already exists, without error and without a copy', async () => {
    stored = [{ id: 'existing-child', name: 'child', account_id: 'acc-1' }];
    const result = await importAutomations('acc-1', [parent, child]);
    expect(result).toEqual({ created: [{ name: 'parent', id: 'new-1' }], skipped: [{ name: 'child', id: 'existing-child' }], notTried: [] });
    expect(api.createWorkflow).toHaveBeenCalledTimes(1);
  });

  it('creates nothing when every automation already exists', async () => {
    stored = [
      { id: 'p', name: 'parent', account_id: 'acc-1' },
      { id: 'c', name: 'child', account_id: 'acc-1' },
    ];
    const result = await importAutomations('acc-1', [parent, child]);
    expect(result).toEqual({
      created: [],
      skipped: [
        { name: 'child', id: 'c' },
        { name: 'parent', id: 'p' },
      ],
      notTried: [],
    });
    expect(api.createWorkflow).not.toHaveBeenCalled();
  });

  it('does not count a same-named automation of another account as existing', async () => {
    stored = [{ id: 'other', name: 'child', account_id: 'acc-2' }];
    const result = await importAutomations('acc-1', [child]);
    expect('created' in result && result.created).toEqual([{ name: 'child', id: 'new-1' }]);
  });

  it('stops at the first failure and says what was not tried', async () => {
    const grandparent = { name: 'grandparent', definition: { tasks: [call('parent')] } } as any;
    api.createWorkflow.mockResolvedValueOnce({ data: null, errors: [{ message: "task 'x' has an unknown type 'y'" }] } as any);
    const result = await importAutomations('acc-1', [grandparent, parent, child]);
    expect(result).toEqual({
      created: [],
      skipped: [],
      failed: { name: 'child', message: "task 'x' has an unknown type 'y'" },
      notTried: ['parent', 'grandparent'],
    });
    expect(api.createWorkflow).toHaveBeenCalledTimes(1);
  });

  it('still tries the create when the listing fails, leaving duplicates to the server', async () => {
    api.listWorkflows.mockResolvedValue({ data: null, errors: [{ message: 'not allowed to list' }] } as any);
    const result = await importAutomations('acc-1', [child]);
    expect(result).toEqual({ created: [{ name: 'child', id: 'new-1' }], skipped: [], notTried: [] });
  });

  it('creates nothing when the list cannot be ordered', async () => {
    const result = await importAutomations('acc-1', [
      { name: 'a', definition: { tasks: [call('b')] } } as any,
      { name: 'b', definition: { tasks: [call('a')] } } as any,
    ]);
    expect(result).toEqual({ error: 'These automations call each other in a loop, so none of them can be created first: "a" → "b" → "a"' });
    expect(api.listWorkflows).not.toHaveBeenCalled();
    expect(api.createWorkflow).not.toHaveBeenCalled();
  });
});
