/**
 * CloudCostSummary — DS-migrated, service-agnostic Cost Summary panel for the
 * cloud-account Summary tabs (EC2, RDS, S3, ECS, CloudFoundry).
 *
 * Mirrors the typography and Stat-based composition used in
 * `CloudAccountSummary.tsx` so the cloud-account Summary surface looks
 * consistent across the parent page and the per-service pages.
 *
 * Renders Monthly forecast / Current Month (MTD) / the month's breakdown in one
 * DSCard, and a green-tinted Savings card that is always rendered — when there
 * are no estimated savings, it shows a "No savings available" placeholder
 * instead of the figure (mirrors CloudAccountSummary's parity behaviour).
 *
 * Spend figures come from `spend_window` (spend_windows_v2), the same month,
 * comparison and projection every other spend screen shows. Spend is charges
 * plus adjustments (discounts, Savings Plan negations), before credits; credits
 * are listed, never subtracted.
 */
import React from 'react';
import { Box, Stack, Typography, useMediaQuery } from '@mui/material';
import InfoOutlinedIcon from '@mui/icons-material/InfoOutlined';
import DSCard from '@ui/Card';
import DsTooltip from '@ui/Tooltip';
import { Stat } from '@ui/Stat';
import { Trend } from '@ui/Trend';
import Currency from '@shared/format/Currency';
import DoughnutChart from '@shared/charts/DoughnutChart';
import { formatNumber } from '@lib/formatter';
import { currencySymbolFor, formatDataThrough, monthNames, type SpendWindow } from '@api1/spend-windows';
import { ds, resolveColor, withAlpha } from '@utils/colors';

interface CloudCostSummaryProps {
  clusterSummary?: any;
  currencySymbol?: string;
  /**
   * Prefix for the forecast / month-to-date stat ids (`<prefix>-monthly-forecast`,
   * `<prefix>-current-month`). Only the account Summary tab sets it — they are
   * anchors for the "Explore Cloud" guide, and the EC2/RDS/S3/ECS tabs reuse this
   * component, so a fixed id could appear twice.
   */
  idPrefix?: string;
}

const MONTHLY_FORECAST_TOOLTIP =
  'Projected month-end spend: this month so far, plus the median day of the last 7 for each day left. Spend is charges plus discounts and adjustments, before credits. Percentage compares to last month.';
const SAVINGS_TOOLTIP =
  "Savings are estimated by the cloud provider based on the account's full usage. On newly connected accounts they may appear higher than visible spend until cost reports accumulate enough history.";

// Section heading — `bodyLg + medium + gray[700]` exactly matches
// `CloudAccountSummary.SectionHeading`. Rendered inside DSCard's `header` slot;
// DSCard owns the divider + spacing below the heading.
const SectionTitle = ({ children }: { children: React.ReactNode }) => (
  <Typography sx={{ fontSize: ds.text.bodyLg, fontWeight: ds.weight.medium, color: ds.gray[700] }}>{children}</Typography>
);

// Bumps a Stat's label one weight notch (regular → medium). Selector targets the
// label Typography (`component='span'`) inside Stat's header row only — value
// uses `component='div'` and `sub` Typographies live outside the header row.
const STAT_LABEL_BOLD_SX = {
  '& > div:first-of-type span.MuiTypography-root': { fontWeight: 'var(--ds-font-weight-medium)' },
};

const NoDataInline = () => <Typography sx={{ color: ds.gray[500], fontSize: ds.text.caption }}>No data available</Typography>;

const SubCaption = ({ label, currency, value }: { label: string; currency: string; value: number | null }) =>
  value !== null && value > 0 ? (
    <Box sx={{ display: 'inline-flex', alignItems: 'baseline', gap: ds.space[1] }}>
      <Typography component='span' sx={{ fontSize: ds.text.caption, color: ds.gray[500] }}>
        {label}:
      </Typography>
      <Currency prefix={currency} value={value} />
    </Box>
  ) : (
    <Typography component='span' sx={{ fontSize: ds.text.caption, color: ds.gray[500] }}>
      {label}: No data
    </Typography>
  );

