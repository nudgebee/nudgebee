import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from 'react';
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
import SearchInput from '@ui/SearchInput';
import Chart from '@ui/Chart';
import { List } from '@ui/List';
import { Toggle } from '@ui/Toggle';
import { ProgressBar } from '@ui/ProgressBar';
import Tooltip from '@ui/Tooltip';
import CustomTable from '@shared/tables/CustomTable';

import CloudProviderIcon from '@shared/icons/CloudProviderIcon';
import {
  currencySymbolFor,
  daysLeftInMonth,
  formatDataThrough,
  monthLabel,
  previousMonths,
  samePeriodCaption,
  type SpendCurrencyBlock,
  type SpendService,
  type SpendWindow,
} from '@api1/spend-windows';
import type { SpendAnomalyMarker } from '@api1/spend-anomaly';
import type { Environment } from '../summary/insights';
import { useSpendData, type Band, type BandStatus, type SpendAccount } from './useSpendData';

import { SpendMonthContext, spendMonth, useSpendMonth } from './spendMonth';
import { BandHeader, BandNotice, Caption, MutedValue, Tile, isK8s, num } from './spendParts';
import { AllocationView, type SpendTagFilter } from './TagsView';
import { tagKeyLabel } from './allocationModel';

import {
  accountsWithAnomaly,
  accountTopServices,
  anomalyHref,
  buildTableBlocks,
  categoryLabel,
  dailySeries,
  flaggedOutsideTop,
  formatChangePct,
  formatMoney,
  lastDayOfPreviousMonth,
  matchesSearch,
  serviceLabel,
  sortTableRows,
  topMovers,
  topSpend,
  type AccountAnomalies,
  type AccountRow,
  type SavingsSummary,
  type TableBlock,
  type TableRow,
  type TableSortKey,
} from './spendModel';
import { localDay } from '@utils/localTime';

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

export { formatMoney };

const usd = (value: number) => formatMoney(value, '$');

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

