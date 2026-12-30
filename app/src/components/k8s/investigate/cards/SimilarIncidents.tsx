import { useCallback, useEffect, useRef, useState } from 'react';
import { Box, CircularProgress, Typography, type SxProps, type Theme } from '@mui/material';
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

// Similar past incidents (#42424). The investigate page owns the search through useSimilarIncidents, so its state and
// polling survive switching tabs: the "Similar incidents" tab shows it, and the Remediation tab lists the fixes it found.

export const SIMILAR_POLL_MS = 5000;
// A run is abandoned after 5 minutes, which ends polling; this stops a poll whose reads keep failing.
const SIMILAR_MAX_POLLS = 72;
// What the server writes as the fix of a past incident that recorded none, and of an RCA page whose fix could not be
// quoted from it.
const FIX_NOT_RECORDED = 'not recorded';
const FIX_SEE_PAGE = 'see page';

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

const shownMatches = (view: View) => (view.kind === 'result' && view.result.verdict === 'matched' ? (view.result.matches || []).slice(0, 3) : []);

// The count on the tab: matches found, or null before there is a result.
export function similarMatchCount(view: View): number | null {
  return view.kind === 'result' ? shownMatches(view).length : null;
}

// Fixes to show beside the remediation: only from a result judged against the current root cause (a refresh that
// failed may have kept one judged against an earlier cause), and only matches that recorded a fix.
export function pastFixesOf(view: View): SimilarIncidentMatch[] {
  if (view.kind !== 'result' || (view.note !== 'fresh' && view.note !== 'expired')) return [];
  return shownMatches(view).filter((m) => m.fix && m.fix !== FIX_NOT_RECORDED && m.fix !== FIX_SEE_PAGE);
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

export interface SimilarIncidentsState {
  view: View;
  starting: boolean;
  generate: () => Promise<void>;
}

// Reads the stored search for the event, and polls while a run is going, like AskAiCard's follow-up poll. It reads again
// when investigationKey changes, so a re-run investigation shows the stored result as judged against an earlier cause.
export function useSimilarIncidents(accountId: string, eventId: string, investigationKey = ''): SimilarIncidentsState {
  const [resp, setResp] = useState<SimilarIncidentsResponse | null>(null);
  const [starting, setStarting] = useState(false);
  const pollRef = useRef<ReturnType<typeof setInterval> | null>(null);
  // Bumped on every read, event change and unmount: a response is applied only by the generation that asked for it,
  // so a late answer never lands after unmount or on another event, and never starts a poll nothing would clear.
  const genRef = useRef(0);
  const shownEventRef = useRef('');
  // The last completed investigation the shown result was read for, and whether the hook is still mounted.
  const readKeyRef = useRef('');
  const aliveRef = useRef(false);

  useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);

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
    const key = `${accountId}/${eventId}`;
    if (shownEventRef.current !== key) {
      // Another event starts from nothing. A start still in flight for the previous one is dropped, so its spinner is
      // cleared here.
      shownEventRef.current = key;
      readKeyRef.current = investigationKey;
      setResp(null);
      setStarting(false);
    } else if (readKeyRef.current && investigationKey !== readKeyRef.current) {
      // The investigation was re-run. Until the read answers, the result on screen was judged against the earlier
      // cause, so it is shown as such and its fixes leave the Remediation tab.
      setResp((prev) => (prev?.row?.status === 'done' ? { ...prev, stale: true, stale_reason: 'investigation_changed' } : prev));
    }
    if (investigationKey) readKeyRef.current = investigationKey;
    if (!accountId || !eventId) return undefined;
    getSimilarIncidents({ accountId, eventId }).then((res) => {
      if (res.data && apply(res.data, gen) && isLive(res.data)) startPolling(gen);
    });
    return () => {
      genRef.current += 1;
      stopPolling();
    };
  }, [accountId, eventId, investigationKey]);

  const generate = useCallback(async () => {
    const event = shownEventRef.current;
    const startGen = genRef.current;
    setStarting(true);
    const res = await generateSimilarIncidents({ accountId, eventId });
    // Dropped after unmount or once another event is shown. A start that outlived a re-read of the same event still
    // counts, so a run it began is polled rather than hidden behind the Find button.
    if (!aliveRef.current || event !== shownEventRef.current) return;
    setStarting(false);
    if (!res.data || res.errors?.length) {
      toast.error('Could not start the search for similar past incidents.', { description: errorText(res.errors) || undefined });
      return;
    }
    const gen = genRef.current;
    let next = res.data;
    if (gen !== startGen) {
      // A re-read ran while this start was in flight and may already show a newer state than this answer, so read
      // again rather than apply it: the new read sees the run this start began, and anything since. If that read
      // fails, the start's own answer is the best there is, and its poll corrects it.
      const again = await getSimilarIncidents({ accountId, eventId });
      next = again.data ?? next;
    }
    if (apply(next, gen) && isLive(next)) startPolling(gen);
  }, [accountId, eventId, apply, startPolling]);

  return { view: viewOf(resp), starting, generate };
}

