import React, { useState } from 'react';
import { Box } from '@mui/material';
import { Stat } from '@ui/Stat';
import { Chip, type ChipTone } from '@ui/Chip';
import { Button } from '@ui/Button';
import { Modal } from '@ui/Modal';
import { Input } from '@ui/Input';
import { toast } from '@ui/Toast';
import CustomTable from '@shared/tables/CustomTable';
import { ds } from '@utils/colors';
import { formatMoney } from '@components/optimise-new/spend/spendModel';
import { markSpendAnomalyExpected } from '@api1/spend-anomaly';

/** The spend_anomaly_facts evidence the anomaly detector writes. */
export interface SpendContributor {
  name: string;
  region?: string;
  first_seen?: string;
  before_daily: number;
  since_daily: number;
  share: number | null;
}

export interface SpendCheck {
  check: 'weekly_pattern' | 'top_contributor_age' | 'new_resource_burst' | 'billing_gap';
  status: 'found' | 'ruled_out';
  weekday_daily?: number;
  weekend_daily?: number;
  name?: string;
  first_seen?: string;
  date?: string;
  count?: number;
  usual?: number;
  after_gap?: boolean;
  dates?: string[];
}

export interface ContextStatus {
  status: 'found' | 'none' | 'could_not_check';
  reason?: string;
}

export interface OurChange {
  date: string;
  rule: string;
  resource: string;
  account: string;
  account_id?: string;
  on_top_contributor?: boolean;
}

export interface ClusterChange {
  cluster: string;
  namespace: string;
  workload: string;
  kind: string;
  date: string;
  created?: boolean;
  replicas_from?: number;
  replicas_to?: number;
  cpu_from?: string;
  cpu_to?: string;
  memory_from?: string;
  memory_to?: string;
  added_cpu_millis: number;
  added_memory_bytes: number;
}

/** What we and the linked clusters changed around the start, and a possible owner. */
export interface SpendContext {
  from: string;
  to: string;
  linked_clusters: { id: string; name: string }[];
  linked: ContextStatus;
  our_changes: OurChange[];
  ours: ContextStatus;
  cluster_changes: ClusterChange[];
  more_cluster_changes?: number;
  /** Linked clusters that record no changes, when others do. */
  untracked_clusters?: string[];
  cluster: ContextStatus;
  owner?: { name: string; source: 'assigned' | 'rule' | 'account' | 'tag'; tag_key?: string };
  owner_status: ContextStatus;
}

export interface SpendFacts {
  anomaly_id: string;
  anomaly_type: 'CloudSpendAccount' | 'CloudSpendService';
  subject: string;
  currency_symbol: string;
  kind: 'spike' | 'new_normal' | 'growing' | 'data_problem' | 'not_yet_clear';
  start_date: string;
  through_date: string;
  days: number;
  normal_daily: number;
  since_daily: number;
  recent_daily: number;
  extra_so_far: number;
  monthly_if_stays: number;
  contributor_kind: 'resource' | 'service';
  contributors: SpendContributor[];
  other_count: number;
  others?: SpendContributor;
  checks: SpendCheck[];
  context?: SpendContext;
}

const KIND: Record<SpendFacts['kind'], { label: string; tone: ChipTone }> = {
  new_normal: { label: 'New normal', tone: 'warning' },
  growing: { label: 'Still growing', tone: 'critical' },
  spike: { label: 'Spike', tone: 'info' },
  data_problem: { label: 'Possible data problem', tone: 'neutral' },
  not_yet_clear: { label: 'Too early to tell', tone: 'neutral' },
};

/** Contributors shown by name; the rest of the ten the facts carry fold into "others". */
const SHOWN = 5;

const MAX_REASON = 500;

// Spelled out rather than toLocaleDateString, whose month names vary by runtime ("Sep" / "Sept").
const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];
const WEEKDAYS = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];

/** "Mon 14 Sep" for a YYYY-MM-DD date. */
const day = (iso?: string) => {
  if (!iso) return '';
  const d = new Date(`${iso}T00:00:00Z`);
  return `${WEEKDAYS[d.getUTCDay()]} ${d.getUTCDate()} ${MONTHS[d.getUTCMonth()]}`;
};

/** "14 Sep 2026" for a YYYY-MM-DD date. */
const shortDay = (iso?: string) => {
  if (!iso) return '';
  const d = new Date(`${iso}T00:00:00Z`);
  return `${d.getUTCDate()} ${MONTHS[d.getUTCMonth()]} ${d.getUTCFullYear()}`;
};

