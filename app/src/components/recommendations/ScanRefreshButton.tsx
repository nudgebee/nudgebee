import { useState } from 'react';
import { Box } from '@mui/material';
import SyncIcon from '@mui/icons-material/Sync';
import recommendationApi from '@api1/recommendation';
import { hasWriteAccess } from '@lib/auth';
import { ds } from 'src/utils/colors';
import { Button as DsButton } from '@ui/Button';
import { toast as snackbar } from '@ui/Toast';
import Datetime from '@shared/format/Datetime';

interface ScanRefreshButtonProps {
  /** Account id passed to createRecommendationJob and used to gate by write access. */
  accountId: string | undefined | null;
  /** Server-side job name (e.g. 'krr_scan', 'popeye_scan'). */
  jobName: string;
  /** Used for the button's `id`, `data-testid`, and the keyframe animation name. */
  idPrefix: string;
  /**
   * When the scanner last produced this data — the most recent `updated_at` across the
   * loaded recommendations. Sourced from the recommendation data itself (see
   * latestUpdatedAt) so it stays accurate for every scanner, including the
   * ml-k8s-server / recommendation-service ones that never wrote the legacy
   * schedule_jobs.last_exec_time_sec field this button used to read.
   */
  lastRefreshed?: string | number | Date | null;
  /** Awaited before the scan is queued, so a status line can note the scan it replaces. */
  beforeQueue?: () => Promise<unknown>;
  /** Called once the scan was queued, for a status line that watches it start. */
  onQueued?: () => void;
}

/**
 * ScanRefreshButton — queues a fresh scanner run for a recommendation screen.
 *
 * Despite the name this is NOT a refresh: it fires `recommendation_job_create`
 * and returns immediately, while the scan itself takes minutes. Nothing on the
 * screen changes when it completes. Pair it with `@shared/buttons/RefreshButton`
 * so the user has a way to pick the results up — shipping this button alone
 * leaves them with no route to the new data but a page reload.
 *
 * Admin-gated, because each click costs a real scan.
 */
export function ScanRefreshButton({ accountId, jobName, idPrefix, lastRefreshed, beforeQueue, onQueued }: ScanRefreshButtonProps) {
  const [isRefreshLoading, setIsRefreshLoading] = useState(false);

  if (!hasWriteAccess(accountId ?? '')) return null;

  const triggerRecommendationJob = () => {
    if (!accountId) return;
    setIsRefreshLoading(true);
    Promise.resolve()
      .then(() => beforeQueue?.())
      .catch(() => undefined)
      .then(() => recommendationApi.createRecommendationJob(accountId, jobName))
      .then(() => {
        snackbar.success('Scan triggered. New data will appear shortly.');
        onQueued?.();
      })
      .catch((error) => {
        snackbar.error('Scan not started', { description: error.message });
      })
      .finally(() => {
        setIsRefreshLoading(false);
      });
  };

  const spinName = `${idPrefix}-scan-spin`;
  const buttonId = `${idPrefix}-trigger-scan`;

  return (
    <Box sx={{ display: 'inline-flex', alignItems: 'center', gap: ds.space[2] }}>
      <DsButton
        tone='secondary'
        size='sm'
        icon={
          <SyncIcon
            sx={{
              animation: isRefreshLoading ? `${spinName} 2s linear infinite` : 'none',
              [`@keyframes ${spinName}`]: {
                '0%': { transform: 'rotate(0deg)' },
                '100%': { transform: 'rotate(360deg)' },
              },
            }}
          />
        }
        iconPlacement='start'
        tooltip='Queue a new scan. Results appear in a few minutes — use Refresh to pick them up.'
        onClick={triggerRecommendationJob}
        disabled={isRefreshLoading}
        id={buttonId}
        data-testid={buttonId}
      >
        Re-scan
      </DsButton>
      {lastRefreshed != null && lastRefreshed !== '' && (
        <Datetime
          value={lastRefreshed}
          prefix='Last scan '
          sx={{ fontSize: ds.text.caption, color: ds.gray[500] }}
          sxPrefix={{ fontSize: ds.text.caption, color: ds.gray[500] }}
          sxSuffix={{ fontSize: ds.text.caption, color: ds.gray[500] }}
        />
      )}
    </Box>
  );
}

export default ScanRefreshButton;
