import React from 'react';
import { fireEvent, render, screen } from '@testing-library/react';
import SetupSummary, { summarizeSetup } from '@components/onboarding/SetupSummary';
import type { OnboardingItemStatus, OnboardingPanelStatus } from '@lib/onboardingReadiness';

const item = (overrides: Partial<OnboardingItemStatus>): OnboardingItemStatus =>
  ({ id: 'x', name: 'X', state: 'blank', connectedBy: [], autoDetected: false, need: 'req', providers: [], ...overrides } as OnboardingItemStatus);

const panel = (id: string, items: OnboardingItemStatus[], extra: Partial<OnboardingPanelStatus> = {}): OnboardingPanelStatus =>
  ({ id, title: id, items, ...extra } as unknown as OnboardingPanelStatus);

const datadog = { label: 'Datadog', route: 'datadog' } as OnboardingItemStatus['providers'][number];

const panels: OnboardingPanelStatus[] = [
  panel('accounts', [
    item({
      id: 'account',
      name: 'Cluster or cloud account',
      state: 'partial',
      accounts: [
        { id: 'a1', label: 'prod-cluster', cloudProvider: 'K8s', state: 'done' },
        { id: 'a2', label: 'staging', cloudProvider: 'K8s', state: 'partial' },
      ],
    }),
  ]),
  panel(
    'telemetry',
    [
      item({ id: 'metrics', name: 'Metrics', state: 'done', connectedBy: ['Datadog'], providers: [datadog] }),
      item({
        id: 'logs',
        name: 'Logs',
        state: 'error',
        connectedBy: ['Datadog', 'Elasticsearch'],
        connectedByState: { Datadog: 'done', Elasticsearch: 'error' },
        defaultBy: ['Datadog'],
        providers: [datadog],
      }),
      item({ id: 'traces', name: 'Traces', state: 'blank', required: true }),
    ],
    { title: 'Telemetry', tier: 'essential', state: 'partial' }
  ),
  panel('delivery', [
    item({ id: 'chat', name: 'Chat', state: 'partial', connectedBy: ['Slack'], missingDefaultChannel: ['Slack'] }),
    item({ id: 'ticketing', name: 'Ticketing', state: 'blank', need: 'na' }),
    item({ id: 'later', name: 'Later', state: 'blank', planned: true }),
  ]),
];

describe('summarizeSetup', () => {
  it('lists only what is connected and working, and names what nothing was added for', () => {
    expect(summarizeSetup(panels)).toEqual({
      rows: [
        { itemId: 'account', panelId: 'accounts', name: 'Accounts', values: [{ text: 'prod-cluster', icon: 'K8s' }] },
        { itemId: 'metrics', panelId: 'telemetry', name: 'Metrics', values: [{ text: 'Datadog', icon: 'datadog' }] },
        { itemId: 'logs', panelId: 'telemetry', name: 'Logs', values: [{ text: 'Datadog · default', icon: 'datadog' }] },
      ],
      // Chat is in progress (no default channel): neither connected nor "not set up".
      // Ticketing isn't needed for the selected modules, and planned items never show.
      notSetUp: ['Traces'],
      essentialsLeft: ['Telemetry'],
    });
  });
});

describe('SetupSummary', () => {
  const renderSummary = (props: Partial<React.ComponentProps<typeof SetupSummary>> = {}) =>
    render(
      <SetupSummary panels={panels} percent={50} done={4} total={8} essentialsLeft={2} isFreshTenant={false} onOpenPanel={jest.fn()} {...props} />
    );

  it('shows the progress, the connected rows and the not-set-up line', () => {
    renderSummary();
    expect(screen.getByRole('img', { name: '50% set up' })).toBeInTheDocument();
    expect(screen.getByTestId('setup-summary-count')).toHaveTextContent('4/8 set up for your modules');
    expect(screen.getByText('2 essential panels left')).toBeInTheDocument();
    expect(screen.getByTestId('setup-summary-row-logs')).toHaveTextContent('Datadog · default');
    expect(screen.getByTestId('setup-summary-not-set-up')).toHaveTextContent('Not set up yet: Traces');
  });

  it('lists the required items behind the count in a tooltip', async () => {
    const requiredItems = [
      item({ id: 'account', name: 'Cluster or cloud account', state: 'done' }),
      item({ id: 'metrics', name: 'Metrics', state: 'done' }),
      item({ id: 'traces', name: 'Traces', state: 'blank' }),
    ];
    renderSummary({ done: 2, total: 3, requiredItems });
    const trigger = screen.getByTestId('setup-summary-required-info');
    expect(trigger).toHaveAttribute('aria-label', '2 of 3 set up for your modules: Accounts done, Metrics done, Traces not done');
    fireEvent.mouseOver(trigger);
    expect(await screen.findByText('What your modules use')).toBeInTheDocument();
    expect(screen.getByText('Traces')).toBeInTheDocument();
  });

  it('names the essential panels still left in a tooltip', async () => {
    renderSummary();
    fireEvent.mouseOver(screen.getByTestId('setup-summary-essentials-left'));
    expect(await screen.findByText('Still to do: Telemetry')).toBeInTheDocument();
  });

  it('opens the row’s panel when a row is clicked', () => {
    const onOpenPanel = jest.fn();
    renderSummary({ onOpenPanel });
    fireEvent.click(screen.getByTestId('setup-summary-row-metrics'));
    expect(onOpenPanel).toHaveBeenCalledWith('telemetry');
  });

  it('says nothing is connected yet on a fresh tenant', () => {
    renderSummary({ panels: [panel('accounts', [item({ id: 'account', name: 'Account' })])], isFreshTenant: true, percent: 0, done: 0 });
    expect(screen.getByText('Nothing connected yet - start with an account.')).toBeInTheDocument();
    expect(screen.getByText('Connect an account to begin')).toBeInTheDocument();
    expect(screen.queryByTestId('setup-summary-not-set-up')).not.toBeInTheDocument();
  });
});
