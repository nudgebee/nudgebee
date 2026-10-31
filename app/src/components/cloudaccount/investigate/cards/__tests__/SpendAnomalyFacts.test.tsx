import React from 'react';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { toast } from '@ui/Toast';
import { markSpendAnomalyExpected } from '@api1/spend-anomaly';
import SpendAnomalyFacts, { checkSentence, clusterChangeWhat, spendHeadline, type SpendContext, type SpendFacts } from '../SpendAnomalyFacts';

jest.mock('@api1/spend-anomaly', () => ({ markSpendAnomalyExpected: jest.fn() }));
jest.mock('@api1/user', () => ({ __esModule: true, default: { getUserPreferencesTablePageSize: () => 25 } }));
jest.mock('@ui/Toast', () => ({ toast: { success: jest.fn(), error: jest.fn() } }));

// The dev Networking anomaly the design was drawn from.
const networking: SpendFacts = {
  anomaly_id: '8422a701-a0a2-443b-8fc0-692a4360de4a',
  anomaly_type: 'CloudSpendService',
  subject: 'Networking',
  currency_symbol: '₹',
  kind: 'new_normal',
  start_date: '2026-09-14',
  through_date: '2026-10-27',
  days: 44,
  normal_daily: 242,
  since_daily: 6260,
  recent_daily: 6500,
  extra_so_far: 264803,
  monthly_if_stays: 195000,
  contributor_kind: 'resource',
  contributors: [
    { name: 'edge-egress', region: 'us-central1', first_seen: '2026-06-02', before_daily: 212, since_daily: 6218, share: 0.99 },
    { name: 'nat-gateway', region: 'us-central1', first_seen: '2026-03-16', before_daily: 25, since_daily: 42, share: 0.01 },
  ],
  other_count: 0,
  checks: [
    { check: 'weekly_pattern', status: 'found', weekday_daily: 7142, weekend_daily: 3908 },
    { check: 'top_contributor_age', status: 'ruled_out', name: 'edge-egress', first_seen: '2026-06-02' },
    { check: 'new_resource_burst', status: 'ruled_out', date: '2026-09-13', count: 1194, usual: 300, after_gap: true },
  ],
};

