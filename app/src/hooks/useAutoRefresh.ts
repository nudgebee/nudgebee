/**
 * useAutoRefresh — calls `onTick` every `intervalMs`, pausing while the tab is hidden.
 *
 * `intervalMs` of `null` is off, which is how a caller stops the timer without
 * unmounting anything.
 *
 * Two things this does that a bare `setInterval` does not:
 *
 *   - It re-arms AFTER each tick rather than on a fixed schedule. A tick here
 *     fans out real work — a dashboard refetches every panel — and
 *     `setInterval` would queue the next one whether or not the last had
 *     landed, so a refresh slower than its own interval stacks ticks instead of
 *     spacing them.
 *   - It stops while `document.hidden`, and on return fires straight away once
 *     a whole interval has passed. A tab left open overnight otherwise polls
 *     all night and still shows stale data the moment it is looked at.
 */
import { useEffect, useRef } from 'react';

export interface UseAutoRefreshOptions {
  /** False holds the timer without forgetting the interval — a screen pauses while it is being edited. */
  enabled?: boolean;
}

export function useAutoRefresh(intervalMs: number | null, onTick: () => void, { enabled = true }: UseAutoRefreshOptions = {}): void {
  /*
   * `onTick` is a fresh closure on most renders. In the effect's dep array it
   * would re-arm the timer on every render — on a screen that renders more
   * often than its interval, never firing at all.
   */
  const tick = useRef(onTick);
  useEffect(() => {
    tick.current = onTick;
  }, [onTick]);

  useEffect(() => {
    if (!enabled || intervalMs === null) return undefined;

    let timer: number | null = null;
    /*
     * When the pending tick is due, as an absolute time rather than how long ago
     * it was armed. A tab hidden and shown twice inside one interval re-arms
     * twice, each time for whatever is left; measuring from the last arm would
     * then compare a part-interval wait against the whole interval and push the
     * tick further out on every cycle.
     */
    let dueAt = Date.now() + intervalMs;

    const clear = () => {
      if (timer !== null) window.clearTimeout(timer);
      timer = null;
    };

    const arm = (delay: number): void => {
      clear();
      dueAt = Date.now() + delay;
      timer = window.setTimeout(() => {
        timer = null;
        tick.current();
        arm(intervalMs);
      }, delay);
    };

    const onVisibilityChange = () => {
      if (document.hidden) {
        // The pending tick is dropped, not paused: `dueAt` is what the return
        // reads to work out how much of the interval is still owed.
        clear();
        return;
      }
      const now = Date.now();
      if (now >= dueAt) {
        tick.current();
        arm(intervalMs);
        return;
      }
      arm(dueAt - now);
    };

    if (!document.hidden) arm(intervalMs);
    document.addEventListener('visibilitychange', onVisibilityChange);
    return () => {
      clear();
      document.removeEventListener('visibilitychange', onVisibilityChange);
    };
  }, [intervalMs, enabled]);
}

export default useAutoRefresh;
