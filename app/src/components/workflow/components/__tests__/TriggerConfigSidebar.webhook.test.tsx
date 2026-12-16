import React from 'react';
import { render, screen } from '@testing-library/react';
import type { Node } from 'reactflow';
import TriggerConfigSidebar from '../TriggerConfigSidebar';

jest.mock('@api1/kubernetes', () => ({}));
jest.mock('@api1/kubernetes1', () => ({}));
jest.mock('@api1/recommendation', () => ({}));
jest.mock('@api1/integrations', () => ({
  __esModule: true,
  default: {
    getWebhookIntegrationByWorkflowId: jest.fn().mockResolvedValue({
      data: { data: { integrations: [{ name: 'gh-hook', integration_config_values: [{ name: 'token', value: 'tok-1' }] }] } },
    }),
    listIntegrations: jest.fn().mockResolvedValue({ data: { data: { integrations_list: { rows: [] } } } }),
  },
}));
jest.mock('@components/optimise-new/utils', () => ({ formatRuleName: (v: string) => v }));
jest.mock('../../hooks/useAccountOptions', () => ({
  useAccountOptions: () => ({ options: [], isLoading: false, providerOf: () => '' }),
}));
jest.mock('../../hooks/useFilterLiveValidation', () => ({ useFilterLiveValidation: () => ({ error: '' }) }));
jest.mock('../TriggerSimulatorPanel', () => () => null);
jest.mock('@lib/auth', () => ({ getSessionAccountIds: () => [], hasAnyCustomGrant: () => true, isTenantWideRole: () => true }));

const webhookNode: Node = {
  id: 't1',
  type: 'trigger',
  position: { x: 0, y: 0 },
  data: { trigger: { type: 'webhook', params: { integration_name: 'gh-hook' } } },
};

describe('TriggerConfigSidebar webhook setup', () => {
  it('recommends the token in the Authorization header and keeps the token URL for senders that cannot set headers', async () => {
    render(
      <TriggerConfigSidebar open selectedNode={webhookNode} onClose={() => {}} onSave={() => {}} accountId='acct-1' workflowData={{ id: 'wf-1' }} />
    );

    const url = await screen.findByTestId('webhook-trigger-url');
    expect(url).toHaveTextContent('http://localhost/api/webhooks/workflow');
    expect(url).not.toHaveTextContent('token');
    expect(screen.getByTestId('webhook-trigger-header')).toHaveTextContent('Bearer tok-1');
    expect(screen.getByTestId('webhook-trigger-curl')).toHaveTextContent("-H 'Authorization: Bearer tok-1'");
    expect(screen.getByTestId('webhook-trigger-curl')).not.toHaveTextContent('?token=');
    expect(screen.getByTestId('webhook-trigger-token-url')).toHaveTextContent('http://localhost/api/webhooks/workflow?token=tok-1');
  });
});
