import { useLayoutEffect, useMemo, useRef, useState, type ElementType, type ReactNode } from 'react';
import { useRouter } from 'next/router';
import { Box, Typography } from '@mui/material';
import AccountBalanceWalletOutlinedIcon from '@mui/icons-material/AccountBalanceWalletOutlined';
import SavingsOutlinedIcon from '@mui/icons-material/SavingsOutlined';
import TaskAltOutlinedIcon from '@mui/icons-material/TaskAltOutlined';
import TableRowsOutlinedIcon from '@mui/icons-material/TableRowsOutlined';
import { ds } from '@utils/colors';
import { Card } from '@ui/Card';
import { Stat } from '@ui/Stat';
import { Chip } from '@ui/Chip';
import { Button } from '@ui/Button';
import Link from '@ui/Link';
import { Skeleton } from '@ui/Skeleton';
import { EmptyState } from '@ui/EmptyState';
import FilterDropdown from '@ui/FilterDropdown';
import Chart from '@ui/Chart';
import { List } from '@ui/List';
import { Toggle } from '@ui/Toggle';
import { ProgressBar } from '@ui/ProgressBar';
import CustomTable from '@shared/tables/CustomTable';
import CloudProviderIcon from '@shared/icons/CloudProviderIcon';
import {
  currencySymbolFor,
  daysLeftInMonth,
  formatDataThrough,
  monthNames,
  samePeriodCaption,
  type SpendCurrencyBlock,
  type SpendService,
} from '@api1/spend-windows';
import type { Environment } from '../summary/insights';
import { useSpendData, type Band, type BandStatus, type SpendAccount } from './useSpendData';
import {
  accountTopServices,
  categoryLabel,
  dailySeries,
  lastDayOfPreviousMonth,
  topMovers,
  topSpend,
  type AccountRow,
  type SavingsSummary,
} from './spendModel';

const ENV_CHIPS: { value: Environment; label: string }[] = [
  { value: 'prod', label: 'Production' },
  { value: 'non_prod', label: 'Non-production' },
];

const SEVERITIES = ['Critical', 'High', 'Medium', 'Low', 'Info'];

const CATEGORY_COLOR: Record<string, string> = {
  RightSizing: ds.blue[500],
  InfraUpgrade: ds.purple[500],
  K8sSpotRecommendation: ds.green[500],
};

const TREND_DAYS = 90;

/** "$6,512", "₹4,056.7k": whole units below 100k, thousands above. */
export function formatMoney(value: number, symbol: string): string {
  const sign = value < 0 ? '-' : '';
  const abs = Math.abs(value);
  if (abs >= 100000) return `${sign}${symbol}${(abs / 1000).toLocaleString('en-US', { minimumFractionDigits: 1, maximumFractionDigits: 1 })}k`;
  return `${sign}${symbol}${Math.round(abs).toLocaleString('en-US')}`;
}

const usd = (value: number) => formatMoney(value, '$');

const isK8s = (provider: string) => !['aws', 'amazon', 'azure', 'microsoft', 'gcp', 'google'].includes((provider || '').toLowerCase());

const accountHref = (row: AccountRow) =>
  isK8s(row.provider) ? `/kubernetes/details/${row.accountId}` : `/cloud-account/details/${row.accountId}#summary`;

const queryString = (params: Record<string, string | string[] | undefined>) => {
  const search = new URLSearchParams();
  Object.entries(params).forEach(([key, value]) => {
    if (value === undefined) return;
    (Array.isArray(value) ? value : [value]).forEach((v) => search.append(key, v));
  });
  return search.toString();
};

// ─── Building blocks ───────────────────────────────────────────────────────

const SectionIcon = ({ icon: Icon }: { icon: ElementType }) => (
  <Box
    sx={{
      width: 28,
      height: 28,
      borderRadius: ds.radius.md,
      backgroundColor: ds.gray[100],
      color: ds.gray[600],
      display: 'flex',
      alignItems: 'center',
      justifyContent: 'center',
      flexShrink: 0,
    }}
  >
    <Icon sx={{ fontSize: 16 }} />
  </Box>
);

const Caption = ({ children, sx }: { children: ReactNode; sx?: object }) => (
  <Typography component='span' sx={{ fontSize: ds.text.caption, color: ds.gray[500], ...sx }}>
    {children}
  </Typography>
);

const BandHeader = ({ icon, title, subtitle, action }: { icon: ElementType; title: string; subtitle?: string; action?: ReactNode }) => (
  <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
    <SectionIcon icon={icon} />
    <Typography sx={{ fontSize: ds.text.bodyLg, fontWeight: ds.weight.semibold, color: ds.gray[700] }}>{title}</Typography>
    {subtitle && <Caption>{subtitle}</Caption>}
    {action && <Box sx={{ ml: 'auto' }}>{action}</Box>}
  </Box>
);