const headingSx = { fontSize: ds.text.bodyLg, color: ds.brand[500], fontWeight: ds.weight.medium };
const captionSx = { fontSize: ds.text.small, color: ds.gray[600] };
const markdownSx = { width: '100%', padding: '0px', maxHeight: 'none', overflowY: 'visible', fontSize: ds.text.body };

// An event's date is a timestamp; a page's is quoted from the page.
const matchDate = (match: SimilarIncidentMatch) => (match.kind === 'event' ? formatClockCompact(match.date, match.date) : match.date);

function MatchHeader({ match }: { match: SimilarIncidentMatch }) {
  const date = matchDate(match);
  return (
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
  );
}

const Markdown = ({ text }: { text: string }) => (
  <MarkDowns data={DOMPurify.sanitize(text)} sx={markdownSx} allowExecutable={undefined} canRunCode={false} onLinkClick={null} />
);

function MatchRow({ match, index }: { match: SimilarIncidentMatch; index: number }) {
  return (
    <Box data-testid={`similar-incident-${index}`} sx={{ py: ds.space[3], borderBottom: `0.5px solid ${ds.brand[150]}` }}>
      <MatchHeader match={match} />
      <Typography sx={{ ...captionSx, fontWeight: ds.weight.medium }}>Cause</Typography>
      <Markdown text={match.cause || 'see page'} />
      <Typography sx={{ ...captionSx, fontWeight: ds.weight.medium, mt: ds.space[1] }}>Fix</Typography>
      <Markdown text={match.fix || FIX_NOT_RECORDED} />
    </Box>
  );
}

// The "Similar incidents" tab. The search needs a completed investigation, so its buttons wait for canSearch.
export function SimilarIncidentsPanel({ state, canSearch }: { state: SimilarIncidentsState; canSearch: boolean }) {
  const { view, starting, generate } = state;
  if (view.kind === 'hidden') return null;

  const retry = (label: string) =>
    canSearch && (
      <Button tone='secondary' size='xs' onClick={generate} loading={starting} data-testid='similar-incidents-retry'>
        {label}
      </Button>
    );

  return (
    <Box data-testid='similar-incidents'>
      <Typography sx={{ ...headingSx, mb: ds.space[1] }}>Similar past incidents</Typography>
      <Typography sx={{ ...captionSx, mb: ds.space[3] }}>
        Past incidents of this workload whose investigation found the same root cause, with what fixed them.
      </Typography>

      {view.kind === 'idle' &&
        (canSearch ? (
          <Button tone='secondary' size='sm' onClick={generate} loading={starting} data-testid='similar-incidents-find'>
            Find similar past incidents
          </Button>
        ) : (
          <Typography data-testid='similar-incidents-waiting' sx={{ fontSize: ds.text.body, color: ds.gray[600] }}>
            The search can run once the investigation has finished.
          </Typography>
        ))}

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
            {canSearch && (view.note === 'earlier_cause' || view.note === 'expired') && (
              <Button tone='link' size='xs' onClick={generate} loading={starting} data-testid='similar-incidents-refresh'>
                Refresh
              </Button>
            )}
            {view.note === 'refresh_failed' && retry('Retry')}
          </Box>
          {shownMatches(view).length > 0 ? (
            <Box>
              {shownMatches(view).map((m, i) => (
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

// The Remediation tab's "Fixed before": what was done about past incidents with the same root cause. Nothing when the
// search has not run, found nothing, or found incidents with no recorded fix.
export function PastFixes({ fixes, headingSx: sectionSx }: { fixes: SimilarIncidentMatch[]; headingSx: SxProps<Theme> }) {
  if (fixes.length === 0) return null;
  return (
    <Box data-testid='similar-past-fixes' sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
      <Typography sx={sectionSx}>Fixed before</Typography>
      <Typography sx={captionSx}>Past incidents with the same root cause, and what was done. Check it still applies before repeating it.</Typography>
      <Box sx={{ border: `1px solid ${ds.gray[200]}`, borderRadius: ds.radius.sm, overflow: 'hidden' }}>
        {fixes.map((m, i) => (
          <Box
            key={`${m.url}-${i}`}
            data-testid={`similar-past-fix-${i}`}
            sx={{ p: ds.space[4], borderTop: i === 0 ? 'none' : `1px solid ${ds.gray[200]}` }}
          >
            <MatchHeader match={m} />
            <Markdown text={m.fix} />
          </Box>
        ))}
      </Box>
    </Box>
  );
}
