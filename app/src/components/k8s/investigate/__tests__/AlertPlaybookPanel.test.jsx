import React from 'react';
import fs from 'fs';
import { render, screen, waitFor } from '@testing-library/react';
import k8sApi from '@api1/kubernetes';
import { AlertPlaybookPanel } from '../AlertPlaybookDrawer';

jest.mock('@api1/kubernetes', () => ({ __esModule: true, default: { getAlertPlaybook: jest.fn(), updateAlertPlaybookItem: jest.fn() } }));

const playbook = {
  found: true,
  key: 'pod_oom_killer_enricher',
  version: 7,
  can_edit: true,
  workload: 'shop/cart-api',
  definition: 'Fires when a container is OOMKilled.',
  findings: [
    {
      id: 'f1',
      scope: 'workload',
      workload: 'shop/cart-api',
      kind: 'standing',
      cause: 'cart-api leaks memory in its session cache until it hits its 512Mi limit.',
      confirmed_inject: 2,
      confirmed_control: 1,
      chat_stance: 'confirmed',
      chat_quote: 'the session cache leak is the cause',
      chat_source: 'vote',
      chat_at: '2026-11-20T07:00:15Z',
    },
  ],
  checks: [],
  data_guide: [],
  fixes: [
    {
      id: 'x1',
      text: 'Declined `kubectl rollout restart deploy/cart-api -n shop` — Asha, 20 Nov: "restart only hides the leak"',
    },
  ],
  event_changes: [],
};

describe('AlertPlaybookPanel', () => {
  beforeEach(() => {
    k8sApi.getAlertPlaybook.mockResolvedValue(playbook);
  });

  it('shows a stance from feedback and the fixes a person declined', async () => {
    render(<AlertPlaybookPanel accountId='acc' eventId='ev' />);
    await waitFor(() => expect(screen.getByText('Fixes tried (from your feedback)')).toBeInTheDocument());
    expect(screen.getByText(/From feedback on .*: a person confirmed this — “the session cache leak is the cause”/)).toBeInTheDocument();
    expect(screen.getByText(/restart only hides the leak/)).toBeInTheDocument();
    expect(screen.getByTestId('playbook-fixes-x1')).toBeInTheDocument();
    if (process.env.PLAYBOOK_RENDER_OUT) {
      fs.writeFileSync(process.env.PLAYBOOK_RENDER_OUT, '<!doctype html>' + document.documentElement.outerHTML);
    }
  });
});
