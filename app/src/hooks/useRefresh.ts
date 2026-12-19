/**
 * useRefresh — refresh trigger + stale-response guard for listing screens.
 *
 * Pairs with `@shared/buttons/RefreshButton`. The app has no central fetch
 * cache (no react-query/SWR), so every screen keeps owning its own fetch and
 * decides what refresh means for it. This hook supplies the two pieces that
 * cannot be written correctly per-screen 100+ times:
 *
 *   - `refresh()` / `refreshKey` — for screens whose fetch lives in a
 *     `useEffect`; put `refreshKey` in the dep array.
 *   - `beginRequest(scope)` — a generation claim. Guard every `.then()` AND
 *     every `.catch()` with the returned `superseded`.
 *
 * Without the guard, a user clicking Refresh against a slow endpoint and then
 * changing a filter gets the slow response landing last and overwriting the
 * newer one — a table showing data that does not match its own filters, with
 * no error and no spinner.
 *
 *   const { refreshKey, refresh, beginRequest } = useRefresh();
 *
 *   const req = beginRequest('rows');
 *   api.list(filters)
 *     .then((res) => { if (req.superseded) return; setRows(res.rows); })
 *     .catch((err) => { if (req.superseded) return; setError(err); });
 *
 * Why a generation counter and not `AbortController`: only 69 of ~468 `api1`
 * methods accept an `AbortSignal`, so a signal cannot be the standard without
 * first changing ~400 signatures. Dropping the stale response fixes the bug
 * (wrong data on screen); cancelling the request would only also save the
 * bytes. Keep using `AbortController` on the methods that already take one.
 */
import { useCallback, useEffect, useRef, useState } from 'react';

export interface RefreshRequest {
  /**
   * True once a newer request claimed the same scope, or the component
   * unmounted. Read it at the moment you are about to write state — it is a
   * live getter, not a snapshot taken when the request started.
   */
  readonly superseded: boolean;
}

export interface UseRefreshResult {
  /** Bump target for `useEffect`-driven fetches. */
  refreshKey: number;
  /** Pass to `RefreshButton`'s `onRefresh`. */
  refresh: () => void;
  /** Claim a generation for `scope`. Call synchronously as the request starts. */
  beginRequest: (scope: string) => RefreshRequest;
}

export function useRefresh(): UseRefreshResult {
  const [refreshKey, setRefreshKey] = useState(0);
  // Per-scope generation counters. `scope` is required rather than defaulted
  // because a screen that fetches rows, counts and filter options from one
  // shared counter would have each fetch supersede its siblings — an empty
  // table with no error, reproducing only when the responses happen to
  // interleave.
  const generations = useRef(new Map<string, number>());
  const mounted = useRef(true);

  useEffect(() => {
    // Re-set on every run, not just initialised once: StrictMode mounts,
    // unmounts and remounts, and the cleanup below would otherwise leave this
    // false for the whole second lifetime.
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  const refresh = useCallback(() => setRefreshKey((k) => k + 1), []);

  const beginRequest = useCallback((scope: string): RefreshRequest => {
    const claimed = (generations.current.get(scope) ?? 0) + 1;
    generations.current.set(scope, claimed);
    return {
      get superseded() {
        return !mounted.current || generations.current.get(scope) !== claimed;
      },
    };
  }, []);

  return { refreshKey, refresh, beginRequest };
}

export default useRefresh;
