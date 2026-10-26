import { useEffect, useState } from 'react';
import apiSpendWindows, { primarySpendWindow, type SpendWindow } from '@api1/spend-windows';

export interface AccountSpendWindowState {
  window: SpendWindow | null;
  loading: boolean;
  failed: boolean;
}

/**
 * One account's monthly spend windows from spend_windows_v2, in the currency it
 * spends most in: the same figures as the cluster summary and the Home cards.
 * A failed request sets `failed`, so a card never shows it as $0.
 */
export function useAccountSpendWindow(accountId?: string | null, enabled = true): AccountSpendWindowState {
  // State is tagged with the request it answers, so the render after the
  // account changes never pairs the previous account's figures with the new one.
  const key = `${accountId ?? ''}|${enabled}`;
  const active = Boolean(accountId && enabled && accountId !== 'demo');
  const [state, setState] = useState<AccountSpendWindowState & { key: string }>({ window: null, loading: active, failed: false, key });

  useEffect(() => {
    if (!active) {
      setState({ window: null, loading: false, failed: false, key });
      return;
    }
    let cancelled = false;
    setState({ window: null, loading: true, failed: false, key });
    apiSpendWindows
      .listSpendWindows({ accountIds: [accountId as string] })
      .then((rows) => {
        if (!cancelled) setState({ window: primarySpendWindow(rows), loading: false, failed: false, key });
      })
      .catch((err) => {
        console.error('Failed to load spend windows:', err);
        if (!cancelled) setState({ window: null, loading: false, failed: true, key });
      });
    return () => {
      cancelled = true;
    };
  }, [accountId, active, key]);

  if (state.key !== key) return { window: null, loading: active, failed: false };
  return { window: state.window, loading: state.loading, failed: state.failed };
}
