import { useCallback, useMemo, useState, type ReactNode } from 'react';

import { Box, Typography } from '@mui/material';

import LocalOfferOutlinedIcon from '@mui/icons-material/LocalOfferOutlined';
import { ds } from '@utils/colors';
import { Card } from '@ui/Card';
import { Stat } from '@ui/Stat';
import { Chip } from '@ui/Chip';
import { Button } from '@ui/Button';

import { Skeleton } from '@ui/Skeleton';
import { EmptyState } from '@ui/EmptyState';
import FilterDropdown from '@ui/FilterDropdown';

import { Toggle } from '@ui/Toggle';
import { ProgressBar } from '@ui/ProgressBar';
import Tooltip from '@ui/Tooltip';
import CustomTable from '@shared/tables/CustomTable';
import CustomDrawer from '@shared/CustomDrawer';
import DownloadButton from '@shared/buttons/DownloadButton';
import CloudProviderIcon from '@shared/icons/CloudProviderIcon';
import { currencySymbolFor, formatDataThrough, type SpendWindow } from '@api1/spend-windows';

import { type Band, type BandStatus, type SpendAccount } from './useSpendData';
import { useTagKeys, useTagResources, useTagValueResources, useTagValueServices, useTagValues } from './useAllocationData';
import { useSpendMonth } from './spendMonth';
import type { TagFilter } from '@api1/spend-tags';
import {
  buildKeyCoverage,
  buildSplit,
  cloudTotals,
  defaultTagKey,
  type CurrencyTotal,
  type KeyCoverage,
  type SplitBlock,
  type SplitRow,
} from './allocationModel';
import { formatMoney } from './spendModel';
import { BandHeader, BandNotice, Caption, Tile, isK8s, num } from './spendParts';

// ─── Tags view ─────────────────────────────────────────────────────────────

// The split bar colours its five largest values; the rest of the tagged spend is
// one lighter band, the spend without the key grey.
const SPLIT_COLORS = [ds.blue[600], ds.blue[500], ds.blue[400], ds.blue[300], ds.blue[200]];

const SectionLabel = ({ children }: { children: ReactNode }) => (
  <Typography
    sx={{ fontSize: ds.text.caption, fontWeight: ds.weight.semibold, color: ds.gray[600], textTransform: 'uppercase', letterSpacing: '0.04em' }}
  >
    {children}
  </Typography>
);

const SplitChangeCell = ({ row, symbol }: { row: SplitRow; symbol: string }) => {
  const up = row.change > 0;
  const down = row.change < 0;
  if (!up && !down) return <Box sx={{ ...num, color: ds.gray[500] }}>no change</Box>;
  return (
    <Box sx={{ ...num, color: up ? ds.red[600] : ds.green[600] }}>
      {up ? '+' : ''}
      {formatMoney(row.change, symbol)}
      {row.changePct !== null ? (
        <Box component='span' sx={{ ml: ds.space[2] }}>
          {up ? '▲' : '▼'} {Math.abs(row.changePct).toFixed(1)}%
        </Box>
      ) : (
        up && <Caption sx={{ ml: ds.space[2] }}>· new</Caption>
      )}
    </Box>
  );
};

const csvMoney = (v: number) => v.toFixed(2);

// Tag values and resource names come from customers' clouds; a leading = + - or @
// would run as a formula when the file is opened in a spreadsheet.
const csvText = (v: string) => (/^[=+\-@]/.test(v) ? `'${v}` : v);

const UntaggedResourcesDrawer = ({
  open,
  onClose,
  accountIds,
  tagKey,
  keyLabel,
  currency,
  service,
  accounts,
  tagFilters,
}: {
  open: boolean;
  onClose: () => void;
  accountIds: string[];
  tagKey: string;
  keyLabel: string;
  currency: string;
  service: string | null;
  accounts: Record<string, SpendAccount>;
  /** The view's tag filter, so the list matches the split it opened from. */
  tagFilters: TagFilter[];
}) => {
  const month = useSpendMonth();
  const { resources, retry } = useTagResources(accountIds, open ? tagKey : null, open ? service : null, month.key, tagFilters);
  // The server picks the top resources but returns them unordered.
  const rows = (resources.data || []).filter((r) => r.currency === currency).sort((a, b) => b.mtdSpend - a.mtdSpend);
  const symbol = currencySymbolFor(currency);
  const headers = [
    { name: 'Resource', width: '50%' },
    { name: 'Account', width: '30%' },
    { name: month.label.column, align: 'right', width: '20%' },
  ];
  const tableData = rows.map((r) => [
    {
      component: (
        <Box sx={{ display: 'flex', flexDirection: 'column', minWidth: 0 }}>
          <Box component='span' sx={{ fontSize: ds.text.body, color: ds.gray[700], overflow: 'hidden', textOverflow: 'ellipsis' }}>
            {r.resourceName || r.resourceId}
          </Box>
          {r.resourceName && <Caption>{r.resourceId}</Caption>}
        </Box>
      ),
    },
    { component: <Box sx={{ fontSize: ds.text.body, color: ds.gray[600] }}>{accounts[r.accountId]?.account_name || r.accountId}</Box> },
    { component: <Box sx={num}>{formatMoney(r.mtdSpend, symbol)}</Box> },
  ]);
  const csv = () => ({
    fileName: `${service}-without-${keyLabel}.csv`.replace(/[^\w.-]+/g, '-'),
    table: {
      header: [['Resource', 'Resource id', 'Account', `${month.label.column} (${currency})`]],
      data: rows.map((r) => [
        csvText(r.resourceName || ''),
        csvText(r.resourceId),
        csvText(accounts[r.accountId]?.account_name || r.accountId),
        csvMoney(r.mtdSpend),
      ]),
    },
  });
  return (
    <CustomDrawer open={open} onClose={onClose} title={`${service || ''} without ${keyLabel}`} width='44%' resizable={false}>
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3], p: ds.space[4] }}>
        <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
          <Caption>
            The largest {currency} resources {month.label.phrase} whose bill carries no {keyLabel} tag, up to 100.
          </Caption>
          <Box sx={{ ml: 'auto' }}>{resources.status === 'ok' && <DownloadButton id='spend-tag-resources-download' size='sm' onClick={csv} />}</Box>
        </Box>
        {resources.status === 'loading' && <Skeleton.TableRow columns={headers.length} />}
        {(resources.status === 'error' || resources.status === 'denied') && (
          <BandNotice status={resources.status} what='resources' denial='Resources need the Spend permission.' onRetry={retry} />
        )}
        {resources.status === 'ok' && rows.length === 0 && <Caption>No resources without the key.</Caption>}
        {resources.status === 'ok' && rows.length > 0 && <CustomTable id='spend-tag-resources-table' headers={headers} tableData={tableData} />}
      </Box>
    </CustomDrawer>
  );
};

