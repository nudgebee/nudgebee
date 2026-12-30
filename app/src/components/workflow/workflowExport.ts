/**
 * Share / export helpers for the Automation listing's row menu.
 *
 * Kept pure (no React, no network) so the sanitisation rules are unit-testable
 * and shared between "Copy JSON" and "Duplicate" — both send a workflow
 * definition somewhere it can be re-imported, so both must strip the same
 * system-managed fields.
 */
import type { WorkflowRequest } from '@api1/workflow/types';
import { workflowTagsToMap } from './utils/workflowApiUtils';

/**
 * Deep-clone a workflow definition and strip fields that must not travel with
 * an exported / duplicated copy:
 *  - task `outputs` — run artifacts, rejected by WorkflowDefinitionTaskRequest
 *  - webhook `params.secret` and `internal` — system-managed credential and the
 *    integration binding to the source workflow's ID. The backend re-derives
 *    both on create (see enforceWebhookSecrets / normalizeWebhookTriggers).
 */
export const sanitizeWorkflowDefinitionForExport = (definition: any): any => {
  if (!definition) return definition;
  const cloned = JSON.parse(JSON.stringify(definition));

  const cleanTasks = (tasks: any[]) => {
    if (!Array.isArray(tasks)) return;
    for (const task of tasks) {
      delete task.outputs;
      // Recursively clean nested tasks (e.g. core.foreach)
      if (Array.isArray(task.params?.tasks)) {
        cleanTasks(task.params.tasks);
      }
    }
  };
  if (cloned.tasks) {
    cleanTasks(cloned.tasks);
  }

  if (Array.isArray(cloned.triggers)) {
    for (const trigger of cloned.triggers) {
      if (trigger?.type === 'webhook') {
        if (trigger.params) {
          delete trigger.params.secret;
        }
        delete trigger.internal;
      }
    }
  }

  return cloned;
};

/**
 * Serialise a workflow into the same shape the builder's #json tab renders
 * (see hooks/useJsonEditorSync.ts) — same four keys, same order, 2-space
 * indent — so the copied text can be pasted into that editor and applied.
 * `description` is added only when the automation has one: the #json tab and
 * Create from Code both read it, and without it a copy loses the description.
 */
const workflowExportObject = (fullWorkflow: any) => ({
  name: fullWorkflow?.name,
  ...(fullWorkflow?.description ? { description: fullWorkflow.description } : {}),
  definition: sanitizeWorkflowDefinitionForExport(fullWorkflow?.definition),
  tags: fullWorkflow?.tags ? JSON.parse(JSON.stringify(fullWorkflow.tags)) : {},
  status: fullWorkflow?.status,
});

export const buildWorkflowExportJson = (fullWorkflow: any): string => JSON.stringify(workflowExportObject(fullWorkflow), null, 2);

/**
 * Several automations as one JSON list, each in buildWorkflowExportJson's
 * shape: an automation followed by the ones it calls, which Create from Code
 * creates together. The builder's #json tab edits one automation and does not
 * take a list.
 */
export const buildAutomationListExportJson = (fullWorkflows: any[]): string => JSON.stringify(fullWorkflows.map(workflowExportObject), null, 2);

/**
 * Names of the automations a definition calls in its own scope: every
 * `core.call-workflow` step at any depth (runbook-server looks callers up the
 * same way, with `$.**`). Left out: a templated name, known only at run time,
 * and a step whose `account_id` names another account, since that callee lives
 * outside this scope. `ownAccountId` is the caller's account, '' for an
 * organisation-wide or environment automation.
 */
export const calledAutomationNames = (definition: unknown, ownAccountId = ''): string[] => {
  const names = new Set<string>();
  const own = ownAccountId.trim().toLowerCase();
  const visit = (node: unknown) => {
    if (Array.isArray(node)) {
      node.forEach(visit);
      return;
    }
    if (!node || typeof node !== 'object') return;
    const { type, params } = node as { type?: unknown; params?: any };
    if (type === 'core.call-workflow' && params && typeof params === 'object') {
      const name = params.workflow_name;
      const account = typeof params.account_id === 'string' ? params.account_id.trim().toLowerCase() : '';
      const sameScope = account === '' || (own !== '' && account === own);
      if (typeof name === 'string' && name !== '' && !name.includes('{{') && sameScope) names.add(name);
    }
    Object.values(node).forEach(visit);
  };
  visit(definition);
  return [...names];
};

type NamedDefinition = { name: string; definition: unknown };

/**
 * Orders automations pasted together so each comes after the ones it calls:
 * runbook-server refuses to save a call to an automation that does not exist
 * yet. Returns the reason instead when two share a name, or when they call
 * each other in a loop, which no order can create.
 */
