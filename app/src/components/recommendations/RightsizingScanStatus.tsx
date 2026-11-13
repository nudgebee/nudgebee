import { forwardRef, useCallback, useEffect, useImperativeHandle, useRef, useState } from 'react';
import { Box, Typography } from '@mui/material';
import recommendationApi from '@api1/recommendation';
import { formatClock, formatClockCompact } from '@shared/format/Datetime';
import { StatusIndicator, type StatusTone } from '@ui/StatusIndicator';
import CustomTooltip from '@ui/Tooltip';
import { ds } from '@utils/colors';

export type ScanKind = 'vertical' | 'volume';

/** One row of recommendations_list_rightsizing_scans: the latest whole-account scan of a kind. */
export interface RightsizingScan {
  attempt_id: string;
  kind: ScanKind;
  outcome: 'running' | 'finished' | 'stopped' | 'lost';
  reason_kind: string | null;
  /** The provider's own error, only when api-server judged the caller may read it. */
  reason: string | null;
  started_at: string;
  progress_at: string;
  ended_at: string | null;
  workloads_total: number | null;
  workloads_read: number | null;
  source_failures: number | null;
  internal_errors: number | null;
  recommendations_saved: number | null;
  /** When the latest finished scan of this kind ended: how old the recommendations shown are. */
  last_finished_at: string | null;
}

/** A Re-scan this page queued. Nothing records it server-side until a scanner picks it up. */
interface Queued {
  baseline: string | null;
  baselineRunning: boolean;
  since: number;
}

type DateLike = string | number | Date | null | undefined;

const POLL_MS = 30_000;
const QUEUED_FOR_AT_MOST_MS = 60 * 60_000;
// A lost scan can come back: its pod was alive but could not report for a while.
const WATCH_LOST_FOR_MS = 60 * 60_000;

const CAUSE: Record<string, string> = {
  source: "the metrics source didn't answer",
  deadline: 'ran past its time limit',
  no_data: 'no metrics found for any workload',
  storage: "results couldn't be saved",
  internal: 'internal error',
};

const toMs = (value: DateLike) => (value == null || value === '' ? NaN : new Date(value).getTime());

function relative(value: DateLike, now: number): string {
  const delta = now - toMs(value);
  if (Number.isNaN(delta)) return '';
  if (delta < 60_000) return 'just now';
  if (delta < 3_600_000) return `${Math.floor(delta / 60_000)}m ago`;
  if (delta < 86_400_000) return `${Math.floor(delta / 3_600_000)}h ago`;
  if (delta < 3 * 86_400_000) return `${Math.floor(delta / 86_400_000)}d ago`;
  return formatClockCompact(value).replace(/ \d\d:\d\d$/, '');
}

function clock(value: DateLike, now: number): string {
  const at = new Date(toMs(value));
  if (Number.isNaN(at.getTime())) return '';
  return at.toDateString() === new Date(now).toDateString() ? formatClockCompact(value).slice(-5) : formatClockCompact(value);
}

function countsText(scan: RightsizingScan, kind: ScanKind): string {
  const { workloads_total: total, workloads_read: read } = scan;
  if (total == null || read == null) return kind === 'volume' ? "couldn't list the PVCs" : '';
  if (total === 0) return 'no workloads to scan';
  return kind === 'volume' ? `usage found for ${read} of ${total} PVCs` : `read ${read} of ${total} workloads`;
}

function scanningSince(scan: RightsizingScan, now: number): string {
  return `Scanning since ${clock(scan.started_at, now)}`;
}

/** The status line next to Re-scan: facts about the latest scan, never a verdict. */
export function scanLine(
  scan: RightsizingScan | null,
  kind: ScanKind,
  { now, queued, fallbackLastScan }: { now: number; queued: Pick<Queued, 'baselineRunning'> | null; fallbackLastScan?: DateLike }
): string {
  if (queued) {
    if (queued.baselineRunning && scan?.outcome === 'running') return `${scanningSince(scan, now)} · another scan queued`;
    const lastScan = scan ? relative(scan.ended_at ?? scan.progress_at, now) : relative(fallbackLastScan, now);
    return lastScan ? `Scan queued · last scan ${lastScan}` : 'Scan queued';
  }
  if (!scan) {
    const age = relative(fallbackLastScan, now);
    return age ? `Last scan ${age}` : '';
  }
  switch (scan.outcome) {
    case 'running':
      return scanningSince(scan, now);
    case 'lost':
      return `Last scan (started ${clock(scan.started_at, now)}) stopped reporting progress`;
    case 'stopped':
      return `Last scan stopped ${relative(scan.ended_at ?? scan.progress_at, now)} · ${CAUSE[scan.reason_kind ?? ''] ?? CAUSE.internal}`;
    default: {
      const counts = countsText(scan, kind);
      return `Last scan ${relative(scan.ended_at ?? scan.progress_at, now)}${counts ? ` · ${counts}` : ''}`;
    }
  }
}

