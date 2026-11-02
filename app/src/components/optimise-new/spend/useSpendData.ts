import { useEffect, useMemo, useRef, useState } from 'react';
import apiHome from '@api1/home';
import recommendationApi from '@api1/recommendation';
import { listSpendAnomalyMarkers, type SpendAnomalyMarker } from '@api1/spend-anomaly';
import apiSpendWindows, {
  summarizeSpendByCurrency,
  type DailySpend,
  type SpendCurrencyBlock,
  type SpendService,
  type SpendWindow,
} from '@api1/spend-windows';
import { DEFAULT_STATUS, RECOMMENDATION_CATEGORIES, UPGRADE_PLANNER_RULES } from '../utils';
import { deriveEnvironment } from '../summary/transformRecommendation';
import type { Environment } from '../summary/insights';
import { anomaliesByAccount, buildAccountRows, buildSavingsSummary, type AccountRow, type SavingsSummary } from './spendModel';

export interface SpendAccount {
  account_name: string;
  cloud_provider: string;
  account_env?: string;
}

export type BandStatus = 'loading' | 'ok' | 'error' | 'denied';

export interface Band<T> {
  status: BandStatus;
  data: T | null;
}

const LOADING: Band<never> = { status: 'loading', data: null };

// Bounded by accounts × 4 safety bands × categories × 5 severities.
const SAVINGS_ROW_LIMIT = 10000;

const TREND_DAYS = 90;

const toBand = <T>(promise: Promise<T>, setBand: (band: Band<T>) => void, isCancelled: () => boolean) => {
  promise
    .then((data) => {
      if (!isCancelled()) setBand({ status: 'ok', data });
    })
    .catch((err) => {
      console.error('Spend tab: failed to load a band:', err);
      if (!isCancelled()) setBand({ status: err?.denied ? 'denied' : 'error', data: null });
    });
};

const utcDay = (date: Date) => date.toISOString().slice(0, 10);

/**
 * The end of the trend, exclusive: today, or the first day after a closed
 * month ("2026-09" → 1 Oct), whichever is earlier.
 */
export const trendEnd = (month: string | null, today: Date = new Date()): Date => {
  if (!month) return today;
  const [y, m] = month.split('-').map(Number);
  const after = new Date(Date.UTC(y, m, 1));
  return after < today ? after : today;
};

/**
 * Everything the Spend tab shows, one band per request so each loads and fails
 * on its own. Spend figures come from spend_windows_v2; this hook only adds them
 * up within a currency and joins them with savings per account. `month`
 * ("2026-09") reads a closed month's spend; savings and results are always now.
 */