const BandNotice = ({ status, what, denial, onRetry }: { status: BandStatus; what: string; denial: string; onRetry: () => void }) =>
  status === 'denied' ? (
    <Typography sx={{ fontSize: ds.text.body, color: ds.gray[600] }}>{denial}</Typography>
  ) : (
    <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[3] }}>
      <Typography sx={{ fontSize: ds.text.body, color: ds.red[600] }}>Couldn&apos;t load {what}.</Typography>
      <Button tone='secondary' size='sm' onClick={onRetry} id={`spend-retry-${what.replace(/\s+/g, '-')}`}>
        Retry
      </Button>
    </Box>
  );

const Tile = ({ children, tone, href, id }: { children: ReactNode; tone?: 'success' | 'danger'; href?: string; id?: string }) => {
  const router = useRouter();
  return (
    <Card
      id={id}
      variant={tone ? 'tinted' : 'outlined'}
      tone={tone}
      size='sm'
      interactive={Boolean(href)}
      onClick={href ? () => router.push(href) : undefined}
      sx={{ flex: 1, minWidth: 0 }}
    >
      {children}
    </Card>
  );
};

const TileSkeletons = ({ count }: { count: number }) => (
  <Box sx={{ display: 'flex', gap: ds.space[3] }}>
    {Array.from({ length: count }, (_, i) => (
      <Skeleton.Card key={i} width='100%' lines={2} />
    ))}
  </Box>
);

const MutedValue = ({ children }: { children: ReactNode }) => (
  <Box component='span' sx={{ fontSize: ds.text.title, fontWeight: ds.weight.medium, color: ds.gray[500] }}>
    {children}
  </Box>
);

const PerMonth = ({ value, color }: { value: number; color?: string }) => (
  <Box component='span' sx={{ color }}>
    {usd(value)}
    <Box component='span' sx={{ fontSize: ds.text.body, fontWeight: ds.weight.regular, ml: ds.space[1] }}>
      /mo
    </Box>
  </Box>
);

// ─── Spend ─────────────────────────────────────────────────────────────────

// A cluster's spend is node cost, stored with no service tag.
const serviceLabel = (service: SpendService, accounts: Record<string, SpendAccount>) =>
  service.service === 'Untagged' && isK8s(accounts[service.accountId]?.cloud_provider || '') ? 'Node cost' : service.service;

const ServiceRow = ({ label, account, value }: { label: string; account?: string; value: ReactNode }) => (
  <Box sx={{ display: 'flex', alignItems: 'baseline', gap: ds.space[2], py: ds.space[1] }}>
    <Box
      sx={{ minWidth: 0, flex: 1, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', fontSize: ds.text.body, color: ds.gray[700] }}
    >
      {label}
      {account && <Caption> · {account}</Caption>}
    </Box>
    {value}
  </Box>
);

const SharePct = ({ pct }: { pct: number | null }) =>
  pct === null ? null : <Caption sx={{ ml: ds.space[1] }}>{pct < 1 ? '<1' : Math.round(pct)}%</Caption>;

type ServicesView = 'changes' | 'spend';

const SERVICES_VIEWS: { value: ServicesView; label: string }[] = [
  { value: 'changes', label: 'Biggest changes' },
  { value: 'spend', label: 'Top spend' },
];

const ServicesCard = ({
  block,
  services,
  accounts,
  onRetry,
}: {
  block: SpendCurrencyBlock;
  services: Band<SpendService[]>;
  accounts: Record<string, SpendAccount>;
  onRetry: () => void;
}) => {
  const months = monthNames();
  const [view, setView] = useState<ServicesView>('changes');
  const rows = useMemo(
    () => (services.data ? (view === 'changes' ? topMovers : topSpend)(services.data, block.currency) : []),
    [services.data, block.currency, view]
  );
  const caption = !block.dataThrough
    ? null
    : view === 'changes'
    ? samePeriodCaption(block.dataThrough, block.firstDataThrough || block.dataThrough)
    : `1–${formatDataThrough(block.dataThrough)} · share of its account`;
  const accountName = (id: string) => accounts[id]?.account_name || id;

  return (
    <Card id={`spend-services-${block.currency}`} variant='outlined' size='sm' sx={{ gridColumn: { xs: '1 / -1', lg: 'auto' }, minWidth: 0 }}>
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1], mb: ds.space[2] }}>
        <Toggle
          id={`spend-services-view-${block.currency}`}
          size='sm'
          options={SERVICES_VIEWS}
          activeValue={view}
          onChange={(value) => setView(value as ServicesView)}
        />
        {caption && <Caption>{caption}</Caption>}
      </Box>
      {services.status === 'loading' && <Skeleton.Card width='100%' lines={5} />}
      {(services.status === 'error' || services.status === 'denied') && (
        <BandNotice status={services.status} what='services' denial='Services need the Spend permission.' onRetry={onRetry} />
      )}
      {services.status === 'ok' && (
        <List
          items={rows}
          bordered={false}
          divider='between'
          keyFor={(r) => `${view}|${r.accountId}|${r.service}`}
          empty={
            <Caption>
              {!block.dataThrough ? `No ${months.current} data yet` : view === 'changes' ? 'No service changed' : 'No spend this month'}
            </Caption>
          }
          renderItem={(r) =>
            view === 'changes' ? (
              <ServiceRow
                label={serviceLabel(r, accounts)}
                account={accountName(r.accountId)}
                value={
                  <Box sx={{ ...num, color: r.change > 0 ? ds.red[600] : ds.green[600] }}>
                    {r.change > 0 ? '+' : ''}
                    {formatMoney(r.change, block.currencySymbol)}
                  </Box>
                }
              />
            ) : (
              <ServiceRow
                label={serviceLabel(r, accounts)}
                account={accountName(r.accountId)}
                value={
                  <Box sx={num}>
                    {formatMoney(r.mtdSpend, block.currencySymbol)}
                    <SharePct pct={r.shareOfAccountPct} />
                  </Box>
                }
              />
            )
          }
        />
      )}
    </Card>
  );
};