// ─── Tags view ─────────────────────────────────────────────────────────────

// Picked when the user clears the split, so the default key is not re-applied.
const NO_SPLIT = '\u0000none';
// How a cleared split reads in the URL.
const NO_SPLIT_PARAM = 'none';

/** Every key's reach, shown when no key is split: the starting point for picking one. */
const KeyOverview = ({
  coverage,
  providersOf,
  billFor,
  accountsFor,
  accounts,
  leftOutNote,
  onSplit,
}: {
  coverage: KeyCoverage[];
  providersOf: (key: string) => string[];
  /** The accounts whose bill carries the key, with the spend that carries it. */
  accountsFor: (key: string) => { accountId: string; mtd: number }[];
  accounts: Record<string, SpendAccount>;
  /** The clouds in scope the key leaves out, or ''. */
  leftOutNote: (key: string) => string;
  /** The bill of the clouds that use the key, in one currency. */
  billFor: (key: string, currency: string) => number;
  onSplit: (key: string) => void;
}) => {
  const currenciesOf = (k: KeyCoverage) => Object.keys(k.byCurrency).sort((a, b) => Number(b === 'USD') - Number(a === 'USD') || a.localeCompare(b));
  // "₹4.81M", "$5.1k", "$930": short enough to sit under a bar.
  const short = (v: number, symbol: string) => {
    const abs = Math.abs(v);
    const trim = (n: number, d: number) => n.toFixed(d).replace(/\.0+$/, '');
    if (abs >= 1e6) return `${symbol}${trim(v / 1e6, 2)}M`;
    if (abs >= 1e3) return `${symbol}${trim(v / 1e3, 1)}k`;
    return `${symbol}${Math.round(v).toLocaleString('en-US')}`;
  };
  // One bar per billing currency: amounts in different currencies never add up.
  const coverageCell = (k: KeyCoverage) => {
    const currencies = currenciesOf(k);
    return (
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2], py: ds.space[1] }}>
        {currencies.map((currency) => {
          const c = k.byCurrency[currency];
          const symbol = currencySymbolFor(currency);
          const notTagged = Math.max(0, billFor(k.key, currency) - c.covered);
          return (
            <Box key={currency} sx={{ display: 'flex', alignItems: 'center', gap: ds.space[3], minWidth: 0 }}>
              {currencies.length > 1 && <Caption sx={{ width: 28, fontWeight: ds.weight.semibold }}>{currency}</Caption>}
              <Typography sx={{ ...num, width: 40, textAlign: 'right', fontWeight: ds.weight.semibold, color: ds.gray[700] }}>
                {c.pct < 1 && c.pct > 0 ? '<1' : Math.round(c.pct)}%
              </Typography>
              <Box sx={{ width: 160, flexShrink: 0 }}>
                <ProgressBar value={c.pct} size='sm' tone='info' />
              </Box>
              <Caption sx={{ whiteSpace: 'nowrap' }}>
                <Box component='span' sx={{ color: ds.gray[700], fontWeight: ds.weight.medium }}>
                  {short(c.covered, symbol)}
                </Box>{' '}
                of {short(c.covered + notTagged, symbol)} · {short(notTagged, symbol)} not tagged
              </Caption>
            </Box>
          );
        })}
      </Box>
    );
  };
  const headers = [
    { name: 'Tag key', width: '30%' },
    { name: 'Coverage', width: '38%' },
    { name: 'Accounts', align: 'right', width: '8%' },
    { name: 'Values', align: 'right', width: '8%' },
    { name: '', width: '16%' },
  ];
  const tableData = coverage.map((k) => [
    {
      component: (
        <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], minWidth: 0 }}>
          <ProviderIcons providers={providersOf(k.key)} />
          <Box component='span' sx={{ fontSize: ds.text.body, fontWeight: ds.weight.medium, color: ds.gray[700] }}>
            {k.label}
          </Box>
          {k.provider && (
            <Chip size='2xs' tone='subtle'>
              Provider
            </Chip>
          )}
        </Box>
      ),
    },
    {
      component: (
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1] }}>
          {coverageCell(k)}
          {leftOutNote(k.key) && <Caption sx={{ pl: '52px' }}>{leftOutNote(k.key)}</Caption>}
        </Box>
      ),
    },
    {
      component: (
        <AccountsCell
          row={{
            label: k.label,
            kind: 'value',
            mtd: 0,
            lm: 0,
            change: 0,
            changePct: null,
            share: 0,
            accounts: accountsFor(k.key).length,
            byAccount: accountsFor(k.key),
            resources: 0,
          }}
          accounts={accounts}
        />
      ),
    },
    { component: <Box sx={num}>{k.valueCount.toLocaleString('en-US')}</Box> },
    {
      component: (
        <Button tone='link' size='sm' id={`spend-tag-overview-split-${k.label}`} onClick={() => onSplit(k.key)}>
          Split by this →
        </Button>
      ),
    },
  ]);
  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
      <Caption>
        Pick a key to split the bill by it. Each key is measured against the bills of the clouds that use it; Not tagged includes lines no tag can sit
        on, such as fees and tax.
      </Caption>
      <CustomTable id='spend-tag-overview' headers={headers} tableData={tableData} />
    </Box>
  );
};

/** A Tags-view-only filter: bill lines whose tag `key` has `value`. */
export interface SpendTagFilter {
  key: string;
  value: string;
  label: string;
}

// Azure bills are read through cost queries that carry no tags.
const tagsNotRead = (provider: string) => provider.toLowerCase().includes('azure');

const providerLabel = (provider: string) => {
  const p = provider.toLowerCase();
  if (p === 'aws' || p.includes('amazon')) return 'AWS';
  if (p === 'gcp' || p.includes('google')) return 'GCP';
  if (p.includes('azure')) return 'Azure';
  return provider;
};

const pctLabel = (pct: number) => (pct > 0 && pct < 1 ? '<1' : pct.toFixed(1));

/** The spend without the key, split into what could carry it and what never can (lines with no resource). */
const untaggedParts = (block: SplitBlock) => {
  const none = block.rows.find((r) => r.kind === 'none');
  const cannot = block.noResource;
  return { none, taggable: (none?.mtd || 0) - cannot, cannot };
};

const ProviderIcons = ({ providers }: { providers: string[] }) => (
  <Box component='span' sx={{ display: 'inline-flex', alignItems: 'center', gap: ds.space[0], mr: ds.space[1], verticalAlign: 'middle' }}>
    {providers.map((p) => (
      <CloudProviderIcon key={p} cloud_provider={p} width='12px' height='12px' />
    ))}
  </Box>
);

