import type { Node } from 'reactflow';
import { validateCron } from 'src/utils/cron';

interface WorkflowData {
  id: string | null;
  name: string;
  definition: any;
  tags: Record<string, any>;
}

/**
 * Validates a workflow before saving or execution
 * Returns array of validation error messages
 */
export const validateWorkflowForSave = (
  workflowDataObject: WorkflowData | null,
  nodes: Node[],
  extractTasksFromWorkflowNodes: (nodes: Node[]) => any[]
): string[] => {
  const errors: string[] = [];

  if (!workflowDataObject?.name?.trim()) {
    errors.push('Automation name is required');
  }

  const tasks = extractTasksFromWorkflowNodes(nodes);
  if (tasks.length === 0) {
    errors.push('At least one task is required');
  }

  // Check for invalid task configurations
  const invalidNodes = nodes.filter(
    (node) => (node.type === 'action' || node.type === 'switch') && node.data?.taskConfig && !node.data.taskConfig.valid
  );
  for (const node of invalidNodes) {
    const label = node.data?.label || node.data?.taskConfig?.id || node.id;
    const taskErrors = node.data?.taskConfig?.errors;
    if (taskErrors && Object.keys(taskErrors).length > 0) {
      const fieldMsgs = Object.entries(taskErrors)
        .map(([field, msg]) => (msg ? `${field}: ${msg}` : field))
        .join(', ');
      errors.push(`Task "${label}" has validation errors: ${fieldMsgs}`);
    } else {
      errors.push(`Task "${label}" has validation errors`);
    }
  }

  // Schedule triggers are checked against the cron parser rather than the
  // node's `valid` flag, which is only set once the user edits the trigger —
  // a workflow loaded with an already-broken cron would otherwise sail through.
  const badSchedules = nodes.filter(
    (node) => node.type === 'trigger' && node.data?.trigger?.type === 'schedule' && !validateCron(node.data.trigger.params?.cron ?? '').valid
  );
  if (badSchedules.length > 0) {
    errors.push(`${badSchedules.length} schedule trigger(s) have an invalid cron expression`);
  }

  // The server never registers an unfiltered optimization trigger, so it would never run.
  const unfilteredOptimizations = nodes.filter(
    (node) => node.type === 'trigger' && node.data?.trigger?.type === 'optimization' && !optimizationParamsHaveFilter(node.data.trigger.params)
  );
  if (unfilteredOptimizations.length > 0) {
    errors.push(OPTIMIZATION_NEEDS_FILTER_MSG);
  }

  return errors;
};

export const OPTIMIZATION_NEEDS_FILTER_MSG = 'Optimization trigger needs at least one filter: Cluster, Category or Rule Name';

/** True when optimization trigger params narrow which recommendations fire it (mirrors the server check). */
export const optimizationParamsHaveFilter = (params: Record<string, unknown> | null | undefined): boolean => {
  const hasItem = (v: unknown) => Array.isArray(v) && v.some((item) => typeof item === 'string' && item !== '');
  if (['categories', 'rule_names', 'clusters'].some((key) => hasItem(params?.[key]))) return true;
  const filter = params?.filter;
  return typeof filter === 'string' && filter.trim().replace(/^\{\{/, '').replace(/\}\}$/, '').trim() !== '';
};

export interface TaskOutputReference {
  nodeId: string;
  taskId: string;
  label: string;
}

/**
 * Scans every action/switch node in the workflow for `Tasks['<targetTaskId>']`
 * template references in its params, if-condition, set_vars, and set_state.
 * Returns the list of nodes whose output (or behavior) depends on the target
 * task running. Self-references are excluded.
 */
export const findTaskOutputReferences = (targetTaskId: string, nodes: Node[]): TaskOutputReference[] => {
  if (!targetTaskId) return [];
  const escaped = targetTaskId.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const re = new RegExp(`Tasks\\[['"]${escaped}['"]\\]`);
  const refs: TaskOutputReference[] = [];

  for (const node of nodes) {
    if (node.type !== 'action' && node.type !== 'switch') continue;
    const tc = node.data?.taskConfig;
    if (!tc) continue;

    const ownId: string = tc.id || node.id;
    if (ownId === targetTaskId) continue;

    const sources: string[] = [];
    if (tc.config != null) sources.push(JSON.stringify(tc.config));
    if (typeof tc.if === 'string' && tc.if) sources.push(tc.if);
    if (tc.set_vars != null) sources.push(typeof tc.set_vars === 'string' ? tc.set_vars : JSON.stringify(tc.set_vars));
    if (tc.set_state != null) sources.push(typeof tc.set_state === 'string' ? tc.set_state : JSON.stringify(tc.set_state));

    if (sources.some((s) => re.test(s))) {
      refs.push({
        nodeId: node.id,
        taskId: ownId,
        label: node.data?.label || ownId,
      });
    }
  }

  return refs;
};

/**
 * Checks if connecting two nodes would create a cycle in the workflow graph
 * Uses DFS to detect cycles in the directed graph
 */
export const wouldCreateCycle = (sourceId: string, targetId: string, edges: any[]): boolean => {
  // Create adjacency list including the potential new edge
  const adjacencyList: { [key: string]: string[] } = {};

  // Add all existing edges to adjacency list
  edges.forEach((edge) => {
    if (!adjacencyList[edge.source]) {
      adjacencyList[edge.source] = [];
    }
    adjacencyList[edge.source].push(edge.target);
  });

  // Add the potential new edge
  if (!adjacencyList[sourceId]) {
    adjacencyList[sourceId] = [];
  }
  adjacencyList[sourceId].push(targetId);

  // DFS to detect cycles starting from target node
  const visited = new Set<string>();
  const recursionStack = new Set<string>();

  const dfs = (nodeId: string): boolean => {
    if (recursionStack.has(nodeId)) {
      return true; // Cycle detected
    }
    if (visited.has(nodeId)) {
      return false; // Already processed this path
    }

    visited.add(nodeId);
    recursionStack.add(nodeId);

    const neighbors = adjacencyList[nodeId] || [];
    for (const neighbor of neighbors) {
      if (dfs(neighbor)) {
        return true;
      }
    }

    recursionStack.delete(nodeId);
    return false;
  };

  return dfs(targetId);
};