const CurrencyBlock = ({
  block,
  latest,
  trend,
  services,
  accounts,
  onRetry,
}: {
  block: SpendCurrencyBlock;
  latest: string | null;
  trend: Band<any>;
  services: Band<SpendService[]>;
  accounts: Record<string, SpendAccount>;
  onRetry: () => void;
}) => {
  const months = monthNames();
  const symbol = block.currencySymbol;
  const money = (v: number) => formatMoney(v, symbol);
  const lagging = block.dataThrough && latest && block.dataThrough < latest;
  const sameDay = block.dataThrough && block.firstDataThrough === block.dataThrough;
  const series = useMemo(
    () => (trend.data ? dailySeries(trend.data, block.currency, block.dataThrough || lastDayOfPreviousMonth(), TREND_DAYS) : null),
    [trend.data, block.currency, block.dataThrough]
  );

  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
      <Typography
        sx={{ fontSize: ds.text.caption, fontWeight: ds.weight.semibold, color: ds.gray[600], textTransform: 'uppercase', letterSpacing: '0.04em' }}
      >
        {block.currency} · {block.accountIds.length} account{block.accountIds.length === 1 ? '' : 's'}
        {lagging ? ` · through ${formatDataThrough(block.dataThrough as string)}` : ''}
      </Typography>
      <Box
        sx={{
          display: 'grid',
          gridTemplateColumns: { xs: 'minmax(260px, 1fr) 2fr', lg: 'minmax(240px, 1fr) 2fr minmax(260px, 1.1fr)' },
          gap: ds.space[4],
        }}
      >
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3] }}>
          <Tile>
            <Stat
              label='Spend this month'
              value={block.dataThrough ? money(block.mtd) : <MutedValue>No {months.current} data yet</MutedValue>}
              delta={
                block.dataThrough && block.mtdChange !== null
                  ? {
                      value: `${Math.abs(block.mtdChange)}%`,
                      direction: block.mtdChange > 0 ? 'up' : block.mtdChange < 0 ? 'down' : 'flat',
                      tone: block.mtdChange > 0 ? 'waste' : 'savings',
                      period: `${samePeriodCaption(block.dataThrough, block.firstDataThrough || block.dataThrough)} (${money(block.lmSamePeriod)})`,
                    }
                  : undefined
              }
              sub={!block.dataThrough ? <Caption>1 {months.current.slice(0, 3)} counts once its billing is final</Caption> : undefined}
            />
          </Tile>
          <Tile>
            <Stat
              label='Projected month end'
              value={block.projected !== null ? money(block.projected) : <MutedValue>—</MutedValue>}
              sub={
                <Caption>
                  {block.projected === null
                    ? 'needs one complete day'
                    : sameDay && block.runRateDaily !== null
                    ? `at ${money(block.runRateDaily)}/day for the ${daysLeftInMonth(block.dataThrough as string)} days left`
                    : 'at the current daily rate'}
                </Caption>
              }
            />
          </Tile>
          <Tile>
            <Stat label='Last month' value={money(block.lastMonth)} sub={<Caption>{months.last}, closed</Caption>} />
          </Tile>
        </Box>
        <Card variant='outlined' size='sm'>
          <Box sx={{ display: 'flex', justifyContent: 'space-between', mb: ds.space[2] }}>
            <Typography sx={{ fontSize: ds.text.small, fontWeight: ds.weight.medium, color: ds.gray[600] }}>
              Daily spend · last {TREND_DAYS} days
            </Typography>
            <Caption sx={{ fontWeight: ds.weight.semibold }}>{block.currency}</Caption>
          </Box>
          {trend.status === 'loading' && <Skeleton shape='rect' width='100%' height={240} />}
          {(trend.status === 'error' || trend.status === 'denied') && (
            <BandNotice status={trend.status} what='the trend' denial='The trend needs the Spend permission.' onRetry={onRetry} />
          )}
          {trend.status === 'ok' && series && (
            <Chart.TimeSeries
              id={`spend-trend-${block.currency}`}
              shape='area'
              height={240}
              showLegend={false}
              labels={series.labels.map(formatDataThrough)}
              series={[{ key: block.currency, data: series.values }]}
              format={money}
              compactFormat={money}
            />
          )}
        </Card>
        <ServicesCard block={block} services={services} accounts={accounts} onRetry={onRetry} />
      </Box>
    </Box>
  );
};