const TagKeyPicker = ({
  coverage,
  selected,
  onSelect,
  providersOf,
}: {
  coverage: KeyCoverage[];
  selected: string | null;
  /** Null clears the split, back to every key's coverage. */
  onSelect: (key: string | null) => void;
  providersOf: (key: string) => string[];
}) => {
  const shown = coverage.slice(0, 5);
  if (selected && !shown.some((k) => k.key === selected)) {
    const picked = coverage.find((k) => k.key === selected);
    if (picked) shown.push(picked);
  }
  const rest = coverage
    .filter((k) => !shown.includes(k))
    .map((k) => {
      const providers = providersOf(k.key);
      return {
        value: k.key,
        label: `${k.label} · ${Math.round(k.bestPct)}%`,
        group: providers.length === 1 ? providers[0] : providers.length > 1 ? 'Several clouds' : 'Other',
      };
    });
  return (
    <Box id='spend-tag-keys' sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], flexWrap: 'wrap' }}>
      <Caption sx={{ fontWeight: ds.weight.medium, color: ds.gray[600] }}>Split by</Caption>
      {shown.map((k) => (
        <Tooltip key={k.key} title={k.provider ? `${k.key} · set by the cloud provider` : k.key}>
          <span>
            <Chip size='sm' pressed={k.key === selected} onClick={() => onSelect(k.key === selected ? null : k.key)}>
              <ProviderIcons providers={providersOf(k.key)} />
              {k.label} · {Math.round(k.bestPct)}%
            </Chip>
          </span>
        </Tooltip>
      ))}
      {rest.length > 0 && (
        <FilterDropdown
          id='spend-tag-more-keys'
          label='More keys'
          placeholder={`${rest.length} more`}
          sx={{ minWidth: 240 }}
          grouped
          groupIcon={(provider: string) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />}
          options={rest}
          value={null}
          onSelect={(_: unknown, opt: { value: string } | null) => opt && onSelect(opt.value)}
        />
      )}
    </Box>
  );
};

const TagSplitBar = ({ block, keyLabel }: { block: SplitBlock; keyLabel: string }) => {
  if (block.total <= 0) return null;
  const symbol = currencySymbolFor(block.currency);
  const width = (v: number) => `${Math.max(0, (v / block.total) * 100)}%`;
  const values = block.rows.filter((r) => r.kind === 'value');
  const rest = values.slice(SPLIT_COLORS.length).reduce((s, r) => s + r.mtd, 0) + (block.rows.find((r) => r.kind === 'other')?.mtd || 0);
  const { taggable, cannot } = untaggedParts(block);
  const hatch = `repeating-linear-gradient(45deg, ${ds.amber[300]} 0 6px, ${ds.amber[100]} 6px 12px)`;
  const legend = [
    ...values.slice(0, SPLIT_COLORS.length).map((r, i) => ({ label: r.label, value: r.mtd, swatch: SPLIT_COLORS[i] })),
    ...(rest > 0 ? [{ label: 'Other values', value: rest, swatch: ds.blue[100] }] : []),
    ...(taggable > 0 ? [{ label: `Could carry ${keyLabel}`, value: taggable, swatch: hatch }] : []),
    ...(cannot > 0 ? [{ label: "Can't be tagged", value: cannot, swatch: ds.gray[300] }] : []),
  ];
  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
      <Box
        role='img'
        aria-label={`${pctLabel(block.coveredPct)}% of the ${block.currency} bill carries ${keyLabel}`}
        sx={{ display: 'flex', height: 12, borderRadius: ds.radius.pill, overflow: 'hidden', backgroundColor: ds.gray[100] }}
      >
        {values.slice(0, SPLIT_COLORS.length).map((r, i) => (
          <Box key={r.label} sx={{ width: width(r.mtd), backgroundColor: SPLIT_COLORS[i] }} />
        ))}
        {rest > 0 && <Box sx={{ width: width(rest), backgroundColor: ds.blue[100] }} />}
        {taggable > 0 && <Box sx={{ width: width(taggable), background: hatch }} />}
        {cannot > 0 && <Box sx={{ width: width(cannot), backgroundColor: ds.gray[300] }} />}
      </Box>
      <Box sx={{ display: 'flex', flexWrap: 'wrap', columnGap: ds.space[4], rowGap: ds.space[1] }}>
        {legend.map((l) => (
          <Box key={l.label} sx={{ display: 'flex', alignItems: 'center', gap: ds.space[1] }}>
            <Box sx={{ width: 10, height: 10, borderRadius: ds.radius.sm, background: l.swatch }} />
            <Caption sx={{ color: ds.gray[600] }}>
              {l.label} {formatMoney(l.value, symbol)}
            </Caption>
          </Box>
        ))}
      </Box>
    </Box>
  );
};

const AccountsCell = ({ row, accounts }: { row: SplitRow; accounts: Record<string, SpendAccount> }) => {
  if (row.byAccount.length === 0) return <Box sx={num}>{row.accounts}</Box>;
  const providers = [...new Set(row.byAccount.map((a) => accounts[a.accountId]?.cloud_provider || ''))].filter(Boolean);
  return (
    <Tooltip
      title={
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1], p: ds.space[1] }}>
          {row.byAccount.map((a) => (
            <Box key={a.accountId} sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
              <CloudProviderIcon cloud_provider={accounts[a.accountId]?.cloud_provider || ''} width='12px' height='12px' />
              <span>{accounts[a.accountId]?.account_name || a.accountId}</span>
            </Box>
          ))}
        </Box>
      }
    >
      <Box component='span' sx={{ ...num, display: 'inline-flex', alignItems: 'center', gap: ds.space[1], cursor: 'default' }}>
        <ProviderIcons providers={providers} />
        {row.accounts}
      </Box>
    </Tooltip>
  );
};