const pct = (share: number | null) => {
  if (share === null) return '—';
  if (share > 0.99 && share < 1) return '>99%';
  const rounded = Math.round(share * 100);
  if (rounded === 0) return share > 0 ? '<1%' : '0%';
  return `${rounded}%`;
};

/** One sentence a reader can stop at: how far above normal, since when, and where. */
export function spendHeadline(f: SpendFacts): string {
  const times = f.normal_daily > 0 ? f.since_daily / f.normal_daily : 0;
  const level =
    f.normal_daily <= 0
      ? `${formatMoney(f.since_daily, f.currency_symbol || '$')}/day`
      : times >= 2
      ? `about ${Math.round(times)}× normal`
      : `${Math.round((times - 1) * 100)}% above normal`;
  let where = '';
  const top = f.contributors[0];
  if (top?.share !== null && top?.share !== undefined && top.share >= 0.5) {
    const what = f.contributor_kind === 'resource' ? 'One resource' : top.name;
    where = ` ${what} carries ${pct(top.share)} of the rise.`;
  }
  const since = f.kind === 'spike' ? `for ${f.days} day${f.days === 1 ? '' : 's'} from ${day(f.start_date)}` : `since ${day(f.start_date)}`;
  return `${f.subject} spend has run at ${level} ${since}.${where}`;
}

/** The sentence for one check, with amounts in the anomaly's currency. */
export function checkSentence(c: SpendCheck, symbol: string): { title: string; detail: string } {
  switch (c.check) {
    case 'weekly_pattern':
      return c.status === 'found'
        ? {
            title: 'It follows the working week.',
            detail: `Weekdays average ${formatMoney(c.weekday_daily ?? 0, symbol)} and weekends ${formatMoney(
              c.weekend_daily ?? 0,
              symbol
            )}, so it moves with usage rather than a one-off charge.`,
          }
        : {
            title: 'Weekends run as high as weekdays.',
            detail: `${formatMoney(c.weekday_daily ?? 0, symbol)} on weekdays, ${formatMoney(
              c.weekend_daily ?? 0,
              symbol
            )} at weekends: something that runs around the clock.`,
          };
    case 'top_contributor_age':
      return c.status === 'found'
        ? { title: `${c.name} is new.`, detail: `First seen ${shortDay(c.first_seen)}, as the rise began.` }
        : { title: `${c.name} is not new.`, detail: `First seen ${shortDay(c.first_seen)}; its spend rose without the resource changing.` };
    case 'new_resource_burst':
      return c.after_gap
        ? {
            title: `A burst of new resources on ${shortDay(c.date)} is probably not the cause.`,
            detail: `${c.count?.toLocaleString('en-US')} were first seen that day against about ${Math.round(
              c.usual ?? 0
            )} normally, right after a day with none: inventory catching up.`,
          }
        : {
            title: `${c.count?.toLocaleString('en-US')} new resources appeared on ${shortDay(c.date)}.`,
            detail: `About ${Math.round(c.usual ?? 0)} appear on a usual day.`,
          };
    case 'billing_gap':
      return {
        title: 'Billing data is missing just before the jump.',
        detail: `No spend arrived for ${(c.dates ?? []).map(shortDay).join(', ')}, so the jump may be late data landing at once.`,
      };
    default:
      return { title: '', detail: '' };
  }
}

/** A change of ours as a sentence. */
export function ourChangeText(c: OurChange): string {
  return c.rule === 'pod_right_sizing' ? `Rightsizing raised ${c.resource}’s requests` : `${c.rule} applied to ${c.resource}`;
}

/** What rose on a workload: "replicas 2 → 6, CPU request 500m → 2". */
export function clusterChangeWhat(c: ClusterChange): string {
  if (c.created) return 'created';
  const parts = [];
  if (c.replicas_from !== undefined && c.replicas_to !== undefined) parts.push(`replicas ${c.replicas_from} → ${c.replicas_to}`);
  if (c.cpu_to) parts.push(`CPU request ${c.cpu_from} → ${c.cpu_to}`);
  if (c.memory_to) parts.push(`memory request ${c.memory_from} → ${c.memory_to}`);
  return parts.join(', ') || 'requests raised';
}

const OWNER_SOURCE: Record<NonNullable<SpendContext['owner']>['source'], (key?: string) => string> = {
  assigned: () => 'assigned as its owner',
  rule: () => 'from an ownership rule',
  account: () => 'owner of the account',
  tag: (key) => `from its ${key} tag`,
};

const sectionLabel = {
  fontFamily: 'var(--ds-font-display)',
  fontSize: ds.text.bodyLg,
  fontWeight: ds.weight.medium,
  color: ds.gray[700],
} as const;

