import React from 'react';
import KeyboardArrowDownIcon from '@mui/icons-material/KeyboardArrowDown';
import { Box, ButtonBase } from '@mui/material';
import { Divider } from '@ui/Divider';
import { DropdownMenu } from '@ui/DropdownMenu';
import Tooltip from '@ui/Tooltip';
import SafeIcon from '@shared/icons/SafeIcon';
import { RefreshIcon } from '@assets';
import { ds } from '@utils/colors';
import { REFRESH_OFF } from './dashboardRefresh';

/**
 * Refresh now, and how often to do it on its own: one control with two halves.
 *
 * The toolbar carried these as two separate buttons — an icon that refreshed
 * and a pill that set the interval — which read as two unrelated refreshes
 * sitting beside each other. Joining them is what Grafana does, and it also
 * gives the interval somewhere to live that is obviously part of Refresh.
 *
 * Structurally this is `k8s/common/RefreshSubmitButton` (the logs page's "Run
 * Query") in the toolbar's secondary tone rather than the primary one. Worth
 * converging the two into one primitive once a third caller wants the shape.
 */

const BG = 'var(--ds-background-100)';
const BG_HOVER = 'var(--ds-brand-100)';
const TEXT = 'var(--ds-brand-600)';
const BORDER = 'var(--ds-brand-200)';

interface RefreshIntervalButtonProps {
  /** The picker's value: `REFRESH_OFF`, `REFRESH_AUTO`, or an interval such as `5m`. */
  value: string;
  options: { label: string; value: string }[];
  onChange: (next: string) => void;
  onRefreshNow: () => void;
  /**
   * What the timer actually resolved to, shown beside the icon when the chosen
   * value does not say it by itself. Only Auto has one.
   */
  resolved?: string;
  /** What the timer is doing right now — the control itself has room for the interval and nothing else. */
  intervalTooltip: string;
}

const halfSx = {
  display: 'inline-flex',
  alignItems: 'center',
  gap: 'var(--ds-space-1)',
  px: 'var(--ds-space-2)',
  color: TEXT,
  fontSize: 'var(--ds-text-small)',
  fontWeight: 'var(--ds-font-weight-medium)',
  fontFamily: 'var(--ds-font-display)',
  transition: 'background-color 150ms ease',
  '&:hover': { backgroundColor: BG_HOVER },
};

export const RefreshIntervalButton: React.FC<RefreshIntervalButtonProps> = ({
  value,
  options,
  onChange,
  onRefreshNow,
  resolved,
  intervalTooltip,
}) => {
  const current = options.find((option) => option.value === value);

  return (
    <Box
      sx={{
        display: 'inline-flex',
        alignItems: 'stretch',
        height: ds.space[6],
        borderRadius: 'var(--ds-radius-md)',
        overflow: 'hidden',
        backgroundColor: BG,
        border: `1px solid ${BORDER}`,
      }}
    >
      <Tooltip title='Refresh all panels now'>
        <ButtonBase onClick={onRefreshNow} aria-label='Refresh dashboard' data-testid='dashboard-refresh-btn' sx={halfSx}>
          <SafeIcon src={RefreshIcon} alt='refresh' width={16} height={16} />
          {resolved}
        </ButtonBase>
      </Tooltip>

      <Divider orientation='vertical' sx={{ m: 0, borderColor: BORDER }} />

      <DropdownMenu
        align='end'
        trigger={
          /*
           * The tooltip sits inside the button rather than around it:
           * DropdownMenu clones its trigger to attach the open handler, and
           * ds/Tooltip hands its child only a ref — so a Tooltip on the outside
           * would swallow the click and the menu would never open.
           */
          <ButtonBase aria-label='Choose refresh interval' data-testid='dashboard-refresh-interval' sx={{ ...halfSx, px: 0 }}>
            <Tooltip title={intervalTooltip}>
              {/*
               * The span carries this half's padding and fills its height so the
               * tooltip covers the whole half. On the label alone it only
               * answered over the caret, and over the padding either side of it
               * nothing happened.
               */}
              <Box
                component='span'
                sx={{
                  display: 'inline-flex',
                  alignItems: 'center',
                  gap: 'var(--ds-space-1)',
                  px: 'var(--ds-space-2)',
                  height: '100%',
                }}
              >
                {value === REFRESH_OFF ? null : current?.label}
                <KeyboardArrowDownIcon sx={{ fontSize: 'var(--ds-text-body-lg)' }} />
              </Box>
            </Tooltip>
          </ButtonBase>
        }
        items={options.map((option) => ({
          id: `refresh-${option.value}`,
          label: option.label,
          // `active`, not `selected` — DropdownMenu maps it to the row's selected state itself,
          // and an unknown key here is simply dropped, leaving the menu with nothing ticked.
          active: option.value === value,
          onSelect: () => onChange(option.value),
        }))}
      />
    </Box>
  );
};

export default RefreshIntervalButton;