const TagSplitSection = ({
  block,
  keyLabel,
  filtered,
  scopeNote,
  accounts,
  accountBills,
  onOpenValue,
  onOpenService,
  onFocusAccount,
}: {
  block: SplitBlock;
  keyLabel: string;
  filtered: boolean;
  scopeNote: string;
  accounts: Record<string, SpendAccount>;
  /** Each account's bill this month in this block's currency. */
  accountBills: Record<string, number>;
  onOpenValue: (currency: string, row: SplitRow) => void;
  onOpenService: (currency: string, service: string) => void;
  onFocusAccount: (accountId: string) => void;
}) => {
  const symbol = currencySymbolFor(block.currency);
  const month = useSpendMonth();
  const [untaggedBy, setUntaggedBy] = useState<'service' | 'account'>('service');
  const { none, taggable, cannot } = untaggedParts(block);
  const headers = [
    { name: keyLabel, width: '30%' },
    { name: month.label.column, align: 'right', width: '14%' },
    { name: month.label.vsShort, align: 'right', width: '20%' },
    { name: 'Share', align: 'right', width: '10%' },
    { name: 'Accounts', align: 'right', width: '10%' },
    { name: 'Resources', align: 'right', width: '10%' },
  ];
  const tableData = block.rows
    .filter((r) => r.kind !== 'none')
    .map((r) => [
      {
        component:
          r.kind === 'value' ? (
            <Button tone='link' size='sm' id={`spend-tag-value-${block.currency}-${r.label}`} onClick={() => onOpenValue(block.currency, r)}>
              {r.label}
            </Button>
          ) : (
            <Box component='span' sx={{ fontSize: ds.text.body, color: ds.gray[600] }}>
              {r.label}
            </Box>
          ),
      },
      { component: <Box sx={num}>{formatMoney(r.mtd, symbol)}</Box> },
      { component: <SplitChangeCell row={r} symbol={symbol} /> },
      { component: <Box sx={num}>{pctLabel(r.share)}%</Box> },
      { component: <AccountsCell row={r} accounts={accounts} /> },
      { component: <Box sx={num}>{r.resources.toLocaleString('en-US')}</Box> },
    ]);
  const services = block.missing;
  const serviceHeaders = [
    { name: 'Service', width: '34%' },
    { name: month.label.column, align: 'right', width: '14%' },
    { name: 'Accounts', align: 'right', width: '12%' },
    { name: 'Resources', align: 'right', width: '14%' },
    { name: '', width: '26%' },
  ];
  const serviceData = services.map((m) => [
    { component: <Box sx={{ fontSize: ds.text.body, color: m.named ? ds.gray[700] : ds.gray[600] }}>{m.service}</Box> },
    { component: <Box sx={num}>{formatMoney(m.mtd, symbol)}</Box> },
    {
      component: (
        <AccountsCell
          row={{
            label: m.service,
            kind: 'none',
            mtd: m.mtd,
            lm: 0,
            change: 0,
            changePct: null,
            share: 0,
            accounts: m.byAccount.length,
            byAccount: m.byAccount,
            resources: m.resources,
          }}
          accounts={accounts}
        />
      ),
    },
    { component: <Box sx={num}>{m.resources.toLocaleString('en-US')}</Box> },
    {
      component: m.named ? (
        <Button
          tone='link'
          size='sm'
          id={`spend-tag-missing-${block.currency}-${m.service}`}
          onClick={() => onOpenService(block.currency, m.service)}
        >
          See resources to tag →
        </Button>
      ) : null,
    },
  ]);
  // The taggable spend without the key, per account: what a tagging push in that account would cover.
  const byAccount = useMemo(() => {
    const totals = new Map<string, { mtd: number; services: number }>();
    services.forEach((m) =>
      m.byAccount.forEach((a) => {
        const t = totals.get(a.accountId) || { mtd: 0, services: 0 };
        t.mtd += a.mtd;
        t.services += 1;
        totals.set(a.accountId, t);
      })
    );
    return [...totals.entries()].map(([accountId, t]) => ({ accountId, ...t })).sort((a, b) => b.mtd - a.mtd);
  }, [services]);
  const accountHeaders = [
    { name: 'Account', width: '34%' },
    { name: `Without ${keyLabel}`, align: 'right', width: '16%' },
    { name: "Share of the account's bill", width: '26%' },
    { name: '', width: '24%' },
  ];
  const accountData = byAccount.map((a) => {
    const bill = accountBills[a.accountId] || 0;
    const pct = bill > 0 ? Math.max(0, Math.min(100, (a.mtd / bill) * 100)) : 0;
    return [
      {
        component: (
          <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
            <CloudProviderIcon cloud_provider={accounts[a.accountId]?.cloud_provider || ''} width='16px' height='16px' />
            <Box component='span' sx={{ fontSize: ds.text.body, color: ds.gray[700] }}>
              {accounts[a.accountId]?.account_name || a.accountId}
            </Box>
          </Box>
        ),
      },
      { component: <Box sx={num}>{formatMoney(a.mtd, symbol)}</Box> },
      { component: <ProgressBar value={pct} size='sm' tone='warning' showValue formatValue={(_v, _m, p) => `${Math.round(p)}%`} /> },
      {
        component: (
          <Button tone='link' size='sm' id={`spend-tag-missing-account-${a.accountId}`} onClick={() => onFocusAccount(a.accountId)}>
            Focus on this account →
          </Button>
        ),
      },
    ];
  });
  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3] }}>
      <Box sx={{ display: 'flex', alignItems: 'baseline', gap: ds.space[2], flexWrap: 'wrap' }}>
        <SectionLabel>{block.currency}</SectionLabel>
        <Caption>
          {formatMoney(block.total, symbol)} {filtered ? 'filtered spend' : 'cloud bill'} across {block.accounts} account
          {block.accounts === 1 ? '' : 's'}
          {block.dataThrough ? ` · through ${formatDataThrough(block.dataThrough)}` : ''}
          {scopeNote ? ` · ${scopeNote}` : ''}
        </Caption>
        <Typography sx={{ ml: 'auto', fontSize: ds.text.small, color: ds.gray[700] }}>
          {keyLabel} covers <strong>{pctLabel(block.coveredPct)}%</strong>
          {taggable > 0 && block.total > 0 ? (
            <>
              {' '}
              · <strong>{pctLabel((taggable / block.total) * 100)}%</strong> could carry it
            </>
          ) : null}
        </Typography>
      </Box>
      <TagSplitBar block={block} keyLabel={keyLabel} />
      {tableData.length > 0 && <CustomTable id={`spend-tag-split-${block.currency}`} headers={headers} tableData={tableData} />}
      {none && none.mtd !== 0 && (
        <Box
          sx={{
            display: 'flex',
            flexDirection: 'column',
            gap: ds.space[2],
            p: ds.space[3],
            borderRadius: ds.radius.md,
            backgroundColor: ds.amber[100],
          }}
        >
          <Box sx={{ display: 'flex', alignItems: 'baseline', gap: ds.space[2], flexWrap: 'wrap' }}>
            <Typography sx={{ fontSize: ds.text.body, fontWeight: ds.weight.semibold, color: ds.gray[700] }}>No {keyLabel} tag</Typography>
            <Caption>
              {formatMoney(none.mtd, symbol)} · {pctLabel(none.share)}% of the bill
            </Caption>
          </Box>
          {services.length > 0 && (
            <>
              <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], flexWrap: 'wrap' }}>
                <Caption sx={{ color: ds.gray[700] }}>
                  Could carry {keyLabel}: {formatMoney(taggable, symbol)} on {services.reduce((s, m) => s + m.resources, 0).toLocaleString('en-US')}{' '}
                  resources
                </Caption>
                <Box sx={{ ml: 'auto' }}>
                  <Toggle
                    id={`spend-tag-missing-by-${block.currency}`}
                    size='sm'
                    options={[
                      { value: 'service', label: 'By service' },
                      { value: 'account', label: 'By account' },
                    ]}
                    activeValue={untaggedBy}
                    onChange={(v) => setUntaggedBy(v as 'service' | 'account')}
                  />
                </Box>
              </Box>
              {untaggedBy === 'service' ? (
                <CustomTable id={`spend-tag-missing-${block.currency}`} headers={serviceHeaders} tableData={serviceData} />
              ) : (
                <CustomTable id={`spend-tag-missing-accounts-${block.currency}`} headers={accountHeaders} tableData={accountData} />
              )}
            </>
          )}
          {cannot > 0 && (
            <Caption sx={{ color: ds.gray[600] }}>
              Can&apos;t be tagged: {formatMoney(cannot, symbol)} of billing lines with no resource, such as fees, Savings Plans and tax.
            </Caption>
          )}
        </Box>
      )}
    </Box>
  );
};