const TileSkeletons = ({ count }: { count: number }) => (
  <Box sx={{ display: 'flex', gap: ds.space[3] }}>
    {Array.from({ length: count }, (_, i) => (
      <Skeleton.Card key={i} width='100%' lines={2} />
    ))}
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

const serviceName = (service: SpendService, accounts: Record<string, SpendAccount>) =>
  serviceLabel(service.service, accounts[service.accountId]?.cloud_provider || '');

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
  const month = useSpendMonth();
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
              {!block.dataThrough ? month.label.noData : view === 'changes' ? 'No service changed' : `No spend ${month.label.phrase}`}
            </Caption>
          }
          renderItem={(r) =>
            view === 'changes' ? (
              <ServiceRow
                label={serviceName(r, accounts)}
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
                label={serviceName(r, accounts)}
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
  const month = useSpendMonth();
  const symbol = block.currencySymbol;
  const money = (v: number) => formatMoney(v, symbol);
  const lagging = block.dataThrough && latest && block.dataThrough < latest;
  const sameDay = block.dataThrough && block.firstDataThrough === block.dataThrough;
  const series = useMemo(
    () => (trend.data ? dailySeries(trend.data, block.currency, block.dataThrough || month.lastDay || lastDayOfPreviousMonth(), TREND_DAYS) : null),
    [trend.data, block.currency, block.dataThrough, month.lastDay]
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
              label={month.label.spendTitle}
              value={block.dataThrough ? money(block.mtd) : <MutedValue>{month.label.noData}</MutedValue>}
              delta={
                block.dataThrough && block.mtdChange !== null
                  ? {
                      value: formatChangePct(block.mtdChange, String),
                      direction: block.mtdChange > 0 ? 'up' : block.mtdChange < 0 ? 'down' : 'flat',
                      tone: block.mtdChange > 0 ? 'waste' : 'savings',
                      period: `${samePeriodCaption(block.dataThrough, block.firstDataThrough || block.dataThrough)} (${money(block.lmSamePeriod)})`,
                    }
                  : undefined
              }
              sub={!block.dataThrough && !month.closed ? <Caption>1 {month.name.slice(0, 3)} counts once its billing is final</Caption> : undefined}
            />
          </Tile>
          {/* A closed month has nothing left to project. */}
          {!month.closed && (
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
          )}
          <Tile>
            <Stat label={month.label.previousColumn} value={money(block.lastMonth)} sub={<Caption>{month.previousName}, closed</Caption>} />
          </Tile>
        </Box>
        <Card variant='outlined' size='sm'>
          <Box sx={{ display: 'flex', justifyContent: 'space-between', mb: ds.space[2] }}>
            <Typography sx={{ fontSize: ds.text.small, fontWeight: ds.weight.medium, color: ds.gray[600] }}>
              Daily spend · {month.lastDay ? `${TREND_DAYS} days to ${formatDataThrough(month.lastDay)}` : `last ${TREND_DAYS} days`}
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

export type SpendLayout = 'cards' | 'table' | 'tags';

const LAYOUTS: { value: SpendLayout; label: string }[] = [
  { value: 'cards', label: 'Cards' },
  { value: 'table', label: 'Table' },
  { value: 'tags', label: 'Tags' },
];

const LayoutToggle = ({ value, onChange }: { value: SpendLayout; onChange: (next: SpendLayout) => void }) => (
  <Toggle id='spend-layout-toggle' size='sm' options={LAYOUTS} activeValue={value} onChange={(next) => onChange(next as SpendLayout)} />
);

const SpendBand = ({
  spend,
  trend,
  services,
  accounts,
  latest,
  action,
  onRetry,
}: {
  spend: Band<SpendCurrencyBlock[]>;
  trend: Band<any>;
  services: Band<SpendService[]>;
  accounts: Record<string, SpendAccount>;
  latest: string | null;
  action?: ReactNode;
  onRetry: () => void;
}) => {
  const router = useRouter();
  const month = useSpendMonth();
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
          action={action}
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
      {empty && month.closed && <EmptyState id='spend-empty-month' size='inline' title={month.label.noData} description='Pick a later month.' />}
      {empty && !month.closed && (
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
  const month = useSpendMonth();
  return (
    <Card
      id='spend-savings-band'
      variant='outlined'
      size='md'
      header={
        <BandHeader
          icon={SavingsOutlinedIcon}
          title='Savings opportunity'
          subtitle={`${month.closed ? 'open now · ' : ''}USD per month · de-duplicated`}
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

const ChangeCell = ({ pct }: { pct: number | null }) => {
  if (pct === null) return <Box sx={{ ...num, color: ds.gray[400] }}>—</Box>;
  const up = pct > 0;
  return (
    <Box sx={{ ...num, color: up ? ds.red[600] : ds.green[600] }}>
      {up ? '▲' : pct < 0 ? '▼' : ''} {formatChangePct(pct)}
    </Box>
  );
};

// ─── Spend anomalies ───────────────────────────────────────────────────────

/** The spend anomalies the page marks, and the flagged services outside each account's top list. */
interface Anomalies {
  byAccount: Record<string, AccountAnomalies>;
  flaggedServices: SpendService[];
}

const NO_ANOMALIES: Anomalies = { byAccount: {}, flaggedServices: [] };

const sinceDay = (m: SpendAnomalyMarker) => (m.startDate ? formatDataThrough(m.startDate.slice(0, 10)) : null);

// " on 27 Oct: moved to the new cluster"
const expectedDetail = (m: SpendAnomalyMarker) =>
  `${m.acceptedAt ? ` on ${formatDataThrough(localDay(m.acceptedAt))}` : ''}${m.acceptReason ? `: ${m.acceptReason}` : ''}`;

const markerTip = (m: SpendAnomalyMarker) => {
  if (m.marker === 'expected') return `Marked expected${expectedDetail(m)}`;
  const since = sinceDay(m);
  return `Unusual spend${since ? ` since ${since}` : ''}.${anomalyHref(m) ? ' Click to see what changed.' : ''}`;
};

// A marker carries no numbers, so it never disagrees with the figures beside it.
const AnomalyChip = ({ marker, label, tip, id }: { marker: SpendAnomalyMarker['marker']; label: string; tip: string; id?: string }) => (
  <Tooltip title={tip} placement='top'>
    <Box component='span' id={id} sx={{ display: 'inline-flex', flexShrink: 0 }}>
      <Chip size='2xs' tone={marker === 'anomaly' ? 'warning' : 'neutral'} dot>
        {label}
      </Chip>
    </Box>
  </Tooltip>
);

// idScope tells apart the copies of one marker: the Table view gives an account a row per currency.
const ServiceAnomaly = ({ marker, idScope }: { marker: SpendAnomalyMarker; idScope: string }) => {
  const since = sinceDay(marker);
  const label = marker.marker === 'expected' ? 'Expected' : `Anomaly${since ? ` · since ${since}` : ''}`;
  const chip = <AnomalyChip marker={marker.marker} label={label} tip={markerTip(marker)} id={`spend-anomaly-${marker.id}-${idScope}`} />;
  const href = anomalyHref(marker);
  return href ? <Link href={href}>{chip}</Link> : chip;
};

const AccountAnomalyLine = ({ marker, idScope }: { marker: SpendAnomalyMarker; idScope: string }) => {
  const since = sinceDay(marker);
  const href = anomalyHref(marker);
  const anomaly = marker.marker === 'anomaly';
  return (
    <Box
      sx={{
        display: 'flex',
        alignItems: 'center',
        gap: ds.space[2],
        mb: ds.space[3],
        px: ds.space[3],
        py: ds.space[2],
        borderRadius: ds.radius.md,
        border: `1px solid ${anomaly ? ds.amber[200] : ds.gray[200]}`,
        backgroundColor: anomaly ? ds.amber[100] : ds.gray[100],
        fontSize: ds.text.body,
        color: anomaly ? ds.amber[700] : ds.gray[700],
      }}
    >
      <Box component='span' sx={{ flex: 1 }}>
        {anomaly ? `Account spend unusual${since ? ` since ${since}` : ''}` : `Account spend marked expected${expectedDetail(marker)}`}
      </Box>
      {href && (
        <Box component='span' id={`spend-anomaly-${marker.id}-${idScope}`}>
          <Link href={href}>See what changed →</Link>
        </Box>
      )}
    </Box>
  );
};

/** The header line that narrows By account to the accounts with an open spend anomaly. */
const AnomalyFilter = ({ count, only, onToggle }: { count: number; only: boolean; onToggle: () => void }) => (
  <Box
    sx={{
      display: 'inline-flex',
      alignItems: 'center',
      gap: ds.space[2],
      px: ds.space[3],
      py: ds.space[1],
      borderRadius: ds.radius.md,
      border: `1px solid ${ds.amber[200]}`,
      backgroundColor: ds.amber[100],
      fontSize: ds.text.small,
      color: ds.amber[700],
    }}
  >
    <Box component='span' aria-hidden sx={{ width: 6, height: 6, borderRadius: '50%', backgroundColor: ds.amber[500] }} />
    <span>
      {only
        ? `Showing the ${count} account${count === 1 ? '' : 's'} with a spend anomaly`
        : `${count} account${count === 1 ? ' has' : 's have'} a spend anomaly`}
    </span>
    <Button tone='link' size='sm' id='spend-anomaly-filter' onClick={onToggle}>
      {only ? 'Show all' : count === 1 ? 'Show it' : 'Show them'}
    </Button>
  </Box>
);

// Used where the account table's columns cannot be measured (tests, first paint).
const SERVICES_GRID_FALLBACK = 'minmax(180px, 2fr) 120px 160px minmax(160px, 1fr)';
const SERVICES_GRID_FALLBACK_DETAILED = 'minmax(180px, 2fr) 110px 150px 110px 110px minmax(160px, 1fr)';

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

/**
 * An expanded account row: its top services by spend this month, highest
 * first, under the account's columns. `detailed` (the Table view) adds each
 * service's last month and projection under those columns.
 */
const AccountServices = ({
  row,
  services,
  spendStatus,
  onRetry,
  detailed = false,
  currency,
  dataThrough,
  anomalies = NO_ANOMALIES,
}: {
  row: AccountRow;
  services: Band<SpendService[]>;
  spendStatus: BandStatus;
  onRetry: () => void;
  detailed?: boolean;
  anomalies?: Anomalies;
  /** The row's own currency and final day, when the caller has its own windows (the Table view). */
  currency?: string;
  dataThrough?: string | null;
}) => {
  const ref = useRef<HTMLDivElement>(null);
  const edges = useTableColumnEdges(ref);
  const month = useSpendMonth();
  const body = () => {
    if (isK8s(row.provider)) return <Caption>A cluster&apos;s spend is node cost, with no service breakdown.</Caption>;
    if (services.status === 'loading' || spendStatus === 'loading') return <Skeleton.Card width='100%' lines={3} />;
    if (spendStatus === 'error' || spendStatus === 'denied') {
      return <BandNotice status={spendStatus} what='spend' denial='Spend needs the Spend permission.' onRetry={onRetry} />;
    }
    if (services.status === 'error' || services.status === 'denied') {
      return <BandNotice status={services.status} what='services' denial='Services need the Spend permission.' onRetry={onRetry} />;
    }
    const rowCurrency = currency ?? row.spend?.currency;
    const rowDataThrough = currency !== undefined ? dataThrough ?? null : row.spend?.dataThrough ?? null;
    const top = rowCurrency !== undefined ? accountTopServices(services.data || [], row.accountId, rowCurrency) : [];
    if (rowCurrency === undefined || top.length === 0) return <Caption>No spend {month.label.phrase}.</Caption>;
    const symbol = currencySymbolFor(rowCurrency);
    const flags = anomalies.byAccount[row.accountId];
    // A flagged service is always listed, inside the top or after it.
    const flagged = flaggedOutsideTop(flags, top, [...(services.data || []), ...anomalies.flaggedServices], row.accountId, rowCurrency);
    const covered = [...top, ...flagged].reduce((sum, s) => sum + (s.shareOfAccountPct || 0), 0);

    // Service under Account, spend under Spend this month, change under the
    // change column, and the share across the remaining columns.
    // The columns the services sit under; the share spans from the first
    // column after them to the last data column.
    const numberCols = detailed ? [1, 2, 3, 4] : [1, 2];
    const shareFrom = numberCols[numberCols.length - 1] + 1;
    const lastCol = detailed ? 9 : 6;
    const aligned = edges && edges.length > lastCol;
    const grid = {
      display: 'grid',
      alignItems: 'center',
      gridTemplateColumns: aligned
        ? [edges[0].right, ...numberCols.map((i) => edges[i].right - edges[i - 1].right), edges[lastCol].right - edges[shareFrom - 1].right]
            .map((w) => `${Math.max(w, 0)}px`)
            .join(' ')
        : detailed
        ? SERVICES_GRID_FALLBACK_DETAILED
        : SERVICES_GRID_FALLBACK,
    };
    const rightCell = (i: number) => ({ textAlign: 'right' as const, pr: aligned ? `${edges[i].padRight}px` : ds.space[4] });
    const shareCell = { pl: aligned ? `${edges[shareFrom].padRight}px` : ds.space[4], pr: aligned ? `${edges[lastCol].padRight}px` : 0 };
    const headerCell = { fontSize: ds.text.caption, fontWeight: ds.weight.medium, color: ds.gray[500] };
    const serviceRow = (s: SpendService) => (
      <Box key={s.service} sx={{ ...grid, py: ds.space[1], borderBottom: `1px solid ${ds.gray[100]}` }}>
        <Box sx={{ minWidth: 0, display: 'flex', alignItems: 'center', gap: ds.space[2], fontSize: ds.text.body, color: ds.gray[700] }}>
          <Box component='span' sx={{ minWidth: 0, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
            {s.service}
          </Box>
          {flags?.services[s.service] && <ServiceAnomaly marker={flags.services[s.service]} idScope={rowCurrency} />}
        </Box>
        <Box sx={{ ...num, ...rightCell(1) }}>{formatMoney(s.mtdSpend, symbol)}</Box>
        <Box sx={{ ...num, ...rightCell(2), color: s.change > 0 ? ds.red[600] : s.change < 0 ? ds.green[600] : ds.gray[500] }}>
          {s.change > 0 ? '+' : ''}
          {formatMoney(s.change, symbol)}
        </Box>
        {detailed && <Box sx={{ ...num, ...rightCell(3) }}>{formatMoney(s.lmFullSpend, symbol)}</Box>}
        {detailed && (
          <Box sx={{ ...num, ...rightCell(4), color: s.projectedMonthEnd === null || month.closed ? ds.gray[400] : num.color }}>
            {s.projectedMonthEnd === null || month.closed ? '—' : formatMoney(s.projectedMonthEnd, symbol)}
          </Box>
        )}
        <Box sx={{ ...shareCell, display: 'flex', alignItems: 'center', gap: ds.space[3] }}>
          <Box sx={{ flex: 1 }}>
            <ProgressBar value={Math.max(0, Math.min(100, s.shareOfAccountPct || 0))} size='sm' tone='info' />
          </Box>
          <Caption sx={{ minWidth: 32, textAlign: 'right' }}>
            {s.shareOfAccountPct !== null && s.shareOfAccountPct < 1 ? '<1' : Math.round(s.shareOfAccountPct || 0)}%
          </Caption>
        </Box>
      </Box>
    );

    return (
      <>
        {flags?.account && <AccountAnomalyLine marker={flags.account} idScope={rowCurrency} />}
        <Box sx={{ ...grid, pb: ds.space[1], borderBottom: `1px solid ${ds.gray[200]}` }}>
          <Box sx={headerCell}>Top services {month.label.phrase}</Box>
          <Box sx={{ ...headerCell, ...rightCell(1) }}>Spend</Box>
          <Box sx={{ ...headerCell, ...rightCell(2) }}>
            Change {rowDataThrough ? samePeriodCaption(rowDataThrough) : month.closed ? month.label.vsLong : 'vs the same days last month'}
          </Box>
          {detailed && <Box sx={{ ...headerCell, ...rightCell(3) }}>{month.label.previousColumn}</Box>}
          {detailed && <Box sx={{ ...headerCell, ...rightCell(4) }}>Projected</Box>}
          <Box sx={{ ...headerCell, ...shareCell }}>Share of account</Box>
        </Box>
        {top.map(serviceRow)}
        {flagged.length > 0 && (
          <>
            <Box sx={{ ...headerCell, pt: ds.space[2], pb: ds.space[1] }}>Flagged, outside the top {top.length}</Box>
            {flagged.map(serviceRow)}
          </>
        )}
        <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[3], pt: ds.space[2] }}>
          <Caption>
            Top {top.length} services{flagged.length > 0 ? ` + ${flagged.length} flagged` : ''} · {Math.round(covered)}% of {row.name}&apos;s spend
            {` ${month.label.phrase}`}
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
  anomalies,
  accountsStatus,
  spendStatus,
  savingsStatus,
  onRetry,
}: {
  rows: AccountRow[];
  services: Band<SpendService[]>;
  anomalies: Anomalies;
  accountsStatus: BandStatus;
  spendStatus: BandStatus;
  savingsStatus: BandStatus;
  onRetry: () => void;
}) => {
  const byId = useMemo(() => Object.fromEntries(rows.map((r) => [r.accountId, r])), [rows]);
  const withAnomaly = useMemo(() => new Set(accountsWithAnomaly(anomalies.byAccount)), [anomalies.byAccount]);
  const flaggedRows = useMemo(() => rows.filter((r) => withAnomaly.has(r.accountId)), [rows, withAnomaly]);
  const [onlyFlagged, setOnlyFlagged] = useState(false);
  const month = useSpendMonth();
  // Once no account is flagged, a later scope with flagged accounts starts unfiltered.
  useEffect(() => {
    if (flaggedRows.length === 0) setOnlyFlagged(false);
  }, [flaggedRows.length]);
  // The flagged accounts sit wherever savings sort them, often pages in.
  const showFlagged = onlyFlagged && flaggedRows.length > 0;
  const shownRows = showFlagged ? flaggedRows : rows;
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
    { name: month.label.spendTitle, align: 'right' },
    { name: month.label.vsLong, align: 'right' },
    { name: 'Open savings', align: 'right' },
    { name: 'Safe to apply', align: 'right' },
    { name: 'Critical', align: 'right' },
    { name: 'Data through' },
  ];
  const tableData = shownRows.map((row) => [
    {
      drilldownQuery: { accountId: row.accountId },
      component: (
        <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
          <CloudProviderIcon cloud_provider={row.provider} width='16px' height='16px' />
          <Link href={accountHref(row)} onClick={(e) => e.stopPropagation()}>
            {row.name}
          </Link>
          {/* Not a button: a click on it reaches the row, which expands to show where. */}
          {anomalies.byAccount[row.accountId] && (
            <AnomalyChip
              marker={anomalies.byAccount[row.accountId].marker}
              label={anomalies.byAccount[row.accountId].marker === 'anomaly' ? 'Anomaly' : 'Expected'}
              tip={
                anomalies.byAccount[row.accountId].marker === 'anomaly'
                  ? 'Unusual spend in this account. Expand the row to see where.'
                  : 'A rise in this account was marked expected. Expand the row to see it.'
              }
            />
          )}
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
          action={
            flaggedRows.length > 0 ? (
              <AnomalyFilter count={flaggedRows.length} only={showFlagged} onToggle={() => setOnlyFlagged(!showFlagged)} />
            ) : undefined
          }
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
          key={showFlagged ? 'flagged' : 'all'}
          id='spend-accounts-table'
          headers={headers}
          tableData={tableData}
          expandable={{
            tabs: [
              {
                text: 'Top services',
                componentFn: (_: unknown, query: { accountId?: string }) =>
                  query.accountId && byId[query.accountId] ? (
                    <AccountServices
                      row={byId[query.accountId]}
                      services={services}
                      anomalies={anomalies}
                      spendStatus={spendStatus}
                      onRetry={onRetry}
                    />
                  ) : null,
              },
            ],
          }}
        />
      )}
    </Card>
  );
};

// ─── Table view ────────────────────────────────────────────────────────────

const TABLE_COLUMNS: { key: TableSortKey; name: string; width: string; align?: 'right' }[] = [
  { key: 'name', name: 'Account', width: '17%' },
  { key: 'mtd', name: 'This month', width: '8%', align: 'right' },
  { key: 'change', name: 'vs same days', width: '12%', align: 'right' },
  { key: 'lastMonth', name: 'Last month', width: '8%', align: 'right' },
  { key: 'projected', name: 'Projected', width: '8%', align: 'right' },
  { key: 'ytd', name: 'Year to date', width: '9%', align: 'right' },
  { key: 'open', name: 'Open savings', width: '9%', align: 'right' },
  { key: 'safe', name: 'Safe now', width: '7%', align: 'right' },
  { key: 'critical', name: 'Critical', width: '6%', align: 'right' },
  { key: 'action', name: 'Needs action', width: '16%' },
];

// The Table view's columns as the month names them; the keys and widths never change.
const tableColumns = (labels: { column: string; vsShort: string; previousColumn: string }) =>
  TABLE_COLUMNS.map((c) => ({
    ...c,
    name: c.key === 'mtd' ? labels.column : c.key === 'change' ? labels.vsShort : c.key === 'lastMonth' ? labels.previousColumn : c.name,
  }));

const muted = <Box sx={{ ...num, color: ds.gray[400] }}>—</Box>;

const ChangeAmountCell = ({ row, symbol }: { row: TableRow; symbol: string }) => {
  if (row.change === null) return muted;
  const up = row.change > 0;
  const down = row.change < 0;
  return (
    <Box sx={{ ...num, color: up ? ds.red[600] : down ? ds.green[600] : ds.gray[500] }}>
      {up ? '+' : ''}
      {formatMoney(row.change, symbol)}
      {row.changePct !== null ? (
        <Box component='span' sx={{ ml: ds.space[2] }}>
          {up ? '▲' : down ? '▼' : ''} {formatChangePct(row.changePct)}
        </Box>
      ) : (
        // Nothing on the same days of last month: the account is new.
        up && <Caption sx={{ ml: ds.space[2] }}>· new</Caption>
      )}
    </Box>
  );
};

const NeedsActionCell = ({ row, symbol, caption }: { row: TableRow; symbol: string; caption: string }) => {
  const action = row.action;
  if (!action) return muted;
  const text =
    action.kind === 'safe'
      ? `${usd(action.amount)}/mo safe to apply`
      : action.service && action.amount !== null
      ? `${serviceLabel(action.service, row.provider)} up ${formatMoney(action.amount, symbol)} ${caption}`
      : `Spend up ${formatChangePct(action.pct, Math.round)} ${caption}`;
  return (
    <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], minWidth: 0 }}>
      <Box
        sx={{
          width: 8,
          height: 8,
          flex: 'none',
          borderRadius: ds.radius.pill,
          backgroundColor: action.kind === 'rise' ? ds.red[500] : ds.green[500],
        }}
      />
      <Box component='span' sx={{ fontSize: ds.text.body, color: ds.gray[700], overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
        {text}
      </Box>
    </Box>
  );
};

const TableBlockView = ({
  block,
  services,
  anomalies,
  accountRows,
  spendStatus,
  savingsStatus,
  sort,
  onSort,
  onRetry,
  resetKey,
}: {
  block: TableBlock;
  services: Band<SpendService[]>;
  anomalies: Anomalies;
  accountRows: Record<string, AccountRow>;
  spendStatus: BandStatus;
  savingsStatus: BandStatus;
  sort: { key: TableSortKey; order: 'asc' | 'desc' } | null;
  onSort: (key: TableSortKey) => void;
  onRetry: () => void;
  /** Changes with the search, filter and sort, which re-order the rows. */
  resetKey: string;
}) => {
  const symbol = currencySymbolFor(block.currency);
  const month = useSpendMonth();
  const columns = tableColumns(month.label);
  const caption = block.dataThrough ? samePeriodCaption(block.dataThrough) : month.closed ? month.label.vsLong : 'vs the same days last month';
  const money = (v: number | null) => (v === null ? muted : <Box sx={num}>{formatMoney(v, symbol)}</Box>);
  const savings = (row: TableRow, value: number | undefined, kind: 'money' | 'count') => {
    if (savingsStatus === 'loading') return <Skeleton shape='text' size='text' width={56} />;
    if (!row.savings || !value) return muted;
    if (kind === 'count') {
      return (
        <Chip size='2xs' tone='critical'>
          {value.toLocaleString('en-US')}
        </Chip>
      );
    }
    return (
      <Link href={`/optimise?${queryString({ severity: SEVERITIES, account: row.accountId })}#cost`} onClick={(e) => e.stopPropagation()}>
        <Box component='span' sx={num}>
          {usd(value)}/mo
        </Box>
      </Link>
    );
  };
  const byKey = useMemo(() => Object.fromEntries(block.rows.map((r) => [r.key, r])), [block.rows]);
  const headers = columns.map((c) => ({ name: c.name, align: c.align, width: c.width, sortEnabled: true }));
  const tableData = block.rows.map((row) => [
    {
      drilldownQuery: { rowKey: row.key },
      component: (
        <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], minWidth: 0 }}>
          <CloudProviderIcon cloud_provider={row.provider} width='16px' height='16px' />
          <Box sx={{ display: 'flex', flexDirection: 'column', minWidth: 0 }}>
            <Link href={accountHref(accountRows[row.accountId])} onClick={(e) => e.stopPropagation()}>
              {row.name}
            </Link>
            <Caption>{row.dataThrough ? `through ${formatDataThrough(row.dataThrough)}` : `no billing ${month.label.phrase}`}</Caption>
          </Box>
        </Box>
      ),
    },
    { component: row.dataThrough ? money(row.mtd) : muted },
    { component: <ChangeAmountCell row={row} symbol={symbol} /> },
    { component: money(row.lastMonth) },
    { component: month.closed ? muted : money(row.projected) },
    { component: money(row.ytd) },
    { component: savings(row, row.savings?.open, 'money') },
    { component: savings(row, row.savings?.safe, 'money') },
    { component: savings(row, row.savings?.critical, 'count') },
    { component: <NeedsActionCell row={row} symbol={symbol} caption={caption} /> },
  ]);
  const activeSort = sort ? { name: columns.find((c) => c.key === sort.key)?.name, order: sort.order } : {};

  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
      <Typography
        sx={{ fontSize: ds.text.caption, fontWeight: ds.weight.semibold, color: ds.gray[600], textTransform: 'uppercase', letterSpacing: '0.04em' }}
      >
        {block.currency} · {block.rows.length} account{block.rows.length === 1 ? '' : 's'}
        {block.dataThrough ? ` · through ${formatDataThrough(block.dataThrough)}` : ''}
      </Typography>
      <CustomTable
        // The table keeps expanded rows by position, so a new search, filter or
        // sort starts it closed rather than opening whichever account moved into
        // an expanded row's place.
        key={resetKey}
        id={`spend-table-${block.currency}`}
        headers={headers}
        tableData={tableData}
        sort={activeSort}
        onSortChange={(next: { name: string }) => {
          const column = columns.find((c) => c.name === next.name);
          if (column) onSort(column.key);
        }}
        expandable={{
          tabs: [
            {
              text: 'Top services',
              componentFn: (_: unknown, query: { rowKey?: string }) => {
                const row = query.rowKey ? byKey[query.rowKey] : undefined;
                const account = row ? accountRows[row.accountId] : undefined;
                return row && account ? (
                  <AccountServices
                    row={account}
                    services={services}
                    anomalies={anomalies}
                    spendStatus={spendStatus}
                    onRetry={onRetry}
                    detailed
                    currency={row.currency}
                    dataThrough={row.dataThrough}
                  />
                ) : null;
              },
            },
          ],
        }}
      />
    </Box>
  );
};

const SpendTableView = ({
  windows,
  services,
  anomalies,
  accountRows,
  spendStatus,
  savingsStatus,
  layout,
  onRetry,
  onRetrySavings,
}: {
  windows: Band<SpendWindow[]>;
  services: Band<SpendService[]>;
  anomalies: Anomalies;
  accountRows: AccountRow[];
  spendStatus: BandStatus;
  savingsStatus: BandStatus;
  layout: ReactNode;
  onRetry: () => void;
  onRetrySavings: () => void;
}) => {
  const [search, setSearch] = useState('');
  const [onlyAction, setOnlyAction] = useState(false);
  const [sort, setSort] = useState<{ key: TableSortKey; order: 'asc' | 'desc' } | null>(null);
  const accountsById = useMemo(() => Object.fromEntries(accountRows.map((r) => [r.accountId, r])), [accountRows]);
  const blocks = useMemo(
    () => (windows.data ? buildTableBlocks(windows.data, accountRows, services.data || []) : []),
    [windows.data, accountRows, services.data]
  );
  const visible = useMemo(
    () =>
      blocks
        .map((b) => ({
          ...b,
          rows: sortTableRows(
            b.rows.filter((r) => matchesSearch(r, search, services.data || []) && (!onlyAction || r.action)),
            sort
          ),
        }))
        .filter((b) => b.rows.length > 0),
    [blocks, search, onlyAction, sort, services.data]
  );
  const actionCount = blocks.reduce((n, b) => n + b.rows.filter((r) => r.action && matchesSearch(r, search, services.data || [])).length, 0);
  // Each column's first direction (A→Z for names, largest first for amounts), then the other, then the default order.
  const toggleSort = (key: TableSortKey) =>
    setSort((prev) => {
      const first = key === 'name' ? 'asc' : 'desc';
      if (prev?.key !== key) return { key, order: first };
      return prev.order === first ? { key, order: first === 'asc' ? 'desc' : 'asc' } : null;
    });

  return (
    <Card
      id='spend-table-view'
      variant='outlined'
      size='md'
      header={
        <BandHeader
          icon={TableRowsOutlinedIcon}
          title='Every account'
          subtitle="spend in each account's own currency · savings in USD"
          action={
            <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
              <SearchInput id='spend-table-search' label='Search accounts or services' value={search} onChange={(v: string) => setSearch(v)} />
              <Chip size='sm' pressed={onlyAction} onClick={() => setOnlyAction(!onlyAction)} id='spend-table-needs-action'>
                Needs action · {actionCount}
              </Chip>
              {layout}
            </Box>
          }
        />
      }
    >
      {windows.status === 'loading' && <Skeleton.TableRow columns={TABLE_COLUMNS.length} />}
      {(windows.status === 'error' || windows.status === 'denied') && (
        <BandNotice
          status={windows.status}
          what='spend'
          denial='Spend needs the Spend permission. A tenant admin can grant it under Admin → Roles.'
          onRetry={onRetry}
        />
      )}
      {(savingsStatus === 'error' || savingsStatus === 'denied') && windows.status === 'ok' && (
        <BandNotice status={savingsStatus} what='savings' denial='Savings columns need the Recommendations permission.' onRetry={onRetrySavings} />
      )}
      {windows.status === 'ok' && blocks.length === 0 && <Caption>No billing data for these accounts yet.</Caption>}
      {windows.status === 'ok' && blocks.length > 0 && visible.length === 0 && <Caption>No account matches.</Caption>}
      {windows.status === 'ok' && visible.length > 0 && (
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[5] }}>
          {visible.map((block) => (
            <TableBlockView
              key={block.currency}
              resetKey={`${search}|${onlyAction}|${sort?.key ?? ''}|${sort?.order ?? ''}`}
              block={block}
              services={services}
              anomalies={anomalies}
              accountRows={accountsById}
              spendStatus={spendStatus}
              savingsStatus={savingsStatus}
              sort={sort}
              onSort={toggleSort}
              onRetry={onRetry}
            />
          ))}
        </Box>
      )}
    </Card>
  );
};

// ─── Page ──────────────────────────────────────────────────────────────────

// The Spend tab's state that a shared link keeps: the month, the Tags view's
// split key and its tag filter. One replace writes every changed parameter, so
// two changes in one click never overwrite each other.
const useSpendQuery = () => {
  const router = useRouter();
  const get = (name: string) => {
    const raw = router.query?.[name];
    return typeof raw === 'string' && raw !== '' ? raw : null;
  };
  const set = (patch: Record<string, string | null>) => {
    const query: Record<string, string | string[] | undefined> = { ...(router.query || {}) };
    Object.entries(patch).forEach(([name, value]) => {
      if (value === null) delete query[name];
      else query[name] = value;
    });
    router.replace({ pathname: router.pathname, query, hash: 'spend' }, undefined, { shallow: true }).catch(() => {});
  };
  return { get, set };
};

const SpendPage = ({ onMonth }: { onMonth: (month: string | null) => void }) => {
  const router = useRouter();
  const spendQuery = useSpendQuery();
  const [accountFilter, setAccountFilter] = useState<string | null>(null);
  const [envFilter, setEnvFilter] = useState<Environment | null>(null);
  const filterKey = spendQuery.get('filterKey');
  const filterValue = spendQuery.get('filterValue');
  // Our own nb_ keys are never offered as tags, so a link naming one is ignored.
  const tagFilter: SpendTagFilter | null =
    filterKey && filterValue && !filterKey.startsWith('nb_')
      ? { key: filterKey, value: filterValue, label: `${tagKeyLabel(filterKey)} = ${filterValue}` }
      : null;
  // A new filter starts from the default split: the filter key would be 100% of itself.
  const setTagFilter = (next: SpendTagFilter | null) =>
    spendQuery.set({ filterKey: next?.key ?? null, filterValue: next?.value ?? null, tagKey: null });
  const splitKey = spendQuery.get('tagKey');
  const month = useSpendMonth();
  const monthOptions = useMemo(() => previousMonths(12).map((value) => ({ value, label: monthLabel(value) })), []);
  const queryLayout: SpendLayout = router.query?.view === 'table' || router.query?.view === 'tags' ? router.query.view : 'cards';
  const [layout, setLayoutState] = useState<SpendLayout>(queryLayout);
  // Follow the URL when it changes after mount (back and forward, a pasted link).
  useEffect(() => setLayoutState(queryLayout), [queryLayout]);
  const data = useSpendData(accountFilter, envFilter, layout === 'table', month.key);
  const anomalies = useMemo(
    (): Anomalies => ({ byAccount: data.anomalies, flaggedServices: data.flaggedServices }),
    [data.anomalies, data.flaggedServices]
  );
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

  // The layout is kept in the URL, so a link opens the Table or Tags view.
  const setLayout = (next: SpendLayout) => {
    setLayoutState(next);
    const { view: _view, ...query } = router.query || {};
    router
      .replace({ pathname: router.pathname, query: next === 'cards' ? query : { ...query, view: next }, hash: 'spend' }, undefined, {
        shallow: true,
      })
      .catch(() => {});
  };
  const layoutToggle = <LayoutToggle value={layout} onChange={setLayout} />;

  return (
    <Box id='spend-view' sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4], pt: ds.space[4], pb: ds.space[7] }}>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[5], flexWrap: 'wrap' }}>
        <FilterDropdown
          id='spend-month-filter'
          label='Month'
          placeholder='This month'
          sx={{ minWidth: 160 }}
          options={monthOptions}
          value={monthOptions.find((opt) => opt.value === month.key) ?? null}
          onSelect={(_: unknown, opt: { value: string } | null) => onMonth(opt?.value || null)}
        />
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
        {layout === 'tags' && tagFilter && (
          <Chip id='spend-tag-filter-active' size='sm' pressed onClick={() => setTagFilter(null)}>
            Tag: {tagFilter.label} ×
          </Chip>
        )}
        {layout !== 'tags' && tagFilter && (
          <Tooltip title={`Tag: ${tagFilter.label} · Cards and Table show the whole bill`}>
            <span>
              <Chip id='spend-tag-filter-elsewhere' size='sm' onClick={() => setLayout('tags')}>
                Tag filter: Tags view only
              </Chip>
            </span>
          </Tooltip>
        )}
        {latest && (
          <Box id='spend-data-through' sx={{ ml: 'auto', display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
            <Box sx={{ width: 8, height: 8, borderRadius: ds.radius.pill, backgroundColor: ds.green[500] }} />
            <Caption sx={{ color: ds.gray[600] }}>
              Data through {formatDataThrough(latest)} (UTC)
              {lagging.map((b) => ` · ${b.currency} accounts through ${formatDataThrough(b.dataThrough as string)}`).join('')}
              {month.closed ? '' : ' · the newest billing day is left out until it is final'}
            </Caption>
          </Box>
        )}
      </Box>

      {data.accounts.status === 'ok' && data.filtered && data.scopedIds.length === 0 ? (
        <EmptyState id='spend-scope-empty' size='inline' title='No accounts match these filters' description='Pick another account or environment.' />
      ) : layout === 'tags' ? (
        <AllocationView
          scopedIds={data.scopedIds}
          accounts={data.accounts}
          windows={data.windows}
          layout={layoutToggle}
          onRetrySpend={data.retrySpend}
          tagFilter={tagFilter}
          onTagFilter={setTagFilter}
          onAccountFilter={setAccountFilter}
          splitKey={splitKey}
          onSplitKey={(key) => spendQuery.set({ tagKey: key })}
        />
      ) : layout === 'table' ? (
        <SpendTableView
          windows={data.tableWindows}
          services={data.services}
          anomalies={anomalies}
          accountRows={data.accountRows}
          spendStatus={data.tableWindows.status}
          savingsStatus={data.savingsRowsStatus}
          layout={layoutToggle}
          onRetry={data.retrySpend}
          onRetrySavings={data.retrySavings}
        />
      ) : (
        <>
          <SpendBand
            spend={data.spend}
            trend={data.trend}
            services={data.services}
            accounts={accountMap}
            latest={latest}
            action={layoutToggle}
            onRetry={data.retrySpend}
          />

          <Box sx={{ display: 'grid', gridTemplateColumns: 'minmax(0, 1.15fr) minmax(0, 1fr)', gap: ds.space[4] }}>
            <SavingsBand savings={data.savings} costHref={costHref} onRetry={data.retrySavings} />
            <ResultsBand results={data.results} resolutionsHref={resolutionsHref} onRetry={data.retryResults} />
          </Box>

          <AccountsBand
            rows={data.accountRows}
            services={data.services}
            anomalies={anomalies}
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

// The month sits above the page so every band reads it from context.
const SpendView = () => {
  const spendQuery = useSpendQuery();
  // Only a month the picker offers; anything else in a link reads as this month.
  const queryMonth = spendQuery.get('month');
  const monthFilter = queryMonth && previousMonths(12).includes(queryMonth) ? queryMonth : null;
  const month = useMemo(() => spendMonth(monthFilter), [monthFilter]);
  return (
    <SpendMonthContext.Provider value={month}>
      <SpendPage onMonth={(next) => spendQuery.set({ month: next })} />
    </SpendMonthContext.Provider>
  );
};

export default SpendView;
