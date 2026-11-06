import { useEffect, useRef, useState } from 'react';
import observability from '@api1/observability';
import apiDashboards, { isCommandDatasource, type AccountOption, type Panel, type PanelQueryResult } from '@api1/dashboards';
import { draftFromQuery, findTable, renderEntityQuery, type EntityColumnFormat, type EntityQueryDraft } from './entityQuery';
import { runTracePanel } from './traceQuery';
import { panelQueryAccounts, resolvePanelAccounts } from './panelAccounts';
import { ES_PROVIDER, metricsProviderFields } from './panelProviders';
import { accountPrefixed, alignSeries, combineOf, toRawSeries, type RawSeries } from './panelSeries';
import { entityPanelData } from './entityPanelData';
import { acquirePanelSlot } from './panelQueue';
import { accountCappedWarning, capSeriesByAccount, MAX_CHART_SERIES, MAX_TABLE_SERIES, PANEL_TIMEOUT_MS, panelStep } from './panelBounds';
import { breachingLinePreference, linePreferenceKey } from './panelThresholds';
import { convertNumberToTimestamp } from 'src/utils/common';
import { renderTemplate, type VariableValues } from './templating';
import { appliedViewerFilters, withViewerFilters, type ViewerFilter } from './panelViewerFilters';

export interface PanelSeries {
  label: string;
  /** `null` where the series reported nothing — a gap, not a zero. */
  values: (number | null)[];
  /** The account this series came from, on a panel that queried several. See RawSeries. */
  accountLabel?: string;
  /** The account's id, resolved from its label — what a drill-down link's path needs. Absent on a consolidated series. */
  accountId?: string;
  /** The series' PromQL label map, kept for chart data-link token substitution. See RawSeries. */
  metric?: Record<string, string>;
  /** True for the series that adds the accounts up — see consolidatedSeries. */
  consolidated?: boolean;
}

/**
 * A table cell's kind, so the renderer knows what to hand the cell to — the
 * same Datetime / Currency / Memory / Number components the product's listings
 * use. Everything not named here renders as plain text.
 */
export type ColumnKind = 'time' | 'text' | EntityColumnFormat;

export interface PanelTable extends PanelQueryResult {
  /** Per column; absent means every column is plain text. */
  column_kinds?: ColumnKind[];
  /**
   * The QUERY's column names, where `columns` holds display labels — the two
   * differ for an entity panel, whose headers are relabelled below. A panel's
   * link and hidden columns name the query's columns, so they resolve against
   * this; absent means `columns` already holds the query's own names.
   */
  column_names?: string[];
}

/** Why a panel has nothing to show. */
export type PanelErrorKind = 'config' | 'blocked' | 'filter' | 'failed';

export interface PanelError {
  kind: PanelErrorKind;
  message: string;
  /** The provider's own reason, when it gave one — a PromQL syntax error, an unreachable endpoint. */
  detail?: string;
}

/** The common case: something downstream broke. */
function failure(message: string, detail?: string): PanelError {
  return detail ? { kind: 'failed', message, detail } : { kind: 'failed', message };
}

export interface PanelData {
  labels: string[];
  /** The same axis as `labels`, in epoch milliseconds. */
  timestamps?: number[];
  series: PanelSeries[];
  /**
   * Command, entity and log datasources return a snapshot table instead of
   * series. Present only for those panels.
   */
  table?: PanelTable;
  /**
   * Accounts that were queried and could not answer. A stat adds up what it got,
   * so the number is only checkable if the panel can also say who is missing
   * from it — `warning` says so in prose, this says so in parts.
   */
  failedAccounts?: string[];
  /**
   * Accounts that answered with no series at all. Not a failure — the query ran —
   * but a stat that left them out would read as if they had never been asked,
   * and a cluster reporting nothing is often the one worth looking at.
   */
  emptyAccounts?: string[];
  /**
   * How many series the chart is drawing out of how many the query returned,
   * when the cap in panelBounds trimmed it. A chart judging its thresholds says
   * so in the hover, since a line it never drew is a line it never judged.
   */
  capped?: { shown: number; total: number };
  /** The query stopped at its row limit, so a chart or stat built from its rows shows part of the data. */
  truncated?: boolean;
}

