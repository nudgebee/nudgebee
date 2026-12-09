import * as React from 'react';
import { Box, Typography } from '@mui/material';
import { Card } from '@ui/Card';
import Tooltip from '@ui/Tooltip';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import type { OnboardingItemStatus, OnboardingPanelStatus } from '@lib/onboardingReadiness';

/**
 * The Setup page's right-hand summary: overall progress, then only what is
 * connected and working, then one line naming what nothing has been added for.
 * In-progress and failing connections are left to the checklist beside it,
 * which already shows each with its state.
 */

export interface SetupSummaryValue {
  text: string;
  /** `CloudProviderIcon` key: the account's cloud provider, or the integration's route. */
  icon?: string;
}

export interface SetupSummaryRow {
  itemId: string;
  panelId: string;
  name: string;
  values: SetupSummaryValue[];
}

export interface SetupSummaryData {
  rows: SetupSummaryRow[];
  notSetUp: string[];
  /** Titles of the essential panels not done yet — same rule as `essentialTotal` in `evaluateOnboarding`. */
  essentialsLeft: string[];
}

const isDone = (item: OnboardingItemStatus, label: string): boolean => {
  if (item.missingDefaultChannel?.includes(label)) return false;
  return (item.connectedByState?.[label] ?? item.state) === 'done';
};

export const summarizeSetup = (panels: OnboardingPanelStatus[]): SetupSummaryData => {
  const rows: SetupSummaryRow[] = [];
  const notSetUp: string[] = [];
  panels.forEach((panel) => {
    panel.items.forEach((item) => {
      if (item.planned) return;
      const values: SetupSummaryValue[] =
        item.accounts && item.accounts.length > 0
          ? item.accounts.filter((a) => a.state === 'done').map((a) => ({ text: a.label, icon: a.cloudProvider }))
          : item.connectedBy
              .filter((label) => isDone(item, label))
              .map((label) => ({
                text: item.defaultBy?.includes(label) ? `${label} · default` : label,
                icon: item.providers.find((p) => p.label === label)?.route,
              }));
      if (values.length > 0) {
        // Account rows read "Accounts": the item's own name doesn't fit the label column.
        rows.push({ itemId: item.id, panelId: panel.id, name: item.accounts?.length ? 'Accounts' : item.name, values });
      } else if (item.state === 'blank' && item.need !== 'na') {
        notSetUp.push(item.name);
      }
    });
  });
  const essentialsLeft = panels
    .filter((p) => p.tier === 'essential' && p.state !== 'done' && p.items.some((i) => i.required && !i.planned))
    .map((p) => p.title);
  return { rows, notSetUp, essentialsLeft };
};

/** Outlined check, the same mark the checklist's connected chips carry. */
const DoneMark = (): JSX.Element => (
  <svg width={12} height={12} viewBox='0 0 24 24' aria-hidden='true' style={{ flexShrink: 0 }}>
    <circle cx='12' cy='12' r='10' fill='none' stroke='var(--ds-green-500)' strokeWidth='2.5' />
    <path d='M7 12.5l3.2 3.2L17.5 8' fill='none' stroke='var(--ds-green-500)' strokeWidth='2.5' strokeLinecap='round' strokeLinejoin='round' />
  </svg>
);

const RING_SIZE = 72;
const RING_STROKE = 8;

/** `pending`: essentials still missing. `done`: essentials done. */
type SetupTone = 'pending' | 'done';

const TONE_COLORS: Record<SetupTone, { stroke: string; track: string; text: string }> = {
  pending: { stroke: 'var(--ds-amber-500)', track: 'var(--ds-amber-100)', text: 'var(--ds-amber-700)' },
  done: { stroke: 'var(--ds-green-500)', track: 'var(--ds-gray-200)', text: 'var(--ds-gray-500)' },
};

const ProgressRing = ({ percent, tone }: { percent: number; tone: SetupTone }): JSX.Element => {
  const radius = (RING_SIZE - RING_STROKE) / 2;
  const circumference = 2 * Math.PI * radius;
  const clamped = Math.max(0, Math.min(100, percent));
  const colors = TONE_COLORS[tone];
  return (
    <Box sx={{ position: 'relative', width: RING_SIZE, height: RING_SIZE, flexShrink: 0 }}>
      <svg width={RING_SIZE} height={RING_SIZE} viewBox={`0 0 ${RING_SIZE} ${RING_SIZE}`} role='img' aria-label={`${clamped}% set up`}>
        <circle cx={RING_SIZE / 2} cy={RING_SIZE / 2} r={radius} fill='none' stroke={colors.track} strokeWidth={RING_STROKE} />
        <circle
          cx={RING_SIZE / 2}
          cy={RING_SIZE / 2}
          r={radius}
          fill='none'
          stroke={colors.stroke}
          strokeWidth={RING_STROKE}
          strokeLinecap='round'
          strokeDasharray={`${(clamped / 100) * circumference} ${circumference}`}
          transform={`rotate(-90 ${RING_SIZE / 2} ${RING_SIZE / 2})`}
        />
      </svg>
      <Typography
        component='span'
        sx={{
          position: 'absolute',
          inset: 0,
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'center',
          fontFamily: 'var(--ds-font-display)',
          fontSize: 'var(--ds-text-body)',
          fontWeight: 'var(--ds-font-weight-semibold)',
          color: 'var(--ds-gray-700)',
        }}
      >
        {clamped}%
      </Typography>
    </Box>
  );
};