const TagValueDrawer = ({
  open,
  onClose,
  accountIds,
  tagKey,
  keyLabel,
  currency,
  row,
  billTotal,
  accounts,
  onFilter,
  onAccount,
  tagFilters,
}: {
  open: boolean;
  onClose: () => void;
  accountIds: string[];
  tagKey: string;
  keyLabel: string;
  currency: string;
  row: SplitRow | null;
  billTotal: number;
  accounts: Record<string, SpendAccount>;
  onFilter: () => void;
  onAccount: (accountId: string) => void;
  /** The view's tag filter, so services and resources add up to the value's row. */
  tagFilters: TagFilter[];
}) => {
  const month = useSpendMonth();
  const value = open && row ? row.label : null;
  const { values: services } = useTagValueServices(accountIds, tagKey, value, month.key, tagFilters);
  const { resources } = useTagValueResources(accountIds, tagKey, value, month.key, tagFilters);
  const symbol = currencySymbolFor(currency);
  const serviceRows = useMemo(() => {
    const byService = new Map<string, { mtd: number; lm: number }>();
    (services.data || [])
      .filter((r) => r.currency === currency)
      .forEach((r) => {
        const name = r.kind === 'value' || r.kind === 'other_values' ? r.value || 'Other services' : 'Untagged';
        const acc = byService.get(name) || { mtd: 0, lm: 0 };
        acc.mtd += r.mtdSpend;
        acc.lm += r.lmSamePeriodSpend;
        byService.set(name, acc);
      });
    return [...byService.entries()].map(([service, v]) => ({ service, ...v })).sort((a, b) => b.mtd - a.mtd);
  }, [services.data, currency]);
  const topResources = (resources.data || []).filter((r) => r.currency === currency).sort((a, b) => b.mtdSpend - a.mtdSpend);
  const valueTotal = row?.mtd || 0;
  const serviceHeaders = [
    { name: 'Service', width: '34%' },
    { name: month.label.column, align: 'right', width: '18%' },
    { name: month.label.vsShort, align: 'right', width: '18%' },
    { name: `Share of ${row?.label || ''}`, width: '30%' },
  ];
  const serviceData = serviceRows.map((s) => [
    { component: <Box sx={{ fontSize: ds.text.body, color: ds.gray[700] }}>{s.service}</Box> },
    { component: <Box sx={num}>{formatMoney(s.mtd, symbol)}</Box> },
    {
      component: (
        <Box sx={{ ...num, color: s.mtd - s.lm > 0 ? ds.red[600] : s.mtd - s.lm < 0 ? ds.green[600] : ds.gray[500] }}>
          {s.mtd - s.lm > 0 ? '+' : ''}
          {formatMoney(s.mtd - s.lm, symbol)}
        </Box>
      ),
    },
    {
      component: <ProgressBar value={valueTotal > 0 ? Math.max(0, Math.min(100, (s.mtd / valueTotal) * 100)) : 0} size='sm' tone='info' showValue />,
    },
  ]);
  const resourceHeaders = [
    { name: 'Resource', width: '50%' },
    { name: 'Service', width: '30%' },
    { name: month.label.column, align: 'right', width: '20%' },
  ];
  const resourceData = topResources.slice(0, 10).map((r) => [
    {
      component: (
        <Box sx={{ display: 'flex', flexDirection: 'column', minWidth: 0 }}>
          <Box component='span' sx={{ fontSize: ds.text.body, color: ds.gray[700], overflow: 'hidden', textOverflow: 'ellipsis' }}>
            {r.resourceName || r.resourceId}
          </Box>
          {r.resourceName && <Caption>{r.resourceId}</Caption>}
        </Box>
      ),
    },
    { component: <Box sx={{ fontSize: ds.text.body, color: ds.gray[600] }}>{r.service || '—'}</Box> },
    { component: <Box sx={num}>{formatMoney(r.mtdSpend, symbol)}</Box> },
  ]);
  const csv = () => ({
    fileName: `${keyLabel}-${row?.label || ''}.csv`.replace(/[^\w.-]+/g, '-'),
    table: {
      header: [['Resource', 'Resource id', 'Service', `${month.label.column} (${currency})`]],
      data: topResources.map((r) => [csvText(r.resourceName || ''), csvText(r.resourceId), csvText(r.service || ''), csvMoney(r.mtdSpend)]),
    },
  });
  return (
    <CustomDrawer open={open} onClose={onClose} title={`${keyLabel} = ${row?.label || ''}`} width='52%' resizable={false}>
      {row && (
        <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4], p: ds.space[4] }}>
          <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
            <Caption>
              {currency} · {row.accounts} account{row.accounts === 1 ? '' : 's'} · {row.resources.toLocaleString('en-US')} resources
            </Caption>
            <Box sx={{ ml: 'auto', display: 'flex', gap: ds.space[2] }}>
              <Button size='sm' id='spend-tag-value-filter' onClick={onFilter}>
                Filter by {row.label}
              </Button>
              {resources.status === 'ok' && <DownloadButton id='spend-tag-value-download' size='sm' onClick={csv} />}
            </Box>
          </Box>
          <Box sx={{ display: 'grid', gridTemplateColumns: 'repeat(2, minmax(0, 1fr))', gap: ds.space[3] }}>
            <Tile>
              <Stat
                label={month.label.spendTitle}
                value={formatMoney(row.mtd, symbol)}
                delta={
                  row.changePct !== null
                    ? {
                        value: `${Math.abs(row.changePct).toFixed(1)}%`,
                        direction: row.change > 0 ? 'up' : row.change < 0 ? 'down' : 'flat',
                        tone: row.change > 0 ? 'waste' : 'savings',
                        period: `${month.label.vsLong} (${formatMoney(row.lm, symbol)})`,
                      }
                    : undefined
                }
                sub={row.changePct === null ? <Caption>new {month.label.phrase}</Caption> : undefined}
              />
            </Tile>
            <Tile>
              <Stat
                label={`Share of the ${currency} bill`}
                value={`${pctLabel(row.share)}%`}
                sub={<Caption>of {formatMoney(billTotal, symbol)}</Caption>}
              />
            </Tile>
          </Box>
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
            <SectionLabel>Accounts</SectionLabel>
            <CustomTable
              id='spend-tag-value-accounts'
              headers={[
                { name: 'Account', width: '50%' },
                { name: month.label.column, align: 'right', width: '20%' },
                { name: '', width: '30%' },
              ]}
              tableData={row.byAccount.map((a) => [
                {
                  component: (
                    <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
                      <CloudProviderIcon cloud_provider={accounts[a.accountId]?.cloud_provider || ''} width='16px' height='16px' />
                      <Box component='span' sx={{ fontSize: ds.text.body, color: ds.gray[700] }}>
                        {accounts[a.accountId]?.account_name || a.accountId}
                      </Box>
                    </Box>
                  ),
                },
                { component: <Box sx={num}>{formatMoney(a.mtd, symbol)}</Box> },
                {
                  component: (
                    <Button tone='link' size='sm' id={`spend-tag-value-account-${a.accountId}`} onClick={() => onAccount(a.accountId)}>
                      Filter to this account →
                    </Button>
                  ),
                },
              ])}
            />
          </Box>
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
            <SectionLabel>Services</SectionLabel>
            {services.status === 'loading' && <Skeleton.TableRow columns={4} />}
            {services.status === 'ok' && <CustomTable id='spend-tag-value-services' headers={serviceHeaders} tableData={serviceData} />}
          </Box>
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
            <SectionLabel>Top resources</SectionLabel>
            {resources.status === 'loading' && <Skeleton.TableRow columns={3} />}
            {resources.status === 'ok' && <CustomTable id='spend-tag-value-resources' headers={resourceHeaders} tableData={resourceData} />}
            {resources.status === 'ok' && topResources.length > 10 && <Caption>+ {topResources.length - 10} more in the CSV</Caption>}
          </Box>
        </Box>
      )}
    </CustomDrawer>
  );
};

