/**
 * RefreshButton — the standard refresh trigger for listing-screen toolbars.
 *
 * Drop it in `ListingLayout.Toolbar`'s `actions` slot, rightmost, after
 * `DownloadButton`. Prefer this over wiring `ds/Button` + a Refresh icon at
 * each call site: the six hand-rolled ones it replaces disagreed on size,
 * tone, tooltip, `loading` and `id`.
 *
 * Appearance is deliberately not configurable — the point is that every
 * refresh in the app looks and behaves the same. Only `size` is exposed, for
 * toolbars whose other buttons are `md`.
 *
 * Pairs with `@hooks/useRefresh`, which supplies the stale-response guard this
 * button cannot provide (it owns the click, not the request).
 *
 *   <RefreshButton id='events-refresh' onRefresh={fetchEvents} loading={loading} />
 *
 * `loading` is optional but recommended: 127 screens already hold a `loading`
 * state, and passing it keeps the spinner tied to the real fetch. Omit it only
 * when `onRefresh` returns a Promise that settles with the fetch, in which
 * case the button tracks that instead.
 */
import * as React from 'react';
import RefreshIcon from '@mui/icons-material/Refresh';
import { Button } from '@ui/Button';

/**
 * A response that arrives in under this long reads as "nothing happened" — the
 * spinner flashes and the user clicks again. Hold it briefly so the click is
 * visibly acknowledged.
 */
const MIN_SPIN_MS = 400;

export interface RefreshButtonProps {
  /** Re-run the screen's current query. Sync, or a Promise that settles with it. */
  onRefresh: () => void | Promise<unknown>;
  /** The screen's own loading state. When given, it drives the spinner. */
  loading?: boolean;
  /** Stable id — also used as `data-testid`. Required: e2e needs to find this. */
  id: string;
  size?: 'sm' | 'md';
  disabled?: boolean;
}

export default function RefreshButton({ onRefresh, loading, id, size = 'sm', disabled = false }: RefreshButtonProps) {
  const controlled = loading !== undefined;
  const [selfBusy, setSelfBusy] = React.useState(false);
  const [displayBusy, setDisplayBusy] = React.useState(false);
  const inFlight = React.useRef(false);
  const startedAt = React.useRef(0);
  const mounted = React.useRef(true);

  React.useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  const busy = controlled ? (loading as boolean) : selfBusy;

  React.useEffect(() => {
    if (busy) {
      startedAt.current = Date.now();
      setDisplayBusy(true);
      return;
    }
    // Trailing edge: keep spinning until MIN_SPIN_MS has passed since the
    // start. When the button was never busy this is a timer that sets false
    // to false — harmless, and cheaper than tracking a third state.
    const wait = Math.max(0, MIN_SPIN_MS - (Date.now() - startedAt.current));
    const timer = setTimeout(() => {
      if (mounted.current) setDisplayBusy(false);
    }, wait);
    return () => clearTimeout(timer);
  }, [busy]);

  const handleClick = async () => {
    if (inFlight.current || busy || disabled) return;
    inFlight.current = true;
    if (!controlled) setSelfBusy(true);
    try {
      await onRefresh();
    } catch {
      // The screen owns its own error reporting — every caller already has a
      // .catch() that sets its error state. Surfacing it again here would
      // double-report on 100+ screens.
    } finally {
      inFlight.current = false;
      if (mounted.current && !controlled) setSelfBusy(false);
    }
  };

  return (
    <Button
      id={id}
      data-testid={id}
      tone='secondary'
      size={size}
      composition='icon-only'
      icon={<RefreshIcon fontSize='small' />}
      aria-label='Refresh'
      tooltip='Refresh'
      loading={displayBusy}
      disabled={disabled}
      onClick={handleClick}
    />
  );
}
