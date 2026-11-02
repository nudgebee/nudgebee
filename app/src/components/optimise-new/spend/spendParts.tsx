import type { ElementType, ReactNode } from 'react';
import { useRouter } from 'next/router';
import { Box, Typography } from '@mui/material';
import { ds } from '@utils/colors';
import { Card } from '@ui/Card';
import { Button } from '@ui/Button';
import type { BandStatus } from './useSpendData';

// The small building blocks the Spend tab's views share.

export const SectionIcon = ({ icon: Icon }: { icon: ElementType }) => (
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

export const isK8s = (provider: string) => !['aws', 'amazon', 'azure', 'microsoft', 'gcp', 'google'].includes((provider || '').toLowerCase());

export const Caption = ({ children, sx }: { children: ReactNode; sx?: object }) => (
  <Typography component='span' sx={{ fontSize: ds.text.caption, color: ds.gray[500], ...sx }}>
    {children}
  </Typography>
);

export const BandHeader = ({ icon, title, subtitle, action }: { icon: ElementType; title: string; subtitle?: string; action?: ReactNode }) => (
  <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
    <SectionIcon icon={icon} />
    <Typography sx={{ fontSize: ds.text.bodyLg, fontWeight: ds.weight.semibold, color: ds.gray[700] }}>{title}</Typography>
    {subtitle && <Caption>{subtitle}</Caption>}
    {action && <Box sx={{ ml: 'auto' }}>{action}</Box>}
  </Box>
);

export const BandNotice = ({ status, what, denial, onRetry }: { status: BandStatus; what: string; denial: string; onRetry: () => void }) =>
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

export const Tile = ({ children, tone, href, id }: { children: ReactNode; tone?: 'success' | 'danger'; href?: string; id?: string }) => {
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

export const MutedValue = ({ children }: { children: ReactNode }) => (
  <Box component='span' sx={{ fontSize: ds.text.title, fontWeight: ds.weight.medium, color: ds.gray[500] }}>
    {children}
  </Box>
);

export const num = { fontVariantNumeric: 'tabular-nums', fontSize: ds.text.body, color: ds.gray[700] } as const;
