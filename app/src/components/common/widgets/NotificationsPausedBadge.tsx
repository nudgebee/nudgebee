import React from 'react';
import { Box } from '@mui/material';
import NotificationsOffOutlinedIcon from '@mui/icons-material/NotificationsOffOutlined';
import { Chip } from '@ui/Chip';
import Tooltip from '@ui/Tooltip';
import { maintenanceInfoFor } from './maintenanceNote';

export interface NotificationsPausedBadgeProps {
  /** Score factors (object or JSON string); the badge shows only when notifications_paused is true. */
  scoreFactors?: unknown;
  /** 'full' = "Notifications paused" (panels; the tooltip names the maintenance window); 'compact' = "Paused" (table cells). */
  size?: 'full' | 'compact';
}

/**
 * Hint that a maintenance-window rule (#44131) paused this alert's notifications. Priority,
 * incidents, automations and AI investigation are unchanged, so the badge sits beside the
 * triage priority without altering it. The tooltip names the rule and the window.
 */
const NotificationsPausedBadge: React.FC<NotificationsPausedBadgeProps> = ({ scoreFactors, size = 'full' }) => {
  const info = maintenanceInfoFor(scoreFactors as Record<string, any> | string | null | undefined);
  if (!info) return null;

  const rule = info.name ? `Maintenance window: ${info.name}` : 'Maintenance window';
  const desc = [info.window, 'Fired inside the window, so no notification was sent. Priority is unchanged.'].filter(Boolean).join(' · ');

  return (
    <Tooltip variant='explainer' title={rule} desc={desc}>
      <Box component='span' data-testid='notifications-paused-badge' sx={{ display: 'inline-flex' }}>
        <Chip variant='tag' size='xs' tone='subtle' icon={<NotificationsOffOutlinedIcon />} aria-label='Notifications paused by a maintenance window'>
          {size === 'compact' ? 'Paused' : 'Notifications paused'}
        </Chip>
      </Box>
    </Tooltip>
  );
};

export default NotificationsPausedBadge;
