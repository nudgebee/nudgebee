import React from 'react';
import { render, screen } from '@testing-library/react';
import '@testing-library/jest-dom';
import ExecutionsView from '../ExecutionsView';
import apiWorkflow from '@api1/workflow';

jest.mock('next/router', () => ({
  useRouter: () => ({ isReady: true, query: {}, pathname: '/automation/wf-1', asPath: '/automation/wf-1', replace: jest.fn(), push: jest.fn() }),
}));
jest.mock('reactflow', () => ({
  __esModule: true,
  ReactFlow: () => null,
  Background: () => null,
  Controls: () => null,
  MiniMap: () => null,
  PanOnScrollMode: { Free: 'free' },
  MarkerType: { ArrowClosed: 'arrowclosed' },
  Position: { Top: 'top', Bottom: 'bottom', Left: 'left', Right: 'right' },
  Handle: () => null,
  useReactFlow: () => ({}),
  useStore: () => [],
}));
jest.mock('reactflow/dist/style.css', () => ({}));
jest.mock('@lib/auth', () => ({
  hasWriteAccess: () => false,
  hasDeleteAccess: () => false,
  isTenantAdmin: () => false,
  isSuperAdmin: () => false,
  getUserSession: () => ({ roles: [] }),
  getCurrentTenant: () => ({ id: 'tenant-1' }),
}));
jest.mock('@hooks/useTenantBranding', () => ({ useTenantBranding: () => ({}) }));
jest.mock('@api1/workflow', () => ({
  __esModule: true,
  default: { getWorkflowExecution: jest.fn() },
}));

const execution = {
  id: 'run-1',
  status: 'COMPLETED' as const,
  start_time: '2026-11-12T10:00:00Z',
  close_time: '2026-11-12T10:01:00Z',
  trigger_type: 'manual',
  workflow_id: 'wf-1',
};

const renderRun = (output: Record<string, any>) => {
  (apiWorkflow.getWorkflowExecution as jest.Mock).mockResolvedValue({
    data: {
      workflow_get_execution: {
        ...execution,
        tasks: [
          { id: 'approve', type: 'core.approval', status: 'COMPLETED', start_time: execution.start_time, end_time: execution.close_time, output },
        ],
      },
    },
  });
  render(
    <ExecutionsView
      workflowId='wf-1'
      accountId='acc-1'
      loading={false}
      onRefresh={jest.fn()}
      taskDefinitions={[]}
      editorNodes={[]}
      editorEdges={[]}
      executions={[execution]}
    />
  );
};

describe('a run whose approval step ran without approval (#44556)', () => {
  it('says who allowed it and when', async () => {
    renderRun({ status: 'approve', approver: '', ran_without_approval: true, allowed_by_name: 'Asha Rao', allowed_at: '2026-11-12T10:00:00Z' });
    expect(await screen.findByTestId('execution-task-ran-without-approval')).toHaveTextContent(
      'Ran without approval, allowed by Asha Rao on 12 Nov 2026'
    );
  });

  it('says nothing when a person approved it', async () => {
    renderRun({ status: 'approve', approver: 'asha@example.com' });
    // The step's details are on screen (its type shows in the header), with no line.
    expect(await screen.findByText('core.approval')).toBeInTheDocument();
    expect(screen.queryByTestId('execution-task-ran-without-approval')).toBeNull();
  });
});