export function CloudCostSummary({ clusterSummary = {}, currencySymbol: accountSymbol = '$', idPrefix }: CloudCostSummaryProps) {
  const smallScreen = useMediaQuery('(max-width:1440px)');

  const spendWindow: SpendWindow | null = clusterSummary?.spend_window ?? null;
  // The figures are in the row's own currency; the account-level symbol is only
  // the fallback for when no row came back.
  const currencySymbol = spendWindow?.currency ? currencySymbolFor(spendWindow.currency, accountSymbol) : accountSymbol;
  const unavailable = Boolean(clusterSummary?.spend_unavailable);
  const hasMonthData = Boolean(spendWindow?.dataThrough);
  const months = monthNames();

  const projected = spendWindow?.projectedMonthEnd ?? null;
  const lastMonth = spendWindow?.lmFullSpend ?? 0;
  const percentageChange = projected !== null && lastMonth !== 0 ? ((projected - lastMonth) * 100) / Math.abs(lastMonth) : null;

  // Savings are USD from every producer; only spend is in the billing currency.
  const savingsYearly = (clusterSummary?.recommendation_aggregate?.aggregate?.sum?.estimated_savings || 0) * 12;
  // Both sides are annual run rates: monthly savings × 12 against the projected month × 12.
  const yearlySpendRunRate = projected !== null ? projected * 12 : 0;
  // A USD saving over a non-USD spend is not a percentage, so the doughnut hides.
  const savingsPercentage =
    currencySymbol === '$' && savingsYearly > 0 && yearlySpendRunRate > 1 ? Math.min(Math.round((savingsYearly * 100) / yearlySpendRunRate), 100) : 0;

  const unavailableInline = <Typography sx={{ color: ds.gray[500], fontSize: ds.text.caption }}>Couldn&apos;t load spend</Typography>;

  const renderForecastValue = () => {
    if (unavailable) return unavailableInline;
    if (projected === null) return <NoDataInline />;
    return (
      <Box display='flex' alignItems='center' gap={ds.space[1]}>
        <Currency prefix={currencySymbol} value={projected} />
        {percentageChange !== null && Math.abs(percentageChange) < 1000 && (
          <Trend sign={percentageChange > 0 ? -1 : 1} value={Math.abs(percentageChange)} width='auto' />
        )}
      </Box>
    );
  };

  const renderMonthValue = () => {
    if (unavailable) return unavailableInline;
    if (!spendWindow) return <NoDataInline />;
    if (!hasMonthData) return <Typography sx={{ color: ds.gray[500], fontSize: ds.text.caption }}>No {months.current} data yet</Typography>;
    return <Currency prefix={currencySymbol} value={spendWindow.mtdSpend} />;
  };

  const monthSub =
    spendWindow?.dataThrough && spendWindow.runRateDaily !== null ? (
      <Box sx={{ display: 'inline-flex', alignItems: 'baseline', gap: ds.space[1] }}>
        <Typography component='span' sx={{ fontSize: ds.text.caption, color: ds.gray[500] }}>
          Through {formatDataThrough(spendWindow.dataThrough)} · run rate:
        </Typography>
        <Currency prefix={currencySymbol} value={spendWindow.runRateDaily} suffix='/day' />
      </Box>
    ) : undefined;

  // The breakdown explains the headline; with no adjustments or credits it would
  // only repeat it.
  const showBreakdown = hasMonthData && spendWindow !== null && (spendWindow.mtdAdjustments !== 0 || spendWindow.mtdCredits !== 0);
  const BreakdownLine = ({ label, value, tone }: { label: string; value: number; tone?: 'savings' }) => (
    <Typography component='span' sx={{ fontSize: ds.text.small, color: tone === 'savings' ? ds.green[600] : ds.gray[700] }}>
      {label}: {value < 0 ? '-' : ''}
      {currencySymbol}
      {formatNumber(Math.abs(value))}
    </Typography>
  );

  return (
    <Stack gap={ds.space[2]}>
      <DSCard size='md' elevation='flat' header={<SectionTitle>Cost Summary</SectionTitle>}>
        <Stack direction='column' gap={ds.space[4]}>
          <Stat
            id={idPrefix ? `${idPrefix}-monthly-forecast` : undefined}
            size='md'
            label='Monthly forecast'
            sx={STAT_LABEL_BOLD_SX}
            info={{ tooltip: MONTHLY_FORECAST_TOOLTIP }}
            value={renderForecastValue()}
            sub={unavailable ? undefined : <SubCaption label='Last month' currency={currencySymbol} value={lastMonth > 0 ? lastMonth : null} />}
          />
          <Stat
            id={idPrefix ? `${idPrefix}-current-month` : undefined}
            size='md'
            label='Current Month (MTD)'
            sx={STAT_LABEL_BOLD_SX}
            value={renderMonthValue()}
            sub={monthSub}
          />
          {showBreakdown && spendWindow && (
            <Stat
              size='md'
              label='This month, before credits'
              sx={STAT_LABEL_BOLD_SX}
              value={
                <Box sx={{ display: 'inline-flex', flexDirection: 'column', gap: ds.space[1] }}>
                  <BreakdownLine label='Charges' value={spendWindow.mtdCharges} />
                  {spendWindow.mtdAdjustments !== 0 && (
                    <BreakdownLine label='Discounts and adjustments' value={spendWindow.mtdAdjustments} tone='savings' />
                  )}
                  {spendWindow.mtdCredits !== 0 && <BreakdownLine label='Credits (not deducted)' value={spendWindow.mtdCredits} tone='savings' />}
                </Box>
              }
            />
          )}
        </Stack>
      </DSCard>

      {/* Savings card — always rendered for layout parity with the parent cost
          card. When there's no estimated savings to show, the figure is replaced
          with a "No savings available" placeholder (mirrors CloudAccountSummary),
          and the doughnut chart is suppressed via its own savingsPercentage>0 gate. */}
      <DSCard
        size='md'
        elevation='flat'
        sx={{
          display: 'flex',
          alignItems: 'center',
          justifyContent: smallScreen ? 'space-between' : 'flex-start',
          flexWrap: 'wrap',
          gap: ds.space[6],
          border: `1px solid ${ds.green[200]}`,
          backgroundColor: ds.green[100],
        }}
      >
        <Box
          sx={{
            display: 'flex',
            alignItems: 'center',
            justifyContent: smallScreen ? 'space-between' : 'flex-start',
            gap: ds.space[5],
            flexGrow: smallScreen ? 1 : 0,
          }}
        >
          <Box display='flex' flexDirection='column'>
            <Box display='flex' alignItems='center' gap={ds.space[1]}>
              <Typography sx={{ color: ds.gray[600], fontSize: ds.text.small, fontWeight: 'var(--ds-font-weight-medium)' }}>Savings</Typography>
              <DsTooltip title={SAVINGS_TOOLTIP} arrow>
                <InfoOutlinedIcon sx={{ fontSize: 14, color: ds.gray[400], cursor: 'help' }} />
              </DsTooltip>
            </Box>
            {savingsYearly > 0 ? (
              <Currency prefix='$' value={savingsYearly} suffix='/yr' />
            ) : (
              <Typography sx={{ color: ds.gray[500], fontSize: ds.text.caption }}>No savings available</Typography>
            )}
            <Typography sx={{ fontSize: ds.text.caption, color: ds.gray[500] }}>estimated 12 mos{currencySymbol !== '$' ? ' · USD' : ''}</Typography>
          </Box>
          {savingsPercentage > 0 && (
            <DoughnutChart
              values={[savingsPercentage, 100 - savingsPercentage]}
              displayValue={String(Math.round(savingsPercentage))}
              size={60}
              cutout='75%'
              borderWidth={0}
              borderRadius={0}
              colors={(() => {
                const c = resolveColor(String(ds.green[400]));
                return [c, withAlpha(c, 0.44)];
              })()}
            />
          )}
        </Box>
      </DSCard>
    </Stack>
  );
}

export default CloudCostSummary;