interface SetupSummaryProps {
  panels: OnboardingPanelStatus[];
  percent: number;
  done: number;
  total: number;
  /** The items behind `total`, listed in the count's tooltip. */
  requiredItems?: OnboardingItemStatus[];
  essentialsLeft: number;
  isFreshTenant: boolean;
  onOpenPanel: (panelId: string) => void;
}

/** Hollow circle for a required item that isn't done yet, sized like `DoneMark`. */
const PendingMark = (): JSX.Element => (
  <svg width={12} height={12} viewBox='0 0 24 24' aria-hidden='true' style={{ flexShrink: 0 }}>
    <circle cx='12' cy='12' r='10' fill='none' stroke='var(--ds-gray-400)' strokeWidth='2.5' />
  </svg>
);

const RequiredItemsTooltip = ({ items }: { items: OnboardingItemStatus[] }): JSX.Element => (
  <Box>
    <Typography sx={{ fontSize: 'var(--ds-text-small)', fontWeight: 'var(--ds-font-weight-semibold)', color: 'var(--ds-gray-800)' }}>
      What your modules use
    </Typography>
    <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)', mt: 'var(--ds-space-0)' }}>
      Based on the modules picked under Set up for. Only the essentials are needed to get started.
    </Typography>
    <Box
      component='ul'
      sx={{ listStyle: 'none', m: 0, p: 0, mt: 'var(--ds-space-2)', display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)' }}
    >
      {items.map((item) => {
        const done = item.state === 'done';
        return (
          <Box component='li' key={item.id} sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
            {done ? <DoneMark /> : <PendingMark />}
            <Typography component='span' sx={{ fontSize: 'var(--ds-text-small)', color: done ? 'var(--ds-gray-700)' : 'var(--ds-gray-500)' }}>
              {item.id === 'account' ? 'Accounts' : item.name}
            </Typography>
          </Box>
        );
      })}
    </Box>
  </Box>
);