const num = { textAlign: 'right', fontVariantNumeric: 'tabular-nums' } as const;

const MARK_LABEL = { found: 'Found', ruled_out: 'Ruled out', none: 'None', could_not_check: 'Could not check' } as const;

/** Found is filled blue, ruled out or none filled gray, could not check a gray ring. */
const CheckMark = ({ status }: { status: keyof typeof MARK_LABEL }) => (
  <Box
    component='span'
    aria-label={MARK_LABEL[status]}
    role='img'
    sx={{
      flex: '0 0 auto',
      width: ds.space[2],
      height: ds.space[2],
      mt: ds.space[2],
      borderRadius: ds.radius.pill,
      boxSizing: 'border-box',
      background: status === 'found' ? ds.blue[600] : status === 'could_not_check' ? 'transparent' : ds.gray[400],
      border: status === 'could_not_check' ? `1.5px solid ${ds.gray[500]}` : 'none',
    }}
  />
);

const Fact = ({
  status,
  title,
  detail,
  children,
  testId,
}: {
  status: ContextStatus['status'];
  title: string;
  detail?: string;
  children?: React.ReactNode;
  testId: string;
}) => (
  <Box component='li' data-testid={testId} sx={{ display: 'flex', gap: ds.space[3] }}>
    <CheckMark status={status} />
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1], fontSize: ds.text.body, color: ds.gray[700] }}>
      <Box component='span'>
        <Box component='span' sx={{ fontWeight: ds.weight.medium }}>
          {title}
        </Box>
        {detail && (
          <Box component='span' sx={{ color: ds.gray[600] }}>
            {' '}
            {detail}
          </Box>
        )}
      </Box>
      {children}
    </Box>
  </Box>
);

const changeList = { m: 0, pl: ds.space[5], display: 'flex', flexDirection: 'column', gap: ds.space[1], color: ds.gray[700] } as const;

