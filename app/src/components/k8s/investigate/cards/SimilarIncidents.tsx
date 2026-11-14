import { useCallback, useEffect, useRef, useState } from 'react';
import { Box, CircularProgress, Typography } from '@mui/material';
import DOMPurify from 'dompurify';
import { Button } from '@ui/Button';
import { Label } from '@ui/Label';
import { Link } from '@ui/Link';
import { toast } from '@ui/Toast';
import MarkDowns from '@shared/viewers/MarkDowns';
import { formatClockCompact } from '@shared/format/Datetime';
import { ds } from '@utils/colors';
import {
  generateSimilarIncidents,
  getSimilarIncidents,
  type SimilarIncidentMatch,
  type SimilarIncidentsResponse,
  type SimilarIncidentsResult,
} from '@api1/similarIncidents';

// Similar past incidents (#42424), below a completed root-cause report. Mounted only once the report has
// completed: it reads the stored search once, and polls while a run is going, like the card's follow-up poll.

export const SIMILAR_POLL_MS = 5000;
// A run is abandoned after 5 minutes, which ends polling; this stops a poll whose reads keep failing.
const SIMILAR_MAX_POLLS = 72;

type Note = 'fresh' | 'earlier_cause' | 'expired' | 'refresh_failed';
type View =
  | { kind: 'hidden' }
  | { kind: 'idle' }
  | { kind: 'running' }
  | { kind: 'unfinished' }
  | { kind: 'result'; result: SimilarIncidentsResult; at: string; note: Note };

const isLive = (resp: SimilarIncidentsResponse | null) =>
  Boolean(resp?.enabled && resp.row?.status === 'running' && resp.stale_reason !== 'abandoned');

// Which of the spec's states the response is in.
export function viewOf(resp: SimilarIncidentsResponse | null): View {
  if (!resp?.enabled) return { kind: 'hidden' };
  const row = resp.row;
  if (!row) return { kind: 'idle' };
  if (isLive(resp)) return { kind: 'running' };
  if (!row.result || !row.computed_at) return { kind: 'unfinished' };
  const base = { kind: 'result' as const, result: row.result, at: row.computed_at };
  // A failed or abandoned refresh keeps the previous result.
  if (row.status !== 'done') return { ...base, note: 'refresh_failed' };
  if (resp.stale_reason === 'investigation_changed') return { ...base, note: 'earlier_cause' };
  if (resp.stale_reason === 'expired') return { ...base, note: 'expired' };
  return { ...base, note: 'fresh' };
}

export function noneMessage(result: SimilarIncidentsResult): string {
  const pages = result.sources?.rca_pages;
  if (pages === 'ok') return "No similar past incident found in this account's past alerts or in the marked RCA pages.";
  if (pages === 'failed') return "No similar past incident found in this account's past alerts (RCA pages could not be searched).";
  return "No similar past incident found in this account's past alerts.";
}

const errorText = (errors: unknown[]) => {
  const first = errors?.[0] as { message?: string } | undefined;
  return typeof first?.message === 'string' ? first.message : '';
};

const headingSx = { fontSize: ds.text.bodyLg, color: ds.brand[500], fontWeight: ds.weight.medium };
const captionSx = { fontSize: ds.text.small, color: ds.gray[600] };
const markdownSx = { width: '100%', padding: '0px', maxHeight: 'none', overflowY: 'visible', fontSize: ds.text.body };

function MatchRow({ match, index }: { match: SimilarIncidentMatch; index: number }) {
  // An event's date is a timestamp; a page's is quoted from the page.
  const date = match.kind === 'event' ? formatClockCompact(match.date, match.date) : match.date;
  return (
    <Box data-testid={`similar-incident-${index}`} sx={{ py: ds.space[3], borderBottom: `0.5px solid ${ds.brand[150]}` }}>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], flexWrap: 'wrap', mb: ds.space[1] }}>
        {date && <Typography sx={captionSx}>{date}</Typography>}
        {match.url ? (
          <Link href={match.url} openInNew>
            {match.title || 'Untitled incident'}
          </Link>
        ) : (
          <Typography sx={{ fontSize: ds.text.body, fontWeight: ds.weight.medium }}>{match.title || 'Untitled incident'}</Typography>
        )}
        {match.kind === 'page' && (
          <Label tone='info' size='sm'>
            from the RCA page
          </Label>
        )}
      </Box>
      <Typography sx={{ ...captionSx, fontWeight: ds.weight.medium }}>Cause</Typography>
      <MarkDowns
        data={DOMPurify.sanitize(match.cause || 'see page')}
        sx={markdownSx}
        allowExecutable={undefined}
        canRunCode={false}
        onLinkClick={null}
      />
      <Typography sx={{ ...captionSx, fontWeight: ds.weight.medium, mt: ds.space[1] }}>Fix</Typography>
      <MarkDowns
        data={DOMPurify.sanitize(match.fix || 'not recorded')}
        sx={markdownSx}
        allowExecutable={undefined}
        canRunCode={false}
        onLinkClick={null}
      />
    </Box>
  );
}

