import React from 'react';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import apiWorkflow from '@api1/workflow';
import { snackbar } from '@shared/snackbarService';
import CreateWorkflowFromCodeModal from '../CreateWorkflowFromCodeModal';

/*
 * A parent pasted with the automation it calls: the child must be created
 * first (runbook-server refuses a call to an automation that does not exist),
 * one that already exists is skipped rather than refused, and the parent is
 * what opens afterwards.
 */

const push = jest.fn();
jest.mock('next/router', () => ({ useRouter: () => ({ push }) }));
jest.mock('@shared/snackbarService', () => ({ snackbar: { error: jest.fn(), success: jest.fn(), warning: jest.fn() } }));
jest.mock('@ui/CodeEditor', () => ({
  __esModule: true,
  CodeEditor: ({ value, onChange }: { value: string; onChange: (next: string) => void }) => (
    <textarea data-testid='code-editor' value={value} onChange={(e) => onChange(e.target.value)} />
  ),
}));
jest.mock('@api1/workflow', () => ({
  __esModule: true,
  default: { listWorkflows: jest.fn(), getWorkflowById: jest.fn(), createWorkflow: jest.fn() },
}));

const api = apiWorkflow as jest.Mocked<typeof apiWorkflow>;
const existing: { id: string; name: string; account_id: string }[] = [];

const child = { name: 'child', definition: { version: 'v1', tasks: [], triggers: [{ type: 'manual', params: {} }] } };
const parent = {
  name: 'parent',
  definition: { version: 'v1', tasks: [{ id: 'run-child', type: 'core.call-workflow', params: { workflow_name: 'child' } }] },
};

const paste = async (value: unknown, onCreated = jest.fn(), onClose = jest.fn()) => {
  render(<CreateWorkflowFromCodeModal open accountId='acc-1' onClose={onClose} onCreated={onCreated} />);
  fireEvent.change(screen.getByTestId('code-editor'), { target: { value: JSON.stringify(value) } });
  fireEvent.click(screen.getByRole('button', { name: 'Create Automation' }));
  return { onCreated, onClose };
};

beforeEach(() => {
  jest.clearAllMocks();
  existing.length = 0;
  api.listWorkflows.mockImplementation(
    async (_accounts?: string[], ...rest: any[]) =>
      ({ data: { workflow_list: { workflows: existing.filter((row) => row.name.includes(rest[5])), next_page_token: '' } } } as any)
  );
  api.createWorkflow.mockImplementation(async (request: any) => ({ data: { workflow_create: { id: `id-${request.workflow.name}` } } } as any));
});

it('creates the called automation first, then opens the parent', async () => {
  const { onCreated, onClose } = await paste([parent, child]);
  await waitFor(() => expect(push).toHaveBeenCalledWith('/automation/id-parent?accountId=acc-1'));
  expect(api.createWorkflow.mock.calls.map(([request]) => request.workflow.name)).toEqual(['child', 'parent']);
  expect(snackbar.success).toHaveBeenCalledWith('Created 2 automations: "child", "parent".');
  expect(onCreated).toHaveBeenCalled();
  expect(onClose).toHaveBeenCalled();
});

it('skips a called automation that already exists instead of failing', async () => {
  existing.push({ id: 'old-child', name: 'child', account_id: 'acc-1' });
  await paste([parent, child]);
  await waitFor(() => expect(push).toHaveBeenCalledWith('/automation/id-parent?accountId=acc-1'));
  expect(api.createWorkflow.mock.calls.map(([request]) => request.workflow.name)).toEqual(['parent']);
  expect(snackbar.success).toHaveBeenCalledWith('Created 1 automation: "parent". Skipped 1 that already exists: "child".');
});

it('keeps the modal open and creates nothing when the one pasted automation exists', async () => {
  existing.push({ id: 'old-child', name: 'child', account_id: 'acc-1' });
  const { onClose, onCreated } = await paste(child);
  await waitFor(() => expect(snackbar.warning).toHaveBeenCalledWith('An automation named "child" already exists here, so nothing was created.'));
  expect(api.createWorkflow).not.toHaveBeenCalled();
  expect(onClose).not.toHaveBeenCalled();
  expect(onCreated).not.toHaveBeenCalled();
  expect(push).not.toHaveBeenCalled();
});

it('still creates and opens a single automation as before', async () => {
  await paste(child);
  await waitFor(() => expect(push).toHaveBeenCalledWith('/automation/id-child?accountId=acc-1'));
  expect(snackbar.success).toHaveBeenCalledWith('Automation "child" created successfully');
});

it('reports a failure part-way and what is left to create', async () => {
  api.createWorkflow
    .mockImplementationOnce(async () => ({ data: { workflow_create: { id: 'id-child' } } } as any))
    .mockImplementationOnce(async () => ({ data: null, errors: [{ message: 'not allowed.' }] } as any));
  const { onClose, onCreated } = await paste([parent, child]);
  await waitFor(() =>
    expect(snackbar.error).toHaveBeenCalledWith(
      'Could not create "parent": not allowed. Created before it: "child". Fix it and create again: automations that already exist are skipped.'
    )
  );
  expect(onCreated).toHaveBeenCalled();
  expect(onClose).not.toHaveBeenCalled();
  expect(push).not.toHaveBeenCalled();
});