/** Changes around the start, from our applied recommendations and the linked clusters' recorded changes, and a possible owner. */
const AroundTheStart = ({ c }: { c: SpendContext }) => {
  // "None" covers only the clusters that record changes; the rest are named in the reason.
  const untracked = new Set(c.untracked_clusters ?? []);
  const clusters = c.linked_clusters
    .map((l) => l.name)
    .filter((n) => !untracked.has(n))
    .join(', ');
  const window = `${shortDay(c.from)} to ${shortDay(c.to)}`;
  return (
    <Box data-testid='spend-anomaly-context' sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
      <Box sx={sectionLabel}>Around the start</Box>
      <Box component='p' sx={{ m: 0, fontSize: ds.text.small, color: ds.gray[600] }}>
        Changes from {window} that can raise spend. They are listed, not blamed: a change in the window is often a coincidence.
      </Box>
      <Box component='ul' sx={{ m: 0, p: 0, listStyle: 'none', display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
        {c.ours.status === 'found' ? (
          <Fact status='found' title='Our changes in the window' testId='spend-anomaly-our-changes'>
            <Box component='ul' sx={changeList}>
              {c.our_changes.map((o, i) => (
                <li key={`${o.date}-${o.resource}-${i}`}>
                  {ourChangeText(o)}
                  {o.account ? ` in ${o.account}` : ''}, {shortDay(o.date)}
                  {o.on_top_contributor && (
                    <Box component='span' sx={{ color: ds.gray[600] }}>
                      {' '}
                      · on the top contributor
                    </Box>
                  )}
                </li>
              ))}
            </Box>
          </Fact>
        ) : c.ours.status === 'none' ? (
          <Fact status='none' title='None of our changes in the window raise spend.' testId='spend-anomaly-our-changes' />
        ) : (
          <Fact status='could_not_check' title='Our changes could not be checked.' detail={c.ours.reason} testId='spend-anomaly-our-changes' />
        )}

        {c.cluster.status === 'found' ? (
          <Fact
            status='found'
            title='Cluster changes in the window'
            detail={c.cluster.reason ? `(${c.cluster.reason})` : undefined}
            testId='spend-anomaly-cluster-changes'
          >
            <Box component='ul' sx={changeList}>
              {c.cluster_changes.map((ch) => (
                <li key={`${ch.cluster}/${ch.namespace}/${ch.kind}/${ch.workload}`}>
                  {ch.workload} in {ch.cluster}: {clusterChangeWhat(ch)}, {shortDay(ch.date)}
                </li>
              ))}
              {(c.more_cluster_changes ?? 0) > 0 && (
                <Box component='li' sx={{ color: ds.gray[600] }}>
                  and {c.more_cluster_changes} more
                </Box>
              )}
            </Box>
          </Fact>
        ) : c.cluster.status === 'none' ? (
          <Fact
            status='none'
            title={`No workload on ${clusters} raised its requests or replicas.`}
            detail={c.cluster.reason ? `(${c.cluster.reason})` : undefined}
            testId='spend-anomaly-cluster-changes'
          />
        ) : (
          <Fact
            status='could_not_check'
            title='Cluster changes could not be checked:'
            detail={`${c.cluster.reason}.`}
            testId='spend-anomaly-cluster-changes'
          />
        )}
      </Box>
      {c.owner && (
        <Box data-testid='spend-anomaly-owner' sx={{ fontSize: ds.text.body, color: ds.gray[700] }}>
          Possible owner:{' '}
          <Box component='span' sx={{ fontWeight: ds.weight.medium }}>
            {c.owner.name}
          </Box>{' '}
          <Box component='span' sx={{ color: ds.gray[600] }}>
            ({OWNER_SOURCE[c.owner.source]?.(c.owner.tag_key) ?? c.owner.source})
          </Box>
        </Box>
      )}
    </Box>
  );
};

export const SpendAnomalyFacts = ({ facts, canMarkExpected }: { facts: SpendFacts; canMarkExpected: boolean }) => {
  const [open, setOpen] = useState(false);
  const [reason, setReason] = useState('');
  const [saving, setSaving] = useState(false);
  const [done, setDone] = useState(false);
  const symbol = facts.currency_symbol || '$';
  const kind = KIND[facts.kind] ?? KIND.not_yet_clear;

  const shown = facts.contributors.slice(0, SHOWN);
  const rest = facts.contributors.slice(SHOWN);
  const others =
    rest.length > 0 || facts.others
      ? [...rest, ...(facts.others ? [facts.others] : [])].reduce(
          (acc, c) => ({
            before: acc.before + c.before_daily,
            since: acc.since + c.since_daily,
            share: acc.share === null || c.share === null ? null : acc.share + c.share,
          }),
          { before: 0, since: 0, share: 0 as number | null }
        )
      : null;
  const otherCount = rest.length + facts.other_count;
  const isResource = facts.contributor_kind === 'resource';

  const headers = [
    { name: isResource ? 'Resource' : 'Service', width: isResource ? '34%' : '46%' },
    ...(isResource
      ? [
          { name: 'Region', width: '14%' },
          { name: 'First seen', width: '14%' },
        ]
      : []),
    { name: 'Before', align: 'right', width: '12%' },
    { name: 'Since start', align: 'right', width: '14%' },
    { name: 'Share of rise', align: 'right', width: '12%' },
  ];
  const tableData = [
    ...shown.map((c) => [
      { component: <Box sx={{ fontWeight: ds.weight.medium, wordBreak: 'break-word' }}>{c.name}</Box> },
      ...(isResource ? [{ component: <Box>{c.region || '—'}</Box> }, { component: <Box>{c.first_seen ? shortDay(c.first_seen) : '—'}</Box> }] : []),
      { component: <Box sx={num}>{formatMoney(c.before_daily, symbol)}/day</Box> },
      { component: <Box sx={num}>{formatMoney(c.since_daily, symbol)}/day</Box> },
      { component: <Box sx={{ ...num, fontWeight: ds.weight.medium }}>{pct(c.share)}</Box> },
    ]),
    ...(others
      ? [
          [
            {
              component: (
                <Box sx={{ color: ds.gray[600] }}>
                  {otherCount.toLocaleString('en-US')} other {isResource ? 'resources' : 'services'}
                </Box>
              ),
            },
            ...(isResource ? [{ component: <Box>—</Box> }, { component: <Box>—</Box> }] : []),
            { component: <Box sx={{ ...num, color: ds.gray[600] }}>{formatMoney(others.before, symbol)}/day</Box> },
            { component: <Box sx={{ ...num, color: ds.gray[600] }}>{formatMoney(others.since, symbol)}/day</Box> },
            { component: <Box sx={{ ...num, color: ds.gray[600] }}>{pct(others.share)}</Box> },
          ],
        ]
      : []),
  ];

  const submit = async () => {
    setSaving(true);
    try {
      await markSpendAnomalyExpected(facts.anomaly_id, reason.trim());
      setDone(true);
      setOpen(false);
      toast.success('Marked expected. The anomaly is closed and its baseline restarts from when it began.');
    } catch (err) {
      toast.error((err as Error)?.message || 'Could not mark the anomaly expected');
    } finally {
      setSaving(false);
    }
  };

  return (
    <Box data-testid='spend-anomaly-facts' sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[5] }}>
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
        <Box component='p' sx={{ m: 0, fontSize: ds.text.title, fontWeight: ds.weight.medium, color: ds.gray[700], maxWidth: '80ch' }}>
          {spendHeadline(facts)}
        </Box>
        <Box sx={{ display: 'flex', gap: ds.space[2], flexWrap: 'wrap', alignItems: 'center' }}>
          <Chip variant='status' tone={kind.tone} size='sm' data-testid='spend-anomaly-kind'>
            {kind.label}
          </Chip>
          <Box component='span' sx={{ fontSize: ds.text.small, color: ds.gray[600] }}>
            {facts.days} day{facts.days === 1 ? '' : 's'}, through {shortDay(facts.through_date)}
          </Box>
        </Box>
      </Box>

      <Box sx={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(180px, 1fr))', gap: ds.space[4] }}>
        <Stat label='Normal' value={`${formatMoney(facts.normal_daily, symbol)}/day`} sub={`before ${shortDay(facts.start_date)}`} />
        <Stat
          label='Since it began'
          value={`${formatMoney(facts.since_daily, symbol)}/day`}
          sub={`last 7 days ${formatMoney(facts.recent_daily, symbol)}/day`}
        />
        <Stat label='Extra so far' value={formatMoney(facts.extra_so_far, symbol)} sub={`over ${facts.days} day${facts.days === 1 ? '' : 's'}`} />
        <Stat label='If it stays' value={`~${formatMoney(facts.monthly_if_stays, symbol)}/month`} sub='at the last 7 days’ rate' />
      </Box>

      {shown.length > 0 && (
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
          <Box sx={sectionLabel}>Where it is</Box>
          <CustomTable id='spend-anomaly-contributors-table' headers={headers} tableData={tableData} />
        </Box>
      )}

      {facts.checks.length > 0 && (
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
          <Box sx={sectionLabel}>What the data shows</Box>
          <Box component='ul' sx={{ m: 0, p: 0, listStyle: 'none', display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
            {facts.checks.map((c) => {
              const s = checkSentence(c, symbol);
              return (
                <Box component='li' key={c.check} sx={{ display: 'flex', gap: ds.space[3] }}>
                  <CheckMark status={c.status} />
                  <Box component='span' sx={{ fontSize: ds.text.body, color: ds.gray[700] }}>
                    <Box component='span' sx={{ fontWeight: ds.weight.medium }}>
                      {s.title}
                    </Box>{' '}
                    <Box component='span' sx={{ color: ds.gray[600] }}>
                      {s.detail}
                    </Box>
                  </Box>
                </Box>
              );
            })}
          </Box>
        </Box>
      )}

      {facts.context && <AroundTheStart c={facts.context} />}

      {canMarkExpected && !done && (
        <Box
          sx={{ display: 'flex', alignItems: 'center', gap: ds.space[3], flexWrap: 'wrap', borderTop: `1px solid ${ds.gray[200]}`, pt: ds.space[4] }}
        >
          <Button tone='primary' size='sm' onClick={() => setOpen(true)} data-testid='spend-anomaly-mark-expected-btn'>
            Mark expected
          </Button>
          <Box component='span' sx={{ fontSize: ds.text.small, color: ds.gray[600] }}>
            Closes the anomaly; the level since {shortDay(facts.start_date)} becomes normal.
          </Box>
        </Box>
      )}

      <Modal
        open={open}
        onClose={() => !saving && setOpen(false)}
        width='sm'
        title='Mark this spend expected'
        subtitle={`${facts.subject}, since ${shortDay(facts.start_date)}`}
        confirmText='Mark expected'
        onConfirm={submit}
        confirmDisabled={!reason.trim() || reason.trim().length > MAX_REASON}
        loader={saving}
      >
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3] }}>
          <Box component='p' sx={{ m: 0, fontSize: ds.text.body, color: ds.gray[700] }}>
            The anomaly closes and its baseline restarts from when it began, so this level reads as normal and a further rise still alerts.
          </Box>
          <Input
            id='spend-anomaly-expected-reason'
            label='Why is this expected?'
            type='textarea'
            minRows={3}
            value={reason}
            onChange={setReason}
            placeholder='For example: new traffic from the rollout on 14 Sep'
            required
            error={reason.trim().length > MAX_REASON ? `At most ${MAX_REASON} characters` : undefined}
          />
        </Box>
      </Modal>
    </Box>
  );
};

export default SpendAnomalyFacts;