export default function SimilarIncidents({ accountId, eventId }: { accountId: string; eventId: string }) {
  const [resp, setResp] = useState<SimilarIncidentsResponse | null>(null);
  const [starting, setStarting] = useState(false);
  const pollRef = useRef<ReturnType<typeof setInterval> | null>(null);
  // Bumped on every mount, event change and unmount: a response is applied only by the generation that asked for it,
  // so a late answer never lands after unmount or on another event, and never starts a poll nothing would clear.
  const genRef = useRef(0);

  const stopPolling = useCallback(() => {
    if (pollRef.current) {
      clearInterval(pollRef.current);
      pollRef.current = null;
    }
  }, []);

  const apply = useCallback(
    (next: SimilarIncidentsResponse, gen: number) => {
      if (gen !== genRef.current) return false;
      setResp(next);
      if (!isLive(next)) stopPolling();
      return true;
    },
    [stopPolling]
  );

  const startPolling = useCallback(
    (gen: number) => {
      if (pollRef.current || gen !== genRef.current) return;
      let polls = 0;
      pollRef.current = setInterval(async () => {
        polls += 1;
        if (polls > SIMILAR_MAX_POLLS) {
          stopPolling();
          // Every read failed for longer than a run may take: show it as not finished, with Retry.
          if (gen === genRef.current) setResp((prev) => (prev ? { ...prev, stale: true, stale_reason: 'abandoned' } : prev));
          return;
        }
        const res = await getSimilarIncidents({ accountId, eventId });
        if (res.data) apply(res.data, gen);
      }, SIMILAR_POLL_MS);
    },
    [accountId, eventId, apply, stopPolling]
  );

  useEffect(() => {
    const gen = ++genRef.current;
    setResp(null);
    // A start still in flight for the previous event returns early, so its spinner is cleared here.
    setStarting(false);
    getSimilarIncidents({ accountId, eventId }).then((res) => {
      if (res.data && apply(res.data, gen) && isLive(res.data)) startPolling(gen);
    });
    return () => {
      genRef.current += 1;
      stopPolling();
    };
  }, [accountId, eventId]);

  const generate = useCallback(async () => {
    const gen = genRef.current;
    setStarting(true);
    const res = await generateSimilarIncidents({ accountId, eventId });
    if (gen !== genRef.current) return;
    setStarting(false);
    if (!res.data || res.errors?.length) {
      toast.error('Could not start the search for similar past incidents.', { description: errorText(res.errors) || undefined });
      return;
    }
    if (apply(res.data, gen) && isLive(res.data)) startPolling(gen);
  }, [accountId, eventId, apply, startPolling]);

  const view = viewOf(resp);
  if (view.kind === 'hidden') return null;

  const retry = (label: string) => (
    <Button tone='secondary' size='xs' onClick={generate} loading={starting} data-testid='similar-incidents-retry'>
      {label}
    </Button>
  );

  return (
    <Box data-testid='similar-incidents' sx={{ mt: ds.space[5], mb: ds.space[2] }}>
      <Typography sx={{ ...headingSx, mb: ds.space[2] }}>Similar past incidents</Typography>

      {view.kind === 'idle' && (
        <Button tone='secondary' size='sm' onClick={generate} loading={starting} data-testid='similar-incidents-find'>
          Find similar past incidents
        </Button>
      )}

      {view.kind === 'running' && (
        <Box data-testid='similar-incidents-running' sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
          <CircularProgress size={14} />
          <Typography sx={{ fontSize: ds.text.body, color: ds.gray[600] }}>Searching past incidents…</Typography>
        </Box>
      )}

      {view.kind === 'unfinished' && (
        <Box data-testid='similar-incidents-unfinished' sx={{ display: 'flex', alignItems: 'center', gap: ds.space[3] }}>
          <Typography sx={{ fontSize: ds.text.body, color: ds.gray[600] }}>The search did not finish.</Typography>
          {retry('Retry')}
        </Box>
      )}

      {view.kind === 'result' && (
        <>
          <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], flexWrap: 'wrap' }} data-testid={`similar-incidents-note-${view.note}`}>
            <Typography sx={captionSx}>
              {view.note === 'fresh' && `Searched ${formatClockCompact(view.at)}`}
              {view.note === 'earlier_cause' && `From ${formatClockCompact(view.at)}, for an earlier root cause`}
              {view.note === 'expired' && `From ${formatClockCompact(view.at)}`}
              {view.note === 'refresh_failed' && `From ${formatClockCompact(view.at)}. Refresh did not finish.`}
            </Typography>
            {(view.note === 'earlier_cause' || view.note === 'expired') && (
              <Button tone='link' size='xs' onClick={generate} loading={starting} data-testid='similar-incidents-refresh'>
                Refresh
              </Button>
            )}
            {view.note === 'refresh_failed' && retry('Retry')}
          </Box>
          {view.result.verdict === 'matched' && view.result.matches?.length > 0 ? (
            <Box>
              {view.result.matches.slice(0, 3).map((m, i) => (
                <MatchRow key={`${m.url}-${i}`} match={m} index={i} />
              ))}
            </Box>
          ) : (
            <Typography data-testid='similar-incidents-none' sx={{ fontSize: ds.text.body, color: ds.gray[700], mt: ds.space[1] }}>
              {noneMessage(view.result)}
            </Typography>
          )}
        </>
      )}
    </Box>
  );
}