const SpendBand = ({
  spend,
  trend,
  services,
  accounts,
  latest,
  onRetry,
}: {
  spend: Band<SpendCurrencyBlock[]>;
  trend: Band<any>;
  services: Band<SpendService[]>;
  accounts: Record<string, SpendAccount>;
  latest: string | null;
  onRetry: () => void;
}) => {
  const router = useRouter();
  const empty = spend.status === 'ok' && (spend.data || []).length === 0;
  return (
    <Card
      id='spend-band'
      variant='outlined'
      size='md'
      header={
        <BandHeader
          icon={AccountBalanceWalletOutlinedIcon}
          title='Spend'
          subtitle={empty || spend.status === 'denied' ? undefined : 'after discounts, before credits · billing currency'}
        />
      }
    >
      {spend.status === 'loading' && <TileSkeletons count={3} />}
      {(spend.status === 'error' || spend.status === 'denied') && (
        <BandNotice
          status={spend.status}
          what='spend'
          denial='Spend needs the Spend permission. A tenant admin can grant it under Admin → Roles.'
          onRetry={onRetry}
        />
      )}
      {empty && (
        <EmptyState
          id='spend-empty'
          size='inline'
          title='No billing data yet'
          description="Connect a cost and usage export for an AWS, Azure or GCP account, or install the agent's cost collector on a cluster."
          action={{ label: 'Set up billing', onClick: () => router.push('/accounts/account-form'), id: 'spend-setup-billing' }}
        />
      )}
      {spend.status === 'ok' && !empty && (
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[5] }}>
          {(spend.data || []).map((block) => (
            <CurrencyBlock
              key={block.currency}
              block={block}
              latest={latest}
              trend={trend}
              services={services}
              accounts={accounts}
              onRetry={onRetry}
            />
          ))}
        </Box>
      )}
    </Card>
  );
};

// ─── Savings and results ───────────────────────────────────────────────────

const CategoryBar = ({ savings }: { savings: SavingsSummary }) => {
  const parts = savings.byCategory.filter((c) => c.dollars > 0);
  if (parts.length === 0 || savings.open <= 0) return null;
  return (
    <Box sx={{ mt: ds.space[2] }}>
      <Box sx={{ display: 'flex', height: 8, borderRadius: ds.radius.pill, overflow: 'hidden', backgroundColor: ds.gray[100] }}>
        {parts.map((c) => (
          <Box key={c.category} sx={{ width: `${(c.dollars / savings.open) * 100}%`, backgroundColor: CATEGORY_COLOR[c.category] || ds.gray[400] }} />
        ))}
      </Box>
      <Box sx={{ display: 'flex', flexWrap: 'wrap', columnGap: ds.space[3], rowGap: ds.space[1], mt: ds.space[2] }}>
        {parts.map((c) => (
          <Box key={c.category} sx={{ display: 'flex', alignItems: 'center', gap: ds.space[1] }}>
            <Box sx={{ width: 8, height: 8, borderRadius: ds.radius.sm, backgroundColor: CATEGORY_COLOR[c.category] || ds.gray[400] }} />
            <Caption sx={{ color: ds.gray[600] }}>
              {categoryLabel(c.category)} {usd(c.dollars)}
            </Caption>
          </Box>
        ))}
      </Box>
    </Box>
  );
};