describe('SpendAnomalyFacts', () => {
  beforeEach(() => jest.clearAllMocks());

  it('leads with how far above normal, since when, and where', () => {
    expect(spendHeadline(networking)).toBe('Networking spend has run at about 26× normal since Mon 14 Sep. One resource carries 99% of the rise.');
  });

  it('names the service when an account anomaly is mostly one service', () => {
    const account = { ...networking, anomaly_type: 'CloudSpendAccount' as const, subject: 'gcp-dev', contributor_kind: 'service' as const };
    account.contributors = [{ ...networking.contributors[0], name: 'Networking' }];
    expect(spendHeadline(account)).toBe('gcp-dev spend has run at about 26× normal since Mon 14 Sep. Networking carries 99% of the rise.');
  });

  it('gives the level itself when there was no normal to compare with', () => {
    expect(spendHeadline({ ...networking, normal_daily: 0 })).toBe(
      'Networking spend has run at ₹6,260/day since Mon 14 Sep. One resource carries 99% of the rise.'
    );
  });

  it('words each check in the anomaly currency', () => {
    expect(checkSentence(networking.checks[0], '₹').detail).toContain('₹7,142');
    expect(checkSentence(networking.checks[1], '₹').title).toBe('edge-egress is not new.');
    expect(checkSentence(networking.checks[2], '₹').title).toBe('A burst of new resources on 13 Sep 2026 is probably not the cause.');
    expect(checkSentence({ check: 'billing_gap', status: 'found', dates: ['2026-09-12', '2026-09-13'] }, '$').detail).toContain(
      '12 Sep 2026, 13 Sep 2026'
    );
  });

  it('shows the kind, the numbers and where the rise is', () => {
    render(<SpendAnomalyFacts facts={networking} canMarkExpected={false} />);
    expect(screen.getByTestId('spend-anomaly-kind')).toHaveTextContent('New normal');
    expect(screen.getByText('₹242/day')).toBeInTheDocument();
    expect(screen.getByText('₹264.8k')).toBeInTheDocument();
    expect(screen.getByText('edge-egress')).toBeInTheDocument();
    expect(screen.getByText('99%')).toBeInTheDocument();
    expect(screen.getByText('It follows the working week.')).toBeInTheDocument();
    expect(screen.queryByTestId('spend-anomaly-mark-expected-btn')).not.toBeInTheDocument();
  });

  it('marks it expected with the reason, then hides the button', async () => {
    (markSpendAnomalyExpected as jest.Mock).mockResolvedValue({ anomalyId: networking.anomaly_id, status: 'accepted', alsoClosed: [] });
    render(<SpendAnomalyFacts facts={networking} canMarkExpected />);

    fireEvent.click(screen.getByTestId('spend-anomaly-mark-expected-btn'));
    const confirm = await screen.findByRole('button', { name: 'Mark expected' });
    expect(confirm).toBeDisabled();
    fireEvent.change(screen.getByLabelText(/Why is this expected/), { target: { value: 'new traffic from the rollout' } });
    fireEvent.click(screen.getByRole('button', { name: 'Mark expected' }));

    await waitFor(() => expect(markSpendAnomalyExpected).toHaveBeenCalledWith(networking.anomaly_id, 'new traffic from the rollout'));
    await waitFor(() => expect(toast.success).toHaveBeenCalled());
    expect(screen.queryByTestId('spend-anomaly-mark-expected-btn')).not.toBeInTheDocument();
  });

  it('says why when the server refuses', async () => {
    (markSpendAnomalyExpected as jest.Mock).mockRejectedValue(new Error('only an open spend anomaly can be marked expected'));
    render(<SpendAnomalyFacts facts={networking} canMarkExpected />);
    fireEvent.click(screen.getByTestId('spend-anomaly-mark-expected-btn'));
    fireEvent.change(await screen.findByLabelText(/Why is this expected/), { target: { value: 'x' } });
    fireEvent.click(screen.getByRole('button', { name: 'Mark expected' }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith('only an open spend anomaly can be marked expected'));
    expect(screen.getByTestId('spend-anomaly-mark-expected-btn')).toBeInTheDocument();
  });
  describe('around the start', () => {
    const context: SpendContext = {
      from: '2026-09-11',
      to: '2026-09-15',
      linked_clusters: [{ id: 'k1', name: 'shop-prod' }],
      linked: { status: 'found' },
      our_changes: [{ date: '2026-09-13', rule: 'pod_right_sizing', resource: 'api', account: 'shop-prod' }],
      ours: { status: 'found' },
      cluster_changes: [
        {
          cluster: 'shop-prod',
          namespace: 'shop',
          workload: 'checkout',
          kind: 'deployment',
          date: '2026-09-13',
          replicas_from: 2,
          replicas_to: 6,
          added_cpu_millis: 1000,
          added_memory_bytes: 0,
        },
      ],
      more_cluster_changes: 2,
      cluster: { status: 'found' },
      owner: { name: 'payments', source: 'tag', tag_key: 'Team' },
      owner_status: { status: 'found' },
    };

    it('lists our changes and the cluster changes in the window, and a possible owner', () => {
      render(<SpendAnomalyFacts facts={{ ...networking, context }} canMarkExpected={false} />);
      expect(screen.getByTestId('spend-anomaly-our-changes')).toHaveTextContent('Rightsizing raised api’s requests in shop-prod, 13 Sep 2026');
      expect(screen.getByTestId('spend-anomaly-cluster-changes')).toHaveTextContent('checkout in shop-prod: replicas 2 → 6, 13 Sep 2026');
      expect(screen.getByTestId('spend-anomaly-cluster-changes')).toHaveTextContent('and 2 more');
      expect(screen.getByTestId('spend-anomaly-owner')).toHaveTextContent('Possible owner: payments (from its Team tag)');
    });

    it('says what could not be checked, and leaves out an unknown owner', () => {
      const bare: SpendContext = {
        ...context,
        linked_clusters: [],
        linked: { status: 'none' },
        our_changes: [],
        ours: { status: 'none' },
        cluster_changes: [],
        more_cluster_changes: 0,
        cluster: { status: 'could_not_check', reason: 'no cluster is linked to this account' },
        owner: undefined,
        owner_status: { status: 'none' },
      };
      render(<SpendAnomalyFacts facts={{ ...networking, context: bare }} canMarkExpected={false} />);
      expect(screen.getByTestId('spend-anomaly-our-changes')).toHaveTextContent('None of our changes in the window raise spend.');
      expect(screen.getByTestId('spend-anomaly-cluster-changes')).toHaveTextContent(
        'Cluster changes could not be checked: no cluster is linked to this account.'
      );
      expect(screen.getByRole('img', { name: 'Could not check' })).toBeInTheDocument();
      expect(screen.queryByTestId('spend-anomaly-owner')).not.toBeInTheDocument();
    });

    it('says none only for the clusters that record changes', () => {
      const partial: SpendContext = {
        ...context,
        linked_clusters: [
          { id: 'k1', name: 'shop-prod' },
          { id: 'k2', name: 'shop-dev' },
        ],
        cluster_changes: [],
        more_cluster_changes: 0,
        untracked_clusters: ['shop-dev'],
        cluster: { status: 'none', reason: 'shop-dev records no changes' },
      };
      render(<SpendAnomalyFacts facts={{ ...networking, context: partial }} canMarkExpected={false} />);
      expect(screen.getByTestId('spend-anomaly-cluster-changes')).toHaveTextContent(
        'No workload on shop-prod raised its requests or replicas. (shop-dev records no changes)'
      );
    });

    it('is left out for facts written before it existed', () => {
      render(<SpendAnomalyFacts facts={networking} canMarkExpected={false} />);
      expect(screen.queryByTestId('spend-anomaly-context')).not.toBeInTheDocument();
    });

    it('words what rose on a workload', () => {
      const base = context.cluster_changes[0];
      expect(
        clusterChangeWhat({
          ...base,
          replicas_from: undefined,
          replicas_to: undefined,
          cpu_from: '500m',
          cpu_to: '2',
          memory_from: '1Gi',
          memory_to: '4Gi',
        })
      ).toBe('CPU request 500m → 2, memory request 1Gi → 4Gi');
      expect(clusterChangeWhat({ ...base, created: true })).toBe('created');
    });
  });
});
