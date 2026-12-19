import { useEffect, useMemo, useState } from 'react';
import recommendationApi from '@api1/recommendation';
import { resolutionsDeepLink } from '@shared/links/PRLink';

export interface FixInProgress {
  /** Which kind of fix is running; picks the marker's icon. */
  kind: 'pullRequest' | 'ticket' | 'other';
  /** Names the running fix in full, for tooltips: "PR #812 open", "Ticket NB-4410", "Applying change", … */
  label: string;
  /** What the marker itself shows next to its icon: "#812", "NB-4410", "Applying change", … */
  short: string;
  /** The pull request or ticket when there is one, otherwise the recommendation on the Resolutions tab. */
  href: string;
  external: boolean;
}

interface RecLike {
  id: string;
  status?: string | null;
  ticket?: { ticket_id?: string | number | null; url?: string | null } | null;
}

interface ResolutionLike {
  type?: string | null;
  type_reference_id?: string | null;
  status?: string | null;
}

const TYPE_LABELS: Record<string, string> = {
  DeploymentChange: 'Applying change',
  CloudResource: 'Applying cloud change',
  CommandExecution: 'Running command',
  WorkflowExecution: 'Automation running',
};

// What the marker shows; it sits in an Optimize button's footprint, so a word or two.
const TYPE_SHORT: Record<string, string> = {
  DeploymentChange: 'Applying',
  CloudResource: 'Applying',
  CommandExecution: 'Running',
  WorkflowExecution: 'Running',
};

const isHttpUrl = (value?: string | null): value is string => !!value && /^https?:\/\//i.test(value);

export const pullRequestNumber = (url?: string | null): string | null =>
  url?.match(/\/(?:pull|pulls|pull-requests|merge_requests|pullrequest)\/(\d+)/i)?.[1] ?? null;

// The marker for a recommendation whose fix was submitted and has not finished.
// Only a recommendation at InProgress gets one: that status is what claims it,
// whatever kind of fix is running.
export function describeFixInProgress(rec: RecLike, resolution?: ResolutionLike | null): FixInProgress | null {
  if (!rec?.id || rec.status !== 'InProgress') return null;
  const internal = { href: resolutionsDeepLink(rec.id), external: false };
  const live = resolution?.status === 'InProgress' ? resolution : null;

  if (live?.type === 'PullRequest') {
    const number = pullRequestNumber(live.type_reference_id);
    const base = { kind: 'pullRequest' as const, label: number ? `PR #${number} open` : 'PR open', short: number ? `#${number}` : 'PR' };
    return isHttpUrl(live.type_reference_id) ? { ...base, href: live.type_reference_id, external: true } : { ...base, ...internal };
  }
  const ticketId = live?.type === 'Ticket' ? live.type_reference_id : rec.ticket?.ticket_id;
  if (ticketId) {
    const base = { kind: 'ticket' as const, label: `Ticket ${ticketId}`, short: String(ticketId) };
    return isHttpUrl(rec.ticket?.url) ? { ...base, href: rec.ticket.url, external: true } : { ...base, ...internal };
  }
  const label = (live?.type && TYPE_LABELS[live.type]) || 'Fix in progress';
  const short = (live?.type && TYPE_SHORT[live.type]) || 'In progress';
  return { kind: 'other', label, short, ...internal };
}

// For lists that build their rows inside the fetch: the same markers, awaited.
export async function loadFixesInProgress(recs: RecLike[] | null | undefined): Promise<Map<string, FixInProgress>> {
  const ids = (recs ?? []).filter((r) => r?.status === 'InProgress' && r.id).map((r) => r.id);
  const resolutions: Map<string, ResolutionLike> =
    ids.length > 0 ? await recommendationApi.listInProgressResolutionsByRecommendationIds(ids) : new Map();
  const fixes = new Map<string, FixInProgress>();
  for (const rec of recs ?? []) {
    const fix = describeFixInProgress(rec, resolutions.get(rec?.id));
    if (fix) fixes.set(rec.id, fix);
  }
  return fixes;
}

// Markers for the in-progress rows of a list, keyed by recommendation id. Reads
// the latest running resolution of each such row, so the marker can name it.
export function useFixesInProgress(recs: RecLike[] | null | undefined): Map<string, FixInProgress> {
  const inProgressIds = useMemo(
    () =>
      (recs ?? [])
        .filter((r) => r?.status === 'InProgress' && r.id)
        .map((r) => r.id)
        .sort()
        .join(','),
    [recs]
  );
  const [resolutions, setResolutions] = useState<Map<string, ResolutionLike>>(new Map());

  useEffect(() => {
    if (!inProgressIds) {
      setResolutions(new Map());
      return;
    }
    let cancelled = false;
    recommendationApi.listInProgressResolutionsByRecommendationIds(inProgressIds.split(',')).then((map: Map<string, ResolutionLike>) => {
      if (!cancelled) setResolutions(map);
    });
    return () => {
      cancelled = true;
    };
  }, [inProgressIds]);

  return useMemo(() => {
    const fixes = new Map<string, FixInProgress>();
    for (const rec of recs ?? []) {
      const fix = describeFixInProgress(rec, resolutions.get(rec?.id));
      if (fix) fixes.set(rec.id, fix);
    }
    return fixes;
  }, [recs, resolutions]);
}