interface Options {
  panel: Panel;
  /** Every account the viewer can see; the panel's scope resolves against it. */
  accounts: AccountOption[];
  /** Viewer's narrowing selection. Empty = no filter applied. */
  accountFilter?: string[];
  /** The viewer's column filters — traces and `nudgebee` panels only. See panelViewerFilters.ts. */
  viewerFilters?: ViewerFilter[];
  variables: VariableValues;
  startTime: number;
  endTime: number;
  /** Changes to force a refetch with everything else identical. */
  refreshKey?: string | number;
  /** `false` holds the query back entirely — the panel renders its skeleton and fetches nothing. */
  enabled?: boolean;
  /**
   * Skips the load queue. For the panel a person is looking AT rather than one
   * that happens to be on screen — the editor's preview, and the PNG capture
   * that needs every panel drawn — neither of which should wait behind a
   * dashboard's own panels.
   */
  immediate?: boolean;
}

/** Fetches one panel's data, across every account the panel is scoped to. */
export function usePanelData({
  panel,
  accounts,
  accountFilter,
  viewerFilters,
  variables,
  startTime,
  endTime,
  refreshKey,
  enabled = true,
  immediate = false,
}: Options) {
  const [data, setData] = useState<PanelData | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<PanelError | null>(null);
  const [warning, setWarning] = useState<string | null>(null);
  /**
   * The last metrics answer, before the series cap — kept so that editing a
   * chart's thresholds can re-rank the lines it keeps without refetching. See
   * shapeMetrics.
   */
  const lastMetrics = useRef<MetricsAnswer | null>(null);
  const preferKey = linePreferenceKey(panel);

  const scoped = resolvePanelAccounts(panel, accounts);
  // `nudgebee` panels reach the query engine, which takes every account in one
  // call; `metrics` panels fan out and combine what comes back. Both answer for
  // every account they were scoped to rather than the first. See panelQueryAccounts.
  const { accounts: resolved } = panelQueryAccounts(scoped, accountFilter, panel.datasource === 'nudgebee' || panel.datasource === 'metrics');
  // Distinguishes "the filter hid everything" from "this panel has no accounts",
  // which need different messages.
  const filteredOut = scoped.length > 0 && resolved.length === 0;
  // Serialised for the same reason as targetsKey: a fresh array identity per
  // render must not retrigger the fetch.
  const accountsKey = resolved.map((a) => a.value).join(',');

  // Serialised so a new object identity per render doesn't refetch forever.
  // The entity `query` is in here alongside `expr`: it is where an entity
  // panel's filters live, so without it changing a variable those filters
  // reference would substitute a new value that never gets fetched.
  const targetsKey = JSON.stringify(
    (panel.targets || []).map((t) => [
      t.ref_id,
      renderTemplate(t.expr || '', variables),
      t.query ? renderEntityQuery(t.query, (v, f) => renderTemplate(v, variables, f), variables) : undefined,
      t.legend_format,
      t.hide,
    ])
  );
  // Only the filters that narrow anything: adding a column with no value picked
  // yet must not refetch an unchanged answer.
  const viewerFiltersKey = JSON.stringify(appliedViewerFilters(viewerFilters || []));

  /**
   * Being on screen says the panel SHOULD load; the queue says when. Without it
   * one screenful of short stat panels is a dozen simultaneous provider queries
   * — see panelQueue.ts. Admission is per panel and permanent: a panel that has
   * loaded once refetches freely on a time-range change or Refresh, which is a
   * deliberate action rather than the open-the-dashboard stampede this bounds.
   */
  const [admitted, setAdmitted] = useState(false);
  const releaseSlot = useRef<(() => void) | null>(null);
  const wantsSlot = enabled && !immediate && panel.type !== 'text' && !admitted;

  useEffect(() => {
    if (!wantsSlot) return;
    let cancelled = false;
    acquirePanelSlot().then((release) => {
      // Scrolled away or unmounted while queued: give the slot straight back
      // rather than holding it for a panel nobody is looking at.
      if (cancelled) {
        release();
        return;
      }
      releaseSlot.current = release;
      setAdmitted(true);
    });
    return () => {
      cancelled = true;
    };
  }, [wantsSlot]);

  // The slot is held only for the FIRST load. `loading` false with something to
  // show means that load has settled — as does an early return that set an error
  // without ever fetching, which is why this keys on the outcome and not on the
  // request. The queue's own timeout covers a panel that somehow reports neither.
  useEffect(() => {
    if (!admitted) return;
    /*
     * Scrolled back out of view. A fetch abandoned this way never clears
     * `loading` — the request's `finally` skips the cancelled run — so the
     * settle path below could never fire, and the slot sat held until the
     * queue's 15s timeout took it back, starving whatever was queued behind a
     * panel nobody is looking at any more.
     *
     * Admission is given back only when a load was actually in flight. A
     * settled panel keeps it, so scrolling past one still refetches freely on
     * the next Refresh — the stampede this queue bounds is the open, not that.
     */
    if (!enabled) {
      releaseSlot.current?.();
      releaseSlot.current = null;
      if (loading) setAdmitted(false);
      return;
    }
    if (loading) return;
    if (!data && !error) return;
    releaseSlot.current?.();
    releaseSlot.current = null;
  }, [admitted, enabled, loading, data, error]);

  // Releasing on unmount as well: a panel torn down mid-flight must not take its
  // slot with it. The release is idempotent, so the settle path may have run too.
  useEffect(
    () => () => {
      releaseSlot.current?.();
      releaseSlot.current = null;
    },
    []
  );

  useEffect(() => {
    if (panel.type === 'text') return;
    // Off-screen, or still queued behind other panels: no request, and no error
    // either — an untried panel must not claim it has no accounts.
    if (!enabled || !(admitted || immediate)) return;
    const targets = (panel.targets || []).filter((t) => !t.hide);
    setWarning(null);
    // A new request: the kept answer belongs to the query being replaced.
    lastMetrics.current = null;
    // Nothing to resolve a provider from. Say so rather than rendering an empty
    // chart that reads as "these accounts have no data".
    if (resolved.length === 0) {
      if (filteredOut) {
        setError({ kind: 'filter', message: 'No accounts match the current filter.' });
      } else if (panel.account_type) {
        setError({ kind: 'blocked', message: `No ${panel.account_type} accounts are available to you.` });
      } else {
        // The "Edit it and pick one" tail is now the button underneath.
        setError({ kind: 'config', message: 'This panel has no account selected' });
      }
      return;
    }
    if (targets.length === 0) {
      setData({ labels: [], series: [] });
      return;
    }

    /*
     * One flag and one deadline for every path below. The flag is set by the
     * effect's cleanup (scrolled away, range changed, unmounted) and by the
     * deadline, and every callback checks it before touching state. The
     * deadline aborts the request and leaves a retryable error: the relay
     * allows 30s and the query engine 120s, and a panel that waited on either
     * held its skeleton — and its load slot — for as long as they did.
     */
    let cancelled = false;
    const controller = new AbortController();
    const deadline = setTimeout(() => {
      if (cancelled) return;
      cancelled = true;
      controller.abort();
      setError(failure(`No answer after ${PANEL_TIMEOUT_MS / 1000}s. Retry, or narrow the query.`));
      setData(null);
      setLoading(false);
    }, PANEL_TIMEOUT_MS);
    /** The cleanup: stops the clock and whatever is still in flight. */
    const stop = () => {
      cancelled = true;
      clearTimeout(deadline);
      controller.abort();
    };
    /**
     * A request has answered, well or badly: the deadline no longer applies.
     * Without this the clock kept running past a successful answer and, 30s
     * after the panel had drawn, replaced its data with the timeout error.
     */
    const settle = () => {
      clearTimeout(deadline);
      if (!cancelled) setLoading(false);
    };

    // Traces are read through the TRACES SERVICE, not the query engine.
    if (panel.datasource === 'traces') {
      const stored = targets[0]?.query;
      if (!stored) {
        setError({ kind: 'config', message: 'This panel has no query' });
        // Nothing was sent, so nothing to wait for: stop the clock too.
        return stop();
      }
      setLoading(true);
      setError(null);

      // One account: the traces API takes a single accountId, which is why a
      // traces panel resolves to exactly one (auto-selected, or picked). The
      // traces client takes no signal, so the deadline is the only bound here.
      runTracePanel(
        draftFromQuery(renderEntityQuery(stored, (v, f) => renderTemplate(v, variables, f), variables)),
        resolved[0].value,
        startTime,
        endTime,
        viewerFilters
      )
        .then((result) => {
          if (cancelled) return;
          const notes: string[] = [];
          if (result.unsupported.length > 0) {
            notes.push(`Ignored filters this trace store cannot apply: ${result.unsupported.join(', ')}.`);
          }
          if (result.overwritten.length > 0) {
            notes.push(
              `Only the last filter on ${result.overwritten.join(
                ', '
              )} ran: two filters with the same column and operator cannot both apply. Combine them into one — "is one of" for exact values, "matches regex" for patterns (a|b).`
            );
          }
          if (notes.length > 0) setWarning(notes.join(' '));
          setData({ labels: [], series: [], table: result });
        })
        .catch((err) => {
          if (cancelled) return;
          setError(failure(err?.message || 'Could not load traces for this panel.'));
          setData(null);
        })
        .finally(settle);

      return stop;
    }

    // `nudgebee` panels read the internal query engine.
    if (panel.datasource === 'nudgebee') {
      const stored = targets[0]?.query;
      const query = stored
        ? withViewerFilters(
            renderEntityQuery(stored, (v, f) => renderTemplate(v, variables, f), variables),
            viewerFilters || []
          )
        : undefined;
      if (!query) {
        setError({ kind: 'config', message: 'This panel has no query' });
        return stop();
      }
      setLoading(true);
      setError(null);

      apiDashboards
        .executeEntityQuery(
          {
            account_ids: resolved.map((a) => a.value),
            datasource: panel.datasource,
            query,
            time_column: targets[0]?.time_column,
            start_time: startTime,
            end_time: endTime,
          },
          controller.signal
        )
        .then((res) => {
          if (cancelled) return;
          if (res.errors || !res.data) {
            setError(failure(gatewayMessage(res.errors) || 'Could not run this panel’s query.'));
            setData(null);
            return;
          }
          // Headers as the builder's labels, and datetime columns marked so the
          // renderer can use the same Datetime component the listings do.
          const draft = draftFromQuery(query, targets[0]?.time_column);
          if (panel.type === 'table') {
            setData({ labels: [], series: [], table: labelEntityColumns(res.data, draft) });
            return;
          }
          // A stat or a chart: the rows become the series those renderers draw.
          const built = entityPanelData(res.data, draft, panel.type, combineOf(panel));
          if ('problem' in built) {
            setError({ kind: 'config', message: built.problem });
            setData(null);
            return;
          }
          if (built.data.truncated) setWarning('Showing part of the data: the query reached its row limit. Narrow the time range or the filters.');
          setData(built.data);
        })
        // An abort rejects rather than resolving with `errors`; after the
        // deadline or a cleanup it is already accounted for.
        .catch((err) => {
          if (cancelled) return;
          setError(failure(err?.message || 'Could not run this panel’s query.'));
          setData(null);
        })
        .finally(settle);

      return stop;
    }

    // Logs come back as lines, not series.
    if (panel.datasource === 'logs') {
      setLoading(true);
      setError(null);
      const query = renderTemplate(targets[0]?.expr || '', variables, 'logql');
      const prefixWithAccountLabel = resolved.length > 1;

      Promise.allSettled(
        resolved.map((account) =>
          observability.fetchLogs(
            {
              account_id: account.value,
              query,
              start_time: startTime,
              end_time: endTime,
              limit: LOG_LINE_LIMIT,
              offset: 0,
              // A panel that names its provider queries THAT provider on every
              // account, rather than each account's own default — the expression is
              // written in one query language and only that provider can read it.
              // The source is left for the server to resolve per account, since the
              // same provider can be a user integration on one and agent-detected on
              // another.
              ...(panel.provider ? { log_provider: panel.provider } : {}),
              // An ES query names no index, so the index is sent beside it. Omitted
              // when the panel pins none, which leaves the backend on each account's
              // own configured default — the pre-existing behaviour.
              ...(panel.provider === ES_PROVIDER && panel.provider_index ? { request: { index: panel.provider_index } } : {}),
            },
            controller.signal
          )
        )
      )
        .then((settled) => {
          if (cancelled) return;
          const failures: string[] = [];
          const reasons: string[] = [];
          const rows: string[][] = [];

          settled.forEach((outcome, i) => {
            const account = resolved[i];
            const gqlErrors = outcome.status === 'fulfilled' ? (outcome.value as any)?.data?.errors : null;
            if (outcome.status === 'rejected' || gqlErrors?.length) {
              failures.push(account.label);
              reasons.push(outcome.status === 'rejected' ? String(outcome.reason?.message || '') : gatewayMessage(gqlErrors));
              return;
            }
            for (const line of (outcome.value as any)?.data?.data?.logs_list?.logs || []) {
              const cells = [formatLogTimestamp(line?.timestamp), String(line?.severity ?? ''), String(line?.message ?? '')];
              rows.push(prefixWithAccountLabel ? [account.label, ...cells] : cells);
            }
          });

          if (failures.length === resolved.length) {
            setError(failure(`Could not load logs for ${failures.join(', ')}.`, reasons.find(Boolean)));
            setData(null);
            return;
          }
          if (failures.length > 0) {
            setWarning(`No logs from ${failures.join(', ')} — showing the rest.`);
          }
          const columns = prefixWithAccountLabel ? ['Account', 'Time', 'Severity', 'Message'] : ['Time', 'Severity', 'Message'];
          const kinds: ColumnKind[] = columns.map((c) => (c === 'Time' ? 'time' : 'text'));
          setData({ labels: [], series: [], table: { columns, rows, column_kinds: kinds } });
        })
        .finally(settle);

      return stop;
    }

    // redis / rabbitmq / postgresql / kubectl run a command through the relay instead of querying a provider.
    if (isCommandDatasource(panel.datasource)) {
      setLoading(true);
      setError(null);
      const command = renderTemplate(targets[0]?.expr || '', variables);

      Promise.allSettled(
        resolved.map((account) =>
          apiDashboards.executePanelQuery(
            {
              account_id: account.value,
              datasource: panel.datasource,
              command,
              // Omitted, not sent empty, for the account's automatic choice.
              ...(panel.integration_id ? { integration_id: panel.integration_id } : {}),
            },
            controller.signal
          )
        )
      )
        .then((settled) => {
          if (cancelled) return;
          const failures: string[] = [];
          const answers: { account: string; result: PanelQueryResult }[] = [];

          settled.forEach((outcome, i) => {
            const account = resolved[i];
            const value = outcome.status === 'fulfilled' ? outcome.value : null;
            if (!value?.data || value.errors) {
              failures.push(account.label);
              return;
            }
            answers.push({ account: account.label, result: value.data });
          });

          if (answers.length === 0) {
            // The server's message is the useful one here — a rejected command,
            // a missing integration, an unreachable cluster all read differently.
            const first = settled.find((o) => o.status === 'fulfilled') as PromiseFulfilledResult<any> | undefined;
            setError(failure(gatewayMessage(first?.value?.errors) || `Could not run the command on ${failures.join(', ')}.`));
            setData(null);
            return;
          }
          if (failures.length > 0) {
            setWarning(`No response from ${failures.join(', ')} — showing the rest.`);
          }
          setData({ labels: [], series: [], table: mergeQueryResults(answers) });
        })
        .finally(settle);

      return stop;
    }

    setLoading(true);
    setError(null);

    const queries: Record<string, string> = {};
    const legendByKey: Record<string, string> = {};
    for (const t of targets) {
      const rendered = renderTemplate(t.expr || '', variables);
      if (!rendered.trim()) continue;
      queries[t.ref_id] = rendered;
      if (t.legend_format) legendByKey[t.ref_id] = t.legend_format;
    }

    if (Object.keys(queries).length === 0) {
      setData({ labels: [], series: [] });
      setLoading(false);
      return stop();
    }

    // Only prefix when there is more than one account — on a single-account
    // panel the prefix is noise on every series.
    const prefixWithAccount = resolved.length > 1;
    // A stat, gauge or table shows one value per series, so a single instant
    // sample is the whole answer. A table used to run the range query and keep
    // the last point — a 24h increase recomputed at every step, then thrown away.
    const singleValue = panel.type === 'stat' || panel.type === 'gauge' || panel.type === 'table' || panel.type === 'pie';
    // Sized to the panel, not left to the provider: the agent's default is 60s
    // whatever the range, which made Last 7 days 10k points per series.
    const step = panelStep(startTime, endTime);

    Promise.allSettled(
      resolved.map((account) => {
        // A panel that names its provider queries THAT provider on every account.
        // It supersedes the AWS default: an author who picked Prometheus for a
        // panel meant it, and silently redirecting one account to CloudWatch would
        // run PromQL against a backend that cannot read it.
        const { cloudwatch, fields } = metricsProviderFields(panel, account);
        // CloudWatch has no instant form — it always answers with a range.
        const instant = !cloudwatch && singleValue;
        return observability.metricsQuery(
          {
            account_id: account.value,
            queries,
            start_time: startTime,
            end_time: endTime,
            instant,
            ...(instant ? {} : { step_interval: step }),
            ...fields,
          },
          controller.signal
        );
      })
    )
      .then((settled) => {
        if (cancelled) return;
        const raw: RawSeries[] = [];
        const failed: string[] = [];
        const empty: string[] = [];
        const failedKeys: FailedKey[] = [];
        const reasons: string[] = [];

        settled.forEach((outcome, i) => {
          const account = resolved[i];
          // A rejected promise is a transport failure; a resolved one can still carry GraphQL errors in the
          // body, which are just as fatal for this account.
          const gqlErrors = outcome.status === 'fulfilled' ? (outcome.value as any)?.data?.errors : null;
          if (outcome.status === 'rejected' || gqlErrors?.length) {
            failed.push(account.label);
            // A deadline or an unmount never gets here — `cancelled` returned above — so a rejection is the
            // request itself failing, and its message is the reason.
            const reason = outcome.status === 'rejected' ? String(outcome.reason?.message || '') : gatewayMessage(gqlErrors);
            if (reason) reasons.push(reason);
            return;
          }
          const results: any[] = (outcome.value as any)?.data?.data?.metrics_list?.results || [];
          // A query that failed comes back as an empty key carrying `error`, not as a failed request.
          // Read as an empty answer, a broken query or an unreachable provider "matched nothing".
          const keyErrors = results.filter((r) => r?.error);
          const answered = toRawSeries(results, legendByKey);
          if (keyErrors.length > 0 && answered.length === 0) {
            failed.push(account.label);
            reasons.push(String(keyErrors[0].error));
            return;
          }
          for (const r of keyErrors) failedKeys.push({ key: String(r.query_key), account: account.label });
          if (answered.length === 0) empty.push(account.label);
          for (const s of answered) {
            raw.push(prefixWithAccount ? { ...s, label: accountPrefixed(account.label, s.label), accountLabel: account.label } : s);
          }
        });

        if (failed.length === resolved.length) {
          setError(failure(`Could not load data for ${failed.join(', ')}.`, reasons[0]));
          setData(null);
          return;
        }
        const answer: MetricsAnswer = { raw, failed, empty, failedKeys, step, accounts: resolved };
        lastMetrics.current = answer;
        const shaped = shapeMetrics(answer, panel);
        if (shaped.warning) setWarning(shaped.warning);
        setData(shaped.data);
      })
      .finally(settle);

    return stop;
  }, [
    accountsKey,
    filteredOut,
    panel.account_type,
    panel.type,
    // A platform-data stat combines its rows itself, so the choice refetches.
    panel.options?.combine,
    panel.datasource,
    // The provider is sent on the request, so changing it in the editor has to
    // refetch — without this the preview would keep showing the previous
    // provider's answer under the new provider's name.
    panel.provider,
    panel.provider_index,
    panel.region,
    // Same for the integration: a new pin is a different database.
    panel.integration_id,
    targetsKey,
    viewerFiltersKey,
    startTime,
    endTime,
    refreshKey,
    enabled,
    admitted,
    immediate,
  ]);

  // Thresholds are judged on the fetched data, not part of the fetch — but on a
  // capped chart they decide which lines are kept. A changed step re-ranks the
  // answer already in hand rather than asking the provider again.
  useEffect(() => {
    const answer = lastMetrics.current;
    if (!answer || !preferKey) return;
    const shaped = shapeMetrics(answer, panel);
    if (!shaped.data.capped) return;
    setWarning(shaped.warning);
    setData(shaped.data);
    // Only the preference matters here; the fetch effect owns everything else.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [preferKey]);

  return { data, loading, error, warning };
}

/** One query of a panel that failed on an account where its other queries answered. */
interface FailedKey {
  key: string;
  account: string;
}

/** A metrics answer as fetched: every series, before the cap. */
interface MetricsAnswer {
  raw: RawSeries[];
  failed: string[];
  empty: string[];
  failedKeys: FailedKey[];
  step: number;
  /** The accounts asked, so a series' account label can be turned back into an id. */
  accounts: { value: string; label: string }[];
}

/**
 * Caps, aligns and annotates a metrics answer for drawing.
 *
 * Bounded before anything is aligned or drawn: Chart.js makes a dataset of every
 * series and the legend a chip of each, and a per-pod query over a day of
 * ephemeral pods answered with 4,798 of them. The viewer is told what was left
 * out rather than shown a chart missing lines. Per account, not overall: one
 * loud cluster would otherwise take every slot and the quiet ones would vanish
 * with nothing saying they were asked. A chart with thresholds keeps the lines
 * that have crossed one ahead of the busiest — see breachingLinePreference.
 */
function shapeMetrics(answer: MetricsAnswer, panel: Panel): { data: PanelData; warning: string | null } {
  const { raw, failed, empty, failedKeys, step, accounts } = answer;
  const idByLabel = new Map(accounts.map((a) => [a.label, a.value]));
  const prefer = breachingLinePreference(panel, (s) =>
    s.accountLabel ? idByLabel.get(s.accountLabel) : accounts.length === 1 ? accounts[0].value : undefined
  );
  // A histogram bins every value into buckets rather than drawing one mark per
  // series, so the per-series chart cap — there because Chart.js cannot draw
  // thousands of lines — does not apply: it reads all the series it was given,
  // and capping would quietly bin a fraction of the data and warn about the rest.
  const seriesLimit = panel.type === 'table' ? MAX_TABLE_SERIES : panel.type === 'histogram' ? Infinity : MAX_CHART_SERIES;
  const { kept, perAccount } = capSeriesByAccount(raw, seriesLimit, prefer);
  const shownCount = perAccount.reduce((n, a) => n + a.kept, 0);
  const totalCount = perAccount.reduce((n, a) => n + a.total, 0);
  const notes: string[] = [];
  // "No answer", not "no data": these accounts were asked and did not reply,
  // which is a different fact from replying with nothing — and the one that
  // matters when the panel adds the replies up.
  // A stat or gauge carries this on the card — "2 of 3 accounts", with the
  // account named on hover — so the banner would say it twice.
  if (failed.length > 0 && panel.type !== 'stat' && panel.type !== 'gauge') {
    notes.push(`No answer from ${failed.join(', ')} — showing the rest.`);
  }
  // Said on every panel type: a stat would otherwise add up query A alone and show it as the whole answer.
  if (failedKeys.length > 0) {
    const keys = [...new Set(failedKeys.map((f) => f.key))];
    const where = accounts.length > 1 ? ` on ${[...new Set(failedKeys.map((f) => f.account))].join(', ')}` : '';
    notes.push(`Query ${keys.join(', ')} failed${where} — showing the rest.`);
  }
  const capped = accountCappedWarning(perAccount);
  if (capped) notes.push(capped);
  // Same rule the `prefer` function above uses: a multi-account series carries
  // its account label, a single-account panel's series carry none and all belong
  // to the one account asked. A chart data-link's path needs the id, not the
  // display label — see renderDataLinks.
  const accountIdFor = (label?: string) => (label ? idByLabel.get(label) : accounts.length === 1 ? accounts[0].value : undefined);
  const aligned = alignSeries(kept, step);
  return {
    // Aligned across ALL accounts at once, so a series that only one account
    // reports still sits at the right point on the shared axis.
    // The step the accounts were asked for is also what reconciles their
    // answers — see snapToStep, which no-ops on a single-account panel.
    data: {
      ...aligned,
      series: aligned.series.map((s) => ({ ...s, accountId: accountIdFor(s.accountLabel) })),
      failedAccounts: failed,
      emptyAccounts: empty,
      ...(totalCount > shownCount ? { capped: { shown: shownCount, total: totalCount } } : {}),
    },
    warning: notes.length > 0 ? notes.join(' ') : null,
  };
}

/** Relabels an entity result with the builder's column labels, and marks which columns are timestamps. */
export function labelEntityColumns(result: PanelQueryResult, draft: EntityQueryDraft): PanelTable {
  const table = findTable(draft.table);
  return {
    ...result,
    columns: result.columns.map((name) => table.columns.find((c) => c.name === name)?.label || name),
    column_kinds: result.columns.map((name) => {
      const column = table.columns.find((c) => c.name === name);
      // A datetime is a time whatever else it says; otherwise the registry's
      // own format decides, and a column without one is plain text.
      if (column?.type === 'datetime') return 'time';
      return column?.format || 'text';
    }),
    // Relabelling is what makes this necessary: the author configured link and
    // hidden columns against `id` and `account_id`, not "Event id".
    column_names: result.columns,
  };
}

/**
 * How many log lines one panel pulls back. A log query is unbounded by nature,
 * and a panel is a few hundred pixels tall.
 */
const LOG_LINE_LIMIT = 200;

/** Log timestamps arrive as epoch ms, epoch ns, or an ISO string. */
function formatLogTimestamp(value: unknown): string {
  if (value === null || value === undefined || value === '') return '';
  const n = Number(value);
  if (!Number.isFinite(n)) return String(value);
  // Nanoseconds (OTel) are ~19 digits; milliseconds ~13.
  const ms = n > 1e15 ? n / 1e6 : n;
  return convertNumberToTimestamp(ms);
}

/** First message out of a gateway `errors` array, if it carries one. */
function gatewayMessage(errors: unknown): string {
  const first = Array.isArray(errors) ? (errors[0] as { message?: string }) : null;
  return first?.message || '';
}

/** Stacks each account's table into one. */
function mergeQueryResults(answers: { account: string; result: PanelQueryResult }[]): PanelQueryResult {
  const first = answers[0].result;
  if (answers.length === 1) return first;

  const columns = ['Account', ...first.columns];
  const rows: string[][] = [];
  let truncated = false;
  for (const { account, result } of answers) {
    truncated = truncated || Boolean(result.truncated);
    for (const row of result.rows || []) {
      const padded = first.columns.map((_c, i) => row[i] ?? '');
      rows.push([account, ...padded]);
    }
  }
  return { columns, rows, truncated };
}