const SavingsBand = ({
  savings,
  costHref,
  onRetry,
}: {
  savings: Band<SavingsSummary>;
  costHref: (safety?: string[]) => string;
  onRetry: () => void;
}) => {
  const s = savings.data;
  return (
    <Card
      id='spend-savings-band'
      variant='outlined'
      size='md'
      header={
        <BandHeader
          icon={SavingsOutlinedIcon}
          title='Savings opportunity'
          subtitle='USD per month · de-duplicated'
          action={
            savings.status === 'ok' ? (
              <Link href={costHref()} secondaryText>
                View in Cost →
              </Link>
            ) : undefined
          }
        />
      }
    >
      {savings.status === 'loading' && <TileSkeletons count={3} />}
      {(savings.status === 'error' || savings.status === 'denied') && (
        <BandNotice status={savings.status} what='savings' denial='Savings need the Recommendations permission.' onRetry={onRetry} />
      )}
      {savings.status === 'ok' && s && (
        <Box sx={{ display: 'flex', gap: ds.space[3], flexWrap: 'wrap' }}>
          <Tile id='spend-tile-open'>
            <Stat label='Open savings' value={<PerMonth value={s.open} />} sub={<CategoryBar savings={s} />} />
          </Tile>
          <Tile tone='success' href={costHref(['safe'])} id='spend-tile-safe'>
            <Stat
              label='Safe to apply now'
              value={<PerMonth value={s.safe.dollars} color={ds.green[700]} />}
              sub={
                <Caption sx={{ color: ds.gray[600] }}>
                  {s.safe.count.toLocaleString('en-US')} finding{s.safe.count === 1 ? '' : 's'} with no production dependents
                  {s.notAssessedPct > 0 ? ` · ${s.notAssessedPct}% of savings not assessed yet` : ''}
                </Caption>
              }
            />
          </Tile>
          <Tile href={costHref(['review', 'risky'])} id='spend-tile-review'>
            <Stat
              label='Needs review'
              value={<PerMonth value={s.review.dollars} />}
              sub={<Caption sx={{ color: ds.gray[600] }}>dependents found in the blast radius</Caption>}
            />
          </Tile>
        </Box>
      )}
    </Card>
  );
};

const ResultsBand = ({
  results,
  resolutionsHref,
  onRetry,
}: {
  results: Band<Record<string, { count: number; savings: number }>>;
  resolutionsHref: (status?: string) => string;
  onRetry: () => void;
}) => {
  const r = results.data || {};
  const count = (status: string) => (r[status]?.count || 0).toLocaleString('en-US');
  return (
    <Card
      id='spend-results-band'
      variant='outlined'
      size='md'
      header={
        <BandHeader
          icon={TaskAltOutlinedIcon}
          title='Results'
          subtitle='all time'
          action={
            results.status === 'ok' ? (
              <Link href={resolutionsHref()} secondaryText>
                View in Resolutions →
              </Link>
            ) : undefined
          }
        />
      }
    >
      {results.status === 'loading' && <TileSkeletons count={3} />}
      {(results.status === 'error' || results.status === 'denied') && (
        <BandNotice status={results.status} what='results' denial='Results need the Recommendations permission.' onRetry={onRetry} />
      )}
      {results.status === 'ok' && (
        <Box sx={{ display: 'flex', gap: ds.space[3], flexWrap: 'wrap' }}>
          <Tile tone='success' href={resolutionsHref('Success')} id='spend-tile-resolved'>
            <Stat
              label='Resolved'
              value={<Box sx={{ color: ds.green[700] }}>{count('Success')}</Box>}
              sub={<Caption>{usd(r.Success?.savings || 0)}/mo estimated</Caption>}
            />
          </Tile>
          <Tile href={resolutionsHref('InProgress')} id='spend-tile-in-progress'>
            <Stat label='In progress' value={count('InProgress')} sub={<Caption>being applied</Caption>} />
          </Tile>
          <Tile tone='danger' href={resolutionsHref('Failed')} id='spend-tile-failed'>
            <Stat label='Failed' value={<Box sx={{ color: ds.red[600] }}>{count('Failed')}</Box>} sub={<Caption>view failed attempts →</Caption>} />
          </Tile>
        </Box>
      )}
    </Card>
  );
};

// ─── By account ────────────────────────────────────────────────────────────

const num = { fontVariantNumeric: 'tabular-nums', fontSize: ds.text.body, color: ds.gray[700] } as const;

const ChangeCell = ({ pct }: { pct: number | null }) => {
  if (pct === null) return <Box sx={{ ...num, color: ds.gray[400] }}>—</Box>;
  const up = pct > 0;
  return (
    <Box sx={{ ...num, color: up ? ds.red[600] : ds.green[600] }}>
      {up ? '▲' : pct < 0 ? '▼' : ''} {Math.abs(pct).toFixed(1)}%
    </Box>
  );
};

// Used where the account table's columns cannot be measured (tests, first paint).
const SERVICES_GRID_FALLBACK = 'minmax(180px, 2fr) 120px 160px minmax(160px, 1fr)';

interface ColumnEdge {
  right: number;
  padRight: number;
}

/**
 * The right edges of the account table's columns, relative to `ref`, so an
 * expanded row's services sit under the account's own columns. Null until the
 * table has been laid out.
 */