export function useSpendData(accountId: string | null, envFilter: Environment | null, tableView = false, month: string | null = null) {
  const [accounts, setAccounts] = useState<Band<Record<string, SpendAccount>>>(LOADING);
  const [accountsAttempt, setAccountsAttempt] = useState(0);
  const [windows, setWindows] = useState<Band<SpendWindow[]>>(LOADING);
  const [trend, setTrend] = useState<Band<DailySpend[]>>(LOADING);
  const [services, setServices] = useState<Band<SpendService[]>>(LOADING);
  const [tableWindows, setTableWindows] = useState<Band<SpendWindow[]>>(LOADING);
  // The scope and attempt the Table view's windows were last loaded for, so
  // switching back to the table reuses them instead of scanning again.
  const tableLoadedFor = useRef<string | null>(null);
  const [spendAttempt, setSpendAttempt] = useState(0);
  const [savingsRows, setSavingsRows] = useState<Band<Awaited<ReturnType<typeof recommendationApi.getRecommendationSavingsBreakdown>>>>(LOADING);
  const [savingsAttempt, setSavingsAttempt] = useState(0);
  const [results, setResults] = useState<Band<Record<string, { count: number; savings: number }>>>(LOADING);
  const [resultsAttempt, setResultsAttempt] = useState(0);
  const [markers, setMarkers] = useState<Band<SpendAnomalyMarker[]>>(LOADING);
  const [flaggedServices, setFlaggedServices] = useState<SpendService[]>([]);

  useEffect(() => {
    let cancelled = false;
    setAccounts(LOADING);
    apiHome
      .getCloudAccounts()
      .then((data: any) => {
        if (cancelled) return;
        if (!Array.isArray(data)) {
          setAccounts({ status: 'error', data: null });
          return;
        }
        const map: Record<string, SpendAccount> = {};
        data.forEach((a: any) => {
          if (a.id) map[a.id] = { account_name: a.account_name, cloud_provider: a.cloud_provider, account_env: a.account_env };
        });
        setAccounts({ status: 'ok', data: map });
      })
      .catch((err: unknown) => {
        console.error('Spend tab: failed to load accounts:', err);
        if (!cancelled) setAccounts({ status: 'error', data: null });
      });
    return () => {
      cancelled = true;
    };
  }, [accountsAttempt]);

  const accountMap = accounts.data;

  // Every account the scope bar selects. Spend always sends the explicit list,
  // so its scans stay on the account index; savings and results send none when
  // nothing is filtered, which is how the Cost and Resolutions tabs read "all".
  const scopedIds = useMemo((): string[] | null => {
    if (!accountMap) return null;
    const inEnv = (id: string) => !envFilter || deriveEnvironment(accountMap[id]?.account_env, accountMap[id]?.account_name || '') === envFilter;
    if (accountId) return inEnv(accountId) ? [accountId] : [];
    return Object.keys(accountMap).filter(inEnv);
  }, [accountMap, accountId, envFilter]);
  const filtered = Boolean(accountId || envFilter);
  const scopeKey = JSON.stringify(scopedIds);

  useEffect(() => {
    if (accounts.status === 'error') {
      setWindows({ status: 'error', data: null });
      setTrend({ status: 'error', data: null });
      setServices({ status: 'error', data: null });
      return;
    }
    if (!scopedIds) return;
    if (scopedIds.length === 0) {
      setWindows({ status: 'ok', data: [] });
      setTrend({ status: 'ok', data: [] });
      setServices({ status: 'ok', data: [] });
      return;
    }
    let cancelled = false;
    const isCancelled = () => cancelled;
    setWindows(LOADING);
    setTrend(LOADING);
    setServices(LOADING);
    const end = trendEnd(month);
    const from = new Date(end.getTime() - (TREND_DAYS + 2) * 24 * 60 * 60 * 1000);
    toBand(apiSpendWindows.listSpendWindows({ accountIds: scopedIds, month }), setWindows, isCancelled);
    toBand(apiSpendWindows.listDailySpend({ accountIds: scopedIds, from: utcDay(from), to: utcDay(end) }), setTrend, isCancelled);
    toBand(apiSpendWindows.listSpendServices({ accountIds: scopedIds, month }), setServices, isCancelled);
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [scopeKey, accounts.status, spendAttempt, month]);

  // Year to date widens the scan to 1 January, so only the Table view asks for
  // it, and only while it is open.
  useEffect(() => {
    if (!tableView) return;
    if (accounts.status === 'error') {
      setTableWindows({ status: 'error', data: null });
      return;
    }
    if (!scopedIds) return;
    if (scopedIds.length === 0) {
      setTableWindows({ status: 'ok', data: [] });
      return;
    }
    const loadKey = `${scopeKey}|${spendAttempt}|${month}`;
    if (tableLoadedFor.current === loadKey) return;
    let cancelled = false;
    setTableWindows(LOADING);
    toBand(
      apiSpendWindows.listSpendWindows({ accountIds: scopedIds, withYtd: true, month }).then((rows) => {
        if (!cancelled) tableLoadedFor.current = loadKey;
        return rows;
      }),
      setTableWindows,
      () => cancelled
    );
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [scopeKey, accounts.status, spendAttempt, tableView, month]);

  useEffect(() => {
    if (accounts.status === 'error') {
      setSavingsRows({ status: 'error', data: null });
      return;
    }
    if (!scopedIds) return;
    if (scopedIds.length === 0) {
      setSavingsRows({ status: 'ok', data: [] });
      return;
    }
    let cancelled = false;
    setSavingsRows(LOADING);
    toBand(
      recommendationApi.getRecommendationSavingsBreakdown({
        accountId: filtered ? scopedIds : undefined,
        category: RECOMMENDATION_CATEGORIES,
        excludeRuleName: UPGRADE_PLANNER_RULES,
        status: DEFAULT_STATUS,
        limit: SAVINGS_ROW_LIMIT,
      }),
      setSavingsRows,
      () => cancelled
    );
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [scopeKey, accounts.status, savingsAttempt]);

  useEffect(() => {
    if (accounts.status === 'error') {
      setResults({ status: 'error', data: null });
      return;
    }
    if (!scopedIds) return;
    // An empty account list means "every account" to this endpoint.
    if (scopedIds.length === 0) {
      setResults({ status: 'ok', data: {} });
      return;
    }
    let cancelled = false;
    setResults(LOADING);
    toBand(recommendationApi.getRecommendationResolutionStatusTotals({ accountId: filtered ? scopedIds : undefined }), setResults, () => cancelled);
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [scopeKey, accounts.status, resultsAttempt]);

  // Spend anomalies only mark rows: without them (no access, a failed read) the
  // tab shows no markers and no notice. They say what is unusual now, so a
  // closed month shows none.
  useEffect(() => {
    if (!scopedIds || scopedIds.length === 0 || month) {
      setMarkers({ status: 'ok', data: [] });
      return;
    }
    let cancelled = false;
    setMarkers(LOADING);
    toBand(listSpendAnomalyMarkers({ accountIds: scopedIds }), setMarkers, () => cancelled);
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [scopeKey, spendAttempt, month]);

  const anomalies = useMemo(() => anomaliesByAccount(markers.data || []), [markers.data]);

  // A flagged service outside an account's top services is not in the services
  // band; read just those, so its row shows the same figures as the others.
  useEffect(() => {
    if (!services.data) {
      setFlaggedServices([]);
      return;
    }
    const loaded = new Set(services.data.map((s) => `${s.accountId}|${s.service}`));
    const missing = Object.entries(anomalies).flatMap(([id, a]) =>
      Object.keys(a.services)
        .filter((name) => !loaded.has(`${id}|${name}`))
        .map((name) => [id, name])
    );
    if (missing.length === 0) {
      setFlaggedServices([]);
      return;
    }
    let cancelled = false;
    const wanted = new Set(missing.map(([id, name]) => `${id}|${name}`));
    apiSpendWindows
      .listSpendServicesByName({
        accountIds: [...new Set(missing.map(([id]) => id))],
        services: [...new Set(missing.map(([, name]) => name))],
        month,
      })
      .then((rows) => {
        if (!cancelled) setFlaggedServices(rows.filter((s) => wanted.has(`${s.accountId}|${s.service}`)));
      })
      .catch((err) => {
        console.error('Spend tab: failed to load flagged services:', err);
        if (!cancelled) setFlaggedServices([]);
      });
    return () => {
      cancelled = true;
    };
  }, [services.data, anomalies, month]);

  const accountName = (id: string) => accountMap?.[id]?.account_name || id;

  const spendBlocks = useMemo(
    (): SpendCurrencyBlock[] | null => (windows.data ? summarizeSpendByCurrency(windows.data, accountName) : null),
    [windows.data, accountMap]
  ); // eslint-disable-line react-hooks/exhaustive-deps

  const savings = useMemo((): SavingsSummary | null => (savingsRows.data ? buildSavingsSummary(savingsRows.data) : null), [savingsRows.data]);

  const accountRows = useMemo(
    (): AccountRow[] => buildAccountRows(scopedIds || [], accountMap || {}, windows.data, savingsRows.data),
    [scopedIds, accountMap, windows.data, savingsRows.data]
  );

  return {
    accounts,
    scopedIds: scopedIds || [],
    filtered,
    windows,
    spend: { status: windows.status, data: spendBlocks } as Band<SpendCurrencyBlock[]>,
    trend,
    tableWindows,
    services,
    anomalies,
    flaggedServices,
    savings: { status: savingsRows.status, data: savings } as Band<SavingsSummary>,
    results,
    accountRows,
    spendRowsStatus: windows.status,
    savingsRowsStatus: savingsRows.status,
    retrySpend: () => (accounts.status === 'error' ? setAccountsAttempt((n) => n + 1) : setSpendAttempt((n) => n + 1)),
    retrySavings: () => (accounts.status === 'error' ? setAccountsAttempt((n) => n + 1) : setSavingsAttempt((n) => n + 1)),
    retryResults: () => (accounts.status === 'error' ? setAccountsAttempt((n) => n + 1) : setResultsAttempt((n) => n + 1)),
  };
}
