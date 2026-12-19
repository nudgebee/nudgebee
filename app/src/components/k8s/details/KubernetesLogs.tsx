import React, { useEffect, useState, useCallback, useRef } from 'react';
import { useRouter } from 'next/router';
import { v4 as uuidv4 } from 'uuid';
import { md5 } from '@lib/encode';
import SafeIcon from '@shared/icons/SafeIcon';
import Loader from '@shared/Loader';
import { Box } from '@mui/material';
import { ToggleGroup } from '@ui/ToggleGroup';
import { EmptyState } from '@ui/EmptyState';
import ErrorOutlineRoundedIcon from '@mui/icons-material/ErrorOutlineRounded';
import dynamic from 'next/dynamic';
const KubernetesTable = dynamic(() => import('@components/k8s/common/KubernetesTable'));
import FilterDropdown from '@ui/FilterDropdown';
import TicketCreatePopupForm from '@components/tickets/TicketCreatePopupForm';
import Text from '@shared/format/Text';
import ThreeDotsMenu from '@ui/ThreeDotsMenu';
import { ListingLayout } from '@ui/ListingLayout';
import { Button as DsButton } from '@ui/Button';
import Tooltip from '@ui/Tooltip';
import { toast as snackbar } from '@ui/Toast';
import CustomDateTimeRangePicker from '@shared/widgets/CustomDateTimeRangePicker';
import DownloadButton from '@shared/buttons/DownloadButton';
import { RefreshSubmitButton } from '@components/k8s/common/RefreshSubmitButton';
import UserHistoryButton from '@shared/widgets/UserHistory';
import { useNubiGlobalChat } from '@context/NubiGlobalChatContext';
import QueryModeSwitcher from '@components/k8s/common/QueryModeSwitcher';
import { OperatorDescriptor, splitSetMembership } from '@components/k8s/common/operatorCatalog';
import { groupSameLabelChips } from '@components/k8s/common/LogGenerateQuery';
import { LogDate } from '@components/k8s/common/LogDate';
import { Card } from '@ui/Card';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import { isAtMost70PercentDifferent, parseHttpResponseBodyMessage, safeJSONParse, snakeToTitleCase } from 'src/utils/common';
import { useData } from '@context/DataContext';
import useTicketFliter from '@hooks/useTicketFliter';
import apiAskNudgebee from '@api1/ask-nudgebee';
import observability from '@api1/observability';
import apiAccount from '@api1/account';
import ticketsApi from '@api1/tickets';
import TicketLink from '@shared/links/TicketLink';
import cache from '@lib/cache';
import { logsProviderCacheKey } from '@utils/providerCacheKeys';
import { TicketsIcon } from '@assets';
import { getNubiIconUrl, useTenantBranding } from '@hooks/useTenantBranding';
import { Info as InfoIcon, KeyboardArrowDown as KeyboardArrowDownIcon } from '@mui/icons-material';
import { DropdownMenu } from '@ui/DropdownMenu';
import { ds } from '@utils/colors';
import KubernetesWorkloadRelayLogs from './KubernetesWorkloadRelayLogs';

interface TimeRange {
  [x: string]: number;
  startTime: number;
  endTime: number;
  shortcutClickTime: number;
}

const k8sLogs = 'k8sLogs';

// Providers whose Builder mode maps filters through the Pinot/Hive operator table rather
// than reusing the query string the builder already produced.
const STRUCTURED_BUILDER_PROVIDERS = ['pinot', 'hive'];

// Case-normalized: logProvider can arrive from the provider cache or the agent-reported
// connection string, so it is not guaranteed to match the backend's lowercase spelling.
const isStructuredBuilderProvider = (provider: string) => STRUCTURED_BUILDER_PROVIDERS.includes(provider?.toLowerCase());

// Providers that get the '+/- Logs' row tab (#43218: Loki only). The tab's surrounding-lines
// fetch (KubernetesPlusMinusLogsGradual) forwards the row's provider override, so a
// non-default Loki is still queried as Loki. Add a provider here only after its FetchLogs
// has been shown to serve that fetch's structured namespace / pod where-clause.
const PLUS_MINUS_LOG_PROVIDERS = ['loki'];

// Workload kinds `kubectl logs <kind>/<name>` can actually resolve to a pod (used by the
// relay-fallback below). CronJob has no pods of its own — only the Jobs it spawns do — and
// Rollout is an Argo CRD kubectl has no built-in selector logic for, so both are excluded
// rather than firing a relay call that's guaranteed to fail.
const KUBECTL_LOGGABLE_WORKLOAD_KINDS = ['deployment', 'statefulset', 'daemonset', 'replicaset', 'job'];

// Builder chips carry either a UI operator token ('=', 'CONTAINS', 'is_one_of') or an
// already-normalized backend token ('_eq'), depending on whether the chip came from
// LogQueryBuilderAutocomplete (which normalizes via operatorCatalog) or from a raw
// selection. Unmapped tokens fall through unchanged so normalized ones aren't collapsed.
const BUILDER_OPERATOR_MAP: Record<string, string> = {
  '=': '_eq',
  '!=': '_neq',
  '<': '_lt',
  '<=': '_lte',
  '>': '_gt',
  '>=': '_gte',
  CONTAINS: '_contains',
  'NOT CONTAINS': '_nlike',
  LIKE: '_like',
  'NOT LIKE': '_nlike',
  IN: '_in',
  'NOT IN': '_not_in',
  REGEXP: '_regex',
  'NOT REGEXP': '_nregex',
  EXISTS: '_is_null',
  is_one_of: '_in',
  is_not_one_of: '_not_in',
};

/**
 * Converts Builder-mode chips into the `query_request.where._and` clause array the
 * backend log sources expect.
 *
 * The chips in `logQueryItems` are the source of truth for Builder mode — `logQuery`
 * holds the provider-native query string (LogQL, SQL, …) and is only meaningful in Code
 * mode, so validating Builder submissions against it reports "no labels selected" for a
 * fully-populated builder.
 */
// Same-label `=` chips mean OR, and `!=` chips "none of", for every provider: they are
// grouped into one _in / _not_in filter first (groupSameLabelChips), as the Code tab
// and the query string are.
const buildStructuredQueryFromItems = (items: any[]): any[] =>
  groupSameLabelChips(items || []).map((item: any) => {
    let backendOp = BUILDER_OPERATOR_MAP[item.operator] || item.operator;
    let value: any = item.value;

    // exists/!exists carry their state in the value, not the operator.
    if (item.operator === 'exists') {
      backendOp = '_is_null';
      value = false;
    } else if (item.operator === '!exists') {
      backendOp = '_is_null';
      value = true;
    }

    // The value-less "is null" chip carries '' — _is_null means absent unless the chip says
    // "false". The backend requires a boolean here.
    if (backendOp === '_is_null' && typeof value !== 'boolean') {
      value =
        String(value ?? '')
          .trim()
          .toLowerCase() !== 'false';
    }

    // Set membership arrives as a comma-separated string from the chip input. Keyed on the
    // backend operator: catalog chips store '_in' / '_not_in' directly, and keying on the
    // legacy names sent "a,b" as one value that matched nothing.
    if (backendOp === '_in' || backendOp === '_not_in') {
      value = splitSetMembership(item.value);
    }

    return {
      _binary: {
        [item.label]: {
          [backendOp]: value,
        },
      },
    };
  });

