import { foldMatrixTasks, type MatrixTaskDef } from '../matrixExecution';

const task = (id: string, status: string, extra: Record<string, unknown> = {}) => ({
  id,
  type: 'github.dispatch',
  status,
  start_time: '2026-11-09T16:32:28Z',
  end_time: '2026-11-09T16:32:30Z',
  input: {},
  output: null,
  error: '',
  attempt: 1,
  children: null,
  ...extra,
});

const defs = (entries: MatrixTaskDef[]) => entries;

describe('foldMatrixTasks', () => {
  it('folds <id>-<n> results under the matrix parent with an aggregate status', () => {
    const tasks = [task('prepare', 'COMPLETED'), task('deploy-1', 'COMPLETED'), task('deploy-0', 'COMPLETED'), task('deploy-2', 'COMPLETED')];
    const result = foldMatrixTasks(tasks, defs([{ id: 'prepare' }, { id: 'deploy', matrix: { service: ['api', 'collector', 'app'] } }]));

    expect(result.map((t) => t.id)).toEqual(['prepare', 'deploy']);
    const parent: any = result[1];
    expect(parent.status).toBe('COMPLETED');
    expect(parent.type).toBe('github.dispatch');
    expect(parent.children.map((c: any) => c.id)).toEqual(['deploy-0 (service: api)', 'deploy-1 (service: collector)', 'deploy-2 (service: app)']);
    expect(parent.children[0].type).toBe('iteration');
    expect(parent.children[0].children[0].id).toBe('deploy-0');
  });

  it('marks the parent CANCELED or TIMED_OUT instead of COMPLETED', () => {
    const d = defs([{ id: 'deploy', matrix: { service: ['a', 'b'] } }]);
    const [canceled]: any = foldMatrixTasks([task('deploy-0', 'COMPLETED'), task('deploy-1', 'CANCELED')], d);
    const [timedOut]: any = foldMatrixTasks([task('deploy-0', 'COMPLETED'), task('deploy-1', 'TIMED_OUT')], d);

    expect(canceled.status).toBe('CANCELED');
    expect(timedOut.status).toBe('TIMED_OUT');
  });

  it('orders start and end times by time when fractional precision differs', () => {
    const tasks = [
      task('deploy-0', 'COMPLETED', { start_time: '2026-11-09T16:32:28.9Z', end_time: '2026-11-09T16:32:30.9Z' }),
      task('deploy-1', 'COMPLETED', { start_time: '2026-11-09T16:32:28.10Z', end_time: '2026-11-09T16:32:30.10Z' }),
    ];
    const [parent]: any = foldMatrixTasks(tasks, defs([{ id: 'deploy', matrix: { service: ['a', 'b'] } }]));

    expect(parent.start_time).toBe('2026-11-09T16:32:28.10Z');
    expect(parent.end_time).toBe('2026-11-09T16:32:30.9Z');
  });

  it('marks the parent FAILED when any child failed', () => {
    const tasks = [task('deploy-0', 'COMPLETED'), task('deploy-1', 'FAILED', { error: 'boom' })];
    const [parent]: any = foldMatrixTasks(tasks, defs([{ id: 'deploy', matrix: { service: ['a', 'b'] } }]));

    expect(parent.status).toBe('FAILED');
    expect(parent.children[1].status).toBe('FAILED');
  });

  it('marks the parent STARTED while a child is still running', () => {
    const tasks = [task('deploy-0', 'COMPLETED'), task('deploy-1', 'STARTED')];
    const [parent]: any = foldMatrixTasks(tasks, defs([{ id: 'deploy', matrix: { service: ['a', 'b'] } }]));

    expect(parent.status).toBe('STARTED');
  });

  it('omits the matrix value when it cannot be mapped to an index (templated or multi-key)', () => {
    const tasks = [task('deploy-0', 'COMPLETED')];
    const [templated]: any = foldMatrixTasks(tasks, defs([{ id: 'deploy', matrix: { service: '{{ Inputs.services }}' } }]));
    const [multi]: any = foldMatrixTasks(tasks, defs([{ id: 'deploy', matrix: { a: [1], b: [2] } }]));

    expect(templated.children[0].id).toBe('deploy-0');
    expect(multi.children[0].id).toBe('deploy-0');
  });

  it('does not fold tasks whose parent has no matrix, or that are defined tasks themselves', () => {
    const tasks = [task('build-1', 'COMPLETED'), task('deploy-0', 'COMPLETED'), task('deploy-1', 'COMPLETED')];
    const result = foldMatrixTasks(
      tasks,
      defs([{ id: 'build' }, { id: 'build-1' }, { id: 'deploy-0' }, { id: 'deploy', matrix: { s: ['x', 'y'] } }])
    );

    expect(result.map((t) => t.id)).toEqual(['build-1', 'deploy-0', 'deploy']);
  });

  it('returns the same array when there are no matrix tasks', () => {
    const tasks = [task('a-0', 'COMPLETED')];
    expect(foldMatrixTasks(tasks, defs([{ id: 'a' }]))).toBe(tasks);
  });
});