function useTableColumnEdges(ref: React.RefObject<HTMLElement>): ColumnEdge[] | null {
  const [edges, setEdges] = useState<ColumnEdge[] | null>(null);
  useLayoutEffect(() => {
    const el = ref.current;
    const table = el?.closest('table');
    if (!el || !table) return;
    const measure = () => {
      const base = el.getBoundingClientRect().left;
      // This table's own header row only, never a table nested in a row.
      const cells = Array.from(table.tHead?.rows[0]?.cells ?? []);
      const measured = cells.map((th) => ({
        right: th.getBoundingClientRect().right - base,
        padRight: parseFloat(getComputedStyle(th).paddingRight) || 0,
      }));
      const next = measured.length >= 7 && measured[0].right > 0 ? measured : null;
      // An unchanged measurement keeps the state, so a resize never re-renders for nothing.
      setEdges((prev) =>
        prev && next && prev.length === next.length && prev.every((e, i) => e.right === next[i].right && e.padRight === next[i].padRight)
          ? prev
          : next
      );
    };
    measure();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(measure);
    observer.observe(table);
    return () => observer.disconnect();
  }, [ref]);
  return edges;
}

/** An expanded account row: its top services by spend this month, highest first, under the account's columns. */
const AccountServices = ({
  row,
  services,
  spendStatus,
  onRetry,
}: {
  row: AccountRow;
  services: Band<SpendService[]>;
  spendStatus: BandStatus;
  onRetry: () => void;
}) => {
  const ref = useRef<HTMLDivElement>(null);
  const edges = useTableColumnEdges(ref);
  const body = () => {
    if (isK8s(row.provider)) return <Caption>A cluster&apos;s spend is node cost, with no service breakdown.</Caption>;
    if (services.status === 'loading' || spendStatus === 'loading') return <Skeleton.Card width='100%' lines={3} />;
    if (spendStatus === 'error' || spendStatus === 'denied') {
      return <BandNotice status={spendStatus} what='spend' denial='Spend needs the Spend permission.' onRetry={onRetry} />;
    }
    if (services.status === 'error' || services.status === 'denied') {
      return <BandNotice status={services.status} what='services' denial='Services need the Spend permission.' onRetry={onRetry} />;
    }
    const top = row.spend ? accountTopServices(services.data || [], row.accountId, row.spend.currency) : [];
    if (!row.spend || top.length === 0) return <Caption>No spend this month.</Caption>;
    const symbol = currencySymbolFor(row.spend.currency);
    const covered = top.reduce((sum, s) => sum + (s.shareOfAccountPct || 0), 0);

    // Service under Account, spend under Spend this month, change under the
    // change column, and the share across the remaining columns.
    const aligned = edges && edges.length >= 7;
    const grid = {
      display: 'grid',
      alignItems: 'center',
      gridTemplateColumns: aligned
        ? [edges[0].right, edges[1].right - edges[0].right, edges[2].right - edges[1].right, edges[6].right - edges[2].right]
            .map((w) => `${Math.max(w, 0)}px`)
            .join(' ')
        : SERVICES_GRID_FALLBACK,
    };
    const rightCell = (i: number) => ({ textAlign: 'right' as const, pr: aligned ? `${edges[i].padRight}px` : ds.space[4] });
    const shareCell = { pl: aligned ? `${edges[3].padRight}px` : ds.space[4], pr: aligned ? `${edges[6].padRight}px` : 0 };
    const headerCell = { fontSize: ds.text.caption, fontWeight: ds.weight.medium, color: ds.gray[500] };

    return (
      <>
        <Box sx={{ ...grid, pb: ds.space[1], borderBottom: `1px solid ${ds.gray[200]}` }}>
          <Box sx={headerCell}>Top services this month</Box>
          <Box sx={{ ...headerCell, ...rightCell(1) }}>Spend</Box>
          <Box sx={{ ...headerCell, ...rightCell(2) }}>
            Change {row.spend.dataThrough ? samePeriodCaption(row.spend.dataThrough) : 'vs the same days last month'}
          </Box>
          <Box sx={{ ...headerCell, ...shareCell }}>Share of account</Box>
        </Box>
        {top.map((s) => (
          <Box key={s.service} sx={{ ...grid, py: ds.space[1], borderBottom: `1px solid ${ds.gray[100]}` }}>
            <Box
              sx={{ minWidth: 0, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', fontSize: ds.text.body, color: ds.gray[700] }}
            >
              {s.service}
            </Box>
            <Box sx={{ ...num, ...rightCell(1) }}>{formatMoney(s.mtdSpend, symbol)}</Box>
            <Box sx={{ ...num, ...rightCell(2), color: s.change > 0 ? ds.red[600] : s.change < 0 ? ds.green[600] : ds.gray[500] }}>
              {s.change > 0 ? '+' : ''}
              {formatMoney(s.change, symbol)}
            </Box>
            <Box sx={{ ...shareCell, display: 'flex', alignItems: 'center', gap: ds.space[3] }}>
              <Box sx={{ flex: 1 }}>
                <ProgressBar value={Math.max(0, Math.min(100, s.shareOfAccountPct || 0))} size='sm' tone='info' />
              </Box>
              <Caption sx={{ minWidth: 32, textAlign: 'right' }}>
                {s.shareOfAccountPct !== null && s.shareOfAccountPct < 1 ? '<1' : Math.round(s.shareOfAccountPct || 0)}%
              </Caption>
            </Box>
          </Box>
        ))}
        <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[3], pt: ds.space[2] }}>
          <Caption>
            Top {top.length} services · {Math.round(covered)}% of {row.name}&apos;s spend this month
          </Caption>
          <Link href={accountHref(row)}>Open account →</Link>
        </Box>
      </>
    );
  };
  return (
    <Box ref={ref} id={`spend-account-services-${row.accountId}`}>
      {body()}
    </Box>
  );
};

