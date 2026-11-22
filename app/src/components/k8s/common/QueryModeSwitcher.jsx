import { Box, Typography } from '@mui/material';
import { useEffect, useMemo, useRef, useState } from 'react';
import PropTypes from 'prop-types';
import LogQueryBuilderAutocomplete from './LogQueryBuilderAutocomplete';
import FilterDropdown from '@ui/FilterDropdown';
import CodeMirror, { EditorView } from '@uiw/react-codemirror';
import { placeholder as cmPlaceholder } from '@codemirror/view';
import { PromQLExtension } from '@prometheus-io/codemirror-promql';
import { linter } from '@codemirror/lint';
import { SummaryBlock } from '@components/k8s/KubernetesClusterSummary';
import { Input } from '@ui/Input';
import { Button as DsButton } from '@ui/Button';
import SafeIcon from '@shared/icons/SafeIcon';
import { normalizeLegacyOperator } from './operatorCatalog';
import { groupSameLabelChips } from './LogGenerateQuery';
import apiAskNudgebee from '@api1/ask-nudgebee';
import { toast as snackbar } from '@ui/Toast';
import { ArrowRightWhiteIcon } from '@assets';
import observability from '@api1/observability';
import { parseHttpResponseBodyMessage, safeJSONParse, snakeToTitleCase } from 'src/utils/common';
import cache from '@lib/cache';
import { Skeleton } from '@ui/Skeleton';
import { v4 as uuidv4 } from 'uuid';
import { useLlmAsyncPolling, extractQueryResultFromConversation } from '@hooks/useLlmAsyncPolling';
import { useTenantBranding } from '@hooks/useTenantBranding';
import { ds } from '@utils/colors';

// Providers whose metrics are queried with PromQL. They share the metric-name list, the
// label/value endpoints and the CodeMirror PromQL autocomplete, so a provider missing from
// this set silently renders an empty builder with no suggestions rather than erroring.
const PROMQL_METRIC_PROVIDERS = ['prometheus', 'chronosphere', 'victoria-metrics', 'openobserve', 'cubeapm'];

// SigNoz serves logs too, so it is a PromQL provider only on the metrics side.
const PROMQL_METRICS_ONLY_PROVIDERS = ['signoz'];

const isPromQLMetricProvider = (provider, providerType) =>
  PROMQL_METRIC_PROVIDERS.includes(provider) || (providerType === 'metrics' && PROMQL_METRICS_ONLY_PROVIDERS.includes(provider));

// The label matchers the Code tab asks the backend to format. Same-label chips go as one
// `_in` / `_not_in` matcher with the raw values in `values`, for every provider; the
// backend renders the list in the provider's language (#42845). Sent one per chip, they
// rendered as `{ns="a",ns="b"}`, which matches nothing.
export const chipsToBlockLabelMatchers = (block) => {
  const items = (block?.queryItems || [])
    .filter((item) => item?.label && item?.value)
    .map((item) => ({ label: item.label, operator: normalizeLegacyOperator(item.operator), value: item.value }));
  return groupSameLabelChips(items).map((m) => (Array.isArray(m.value) ? { label: m.label, operator: m.operator, values: m.value.map(String) } : m));
};

// ES Code-tab query languages. 'dsl' sends the raw editor body through as-is;
// 'kql' tags the request so the backend translates the KQL expression into DSL.
const ES_QUERY_LANGUAGES = [
  { label: 'DSL', value: 'dsl' },
  { label: 'KQL', value: 'kql' },
];

/**
 * @param {{
 *   accountId?: string,
 *   params?: object,
 *   logProvider?: any,
 *   onQueryChange?: (query: any) => void,
 *   queryItems?: any[],
 *   setQueryItems?: (items: any[]) => void,
 *   setLlmQueryResponse?: (response: any) => void,
 *   setConversationId?: (id: string) => void,
 *   qLEditor?: any,
 *   setQLEditor?: (editor: any) => void,
 *   allowMultipleQueries?: boolean,
 *   onAiLoadingChange?: (loading: boolean) => void
 *   deleteDataOnQueryBlockDeletion?: (query_key: string) => void
 *   providerType?: string,
 *   initialEsIndex?: string,
 *   limit?: number,
 * }} props
 */