export const orderCalleesFirst = <T extends NamedDefinition>(items: T[], ownAccountId = ''): { ordered: T[] } | { error: string } => {
  const byName = new Map<string, T>();
  for (const item of items) {
    if (byName.has(item.name)) return { error: `"${item.name}" is in the list more than once` };
    byName.set(item.name, item);
  }
  const ordered: T[] = [];
  const state = new Map<string, 'visiting' | 'done'>();
  const visit = (item: T, path: string[]): string | null => {
    if (state.get(item.name) === 'done') return null;
    if (state.get(item.name) === 'visiting') {
      const loop = [...path.slice(path.indexOf(item.name)), item.name].map((name) => `"${name}"`).join(' → ');
      return `These automations call each other in a loop, so none of them can be created first: ${loop}`;
    }
    state.set(item.name, 'visiting');
    for (const callee of calledAutomationNames(item.definition, ownAccountId)) {
      const next = byName.get(callee);
      const error = next ? visit(next, [...path, item.name]) : null;
      if (error) return error;
    }
    state.set(item.name, 'done');
    ordered.push(item);
    return null;
  };
  for (const item of items) {
    const error = visit(item, []);
    if (error) return { error };
  }
  return { ordered };
};

/** The automations of a list that no other automation in it calls: the ones it was copied for. */
export const topLevelAutomations = <T extends NamedDefinition>(items: T[], ownAccountId = ''): T[] => {
  const called = new Set(items.flatMap((item) => calledAutomationNames(item.definition, ownAccountId).filter((name) => name !== item.name)));
  return items.filter((item) => !called.has(item.name));
};

/**
 * The other direction: the workflow part of a create request, from a definition
 * pasted into Create from Code. Reads every key buildWorkflowExportJson emits,
 * so a copied automation pastes back whole. `tags` may be the exported map or a
 * list of "key:value" strings, the form the builder's settings use. The caller
 * has already checked `name` and `definition`.
 */
export const buildWorkflowRequestFromCode = (parsed: any): WorkflowRequest => {
  let tags: Record<string, any> = {};
  if (Array.isArray(parsed.tags)) {
    tags = workflowTagsToMap(parsed.tags.filter((tag: unknown) => typeof tag === 'string' && tag.trim() !== ''));
  } else if (parsed.tags && typeof parsed.tags === 'object') {
    tags = parsed.tags;
  }
  return {
    name: parsed.name,
    definition: parsed.definition,
    tags,
    status: typeof parsed.status === 'string' ? parsed.status : undefined,
    description: typeof parsed.description === 'string' ? parsed.description : undefined,
  };
};

/**
 * What was wrong with one automation pasted into Create from Code, or null.
 * Optional fields are refused rather than dropped: one that is silently ignored
 * is only noticed after the automation exists without it. `subject` names it in
 * the message: the format ("JSON") alone, or its place in a list.
 */
const automationFromCodeError = (parsed: any, format: 'json' | 'yaml', subject: string, inList: boolean): string | null => {
  const object = format === 'json' ? 'an object' : 'a mapping';
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
    return `${subject} must be ${object} with "name" and "definition"${inList ? '' : ', or a list of them'}`;
  }
  if (!parsed.name || typeof parsed.name !== 'string') return `${subject} must include a string "name" field`;
  if (!parsed.definition || typeof parsed.definition !== 'object' || Array.isArray(parsed.definition)) {
    return `${subject} must include a "definition" ${format === 'json' ? 'object' : 'mapping'}`;
  }
  const named = inList ? `${subject} ("${parsed.name}"): ` : '';
  if (parsed.description != null && typeof parsed.description !== 'string') return `${named}"description" must be a string`;
  if (
    parsed.tags != null &&
    (typeof parsed.tags !== 'object' || (Array.isArray(parsed.tags) && parsed.tags.some((tag: unknown) => typeof tag !== 'string')))
  ) {
    return `${named}"tags" must be ${object} or a list of "key:value" strings`;
  }
  if (parsed.status != null && typeof parsed.status !== 'string') return `${named}"status" must be a string`;
  return null;
};

/**
 * The automations pasted into Create from Code: one object, or a list of them
 * (what Copy JSON gives for an automation that calls others). Returns the first
 * problem instead, so nothing is created from a paste that is partly wrong.
 */
export const parseAutomationsFromCode = (parsed: unknown, format: 'json' | 'yaml'): { requests: WorkflowRequest[] } | { error: string } => {
  const label = format.toUpperCase();
  if (!Array.isArray(parsed)) {
    const error = automationFromCodeError(parsed, format, label, false);
    return error ? { error } : { requests: [buildWorkflowRequestFromCode(parsed)] };
  }
  if (parsed.length === 0) return { error: `The ${label} list holds no automations` };
  for (let i = 0; i < parsed.length; i++) {
    const error = automationFromCodeError(parsed[i], format, `Automation ${i + 1} in the list`, true);
    if (error) return { error };
  }
  return { requests: parsed.map(buildWorkflowRequestFromCode) };
};

/**
 * Absolute URL of a single automation. `accountId` is load-bearing: the builder
 * needs it to fetch, and the listing seeds its account filter from it.
 */
export const buildWorkflowShareUrl = (origin: string, workflowId: string, accountId: string): string =>
  `${origin}/automation/${workflowId}?accountId=${accountId}`;
