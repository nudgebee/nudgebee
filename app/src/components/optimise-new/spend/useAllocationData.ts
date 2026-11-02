import { useEffect, useState } from 'react';
import apiSpendTags, { type TagFilter, type TagKeyRow, type TagResourceRow, type TagValueRow } from '@api1/spend-tags';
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
export function useTagKeys(cloudAccountIds: string[] | null, month: string | null = null, tagFilters: TagFilter[] = []) {
  const request = cloudAccountIds ? JSON.stringify([cloudAccountIds, month, tagFilters]) : null;
  const { band, retry } = useRequestBand<TagKeyRow[]>(request, () =>
    cloudAccountIds?.length ? apiSpendTags.listTagKeys({ accountIds: cloudAccountIds, month, tagFilters }) : empty()
  );
  return { keys: band, retryKeys: retry };
}

/** The split for the key being looked at; nothing loads until there is a key. */
export function useTagValues(cloudAccountIds: string[] | null, tagKey: string | null, month: string | null = null, tagFilters: TagFilter[] = []) {
  const request = cloudAccountIds && tagKey ? JSON.stringify([cloudAccountIds, tagKey, month, tagFilters]) : null;
  const { band, retry } = useRequestBand<TagValueRow[]>(request, () =>
    cloudAccountIds?.length && tagKey ? apiSpendTags.listTagValues({ accountIds: cloudAccountIds, tagKey, month, tagFilters }) : empty()
  );
  return { values: band, retryValues: retry };
}

/** The resources of one service without the key, read when the drawer opens. */
export function useTagResources(
  cloudAccountIds: string[],
  tagKey: string | null,
  service: string | null,
  month: string | null = null,
  tagFilters: TagFilter[] = []
) {
  const request = tagKey && service ? JSON.stringify([cloudAccountIds, tagKey, service, month, tagFilters]) : null;
  const { band, retry } = useRequestBand<TagResourceRow[]>(request, () =>
    tagKey && service ? apiSpendTags.listTagResources({ accountIds: cloudAccountIds, tagKey, service, month, tagFilters }) : empty()
  );
  return { resources: band, retry };
}

/** One value's resources across its services, under the view's filter, read when its drawer opens. */
export function useTagValueResources(
  cloudAccountIds: string[],
  tagKey: string | null,
  tagValue: string | null,
  month: string | null = null,
  tagFilters: TagFilter[] = []
) {
  const request = tagKey && tagValue ? JSON.stringify([cloudAccountIds, tagKey, tagValue, month, tagFilters]) : null;
  const { band, retry } = useRequestBand<TagResourceRow[]>(request, () =>
    tagKey && tagValue ? apiSpendTags.listTagResources({ accountIds: cloudAccountIds, tagKey, tagValue, month, tagFilters }) : empty()
  );
  return { resources: band, retry };
}

/**
 * One value's spend by service: the split by service of the bill lines carrying
 * key = value and the view's filter, so it adds up to the value's row.
 */
export function useTagValueServices(
  cloudAccountIds: string[],
  tagKey: string | null,
  tagValue: string | null,
  month: string | null = null,
  tagFilters: TagFilter[] = []
) {
  const filters = tagKey && tagValue ? [{ key: tagKey, value: tagValue }, ...tagFilters] : null;
  return useTagValues(filters ? cloudAccountIds : null, filters ? 'nb_service_name' : null, month, filters || []);
}
