// The executor expands a `matrix` task into children `<id>-<index>` (runbook-server
// internal/workflow/executor.go), so the trace has no entry under the task's own id.
// Fold those children back under a synthetic parent shaped like a foreach result
// (`iteration` containers), so the graph node and detail panel can show them.

import type { WorkflowExecutionTaskResponse } from '@api1/workflow/types';

export interface MatrixTaskDef {
  id: string;
  matrix?: unknown;
}

const RUNNING = new Set(['STARTED', 'SCHEDULED', 'RUNNING']);

const aggregateStatus = (statuses: string[]): string => {
  // A failed, timed-out or cancelled child outranks completed siblings.
  for (const bad of ['FAILED', 'TIMED_OUT', 'CANCELED', 'CANCELLED']) if (statuses.includes(bad)) return bad;
  if (statuses.some((s) => RUNNING.has(s))) return 'STARTED';
  if (statuses.every((s) => s === 'SKIPPED')) return 'SKIPPED';
  return 'COMPLETED';
};

// The value for index n is only knowable from the definition when the matrix has a
// single key with a literal list; multi-key order follows Go map iteration (random).
const matrixValueLabel = (matrix: unknown, index: number): string | null => {
  if (!matrix || typeof matrix !== 'object') return null;
  const keys = Object.keys(matrix as Record<string, unknown>);
  if (keys.length !== 1) return null;
  const list = (matrix as Record<string, unknown>)[keys[0]];
  if (!Array.isArray(list) || index >= list.length) return null;
  const value = list[index];
  return `${keys[0]}: ${typeof value === 'string' ? value : JSON.stringify(value)}`;
};

// Go's RFC3339Nano trims trailing zeros, so string order is not time order.
const byTime = (a: string, b: string) => Date.parse(a) - Date.parse(b);

const hasMatrix = (matrix: unknown): boolean => !!matrix && typeof matrix === 'object' && Object.keys(matrix as object).length > 0;

export const foldMatrixTasks = (tasks: WorkflowExecutionTaskResponse[], defs: MatrixTaskDef[]): WorkflowExecutionTaskResponse[] => {
  const matrixDefs = new Map(defs.filter((d) => hasMatrix(d.matrix)).map((d) => [d.id, d.matrix]));
  if (matrixDefs.size === 0) return tasks;
  const definedIds = new Set(defs.map((d) => d.id));

  const groups = new Map<string, { index: number; task: WorkflowExecutionTaskResponse }[]>();
  const rest: WorkflowExecutionTaskResponse[] = [];
  for (const task of tasks) {
    const m = /^(.+)-(\d+)$/.exec(task.id ?? '');
    // A task the definition declares under this exact id ran in its own right.
    if (m && matrixDefs.has(m[1]) && !definedIds.has(task.id)) {
      const group = groups.get(m[1]) ?? [];
      group.push({ index: Number(m[2]), task });
      groups.set(m[1], group);
    } else {
      rest.push(task);
    }
  }
  if (groups.size === 0) return tasks;

  const parents = Array.from(groups.entries()).map(([parentId, group]) => {
    group.sort((a, b) => a.index - b.index);
    const children = group.map(({ index, task }) => {
      const label = matrixValueLabel(matrixDefs.get(parentId), index);
      return {
        ...task,
        id: label ? `${task.id} (${label})` : task.id,
        type: 'iteration',
        children: [task],
      };
    });
    const starts = group
      .map((g) => g.task.start_time)
      .filter(Boolean)
      .sort(byTime);
    const ends = group
      .map((g) => g.task.end_time)
      .filter(Boolean)
      .sort(byTime);
    const statuses = group.map((g) => String(g.task.status ?? '').toUpperCase());
    return {
      id: parentId,
      type: group[0].task.type,
      status: aggregateStatus(statuses),
      start_time: starts[0],
      end_time: ends.length === group.length ? ends[ends.length - 1] : '',
      output: null,
      error: '',
      attempt: 1,
      children,
      isMatrix: true,
    } as WorkflowExecutionTaskResponse;
  });

  return [...rest, ...parents];
};
