import React from 'react';
import { Box, Typography } from '@mui/material';
import { CostCallout } from '@ui/CostCallout';
import { formatDataThrough, monthNames } from '@api1/spend-windows';
import type { AccountSpendWindowState } from '@hooks/useAccountSpendWindow';
import { ds } from '@utils/colors';

/**
 * A cluster's spend as the Optimize cards show it: last month's total as the
 * figure, and this month's projected total, through the last final billing
 * day, beneath it. Same rows as the cluster summary.
 */

export const CLUSTER_SPEND_TOOLTIP =
  "This cluster's spend last month, and the projected total for this month: the same figures as the cluster summary. " +
  'This month counts only days whose billing is final.';

const DASH_SIZE: Record<string, string> = { display: ds.text.display, lg: ds.text.heading, md: ds.text.body };

export function ClusterLastMonthSpend({ state, size = 'lg' }: { state: AccountSpendWindowState; size?: 'display' | 'lg' | 'md' }) {
  const { window } = state;
  if (!window) {
    return (
      <Box component='span' sx={{ color: ds.gray[400], fontSize: DASH_SIZE[size], fontWeight: ds.weight.medium }}>
        —
      </Box>
    );
  }
  return <CostCallout size={size} tone='neutral' value={window.lmFullSpend} currency={window.currency || 'USD'} />;
}

export function ClusterProjectedSpend({ state }: { state: AccountSpendWindowState }) {
  const { window, failed } = state;
  const months = monthNames();
  let content: React.ReactNode;
  if (failed) {
    content = "Couldn't load spend";
  } else if (!window) {
    content = 'No billing data yet';
  } else if (!window.dataThrough || window.projectedMonthEnd === null) {
    content = `No ${months.current} data yet`;
  } else {
    content = (
      <>
        Projected {months.current}: <CostCallout size='sm' tone='neutral' value={window.projectedMonthEnd} currency={window.currency || 'USD'} /> ·
        through {formatDataThrough(window.dataThrough)}
      </>
    );
  }
  return (
    <Typography
      component='span'
      sx={{ fontSize: ds.text.caption, color: ds.gray[500], display: 'inline-flex', alignItems: 'baseline', gap: ds.space[1] }}
    >
      {content}
    </Typography>
  );
}