const AccountsBand = ({
  rows,
  services,
  accountsStatus,
  spendStatus,
  savingsStatus,
  onRetry,
}: {
  rows: AccountRow[];
  services: Band<SpendService[]>;
  accountsStatus: BandStatus;
  spendStatus: BandStatus;
  savingsStatus: BandStatus;
  onRetry: () => void;
}) => {
  const byId = useMemo(() => Object.fromEntries(rows.map((r) => [r.accountId, r])), [rows]);
  const spendCell = (render: (row: AccountRow) => ReactNode, row: AccountRow) => {
    if (spendStatus === 'loading') return <Skeleton shape='text' size='text' width={60} />;
    if (spendStatus !== 'ok' || !row.spend) return <Box sx={{ ...num, color: ds.gray[400] }}>—</Box>;
    return render(row);
  };
  const savingsCell = (value: number, row: AccountRow, money = true) => {
    if (savingsStatus === 'loading') return <Skeleton shape='text' size='text' width={60} />;
    if (savingsStatus !== 'ok') return <Box sx={{ ...num, color: ds.gray[400] }}>—</Box>;
    if (!value) return <Box sx={{ ...num, color: ds.gray[400] }}>—</Box>;
    if (!money)
      return (
        <Chip size='2xs' tone='critical'>
          {value.toLocaleString('en-US')}
        </Chip>
      );
    return (
      <Link href={`/optimise?${queryString({ severity: SEVERITIES, account: row.accountId })}#cost`} onClick={(e) => e.stopPropagation()}>
        <Box component='span' sx={num}>
          {usd(value)}/mo
        </Box>
      </Link>
    );
  };

  const headers = [
    { name: 'Account', width: '28%' },
    { name: 'Spend this month', align: 'right' },
    { name: 'vs same days last month', align: 'right' },
    { name: 'Open savings', align: 'right' },
    { name: 'Safe to apply', align: 'right' },
    { name: 'Critical', align: 'right' },
    { name: 'Data through' },
  ];
  const tableData = rows.map((row) => [
    {
      drilldownQuery: { accountId: row.accountId },
      component: (
        <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
          <CloudProviderIcon cloud_provider={row.provider} width='16px' height='16px' />
          <Link href={accountHref(row)} onClick={(e) => e.stopPropagation()}>
            {row.name}
          </Link>
        </Box>
      ),
    },
    { component: spendCell((r) => <Box sx={num}>{formatMoney(r.spend!.mtdSpend, currencySymbolFor(r.spend!.currency))}</Box>, row) },
    { component: spendCell((r) => <ChangeCell pct={r.spend!.changeVsSamePeriodPct} />, row) },
    { component: savingsCell(row.openSavings, row) },
    { component: savingsCell(row.safeSavings, row) },
    { component: savingsCell(row.critical, row, false) },
    {
      component: spendCell(
        (r) => <Box sx={{ ...num, color: ds.gray[600] }}>{r.spend!.dataThrough ? formatDataThrough(r.spend!.dataThrough) : '—'}</Box>,
        row
      ),
    },
  ]);

  return (
    <Card
      id='spend-accounts-band'
      variant='outlined'
      size='md'
      header={
        <BandHeader
          icon={TableRowsOutlinedIcon}
          title='By account'
          subtitle="sorted by open savings · spend in each account's own currency · expand a row for its top services"
        />
      }
    >
      {accountsStatus === 'loading' && <Skeleton.TableRow columns={headers.length} />}
      {(accountsStatus === 'error' || accountsStatus === 'denied') && (
        <BandNotice status={accountsStatus} what='accounts' denial='Accounts need read access.' onRetry={onRetry} />
      )}
      {accountsStatus === 'ok' && rows.length === 0 && <Caption>No accounts in this scope.</Caption>}
      {accountsStatus === 'ok' && rows.length > 0 && (
        <CustomTable
          id='spend-accounts-table'
          headers={headers}
          tableData={tableData}
          expandable={{
            tabs: [
              {
                text: 'Top services',
                componentFn: (_: unknown, query: { accountId?: string }) =>
                  query.accountId && byId[query.accountId] ? (
                    <AccountServices row={byId[query.accountId]} services={services} spendStatus={spendStatus} onRetry={onRetry} />
                  ) : null,
              },
            ],
          }}
        />
      )}
    </Card>
  );
};

