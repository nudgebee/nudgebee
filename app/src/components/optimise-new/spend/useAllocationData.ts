import { useEffect, useState } from 'react';
import apiSpendTags, { type TagKeyRow, type TagResourceRow, type TagValueRow } from '@api1/spend-tags';
import type { Band } from './useSpendData';

const LOADING: Band<never> = { status: 'loading', data: null };

const load = <T>(promise: Promise<T>, setBand: (band: Band<T>) => void, isCancelled: () => boolean) => {
  promise
    .then((data) => {
      if (!isCancelled()) setBand({ status: 'ok', data });
    })
    .catch((err) => {
      console.error('Spend tab: failed to load spend by tag:', err);
      if (!isCancelled()) setBand({ status: err?.denied ? 'denied' : 'error', data: null });
    });
};

/**
 * A band remembers the request it answers, so a render after the scope or key
 * changes reads "loading" instead of the previous request's rows.
 */
function useRequestBand<T>(request: string | null, fetch: () => Promise<T>) {
  const [state, setState] = useState<{ for: string | null; band: Band<T> }>({ for: null, band: LOADING });
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    if (request === null) return;
    let cancelled = false;
    setState({ for: request, band: LOADING });
    load(
      fetch(),
      (band) => setState({ for: request, band }),
      () => cancelled
    );
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [request, attempt]);
  return { band: request !== null && state.for === request ? state.band : LOADING, retry: () => setAttempt((n) => n + 1) };
}

const empty = <T>(): Promise<T[]> => Promise.resolve([]);

/** Each key's coverage for the cloud accounts in scope. Nothing loads until the view is open. */
export function useTagKeys(cloudAccountIds: string[] | null, month: string | null = null) {
  const request = cloudAccountIds ? JSON.stringify([cloudAccountIds, month]) : null;
  const { band, retry } = useRequestBand<TagKeyRow[]>(request, () =>
    cloudAccountIds?.length ? apiSpendTags.listTagKeys({ accountIds: cloudAccountIds, month }) : empty()
  );
  return { keys: band, retryKeys: retry };
}

/** The split for the key being looked at; nothing loads until there is a key. */
export function useTagValues(cloudAccountIds: string[] | null, tagKey: string | null, month: string | null = null) {
  const request = cloudAccountIds && tagKey ? JSON.stringify([cloudAccountIds, tagKey, month]) : null;
  const { band, retry } = useRequestBand<TagValueRow[]>(request, () =>
    cloudAccountIds?.length && tagKey ? apiSpendTags.listTagValues({ accountIds: cloudAccountIds, tagKey, month }) : empty()
  );
  return { values: band, retryValues: retry };
}

/** The resources of one service without the key, read when the drawer opens. */
export function useTagResources(cloudAccountIds: string[], tagKey: string | null, service: string | null, month: string | null = null) {
  const request = tagKey && service ? JSON.stringify([cloudAccountIds, tagKey, service, month]) : null;
  const { band, retry } = useRequestBand<TagResourceRow[]>(request, () =>
    tagKey && service ? apiSpendTags.listTagResources({ accountIds: cloudAccountIds, tagKey, service, month }) : empty()
  );
  return { resources: band, retry };
}