/** The hover: when, how much was not read and why, and how old the recommendations shown are. */
export function scanDetails(
  scan: RightsizingScan | null,
  kind: ScanKind,
  { queued, fallbackLastScan }: { queued: Pick<Queued, 'baselineRunning'> | null; fallbackLastScan?: DateLike }
): string[] {
  const lines: string[] = [];
  if (queued) {
    lines.push(
      'A scan is queued and starts when a scanner is free. Another scan of this account starting first also ends this, and reloading the page forgets it.'
    );
  }
  if (!scan) return lines;

  lines.push(`Started ${formatClock(scan.started_at)}`);
  if (scan.ended_at) {
    lines.push(`${scan.outcome === 'stopped' ? 'Stopped' : 'Ended'} ${formatClock(scan.ended_at)}`);
  } else {
    lines.push(`Last progress ${formatClock(scan.progress_at)}`);
  }

  const { workloads_total: total, workloads_read: read } = scan;
  const source = scan.source_failures ?? 0;
  const internal = scan.internal_errors ?? 0;
  const notRead: string[] = [];
  if (source > 0) notRead.push(`${source} metrics source`);
  if (internal > 0) notRead.push(`${internal} internal error`);
  if (total != null && read != null) {
    const rest = total - read - source - internal;
    if (rest > 0) notRead.push(kind === 'volume' ? `${rest} without a usage reading` : `${rest} not reached or too little data`);
  }
  if (notRead.length) lines.push(`Not read: ${notRead.join(', ')}`);
  if (scan.recommendations_saved != null) lines.push(`Saved ${scan.recommendations_saved} recommendations`);
  if (scan.reason) lines.push(`Provider: ${scan.reason}`);

  if (scan.outcome !== 'finished') {
    if (scan.last_finished_at) {
      lines.push(`Recommendations shown are from the scan that finished ${formatClock(scan.last_finished_at)}`);
    } else if (fallbackLastScan) {
      lines.push(`Recommendations last updated ${formatClock(fallbackLastScan)}`);
    }
  }
  return lines;
}

interface RightsizingScanStatusProps {
  accountId: string | null | undefined;
  kind: ScanKind;
  /** For the `id` / `data-testid` (`<idPrefix>-scan-status`). */
  idPrefix: string;
  /** When the recommendations on the page were last updated; shown when there is no scan row. */
  fallbackLastScan?: DateLike;
  /** A scan finished while the page was open: reload the recommendations so they match the line. */
  onFinished?: () => void;
}

/** What Re-scan tells the line, through a ref. */
export interface RightsizingScanStatusHandle {
  /** Call before queueing: notes the scan the account has now, so the queued one can be told apart. */
  beforeQueue(): Promise<void>;
  /** Call once the scan was queued: the line says so until a new scan starts. */
  queued(): void;
}

/**
 * The latest whole-account rightsizing scan, beside Re-scan. Shown to everyone who can
 * read the page. Asks again every 30 s while a scan is queued, running or recently
 * lost, never while the tab is hidden, and stops on the first failed request.
 */