// ─── Page ──────────────────────────────────────────────────────────────────

const SpendView = () => {
  const [accountFilter, setAccountFilter] = useState<string | null>(null);
  const [envFilter, setEnvFilter] = useState<Environment | null>(null);
  const data = useSpendData(accountFilter, envFilter);
  const accountMap = data.accounts.data || {};

  const accountOptions = useMemo(
    () =>
      Object.entries(accountMap)
        .map(([id, a]) => ({ value: id, label: a.account_name, group: a.cloud_provider || 'Other' }))
        .sort((a, b) => a.label.localeCompare(b.label)),
    [accountMap]
  );

  const blocks = data.spend.data || [];
  const latest = blocks.reduce<string | null>((max, b) => (b.dataThrough && (!max || b.dataThrough > max) ? b.dataThrough : max), null);
  const lagging = blocks.filter((b) => b.dataThrough && latest && b.dataThrough < latest);

  const scopeAccounts = data.filtered ? data.scopedIds : undefined;
  const costHref = (safety?: string[]) => `/optimise?${queryString({ severity: SEVERITIES, safety, account: scopeAccounts })}#cost`;
  const resolutionsHref = (status?: string) => `/optimise?${queryString({ status, accountId: scopeAccounts })}#resolutions`;

  return (
    <Box id='spend-view' sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4], pt: ds.space[4], pb: ds.space[7] }}>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[5], flexWrap: 'wrap' }}>
        <FilterDropdown
          id='spend-account-filter'
          label='Account'
          placeholder='All accounts'
          sx={{ minWidth: 260 }}
          grouped
          groupIcon={(provider: string) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />}
          options={accountOptions}
          value={accountOptions.find((opt) => opt.value === accountFilter) ?? null}
          onSelect={(_: unknown, opt: { value: string } | null) => setAccountFilter(opt?.value || null)}
        />
        <Box id='spend-filter-env' sx={{ display: 'flex', alignItems: 'center', gap: ds.space[1] }}>
          <Caption sx={{ fontWeight: ds.weight.medium }}>Environment</Caption>
          <Chip size='sm' pressed={envFilter === null} onClick={() => setEnvFilter(null)}>
            All
          </Chip>
          {ENV_CHIPS.map(({ value, label }) => (
            <Chip key={value} size='sm' pressed={envFilter === value} onClick={() => setEnvFilter(envFilter === value ? null : value)}>
              {label}
            </Chip>
          ))}
        </Box>
        {latest && (
          <Box id='spend-data-through' sx={{ ml: 'auto', display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
            <Box sx={{ width: 8, height: 8, borderRadius: ds.radius.pill, backgroundColor: ds.green[500] }} />
            <Caption sx={{ color: ds.gray[600] }}>
              Data through {formatDataThrough(latest)} (UTC)
              {lagging.map((b) => ` · ${b.currency} accounts through ${formatDataThrough(b.dataThrough as string)}`).join('')} · the newest billing
              day is left out until it is final
            </Caption>
          </Box>
        )}
      </Box>

      {data.accounts.status === 'ok' && data.filtered && data.scopedIds.length === 0 ? (
        <EmptyState id='spend-scope-empty' size='inline' title='No accounts match these filters' description='Pick another account or environment.' />
      ) : (
        <>
          <SpendBand spend={data.spend} trend={data.trend} services={data.services} accounts={accountMap} latest={latest} onRetry={data.retrySpend} />

          <Box sx={{ display: 'grid', gridTemplateColumns: 'minmax(0, 1.15fr) minmax(0, 1fr)', gap: ds.space[4] }}>
            <SavingsBand savings={data.savings} costHref={costHref} onRetry={data.retrySavings} />
            <ResultsBand results={data.results} resolutionsHref={resolutionsHref} onRetry={data.retryResults} />
          </Box>

          <AccountsBand
            rows={data.accountRows}
            services={data.services}
            accountsStatus={data.accounts.status}
            spendStatus={data.spendRowsStatus}
            savingsStatus={data.savingsRowsStatus}
            onRetry={data.retrySpend}
          />
        </>
      )}
    </Box>
  );
};

export default SpendView;