const SetupSummary = ({
  panels,
  percent,
  done,
  total,
  requiredItems = [],
  essentialsLeft,
  isFreshTenant,
  onOpenPanel,
}: SetupSummaryProps): JSX.Element => {
  const { rows, notSetUp, essentialsLeft: essentialsLeftNames } = summarizeSetup(panels);
  const essentialsLine = isFreshTenant
    ? 'Connect an account to begin'
    : essentialsLeft > 0
    ? `${essentialsLeft} essential ${essentialsLeft === 1 ? 'panel' : 'panels'} left`
    : done < total
    ? 'Essentials are done'
    : 'Everything your modules use is set up';
  const tone: SetupTone = isFreshTenant || essentialsLeft > 0 ? 'pending' : 'done';
  const essentialsColor = TONE_COLORS[tone].text;
  const essentialsWeight = tone === 'pending' ? 'var(--ds-font-weight-medium)' : undefined;

  return (
    <Card size='sm' elevation='flat'>
      <Typography
        sx={{
          fontFamily: 'var(--ds-font-display)',
          fontSize: 'var(--ds-text-body-lg)',
          fontWeight: 'var(--ds-font-weight-semibold)',
          color: 'var(--ds-gray-800)',
        }}
      >
        Set up so far
      </Typography>

      <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-3)', mt: 'var(--ds-space-3)' }}>
        <ProgressRing percent={percent} tone={tone} />
        <Box sx={{ minWidth: 0 }}>
          <Typography data-testid='setup-summary-count' sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-500)' }}>
            <Box
              component='span'
              sx={{
                fontFamily: 'var(--ds-font-display)',
                fontSize: 'var(--ds-text-display)',
                fontWeight: 'var(--ds-font-weight-semibold)',
                color: 'var(--ds-gray-700)',
                lineHeight: 'var(--ds-text-display-lh)',
              }}
            >
              {done}
            </Box>
            <Box component='span' sx={{ fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-gray-500)' }}>
              /{total}
            </Box>{' '}
            {requiredItems.length > 0 ? (
              <Tooltip title={<RequiredItemsTooltip items={requiredItems} />} placement='bottom'>
                <Box
                  component='span'
                  tabIndex={0}
                  aria-label={`${done} of ${total} set up for your modules: ${requiredItems
                    .map((i) => `${i.id === 'account' ? 'Accounts' : i.name} ${i.state === 'done' ? 'done' : 'not done'}`)
                    .join(', ')}`}
                  data-testid='setup-summary-required-info'
                  sx={{ cursor: 'help', textDecoration: 'underline dotted', textUnderlineOffset: '3px' }}
                >
                  set up for your modules
                </Box>
              </Tooltip>
            ) : (
              'set up for your modules'
            )}
          </Typography>
          {!isFreshTenant && essentialsLeft > 0 && essentialsLeftNames.length > 0 ? (
            <Tooltip title={`Still to do: ${essentialsLeftNames.join(', ')}`} placement='bottom'>
              <Typography
                data-testid='setup-summary-essentials-left'
                tabIndex={0}
                sx={{
                  fontSize: 'var(--ds-text-caption)',
                  color: essentialsColor,
                  fontWeight: essentialsWeight,
                  mt: 'var(--ds-space-1)',
                  width: 'fit-content',
                  cursor: 'help',
                  textDecoration: 'underline dotted',
                  textUnderlineOffset: '3px',
                }}
              >
                {essentialsLine}
              </Typography>
            </Tooltip>
          ) : (
            <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: essentialsColor, fontWeight: essentialsWeight, mt: 'var(--ds-space-1)' }}>
              {essentialsLine}
            </Typography>
          )}
        </Box>
      </Box>

      <Box sx={{ mt: 'var(--ds-space-4)', pt: 'var(--ds-space-3)', borderTop: '1px solid var(--ds-gray-200)' }}>
        {rows.length === 0 ? (
          <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-500)' }}>
            Nothing connected yet - start with an account.
          </Typography>
        ) : (
          <Box component='ul' sx={{ listStyle: 'none', m: 0, p: 0, display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)' }}>
            {rows.map((row) => (
              <Box component='li' key={row.itemId}>
                <Box
                  component='button'
                  type='button'
                  data-testid={`setup-summary-row-${row.itemId}`}
                  onClick={() => onOpenPanel(row.panelId)}
                  sx={{
                    width: '100%',
                    display: 'grid',
                    gridTemplateColumns: '104px minmax(0, 1fr)',
                    columnGap: 'var(--ds-space-2)',
                    alignItems: 'start',
                    textAlign: 'left',
                    py: 'var(--ds-space-1)',
                    px: 'var(--ds-space-1)',
                    border: 'none',
                    borderRadius: 'var(--ds-radius-sm)',
                    background: 'none',
                    cursor: 'pointer',
                    '&:hover': { background: 'var(--ds-gray-100)' },
                  }}
                >
                  <Box component='span' sx={{ display: 'flex', alignItems: 'flex-start', gap: 'var(--ds-space-1)', minWidth: 0 }}>
                    {/* Pinned to the first line, so a label that wraps keeps it beside its first word. */}
                    <Box component='span' sx={{ display: 'inline-flex', mt: 'var(--ds-space-1)' }}>
                      <DoneMark />
                    </Box>
                    <Typography component='span' sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-500)' }}>
                      {row.name}
                    </Typography>
                  </Box>
                  <Box component='span' sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)', minWidth: 0 }}>
                    {row.values.map((value) => (
                      <Box component='span' key={value.text} sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)', minWidth: 0 }}>
                        {value.icon && (
                          <Box component='span' sx={{ display: 'inline-flex', flexShrink: 0 }}>
                            <CloudProviderIcon cloud_provider={value.icon} width='16px' height='16px' />
                          </Box>
                        )}
                        <Typography component='span' sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-700)', overflowWrap: 'anywhere' }}>
                          {value.text}
                        </Typography>
                      </Box>
                    ))}
                  </Box>
                </Box>
              </Box>
            ))}
          </Box>
        )}
      </Box>

      {rows.length > 0 && notSetUp.length > 0 && (
        <Typography
          data-testid='setup-summary-not-set-up'
          sx={{
            mt: 'var(--ds-space-3)',
            pt: 'var(--ds-space-3)',
            borderTop: '1px solid var(--ds-gray-200)',
            fontSize: 'var(--ds-text-caption)',
            color: 'var(--ds-gray-500)',
          }}
        >
          Not set up yet: {notSetUp.join(', ')}
        </Typography>
      )}
    </Card>
  );
};

export default SetupSummary;