export const RightsizingScanStatus = forwardRef<RightsizingScanStatusHandle, RightsizingScanStatusProps>(function RightsizingScanStatus(
  { accountId, kind, idPrefix, fallbackLastScan, onFinished },
  ref
) {
  const [scan, setScan] = useState<RightsizingScan | null>(null);
  const [queued, setQueued] = useState<Queued | null>(null);
  const live = useRef({
    scan: null as RightsizingScan | null,
    loaded: false,
    failed: false,
    queued: null as Queued | null,
    pending: null as Omit<Queued, 'since'> | null,
    notified: '',
    paused: false,
  });
  const seq = useRef(0);
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const onFinishedRef = useRef(onFinished);
  onFinishedRef.current = onFinished;

  const clearTimer = () => {
    if (timer.current) clearTimeout(timer.current);
    timer.current = null;
  };

  const load = useCallback(async (): Promise<{ ok: boolean; row: RightsizingScan | null }> => {
    const st = live.current;
    const mine = ++seq.current;
    clearTimer();
    if (!accountId) return { ok: false, row: null };
    let row: RightsizingScan | null;
    try {
      const rows: RightsizingScan[] = await recommendationApi.listRightsizingScans(accountId);
      if (mine !== seq.current) return { ok: false, row: null };
      row = rows.find((r) => r.kind === kind) ?? null;
    } catch {
      if (mine !== seq.current) return { ok: false, row: null };
      st.failed = true;
      st.queued = null;
      st.pending = null;
      setQueued(null);
      // A finished or stopped scan is still true; a running one may not be any more.
      if (st.scan?.outcome === 'running' || st.scan?.outcome === 'lost') {
        st.scan = null;
        setScan(null);
      }
      return { ok: false, row: null };
    }

    const previous = st.scan;
    const newlyFinished =
      row?.outcome === 'finished' && (previous?.attempt_id !== row.attempt_id || previous?.outcome !== 'finished') && st.notified !== row.attempt_id;
    if (st.loaded && newlyFinished && row) {
      st.notified = row.attempt_id;
      onFinishedRef.current?.();
    }
    st.scan = row;
    st.loaded = true;
    st.failed = false;
    if (st.queued && ((row?.attempt_id ?? null) !== st.queued.baseline || Date.now() - st.queued.since > QUEUED_FOR_AT_MOST_MS)) {
      st.queued = null;
    }
    setScan(row);
    setQueued(st.queued);
    schedule();
    return { ok: true, row };
    // schedule reads only refs; the loader is re-made per account and kind.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [accountId, kind]);

  const loadRef = useRef(load);
  loadRef.current = load;

  function schedule() {
    clearTimer();
    const st = live.current;
    const s = st.scan;
    const watching = !!st.queued || s?.outcome === 'running' || (s?.outcome === 'lost' && Date.now() - toMs(s.progress_at) < WATCH_LOST_FOR_MS);
    if (st.failed || !watching) return;
    timer.current = setTimeout(() => {
      if (document.hidden) {
        st.paused = true;
        return;
      }
      void loadRef.current();
    }, POLL_MS);
  }

  useEffect(() => {
    live.current = { scan: null, loaded: false, failed: false, queued: null, pending: null, notified: '', paused: false };
    setScan(null);
    setQueued(null);
    void load();
    return () => {
      seq.current++;
      clearTimer();
    };
  }, [load]);

  useEffect(() => {
    const onVisible = () => {
      if (document.hidden || !live.current.paused) return;
      live.current.paused = false;
      void loadRef.current();
    };
    document.addEventListener('visibilitychange', onVisible);
    return () => document.removeEventListener('visibilitychange', onVisible);
  }, []);

  useImperativeHandle(ref, () => ({
    async beforeQueue() {
      const { ok, row } = await loadRef.current();
      live.current.pending = ok ? { baseline: row?.attempt_id ?? null, baselineRunning: row?.outcome === 'running' } : null;
    },
    queued() {
      const st = live.current;
      if (!st.pending) return;
      st.queued = { ...st.pending, since: Date.now() };
      st.pending = null;
      setQueued(st.queued);
      schedule();
    },
  }));

  if (!accountId) return null;
  const line = scanLine(scan, kind, { now: Date.now(), queued, fallbackLastScan });
  if (!line) return null;
  const details = scanDetails(scan, kind, { queued, fallbackLastScan });
  const tone: StatusTone =
    queued || scan?.outcome === 'running' ? 'pending' : scan?.outcome === 'stopped' || scan?.outcome === 'lost' ? 'degraded' : 'unknown';
  const statusId = `${idPrefix}-scan-status`;

  return (
    <CustomTooltip
      placement='bottom'
      title={
        details.length ? (
          <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1] }}>
            {details.map((detail) => (
              <Typography key={detail} sx={{ fontSize: ds.text.small }}>
                {detail}
              </Typography>
            ))}
          </Box>
        ) : (
          ''
        )
      }
    >
      <Box component='span' id={statusId} data-testid={statusId} sx={{ display: 'inline-flex', alignItems: 'center' }}>
        <StatusIndicator tone={tone} label={line} size='sm' />
      </Box>
    </CustomTooltip>
  );
});

export default RightsizingScanStatus;
