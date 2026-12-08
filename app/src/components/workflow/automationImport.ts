/**
 * Copying an automation together with the automations it calls, and creating
 * such a list in one go (Copy JSON and Create from Code on the Automations
 * page). The pure rules (which steps call what, the order to create in) live
 * in workflowExport.ts; this module does the reads and creates.
 */
import apiWorkflow from '@api1/workflow';
import type { WorkflowRequest } from '@api1/workflow/types';
import { parseHttpResponseBodyMessage } from 'src/utils/common';
import { calledAutomationNames, orderCalleesFirst } from './workflowExport';

const PAGE_SIZE = 100;
const MAX_PAGES = 20;

const responseError = (response: any, fallback: string): string =>
  response instanceof Error ? response.message || fallback : parseHttpResponseBodyMessage(response);

/**
 * The automation named exactly `name` in account `accountId`, or null. Names
 * are unique per account (runbook-server refuses a second one on create), but
 * the listing's name filter is a case-insensitive substring, so rows are
 * matched on the exact name and account here. Throws when the listing fails.
 */
export const findAutomationByName = async (accountId: string, name: string): Promise<any | null> => {
  let pageToken: string | undefined;
  for (let page = 0; page < MAX_PAGES; page++) {
    const response: any = await apiWorkflow.listWorkflows([accountId], undefined, undefined, undefined, PAGE_SIZE, pageToken, name);
    const listing = response?.data?.workflow_list;
    const error = responseError(response, 'Could not list automations');
    if (error || !listing) throw new Error(error || 'Could not list automations');
    const rows: any[] = listing.workflows ?? [];
    const match = rows.find((row) => row?.name === name && row?.account_id === accountId);
    if (match) return match;
    pageToken = listing.next_page_token || undefined;
    if (!pageToken) return null;
  }
  return null;
};

/**
 * The automations `root` calls, and the ones those call, in its own account, each
 * read whole (the listing carries no steps). `missing` names a callee that no
 * longer exists there. Throws when a read fails.
 */
export const collectCalledAutomations = async (accountId: string, root: any): Promise<{ called: any[]; missing: string[] }> => {
  const seen = new Set<string>([root?.name]);
  const queue = calledAutomationNames(root?.definition, accountId);
  const called: any[] = [];
  const missing: string[] = [];
  while (queue.length > 0) {
    const name = queue.shift() as string;
    if (seen.has(name)) continue;
    seen.add(name);
    const row = await findAutomationByName(accountId, name);
    if (!row) {
      missing.push(name);
      continue;
    }
    const response: any = await apiWorkflow.getWorkflowById(accountId, row.id);
    const full = response?.data?.workflow_get;
    const error = responseError(response, `Could not read "${name}"`);
    if (error || !full?.definition) throw new Error(error || `Could not read "${name}"`);
    called.push(full);
    queue.push(...calledAutomationNames(full.definition, accountId));
  }
  return { called, missing };
};

export type AutomationImportResult = {
  created: { name: string; id: string }[];
  // Already in the account under that name: left as they are, not duplicated.
  skipped: { name: string; id: string }[];
  failed?: { name: string; message: string };
  // After a failure: not tried, since they may call the one that failed.
  notTried: string[];
};

/**
 * Creates pasted automations in account `accountId`, each after the ones they call.
 * One whose name already exists there is skipped, so pasting the same list
 * again creates only what is still missing. Stops at the first failure, as the
 * automations after it may call it. Returns `{ error }` without creating
 * anything when no order works (a name twice, or a call loop).
 */
export const importAutomations = async (accountId: string, requests: WorkflowRequest[]): Promise<AutomationImportResult | { error: string }> => {
  const order = orderCalleesFirst(requests, accountId);
  if ('error' in order) return order;
  const result: AutomationImportResult = { created: [], skipped: [], notTried: [] };
  for (let i = 0; i < order.ordered.length; i++) {
    const workflow = order.ordered[i];
    const fail = (message: string) => {
      result.failed = { name: workflow.name, message };
      result.notTried = order.ordered.slice(i + 1).map((item) => item.name);
    };
    try {
      // A listing that fails (no read right on the account, a blip) does not stop the
      // create: runbook-server still refuses a name that exists, so nothing is duplicated.
      const existing = await findAutomationByName(accountId, workflow.name).catch(() => null);
      if (existing) {
        result.skipped.push({ name: workflow.name, id: existing.id });
        continue;
      }
      const response: any = await apiWorkflow.createWorkflow({ account_id: accountId, workflow });
      const error = responseError(response, 'Failed to create automation');
      const id = response?.data?.workflow_create?.id;
      if (error || !id) {
        fail(error || 'Automation was created but no id was returned');
        break;
      }
      result.created.push({ name: workflow.name, id });
    } catch (err: any) {
      fail(err?.message || 'Failed to create automation');
      break;
    }
  }
  return result;
};