const QueryModeSwitcher = ({
  accountId,
  params,
  logProvider,
  providerOverride,
  operatorDescriptors,
  onQueryChange,
  queryItems = [],
  setQueryItems,
  _queryOperations = [],
  setQueryOperations,
  setLlmQueryResponse,
  setConversationId,
  qLEditor,
  setQLEditor,
  allowMultipleQueries = true,
  onAiLoadingChange,
  deleteDataOnQueryBlockDeletion = (_query_key) => {},
  providerType = '',
  // The field line filters target, resolved from the provider's advertised vocabulary
  // and threaded from KubernetesLogs (#39573). Defaults to the legacy spelling.
  logTextField = 'content',
  initialQuery = '',
  initialEsIndex = '',
  limit,
}) => {
  const { assistantName } = useTenantBranding();
  const askInChat = assistantName ? `Ask ${assistantName} in chat instead.` : 'Ask in chat instead.';
  const [mounted, setMounted] = useState(false);
  const [internalQLEditor, setInternalQLEditor] = useState('code');
  const currentQLEditor = qLEditor !== undefined ? qLEditor : internalQLEditor;
  const setCurrentQLEditor = setQLEditor || setInternalQLEditor;
  const [query, setQuery] = useState('');
  const codeQueryRef = useRef('');
  // Provenance of the Code editor's text: the last query THIS component generated
  // (builder preview or AI tab) as { query, where, limit } — the text, the
  // canonical where-clause it was rendered from, and the Limit it was rendered
  // for. Carrying the limit here rather than in a second ref is what makes the
  // effect below answer the question that matters ("does the text on screen
  // disagree with the toolbar?") from the text's own provenance, instead of from
  // a separately-tracked previous prop the two can drift apart on.
  // Held in a ref rather than diffed against the editor alone, because a render
  // in flight blanks the editor — see the Limit effect below.
  const generatedQueryRef = useRef(null);
  // Monotonic render id: a slow response must not overwrite a newer one, which
  // would put back the very limit the newer render was issued to replace.
  const renderSeqRef = useRef(0);
  const renderInFlightRef = useRef(false);
  const [generateQuestionText, setGenerateQuestionText] = useState('');
  const [isLoadingGenerateQuestionText, setIsLoadingGenerateQuestionText] = useState(false);
  const [helperTextForLLM, setHelperTextForLLM] = useState('');
  const { startPolling } = useLlmAsyncPolling({ accountId });
  const [metricsList, setMetricsList] = useState([]);
  const [esIndexList, setEsIndexList] = useState([]);
  const [isEsIndexLoading, setIsEsIndexLoading] = useState(false);
  // ES Code tab exposes a language toggle: 'dsl' (raw Query DSL, default) or 'kql'
  // (translated to DSL server-side, works on every ES version + OpenSearch).
  const [esQueryType, setEsQueryType] = useState('dsl');

  useEffect(() => {
    setMounted(true);
  }, []);
  const [prebuildQueryBlocks, setPrebuildQueryBlocks] = useState([
    {
      id: 0,
      query_key: uuidv4(),
      selectedMetric: '',
      queryItems: [],
      operations: [],
      aggregator: 'avg',
      aggregatorBy: [],
    },
  ]);

  const getSampleQuery = (provider, type) => {
    const isMetric = type === 'metric' || type === 'metrics';
    switch (provider) {
      case 'loki':
        return 'Example: {job="api-server"} |= "error" | json | status >= 500';
      case 'otel_clickhouse':
        // LogQL, translated to SQL over the cluster's otel_logs table.
        return 'Example: {namespace="prod", app="api-server"} |= "error" | json | status >= 500';
      case 'prometheus':
      case 'chronosphere':
      case 'victoria-metrics':
        return 'Example: rate(http_requests_total{status="500", job="api-server"}[5m])';
      case 'openobserve':
        // Metrics go through the Prometheus-compatible API; logs are SQL over a stream.
        return isMetric
          ? 'Example: rate(http_requests_total{status="500", job="api-server"}[5m])'
          : "Example: SELECT * FROM \"default\" WHERE k8s_namespace_name = 'prod' AND str_match(body, 'ERROR')";
      case 'splunk_enterprise':
        // Both modes are SPL, but metrics and logs use different halves of it: metrics
        // live in a metrics index reachable only through the mstats generating command,
        // logs in an event index reached with a plain search.
        return isMetric
          ? 'Example: | mstats avg(k8s.pod.cpu.usage) WHERE index="otel_metrics" AND k8s.namespace.name="prod" span=1m BY k8s.pod.name'
          : 'Example: search index="otel_logs" k8s.namespace.name="prod" severity_text="ERROR"';
      case 'cubeapm':
        // Metrics go through the Prometheus-compatible API; logs are LogsQL.
        return isMetric
          ? 'Example: rate(http_requests_total{status="500", job="api-server"}[5m])'
          : 'Example: {env="prod"} k8s.namespace.name:="prod" AND log.level:=error | sort ("_time" desc) | limit 100';
      case 'signoz':
        return isMetric
          ? 'Example: sum(rate(signoz_calls_total{service_name="api-server",http_status_code="500"}[5m])) by (service_name)'
          : 'Example: {"where":{"service.name":{"_eq":"my-api"},"severity_text":{"_eq":"ERROR"}}}';
      case 'datadog':
        return isMetric
          ? 'Example: avg:system.cpu.user{service:web-app,env:prod} by {host}.rollup(avg, 60)'
          : 'Example: service:web-app status:error @http.status_code:5*';
      case 'newrelic':
        return isMetric
          ? "Example: SELECT average(cpuPercent), max(memoryUsedPercent) FROM SystemSample WHERE appName = 'api-server' TIMESERIES SINCE 1 hour ago"
          : "Example: SELECT count(*) FROM Log WHERE service = 'api' AND level = 'error' SINCE 1 hour ago";
      case 'dynatrace':
        return isMetric
          ? 'Example: builtin:service.response.time:avg:auto:sort(value(avg,descending)):limit(10):names'
          : 'Example: fetch logs | filter loglevel == "ERROR" AND dt.entity.service == "my-service"';
      case 'ES':
        return 'Example: {"query":{"bool":{"must":[{"match":{"level":"error"}},{"range":{"@timestamp":{"gte":"now-1h"}}}]}}}';
      case 'loggly':
        return 'Example: tag:production AND level:error AND service:"api-server"';
      case 'observe':
        return isMetric
          ? 'Example: metric cpu_usage_seconds_total | filter host = "web-01" | aggregate sum(value), group_by(job)'
          : 'Example: filter service = "api-server" | filter level = "error"';
      case 'azure_app_insights':
        return isMetric
          ? 'Example: customMetrics | where name == "RequestDuration" | summarize avg(value) by bin(timestamp, 5m), cloud_RoleName'
          : 'Example: traces | where severityLevel >= 3 | where cloud_RoleName == "my-service"';
      case 'orion':
        // SolarWinds Platform logs are SWQL over Log Analyzer's table. api-server refuses a
        // log query that does not bound its time with @start/@end (bound to the selected
        // range) and its rows with TOP, so the example shows both.
        return isMetric
          ? 'Type your query here...'
          : 'Example: SELECT TOP 100 e.DateTime, e.Level, e.Message FROM Orion.OLM.LogEntry e WHERE e.DateTime >= @start AND e.DateTime <= @end ORDER BY e.DateTime DESC';
      case 'site24x7':
        // Site24x7 AppLogs: one log type per query (one per line for several).
        // CONTAINS matches whole words in any case; = and LIKE are case-sensitive.
        return isMetric
          ? 'Example: CPUUSEDPERCENT{monitor="web-01"}'
          : 'Example: logtype="Syslogs" and message CONTAINS "error" (CONTAINS matches whole words, any case; one log type per line)';
      default:
        return 'Type your query here...';
    }
  };

  // Show the sample that matches the selected ES Code-tab language.
  const codeSample =
    logProvider === 'ES' && esQueryType === 'kql'
      ? 'Example: status:200 and service.name:"auth" and http.response.status_code >= 400'
      : getSampleQuery(logProvider, providerType);
  // Every keystroke re-renders this component (onChange -> setQuery), so building the
  // extension list inline meant a new PromQLExtension + linter per character typed,
  // and a new array identity that made CodeMirror reconfigure itself each time.
  const extensions = useMemo(() => {
    const list = [EditorView.lineWrapping, cmPlaceholder(codeSample)];
    if (!isPromQLMetricProvider(logProvider, providerType)) {
      return list;
    }
    list.push(
      new PromQLExtension()
        .setComplete({
          remote: {
            cache: {
              initialMetricList: metricsList,
            },
            fetchFn: (url) => {
              const requestUrl = typeof url === 'string' ? url : url.url;
              if (
                requestUrl.includes('api/v1/metadata') ||
                requestUrl.includes('api/v1/series') ||
                requestUrl.includes('api/v1/label/__name__/values')
              ) {
                const mockResponse = new Response(JSON.stringify({}));
                return Promise.resolve(mockResponse);
              }
              return fetch(url);
            },
          },
        })
        .activateCompletion(true)
        .asExtension()
    );
    list.push(
      linter(null, {
        tooltipFilter: (diagnostics) => {
          const uniqueMessages = new Map();
          const filtered = [];
          const addedKeys = new Set();

          for (const diagnostic of diagnostics) {
            const key = `${diagnostic.message}-${diagnostic.from}-${diagnostic.to}`;
            if (!uniqueMessages.has(diagnostic.message)) {
              uniqueMessages.set(diagnostic.message, true);
              filtered.push(diagnostic);
              addedKeys.add(key);
            } else if (!addedKeys.has(key)) {
              const existing = filtered.find((d) => d.message === diagnostic.message);
              if (!existing || existing.to < diagnostic.from || existing.from > diagnostic.to) {
                filtered.push(diagnostic);
                addedKeys.add(key);
              }
            }
          }
          return filtered;
        },
      })
    );
    return list;
  }, [codeSample, logProvider, metricsList]);

  // Forgets the Code editor's provenance and invalidates any render still in
  // flight. Bumping the seq is the half that matters on an account or provider
  // change: clearing the ref alone still lets a response issued for the account
  // the user just left land afterwards and repopulate the editor with its text.
  const forgetGeneratedQuery = () => {
    generatedQueryRef.current = null;
    renderSeqRef.current += 1;
    renderInFlightRef.current = false;
  };

  const resetStates = () => {
    setQuery('');
    setHelperTextForLLM('');
    setGenerateQuestionText('');
    setIsLoadingGenerateQuestionText(false);
    setQueryItems([]);
    forgetGeneratedQuery();
    if (onQueryChange) {
      onQueryChange({ query: '', queryKeys: [''] });
    }
  };

  useEffect(() => {
    if (initialQuery) {
      codeQueryRef.current = initialQuery;
      setQuery(initialQuery);
      // The parent echoes our own text straight back here — onQueryChange sets its
      // logQuery, which is this very prop — so arriving at a value we just produced
      // is not new input and must not drop provenance, or the Limit re-render below
      // can never fire. Anything else was seeded from outside (drilldown, restored
      // history) and is not ours to re-render.
      if (initialQuery !== generatedQueryRef.current?.query) {
        forgetGeneratedQuery();
      }
    }
  }, [initialQuery]);

  useEffect(() => {
    const whichDefaultMode = ['signoz', 'loggly', 'loki', 'otel_clickhouse'].includes(logProvider) ? 'build' : 'code';
    setCurrentQLEditor(whichDefaultMode);
    // Query text is provider-specific, so text generated for the previous
    // provider is not ours to re-render. CloudLogsViewer keeps this component
    // mounted across a provider switch, so the ref has to be cleared here.
    forgetGeneratedQuery();
  }, [logProvider]);

  useEffect(() => {
    resetStates();
  }, [accountId]);

  const handleFetchMetricsFormattedQuery = async (blocks) => {
    const blocksWithMetrics = blocks.filter((b) => b.selectedMetric);
    if (!blocksWithMetrics.length) {
      setQuery(codeQueryRef.current || '');
      return;
    }

    setQuery('');

    try {
      const queryItems = {};
      blocksWithMetrics.forEach((block) => {
        queryItems[block.query_key] = {
          metric: block.selectedMetric,
          label_matchers: chipsToBlockLabelMatchers(block),
        };
      });

      const response = await observability.getMetricsQuery({
        account_id: accountId,
        query_items: queryItems,
        start_time: params?.startDate,
        end_time: params?.endDate,
        instant: false,
        // Format the preview for the same metrics provider the fetch runs against
        // (QueryMetrics sends metric_provider on every fetch). Without this the
        // backend falls back to the account default, which diverges when the
        // provider was resolved from the agent URL rather than a default integration.
        ...(logProvider ? { metric_provider: logProvider } : {}),
      });
      if (response?.data?.errors) {
        snackbar.error(`Failed to format query - ${parseHttpResponseBodyMessage(response?.data)}`);
        return;
      }

      const resultsMap = response?.data?.data?.metrics_get_query?.results || {};
      const queryKeys = blocksWithMetrics.map((b) => b.query_key);
      const formattedQuery = queryKeys
        .map((key) => resultsMap[key])
        .filter(Boolean)
        .join(';');
      if (formattedQuery) {
        setQuery(formattedQuery);
        if (logProvider === 'ES') {
          // The backend renders the builder chips as a DSL body, so a KQL
          // selection left over from a previous Code-tab visit would send this
          // JSON to the KQL parser. Pin the language to what was just seeded.
          setEsQueryType('dsl');
        }
        if (onQueryChange) {
          onQueryChange({ query: formattedQuery, queryKeys, ...(logProvider === 'ES' ? { queryType: 'dsl' } : {}) });
        }
      }
    } catch (err) {
      snackbar.error(`Failed to format query - ${err.message}`);
    }
  };

  useEffect(() => {
    if (currentQLEditor === 'ai') {
      setQuery('');
    } else if (currentQLEditor === 'code') {
      if (providerType === 'metrics') {
        handleFetchMetricsFormattedQuery(prebuildQueryBlocks);
      } else {
        const allQueryItems = prebuildQueryBlocks.flatMap((block) => block.queryItems || []);
        const allOperations = prebuildQueryBlocks.flatMap((block) => block.operations || []);
        handleFetchFormattedQuery(allQueryItems, allOperations);
      }
    }
  }, [currentQLEditor]);

  // Re-render the Code text when the toolbar's Limit changes. The limit is baked
  // into the query text for most providers and Code-mode text is executed
  // verbatim, so text left at the old limit shows a number the run will not use.
  // Only text this component generated is replaced — anything the user typed or
  // edited is left alone, which is why provenance is tracked rather than guessed.
  useEffect(() => {
    // Not gated on the editor mode: the AI tab renders its own CodeMirror over the
    // same `query` state, so a generated query is on screen there too and goes
    // stale the same way. Provenance, not the mode, is what says the text is ours.
    if (!limit || providerType === 'metrics') {
      return;
    }
    const generated = generatedQueryRef.current;
    // Nothing of ours on screen, or its text was already rendered for this Limit.
    // This second test is what makes the effect idempotent, so it can depend on
    // everything it reads and still do work only when the text is actually stale.
    if (!generated?.where || generated.limit === limit) {
      return;
    }
    // While a render is in flight the editor is blank, so the text cannot match;
    // re-render anyway — the in-flight response is dropped by its stale seq.
    if (query !== generated.query && !renderInFlightRef.current) {
      return;
    }
    renderQueryFromWhere(generated.where, { blankEditor: false });
  }, [limit, providerType, query]);

  // Sync operations back to parent when prebuildQueryBlocks changes
  useEffect(() => {
    if (setQueryOperations && prebuildQueryBlocks.length > 0) {
      const allOperations = prebuildQueryBlocks.flatMap((block) => block.operations || []);
      setQueryOperations(allOperations);
    }
  }, [prebuildQueryBlocks, setQueryOperations]);

  const operatorMap = {
    '=': '_eq',
    '!=': '_neq',
    CONTAINS: '_contains',
    'NOT CONTAINS': '_not_contains',
    LIKE: '_like',
    'NOT LIKE': '_nlike',
    ILIKE: '_ilike',
    '>': '_gt',
    '>=': '_gte',
    '<': '_lt',
    '<=': '_lte',
    IN: '_in',
    'NOT IN': '_nin',
    EXISTS: '_exists',
    'NOT EXISTS': '_not_exists',
    REGEXP: '_regexp',
    'NOT REGEXP': '_not_regexp',
    BETWEEN: '_between',
    'NOT BETWEEN': '_not_between',
    // LogQueryBuilderAutocomplete normalizes chip.operator via operatorCatalog
    // before the chip reaches this component, so item.operator can already be a
    // backend token. Accept those identity-style to avoid collapsing to _eq.
    _eq: '_eq',
    _neq: '_neq',
    _lt: '_lt',
    _lte: '_lte',
    _gt: '_gt',
    _gte: '_gte',
    _regex: '_regex',
    _nregex: '_nregex',
    _contains: '_contains',
    _nlike: '_nlike',
    _icontains: '_icontains',
    _like: '_like',
    _ilike: '_ilike',
    _in: '_in',
    _not_in: '_not_in',
    _has_key: '_has_key',
    _is_null: '_is_null',
    _between: '_between',
  };

  const lineOperatorMap = {
    CONTAINS: '_contains',
    'NOT CONTAINS': '_nlike',
    ICONTAINS: '_icontains',
    'NOT ICONTAINS': '_nlike',
    LIKE: '_like',
    ILIKE: '_ilike',
    'NOT LIKE': '_nlike',
    REGEX: '_regex',
    'NOT REGEX': '_nregex',
    _contains: '_contains',
    _icontains: '_icontains',
    _nicontains: '_nlike',
    _like: '_like',
    _ilike: '_ilike',
    _nlike: '_nlike',
    _regex: '_regex',
    _nregex: '_nregex',
  };

  // Renders a canonical where-clause into provider-native query text via
  // logs_get_query and puts it in the Code editor. Shared by the builder preview
  // and the Limit re-render, so both produce text through one path — the limit is
  // part of the rendered text for most providers AND is sent on execution, and
  // those two must not disagree.
  const renderQueryFromWhere = async (whereClause, { blankEditor = true } = {}) => {
    const seq = ++renderSeqRef.current;
    // Read once: the request and the provenance recorded for the response must
    // name the same limit even if the prop changes while this is in flight.
    const renderLimit = limit;
    renderInFlightRef.current = true;
    if (blankEditor) {
      setQuery('');
    }

    try {
      const response = await observability.getFormattedQuery({
        account_id: accountId,
        query_request: {
          where: whereClause,
        },
        start_time: params?.startDate,
        end_time: params?.endDate,
        // Format the preview for the provider the user actually selected. Without
        // this the backend falls back to the account default (e.g. Pinot SQL) even
        // when the fetch runs against the override (e.g. Loki). Only sent when
        // overridden, mirroring the fetch path in KubernetesLogs.handleSubmit.
        ...(providerOverride ? { log_provider: providerOverride } : {}),
        // Preview the query with the same row limit the fetch will use. Without
        // it the backend falls back to the provider default (Pinot/Hive: 1000),
        // so the generated SQL contradicted the toolbar's Limit selection — and
        // in Code mode that SQL is executed verbatim, silently overriding it.
        limit: renderLimit,
      });

      // A newer render started while this one was in flight: its text is the
      // current one, so drop this response rather than overwriting it.
      if (seq !== renderSeqRef.current) {
        return;
      }

      if (response?.data?.errors) {
        snackbar.error(`Failed to format query - ${parseHttpResponseBodyMessage(response?.data)}`);
        return;
      }

      const formattedQuery = response?.data?.data?.logs_get_query?.query;

      if (formattedQuery) {
        const key = uuidv4();
        generatedQueryRef.current = { query: formattedQuery, where: whereClause, limit: renderLimit };
        setQuery(formattedQuery);
        if (onQueryChange) {
          onQueryChange({ query: formattedQuery, queryKeys: [key] });
        }
      }
    } finally {
      if (seq === renderSeqRef.current) {
        renderInFlightRef.current = false;
      }
    }
  };

  const handleFetchFormattedQuery = async (itemsToUse, operationsToUse = []) => {
    const validOperations = (operationsToUse || []).filter((op) => op?.value && op.value.trim() !== '');
    const hasItems = Array.isArray(itemsToUse) && itemsToUse.length > 0;
    const hasOperations = validOperations.length > 0;

    if (!hasItems && !hasOperations) {
      setQuery(codeQueryRef.current || '');
      return;
    }

    setQuery('');

    try {
      // Same-label chips as one _in / _not_in list, as the Builder sends them.
      const itemClauses = groupSameLabelChips(itemsToUse || []).map((item) => {
        const apiOperator = operatorMap[item.operator] || '_eq';
        return {
          _binary: {
            [item.label]: {
              [apiOperator]: item.value,
            },
          },
        };
      });

      const operationClauses = [];
      validOperations.forEach((op) => {
        const apiOperator = lineOperatorMap[op.op];
        if (apiOperator) {
          operationClauses.push({
            _binary: {
              [logTextField]: {
                [apiOperator]: op.value,
              },
            },
          });
        } else {
          console.warn('Unsupported line operation operator', { operator: op.op });
        }
      });

      const whereClause = {
        _and: [...itemClauses, ...operationClauses],
      };

      await renderQueryFromWhere(whereClause);
    } catch (err) {
      snackbar.error(`Failed to format query - ${err.message}`);
    }
  };

  useEffect(() => {
    if (isPromQLMetricProvider(logProvider, providerType)) {
      const fetchMetrics = async () => {
        try {
          // Keyed by provider: the old `${accountId}.prometheus.labels` key was shared
          // by every PromQL-family provider, so Chronosphere and Victoria Metrics read
          // each other's (and Prometheus's) metric names out of one another's cache.
          const promqlCacheKey = `${accountId}.${logProvider}.promql.labels`;
          const cachedPrometheusLabels = cache.getWithSuffix(promqlCacheKey, null, {});
          if (cachedPrometheusLabels) {
            setMetricsList(cachedPrometheusLabels);
          } else {
            setMetricsList([]);
            // Pin the provider, else the completion list comes from the account default.
            const res = await observability.metricsList(accountId, providerOverride ? { metricProvider: providerOverride } : undefined);
            if (res?.errors) {
              snackbar.error(`failed to fetch labels- ${parseHttpResponseBodyMessage(res)}`);
              return;
            }
            const metricsList = res?.data?.data?.metrics_list_names?.map((m) => m.metric) || [];
            if (metricsList.length) {
              cache.setWithSuffix(promqlCacheKey, metricsList, {}, 60 * 60 * 6);
              setMetricsList(metricsList);
            }
          }
        } catch (err) {
          snackbar.error(`Unexpected error fetching metrics: ${String(err)}`);
        }
      };
      fetchMetrics();
    } else if (logProvider == 'ES') {
      const fetchEsIndexes = async () => {
        setIsEsIndexLoading(true);
        try {
          const cachedESIndexes = cache.getWithSuffix(`${accountId}.es.indexes`, null, {});
          if (cachedESIndexes) {
            setEsIndexList(cachedESIndexes);
          } else {
            setEsIndexList([]);
            const res = await observability.logIndexList(accountId, providerOverride);
            if (res?.errors) {
              snackbar.error(`failed to fetch indexes - ${parseHttpResponseBodyMessage(res)}`);
              return;
            }
            const indexList = res?.data?.data?.logs_list_labels?.map((m) => m.label) || [];
            if (indexList.length) {
              cache.setWithSuffix(`${accountId}.es.indexes`, indexList, {}, 60 * 60 * 6);
              setEsIndexList(indexList);
            }
          }
        } catch (err) {
          snackbar.error(`Unexpected error fetching indexes: ${String(err)}`);
        } finally {
          setIsEsIndexLoading(false);
        }
      };
      fetchEsIndexes();
    }
  }, [logProvider, accountId]);

  // Derive selected ES index from the first query block (shared between Build and Code tabs)
  const selectedEsIndex = prebuildQueryBlocks[0]?.selectedMetric || '';

  // Reset selected ES index when provider changes away from ES
  useEffect(() => {
    if (logProvider !== 'ES' && prebuildQueryBlocks[0]?.selectedMetric) {
      setPrebuildQueryBlocks((prev) => prev.map((b, i) => (i === 0 ? { ...b, selectedMetric: '' } : b)));
    }
  }, [logProvider]);

  // Sync selected ES index to the externally-controlled value (integration-
  // configured default from the parent, or the user's last pick round-tripped
  // through onQueryChange). Keeps the dropdown honest on account switch.
  useEffect(() => {
    if (logProvider !== 'ES') {
      return;
    }
    if (prebuildQueryBlocks[0]?.selectedMetric === initialEsIndex) {
      return;
    }
    setPrebuildQueryBlocks((prev) => prev.map((b, i) => (i === 0 ? { ...b, selectedMetric: initialEsIndex } : b)));
  }, [logProvider, initialEsIndex]);

  // ES index picker, shared by the Code and AI tabs. Both read and write the one
  // selection (prebuildQueryBlocks[0].selectedMetric), so the index a query was
  // generated against in the AI tab is the index it then runs against when the
  // query lands in the Code tab. getQuery differs per tab — the Code tab has to
  // round-trip the live CodeMirror ref, the AI tab the generated query.
  const renderEsIndexPicker = (getQuery) => (
    <Box sx={{ width: ds.space.mul(0, 130) }}>
      <FilterDropdown
        label='Select an Index'
        value={selectedEsIndex || null}
        options={esIndexList ?? []}
        freeSolo
        // Same affordance as the Build tab's picker: freeSolo alone is
        // invisible, so the hint is what tells the user a wildcard
        // pattern outside the listed indices is accepted.
        searchPlaceholder='Search or type pattern (use * for wildcard)...'
        onSelect={(_event, value) => {
          setPrebuildQueryBlocks((prev) => prev.map((b, i) => (i === 0 ? { ...b, selectedMetric: value || '' } : b)));
          if (onQueryChange) {
            onQueryChange({ query: getQuery(), queryKeys: [''], index: value || '', queryType: esQueryType });
          }
        }}
        isOptionsLoading={isEsIndexLoading}
      />
    </Box>
  );

  const sendConversationIdAndLLMResponseToParent = (conversationId, llmResponse) => {
    if (conversationId && setConversationId) {
      setConversationId(conversationId);
    }
    if (llmResponse && setLlmQueryResponse) {
      setLlmQueryResponse(llmResponse);
    }
  };

  // Reports the index a generated query was resolved against back to the parent,
  // so Run Query executes it against that same index rather than whatever the
  // Code tab last selected. Normally the current selection; when nothing was
  // picked, the backend echoes the account default it fell back to, which then
  // fills the dropdown in. Deliberately reports only the index — the query
  // language is left exactly as the user set it, same as before.
  const esIndexEcho = (queryData) => (logProvider === 'ES' ? { index: queryData?.index || selectedEsIndex } : {});

  // Applies a generated metrics query to the editor. The backend now answers in one
  // {query, provider, index} envelope for every metrics provider, but the older
  // PromQL path answered with a map KEYED by the query itself, and conversations
  // generated before this change still carry that shape. Both are accepted so a
  // replayed or in-flight older response is not dropped.
  const applyGeneratedMetricsQuery = (queryData, conversationId) => {
    const key = uuidv4();

    if (typeof queryData?.query === 'string' && queryData.query.trim()) {
      setQuery(queryData.query);
      if (onQueryChange) {
        onQueryChange({
          query: queryData.query,
          queryKeys: [key],
          ...esIndexEcho(queryData),
          // The generator writes DSL, so a user sitting on the KQL option would
          // otherwise have the query run through the wrong parser.
          ...(logProvider === 'ES' ? { queryType: 'dsl' } : {}),
        });
      }
      sendConversationIdAndLLMResponseToParent(conversationId, queryData.query);
      return true;
    }

    // Object.keys on a string returns character indices, which would put "0" in the
    // editor as if it were a query. Only an object can carry the legacy key-map shape.
    if (typeof queryData !== 'object' || queryData === null) {
      return false;
    }

    const queries = Object.keys(queryData);
    if (queries.length > 0) {
      setQuery(queries[0]);
      if (onQueryChange) {
        onQueryChange({ query: queries[0], queryKeys: [key] });
      }
      sendConversationIdAndLLMResponseToParent(conversationId, queryData[queries[0]]);
      return true;
    }
    return false;
  };

  // Records an AI-generated query the same way a builder preview is recorded, so
  // a later Limit change re-renders it through logs_get_query instead of leaving
  // the generator's limit on screen. `where` is the canonical clause the text was
  // rendered from; without it (older llm-server) the text is simply left as is.
  // `limit` is the dropdown value the text was generated for — llm-server capped
  // the query at it — so moving the dropdown is what marks the text stale.
  const rememberGeneratedQuery = (queryData) => {
    generatedQueryRef.current = queryData?.where ? { query: queryData.query, where: queryData.where, limit } : null;
  };

  const handleGenerateQuery = () => {
    setIsLoadingGenerateQuestionText(true);
    if (onAiLoadingChange) {
      onAiLoadingChange(true);
    }
    setQuery('');
    setHelperTextForLLM('');
    // This switcher serves both the logs and the metrics tab, and the branch below
    // used to be selected on logProvider alone. Every provider outside the
    // Prometheus family therefore fell into the log-query branch even on the metrics
    // tab — an ES metrics account had its AI button generating a LOG query against
    // LOG indices, then echoing that log index into the metrics index picker.
    // providerType is what distinguishes the two tabs, so it decides the branch.
    const isMetricsTab = providerType === 'metrics';
    if (
      !isMetricsTab &&
      logProvider &&
      logProvider !== 'datadog' &&
      logProvider !== 'prometheus' &&
      logProvider !== 'chronosphere' &&
      logProvider !== 'victoria-metrics'
    ) {
      // Generic, provider-independent log query generation — covers loki, ES,
      // signoz, newrelic, loggly, azure_app_insights, observe, pinot, hive, and
      // any future log backend without a per-provider branch here. datadog and
      // the metrics providers (handled below) aren't wired to this action; an
      // unconfigured/k8s-only account is rejected server-side.
      apiAskNudgebee
        .askAiGenerateLogQuery({
          account_id: accountId,
          query: generateQuestionText,
          // Unlike the other log_provider call sites in this file, this is sent
          // unconditionally (not gated on providerOverride) — an account with no
          // single clear "default" among multiple integrations can leave
          // defaultProvider empty/stale, which would silently drop the override
          // and let the backend resolve a different provider than what the
          // dropdown shows. Always pinning to the currently-selected logProvider
          // removes that failure mode entirely.
          ...(logProvider ? { log_provider: logProvider } : {}),
          // Elasticsearch field sets are per-index, so the selection has to
          // reach generation, not just execution: it scopes the fields the
          // generator is offered and pins the index the query resolves
          // against. Omitted when blank — the backend then falls back to the
          // account's default index and reports which one it used.
          ...(logProvider === 'ES' && selectedEsIndex ? { index: selectedEsIndex } : {}),
          // The run uses the toolbar's Limit, so cap the generated query at it —
          // otherwise the bar shows the generator's default (1000/5000) instead.
          ...(limit ? { limit } : {}),
        })
        .then((res) => {
          const errors = res?.data?.errors || [];
          if (errors.length) {
            snackbar.error(`failed to get response ${parseHttpResponseBodyMessage(res?.data)}`);
            setIsLoadingGenerateQuestionText(false);
            if (onAiLoadingChange) {
              onAiLoadingChange(false);
            }
            return;
          }
          const data = res?.data?.data?.ai_generate_log_query?.data;
          const sessionId = data?.session_id;
          if (sessionId) {
            startPolling(sessionId, (conv) => {
              setIsLoadingGenerateQuestionText(false);
              if (onAiLoadingChange) {
                onAiLoadingChange(false);
              }
              if (conv.status === 'COMPLETED') {
                const result = extractQueryResultFromConversation(conv);
                if (result) {
                  const queryData = safeJSONParse(result.response);
                  if (queryData?.query) {
                    const key = uuidv4();
                    rememberGeneratedQuery(queryData);
                    setQuery(queryData.query);
                    if (onQueryChange) {
                      onQueryChange({ query: queryData.query, queryKeys: [key], ...esIndexEcho(queryData) });
                    }
                    sendConversationIdAndLLMResponseToParent(result.conversationId, queryData.query);
                  } else if (queryData?.unsupported) {
                    snackbar.warning(`${queryData.unsupported} ${askInChat}`);
                  }
                }
              } else {
                snackbar.error('Query generation failed');
              }
            });
          } else {
            const query = data?.response[0] ?? '{}';
            const queryData = safeJSONParse(query);
            if (queryData?.query) {
              const key = uuidv4();
              rememberGeneratedQuery(queryData);
              setQuery(queryData.query);
              if (onQueryChange) {
                onQueryChange({ query: queryData.query, queryKeys: [key], ...esIndexEcho(queryData) });
              }
              sendConversationIdAndLLMResponseToParent(data?.conversation_id ?? '', queryData.query);
            } else if (queryData?.unsupported) {
              snackbar.warning(`${queryData.unsupported} ${askInChat}`);
            }
            setIsLoadingGenerateQuestionText(false);
            if (onAiLoadingChange) {
              onAiLoadingChange(false);
            }
          }
        })
        .catch(() => {
          setIsLoadingGenerateQuestionText(false);
          if (onAiLoadingChange) {
            onAiLoadingChange(false);
          }
        });
    } else if (isMetricsTab || logProvider === 'prometheus' || logProvider === 'chronosphere' || logProvider === 'victoria-metrics') {
      apiAskNudgebee
        .askNudgebeeAiGenerateMetricsQuery({
          account_id: accountId,
          query: generateQuestionText,
          // Backend resolves the query language from the account's metrics provider;
          // the index only scopes it when that provider is Elasticsearch.
          ...(logProvider === 'ES' && selectedEsIndex ? { index: selectedEsIndex } : {}),
        })
        .then((res) => {
          const errors = res?.data?.errors || [];
          if (errors.length) {
            snackbar.error(`failed to get response ${parseHttpResponseBodyMessage(res?.data)}`);
            setIsLoadingGenerateQuestionText(false);
            if (onAiLoadingChange) {
              onAiLoadingChange(false);
            }
            return;
          }
          const data = res?.data?.data?.ai_generate_metrics_query?.data;
          const sessionId = data?.session_id;
          if (sessionId) {
            startPolling(sessionId, (conv) => {
              setIsLoadingGenerateQuestionText(false);
              if (onAiLoadingChange) {
                onAiLoadingChange(false);
              }
              if (conv.status === 'COMPLETED') {
                const result = extractQueryResultFromConversation(conv);
                if (result) {
                  const queryData = safeJSONParse(result.response);
                  if (queryData) {
                    // A parsed response carrying no usable query would otherwise leave
                    // the editor empty with no explanation once the spinner stops.
                    if (!applyGeneratedMetricsQuery(queryData, result.conversationId)) {
                      snackbar.error('Could not extract a query from the AI response. Try asking for a specific query.');
                    }
                  } else {
                    // Extract the first code block from the response (handles indented fences, inline code, and multi-query responses)
                    const fencedContent = result.response?.match(/```(?:[a-zA-Z0-9_-]*)\n?([\s\S]*?)```/)?.[1];
                    const inlineContent =
                      !fencedContent &&
                      [...(result.response?.matchAll(/`([^`\n]+)`/g) || [])].map((m) => m[1].trim()).find((s) => s.includes('(') || s.includes('{'));
                    const codeBlockContent = fencedContent || inlineContent || null;
                    const rawQuery = codeBlockContent
                      ?.split('\n')
                      ?.filter((line) => !line.trim().startsWith('#'))
                      ?.join('\n')
                      ?.trim();
                    if (!rawQuery) {
                      snackbar.error('Could not extract a query from the AI response. Try asking for a specific query.');
                    }
                    if (rawQuery) {
                      const key = uuidv4();
                      setQuery(rawQuery);
                      if (onQueryChange) {
                        onQueryChange({ query: rawQuery, queryKeys: [key] });
                      }
                      sendConversationIdAndLLMResponseToParent(result.conversationId, rawQuery);
                    }
                  }
                }
              } else {
                snackbar.error('Query generation failed');
              }
            });
          } else {
            const query = data?.response[0] ?? '{}';
            const queryData = safeJSONParse(query);
            if (queryData && !applyGeneratedMetricsQuery(queryData, data?.conversation_id ?? '')) {
              snackbar.error('Could not extract a query from the AI response. Try asking for a specific query.');
            }
            setIsLoadingGenerateQuestionText(false);
            if (onAiLoadingChange) {
              onAiLoadingChange(false);
            }
          }
        })
        .catch(() => {
          setIsLoadingGenerateQuestionText(false);
          if (onAiLoadingChange) {
            onAiLoadingChange(false);
          }
        });
    } else {
      snackbar.error(`${logProvider} is not supported`);
      setIsLoadingGenerateQuestionText(false);
      if (onAiLoadingChange) {
        onAiLoadingChange(false);
      }
    }
  };

  const getPlaceholder = (type) => {
    switch (type) {
      case 'ES':
        return 'Elasticsearch DSL';
      case 'loki':
        return 'Loki';
      case 'otel_clickhouse':
        return 'LogQL';
      default:
        return snakeToTitleCase(type);
    }
  };

  const renderSwitchMode = () => {
    if (currentQLEditor === 'build') {
      return (
        <LogQueryBuilderAutocomplete
          accountId={accountId}
          logProvider={logProvider}
          providerOverride={providerOverride}
          operatorDescriptors={operatorDescriptors}
          logTextField={logTextField}
          queryItems={queryItems}
          params={params}
          onQueryChange={(e) => {
            setQuery(e.query);
            if (onQueryChange) {
              onQueryChange(e);
            }
          }}
          onQueryItemsChange={setQueryItems}
          allowMultipleQueries={allowMultipleQueries}
          deleteDataOnQueryBlockDeletion={deleteDataOnQueryBlockDeletion}
          prebuildQueryBlocks={prebuildQueryBlocks}
          setPrebuildQueryBlocks={setPrebuildQueryBlocks}
          providerType={providerType}
        />
      );
    } else if (currentQLEditor == 'code') {
      if (!mounted) return null;
      return (
        <Box sx={{ width: '100%', display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)', marginTop: 'var(--ds-space-4)' }}>
          {logProvider === 'ES' && (
            <Box sx={{ display: 'flex', gap: 'var(--ds-space-3)', flexWrap: 'wrap' }}>
              <Box sx={{ width: ds.space.mul(0, 88) }}>
                <FilterDropdown
                  id='es-query-language'
                  label='Query Language'
                  value={ES_QUERY_LANGUAGES.find((o) => o.value === esQueryType) ?? ES_QUERY_LANGUAGES[0]}
                  options={ES_QUERY_LANGUAGES}
                  onSelect={(_event, item) => {
                    const next = item?.value || 'dsl';
                    setEsQueryType(next);
                    if (onQueryChange) {
                      onQueryChange({ query: codeQueryRef.current || query, queryKeys: [''], index: selectedEsIndex, queryType: next });
                    }
                  }}
                />
              </Box>
              {renderEsIndexPicker(() => codeQueryRef.current || query)}
            </Box>
          )}
          <CodeMirror
            style={{
              border: `1px solid ${ds.gray[700]}`,
              background: 'var(--ds-brand-700)',
              overflow: 'auto',
              padding: '0px',
              borderRadius: 'var(--ds-radius-md)',
              width: '100%',
              height: ds.space.mul(0, 100),
            }}
            value={query}
            width={'100%'}
            height='auto'
            theme='dark'
            editable={true}
            aria-expanded={true}
            extensions={extensions}
            onChange={(e) => {
              codeQueryRef.current = e;
              setQuery(e);
              if (onQueryChange) {
                onQueryChange({
                  query: e,
                  queryKeys: [''],
                  ...(logProvider === 'ES' ? { index: selectedEsIndex, queryType: esQueryType } : {}),
                });
              }
            }}
          />
        </Box>
      );
    } else if (currentQLEditor == 'ai') {
      if (!mounted) return null;
      return (
        <>
          {logProvider === 'ES' && (
            <Box sx={{ display: 'flex', gap: 'var(--ds-space-3)', flexWrap: 'wrap', mt: 'var(--ds-space-4)' }}>
              {renderEsIndexPicker(() => query)}
            </Box>
          )}
          <Box
            display='flex'
            sx={{
              alignItems: !helperTextForLLM ? 'center' : '',
              gap: 'var(--ds-space-3)',
              mb: 'var(--ds-space-2)',
              mt: 'var(--ds-space-4)',
              width: '96%',
            }}
          >
            <Box display='flex' flexDirection='column' gap='var(--ds-space-1)' sx={{ width: '100%' }}>
              <SummaryBlock
                hideTitle
                sx={{
                  display: 'flex',
                  alignItems: 'center',
                  backgroundColor: 'var(--ds-background-100)',
                  borderRadius: 'var(--ds-radius-lg)',
                  border: '1px solid var(--ds-blue-500) !important',
                  boxShadow:
                    '0px 2px 7px 0px color-mix(in srgb, var(--ds-blue-500) 6%, transparent), 0px 4px 6px -1px color-mix(in srgb, var(--ds-blue-500) 12%, transparent)',
                  padding: 'var(--ds-space-3) var(--ds-space-5)',
                  width: '100%',
                  justifyContent: 'space-between',
                  gap: 'var(--ds-space-3)',
                  '& textarea': {
                    width: '100%',
                    border: '0px',
                    resize: 'none',
                    boxShadow: 'none',
                    padding: '0px',
                    '&:focus': {
                      boxShadow: 'none',
                    },
                    '&::placeholder': {
                      color: 'var(--ds-gray-400)',
                      fontSize: 'var(--ds-text-body-lg)',
                      fontWeight: 'var(--ds-font-weight-regular)',
                    },
                    '&::-webkit-scrollbar': {
                      display: 'none',
                    },
                  },
                  '& .MuiOutlinedInput-notchedOutline': {
                    border: '0px !important',
                  },
                  '& button': {
                    padding: '0px var(--ds-space-2) !important',
                  },
                }}
              >
                <Box sx={{ width: '100%' }}>
                  <Input
                    type='textarea'
                    value={generateQuestionText}
                    placeholder={`Ask ${assistantName} to Generate ${getPlaceholder(logProvider)} Query`}
                    onChange={(next) => setGenerateQuestionText(next)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter' && e.shiftKey) {
                        e.preventDefault();
                        if (generateQuestionText) {
                          handleGenerateQuery();
                        }
                      }
                    }}
                    maxRows={3}
                    disabled={isLoadingGenerateQuestionText}
                  />
                  {helperTextForLLM && (
                    <Typography sx={{ color: 'var(--ds-red-600)', fontSize: 'var(--ds-text-body-lg)' }}>{helperTextForLLM}</Typography>
                  )}
                </Box>
                <Box>
                  <DsButton
                    tone='primary'
                    size='md'
                    composition='icon-only'
                    aria-label='Generate query'
                    icon={<SafeIcon src={ArrowRightWhiteIcon} alt='Generate' width={18} height={18} />}
                    onClick={() => handleGenerateQuery()}
                    disabled={!generateQuestionText || isLoadingGenerateQuestionText}
                  />
                </Box>
              </SummaryBlock>
            </Box>
          </Box>
          <Box
            sx={{
              display: 'flex',
              flexDirection: 'column',
              gap: 'var(--ds-space-3)',
              width: '100%',
            }}
          >
            {isLoadingGenerateQuestionText ? (
              <Skeleton shape='rect' height={180} width='99%' />
            ) : (
              <CodeMirror
                style={{
                  border: `1px solid ${ds.gray[700]}`,
                  overflow: 'hidden',
                  padding: '0px',
                  borderRadius: 'var(--ds-radius-md)',
                  width: '100%',
                  background: 'var(--ds-brand-700)',
                  minHeight: ds.space.mul(0, 90),
                  maxHeight: ds.space.mul(0, 130),
                }}
                value={query}
                width={'100%'}
                height='auto'
                theme='dark'
                editable={true}
                aria-expanded={true}
                extensions={extensions}
                onChange={(e) => {
                  setQuery(e);
                  if (onQueryChange) {
                    onQueryChange({ query: e, queryKeys: [''] });
                  }
                }}
                key={'code-mirror-ai'}
              />
            )}
          </Box>
        </>
      );
    }
  };

  return <>{renderSwitchMode()}</>;
};

QueryModeSwitcher.propTypes = {
  accountId: PropTypes.string,
  params: PropTypes.object,
  logProvider: PropTypes.any,
  providerOverride: PropTypes.string,
  operatorDescriptors: PropTypes.arrayOf(
    PropTypes.shape({
      token: PropTypes.string.isRequired,
      chip_label: PropTypes.string,
      line_label: PropTypes.string,
      kinds: PropTypes.arrayOf(PropTypes.string).isRequired,
    })
  ),
  onQueryChange: PropTypes.func,
  queryItems: PropTypes.array,
  setQueryItems: PropTypes.func,
  _queryOperations: PropTypes.array,
  setQueryOperations: PropTypes.func,
  setLlmQueryResponse: PropTypes.func,
  setConversationId: PropTypes.func,
  limit: PropTypes.number,
  qLEditor: PropTypes.string,
  setQLEditor: PropTypes.func,
  allowMultipleQueries: PropTypes.bool,
  onAiLoadingChange: PropTypes.func,
  deleteDataOnQueryBlockDeletion: PropTypes.func,
  providerType: PropTypes.string,
  // The field line filters target, resolved from the provider's advertised
  // vocabulary and threaded from KubernetesLogs (#39573).
  logTextField: PropTypes.string,
  initialQuery: PropTypes.string,
};

export default QueryModeSwitcher;