// Builder "Operations" carry either a backend token from the provider's
// supported_operator_descriptors (_contains, _regex, …) or a legacy UI string.
// Mirrors lineOperatorMap in QueryModeSwitcher.jsx / LogGenerateQuery.js — the two
// other places the same conversion runs (Code-mode preview and query-string gen).
const LINE_OPERATOR_MAP: Record<string, string> = {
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

/** The canonical name for the log line's text — what every provider now resolves (#39573). */
export const CANONICAL_LOG_TEXT_FIELD = 'message';

/**
 * The spelling this screen sent before #39573. Kept as the fallback for exactly one
 * case: an api-server that does not yet advertise `canonical_fields`. Only Loki maps
 * it, so on every other provider it reaches the backend as a field that does not
 * exist and matches nothing — which is the bug being fixed, not a safe default.
 */
export const LEGACY_LOG_TEXT_FIELD = 'content';

/**
 * Picks the log-text field from the vocabulary the backend advertises.
 *
 * `canonical_fields` is absent when api-server predates #39573, when the GraphQL
 * response is mocked (several tests return `{data:{data:null}}`), or when the provider
 * lookup fell back to a bare default — so the absence case is normal, not an error.
 */
export const resolveLogTextField = (canonicalFields?: string[] | null): string =>
  Array.isArray(canonicalFields) && canonicalFields.includes(CANONICAL_LOG_TEXT_FIELD) ? CANONICAL_LOG_TEXT_FIELD : LEGACY_LOG_TEXT_FIELD;

/**
 * Converts Builder-mode "Operations" (line filters) into `query_request.where._and`
 * clauses. They target the log message rather than a stream label, so each becomes a
 * log-text pseudo-field clause that the provider maps to a line filter (Loki maps it to
 * LogQL `|=` / `|~`).
 *
 * `logTextField` is resolved per provider from the advertised vocabulary — see
 * resolveLogTextField. It is NOT a fixed name: the earlier comment here claimed
 * `content` was "the key every log source maps to a line filter", which was false.
 * `content` is a key on Loki and nowhere else, so these filters silently matched
 * nothing on New Relic, Dynatrace and Loggly — the other three providers whose
 * Operations panel renders.
 *
 * Empty-value and unmapped-operator rows are skipped, matching the Code-mode preview.
 */
export const buildStructuredQueryFromOperations = (operations: any[], logTextField: string = LEGACY_LOG_TEXT_FIELD): any[] =>
  (operations || [])
    .filter((op) => op.value != null && String(op.value).trim() !== '')
    .map((op) => {
      const backendOp = LINE_OPERATOR_MAP[op.op];
      if (!backendOp) {
        console.warn('Unsupported line operation operator', { operator: op.op });
        return null;
      }
      return {
        _binary: {
          [logTextField]: {
            [backendOp]: op.value,
          },
        },
      };
    })
    .filter(Boolean);

interface KubernetesLogProps {
  accountId: string;
  showTrend: boolean;
  showQueryTextBox: boolean;
  dateTime: any;
  queryFromProps: string;
  showPolling?: boolean;
  showDateFilter?: boolean;
  showPlusMinusTab?: boolean;
  nubiAboveModal?: boolean;
  // Workload identity for the relay (kubectl) fallback used when no log
  // provider is configured — see the `!logProvider` branch below. Only the
  // Applications/workload Logs tab passes these; other callers of this
  // component leave them unset and keep the plain "No Logs Available" card.
  namespaceName?: string;
  workloadName?: string;
  workloadType?: string;
}

const KubernetesLogs: React.FC<KubernetesLogProps> = ({
  accountId,
  queryFromProps = '',
  showQueryTextBox = false,
  dateTime = {},
  showPolling = true,
  showDateFilter = true,
  showPlusMinusTab = true,
  nubiAboveModal = false,
  namespaceName = '',
  workloadName = '',
  workloadType = '',
}) => {
  const router = useRouter();
  const { selectedCluster } = useData();
  const { assistantName } = useTenantBranding();

  const [data, setData] = useState<any[]>([]);
  const [logQuery, setLogQuery] = useState('');
  const [errorMsg, setErrorMsg] = useState('');
  const [loading, setLoading] = useState(false);
  const [logProvider, setLogProvider] = useState('');
  // The provider-native query the backend actually executed (e.g. LogQL),
  // returned alongside the logs so Builder mode can show what was run.
  const [executedQuery, setExecutedQuery] = useState('');
  const [operatorDescriptors, setOperatorDescriptors] = useState<OperatorDescriptor[] | undefined>(undefined);
  // The provider the backend resolved as the account default, plus every
  // provider the account has configured. Drives the provider switcher: a
  // dropdown appears only when there is more than one to choose from.
  const [defaultProvider, setDefaultProvider] = useState('');
  const [defaultIndex, setDefaultIndex] = useState('');
  // Which field name line filters target, resolved from the provider's advertised
  // vocabulary (#39573). Defaults to the legacy spelling until initProvider answers.
  const [logTextField, setLogTextField] = useState(LEGACY_LOG_TEXT_FIELD);
  const [availableProviders, setAvailableProviders] = useState<any[]>([]);
  const [runInitialQuery, setRunInitialQuery] = useState(false);
  // Distinguishes "still checking which provider is configured" (logProvider
  // is '' transiently while the getDefaultProvider call is in flight) from
  // "checked, and there truly is none" — only the latter should trigger the
  // relay (kubectl) fallback below.
  const [providerCheckDone, setProviderCheckDone] = useState(false);
  const [time, setTime] = useState<any>(
    dateTime || {
      startTime: Number(router.query.startTime) || (router.query.start ? Number(router.query.start) / 1000000 : 0),
      endTime: Number(router.query.endTime) || (router.query.end ? Number(router.query.end) / 1000000 : 0),
      shortcutClickTime: 0,
    }
  );
  const [interval, setInterval] = useState(0);
  const [pollLogs, setPollLogs] = useState(false);
  const [llmQueryResponse, setLlmQueryResponse] = useState('');
  const [generateQuestionText, setGenerateQuestionText] = useState('');
  const [conversationId, setConversationId] = useState('');
  const { openWithContext: openNubiChat } = useNubiGlobalChat();
  const [isAiLoading, setIsAiLoading] = useState(false);
  const [logQueryItems, setLogQueryItems] = useState<any[]>([]);
  const [logOperations, setLogOperations] = useState<any[]>([]);
  const [qLEditor, setQLEditor] = useState('code');
  const [esIndex, setEsIndex] = useState('');
  // ES Code-tab query language ('dsl' | 'kql'), driven by QueryModeSwitcher.
  const [esQueryType, setEsQueryType] = useState('dsl');
  // Tracks the currently-selected provider so an async index resolve (on ES
  // override) can bail if the user has switched away before it returns.
  const selectedLogProviderRef = useRef('');
  const [logLimit, setLogLimit] = useState(Number(router.query.limit) || 100);
  const [queryRequestFromProps, setQueryRequestFromProps] = useState<any[] | null>(null);
  const [checkMapper, setCheckMapper] = useState(false);
  const [tabs, setTabs] = useState([{ text: 'Log Details', value: 0, key: 'log-details' }]);

  // Ticket Hook
  const {
    ticketData,
    isTicketCreateFormOpen,
    onMenuClick,
    closeTicketCreateForm,
    getTicketDescription,
    getTicketReferenceId,
    handleTicketSuccess,
    handleTicketFailure,
  } = useTicketFliter();

  const [rawLogs, setRawLogs] = useState<any[]>([]);
  const [ticketReferenceMap, setTicketReferenceMap] = useState<Map<string, any>>(new Map());

  const fetchTicketsForLogs = useCallback(
    async (results: any[]) => {
      if (!results?.length) {
        setTicketReferenceMap(new Map());
        return;
      }
      const referenceIds = Array.from(new Set(results.map((res) => getTicketReferenceId({ stream: res, data: res.message })).filter(Boolean)));
      if (!referenceIds.length) {
        setTicketReferenceMap(new Map());
        return;
      }
      try {
        const res: any = await ticketsApi.listTicketsSummary({ reference_id: referenceIds });
        const map = new Map<string, any>();
        res?.data?.tickets?.forEach((t: any) => map.set(t.reference_id, t));
        setTicketReferenceMap(map);
      } catch {
        setTicketReferenceMap(new Map());
      }
    },
    [getTicketReferenceId]
  );

  const getDefaultLogQuery = (provider: string) => {
    switch (provider) {
      case 'loki':
        return '{stream="stdout"}';
      case 'loggly':
        return '*';
      case 'observe':
        return ' ';
      default:
        return '';
    }
  };

  const resetStates = () => {
    setData([]);
    setExecutedQuery('');
    setErrorMsg('');
    setLlmQueryResponse('');
    setGenerateQuestionText('');
    setConversationId('');
    setLogQuery('');
    setLogQueryItems([]);
    setInterval(0);
    setPollLogs(false);
    setRunInitialQuery(false);
    setQueryRequestFromProps(null);
    setCheckMapper(false);
  };

  // Operator catalog for a given provider. Each available_providers entry
  // carries its own supported_operator_descriptors; fall back to the default
  // provider's entry, then to whatever catalog is currently loaded.
  const getDescriptorsForProvider = (providerName: string): OperatorDescriptor[] | undefined => {
    const entry = availableProviders?.find((p) => p?.provider === providerName);
    if (entry?.supported_operator_descriptors) {
      return entry.supported_operator_descriptors;
    }
    const defaultEntry = availableProviders?.find((p) => p?.provider === defaultProvider);
    return defaultEntry?.supported_operator_descriptors ?? operatorDescriptors;
  };

  // Switch the active log provider. Treated like a fresh provider: clears the
  // current query/results, swaps in the new provider's operator catalog, and
  // resets the ES index (restoring the configured default only when switching
  // back to the account default). Flipping logProvider re-runs the query-init
  // effect, which seeds the new provider's default query and editor mode.
  const handleProviderChange = (newProvider: string) => {
    if (!newProvider || newProvider === logProvider) {
      return;
    }
    const descriptors = getDescriptorsForProvider(newProvider);
    resetStates();
    setOperatorDescriptors(descriptors);
    selectedLogProviderRef.current = newProvider;
    setLogProvider(newProvider);

    if (newProvider === defaultProvider) {
      // Switching back to the account default — its per-account/top-level index
      // was already resolved on load.
      setEsIndex(defaultIndex);
      return;
    }

    // Overriding to a non-default provider. The index picker only renders for ES,
    // so only ES needs a resolved default; ask the backend for ES's per-account
    // (Advanced Settings mapping) / top-level index instead of leaving it blank.
    setEsIndex('');
    if (newProvider === 'ES' && accountId && accountId !== 'demo') {
      apiAccount
        .getDefaultProvider({ account_id: accountId, provider_type: 'logs', provider: 'ES' })
        .then((res: any) => {
          const resolved = res?.data?.data?.observability_get_default_provider?.default_index || '';
          // Ignore a stale response if the user has since switched providers.
          if (resolved && selectedLogProviderRef.current === 'ES') {
            setEsIndex(resolved);
          }
        })
        .catch(() => {
          // Non-fatal: the picker is free-solo, so the user can still type an index/pattern.
        });
    }
  };

  const handleLogQueryFromDrilldown = useCallback(
    (item: any) => {
      // Datadog has no Builder mode, so chip-state isn't rendered into the
      // query string. Inline the filter directly into logQuery using the
      // Datadog tag syntax (`key:"value"` / `-key:"value"`). K8s log labels
      // surface as Datadog tags, not log attributes (`@`-prefix is reserved
      // for JSON-parsed log attributes, which 404 against tag facets).
      if (logProvider === 'datadog') {
        const key = String(item.label).trim();
        const value = String(item.value ?? '')
          .replace(/\\/g, '\\\\')
          .replace(/"/g, '\\"');
        const include = item.operator !== '!=';
        const positive = `${key}:"${value}"`;
        const negative = `-${key}:"${value}"`;
        const toAdd = include ? positive : negative;
        const toRemove = include ? negative : positive;
        setLogQuery((prev) => {
          const tokens = prev.trim() ? prev.trim().split(/\s+/) : [];
          const filtered = tokens.filter((tok) => tok !== toAdd && tok !== toRemove);
          filtered.push(toAdd);
          return filtered.join(' ');
        });
        return;
      }
      setLogQueryItems((prev) => {
        const existingIndex = prev.findIndex((chip) => chip.id === item.id);
        if (existingIndex !== -1) {
          const updated = [...prev];
          updated[existingIndex] = { ...updated[existingIndex], operator: item.operator };
          return updated;
        }
        return [...prev, item];
      });
    },
    [logProvider]
  );

  const handleGenerateLogAnalysis = useCallback(
    (stream: any, message: string) => {
      const analysisPrompt = `@loganalysis analyse the following log and provide the root cause and possible actions to resolve the issue \n\n ${JSON.stringify(
        stream
      )} message:${message}`;
      openNubiChat({
        accountId,
        sessionId: md5([JSON.stringify(stream)]),
        query: analysisPrompt,
        source: 'log_analysis',
        aboveModal: nubiAboveModal,
      });
    },
    [accountId, nubiAboveModal, openNubiChat]
  );

  const formatLogResults = useCallback(
    (allResults: any[]) => {
      const result: any[] = allResults.map((res: any) => {
        let drilldownQuery = '';
        if (res?.labels?.namespace && res?.labels?.pod) {
          drilldownQuery = `{"namespaceName": "${res.labels.namespace}", "podName": "${res.labels.pod}"}`;
        }
        const refId = getTicketReferenceId({ stream: res, data: res.message });
        const existingTicket = refId ? ticketReferenceMap.get(refId) : undefined;
        const menuItems = [
          {
            icon: TicketsIcon,
            label: existingTicket ? `Ticket created: ${existingTicket.ticket_id}` : 'Create Ticket',
            id: 'create-ticket',
            disabled: !!existingTicket,
          },
        ];

        return [
          {
            component: <LogDate timestamp={res.timestamp} log={res.severity} />,
            drilldownQuery: {
              data: res,
              callback:
                showQueryTextBox && !['azure_app_insights', 'loggly', 'observe', 'ES', 'newrelic'].includes(logProvider)
                  ? handleLogQueryFromDrilldown
                  : undefined,
              logQuery: drilldownQuery,
              // '+/- Logs' fetches the surrounding lines on its own, so it must name the
              // provider these rows came from. Same rule as handleSubmit: only when the
              // user has switched away from the account default.
              providerOverride: logProvider && defaultProvider && logProvider !== defaultProvider ? logProvider : undefined,
            },
          },
          {
            component: (
              <Box>
                <Text
                  value={res.message}
                  sx={{
                    fontSize: 'var(--ds-text-body)',
                    lineHeight: '1.6',
                    overflowWrap: 'anywhere',
                    wordBreak: 'break-all',
                    fontFamily: ds.font.mono,
                  }}
                />
                {existingTicket && (
                  <Box sx={{ mt: 'var(--ds-space-1)' }}>
                    <TicketLink ticketURL={existingTicket.url} ticketID={existingTicket.ticket_id} />
                  </Box>
                )}
              </Box>
            ),
          },
          {
            component: (
              <Box display={'flex'} justifyContent={'flex-end'} gap='var(--ds-space-1)'>
                <DsButton
                  tone='secondary'
                  size='xs'
                  composition='icon-only'
                  aria-label={`Ask ${assistantName}`}
                  icon={<SafeIcon alt={`Ask ${assistantName}`} src={getNubiIconUrl()} width={20} height={20} />}
                  onClick={(event) => {
                    event.stopPropagation();
                    handleGenerateLogAnalysis(res, res.message);
                  }}
                />
                <ThreeDotsMenu menuItems={menuItems} data={{ stream: res, data: res.message }} onMenuClick={onMenuClick} />
              </Box>
            ),
          },
        ];
      });

      setData(result);
    },
    [
      logProvider,
      defaultProvider,
      showQueryTextBox,
      onMenuClick,
      handleLogQueryFromDrilldown,
      handleGenerateLogAnalysis,
      getTicketReferenceId,
      ticketReferenceMap,
      assistantName,
    ]
  );

  const aiCreateFeedback = async (executedQuery: string) => {
    if (llmQueryResponse && llmQueryResponse !== executedQuery && isAtMost70PercentDifferent(llmQueryResponse, executedQuery)) {
      await apiAskNudgebee.createAiFeedback({
        session_id: uuidv4(),
        module: logProvider,
        question: generateQuestionText,
        llm_response: llmQueryResponse,
        user_corrected_response: executedQuery,
        additional_notes: 'User did correction to the response',
        conversation_id: conversationId,
        cloud_account_id: accountId,
        useful: true,
      });
    }
  };

  // -- Main Query Handler --

  // FIX: Removed the query argument. Always uses logQuery state.
  const handleSubmit = useCallback(
    async (fromOnSubmit = false) => {
      // Builder mode never runs an unfiltered query: every builder branch below
      // returns with this warning. On a Run Query click, check it before the table
      // is cleared, so the rows on screen stay instead of turning into "No Data".
      const noFilterChips = !logQueryItems || logQueryItems.length === 0;
      if (fromOnSubmit && qLEditor === 'build' && noFilterChips && !(queryRequestFromProps && queryRequestFromProps.length > 0)) {
        snackbar.warning('Please select at least one label filter');
        return;
      }
      setErrorMsg('');
      if (!pollLogs) {
        setData([]);
        setLoading(true);
      }

      const effectiveQuery = logQuery;

      // Only send log_provider when the user has switched away from the account
      // default. Omitting it for the default keeps the request byte-identical to
      // the single-provider behavior (backend resolves the default itself). The
      // backend resolves the integration source from the provider type, so we
      // intentionally do not send log_provider_source (it isn't exposed per
      // available provider and a wrong source would 400).
      const providerOverride = logProvider && defaultProvider && logProvider !== defaultProvider ? logProvider : undefined;

      try {
        if (accountId === 'demo') {
          setLoading(false);
          return;
        }

        // Structured query from props (traces drilldown) — unified path
        if (queryRequestFromProps && queryRequestFromProps.length > 0) {
          const requestBody: any = {
            account_id: accountId,
            end_time: time.endTime,
            start_time: time.startTime,
            query: '',
            limit: logLimit,
            offset: 0,
            ...(providerOverride ? { log_provider: providerOverride } : {}),
            query_request: {
              where: { _and: queryRequestFromProps },
            },
            request: {
              query_type: 'dsl',
              checkMapper,
            },
            // The backend records query history; this flag is how it tells a real
            // submit apart from polling, initial load and dashboard panels, which
            // all reach the same action. See FetchLogRequest.RecordHistory.
            record_history: fromOnSubmit,
          };
          const response = await observability.fetchLogs(requestBody);
          const error = response?.error || response?.data?.errors || '';
          if (error) {
            throw new Error(parseHttpResponseBodyMessage(response.data));
          }
          const allResults = response?.data?.data?.logs_list?.logs || [];
          setRawLogs(allResults);
          setExecutedQuery(response?.data?.data?.logs_list?.query || '');
          fetchTicketsForLogs(allResults);
          formatLogResults(allResults);
          setLoading(false);
          return;
        }

        let payloadQuery = effectiveQuery;
        if (logProvider === 'signoz') {
          payloadQuery = effectiveQuery ? JSON.stringify(effectiveQuery) : JSON.stringify([]);
        } else if (logProvider === 'observe') {
          payloadQuery = effectiveQuery;
        }

        // Construct Request Body
        const requestBody: any = {
          account_id: accountId,
          end_time: time.endTime,
          start_time: time.startTime,
          query: payloadQuery,
          limit: logLimit,
          offset: 0,
          ...(providerOverride ? { log_provider: providerOverride } : {}),
          // See the drilldown branch above: opts this call into a user_history row.
          record_history: fromOnSubmit,
        };

        if (isStructuredBuilderProvider(logProvider) && qLEditor === 'build') {
          if (!logQueryItems || logQueryItems.length === 0) {
            setLoading(false);
            if (fromOnSubmit) {
              snackbar.warning('Please select at least one label filter');
            }
            return;
          }

          // Hive partition hint: if the table is partitioned and the user's
          // filter touches no partition column, the query will scan every
          // partition. Surface a non-blocking warning naming the partition
          // columns so the user can re-add a filter and re-run.
          if (logProvider === 'hive' && fromOnSubmit) {
            try {
              const labelsRes = await observability.fetchLogLabels({ account_id: accountId });
              const allLabels = labelsRes?.data?.data?.logs_list_labels || [];
              const partitionCols: string[] = allLabels.filter((l: any) => l?.attributes?.isPartition).map((l: any) => l.label);
              if (partitionCols.length > 0) {
                const filteredColumns = new Set(logQueryItems.map((it: any) => it.label));
                const hasPartitionFilter = partitionCols.some((c) => filteredColumns.has(c));
                if (!hasPartitionFilter) {
                  snackbar.warning(
                    `Heads up: this Hive table is partitioned by ${partitionCols.join(
                      ', '
                    )}. Without a filter on one of these columns the query may scan every partition.`
                  );
                }
              }
            } catch {
              // Partition hint is best-effort; never block submission.
            }
          }

          delete requestBody.query;
          requestBody.query_request = {
            where: {
              _and: [...buildStructuredQueryFromItems(logQueryItems), ...buildStructuredQueryFromOperations(logOperations, logTextField)],
            },
          };
          requestBody.query = '';
        } else if (logProvider !== 'ES' && qLEditor === 'build') {
          // Builder mode for every remaining provider (loki, signoz, openobserve, …).
          // The selected chips live in logQueryItems and the line filters in logOperations —
          // logQuery holds the provider-native query string and is only meaningful in Code mode.
          if (!logQueryItems || logQueryItems.length === 0) {
            setLoading(false);
            if (fromOnSubmit) {
              snackbar.warning('Please select at least one label filter');
            }
            return;
          }

          delete requestBody.query;
          requestBody.query_request = {
            where: {
              _and: [...buildStructuredQueryFromItems(logQueryItems), ...buildStructuredQueryFromOperations(logOperations, logTextField)],
            },
          };
          requestBody.query = '';
        } else if (logProvider == 'ES' && qLEditor == 'code') {
          requestBody['request'] = { query_type: esQueryType || 'dsl', ...(esIndex ? { index: esIndex } : {}) };
        } else if (logProvider == 'ES' && qLEditor == 'build') {
          if (logQueryItems && logQueryItems.length > 0) {
            const mapESOperatorToBackend = (uiOperator: string): string => {
              const operatorMap: Record<string, string> = {
                '=': '_eq',
                '!=': '_neq',
                is_one_of: '_in',
                is_not_one_of: '_not_in',
              };
              return operatorMap[uiOperator] || uiOperator;
            };

            const structuredQuery: any[] = [];
            groupSameLabelChips(logQueryItems).forEach((item: any) => {
              let backendOp = mapESOperatorToBackend(item.operator);
              let value: any = item.value;

              // exists/!exists → _is_null with boolean value
              if (item.operator === 'exists') {
                backendOp = '_is_null';
                value = false;
              } else if (item.operator === '!exists') {
                backendOp = '_is_null';
                value = true;
              }

              // The IS NULL chip is value-less, so the builder gives it value ''.
              // _is_null carries its meaning in the value and the backend requires a
              // boolean there, so '' was rejected and the whole filter was dropped.
              if (backendOp === '_is_null' && typeof value !== 'boolean') {
                value = true;
              }

              // in / not in → split comma-separated string into array (legacy names map here)
              if (backendOp === '_in' || backendOp === '_not_in') {
                value = splitSetMembership(item.value);
              }

              structuredQuery.push({
                _binary: {
                  [item.label]: {
                    [backendOp]: value,
                  },
                },
              });
            });

            requestBody.query_request = {
              where: { _and: structuredQuery },
            };
            requestBody.query = '';
          } else {
            setLoading(false);
            if (fromOnSubmit) {
              snackbar.warning('Please select at least one label filter');
            }
            return;
          }
          requestBody['request'] = { query_type: 'dsl', ...(esIndex ? { index: esIndex } : {}) };
        }

        // Execute Request
        const response = await observability.fetchLogs(requestBody);

        const error = response?.error || response?.data?.errors || '';
        if (error) {
          throw new Error(parseHttpResponseBodyMessage(response.data));
        }

        const allResults = response?.data?.data?.logs_list?.logs || [];
        const resolvedQuery = response?.data?.data?.logs_list?.query || '';
        setRawLogs(allResults);
        setExecutedQuery(resolvedQuery);
        fetchTicketsForLogs(allResults);
        formatLogResults(allResults);
        setLoading(false);

        llmQueryResponse && aiCreateFeedback(effectiveQuery);
      } catch (err: any) {
        const errMsg = err.message || 'Error fetching logs';
        snackbar.error(`Error: ${errMsg}`);
        setErrorMsg(errMsg);
        setLoading(false);
      }
    },
    [
      logQuery,
      logProvider,
      defaultProvider,
      accountId,
      time,
      logLimit,
      pollLogs,
      llmQueryResponse,
      qLEditor,
      logQueryItems,
      logOperations,
      esIndex,
      esQueryType,
      formatLogResults,
      generateQuestionText,
      conversationId,
      queryRequestFromProps,
    ]
  );

  useEffect(() => {
    const initProvider = async () => {
      setLogProvider('');
      setOperatorDescriptors(undefined);
      setDefaultProvider('');
      setDefaultIndex('');
      setAvailableProviders([]);
      setProviderCheckDone(false);
      resetStates();
      if (accountId === 'demo') {
        setLogProvider('loki');
        setDefaultProvider('loki');
        setProviderCheckDone(true);
        return;
      }

      // v4: cache payload widened to carry available_providers + default_index
      // so the switcher can render from cache without a refetch.
      // v5: + log_text_field (#39573). The bump matters — a v4 entry predates the
      // field, and silently reading it as undefined would pin this account to the
      // legacy spelling for the rest of the hour.
      const cacheKey = logsProviderCacheKey(accountId);
      const cached = cache.get(cacheKey);

      if (cached && typeof cached === 'object' && cached.provider) {
        setLogProvider(cached.provider);
        setDefaultProvider(cached.provider);
        setOperatorDescriptors(cached.operator_descriptors);
        setAvailableProviders(cached.available_providers || []);
        setDefaultIndex(cached.default_index || '');
        setEsIndex(cached.default_index || '');
        setLogTextField(cached.log_text_field || LEGACY_LOG_TEXT_FIELD);
        setProviderCheckDone(true);
        return;
      }

      try {
        const res = await apiAccount.getDefaultProvider({
          account_id: accountId,
          provider_type: 'logs',
        });

        if (res?.data?.errors) {
          snackbar.error(parseHttpResponseBodyMessage(res?.data));
          return;
        }

        const obs = res?.data?.data?.observability_get_default_provider;
        const provider = obs?.provider || '';
        const resolvedDefaultIndex = obs?.default_index || '';
        const descriptors = obs?.capabilities?.supported_operator_descriptors;
        // Drop any malformed entry without a provider name so the dropdown map
        // never hits snakeToTitleCase(undefined) or builds an invalid option id.
        const providers = Array.isArray(obs?.available_providers) ? obs.available_providers.filter((p: any) => p?.provider) : [];
        // Guarantee the active default is always one of the selectable options
        // (it can be missing when `provider` came from the cluster fallback),
        // so it shows a check-mark and the user can switch back to it.
        if (provider && !providers.some((p: any) => p?.provider === provider)) {
          providers.unshift({ provider, supported_operator_descriptors: descriptors });
        }
        setLogProvider(provider);
        setDefaultProvider(provider);
        setOperatorDescriptors(descriptors);
        setAvailableProviders(providers);
        setDefaultIndex(resolvedDefaultIndex);
        setEsIndex(resolvedDefaultIndex);
        const resolvedLogTextField = resolveLogTextField(obs?.capabilities?.canonical_fields);
        setLogTextField(resolvedLogTextField);
        cache.set(
          cacheKey,
          {
            provider,
            operator_descriptors: descriptors,
            available_providers: providers,
            default_index: resolvedDefaultIndex,
            log_text_field: resolvedLogTextField,
          },
          60 * 60
        );
      } catch (error: any) {
        snackbar.error(error.message || 'Failed to fetch default provider');
      } finally {
        setProviderCheckDone(true);
      }
    };

    if (accountId) {
      initProvider();
    }
    // Re-init only on a real account change or when the cluster's fallback log
    // provider changes — NOT on every selectedCluster identity churn, which
    // would silently revert a user's provider selection back to the default.
  }, [accountId, selectedCluster?.agent?.connection_status?.logsConnectionProvider]);

  // Keep the ref aligned with the active provider (incl. resets from initProvider)
  // so a pending ES index resolve can detect a switch-away and skip a stale apply.
  useEffect(() => {
    selectedLogProviderRef.current = logProvider;
  }, [logProvider]);

  // 2. Parse URL Params & Initialize Query
  useEffect(() => {
    if (!router.isReady || !logProvider) {
      return;
    }

    const initializeQuery = () => {
      let queryFilter: any = router.query?.filter || queryFromProps;

      let calculatedQuery = getDefaultLogQuery(logProvider);
      let hasStructuredQuery = false;

      if (queryFilter) {
        try {
          if (typeof queryFilter === 'string') {
            queryFilter = JSON.parse(queryFilter);
          }

          if (Object.keys(queryFilter).length > 0) {
            // A backend source link (logs_execute "#monitoring/logs") passes
            // the structured where-clause directly — same shape as
            // query_request.where: {_and:[...]} | {_binary:{...}} | {_or:[...]}.
            // Route it straight into the existing query_request pipeline so the
            // tab opens with the agent's exact query, no provider-DSL parsing.
            let whereItems: any[] = [];
            let structured = false;
            if (Array.isArray(queryFilter._and)) {
              whereItems = queryFilter._and;
              structured = true;
            } else if (queryFilter._binary) {
              whereItems = [{ _binary: queryFilter._binary }];
              structured = true;
            } else if (Array.isArray(queryFilter._or)) {
              whereItems = [{ _or: queryFilter._or }];
              structured = true;
            }

            if (!structured) {
              // Legacy flat shape: { namespaceName, workloadName, podName, traceId }
              // (traces drilldown, older links).
              const namespaceLabel = 'namespace';
              const appLabel = 'app';
              const podLabel = 'pod';
              const traceIdLabelName = 'trace_id';

              if (queryFilter.namespaceName) {
                whereItems.push({ _binary: { [namespaceLabel]: { _eq: queryFilter.namespaceName } } });
              }
              if (queryFilter.workloadName) {
                whereItems.push({ _binary: { [appLabel]: { _eq: queryFilter.workloadName } } });
              }
              if (queryFilter.podName) {
                whereItems.push({ _binary: { [podLabel]: { _eq: queryFilter.podName } } });
              }
              if (queryFilter.traceId) {
                whereItems.push({ _binary: { [traceIdLabelName]: { _eq: queryFilter.traceId } } });
              }
            }

            if (whereItems.length > 0) {
              setQueryRequestFromProps(whereItems);
              calculatedQuery = '';
              hasStructuredQuery = true;
              setCheckMapper(true);
            }
            setPollLogs(false);
          }
        } catch (e) {
          console.error('Error parsing query filter', e);
        }
      }
      setLogQuery(calculatedQuery);

      if (calculatedQuery || hasStructuredQuery) {
        setRunInitialQuery(true);
      }
    };

    initializeQuery();
  }, [router.isReady, router.query, queryFromProps, logProvider, selectedCluster]);

  // FIX: New Effect to handle the initial run when state is fresh
  useEffect(() => {
    if (runInitialQuery && (logQuery || queryRequestFromProps)) {
      handleSubmit();
      setRunInitialQuery(false);
    }
  }, [runInitialQuery, logQuery, queryRequestFromProps, handleSubmit]);

  // 3. Polling Effect
  useEffect(() => {
    let intervalId: number;
    if (interval > 0) {
      intervalId = window.setInterval(() => {
        setPollLogs(true);
        setTime((prevTime: TimeRange) => ({
          ...prevTime,
          startTime:
            prevTime.shortcutClickTime > 0
              ? new Date().getTime() - prevTime.shortcutClickTime - interval * 1000
              : new Date().getTime() - interval * 1000,
          endTime: new Date().getTime(),
        }));
      }, interval * 1000);
    } else {
      setPollLogs(false);
    }
    return () => clearInterval(intervalId);
  }, [interval]);

  // 4. Trigger Fetch when Time Changes (if polling or manual date change)
  // NOTE: do not add `logQuery` to the deps. On a provider switch this effect
  // re-runs (logProvider changed) while resetStates() has already cleared
  // logQuery in the same batch, so it no-ops; the default query is seeded by
  // the URL-init effect on a later render where these deps are unchanged.
  // Adding logQuery here would double-fetch on every switch.
  useEffect(() => {
    if (logProvider && (pollLogs || time.startTime !== dateTime.startTime)) {
      if (logQuery || queryRequestFromProps) {
        handleSubmit();
      }
    }
  }, [time, pollLogs, logProvider]);

  const onDateTimeRangeChange = (selectedDateTime: any) => {
    if (selectedDateTime?.shortcutClickTime > 0) {
      setTime({
        ...selectedDateTime,
        startTime: new Date().getTime() - selectedDateTime.shortcutClickTime,
        endTime: new Date().getTime(),
      });
    } else {
      setTime(selectedDateTime);
    }
    setPollLogs(false);
  };

  useEffect(() => {
    if (llmQueryResponse) {
      const logData = safeJSONParse(llmQueryResponse);
      if (logData && logData.logs) {
        setRawLogs(logData.logs);
        fetchTicketsForLogs(logData.logs);
        formatLogResults(logData.logs);
      }
    }
  }, [llmQueryResponse, formatLogResults, fetchTicketsForLogs]);

  useEffect(() => {
    if (rawLogs.length > 0) {
      formatLogResults(rawLogs);
    }
  }, [ticketReferenceMap]);

  // Two-way: switching to a provider outside PLUS_MINUS_LOG_PROVIDERS must remove the tab,
  // not just stop adding it. Returns prevTabs untouched when nothing changes.
  useEffect(() => {
    const wantPlusMinus = PLUS_MINUS_LOG_PROVIDERS.includes(logProvider);
    setTabs((prevTabs) => {
      const hasPlusMinus = prevTabs.some((tab) => tab.key === 'log-plus-minus');
      if (wantPlusMinus === hasPlusMinus) return prevTabs;
      if (wantPlusMinus) return [...prevTabs, { text: '+/- Logs', value: 1, key: 'log-plus-minus' }];
      return prevTabs.filter((tab) => tab.key !== 'log-plus-minus');
    });
  }, [logProvider]);

  if (!providerCheckDone) {
    return <Loader style={{ paddingTop: 'var(--ds-space-6)', width: '100%' }} />;
  }

  if (!logProvider) {
    const hasConnectedAgent = selectedCluster?.agent?.status === 'CONNECTED';
    const isKubectlLoggableKind = workloadType ? KUBECTL_LOGGABLE_WORKLOAD_KINDS.includes(workloadType.toLowerCase()) : false;
    if (hasConnectedAgent && isKubectlLoggableKind && workloadName && namespaceName && workloadType) {
      return <KubernetesWorkloadRelayLogs accountId={accountId} namespace={namespaceName} workloadName={workloadName} workloadType={workloadType} />;
    }
    return (
      <Card
        sx={{
          mt: 'var(--ds-space-5)',
          padding: 'var(--ds-space-4) var(--ds-space-5)',
          maxWidth: ds.space.mul(0, 250),
          mx: 'auto',
          textAlign: 'center',
        }}
      >
        <Text
          value='No Logs Available'
          sx={{
            color: 'var(--ds-red-600)',
            fontSize: 'var(--ds-text-title)',
            fontWeight: 'var(--ds-font-weight-semibold)',
            mb: 'var(--ds-space-1)',
          }}
        />
        <Text
          value={
            hasConnectedAgent
              ? 'A log provider has not been configured for this namespace or pod. Please check your settings or try again later.'
              : 'No agent is connected for this cluster. Connect an agent or configure a log provider to view logs.'
          }
          sx={{ color: 'var(--ds-gray-600)' }}
        />
      </Card>
    );
  }

  return (
    <div>
      <TicketCreatePopupForm
        open={isTicketCreateFormOpen}
        handleClose={closeTicketCreateForm}
        onClose={closeTicketCreateForm}
        onSuccess={(msg: any) => {
          handleTicketSuccess();
          fetchTicketsForLogs(rawLogs);
          return msg;
        }}
        onFailure={handleTicketFailure}
        ticketData={{
          subject: 'Investigate Log',
          description: getTicketDescription(ticketData),
          accountId: accountId,
        }}
        reference={{
          id: getTicketReferenceId(ticketData),
          type: 'kubernetes',
        }}
      />

      <ListingLayout id='query-logs'>
        <ListingLayout.Toolbar
          actions={
            <>
              {showDateFilter && (
                <CustomDateTimeRangePicker passedSelectedDateTime={time} onChange={({ selection }) => onDateTimeRangeChange(selection)} />
              )}
              {showPolling && (
                <>
                  <FilterDropdown
                    id='log-limit'
                    key='log-limit-selector'
                    label='Limit'
                    value={logLimit}
                    onSelect={(e) => setLogLimit(Number(e?.target?.value))}
                    options={[
                      { value: 50, label: '50' },
                      { value: 100, label: '100' },
                      { value: 200, label: '200' },
                      { value: 500, label: '500' },
                      { value: 1000, label: '1000' },
                    ]}
                    sx={{ minWidth: ds.space.mul(0, 55) }}
                  />
                  <Box key={'log-refresh-poll'} sx={{ width: 'fit-content' }}>
                    <RefreshSubmitButton
                      loading={pollLogs || loading}
                      onSubmit={() => {
                        handleSubmit(true); // FIX: Removed argument. Just passing fromOnSubmit flag.
                        setPollLogs(false);
                      }}
                      interval={interval}
                      setInterval={setInterval}
                      disabled={isAiLoading || (qLEditor === 'ai' && !logQuery)}
                    />
                  </Box>
                  <UserHistoryButton key={'user-history-button'} accountId={accountId} module={`log_query_${logProvider?.toLowerCase()}`} />
                </>
              )}
              <DownloadButton onClick={() => ({ tableId: k8sLogs })} />
            </>
          }
        >
          {(() => {
            const badgeSx = {
              display: 'flex',
              alignItems: 'center',
              gap: 'var(--ds-space-2)',
              padding: 'var(--ds-space-1) var(--ds-space-3)',
              backgroundColor: 'var(--ds-gray-alpha-100)',
              borderRadius: 'var(--ds-radius-md)',
              border: '1px solid var(--ds-gray-alpha-200)',
              minWidth: 'fit-content',
            } as const;
            const badgeInner = (
              <>
                <Text
                  value='Log Provider:'
                  sx={{
                    fontSize: 'var(--ds-text-body-lg)',
                    fontWeight: 'var(--ds-font-weight-medium)',
                    color: 'var(--ds-gray-600)',
                    whiteSpace: 'nowrap',
                  }}
                />
                <CloudProviderIcon cloud_provider={logProvider} width='20px' height='20px' />
                <Text
                  value={snakeToTitleCase(logProvider)}
                  sx={{
                    fontSize: 'var(--ds-text-body-lg)',
                    fontWeight: 'var(--ds-font-weight-semibold)',
                    color: 'var(--ds-gray-700)',
                    whiteSpace: 'nowrap',
                  }}
                />
              </>
            );

            // Only offer a switcher when the account has more than one
            // configured log provider; otherwise keep the static badge.
            if (availableProviders.length <= 1) {
              return (
                <Box key={'log-provider-info'} sx={badgeSx}>
                  {badgeInner}
                </Box>
              );
            }

            return (
              <DropdownMenu
                key={'log-provider-info'}
                align='start'
                minWidth={220}
                trigger={
                  <Box
                    component='button'
                    type='button'
                    id='log-provider-switcher'
                    sx={{
                      ...badgeSx,
                      font: 'inherit',
                      cursor: 'pointer',
                      transition: 'border-color 120ms ease, background-color 120ms ease',
                      '&:hover': { borderColor: 'var(--ds-gray-300)', backgroundColor: 'var(--ds-gray-alpha-200)' },
                    }}
                  >
                    {badgeInner}
                    <KeyboardArrowDownIcon sx={{ fontSize: 'var(--ds-text-heading)', color: 'var(--ds-gray-500)' }} />
                  </Box>
                }
                items={availableProviders.map((p) => ({
                  id: `log-provider-option-${p.provider}`,
                  label: snakeToTitleCase(p.provider),
                  icon: <CloudProviderIcon cloud_provider={p.provider} width='16px' height='16px' />,
                  kbd: p.provider === logProvider ? '✓' : undefined,
                  searchText: p.provider,
                  onSelect: () => handleProviderChange(p.provider),
                }))}
              />
            );
          })()}
          {showQueryTextBox && (
            <ToggleGroup
              key='query-mode-toggle'
              selection='single'
              value={qLEditor}
              onChange={setQLEditor}
              size='md'
              options={[
                ...(logProvider !== 'datadog' ? [{ value: 'build', label: 'Builder' }] : []),
                { value: 'code', label: 'Code' },
                ...(logProvider && !['datadog', 'prometheus', 'chronosphere', 'victoria-metrics'].includes(logProvider)
                  ? [{ value: 'ai', label: 'AI' }]
                  : []),
              ]}
            />
          )}
          {showQueryTextBox && qLEditor === 'code' && logProvider === 'ES' && (
            <Tooltip
              variant='explainer'
              title='Elasticsearch Query DSL'
              desc='Uses Elasticsearch Query DSL to write and execute log queries.'
              placement='top'
              tooltipStyle={{ maxWidth: ds.space.mul(0, 160) }}
            >
              <InfoIcon sx={{ color: 'var(--ds-gray-500)', opacity: 0.4, fontSize: 'var(--ds-text-title)', cursor: 'default' }} />
            </Tooltip>
          )}
        </ListingLayout.Toolbar>
        <ListingLayout.Body>
          {showQueryTextBox && (
            <Box sx={{ display: 'flex', alignItems: 'flex-start', flexDirection: 'column', paddingTop: 'var(--ds-space-1)' }}>
              <QueryModeSwitcher
                key={logProvider}
                accountId={accountId}
                logTextField={logTextField}
                initialQuery={logQuery}
                onQueryChange={(e: any) => {
                  setLogQuery(e.query);
                  if (e.index !== undefined) setEsIndex(e.index);
                  if (e.queryType !== undefined) setEsQueryType(e.queryType);
                }}
                logProvider={logProvider}
                providerOverride={logProvider && defaultProvider && logProvider !== defaultProvider ? logProvider : undefined}
                operatorDescriptors={operatorDescriptors}
                params={{ ...time }}
                limit={logLimit}
                queryItems={logQueryItems}
                setQueryItems={setLogQueryItems}
                _queryOperations={logOperations}
                setQueryOperations={setLogOperations}
                setLlmQueryResponse={setLlmQueryResponse}
                setConversationId={setConversationId}
                qLEditor={qLEditor}
                setQLEditor={setQLEditor}
                allowMultipleQueries={false}
                onAiLoadingChange={setIsAiLoading}
                providerType={'logs'}
                initialEsIndex={esIndex}
              />
            </Box>
          )}
          {executedQuery && (
            <Box sx={{ display: 'flex', alignItems: 'baseline', gap: 'var(--ds-space-1)', px: 'var(--ds-space-2)', py: 'var(--ds-space-1)' }}>
              <Box
                component='span'
                sx={{ fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.semibold, color: ds.gray[600], whiteSpace: 'nowrap' }}
              >
                {logProvider ? `${logProvider} query:` : 'Query:'}
              </Box>
              <Box component='span' sx={{ fontFamily: ds.font.mono, fontSize: 'var(--ds-text-small)', color: ds.gray[700], wordBreak: 'break-all' }}>
                {executedQuery}
              </Box>
            </Box>
          )}
          {errorMsg && !loading ? (
            <EmptyState
              id='k8s-logs-load-error'
              title='Could not load logs'
              description={errorMsg}
              icon={<ErrorOutlineRoundedIcon sx={{ fontSize: 20, color: 'var(--ds-red-500)' }} />}
              action={{ label: 'Retry', onClick: () => handleSubmit(true), id: 'k8s-logs-retry-btn' }}
            />
          ) : (
            <KubernetesTable
              id={k8sLogs}
              totalRows={data.length}
              data={data}
              headers={['Date', { name: 'Message', width: '90%' }, '']}
              rowsPerPage={data.length}
              showExpandable={true}
              expandable={{ tabs: showPlusMinusTab ? tabs : tabs.filter((f) => f.key !== 'log-plus-minus') }}
              loading={loading}
              onPageChange={undefined}
              onSortChange={undefined}
              stickyColumnIndex='3'
            />
          )}
        </ListingLayout.Body>
      </ListingLayout>
    </div>
  );
};

export default KubernetesLogs;