export const AllocationView = ({
  scopedIds,
  accounts,
  windows,
  layout,
  onRetrySpend,
  tagFilter,
  onTagFilter,
  onAccountFilter,
  splitKey,
  onSplitKey,
}: {
  scopedIds: string[];
  accounts: Band<Record<string, SpendAccount>>;
  windows: Band<SpendWindow[]>;
  layout: ReactNode;
  onRetrySpend: () => void;
  tagFilter: SpendTagFilter | null;
  onTagFilter: (filter: SpendTagFilter | null) => void;
  onAccountFilter: (accountId: string) => void;
  /** The split key a link or a pick set; null opens on the best-covered key, NO_SPLIT_PARAM on the overview. */
  splitKey: string | null;
  onSplitKey: (key: string | null) => void;
}) => {
  const month = useSpendMonth();
  const accountMap = useMemo(() => accounts.data || {}, [accounts.data]);
  const isCluster = useCallback((id: string) => isK8s(accountMap[id]?.cloud_provider || ''), [accountMap]);
  const cloudIds = useMemo(
    () => (accounts.status === 'ok' ? scopedIds.filter((id) => !isCluster(id)) : null),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [accounts.status, JSON.stringify(scopedIds), accountMap]
  );
  const picked = splitKey === NO_SPLIT_PARAM ? NO_SPLIT : splitKey;
  const setPicked = (key: string | null) => onSplitKey(key === NO_SPLIT ? NO_SPLIT_PARAM : key);
  const [drawer, setDrawer] = useState<{ currency: string; service: string } | null>(null);
  const [valueDrawer, setValueDrawer] = useState<{ currency: string; row: SplitRow } | null>(null);
  const filters = useMemo(() => (tagFilter ? [{ key: tagFilter.key, value: tagFilter.value }] : []), [tagFilter]);
  const windowTotals = useMemo(() => (windows.data ? cloudTotals(windows.data, isCluster) : []), [windows.data, isCluster]);

  const { keys, retryKeys } = useTagKeys(cloudIds, month.key, filters);
  const providersOf = useMemo(() => {
    const byKey = new Map<string, Set<string>>();
    (keys.data || []).forEach((r) => {
      const set = byKey.get(r.key) || new Set<string>();
      set.add(accountMap[r.accountId]?.cloud_provider || '');
      byKey.set(r.key, set);
    });
    return (key: string) => [...(byKey.get(key) || [])].filter(Boolean).sort();
  }, [keys.data, accountMap]);
  // A key only splits the bills of the clouds that use it: picking a GCP label
  // leaves AWS and Azure accounts out instead of counting them as untagged.
  const providerOf = useCallback((id: string) => accountMap[id]?.cloud_provider || '', [accountMap]);
  const accountsForKey = useCallback(
    (key: string | null) => {
      if (!key || !cloudIds) return cloudIds;
      const providers = providersOf(key);
      return providers.length ? cloudIds.filter((id) => providers.includes(providerOf(id))) : cloudIds;
    },
    [cloudIds, providersOf, providerOf]
  );
  const totalsFor = useMemo(() => {
    const cache = new Map<string, CurrencyTotal[]>();
    return (key: string) => {
      const providers = providersOf(key).join(',');
      if (!cache.has(providers)) {
        cache.set(
          providers,
          windows.data ? cloudTotals(windows.data, (id) => isCluster(id) || (providers !== '' && !providers.split(',').includes(providerOf(id)))) : []
        );
      }
      return cache.get(providers) || [];
    };
  }, [windows.data, providersOf, providerOf, isCluster]);
  // Under a tag filter the bill is the filtered spend: each currency's total is
  // what its key rows cover for the filter key, which every filtered line carries.
  const filterTotals = useMemo((): CurrencyTotal[] => {
    if (!tagFilter) return windowTotals;
    const byCurrency = new Map<string, { mtd: number; ids: Set<string> }>();
    (keys.data || [])
      .filter((r) => r.key === tagFilter.key)
      .forEach((r) => {
        const t = byCurrency.get(r.currency) || { mtd: 0, ids: new Set<string>() };
        t.mtd += r.covered;
        t.ids.add(r.accountId);
        byCurrency.set(r.currency, t);
      });
    return windowTotals
      .filter((t) => byCurrency.has(t.currency))
      .map((t) => ({ ...t, mtd: byCurrency.get(t.currency)?.mtd || 0, lm: 0, accounts: byCurrency.get(t.currency)?.ids.size || 0 }));
  }, [tagFilter, windowTotals, keys.data]);
  // The bill a key is measured against: its clouds' bill, or under a tag filter
  // its clouds' filtered spend (what the filter key covers there, since every
  // filtered line carries it). Chips, overview and split all read this.
  const totalsForKey = useMemo(() => {
    if (!tagFilter) return totalsFor;
    return (key: string): CurrencyTotal[] => {
      const providers = providersOf(key);
      const byCurrency = new Map<string, { mtd: number; ids: Set<string> }>();
      (keys.data || [])
        .filter((r) => r.key === tagFilter.key && (providers.length === 0 || providers.includes(providerOf(r.accountId))))
        .forEach((r) => {
          const t = byCurrency.get(r.currency) || { mtd: 0, ids: new Set<string>() };
          t.mtd += r.covered;
          t.ids.add(r.accountId);
          byCurrency.set(r.currency, t);
        });
      return windowTotals
        .filter((t) => byCurrency.has(t.currency))
        .map((t) => ({ ...t, mtd: byCurrency.get(t.currency)?.mtd || 0, lm: 0, accounts: byCurrency.get(t.currency)?.ids.size || 0 }));
    };
  }, [tagFilter, totalsFor, providersOf, providerOf, keys.data, windowTotals]);
  const coverage = useMemo(
    () =>
      buildKeyCoverage(keys.data || [], filterTotals, (key, currency) => totalsForKey(key).find((t) => t.currency === currency)?.mtd).filter(
        (k) => !tagFilter || k.key !== tagFilter.key
      ),
    [keys.data, filterTotals, tagFilter, totalsForKey]
  );
  const ready = keys.status === 'ok' && windows.status === 'ok';
  const tagKey = !ready || picked === NO_SPLIT ? null : picked && coverage.some((k) => k.key === picked) ? picked : defaultTagKey(coverage);
  const pickKey = (key: string | null) => setPicked(key === null ? NO_SPLIT : key);
  const keyAccountIds = useMemo(() => accountsForKey(tagKey), [tagKey, accountsForKey]);
  const totals = useMemo(() => (tagKey ? totalsForKey(tagKey) : filterTotals), [tagKey, filterTotals, totalsForKey]);
  const { values, retryValues } = useTagValues(keyAccountIds, tagKey, month.key, filters);
  // Each account's bill per currency: its whole bill, or under a tag filter
  // its filtered spend, which the split's rows add up to.
  const accountBills = useMemo(() => {
    const out: Record<string, Record<string, number>> = {};
    const add = (currency: string, accountId: string, amount: number) => {
      out[currency] = out[currency] || {};
      out[currency][accountId] = (out[currency][accountId] || 0) + amount;
    };
    if (tagFilter) (values.data || []).forEach((r) => add(r.currency || 'USD', r.accountId, r.mtdSpend));
    else (windows.data || []).forEach((w) => add(w.currency || 'USD', w.accountId, w.mtdSpend));
    return out;
  }, [tagFilter, values.data, windows.data]);
  const allProviders = useMemo(() => [...new Set((cloudIds || []).map(providerOf).filter(Boolean))].sort(), [cloudIds, providerOf]);
  // Names the clouds in scope a key leaves out. A cloud whose tags we do not read
  // says so, rather than reading as untagged.
  const leftOutNote = useCallback(
    (key: string) => {
      const used = providersOf(key);
      if (used.length === 0) return '';
      const left = allProviders.filter((p) => !used.includes(p));
      if (left.length === 0) return '';
      const notRead = left.filter(tagsNotRead);
      const noLine = left.filter((p) => !tagsNotRead(p));
      return [
        `${used.map(providerLabel).join(' and ')} accounts only`,
        ...(noLine.length ? [`${noLine.map(providerLabel).join(' and ')} ${noLine.length === 1 ? 'has' : 'have'} no line with this key`] : []),
        ...(notRead.length ? [`${notRead.map(providerLabel).join(' and ')} tags aren't read yet`] : []),
      ].join(' · ');
    },
    [providersOf, allProviders]
  );
  const scopeNote = tagKey ? leftOutNote(tagKey) : '';
  const selected = coverage.find((k) => k.key === tagKey);
  const keyLabel = selected?.label || '';
  const blocks = useMemo(() => (values.data && tagKey ? buildSplit(values.data, totals, keyLabel) : []), [values.data, totals, keyLabel, tagKey]);

  const coverageStatus: BandStatus = accounts.status === 'error' ? 'error' : windows.status !== 'ok' ? windows.status : keys.status;
  const splitStatus: BandStatus = windows.status !== 'ok' ? windows.status : values.status;
  const splitCsv = () => ({
    fileName: `spend-by-${keyLabel}.csv`.replace(/[^\w.-]+/g, '-'),
    table: {
      header: [['Currency', csvText(keyLabel), month.label.column, month.label.samePeriod, 'Share %', 'Accounts', 'Resources']],
      data: blocks.flatMap((block) =>
        block.rows.map((r) => [
          block.currency,
          csvText(r.label),
          csvMoney(r.mtd),
          csvMoney(r.lm),
          r.share.toFixed(1),
          String(r.accounts),
          String(r.resources),
        ])
      ),
    },
  });
  // The "Only" picker: any key first, then that key's values, read for the
  // clouds that use the key.
  const [filterKey, setFilterKey] = useState<string | null>(null);
  // Grouped by the cloud that uses the key; coverage only orders the list, the
  // value count says what the next picker offers.
  const filterKeyOptions = useMemo(
    () =>
      coverage.map((k) => {
        const providers = providersOf(k.key);
        return {
          value: k.key,
          label: `${k.label} · ${k.valueCount.toLocaleString('en-US')} value${k.valueCount === 1 ? '' : 's'}`,
          group: providers.length === 1 ? providers[0] : providers.length > 1 ? 'Several clouds' : 'Other',
        };
      }),
    [coverage, providersOf]
  );
  const filterKeyLabel = coverage.find((k) => k.key === filterKey)?.label || '';
  const { values: filterValues } = useTagValues(filterKey ? accountsForKey(filterKey) : null, filterKey, month.key);
  const filterValueOptions = useMemo(
    () =>
      (filterValues.data || [])
        .filter((r) => r.kind === 'value' && r.value)
        .reduce<{ value: string; mtd: number }[]>((acc, r) => {
          const hit = acc.find((x) => x.value === r.value);
          if (hit) hit.mtd += r.mtdSpend;
          else acc.push({ value: r.value as string, mtd: r.mtdSpend });
          return acc;
        }, [])
        .sort((a, b) => b.mtd - a.mtd)
        .map((v) => ({ value: v.value, label: v.value })),
    [filterValues.data]
  );
  const applyFilter = useCallback(
    (key: string, label: string, value: string) => {
      onTagFilter({ key, value, label: `${label} = ${value}` });
      setFilterKey(null);
      setValueDrawer(null);
    },
    [onTagFilter]
  );

  if (cloudIds && cloudIds.length === 0) {
    return (
      <Card
        id='spend-allocation-view'
        variant='outlined'
        size='md'
        header={<BandHeader icon={LocalOfferOutlinedIcon} title='Tags' action={layout} />}
      >
        <EmptyState
          id='spend-allocation-no-cloud'
          size='inline'
          title='No cloud accounts in this scope'
          description='Spend by tag reads cloud bills. Kubernetes clusters are left out, because their cost is an estimate of compute already on a cloud bill.'
        />
      </Card>
    );
  }

  return (
    <Card
      id='spend-allocation-view'
      variant='outlined'
      size='md'
      header={
        <BandHeader
          icon={LocalOfferOutlinedIcon}
          title='Tags'
          subtitle={`${month.label.possessive} cloud bill by tag · Kubernetes clusters are left out`}
          action={
            <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
              {!tagFilter && filterKeyOptions.length > 0 && (
                <FilterDropdown
                  id='spend-tag-filter-key'
                  label='Filter by tag'
                  placeholder='Pick a tag'
                  sx={{ minWidth: 300 }}
                  grouped
                  groupIcon={(provider: string) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />}
                  options={filterKeyOptions}
                  value={filterKeyOptions.find((o) => o.value === filterKey) ?? null}
                  onSelect={(_: unknown, opt: { value: string } | null) => setFilterKey(opt?.value || null)}
                />
              )}
              {!tagFilter && filterKey && (
                <FilterDropdown
                  id='spend-tag-filter-value'
                  label='Value'
                  placeholder={filterValues.status === 'loading' ? 'Loading…' : 'Pick a value'}
                  sx={{ minWidth: 240 }}
                  options={filterValueOptions}
                  value={null}
                  onSelect={(_: unknown, opt: { value: string } | null) => opt && applyFilter(filterKey, filterKeyLabel, opt.value)}
                />
              )}
              {splitStatus === 'ok' && <DownloadButton id='spend-tag-split-download' size='sm' onClick={splitCsv} />}
              {layout}
            </Box>
          }
        />
      }
    >
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[5] }}>
        {coverageStatus === 'loading' && <Skeleton.TableRow columns={4} />}
        {(coverageStatus === 'error' || coverageStatus === 'denied') && (
          <BandNotice
            status={coverageStatus}
            what='tag coverage'
            denial='Spend needs the Spend permission. A tenant admin can grant it under Admin → Roles.'
            onRetry={windows.status === 'ok' ? retryKeys : onRetrySpend}
          />
        )}
        {coverageStatus === 'ok' && coverage.length === 0 && (
          <EmptyState
            id='spend-tag-empty'
            size='inline'
            title={`No tags on ${month.label.possessive} cloud bill`}
            description='Tags your cloud accounts put on billing lines show up here once the next billing sync brings them in.'
          />
        )}
        {coverageStatus === 'ok' && coverage.length > 0 && (
          <TagKeyPicker coverage={coverage} selected={tagKey} onSelect={pickKey} providersOf={providersOf} />
        )}
        {coverageStatus === 'ok' && coverage.length > 0 && !tagKey && (
          <KeyOverview
            coverage={coverage}
            providersOf={providersOf}
            billFor={(key, currency) => totalsForKey(key).find((t) => t.currency === currency)?.mtd || 0}
            accountsFor={(key) =>
              (keys.data || [])
                .filter((r) => r.key === key && r.covered !== 0)
                .map((r) => ({ accountId: r.accountId, mtd: r.covered }))
                .sort((a, b) => b.mtd - a.mtd)
            }
            accounts={accountMap}
            leftOutNote={leftOutNote}
            onSplit={pickKey}
          />
        )}
        {tagKey && splitStatus === 'loading' && <Skeleton.TableRow columns={6} />}
        {tagKey && (splitStatus === 'error' || splitStatus === 'denied') && (
          <BandNotice
            status={splitStatus}
            what='the split'
            denial='Spend needs the Spend permission.'
            onRetry={windows.status === 'ok' ? retryValues : onRetrySpend}
          />
        )}
        {tagKey &&
          splitStatus === 'ok' &&
          blocks.map((block) => (
            <TagSplitSection
              key={block.currency}
              block={block}
              keyLabel={keyLabel}
              filtered={Boolean(tagFilter)}
              scopeNote={scopeNote}
              accounts={accountMap}
              accountBills={accountBills[block.currency] || {}}
              onFocusAccount={onAccountFilter}
              onOpenValue={(currency, row) => setValueDrawer({ currency, row })}
              onOpenService={(currency, service) => setDrawer({ currency, service })}
            />
          ))}
      </Box>
      {tagKey && cloudIds && (
        <UntaggedResourcesDrawer
          open={drawer !== null}
          onClose={() => setDrawer(null)}
          accountIds={keyAccountIds || cloudIds}
          tagKey={tagKey}
          keyLabel={keyLabel}
          currency={drawer?.currency || ''}
          service={drawer?.service || null}
          accounts={accountMap}
          tagFilters={filters}
        />
      )}
      {tagKey && cloudIds && (
        <TagValueDrawer
          open={valueDrawer !== null}
          onClose={() => setValueDrawer(null)}
          accountIds={keyAccountIds || cloudIds}
          tagKey={tagKey}
          keyLabel={keyLabel}
          currency={valueDrawer?.currency || ''}
          row={valueDrawer?.row || null}
          billTotal={blocks.find((b) => b.currency === valueDrawer?.currency)?.total || 0}
          accounts={accountMap}
          onFilter={() => valueDrawer && tagKey && applyFilter(tagKey, keyLabel, valueDrawer.row.label)}
          onAccount={(accountId) => {
            setValueDrawer(null);
            onAccountFilter(accountId);
          }}
          tagFilters={filters}
        />
      )}
    </Card>
  );
};
